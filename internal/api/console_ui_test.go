package api_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func openConsoleTestDB(t *testing.T) *sql.DB {
	t.Helper()
	adminDSN := os.Getenv("OAC_TEST_MYSQL_DSN")
	if adminDSN == "" {
		pwPath := os.Getenv("OAC_TEST_MYSQL_PW_FILE")
		if pwPath == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			pwPath = filepath.Join(home, ".config", "openagentcore", "mysql-test.pw")
		}
		pwBytes, err := os.ReadFile(pwPath)
		if err != nil {
			t.Fatalf("read mysql pw %s: %v", pwPath, err)
		}
		adminDSN = fmt.Sprintf("root:%s@tcp(127.0.0.1:33306)/", strings.TrimSpace(string(pwBytes)))
	}
	ctx := context.Background()
	adminDB, err := store.OpenMySQL(ctx, adminDSN)
	if err != nil {
		t.Fatalf("open admin mysql: %v", err)
	}
	rnd := make([]byte, 4)
	_, _ = rand.Read(rnd)
	dbName := "oac_api_" + hex.EncodeToString(rnd)
	if _, err := adminDB.ExecContext(ctx, "CREATE DATABASE `"+dbName+"` DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"); err != nil {
		_ = adminDB.Close()
		t.Fatalf("create scratch db: %v", err)
	}
	t.Cleanup(func() {
		_, _ = adminDB.Exec("DROP DATABASE IF EXISTS `" + dbName + "`")
		_ = adminDB.Close()
	})
	db, err := store.OpenMySQL(ctx, strings.TrimRight(adminDSN, "/")+"/"+dbName)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := store.ApplySchema(ctx, db); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	return db
}

func doReq(t *testing.T, client *http.Client, method, url, bearer, groupID string, cookies []*http.Cookie, body any) (*http.Response, map[string]any, string) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if groupID != "" {
		req.Header.Set("X-Group-Id", groupID)
	}
	for _, c := range cookies {
		req.AddCookie(c)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp, m, string(raw)
}

func TestConsoleUIAndIAMRoutes(t *testing.T) {
	db := openConsoleTestDB(t)
	es := store.NewEventStore(db, nil)
	bell := store.NewLocalDoorbell()
	sl := store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell})
	agents := store.NewAgentRegistry(db, nil)
	envs := store.NewEnvironmentStore(db, nil)
	sessions := store.NewSessionMetadataStore(db, es, agents, envs, bell, nil)
	builtinAuth, err := store.NewBuiltinAuthProvider(db, []byte("test-token-secret-32-bytes-long!"), nil)
	if err != nil {
		t.Fatalf("NewBuiltinAuthProvider: %v", err)
	}
	hr, err := harness.NewRegistry(contracts.HarnessDeclaration{
		ID:                   "minimax-code",
		Version:              "1",
		DriverCommand:        []string{"/bin/true"},
		WorkerArtifactPath:   "/bin/true",
		WorkerArtifactSHA256: strings.Repeat("0", 64),
		SupportedProtocols:   []contracts.ModelProtocol{contracts.ModelProtocolAnthropicMessages},
		SupportsThinking:     true,
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}

	spaFS := fstest.MapFS{
		"index.html":    {Data: []byte("<!doctype html><html><body>OAC_SPA</body></html>")},
		"assets/app.js": {Data: []byte("console.log('oac');")},
	}
	cp := &api.ControlPlane{
		Events:         es,
		Log:            sl,
		Doorbell:       bell,
		Agents:         agents,
		Envs:           envs,
		Sessions:       sessions,
		BuiltinAuth:    builtinAuth,
		Auth:           builtinAuth,
		Harnesses:      hr,
		ConsoleHandler: api.NewConsoleSPAHandler(spaFS),
	}
	srv := httptest.NewServer(cp.Handler())
	defer srv.Close()

	noRedirect := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	// 1. Root redirects to /ma/, SPA serves index & assets & fallback, missing asset returns 404.
	rRoot, _, _ := doReq(t, noRedirect, "GET", srv.URL+"/", "", "", nil, nil)
	if rRoot.StatusCode != http.StatusFound || rRoot.Header.Get("Location") != "/ma/" {
		t.Fatalf("expected 302 -> /ma/, got %d %q", rRoot.StatusCode, rRoot.Header.Get("Location"))
	}
	rMa, _, _ := doReq(t, noRedirect, "GET", srv.URL+"/ma", "", "", nil, nil)
	if rMa.StatusCode != http.StatusMovedPermanently || rMa.Header.Get("Location") != "/ma/" {
		t.Fatalf("expected 301 -> /ma/, got %d %q", rMa.StatusCode, rMa.Header.Get("Location"))
	}
	rIndex, _, idxRaw := doReq(t, noRedirect, "GET", srv.URL+"/ma/", "", "", nil, nil)
	if rIndex.StatusCode != 200 || !strings.Contains(idxRaw, "OAC_SPA") || rIndex.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("unexpected /ma/ response: status=%d cc=%q raw=%q", rIndex.StatusCode, rIndex.Header.Get("Cache-Control"), idxRaw)
	}
	rRoute, _, routeRaw := doReq(t, noRedirect, "GET", srv.URL+"/ma/sessions/sess_123", "", "", nil, nil)
	if rRoute.StatusCode != 200 || !strings.Contains(routeRaw, "OAC_SPA") {
		t.Fatalf("expected SPA fallback for client route, got %d %q", rRoute.StatusCode, routeRaw)
	}
	rAsset, _, assetRaw := doReq(t, noRedirect, "GET", srv.URL+"/ma/assets/app.js", "", "", nil, nil)
	if rAsset.StatusCode != 200 || !strings.Contains(assetRaw, "console.log") || !strings.Contains(rAsset.Header.Get("Cache-Control"), "immutable") {
		t.Fatalf("unexpected /ma/assets/app.js response: status=%d cc=%q raw=%q", rAsset.StatusCode, rAsset.Header.Get("Cache-Control"), assetRaw)
	}
	rMissAsset, _, _ := doReq(t, noRedirect, "GET", srv.URL+"/ma/assets/missing.js", "", "", nil, nil)
	if rMissAsset.StatusCode != 404 {
		t.Fatalf("expected 404 for missing asset, got %d", rMissAsset.StatusCode)
	}
	rUnknown, unkBody, _ := doReq(t, noRedirect, "GET", srv.URL+"/nope", "", "", nil, nil)
	if rUnknown.StatusCode != 404 || unkBody["error"] == nil {
		t.Fatalf("expected 404 JSON for /nope, got %d %v", rUnknown.StatusCode, unkBody)
	}

	// 2. /v1/console/bootstrap unauthenticated, /cma/v1/console/* rejected with 404.
	rBoot, bootBody, bootRaw := doReq(t, noRedirect, "GET", srv.URL+"/v1/console/bootstrap", "", "", nil, nil)
	if rBoot.StatusCode != 200 || bootBody["auth_mode"] != "builtin" || bootBody["allow_signup"] != true {
		t.Fatalf("unexpected bootstrap response: status=%d raw=%s", rBoot.StatusCode, bootRaw)
	}
	if bootBody["first_run"] != true {
		t.Fatalf("an install with no account should report first_run: %s", bootRaw)
	}
	rCmaCon, _, _ := doReq(t, noRedirect, "POST", srv.URL+"/cma/v1/console/signup", "", "", nil, map[string]any{"email": "a@b.com", "password": "password123"})
	if rCmaCon.StatusCode != 401 && rCmaCon.StatusCode != 404 {
		t.Fatalf("expected /cma/v1/console/signup rejected, got %d", rCmaCon.StatusCode)
	}

	// 3. Signup user1 + user2 via /v1/console/signup, verify /me, groups, members, and API keys.
	su1Resp, su1Body, su1Raw := doReq(t, noRedirect, "POST", srv.URL+"/v1/console/signup", "", "", nil, map[string]any{
		"email": "owner@example.com", "password": "password123",
	})
	if su1Resp.StatusCode != 200 {
		t.Fatalf("signup1 failed: %d %s", su1Resp.StatusCode, su1Raw)
	}
	if _, after, raw := doReq(t, noRedirect, "GET", srv.URL+"/v1/console/bootstrap", "", "", nil, nil); after["first_run"] != nil {
		t.Fatalf("first_run should be gone once an account exists: %s", raw)
	}
	u1Cookies := su1Resp.Cookies()
	if len(u1Cookies) == 0 || u1Cookies[0].Name != "oac_session" {
		t.Fatalf("expected oac_session cookie, got %+v", u1Cookies)
	}
	_ = su1Body

	su2Resp, _, su2Raw := doReq(t, noRedirect, "POST", srv.URL+"/v1/console/signup", "", "", nil, map[string]any{
		"email": "collab@example.com", "password": "password123",
	})
	if su2Resp.StatusCode != 200 {
		t.Fatalf("signup2 failed: %d %s", su2Resp.StatusCode, su2Raw)
	}
	u2Cookies := su2Resp.Cookies()

	rMe, meBody, meRaw := doReq(t, noRedirect, "GET", srv.URL+"/v1/console/me", "", "", u1Cookies, nil)
	if rMe.StatusCode != 200 || meBody["role"] != "owner" {
		t.Fatalf("/me failed: %d %s", rMe.StatusCode, meRaw)
	}

	rGrp, grpBody, grpRaw := doReq(t, noRedirect, "POST", srv.URL+"/v1/console/groups", "", "", u1Cookies, map[string]any{"name": "Team Beta"})
	if rGrp.StatusCode != 200 || grpBody["group_id"] == "" {
		t.Fatalf("POST /groups failed: %d %s", rGrp.StatusCode, grpRaw)
	}
	teamBetaID := grpBody["group_id"].(string)

	// Switch to Team Beta via X-Group-Id, invite collab@example.com as member, then verify member cannot invite.
	rAddMem, memBody, memRaw := doReq(t, noRedirect, "POST", srv.URL+"/v1/console/groups/members", "", teamBetaID, u1Cookies, map[string]any{
		"email": "collab@example.com", "role": "member",
	})
	if rAddMem.StatusCode != 200 || memBody["role"] != "member" {
		t.Fatalf("POST /groups/members failed: %d %s", rAddMem.StatusCode, memRaw)
	}

	rMemberInvite, _, _ := doReq(t, noRedirect, "POST", srv.URL+"/v1/console/groups/members", "", teamBetaID, u2Cookies, map[string]any{
		"email": "anyone@example.com", "role": "member",
	})
	if rMemberInvite.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when role=member invites, got %d", rMemberInvite.StatusCode)
	}

	rListMem, listMemBody, _ := doReq(t, noRedirect, "GET", srv.URL+"/v1/console/groups/members", "", teamBetaID, u2Cookies, nil)
	if rListMem.StatusCode != 200 || len(listMemBody["data"].([]any)) != 2 {
		t.Fatalf("GET /groups/members unexpected: %d %v", rListMem.StatusCode, listMemBody)
	}

	// API Key create, list, /me rejects API key with 403, revoke, list shows revoked_at != 0.
	rCreateKey, keyBody, keyRaw := doReq(t, noRedirect, "POST", srv.URL+"/v1/console/api_keys", "", teamBetaID, u1Cookies, map[string]any{"name": "ci-key"})
	if rCreateKey.StatusCode != 200 || keyBody["api_key"] == "" {
		t.Fatalf("POST /api_keys failed: %d %s", rCreateKey.StatusCode, keyRaw)
	}
	plainKey := keyBody["api_key"].(string)
	keyID := keyBody["key_id"].(string)

	rMeWithKey, _, _ := doReq(t, noRedirect, "GET", srv.URL+"/v1/console/me", plainKey, "", nil, nil)
	if rMeWithKey.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on /v1/console/me with API key, got %d", rMeWithKey.StatusCode)
	}
	// Runtime api_key cannot list, mint, or revoke API keys.
	rKeyList, _, _ := doReq(t, noRedirect, "GET", srv.URL+"/v1/console/api_keys", plainKey, "", nil, nil)
	if rKeyList.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on GET /api_keys with API key, got %d", rKeyList.StatusCode)
	}
	rKeyMint, _, _ := doReq(t, noRedirect, "POST", srv.URL+"/v1/console/api_keys", plainKey, "", nil, map[string]any{"name": "escalate"})
	if rKeyMint.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on POST /api_keys with API key, got %d", rKeyMint.StatusCode)
	}
	rKeyDel, _, _ := doReq(t, noRedirect, "DELETE", srv.URL+"/v1/console/api_keys/"+keyID, plainKey, "", nil, nil)
	if rKeyDel.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 on DELETE /api_keys with API key, got %d", rKeyDel.StatusCode)
	}

	// role=member cannot revoke another user's key, while owner can revoke it.
	rMemberRevoke, _, _ := doReq(t, noRedirect, "DELETE", srv.URL+"/v1/console/api_keys/"+keyID, "", teamBetaID, u2Cookies, nil)
	if rMemberRevoke.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 when member revokes owner's key, got %d", rMemberRevoke.StatusCode)
	}

	rListKeys, listKeysBody, _ := doReq(t, noRedirect, "GET", srv.URL+"/v1/console/api_keys", "", teamBetaID, u1Cookies, nil)
	if rListKeys.StatusCode != 200 || len(listKeysBody["data"].([]any)) != 1 {
		t.Fatalf("GET /api_keys failed: %d %v", rListKeys.StatusCode, listKeysBody)
	}

	rRevoke, _, _ := doReq(t, noRedirect, "DELETE", srv.URL+"/v1/console/api_keys/"+keyID, "", teamBetaID, u1Cookies, nil)
	if rRevoke.StatusCode != 200 {
		t.Fatalf("DELETE /api_keys failed: %d", rRevoke.StatusCode)
	}

	// /bootstrap reports authenticated:true even if caller passes a stale X-Group-Id header.
	rBootCookie, bootCookieBody, _ := doReq(t, noRedirect, "GET", srv.URL+"/v1/console/bootstrap", "", "grp_nonexistent", u1Cookies, nil)
	if rBootCookie.StatusCode != 200 || bootCookieBody["authenticated"] != true {
		t.Fatalf("expected authenticated:true with stale X-Group-Id, got %d %v", rBootCookie.StatusCode, bootCookieBody)
	}

	// Bootstrap works even when BuiltinAuth is nil (e.g., static-key mode).
	cpStatic := &api.ControlPlane{
		Auth:      store.NewStaticKeyAuthProvider(map[string]contracts.AuthPrincipal{"k1": {GroupID: "grp_1", SubjectID: "sub_1"}}),
		Harnesses: hr,
	}
	srvStatic := httptest.NewServer(cpStatic.Handler())
	defer srvStatic.Close()
	rBootStatic, bootStaticBody, _ := doReq(t, noRedirect, "GET", srvStatic.URL+"/v1/console/bootstrap", "", "", nil, nil)
	if rBootStatic.StatusCode != 200 || bootStaticBody["auth_mode"] != "static-key" || bootStaticBody["allow_signup"] != false {
		t.Fatalf("unexpected static bootstrap: %d %v", rBootStatic.StatusCode, bootStaticBody)
	}

	// Empty ControlPlane (both Auth and BuiltinAuth nil) must not panic on typed-nil interface.
	cpNil := &api.ControlPlane{}
	srvNil := httptest.NewServer(cpNil.Handler())
	defer srvNil.Close()
	rBootNil, _, _ := doReq(t, noRedirect, "GET", srvNil.URL+"/v1/console/bootstrap", "", "", u1Cookies, nil)
	if rBootNil.StatusCode != 200 {
		t.Fatalf("expected 200 on nil-auth bootstrap, got %d", rBootNil.StatusCode)
	}
	rAgentsNil, _, _ := doReq(t, noRedirect, "GET", srvNil.URL+"/v1/agents", "", "", nil, nil)
	if rAgentsNil.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 on nil-auth /v1/agents, got %d", rAgentsNil.StatusCode)
	}
}
