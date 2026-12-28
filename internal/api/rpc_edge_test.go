package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/dispatcher"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func TestRPCEdgeAuthAndStrictTenantSelfHostedIsolation(t *testing.T) {
	ctx := context.Background()
	db := openConsoleTestDB(t)
	es := store.NewEventStore(db, nil)
	bell := store.NewLocalDoorbell()
	previews := store.NewMemoryPreviewChannel()
	sl := store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell})
	agents := store.NewAgentRegistry(db, nil)
	skills := store.NewSkillRegistry(db, nil)
	envs := store.NewEnvironmentStore(db, nil)
	memStore := store.NewMemoryStore(db, nil)
	sessions := store.NewSessionMetadataStore(db, es, agents, envs, bell, nil)
	sessions.SetHarnessResolver(anyHarness)
	sessions.SetMemoryStore(memStore)
	idem := store.NewIdempotencyStore(db, nil)
	rq := store.NewRunQueue(db, es, bell, store.RunQueueOptions{})
	wq := store.NewWorkQueue(db, es, sl, bell, store.WorkQueueOptions{
		WorkSecret: []byte("0123456789abcdef0123456789abcdef"),
		MasterKey:  []byte("fedcba9876543210fedcba9876543210"),
	})
	edg := store.NewEdgeDispatcherStore(db)
	builtin, err := store.NewBuiltinAuthProvider(db, []byte("test-secret-32-bytes-minimum-len!"), nil)
	if err != nil {
		t.Fatal(err)
	}
	uA, _, err := builtin.CreateUser(ctx, "edge-a@example.com", "pass1234", "grp_a")
	if err != nil {
		t.Fatal(err)
	}
	uB, _, err := builtin.CreateUser(ctx, "edge-b@example.com", "pass1234", "grp_b")
	if err != nil {
		t.Fatal(err)
	}
	kA, err := builtin.CreateAPIKey(ctx, "grp_a", uA.UserID, "key-a", 0)
	if err != nil {
		t.Fatal(err)
	}
	kB, err := builtin.CreateAPIKey(ctx, "grp_b", uB.UserID, "key-b", 0)
	if err != nil {
		t.Fatal(err)
	}

	cp := &api.ControlPlane{
		DB:              db,
		Events:          es,
		Log:             sl,
		Doorbell:        bell,
		Previews:        previews,
		Agents:          agents,
		Skills:          skills,
		Memory:          memStore,
		Envs:            envs,
		Sessions:        sessions,
		WorkQueue:       wq,
		EdgeDispatchers: edg,
		Idempotency:     idem,
		BuiltinAuth:     builtin,
		Auth:            builtin,
		InternalKey:     []byte("internal-secret-xyz"),
	}
	cpSrv := httptest.NewServer(cp.Handler())
	defer cpSrv.Close()

	createEnv := func(key, name, envType string) string {
		code, obj, raw := memJSONReq(t, "POST", cpSrv.URL+"/v1/environments?beta=true", key, map[string]any{
			"name":   name,
			"config": map[string]any{"type": envType},
		})
		if code != http.StatusOK {
			t.Fatalf("create env (%s/%s): %d %s", name, envType, code, raw)
		}
		return obj["id"].(string)
	}
	createAgent := func(key, name string) string {
		code, obj, raw := memJSONReq(t, "POST", cpSrv.URL+"/v1/agents?beta=true", key, map[string]any{
			"name":  name,
			"model": "claude-sonnet-4-5",
		})
		if code != http.StatusOK {
			t.Fatalf("create agent (%s): %d %s", name, code, raw)
		}
		return obj["id"].(string)
	}
	createSess := func(key, agentID, envID string) string {
		code, obj, raw := memJSONReq(t, "POST", cpSrv.URL+"/v1/sessions?beta=true", key, map[string]any{
			"agent":          agentID,
			"environment_id": envID,
		})
		if code != http.StatusOK {
			t.Fatalf("create session: %d %s", code, raw)
		}
		sid := obj["id"].(string)
		ref := contracts.ThreadRef{SessionID: sid, ThreadID: "main"}
		if _, err := sl.Bind(ref, nil).RequestTool(ctx, contracts.NewEvent{
			Type: "agent.tool_use",
			Body: contracts.RawJSON(`{"tool_use_id":"tu_` + sid + `","name":"bash","tool_name":"bash","input":{"command":"echo hi"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
		}); err != nil {
			t.Fatalf("RequestTool (%s): %v", sid, err)
		}
		return sid
	}

	envASelf := createEnv(kA.PlainKey, "vpc-a", "self_hosted")
	envACloud := createEnv(kA.PlainKey, "cloud-a", "cloud")
	envBSelf := createEnv(kB.PlainKey, "vpc-b", "self_hosted")
	agA := createAgent(kA.PlainKey, "ag-a")
	agB := createAgent(kB.PlainKey, "ag-b")

	sessASelf := createSess(kA.PlainKey, agA, envASelf)
	sessACloud := createSess(kA.PlainKey, agA, envACloud)
	sessBSelf := createSess(kB.PlainKey, agB, envBSelf)

	code, stObj, stRaw := memJSONReq(t, "POST", cpSrv.URL+"/v1/memory_stores?beta=true", kA.PlainKey, map[string]any{"name": "mem-a"})
	if code != http.StatusOK {
		t.Fatalf("create memory_store: %d %s", code, stRaw)
	}
	storeID := stObj["id"].(string)
	code, roObj, roRaw := memJSONReq(t, "POST", cpSrv.URL+"/v1/memory_stores?beta=true", kA.PlainKey, map[string]any{"name": "mem-ro"})
	if code != http.StatusOK {
		t.Fatalf("create read_only memory_store: %d %s", code, roRaw)
	}
	roStoreID := roObj["id"].(string)
	code, _, unmountedRaw := memJSONReq(t, "POST", cpSrv.URL+"/v1/memory_stores?beta=true", kA.PlainKey, map[string]any{"name": "mem-unmounted"})
	if code != http.StatusOK {
		t.Fatalf("create unmounted memory_store: %s", unmountedRaw)
	}
	var unmountedObj map[string]any
	_ = json.Unmarshal([]byte(unmountedRaw), &unmountedObj)
	unmountedStoreID := unmountedObj["id"].(string)
	code, _, attachRaw := memJSONReq(t, "POST", cpSrv.URL+"/v1/sessions/"+sessASelf+"/resources", kA.PlainKey, map[string]any{
		"type":            "memory_store",
		"memory_store_id": storeID,
		"access":          "read_write",
	})
	if code != http.StatusOK {
		t.Fatalf("attach rw memory store: %d %s", code, attachRaw)
	}
	code, _, attachRORaw := memJSONReq(t, "POST", cpSrv.URL+"/v1/sessions/"+sessASelf+"/resources", kA.PlainKey, map[string]any{
		"type":            "memory_store",
		"memory_store_id": roStoreID,
		"access":          "read_only",
	})
	if code != http.StatusOK {
		t.Fatalf("attach ro memory store: %d %s", code, attachRORaw)
	}

	code, dispObj, dispRaw := memJSONReq(t, "POST", cpSrv.URL+"/v1/edge_dispatchers", kA.PlainKey, map[string]any{"name": "edge-a"})
	if code != http.StatusOK {
		t.Fatalf("create edge_dispatcher: %d %s", code, dispRaw)
	}
	edgeToken := dispObj["token"].(string)
	edgeID := dispObj["id"].(string)

	rpcSrv := api.NewRPCServer(db, es, sl, bell, previews, agents, skills, rq, []byte("0123456789abcdef0123456789abcdef"))
	rpcSrv.WorkQueue = wq
	rpcSrv.EdgeDispatchers = edg
	rpcSrv.Memory = memStore
	rpcSrv.InternalKey = "internal-secret-xyz"

	ts := httptest.NewServer(rpcSrv)
	defer ts.Close()

	// 1. Edge token cannot call non-edge RPC methods (e.g. agents.getAgent).
	edgeRWQ := dispatcher.NewRemoteWorkQueue(ts.URL, edgeToken, ts.Client())
	resBody, status := mustPostRPC(t, ts.URL, edgeToken, `{"jsonrpc":"2.0","id":1,"method":"agents.getAgent","params":[{"id":"`+agA+`","version":1}]}`)
	if status != http.StatusOK || !strings.Contains(resBody, "PermissionError") {
		t.Fatalf("expected PermissionError for forbidden non-edge method, status=%d body=%s", status, resBody)
	}

	// 2. Edge token polling returns ONLY sessASelf even when spoofing scope, NEVER sessACloud or sessBSelf.
	item, err := edgeRWQ.Poll(ctx, "edge-owner-a", 100, 5000, 1000)
	if err != nil || item == nil {
		t.Fatalf("edge Poll failed: item=%+v err=%v", item, err)
	}
	if item.SessionID != sessASelf {
		t.Fatalf("edge polled wrong session %q (want %q; cloud=%q, b=%q)", item.SessionID, sessASelf, sessACloud, sessBSelf)
	}
	item2, err := edgeRWQ.PollScoped(ctx, "edge-owner-a", 50, 5000, 1000, contracts.WorkPollScope{
		GroupID:         "grp_b",
		EnvironmentType: "cloud",
	})
	if err != nil {
		t.Fatalf("second edge PollScoped err: %v", err)
	}
	if item2 != nil {
		t.Fatalf("edge dispatcher must not receive cloud or grp_b work, got %+v", item2)
	}

	// 3. Edge token can Ack, ReportDegradedRebuild, SyncFromSession, Inspect, Stop on its own self_hosted session.
	if err := edgeRWQ.Ack(ctx, item.WorkID, "edge-owner-a"); err != nil {
		t.Fatalf("edge Ack: %v", err)
	}
	if err := edgeRWQ.ReportDegradedRebuild(ctx, sessASelf, item.Generation, "rebuilt"); err != nil {
		t.Fatalf("edge ReportDegradedRebuild: %v", err)
	}
	if res, err := edgeRWQ.SyncFromSession(ctx, contracts.MemorySync{GroupID: "grp_a", SessionID: sessASelf, StoreID: storeID, Files: map[string]string{"/notes.md": "edge sync"}}); err != nil || res.Base["/notes.md"] == "" {
		t.Fatalf("edge SyncFromSession: res=%+v err=%v", res, err)
	}
	if ins, err := edgeRWQ.Inspect(ctx, []string{sessASelf, "sess_nonexistent_orphan"}); err != nil || len(ins) != 1 {
		t.Fatalf("edge Inspect: ins=%+v err=%v", ins, err)
	}
	if secs, err := edgeRWQ.SandboxSecrets(ctx, sessASelf, item.Generation); err != nil || len(secs) != 0 {
		t.Fatalf("edge SandboxSecrets: secs=%+v err=%v", secs, err)
	}
	if _, err := edgeRWQ.Stop(ctx, item.WorkID, item.Secret); err != nil {
		t.Fatalf("edge Stop: %v", err)
	}
	if _, err := edgeRWQ.SandboxSecrets(ctx, sessASelf, item.Generation); err == nil {
		t.Fatal("edge SandboxSecrets after Stop: a stopped work item was given secrets")
	}

	// 4. Cross-tenant & cloud session operations MUST be denied for edge token A.
	for _, blocked := range []struct {
		name   string
		method string
		params any
	}{
		{"inspect-cloud", "queue.inspect", []any{[]string{sessACloud}}},
		{"inspect-other-group", "queue.inspect", []any{[]string{sessBSelf}}},
		{"ack-cloud", "queue.ack", []any{store.WorkID(sessACloud, 1), "edge-owner-a"}},
		{"ack-other-group", "queue.ack", []any{store.WorkID(sessBSelf, 1), "edge-owner-a"}},
		{"rebuild-other-group", "work.reportDegradedRebuild", []any{map[string]any{"session_id": sessBSelf, "generation": 1, "detail": "x"}}},
		{"sync-other-group", "memory.sync", []any{map[string]any{"group_id": "grp_b", "session_id": sessBSelf, "store_id": storeID, "files": map[string]string{}}}},
		{"sync-unmounted-same-group", "memory.sync", []any{map[string]any{"group_id": "grp_a", "session_id": sessASelf, "store_id": unmountedStoreID, "files": map[string]string{"/p.md": "x"}}}},
		{"sync-readonly-same-group", "memory.sync", []any{map[string]any{"group_id": "grp_a", "session_id": sessASelf, "store_id": roStoreID, "files": map[string]string{"/p.md": "x"}}}},
		{"stop-cloud", "queue.stop", []any{store.WorkID(sessACloud, 1), "tok"}},
		{"stop-other-group", "queue.stop", []any{store.WorkID(sessBSelf, 1), "tok"}},
		{"secrets-cloud", "queue.secrets", []any{sessACloud, 1}},
		{"secrets-other-group", "queue.secrets", []any{sessBSelf, 1}},
		{"confirm-del-cloud", "queue.confirmDeleted", []any{sessACloud}},
		{"confirm-del-other-group", "queue.confirmDeleted", []any{sessBSelf}},
	} {
		rawParams, _ := json.Marshal(blocked.params)
		body, st := mustPostRPC(t, ts.URL, edgeToken, `{"jsonrpc":"2.0","id":1,"method":"`+blocked.method+`","params":`+string(rawParams)+`}`)
		if st != http.StatusOK || !strings.Contains(body, "PermissionError") {
			t.Fatalf("%s: expected PermissionError, got status=%d body=%s", blocked.name, st, body)
		}
	}

	// GET /v1/work/{id}/state isolation check
	reqBlocked, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/work/"+sessBSelf+"/state", nil)
	reqBlocked.Header.Set("Authorization", "Bearer "+edgeToken)
	respBlocked, err := ts.Client().Do(reqBlocked)
	if err != nil {
		t.Fatal(err)
	}
	respBlocked.Body.Close()
	if respBlocked.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /state for grp_b with edgeA expected 403, got %d", respBlocked.StatusCode)
	}
	for _, sidCheck := range []string{sessACloud, "sess_nonexistent_edge"} {
		reqC, _ := http.NewRequest(http.MethodGet, ts.URL+"/v1/work/"+sidCheck+"/state", nil)
		reqC.Header.Set("Authorization", "Bearer "+edgeToken)
		respC, err := ts.Client().Do(reqC)
		if err != nil {
			t.Fatal(err)
		}
		respC.Body.Close()
		if respC.StatusCode != http.StatusForbidden {
			t.Fatalf("GET /state for %s with edgeA expected 403, got %d", sidCheck, respC.StatusCode)
		}
	}
	reqSpecMissing, _ := http.NewRequest(http.MethodGet, cpSrv.URL+"/v1/work/sess_nonexistent_edge/sandbox-spec", nil)
	reqSpecMissing.Header.Set("Authorization", "Bearer "+edgeToken)
	respSpecMissing, err := cpSrv.Client().Do(reqSpecMissing)
	if err != nil {
		t.Fatal(err)
	}
	respSpecMissing.Body.Close()
	if respSpecMissing.StatusCode != http.StatusForbidden {
		t.Fatalf("GET /sandbox-spec for unknown session with edgeA expected 403, got %d", respSpecMissing.StatusCode)
	}

	// 5. Internal key still accesses cloud / grp_b cleanly.
	intRWQ := dispatcher.NewRemoteWorkQueue(ts.URL, "internal-secret-xyz", ts.Client())
	if ins, err := intRWQ.Inspect(ctx, []string{sessACloud, sessBSelf}); err != nil || len(ins) != 2 {
		t.Fatalf("internal Inspect expected 2 items, got %+v err=%v", ins, err)
	}

	// 6. Revoking edge token immediately locks it out with 403.
	code, _, revRaw := memJSONReq(t, "DELETE", cpSrv.URL+"/v1/edge_dispatchers/"+edgeID, kA.PlainKey, nil)
	if code != http.StatusOK {
		t.Fatalf("revoke edge_dispatcher: %d %s", code, revRaw)
	}
	_, revStatus := mustPostRPC(t, ts.URL, edgeToken, `{"jsonrpc":"2.0","id":1,"method":"queue.inspect","params":[["`+sessASelf+`"]]}`)
	if revStatus != http.StatusForbidden {
		t.Fatalf("expected HTTP 403 after edge token revocation, got %d", revStatus)
	}
}

func httpPostRaw(url, token, payload string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(payload))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	return http.DefaultClient.Do(req)
}

func mustPostRPC(t *testing.T, url, token, payload string) (string, int) {
	t.Helper()
	resp, err := httpPostRaw(url, token, payload)
	if err != nil {
		t.Fatalf("post rpc: %v", err)
	}
	defer resp.Body.Close()
	var buf strings.Builder
	b := make([]byte, 4096)
	for {
		n, rErr := resp.Body.Read(b)
		if n > 0 {
			buf.Write(b[:n])
		}
		if rErr != nil {
			break
		}
	}
	return buf.String(), resp.StatusCode
}
