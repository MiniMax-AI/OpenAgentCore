package integration_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/automation"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/policy"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

var autoMasterKey = []byte("0123456789abcdef0123456789abcdef")

func attachAutomations(t *testing.T, st *testStack, cfg automation.Config) (*automation.Store, *automation.Engine, *httptest.Server) {
	t.Helper()
	if cfg.MinIntervalSeconds == 0 {
		cfg.MinIntervalSeconds = 300
	}
	if cfg.MaxPerGroup == 0 {
		cfg.MaxPerGroup = 100
	}
	if cfg.MaxLatenessSeconds == 0 {
		cfg.MaxLatenessSeconds = 600
	}
	cfg.AllowPrivateIPs = true
	autoStore := automation.NewStore(st.db, st.outbox, autoMasterKey, cfg)
	autoEngine := automation.NewEngine(autoStore, st.cp.NewSessionInvoker())
	st.cp.Automations = autoStore
	st.cp.AutomationEngine = autoEngine
	srv := httptest.NewServer(st.cp.Handler())
	t.Cleanup(srv.Close)
	return autoStore, autoEngine, srv
}

func signHookReq(secret, ts string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	return "v1=" + hex.EncodeToString(mac.Sum(nil))
}

func httpMethodRaw(t *testing.T, method, url, apiKey string, headers map[string]string, body []byte) (int, map[string]any, string) {
	t.Helper()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if apiKey != "" {
		req.Header.Set("x-api-key", apiKey)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var obj map[string]any
	_ = json.Unmarshal(raw, &obj)
	return resp.StatusCode, obj, string(raw)
}

func TestG8AutomationsCRUDLifecycleLimitsAndEvents(t *testing.T) {
	ctx := context.Background()
	st := newTestStack(t, nil)
	_, _, srv := attachAutomations(t, st, automation.Config{MinIntervalSeconds: 300, MaxPerGroup: 2})

	keyA, envA, agA := seedGroupAndEnvAgent(t, st, "grp_auto_a", "autoa@example.com", "fake-model", "")
	keyB, _, _ := seedGroupAndEnvAgent(t, st, "grp_auto_b", "autob@example.com", "fake-model", "")

	// Webhook sink to verify deployment.* / deployment_run.* workspace events
	var evMu sync.Mutex
	var eventsReceived []string
	whSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		evMu.Lock()
		eventsReceived = append(eventsReceived, string(b))
		evMu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer whSrv.Close()
	wCode, _, wObj, wRaw := httpJSON(t, "POST", srv.URL+"/v1/webhook_endpoints", keyA, nil, map[string]any{"url": whSrv.URL})
	if wCode != 200 {
		t.Fatalf("create webhook: %d %s", wCode, wRaw)
	}

	// Bootstrap advertises automations_enabled: true
	bCode, _, bObj, bRaw := httpJSON(t, "GET", srv.URL+"/v1/console/bootstrap", "", nil, nil)
	if bCode != 200 || bObj["automations_enabled"] != true {
		t.Fatalf("expected automations_enabled=true, got %d: %s", bCode, bRaw)
	}

	// Reject queue / reuse_session overlap policy on /v1/automations
	for _, badOverlap := range []string{"queue", "reuse_session"} {
		c, _, _, r := httpJSON(t, "POST", srv.URL+"/v1/automations", keyA, nil, map[string]any{
			"name": "bad-overlap",
			"session_params": map[string]any{
				"agent": agA, "environment_id": envA,
			},
			"initial_message": map[string]any{
				"type": "user.message", "content": []map[string]any{{"type": "text", "text": "hi"}},
			},
			"overlap_policy": badOverlap,
		})
		if c != 400 {
			t.Fatalf("expected 400 for overlap_policy=%s, got %d: %s", badOverlap, c, r)
		}
	}

	// Reject cron interval below min_interval_seconds (300s)
	cInt, _, _, rInt := httpJSON(t, "POST", srv.URL+"/v1/automations", keyA, nil, map[string]any{
		"name": "too-fast",
		"session_params": map[string]any{
			"agent": agA, "environment_id": envA,
		},
		"initial_message": map[string]any{
			"type": "user.message", "content": []map[string]any{{"type": "text", "text": "hi"}},
		},
		"schedule_cron": "* * * * *",
	})
	if cInt != 400 {
		t.Fatalf("expected 400 for 1m cron below 300s min interval, got %d: %s", cInt, rInt)
	}

	// Preview schedule
	pvCode, _, pvObj, pvRaw := httpJSON(t, "POST", srv.URL+"/v1/automations/preview-schedule", keyA, nil, map[string]any{
		"schedule_cron": "0 * * * *", "schedule_timezone": "America/New_York",
	})
	if pvCode != 200 || len(pvObj["next_fire_times"].([]any)) != 3 {
		t.Fatalf("preview-schedule failed %d: %s", pvCode, pvRaw)
	}

	// Create valid automation
	cCode, _, depObj, cRaw := httpJSON(t, "POST", srv.URL+"/v1/automations", keyA, nil, map[string]any{
		"name":        "hourly-digest",
		"description": "Hourly run",
		"session_params": map[string]any{
			"agent": agA, "environment_id": envA, "title": "Auto Digest",
		},
		"initial_message": map[string]any{
			"type": "user.message", "content": []map[string]any{{"type": "text", "text": "digest ok"}},
		},
		"schedule_cron":     "*/15 * * * *",
		"schedule_timezone":   "UTC",
		"overlap_policy":      "forbid",
		"webhook_endpoint_id": wObj["id"].(string),
	})
	if cCode != 200 {
		t.Fatalf("create automation: %d %s", cCode, cRaw)
	}
	depID := depObj["id"].(string)
	if len(depObj["next_fire_times"].([]any)) != 3 {
		t.Fatalf("expected 3 next_fire_times on create, got %s", cRaw)
	}

	// Tenant B isolation -> 404
	isoCode, _, _, _ := httpJSON(t, "GET", srv.URL+"/v1/automations/"+depID, keyB, nil, nil)
	if isoCode != 404 {
		t.Fatalf("expected 404 cross-tenant GET automation, got %d", isoCode)
	}
	// /cma/v1 returns 404
	cmaCode, _, _, _ := httpJSON(t, "GET", srv.URL+"/cma/v1/automations", keyA, nil, nil)
	if cmaCode != 404 {
		t.Fatalf("expected 404 on /cma/v1/automations, got %d", cmaCode)
	}

	// MaxPerGroup=2 enforcement
	_, _, _, _ = httpJSON(t, "POST", srv.URL+"/v1/automations", keyA, nil, map[string]any{
		"name": "second-manual",
		"session_params": map[string]any{"agent": agA, "environment_id": envA},
		"initial_message": map[string]any{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "2"}}},
	})
	cMax, _, _, rMax := httpJSON(t, "POST", srv.URL+"/v1/automations", keyA, nil, map[string]any{
		"name": "third-over-limit",
		"session_params": map[string]any{"agent": agA, "environment_id": envA},
		"initial_message": map[string]any{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "3"}}},
	})
	if cMax != 400 {
		t.Fatalf("expected 400 max_per_group exceeded, got %d: %s", cMax, rMax)
	}

	// Pause -> manual run STILL allowed
	pCode, _, pObj, pRaw := httpJSON(t, "POST", srv.URL+"/v1/automations/"+depID+"/pause", keyA, nil, map[string]any{"reason": "maintenance"})
	if pCode != 200 || pObj["status"] != "paused" || pObj["enabled"] != false {
		t.Fatalf("pause failed %d: %s", pCode, pRaw)
	}
	mCode, _, runObj, mRaw := httpJSON(t, "POST", srv.URL+"/v1/automations/"+depID+"/runs", keyA, nil, nil)
	if mCode != 202 || runObj["trigger_source"] != "manual" {
		t.Fatalf("manual run while paused failed %d: %s", mCode, mRaw)
	}

	// Dispatch manual run -> creates session & sends user.message
	if _, err := st.cp.AutomationEngine.DispatchDueOnce(ctx); err != nil {
		t.Fatalf("DispatchDueOnce: %v", err)
	}
	runsCode, _, runsObj, runsRaw := httpJSON(t, "GET", srv.URL+"/v1/automations/"+depID+"/runs", keyA, nil, nil)
	if runsCode != 200 {
		t.Fatalf("list runs: %d %s", runsCode, runsRaw)
	}
	runsList := runsObj["data"].([]any)
	firstRun := runsList[0].(map[string]any)
	if firstRun["status"] != "succeeded" || firstRun["session_id"] == "" {
		t.Fatalf("expected succeeded run with session_id, got %s", runsRaw)
	}

	// List automations & PATCH update (verify clearing webhook_endpoint_id + cross-tenant 404)
	lCode, _, lObj, lRaw := httpJSON(t, "GET", srv.URL+"/v1/automations", keyA, nil, nil)
	if lCode != 200 || len(lObj["data"].([]any)) < 2 {
		t.Fatalf("list automations failed %d: %s", lCode, lRaw)
	}
	patchCode, _, patchObj, patchRaw := httpJSON(t, "PATCH", srv.URL+"/v1/automations/"+depID, keyA, nil, map[string]any{
		"description":         "Updated hourly digest",
		"webhook_endpoint_id": "",
	})
	if patchCode != 200 || patchObj["description"] != "Updated hourly digest" || (patchObj["webhook_endpoint_id"] != nil && patchObj["webhook_endpoint_id"] != "") {
		t.Fatalf("expected webhook_endpoint_id cleared by PATCH (code=%d): %s", patchCode, patchRaw)
	}
	if depObj["webhook_endpoint_id"] != wObj["id"] {
		t.Fatalf("expected depID to start with webhook_endpoint_id=%v, got %v", wObj["id"], depObj["webhook_endpoint_id"])
	}
	xPatchCode, _, _, _ := httpJSON(t, "PATCH", srv.URL+"/v1/automations/"+depID, keyB, nil, map[string]any{"description": "hijack"})
	if xPatchCode != 404 {
		t.Fatalf("expected 404 cross-tenant PATCH, got %d", xPatchCode)
	}

	// Unpause -> active without catch-up
	uCode, _, uObj, uRaw := httpJSON(t, "POST", srv.URL+"/v1/automations/"+depID+"/unpause", keyA, nil, nil)
	if uCode != 200 || uObj["status"] != "active" || uObj["enabled"] != true || uObj["next_fire_at"] == nil {
		t.Fatalf("unpause failed %d: %s", uCode, uRaw)
	}

	// Archive -> terminal, rejects further mutations
	aCode, _, aObj, aRaw := httpJSON(t, "POST", srv.URL+"/v1/automations/"+depID+"/archive", keyA, nil, nil)
	if aCode != 200 || aObj["status"] != "archived" {
		t.Fatalf("archive failed %d: %s", aCode, aRaw)
	}
	afterArch, _, _, _ := httpJSON(t, "POST", srv.URL+"/v1/automations/"+depID+"/runs", keyA, nil, nil)
	if afterArch != 400 {
		t.Fatalf("expected 400 on archived manual run, got %d", afterArch)
	}

	// Verify workspace webhook events delivered (deployment.created, paused, unpaused, archived, deployment_run.succeeded)
	whDeadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(whDeadline) {
		st.whDisp.DrainDueOnce(ctx, contracts.OutboxTopicCMAWebhook, 20)
		evMu.Lock()
		joined := strings.Join(eventsReceived, "\n")
		evMu.Unlock()
		if strings.Contains(joined, "deployment.created") && strings.Contains(joined, "deployment.paused") &&
			strings.Contains(joined, "deployment.unpaused") && strings.Contains(joined, "deployment.archived") &&
			strings.Contains(joined, "deployment_run.succeeded") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	evMu.Lock()
	joined := strings.Join(eventsReceived, "\n")
	evMu.Unlock()
	for _, wantEv := range []string{"deployment.created", "deployment.paused", "deployment.unpaused", "deployment.archived", "deployment_run.succeeded"} {
		if !strings.Contains(joined, wantEv) {
			t.Fatalf("expected workspace webhook %q, got:\n%s", wantEv, joined)
		}
	}

	// Disabled automations returns 404 and advertises automations_enabled: false
	st.cp.Automations = nil
	disCode, _, _, _ := httpJSON(t, "GET", srv.URL+"/v1/automations", keyA, nil, nil)
	if disCode != 404 {
		t.Fatalf("expected 404 when Automations disabled, got %d", disCode)
	}
	_, _, bOff, _ := httpJSON(t, "GET", srv.URL+"/v1/console/bootstrap", "", nil, nil)
	if bOff["automations_enabled"] != false {
		t.Fatalf("expected automations_enabled=false when disabled, got %v", bOff)
	}
}

func TestG8AutomationsCronDedupOverlapCrashAndAutoPause(t *testing.T) {
	ctx := context.Background()
	st := newTestStack(t, nil)

	// Guard can return 402 on demand to test consecutive 402 3x auto-pause.
	var force402 atomic.Bool
	guardSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if force402.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{"allow": false, "reason": "insufficient balance"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"allow": true})
	}))
	defer guardSrv.Close()
	st.cp.Policy = &policy.Engine{
		Guards: policy.NewGuardChain([]policy.GuardEntry{{
			Name:     "billing-guard",
			On:       []string{policy.ActionSessionCreate},
			CacheTTL: 0,
			FailMode: policy.FailModeClosed,
			Guard:    policy.NewHTTPGuard(guardSrv.URL, 2*time.Second),
		}}),
	}
	_, engine, srv := attachAutomations(t, st, automation.Config{MinIntervalSeconds: 60, MaxLatenessSeconds: 600})
	key, envID, agID := seedGroupAndEnvAgent(t, st, "grp_auto_sched", "sched@example.com", "fake-model", "")

	// 1. Create cron automation, force next_fire_at due within max lateness -> Scan + Dedup + Dispatch
	_, _, depObj, raw := httpJSON(t, "POST", srv.URL+"/v1/automations", key, nil, map[string]any{
		"name": "cron-job",
		"session_params": map[string]any{"agent": agID, "environment_id": envID},
		"initial_message": map[string]any{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "[directive:slow_hold]"}}},
		"schedule_cron":  "*/5 * * * *",
		"overlap_policy": "forbid",
	})
	if depObj["id"] == nil {
		t.Fatalf("create cron dep: %s", raw)
	}
	depID := depObj["id"].(string)

	nowMs := time.Now().UnixMilli()
	plannedDue := nowMs - 60_000 // 1m ago (within 10m lateness)
	if _, err := st.db.Exec(`UPDATE deployments SET next_fire_at = ? WHERE deployment_id = ?`, plannedDue, depID); err != nil {
		t.Fatal(err)
	}
	scanned, err := engine.ScanDueOnce(ctx)
	if err != nil || scanned != 1 {
		t.Fatalf("ScanDueOnce expected 1, got %d err=%v", scanned, err)
	}
	// Re-scanning the identical planned_at window must deduplicate via uk_dep_fire_key (fire_key = cron:<plannedDue>).
	if _, err := st.db.Exec(`UPDATE deployments SET next_fire_at = ? WHERE deployment_id = ?`, plannedDue, depID); err != nil {
		t.Fatal(err)
	}
	if scanned2, err := engine.ScanDueOnce(ctx); err != nil {
		t.Fatalf("duplicate ScanDueOnce error: %v", err)
	} else if scanned2 != 1 {
		t.Fatalf("expected ScanDueOnce attempt 1, got %d", scanned2)
	}
	var dedupCnt int
	var gotFireKey string
	_ = st.db.QueryRow(`SELECT COUNT(*), COALESCE(MAX(fire_key), '') FROM deployment_runs WHERE deployment_id = ? AND fire_key = ?`,
		depID, fmt.Sprintf("cron:%d", plannedDue)).Scan(&dedupCnt, &gotFireKey)
	if dedupCnt != 1 || gotFireKey != fmt.Sprintf("cron:%d", plannedDue) {
		t.Fatalf("expected exactly 1 deduped cron run for %d, got count=%d fire_key=%q", plannedDue, dedupCnt, gotFireKey)
	}
	// Force dispatch_after immediate (overriding random jitter) and dispatch
	_, _ = st.db.Exec(`UPDATE deployment_runs SET dispatch_after = ? WHERE deployment_id = ?`, nowMs-1000, depID)
	if _, err := engine.DispatchDueOnce(ctx); err != nil {
		t.Fatalf("DispatchDueOnce: %v", err)
	}

	// Verify overlap forbid: while slow_hold session is running, a second manual run is skipped!
	// Wait briefly for runner to enter running status
	deadline := time.Now().Add(5 * time.Second)
	var firstSessID string
	_ = st.db.QueryRow(`SELECT last_session_id FROM deployments WHERE deployment_id = ?`, depID).Scan(&firstSessID)
	enteredRunning := false
	for time.Now().Before(deadline) {
		var s string
		_ = st.db.QueryRow(`SELECT status FROM sessions WHERE session_id = ? AND thread_id = 'main'`, firstSessID).Scan(&s)
		if s == "running" {
			enteredRunning = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !enteredRunning {
		t.Fatalf("session %s did not reach running status before deadline", firstSessID)
	}
	m2Code, _, m2Obj, m2Raw := httpJSON(t, "POST", srv.URL+"/v1/automations/"+depID+"/runs", key, nil, nil)
	if m2Code != 202 {
		t.Fatalf("manual run 2: %d %s", m2Code, m2Raw)
	}
	if _, err := engine.DispatchDueOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var m2Status string
	_ = st.db.QueryRow(`SELECT status FROM deployment_runs WHERE run_id = ?`, m2Obj["id"].(string)).Scan(&m2Status)
	if m2Status != "skipped" {
		t.Fatalf("expected forbid overlap run to be skipped while session running, got %q", m2Status)
	}

	// Archive slow_hold session so it terminates cleanly, verify next non-overlapping run is permitted, and test missed max lateness (>10m -> skipped)
	arCode, _, _, arRaw := httpJSON(t, "POST", srv.URL+"/v1/sessions/"+firstSessID+"/archive", key, nil, map[string]any{})
	if arCode != 200 {
		t.Fatalf("archive firstSessID failed %d: %s", arCode, arRaw)
	}
	waitSessionStatus(t, st, key, firstSessID, "terminated")
	// Switch initial_message off slow_hold so post-archive verification run settles quickly.
	_, _, _, _ = httpJSON(t, "PATCH", srv.URL+"/v1/automations/"+depID, key, nil, map[string]any{
		"initial_message": map[string]any{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "post-archive quick run"}}},
	})
	m3Code, _, m3Obj, m3Raw := httpJSON(t, "POST", srv.URL+"/v1/automations/"+depID+"/runs", key, nil, nil)
	if m3Code != 202 {
		t.Fatalf("manual run 3 after archive: %d %s", m3Code, m3Raw)
	}
	if _, err := engine.DispatchDueOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var m3Status, m3SessID string
	_ = st.db.QueryRow(`SELECT status, session_id FROM deployment_runs WHERE run_id = ?`, m3Obj["id"].(string)).Scan(&m3Status, &m3SessID)
	if m3Status != "succeeded" || m3SessID == "" {
		t.Fatalf("expected run after terminated prior session to succeed, got status=%q sess=%q", m3Status, m3SessID)
	}
	waitSessionStatus(t, st, key, m3SessID, "idle")
	stalePlanned := nowMs - 3600_000 // 1h ago
	_, _ = st.db.Exec(`UPDATE deployments SET next_fire_at = ? WHERE deployment_id = ?`, stalePlanned, depID)
	if _, err := engine.ScanDueOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var staleStatus string
	_ = st.db.QueryRow(`SELECT status FROM deployment_runs WHERE deployment_id = ? AND fire_key = ?`, depID, fmt.Sprintf("cron:%d", stalePlanned)).Scan(&staleStatus)
	if staleStatus != "skipped" {
		t.Fatalf("expected missed max lateness run to be skipped, got %q", staleStatus)
	}

	// 2. Crash takeover test: create run with session_id already created but input_event_id empty and expired lease -> Dispatch reuses session_id
	crashSessCode, _, crashSess, _ := httpJSON(t, "POST", srv.URL+"/v1/sessions", key, nil, map[string]any{
		"agent": agID, "environment_id": envID,
	})
	if crashSessCode != 200 {
		t.Fatalf("create crash session failed %d", crashSessCode)
	}
	crashSessID := crashSess["id"].(string)
	crashRunID := "run_crash_recover_1"
	_, err = st.db.Exec(
		`INSERT INTO deployment_runs
		 (run_id, deployment_id, group_id, fire_key, trigger_source, planned_at, dispatch_after, deadline_at,
		  status, attempt, claim_token, lease_until, session_params_snapshot_json, initial_message_snapshot_json,
		  overlap_policy_snapshot, created_by_subject_id, created_by_attrs_json, session_id, reply_target_json, reply_status, created_at, updated_at)
		 VALUES (?, ?, 'grp_auto_sched', 'manual:crash1', 'manual', ?, ?, ?, 'dispatching', 1, 'old_tok', ?, ?, ?, 'allow', 'u_crash', '{}', ?, '', 'none', ?, ?)`,
		crashRunID, depID, nowMs, nowMs-1000, nowMs+600_000, nowMs-500,
		fmt.Sprintf(`{"agent":%q,"environment_id":%q}`, agID, envID),
		`{"type":"user.message","content":[{"type":"text","text":"recovered after crash"}]}`,
		crashSessID, nowMs, nowMs,
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := engine.DispatchDueOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var gotSessID, gotEventID, gotCrashStatus string
	_ = st.db.QueryRow(`SELECT session_id, input_event_id, status FROM deployment_runs WHERE run_id = ?`, crashRunID).Scan(&gotSessID, &gotEventID, &gotCrashStatus)
	if gotCrashStatus != "succeeded" || gotSessID != crashSessID || gotEventID == "" {
		t.Fatalf("expected crash recovery to reuse session %s and send message, got status=%s sess=%s ev=%s", crashSessID, gotCrashStatus, gotSessID, gotEventID)
	}

	// 3. Consecutive 402 -> pauses on 3rd 402
	force402.Store(true)
	_, _, dep402, _ := httpJSON(t, "POST", srv.URL+"/v1/automations", key, nil, map[string]any{
		"name":            "402-auto-pause",
		"session_params":  map[string]any{"agent": agID, "environment_id": envID},
		"initial_message": map[string]any{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "bill check"}}},
	})
	dep402ID := dep402["id"].(string)
	for i := 1; i <= 3; i++ {
		r402c, _, _, r402raw := httpJSON(t, "POST", srv.URL+"/v1/automations/"+dep402ID+"/runs", key, nil, nil)
		if r402c != 202 {
			t.Fatalf("run 402 attempt %d failed %d: %s", i, r402c, r402raw)
		}
		if _, dErr := engine.DispatchDueOnce(ctx); dErr != nil {
			t.Fatalf("DispatchDueOnce 402: %v", dErr)
		}
		var stStr string
		_ = st.db.QueryRow(`SELECT status FROM deployments WHERE deployment_id = ?`, dep402ID).Scan(&stStr)
		if i < 3 && stStr != "active" {
			t.Fatalf("attempt %d: expected still active before 3rd 402, got %s", i, stStr)
		}
		if i == 3 && stStr != "paused" {
			t.Fatalf("attempt 3: expected auto-paused after 3x 402, got %s", stStr)
		}
	}
	force402.Store(false)

	// 4. Other 4xx (invalid agent -> 404) -> immediate auto-pause with reason
	c404dep, _, dep404, r404dep := httpJSON(t, "POST", srv.URL+"/v1/automations", key, nil, map[string]any{
		"name":            "404-immediate-pause",
		"session_params":  map[string]any{"agent": "agent_does_not_exist", "environment_id": envID},
		"initial_message": map[string]any{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "fail fast"}}},
	})
	if c404dep != 200 || dep404["id"] == nil {
		t.Fatalf("create 404 dep failed %d: %s", c404dep, r404dep)
	}
	dep404ID := dep404["id"].(string)
	c404run, _, _, r404run := httpJSON(t, "POST", srv.URL+"/v1/automations/"+dep404ID+"/runs", key, nil, nil)
	if c404run != 202 {
		t.Fatalf("trigger 404 run failed %d: %s", c404run, r404run)
	}
	if _, dErr := engine.DispatchDueOnce(ctx); dErr != nil {
		t.Fatalf("DispatchDueOnce 404: %v", dErr)
	}
	// Deadline-exceeded pending run fails without pausing active deployment
	expRunID := "run_deadline_expired_1"
	if _, err := st.db.Exec(
		`INSERT INTO deployment_runs
		 (run_id, deployment_id, group_id, fire_key, trigger_source, planned_at, dispatch_after, deadline_at,
		  status, attempt, session_params_snapshot_json, initial_message_snapshot_json, overlap_policy_snapshot,
		  created_by_subject_id, created_by_attrs_json, reply_target_json, reply_status, created_at, updated_at)
		 VALUES (?, ?, 'grp_auto_sched', 'manual:exp1', 'manual', ?, ?, ?, 'pending', 0, ?, ?, 'allow', 'u_exp', '{}', '', 'none', ?, ?)`,
		expRunID, depID, nowMs-10_000, nowMs-5000, nowMs-1000,
		fmt.Sprintf(`{"agent":%q,"environment_id":%q}`, agID, envID),
		`{"type":"user.message","content":[{"type":"text","text":"expired"}]}`,
		nowMs, nowMs,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.DispatchDueOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var expStatus, expCode, depStatusAfterExp string
	_ = st.db.QueryRow(`SELECT status, error_code FROM deployment_runs WHERE run_id = ?`, expRunID).Scan(&expStatus, &expCode)
	_ = st.db.QueryRow(`SELECT status FROM deployments WHERE deployment_id = ?`, depID).Scan(&depStatusAfterExp)
	if expStatus != "failed" || expCode != "deadline_exceeded" || depStatusAfterExp != "active" {
		t.Fatalf("expected deadline_exceeded fail without pausing deployment, got status=%s code=%s depStatus=%s", expStatus, expCode, depStatusAfterExp)
	}
	var st404, reason404 string
	_ = st.db.QueryRow(`SELECT status, paused_reason FROM deployments WHERE deployment_id = ?`, dep404ID).Scan(&st404, &reason404)
	if st404 != "paused" || reason404 == "" {
		t.Fatalf("expected immediate pause with reason on 404, got status=%s reason=%q", st404, reason404)
	}
}

func TestG8AutomationsInboundWebhookTriggersAndChannels(t *testing.T) {
	ctx := context.Background()
	st := newTestStack(t, nil)
	_, engine, srv := attachAutomations(t, st, automation.Config{})
	key, envID, agID := seedGroupAndEnvAgent(t, st, "grp_auto_hooks", "hooks@example.com", "fake-model", "")

	// 1. Webhook Trigger with one-time secret
	cCode, _, depObj, cRaw := httpJSON(t, "POST", srv.URL+"/v1/automations", key, nil, map[string]any{
		"name":           "wh-triggered",
		"enable_trigger": true,
		"session_params": map[string]any{"agent": agID, "environment_id": envID},
		"initial_message": map[string]any{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "default"}}},
	})
	if cCode != 200 {
		t.Fatalf("create trigger automation: %d %s", cCode, cRaw)
	}
	depID := depObj["id"].(string)
	trigSecret, _ := depObj["trigger_secret"].(string)
	if !strings.HasPrefix(trigSecret, "whsec_trig_") {
		t.Fatalf("expected trigger_secret once on create, got %q", trigSecret)
	}
	// GET omits trigger_secret
	_, _, getObj, _ := httpJSON(t, "GET", srv.URL+"/v1/automations/"+depID, key, nil, nil)
	if getObj["trigger_secret"] != nil {
		t.Fatalf("GET must omit trigger_secret")
	}

	hookPayload := []byte(`{"event_id":"ev_hook_1","text":"triggered via webhook"}`)
	ts := fmt.Sprintf("%d", time.Now().Unix())
	badCode, _, _ := httpMethodRaw(t, "POST", srv.URL+"/v1/hooks/triggers/"+depID, "", map[string]string{
		"X-OAC-Timestamp": ts,
		"X-OAC-Signature": "v1=deadbeef",
	}, hookPayload)
	if badCode != 401 {
		t.Fatalf("expected 401 for bad HMAC, got %d", badCode)
	}

	validSig := signHookReq(trigSecret, ts, hookPayload)
	okCode, okObj, okRaw := httpMethodRaw(t, "POST", srv.URL+"/v1/hooks/triggers/"+depID, "", map[string]string{
		"X-OAC-Timestamp": ts,
		"X-OAC-Signature": validSig,
	}, hookPayload)
	if okCode != 202 || okObj["deduplicated"] != false {
		t.Fatalf("expected 202 deduplicated=false, got %d: %s", okCode, okRaw)
	}
	// Duplicate event_id deduplicates cleanly
	dupCode, dupObj, dupRaw := httpMethodRaw(t, "POST", srv.URL+"/v1/hooks/triggers/"+depID, "", map[string]string{
		"X-OAC-Timestamp": ts,
		"X-OAC-Signature": validSig,
	}, hookPayload)
	if dupCode != 202 || dupObj["deduplicated"] != true {
		t.Fatalf("expected 202 deduplicated=true, got %d: %s", dupCode, dupRaw)
	}

	if _, err := engine.DispatchDueOnce(ctx); err != nil {
		t.Fatal(err)
	}
	hookRunID := okObj["run"].(map[string]any)["id"].(string)
	var hookRunStatus, hookSessID string
	_ = st.db.QueryRow(`SELECT status, session_id FROM deployment_runs WHERE run_id = ?`, hookRunID).Scan(&hookRunStatus, &hookSessID)
	if hookRunStatus != "succeeded" || hookSessID == "" {
		t.Fatalf("expected triggered run succeeded with session_id, got status=%s sess=%s", hookRunStatus, hookSessID)
	}
	_, _, evListObj, evListRaw := httpJSON(t, "GET", srv.URL+"/v1/sessions/"+hookSessID+"/events", key, nil, nil)
	if !strings.Contains(evListRaw, "triggered via webhook") || len(evListObj["data"].([]any)) == 0 {
		t.Fatalf("expected overridden webhook message in session events, got %s", evListRaw)
	}

	// Negative paths: missing event_id (400), stale timestamp (401), paused deployment (400), disabled trigger (403)
	noEvBody := []byte(`{"text":"no event id"}`)
	noEvCode, _, _ := httpMethodRaw(t, "POST", srv.URL+"/v1/hooks/triggers/"+depID, "", map[string]string{
		"X-OAC-Timestamp": ts,
		"X-OAC-Signature": signHookReq(trigSecret, ts, noEvBody),
	}, noEvBody)
	if noEvCode != 400 {
		t.Fatalf("expected 400 for missing event_id, got %d", noEvCode)
	}
	staleTS := fmt.Sprintf("%d", time.Now().Add(-10*time.Minute).Unix())
	staleCode, _, _ := httpMethodRaw(t, "POST", srv.URL+"/v1/hooks/triggers/"+depID, "", map[string]string{
		"X-OAC-Timestamp": staleTS,
		"X-OAC-Signature": signHookReq(trigSecret, staleTS, hookPayload),
	}, hookPayload)
	if staleCode != 401 {
		t.Fatalf("expected 401 for stale timestamp, got %d", staleCode)
	}

	// Rotate trigger secret -> old secret rejected (401), new secret succeeds (202)
	rotCode, _, rotObj, rotRaw := httpJSON(t, "PATCH", srv.URL+"/v1/automations/"+depID, key, nil, map[string]any{"rotate_trigger": true})
	if rotCode != 200 {
		t.Fatalf("rotate trigger failed %d: %s", rotCode, rotRaw)
	}
	newTrigSecret := rotObj["trigger_secret"].(string)
	if newTrigSecret == "" || newTrigSecret == trigSecret {
		t.Fatalf("expected fresh trigger_secret on rotate")
	}
	oldReject, _, _ := httpMethodRaw(t, "POST", srv.URL+"/v1/hooks/triggers/"+depID, "", map[string]string{
		"X-OAC-Timestamp": ts,
		"X-OAC-Signature": signHookReq(trigSecret, ts, []byte(`{"event_id":"ev_after_rot"}`)),
	}, []byte(`{"event_id":"ev_after_rot"}`))
	if oldReject != 401 {
		t.Fatalf("expected 401 for rotated-out secret, got %d", oldReject)
	}
	newAcc, _, newAccRaw := httpMethodRaw(t, "POST", srv.URL+"/v1/hooks/triggers/"+depID, "", map[string]string{
		"X-OAC-Timestamp": ts,
		"X-OAC-Signature": signHookReq(newTrigSecret, ts, []byte(`{"event_id":"ev_after_rot_ok"}`)),
	}, []byte(`{"event_id":"ev_after_rot_ok"}`))
	if newAcc != 202 {
		t.Fatalf("expected 202 with new rotated secret, got %d: %s", newAcc, newAccRaw)
	}
	// Deployment without enable_trigger returns 403
	_, _, noTrigObj, _ := httpJSON(t, "POST", srv.URL+"/v1/automations", key, nil, map[string]any{
		"name":            "no-trig",
		"session_params":  map[string]any{"agent": agID, "environment_id": envID},
		"initial_message": map[string]any{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "x"}}},
	})
	noTrigCode, _, _ := httpMethodRaw(t, "POST", srv.URL+"/v1/hooks/triggers/"+noTrigObj["id"].(string), "", map[string]string{
		"X-OAC-Timestamp": ts,
		"X-OAC-Signature": validSig,
	}, hookPayload)
	if noTrigCode != 403 {
		t.Fatalf("expected 403 for disabled trigger endpoint, got %d", noTrigCode)
	}
	_, _, _, _ = httpJSON(t, "POST", srv.URL+"/v1/automations/"+depID+"/pause", key, nil, nil)
	pausedHookCode, _, _ := httpMethodRaw(t, "POST", srv.URL+"/v1/hooks/triggers/"+depID, "", map[string]string{
		"X-OAC-Timestamp": ts,
		"X-OAC-Signature": signHookReq(newTrigSecret, ts, []byte(`{"event_id":"ev_while_paused"}`)),
	}, []byte(`{"event_id":"ev_while_paused"}`))
	if pausedHookCode != 400 {
		t.Fatalf("expected 400 for trigger on paused deployment, got %d", pausedHookCode)
	}

	// 2. Channels: Connection + Binding (`reuse_session`) + Outbound reply on settle
	var repMu sync.Mutex
	var replies []map[string]any
	replySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		repMu.Lock()
		replies = append(replies, body)
		repMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer replySrv.Close()

	ccCode, _, ccObj, ccRaw := httpJSON(t, "POST", srv.URL+"/v1/channels/connections", key, nil, map[string]any{
		"provider": "webhook",
		"name":     "ops-bot",
		"config":   map[string]any{"reply_url": replySrv.URL},
	})
	if ccCode != 200 {
		t.Fatalf("create channel connection: %d %s", ccCode, ccRaw)
	}
	connID := ccObj["id"].(string)
	chSecret := ccObj["secret"].(string)

	cbCode, _, _, cbRaw := httpJSON(t, "POST", srv.URL+"/v1/channels/bindings", key, nil, map[string]any{
		"connection_id":  connID,
		"chat_id":        "chat_ops_1",
		"session_mode":   "reuse_session",
		"session_params": map[string]any{"agent": agID, "environment_id": envID, "title": "Ops Chat"},
	})
	if cbCode != 200 {
		t.Fatalf("create channel binding: %d %s", cbCode, cbRaw)
	}

	// Unbound chat silently ignored (200 {"ignored":true})
	unbBody := []byte(`{"event_id":"ch_unb_1","chat_id":"chat_unknown","text":"hello"}`)
	unbCode, unbObj, unbRaw := httpMethodRaw(t, "POST", srv.URL+"/v1/hooks/channels/"+connID, "", map[string]string{
		"X-OAC-Timestamp": ts,
		"X-OAC-Signature": signHookReq(chSecret, ts, unbBody),
	}, unbBody)
	if unbCode != 200 || unbObj["ignored"] != true {
		t.Fatalf("expected 200 ignored=true for unbound chat, got %d: %s", unbCode, unbRaw)
	}

	// First inbound message in topic -> creates new session and replies upon settle
	chMsg1 := []byte(`{"event_id":"ch_ev_1","chat_id":"chat_ops_1","thread_id":"topic_1","text":"first turn"}`)
	c1Code, c1Obj, c1Raw := httpMethodRaw(t, "POST", srv.URL+"/v1/hooks/channels/"+connID, "", map[string]string{
		"X-OAC-Timestamp": ts,
		"X-OAC-Signature": signHookReq(chSecret, ts, chMsg1),
	}, chMsg1)
	if c1Code != 202 {
		t.Fatalf("inbound channel msg 1 failed %d: %s", c1Code, c1Raw)
	}
	run1ID := c1Obj["run"].(map[string]any)["id"].(string)
	if _, err := engine.DispatchDueOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var sess1ID string
	_ = st.db.QueryRow(`SELECT session_id FROM deployment_runs WHERE run_id = ?`, run1ID).Scan(&sess1ID)
	r1Deadline := time.Now().Add(8 * time.Second)
	r1Sent := 0
	for time.Now().Before(r1Deadline) {
		n, err := engine.ProcessRepliesOnce(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			r1Sent = n
			break
		}
		time.Sleep(35 * time.Millisecond)
	}
	if r1Sent == 0 {
		t.Fatalf("timed out waiting for 1st channel outbound reply")
	}

	// Second inbound message in same topic -> reuses EXACT same session_id & replies again
	chMsg2 := []byte(`{"event_id":"ch_ev_2","chat_id":"chat_ops_1","thread_id":"topic_1","text":"follow up"}`)
	c2Code, c2Obj, c2Raw := httpMethodRaw(t, "POST", srv.URL+"/v1/hooks/channels/"+connID, "", map[string]string{
		"X-OAC-Timestamp": ts,
		"X-OAC-Signature": signHookReq(chSecret, ts, chMsg2),
	}, chMsg2)
	if c2Code != 202 {
		t.Fatalf("inbound channel msg 2 failed %d: %s", c2Code, c2Raw)
	}
	run2ID := c2Obj["run"].(map[string]any)["id"].(string)
	if _, err := engine.DispatchDueOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var sess2ID string
	_ = st.db.QueryRow(`SELECT session_id FROM deployment_runs WHERE run_id = ?`, run2ID).Scan(&sess2ID)
	if sess2ID != sess1ID {
		t.Fatalf("expected channel reuse_session to reuse %s, got %s", sess1ID, sess2ID)
	}
	// Wait briefly for 2nd turn to complete & deliver 2nd reply
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		_, _ = engine.ProcessRepliesOnce(ctx)
		repMu.Lock()
		rcnt := len(replies)
		repMu.Unlock()
		if rcnt >= 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	repMu.Lock()
	repCnt := len(replies)
	repMu.Unlock()
	if repCnt < 2 {
		t.Fatalf("expected at least 2 outbound channel replies, got %d", repCnt)
	}

	// Verify GET connections/bindings + DeleteChannelBinding + re-create binding for same chat_id
	lcCode, _, lcObj, lcRaw := httpJSON(t, "GET", srv.URL+"/v1/channels/connections", key, nil, nil)
	if lcCode != 200 || len(lcObj["data"].([]any)) == 0 {
		t.Fatalf("GET /v1/channels/connections failed %d: %s", lcCode, lcRaw)
	}
	lbCode, _, lbObj, lbRaw := httpJSON(t, "GET", srv.URL+"/v1/channels/bindings", key, nil, nil)
	if lbCode != 200 || len(lbObj["data"].([]any)) == 0 {
		t.Fatalf("GET /v1/channels/bindings failed %d: %s", lbCode, lbRaw)
	}
	bindID := lbObj["data"].([]any)[0].(map[string]any)["id"].(string)
	delBCode, _, _, _ := httpJSON(t, "DELETE", srv.URL+"/v1/channels/bindings/"+bindID, key, nil, nil)
	if delBCode != 200 {
		t.Fatalf("DELETE channel binding failed %d", delBCode)
	}
	rebindCode, _, _, rebindRaw := httpJSON(t, "POST", srv.URL+"/v1/channels/bindings", key, nil, map[string]any{
		"connection_id":  connID,
		"chat_id":        "chat_ops_1",
		"session_mode":   "new_session",
		"session_params": map[string]any{"agent": agID, "environment_id": envID},
	})
	if rebindCode != 200 {
		t.Fatalf("re-creating binding after delete failed %d: %s", rebindCode, rebindRaw)
	}
	// Send 2 inbound messages on new_session binding sharing correlation_key (omitted thread_id)
	// -> must create 2 distinct session_ids and deliver BOTH replies (last_reply_seq resets on session switch)
	nsSessIDs := make([]string, 0, 2)
	for idx := 1; idx <= 2; idx++ {
		msgBytes := []byte(fmt.Sprintf(`{"event_id":"ch_ns_%d","chat_id":"chat_ops_1","text":"new session turn %d"}`, idx, idx))
		nsCode, nsObj, nsRaw := httpMethodRaw(t, "POST", srv.URL+"/v1/hooks/channels/"+connID, "", map[string]string{
			"X-OAC-Timestamp": ts,
			"X-OAC-Signature": signHookReq(chSecret, ts, msgBytes),
		}, msgBytes)
		if nsCode != 202 {
			t.Fatalf("new_session inbound %d failed %d: %s", idx, nsCode, nsRaw)
		}
		nsRunID := nsObj["run"].(map[string]any)["id"].(string)
		if _, err := engine.DispatchDueOnce(ctx); err != nil {
			t.Fatal(err)
		}
		var nsSessID string
		_ = st.db.QueryRow(`SELECT session_id FROM deployment_runs WHERE run_id = ?`, nsRunID).Scan(&nsSessID)
		nsSessIDs = append(nsSessIDs, nsSessID)
		nsDeadline := time.Now().Add(8 * time.Second)
		nsSent := 0
		for time.Now().Before(nsDeadline) {
			n, err := engine.ProcessRepliesOnce(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if n > 0 {
				nsSent = n
				break
			}
			time.Sleep(35 * time.Millisecond)
		}
		if nsSent == 0 {
			t.Fatalf("timed out waiting for new_session outbound reply #%d", idx)
		}
	}
	if nsSessIDs[0] == "" || nsSessIDs[1] == "" || nsSessIDs[0] == nsSessIDs[1] {
		t.Fatalf("expected 2 distinct non-empty session_ids in new_session mode, got %v", nsSessIDs)
	}
	repMu.Lock()
	nsRepCnt := len(replies)
	lastRepText, _ := replies[nsRepCnt-1]["text"].(string)
	repMu.Unlock()
	if nsRepCnt < 4 || strings.TrimSpace(lastRepText) == "" {
		t.Fatalf("expected 4th outbound reply with non-empty text for 2nd new_session turn, count=%d text=%q", nsRepCnt, lastRepText)
	}

	// Verify Feishu bot_access_token is sealed (NOT stored in config_json or returned by GET) and sent on outbound reply
	var fsMu sync.Mutex
	var fsAuth string
	fsReplySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fsMu.Lock()
		fsAuth = r.Header.Get("Authorization")
		fsMu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer fsReplySrv.Close()
	fsCCCode, _, fsCCObj, fsCCRaw := httpJSON(t, "POST", srv.URL+"/v1/channels/connections", key, nil, map[string]any{
		"provider": "feishu",
		"name":     "feishu-bot",
		"secret":   "fs-sign-secret",
		"config": map[string]any{
			"api_base_url":     fsReplySrv.URL,
			"bot_access_token": "t-feishu-super-secret",
		},
	})
	if fsCCCode != 200 {
		t.Fatalf("create feishu connection failed %d: %s", fsCCCode, fsCCRaw)
	}
	if strings.Contains(fsCCRaw, "t-feishu-super-secret") {
		t.Fatalf("bot_access_token leaked in create response: %s", fsCCRaw)
	}
	fsConnID := fsCCObj["id"].(string)
	var storedCfgJSON string
	_ = st.db.QueryRow(`SELECT config_json FROM channel_connections WHERE connection_id = ?`, fsConnID).Scan(&storedCfgJSON)
	if strings.Contains(storedCfgJSON, "t-feishu-super-secret") {
		t.Fatalf("bot_access_token leaked in plaintext config_json: %s", storedCfgJSON)
	}
	_, _, _, fsBindRaw := httpJSON(t, "POST", srv.URL+"/v1/channels/bindings", key, nil, map[string]any{
		"connection_id":  fsConnID,
		"chat_id":        "oc_fs_1",
		"session_mode":   "new_session",
		"session_params": map[string]any{"agent": agID, "environment_id": envID},
	})
	_ = fsBindRaw
	fsEv := []byte(`{"header":{"event_id":"ev_fs_1","event_type":"im.message.receive_v1"},"event":{"message":{"message_id":"om_1","chat_id":"oc_fs_1","content":"{\"text\":\"feishu run\"}"}}}`)
	fsHookCode, fsHookObj, fsHookRaw := httpMethodRaw(t, "POST", srv.URL+"/v1/hooks/channels/"+fsConnID, "", map[string]string{
		"X-OAC-Timestamp": ts,
		"X-OAC-Signature": signHookReq("fs-sign-secret", ts, fsEv),
	}, fsEv)
	if fsHookCode != 202 {
		t.Fatalf("feishu inbound failed %d: %s", fsHookCode, fsHookRaw)
	}
	if _, err := engine.DispatchDueOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var fsSessID string
	_ = st.db.QueryRow(`SELECT session_id FROM deployment_runs WHERE run_id = ?`, fsHookObj["run"].(map[string]any)["id"].(string)).Scan(&fsSessID)
	fsDeadline := time.Now().Add(8 * time.Second)
	fsSent := 0
	for time.Now().Before(fsDeadline) {
		n, err := engine.ProcessRepliesOnce(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			fsSent = n
			break
		}
		time.Sleep(35 * time.Millisecond)
	}
	if fsSent == 0 {
		t.Fatalf("timed out waiting for feishu outbound reply")
	}
	_, _, fsListObj, fsListRaw := httpJSON(t, "GET", srv.URL+"/v1/channels/connections", key, nil, nil)
	if fsListObj["data"] == nil || strings.Contains(fsListRaw, "t-feishu-super-secret") {
		t.Fatalf("GET /v1/channels/connections must redact bot_access_token: %s", fsListRaw)
	}
	var replySeq int64
	_ = st.db.QueryRow(`SELECT COALESCE(MAX(last_reply_seq), 0) FROM channel_session_mappings WHERE session_id = ?`, fsSessID).Scan(&replySeq)
	if replySeq <= 0 {
		t.Fatalf("expected channel_session_mappings.last_reply_seq > 0 after reply, got %d", replySeq)
	}
	fsMu.Lock()
	gotFSAuth := fsAuth
	fsMu.Unlock()
	if gotFSAuth != "Bearer t-feishu-super-secret" {
		t.Fatalf("expected Feishu reply Bearer token header, got %q", gotFSAuth)
	}
}



func TestG8IdempotencyClaimTokenAndDeletedSessionReplyFailure(t *testing.T) {
	ctx := context.Background()
	nowMs := time.Now().UnixMilli()
	clock := &atomic.Int64{}
	clock.Store(nowMs)
	st := newTestStack(t, nil)
	idem := store.NewIdempotencyStore(st.db, clock.Load)

	// Worker 1 acquires key, then stalls > 60s; Worker 2 takes over stale in_progress row.
	// Stalled Worker 1's AbortClaimed / CompleteClaimed MUST NOT clobber Worker 2's row!
	b1, err := idem.Begin(ctx, "grp_idem", "POST", "/v1/sessions", "k_stale_1", "sha_a")
	if err != nil || !b1.Acquired || b1.ClaimToken == "" {
		t.Fatalf("b1 Begin unexpected: res=%+v err=%v", b1, err)
	}
	clock.Add(65_000)
	b2, err := idem.Begin(ctx, "grp_idem", "POST", "/v1/sessions", "k_stale_1", "sha_b")
	if err != nil || !b2.Acquired || b2.ClaimToken == "" || b2.ClaimToken == b1.ClaimToken {
		t.Fatalf("b2 stale takeover unexpected: res=%+v err=%v", b2, err)
	}
	_ = idem.AbortClaimed(ctx, "grp_idem", "POST", "/v1/sessions", "k_stale_1", b1.ClaimToken)
	_ = idem.CompleteClaimed(ctx, "grp_idem", "POST", "/v1/sessions", "k_stale_1", b1.ClaimToken, 200, "application/json", []byte(`{"id":"stale_worker_1"}`))
	// Worker 3 trying same sha_b should STILL see Worker 2 in_progress (409 conflict), not Worker 1's completion/abort.
	if _, b3Err := idem.Begin(ctx, "grp_idem", "POST", "/v1/sessions", "k_stale_1", "sha_b"); b3Err == nil {
		t.Fatalf("expected 409 in_progress after stale Worker 1 AbortClaimed/CompleteClaimed")
	}
	if err := idem.CompleteClaimed(ctx, "grp_idem", "POST", "/v1/sessions", "k_stale_1", b2.ClaimToken, 200, "application/json", []byte(`{"id":"winner_worker_2"}`)); err != nil {
		t.Fatal(err)
	}
	replay, err := idem.Begin(ctx, "grp_idem", "POST", "/v1/sessions", "k_stale_1", "sha_b")
	if err != nil || !replay.Replayed || !strings.Contains(string(replay.Body), "winner_worker_2") {
		t.Fatalf("expected Worker 2 replay preserved, got %+v err=%v", replay, err)
	}

	// Verify soft-deleted session with pending reply marks reply_status='failed' instead of infinite skipIDs loop.
	_, engine, srv := attachAutomations(t, st, automation.Config{})
	key, envID, agID := seedGroupAndEnvAgent(t, st, "grp_del_rep", "del@example.com", "fake-model", "")
	ccCode, _, ccObj, ccRaw := httpJSON(t, "POST", srv.URL+"/v1/channels/connections", key, nil, map[string]any{
		"provider": "webhook", "name": "del-bot",
	})
	if ccCode != 200 {
		t.Fatalf("create conn: %d %s", ccCode, ccRaw)
	}
	_, _, _, _ = httpJSON(t, "POST", srv.URL+"/v1/channels/bindings", key, nil, map[string]any{
		"connection_id":  ccObj["id"].(string),
		"chat_id":        "chat_del_1",
		"session_mode":   "new_session",
		"session_params": map[string]any{"agent": agID, "environment_id": envID},
	})
	ts := fmt.Sprintf("%d", time.Now().Unix())
	msg := []byte(`{"event_id":"ev_del_1","chat_id":"chat_del_1","text":"delete me"}`)
	hCode, hObj, hRaw := httpMethodRaw(t, "POST", srv.URL+"/v1/hooks/channels/"+ccObj["id"].(string), "", map[string]string{
		"X-OAC-Timestamp": ts,
		"X-OAC-Signature": signHookReq(ccObj["secret"].(string), ts, msg),
	}, msg)
	if hCode != 202 {
		t.Fatalf("hook failed %d: %s", hCode, hRaw)
	}
	if _, err := engine.DispatchDueOnce(ctx); err != nil {
		t.Fatal(err)
	}
	runID := hObj["run"].(map[string]any)["id"].(string)
	var sessID string
	_ = st.db.QueryRow(`SELECT session_id FROM deployment_runs WHERE run_id = ?`, runID).Scan(&sessID)
	delCode, _, _, delRaw := httpJSON(t, "DELETE", srv.URL+"/v1/sessions/"+sessID, key, nil, nil)
	if delCode != 200 {
		t.Fatalf("DELETE session %s failed %d: %s", sessID, delCode, delRaw)
	}
	if _, err := engine.ProcessRepliesOnce(ctx); err != nil {
		t.Fatal(err)
	}
	var replyStatus string
	_ = st.db.QueryRow(`SELECT reply_status FROM deployment_runs WHERE run_id = ?`, runID).Scan(&replyStatus)
	if replyStatus != "failed" {
		t.Fatalf("expected deleted session reply to become failed without stalling, got %q", replyStatus)
	}
}
