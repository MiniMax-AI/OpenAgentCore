package integration_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/config"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/policy"
	"github.com/MiniMax-AI/OpenAgentCore/internal/runner"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
	"github.com/MiniMax-AI/OpenAgentCore/internal/webhooks"
)

func TestG8ConfigLoaderAndWiring(t *testing.T) {
	var guardCalls atomic.Int32
	guardSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		guardCalls.Add(1)
		var req struct {
			Action string `json:"action"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Action == policy.ActionSessionSendInput {
			_ = json.NewEncoder(w).Encode(map[string]any{"allow": false, "reason": "blocked by ma.yaml guard"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"allow": true})
	}))
	defer guardSrv.Close()

	var safetyCalls atomic.Int32
	safetySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		safetyCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"action": "pass"})
	}))
	defer safetySrv.Close()

	authSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Credential struct {
				Value string `json:"value"`
			} `json:"credential"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Credential.Value != "tok-123" {
			_ = json.NewEncoder(w).Encode(map[string]any{"allow": false, "status": 401})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"allow":    true,
			"group_id": "grp_http_auth",
			"principal": map[string]any{
				"id":   "sub_http",
				"type": "user",
			},
		})
	}))
	defer authSrv.Close()

	yamlBody := `
auth:
  use: static-key
  with:
    key: sk-g8-static-primary
    group_id: grp_g8_yaml
    subject_id: sub_yaml
    keys:
      sk-g8-static-secondary:
        group_id: grp_g8_yaml
        subject_id: sub_yaml_2

limits:
  qps: 100
  max_running_sessions: 5
  max_sse: 10
  max_storage_bytes: 1048576

guards:
  - use: http
    name: g8-policy
    on:
      - session.create
      - session.send_input
    cache_ttl: 0s
    fail_mode: closed
    with:
      url: ` + guardSrv.URL + `
      timeout: 2s

safety:
  provider: http
  fail_mode: closed
  with:
    url: ` + safetySrv.URL + `
    timeout: 2s

usage:
  exporters:
    - use: http
      with:
        url: https://usage.example.invalid/ingest

webhooks:
  allow_private_ips: true

automations:
  enabled: true
  min_interval_seconds: 60
  max_per_group: 20

telemetry:
  service_name: oac-g8-yaml
  metrics_exporter: prometheus
  trace_sample_ratio: 1.0
`
	cfgPath := filepath.Join(t.TempDir(), "ma.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(cfgPath)
	if err != nil {
		t.Fatalf("LoadFile valid ma.yaml: %v", err)
	}
	if cfg.Limits.MaxRunningSessions != 5 || cfg.Automations.MaxPerGroup != 20 || !cfg.Webhooks.AllowPrivateIPs {
		t.Fatalf("unexpected parsed config values: %+v", cfg)
	}
	if cfg.Telemetry.ServiceName != "oac-g8-yaml" || cfg.Telemetry.TraceSampleRatio == nil || *cfg.Telemetry.TraceSampleRatio != 1.0 {
		t.Fatalf("unexpected telemetry config: %+v", cfg.Telemetry)
	}

	// Wire parsed config into ControlPlane (static-key + guard + safety + telemetry)
	st := newTestStack(t, nil)
	ctx := context.Background()
	_, envID, agentID := seedGroupAndEnvAgent(t, st, "grp_g8_yaml", "g8yaml@example.com", "fake-model", "")

	keys := map[string]contracts.AuthPrincipal{
		config.WithString(cfg.Auth.With, "key"): {
			GroupID:   config.WithString(cfg.Auth.With, "group_id"),
			SubjectID: config.WithString(cfg.Auth.With, "subject_id"),
			TokenType: "static-key",
		},
	}
	if rawKeys, ok := cfg.Auth.With["keys"].(map[string]any); ok {
		for k, v := range rawKeys {
			if vm, ok := v.(map[string]any); ok {
				keys[k] = contracts.AuthPrincipal{
					GroupID:   config.WithString(vm, "group_id"),
					SubjectID: config.WithString(vm, "subject_id"),
					TokenType: "static-key",
				}
			}
		}
	}
	st.cp.Auth = store.NewStaticKeyAuthProvider(keys)
	st.cp.Telemetry = telemetry.New(telemetry.Config{
		ServiceName:      cfg.Telemetry.ServiceName,
		MetricsEnabled:   strings.EqualFold(cfg.Telemetry.MetricsExporter, "prometheus"),
		TraceSampleRatio: *cfg.Telemetry.TraceSampleRatio,
	})
	sf := policy.NewHTTPSafetyReviewer(config.WithString(cfg.Safety.With, "url"), 2*time.Second, policy.FailModeClosed)
	st.cp.Policy = &policy.Engine{
		Limits: policy.NewLimiter(policy.LimitsConfig{
			DefaultQPS:              cfg.Limits.QPS,
			MaxRunningSessions:      cfg.Limits.MaxRunningSessions,
			MaxConcurrentSSE:        cfg.Limits.MaxSSE,
			MaxStorageBytesPerGroup: cfg.Limits.MaxStorageBytes,
		}),
		Guards: policy.NewGuardChain([]policy.GuardEntry{{
			Name:     cfg.Guards[0].Name,
			On:       cfg.Guards[0].On,
			CacheTTL: 0,
			FailMode: policy.FailModeClosed,
			Guard:    policy.NewHTTPGuard(config.WithString(cfg.Guards[0].With, "url"), 2*time.Second),
		}}),
		SafetyReviewer: sf,
	}
	srv := httptest.NewServer(st.cp.Handler())
	defer srv.Close()

	// Reject unknown static key, accept configured static key
	badCode, _, _, _ := httpJSON(t, "POST", srv.URL+"/v1/sessions", "sk-wrong", nil, map[string]any{
		"agent": agentID, "environment_id": envID,
	})
	if badCode != 401 {
		t.Fatalf("expected 401 for wrong static key, got %d", badCode)
	}
	okCode, _, sessObj, raw := httpJSON(t, "POST", srv.URL+"/v1/sessions", "sk-g8-static-primary", nil, map[string]any{
		"agent": agentID, "environment_id": envID,
	})
	if okCode != 200 {
		t.Fatalf("expected 200 with ma.yaml static-key auth, got %d: %s", okCode, raw)
	}
	sid := sessObj["id"].(string)
	secCode, _, _, secRaw := httpJSON(t, "GET", srv.URL+"/v1/environments/"+envID, "sk-g8-static-secondary", nil, nil)
	if secCode != 200 {
		t.Fatalf("expected secondary static key from ma.yaml to authenticate, got %d: %s", secCode, secRaw)
	}
	updCode, _, updEnv, updRaw := httpJSON(t, "POST", srv.URL+"/v1/environments/"+envID, "sk-g8-static-secondary", nil, map[string]any{
		"config": map[string]any{"type": "self_hosted", "edge_pool": "vpc-g8", "networking": map[string]any{"type": "limited"}},
	})
	if updCode != 200 || updEnv["kind"] != "self_hosted" {
		t.Fatalf("expected Environment.Update to sync kind=self_hosted, got %d kind=%v raw=%s", updCode, updEnv["kind"], updRaw)
	}

	// Guard blocks session.send_input
	denyCode, _, _, denyRaw := httpJSON(t, "POST", srv.URL+"/v1/sessions/"+sid+"/events", "sk-g8-static-primary", nil, map[string]any{
		"events": []map[string]any{{
			"type":    "user.message",
			"content": []map[string]any{{"type": "text", "text": "hello"}},
		}},
	})
	if (denyCode != 402 && denyCode != 403) || guardCalls.Load() < 2 {
		t.Fatalf("expected 402/403 from ma.yaml HTTP guard (calls=%d), got %d: %s", guardCalls.Load(), denyCode, denyRaw)
	}

	// Verify HTTP Auth config path works too
	httpAuthCfg, err := config.Parse([]byte("auth:\n  use: http\n  with:\n    url: " + authSrv.URL + "\n"))
	if err != nil {
		t.Fatalf("Parse http auth yaml: %v", err)
	}
	hp := store.NewHTTPAuthProvider(config.WithString(httpAuthCfg.Auth.With, "url"), &http.Client{Timeout: 2 * time.Second}, 16, nil)
	pr, vErr := hp.Verify(ctx, "tok-123", "")
	if vErr != nil || pr == nil || pr.GroupID != "grp_http_auth" {
		t.Fatalf("HTTPAuthProvider Verify failed: pr=%+v err=%+v", pr, vErr)
	}
	if badPr, badErr := hp.Verify(ctx, "tok-bad", ""); badErr == nil || badPr != nil {
		t.Fatalf("expected bad token to fail HTTPAuthProvider.Verify, got pr=%+v err=%+v", badPr, badErr)
	}

	// Verify /review invocation works via HTTPSafetyReviewer
	if _, err := policy.ReviewOutputEvents(ctx, sf, "grp_g8_yaml", sid, []contracts.NewEvent{{
		Type: "agent.message",
		Body: contracts.RawJSON(`{"content":[{"type":"text","text":"safe"}]}`),
	}}); err != nil || safetyCalls.Load() != 1 {
		t.Fatalf("HTTPSafetyReviewer failed: calls=%d err=%v", safetyCalls.Load(), err)
	}

	// Verify invalid configs are rejected
	badYAMLs := []string{
		"unknown_field: true\n",
		"auth:\n  use: http\n",
		"guards:\n  - use: http\n    fail_mode: invalid\n    with:\n      url: http://localhost\n",
		"telemetry:\n  trace_sample_ratio: 1.5\n",
	}
	for i, bad := range badYAMLs {
		if _, err := config.Parse([]byte(bad)); err == nil {
			t.Fatalf("badYAML[%d] unexpectedly parsed cleanly", i)
		}
	}
}

func TestG8AllGoldenOTelMetricsOnHotPaths(t *testing.T) {
	ctx := context.Background()
	st := newTestStack(t, nil)
	tel := telemetry.New(telemetry.Config{
		ServiceName:      "oac-g8-metrics-test",
		MetricsEnabled:   true,
		TraceSampleRatio: 1.0,
	})

	// Stop default runner and attach a fast-lease runner with Telemetry wired.
	st.cancelRun()
	workSecret := []byte("g8-test-work-secret-0123456789ab")
	wq := store.NewWorkQueue(st.db, st.es, st.sl, st.bell, store.WorkQueueOptions{
		WorkSecret: workSecret,
		Telemetry:  tel,
	})
	workerRPC := api.NewWorkerRPCServer(st.db, st.es, st.sl, st.bell, wq, workSecret)
	workerRPC.Telemetry = tel
	workerHTTP := httptest.NewServer(workerRPC)
	defer workerHTTP.Close()

	st.cp.DB = st.db
	st.cp.Telemetry = tel
	st.cp.WorkQueue = wq
	st.cp.EdgeDispatchers = store.NewEdgeDispatcherStore(st.db)
	cpSrv := httptest.NewServer(st.cp.Handler())
	defer cpSrv.Close()

	whDisp := webhooks.NewDispatcher(st.outbox, st.whEndpoints, webhooks.Config{
		WorkerID:        "g8-wh",
		AllowPrivateIPs: true,
		Telemetry:       tel,
	})

	fastRunner := runner.New(runner.Config{
		OwnerID:        "g8-runner",
		LeaseMs:        600,
		HoldMs:         500,
		MaxConcurrency: 4,
	}, st.es, st.rq, st.bell, st.sessions, st.agents, st.models, st.harnesses, st.driverPool)
	fastRunner.SetTelemetry(tel)
	fastRunner.SetUsageSegments(st.usageSegs)
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	go func() { _ = fastRunner.Start(runCtx) }()

	key, envID, _ := seedGroupAndEnvAgent(t, st, "grp_g8_otel", "g8otel@example.com", "fake-model", "")

	// Helper to create an agent (default resumable or non-resumable sandbox-mode)
	createAgent := func(name string, resumable bool) string {
		decl := contracts.HarnessDeclaration{
			ID:                    "fake-harness",
			Version:               "1.0.0",
			SupportsResumeByCallID: resumable,
		}
		_ = decl
		code, _, obj, raw := httpJSON(t, "POST", cpSrv.URL+"/v1/agents", key, nil, map[string]any{
			"name":  name,
			"model": map[string]any{"id": "fake-model"},
			"harness": map[string]any{
				"id":      "default",
				"version": "1",
			},
			"tools": []map[string]any{
				{"type": "agent_toolset_20260401"},
				{"type": "custom", "name": "ask_user", "description": "ask user", "input_schema": map[string]any{"type": "object"}},
			},
		})
		if code != 200 {
			t.Fatalf("createAgent %s failed %d: %s", name, code, raw)
		}
		return obj["id"].(string)
	}
	resumableAgentID := createAgent("g8-agent", true)

	// 1. Outbox backlog gauge via webhooks dispatcher DrainDueOnce
	_, _, _, whRaw := httpJSON(t, "POST", cpSrv.URL+"/v1/webhook_endpoints", key, nil, map[string]any{
		"url": "http://127.0.0.1:1/unreachable",
	})
	_ = whRaw
	_, _, _, _ = httpJSON(t, "POST", cpSrv.URL+"/v1/vaults", key, nil, map[string]any{"display_name": "g8-vault"})
	whDisp.DrainDueOnce(ctx, contracts.OutboxTopicCMAWebhook, 10)

	// 2. ModelDurationMs + ModelRetryTotal + TurnWaitDurationMs (deterministic error + success + custom_tool)
	createSess := func(agID, title string) string {
		c, _, o, r := httpJSON(t, "POST", cpSrv.URL+"/v1/sessions", key, nil, map[string]any{
			"agent": agID, "environment_id": envID, "title": title,
		})
		if c != 200 {
			t.Fatalf("create session %s: %d %s", title, c, r)
		}
		return o["id"].(string)
	}

	errSID := createSess(resumableAgentID, "g8-fail")
	_, _, _, _ = httpJSON(t, "POST", cpSrv.URL+"/v1/sessions/"+errSID+"/events", key, nil, map[string]any{
		"events": []map[string]any{{
			"type":    "user.message",
			"content": []map[string]any{{"type": "text", "text": "[directive:fail_always]"}},
		}},
	})
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		var stStr string
		_ = st.db.QueryRow(`SELECT status FROM sessions WHERE session_id = ? AND thread_id = 'main'`, errSID).Scan(&stStr)
		// wait until run lease attempts increment or recorded model duration
		var lerr sqlNullString
		_ = st.db.QueryRow(`SELECT COALESCE(last_error,'') FROM run_leases WHERE session_id = ? AND thread_id = 'main'`, errSID).Scan(&lerr)
		if lerr != "" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}

	// Client custom tool (ToolDurationMs location="client", tool_bucket="_custom" + ToolTotal)
	askSID := createSess(resumableAgentID, "g8-ask")
	_, _, _, _ = httpJSON(t, "POST", cpSrv.URL+"/v1/sessions/"+askSID+"/events", key, nil, map[string]any{
		"events": []map[string]any{{
			"type":    "user.message",
			"content": []map[string]any{{"type": "text", "text": "[directive:ask_user]"}},
		}},
	})
	var askTUID string
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		_ = st.db.QueryRow(`SELECT tool_use_id FROM events WHERE session_id = ? AND type = 'agent.custom_tool_use' LIMIT 1`, askSID).Scan(&askTUID)
		if askTUID != "" {
			break
		}
		time.Sleep(30 * time.Millisecond)
	}
	if askTUID == "" {
		t.Fatalf("missing custom_tool_use for askSID")
	}
	cCode, _, _, cRaw := httpJSON(t, "POST", cpSrv.URL+"/cma/v1/sessions/"+askSID+"/events", key, nil, map[string]any{
		"events": []map[string]any{{
			"type":               "user.custom_tool_result",
			"custom_tool_use_id": askTUID,
			"is_error":           false,
			"content":            []map[string]any{{"type": "text", "text": "approved"}},
		}},
	})
	if cCode != 200 {
		t.Fatalf("user.custom_tool_result failed %d: %s", cCode, cRaw)
	}

	// 3. Runner LeaseFenceConflict: start slow_hold and steal run_leases.owner so Renew returns false
	fenceSID := createSess(resumableAgentID, "g8-runner-fence")
	_, _, _, _ = httpJSON(t, "POST", cpSrv.URL+"/v1/sessions/"+fenceSID+"/events", key, nil, map[string]any{
		"events": []map[string]any{{
			"type":    "user.message",
			"content": []map[string]any{{"type": "text", "text": "[directive:slow_hold]"}},
		}},
	})
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		var owner string
		_ = st.db.QueryRow(`SELECT COALESCE(owner,'') FROM run_leases WHERE session_id = ? AND thread_id = 'main'`, fenceSID).Scan(&owner)
		if owner == "g8-runner" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, err := st.db.Exec(`UPDATE run_leases SET owner = 'stolen-owner' WHERE session_id = ? AND thread_id = 'main'`, fenceSID); err != nil {
		t.Fatal(err)
	}

	// 4. Sandbox worker RPC metrics:
	// - ToolDurationMs (location="sandbox"), ToolTotal
	// - ToolRecoveryTotal{outcome="recovered"} (gen 2 accepted submitResult)
	// - LeaseFenceConflict{component="worker"} (stale gen 1 heartbeat against gen 2)
	// - ToolRecoveryTotal{outcome="unknown_outcome"} (Sweep closing delivered non-idempotent call on expired work)
	sbSID := createSess(resumableAgentID, "g8-worker-metrics")
	nowMs, err := st.es.Now(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Start at generation=1 so call1 (idempotent) is delivered at gen=1, then recovered by gen=2 worker.
	if _, err := st.db.Exec(
		`INSERT INTO work (session_id, generation, state, owner, sandbox_id, lease_until, last_heartbeat_ms, last_active_ms, started_at, updated_at)
		 VALUES (?, 1, 'active', 'wk_1', 'sb_g8_1', ?, ?, ?, ?, ?)`,
		sbSID, nowMs+30_000, nowMs, nowMs, nowMs, nowMs,
	); err != nil {
		t.Fatalf("insert work row gen=1: %v", err)
	}
	sbHead := st.sl.Bind(contracts.ThreadRef{SessionID: sbSID, ThreadID: contracts.MainThreadID}, nil)
	call1 := "call_sb_g8_rec"
	if _, err := sbHead.RequestTool(ctx, contracts.NewEvent{
		Type:      "agent.tool_use",
		DedupeKey: contracts.DedupeToolUse(call1),
		ToolUseID: call1,
		Body:      contracts.RawJSON(`{"tool_use_id":"` + call1 + `","name":"bash","input":{"command":"echo ok"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox","is_idempotent":true}}`),
	}); err != nil {
		t.Fatalf("RequestTool 1: %v", err)
	}
	tokGen1, err := api.SignWorkToken(workSecret, sbSID, 1, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	hdrGen1 := map[string]string{"Authorization": "Bearer " + tokGen1}
	sr1Code, _, sr1Raw := rpcPost(t, workerHTTP.URL, hdrGen1, "sandbox.read", map[string]any{"waitMs": 200})
	if sr1Code != 200 || !strings.Contains(sr1Raw, call1) {
		t.Fatalf("sandbox.read call1 gen=1 failed %d: %s", sr1Code, sr1Raw)
	}

	// Crash/takeover bumps work.generation -> 2
	if _, err := st.db.Exec(`UPDATE work SET generation = 2, owner = 'wk_2', sandbox_id = 'sb_g8_2' WHERE session_id = ?`, sbSID); err != nil {
		t.Fatal(err)
	}
	tokGen2, err := api.SignWorkToken(workSecret, sbSID, 2, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	hdrGen2 := map[string]string{"Authorization": "Bearer " + tokGen2}
	subCode, subBody, subRaw := rpcPost(t, workerHTTP.URL, hdrGen2, "sandbox.submitResult", call1, map[string]any{
		"type": "tool_result", "content": []map[string]any{{"type": "text", "text": "ok"}}, "is_error": false,
	})
	if subCode != 200 || subBody["error"] != nil {
		t.Fatalf("sandbox.submitResult call1 failed %d: %s", subCode, subRaw)
	}
	// Duplicate submitResult returns "closed" and must NOT double-count ToolTotal / ToolRecoveryTotal.
	dupSubCode, dupSubBody, dupSubRaw := rpcPost(t, workerHTTP.URL, hdrGen2, "sandbox.submitResult", call1, map[string]any{
		"type": "tool_result", "content": []map[string]any{{"type": "text", "text": "dup"}}, "is_error": false,
	})
	if dupSubCode != 200 || dupSubBody["result"] != "closed" {
		t.Fatalf("expected duplicate sandbox.submitResult to return closed, got %d: %s", dupSubCode, dupSubRaw)
	}

	// Normal healthy sandbox call delivered & completed at generation=2 must NOT trigger ToolRecoveryTotal{outcome="recovered"}!
	callNorm := "call_sb_g8_norm"
	if _, err := sbHead.RequestTool(ctx, contracts.NewEvent{
		Type:      "agent.tool_use",
		DedupeKey: contracts.DedupeToolUse(callNorm),
		ToolUseID: callNorm,
		Body:      contracts.RawJSON(`{"tool_use_id":"` + callNorm + `","name":"read","input":{"path":"/tmp/x"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
	}); err != nil {
		t.Fatalf("RequestTool norm: %v", err)
	}
	srNormCode, _, srNormRaw := rpcPost(t, workerHTTP.URL, hdrGen2, "sandbox.read", map[string]any{"waitMs": 200})
	if srNormCode != 200 || !strings.Contains(srNormRaw, callNorm) {
		t.Fatalf("sandbox.read callNorm gen=2 failed %d: %s", srNormCode, srNormRaw)
	}
	subNormCode, subNormBody, subNormRaw := rpcPost(t, workerHTTP.URL, hdrGen2, "sandbox.submitResult", callNorm, map[string]any{
		"type": "tool_result", "content": []map[string]any{{"type": "text", "text": "ok"}}, "is_error": false,
	})
	if subNormCode != 200 || subNormBody["error"] != nil {
		t.Fatalf("sandbox.submitResult callNorm failed %d: %s", subNormCode, subNormRaw)
	}

	// Malformed work token returns 403 and must NOT increment LeaseFenceConflict.
	badAuthCode, _, _ := rpcPost(t, workerHTTP.URL, map[string]string{"Authorization": "Bearer malformed.sig"}, "work.heartbeat")
	if badAuthCode != 403 {
		t.Fatalf("expected 403 for malformed work token, got %d", badAuthCode)
	}

	// Stale generation 1 work token -> JSON-RPC OwnershipLostError -> LeaseFenceConflict{component="worker"}
	hbCode, hbBody, hbRaw := rpcPost(t, workerHTTP.URL, hdrGen1, "work.heartbeat")
	if hbCode != 200 || hbBody["error"] == nil {
		t.Fatalf("expected JSON-RPC OwnershipLostError for stale gen=1 work.heartbeat, got %d: %s", hbCode, hbRaw)
	}

	// Second sandbox call: delivered via sandbox.read on gen=2, then expire work lease & Sweep -> unknown_outcome
	call2 := "call_sb_g8_unk"
	if _, err := sbHead.RequestTool(ctx, contracts.NewEvent{
		Type:      "agent.tool_use",
		DedupeKey: contracts.DedupeToolUse(call2),
		ToolUseID: call2,
		Body:      contracts.RawJSON(`{"tool_use_id":"` + call2 + `","name":"bash","input":{"command":"sleep 1"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
	}); err != nil {
		t.Fatalf("RequestTool 2: %v", err)
	}
	sr2Code, _, sr2Raw := rpcPost(t, workerHTTP.URL, hdrGen2, "sandbox.read", map[string]any{"waitMs": 200})
	if sr2Code != 200 || !strings.Contains(sr2Raw, call2) {
		t.Fatalf("sandbox.read call2 failed %d: %s", sr2Code, sr2Raw)
	}
	if _, err := st.db.Exec(`UPDATE work SET lease_until = ? WHERE session_id = ?`, nowMs-5000, sbSID); err != nil {
		t.Fatal(err)
	}
	if _, err := wq.Sweep(ctx, nowMs); err != nil {
		t.Fatalf("wq.Sweep: %v", err)
	}

	// Poll /metrics until async runner lease-fence metric lands too.
	wantMetrics := []string{
		`ma_server_outbox_backlog_rows{topic="cma.webhook"} 1`,
		`ma_server_tool_duration_ms_count{location="client",tool_bucket="_custom",status="ok"} 1`,
		`ma_server_tool_duration_ms_count{location="sandbox",tool_bucket="bash",status="ok"} 1`,
		`ma_server_tool_total{location="client",tool_bucket="_custom",status="ok"} 1`,
		`ma_server_tool_total{location="sandbox",tool_bucket="bash",status="ok"} 1`,
		`ma_server_model_request_duration_ms_count{model="fake-model",error_type="upstream_error"}`,
		`ma_server_model_request_retry_total{model="fake-model",error_type="upstream_error"}`,
		`ma_server_turn_wait_duration_ms_count{reason="turn_complete"}`,
		`ma_server_lease_fence_conflict_total{component="worker"} 1`,
		`ma_server_lease_fence_conflict_total{component="runner"} 1`,
		`ma_server_tool_recovery_total{outcome="recovered"} 1`,
		`ma_server_tool_recovery_total{outcome="unknown_outcome"} 1`,
	}

	var metricsText string
	deadline = time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(cpSrv.URL + "/metrics")
		if err == nil {
			b, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			metricsText = string(b)
			allFound := true
			for _, w := range wantMetrics {
				if !strings.Contains(metricsText, w) {
					allFound = false
					break
				}
			}
			if allFound {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	for _, w := range wantMetrics {
		if !strings.Contains(metricsText, w) {
			t.Fatalf("/metrics missing %q\n---\n%s", w, metricsText)
		}
	}
	for _, forbidden := range []string{"group_id=", "session_id=", "sandbox_id=", "error_message=", "tool_name="} {
		if strings.Contains(metricsText, forbidden) {
			t.Fatalf("/metrics leaked forbidden high-cardinality label %q", forbidden)
		}
	}
}

type sqlNullString = string

func init() {
	_ = harness.ScopeBinding{}
}
