package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// A turn that went on with the fallback model counts the tokens of each model request at the
// model that served it, and its cost budget at that model's price.
func TestUsageAndCostCountEachModelThatServedIt(t *testing.T) {
	ctx, _, sl, _, agents, _, _, sessions, segs, grp, _, envID := setupMultiagentStoreDeps(t)
	connectModel(t, sessions, grp, "primary", `{"input":1,"output":2}`)
	connectModel(t, sessions, grp, "backup", `{"input":10,"output":40}`)
	models := connectModel(t, sessions, grp, "unpriced", "")
	agent := func(id, fallback string) string {
		t.Helper()
		if err := agents.PutAgent(ctx, grp, id, 1, contracts.RawJSON(`{"id":"`+id+`","version":1,"name":"`+id+`","harness":{"id":"builtin","version":"1"},
			"model":{"id":"primary"},"fallback_model":{"id":"`+fallback+`"},"tools":[{"type":"agent_toolset_20260401"}]}`)); err != nil {
			t.Fatal(err)
		}
		return id
	}
	create := func(agentID string) (*SessionMetadataRecord, error) {
		return sessions.CreateSession(ctx, CreateSessionInput{GroupID: grp, AgentRef: contracts.AgentRef{ID: agentID}, EnvironmentID: envID,
			BudgetJSON: contracts.RawJSON(`{"type":"limit","max_list_cost":{"amount":"0.01","currency":"USD"}}`)})
	}

	sess, err := create(agent("agent_fb", "backup"))
	if err != nil {
		t.Fatal(err)
	}
	ref := contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: contracts.MainThreadID}
	for _, ev := range []contracts.NewEvent{
		{Type: "span.model_request_end", Body: contracts.RawJSON(`{"model_request_id":"c1:1","model":"up-p","model_alias":"primary","model_usage":{"input_tokens":1000,"output_tokens":100}}`)},
		{Type: "span.model_request_end", Body: contracts.RawJSON(`{"model_request_id":"c2:1","model":"up-p","model_alias":"primary","model_usage":{},"stop_reason":"error"}`)},
		{Type: "session.model_switched", Body: contracts.RawJSON(`{"model":{"id":"primary"},"fallback_model":{"id":"backup"},"error":{"message":"down"}}`)},
		{Type: "span.model_request_end", Body: contracts.RawJSON(`{"model_request_id":"c3:1","model":"up-b","model_alias":"backup","model_usage":{"input_tokens":200,"output_tokens":200}}`)},
		// A span that names no model config is the session's model's.
		{Type: "span.model_request_end", Body: contracts.RawJSON(`{"model_request_id":"c4:1","model":"up-p","model_usage":{"input_tokens":500}}`)},
	} {
		if _, err := sl.PostEvent(ctx, ref, ev); err != nil {
			t.Fatal(err)
		}
	}

	usage, err := sessions.AggregateSessionUsage(ctx, sess.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(usage)
	if want := `"by_model":{"backup":{"input_tokens":200,"output_tokens":200,"cache_creation_input_tokens":0,"cache_read_input_tokens":0},` +
		`"primary":{"input_tokens":1000,"output_tokens":100,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}}`; !strings.Contains(string(raw), want) {
		t.Errorf("usage %s, want the tokens of each model in %s", raw, want)
	}
	if usage.InputTokens != 1700 || usage.OutputTokens != 300 {
		t.Errorf("usage %s, want 1700 input and 300 output tokens in all", raw)
	}

	// At the primary's price alone the session has used $0.0023, under its $0.01 limit.
	eval, err := segs.EvaluateSessionBudget(ctx, sessions, grp, sess.SessionID, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := (1500*1 + 100*2 + 200*10 + 200*40) / 1e6
	if used := eval.ConsumedListCostUSD; used == nil || math.Abs(*used-want) > 1e-12 || !eval.Exceeded || eval.Reason != "max_list_cost" {
		t.Errorf("budget used $%v, exceeded %t (%s); want $%.4f, past the limit", deref(used), eval.Exceeded, eval.Reason, want)
	}

	// The fallback's price is removed after it served, and it serves again: its tokens are
	// counted at the primary's price, so the cost goes on being known and the limit held.
	if _, err := models.Put(ctx, grp, ModelConfigInput{ModelAlias: "backup", Info: json.RawMessage(`{"cost":null}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := sl.PostEvent(ctx, ref, contracts.NewEvent{Type: "span.model_request_end",
		Body: contracts.RawJSON(`{"model_request_id":"c5:1","model":"up-b","model_alias":"backup","model_usage":{"output_tokens":4000}}`)}); err != nil {
		t.Fatal(err)
	}
	eval, err = segs.EvaluateSessionBudget(ctx, sessions, grp, sess.SessionID, 0)
	if err != nil {
		t.Fatal(err)
	}
	want = (1700*1 + 4300*2) / 1e6
	if used := eval.ConsumedListCostUSD; used == nil || math.Abs(*used-want) > 1e-12 || !eval.Exceeded || eval.Reason != "max_list_cost" || fmt.Sprint(eval.UnpricedModels) != "[backup]" {
		t.Errorf("budget used $%v, exceeded %t (%s), unpriced %v; want $%.4f past the limit, with backup unpriced", deref(used), eval.Exceeded, eval.Reason, eval.UnpricedModels, want)
	}
	if _, used, unpriced := sessions.ListCost(ctx, sess); used == nil || math.Abs(*used-want) > 1e-12 || fmt.Sprint(unpriced) != "[backup]" {
		t.Errorf("list cost $%v, unpriced %v; want $%.4f with backup unpriced", deref(used), unpriced, want)
	}

	// A cost budget needs the price of the fallback model too, when it is connected.
	var invalid *InvalidInputError
	if _, err := create(agent("agent_unpriced_fb", "unpriced")); !errors.As(err, &invalid) || !strings.Contains(err.Error(), `"unpriced"`) {
		t.Errorf("a cost budget on an agent whose fallback model has no price: %v", err)
	}
	if _, err := create(agent("agent_gone_fb", "gone")); err != nil {
		t.Errorf("a cost budget on an agent whose fallback model is not connected: %v", err)
	}
}

func deref(f *float64) any {
	if f == nil {
		return nil
	}
	return *f
}

// A cost budget needs a price for each model the session can run on: its agent's model and
// fallback model, and those of each agent its agent can call.
func TestCostBudgetNeedsThePriceOfEachModelTheSessionCanReach(t *testing.T) {
	ctx, _, _, _, agents, _, _, sessions, segs, grp, _, envID := setupMultiagentStoreDeps(t)
	connectModel(t, sessions, grp, "lead", `{"input":1,"output":2}`)
	connectModel(t, sessions, grp, "helper-model", `{"input":1,"output":2}`)
	models := connectModel(t, sessions, grp, "helper-backup", `{"input":1,"output":2}`)
	put := func(id, fields string) {
		t.Helper()
		if err := agents.PutAgent(ctx, grp, id, 1, contracts.RawJSON(`{"id":"`+id+`","version":1,"name":"`+id+`","harness":{"id":"builtin","version":"1"},
			"tools":[{"type":"agent_toolset_20260401"}],`+fields+`}`)); err != nil {
			t.Fatal(err)
		}
	}
	put("agent_helper", `"model":{"id":"helper-model"},"fallback_model":{"id":"helper-backup"}`)
	put("agent_lead", `"model":{"id":"lead"},"multiagent":{"type":"coordinator","agents":[{"type":"agent","id":"agent_helper","version":1}]}`)
	create := func() (*SessionMetadataRecord, error) {
		return sessions.CreateSession(ctx, CreateSessionInput{GroupID: grp, AgentRef: contracts.AgentRef{ID: "agent_lead"}, EnvironmentID: envID,
			BudgetJSON: contracts.RawJSON(`{"type":"limit","max_list_cost":{"amount":"1","currency":"USD"}}`)})
	}
	sess, err := create()
	if err != nil {
		t.Fatal(err)
	}
	price := func(alias, cost string) {
		t.Helper()
		if _, err := models.Put(ctx, grp, ModelConfigInput{ModelAlias: alias, Info: json.RawMessage(`{"cost":` + cost + `}`)}); err != nil {
			t.Fatal(err)
		}
	}
	var invalid *InvalidInputError
	for _, alias := range []string{"helper-backup", "helper-model"} {
		price(alias, "null")
		if _, err := create(); !errors.As(err, &invalid) || !strings.Contains(err.Error(), `"`+alias+`"`) {
			t.Errorf("a cost budget on a session whose called agent's %s has no price: %v", alias, err)
		}
		if _, err := sessions.UpdateSessionWithBudget(ctx, grp, sess.SessionID, nil, nil, true, contracts.RawJSON(`{"type":"limit","max_list_cost":{"amount":"2","currency":"USD"}}`), segs); !errors.As(err, &invalid) || !strings.Contains(err.Error(), `"`+alias+`"`) {
			t.Errorf("a new cost limit on a session whose called agent's %s has no price: %v", alias, err)
		}
		price(alias, `{"input":1,"output":2}`)
	}
}
