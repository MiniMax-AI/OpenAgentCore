package store

import (
	"encoding/json"
	"errors"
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
	connectModel(t, sessions, grp, "unpriced", "")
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
