package api_test

import (
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
)

// What an agent or a template needs of a harness is checked before anything runs, and
// the refusal names the harness, its version and what it lacks. An agent that needs
// nothing in particular runs on any harness, and /cma/v1 is as it was.
func TestWhatAHarnessLacksIsRefusedBeforeAnythingRuns(t *testing.T) {
	var reg *harness.Registry
	st := newIdentityStack(t, func(cp *api.ControlPlane) {
		// small is the default and has no capability; full has them all.
		reg = installed(t, testBuild("small", "1"), testBuild("full", "2", contracts.HarnessCapabilities...))
		cp.Harnesses = reg
	})
	st.connectModel(t, "fast")
	ts := &templateSpaces{identityStack: st, t: t, maker: st.userKey}
	key := st.userKey
	env, _ := ts.call(key, "POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	session := func(agentID string) map[string]any {
		return map[string]any{"agent": agentID, "environment_id": env["id"]}
	}
	mcp := map[string]any{
		"model": "fast", "tools": []any{map[string]any{"type": "mcp_toolset", "mcp_server_name": "docs"}},
		"mcp_servers": []any{map[string]any{"type": "url", "name": "docs", "url": "https://docs.example.com/mcp"}},
	}
	with := func(base map[string]any, more map[string]any) map[string]any {
		out := map[string]any{}
		for k, v := range base {
			out[k] = v
		}
		for k, v := range more {
			out[k] = v
		}
		return out
	}

	// An ordinary agent names no harness and runs on the default one.
	plain, raw := ts.call(key, "POST", "/v1/agents", map[string]any{"name": "plain", "model": "fast", "tools": []any{map[string]any{"type": "agent_toolset_20260401"}}}, 200)
	if _, has := plain["harness"]; has {
		t.Errorf("an agent that names no harness is stored with one: %s", raw)
	}
	sess, raw := ts.call(key, "POST", "/v1/sessions", session(plain["id"].(string)), 200)
	if !reflect.DeepEqual(sess["harness"], map[string]any{"id": "small", "version": "1"}) {
		t.Errorf("the session of an ordinary agent: %s", raw)
	}
	// /cma/v1 shows no harness and has no route for them.
	cma, raw := ts.call(key, "POST", "/cma/v1/sessions", session(plain["id"].(string)), 200)
	if _, has := cma["harness"]; has {
		t.Errorf("a /cma/v1 session: %s", raw)
	}
	ts.call(key, "GET", "/cma/v1/harnesses", nil, 404)

	// A harness an agent names must be installed, and have what the agent needs.
	ts.refused(key, "POST", "/v1/agents", with(mcp, map[string]any{"name": "a", "harness": map[string]any{"id": "nope"}}), 400,
		`the harness "nope" is not installed. Installed: full@2, small@1.`)
	ts.refused(key, "POST", "/v1/agents", with(mcp, map[string]any{"name": "a", "harness": map[string]any{"id": "full", "version": "9"}}), 400,
		`the harness full has no version "9". Installed: full@2, small@1.`)
	ts.refused(key, "POST", "/v1/agents", with(mcp, map[string]any{"name": "docs", "harness": map[string]any{"id": "small"}}), 400,
		`the harness small@1 lacks mcp.v1, which the agent "docs" needs`)
	onFull, raw := ts.call(key, "POST", "/v1/agents", with(mcp, map[string]any{"name": "docs", "harness": map[string]any{"id": "full"}}), 200)
	if !reflect.DeepEqual(onFull["harness"], map[string]any{"id": "full"}) {
		t.Errorf("the harness is stored as the agent names it: %s", raw)
	}
	ts.call(key, "POST", "/v1/sessions", session(onFull["id"].(string)), 200)

	// An agent that names none is saved; its session on the default is refused before it starts.
	onDefault, _ := ts.call(key, "POST", "/v1/agents", with(mcp, map[string]any{"name": "docs"}), 200)
	ts.refused(key, "POST", "/v1/sessions", session(onDefault["id"].(string)), 400, `the harness small@1 lacks mcp.v1, which the agent "docs" needs`)
	ts.call(key, "POST", "/v1/agents/"+onDefault["id"].(string), map[string]any{"version": 1, "harness": map[string]any{"id": "full", "version": "2"}}, 200)
	if s, raw := ts.call(key, "POST", "/v1/sessions", session(onDefault["id"].(string)), 200); !reflect.DeepEqual(s["harness"], map[string]any{"id": "full", "version": "2"}) {
		t.Errorf("after the agent names full@2: %s", raw)
	}
	// null removes the harness again.
	if a, raw := ts.call(key, "POST", "/v1/agents/"+onDefault["id"].(string), map[string]any{"version": 2, "harness": nil}, 200); a["harness"] != nil {
		t.Errorf("harness: null: %s", raw)
	}

	// A template may require more than its agent; using it is refused where that is missing.
	ts.refused(key, "POST", "/v1/templates", map[string]any{"name": "t", "agent_id": plain["id"], "requires": []string{"telepathy.v1"}}, 400, `requires[0] "telepathy.v1" is not a capability`)
	tmpl, _ := ts.call(key, "POST", "/v1/templates", map[string]any{"name": "t", "agent_id": plain["id"], "requires": []string{contracts.CapSkills}}, 200)
	if !reflect.DeepEqual(tmpl["requires"], []any{contracts.CapSkills}) {
		t.Errorf("the template's requires: %v", tmpl["requires"])
	}
	ts.refused(key, "POST", "/v1/templates/"+tmpl["id"].(string)+"/use", nil, 400, `the harness small@1 lacks skills.v1, which the agent "plain" needs`)

	// An agent stored with a harness this installation does not have, as every agent of an
	// earlier release was: it is kept, its other changes are saved, and its sessions are
	// refused with what is installed.
	legacy, _ := ts.call(key, "POST", "/v1/agents", map[string]any{"name": "legacy", "model": "fast", "harness": map[string]any{"id": "full"}}, 200)
	if _, err := st.db.Exec(`UPDATE agents SET harness_id = 'old-engine', harness_version = '0.9.0',
		body = JSON_SET(body, '$.harness', JSON_OBJECT('id', 'old-engine', 'version', '0.9.0')) WHERE agent_id = ?`, legacy["id"]); err != nil {
		t.Fatal(err)
	}
	if a, raw := ts.call(key, "POST", "/v1/agents/"+legacy["id"].(string), map[string]any{"version": 1, "description": "kept"}, 200); !reflect.DeepEqual(a["harness"], map[string]any{"id": "old-engine", "version": "0.9.0"}) {
		t.Errorf("an update that does not state the harness: %s", raw)
	}
	ts.refused(key, "POST", "/v1/sessions", session(legacy["id"].(string)), 400, `the harness "old-engine" is not installed. Installed: full@2, small@1.`)

	// Anyone sees what can run; an administrator also sees what cannot, and why.
	reg.Disable(testBuild("full", "2"), "the files changed")
	listed, _ := ts.call(key, "GET", "/v1/harnesses", nil, 200)
	if got := listed["data"].([]any); len(got) != 1 || got[0].(map[string]any)["id"] != "small" || listed["problems"] != nil ||
		!reflect.DeepEqual(listed["default_harness"], map[string]any{"id": "small", "version": nil, "status": "available"}) {
		t.Errorf("a user's list: %v", listed)
	}
	resp, admin, raw := doReq(t, http.DefaultClient, "GET", st.url+"/v1/harnesses", "", "", st.admin, nil)
	full := admin["data"].([]any)[0].(map[string]any)
	if resp.StatusCode != 200 || len(admin["data"].([]any)) != 2 || full["id"] != "full" || full["status"] != "failed" || full["reason"] != "the files changed" ||
		full["default"] != true || !reflect.DeepEqual(full["capabilities"], toAny(contracts.HarnessCapabilities)) {
		t.Errorf("an administrator's list: %s", raw)
	}
	ts.refused(key, "POST", "/v1/sessions", session(onFull["id"].(string)), 400, "the harness full@2 is not available: the files changed")
	if !strings.Contains(raw, `"problems":[]`) {
		t.Errorf("an administrator sees the manifest's problems: %s", raw)
	}
}

func toAny(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}
