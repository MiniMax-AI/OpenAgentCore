package store

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/modelinfo"
)

// connectModel gives the sessions of a test a model store with one model in it; cost is
// the JSON of its price, or "" for a model without one.
func connectModel(t *testing.T, sessions *SessionMetadataStore, group, alias, cost string) *ModelConfigStore {
	t.Helper()
	models, err := NewModelConfigStore(sessions.db, []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	sessions.SetModelStore(models)
	in := ModelConfigInput{ModelAlias: alias, UpstreamModel: alias, BaseURL: "http://model.invalid/v1"}
	if cost != "" {
		in.Info = json.RawMessage(`{"cost":` + cost + `}`)
	}
	if _, err := models.Put(context.Background(), group, in); err != nil {
		t.Fatalf("connect model %s: %v", alias, err)
	}
	return models
}

func jsonOf(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// serve answers the given paths with JSON and anything else with 404.
func serve(t *testing.T, answers map[string]string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, ok := answers[r.URL.Path]; ok {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(body))
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// known is a record as JSON with what it does not know left out.
func known(v any) string {
	var plain any
	_ = json.Unmarshal([]byte(jsonOf(v)), &plain)
	var strip func(any) any
	strip = func(v any) any {
		if m, ok := v.(map[string]any); ok {
			for k, e := range m {
				if e == nil {
					delete(m, k)
				} else {
					m[k] = strip(e)
				}
			}
		}
		return v
	}
	return jsonOf(strip(plain))
}

// A model config is filled from the model's endpoint, then from the catalog, and what the
// administrator states stays whatever either says. The catalog is entries of the public
// one; the endpoint answers as a self-hosted server does.
func TestModelConfigInfoIsPulledAndManualValuesWin(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	models, err := NewModelConfigStore(db, []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	endpoint := serve(t, map[string]string{
		"/v1/models": `{"object":"list","data":[
			{"id":"Qwen4ExpForCausalLM","max_model_len":262144,"meta":{"n_ctx":262144},"chat_template_caps":{"supports_tools":true},"owned_by":"infernix"},
			{"id":"Qwen/Qwen4-35B-A3B","max_model_len":131072}]}`,
	})
	fixture, err := os.ReadFile("../modelinfo/testdata/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	catalog := serve(t, map[string]string{"/api.json": string(fixture)})
	models.SetInfoResolver(modelinfo.NewResolver(catalog.URL + "/api.json"))
	grp := "grp_" + newRandomID("m")

	// A name the catalog does not have: only what the endpoint states.
	v, err := models.Put(ctx, grp, ModelConfigInput{ModelAlias: "qwen", ProviderType: "openai-completions", UpstreamModel: "Qwen4ExpForCausalLM", BaseURL: endpoint.URL + "/v1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := known(v.Info); v.CatalogModel != nil || got != `{"limit":{"context":262144},"source":{"limit.context":"endpoint","tool_call":"endpoint"},"tool_call":true}` {
		t.Fatalf("pulled: %v %s", v.CatalogModel, got)
	}

	// Said to be a catalog model: what the model is comes from the catalog, the context
	// window stays the endpoint's, and there is no price, since nobody's deployment is this one.
	if v, err = models.Put(ctx, grp, ModelConfigInput{ModelAlias: "qwen", CatalogModel: json.RawMessage(`"alibaba/qwen4-35b-a3b"`)}); err != nil {
		t.Fatal(err)
	}
	i := v.Info
	if *v.CatalogModel != "alibaba/qwen4-35b-a3b" || *i.Name != "Qwen4 35B-A3B" || *i.Family != "qwen" || !*i.Reasoning || !*i.ToolCall || jsonOf(i.Modalities) != `{"input":["text","image","video"],"output":["text"]}` ||
		jsonOf(i.EffortValues()) != `["none","low","high","xhigh"]` || *i.Limit.Context != 262144 || i.Limit.Output != nil || i.Cost != nil ||
		string(i.Interleaved) != `{"field":"reasoning_content"}` || i.Source["interleaved"] != "catalog" || i.Knowledge != nil ||
		i.Source["catalog_model"] != "manual" || i.Source["name"] != "catalog" || i.Source["limit.context"] != "endpoint" || i.Source["tool_call"] != "endpoint" {
		t.Fatalf("named: %s", known(v))
	}

	// What the administrator states wins, on the save that states it and on every pull after.
	v, err = models.Put(ctx, grp, ModelConfigInput{ModelAlias: "qwen", Info: json.RawMessage(
		`{"limit":{"context":32000,"output":8192},"cost":{"input":0,"output":0},"reasoning":false,"modalities":{"input":["text","image"]},"name":"Our Qwen"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if v, err = models.Refresh(ctx, grp, "qwen"); err != nil {
		t.Fatal(err)
	}
	i = v.Info
	if *i.Limit.Context != 32000 || *i.Limit.Output != 8192 || i.Cost.Input != 0 || *i.Reasoning || *i.Name != "Our Qwen" || jsonOf(i.Modalities) != `{"input":["text","image"],"output":["text"]}` ||
		i.Source["limit.context"] != "manual" || i.Source["cost"] != "manual" || i.Source["modalities.input"] != "manual" || i.Source["modalities.output"] != "catalog" {
		t.Fatalf("manual values after a refresh: %s", known(v.Info))
	}
	// What the config states reaches the harness: the limits, and no thinking level for a
	// model said not to reason.
	if cfg, err := models.ResolveDriverLLMConfig(ctx, grp, "qwen"); err != nil || cfg.ContextWindow != 32000 || cfg.MaxTokens != 8192 || cfg.ThinkingLevel != "" ||
		len(cfg.InputModalities) != 2 || cfg.InputModalities[0] != "text" || cfg.InputModalities[1] != "image" {
		t.Fatalf("driver config: %+v, %v", cfg, err)
	}
	// A null clears; the next pull fills the place again from whoever states it.
	if v, err = models.Put(ctx, grp, ModelConfigInput{ModelAlias: "qwen", Info: json.RawMessage(`{"limit":null,"cost":null,"reasoning":null,"name":null}`)}); err != nil || v.Info.Cost != nil || v.Info.Limit != nil || v.Info.Reasoning != nil {
		t.Fatalf("cleared: %s, %v", known(v.Info), err)
	}
	if cfg, err := models.ResolveDriverLLMConfig(ctx, grp, "qwen"); err != nil || cfg.ContextWindow != 0 || cfg.MaxTokens != 0 || cfg.ThinkingLevel != "medium" {
		t.Fatalf("driver config of a model that states no limit: %+v, %v", cfg, err)
	}
	if v, err = models.Refresh(ctx, grp, "qwen"); err != nil || *v.Info.Limit.Context != 262144 || v.Info.Cost != nil || !*v.Info.Reasoning || *v.Info.Name != "Qwen4 35B-A3B" {
		t.Fatalf("refilled: %s, %v", known(v.Info), err)
	}

	// The model lists its thinking levels: a level it does not list is refused, off is
	// always taken, and the level stored before the list was known is left alone.
	var invalid *InvalidInputError
	if _, err = models.Put(ctx, grp, ModelConfigInput{ModelAlias: "qwen", ThinkingLevel: "max"}); !errors.As(err, &invalid) || !strings.Contains(err.Error(), "none, low, high, xhigh") {
		t.Fatalf("a level the model does not list: %v", err)
	}
	if v, err = models.Put(ctx, grp, ModelConfigInput{ModelAlias: "qwen", ThinkingLevel: "medium"}); err != nil || v.ThinkingLevel != "medium" {
		t.Fatalf("the stored level, sent again: %v", err)
	}
	for level, sent := range map[string]string{"xhigh": "xhigh", "none": "", "off": ""} {
		if _, err = models.Put(ctx, grp, ModelConfigInput{ModelAlias: "qwen", ThinkingLevel: level}); err != nil {
			t.Fatalf("level %s: %v", level, err)
		}
		if cfg, err := models.ResolveDriverLLMConfig(ctx, grp, "qwen"); err != nil || cfg.ThinkingLevel != sent {
			t.Fatalf("level %s reaches the harness as %q, %v", level, cfg.ThinkingLevel, err)
		}
	}

	// Another upstream model: what was pulled for the first is gone, what was set by hand
	// stays, and this one's name is the vendor's for it, so the catalog model is worked out.
	if _, err = models.Put(ctx, grp, ModelConfigInput{ModelAlias: "qwen", CatalogModel: json.RawMessage(`null`), Info: json.RawMessage(`{"knowledge":"2026-06"}`)}); err != nil {
		t.Fatal(err)
	}
	if v, err = models.Put(ctx, grp, ModelConfigInput{ModelAlias: "qwen", UpstreamModel: "Qwen/Qwen4-35B-A3B"}); err != nil {
		t.Fatal(err)
	}
	i = v.Info
	if *v.CatalogModel != "alibaba/qwen4-35b-a3b" || i.Source["catalog_model"] != "catalog" || *i.Limit.Context != 131072 || i.ToolCall == nil || i.Source["tool_call"] != "catalog" ||
		*i.Knowledge != "2026-06" || i.Source["knowledge"] != "manual" || i.Cost != nil {
		t.Fatalf("repointed: %s", known(v))
	}
	for _, bad := range []ModelConfigInput{
		{ModelAlias: "qwen", Info: json.RawMessage(`{"limit":{"context":-5}}`)},
		{ModelAlias: "qwen", Info: json.RawMessage(`{"cost":{"input":1}}`)},
		{ModelAlias: "qwen", CatalogModel: json.RawMessage(`"qwen4"`)},
		{ModelAlias: "discover", UpstreamModel: "m", BaseURL: endpoint.URL},
	} {
		if _, err := models.Put(ctx, grp, bad); !errors.As(err, &invalid) {
			t.Errorf("%s: %v", jsonOf(bad), err)
		}
	}

	found, reason, err := models.Discover(ctx, ModelConfigInput{ProviderType: "openai-completions", BaseURL: endpoint.URL})
	if err != nil || reason != "" || len(found) != 2 || found[0].ID != "Qwen4ExpForCausalLM" || *found[0].Info.Limit.Context != 262144 || found[0].CatalogModel != nil ||
		*found[1].CatalogModel != "alibaba/qwen4-35b-a3b" || *found[1].Info.Name != "Qwen4 35B-A3B" || found[1].Info.Cost != nil {
		t.Fatalf("discovered %s, %v", known(found), err)
	}
	if _, _, err := models.Discover(ctx, ModelConfigInput{ProviderType: "openai-completions", BaseURL: "file:///etc/passwd"}); err == nil {
		t.Fatal("discovery took an address that is not http")
	}
	if got := models.SearchCatalog(ctx, "qwen4 max"); len(got) != 1 || got[0].ID != "alibaba/qwen4-max" {
		t.Fatalf("catalog search: %v", got)
	}
}

// Information is extra: a model is saved whether or not anything answers, and promptly.
func TestModelConfigSavesWithEndpointAndCatalogDown(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	models, err := NewModelConfigStore(db, []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	down := serve(t, nil)
	down.Close()
	hanging := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer hanging.Close()
	defer hanging.CloseClientConnections() // the catalog download still waiting when the test ends
	grp := "grp_" + newRandomID("m")

	for name, addr := range map[string]string{"refused": down.URL, "silent": hanging.URL} {
		models.SetInfoResolver(modelinfo.NewResolver(addr + "/api.json"))
		began := time.Now()
		v, err := models.Put(ctx, grp, ModelConfigInput{ModelAlias: name, ProviderType: "openai-completions", UpstreamModel: "m", BaseURL: addr, APIKey: "sk-secret-value-1234", Info: json.RawMessage(`{"limit":{"output":4096}}`)})
		if err != nil || v.UpstreamModel != "m" || !v.HasAPIKey {
			t.Fatalf("%s: saved %+v, %v", name, v, err)
		}
		if got := known(v.Info); got != `{"limit":{"output":4096},"source":{"limit.output":"manual"}}` {
			t.Fatalf("%s: info %s", name, got)
		}
		if took := time.Since(began); took > 8*time.Second {
			t.Fatalf("%s: the save waited %v", name, took)
		}
		if _, err := models.Refresh(ctx, grp, name); err != nil {
			t.Fatalf("%s: refresh: %v", name, err)
		}
		found, reason, err := models.Discover(ctx, ModelConfigInput{ProviderType: "openai-completions", BaseURL: addr, APIKey: "sk-secret-value-1234"})
		if err != nil || len(found) != 0 || reason != "the endpoint did not answer" {
			t.Fatalf("%s: discover: %v, %q, %v", name, found, reason, err)
		}
	}
}

// A cost budget is counted at the price of the session's model. A model without a price
// cannot carry one, and its session reports no cost.
func TestBudgetIsPricedFromTheModelCost(t *testing.T) {
	ctx, _, sl, _, _, _, _, sessions, segs, grp, agentID, envID := setupMultiagentStoreDeps(t)
	// The agent's model, which the sessions below run with.
	const model = "claude-sonnet-4-5"
	models := connectModel(t, sessions, grp, model, "")
	costBudget := contracts.RawJSON(`{"type":"limit","max_list_cost":{"amount":"0.01","currency":"USD"}}`)

	create := func(budget contracts.RawJSON) (*SessionMetadataRecord, error) {
		return sessions.CreateSession(ctx, CreateSessionInput{GroupID: grp, AgentRef: contracts.AgentRef{ID: agentID}, EnvironmentID: envID, BudgetJSON: budget})
	}
	var invalid *InvalidInputError
	if _, err := create(costBudget); !errors.As(err, &invalid) || !strings.Contains(err.Error(), `"`+model+`"`) || !strings.Contains(err.Error(), "price") {
		t.Fatalf("a cost budget on a model without a price: %v", err)
	}
	if status, _ := ToAPIError(invalid); status != http.StatusBadRequest {
		t.Fatalf("status %d", status)
	}
	// Token and time budgets need no price.
	unpriced, err := create(contracts.RawJSON(`{"type":"limit","max_tokens":1000,"max_active_seconds":60}`))
	if err != nil {
		t.Fatal(err)
	}
	// What a harness reports for one model request.
	use := func(sess *SessionMetadataRecord, usage string) {
		t.Helper()
		if _, err := sl.PostEvent(ctx, contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: contracts.MainThreadID}, contracts.NewEvent{
			Type: "span.model_request_end",
			Body: contracts.RawJSON(`{"model_request_id":"mr_1","model":"` + model + `","model_usage":` + usage + `,"stop_reason":"end_turn"}`),
		}); err != nil {
			t.Fatal(err)
		}
	}
	use(unpriced, `{"input_tokens":700,"output_tokens":400}`)
	eval, err := segs.EvaluateSessionBudget(ctx, sessions, grp, unpriced.SessionID, 0)
	if err != nil || eval.ConsumedListCostUSD != nil || !eval.Exceeded || eval.Reason != "max_tokens" || sessions.ListCost(ctx, unpriced) != nil {
		t.Fatalf("unpriced: %+v, %v", eval, err)
	}
	if _, err := sessions.UpdateSessionWithBudget(ctx, grp, unpriced.SessionID, nil, nil, true, costBudget, segs); !errors.As(err, &invalid) || !strings.Contains(err.Error(), `"`+model+`"`) {
		t.Fatalf("a cost budget set on a session whose model has no price: %v", err)
	}

	// Input and output at their prices; cache tokens at the input price while they have none.
	if _, err := models.Put(ctx, grp, ModelConfigInput{ModelAlias: model, Info: json.RawMessage(`{"cost":{"input":3,"output":15}}`)}); err != nil {
		t.Fatal(err)
	}
	priced, err := create(costBudget)
	if err != nil {
		t.Fatal(err)
	}
	use(priced, `{"input_tokens":1000,"output_tokens":200,"cache_read_input_tokens":2000,"cache_creation_input_tokens":400}`)
	near := func(got *float64, want float64) bool { return got != nil && math.Abs(*got-want) < 1e-12 }
	eval, err = segs.EvaluateSessionBudget(ctx, sessions, grp, priced.SessionID, 0)
	if err != nil || !near(eval.ConsumedListCostUSD, (1000*3+200*15+2000*3+400*3)/1e6) || !eval.Exceeded || eval.Reason != "max_list_cost" {
		t.Fatalf("without cache prices: %+v, %v", eval, err)
	}
	if !near(sessions.ListCost(ctx, priced), 0.0132) {
		t.Fatalf("reported cost %v", sessions.ListCost(ctx, priced))
	}
	// With cache prices, the same tokens cost less, and the budget is no longer reached.
	if _, err := models.Put(ctx, grp, ModelConfigInput{ModelAlias: model, Info: json.RawMessage(`{"cost":{"input":3,"output":15,"cache_read":0.3,"cache_write":3.75}}`)}); err != nil {
		t.Fatal(err)
	}
	eval, err = segs.EvaluateSessionBudget(ctx, sessions, grp, priced.SessionID, 0)
	if err != nil || !near(eval.ConsumedListCostUSD, (1000*3+200*15+2000*0.3+400*3.75)/1e6) || eval.Exceeded {
		t.Fatalf("with cache prices: %+v, %v", eval, err)
	}
	// A new limit must be above what was used, at that price.
	var reject *BudgetLimitRejectError
	if _, err := sessions.UpdateSessionWithBudget(ctx, grp, priced.SessionID, nil, nil, true, contracts.RawJSON(`{"type":"limit","max_list_cost":{"amount":"0.008","currency":"USD"}}`), segs); !errors.As(err, &reject) || reject.Reason != "budget_not_raised" {
		t.Fatalf("a limit below what was used: %v", err)
	}
	if _, err := sessions.UpdateSessionWithBudget(ctx, grp, priced.SessionID, nil, nil, true, contracts.RawJSON(`{"type":"limit","max_list_cost":{"amount":"0.02","currency":"USD"}}`), segs); err != nil {
		t.Fatalf("a higher limit: %v", err)
	}

	// The price is taken away: the limit cannot be held or set again, and nothing is guessed.
	if _, err := models.Put(ctx, grp, ModelConfigInput{ModelAlias: model, Info: json.RawMessage(`{"cost":null}`)}); err != nil {
		t.Fatal(err)
	}
	eval, err = segs.EvaluateSessionBudget(ctx, sessions, grp, priced.SessionID, 0)
	if err != nil || eval.ConsumedListCostUSD != nil || eval.Exceeded || !eval.HasBudget {
		t.Fatalf("after the price was removed: %+v, %v", eval, err)
	}
	if _, err := sessions.UpdateSessionWithBudget(ctx, grp, priced.SessionID, nil, nil, true, costBudget, segs); !errors.As(err, &invalid) {
		t.Fatalf("a cost budget after the price was removed: %v", err)
	}
}

// A driver gets a model's base URL in the form its protocol documents, whichever form the config
// was saved in: a completions base URL ends in its API version, /v1 when it names none, and a
// messages one does not end in /v1. A provider's own version path is left as it is.
func TestADriverGetsTheBaseURLItsProtocolDocuments(t *testing.T) {
	const completions, messages = contracts.ModelProtocolOpenAICompletions, contracts.ModelProtocolAnthropicMessages
	for _, tc := range []struct {
		protocol  contracts.ModelProtocol
		saved     string
		forDriver string
	}{
		{completions, "http://10.0.0.5:8000", "http://10.0.0.5:8000/v1"},
		{completions, "http://10.0.0.5:8000/", "http://10.0.0.5:8000/v1"},
		{completions, "http://10.0.0.5:8000/v1", "http://10.0.0.5:8000/v1"},
		{completions, "http://10.0.0.5:8000/v1/", "http://10.0.0.5:8000/v1"},
		{completions, "https://gateway.example.com/llm", "https://gateway.example.com/llm/v1"},
		{completions, "https://ark.example.com/api/v3", "https://ark.example.com/api/v3"},
		{completions, "https://generativelanguage.example.com/v1beta/openai/", "https://generativelanguage.example.com/v1beta/openai"},
		{messages, "https://api.example.com", "https://api.example.com"},
		{messages, "https://api.example.com/", "https://api.example.com"},
		{messages, "https://api.example.com/v1", "https://api.example.com"},
		{messages, "https://api.example.com/v1/", "https://api.example.com"},
		{messages, "https://api.example.com/anthropic/v1", "https://api.example.com/anthropic"},
		{messages, "https://api.example.com/v1/proxy", "https://api.example.com/v1/proxy"},
		{completions, "", ""},
	} {
		got := driverBaseURL(tc.protocol, tc.saved)
		if got != tc.forDriver || driverBaseURL(tc.protocol, got) != got {
			t.Errorf("%s %q: the driver gets %q, then %q; want %q", tc.protocol, tc.saved, got, driverBaseURL(tc.protocol, got), tc.forDriver)
		}
	}

	// The store gives the driver that form, and keeps the config as it was saved.
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()
	models, err := NewModelConfigStore(db, []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	grp := "grp_" + newRandomID("u")
	for alias, in := range map[string]ModelConfigInput{
		"local":  {ProviderType: string(completions), BaseURL: "http://10.0.0.5:8000/", UpstreamModel: "qwen"},
		"claude": {ProviderType: string(messages), BaseURL: "https://api.example.com/v1", UpstreamModel: "claude"},
	} {
		in.ModelAlias = alias
		if _, err := models.Put(ctx, grp, in); err != nil {
			t.Fatal(err)
		}
	}
	if cfg, err := models.ResolveDriverLLMConfig(ctx, grp, "local"); err != nil || cfg.BaseURL != "http://10.0.0.5:8000/v1" {
		t.Errorf("the completions model's driver config: %q %v", cfg.BaseURL, err)
	}
	if cfg, err := models.ResolveDriverLLMConfig(ctx, grp, "claude"); err != nil || cfg.BaseURL != "https://api.example.com" {
		t.Errorf("the messages model's driver config: %q %v", cfg.BaseURL, err)
	}
	if v, err := models.Get(ctx, grp, "claude"); err != nil || v.BaseURL != "https://api.example.com/v1" {
		t.Errorf("the saved config: %q %v", v.BaseURL, err)
	}
}
