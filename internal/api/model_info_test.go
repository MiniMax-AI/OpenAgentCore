package api_test

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/modelinfo"
)

// A connected model's record, from its endpoint, the catalog and the administrator, is
// what /models answers with and what a cost budget is counted in. Asking an endpoint or
// the catalog is the administrator's; the address and the key reach nobody else.
func TestModelInfoOverTheAPI(t *testing.T) {
	st := newIdentityStack(t)
	fixture, err := os.ReadFile("../modelinfo/testdata/catalog.json")
	if err != nil {
		t.Fatal(err)
	}
	var sentKey string
	outside := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api.json":
			_, _ = w.Write(fixture)
		case "/v1/models":
			sentKey = r.Header.Get("Authorization")
			_, _ = w.Write([]byte(`{"object":"list","data":[{"id":"Qwen4ExpForCausalLM","max_model_len":262144,"meta":{"n_ctx":262144},"chat_template_caps":{"supports_tools":true},"owned_by":"infernix"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer outside.Close()
	st.models.SetInfoResolver(modelinfo.NewResolver(outside.URL + "/api.json"))
	admin := func(method, path string, body any) (int, map[string]any, string) {
		t.Helper()
		resp, obj, raw := doReq(t, http.DefaultClient, method, st.url+path, "", "", st.admin, body)
		return resp.StatusCode, obj, raw
	}
	user := func(method, path string, body any) (int, map[string]any, string) {
		t.Helper()
		resp, obj, raw := doReq(t, http.DefaultClient, method, st.url+path, st.userKey, "", nil, body)
		return resp.StatusCode, obj, raw
	}
	const key = "sk-secret-0123456789"
	endpoint := map[string]any{"provider_type": "openai-completions", "base_url": outside.URL + "/v1", "api_key": key}

	// What the endpoint lists, before anything is saved.
	code, body, raw := admin("POST", "/v1/model_configs/discover", endpoint)
	found, _ := body["data"].([]any)
	if code != 200 || len(found) != 1 || sentKey != "Bearer "+key || strings.Contains(raw, key) ||
		!strings.Contains(raw, `"id":"Qwen4ExpForCausalLM","catalog_model":null`) || !strings.Contains(raw, `"limit":{"context":262144,"input":null,"output":null}`) {
		t.Fatalf("discover: %d %s (key sent: %q)", code, raw, sentKey)
	}
	if code, _, raw := admin("POST", "/v1/model_configs/discover", map[string]any{"provider_type": "openai-completions", "base_url": "ftp://x"}); code != 400 {
		t.Errorf("discover at an address that is not http: %d %s", code, raw)
	}
	if code, body, raw := admin("POST", "/v1/model_configs/discover", map[string]any{"provider_type": "openai-completions", "base_url": outside.URL + "/nothing/here", "api_key": key}); code != 200 || len(body["data"].([]any)) != 0 || body["reason"] != "the endpoint answered 404" || strings.Contains(raw, key) {
		t.Errorf("discover at an endpoint without a list: %d %s", code, raw)
	}

	// Saved, the model has what its endpoint states; said to be a catalog model, the rest.
	endpoint["model_alias"], endpoint["upstream_model"] = "qwen", "Qwen4ExpForCausalLM"
	if code, body, raw = admin("POST", "/v1/model_configs", endpoint); code != 200 || strings.Contains(raw, key) || body["catalog_model"] != nil {
		t.Fatalf("connect: %d %s", code, raw)
	}
	if code, body, raw = user("GET", "/v1/models/qwen", nil); code != 200 || body["max_input_tokens"] != float64(262144) || body["max_tokens"] != nil || body["capabilities"] != nil || body["display_name"] != "qwen" {
		t.Fatalf("the model, with what its endpoint states: %d %s", code, raw)
	}
	code, body, raw = admin("POST", "/v1/model_configs/qwen", map[string]any{"catalog_model": "alibaba/qwen4-35b-a3b", "info": map[string]any{"limit": map[string]any{"output": 16384}}})
	if code != 200 || body["catalog_model"] != "alibaba/qwen4-35b-a3b" || !strings.Contains(raw, `"name":"Qwen4 35B-A3B"`) || !strings.Contains(raw, `"cost":null`) || !strings.Contains(raw, `"limit.context":"endpoint"`) {
		t.Fatalf("said to be a catalog model: %d %s", code, raw)
	}
	code, body, raw = user("GET", "/v1/models", nil)
	list, _ := body["data"].([]any)
	if code != 200 || len(list) != 1 {
		t.Fatalf("models: %d %s", code, raw)
	}
	m := list[0].(map[string]any)
	caps, _ := m["capabilities"].(map[string]any)
	if m["id"] != "qwen" || m["display_name"] != "Qwen4 35B-A3B" || m["max_input_tokens"] != float64(262144) || m["max_tokens"] != float64(16384) ||
		caps["image_input"].(map[string]any)["supported"] != true || caps["thinking"].(map[string]any)["supported"] != true || caps["structured_outputs"].(map[string]any)["supported"] != true {
		t.Fatalf("the model, with its record: %s", raw)
	}

	// A user reads the record, and nothing of where the model is; the rest is the administrator's.
	if code, body, raw = user("GET", "/v1/model_configs/qwen", nil); code != 200 || len(body) != 4 || strings.Contains(raw, "127.0.0.1") || strings.Contains(raw, "sk-") || body["info"].(map[string]any)["family"] != "qwen" {
		t.Errorf("a user reads the model: %d %s", code, raw)
	}
	for _, call := range [][2]string{{"POST", "/v1/model_configs/discover"}, {"POST", "/v1/model_configs/qwen/refresh"}, {"GET", "/v1/model_catalog?q=qwen"}} {
		if code, _, raw := user(call[0], call[1], endpoint); code != http.StatusForbidden {
			t.Errorf("a user's %s %s: %d %s", call[0], call[1], code, raw)
		}
	}
	if code, body, raw = admin("POST", "/v1/model_configs/qwen/refresh", nil); code != 200 || body["model_alias"] != "qwen" || strings.Contains(raw, key) {
		t.Errorf("refresh: %d %s", code, raw)
	}
	if code, _, raw := admin("POST", "/v1/model_configs/missing/refresh", nil); code != http.StatusNotFound {
		t.Errorf("refresh of a model that is not there: %d %s", code, raw)
	}
	if code, body, raw = admin("GET", "/v1/model_catalog?q=qwen4+35b", nil); code != 200 || len(body["data"].([]any)) == 0 || body["data"].([]any)[0].(map[string]any)["id"] != "alibaba/qwen4-35b-a3b" {
		t.Errorf("catalog search: %d %s", code, raw)
	}

	// The model has no price: a session cannot carry a cost budget, and reports no cost.
	_, agent, _ := user("POST", "/v1/agents", map[string]any{"name": "a", "model": "qwen"})
	_, env, _ := user("POST", "/v1/environments", map[string]any{"name": "e"})
	session := map[string]any{"agent": agent["id"], "environment_id": env["id"], "budget": map[string]any{"type": "limit", "max_list_cost": map[string]any{"amount": "1.50", "currency": "USD"}}}
	if code, _, raw = user("POST", "/v1/sessions", session); code != 400 || !strings.Contains(raw, `\"qwen\"`) || !strings.Contains(raw, "price") {
		t.Fatalf("a cost budget on a model without a price: %d %s", code, raw)
	}
	code, body, raw = user("POST", "/v1/sessions", map[string]any{"agent": agent["id"], "environment_id": env["id"], "budget": map[string]any{"type": "limit", "max_tokens": 1000}})
	if usage, _ := body["usage"].(map[string]any); code != 200 || usage == nil || usage["list_cost"] != nil {
		t.Fatalf("a session on a model without a price: %d %s", code, raw)
	}
	if code, _, raw = user("POST", "/v1/sessions/"+body["id"].(string), map[string]any{"budget": session["budget"]}); code != 400 || !strings.Contains(raw, "price") {
		t.Errorf("a cost budget set later on a model without a price: %d %s", code, raw)
	}
	// The administrator states the price, and it can.
	if code, _, raw = admin("POST", "/v1/model_configs/qwen", map[string]any{"info": map[string]any{"cost": map[string]any{"input": 0.06, "output": 0.36}}}); code != 200 {
		t.Fatalf("state a price: %d %s", code, raw)
	}
	code, body, raw = user("POST", "/v1/sessions", session)
	if cost, _ := body["usage"].(map[string]any)["list_cost"].(map[string]any); code != 200 || cost["amount"] != "0.000000" || cost["currency"] != "USD" {
		t.Fatalf("a cost budget on a model with a price: %d %s", code, raw)
	}
}
