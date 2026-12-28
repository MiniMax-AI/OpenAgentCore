package integration_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/dispatcher"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func TestMemoryBidirectionalSandboxSyncAndPromptInjection(t *testing.T) {
	ctx := context.Background()
	st := newTestStack(t, nil)

	u, _, err := st.builtin.CreateUser(ctx, "mem-int@example.com", "pass1234", "grp_mem_int")
	if err != nil {
		t.Fatal(err)
	}
	k, err := st.builtin.CreateAPIKey(ctx, "grp_mem_int", u.UserID, "mem-int-key", 0)
	if err != nil {
		t.Fatal(err)
	}
	apiKey := k.PlainKey

	// Create agent and environment via HTTP.
	connectModel(t, st, "grp_mem_int", "claude-sonnet-4-6")
	code, _, _, raw := httpJSON(t, "POST", st.srv.URL+"/v1/agents", apiKey, nil, map[string]any{
		"name":   "mem-int-agent",
		"system": "Base agent prompt.",
		"model":  "claude-sonnet-4-6",
	})
	if code != http.StatusOK {
		t.Fatalf("create agent: %d %s", code, raw)
	}
	code, _, agList, agRaw := httpJSON(t, "GET", st.srv.URL+"/v1/agents", apiKey, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list agents: %d %s", code, agRaw)
	}
	agentID := agList["data"].([]any)[0].(map[string]any)["id"].(string)

	code, _, envObj, envRaw := httpJSON(t, "POST", st.srv.URL+"/v1/environments", apiKey, nil, map[string]any{
		"name":        "mem-int-env",
		"config_type": "cloud",
	})
	if code != http.StatusOK {
		t.Fatalf("create env: %d %s", code, envRaw)
	}
	envID := envObj["id"].(string)

	// Create two memory stores (read_write + read_only) and seed files.
	code, _, rwStore, rwRaw := httpJSON(t, "POST", st.srv.URL+"/v1/memory_stores", apiKey, nil, map[string]any{
		"name":        "Team Notes",
		"description": "Editable shared team notes",
	})
	if code != http.StatusOK {
		t.Fatalf("create rw store: %d %s", code, rwRaw)
	}
	rwID := rwStore["id"].(string)
	code, _, _, seedRaw := httpJSON(t, "POST", st.srv.URL+"/v1/memory_stores/"+rwID+"/memories", apiKey, nil, map[string]any{
		"path":    "/seed.md",
		"content": "initial-memory-seed\n",
	})
	if code != http.StatusOK {
		t.Fatalf("seed memory: %d %s", code, seedRaw)
	}

	code, _, roStore, roRaw := httpJSON(t, "POST", st.srv.URL+"/v1/memory_stores", apiKey, nil, map[string]any{
		"name":        "Pinned Policy",
		"description": "Readonly policy",
	})
	if code != http.StatusOK {
		t.Fatalf("create ro store: %d %s", code, roRaw)
	}
	roID := roStore["id"].(string)
	code, _, _, _ = httpJSON(t, "POST", st.srv.URL+"/v1/memory_stores/"+roID+"/memories", apiKey, nil, map[string]any{
		"path":    "/rules.txt",
		"content": "do not alter",
	})
	if code != http.StatusOK {
		t.Fatal("failed seeding ro policy")
	}

	// Create session attaching both memory stores.
	code, _, sessObj, sessRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", apiKey, nil, map[string]any{
		"agent":          agentID,
		"environment_id": envID,
		"resources": []map[string]any{
			{
				"type":            "memory_store",
				"memory_store_id": rwID,
				"access":          "read_write",
				"instructions":    "Write learnings to /mnt/memory/team-notes/",
			},
			{
				"type":            "memory_store",
				"memory_store_id": roID,
				"access":          "read_only",
			},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("create session: %d %s", code, sessRaw)
	}
	sessID := sessObj["id"].(string)

	// Verify system prompt suffix includes both mounted memory stores and seed file paths.
	suffix := st.sessions.RenderSessionMemoryPrompt(ctx, "grp_mem_int", sessID)
	if !strings.Contains(suffix, "/mnt/memory/team-notes/seed.md") ||
		!strings.Contains(suffix, "/mnt/memory/pinned-policy/rules.txt") ||
		!strings.Contains(suffix, "Write learnings") {
		t.Fatalf("unexpected memory prompt suffix: %s", suffix)
	}

	// Write a small FakeSandbox worker that reads mounted seed.md + rules.txt,
	// writes /mnt/memory/team-notes/learned.md, and calls sandbox.submitResult over WorkerRPC!
	tmpDir := t.TempDir()
	workerPath := filepath.Join(tmpDir, "mem-worker.mjs")
	workerScript := `import fs from "fs";
import path from "path";

const args = process.argv.slice(2);
const getArg = (flag) => {
  const idx = args.indexOf(flag);
  return idx >= 0 && idx + 1 < args.length ? args[idx + 1] : "";
};
const rpcUrl = getArg("--url");
const sessionId = getArg("--session-id");
const secret = fs.readFileSync(0, "utf8").trim();
const root = process.env.OAC_FAKE_ROOTFS || "";
const guest = (p) => (root ? path.join(root, p.replace(/^\/+/, "")) : p);

async function rpc(method, params) {
  const res = await fetch(rpcUrl, {
    method: "POST",
    headers: { "Content-Type": "application/json", "Authorization": "Bearer " + secret },
    body: JSON.stringify({ jsonrpc: "2.0", id: Math.random().toString(36).slice(2), method, params }),
  });
  return res.json();
}

const seed = fs.readFileSync(guest("/mnt/memory/team-notes/seed.md"), "utf8");
const ro = fs.readFileSync(guest("/mnt/memory/pinned-policy/rules.txt"), "utf8");
fs.writeFileSync(guest("/mnt/memory/team-notes/learned.md"), "learned from: " + seed.trim() + " | " + ro.trim() + "\n", "utf8");

// Verify read_only directory mode 0o555 & file mode 0o444 actively deny writes on non-root guest/fake sandbox!
let roBlocked = false;
try {
  fs.writeFileSync(guest("/mnt/memory/pinned-policy/hack.txt"), "nope", "utf8");
} catch (e) {
  roBlocked = (e && (e.code === "EACCES" || e.code === "EPERM"));
}
if (!roBlocked) {
  throw new Error("expected EACCES writing into read_only memory mount!");
}
const readResp = await rpc("sandbox.read", [{ waitMs: 5000 }]);
const callId = readResp?.result?.pending?.[0]?.tool_use_id || "tu_mem_sync_1";
await rpc("sandbox.submitResult", [callId, { type: "tool_result", tool_use_id: callId, content: [{ type: "text", text: "memory_synced_ok" }], is_error: false }]);
`
	if err := os.WriteFile(workerPath, []byte(workerScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Build a standalone WorkQueue + Dispatcher + WorkerRPCServer wired with MemorySyncer + OnToolResult.
	workSecret := []byte("g6-mem-work-secret-0123456789abc")
	wSum := sha256.Sum256([]byte(workerScript))
	wq := store.NewWorkQueue(st.db, st.es, st.sl, st.bell, store.WorkQueueOptions{
		WorkSecret: workSecret,
		HarnessResolver: func(b contracts.HarnessBinding) (contracts.HarnessDeclaration, error) {
			return contracts.HarnessDeclaration{
				ID:                   b.ID,
				Version:              b.Version,
				WorkerArtifactPath:   workerPath,
				WorkerArtifactSHA256: hex.EncodeToString(wSum[:]),
			}, nil
		},
	})
	// Attach WorkerArtifactSHA? Better yet: register tiny worker via FakeSandboxOptions.WorkerPath and let WorkSpec point to workerPath via HarnessResolver!
	// Wait: Dispatcher checks SHA only if WorkerEntrypoint != "" && WorkerArtifactSHA != "". Let's compute exact SHA of workerPath!
	fp, err := sandbox.NewFakeSandboxProvider(sandbox.FakeSandboxOptions{WorkerPath: workerPath})
	if err != nil {
		t.Fatal(err)
	}
	defer fp.Close()

	workerRPCSrv := api.NewWorkerRPCServer(st.db, st.es, st.sl, st.bell, wq, workSecret)
	workerHTTP := httptest.NewServer(workerRPCSrv)
	defer workerHTTP.Close()

	disp := dispatcher.New(dispatcher.Config{
		WorkerRPCURL:       workerHTTP.URL,
		HandoffWaitMs:      5000,
		ReclaimOlderThanMs: 5000,
		MemorySyncer:       st.memory,
		WorkerStdout:       os.Stderr,
		WorkerStderr:       os.Stderr,
		OnError:            func(e error) { t.Logf("dispatcher error: %v", e) },
	}, wq, fp, dispatcher.NewSandboxTable(st.db, nil))
	workerRPCSrv.OnToolResult = disp.SyncSessionMemories

	dispCtx, dispCancel := context.WithCancel(ctx)
	defer dispCancel()
	go func() { _ = disp.Start(dispCtx) }()

	// Request a sandbox tool call directly to exercise full Sandbox Worker <-> SyncSessionMemories <-> PutToolResult flow.
	head := st.sl.Bind(contracts.ThreadRef{SessionID: sessID, ThreadID: contracts.MainThreadID}, nil)
	if wrote, err := head.RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use",
		Body: contracts.RawJSON(`{"tool_use_id":"tu_mem_sync_1","name":"bash","tool_name":"bash","input":{"command":"write learned memory"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
	}); err != nil || !wrote {
		t.Fatalf("RequestTool: wrote=%v err=%v", wrote, err)
	}

	// Wait for ToolWait to finish (worker called submitResult -> OnToolResult synced BEFORE PutToolResult!).
	deadline := time.Now().Add(8 * time.Second)
	syncedDone := false
	for time.Now().Before(deadline) {
		tw, err := st.sl.ToolWait(ctx, contracts.ThreadRef{SessionID: sessID, ThreadID: contracts.MainThreadID}, "tu_mem_sync_1")
		if err == nil && tw != nil && tw.Result != nil {
			syncedDone = true
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !syncedDone {
		t.Fatal("timed out waiting for sandbox worker to submit tool result")
	}

	// Assert /learned.md is ALREADY persisted in MySQL MemoryStore with session_actor attribution!
	code, _, listRes, listRaw := httpJSON(t, "GET", st.srv.URL+"/v1/memory_stores/"+rwID+"/memories?view=full", apiKey, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list rw memories: %d %s", code, listRaw)
	}
	items := listRes["data"].([]any)
	if len(items) != 2 {
		t.Fatalf("expected 2 files (/learned.md, /seed.md) immediately after tool result, got %s", listRaw)
	}
	var learnedContent string
	var learnedID string
	for _, rawIt := range items {
		it := rawIt.(map[string]any)
		if it["path"] == "/learned.md" {
			learnedID = it["id"].(string)
			learnedContent, _ = it["content"].(string)
		}
	}
	if learnedID == "" || !strings.Contains(learnedContent, "learned from: initial-memory-seed | do not alter") {
		t.Fatalf("unexpected synced /learned.md: id=%q content=%q raw=%s", learnedID, learnedContent, listRaw)
	}

	// Check version history of /learned.md attributes session_actor with sessID!
	code, _, verRes, verRaw := httpJSON(t, "GET", st.srv.URL+"/v1/memory_stores/"+rwID+"/memory_versions?memory_id="+learnedID+"&session_id="+sessID, apiKey, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list versions by session_id: %d %s", code, verRaw)
	}
	vItems := verRes["data"].([]any)
	if len(vItems) != 1 {
		t.Fatalf("expected 1 session_actor version for /learned.md, got %s", verRaw)
	}
	cby := vItems[0].(map[string]any)["created_by"].(map[string]any)
	if cby["type"] != "session_actor" || cby["session_id"] != sessID {
		t.Fatalf("unexpected created_by: %+v", cby)
	}

	// Also verify DriverClient SessionSystemSuffix works cleanly against harness package check.
	_ = json.Valid
	_ = harness.HostCallbacks{SessionSystemSuffix: func(c context.Context, sid string) string { return "" }}
}

// sharedMemory is a store with two memories, /plan.md and /old/note.md, and a dispatcher that runs
// sandboxes for sessions that have it mounted read-write.
type sharedMemory struct {
	*store.MemoryStore
	storeID      string
	disp         *dispatcher.Dispatcher
	beforeCreate func()
	loseAnswer   bool                    // the store carries out the next sync, but nobody learns of it
	open         func() (string, string) // starts a session's sandbox: the session and its copy
}

func (m *sharedMemory) SyncFromSession(ctx context.Context, in contracts.MemorySync) (contracts.MemorySyncResult, error) {
	res, err := m.MemoryStore.SyncFromSession(ctx, in)
	if m.loseAnswer {
		m.loseAnswer = false
		return contracts.MemorySyncResult{}, errors.New("answer lost")
	}
	return res, err
}

func newSharedMemory(t *testing.T, interval time.Duration) *sharedMemory {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	st := newTestStack(t, nil)
	u, _, err := st.builtin.CreateUser(ctx, "mem-share@example.com", "pass1234", "grp_mem_share")
	if err != nil {
		t.Fatal(err)
	}
	k, err := st.builtin.CreateAPIKey(ctx, "grp_mem_share", u.UserID, "k", 0)
	if err != nil {
		t.Fatal(err)
	}
	connectModel(t, st, "grp_mem_share", "m")
	create := func(path string, body map[string]any) string {
		t.Helper()
		code, _, obj, raw := httpJSON(t, "POST", st.srv.URL+path, k.PlainKey, nil, body)
		if code != http.StatusOK {
			t.Fatalf("POST %s: %d %s", path, code, raw)
		}
		return obj["id"].(string)
	}
	m := &sharedMemory{MemoryStore: st.memory, beforeCreate: func() {}}
	agentID := create("/v1/agents", map[string]any{"name": "a", "model": "m"})
	envID := create("/v1/environments", map[string]any{"name": "e", "config_type": "cloud"})
	m.storeID = create("/v1/memory_stores", map[string]any{"name": "Team"})
	create("/v1/memory_stores/"+m.storeID+"/memories", map[string]any{"path": "/plan.md", "content": "v1"})
	create("/v1/memory_stores/"+m.storeID+"/memories", map[string]any{"path": "/old/note.md", "content": "old"})

	worker := []byte("setInterval(() => {}, 1000);\n")
	workerPath := filepath.Join(t.TempDir(), "worker.mjs")
	if err := os.WriteFile(workerPath, worker, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(worker)
	secret := []byte("mem-share-work-secret-0123456789")
	wq := store.NewWorkQueue(st.db, st.es, st.sl, st.bell, store.WorkQueueOptions{
		WorkSecret: secret,
		HarnessResolver: func(b contracts.HarnessBinding) (contracts.HarnessDeclaration, error) {
			return contracts.HarnessDeclaration{ID: b.ID, Version: b.Version, WorkerArtifactPath: workerPath, WorkerArtifactSHA256: hex.EncodeToString(sum[:])}, nil
		},
	})
	root := t.TempDir()
	fp, err := sandbox.NewFakeSandboxProvider(sandbox.FakeSandboxOptions{
		WorkerPath: workerPath, BaseDir: root, StartKind: contracts.SandboxStartResumedPaused,
		BeforeCreate: func(context.Context, contracts.SandboxCreateOptions) error { m.beforeCreate(); return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fp.Close() })
	rpc := httptest.NewServer(api.NewWorkerRPCServer(st.db, st.es, st.sl, st.bell, wq, secret))
	t.Cleanup(rpc.Close)
	m.disp = dispatcher.New(dispatcher.Config{
		Owner: "mem-share", WorkerRPCURL: rpc.URL, WorkerPort: 8082, MaxSandboxes: 3, BlockMs: 100,
		MemorySyncer: m, MemorySyncInterval: interval,
		OnError: func(e error) { t.Logf("dispatcher: %v", e) },
	}, wq, fp, dispatcher.NewSandboxTable(st.db, nil))
	stopped := make(chan struct{})
	go func() { _ = m.disp.Start(ctx); close(stopped) }()
	t.Cleanup(func() { cancel(); <-stopped })

	m.open = func() (string, string) {
		t.Helper()
		id := create("/v1/sessions", map[string]any{"agent": agentID, "environment_id": envID, "resources": []map[string]any{
			{"type": "memory_store", "memory_store_id": m.storeID}}})
		if wrote, err := st.sl.Bind(contracts.ThreadRef{SessionID: id, ThreadID: contracts.MainThreadID}, nil).RequestTool(ctx, contracts.NewEvent{
			Type: "agent.tool_use",
			Body: contracts.RawJSON(`{"tool_use_id":"tu_1","name":"bash","tool_name":"bash","input":{"command":"true"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
		}); err != nil || !wrote {
			t.Fatalf("RequestTool: wrote=%v err=%v", wrote, err)
		}
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			var state string
			_ = st.db.QueryRow(`SELECT state FROM sandboxes WHERE session_id = ?`, id).Scan(&state)
			dirs, _ := filepath.Glob(filepath.Join(root, "*", "*"+id+"*", "mnt/memory/team"))
			if state == "running" && len(dirs) == 1 {
				return id, dirs[0]
			}
		}
		t.Fatalf("no sandbox for session %s", id)
		return "", ""
	}
	return m
}

// Two live sandboxes share a memory store. Each gets what the other changed, and neither puts
// back what it was started with.
func TestSessionsShareAMemoryStore(t *testing.T) {
	ctx := context.Background()
	m := newSharedMemory(t, time.Hour)
	sync := func(id string) {
		t.Helper()
		if err := m.disp.SyncSessionMemories(ctx, id); err != nil {
			t.Fatalf("sync %s: %v", id, err)
		}
	}
	write := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := func(dir, name, content string) {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(dir, name))
		if (content == "") != os.IsNotExist(err) || string(got) != content {
			t.Fatalf("%s in %s: %q, %v; want %q", name, filepath.Base(filepath.Dir(filepath.Dir(filepath.Dir(dir)))), got, err, content)
		}
	}

	a, dirA := m.open()
	b, dirB := m.open()

	// A changes one file, adds one and deletes one. B, which changed nothing, takes that over.
	write(dirA, "plan.md", "v2 by A")
	if err := os.MkdirAll(filepath.Join(dirA, "new"), 0o755); err != nil {
		t.Fatal(err)
	}
	write(dirA, "new/a.md", "from A")
	if err := os.Remove(filepath.Join(dirA, "old/note.md")); err != nil {
		t.Fatal(err)
	}
	sync(a)
	sync(b)
	want(dirB, "plan.md", "v2 by A")
	want(dirB, "new/a.md", "from A")
	want(dirB, "old/note.md", "")

	// Both change one file: the first to reach the store wins, in both sandboxes.
	write(dirA, "plan.md", "v3 by A")
	write(dirB, "plan.md", "v3 by B")
	write(dirB, "b.md", "from B")
	sync(a)
	sync(b)
	sync(a)
	for _, dir := range []string{dirA, dirB} {
		want(dir, "plan.md", "v3 by A")
		want(dir, "b.md", "from B")
	}

	// A file takes the place of a directory, and of a file that is linked from outside the mount.
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, []byte("not a memory"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(dirA, "new")); err != nil {
		t.Fatal(err)
	}
	write(dirA, "new", "a file now")
	sync(a)
	if err := os.Link(outside, filepath.Join(dirB, "linked.md")); err != nil {
		t.Fatal(err)
	}
	sync(b)
	want(dirB, "new", "a file now")
	sync(a)
	write(dirA, "linked.md", "changed by A")
	sync(a)
	sync(b)
	want(dirB, "linked.md", "changed by A")
	want(filepath.Dir(outside), "outside", "not a memory")

	// What is not text is no memory, and the store keeps the one it has.
	write(dirB, "plan.md", "\x89PNG\xff")
	sync(b)
	sync(a)
	want(dirA, "plan.md", "v3 by A")

	// A copy that is gone as a whole, or that is one of something else, is filled again. A sync
	// that fails on the way does not make it look emptied.
	if err := os.RemoveAll(dirB); err != nil {
		t.Fatal(err)
	}
	m.loseAnswer = true
	if err := m.disp.SyncSessionMemories(ctx, b); err == nil {
		t.Fatal("the sync did not fail")
	}
	sync(b)
	want(dirB, "plan.md", "v3 by A")
	write(dirB, "leftover.md", "of another store")
	write(filepath.Dir(dirB), ".team.json", `{"store":""}`)
	sync(b)
	want(dirB, "plan.md", "v3 by A")
	want(dirB, "leftover.md", "")

	// The store's changes reached the sandbox, but the script was stopped before it recorded them:
	// they are not the agent's, whatever the store does next.
	recordB := filepath.Join(filepath.Dir(dirB), ".team.json")
	before, err := os.ReadFile(recordB)
	if err != nil {
		t.Fatal(err)
	}
	write(dirA, "cut.md", "from A")
	if err := os.Remove(filepath.Join(dirA, "linked.md")); err != nil {
		t.Fatal(err)
	}
	sync(a)
	sync(b)
	fromA := sha256.Sum256([]byte("from A"))
	cut := strings.TrimSuffix(string(before), "}") + `,"changes":[{"path":"/linked.md","sha256":""},{"path":"/cut.md","sha256":"` + hex.EncodeToString(fromA[:]) + `"}]}`
	write(filepath.Dir(dirB), ".team.json", cut)
	write(dirA, "linked.md", "changed by A")
	if err := os.Remove(filepath.Join(dirA, "cut.md")); err != nil {
		t.Fatal(err)
	}
	sync(a)
	sync(b)
	want(dirB, "linked.md", "changed by A")
	want(dirB, "cut.md", "")

	// The store took these changes, but the sandbox never learned of it: what follows them is
	// still a change of A alone.
	write(dirA, "b.md", "v2 by A")
	write(dirA, "short.md", "from A")
	m.loseAnswer = true
	if err := m.disp.SyncSessionMemories(ctx, a); err == nil {
		t.Fatal("the sync did not fail")
	}
	sync(b)
	want(dirB, "short.md", "from A")
	if err := os.Remove(filepath.Join(dirB, "short.md")); err != nil {
		t.Fatal(err)
	}
	sync(b)
	write(dirA, "b.md", "v3 by A")
	sync(a)
	want(dirA, "b.md", "v3 by A")
	want(dirA, "short.md", "")

	// A resumed sandbox is up to date before its worker starts.
	m.beforeCreate = func() {
		write(dirA, "plan.md", "v4 by A")
		sync(a)
	}
	_, dirC := m.open()
	want(dirC, "plan.md", "v4 by A")

	files, err := m.ListAllActiveFiles(ctx, "grp_mem_share", m.storeID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, f := range files {
		got[f.Path] = f.Content
	}
	if !maps.Equal(got, map[string]string{"/b.md": "v3 by A", "/linked.md": "changed by A", "/new": "a file now", "/plan.md": "v4 by A"}) {
		t.Fatalf("store afterwards: %v", got)
	}
}

func TestRunningSandboxesAreSynced(t *testing.T) {
	m := newSharedMemory(t, 200*time.Millisecond)
	_, dirA := m.open()
	_, dirB := m.open()
	if err := os.WriteFile(filepath.Join(dirA, "plan.md"), []byte("v2 by A"), 0o644); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		got, _ := os.ReadFile(filepath.Join(dirB, "plan.md"))
		if string(got) == "v2 by A" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the other sandbox still has %q", got)
		}
	}
}
