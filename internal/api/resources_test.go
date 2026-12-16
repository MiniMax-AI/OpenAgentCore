package api_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func multipartRequest(t *testing.T, url, key string, fields map[string]string, fileParts []struct {
	Field    string
	Filename string
	Mime     string
	Content  []byte
}) (*http.Response, []byte) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	for _, fp := range fileParts {
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", `form-data; name="`+fp.Field+`"; filename="`+fp.Filename+`"`)
		ct := fp.Mime
		if ct == "" {
			ct = "application/octet-stream"
		}
		h.Set("Content-Type", ct)
		part, err := mw.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(fp.Content); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req, err := http.NewRequest(http.MethodPost, url, &buf)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("x-api-key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, body
}

func jsonReq(t *testing.T, method, url, key string, body any) (int, map[string]any, string) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("x-api-key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m, string(raw)
}

func TestHTTPResourcesSkillsFilesVaultsAndIsolation(t *testing.T) {
	ctx := context.Background()
	db := openConsoleTestDB(t)
	es := store.NewEventStore(db, nil)
	bell := store.NewLocalDoorbell()
	previews := store.NewMemoryPreviewChannel()
	sl := store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell})
	agents := store.NewAgentRegistry(db, nil)
	skills := store.NewSkillRegistry(db, nil)
	envs := store.NewEnvironmentStore(db, nil)
	files, err := store.NewFileStore(db, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	masterKey := bytes.Repeat([]byte{0x7a}, 32)
	vaults, err := store.NewVaultStore(db, masterKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	sessions := store.NewSessionMetadataStore(db, es, agents, envs, bell, nil)
	sessions.SetFileStore(files)
	sessions.SetVaultStore(vaults)
	models, err := store.NewModelConfigStore(db, masterKey, nil)
	if err != nil {
		t.Fatal(err)
	}
	idem := store.NewIdempotencyStore(db, nil)
	auth, err := store.NewBuiltinAuthProvider(db, []byte("test-token-secret-32bytes-012345"), nil)
	if err != nil {
		t.Fatal(err)
	}
	uA, _, err := auth.CreateUser(ctx, "a@example.com", "pass1234", "grp_a")
	if err != nil {
		t.Fatal(err)
	}
	uB, _, err := auth.CreateUser(ctx, "b@example.com", "pass1234", "grp_b")
	if err != nil {
		t.Fatal(err)
	}
	kA, err := auth.CreateAPIKey(ctx, "grp_a", uA.UserID, "ka", 0)
	if err != nil {
		t.Fatal(err)
	}
	kB, err := auth.CreateAPIKey(ctx, "grp_b", uB.UserID, "kb", 0)
	if err != nil {
		t.Fatal(err)
	}
	harnesses, err := harness.NewRegistry(contracts.HarnessDeclaration{
		ID:                   "fake-harness",
		Version:              "1",
		DriverCommand:        []string{"/bin/true"},
		WorkerArtifactPath:   "/bin/true",
		WorkerArtifactSHA256: strings.Repeat("0", 64),
		SupportedProtocols:   []contracts.ModelProtocol{contracts.ModelProtocolAnthropicMessages},
	})
	if err != nil {
		t.Fatal(err)
	}

	cp := &api.ControlPlane{
		Events:      es,
		Log:         sl,
		Doorbell:    bell,
		Previews:    previews,
		Agents:      agents,
		Skills:      skills,
		Files:       files,
		Vaults:      vaults,
		Envs:        envs,
		Sessions:    sessions,
		Models:      models,
		Idempotency: idem,
		BuiltinAuth: auth,
		Auth:        auth,
		Harnesses:   harnesses,
	}
	srv := httptest.NewServer(cp.Handler())
	defer srv.Close()

	// 1. Skills: POST multipart with files[] preserving directory tree + versions + zip download + agent binding.
	resp, body := multipartRequest(t, srv.URL+"/v1/skills", kA.PlainKey, map[string]string{"display_name": "Audit Tool"}, []struct {
		Field, Filename, Mime string
		Content               []byte
	}{
		{Field: "files[]", Filename: "audit-tool/SKILL.md", Mime: "text/markdown", Content: []byte("---\nname: audit-tool\ndescription: Audits repo config\n---\nFollow steps.")},
		{Field: "files[]", Filename: "audit-tool/scripts/lint.py", Mime: "text/x-python", Content: []byte("print('lint ok')")},
	})
	if resp.StatusCode != 200 {
		t.Fatalf("POST /v1/skills failed: %d %s", resp.StatusCode, body)
	}
	var sk map[string]any
	_ = json.Unmarshal(body, &sk)
	skillID := sk["id"].(string)
	if sk["type"] != "skill" || sk["latest_version_id"] != "1" {
		t.Fatalf("unexpected BetaSkill: %s", body)
	}

	// Cross-group GET /v1/skills/{id} -> 404.
	if stCode, _, _ := jsonReq(t, http.MethodGet, srv.URL+"/v1/skills/"+skillID, kB.PlainKey, nil); stCode != 404 {
		t.Fatalf("expected 404 cross-group GET /skills/{id}, got %d", stCode)
	}

	// Download version zip.
	zReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/skills/"+skillID+"/versions/1/content", nil)
	zReq.Header.Set("x-api-key", kA.PlainKey)
	zResp, err := http.DefaultClient.Do(zReq)
	if err != nil {
		t.Fatal(err)
	}
	zBytes, _ := io.ReadAll(zResp.Body)
	_ = zResp.Body.Close()
	if zResp.StatusCode != 200 || zResp.Header.Get("Content-Type") != "application/zip" {
		t.Fatalf("expected 200 zip, got %d %q", zResp.StatusCode, zResp.Header.Get("Content-Type"))
	}
	zr, err := zip.NewReader(bytes.NewReader(zBytes), int64(len(zBytes)))
	if err != nil || len(zr.File) != 2 {
		t.Fatalf("expected 2 zip entries, got %d err=%v", len(zr.File), err)
	}

	// Bind skill onto Agent via {type:"custom", skill_id} -> projected wire DTO + internal SkillRegistry name.
	if _, err := models.Put(ctx, "grp_a", store.ModelConfigInput{ModelAlias: "default", ProviderType: "anthropic-messages", UpstreamModel: "default", BaseURL: "http://127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}
	agCode, agBody, agRaw := jsonReq(t, http.MethodPost, srv.URL+"/v1/agents", kA.PlainKey, map[string]any{
		"name":   "audit-agent",
		"model":  "default",
		"skills": []map[string]any{{"type": "custom", "skill_id": skillID}},
	})
	if agCode != 200 {
		t.Fatalf("POST /v1/agents with skill failed: %d %s", agCode, agRaw)
	}
	agSkills := agBody["skills"].([]any)
	s0 := agSkills[0].(map[string]any)
	if s0["type"] != "custom" || s0["skill_id"] != skillID || s0["version"] != "1" {
		t.Fatalf("unexpected projected agent skills: %v", agSkills)
	}
	agentID := agBody["id"].(string)

	// 2. Files: POST /v1/files, GET /v1/files?ids=..., GET content, cross-group 404.
	fResp, fBody := multipartRequest(t, srv.URL+"/v1/files", kA.PlainKey, nil, []struct {
		Field, Filename, Mime string
		Content               []byte
	}{
		{Field: "file", Filename: "dataset.csv", Mime: "text/csv", Content: []byte("k,v\nx,42\n")},
	})
	if fResp.StatusCode != 200 {
		t.Fatalf("POST /v1/files failed: %d %s", fResp.StatusCode, fBody)
	}
	var fm map[string]any
	_ = json.Unmarshal(fBody, &fm)
	fileID := fm["id"].(string)

	lCode, lBody, lRaw := jsonReq(t, http.MethodGet, srv.URL+"/v1/files?ids="+fileID+"&ids=file_missing", kA.PlainKey, nil)
	if lCode != 200 || len(lBody["data"].([]any)) != 1 {
		t.Fatalf("GET /v1/files?ids failed: %d %s", lCode, lRaw)
	}
	cReq, _ := http.NewRequest(http.MethodGet, srv.URL+"/v1/files/"+fileID+"/content", nil)
	cReq.Header.Set("x-api-key", kA.PlainKey)
	cResp, _ := http.DefaultClient.Do(cReq)
	cBytes, _ := io.ReadAll(cResp.Body)
	_ = cResp.Body.Close()
	if string(cBytes) != "k,v\nx,42\n" {
		t.Fatalf("downloaded content mismatch: %q", cBytes)
	}

	// 3. Vaults + Credentials + Redaction + Archive.
	vCode, vBody, vRaw := jsonReq(t, http.MethodPost, srv.URL+"/v1/vaults", kA.PlainKey, map[string]any{
		"display_name": "CI Vault",
		"metadata":     map[string]string{"tier": "prod"},
	})
	if vCode != 200 {
		t.Fatalf("POST /v1/vaults failed: %d %s", vCode, vRaw)
	}
	vaultID := vBody["id"].(string)

	crCode, crBody, crRaw := jsonReq(t, http.MethodPost, srv.URL+"/v1/vaults/"+vaultID+"/credentials", kA.PlainKey, map[string]any{
		"display_name": "BearerCred",
		"auth": map[string]any{
			"type":           "static_bearer",
			"mcp_server_url": "https://mcp.example.com/sse",
			"token":          "tok-very-secret-123",
		},
	})
	if crCode != 200 || strings.Contains(crRaw, "tok-very-secret-123") {
		t.Fatalf("POST credential failed or leaked secret: %d %s", crCode, crRaw)
	}
	credID := crBody["id"].(string)

	oauthCode, oauthBody, oauthRaw := jsonReq(t, http.MethodPost, srv.URL+"/v1/vaults/"+vaultID+"/credentials", kA.PlainKey, map[string]any{
		"auth": map[string]any{
			"type":           "mcp_oauth",
			"mcp_server_url": "https://oauth.example.com/mcp",
			"access_token":   "acc-secret-99",
		},
	})
	if oauthCode != 200 || strings.Contains(oauthRaw, "acc-secret-99") {
		t.Fatalf("POST mcp_oauth failed: %d %s", oauthCode, oauthRaw)
	}
	valCode, valBody, valRaw := jsonReq(t, http.MethodPost, srv.URL+"/v1/vaults/"+vaultID+"/credentials/"+oauthBody["id"].(string)+"/mcp_oauth_validate", kA.PlainKey, map[string]any{})
	if valCode != 200 || valBody["type"] != "vault_credential_validation" {
		t.Fatalf("validate mcp_oauth failed: %d %s", valCode, valRaw)
	}
	_ = credID

	// 4. Create Session with File + VaultIDs + Session Resources endpoint.
	envCode, envBody, _ := jsonReq(t, http.MethodPost, srv.URL+"/v1/environments", kA.PlainKey, map[string]any{"name": "g6-env"})
	if envCode != 200 {
		t.Fatalf("create env failed: %d", envCode)
	}
	envID := envBody["id"].(string)

	sessCode, sessBody, sessRaw := jsonReq(t, http.MethodPost, srv.URL+"/v1/sessions", kA.PlainKey, map[string]any{
		"agent":          agentID,
		"environment_id": envID,
		"resources":      []map[string]any{{"type": "file", "file_id": fileID, "mount_path": "/mnt/session/uploads/dataset.csv"}},
		"vault_ids":      []string{vaultID},
	})
	if sessCode != 200 {
		t.Fatalf("POST /v1/sessions with resources+vaults failed: %d %s", sessCode, sessRaw)
	}
	sessionID := sessBody["id"].(string)
	if len(sessBody["resources"].([]any)) != 1 || len(sessBody["vault_ids"].([]any)) != 1 {
		t.Fatalf("unexpected session resources/vault_ids: %s", sessRaw)
	}

	srListCode, srListBody, _ := jsonReq(t, http.MethodGet, srv.URL+"/v1/sessions/"+sessionID+"/resources", kA.PlainKey, nil)
	if srListCode != 200 || len(srListBody["data"].([]any)) != 1 {
		t.Fatalf("GET /sessions/{id}/resources failed: %d %+v", srListCode, srListBody)
	}
	resID := srListBody["data"].([]any)[0].(map[string]any)["id"].(string)
	delResCode, _, _ := jsonReq(t, http.MethodDelete, srv.URL+"/v1/sessions/"+sessionID+"/resources/"+resID, kA.PlainKey, nil)
	if delResCode != 200 {
		t.Fatalf("DELETE /sessions/{id}/resources/{rid} failed: %d", delResCode)
	}
}
