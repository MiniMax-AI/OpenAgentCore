package integration_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

// A connect link is how an agent gets what it needs: made by a caller with a key, used
// once by whoever holds it, with no sign-in. It takes the named values and nothing else,
// and never gives a value back.
func TestAConnectLinkTakesAnAgentsCredentialsOnce(t *testing.T) {
	ctx := context.Background()
	st := newTestStack(t, nil)
	u, _, err := st.builtin.CreateUser(ctx, "connect@example.com", "pass1234", "grp_connect")
	if err != nil {
		t.Fatal(err)
	}
	k, err := st.builtin.CreateAPIKey(ctx, "grp_connect", u.UserID, "k", 0)
	if err != nil {
		t.Fatal(err)
	}
	key, base := k.PlainKey, st.srv.URL
	connectModel(t, st, "grp_connect", "claude-sonnet-4-6")
	post := func(path string, body any) (int, map[string]any, string) {
		t.Helper()
		code, _, obj, raw := httpJSON(t, "POST", base+path, key, nil, body)
		return code, obj, raw
	}

	// An agent that names a vault it does not have, or a secret without hosts, is refused.
	for _, bad := range []map[string]any{
		{"vault_ids": []string{"vlt_missing"}},
		{"credentials": []map[string]any{{"name": "APP_SECRET", "secret": true}}},
	} {
		bad["name"], bad["model"] = "bad", "claude-sonnet-4-6"
		if code, _, raw := post("/v1/agents", bad); code != 400 {
			t.Fatalf("agent %v: %d %s", bad, code, raw)
		}
	}
	code, agent, raw := post("/v1/agents", map[string]any{"name": "plain", "model": "claude-sonnet-4-6"})
	if code != 200 {
		t.Fatalf("create agent: %d %s", code, raw)
	}
	if code, _, raw := post("/v1/agents/"+agent["id"].(string)+"/connect", nil); code != 400 || !strings.Contains(raw, "names no credentials") {
		t.Fatalf("a link for an agent that needs nothing: %d %s", code, raw)
	}

	code, agent, raw = post("/v1/agents", map[string]any{
		"name": "calendar", "model": "claude-sonnet-4-6",
		"credentials": []map[string]any{
			{"name": "APP_SECRET", "secret": true, "allowed_hosts": []string{"accounts.example.com"}},
			{"name": "APP_ID"},
		},
	})
	if code != 200 {
		t.Fatalf("create agent: %d %s", code, raw)
	}
	agentID := agent["id"].(string)
	_, env, _ := post("/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud"}})
	session := map[string]any{"agent": agentID, "environment_id": env["id"]}
	if code, _, raw := post("/v1/sessions", session); code != 400 || !strings.Contains(raw, "APP_SECRET, APP_ID") || !strings.Contains(raw, "oac agents connect") {
		t.Fatalf("a session before the credentials are there: %d %s", code, raw)
	}

	// The link: the agent gets a vault of its own, and the answer holds the token once.
	code, link, raw := post("/v1/agents/"+agentID+"/connect", nil)
	if code != 200 || link["status"] != "pending" || link["path"] != "/ma/connect/"+link["token"].(string) {
		t.Fatalf("create link: %d %s", code, raw)
	}
	token, vaultID := link["token"].(string), link["vault_id"].(string)
	_, _, got, _ := httpJSON(t, "GET", base+"/v1/agents/"+agentID, key, nil, nil)
	if ids, _ := got["vault_ids"].([]any); len(ids) != 1 || ids[0] != vaultID || got["version"].(float64) != 2 {
		t.Fatalf("the agent after the link was made: %v", got)
	}
	status := func() (string, string) {
		t.Helper()
		code, _, obj, raw := httpJSON(t, "GET", base+"/v1/agents/"+agentID+"/connect/"+link["id"].(string), key, nil, nil)
		if code != 200 || obj["token"] != nil {
			t.Fatalf("link status: %d %s", code, raw)
		}
		return obj["status"].(string), raw
	}
	if s, raw := status(); s != "pending" || strings.Contains(raw, token) {
		t.Fatalf("status before use: %s", raw)
	}

	// Whoever holds the link sees the agent's name and the names to enter. No key is sent.
	open := func(method string, body any) (int, string) {
		t.Helper()
		code, _, raw := httpJSONNoKey(t, method, base+"/v1/connect/"+token, nil, body)
		return code, raw
	}
	code, raw = open("GET", nil)
	if code != 200 || !strings.Contains(raw, `"agent_name":"calendar"`) || !strings.Contains(raw, `"name":"APP_SECRET","secret":true`) || !strings.Contains(raw, `"name":"APP_ID"`) {
		t.Fatalf("open link: %d %s", code, raw)
	}
	for _, leak := range []string{vaultID, agentID, "grp_connect"} {
		if strings.Contains(raw, leak) {
			t.Fatalf("the link's page was told %s: %s", leak, raw)
		}
	}
	// A value left out, or one the agent did not ask for, is refused and the link stays.
	if code, raw := open("POST", map[string]any{"values": map[string]string{"APP_SECRET": "s3cret-value"}}); code != 400 || !strings.Contains(raw, "APP_ID") {
		t.Fatalf("a value left out: %d %s", code, raw)
	}
	if code, raw := open("POST", map[string]any{"values": map[string]string{"APP_SECRET": "s3cret-value", "APP_ID": "cli_1", "PATH": "/x"}}); code != 400 || !strings.Contains(raw, "PATH") {
		t.Fatalf("a value nobody asked for: %d %s", code, raw)
	}
	if code, raw := open("POST", map[string]any{"values": map[string]string{"APP_SECRET": "s3cret-value", "APP_ID": "cli_1"}}); code != 200 || strings.Contains(raw, "s3cret-value") {
		t.Fatalf("use link: %d %s", code, raw)
	}
	// Used: it opens nothing and takes nothing more.
	if code, _ := open("GET", nil); code != 404 {
		t.Fatalf("a used link opened: %d", code)
	}
	if code, _ := open("POST", map[string]any{"values": map[string]string{"APP_SECRET": "again", "APP_ID": "again"}}); code != 404 {
		t.Fatalf("a used link was used again: %d", code)
	}
	if s, _ := status(); s != "used" {
		t.Fatalf("status after use: %s", s)
	}

	// The values are in the agent's vault, the secret sealed with the hosts the agent named.
	_, _, creds, raw := httpJSON(t, "GET", base+"/v1/vaults/"+vaultID+"/credentials", key, nil, nil)
	if n := len(creds["data"].([]any)); n != 2 || strings.Contains(raw, "s3cret-value") || !strings.Contains(raw, "accounts.example.com") || !strings.Contains(raw, `"value":"cli_1"`) {
		t.Fatalf("the vault after the link: %s", raw)
	}
	_, _, _, raw = httpJSON(t, "GET", base+"/v1/vaults/"+vaultID+"/audit", key, nil, nil)
	if strings.Count(raw, `"action":"connect_link"`) != 2 || strings.Count(raw, `"action":"create"`) != 2 || strings.Contains(raw, "s3cret-value") || strings.Contains(raw, token) {
		t.Fatalf("audit of the link: %s", raw)
	}
	code, sess, raw := post("/v1/sessions", session)
	if ids, _ := sess["vault_ids"].([]any); code != 200 || len(ids) != 1 || ids[0] != vaultID {
		t.Fatalf("a session of the connected agent: %d %s", code, raw)
	}
	if code, _, raw := post("/v1/agents/"+agentID+"/connect", nil); code != 400 || !strings.Contains(raw, "has every credential") {
		t.Fatalf("a link for an agent that has everything: %d %s", code, raw)
	}

	// A link that has run out is as good as none.
	if _, err := st.db.ExecContext(ctx, `UPDATE vault_credentials SET archived_at = 1 WHERE vault_id = ?`, vaultID); err != nil {
		t.Fatal(err)
	}
	code, link, raw = post("/v1/agents/"+agentID+"/connect", nil)
	if code != 200 || link["vault_id"] != vaultID {
		t.Fatalf("a second link: %d %s", code, raw)
	}
	token = link["token"].(string)
	if _, err := st.db.ExecContext(ctx, `UPDATE agent_connects SET expires_at = 1 WHERE connect_id = ?`, link["id"]); err != nil {
		t.Fatal(err)
	}
	if code, _ := open("GET", nil); code != 404 {
		t.Fatalf("an expired link opened: %d", code)
	}
	if code, _ := open("POST", map[string]any{"values": map[string]string{"APP_SECRET": "x", "APP_ID": "y"}}); code != 404 {
		t.Fatalf("an expired link was used: %d", code)
	}
	if s, _ := status(); s != "expired" {
		t.Fatalf("status of an expired link: %s", s)
	}

	// Guessing: after ten wrong links from one address the next is turned away unread.
	for i := 0; ; i++ {
		code, _, _ := httpJSONNoKey(t, http.MethodGet, base+"/v1/connect/wrong-token", nil, nil)
		if code == http.StatusTooManyRequests {
			if i < 5 || i > 10 {
				t.Fatalf("turned away after %d wrong links", i)
			}
			break
		}
		if code != 404 || i > 20 {
			t.Fatalf("wrong link %d: %d", i, code)
		}
	}
}
