package integration_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/policy"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)


func waitEnvBuildStatus(t *testing.T, st *testStack, key, envID, buildID, wantStatus string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		_, _, bObj, _ := httpJSON(t, "GET", st.srv.URL+"/v1/environments/"+envID+"/builds/"+buildID, key, nil, nil)
		if bObj["status"] == wantStatus {
			_, _, eObj, _ := httpJSON(t, "GET", st.srv.URL+"/v1/environments/"+envID, key, nil, nil)
			return eObj
		}
		time.Sleep(35 * time.Millisecond)
	}
	_, _, bObj, bRaw := httpJSON(t, "GET", st.srv.URL+"/v1/environments/"+envID+"/builds/"+buildID, key, nil, nil)
	t.Fatalf("timed out waiting build %s status=%s (got %v: %s)", buildID, wantStatus, bObj["status"], bRaw)
	return nil
}

func TestMCPOAuthPKCECallbackAndDualTrackRefresh(t *testing.T) {
	ctx := context.Background()
	nowMs := time.Now().UnixMilli()
	clock := &atomic.Int64{}
	clock.Store(nowMs)

	st := newTestStack(t, nil)
	vs, err := store.NewVaultStore(st.db, []byte("0123456789abcdef0123456789abcdef"), clock.Load)
	if err != nil {
		t.Fatal(err)
	}
	defer vs.Close()
	st.cp.Vaults = vs
	st.sessions.SetVaultStore(vs)

	// Mock OAuth AS supporting RFC 9728 protected-resource -> RFC 8414 metadata + PKCE S256 token + refresh.
	var mu sync.Mutex
	var lastCodeChallenge string
	var refreshCount atomic.Int32
	var forcePermanentRefreshFail atomic.Bool
	var oauthBase string

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"authorization_servers": []string{oauthBase + "/authz"},
			})
		case "/.well-known/oauth-authorization-server/authz", "/authz/.well-known/oauth-authorization-server":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"issuer":                 oauthBase,
				"authorization_endpoint": oauthBase + "/authorize",
				"token_endpoint":         oauthBase + "/token",
			})
		case "/token":
			_ = r.ParseForm()
			gt := r.FormValue("grant_type")
			if gt == "authorization_code" {
				verifier := r.FormValue("code_verifier")
				sum := sha256.Sum256([]byte(verifier))
				gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
				mu.Lock()
				wantChallenge := lastCodeChallenge
				mu.Unlock()
				if gotChallenge != wantChallenge {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant", "error_description": "pkce mismatch"})
					return
				}
				cid := r.FormValue("client_id")
				sec := r.FormValue("client_secret")
				if cid == "cid_other_unregistered" {
					if sec != "" {
						w.WriteHeader(http.StatusUnauthorized)
						_ = json.NewEncoder(w).Encode(map[string]any{"error": "unexpected_leaked_secret"})
						return
					}
				} else if sec != "cli-secret-xyz" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  "tok_initial_111",
					"refresh_token": "ref_tok_111",
					"expires_in":    120,
					"scope":         "mcp:tools",
				})
				return
			}
			if gt == "refresh_token" {
				if forcePermanentRefreshFail.Load() {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(map[string]any{"error": "invalid_grant"})
					return
				}
				n := refreshCount.Add(1)
				time.Sleep(40 * time.Millisecond)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token":  fmt.Sprintf("tok_refreshed_%d", n),
					"refresh_token": fmt.Sprintf("ref_tok_%d", n+100),
					"expires_in":    300,
				})
				return
			}
			w.WriteHeader(http.StatusBadRequest)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer oauthSrv.Close()
	oauthBase = oauthSrv.URL

	key, _, _ := seedGroupAndEnvAgent(t, st, "grp_oauth", "oauth@example.com", "fake-model", "")

	// 1. SSRF protection rejects 127.0.0.1 discovery when AllowPrivateIPs = false.
	vCode, _, vObj, vRaw := httpJSON(t, "POST", st.srv.URL+"/v1/vaults", key, nil, map[string]any{"display_name": "oauth-vault"})
	if vCode != 200 {
		t.Fatalf("create vault: %d %s", vCode, vRaw)
	}
	vaultID := vObj["id"].(string)

	vs.SetOAuthConfig(store.OAuthConfig{AllowPrivateIPs: false})
	ssrfCode, _, _, ssrfRaw := httpJSON(t, "POST", st.srv.URL+"/v1/vaults/"+vaultID+"/credentials:connect", key, nil, map[string]any{
		"mcp_server_url": oauthBase + "/mcp",
		"client_id":      "cid_1",
		"redirect_uri":   "https://app.example.com/callback",
	})
	if ssrfCode != 400 {
		t.Fatalf("expected SSRF 400 with AllowPrivateIPs=false, got %d: %s", ssrfCode, ssrfRaw)
	}

	// Enable loopback for local mock + configure redirect allowlist.
	vs.SetOAuthConfig(store.OAuthConfig{
		AllowPrivateIPs:   true,
		RedirectAllowlist: []string{st.srv.URL + "/v1/oauth/callback"},
	})

	// 2. Register static OAuth client with DEK-sealed client_secret.
	regCode, _, regObj, regRaw := httpJSON(t, "POST", st.srv.URL+"/v1/vaults/"+vaultID+"/oauth/clients", key, nil, map[string]any{
		"server_origin": oauthBase,
		"client_id":     "cid_static_1",
		"client_secret": "cli-secret-xyz",
		"redirect_uri":  st.srv.URL + "/v1/oauth/callback",
	})
	if regCode != 200 || regObj["has_secret"] != true || strings.Contains(regRaw, "cli-secret-xyz") {
		t.Fatalf("register oauth client failed/leaked %d: %s", regCode, regRaw)
	}
	globalCode, _, _, _ := httpJSON(t, "POST", st.srv.URL+"/v1/vaults/"+vaultID+"/oauth/clients", key, nil, map[string]any{
		"server_origin": oauthBase,
		"client_id":     "cid_global",
		"global":        true,
	})
	if globalCode != 403 {
		t.Fatalf("expected 403 when tenant API sets global=true on oauth client reg, got %d", globalCode)
	}
	// Secondary client registration for CRUD + mismatched client_id secret isolation check.
	reg2Code, _, reg2Obj, _ := httpJSON(t, "POST", st.srv.URL+"/v1/vaults/"+vaultID+"/oauth/clients", key, nil, map[string]any{
		"server_origin": "https://other-mcp.example.com",
		"client_id":     "cid_temp_del",
		"client_secret": "temp-sec",
	})
	if reg2Code != 200 {
		t.Fatalf("expected temp reg create 200, got %d", reg2Code)
	}
	listRegCode, _, listRegObj, _ := httpJSON(t, "GET", st.srv.URL+"/v1/vaults/"+vaultID+"/oauth/clients", key, nil, nil)
	if listRegCode != 200 || len(listRegObj["data"].([]any)) != 2 {
		t.Fatalf("expected 2 oauth client registrations, got %d (%v)", listRegCode, listRegObj)
	}
	reg2ID := reg2Obj["id"].(string)
	delRegCode, _, _ := httpMethodRaw(t, "DELETE", st.srv.URL+"/v1/vaults/"+vaultID+"/oauth/clients/"+reg2ID, key, nil, nil)
	if delRegCode != 200 {
		t.Fatalf("expected 200 deleting oauth client reg, got %d", delRegCode)
	}
	delMissingCode, _, _ := httpMethodRaw(t, "DELETE", st.srv.URL+"/v1/vaults/"+vaultID+"/oauth/clients/"+reg2ID, key, nil, nil)
	if delMissingCode != 404 {
		t.Fatalf("expected 404 deleting missing oauth client reg, got %d", delMissingCode)
	}
	errCbCode, _, _ := httpMethodRaw(t, "GET", st.srv.URL+"/v1/oauth/callback?error=access_denied&error_description=nope", "", nil, nil)
	if errCbCode != 400 {
		t.Fatalf("expected 400 on GET /v1/oauth/callback?error=access_denied, got %d", errCbCode)
	}
	// Reject unlisted redirect_uri.
	badRedirCode, _, _, _ := httpJSON(t, "POST", st.srv.URL+"/v1/vaults/"+vaultID+"/credentials/oauth/connect", key, nil, map[string]any{
		"mcp_server_url": oauthBase + "/mcp",
		"redirect_uri":   "https://evil.example.com/steal",
	})
	if badRedirCode != 400 {
		t.Fatalf("expected 400 on unallowlisted redirect_uri, got %d", badRedirCode)
	}

	// 3. Start OAuth connect (RFC 9728 -> RFC 8414 discovery + PKCE S256 + sealed verifier).
	connCode, _, connObj, connRaw := httpJSON(t, "POST", st.srv.URL+"/v1/vaults/"+vaultID+"/credentials:connect", key, nil, map[string]any{
		"mcp_server_url": oauthBase + "/mcp",
		"display_name":   "Mock MCP OAuth",
		"scopes":         "mcp:tools",
	})
	if connCode != 200 {
		t.Fatalf("connect failed %d: %s", connCode, connRaw)
	}
	authURLStr := connObj["authorization_url"].(string)
	parsedAuthU, _ := url.Parse(authURLStr)
	stateParam := parsedAuthU.Query().Get("state")
	challengeParam := parsedAuthU.Query().Get("code_challenge")
	if stateParam == "" || challengeParam == "" || parsedAuthU.Query().Get("code_challenge_method") != "S256" {
		t.Fatalf("unexpected authorization_url params: %s", authURLStr)
	}
	mu.Lock()
	lastCodeChallenge = challengeParam
	mu.Unlock()

	// 4. Complete pre-auth /v1/oauth/callback -> atomically consumes state & persists DEK-sealed credential.
	cbCode, cbObj, cbRaw := httpMethodRaw(t, "GET", st.srv.URL+"/v1/oauth/callback?state="+url.QueryEscape(stateParam)+"&code=auth_code_1", "", nil, nil)
	if cbCode != 200 || strings.Contains(cbRaw, "tok_initial_111") || strings.Contains(cbRaw, "ref_tok_111") {
		t.Fatalf("oauth callback failed or leaked token %d: %s", cbCode, cbRaw)
	}
	credID := cbObj["credential"].(map[string]any)["id"].(string)

	// Replaying the same state must fail atomically (single-use state).
	replayCode, _, _ := httpMethodRaw(t, "GET", st.srv.URL+"/v1/oauth/callback?state="+url.QueryEscape(stateParam)+"&code=auth_code_1", "", nil, nil)
	if replayCode != 400 {
		t.Fatalf("expected 400 replaying consumed OAuth state, got %d", replayCode)
	}

	// Resolve returns initial token without refresh while >60s remains.
	hdrs1, err := vs.ResolveMCPHeaders(ctx, "grp_oauth", []string{vaultID}, oauthBase+"/mcp")
	if err != nil || hdrs1["Authorization"] != "Bearer tok_initial_111" {
		t.Fatalf("expected initial token, got %v err=%v", hdrs1, err)
	}

	// 5. Advance clock into 60s skew window -> concurrent ResolveMCPHeaders triggers single lazy refresh (DB lease stampede guard).
	clock.Add(75 * 1000) // 45s left (<60s skew)
	var wg sync.WaitGroup
	results := make([]string, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			h, rErr := vs.ResolveMCPHeaders(ctx, "grp_oauth", []string{vaultID}, oauthBase+"/mcp")
			if rErr == nil && h != nil {
				results[idx] = h["Authorization"]
			}
		}(i)
	}
	wg.Wait()
	if refreshCount.Load() != 1 {
		t.Fatalf("expected concurrent refresh stampede guard to run 1 refresh, got %d", refreshCount.Load())
	}
	for i, got := range results {
		if got != "Bearer tok_refreshed_1" {
			t.Fatalf("goroutine %d expected Bearer tok_refreshed_1, got %q", i, got)
		}
	}

	// 6. Advance clock into 5-minute background window -> RefreshDueMCPOAuthCredentials refreshes proactively.
	clock.Add(270 * 1000) // <5m remaining before 300s expiry
	refreshed, err := vs.RefreshDueMCPOAuthCredentials(ctx)
	if err != nil || refreshed != 1 || refreshCount.Load() != 2 {
		t.Fatalf("expected background refresh count 1 (total 2), got refreshed=%d total=%d err=%v", refreshed, refreshCount.Load(), err)
	}

	// 7. Permanent invalid_grant marks needs_reauth=true without crashing ResolveMCPHeaders (returns nil).
	forcePermanentRefreshFail.Store(true)
	failStatus1, _, failRefreshRaw := httpMethodRaw(t, "POST", st.srv.URL+"/v1/vaults/"+vaultID+"/credentials/"+credID+"/refresh", key, nil, []byte(`{}`))
	if failStatus1 != 400 {
		t.Fatalf("expected 400 on invalid_grant refresh, got %d: %s", failStatus1, failRefreshRaw)
	}
	_, _, gotCredObj, gotCredRaw := httpJSON(t, "GET", st.srv.URL+"/v1/vaults/"+vaultID+"/credentials/"+credID, key, nil, nil)
	if gotCredObj["auth"].(map[string]any)["needs_reauth"] != true {
		t.Fatalf("expected needs_reauth=true after invalid_grant, got: %s", gotCredRaw)
	}
	if hAfterFail, hErr := vs.ResolveMCPHeaders(ctx, "grp_oauth", []string{vaultID}, oauthBase+"/mcp"); hErr != nil || hAfterFail != nil {
		t.Fatalf("expected ResolveMCPHeaders to return nil without crashing session when needs_reauth=true, got h=%v err=%v", hAfterFail, hErr)
	}

	// 8. Verify vault_audit and RedactSecretVariants.
	audCode, _, audObj, audRaw := httpJSON(t, "GET", st.srv.URL+"/v1/vaults/"+vaultID+"/audit", key, nil, nil)
	if audCode != 200 || len(audObj["data"].([]any)) < 4 {
		t.Fatalf("expected >=4 vault_audit records, got %d: %s", audCode, audRaw)
	}
	rawSec := "super-secret+val/1"
	dirty := "raw=" + rawSec + " b64=" + base64.StdEncoding.EncodeToString([]byte(rawSec)) + " url=" + url.QueryEscape(rawSec)
	clean := store.RedactSecretVariants(dirty, []string{rawSec})
	if strings.Contains(clean, rawSec) || strings.Contains(clean, base64.StdEncoding.EncodeToString([]byte(rawSec))) || strings.Contains(clean, url.QueryEscape(rawSec)) {
		t.Fatalf("expected all secret encoding variants redacted, got: %s", clean)
	}

	// 9. Verify POST /v1/oauth/callback form_post + JSON modes, explicit refresh 400 on needs_reauth,
	// and deleted-vault rejection at callback completion.
	_, _, connFormObj, _ := httpJSON(t, "POST", st.srv.URL+"/v1/vaults/"+vaultID+"/credentials:connect", key, nil, map[string]any{
		"mcp_server_url": oauthBase + "/mcp",
		"client_id":      "cid_other_unregistered",
	})
	formAuthU, _ := url.Parse(connFormObj["authorization_url"].(string))
	mu.Lock()
	lastCodeChallenge = formAuthU.Query().Get("code_challenge")
	mu.Unlock()
	formBody := url.Values{"state": {formAuthU.Query().Get("state")}, "code": {"auth_code_form"}}.Encode()
	fReq, _ := http.NewRequest("POST", st.srv.URL+"/v1/oauth/callback", strings.NewReader(formBody))
	fReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	fResp, fErr := http.DefaultClient.Do(fReq)
	if fErr != nil || fResp.StatusCode != 200 {
		t.Fatalf("expected 200 on POST /v1/oauth/callback form_post, got %v err=%v", fResp, fErr)
	}
	fResp.Body.Close()

	// Reject inline client_secret on connect with clear 400 instead of silently dropping it.
	inlineSecStatus, _, inlineSecBody := httpMethodRaw(t, "POST", st.srv.URL+"/v1/vaults/"+vaultID+"/credentials:connect", key, map[string]string{"Content-Type": "application/json"}, []byte(fmt.Sprintf(`{"mcp_server_url":%q,"client_id":"cid_inline","client_secret":"sec_inline"}`, oauthBase+"/mcp")))
	if inlineSecStatus != 400 {
		t.Fatalf("expected 400 rejecting inline client_secret on connect, got %d: %s", inlineSecStatus, inlineSecBody)
	}

	// Verify 200 OK on POST /v1/oauth/callback with Content-Type: application/json.
	_, _, connJSONObj, _ := httpJSON(t, "POST", st.srv.URL+"/v1/vaults/"+vaultID+"/credentials:connect", key, nil, map[string]any{
		"mcp_server_url": oauthBase + "/mcp",
	})
	jsonAuthU, _ := url.Parse(connJSONObj["authorization_url"].(string))
	mu.Lock()
	lastCodeChallenge = jsonAuthU.Query().Get("code_challenge")
	mu.Unlock()
	jsonCbStatus, jsonCbObj, jsonCbRaw := httpMethodRaw(t, "POST", st.srv.URL+"/v1/oauth/callback", "", map[string]string{"Content-Type": "application/json"}, []byte(fmt.Sprintf(`{"state":%q,"code":"auth_code_json"}`, jsonAuthU.Query().Get("state"))))
	if jsonCbStatus != 200 || jsonCbObj["type"] != "oauth_callback_complete" {
		t.Fatalf("expected 200 oauth_callback_complete on POST application/json callback, got %d: %s", jsonCbStatus, jsonCbRaw)
	}
	jsonCredID := jsonCbObj["credential"].(map[string]any)["id"].(string)

	// Deleted vault mid-flight: start flow in a fresh vault, delete the vault, then complete POST JSON callback -> 400 "target vault no longer exists".
	_, _, delVObj, _ := httpJSON(t, "POST", st.srv.URL+"/v1/vaults", key, nil, map[string]any{"display_name": "ephemeral-vault"})
	delVID := delVObj["id"].(string)
	_, _, connDelObj, _ := httpJSON(t, "POST", st.srv.URL+"/v1/vaults/"+delVID+"/credentials/oauth/connect", key, nil, map[string]any{
		"mcp_server_url": oauthBase + "/mcp",
	})
	delAuthU, _ := url.Parse(connDelObj["authorization_url"].(string))
	delStatus, _, _ := httpMethodRaw(t, "DELETE", st.srv.URL+"/v1/vaults/"+delVID, key, nil, nil)
	if delStatus != 200 {
		t.Fatalf("delete ephemeral vault failed: %d", delStatus)
	}
	delCbStatus, _, delCbRaw := httpMethodRaw(t, "POST", st.srv.URL+"/v1/oauth/callback", "", map[string]string{"Content-Type": "application/json"}, []byte(fmt.Sprintf(`{"state":%q,"code":"code_deleted_vault"}`, delAuthU.Query().Get("state"))))
	if delCbStatus != 400 || !strings.Contains(delCbRaw, "target vault no longer exists") {
		t.Fatalf("expected 400 'target vault no longer exists' on POST JSON callback for deleted vault, got %d: %s", delCbStatus, delCbRaw)
	}

	// Concurrent transient 5xx failure must cause stampede waiter(s) to receive an error (502), never the stale expired token.
	// Seed jsonCredID with already-expired expires_at and unreachable token endpoint for transient 502 stampede test.
	_, _ = st.db.Exec(`UPDATE vault_credentials SET public_auth_json = JSON_SET(public_auth_json, '$.expires_at', '2020-01-01T00:00:00Z', '$.refresh.token_endpoint', 'http://127.0.0.1:1/unreachable') WHERE credential_id = ?`, jsonCredID)
	var swg sync.WaitGroup
	errs := make([]error, 2)
	toks := make([]string, 2)
	for i := 0; i < 2; i++ {
		swg.Add(1)
		go func(idx int) {
			defer swg.Done()
			_, tok, rErr := vs.RefreshMCPOAuthCredential(ctx, "grp_oauth", vaultID, jsonCredID, false)
			toks[idx] = tok
			errs[idx] = rErr
		}(i)
	}
	swg.Wait()
	for i := 0; i < 2; i++ {
		if errs[i] == nil || toks[i] != "" {
			t.Fatalf("expected transient failure error and empty token for concurrent caller %d, got tok=%q err=%v", i, toks[i], errs[i])
		}
	}

	// Verify explicit refresh HTTP status (400 when permanent failure/needs_reauth) and StartOAuthRefreshLoop / Close lifecycle.
	if failRefreshStatus, _, failRefreshBody := httpMethodRaw(t, "POST", st.srv.URL+"/v1/vaults/"+vaultID+"/credentials/"+credID+"/refresh", key, nil, []byte(`{}`)); failRefreshStatus != 400 {
		t.Fatalf("expected 400 on POST .../refresh after needs_reauth, got %d: %s", failRefreshStatus, failRefreshBody)
	}
	vs.StartOAuthRefreshLoop(ctx, 20*time.Millisecond)
	time.Sleep(50 * time.Millisecond)
	vs.Close()
}

func TestSafetyRetractTurnAndPreviewSuppression(t *testing.T) {
	ctx := context.Background()
	st := newTestStack(t, nil)
	key, envID, agID := seedGroupAndEnvAgent(t, st, "grp_safety_retract", "safety@example.com", "fake-model", "")

	// 1. Trailing agent.message suppression in ReadTail/ListEvents before non-agent.message closure.
	_, _, sHoldObj, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", key, nil, map[string]any{
		"agent": agID, "environment_id": envID,
	})
	holdID := sHoldObj["id"].(string)
	holdRef := contracts.ThreadRef{SessionID: holdID, ThreadID: contracts.MainThreadID}
	wHold := st.sl.Bind(holdRef, nil)
	if _, err := wHold.Append(ctx, []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}}, contracts.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := wHold.AppendContext(ctx, 0, []contracts.NewEvent{{
		Type:    "agent.message",
		Affects: "context",
		Body:    contracts.RawJSON(`{"record":{"message_id":"msg-trailing-1","turn_id":"t1","message":{"role":"assistant","content":[{"type":"text","text":"draft-unclosed"}]}}}`),
	}}); err != nil {
		t.Fatal(err)
	}
	// While trailing agent.message is last in log, ListEvents holds it back!
	_, _, heldPage, heldRaw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+holdID+"/events", key, nil, nil)
	if strings.Contains(heldRaw, "draft-unclosed") {
		t.Fatalf("expected trailing agent.message suppressed before closure, got: %v (%s)", heldPage, heldRaw)
	}
	if _, err := wHold.Append(ctx, []contracts.NewEvent{{Type: "session.status_idle", Body: contracts.RawJSON(`{"stop_reason":{"type":"end_turn"}}`)}}, contracts.AppendOptions{}); err != nil {
		t.Fatal(err)
	}
	_, _, releasedPage, releasedRaw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+holdID+"/events", key, nil, nil)
	if !strings.Contains(releasedRaw, "draft-unclosed") {
		t.Fatalf("expected trailing agent.message released after session.status_idle, got: %v (%s)", releasedPage, releasedRaw)
	}

	// 2. Preview suppression when SafetyReviewer == nil (passes through) vs != nil (suppressed).
	_, _, passSess, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", key, nil, map[string]any{
		"agent": agID, "environment_id": envID,
	})
	passID := passSess["id"].(string)
	_, _, _, _ = httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+passID+"/events", key, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "hello safe world"}}}},
	})
	waitTurnCompleted(t, st, key, passID)
	passPrevs, pErr := st.previews.Read(ctx, passID, contracts.PreviewReadOptions{})
	if pErr != nil || passPrevs == nil || len(passPrevs.Entries) == 0 {
		t.Fatalf("expected raw previews buffered when SafetyReviewer == nil, got %+v err=%v", passPrevs, pErr)
	}
	_, _, evNoRev, rawNoRev := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+passID+"/events", key, nil, nil)
	if len(evNoRev["data"].([]any)) == 0 {
		t.Fatalf("expected events without reviewer: %s", rawNoRev)
	}

	// 3. VerdictGuide -> agent.thread_context_replaced(retract-turn, output-guide-retry) hides retracted text & keeps guided text.
	st.cp.Policy = &policy.Engine{
		SafetyReviewer: policy.SafetyReviewerFunc(func(_ context.Context, req policy.SafetyReviewRequest) (*policy.SafetyReviewDecision, error) {
			if req.Stage == "stream_output" && strings.Contains(req.Content, "guide-me-trigger") {
				return &policy.SafetyReviewDecision{
					Verdict:     policy.VerdictGuide,
					Guidance:    "safe-guided-response",
					Replacement: "safe-guided-response",
					Reason:      "needs_tone_adjustment",
				}, nil
			}
			if req.Stage == "stream_output" && strings.Contains(req.Content, "block-me-trigger") {
				return &policy.SafetyReviewDecision{
					Verdict: policy.VerdictBlock,
					Reason:  "policy_violation",
				}, nil
			}
			return &policy.SafetyReviewDecision{Verdict: policy.VerdictPass}, nil
		}),
	}

	_, _, gSess, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", key, nil, map[string]any{
		"agent": agID, "environment_id": envID,
	})
	gID := gSess["id"].(string)
	_, _, _, _ = httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+gID+"/events", key, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "[directive:echo guide-me-trigger]"}}}},
	})
	waitTurnCompleted(t, st, key, gID)

	// Previews must have been suppressed while SafetyReviewer != nil.
	gPrevs, gPErr := st.previews.Read(ctx, gID, contracts.PreviewReadOptions{})
	if gPErr != nil || (gPrevs != nil && len(gPrevs.Entries) != 0) {
		t.Fatalf("expected 0 raw previews buffered when SafetyReviewer active, got %+v err=%v", gPrevs, gPErr)
	}

	_, _, _, gEvRaw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+gID+"/events", key, nil, nil)
	if strings.Contains(gEvRaw, "guide-me-trigger") && strings.Contains(gEvRaw, `"agent.message"`) {
		// Note user.message echoes prompt text `[directive:echo guide-me-trigger]`, verify agent.message projection does NOT contain it!
		var page struct {
			Data []map[string]any `json:"data"`
		}
		_ = json.Unmarshal([]byte(gEvRaw), &page)
		for _, ev := range page.Data {
			if ev["type"] == "agent.message" {
				eb, _ := json.Marshal(ev)
				if strings.Contains(string(eb), "guide-me-trigger") {
					t.Fatalf("retracted agent.message content leaked in projection: %s", string(eb))
				}
			}
		}
	}
	if !strings.Contains(gEvRaw, "safe-guided-response") {
		t.Fatalf("expected guided replacement response in projected events, got: %s", gEvRaw)
	}
	var retractCnt int
	_ = st.db.QueryRow(`SELECT COUNT(*) FROM events WHERE session_id = ? AND type = 'agent.thread_context_replaced'`, gID).Scan(&retractCnt)
	if retractCnt == 0 {
		t.Fatalf("expected agent.thread_context_replaced persisted in events for VerdictGuide")
	}
	assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: gID, ThreadID: contracts.MainThreadID})

	// 4. VerdictBlock -> output-final-recall + {"type":"redacted"} + closing stop_reason {"type":"refusal"}.
	_, _, bSess, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", key, nil, map[string]any{
		"agent": agID, "environment_id": envID,
	})
	bID := bSess["id"].(string)
	_, _, _, _ = httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+bID+"/events", key, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "[directive:echo block-me-trigger]"}}}},
	})
	waitTurnCompleted(t, st, key, bID)

	_, _, _, bEvRaw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+bID+"/events", key, nil, nil)
	if !strings.Contains(bEvRaw, `"type":"redacted"`) || !strings.Contains(bEvRaw, `"type":"refusal"`) {
		t.Fatalf("expected redacted block + refusal stop_reason on VerdictBlock, got: %s", bEvRaw)
	}
	var bPage struct {
		Data []map[string]any `json:"data"`
	}
	_ = json.Unmarshal([]byte(bEvRaw), &bPage)
	for _, ev := range bPage.Data {
		if ev["type"] == "agent.message" {
			eb, _ := json.Marshal(ev)
			if strings.Contains(string(eb), "block-me-trigger") {
				t.Fatalf("blocked agent.message leaked in projection: %s", string(eb))
			}
		}
	}
	assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: bID, ThreadID: contracts.MainThreadID})

	// 5. Direct ReviewOutputBatch flat agent.message check (ensures id/msg_id extracted and retract-turn emitted).
	flatOut, flatErr := policy.ReviewOutputBatch(ctx, st.cp.Policy.SafetyReviewer, "grp_safety_retract", bID, []contracts.NewEvent{{
		Type: "agent.message",
		Body: contracts.RawJSON(`{"id":"msg_flat_1","turn_id":"t_flat","content":[{"type":"text","text":"block-me-trigger"}]}`),
	}})
	if flatErr != nil || flatOut.Verdict != policy.VerdictBlock || len(flatOut.Events) != 2 ||
		flatOut.Events[0].Type != "agent.message" || flatOut.Events[1].Type != "agent.thread_context_replaced" {
		t.Fatalf("expected flat agent.message VerdictBlock redacted + retract-turn, got out=%+v err=%v", flatOut, flatErr)
	}
	if !strings.Contains(string(flatOut.Events[1].Body), `"msg_flat_1"`) || !strings.Contains(string(flatOut.Events[1].Body), `"output-final-recall"`) {
		t.Fatalf("expected flat message id deleted + output-final-recall, got: %s", string(flatOut.Events[1].Body))
	}
	_ = errors.New
}

func waitTurnCompleted(t *testing.T, st *testStack, key, sessID string) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		h, err := st.es.Head(context.Background(), contracts.ThreadRef{SessionID: sessID, ThreadID: contracts.MainThreadID})
		if err == nil && h.Status == contracts.ThreadStatusIdle && h.WakeAt == nil && h.SettledSeq > 0 {
			return
		}
		time.Sleep(35 * time.Millisecond)
	}
	waitSessionStatus(t, st, key, sessID, "idle")
}
