package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func TestClusterEndpoint(t *testing.T) {
	ctx := context.Background()
	db := openConsoleTestDB(t)
	es := store.NewEventStore(db, nil)
	bell := store.NewLocalDoorbell()
	agents := store.NewAgentRegistry(db, nil)
	envs := store.NewEnvironmentStore(db, nil)
	builtinAuth, err := store.NewBuiltinAuthProvider(db, []byte("test-token-secret-32-bytes-long!"), nil)
	if err != nil {
		t.Fatalf("NewBuiltinAuthProvider: %v", err)
	}
	reg := store.NewClusterRegistry(db)
	cp := &api.ControlPlane{
		Events:      es,
		Log:         store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell}),
		Doorbell:    bell,
		Agents:      agents,
		Envs:        envs,
		Sessions:    store.NewSessionMetadataStore(db, es, agents, envs, bell, nil),
		BuiltinAuth: builtinAuth,
		Auth:        builtinAuth,
		Cluster:     reg,
		DB:          db,
	}
	srv := httptest.NewServer(cp.Handler())
	defer srv.Close()
	cl := &http.Client{}

	signup := func(email string) []*http.Cookie {
		resp, _, raw := doReq(t, cl, "POST", srv.URL+"/v1/console/signup", "", "", nil, map[string]string{"email": email, "password": "password123"})
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("signup %s: %d %s", email, resp.StatusCode, raw)
		}
		return resp.Cookies()
	}
	owner, other := signup("cluster-owner@example.com"), signup("cluster-other@example.com")

	_, agObj, agRaw := doReq(t, cl, "POST", srv.URL+"/v1/agents", "", "", owner, map[string]any{"name": "cluster-agent", "model": "MiniMax-M2"})
	_, envObj, envRaw := doReq(t, cl, "POST", srv.URL+"/v1/environments", "", "", owner, map[string]any{"name": "cluster-env"})
	_, sessObj, sessRaw := doReq(t, cl, "POST", srv.URL+"/v1/sessions", "", "", owner, map[string]any{"agent": agObj["id"], "environment_id": envObj["id"]})
	sid, _ := sessObj["id"].(string)
	if sid == "" {
		t.Fatalf("create session failed: %s / %s / %s", agRaw, envRaw, sessRaw)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO work (session_id, generation, state, owner, sandbox_id, lease_until, updated_at)
		 VALUES (?, 1, 'active', 'disp-a', 'sbx_1', UNIX_TIMESTAMP() * 1000 + 60000, UNIX_TIMESTAMP() * 1000)
		 ON DUPLICATE KEY UPDATE state = 'active', owner = 'disp-a', sandbox_id = 'sbx_1', lease_until = VALUES(lease_until), updated_at = VALUES(updated_at)`,
		sid); err != nil {
		t.Fatal(err)
	}
	reg.Touch(ctx, store.ClusterRoleControlPlane, "cp-a:8080", "", "cp-a:8080")
	reg.Touch(ctx, store.ClusterRoleDispatcher, "disp-a", "", "10.0.0.7")

	get := func(path string, cookies []*http.Cookie) (int, api.ClusterResponse) {
		resp, _, raw := doReq(t, cl, "GET", srv.URL+path, "", "", cookies, nil)
		var out api.ClusterResponse
		_ = json.Unmarshal([]byte(raw), &out)
		return resp.StatusCode, out
	}

	if code, _ := get("/v1/cluster", nil); code != http.StatusUnauthorized {
		t.Fatalf("anonymous request: want 401, got %d", code)
	}
	if code, _ := get("/cma/v1/cluster", owner); code != http.StatusNotFound {
		t.Fatalf("the cluster map is not part of the CMA dialect: want 404, got %d", code)
	}

	code, got := get("/v1/cluster", owner)
	if code != http.StatusOK || got.StoreStatus != "up" || got.NowMs == 0 {
		t.Fatalf("cluster response: %d %+v", code, got)
	}
	byID := map[string]store.ClusterInstance{}
	for _, in := range got.Instances {
		byID[in.Role+"/"+in.ID] = in
	}
	if in := byID["control-plane/cp-a:8080"]; in.Status != "up" {
		t.Fatalf("control plane missing: %+v", got.Instances)
	}
	if in := byID["dispatcher/disp-a"]; in.Status != "up" || in.Load != 1 || in.Addr != "10.0.0.7" {
		t.Fatalf("dispatcher should carry one active sandbox: %+v", got.Instances)
	}
	if len(got.Sandboxes) != 1 || got.Sandboxes[0].SessionID != sid || got.Sandboxes[0].Owner != "disp-a" || got.Sandboxes[0].State != "active" {
		t.Fatalf("sandboxes of the caller's group: %+v", got.Sandboxes)
	}

	// Another group sees the same processes but none of this group's sandboxes.
	code, got = get("/v1/cluster", other)
	if code != http.StatusOK || len(got.Instances) != 2 || len(got.Sandboxes) != 0 {
		t.Fatalf("other group: %d instances=%d sandboxes=%+v", code, len(got.Instances), got.Sandboxes)
	}

	// Once operator groups are named, everyone else is refused.
	_, me, _ := doReq(t, cl, "GET", srv.URL+"/v1/console/me", "", "", owner, nil)
	ownerGroup, _ := me["current_group_id"].(string)
	if ownerGroup == "" {
		t.Fatalf("no current group in /me: %v", me)
	}
	cp.ClusterAdmins = map[string]bool{ownerGroup: true}
	if code, _ := get("/v1/cluster", owner); code != http.StatusOK {
		t.Fatalf("operator group: want 200, got %d", code)
	}
	if code, _ := get("/v1/cluster", other); code != http.StatusForbidden {
		t.Fatalf("non-operator group: want 403, got %d", code)
	}
}
