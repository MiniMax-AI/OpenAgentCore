package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// An agent's fallback model is kept with its version, must be a model a turn can run on and
// another than its model, is a /v1 field, and a session is refused when its harness does
// not speak the fallback model's protocol.
func TestAgentFallbackModel(t *testing.T) {
	onlyMessages := testBuild("fake-harness", "7", contracts.HarnessCapabilities...)
	onlyMessages.SupportedProtocols = []contracts.ModelProtocol{contracts.ModelProtocolAnthropicMessages}
	st := newIdentityStack(t, func(cp *api.ControlPlane) { cp.Harnesses = installed(t, onlyMessages) })
	ctx := context.Background()
	for _, m := range []store.ModelConfigInput{
		{ModelAlias: "main", ProviderType: "anthropic-messages", UpstreamModel: "m", BaseURL: "http://127.0.0.1:1"},
		{ModelAlias: "backup", ProviderType: "anthropic-messages", UpstreamModel: "m", BaseURL: "http://127.0.0.1:2"},
		{ModelAlias: "chat", ProviderType: "openai-completions", UpstreamModel: "c", BaseURL: "http://127.0.0.1:3/v1"},
	} {
		if _, err := st.models.Put(ctx, st.adminWS, m); err != nil {
			t.Fatal(err)
		}
	}
	off := false
	if _, err := st.models.Put(ctx, st.adminWS, store.ModelConfigInput{ModelAlias: "off", ProviderType: "anthropic-messages", UpstreamModel: "o", BaseURL: "http://127.0.0.1:4", Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	call := func(method, path string, body any) (int, map[string]any, string) {
		t.Helper()
		resp, out, raw := doReq(t, http.DefaultClient, method, st.url+path, st.userKey, "", nil, body)
		return resp.StatusCode, out, raw
	}
	fallbackOf := func(agent map[string]any) any { return agent["fallback_model"] }

	code, agent, raw := call("POST", "/v1/agents", map[string]any{"name": "a", "model": "main", "fallback_model": "backup"})
	if code != 200 || !sameJSON(fallbackOf(agent), map[string]any{"id": "backup"}) {
		t.Fatalf("create with a fallback model named by its alias: %d %s", code, raw)
	}
	id := agent["id"].(string)

	for _, tc := range []struct {
		body map[string]any
		want string
	}{
		{map[string]any{"fallback_model": "missing"}, `fallback_model "missing" is not connected, or is switched off`},
		{map[string]any{"fallback_model": map[string]any{"id": "off"}}, `fallback_model "off" is not connected, or is switched off`},
		{map[string]any{"fallback_model": "main"}, `fallback_model "main" is the agent's model; name another model, or leave it out`},
		{map[string]any{"model": "backup"}, `fallback_model "backup" is the agent's model; name another model, or leave it out`},
		{map[string]any{"fallback_model": map[string]any{"name": "backup"}}, `fallback_model must be {"id": "<model>"} or the model's name`},
	} {
		code, out, raw := call("POST", "/v1/agents/"+id, tc.body)
		if failure, _ := out["error"].(map[string]any); code != 400 || failure["message"] != tc.want {
			t.Errorf("update with %v: %d %s, want 400 %q", tc.body, code, raw, tc.want)
		}
		create := map[string]any{"name": "b", "model": "main", "fallback_model": "backup"}
		for k, v := range tc.body {
			create[k] = v
		}
		if code, out, raw := call("POST", "/v1/agents", create); code != 400 || out["error"].(map[string]any)["message"] != tc.want {
			t.Errorf("create with %v: %d %s, want 400 %q", tc.body, code, raw, tc.want)
		}
	}

	// null takes it away in a new version; the version before keeps it.
	if code, out, raw := call("POST", "/v1/agents/"+id, map[string]any{"fallback_model": nil}); code != 200 || out["version"] != float64(2) || strings.Contains(raw, "fallback_model") {
		t.Fatalf("update with fallback_model null: %d %s", code, raw)
	}
	if code, out, raw := call("GET", "/v1/agents/"+id+"?version=1", nil); code != 200 || !sameJSON(fallbackOf(out), map[string]any{"id": "backup"}) {
		t.Errorf("version 1 lost its fallback model: %d %s", code, raw)
	}

	// /cma/v1 has no such field: refused on write, left out on read.
	if code, _, raw := call("POST", "/cma/v1/agents", map[string]any{"name": "c", "model": "main", "fallback_model": "backup"}); code != 400 || !strings.Contains(raw, "fallback_model is only accepted on /v1 endpoints") {
		t.Errorf("/cma/v1 create with fallback_model: %d %s", code, raw)
	}
	if code, _, raw := call("GET", "/cma/v1/agents/"+id+"?version=1", nil); code != 200 || strings.Contains(raw, "fallback_model") {
		t.Errorf("/cma/v1 read shows fallback_model: %d %s", code, raw)
	}

	// The harness speaks only the Messages protocol: a session of an agent whose fallback
	// speaks another is refused, and one whose fallback it speaks is not.
	_, env, raw := call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud"}})
	if env["id"] == nil {
		t.Fatalf("environment: %s", raw)
	}
	_, chat, raw := call("POST", "/v1/agents", map[string]any{"name": "d", "model": "main", "fallback_model": "chat"})
	if chat["id"] == nil {
		t.Fatalf("agent with a chat-completions fallback: %s", raw)
	}
	if code, _, raw := call("POST", "/v1/sessions", map[string]any{"agent": chat["id"], "environment_id": env["id"]}); code != 400 || !strings.Contains(raw, `does not speak openai-completions, the protocol of the model \"chat\"`) {
		t.Errorf("session whose harness does not speak the fallback's protocol: %d %s", code, raw)
	}
	if _, out, raw := call("POST", "/v1/agents/"+id, map[string]any{"fallback_model": "backup"}); out["id"] == nil {
		t.Fatalf("fallback model back: %s", raw)
	}
	if code, _, raw := call("POST", "/v1/sessions", map[string]any{"agent": id, "environment_id": env["id"]}); code != 200 {
		t.Errorf("session whose harness speaks both models' protocol: %d %s", code, raw)
	}
}

func sameJSON(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}
