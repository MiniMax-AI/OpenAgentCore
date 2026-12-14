package integration_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/dispatcher"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/runner"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
)

func TestG66OTelMetricsReadyzTraceCtxAndOTLPExport(t *testing.T) {
	var otlpMu sync.Mutex
	var otlpPayloads []string
	otlpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		otlpMu.Lock()
		otlpPayloads = append(otlpPayloads, string(b))
		otlpMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer otlpSrv.Close()

	st := newTestStack(t, nil)
	tel := telemetry.New(telemetry.Config{
		ServiceName:      "oac-otel-test",
		MetricsEnabled:   true,
		OTLPEndpoint:     otlpSrv.URL,
		TraceSampleRatio: 1.0,
	})
	st.cp.DB = st.db
	st.cp.Telemetry = tel
	st.cp.EdgeDispatchers = store.NewEdgeDispatcherStore(st.db)
	st.runner.SetTelemetry(tel)

	// Re-mount handler with Telemetry enabled.
	telSrv := httptest.NewServer(st.cp.Handler())
	defer telSrv.Close()

	key, envID, agentID := seedGroupAndEnvAgent(t, st, "grp_otel", "otel@example.com", "fake-model", "")

	// 1. /healthz & /readyz
	for _, path := range []string{"/healthz", "/readyz"} {
		resp, err := http.Get(telSrv.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s expected 200, got %d", path, resp.StatusCode)
		}
	}

	// 2. Create session & post event with W3C traceparent
	code, _, sessObj, raw := httpJSON(t, "POST", telSrv.URL+"/v1/sessions", key, nil, map[string]any{
		"agent":          agentID,
		"environment_id": envID,
	})
	if code != 200 {
		t.Fatalf("create session: %d %s", code, raw)
	}
	sid := sessObj["id"].(string)

	traceID := "4bf92f3577b34da6a3ce929d0e0e4736"
	inTP := "00-" + traceID + "-00f067aa0ba902b7-01"
	code, hdrs, _, raw := httpJSON(t, "POST", telSrv.URL+"/v1/sessions/"+sid+"/events", key, map[string]string{
		"traceparent": inTP,
	}, map[string]any{
		"events": []map[string]any{{
			"type": "user.message",
			"content": []map[string]any{{
				"type": "text",
				"text": "otel trace check",
			}},
		}},
	})
	if code != 200 {
		t.Fatalf("post event: %d %s", code, raw)
	}
	outTP := hdrs.Get("traceparent")
	if !strings.Contains(outTP, traceID) {
		t.Fatalf("expected echoed traceparent carrying %s, got %q", traceID, outTP)
	}

	// 3. Verify events.trace_ctx persisted in MySQL
	var storedTP string
	if err := st.db.QueryRowContext(context.Background(),
		`SELECT COALESCE(MAX(trace_ctx), '') FROM events WHERE session_id = ? AND trace_ctx IS NOT NULL`,
		sid,
	).Scan(&storedTP); err != nil {
		t.Fatalf("query events.trace_ctx: %v", err)
	}
	if !strings.Contains(storedTP, traceID) {
		t.Fatalf("expected events.trace_ctx to contain %s, got %q", traceID, storedTP)
	}

	// 4. Verify /metrics exposition and low-cardinality label guard
	mResp, err := http.Get(telSrv.URL + "/metrics")
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	mBytes, _ := io.ReadAll(mResp.Body)
	mResp.Body.Close()
	if mResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics expected 200, got %d", mResp.StatusCode)
	}
	metricsText := string(mBytes)
	for _, want := range []string{"ma_server_http_request_duration_ms", "ma_server_http_request_total"} {
		if !strings.Contains(metricsText, want) {
			t.Fatalf("/metrics missing %q", want)
		}
	}
	for _, forbidden := range []string{"group_id=", "session_id=", "sandbox_id=", "error_message=", "tool_name="} {
		if strings.Contains(metricsText, forbidden) {
			t.Fatalf("/metrics leaked forbidden high-cardinality label %q", forbidden)
		}
	}

	// 5. Verify async OTLP trace span flush on Shutdown
	shCtx, shCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shCancel()
	if err := tel.Shutdown(shCtx); err != nil {
		t.Fatalf("tel.Shutdown: %v", err)
	}
	otlpMu.Lock()
	joined := strings.Join(otlpPayloads, "\n")
	otlpMu.Unlock()
	if !strings.Contains(joined, `"resourceSpans"`) || !strings.Contains(joined, traceID) {
		t.Fatalf("expected OTLP collector to receive span with traceId %s, got: %s", traceID, joined)
	}

	// 6. Disabled OTel makes zero outbound calls and returns 404 on /metrics
	disabledTel := telemetry.New(telemetry.Config{ServiceName: "disabled"})
	stDisabled := newTestStack(t, nil)
	stDisabled.cp.DB = stDisabled.db
	stDisabled.cp.Telemetry = disabledTel
	dSrv := httptest.NewServer(stDisabled.cp.Handler())
	defer dSrv.Close()
	dResp, err := http.Get(dSrv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	dResp.Body.Close()
	if dResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on /metrics when exporter disabled, got %d", dResp.StatusCode)
	}
}

func TestG66ModeBAndModeCRemoteDispatcherZeroMySQL(t *testing.T) {
	decl, err := harness.MiniMaxCodeDeclaration(harness.MiniMaxCodeOptions{})
	if err != nil {
		t.Fatalf("MiniMaxCodeDeclaration: %v", err)
	}
	ctx := context.Background()

	// Mock Anthropic SSE upstream executing one bash command inside FakeSandbox.
	var llmMu sync.Mutex
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		llmMu.Lock()
		defer llmMu.Unlock()
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(rawBody, &req)
		hasToolResult := false
		var outText string
		for _, m := range req.Messages {
			arr, _ := m.Content.([]any)
			for _, b := range arr {
				bm, _ := b.(map[string]any)
				if bm["type"] == "tool_result" {
					hasToolResult = true
					outText = strings.TrimSpace(strings.ReplaceAll(strings.Join([]string{bm["content"].(string)}, ""), "\n", " "))
				}
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if !hasToolResult {
			_, _ = io.WriteString(w, sseAnthropicToolUse("tu_mode_c_1", "bash", map[string]any{
				"command": "echo MODE_C_SANDBOX_OK",
			}))
			return
		}
		_, _ = io.WriteString(w, sseAnthropicText("FINAL_MODE_C: "+outText))
	}))
	defer llmSrv.Close()

	st := newTestStack(t, nil, decl)
	st.cancelRun()
	_ = st.runner.Shutdown(ctx)

	workSecret := []byte("mode-c-work-secret-0123456789abcd")
	internalKey := "mode-c-internal-rpc-key"

	wq := store.NewWorkQueue(st.db, st.es, st.sl, st.bell, store.WorkQueueOptions{
		WorkSecret:         workSecret,
		Vaults:             st.vaults,
		ReclaimOlderThanMs: 5_000,
		HandoffWaitMs:      15_000,
		LeaseMs:            5_000,
		PollFallback:       40 * time.Millisecond,
		HarnessResolver: func(id, ver string) (contracts.HarnessDeclaration, bool) {
			return st.harnesses.Get(id, ver)
		},
	})
	tel := telemetry.New(telemetry.Config{ServiceName: "mode-c-test", MetricsEnabled: true, TraceSampleRatio: 1.0})

	st.cp.DB = st.db
	st.cp.WorkQueue = wq
	st.cp.Telemetry = tel
	st.cp.InternalKey = []byte(internalKey)

	pubSrv := httptest.NewServer(st.cp.Handler())
	defer pubSrv.Close()

	rpcSrv := api.NewRPCServer(st.db, st.es, st.sl, st.bell, st.previews, st.agents, st.skills, st.rq, workSecret)
	rpcSrv.WorkQueue = wq
	rpcSrv.Memory = st.memory
	rpcSrv.Telemetry = tel
	rpcSrv.InternalKey = internalKey
	defer rpcSrv.RingFeed.Close()
	rpcHTTP := httptest.NewServer(rpcSrv)
	defer rpcHTTP.Close()

	workerSrv := api.NewWorkerRPCServer(st.db, st.es, st.sl, st.bell, wq, workSecret)
	workerSrv.PollWait = 40 * time.Millisecond
	workerHTTP := httptest.NewServer(workerSrv)
	defer workerHTTP.Close()

	// Decoupled Runner
	decoupledRunner := runner.New(runner.Config{
		OwnerID:         "runner-mode-c-1",
		LeaseMs:         5_000,
		HoldMs:          500,
		ResultTimeoutMs: 15_000,
		MaxAttempts:     3,
		MaxConcurrency:  4,
	}, st.es, st.rq, st.bell, st.sessions, st.agents, st.models, st.harnesses, st.driverPool)
	decoupledRunner.SetTelemetry(tel)
	runCtx, cancelRun := context.WithCancel(ctx)
	defer func() {
		cancelRun()
		_ = decoupledRunner.Shutdown(context.Background())
	}()
	go func() { _ = decoupledRunner.Start(runCtx) }()

	// Decoupled Zero-MySQL Dispatcher (RemoteWorkQueue + FileSandboxTable)
	prov, err := sandbox.NewFakeSandboxProvider(sandbox.FakeSandboxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer prov.Close()
	statePath := filepath.Join(t.TempDir(), "sandboxes.json")
	fileTable, err := dispatcher.NewFileSandboxTable(statePath, nil)
	if err != nil {
		t.Fatal(err)
	}
	rwq := dispatcher.NewRemoteWorkQueue(rpcHTTP.URL, internalKey, rpcHTTP.Client())
	disp := dispatcher.NewWithStateStore(dispatcher.Config{
		Owner:           "disp-mode-c-1",
		WorkerRPCURL:    workerHTTP.URL + "/rpc",
		ProviderName:    "fake",
		Telemetry:       tel,
		RebuildReporter: rwq.ReportDegradedRebuild,
		MemorySyncer:    rwq,
	}, rwq, prov, fileTable)
	workerSrv.OnToolResult = disp.SyncSessionMemories

	dispCtx, cancelDisp := context.WithCancel(ctx)
	defer cancelDisp()
	go func() { _ = disp.Start(dispCtx) }()

	// Seed user + model + env + agent + session
	u, _, err := st.builtin.CreateUser(ctx, "modec@example.com", "pass1234", "grp_modec")
	if err != nil {
		t.Fatal(err)
	}
	ak, err := st.builtin.CreateAPIKey(ctx, "grp_modec", u.UserID, "modec", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.models.Put(ctx, "grp_modec", store.ModelConfigInput{
		ModelAlias:    "mock-c",
		ProviderType:  "anthropic-messages",
		UpstreamModel: "mock-c",
		BaseURL:       llmSrv.URL,
		APIKey:        "sk-modec",
	}); err != nil {
		t.Fatal(err)
	}
	code, _, envResp, raw := httpJSON(t, "POST", pubSrv.URL+"/v1/environments", ak.PlainKey, nil, map[string]any{
		"name":   "cloud-c",
		"config": map[string]any{"type": "cloud"},
	})
	if code != 200 {
		t.Fatalf("create env: %d %s", code, raw)
	}
	code, _, agResp, raw := httpJSON(t, "POST", pubSrv.URL+"/v1/agents", ak.PlainKey, nil, map[string]any{
		"name":    "AgentC",
		"model":   map[string]any{"id": "mock-c"},
		"harness": map[string]any{"id": decl.ID, "version": decl.Version},
		"tools":   []map[string]any{{"type": "agent_toolset_20260401"}},
	})
	if code != 200 {
		t.Fatalf("create agent: %d %s", code, raw)
	}
	code, _, sessResp, raw := httpJSON(t, "POST", pubSrv.URL+"/v1/sessions", ak.PlainKey, nil, map[string]any{
		"agent":          agResp["id"],
		"environment_id": envResp["id"],
	})
	if code != 200 {
		t.Fatalf("create session: %d %s", code, raw)
	}
	sid := sessResp["id"].(string)

	// Verify read-only GET /v1/work/{id}/sandbox-spec with InternalKey
	specReq, _ := http.NewRequest(http.MethodGet, pubSrv.URL+"/v1/work/"+sid+"/sandbox-spec", nil)
	specReq.Header.Set("Authorization", "Bearer "+internalKey)
	specResp, err := http.DefaultClient.Do(specReq)
	if err != nil {
		t.Fatal(err)
	}
	specResp.Body.Close()
	if specResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on sandbox-spec with internal key, got %d", specResp.StatusCode)
	}

	// Drive turn via HTTP POST event & wait for idle + assistant message
	code, _, _, raw = httpJSON(t, "POST", pubSrv.URL+"/v1/sessions/"+sid+"/events", ak.PlainKey, nil, map[string]any{
		"events": []map[string]any{{
			"type":    "user.message",
			"content": []map[string]any{{"type": "text", "text": "run mode c bash"}},
		}},
	})
	if code != 200 {
		t.Fatalf("post user message: %d %s", code, raw)
	}

	deadline := time.Now().Add(20 * time.Second)
	var eventsBody string
	for time.Now().Before(deadline) {
		c, _, _, body := httpJSON(t, "GET", pubSrv.URL+"/v1/sessions/"+sid+"/events", ak.PlainKey, nil, nil)
		if c == 200 && strings.Contains(body, "FINAL_MODE_C") && strings.Contains(body, "MODE_C_SANDBOX_OK") {
			eventsBody = body
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if eventsBody == "" {
		t.Fatalf("timed out waiting for Mode C decoupled turn result; rows=%v", func() any {
			rows, _ := fileTable.ListBySession(ctx, sid)
			return rows
		}())
	}
	if rows, rErr := fileTable.ListBySession(ctx, sid); rErr != nil || len(rows) == 0 {
		t.Fatalf("expected FileSandboxTable row for %s, got %+v err=%v", sid, rows, rErr)
	}
}

func TestG66ModeDSelfHostedEdgeTenantIsolation(t *testing.T) {
	decl, err := harness.MiniMaxCodeDeclaration(harness.MiniMaxCodeOptions{})
	if err != nil {
		t.Fatalf("MiniMaxCodeDeclaration: %v", err)
	}
	ctx := context.Background()

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rawBody, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Content any `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(rawBody, &req)
		hasToolResult := false
		for _, m := range req.Messages {
			arr, _ := m.Content.([]any)
			for _, b := range arr {
				bm, _ := b.(map[string]any)
				if bm["type"] == "tool_result" {
					hasToolResult = true
				}
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if !hasToolResult {
			_, _ = io.WriteString(w, sseAnthropicToolUse("tu_mode_d_1", "bash", map[string]any{
				"command": "echo MODE_D_VPC_OK",
			}))
			return
		}
		_, _ = io.WriteString(w, sseAnthropicText("MODE_D_EDGE_DONE"))
	}))
	defer llmSrv.Close()

	st := newTestStack(t, nil, decl)
	st.cancelRun()
	_ = st.runner.Shutdown(ctx)

	workSecret := []byte("mode-d-work-secret-0123456789abcd")
	internalKey := "mode-d-internal-key"
	edg := store.NewEdgeDispatcherStore(st.db)

	wq := store.NewWorkQueue(st.db, st.es, st.sl, st.bell, store.WorkQueueOptions{
		WorkSecret:         workSecret,
		ReclaimOlderThanMs: 5_000,
		HandoffWaitMs:      15_000,
		LeaseMs:            5_000,
		PollFallback:       40 * time.Millisecond,
		HarnessResolver: func(id, ver string) (contracts.HarnessDeclaration, bool) {
			return st.harnesses.Get(id, ver)
		},
	})

	st.cp.DB = st.db
	st.cp.WorkQueue = wq
	st.cp.EdgeDispatchers = edg
	st.cp.InternalKey = []byte(internalKey)

	pubSrv := httptest.NewServer(st.cp.Handler())
	defer pubSrv.Close()

	rpcSrv := api.NewRPCServer(st.db, st.es, st.sl, st.bell, st.previews, st.agents, st.skills, st.rq, workSecret)
	rpcSrv.WorkQueue = wq
	rpcSrv.EdgeDispatchers = edg
	rpcSrv.Memory = st.memory
	rpcSrv.InternalKey = internalKey
	defer rpcSrv.RingFeed.Close()
	rpcHTTP := httptest.NewServer(rpcSrv)
	defer rpcHTTP.Close()

	workerSrv := api.NewWorkerRPCServer(st.db, st.es, st.sl, st.bell, wq, workSecret)
	workerSrv.PollWait = 40 * time.Millisecond
	workerHTTP := httptest.NewServer(workerSrv)
	defer workerHTTP.Close()

	decRun := runner.New(runner.Config{
		OwnerID:         "runner-mode-d",
		LeaseMs:         5_000,
		HoldMs:          500,
		ResultTimeoutMs: 15_000,
		MaxAttempts:     3,
		MaxConcurrency:  4,
	}, st.es, st.rq, st.bell, st.sessions, st.agents, st.models, st.harnesses, st.driverPool)
	runCtx, cancelRun := context.WithCancel(ctx)
	defer func() {
		cancelRun()
		_ = decRun.Shutdown(context.Background())
	}()
	go func() { _ = decRun.Start(runCtx) }()

	// Seed Tenant A and Tenant B
	seedTenant := func(gid, email string) (key, agentID string) {
		u, _, err := st.builtin.CreateUser(ctx, email, "pass1234", gid)
		if err != nil {
			t.Fatal(err)
		}
		ak, err := st.builtin.CreateAPIKey(ctx, gid, u.UserID, "k", 0)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.models.Put(ctx, gid, store.ModelConfigInput{
			ModelAlias:    "mock-d",
			ProviderType:  "anthropic-messages",
			UpstreamModel: "mock-d",
			BaseURL:       llmSrv.URL,
			APIKey:        "sk-moded",
		}); err != nil {
			t.Fatal(err)
		}
		c, _, ag, raw := httpJSON(t, "POST", pubSrv.URL+"/v1/agents", ak.PlainKey, nil, map[string]any{
			"name":    "AgentD",
			"model":   map[string]any{"id": "mock-d"},
			"harness": map[string]any{"id": decl.ID, "version": decl.Version},
			"tools":   []map[string]any{{"type": "agent_toolset_20260401"}},
		})
		if c != 200 {
			t.Fatalf("create agent %s: %d %s", gid, c, raw)
		}
		return ak.PlainKey, ag["id"].(string)
	}
	keyA, agA := seedTenant("grp_edg_a", "edge-a@example.com")
	keyB, agB := seedTenant("grp_edg_b", "edge-b@example.com")

	mkEnv := func(key, name, envType string) string {
		c, _, e, raw := httpJSON(t, "POST", pubSrv.URL+"/v1/environments", key, nil, map[string]any{
			"name":   name,
			"config": map[string]any{"type": envType},
		})
		if c != 200 {
			t.Fatalf("create env %s: %d %s", name, c, raw)
		}
		return e["id"].(string)
	}
	envASelf := mkEnv(keyA, "vpc-a", "self_hosted")
	envACloud := mkEnv(keyA, "cloud-a", "cloud")
	envBSelf := mkEnv(keyB, "vpc-b", "self_hosted")

	mkSess := func(key, agID, envID string) string {
		c, _, s, raw := httpJSON(t, "POST", pubSrv.URL+"/v1/sessions", key, nil, map[string]any{
			"agent":          agID,
			"environment_id": envID,
		})
		if c != 200 {
			t.Fatalf("create sess: %d %s", c, raw)
		}
		return s["id"].(string)
	}
	sessASelf := mkSess(keyA, agA, envASelf)
	sessACloud := mkSess(keyA, agA, envACloud)
	sessBSelf := mkSess(keyB, agB, envBSelf)

	// Mint edge token for Tenant A
	c, _, edgObj, raw := httpJSON(t, "POST", pubSrv.URL+"/v1/edge_dispatchers", keyA, nil, map[string]any{
		"name": "tenant-a-vpc",
	})
	if c != 200 {
		t.Fatalf("POST /v1/edge_dispatchers: %d %s", c, raw)
	}
	edgeToken, _ := edgObj["token"].(string)
	edgeID := edgObj["id"].(string)
	if !strings.HasPrefix(edgeToken, "oac_edge_") {
		t.Fatalf("expected oac_edge_ token, got %q", edgeToken)
	}

	// Verify GET /v1/work/{id}/sandbox-spec scoping for Tenant A's edge token
	checkSpec := func(sid string, wantCode int) {
		req, _ := http.NewRequest(http.MethodGet, pubSrv.URL+"/v1/work/"+sid+"/sandbox-spec", nil)
		req.Header.Set("Authorization", "Bearer "+edgeToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != wantCode {
			t.Fatalf("GET /v1/work/%s/sandbox-spec got %d want %d", sid, resp.StatusCode, wantCode)
		}
	}
	checkSpec(sessASelf, http.StatusOK)
	checkSpec(sessACloud, http.StatusForbidden)
	checkSpec(sessBSelf, http.StatusForbidden)

	// Start Tenant A's edge Dispatcher (outbound-only via RemoteWorkQueue + FileSandboxTable)
	prov, err := sandbox.NewFakeSandboxProvider(sandbox.FakeSandboxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer prov.Close()
	edgeTable, err := dispatcher.NewFileSandboxTable(filepath.Join(t.TempDir(), "edge.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	edgeRWQ := dispatcher.NewRemoteWorkQueue(rpcHTTP.URL, edgeToken, rpcHTTP.Client())
	edgeDisp := dispatcher.NewWithStateStore(dispatcher.Config{
		Owner:        "edge-disp-a",
		WorkerRPCURL: workerHTTP.URL + "/rpc",
		PollScope:    contracts.WorkPollScope{EnvironmentType: "self_hosted"},
	}, edgeRWQ, prov, edgeTable)
	edgeCtx, cancelEdge := context.WithCancel(ctx)
	defer cancelEdge()
	go func() { _ = edgeDisp.Start(edgeCtx) }()

	// Drive Tenant A's self_hosted session through edge dispatcher
	c, _, _, raw = httpJSON(t, "POST", pubSrv.URL+"/v1/sessions/"+sessASelf+"/events", keyA, nil, map[string]any{
		"events": []map[string]any{{
			"type":    "user.message",
			"content": []map[string]any{{"type": "text", "text": "run inside tenant vpc"}},
		}},
	})
	if c != 200 {
		t.Fatalf("post user message self_hosted: %d %s", c, raw)
	}

	deadline := time.Now().Add(20 * time.Second)
	done := false
	for time.Now().Before(deadline) {
		gc, _, _, body := httpJSON(t, "GET", pubSrv.URL+"/v1/sessions/"+sessASelf+"/events", keyA, nil, nil)
		if gc == 200 && strings.Contains(body, "MODE_D_EDGE_DONE") {
			done = true
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !done {
		t.Fatal("timed out waiting for Mode D edge turn completion")
	}

	// Revoke edge token and confirm immediate lockout on both /sandbox-spec and /rpc
	c, _, _, raw = httpJSON(t, "DELETE", pubSrv.URL+"/v1/edge_dispatchers/"+edgeID, keyA, nil, nil)
	if c != 200 {
		t.Fatalf("DELETE /v1/edge_dispatchers/%s: %d %s", edgeID, c, raw)
	}
	checkSpec(sessASelf, http.StatusUnauthorized)
	if _, err := edgeRWQ.Inspect(ctx, []string{sessASelf}); err == nil {
		t.Fatal("expected RemoteWorkQueue.Inspect to fail after edge token revocation")
	}
}
