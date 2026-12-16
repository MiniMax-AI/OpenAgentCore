package api_test

import (
	"net/http"
	"strings"
	"testing"
)

// An administrator renames a workspace, changes who is in it, and deletes it once it is empty.
func TestWorkspaceRenameMembersAndDelete(t *testing.T) {
	st := newIdentityStack(t)
	groups := st.url + "/v1/console/groups/"
	admin := func(method, url string, body any) (*http.Response, map[string]any, string) {
		t.Helper()
		return doReq(t, http.DefaultClient, method, url, "", "", st.admin, body)
	}
	adminID := st.me(t, "", "", st.admin)["user"].(map[string]any)["user_id"].(string)

	// Rename.
	resp, body, raw := admin("PATCH", groups+st.userWS, map[string]any{"name": "Team Green"})
	if resp.StatusCode != 200 || body["group_id"] != st.userWS || body["group_name"] != "Team Green" {
		t.Fatalf("rename: %d %s", resp.StatusCode, raw)
	}
	if resp, body, raw := admin("GET", groups+st.userWS, nil); resp.StatusCode != 200 || body["group_name"] != "Team Green" {
		t.Errorf("read the workspace: %d %s", resp.StatusCode, raw)
	}
	if me := st.me(t, st.userKey, "", nil); me["groups"].([]any)[0].(map[string]any)["group_name"] != "Team Green" {
		t.Errorf("the workspace's own key sees the new name: %v", me["groups"])
	}
	if resp, _, _ := admin("PATCH", groups+st.userWS, map[string]any{"name": " "}); resp.StatusCode != 400 {
		t.Errorf("an empty name: want 400, got %d", resp.StatusCode)
	}
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"GET", "grp_missing", nil},
		{"PATCH", "grp_missing", map[string]any{"name": "x"}},
		{"DELETE", "grp_missing", nil},
		{"GET", "grp_missing/members", nil},
		{"POST", "grp_missing/members", map[string]any{"email": "admin@example.com", "role": "member"}},
		{"PATCH", "grp_missing/members/" + adminID, map[string]any{"role": "member"}},
		{"DELETE", "grp_missing/members/" + adminID, nil},
	} {
		if resp, _, raw := admin(c.method, groups+c.path, c.body); resp.StatusCode != 404 {
			t.Errorf("%s %s: want 404, got %d %s", c.method, c.path, resp.StatusCode, raw)
		}
	}

	// A second account joins, and its role is changed.
	resp, body, raw = doReq(t, http.DefaultClient, "POST", st.url+"/v1/console/signup", "", "", nil, map[string]any{"email": "second@example.com", "password": "password123"})
	if resp.StatusCode != 200 {
		t.Fatalf("second sign-up: %d %s", resp.StatusCode, raw)
	}
	second, secondID := resp.Cookies(), body["user"].(map[string]any)["user_id"].(string)
	members := groups + st.userWS + "/members"
	if resp, _, raw := admin("POST", members, map[string]any{"email": "second@example.com", "role": "member"}); resp.StatusCode != 200 {
		t.Fatalf("add a member: %d %s", resp.StatusCode, raw)
	}
	resp, body, raw = admin("PATCH", members+"/"+secondID, map[string]any{"role": "admin"})
	if resp.StatusCode != 200 || body["user_id"] != secondID || body["role"] != "admin" || body["email"] != "second@example.com" {
		t.Errorf("change a role: %d %s", resp.StatusCode, raw)
	}
	if me := st.me(t, "", st.userWS, second); me["role"] != "admin" {
		t.Errorf("the member's role after the change: %v", me["role"])
	}
	if resp, _, _ := admin("PATCH", members+"/"+secondID, map[string]any{"role": "boss"}); resp.StatusCode != 400 {
		t.Errorf("a role that does not exist: want 400, got %d", resp.StatusCode)
	}
	if resp, _, _ := admin("PATCH", members+"/usr_missing", map[string]any{"role": "member"}); resp.StatusCode != 404 {
		t.Errorf("a member that does not exist: want 404, got %d", resp.StatusCode)
	}

	// A workspace keeps an owner: the only one can neither step down nor leave.
	if resp, _, raw := admin("PATCH", members+"/"+adminID, map[string]any{"role": "member"}); resp.StatusCode != 409 || !strings.Contains(raw, "at least one owner") {
		t.Errorf("the only owner steps down: want 409, got %d %s", resp.StatusCode, raw)
	}
	if resp, _, _ := admin("DELETE", members+"/"+adminID, nil); resp.StatusCode != 409 {
		t.Errorf("the only owner leaves: want 409, got %d", resp.StatusCode)
	}
	if resp, _, raw := admin("PATCH", members+"/"+secondID, map[string]any{"role": "owner"}); resp.StatusCode != 200 {
		t.Fatalf("a second owner: %d %s", resp.StatusCode, raw)
	}
	if resp, _, raw := admin("DELETE", members+"/"+adminID, nil); resp.StatusCode != http.StatusNoContent || raw != "" {
		t.Errorf("remove a member: want 204 and no body, got %d %q", resp.StatusCode, raw)
	}
	resp, body, raw = admin("GET", members, nil)
	if list, _ := body["data"].([]any); resp.StatusCode != 200 || len(list) != 1 || list[0].(map[string]any)["user_id"] != secondID {
		t.Errorf("the members after the removal: %d %s", resp.StatusCode, raw)
	}

	// Membership of the admin workspace is what makes an administrator; the first account keeps its place there.
	adminMembers := groups + st.adminWS + "/members"
	if resp, _, raw := admin("POST", adminMembers, map[string]any{"email": "second@example.com", "role": "member"}); resp.StatusCode != 200 {
		t.Fatalf("add to the admin workspace: %d %s", resp.StatusCode, raw)
	}
	if me := st.me(t, "", "", second); me["is_admin"] != true {
		t.Errorf("a member of the admin workspace: %v", me)
	}
	if resp, _, raw := admin("PATCH", adminMembers+"/"+secondID, map[string]any{"role": "owner"}); resp.StatusCode != 200 {
		t.Fatalf("a second owner of the admin workspace: %d %s", resp.StatusCode, raw)
	}
	if resp, _, raw := admin("DELETE", adminMembers+"/"+adminID, nil); resp.StatusCode != 409 || !strings.Contains(raw, "first account") {
		t.Errorf("remove the first account from the admin workspace: want 409, got %d %s", resp.StatusCode, raw)
	}
	if resp, _, _ := admin("DELETE", adminMembers+"/"+secondID, nil); resp.StatusCode != http.StatusNoContent {
		t.Errorf("remove an administrator: want 204, got %d", resp.StatusCode)
	}
	if me := st.me(t, "", "", second); me["is_admin"] != false {
		t.Errorf("removed from the admin workspace and still an administrator: %v", me)
	}

	// Delete: never the admin workspace, and no workspace that still has an agent.
	if resp, _, _ := admin("DELETE", groups+st.adminWS, nil); resp.StatusCode != 409 {
		t.Errorf("delete the admin workspace: want 409, got %d", resp.StatusCode)
	}
	st.connectModel(t, "default")
	resp, body, raw = doReq(t, http.DefaultClient, "POST", st.url+"/v1/agents", st.userKey, "", nil, map[string]any{"name": "a", "model": "default"})
	if resp.StatusCode != 200 {
		t.Fatalf("create an agent in the workspace: %d %s", resp.StatusCode, raw)
	}
	agentID := body["id"].(string)
	if resp, _, raw := admin("DELETE", groups+st.userWS, nil); resp.StatusCode != 409 || !strings.Contains(raw, "1 agents") {
		t.Errorf("delete a workspace that has an agent: want 409 saying so, got %d %s", resp.StatusCode, raw)
	}
	if resp, _, raw := doReq(t, http.DefaultClient, "POST", st.url+"/v1/agents/"+agentID+"/archive", st.userKey, "", nil, nil); resp.StatusCode != 200 {
		t.Fatalf("archive the agent: %d %s", resp.StatusCode, raw)
	}
	resp, body, raw = admin("DELETE", groups+st.userWS, nil)
	if resp.StatusCode != 200 || body["id"] != st.userWS || body["type"] != "group_deleted" {
		t.Fatalf("delete the workspace: %d %s", resp.StatusCode, raw)
	}
	if resp, _, _ := admin("GET", groups+st.userWS, nil); resp.StatusCode != 404 {
		t.Errorf("the workspace after the delete: want 404, got %d", resp.StatusCode)
	}
	if resp, _, _ := doReq(t, http.DefaultClient, "GET", st.url+"/v1/agents", st.userKey, "", nil, nil); resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("the deleted workspace's key: want 401, got %d", resp.StatusCode)
	}
	resp, body, raw = admin("GET", st.url+"/v1/console/workspaces", nil)
	if rows, _ := body["data"].([]any); resp.StatusCode != 200 || strings.Contains(raw, st.userWS) || len(rows) != 2 {
		t.Errorf("the overview after the delete (the admin's and the second account's workspace remain): %d %s", resp.StatusCode, raw)
	}
	// The second account lost that workspace and keeps its own.
	if me := st.me(t, "", "", second); len(me["groups"].([]any)) != 1 {
		t.Errorf("the second account's workspaces: %v", me["groups"])
	}
}
