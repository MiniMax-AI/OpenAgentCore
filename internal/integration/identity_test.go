package integration_test

import (
	"context"
	"strings"
	"testing"
	"time"
)

// A session in a user's workspace runs on the model the administrator connected: the
// workspace has no model config of its own and never sees the upstream key.
func TestUserWorkspaceRunsOnTheInstallationModel(t *testing.T) {
	st := newTestStack(t, nil)
	ctx := context.Background()
	// The first account, with the installation's model.
	seedGroupAndEnvAgent(t, st, "grp_admin", "admin@example.com", "fake-model", "")

	u, _, err := st.builtin.CreateUser(ctx, "user@example.com", "pass123456", "grp_user")
	if err != nil {
		t.Fatal(err)
	}
	k, err := st.builtin.CreateAPIKey(ctx, "grp_user", u.UserID, "user", 0)
	if err != nil {
		t.Fatal(err)
	}
	key := k.PlainKey

	code, _, _, raw := httpJSON(t, "GET", st.srv.URL+"/v1/model_configs", key, nil, nil)
	if code != 200 || !strings.Contains(raw, `"model_alias":"fake-model"`) || strings.Contains(raw, "127.0.0.1") || strings.Contains(raw, "api_key") {
		t.Fatalf("the user's list of models: %d %s", code, raw)
	}
	code, _, _, raw = httpJSON(t, "POST", st.srv.URL+"/v1/model_configs", key, nil, map[string]any{
		"model_alias": "mine", "upstream_model": "x", "base_url": "http://127.0.0.1:1", "api_key": "sk-user-0123456789",
	})
	if code != 403 {
		t.Fatalf("a user connecting a model: want 403, got %d %s", code, raw)
	}

	_, _, env, raw := httpJSON(t, "POST", st.srv.URL+"/v1/environments", key, nil, map[string]any{"name": "env"})
	_, _, agent, agRaw := httpJSON(t, "POST", st.srv.URL+"/v1/agents", key, nil, map[string]any{
		"name": "UserAgent", "model": map[string]any{"id": "fake-model"}, "harness": map[string]any{"id": "default", "version": "1"},
	})
	if env["id"] == nil || agent["id"] == nil {
		t.Fatalf("create environment and agent: %s / %s", raw, agRaw)
	}
	code, _, sess, raw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", key, nil, map[string]any{
		"agent": agent["id"], "environment_id": env["id"],
		"initial_events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "hello"}}}},
	})
	if code != 200 {
		t.Fatalf("create session: %d %s", code, raw)
	}
	sessID := sess["id"].(string)
	evRaw := ""
	for deadline := time.Now().Add(8 * time.Second); !strings.Contains(evRaw, `"agent.message"`); time.Sleep(40 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the session got no reply: %s", evRaw)
		}
		_, _, _, evRaw = httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sessID+"/events?limit=100", key, nil, nil)
	}

	var perWorkspace int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM model_configs WHERE group_id <> 'grp_admin'`).Scan(&perWorkspace); err != nil || perWorkspace != 0 {
		t.Fatalf("model configs outside the admin workspace: %d %v", perWorkspace, err)
	}
}
