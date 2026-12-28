package integration_test

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/MiniMax-AI/OpenAgentCore/internal/testmysql"
	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/policy"
	"github.com/MiniMax-AI/OpenAgentCore/internal/webhooks"
	"github.com/MiniMax-AI/OpenAgentCore/internal/runner"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

var fakeHarnessBinPath string

func TestMain(m *testing.M) {
	if prebuilt := strings.TrimSpace(os.Getenv("OAC_FAKE_HARNESS_BIN")); prebuilt != "" {
		fakeHarnessBinPath = prebuilt
		os.Exit(m.Run())
	}
	tmpDir, err := os.MkdirTemp("", "oac-fake-harness-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "mktemp: %v\n", err)
		os.Exit(1)
	}
	defer os.RemoveAll(tmpDir)

	fakeHarnessBinPath = filepath.Join(tmpDir, "fake-harness")
	goBin := filepath.Join(runtime.GOROOT(), "bin", "go")
	cmd := exec.Command(goBin, "build", "-o", fakeHarnessBinPath, "../../cmd/fake-harness")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build fake-harness failed: %v\n%s\n", err, string(out))
		os.Exit(1)
	}
	os.Exit(m.Run())
}

type testStack struct {
	db         *sql.DB
	es         *store.EventStore
	bell       *store.LocalDoorbell
	previews   *store.MemoryPreviewChannel
	sl         *store.MySQLSessionLog
	agents     *store.MySQLAgentRegistry
	skills     *store.MySQLSkillRegistry
	envs       *store.EnvironmentStore
	sessions   *store.SessionMetadataStore
	rq         *store.MySQLRunQueue
	files      *store.FileStore
	usageSegs   *store.UsageSegmentStore
	outbox      *store.OutboxStore
	whEndpoints *store.WebhookEndpointStore
	whDisp      *webhooks.Dispatcher
	envBuilds   *store.EnvironmentBuildStore
	cp          *api.ControlPlane
	vaults      *store.VaultStore
	memory     *store.MemoryStore
	models     *store.ModelConfigStore
	idem       *store.IdempotencyStore
	builtin    *store.BuiltinAuthProvider
	harnesses  *harness.Registry
	driverPool *harness.DriverPool
	answerPool *harness.AnswerPool
	runner     *runner.Runner
	srv        *httptest.Server
	cancelRun  context.CancelFunc
}

func newTestStack(t *testing.T, driverEnv []string, extraHarnesses ...contracts.HarnessDeclaration) *testStack {
	t.Helper()
	ctx := context.Background()
	db, err := store.OpenMySQL(ctx, testmysql.New(t, "oac_int_"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	if err := store.ApplySchema(ctx, db); err != nil {
		_ = db.Close()
		t.Fatalf("apply schema: %v", err)
	}

	es := store.NewEventStore(db, nil)
	bell := store.NewLocalDoorbell()
	previews := store.NewMemoryPreviewChannel()
	sl := store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell})
	agents := store.NewAgentRegistry(db, nil)
	skills := store.NewSkillRegistry(db, nil)
	envs := store.NewEnvironmentStore(db, nil)
	sessions := store.NewSessionMetadataStore(db, es, agents, envs, bell, nil)
	rq := store.NewRunQueue(db, es, bell, store.RunQueueOptions{
		MaxAttempts:    3,
		RetryBackoffMs: 25,
		PollInterval:   40 * time.Millisecond,
	})
	masterKey := []byte("0123456789abcdef0123456789abcdef")
	files, err := store.NewFileStore(db, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	vaults, err := store.NewVaultStore(db, masterKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	mem := store.NewMemoryStore(db, nil)
	sessions.SetFileStore(files)
	sessions.SetVaultStore(vaults)
	sessions.SetMemoryStore(mem)
	sessions.SetSkillRegistry(skills)
	models, err := store.NewModelConfigStore(db, masterKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	sessions.SetModelStore(models)
	idem := store.NewIdempotencyStore(db, nil)
	builtin, err := store.NewBuiltinAuthProvider(db, []byte("integration-auth-secret-32bytes!"), nil)
	if err != nil {
		t.Fatal(err)
	}

	// The installation of a test: the test harness, which says it has every capability so
	// that any agent runs on it, is the default; extraHarnesses are installed beside it.
	reg := harness.NewRegistry()
	if err := reg.Register(fakeHarness("fake-harness", "1", contracts.HarnessCapabilities...)); err != nil {
		t.Fatal(err)
	}
	reg.SetDefault("fake-harness")
	for _, h := range extraHarnesses {
		if err := reg.Register(h); err != nil {
			t.Fatal(err)
		}
	}
	sessions.SetHarnessResolver(reg.Resolve)

	var cpRef *api.ControlPlane
	cb := harness.HostCallbacks{
		ReviewSafetyEvents: func(c context.Context, groupID, sessionID string, evs []contracts.NewEvent) ([]contracts.NewEvent, error) {
			if cpRef != nil && cpRef.Policy != nil && cpRef.Policy.SafetyReviewer != nil {
				return policy.ReviewOutputEvents(c, cpRef.Policy.SafetyReviewer, groupID, sessionID, evs)
			}
			return evs, nil
		},
		SafetyActive: func() bool {
			return cpRef != nil && cpRef.Policy != nil && cpRef.Policy.SafetyReviewer != nil
		},
		Log:      sl,
		Agents:   agents,
		Skills:   skills,
		Previews: previews,
		GroupOf: func(c context.Context, sessionID string) (string, error) {
			r, err := sessions.GetSessionRouting(c, sessionID)
			if err != nil {
				return "", err
			}
			return r.GroupID, nil
		},
		SessionSystemSuffix: func(c context.Context, sessionID string) string {
			r, err := sessions.GetSessionRouting(c, sessionID)
			if err != nil {
				return ""
			}
			return sessions.RenderSessionSystemSuffix(c, r.GroupID, sessionID)
		},
		SessionNetworking: func(c context.Context, sessionID string) (contracts.RawJSON, error) {
			return sessions.GetSessionNetworking(c, sessionID)
		},
		ReadFileText: func(c context.Context, groupID, fileID string) (string, error) {
			_, data, err := files.OpenFileContent(c, groupID, fileID)
			if err != nil {
				return "", err
			}
			if !utf8.Valid(data) {
				return "", &store.InvalidInputError{Message: fmt.Sprintf("File %s must be valid UTF-8 text", fileID)}
			}
			if len(data) > store.MaxRubricTextBytes {
				return "", &store.InvalidInputError{Message: fmt.Sprintf("File %s exceeds maximum text rubric size", fileID)}
			}
			return string(data), nil
		},
		VerifyMainLease: func(c context.Context, ref contracts.ThreadRef, ownership contracts.Ownership) (bool, error) {
			return sl.Holds(c, ref, ownership)
		},
		ResolveMCPHeaders: func(c context.Context, sessionID, serverURL string) (map[string]string, error) {
			allowed, aerr := sessions.IsMCPAllowedForSession(c, sessionID)
			if aerr != nil {
				return nil, aerr
			}
			if !allowed {
				return nil, fmt.Errorf("MCP servers are disabled by environment networking policy")
			}
			r, err := sessions.GetSessionRouting(c, sessionID)
			if err != nil {
				return nil, err
			}
			rec, err := sessions.GetSession(c, r.GroupID, sessionID)
			if err != nil {
				return nil, err
			}
			var vIDs []string
			if len(rec.VaultIDsJSON) > 0 {
				_ = json.Unmarshal(rec.VaultIDsJSON, &vIDs)
			}
			return vaults.ResolveMCPHeaders(c, r.GroupID, vIDs, serverURL)
		},
	}
	dpEnv := append(os.Environ(), driverEnv...)
	dp := harness.NewDriverPool(reg, cb, dpEnv)
	ap := harness.NewAnswerPool(reg, cb, dpEnv)

	outbox := store.NewOutboxStore(db)
	es.SetOutbox(outbox)
	agents.SetOutbox(outbox)
	skills.SetOutbox(outbox)
	envs.SetOutbox(outbox)
	files.SetOutbox(outbox)
	vaults.SetOutbox(outbox)
	mem.SetOutbox(outbox)
	sessions.SetOutbox(outbox)
	_ = sessions.SetMasterKey(masterKey)
	rq.SetOutbox(outbox)
	usageSegs := store.NewUsageSegmentStore(db)
	usageSegs.SetOutbox(outbox)

	whEndpoints, err := store.NewWebhookEndpointStore(db, masterKey)
	if err != nil {
		t.Fatal(err)
	}
	envBuilds := store.NewEnvironmentBuildStore(db, outbox)
	whDisp := webhooks.NewDispatcher(outbox, whEndpoints, webhooks.Config{
		AllowPrivateIPs: true,
		PollInterval:    25 * time.Millisecond,
	})
	whCtx, whCancel := context.WithCancel(context.Background())
	whDisp.Start(whCtx)

	cp := &api.ControlPlane{
		UsageSegments:    usageSegs,
		Events:           es,
		Log:              sl,
		Doorbell:         bell,
		Previews:         previews,
		Agents:           agents,
		Skills:           skills,
		Files:            files,
		Vaults:           vaults,
		Memory:           mem,
		Envs:             envs,
		Sessions:         sessions,
		WebhookEndpoints: whEndpoints,
		Outbox:           outbox,
		EnvBuilds:        envBuilds,
		Models:           models,
		Idempotency:      idem,
		BuiltinAuth:      builtin,
		Auth:             builtin,
		Harnesses:        reg,
		AnswerPool:       ap,
	}

	cpRef = cp
	srv := httptest.NewServer(cp.Handler())
	run := runner.New(runner.Config{
		LeaseMs:         5_000,
		HoldMs:          10_000,
		ResultTimeoutMs: 30_000,
		MaxAttempts:     3,
		MaxConcurrency:  8,
	}, es, rq, bell, sessions, agents, models, reg, dp)
	run.SetUsageSegments(usageSegs)

	runCtx, cancelRun := context.WithCancel(context.Background())
	go func() { _ = run.Start(runCtx) }()

	st := &testStack{
		db: db, es: es, bell: bell, previews: previews, sl: sl,
		agents: agents, skills: skills, envs: envs, sessions: sessions,
		rq: rq, files: files, vaults: vaults, memory: mem, models: models, idem: idem, builtin: builtin,
		usageSegs: usageSegs, outbox: outbox, whEndpoints: whEndpoints, whDisp: whDisp, envBuilds: envBuilds, cp: cp,
		harnesses: reg, driverPool: dp, answerPool: ap, runner: run,
		srv: srv, cancelRun: cancelRun,
	}
	t.Cleanup(func() {
		shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		cancelRun()
		_ = run.Shutdown(shCtx)
		ap.Close()
		srv.Close()
		whCancel()
		whDisp.Close()
		_ = db.Close()
	})
	return st
}

func httpJSON(t *testing.T, method, url, key string, extraHeaders map[string]string, body any) (int, http.Header, map[string]any, string) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("x-api-key", key)
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, resp.Header, m, string(raw)
}

func rpcPost(t *testing.T, url string, headers map[string]string, method string, params ...any) (int, map[string]any, string) {
	t.Helper()
	if params == nil {
		params = []any{}
	}
	return httpJSONNoKey(t, "POST", url, headers, map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  method,
		"params":  params,
	})
}

func httpJSONNoKey(t *testing.T, method, url string, headers map[string]string, body any) (int, map[string]any, string) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m, string(raw)
}

// connectModel gives the installation a model for agents to name. No turn calls it.
func connectModel(t *testing.T, st *testStack, groupID, alias string) {
	t.Helper()
	if _, err := st.models.Put(context.Background(), groupID, store.ModelConfigInput{
		ModelAlias: alias, ProviderType: "anthropic-messages", UpstreamModel: alias, BaseURL: "http://127.0.0.1:1",
	}); err != nil {
		t.Fatal(err)
	}
}

func seedGroupAndEnvAgent(t *testing.T, st *testStack, groupID, email, modelID, harnessID string) (apiKey, envID, agentID string) {
	t.Helper()
	ctx := context.Background()
	u, _, err := st.builtin.CreateUser(ctx, email, "pass123456", groupID)
	if err != nil {
		t.Fatal(err)
	}
	ak, err := st.builtin.CreateAPIKey(ctx, groupID, u.UserID, "test", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.models.Put(ctx, groupID, store.ModelConfigInput{
		ModelAlias:    modelID,
		ProviderType:  "anthropic-messages",
		UpstreamModel: modelID,
		BaseURL:       "http://127.0.0.1:1",
		APIKey:        "sk-upstream-secret",
		ThinkingLevel: "medium",
	}); err != nil {
		t.Fatal(err)
	}

	code, _, envResp, raw := httpJSON(t, "POST", st.srv.URL+"/cma/v1/environments?beta=true", ak.PlainKey, nil, map[string]any{
		"name":   "cloud-dev",
		"config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "limited"}},
	})
	if code != 200 {
		t.Fatalf("create env %d: %s", code, raw)
	}
	envID = envResp["id"].(string)

	agentBody := map[string]any{
		"name":  "TestAgent",
		"model": map[string]any{"id": modelID},
		"tools": []map[string]any{{"type": "agent_toolset_20260401"}},
	}
	prefix := "/v1"
	if harnessID != "" {
		agentBody["harness"] = map[string]any{"id": harnessID, "version": "1"}
	}
	code, _, agResp, raw := httpJSON(t, "POST", st.srv.URL+prefix+"/agents", ak.PlainKey, nil, agentBody)
	if code != 200 {
		t.Fatalf("create agent %d: %s", code, raw)
	}
	return ak.PlainKey, envID, agResp["id"].(string)
}

func waitSessionStatus(t *testing.T, st *testStack, key, sessID, wantStatus string) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		code, _, m, _ := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sessID, key, nil, nil)
		if code == 200 && m["status"] == wantStatus {
			return
		}
		time.Sleep(35 * time.Millisecond)
	}
	code, _, m, raw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sessID, key, nil, nil)
	t.Fatalf("timed out waiting for session %s status=%s (last code=%d body=%s, m=%v)", sessID, wantStatus, code, raw, m)
}

func waitDBThreadStatus(t *testing.T, st *testStack, sessID string, want contracts.ThreadStatus) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		h, err := st.es.Head(context.Background(), contracts.ThreadRef{SessionID: sessID, ThreadID: "main"})
		if err == nil && h.Status == want {
			return
		}
		time.Sleep(35 * time.Millisecond)
	}
	h, err := st.es.Head(context.Background(), contracts.ThreadRef{SessionID: sessID, ThreadID: "main"})
	t.Fatalf("timed out waiting for DB thread %s status=%s (last=%+v err=%v)", sessID, want, h, err)
}

func waitRetriesExhausted(t *testing.T, st *testStack, key, sessID string) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		_, _, _, evRaw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sessID+"/events?order=desc&limit=5", key, nil, nil)
		if strings.Contains(evRaw, `"retries_exhausted"`) {
			return
		}
		time.Sleep(40 * time.Millisecond)
	}
	_, _, evs, _ := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sessID+"/events?order=desc&limit=5", key, nil, nil)
	t.Fatalf("expected retries_exhausted on session %s, got %v", sessID, evs)
}

func assertHeadMatchesRebuild(t *testing.T, st *testStack, ref contracts.ThreadRef) {
	t.Helper()
	ctx := context.Background()
	live, err := st.es.Head(ctx, ref)
	if err != nil {
		t.Fatalf("Head(%+v): %v", ref, err)
	}
	rebuilt, err := store.RebuildHead(ctx, st.es, ref)
	if err != nil {
		t.Fatalf("RebuildHead(%+v): %v", ref, err)
	}
	liveWake := int64(-1)
	if live.WakeAt != nil {
		liveWake = *live.WakeAt
	}
	rebWake := int64(-1)
	if rebuilt.WakeAt != nil {
		rebWake = *rebuilt.WakeAt
	}
	if live.LastSeq != rebuilt.LastSeq ||
		live.SettledSeq != rebuilt.SettledSeq ||
		live.ContextSeq != rebuilt.ContextSeq ||
		live.BaseSeq != rebuilt.BaseSeq ||
		live.Status != rebuilt.Status ||
		liveWake != rebWake ||
		live.SandboxPending != rebuilt.SandboxPending {
		t.Fatalf("RebuildHead != Head for %+v:\nlive   =%+v\nrebuilt=%+v", ref, live, rebuilt)
	}
}

func TestPlainTextThinkingSSEAskUserAndGates(t *testing.T) {
	st := newTestStack(t, nil)
	keyA, envID, agentID := seedGroupAndEnvAgent(t, st, "grp_a", "a@example.com", "fake-model", "")
	keyB, _, _ := seedGroupAndEnvAgent(t, st, "grp_b", "b@example.com", "fake-model", "")

	// 1. Public mux NEVER exposes /internal/rpc; webhook routes return 200 when mounted.
	if code, _, _, _ := httpJSON(t, "GET", st.srv.URL+"/internal/rpc", keyA, nil, nil); code != 404 {
		t.Fatalf("expected 404 on public /internal/rpc, got %d", code)
	}
	for _, r := range []string{"/v1/webhook_endpoints", "/v1/webhooks"} {
		code, _, _, _ := httpJSON(t, "GET", st.srv.URL+r, keyA, nil, nil)
		if code != 200 {
			t.Fatalf("expected 200 on mounted %s, got %d", r, code)
		}
	}
	postRPCOnPub, _, _, _ := httpJSON(t, "POST", st.srv.URL+"/internal/rpc", keyA, nil, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "log.events.head", "params": []any{},
	})
	if postRPCOnPub != 404 {
		t.Fatalf("expected 404 on public POST /internal/rpc, got %d", postRPCOnPub)
	}

	// Production RPCServer (TestFacade == nil && InternalKey == "") fails closed with 403.
	prodRPCNoKey := api.NewRPCServer(st.db, st.es, st.sl, st.bell, st.previews, st.agents, st.skills, st.rq, []byte("work-secret-32bytes-0123456789ab"))
	defer prodRPCNoKey.RingFeed.Close()
	prodNoKeySrv := httptest.NewServer(prodRPCNoKey)
	defer prodNoKeySrv.Close()
	fcCode, _, fcRaw := rpcPost(t, prodNoKeySrv.URL, nil, "log.events.head", map[string]any{"session_id": "s1", "thread_id": "main"})
	if fcCode != 403 {
		t.Fatalf("expected production RPCServer without InternalKey to fail closed with 403, got %d (%s)", fcCode, fcRaw)
	}

	// RPCServer with InternalKey rejects bad key (403) and accepts x-internal-key (200).
	prodRPCWithKey := api.NewRPCServer(st.db, st.es, st.sl, st.bell, st.previews, st.agents, st.skills, st.rq, []byte("work-secret-32bytes-0123456789ab"))
	prodRPCWithKey.InternalKey = "internal-secret-k"
	defer prodRPCWithKey.RingFeed.Close()
	prodKeySrv := httptest.NewServer(prodRPCWithKey)
	defer prodKeySrv.Close()
	badRPC, _, _ := rpcPost(t, prodKeySrv.URL, map[string]string{"x-internal-key": "wrong"}, "bell.rings", 0, 0)
	if badRPC != 403 {
		t.Fatalf("expected 403 on wrong x-internal-key, got %d", badRPC)
	}
	okRPC, okBody, okRaw := rpcPost(t, prodKeySrv.URL, map[string]string{"x-internal-key": "internal-secret-k"}, "bell.rings", 0, 0)
	if okRPC != 200 || okBody["error"] != nil {
		t.Fatalf("expected 200 on valid x-internal-key, got %d %s", okRPC, okRaw)
	}

	// 2. Unsupported-field 400 & CMA 405 gates + public /console/signup ignores caller group_id + CreateUser 409 on duplicate group.
	code, _, _, _ := httpJSON(t, "POST", st.srv.URL+"/cma/v1/agents", keyA, nil, map[string]any{
		"name": "bad", "model": map[string]any{"id": "m1"}, "plugins": []string{"p1"},
	})
	if code != 400 {
		t.Fatalf("expected 400 on unsupported agent field, got %d", code)
	}
	code, _, _, _ = httpJSON(t, "PATCH", st.srv.URL+"/cma/v1/agents/"+agentID, keyA, nil, map[string]any{"name": "x"})
	if code != 405 {
		t.Fatalf("expected 405 on PATCH /cma/v1/agents/{id}, got %d", code)
	}
	badHarnessCode, _, _, _ := httpJSON(t, "POST", st.srv.URL+"/v1/agents", keyA, nil, map[string]any{
		"name": "bad-h", "model": map[string]any{"id": "fake-model"}, "harness": map[string]any{"id": "nonexistent"},
	})
	if badHarnessCode != 400 {
		t.Fatalf("expected 400 on unknown harness id, got %d", badHarnessCode)
	}
	okPkgEnvCreate, _, _, pkgEnvRaw := httpJSON(t, "POST", st.srv.URL+"/v1/environments", keyA, nil, map[string]any{
		"name": "pkg-env", "config": map[string]any{"type": "cloud"}, "networking": map[string]any{"allow_package_managers": true},
	})
	if okPkgEnvCreate != 201 && okPkgEnvCreate != 200 {
		t.Fatalf("expected 200/201 on create env with allow_package_managers=true, got %d (%s)", okPkgEnvCreate, pkgEnvRaw)
	}
	badPkgEnvCreate, _, _, _ := httpJSON(t, "POST", st.srv.URL+"/v1/environments", keyA, nil, map[string]any{
		"name": "bad-pkg-env", "config": map[string]any{"type": "cloud", "packages": map[string]any{"apt": []string{"jq; id"}}},
	})
	if badPkgEnvCreate != 400 {
		t.Fatalf("expected 400 on create env with shell metacharacter package, got %d", badPkgEnvCreate)
	}
	_, _, envUpdSeed, _ := httpJSON(t, "POST", st.srv.URL+"/v1/environments", keyA, nil, map[string]any{
		"name": "sync-env", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "limited"}},
	})
	syncEnvID := envUpdSeed["id"].(string)
	okEnvPatch, _, _, patchPkgRaw := httpJSON(t, "PATCH", st.srv.URL+"/v1/environments/"+syncEnvID, keyA, nil, map[string]any{
		"networking": map[string]any{"allow_package_managers": true},
	})
	if okEnvPatch != 200 {
		t.Fatalf("expected 200 on PATCH env with allow_package_managers=true, got %d (%s)", okEnvPatch, patchPkgRaw)
	}
	updCode, _, updEnv, updRaw := httpJSON(t, "PATCH", st.srv.URL+"/v1/environments/"+syncEnvID, keyA, nil, map[string]any{
		"config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}},
	})
	if updCode != 200 || updEnv["config"].(map[string]any)["networking"].(map[string]any)["type"] != "unrestricted" {
		t.Fatalf("PATCH env config.networking failed: %d %s", updCode, updRaw)
	}
	recUpd, err := st.envs.Get(context.Background(), "grp_a", syncEnvID)
	if err != nil || !strings.Contains(string(recUpd.NetworkingJSON), `"unrestricted"`) {
		t.Fatalf("PATCH env did not sync config.networking to networking_json: %+v err=%v", recUpd, err)
	}

	suCode, _, suBody, suRaw := httpJSON(t, "POST", st.srv.URL+"/console/signup", "", nil, map[string]any{
		"email": "attacker@example.com", "password": "password123", "group_id": "grp_a",
	})
	if suCode != 200 {
		t.Fatalf("console signup failed %d: %s", suCode, suRaw)
	}
	dupEmailCode, _, dupEmailBody, dupEmailRaw := httpJSON(t, "POST", st.srv.URL+"/console/signup", "", nil, map[string]any{
		"email": "attacker@example.com", "password": "password123",
	})
	if dupEmailCode != 409 || dupEmailBody["error"].(map[string]any)["type"] != string(contracts.ErrorTypeConflict) {
		t.Fatalf("expected 409 conflict_error on duplicate signup email, got %d %s", dupEmailCode, dupEmailRaw)
	}
	suUser := suBody["user"].(map[string]any)
	if suUser["group_id"] == "grp_a" || suUser["group_id"] == "" {
		t.Fatalf("public /console/signup must ignore caller group_id and allocate fresh group, got %v", suUser["group_id"])
	}
	if _, _, dupGrpErr := st.builtin.CreateUser(context.Background(), "other@example.com", "password123", "grp_a"); dupGrpErr == nil {
		t.Fatalf("expected CreateUser to reject duplicate group_id grp_a")
	} else if stCode, env := store.ToAPIError(dupGrpErr); stCode != 409 {
		t.Fatalf("expected 409 on duplicate group_id CreateUser, got %d (%+v)", stCode, env)
	}

	// 3. Idempotency-Key replay (200) & reuse for a different request (400) + presenter parity + model_configs masked secret.
	hdrs := map[string]string{"Idempotency-Key": "create-sess-1"}
	reqBody := map[string]any{"agent": agentID, "environment_id": envID, "title": "plain-turn", "model_alias": "fake-model"}
	code, _, s1, raw1 := httpJSON(t, "POST", st.srv.URL+"/cma/v1/sessions", keyA, hdrs, reqBody)
	if code != 200 {
		t.Fatalf("create session failed %d: %s", code, raw1)
	}
	sessID := s1["id"].(string)

	// Attacker signed up via /console/signup with forged group_id cannot read grp_a's session.
	suToken := suBody["token"].(string)
	if atkCode, _, _, _ := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sessID, "", map[string]string{"Authorization": "Bearer " + suToken}, nil); atkCode != 404 {
		t.Fatalf("expected 404 for signup user attempting to access grp_a session, got %d", atkCode)
	}

	code2, h2, s2, _ := httpJSON(t, "POST", st.srv.URL+"/cma/v1/sessions", keyA, hdrs, reqBody)
	if code2 != 200 || h2.Get("idempotent-replayed") != "true" || s2["id"] != sessID {
		t.Fatalf("idempotency replay failed: code=%d hdr=%v s2=%v", code2, h2, s2)
	}
	code3, _, err3, raw3 := httpJSON(t, "POST", st.srv.URL+"/cma/v1/sessions", keyA, hdrs, map[string]any{"agent": agentID, "environment_id": envID, "title": "different"})
	if code3 != 400 || err3["error"].(map[string]any)["type"] != string(contracts.ErrorTypeInvalidRequest) {
		t.Fatalf("expected 400 invalid_request_error on Idempotency-Key mismatch, got %d (%s)", code3, raw3)
	}

	// Presenter parity: /cma/v1 strips harness, model_alias, and usage; /v1 exposes them.
	_, _, cmaAg, _ := httpJSON(t, "GET", st.srv.URL+"/cma/v1/agents/"+agentID, keyA, nil, nil)
	if _, has := cmaAg["harness"]; has {
		t.Fatalf("/cma/v1 agent must strip harness: %v", cmaAg)
	}
	_, _, cmaS, _ := httpJSON(t, "GET", st.srv.URL+"/cma/v1/sessions/"+sessID, keyA, nil, nil)
	_, _, maS, _ := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sessID, keyA, nil, nil)
	if cmaS["usage"] != nil {
		t.Fatalf("/cma/v1 session must set usage=null, got %v", cmaS["usage"])
	}
	if _, has := cmaS["model_alias"]; has {
		t.Fatalf("/cma/v1 session must strip model_alias, got %v", cmaS)
	}
	if _, has := cmaS["harness"]; has || cmaS["agent"].(map[string]any)["harness"] != nil {
		t.Fatalf("/cma/v1 session must strip harness: %v", cmaS)
	}
	// The agent names no harness; the session runs with the installation's default.
	if maS["usage"] == nil || maS["model_alias"] != "fake-model" || !reflect.DeepEqual(maS["harness"], map[string]any{"id": "fake-harness", "version": "1"}) {
		t.Fatalf("/v1 session missing harness/model_alias/usage: %v", maS)
	}

	// Cross-group 404 isolation
	if cgCode, _, _, _ := httpJSON(t, "GET", st.srv.URL+"/cma/v1/sessions/"+sessID, keyB, nil, nil); cgCode != 404 {
		t.Fatalf("expected 404 cross-group GET session, got %d", cgCode)
	}

	// ModelConfig masked read never reveals sk-upstream-secret
	mcCode, _, mcResp, mcRaw := httpJSON(t, "GET", st.srv.URL+"/v1/model_configs/fake-model", keyA, nil, nil)
	if mcCode != 200 || strings.Contains(mcRaw, "sk-upstream-secret") || mcResp["has_api_key"] != true {
		t.Fatalf("model_config leak or bad response: code=%d raw=%s", mcCode, mcRaw)
	}

	// 4. Connect SSE stream with event_deltas[] BEFORE posting user.message
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, "GET", st.srv.URL+"/v1/sessions/"+sessID+"/events/stream?event_deltas[]=agent.message&event_deltas[]=agent.thinking", nil)
	sseReq.Header.Set("x-api-key", keyA)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("SSE connect: %v", err)
	}
	defer sseResp.Body.Close()

	evCode, _, evResp, evRaw := httpJSON(t, "POST", st.srv.URL+"/cma/v1/sessions/"+sessID+"/events", keyA, nil, map[string]any{
		"events": []map[string]any{{
			"type":    "user.message",
			"content": []map[string]any{{"type": "text", "text": "hello world"}},
		}},
	})
	if evCode != 200 {
		t.Fatalf("post user.message %d: %s", evCode, evRaw)
	}
	evItems := evResp["data"].([]any)
	firstPosted := evItems[0].(map[string]any)
	if firstPosted["id"] == nil || firstPosted["processed_at"] == nil || firstPosted["content"] == nil || strings.Contains(evRaw, `"delivery"`) {
		t.Fatalf("POST events must return {...input, id, processed_at} without delivery, got: %s", evRaw)
	}

	var sawThinkingDelta, sawIdle bool
	var firstEventID string
	sc := bufio.NewScanner(sseResp.Body)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "id: ") && firstEventID == "" {
			firstEventID = strings.TrimPrefix(line, "id: ")
		}
		if strings.Contains(line, `"type":"agent.thinking"`) {
			sawThinkingDelta = true
		}
		if strings.Contains(line, `"type":"session.status_idle"`) {
			sawIdle = true
			break
		}
	}
	if !sawThinkingDelta || !sawIdle || firstEventID == "" {
		t.Fatalf("SSE missing frames: thinkingDelta=%v idle=%v firstID=%q", sawThinkingDelta, sawIdle, firstEventID)
	}

	// Verify /cma/v1 strips thinking text while /v1 preserves it
	_, _, cmaEvs, _ := httpJSON(t, "GET", st.srv.URL+"/cma/v1/sessions/"+sessID+"/events?order=asc", keyA, nil, nil)
	_, _, maEvs, _ := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sessID+"/events?order=asc", keyA, nil, nil)
	for _, rawItem := range cmaEvs["data"].([]any) {
		m := rawItem.(map[string]any)
		if m["type"] == "agent.thinking" {
			if _, has := m["thinking"]; has {
				t.Fatalf("CMA must strip thinking text: %v", m)
			}
		}
	}
	foundFullThinking := false
	for _, rawItem := range maEvs["data"].([]any) {
		m := rawItem.(map[string]any)
		if m["type"] == "agent.thinking" && m["thinking"] == "pondering step 1" {
			foundFullThinking = true
		}
	}
	if !foundFullThinking {
		t.Fatalf("MA dialect did not preserve thinking text: %v", maEvs)
	}

	// 5. ask_user + AnswerPool (is_error:true preservation + delivery stripped + duplicate 409)
	_, _, askSess, _ := httpJSON(t, "POST", st.srv.URL+"/cma/v1/sessions", keyA, nil, map[string]any{
		"agent": agentID, "environment_id": envID,
	})
	askSessID := askSess["id"].(string)
	_, _, _, _ = httpJSON(t, "POST", st.srv.URL+"/cma/v1/sessions/"+askSessID+"/events", keyA, nil, map[string]any{
		"events": []map[string]any{{
			"type":    "user.message",
			"content": []map[string]any{{"type": "text", "text": "[directive:ask_user]"}},
		}},
	})

	deadline := time.Now().Add(6 * time.Second)
	var tuID string
	for time.Now().Before(deadline) {
		_ = st.db.QueryRow(`SELECT tool_use_id FROM events WHERE session_id = ? AND type = 'agent.custom_tool_use' LIMIT 1`, askSessID).Scan(&tuID)
		_, _, sm, _ := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+askSessID, keyA, nil, nil)
		if tuID != "" && sm["status"] == "idle" {
			break
		}
		time.Sleep(35 * time.Millisecond)
	}
	if tuID == "" {
		t.Fatalf("missing agent.custom_tool_use in DB")
	}

	cCode, _, cResp, cRaw := httpJSON(t, "POST", st.srv.URL+"/cma/v1/sessions/"+askSessID+"/events", keyA, nil, map[string]any{
		"events": []map[string]any{{
			"type":               "user.custom_tool_result",
			"custom_tool_use_id": tuID,
			"is_error":           true,
			"content":            []map[string]any{{"type": "text", "text": "user rejected ask_user"}},
		}},
	})
	if cCode != 200 || strings.Contains(cRaw, `"delivery"`) {
		t.Fatalf("submit custom_tool_result failed or leaked delivery %d: %s", cCode, cRaw)
	}
	resRec, err := st.sl.GetToolResult(context.Background(), askSessID, tuID)
	if err != nil || resRec == nil || !strings.Contains(string(resRec.Result), `"is_error":true`) {
		t.Fatalf("expected stored tool result with is_error:true, got %+v err=%v", resRec, err)
	}
	dupCode, _, _, _ := httpJSON(t, "POST", st.srv.URL+"/cma/v1/sessions/"+askSessID+"/events", keyA, nil, map[string]any{
		"events": []map[string]any{{
			"type":               "user.custom_tool_result",
			"custom_tool_use_id": tuID,
			"content":            []map[string]any{{"type": "text", "text": "duplicate"}},
		}},
	})
	if dupCode != 409 {
		t.Fatalf("expected 409 on duplicate custom_tool_result (first resp=%v), got %d", cResp, dupCode)
	}
	unkCustomCode, _, _, unkCustomRaw := httpJSON(t, "POST", st.srv.URL+"/cma/v1/sessions/"+askSessID+"/events", keyA, nil, map[string]any{
		"events": []map[string]any{{
			"type":               "user.custom_tool_result",
			"custom_tool_use_id": "toolu_does_not_exist",
			"content":            []map[string]any{{"type": "text", "text": "bad"}},
		}},
	})
	if unkCustomCode != 400 {
		t.Fatalf("expected 400 on unknown custom_tool_use_id, got %d %s", unkCustomCode, unkCustomRaw)
	}

	// Archive while paused in requires_action with a queued late user.custom_tool_result (delivery: message).
	_, _, askArchSess, _ := httpJSON(t, "POST", st.srv.URL+"/cma/v1/sessions", keyA, nil, map[string]any{
		"agent": agentID, "environment_id": envID,
	})
	askArchSID := askArchSess["id"].(string)
	_, _, _, _ = httpJSON(t, "POST", st.srv.URL+"/cma/v1/sessions/"+askArchSID+"/events", keyA, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "[directive:ask_user]"}}}},
	})
	var archTuID string
	archDeadline := time.Now().Add(6 * time.Second)
	for time.Now().Before(archDeadline) {
		_ = st.db.QueryRow(`SELECT tool_use_id FROM events WHERE session_id = ? AND type = 'agent.custom_tool_use' LIMIT 1`, askArchSID).Scan(&archTuID)
		_, _, sm, _ := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+askArchSID, keyA, nil, nil)
		if archTuID != "" && sm["status"] == "idle" {
			break
		}
		time.Sleep(35 * time.Millisecond)
	}
	if archTuID == "" {
		t.Fatalf("missing agent.custom_tool_use on askArchSID")
	}
	if _, err := st.sl.PostEvent(context.Background(), contracts.ThreadRef{SessionID: askArchSID, ThreadID: "main"}, contracts.NewEvent{
		Type: "user.custom_tool_result",
		Body: contracts.RawJSON(fmt.Sprintf(`{"custom_tool_use_id":%q,"delivery":"message","content":[{"type":"text","text":"late custom reply"}]}`, archTuID)),
	}); err != nil {
		t.Fatal(err)
	}
	aaCode, _, _, aaRaw := httpJSON(t, "POST", st.srv.URL+"/cma/v1/sessions/"+askArchSID+"/archive", keyA, nil, map[string]any{})
	if aaCode != 200 {
		t.Fatalf("archive requires_action session failed %d: %s", aaCode, aaRaw)
	}
	assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: askArchSID, ThreadID: "main"})
	var lateBody string
	if err := st.db.QueryRow(`SELECT body FROM events WHERE session_id = ? AND type = 'user.custom_tool_result' AND dedupe_key LIKE 'use:%' LIMIT 1`, askArchSID).Scan(&lateBody); err != nil {
		t.Fatalf("expected consumed late user.custom_tool_result preserving type: %v", err)
	}
	if !strings.Contains(lateBody, "late custom reply") {
		t.Fatalf("expected late custom reply content preserved in context, got: %s", lateBody)
	}
}

func TestAFinalDriveErrorEndsTheTurnWithoutARetry(t *testing.T) {
	drives := filepath.Join(t.TempDir(), "drives")
	st := newTestStack(t, []string{"FAKE_HARNESS_DRIVE_LOG=" + drives})
	key, envID, agentID := seedGroupAndEnvAgent(t, st, "grp_final", "final@example.com", "fake-model", "")
	for _, tc := range []struct {
		directive string
		drives    int
	}{{"[directive:fail_final]", 1}, {"[directive:fail_always]", 3}} {
		_ = os.Remove(drives)
		_, _, s, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", key, nil, map[string]any{"agent": agentID, "environment_id": envID})
		sid := s["id"].(string)
		httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sid+"/events", key, nil, map[string]any{
			"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": tc.directive}}}},
		})
		waitRetriesExhausted(t, st, key, sid)
		raw, _ := os.ReadFile(drives)
		if n := strings.Count(string(raw), "\n"); n != tc.drives {
			t.Errorf("%s: driven %d times, want %d", tc.directive, n, tc.drives)
		}
		if _, _, _, evs := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sid+"/events?order=desc&limit=5", key, nil, nil); !strings.Contains(evs, "upstream 400 deterministic error") {
			t.Errorf("%s: the turn ended without the drive's error: %s", tc.directive, evs)
		}
	}
}

func TestRetriesExhaustedArchiveDeleteAndCrashSettlement(t *testing.T) {
	st := newTestStack(t, nil)
	key, envID, agentID := seedGroupAndEnvAgent(t, st, "grp_r", "r@example.com", "fake-model", "")

	// 1. 3-attempt retries_exhausted via failing driver
	_, _, sResp, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", key, nil, map[string]any{"agent": agentID, "environment_id": envID})
	failID := sResp["id"].(string)
	_, _, _, _ = httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+failID+"/events", key, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "[directive:fail_always]"}}}},
	})
	waitRetriesExhausted(t, st, key, failID)
	_, _, _, failEvRaw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+failID+"/events?order=desc&limit=5", key, nil, nil)
	if !strings.Contains(failEvRaw, "upstream 400 deterministic error") {
		t.Fatalf("expected session.error to project last_error message, got: %s", failEvRaw)
	}
	var att int
	if err := st.db.QueryRow(`SELECT attempts FROM run_leases WHERE session_id = ? AND thread_id = 'main'`, failID).Scan(&att); err != nil {
		t.Fatalf("query attempts: %v", err)
	}
	if att != 0 {
		t.Fatalf("expected attempts reset to 0 after exhaustion, got %d", att)
	}

	// 2. Archive while running + queued system.message -> settles & preserves system.message type & subsequent POST 400
	_, _, aResp, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", key, nil, map[string]any{"agent": agentID, "environment_id": envID})
	archID := aResp["id"].(string)
	_, _, _, _ = httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+archID+"/events", key, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "[directive:slow_hold]"}}}},
	})
	waitSessionStatus(t, st, key, archID, "running")
	if _, err := st.sl.PostEvent(context.Background(), contracts.ThreadRef{SessionID: archID, ThreadID: "main"}, contracts.NewEvent{
		Type: "system.message",
		Body: contracts.RawJSON(`{"text":"queued sys msg"}`),
	}); err != nil {
		t.Fatal(err)
	}
	_, _, _, _ = httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+archID+"/events", key, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "queued-pending-desc"}}}},
	})
	_, _, descEvs, descRaw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+archID+"/events?order=desc&limit=5", key, nil, nil)
	if !strings.Contains(descRaw, "queued-pending-desc") {
		t.Fatalf("expected order=desc ListEvents to include pending user.message, got: %v", descEvs)
	}
	arCode, _, arBody, arRaw := httpJSON(t, "POST", st.srv.URL+"/cma/v1/sessions/"+archID+"/archive", key, nil, map[string]any{})
	if arCode != 200 || arBody["archived_at"] == nil {
		t.Fatalf("archive failed %d: %s", arCode, arRaw)
	}
	assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: archID, ThreadID: "main"})
	var sysConsumed int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM events WHERE session_id = ? AND type = 'system.message' AND dedupe_key LIKE 'use:%'`, archID).Scan(&sysConsumed); err != nil {
		t.Fatal(err)
	}
	if sysConsumed != 1 {
		t.Fatalf("expected queued system.message to be consumed with type=system.message, got count=%d", sysConsumed)
	}
	postAfterArch, _, _, _ := httpJSON(t, "POST", st.srv.URL+"/cma/v1/sessions/"+archID+"/events", key, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "after archive"}}}},
	})
	if postAfterArch != 400 {
		t.Fatalf("expected 400 posting to archived session, got %d", postAfterArch)
	}

	// 3. DELETE /sessions/{id} hard stop
	_, _, dResp, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", key, nil, map[string]any{"agent": agentID, "environment_id": envID})
	delID := dResp["id"].(string)
	_, _, _, _ = httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+delID+"/events", key, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "[directive:slow_hold]"}}}},
	})
	waitSessionStatus(t, st, key, delID, "running")
	delCode, _, delBody, _ := httpJSON(t, "DELETE", st.srv.URL+"/v1/sessions/"+delID, key, nil, nil)
	if delCode != 200 || delBody["type"] != "session_deleted" {
		t.Fatalf("DELETE session failed %d: %v", delCode, delBody)
	}
	if getAfterDel, _, _, _ := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+delID, key, nil, nil); getAfterDel != 404 {
		t.Fatalf("expected 404 after delete, got %d", getAfterDel)
	}
	var delAt, volDelAt sql.NullInt64
	if err := st.db.QueryRow(`SELECT deleted_at, volume_deleted_at FROM session_metadata WHERE session_id = ?`, delID).Scan(&delAt, &volDelAt); err != nil {
		t.Fatal(err)
	}
	if !delAt.Valid || volDelAt.Valid {
		t.Fatalf("expected deleted_at set and volume_deleted_at NULL, got delAt=%v volDelAt=%v", delAt, volDelAt)
	}

	// 4. 3rd-attempt crash settled on 4th Claim
	_, _, cResp, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", key, nil, map[string]any{"agent": agentID, "environment_id": envID})
	crashID := cResp["id"].(string)
	st.cancelRun()
	_ = st.runner.Shutdown(context.Background())

	nowMs, err := st.es.Now(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE sessions SET status = 'running', wake_at = ? WHERE session_id = ? AND thread_id = 'main'`, nowMs-1000, crashID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(`UPDATE run_leases SET epoch = 3, attempts = 3, lease_until = ?, last_error = '3rd crash' WHERE session_id = ? AND thread_id = 'main'`, nowMs-1000, crashID); err != nil {
		t.Fatal(err)
	}
	claim, err := st.rq.Claim(context.Background(), "second-runner", 5000, 3)
	if err != nil {
		t.Fatal(err)
	}
	if claim != nil && claim.SessionID == crashID {
		t.Fatalf("expected exhausted crashed thread to settle rather than claim: %+v", claim)
	}
	_, _, crashEvs, crashRaw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+crashID+"/events?order=desc", key, nil, nil)
	if !strings.Contains(crashRaw, `"retries_exhausted"`) {
		t.Fatalf("expected 4th Claim to settle retries_exhausted, got %v", crashEvs)
	}
}

func TestNonResumableAllBranchesAndSandboxRPC(t *testing.T) {
	nonResHarness := fakeHarness("nonres", "1")
	st := newTestStack(t, nil, nonResHarness)
	key, envID, _ := seedGroupAndEnvAgent(t, st, "grp_nr", "nr@example.com", "fake-model", "nonres")
	omitCode, _, omitAg, omitRaw := httpJSON(t, "POST", st.srv.URL+"/v1/agents", key, nil, map[string]any{
		"name":    "NonResOmitVer",
		"model":   map[string]any{"id": "fake-model"},
		"harness": map[string]any{"id": "nonres"},
	})
	// The agent keeps the harness as it names it: its sessions run with the default
	// version of nonres when they start.
	if omitCode != 200 || !reflect.DeepEqual(omitAg["harness"], map[string]any{"id": "nonres"}) {
		t.Fatalf("an agent naming nonres without a version: %d %s", omitCode, omitRaw)
	}
	nrAgentID := omitAg["id"].(string)

	// Part A: Live Runner + dedicated WorkerRPCServer Sandbox Worker flow on non-resumable harness.
	workSecret := []byte("g1-test-work-secret-0123456789ab")
	wq := store.NewWorkQueue(st.db, st.es, st.sl, st.bell, store.WorkQueueOptions{WorkSecret: workSecret})
	rpcSrv := api.NewRPCServer(st.db, st.es, st.sl, st.bell, st.previews, st.agents, st.skills, st.rq, workSecret)
	rpcSrv.InternalKey = "internal-nr-key"
	rpcSrv.WorkQueue = wq
	defer rpcSrv.RingFeed.Close()
	rpcHTTP := httptest.NewServer(rpcSrv)
	defer rpcHTTP.Close()

	workerRPC := api.NewWorkerRPCServer(st.db, st.es, st.sl, st.bell, wq, workSecret)
	workerHTTP := httptest.NewServer(workerRPC)
	defer workerHTTP.Close()

	_, _, sLive, sLiveRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", key, nil, map[string]any{
		"agent": nrAgentID, "environment_id": envID, "title": "live-nonres-sandbox",
	})
	if sLive["id"] == nil {
		t.Fatalf("create session: %s", sLiveRaw)
	}
	liveSID := sLive["id"].(string)
	liveRef := contracts.ThreadRef{SessionID: liveSID, ThreadID: "main"}

	_, _, _, _ = httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+liveSID+"/events", key, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "[directive:sandbox_ask]"}}}},
	})

	var askToolUseID string
	deadlineAsk := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadlineAsk) {
		_ = st.db.QueryRow(`SELECT tool_use_id FROM events WHERE session_id = ? AND type = 'agent.tool_use' LIMIT 1`, liveSID).Scan(&askToolUseID)
		_, _, sm, _ := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+liveSID, key, nil, nil)
		if askToolUseID != "" && sm["status"] == "idle" {
			break
		}
		time.Sleep(35 * time.Millisecond)
	}
	if askToolUseID == "" {
		t.Fatalf("live Runner failed to emit sandbox_ask tool_use and idle")
	}
	_, _, _, preConfEvRaw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+liveSID+"/events?order=asc", key, nil, nil)
	if !strings.Contains(preConfEvRaw, askToolUseID) || !strings.Contains(preConfEvRaw, `"requires_action"`) {
		t.Fatalf("expected projected requires_action referencing %s, got: %s", askToolUseID, preConfEvRaw)
	}

	// Approve via user.tool_confirmation -> Runner wakes, transitions idle -> yielded with future wake_at, NO spin loop!
	confCode, _, _, confRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+liveSID+"/events", key, nil, map[string]any{
		"events": []map[string]any{{
			"type":        "user.tool_confirmation",
			"tool_use_id": askToolUseID,
			"result":      "allow",
		}},
	})
	if confCode != 200 {
		t.Fatalf("post user.tool_confirmation %d: %s", confCode, confRaw)
	}
	waitDBThreadStatus(t, st, liveSID, contracts.ThreadStatusYielded)
	assertHeadMatchesRebuild(t, st, liveRef)

	hYielded, err := st.es.Head(context.Background(), liveRef)
	if err != nil || hYielded.WakeAt == nil {
		t.Fatalf("expected non-nil future WakeAt when yielded, got %+v err=%v", hYielded, err)
	}
	time.Sleep(160 * time.Millisecond)
	hYieldedAfter, _ := st.es.Head(context.Background(), liveRef)
	if hYieldedAfter.LastSeq != hYielded.LastSeq {
		t.Fatalf("non-resumable runner spun appending duplicate events while waiting: before=%d after=%d", hYielded.LastSeq, hYieldedAfter.LastSeq)
	}
	// The runner gives the lease back, and its attempts with it, after the thread has yielded.
	var attWhileWaiting int
	for deadline := time.Now().Add(8 * time.Second); ; time.Sleep(35 * time.Millisecond) {
		var owner sql.NullString
		if err := st.db.QueryRow(`SELECT owner, attempts FROM run_leases WHERE session_id = ? AND thread_id = 'main'`, liveSID).Scan(&owner, &attWhileWaiting); err != nil {
			t.Fatal(err)
		}
		if !owner.Valid {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the runner %s still holds the lease of a yielded thread", owner.String)
		}
	}
	if attWhileWaiting != 0 {
		t.Fatalf("expected attempts=0 while yielded waiting for sandbox, got %d", attWhileWaiting)
	}

	// Simulate Sandbox Worker gen=1 calling work.heartbeat, sandbox.read(waitMs:200), sandbox.submitResult, work.stop.
	nowMs, err := st.es.Now(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.db.Exec(
		`INSERT INTO work (session_id, generation, state, owner, sandbox_id, lease_until, last_heartbeat_ms, last_active_ms, started_at, updated_at)
		 VALUES (?, 1, 'active', 'wk_1', 'sb_1', ?, ?, ?, ?, ?)`,
		liveSID, nowMs+30_000, nowMs, nowMs, nowMs, nowMs,
	); err != nil {
		t.Fatalf("insert work row: %v", err)
	}
	wrkTok1, err := api.SignWorkToken(workSecret, liveSID, 1, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	wrkHdr := map[string]string{"Authorization": "Bearer " + wrkTok1}

	// Internal /internal/rpc port must reject WorkTokens / SANDBOX_METHODS.
	isoCode, _, _ := rpcPost(t, rpcHTTP.URL, wrkHdr, "sandbox.read", map[string]any{"waitMs": 10})
	if isoCode != 403 {
		t.Fatalf("expected 403 on internal /internal/rpc with work token, got %d", isoCode)
	}
	hbCode, hbBody, hbRaw := rpcPost(t, workerHTTP.URL, wrkHdr, "work.heartbeat")
	if hbCode != 200 || hbBody["error"] != nil {
		t.Fatalf("work.heartbeat failed %d: %s", hbCode, hbRaw)
	}
	srCode, srBody, srRaw := rpcPost(t, workerHTTP.URL, wrkHdr, "sandbox.read", map[string]any{"waitMs": 200})
	if srCode != 200 || srBody["error"] != nil || !strings.Contains(srRaw, askToolUseID) {
		t.Fatalf("sandbox.read did not return pending call %s: %d %s", askToolUseID, srCode, srRaw)
	}
	subCode, subBody, subRaw := rpcPost(t, workerHTTP.URL, wrkHdr, "sandbox.submitResult", askToolUseID, map[string]any{
		"type": "tool_result", "content": []map[string]any{{"type": "text", "text": "sandbox output ok"}}, "is_error": false,
	})
	if subCode != 200 || subBody["error"] != nil || subBody["result"] != "accepted" {
		t.Fatalf("sandbox.submitResult failed %d: %s", subCode, subRaw)
	}
	stopCode, stopBody, stopRaw := rpcPost(t, workerHTTP.URL, wrkHdr, "work.stop")
	if stopCode != 200 || stopBody["error"] != nil {
		t.Fatalf("work.stop failed %d: %s", stopCode, stopRaw)
	}
	// Old generation work token must be fenced with OwnershipLostError (-32000).
	fenceCode, fenceBody, fenceRaw := rpcPost(t, workerHTTP.URL, wrkHdr, "work.heartbeat")
	if fenceCode != 200 || fenceBody["error"] == nil {
		t.Fatalf("expected fenced OwnershipLostError after work.stop, got %d %s", fenceCode, fenceRaw)
	}

	// Runner wakes on sandbox result, folds result, and drives fake-harness to completion.
	waitDBThreadStatus(t, st, liveSID, contracts.ThreadStatusIdle)
	assertHeadMatchesRebuild(t, st, liveRef)
	_, _, _, liveEvRaw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+liveSID+"/events?order=asc", key, nil, nil)
	if !strings.Contains(liveEvRaw, "sandbox ask completed") {
		t.Fatalf("expected fake-harness completion after sandbox result, got %s", liveEvRaw)
	}

	// Part B: Direct unit/DB matrix of PrepareNonResumableDrive branches with RebuildHead == Head.
	st.cancelRun()
	_ = st.runner.Shutdown(context.Background())
	ctx := context.Background()

	makeClaimedSession := func(title string) (contracts.ThreadRef, contracts.Ownership) {
		c, _, sr, raw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", key, nil, map[string]any{
			"agent": nrAgentID, "environment_id": envID, "title": title,
		})
		if c != 200 {
			t.Fatalf("create nr session %d: %s", c, raw)
		}
		ref := contracts.ThreadRef{SessionID: sr["id"].(string), ThreadID: "main"}
		cl, err := st.rq.ClaimThread(ctx, ref, "nr-tester", 30_000)
		if err != nil {
			t.Fatal(err)
		}
		return ref, contracts.Ownership{Kind: contracts.OwnershipThread, Generation: cl.Epoch}
	}

	// Branch 1a/b/c: idle(requires_action) -> allow (transitions to yielded) -> PutToolResult(is_error:true) -> fold.
	ref1, own1 := makeClaimedSession("nr-allow-yield-fold")
	w1 := st.sl.Bind(ref1, &own1)
	if _, err := w1.Append(ctx, []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}}, contracts.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := w1.RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use", DedupeKey: "req:c_sb_allow", ToolUseID: "c_sb_allow",
		Body: contracts.RawJSON(`{"tool_use_id":"c_sb_allow","name":"bash","input":{},"evaluated_permission":"ask","dispatch":{"result_timeout_ms":60000}}`),
	}); err != nil {
		t.Fatal(err)
	}
	h1, err := st.es.Head(ctx, ref1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w1.AppendContext(ctx, h1.ContextSeq, []contracts.NewEvent{{
		Type: "agent.message", Affects: "context",
		Body: contracts.RawJSON(`{"record":{"message_id":"m1","turn_id":"t1","message":{"role":"assistant","content":[{"type":"toolCall","id":"c_sb_allow","name":"bash","arguments":{}}]}}}`),
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := w1.Append(ctx, []contracts.NewEvent{{
		Type: "session.status_idle",
		Body: contracts.RawJSON(`{"stop_reason":{"type":"requires_action","event_ids":["c_sb_allow"]}}`),
	}}, contracts.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	skip1a, err := runner.PrepareNonResumableDrive(ctx, st.es, st.bell, ref1, own1)
	if err != nil || !skip1a {
		t.Fatalf("Branch 1a: expected skipDrive=true waiting on confirmation, got skip=%v err=%v", skip1a, err)
	}
	assertHeadMatchesRebuild(t, st, ref1)

	if err := st.sl.RecordToolConfirmation(ctx, ref1, "c_sb_allow", contracts.RawJSON(`{"result":"allow"}`)); err != nil {
		t.Fatal(err)
	}
	skip1b, err := runner.PrepareNonResumableDrive(ctx, st.es, st.bell, ref1, own1)
	if err != nil || !skip1b {
		t.Fatalf("Branch 1b: expected skipDrive=true while sandbox result unexpired after allow, got skip=%v err=%v", skip1b, err)
	}
	assertHeadMatchesRebuild(t, st, ref1)
	h1b, _ := st.es.Head(ctx, ref1)
	if h1b.Status != contracts.ThreadStatusYielded || h1b.WakeAt == nil {
		t.Fatalf("Branch 1b: expected transition to yielded with WakeAt set, got %+v", h1b)
	}

	if ok, err := st.sl.PutToolResult(ctx, ref1, "c_sb_allow", contracts.RawJSON(`{"type":"tool_result","content":[{"type":"text","text":"boom"}],"is_error":true}`), nil); err != nil || !ok {
		t.Fatalf("PutToolResult: ok=%v err=%v", ok, err)
	}
	skip1c, err := runner.PrepareNonResumableDrive(ctx, st.es, st.bell, ref1, own1)
	if err != nil || skip1c {
		t.Fatalf("Branch 1c: expected skipDrive=false after result arrived, got skip=%v err=%v", skip1c, err)
	}
	assertHeadMatchesRebuild(t, st, ref1)
	ctx1, _ := st.sl.Context(ctx, ref1)
	recs1 := make([]contracts.RawJSON, len(ctx1.Records))
	for i := range ctx1.Records {
		recs1[i] = ctx1.Records[i].Record
	}
	if len(store.PendingToolCalls(recs1)) != 0 || !strings.Contains(string(recs1[len(recs1)-1]), `"isError":true`) {
		t.Fatalf("expected 0 pending calls and isError:true folded into context, got %s", recs1[len(recs1)-1])
	}

	// Branch 1d: user.interrupt while paused -> settles end_turn, skipDrive=true, RebuildHead == Head.
	refInt, ownInt := makeClaimedSession("nr-interrupt")
	wInt := st.sl.Bind(refInt, &ownInt)
	if _, err := wInt.Append(ctx, []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}}, contracts.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := wInt.RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use", DedupeKey: "req:c_sb_int", ToolUseID: "c_sb_int",
		Body: contracts.RawJSON(`{"tool_use_id":"c_sb_int","name":"bash","input":{},"evaluated_permission":"ask","dispatch":{"result_timeout_ms":60000}}`),
	}); err != nil {
		t.Fatal(err)
	}
	hInt, err := st.es.Head(ctx, refInt)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := wInt.AppendContext(ctx, hInt.ContextSeq, []contracts.NewEvent{{
		Type: "agent.message", Affects: "context",
		Body: contracts.RawJSON(`{"record":{"message_id":"m_int","turn_id":"t_int","message":{"role":"assistant","content":[{"type":"toolCall","id":"c_sb_int","name":"bash","arguments":{}}]}}}`),
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := wInt.Append(ctx, []contracts.NewEvent{{Type: "session.status_idle", Body: contracts.RawJSON(`{"stop_reason":{"type":"requires_action","event_ids":["c_sb_int"]}}`)}}, contracts.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.sl.PostInterrupt(ctx, refInt); err != nil {
		t.Fatal(err)
	}
	skipInt, err := runner.PrepareNonResumableDrive(ctx, st.es, st.bell, refInt, ownInt)
	if err != nil || !skipInt {
		t.Fatalf("Branch 1d: expected skipDrive=true on user.interrupt settlement, got skip=%v err=%v", skipInt, err)
	}
	assertHeadMatchesRebuild(t, st, refInt)
	hIntAfter, _ := st.es.Head(ctx, refInt)
	if hIntAfter.Status != contracts.ThreadStatusIdle || hIntAfter.SettledSeq != hIntAfter.LastSeq {
		t.Fatalf("Branch 1d: expected settled idle thread, got %+v", hIntAfter)
	}

	// Branch 2: crashed running with missing req:<id> (P only) + T \ P + existing res:<id>
	ref2, own2 := makeClaimedSession("nr-crash-p-and-tminusP")
	w2 := st.sl.Bind(ref2, &own2)
	if _, err := w2.Append(ctx, []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}}, contracts.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := w2.RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use", DedupeKey: "req:c_t_only", ToolUseID: "c_t_only",
		Body: contracts.RawJSON(`{"tool_use_id":"c_t_only","name":"bash","input":{}}`),
	}); err != nil {
		t.Fatal(err)
	}
	h2, err := st.es.Head(ctx, ref2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w2.AppendContext(ctx, h2.ContextSeq, []contracts.NewEvent{{
		Type: "agent.message", Affects: "context",
		Body: contracts.RawJSON(`{"record":{"message_id":"m2","turn_id":"t2","message":{"role":"assistant","content":[{"type":"toolCall","id":"c_p_ctx","name":"read","arguments":{"p":"1"}},{"type":"toolCall","id":"c_p_done","name":"grep","arguments":{}}]}}}`),
	}}); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.sl.PutToolResult(ctx, ref2, "c_p_done", contracts.RawJSON(`{"type":"tool_result","content":[{"type":"text","text":"pre-existing"}],"is_error":false}`), nil); err != nil || !ok {
		t.Fatalf("PutToolResult c_p_done: ok=%v err=%v", ok, err)
	}

	skip2, err := runner.PrepareNonResumableDrive(ctx, st.es, st.bell, ref2, own2)
	if err != nil || skip2 {
		t.Fatalf("Branch 2 crash recovery failed: skip=%v err=%v", skip2, err)
	}
	assertHeadMatchesRebuild(t, st, ref2)
	if backfilled, err := st.sl.ToolUse(ctx, ref2.SessionID, "c_p_ctx"); err != nil || backfilled == nil {
		t.Fatalf("expected backfilled req:c_p_ctx, err=%v", err)
	}
	if resDone, _ := st.sl.GetToolResult(ctx, ref2.SessionID, "c_p_done"); resDone == nil || !strings.Contains(string(resDone.Result), "pre-existing") {
		t.Fatalf("expected pre-existing res:c_p_done preserved, got %+v", resDone)
	}
	if resT, _ := st.sl.GetToolResult(ctx, ref2.SessionID, "c_t_only"); resT == nil {
		t.Fatalf("expected cancelled res:c_t_only")
	}
	ctx2, _ := st.sl.Context(ctx, ref2)
	for _, lr := range ctx2.Records {
		if strings.Contains(string(lr.Record), "c_t_only") {
			t.Fatalf("T \\ P call c_t_only must not be injected into context: %s", lr.Record)
		}
	}

	// Branch 3: crashed running with P = empty & T = empty -> ready to drive cleanly
	ref3, own3 := makeClaimedSession("nr-crash-empty")
	w3 := st.sl.Bind(ref3, &own3)
	if _, err := w3.Append(ctx, []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}}, contracts.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	skip3, err := runner.PrepareNonResumableDrive(ctx, st.es, st.bell, ref3, own3)
	if err != nil || skip3 {
		t.Fatalf("Branch 3 empty P crash recovery failed: skip=%v err=%v", skip3, err)
	}

	// Branch 4: user.tool_confirmation deny -> folds DeniedResult into context, RebuildHead == Head.
	ref4, own4 := makeClaimedSession("nr-deny")
	w4 := st.sl.Bind(ref4, &own4)
	if _, err := w4.Append(ctx, []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}}, contracts.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := w4.RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use", DedupeKey: "req:c_sb_deny", ToolUseID: "c_sb_deny",
		Body: contracts.RawJSON(`{"tool_use_id":"c_sb_deny","name":"bash","input":{},"evaluated_permission":"ask","dispatch":{"result_timeout_ms":60000}}`),
	}); err != nil {
		t.Fatal(err)
	}
	h4, err := st.es.Head(ctx, ref4)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w4.AppendContext(ctx, h4.ContextSeq, []contracts.NewEvent{{
		Type: "agent.message", Affects: "context",
		Body: contracts.RawJSON(`{"record":{"message_id":"m4","turn_id":"t4","message":{"role":"assistant","content":[{"type":"toolCall","id":"c_sb_deny","name":"bash","arguments":{}}]}}}`),
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := w4.Append(ctx, []contracts.NewEvent{{
		Type: "session.status_idle",
		Body: contracts.RawJSON(`{"stop_reason":{"type":"requires_action","event_ids":["c_sb_deny"]}}`),
	}}, contracts.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := st.sl.RecordToolConfirmation(ctx, ref4, "c_sb_deny", contracts.RawJSON(`{"result":"deny"}`)); err != nil {
		t.Fatal(err)
	}
	skip4, err := runner.PrepareNonResumableDrive(ctx, st.es, st.bell, ref4, own4)
	if err != nil || skip4 {
		t.Fatalf("Branch 4 deny failed: skip=%v err=%v", skip4, err)
	}
	assertHeadMatchesRebuild(t, st, ref4)
	ctx4, _ := st.sl.Context(ctx, ref4)
	if !strings.Contains(string(ctx4.Records[len(ctx4.Records)-1].Record), "Permission denied by user") {
		t.Fatalf("Branch 4: expected DeniedResult in context, got %s", ctx4.Records[len(ctx4.Records)-1].Record)
	}

	// Branch 5: sandbox remainingMs <= 0 timeout -> writes SandboxTimeoutResult and folds into context, RebuildHead == Head.
	ref5, own5 := makeClaimedSession("nr-sandbox-timeout")
	w5 := st.sl.Bind(ref5, &own5)
	if _, err := w5.Append(ctx, []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}}, contracts.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := w5.RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use", DedupeKey: "req:c_sb_to", ToolUseID: "c_sb_to",
		Body: contracts.RawJSON(`{"tool_use_id":"c_sb_to","name":"bash","input":{},"evaluated_permission":"allow","dispatch":{"result_timeout_ms":1}}`),
	}); err != nil {
		t.Fatal(err)
	}
	h5, err := st.es.Head(ctx, ref5)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w5.AppendContext(ctx, h5.ContextSeq, []contracts.NewEvent{{
		Type: "agent.message", Affects: "context",
		Body: contracts.RawJSON(`{"record":{"message_id":"m5","turn_id":"t5","message":{"role":"assistant","content":[{"type":"toolCall","id":"c_sb_to","name":"bash","arguments":{}}]}}}`),
	}}); err != nil {
		t.Fatal(err)
	}
	if _, err := w5.Append(ctx, []contracts.NewEvent{{
		Type: "session.status_yielded",
		Body: contracts.RawJSON(`{"wake_at":1}`),
	}}, contracts.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	skip5, err := runner.PrepareNonResumableDrive(ctx, st.es, st.bell, ref5, own5)
	if err != nil || skip5 {
		t.Fatalf("Branch 5 timeout failed: skip=%v err=%v", skip5, err)
	}
	assertHeadMatchesRebuild(t, st, ref5)
	ctx5, _ := st.sl.Context(ctx, ref5)
	if !strings.Contains(string(ctx5.Records[len(ctx5.Records)-1].Record), "No sandbox result for") {
		t.Fatalf("Branch 5: expected SandboxTimeoutResult in context, got %s", ctx5.Records[len(ctx5.Records)-1].Record)
	}
}

func TestPoisonPillLivenessAndGracefulShutdown(t *testing.T) {
	// Subcase A: Non-shutdown shared-driver crash ([directive:exit_process]) + co-tenant ([directive:hold_until_released]).
	// Healthy co-tenant completes in-place inside an isolated single-session driver while holding its lease;
	// poison-pill exhausts and isolates cleanly without wedging healthy co-tenants.
	holdDir := t.TempDir()
	stA := newTestStack(t, []string{"FAKE_HARNESS_HOLD_DIR=" + holdDir})
	keyA, envA, agA := seedGroupAndEnvAgent(t, stA, "grp_pp_exit", "exit@example.com", "fake-model", "")
	_, _, sCrash, _ := httpJSON(t, "POST", stA.srv.URL+"/v1/sessions", keyA, nil, map[string]any{"agent": agA, "environment_id": envA})
	_, _, sHealthy, _ := httpJSON(t, "POST", stA.srv.URL+"/v1/sessions", keyA, nil, map[string]any{"agent": agA, "environment_id": envA})
	crashSID, healthySID := sCrash["id"].(string), sHealthy["id"].(string)
	releaseHold := func() {
		if err := os.WriteFile(filepath.Join(holdDir, "release"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	waitHold := func(scopeID string) {
		t.Helper()
		for deadline := time.Now().Add(8 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if _, err := os.Stat(filepath.Join(holdDir, scopeID)); err == nil {
				return
			}
		}
		t.Fatalf("timed out waiting for the hold of scope %s", scopeID)
	}

	_, _, _, _ = httpJSON(t, "POST", stA.srv.URL+"/v1/sessions/"+healthySID+"/events", keyA, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "[directive:hold_until_released]"}}}},
	})
	waitHold(runner.ScopeID(healthySID, "main", 1, runner.FirstAttempt))
	_, _, _, _ = httpJSON(t, "POST", stA.srv.URL+"/v1/sessions/"+crashSID+"/events", keyA, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "[directive:exit_process]"}}}},
	})
	waitHold(runner.ScopeID(healthySID, "main", 1, runner.IsolatedRetry))
	releaseHold()

	hDeadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(hDeadline) {
		_, _, _, evRaw := httpJSON(t, "GET", stA.srv.URL+"/v1/sessions/"+healthySID+"/events?order=asc", keyA, nil, nil)
		if strings.Contains(evRaw, "hold released") {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	waitDBThreadStatus(t, stA, healthySID, contracts.ThreadStatusIdle)
	_, _, _, healthyEvs := httpJSON(t, "GET", stA.srv.URL+"/v1/sessions/"+healthySID+"/events?order=asc", keyA, nil, nil)
	if !strings.Contains(healthyEvs, "hold released") || !strings.Contains(healthyEvs, "_1_iso:") {
		t.Fatalf("expected co-tenant healthy session to complete in-place via _1_iso after shared driver exit, got: %s", healthyEvs)
	}
	// The lease is released just after the thread turns idle, so the counter is read until it settles.
	attHealthy := -1
	for aDeadline := time.Now().Add(3 * time.Second); attHealthy != 0 && time.Now().Before(aDeadline); time.Sleep(20 * time.Millisecond) {
		if err := stA.db.QueryRow(`SELECT attempts FROM run_leases WHERE session_id = ? AND thread_id = 'main'`, healthySID).Scan(&attHealthy); err != nil {
			t.Fatal(err)
		}
	}
	if attHealthy != 0 {
		t.Fatalf("expected healthy co-tenant attempts reset to 0, got %d", attHealthy)
	}
	waitRetriesExhausted(t, stA, keyA, crashSID)

	// Subcase B: Liveness watchdog kills hung driver process ([directive:hang_ping]) and settles cleanly.
	stWatch := newTestStack(t, nil)
	stWatch.driverPool.SetLiveness(60*time.Millisecond, 180*time.Millisecond)
	keyW, envW, agW := seedGroupAndEnvAgent(t, stWatch, "grp_watch", "watch@example.com", "fake-model", "")
	_, _, sHang, _ := httpJSON(t, "POST", stWatch.srv.URL+"/v1/sessions", keyW, nil, map[string]any{"agent": agW, "environment_id": envW})
	hangSID := sHang["id"].(string)
	_, _, _, _ = httpJSON(t, "POST", stWatch.srv.URL+"/v1/sessions/"+hangSID+"/events", keyW, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "[directive:hang_ping]"}}}},
	})
	waitRetriesExhausted(t, stWatch, keyW, hangSID)

	// Subcase C: Graceful shutdown with FAKE_HARNESS_HANG_CANCEL=1 restores attempts=0 on co-tenant
	// and Runner2 resumes cleanly.
	stShut := newTestStack(t, []string{"FAKE_HARNESS_HANG_CANCEL=1"})
	keyS, envS, agS := seedGroupAndEnvAgent(t, stShut, "grp_pp_shut", "shut@example.com", "fake-model", "")
	_, _, sA, _ := httpJSON(t, "POST", stShut.srv.URL+"/v1/sessions", keyS, nil, map[string]any{"agent": agS, "environment_id": envS})
	_, _, sB, _ := httpJSON(t, "POST", stShut.srv.URL+"/v1/sessions", keyS, nil, map[string]any{"agent": agS, "environment_id": envS})
	idA, idB := sA["id"].(string), sB["id"].(string)

	_, _, _, _ = httpJSON(t, "POST", stShut.srv.URL+"/v1/sessions/"+idA+"/events", keyS, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "[directive:hang_cancel]"}}}},
	})
	_, _, _, _ = httpJSON(t, "POST", stShut.srv.URL+"/v1/sessions/"+idB+"/events", keyS, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "[directive:slow_hold]"}}}},
	})
	waitSessionStatus(t, stShut, keyS, idA, "running")
	waitSessionStatus(t, stShut, keyS, idB, "running")

	shCtx, shCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shCancel()
	stShut.cancelRun()
	_ = stShut.runner.Shutdown(shCtx)

	var attB int
	var leaseB sql.NullInt64
	if err := stShut.db.QueryRow(`SELECT attempts, lease_until FROM run_leases WHERE session_id = ? AND thread_id = 'main'`, idB).Scan(&attB, &leaseB); err != nil {
		t.Fatalf("query co-tenant B lease: %v", err)
	}
	if attB != 0 || !leaseB.Valid {
		t.Fatalf("expected co-tenant %s attempts restored to 0 and lease immediately reclaimable, got attempts=%d lease=%v", idB, attB, leaseB)
	}

	// Replace slow_hold with quick message and start Runner2 -> resumes without burning attempts.
	_, _, _, _ = httpJSON(t, "POST", stShut.srv.URL+"/v1/sessions/"+idB+"/events", keyS, nil, map[string]any{
		"events": []map[string]any{{"type": "user.interrupt"}},
	})
	cb2 := harness.HostCallbacks{
		Log: stShut.sl, Agents: stShut.agents, Skills: stShut.skills, Previews: stShut.previews,
		GroupOf: func(c context.Context, sessionID string) (string, error) {
			r, err := stShut.sessions.GetSessionRouting(c, sessionID)
			if err != nil {
				return "", err
			}
			return r.GroupID, nil
		},
	}
	dp2 := harness.NewDriverPool(stShut.harnesses, cb2, nil)
	r2 := runner.New(runner.Config{LeaseMs: 5000, HoldMs: 5000, MaxAttempts: 3, MaxConcurrency: 4}, stShut.es, stShut.rq, stShut.bell, stShut.sessions, stShut.agents, stShut.models, stShut.harnesses, dp2)
	r2Ctx, r2Cancel := context.WithCancel(context.Background())
	go func() { _ = r2.Start(r2Ctx) }()
	defer func() {
		c2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel2()
		r2Cancel()
		_ = r2.Shutdown(c2)
	}()

	waitSessionStatus(t, stShut, keyS, idB, "idle")
	_, _, _, _ = httpJSON(t, "POST", stShut.srv.URL+"/v1/sessions/"+idB+"/events", keyS, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "resumed after shutdown"}}}},
	})
	waitDBThreadStatus(t, stShut, idB, contracts.ThreadStatusIdle)
	var att2 int
	if err := stShut.db.QueryRow(`SELECT attempts FROM run_leases WHERE session_id = ? AND thread_id = 'main'`, idB).Scan(&att2); err != nil {
		t.Fatalf("query att2: %v", err)
	}
	if att2 != 0 {
		t.Fatalf("expected Runner2 to finish idB cleanly with attempts=0, got %d", att2)
	}
}

func TestSSEResumeAndAuthSecurity(t *testing.T) {
	st := newTestStack(t, nil)
	key, envID, agentID := seedGroupAndEnvAgent(t, st, "grp_sse", "sse@example.com", "fake-model", "")
	keyOther, envOther, agOther := seedGroupAndEnvAgent(t, st, "grp_other", "other@example.com", "fake-model", "")
	_, _, srOther, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", keyOther, nil, map[string]any{"agent": agOther, "environment_id": envOther})
	otherSID := srOther["id"].(string)

	// 1. SSE Last-Event-ID resume skips earlier events.
	_, _, sr, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", key, nil, map[string]any{"agent": agentID, "environment_id": envID})
	sid := sr["id"].(string)
	_, _, _, _ = httpJSON(t, "POST", st.srv.URL+"/cma/v1/sessions/"+sid+"/events", key, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "turn one"}}}},
	})
	deadline1 := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline1) {
		_, _, _, raw1 := httpJSON(t, "GET", st.srv.URL+"/cma/v1/sessions/"+sid+"/events?order=asc", key, nil, nil)
		if strings.Contains(raw1, `"type":"session.status_idle"`) {
			break
		}
		time.Sleep(40 * time.Millisecond)
	}
	_, _, evs, _ := httpJSON(t, "GET", st.srv.URL+"/cma/v1/sessions/"+sid+"/events?order=asc", key, nil, nil)
	items := evs["data"].([]any)
	if len(items) < 2 {
		t.Fatalf("expected >= 2 events, got %d", len(items))
	}
	firstID := items[0].(map[string]any)["id"].(string)

	sseCtx, sseCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer sseCancel()
	req, _ := http.NewRequestWithContext(sseCtx, "GET", st.srv.URL+"/cma/v1/sessions/"+sid+"/events/stream", nil)
	req.Header.Set("x-api-key", key)
	req.Header.Set("Last-Event-ID", firstID)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE resume: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 on SSE resume, got %d", resp.StatusCode)
	}
	sawResumeIdle := false
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		line := sc.Text()
		if line == "id: "+firstID {
			t.Fatalf("Last-Event-ID %s must not be re-emitted", firstID)
		}
		if strings.Contains(line, `"type":"session.status_idle"`) {
			sawResumeIdle = true
			break
		}
	}
	if !sawResumeIdle {
		t.Fatalf("SSE resume never received session.status_idle")
	}

	// 2. StaticKeyAuthProvider ignores caller X-Group-Id and strips forged identity headers on x-api-key and Bearer.
	staticAuth := store.NewStaticKeyAuthProvider(map[string]contracts.AuthPrincipal{
		"sk-static-grp": {GroupID: "grp_sse", SubjectID: "static_sub"},
	})
	staticSrv := httptest.NewServer((&api.ControlPlane{
		Events: st.es, Log: st.sl, Doorbell: st.bell, Previews: st.previews,
		Agents: st.agents, Envs: st.envs, Sessions: st.sessions, Models: st.models,
		Idempotency: st.idem, Auth: staticAuth, Harnesses: st.harnesses, AnswerPool: st.answerPool,
	}).Handler())
	defer staticSrv.Close()

	for _, hdrs := range []map[string]string{
		{"x-api-key": "sk-static-grp", "X-Group-Id": "grp_other", "x-verified-user": "spoof", "x-ma-verified-group": "grp_other"},
		{"Authorization": "Bearer sk-static-grp", "X-Group-Id": "grp_other", "x-verified-user": "spoof", "x-ma-verified-group": "grp_other"},
	} {
		stCode, stSess, _ := httpJSONNoKey(t, "GET", staticSrv.URL+"/cma/v1/sessions/"+sid, hdrs, nil)
		if stCode != 200 || stSess["id"] != sid {
			t.Fatalf("static-key auth failed with hdrs %v: %d %v", hdrs, stCode, stSess)
		}
		cgCode, _, _ := httpJSONNoKey(t, "GET", staticSrv.URL+"/cma/v1/sessions/"+otherSID, hdrs, nil)
		if cgCode != 404 {
			t.Fatalf("static-key with X-Group-Id=grp_other must NOT switch tenant, expected 404 got %d", cgCode)
		}
	}
	if badCode, _, _ := httpJSONNoKey(t, "GET", staticSrv.URL+"/cma/v1/sessions/"+sid, map[string]string{"x-api-key": "sk-invalid"}, nil); badCode != 401 {
		t.Fatalf("expected 401 for invalid static key, got %d", badCode)
	}

	// 3. HTTPAuthProvider allow (200) and deny (401), plus forged header stripping verified by callback server.
	extAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Credential struct {
				Scheme string `json:"scheme"`
				Value  string `json:"value"`
			} `json:"credential"`
			Headers map[string][]string `json:"headers"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		for k := range req.Headers {
			lk := strings.ToLower(k)
			if strings.HasPrefix(lk, "x-verified-") || strings.HasPrefix(lk, "x-ma-verified-") {
				t.Errorf("forged header %s leaked into HTTPAuthProvider payload", k)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		if req.Credential.Value != "ext-token-1" {
			_, _ = w.Write([]byte(`{"allow":false}`))
			return
		}
		_, _ = w.Write([]byte(`{"allow":true,"group_id":"grp_sse","principal":{"id":"ext_u","type":"user"},"role":"admin","ttl_seconds":30}`))
	}))
	defer extAuth.Close()
	httpAuth := store.NewHTTPAuthProvider(extAuth.URL, extAuth.Client(), 64, nil)
	httpAuthSrv := httptest.NewServer((&api.ControlPlane{
		Events: st.es, Log: st.sl, Doorbell: st.bell, Previews: st.previews,
		Agents: st.agents, Envs: st.envs, Sessions: st.sessions, Models: st.models,
		Idempotency: st.idem, Auth: httpAuth, Harnesses: st.harnesses, AnswerPool: st.answerPool,
	}).Handler())
	defer httpAuthSrv.Close()

	haCode, haSess, _ := httpJSONNoKey(t, "GET", httpAuthSrv.URL+"/v1/sessions/"+sid, map[string]string{
		"Authorization": "Bearer ext-token-1", "x-verified-user": "spoof", "x-ma-verified-group": "grp_other",
	}, nil)
	if haCode != 200 || haSess["id"] != sid {
		t.Fatalf("HTTPAuthProvider control-plane allow failed: %d %v", haCode, haSess)
	}
	hdCode, _, _ := httpJSONNoKey(t, "GET", httpAuthSrv.URL+"/v1/sessions/"+sid, map[string]string{"Authorization": "Bearer ext-denied"}, nil)
	if hdCode != 401 {
		t.Fatalf("HTTPAuthProvider deny expected 401, got %d", hdCode)
	}
}
