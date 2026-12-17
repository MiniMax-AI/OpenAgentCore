package integration_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/dispatcher"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func uploadMultipartHelper(t *testing.T, url, key string, parts []struct{ Field, Filename, Content string }) map[string]any {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, p := range parts {
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", `form-data; name="`+p.Field+`"; filename="`+p.Filename+`"`)
		h.Set("Content-Type", "text/plain")
		pw, err := mw.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = pw.Write([]byte(p.Content))
	}
	_ = mw.Close()
	req, _ := http.NewRequest(http.MethodPost, url, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("x-api-key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("upload %s failed %d: %s", url, resp.StatusCode, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestEndToEndDispatcherFileMountAndMiniMaxSkillDelivery(t *testing.T) {
	st := newTestStack(t, nil)
	ctx := context.Background()

	// Seed auth user & API key.
	u, _, err := st.builtin.CreateUser(ctx, "g6@example.com", "password123", "grp_g6")
	if err != nil {
		t.Fatal(err)
	}
	k, err := st.builtin.CreateAPIKey(ctx, "grp_g6", u.UserID, "g6-key", 0)
	if err != nil {
		t.Fatal(err)
	}

	// Upload a skill & a file via HTTP ControlPlane.
	sk := uploadMultipartHelper(t, st.srv.URL+"/v1/skills", k.PlainKey, []struct{ Field, Filename, Content string }{
		{"files[]", "my-check/SKILL.md", "---\nname: my-check\ndescription: Custom Skill Check\n---\nVerify all steps carefully."},
	})
	skillID := sk["id"].(string)

	upFile := uploadMultipartHelper(t, st.srv.URL+"/v1/files", k.PlainKey, []struct{ Field, Filename, Content string }{
		{"file", "payload.txt", "mounted-secret-payload-v1"},
	})
	fileID := upFile["id"].(string)

	// Create Agent with the custom skill & verify internal SkillRegistry resolves via harness RPC.
	connectModel(t, st, "grp_g6", "default")
	agCode, _, agBody, agRaw := httpJSON(t, "POST", st.srv.URL+"/v1/agents", k.PlainKey, nil, map[string]any{
		"name":   "skill-agent",
		"model":  "default",
		"skills": []map[string]any{{"type": "custom", "skill_id": skillID}},
	})
	if agCode != 200 {
		t.Fatalf("create agent: %d %s", agCode, agRaw)
	}
	agentID := agBody["id"].(string)

	// Verify internal SkillRegistry returns SKILL.md for the builtin harness's runner.skills.getSkills.
	recs, err := st.skills.GetSkills(ctx, "grp_g6", []contracts.SkillRef{{Name: "my-check", Version: "1"}})
	if err != nil || len(recs) != 1 || !strings.Contains(recs[0].SkillMd, "Verify all steps carefully.") {
		t.Fatalf("SkillRegistry resolution failed: %+v err=%v", recs, err)
	}

	envCode, _, envBody, _ := httpJSON(t, "POST", st.srv.URL+"/v1/environments", k.PlainKey, nil, map[string]any{"name": "g6-env"})
	if envCode != 200 {
		t.Fatalf("create env: %d", envCode)
	}
	envID := envBody["id"].(string)

	sessCode, _, sessBody, sessRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", k.PlainKey, nil, map[string]any{
		"agent":          agentID,
		"environment_id": envID,
		"resources":      []map[string]any{{"type": "file", "file_id": fileID, "mount_path": "/mnt/session/uploads/sub/payload.txt"}},
	})
	if sessCode != 200 {
		t.Fatalf("create session: %d %s", sessCode, sessRaw)
	}
	sessID := sessBody["id"].(string)

	// Drive WorkQueue + Dispatcher + FakeSandboxProvider and verify PatchMkdir & PatchCopyFile materialization!
	workerScript := filepath.Join(t.TempDir(), "worker.mjs")
	workerBytes := []byte("console.log('worker-ok');\n")
	if err := os.WriteFile(workerScript, workerBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	wSum := sha256.Sum256(workerBytes)
	workSecret := []byte("g6-work-secret-32bytes-012345678")
	wq := store.NewWorkQueue(st.db, st.es, st.sl, st.bell, store.WorkQueueOptions{
		WorkSecret: workSecret,
		HarnessResolver: func(b contracts.HarnessBinding) (contracts.HarnessDeclaration, error) {
			return contracts.HarnessDeclaration{
				ID:                   b.ID,
				Version:              b.Version,
				WorkerArtifactPath:   workerScript,
				WorkerArtifactSHA256: hex.EncodeToString(wSum[:]),
			}, nil
		},
	})
	// Cleanly test Dispatcher materializing FileMounts via FakeSandboxProvider History + instDir.
	fp, err := sandbox.NewFakeSandboxProvider(sandbox.FakeSandboxOptions{
		CustomExecStream: func(ctx context.Context, snap sandbox.ListedSandbox, spec contracts.ExecStreamSpec, _, _ io.Writer) (contracts.ExecHandle, error) {
			return dummyHandle{}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fp.Close()

	workerRPCSrv := api.NewWorkerRPCServer(st.db, st.es, st.sl, st.bell, wq, workSecret)
	workerHTTP := httptest.NewServer(workerRPCSrv)
	defer workerHTTP.Close()

	disp := dispatcher.New(dispatcher.Config{
		WorkerRPCURL:      workerHTTP.URL,
		HandoffWaitMs:     5000,
		ReclaimOlderThanMs: 5000,
	}, wq, fp, dispatcher.NewSandboxTable(st.db, nil))

	dispCtx, dispCancel := context.WithCancel(ctx)
	defer dispCancel()
	go func() { _ = disp.Start(dispCtx) }()

	// Request a sandbox tool call to wake dispatcher.
	head := st.sl.Bind(contracts.ThreadRef{SessionID: sessID, ThreadID: contracts.MainThreadID}, nil)
	if wrote, err := head.RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use",
		Body: contracts.RawJSON(`{"tool_use_id":"tu_g6_mount","name":"bash","tool_name":"bash","input":{"command":"cat /mnt/session/uploads/sub/payload.txt"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
	}); err != nil || !wrote {
		t.Fatalf("RequestTool failed: wrote=%v err=%v", wrote, err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(fp.CreateHistory()) > 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	hist := fp.CreateHistory()
	if len(hist) == 0 {
		t.Fatal("timed out waiting for Dispatcher -> FakeSandboxProvider.Create")
	}
	var mkdirPaths []string
	var copyTarget string
	var copySrc string
	for _, p := range hist[0].Patches {
		if p.Kind == contracts.PatchMkdir {
			mkdirPaths = append(mkdirPaths, p.Path)
		}
		if p.Kind == contracts.PatchCopyFile {
			copyTarget = p.Path
			copySrc = p.Src
		}
	}
	for _, wantDir := range []string{"/mnt", "/mnt/session", "/mnt/session/uploads", "/mnt/session/uploads/sub"} {
		if !slices.Contains(mkdirPaths, wantDir) {
			t.Fatalf("expected PatchMkdir %q in %v", wantDir, mkdirPaths)
		}
	}
	if copyTarget != "/mnt/session/uploads/sub/payload.txt" || copySrc == "" {
		t.Fatalf("unexpected PatchCopyFile: src=%q path=%q", copySrc, copyTarget)
	}
}


type dummyHandle struct{}

func (dummyHandle) Wait(_ context.Context) (int, error) { return 0, nil }
func (dummyHandle) Kill(_ context.Context) error        { return nil }
func (dummyHandle) Close() error                        { return nil }
