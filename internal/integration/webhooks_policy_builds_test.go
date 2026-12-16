package integration_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/policy"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/webhooks"
)

func uploadFileMultipartHTTP(t *testing.T, baseURL, apiKey, filename string, data []byte) (int, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/v1/files", &body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("x-api-key", apiKey)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestWebhookCRUDDeliveryCircuitBreakerAndTenantIsolation(t *testing.T) {
	st := newTestStack(t, nil)
	ctx := context.Background()
	keyA, _, _ := seedGroupAndEnvAgent(t, st, "grp_wh_a", "wh-a@example.com", "fake-model", "")
	keyB, _, _ := seedGroupAndEnvAgent(t, st, "grp_wh_b", "wh-b@example.com", "fake-model", "")

	type whReq struct {
		id   string
		ts   string
		sig  string
		body []byte
	}
	var mu sync.Mutex
	var received []whReq
	recvSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		received = append(received, whReq{
			id:   r.Header.Get("webhook-id"),
			ts:   r.Header.Get("webhook-timestamp"),
			sig:  r.Header.Get("webhook-signature"),
			body: b,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	defer recvSrv.Close()

	// 1. Create webhook endpoint -> secret returned ONCE
	code, _, epObj, raw := httpJSON(t, "POST", st.srv.URL+"/v1/webhook_endpoints", keyA, nil, map[string]any{
		"url":         recvSrv.URL,
		"description": "primary sink",
	})
	if code != 200 {
		t.Fatalf("POST /v1/webhook_endpoints failed %d: %s", code, raw)
	}
	epID := epObj["id"].(string)
	secKey, _ := epObj["secret"].(string)
	if !strings.HasPrefix(secKey, "whsec_") {
		t.Fatalf("expected whsec_ secret on create, got %q", secKey)
	}

	gCode, _, getObj, gRaw := httpJSON(t, "GET", st.srv.URL+"/v1/webhook_endpoints/"+epID, keyA, nil, nil)
	if gCode != 200 {
		t.Fatalf("GET /v1/webhook_endpoints/%s failed %d: %s", epID, gCode, gRaw)
	}
	if _, hasSec := getObj["secret"]; hasSec {
		t.Fatalf("GET must omit webhook secret, got %s", gRaw)
	}

	// 2. Vault mutation emits vault.created -> delivered & HMAC verified
	vCode, _, _, vRaw := httpJSON(t, "POST", st.srv.URL+"/v1/vaults", keyA, nil, map[string]any{"display_name": "wh-vault"})
	if vCode != 200 {
		t.Fatalf("POST /v1/vaults failed %d: %s", vCode, vRaw)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(received)
		mu.Unlock()
		if n >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	if len(received) < 1 {
		mu.Unlock()
		t.Fatal("timed out waiting for signed webhook delivery")
	}
	got := received[0]
	mu.Unlock()

	var tsInt int64
	if _, err := fmt.Sscanf(got.ts, "%d", &tsInt); err != nil {
		t.Fatalf("parse timestamp %q: %v", got.ts, err)
	}
	rawSec, dErr := base64.StdEncoding.DecodeString(strings.TrimPrefix(secKey, "whsec_"))
	if dErr != nil {
		t.Fatalf("decode secret %q: %v", secKey, dErr)
	}
	wantSig := webhooks.SignStandardWebhook(got.id, tsInt, got.body, rawSec)
	if got.sig != wantSig {
		t.Fatalf("webhook signature mismatch: got %q want %q", got.sig, wantSig)
	}
	if !strings.Contains(string(got.body), `"vault.created"`) {
		t.Fatalf("expected vault.created in body, got %s", got.body)
	}

	// 3. 3xx redirect auto-disables endpoint; PATCH status=enabled restores it.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://example.com/bounce", http.StatusMovedPermanently)
	}))
	defer redirSrv.Close()
	pCode, _, _, pRaw := httpJSON(t, "PATCH", st.srv.URL+"/v1/webhook_endpoints/"+epID, keyA, nil, map[string]any{
		"url": redirSrv.URL,
	})
	if pCode != 200 {
		t.Fatalf("PATCH url failed %d: %s", pCode, pRaw)
	}
	vrCode, _, _, vrRaw := httpJSON(t, "POST", st.srv.URL+"/v1/vaults", keyA, nil, map[string]any{"display_name": "wh-vault-redir"})
	if vrCode != 200 {
		t.Fatalf("POST /v1/vaults redir trigger failed %d: %s", vrCode, vrRaw)
	}
	deadline = time.Now().Add(5 * time.Second)
	disabled := false
	for time.Now().Before(deadline) {
		stCode, _, curEp, stRaw := httpJSON(t, "GET", st.srv.URL+"/v1/webhook_endpoints/"+epID, keyA, nil, nil)
		if stCode != 200 {
			t.Fatalf("GET endpoint failed %d: %s", stCode, stRaw)
		}
		if curEp["status"] == "disabled" && curEp["disabled_reason"] == "redirect_3xx" {
			disabled = true
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !disabled {
		t.Fatal("expected endpoint to auto-disable with redirect_3xx")
	}

	// 4. Consecutive 5xx failures reach short breaker window -> auto-disabled (consecutive_failures)
	fail500Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer fail500Srv.Close()
	ep5xxCode, _, ep5xxObj, ep5xxRaw := httpJSON(t, "POST", st.srv.URL+"/v1/webhook_endpoints", keyA, nil, map[string]any{
		"url":         fail500Srv.URL,
		"description": "5xx breaker sink",
		"event_types": []string{"agent.created"},
	})
	if ep5xxCode != 200 {
		t.Fatalf("create 5xx endpoint failed %d: %s", ep5xxCode, ep5xxRaw)
	}
	ep5xxID := ep5xxObj["id"].(string)
	shortDisp := webhooks.NewDispatcher(st.outbox, st.whEndpoints, webhooks.Config{
		AllowPrivateIPs: true,
		PollInterval:    15 * time.Millisecond,
		MaxConsecFailMs: 40,
		UsageExporter: webhooks.UsageExporterFunc(func(_ context.Context, _ store.UsageOutboxPayload) error {
			return fmt.Errorf("exporter unavailable")
		}),
	})
	sdCtx, sdCancel := context.WithCancel(ctx)
	shortDisp.Start(sdCtx)
	defer func() {
		sdCancel()
		shortDisp.Close()
	}()
	// Seed past failure start window so next failed delivery immediately crosses MaxConsecFailMs.
	past := time.Now().UnixMilli() - 100
	if _, err := st.db.ExecContext(ctx, `UPDATE webhook_endpoints SET failing_since_ms = ? WHERE endpoint_id = ?`, past, ep5xxID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.outbox.EnqueueWebhookEventsTx(ctx, st.db, "grp_wh_a", "agent.created", map[string]any{"id": "ag_fail"}, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(5 * time.Second)
	tripped := false
	for time.Now().Before(deadline) {
		c5, _, obj5, _ := httpJSON(t, "GET", st.srv.URL+"/v1/webhook_endpoints/"+ep5xxID, keyA, nil, nil)
		if c5 == 200 && obj5["status"] == "disabled" && obj5["disabled_reason"] == "consecutive_failures" {
			tripped = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !tripped {
		t.Fatal("expected consecutive 5xx failures to auto-disable endpoint with consecutive_failures")
	}

	reCode, _, reEp, reRaw := httpJSON(t, "PATCH", st.srv.URL+"/v1/webhook_endpoints/"+epID, keyA, nil, map[string]any{
		"url":    recvSrv.URL,
		"status": "enabled",
	})
	if reCode != 200 || reEp["status"] != "enabled" || reEp["disabled_reason"] != "" {
		t.Fatalf("re-enable PATCH failed %d: %s", reCode, reRaw)
	}

	// GET /v1/webhooks isolates grp_wh_a vs grp_wh_b
	_, err := st.outbox.EnqueueWebhookEventsTx(ctx, st.db, "grp_wh_a", "agent.created", map[string]any{"id": "ag_1"}, time.Now().UnixMilli())
	if err != nil {
		t.Fatalf("enqueue outbox row: %v", err)
	}
	dbCode, _, delivB, dbRaw := httpJSON(t, "GET", st.srv.URL+"/v1/webhooks", keyB, nil, nil)
	if dbCode != 200 {
		t.Fatalf("GET /v1/webhooks failed %d: %s", dbCode, dbRaw)
	}
	if arr, _ := delivB["data"].([]any); len(arr) != 0 {
		t.Fatalf("expected 0 deliveries visible to grp_wh_b, got %v", delivB)
	}
}

func TestPolicyCheckpointsHTTPGuardAndBrakeExemption(t *testing.T) {
	st := newTestStack(t, nil)
	ctx := context.Background()
	keyA, envID, agentID := seedGroupAndEnvAgent(t, st, "grp_pol", "pol@example.com", "fake-model", "")

	var guardMode atomic.Int32 // 0=allow, 1=402, 2=403, 3=500
	guardSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch guardMode.Load() {
		case 3:
			w.WriteHeader(http.StatusInternalServerError)
		case 1:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"allow":  false,
				"status": 402,
				"error": map[string]any{
					"type":    "insufficient_balance_error",
					"code":    "insufficient_balance",
					"message": "Workspace balance insufficient.",
				},
			})
		case 2:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"allow":  false,
				"status": 403,
				"error": map[string]any{
					"type":    "permission_error",
					"code":    "policy_forbidden",
					"message": "Action denied by HTTPGuard.",
				},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"allow": true})
		}
	}))
	defer guardSrv.Close()

	lim := policy.NewLimiter(policy.LimitsConfig{
		DefaultQPS:              100,
		DefaultBurst:            100,
		MaxRunningSessions:      1,
		MaxConcurrentSSE:        1,
		MaxStorageBytesPerGroup: 1024,
		MaxFileBytes:            512,
		RunningSessionCounter: func(c context.Context, gid string) (int, error) {
			var cnt int
			err := st.db.QueryRowContext(c,
				`SELECT COUNT(*) FROM session_metadata sm JOIN sessions s ON sm.session_id = s.session_id AND s.thread_id = 'main'
				 WHERE sm.group_id = ? AND sm.deleted_at IS NULL AND sm.archived_at IS NULL AND s.status IN ('running','yielded')`,
				gid,
			).Scan(&cnt)
			return cnt, err
		},
		GroupStorageBytesFunc: func(c context.Context, gid string) (int64, error) {
			var tot int64
			err := st.db.QueryRowContext(c, `SELECT COALESCE(SUM(size_bytes),0) FROM files WHERE group_id = ? AND deleted_at IS NULL`, gid).Scan(&tot)
			return tot, err
		},
	})
	chain := policy.NewGuardChain([]policy.GuardEntry{{
		Name: "wallet", On: []string{policy.ActionSessionCreate, policy.ActionSessionSendInput}, CacheTTL: 0, FailMode: policy.FailModeClosed,
		Guard: policy.NewHTTPGuard(guardSrv.URL, 2*time.Second),
	}})
	safety := policy.SafetyReviewerFunc(func(_ context.Context, req policy.SafetyReviewRequest) (*policy.SafetyReviewDecision, error) {
		if strings.Contains(req.Content, "forbidden_phrase") {
			return &policy.SafetyReviewDecision{Verdict: policy.VerdictBlock, Reason: "blocked_content"}, nil
		}
		return &policy.SafetyReviewDecision{Verdict: policy.VerdictPass}, nil
	})
	st.cp.Policy = &policy.Engine{Limits: lim, Guards: chain, SafetyReviewer: safety}

	// 1. Deterministic HTTPGuard 402 & 403 while running sessions == 0
	guardMode.Store(1)
	c402, _, _, r402 := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", keyA, nil, map[string]any{"agent": agentID, "environment_id": envID})
	if c402 != 402 || !strings.Contains(r402, "insufficient_balance") {
		t.Fatalf("expected deterministic 402 from HTTPGuard, got %d: %s", c402, r402)
	}
	guardMode.Store(2)
	c403, _, _, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", keyA, nil, map[string]any{"agent": agentID, "environment_id": envID})
	if c403 != 403 {
		t.Fatalf("expected deterministic 403 from HTTPGuard, got %d", c403)
	}

	// 2. Allow session create -> verify SafetyReviewer blocks bad input while allow passes
	guardMode.Store(0)
	sCode, _, sObj, sRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", keyA, nil, map[string]any{
		"agent": agentID, "environment_id": envID, "title": "brake-test",
	})
	if sCode != 200 {
		t.Fatalf("create session failed %d: %s", sCode, sRaw)
	}
	sessID := sObj["id"].(string)

	safCode, _, _, safRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sessID+"/events", keyA, nil, map[string]any{
		"events": []any{map[string]any{"type": "user.message", "content": []any{map[string]any{"type": "text", "text": "contains forbidden_phrase"}}}},
	})
	if safCode != 403 || !strings.Contains(safRaw, "blocked_content") {
		t.Fatalf("expected 403 from SafetyReviewer block, got %d: %s", safCode, safRaw)
	}

	// 3. Running-sessions limit=1 -> 429 on second session, then Guard=402 while under running cap=1 on user.message
	if err := st.es.Write(ctx, contracts.ThreadRef{SessionID: sessID, ThreadID: contracts.MainThreadID}, func(tx *store.EventTx) error {
		_, err := store.AppendAndAdvanceTx(ctx, tx, []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}})
		return err
	}); err != nil {
		t.Fatalf("mark running: %v", err)
	}
	s2Code, s2Hdr, _, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", keyA, nil, map[string]any{"agent": agentID, "environment_id": envID})
	if s2Code != 429 || s2Hdr.Get("Retry-After") == "" {
		t.Fatalf("expected 429 + Retry-After on session create at cap, got %d", s2Code)
	}

	// SSE cap = 1 -> open stream #1 via HTTP, verify stream #2 gets 429
	sseReq1, _ := http.NewRequest(http.MethodGet, st.srv.URL+"/v1/sessions/"+sessID+"/events/stream", nil)
	sseReq1.Header.Set("x-api-key", keyA)
	sseCtx, sseCancel := context.WithCancel(ctx)
	defer sseCancel()
	sseResp1, err := http.DefaultClient.Do(sseReq1.WithContext(sseCtx))
	if err != nil || sseResp1.StatusCode != 200 {
		t.Fatalf("open first SSE failed status=%v err=%v", sseResp1, err)
	}
	defer sseResp1.Body.Close()

	cSSE2, _, _, _ := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sessID+"/events/stream", keyA, nil, nil)
	if cSSE2 != 429 {
		t.Fatalf("expected 429 on second concurrent SSE stream, got %d", cSSE2)
	}
	sseCancel()
	_ = sseResp1.Body.Close()

	// Active session non-brake input (allow confirmation) MUST NOT deadlock under MaxRunningSessions=1 when guard allows
	allowCode, _, _, allowRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sessID+"/events", keyA, nil, map[string]any{
		"events": []any{map[string]any{"type": "user.tool_confirmation", "tool_use_id": "t_ok", "result": "allow"}},
	})
	if allowCode == 429 {
		t.Fatalf("active session confirmation deadlocked on running cap (429): %s", allowRaw)
	}

	// Mixed interrupt + user.message under guard block MUST NOT bypass
	guardMode.Store(1)
	mixCode, _, _, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sessID+"/events", keyA, nil, map[string]any{
		"events": []any{
			map[string]any{"type": "user.interrupt"},
			map[string]any{"type": "user.message", "content": []any{map[string]any{"type": "text", "text": "sneak"}}},
		},
	})
	if mixCode != 429 && mixCode != 402 {
		t.Fatalf("expected mixed batch to be blocked, got %d", mixCode)
	}

	// HARDCODED BRAKE EXEMPTION: user.interrupt MUST SUCCEED
	intCode, _, _, intRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sessID+"/events", keyA, nil, map[string]any{
		"events": []any{map[string]any{"type": "user.interrupt"}},
	})
	if intCode != 200 {
		t.Fatalf("expected brake user.interrupt to bypass policy (200), got %d: %s", intCode, intRaw)
	}

	// HTTP POST /v1/files Storage checks (413 per-file >512B, 200 <=512B x2, then 429 total >1024B)
	f413Code, f413Raw := uploadFileMultipartHTTP(t, st.srv.URL, keyA, "big.bin", make([]byte, 600))
	if f413Code != 413 {
		t.Fatalf("expected 413 on 600B > 512B POST /v1/files, got %d: %s", f413Code, f413Raw)
	}
	for _, fname := range []string{"ok1.bin", "ok2.bin"} {
		okCode, okRaw := uploadFileMultipartHTTP(t, st.srv.URL, keyA, fname, make([]byte, 450))
		if okCode != 200 {
			t.Fatalf("expected 200 uploading %s (450B), got %d: %s", fname, okCode, okRaw)
		}
	}
	f429Code, f429Raw := uploadFileMultipartHTTP(t, st.srv.URL, keyA, "overquota.bin", make([]byte, 200))
	if f429Code != 429 {
		t.Fatalf("expected 429 on 900+200 > 1024B POST /v1/files, got %d: %s", f429Code, f429Raw)
	}

	// HARDCODED BRAKE EXEMPTION: DELETE /sessions/{id} MUST SUCCEED
	delCode, _, _, delRaw := httpJSON(t, "DELETE", st.srv.URL+"/v1/sessions/"+sessID, keyA, nil, nil)
	if delCode != 200 {
		t.Fatalf("expected brake DELETE /sessions/{id} to bypass policy (200), got %d: %s", delCode, delRaw)
	}

	// fail_mode=closed returns 503 when guard down
	guardMode.Store(3)
	downCode, _, _, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", keyA, nil, map[string]any{"agent": agentID, "environment_id": envID})
	if downCode != 503 {
		t.Fatalf("expected 503 fail-closed when guard down, got %d", downCode)
	}

	// QPS rate limit 429 check via CheckQPS + HTTP header
	qpsLim := policy.NewLimiter(policy.LimitsConfig{DefaultQPS: 0.001, DefaultBurst: 1})
	st.cp.Policy = &policy.Engine{Limits: qpsLim}
	guardMode.Store(0)
	_ = qpsLim.CheckQPS("grp_pol", nil) // consume burst=1
	qpsCode, qpsHdr, _, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", keyA, nil, map[string]any{"agent": agentID, "environment_id": envID})
	if qpsCode != 429 || qpsHdr.Get("Retry-After") == "" {
		t.Fatalf("expected 429 + Retry-After on exhausted QPS, got %d", qpsCode)
	}
}

func TestEnvBuildsAndGitHubSessionResourcesAPI(t *testing.T) {
	st := newTestStack(t, nil)
	ctx := context.Background()
	keyA, _, agentID := seedGroupAndEnvAgent(t, st, "grp_eb", "eb@example.com", "fake-model", "")

	eCode, _, envObj, eRaw := httpJSON(t, "POST", st.srv.URL+"/v1/environments", keyA, nil, map[string]any{
		"name": "pkg-build-env",
		"config": map[string]any{
			"type":       "cloud",
			"packages":   map[string]any{"apt": []string{"jq"}, "npm": []string{"tsx"}},
			"networking": map[string]any{"type": "limited", "allow_package_managers": true},
		},
	})
	if eCode != 200 {
		t.Fatalf("POST /environments with packages failed %d: %s", eCode, eRaw)
	}
	pkgEnvID := envObj["id"].(string)
	initialBuildID, _ := envObj["latest_build_id"].(string)
	if initialBuildID == "" {
		t.Fatalf("expected latest_build_id on env with packages, got %s", eRaw)
	}
	// The build waits for a dispatcher; this test is one.
	if bCode, _, bObj, bRaw := httpJSON(t, "GET", st.srv.URL+"/v1/environments/"+pkgEnvID+"/builds/"+initialBuildID+"/status", keyA, nil, nil); bCode != 200 || bObj["status"] != "waiting" {
		t.Fatalf("build status before a dispatcher took it: %d %s", bCode, bRaw)
	}
	job, err := st.envBuilds.ClaimBuild(ctx, "disp_eb", contracts.WorkPollScope{})
	if err != nil || job == nil || job.BuildID != initialBuildID || len(job.Spec.Packages.Apt) != 1 || string(job.NetworkingJSON) == "" {
		t.Fatalf("claim build: job=%+v err=%v", job, err)
	}
	if ok, err := st.envBuilds.ReportBuild(ctx, contracts.EnvironmentBuildReport{BuildID: initialBuildID, Owner: "disp_eb", Log: "apt jq 1.6\nnpm tsx 4.7.0\n", Done: true, Provider: "fake"}); err != nil || !ok {
		t.Fatalf("report build: ok=%v err=%v", ok, err)
	}
	erCode, _, envReady, erRaw := httpJSON(t, "GET", st.srv.URL+"/v1/environments/"+pkgEnvID, keyA, nil, nil)
	if erCode != 200 || envReady["active_build_id"] != initialBuildID {
		t.Fatalf("expected 200 & active_build_id=%s, got %d (%s)", initialBuildID, erCode, erRaw)
	}
	lCode, _, logsObj, logsRaw := httpJSON(t, "GET", st.srv.URL+"/v1/environments/"+pkgEnvID+"/builds/"+initialBuildID+"/logs", keyA, nil, nil)
	if lCode != 200 || !strings.Contains(fmt.Sprint(logsObj["logs"]), "jq") || !strings.Contains(fmt.Sprint(logsObj["logs"]), "tsx") {
		t.Fatalf("expected 200 & package logs, got %d: %s", lCode, logsRaw)
	}

	// Metadata-only PATCH must NOT trigger a new build
	mpCode, _, envAfterMeta, mpRaw := httpJSON(t, "PATCH", st.srv.URL+"/v1/environments/"+pkgEnvID, keyA, nil, map[string]any{
		"description": "updated without packages",
		"metadata":    map[string]any{"team": "core"},
	})
	if mpCode != 200 || envAfterMeta["latest_build_id"] != initialBuildID {
		t.Fatalf("expected 200 & no rebuild on metadata-only update, got %d (%s)", mpCode, mpRaw)
	}

	// Attach github_repository at create and dynamically via /sessions/{id}/resources; never leak token
	const tok1 = "ghp_create_secret_111"
	const tok2 = "ghp_attach_secret_222"
	sCode, _, sObj, sRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", keyA, nil, map[string]any{
		"agent":          agentID,
		"environment_id": pkgEnvID,
		"resources": []any{
			map[string]any{
				"type":                "github_repository",
				"url":                 "https://github.com/org/repo-one",
				"authorization_token": tok1,
			},
		},
	})
	if sCode != 200 || strings.Contains(sRaw, tok1) {
		t.Fatalf("POST /sessions leaked token or failed %d: %s", sCode, sRaw)
	}
	sessID := sObj["id"].(string)

	arCode, _, _, arRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sessID+"/resources", keyA, nil, map[string]any{
		"type":                "github_repository",
		"url":                 "https://github.com/org/repo-two",
		"mount_path":          "/workspace/two",
		"checkout":            map[string]any{"type": "branch", "name": "dev"},
		"authorization_token": tok2,
	})
	if arCode != 200 || strings.Contains(arRaw, tok2) {
		t.Fatalf("POST /sessions/{id}/resources leaked token or failed %d: %s", arCode, arRaw)
	}

	wq := store.NewWorkQueue(st.db, st.es, st.sl, st.bell, store.WorkQueueOptions{
		WorkSecret: []byte("0123456789abcdef0123456789abcdef"),
		Vaults:     st.vaults,
		Skills:     st.skills,
		MasterKey:  []byte("0123456789abcdef0123456789abcdef"),
	})
	one := 1
	if err := st.es.Write(ctx, contracts.ThreadRef{SessionID: sessID, ThreadID: contracts.MainThreadID}, func(tx *store.EventTx) error {
		return tx.SetHead(ctx, store.HeadPatch{SandboxPending: &one})
	}); err != nil {
		t.Fatalf("mark sandbox_pending=1: %v", err)
	}
	item, pErr := wq.Poll(ctx, "disp_eb", 500, 45_000, 30_000)
	if pErr != nil || item == nil || len(item.Spec.GitRepos) != 2 {
		t.Fatalf("expected 2 GitRepos in polled work spec, got item=%+v err=%v", item, pErr)
	}
	if item.Spec.GitRepos[0].Token != tok1 || item.Spec.GitRepos[1].Token != tok2 {
		t.Fatalf("unexpected polled GitRepo tokens: %+v", item.Spec.GitRepos)
	}
}
