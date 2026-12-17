package api_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// identityStack is a control plane with one administrator and one user workspace: the
// first account, and a workspace that account made with its first key.
type identityStack struct {
	url     string
	auth    *store.BuiltinAuthProvider
	models  *store.ModelConfigStore
	admin   []*http.Cookie // the first account's session
	adminWS string
	userWS  string
	userKey string
}

// newIdentityStack starts a control plane, with each of also applied to it first.
func newIdentityStack(t *testing.T, also ...func(*api.ControlPlane)) *identityStack {
	t.Helper()
	db := openConsoleTestDB(t)
	es := store.NewEventStore(db, nil)
	bell := store.NewLocalDoorbell()
	agents := store.NewAgentRegistry(db, nil)
	envs := store.NewEnvironmentStore(db, nil)
	auth, err := store.NewBuiltinAuthProvider(db, []byte("test-token-secret-32-bytes-long!"), nil)
	if err != nil {
		t.Fatal(err)
	}
	models, err := store.NewModelConfigStore(db, bytes.Repeat([]byte{0x7a}, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	cluster := store.NewClusterRegistry(db)
	cluster.TouchDispatcher(context.Background(), "disp-a", contracts.WorkPollScope{Provider: "docker"})
	sessions := store.NewSessionMetadataStore(db, es, agents, envs, bell, nil)
	sessions.SetModelStore(models)
	skills := store.NewSkillRegistry(db, nil)
	vaults, err := store.NewVaultStore(db, bytes.Repeat([]byte{0x7a}, 32), nil)
	if err != nil {
		t.Fatal(err)
	}
	harnesses, err := harness.NewRegistry(contracts.HarnessDeclaration{
		ID: "fake-harness", Version: "7", DriverCommand: []string{"/bin/true"}, WorkerArtifactPath: "/bin/true",
		WorkerArtifactSHA256: strings.Repeat("0", 64), SupportedProtocols: []contracts.ModelProtocol{contracts.ModelProtocolAnthropicMessages},
	})
	if err != nil {
		t.Fatal(err)
	}
	cp := &api.ControlPlane{
		Events:          es,
		Log:             store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell}),
		Doorbell:        bell,
		Agents:          agents,
		Envs:            envs,
		Harnesses:       harnesses,
		EnvBuilds:       store.NewEnvironmentBuildStore(db, nil),
		Skills:          skills,
		Vaults:          vaults,
		Templates:       store.NewTemplateStore(db, agents, skills, envs, nil),
		Sessions:        sessions,
		UsageSegments:   store.NewUsageSegmentStore(db),
		Models:          models,
		EdgeDispatchers: store.NewEdgeDispatcherStore(db),
		RPCAddr:         "127.0.0.1:8081",
		WorkerAddr:      ":8082",
		Cluster:         cluster,
		BuiltinAuth:     auth,
		Auth:            auth,
		DB:              db,
		PluginToken:     "plugin-secret",
	}
	for _, f := range also {
		f(cp)
	}
	srv := httptest.NewServer(cp.Handler())
	t.Cleanup(srv.Close)

	st := &identityStack{url: srv.URL, auth: auth, models: models}
	resp, body, raw := doReq(t, http.DefaultClient, "POST", st.url+"/v1/console/signup", "", "", nil, map[string]any{"email": "admin@example.com", "password": "password123"})
	if resp.StatusCode != 200 {
		t.Fatalf("sign-up: %d %s", resp.StatusCode, raw)
	}
	st.admin = resp.Cookies()
	st.adminWS = body["user"].(map[string]any)["group_id"].(string)
	// The account's space is named after it.
	if groups := st.me(t, "", "", st.admin)["groups"].([]any); len(groups) != 1 || groups[0].(map[string]any)["group_name"] != "admin" {
		t.Fatalf("the space of admin@example.com: %v", groups)
	}

	// "New workspace" hands back the workspace and its first key in one call.
	resp, body, raw = doReq(t, http.DefaultClient, "POST", st.url+"/v1/console/groups", "", "", st.admin, map[string]any{"name": "Team Blue", "with_key": true})
	first, _ := body["first_key"].(map[string]any)
	if resp.StatusCode != 200 || body["group_name"] != "Team Blue" || first == nil || first["group_id"] != body["group_id"] || first["name"] != "Team Blue" {
		t.Fatalf("new workspace with its first key: %d %s", resp.StatusCode, raw)
	}
	st.userWS, st.userKey = body["group_id"].(string), first["api_key"].(string)
	if !strings.HasPrefix(st.userKey, "oac_") {
		t.Fatalf("the first key is not shown: %s", raw)
	}
	return st
}

// connectModel gives the installation a model for agents to name.
func (st *identityStack) connectModel(t *testing.T, alias string) {
	t.Helper()
	if _, err := st.models.Put(context.Background(), st.adminWS, store.ModelConfigInput{
		ModelAlias: alias, ProviderType: "anthropic-messages", UpstreamModel: alias, BaseURL: "http://127.0.0.1:1",
	}); err != nil {
		t.Fatal(err)
	}
}

func (st *identityStack) me(t *testing.T, bearer, group string, cookies []*http.Cookie) map[string]any {
	t.Helper()
	resp, body, raw := doReq(t, http.DefaultClient, "GET", st.url+"/v1/console/auth/me", bearer, group, cookies, nil)
	if resp.StatusCode != 200 {
		t.Fatalf("/me: %d %s", resp.StatusCode, raw)
	}
	return body
}

// Who is an administrator: accounts of the admin workspace, wherever they have switched
// to, and that workspace's keys. Everyone else is a user.
func TestAdministratorRule(t *testing.T) {
	st := newIdentityStack(t)
	ctx := context.Background()

	if me := st.me(t, "", "", st.admin); me["is_admin"] != true || me["current_group_id"] != st.adminWS || me["admin_group_id"] != st.adminWS {
		t.Errorf("the first account in its own workspace: %v", me)
	}
	if me := st.me(t, "", st.userWS, st.admin); me["is_admin"] != true || me["current_group_id"] != st.userWS {
		t.Errorf("the administrator switched into another workspace: %v", me)
	}

	adminKey, err := st.auth.CreateAPIKey(ctx, st.adminWS, "", "ops", 0)
	if err != nil {
		t.Fatal(err)
	}
	if me := st.me(t, adminKey.PlainKey, "", nil); me["is_admin"] != true || me["user"] != nil {
		t.Errorf("a key of the admin workspace: %v", me)
	}
	if me := st.me(t, st.userKey, "", nil); me["is_admin"] != false || me["current_group_id"] != st.userWS || me["admin_group_id"] != nil {
		t.Errorf("a key of another workspace: %v", me)
	}

	// A second account has its own workspace and is a user, until it joins the admin workspace.
	resp, body, raw := doReq(t, http.DefaultClient, "POST", st.url+"/v1/console/signup", "", "", nil, map[string]any{"email": "second@example.com", "password": "password123"})
	if resp.StatusCode != 200 {
		t.Fatalf("second sign-up: %d %s", resp.StatusCode, raw)
	}
	second, secondWS := resp.Cookies(), body["user"].(map[string]any)["group_id"].(string)
	if me := st.me(t, "", "", second); me["is_admin"] != false {
		t.Errorf("a second account: %v", me)
	}
	if resp, _, _ := doReq(t, http.DefaultClient, "GET", st.url+"/v1/console/auth/me", "", st.userWS, second, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a user entering a workspace that is not theirs: want 403, got %d", resp.StatusCode)
	}
	// The administrator can enter a workspace they are not a member of, but not one that does not exist.
	if me := st.me(t, "", secondWS, st.admin); me["is_admin"] != true || me["current_group_id"] != secondWS {
		t.Errorf("the administrator in a workspace they are not a member of: %v", me)
	} else if groups := me["groups"].([]any); groups[len(groups)-1].(map[string]any)["group_id"] != secondWS {
		t.Errorf("the workspace the administrator is in is missing from their list: %v", groups)
	}
	if resp, _, _ := doReq(t, http.DefaultClient, "GET", st.url+"/v1/console/auth/me", "", "grp_missing", st.admin, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a workspace that does not exist: want 403, got %d", resp.StatusCode)
	}
	if resp, _, raw := doReq(t, http.DefaultClient, "POST", st.url+"/v1/console/groups/"+st.adminWS+"/members", "", "", st.admin, map[string]any{"email": "second@example.com", "role": "member"}); resp.StatusCode != 200 {
		t.Fatalf("add a member to the admin workspace: %d %s", resp.StatusCode, raw)
	}
	if me := st.me(t, "", secondWS, second); me["is_admin"] != true {
		t.Errorf("a member of the admin workspace, in their own workspace: %v", me)
	}

	// Without accounts there is no admin workspace: a static key keeps the access it had.
	p, vErr := store.NewStaticKeyAuthProvider(map[string]contracts.AuthPrincipal{"k": {GroupID: "g", SubjectID: "s"}}).Verify(ctx, "k", "")
	if vErr != nil || !p.Admin {
		t.Errorf("a static key: %+v %v", p, vErr)
	}
}

// Every administrator-only route refuses a user and tells them whom to ask.
func TestAdministratorOnlyRoutes(t *testing.T) {
	st := newIdentityStack(t)
	model := map[string]any{"model_alias": "m", "upstream_model": "up", "base_url": "https://llm.example.com", "api_key": "sk-secret-0123456789"}
	if resp, _, raw := doReq(t, http.DefaultClient, "POST", st.url+"/v1/model_configs", "", "", st.admin, model); resp.StatusCode != 200 {
		t.Fatalf("connect a model: %d %s", resp.StatusCode, raw)
	}
	_, edge, raw := doReq(t, http.DefaultClient, "POST", st.url+"/v1/edge_dispatchers", "", "", st.admin, map[string]any{"name": "edge-1"})
	edgeID, _ := edge["id"].(string)
	if edgeID == "" {
		t.Fatalf("create an edge dispatcher: %s", raw)
	}
	_, key, raw := doReq(t, http.DefaultClient, "POST", st.url+"/v1/console/api_keys", "", "", st.admin, map[string]any{"name": "k"})
	keyID, _ := key["key_id"].(string)
	if keyID == "" {
		t.Fatalf("create a key: %s", raw)
	}

	userWS := "/v1/console/groups/" + st.userWS
	adminID := st.me(t, "", "", st.admin)["user"].(map[string]any)["user_id"].(string)

	routes := []struct {
		method, path string
		body         any
	}{
		{"GET", "/v1/cluster", nil},
		{"GET", "/v1/edge_dispatchers", nil},
		{"POST", "/v1/edge_dispatchers", map[string]any{"name": "edge-2"}},
		{"GET", "/v1/edge_dispatchers/" + edgeID, nil},
		{"DELETE", "/v1/edge_dispatchers/" + edgeID, nil},
		{"POST", "/v1/model_configs", model},
		{"POST", "/v1/model_configs/m", map[string]any{"enabled": true}},
		{"PUT", "/v1/model_configs/m", map[string]any{"enabled": true}},
		{"PATCH", "/v1/model_configs/m", map[string]any{"enabled": true}},
		{"DELETE", "/v1/model_configs/m", nil},
		{"GET", "/v1/console/workspaces", nil},
		{"POST", "/v1/console/groups", map[string]any{"name": "Another"}},
		{"GET", userWS, nil},
		{"PATCH", userWS, map[string]any{"name": "Team Teal"}},
		{"GET", userWS + "/members", nil},
		{"POST", userWS + "/members", map[string]any{"email": "admin@example.com", "role": "member"}},
		{"PATCH", userWS + "/members/" + adminID, map[string]any{"role": "owner"}},
		{"DELETE", userWS + "/members/" + adminID, nil},
		{"GET", "/v1/console/api_keys", nil},
		{"POST", "/v1/console/api_keys", map[string]any{"name": "more"}},
		{"DELETE", "/v1/console/api_keys/" + keyID, nil},
		{"DELETE", userWS, nil},
	}
	// A user first, so that nothing the administrator deletes below is missing yet.
	for _, rt := range routes {
		resp, _, raw := doReq(t, http.DefaultClient, rt.method, st.url+rt.path, st.userKey, "", nil, rt.body)
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(raw, "Ask the administrator of this installation") {
			t.Errorf("a user on %s %s: want 403 naming the administrator, got %d %s", rt.method, rt.path, resp.StatusCode, raw)
		}
	}
	for _, rt := range routes {
		resp, _, raw := doReq(t, http.DefaultClient, rt.method, st.url+rt.path, "", "", st.admin, rt.body)
		// Adding a member who is already one is a conflict, and so is removing a workspace's
		// only owner; the routes themselves are open.
		if resp.StatusCode != 200 && resp.StatusCode != http.StatusConflict {
			t.Errorf("the administrator on %s %s: %d %s", rt.method, rt.path, resp.StatusCode, raw)
		}
	}

	// A key cannot hand out access, also when it is an administrator's.
	adminKey, err := st.auth.CreateAPIKey(context.Background(), st.adminWS, "", "ops", 0)
	if err != nil {
		t.Fatal(err)
	}
	if resp, _, _ := doReq(t, http.DefaultClient, "GET", st.url+"/v1/cluster", adminKey.PlainKey, "", nil, nil); resp.StatusCode != 200 {
		t.Errorf("an administrator key on the cluster: %d", resp.StatusCode)
	}
	for _, rt := range routes {
		if !strings.HasPrefix(rt.path, "/v1/console/groups") && !strings.HasPrefix(rt.path, "/v1/console/api_keys") {
			continue
		}
		resp, _, raw := doReq(t, http.DefaultClient, rt.method, st.url+rt.path, adminKey.PlainKey, "", nil, rt.body)
		if resp.StatusCode != http.StatusForbidden || !strings.Contains(raw, "administrator account") {
			t.Errorf("an administrator key on %s %s: want 403 asking for an account, got %d %s", rt.method, rt.path, resp.StatusCode, raw)
		}
	}
}

// The list of edge dispatchers carries the addresses this server's two RPC listeners are
// bound to, which is what the Console builds a dispatcher's command from.
func TestEdgeDispatcherListNamesTheListeners(t *testing.T) {
	st := newIdentityStack(t)
	resp, body, raw := doReq(t, http.DefaultClient, "GET", st.url+"/v1/edge_dispatchers", "", "", st.admin, nil)
	if resp.StatusCode != 200 || body["rpc_addr"] != "127.0.0.1:8081" || body["worker_addr"] != ":8082" {
		t.Fatalf("the administrator's list: %d %s", resp.StatusCode, raw)
	}
	if _, _, raw := doReq(t, http.DefaultClient, "GET", st.url+"/v1/edge_dispatchers", st.userKey, "", nil, nil); strings.Contains(raw, "8081") {
		t.Fatalf("a user is told where the internal RPC listens: %s", raw)
	}
}

// Models belong to the installation: one list for every workspace, written by administrators.
func TestModelsAreInstallationWide(t *testing.T) {
	st := newIdentityStack(t)
	ctx := context.Background()
	post := func(group string, body map[string]any) {
		t.Helper()
		if resp, _, raw := doReq(t, http.DefaultClient, "POST", st.url+"/v1/model_configs", "", group, st.admin, body); resp.StatusCode != 200 {
			t.Fatalf("connect a model: %d %s", resp.StatusCode, raw)
		}
	}
	post("", map[string]any{"model_alias": "default", "provider_type": "anthropic-messages", "upstream_model": "up-1", "base_url": "https://llm.example.com", "api_key": "sk-secret-0123456789"})
	// Switched into another workspace, the administrator still writes the installation's models.
	post(st.userWS, map[string]any{"model_alias": "second", "provider_type": "openai-completions", "upstream_model": "up-2", "base_url": "https://other.example.com/v1", "api_key": "sk-secret-abcdefghij"})
	post("", map[string]any{"model_alias": "off", "upstream_model": "up-3", "base_url": "https://llm.example.com", "api_key": "sk-secret-0123456789", "enabled": false})

	resp, body, raw := doReq(t, http.DefaultClient, "GET", st.url+"/v1/model_configs", st.userKey, "", nil, nil)
	list, _ := body["data"].([]any)
	if resp.StatusCode != 200 || len(list) != 2 {
		t.Fatalf("a user lists the models that can be used: %d %s", resp.StatusCode, raw)
	}
	for _, item := range list {
		fields := []string{}
		for k := range item.(map[string]any) {
			fields = append(fields, k)
		}
		sort.Strings(fields)
		if strings.Join(fields, ",") != "info,model_alias,provider_type,upstream_model" {
			t.Errorf("a user sees more of a model than its name and its record: %v", item)
		}
	}
	if strings.Contains(raw, "example.com") || strings.Contains(raw, "sk-") || strings.Contains(raw, "...") {
		t.Errorf("the address or the key reached a user: %s", raw)
	}
	if resp, body, raw := doReq(t, http.DefaultClient, "GET", st.url+"/v1/model_configs/second", st.userKey, "", nil, nil); resp.StatusCode != 200 || body["upstream_model"] != "up-2" || len(body) != 4 {
		t.Errorf("a user reads one model: %d %s", resp.StatusCode, raw)
	}
	if resp, _, _ := doReq(t, http.DefaultClient, "GET", st.url+"/v1/model_configs/off", st.userKey, "", nil, nil); resp.StatusCode != http.StatusNotFound {
		t.Errorf("a user reads a disabled model: want 404, got %d", resp.StatusCode)
	}

	// The administrator sees everything but the key, from whichever workspace.
	for _, group := range []string{"", st.userWS} {
		resp, body, raw := doReq(t, http.DefaultClient, "GET", st.url+"/v1/model_configs", "", group, st.admin, nil)
		if list, _ := body["data"].([]any); resp.StatusCode != 200 || len(list) != 3 || !strings.Contains(raw, "https://other.example.com/v1") || strings.Contains(raw, "sk-secret") {
			t.Errorf("the administrator lists models from %q: %d %s", group, resp.StatusCode, raw)
		}
	}

	// An agent names a model that can be used. One that is not connected and one that is
	// switched off are refused in the same words when the agent is written, not at its
	// first turn.
	resp, agent, raw := doReq(t, http.DefaultClient, "POST", st.url+"/v1/agents", st.userKey, "", nil, map[string]any{"name": "a", "model": "second"})
	if resp.StatusCode != 200 {
		t.Fatalf("an agent on a connected model: %d %s", resp.StatusCode, raw)
	}
	for _, model := range []string{"missing", "off"} {
		want := fmt.Sprintf("model %q is not connected, or is switched off", model)
		for what, path := range map[string]string{"create": "/v1/agents", "update": "/v1/agents/" + agent["id"].(string)} {
			resp, body, raw := doReq(t, http.DefaultClient, "POST", st.url+path, st.userKey, "", nil, map[string]any{"name": "a", "model": map[string]any{"id": model}})
			if failure, _ := body["error"].(map[string]any); resp.StatusCode != 400 || failure["message"] != want {
				t.Errorf("%s with model %s: %d %s", what, model, resp.StatusCode, raw)
			}
		}
	}

	// A session of any workspace runs on the installation's model.
	cfg, err := st.models.ResolveDriverLLMConfig(ctx, st.userWS, "second")
	if err != nil || cfg.Model != "up-2" || cfg.APIKey != "sk-secret-abcdefghij" || cfg.BaseURL != "https://other.example.com/v1" {
		t.Errorf("a user workspace resolves the installation's model: %+v %v", cfg, err)
	}
	if _, err := st.models.ResolveDriverLLMConfig(ctx, st.userWS, "off"); err == nil {
		t.Error("a disabled model was resolved")
	}
}

// The Console starts with a workspace's API key as it does with an account.
func TestConsoleSignInWithKey(t *testing.T) {
	st := newIdentityStack(t)
	boot := func(cookies []*http.Cookie) map[string]any {
		_, body, _ := doReq(t, http.DefaultClient, "GET", st.url+"/v1/console/bootstrap", "", "", cookies, nil)
		return body
	}

	resp, _, raw := doReq(t, http.DefaultClient, "POST", st.url+"/v1/console/auth/login", "", "", nil, map[string]any{"api_key": "oac_not-a-key"})
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(raw, "Invalid API key") || len(resp.Cookies()) != 0 {
		t.Fatalf("a wrong key: %d %s", resp.StatusCode, raw)
	}
	resp, body, raw := doReq(t, http.DefaultClient, "POST", st.url+"/v1/console/auth/login", "", "", nil, map[string]any{"api_key": " " + st.userKey + "\n"})
	cookies := resp.Cookies()
	if resp.StatusCode != 200 || body["group_id"] != st.userWS || len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].MaxAge != 0 {
		t.Fatalf("sign in with a key: %d %s %+v", resp.StatusCode, raw, cookies)
	}
	if strings.Contains(raw, st.userKey) {
		t.Errorf("the key is echoed back: %s", raw)
	}

	if boot(cookies)["authenticated"] != true {
		t.Error("the Console is not told it is signed in")
	}
	// A workspace id left in the browser by an earlier sign-in does not lock a key out.
	me := st.me(t, "", "grp_stale", cookies)
	groups, _ := me["groups"].([]any)
	if me["is_admin"] != false || me["current_group_id"] != st.userWS || me["user"] != nil || len(groups) != 1 || groups[0].(map[string]any)["group_name"] != "Team Blue" {
		t.Errorf("who am I, with a key: %v", me)
	}
	if resp, body, _ := doReq(t, http.DefaultClient, "GET", st.url+"/v1/console/sandbox", "", "", cookies, nil); resp.StatusCode != 200 || body["online"] != true || body["provider"] != "docker" {
		t.Errorf("which sandbox the installation runs: %d %v", resp.StatusCode, body)
	}
	// Of the Console's own routes a plugin gets this one and no other.
	for path, want := range map[string]int{"/v1/console/sandbox": 200, "/v1/console/auth/me": 401} {
		req, _ := http.NewRequest("GET", st.url+path, nil)
		req.Header.Set("X-OAC-Plugin-Token", "plugin-secret")
		req.Header.Set("X-OAC-Group-Id", st.userWS)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != want || (want == 200 && !strings.Contains(string(raw), `"online":true`)) {
			t.Errorf("%s as a plugin: %d %s", path, resp.StatusCode, raw)
		}
	}
	st.connectModel(t, "default")
	if resp, _, raw := doReq(t, http.DefaultClient, "POST", st.url+"/v1/agents", "", "", cookies, map[string]any{"name": "a", "model": "default"}); resp.StatusCode != 200 {
		t.Errorf("a user creates an agent from the Console: %d %s", resp.StatusCode, raw)
	}
	if resp, _, _ := doReq(t, http.DefaultClient, "GET", st.url+"/v1/cluster", "", "", cookies, nil); resp.StatusCode != http.StatusForbidden {
		t.Errorf("a user's Console on the cluster: want 403, got %d", resp.StatusCode)
	}

	// The administrator sees the workspace's size, not its content.
	resp, body, raw = doReq(t, http.DefaultClient, "GET", st.url+"/v1/console/workspaces", "", "", st.admin, nil)
	rows, _ := body["data"].([]any)
	if resp.StatusCode != 200 || len(rows) != 2 || rows[0].(map[string]any)["group_id"] != st.adminWS {
		t.Fatalf("workspaces: %d %s", resp.StatusCode, raw)
	}
	if row := rows[1].(map[string]any); row["group_id"] != st.userWS || row["group_name"] != "Team Blue" || row["agents"] != float64(1) || row["sessions"] != float64(0) || row["created_at"] == float64(0) {
		t.Errorf("the user workspace in the overview: %v", row)
	}

	// Signing out makes the browser forget the key; the key itself stays valid.
	resp, _, raw = doReq(t, http.DefaultClient, "POST", st.url+"/v1/console/auth/logout", "", "", cookies, nil)
	if gone := resp.Cookies(); resp.StatusCode != http.StatusNoContent || raw != "" || len(gone) != 1 || gone[0].Value != "" || gone[0].MaxAge >= 0 {
		t.Errorf("sign out: %d %+v", resp.StatusCode, resp.Cookies())
	}
	if me := st.me(t, st.userKey, "", nil); me["current_group_id"] != st.userWS {
		t.Errorf("the key after signing out: %v", me)
	}
}
