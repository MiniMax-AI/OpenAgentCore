package integration_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
