package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/dispatcher"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/runner"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// longTurnSteps is how many tool calls the scripted long turn makes before it answers.
const longTurnSteps = 80

type sandboxToolLLMServer struct {
	srv         *httptest.Server
	mu          sync.Mutex
	bashStarted chan struct{}
	bashCrashCh chan struct{}
	slowBashRan atomic.Int32
}

func newSandboxToolLLMServer(t *testing.T) *sandboxToolLLMServer {
	t.Helper()
	g := &sandboxToolLLMServer{
		bashStarted: make(chan struct{}, 4),
		bashCrashCh: make(chan struct{}, 4),
	}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		bodyStr := string(bodyBytes)

		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(bodyBytes, &req)

		var toolResultIDs []string
		var toolResultsText []string
		for _, m := range req.Messages {
			if m.Role != "user" {
				continue
			}
			arr, _ := m.Content.([]any)
			for _, blk := range arr {
				bm, _ := blk.(map[string]any)
				if bm["type"] == "tool_result" {
					id, _ := bm["tool_use_id"].(string)
					toolResultIDs = append(toolResultIDs, id)
					toolResultsText = append(toolResultsText, fmt.Sprint(bm["content"]))
				}
			}
		}
		hasTool := func(id string) bool {
			for _, x := range toolResultIDs {
				if x == id {
					return true
				}
			}
			return false
		}

		writeSSE := func(payload string) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, payload)
		}

		switch {
		case strings.Contains(bodyStr, "[g3:tools-e2e]"):
			switch {
			case !hasTool("tu_g3_write"):
				writeSSE(sseAnthropicToolUse("tu_g3_write", "write", map[string]any{
					"path":    "notes.txt",
					"content": "alpha line\nbeta line\n",
				}))
			case !hasTool("tu_g3_edit"):
				writeSSE(sseAnthropicToolUse("tu_g3_edit", "edit", map[string]any{
					"file_path":  "notes.txt",
					"old_string": "beta line",
					"new_string": "gamma line",
				}))
			case !hasTool("tu_g3_read"):
				writeSSE(sseAnthropicToolUse("tu_g3_read", "read", map[string]any{
					"path": "notes.txt",
				}))
			case !hasTool("tu_g3_grep"):
				writeSSE(sseAnthropicToolUse("tu_g3_grep", "grep", map[string]any{
					"pattern": "gamma",
					"path":    ".",
				}))
			case !hasTool("tu_g3_glob"):
				writeSSE(sseAnthropicToolUse("tu_g3_glob", "glob", map[string]any{
					"pattern": "*.txt",
					"path":    ".",
				}))
			case !hasTool("tu_g3_bash"):
				cmd := `node -e 'const fs=require("fs"); const p=process.ppid; const pat="wrk"+".eyJ"; const s=[JSON.stringify(process.env), fs.readFileSync("/proc/self/environ","utf8"), fs.readFileSync("/proc/self/cmdline","utf8"), fs.readFileSync("/proc/"+p+"/environ","utf8"), fs.readFileSync("/proc/"+p+"/cmdline","utf8")].join("\n"); if(s.includes(pat)) process.exit(9); console.log("ZERO_LEAK_OK:"+fs.readFileSync("notes.txt","utf8").trim());'`
				writeSSE(sseAnthropicToolUse("tu_g3_bash", "bash", map[string]any{"command": cmd}))
			default:
				joined := strings.Join(toolResultsText, " | ")
				writeSSE(sseAnthropicText("ALL_SIX_TOOLS_OK: " + joined))
			}

		case strings.Contains(bodyStr, "[g3:yield-wake]"):
			if !hasTool("tu_g3_slow_bash") {
				g.slowBashRan.Add(1)
				select {
				case g.bashStarted <- struct{}{}:
				default:
				}
				writeSSE(sseAnthropicToolUse("tu_g3_slow_bash", "bash", map[string]any{
					"command": "sleep 0.6 && echo YIELD_BASH_DONE",
				}))
				return
			}
			writeSSE(sseAnthropicText("WOKE_FROM_YIELD: " + strings.Join(toolResultsText, " | ")))

		case strings.Contains(bodyStr, "[g3:gen2-persist]"):
			if !hasTool("tu_g3_gen2_read") {
				writeSSE(sseAnthropicToolUse("tu_g3_gen2_read", "read", map[string]any{
					"path": "gen1_persisted.txt",
				}))
				return
			}
			writeSSE(sseAnthropicText("GEN2_READ_OK: " + strings.Join(toolResultsText, " | ")))

		case strings.Contains(bodyStr, "[g3:crash-takeover]"):
			if !hasTool("tu_g3_crash_bash") {
				select {
				case g.bashCrashCh <- struct{}{}:
				default:
				}
				// Persist file then spawn background child + sleep long enough for test to kill worker gen1.
				writeSSE(sseAnthropicToolUse("tu_g3_crash_bash", "bash", map[string]any{
					"command": "echo FROM_GEN1 > gen1_persisted.txt && sleep 30 >/dev/null 2>&1 & echo $! > pg_child.pid && sleep 10",
				}))
				return
			}
			writeSSE(sseAnthropicText("CRASH_RECOVERED: " + strings.Join(toolResultsText, " | ")))

		case strings.Contains(bodyStr, "[g3:timeout-bash]"):
			if !hasTool("tu_g3_to_bash") {
				writeSSE(sseAnthropicToolUse("tu_g3_to_bash", "bash", map[string]any{
					"command": "sleep 10",
				}))
				return
			}
			writeSSE(sseAnthropicText("TIMEOUT_CLOSED_OK: " + strings.Join(toolResultsText, " | ")))

		case strings.Contains(bodyStr, "[g3:long-turn]"):
			// More tool calls in one turn than the engine once allowed model calls (64).
			for i := 0; i < longTurnSteps; i++ {
				if id := fmt.Sprintf("tu_g3_long_%d", i); !hasTool(id) {
					writeSSE(sseAnthropicToolUse(id, "bash", map[string]any{"command": "true"}))
					return
				}
			}
			writeSSE(sseAnthropicText(fmt.Sprintf("LONG_TURN_DONE:%d", len(toolResultIDs))))

		default:
			writeSSE(sseAnthropicText("g3 default ok"))
		}
	}))
	t.Cleanup(g.srv.Close)
	return g
}

func TestSandboxWorkerDispatcherE2EMatrix(t *testing.T) {
	decl, err := repoHarness(t, "builtin")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	var nowOffset atomic.Int64
	clock := func() int64 { return time.Now().UnixMilli() + nowOffset.Load() }

	st := newTestStack(t, nil, decl)
	// Override SessionLog with deterministic clock & idempotent tool set for these tests,
	// or wire WorkerRPCServer/WorkQueue onto st.db/es/sl/bell directly!
	_ = st.cancelRun
	st.cancelRun()
	_ = st.runner.Shutdown(context.Background())

	// Replace es/sl/rq/runner with configured short HoldMs/ResultTimeoutMs + idempotentFn for fast tests.
	es := store.NewEventStore(st.db, clock)
	sl := store.NewSessionLog(es, store.SessionLogOptions{
		Doorbell: st.bell,
		IdempotentToolsForSession: func(c context.Context, sessionID string) map[string]struct{} {
			return decl.IdempotentSandboxTools
		},
	})
	rq := store.NewRunQueue(st.db, es, st.bell, store.RunQueueOptions{
		MaxAttempts:    3,
		RetryBackoffMs: 25,
		PollInterval:   35 * time.Millisecond,
		Clock:          clock,
	})
	sessions := store.NewSessionMetadataStore(st.db, es, st.agents, st.envs, st.bell, clock)
	sessions.SetHarnessResolver(st.harnesses.Resolve)

	workSecret := []byte("g3-test-work-secret-0123456789ab")
	wq := store.NewWorkQueue(st.db, es, sl, st.bell, store.WorkQueueOptions{
		WorkSecret:         workSecret,
		ReclaimOlderThanMs: 2_000,
		HandoffWaitMs:      15_000,
		LeaseMs:            2_000,
		PollFallback:       40 * time.Millisecond,
		Clock:              clock,
		HarnessResolver:    st.harnesses.Bound,
	})

	cb := harness.HostCallbacks{
		Log:      sl,
		Agents:   st.agents,
		Skills:   st.skills,
		Previews: st.previews,
		GroupOf: func(c context.Context, sessionID string) (string, error) {
			r, err := sessions.GetSessionRouting(c, sessionID)
			if err != nil {
				return "", err
			}
			return r.GroupID, nil
		},
	}
	dp := harness.NewDriverPool(st.harnesses, cb, os.Environ())
	ap := harness.NewAnswerPool(st.harnesses, cb, os.Environ())
	defer ap.Close()

	cp := &api.ControlPlane{
		Events:      es,
		Log:         sl,
		Doorbell:    st.bell,
		Previews:    st.previews,
		Agents:      st.agents,
		Envs:        st.envs,
		Sessions:    sessions,
		Models:      st.models,
		Idempotency: st.idem,
		BuiltinAuth: st.builtin,
		Auth:        st.builtin,
		Harnesses:   st.harnesses,
		AnswerPool:  ap,
	}
	pubSrv := httptest.NewServer(cp.Handler())
	defer pubSrv.Close()

	rpcSrv := api.NewRPCServer(st.db, es, sl, st.bell, st.previews, st.agents, st.skills, rq, workSecret)
	rpcSrv.InternalKey = "g3-internal-key"
	rpcSrv.WorkQueue = wq
	defer rpcSrv.RingFeed.Close()
	intRPCSrv := httptest.NewServer(rpcSrv)
	defer intRPCSrv.Close()

	workerRPCSrv := api.NewWorkerRPCServer(st.db, es, sl, st.bell, wq, workSecret)
	workerRPCSrv.LeaseMs = 2_000
	workerRPCSrv.PollWait = 40 * time.Millisecond
	workerHTTP := httptest.NewServer(workerRPCSrv)
	defer workerHTTP.Close()

	testRunner := runner.New(runner.Config{
		LeaseMs:         5_000,
		HoldMs:          250,
		ResultTimeoutMs: 1_800,
		MaxAttempts:     3,
		MaxConcurrency:  8,
	}, es, rq, st.bell, sessions, st.agents, st.models, st.harnesses, dp)
	runCtx, cancelRun := context.WithCancel(ctx)
	defer func() {
		cancelRun()
		_ = testRunner.Shutdown(context.Background())
	}()
	go func() { _ = testRunner.Start(runCtx) }()

	var workerStderrBuf bytes.Buffer
	var stderrMu sync.Mutex
	stderrSink := &lockedWriter{mu: &stderrMu, w: &workerStderrBuf}

	if _, lookErr := exec.LookPath("rg"); lookErr != nil {
		var cands []string
		if d := os.Getenv("OAC_RG_DIR"); d != "" {
			cands = append(cands, d)
		}
		if home, hErr := os.UserHomeDir(); hErr == nil {
			matches, _ := filepath.Glob(filepath.Join(home, ".local/share/fnm/node-versions/*/installation/lib/node_modules/@minimax-ai/code/node_modules/@vscode/ripgrep-linux-x64/bin"))
			cands = append(cands, matches...)
		}
		for _, rgCand := range cands {
			if stInfo, sErr := os.Stat(filepath.Join(rgCand, "rg")); sErr == nil && !stInfo.IsDir() {
				t.Setenv("PATH", rgCand+string(os.PathListSeparator)+os.Getenv("PATH"))
				break
			}
		}
	}
	prov, err := sandbox.NewFakeSandboxProvider(sandbox.FakeSandboxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer prov.Close()

	tbl := dispatcher.NewSandboxTable(st.db, clock)
	disp := dispatcher.New(dispatcher.Config{
		Owner:              "g3-disp",
		WorkerRPCURL:       workerHTTP.URL,
		WorkerPort:         8082,
		BlockMs:            200,
		ReclaimOlderThanMs: 2_000,
		HandoffWaitMs:      15_000,
		SweepInterval:      120 * time.Millisecond,
		WorkerIdleMs:       600,
		WorkerWaitMs:       400,
		WorkerBusyWaitMs:   100,
		WorkerHeartbeatMs:  300,
		RebuildReporter:    wq.ReportDegradedRebuild,
		WorkerStderr:       stderrSink,
		OnError:            func(e error) { t.Logf("dispatcher error: %v", e) },
	}, wq, prov, tbl)
	dispCtx, cancelDisp := context.WithCancel(ctx)
	dispDone := make(chan error, 1)
	go func() { dispDone <- disp.Start(dispCtx) }()
	defer func() {
		cancelDisp()
		<-dispDone
	}()

	llm := newSandboxToolLLMServer(t)
	const grp = "g3-group"
	u, _, err := st.builtin.CreateUser(ctx, "g3@test.local", "pass123456", grp)
	if err != nil {
		t.Fatal(err)
	}
	ak, err := st.builtin.CreateAPIKey(ctx, grp, u.UserID, "g3-key", 0)
	if err != nil {
		t.Fatal(err)
	}
	key := ak.PlainKey
	if _, err := st.models.Put(ctx, grp, store.ModelConfigInput{
		ModelAlias:    "g3-mock",
		ProviderType:  "anthropic-messages",
		UpstreamModel: "claude-test",
		BaseURL:       llm.srv.URL,
		APIKey:        "sk-g3",
	}); err != nil {
		t.Fatal(err)
	}

	c, _, envResp, envRaw := httpJSON(t, "POST", pubSrv.URL+"/cma/v1/environments?beta=true", key, nil, map[string]any{
		"name":   "g3-env",
		"config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "limited", "allowed_hosts": []string{"example.com"}}},
	})
	if c != 200 {
		t.Fatalf("create env %d: %s", c, envRaw)
	}
	c, _, agResp, agRaw := httpJSON(t, "POST", pubSrv.URL+"/v1/agents", key, nil, map[string]any{
		"name":    "g3-agent",
		"harness": map[string]any{"id": decl.ID, "version": decl.Version},
		"model":   map[string]any{"id": "g3-mock"},
		"tools":   []map[string]any{{"type": "agent_toolset_20260401"}},
	})
	if c != 200 {
		t.Fatalf("create agent %d: %s", c, agRaw)
	}
	envID := envResp["id"].(string)
	agID := agResp["id"].(string)

	newSession := func(title string) string {
		c, _, resp, raw := httpJSON(t, "POST", pubSrv.URL+"/v1/sessions", key, nil, map[string]any{
			"agent": agID, "environment_id": envID, "title": title,
		})
		if c != 200 {
			t.Fatalf("create session %s %d: %s", title, c, raw)
		}
		return resp["id"].(string)
	}
	postMsg := func(sid, text string) {
		c, _, _, raw := httpJSON(t, "POST", pubSrv.URL+"/v1/sessions/"+sid+"/events", key, nil, map[string]any{
			"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": text}}}},
		})
		if c != 200 {
			t.Fatalf("post msg %d: %s", c, raw)
		}
	}
	waitSettledAfter := func(sid string, minSeq int64) string {
		t.Helper()
		deadline := time.Now().Add(18 * time.Second)
		for time.Now().Before(deadline) {
			h, err := es.Head(ctx, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})
			if err == nil && h != nil && h.LastSeq > minSeq && h.Status == contracts.ThreadStatusIdle {
				lim := 1
				evs, _ := es.Read(ctx, contracts.ThreadRef{SessionID: sid, ThreadID: "main"}, contracts.EventQuery{AfterSeq: h.LastSeq - 1, Limit: &lim})
				if len(evs) > 0 && evs[0].Type == "session.status_idle" {
					_, _, _, raw := httpJSON(t, "GET", pubSrv.URL+"/v1/sessions/"+sid+"/events?order=asc", key, nil, nil)
					return raw
				}
			}
			time.Sleep(40 * time.Millisecond)
		}
		_, _, _, raw := httpJSON(t, "GET", pubSrv.URL+"/v1/sessions/"+sid+"/events?order=asc", key, nil, nil)
		t.Fatalf("timeout waiting settled for %s (minSeq=%d): %s", sid, minSeq, raw)
		return ""
	}

	// 1. E2E 6 sandbox tools + token zero-leak + events mirror (.jsonl + .cursor) + 3-port isolation + DELETE cascade.
	t.Run("SixToolsZeroLeakEventsMirrorAndDeleteCascade", func(t *testing.T) {
		sid := newSession("g3-six-tools")
		postMsg(sid, "[g3:tools-e2e]")
		evRaw := waitSettledAfter(sid, 0)
		if !strings.Contains(evRaw, "ALL_SIX_TOOLS_OK") || !strings.Contains(evRaw, "ZERO_LEAK_OK:alpha line") || !strings.Contains(evRaw, "gamma line") || strings.Contains(evRaw, `"is_error":true`) {
			t.Fatalf("expected all 6 sandbox tools + zero-leak bash verification, got: %s", evRaw)
		}

		// Verify events mirror (.jsonl + .cursor) persisted in volume dir.
		volDir := prov.VolumePath("vol-" + sid)
		eventsFile := filepath.Join(volDir, ".ma", "events", sid, "main.jsonl")
		cursorFile := filepath.Join(volDir, ".ma", "events", sid, "main.cursor")
		if _, err := os.Stat(eventsFile); err != nil {
			t.Fatalf("expected events mirror %s: %v", eventsFile, err)
		}
		if b, err := os.ReadFile(cursorFile); err != nil || !strings.HasPrefix(strings.TrimSpace(string(b)), "c") {
			t.Fatalf("expected main.cursor file, got %q err=%v", string(b), err)
		}

		// Assert Head == RebuildHead on the tool loop.
		assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})

		// Verify submitResult rejects an unreleased ask-gated tool call before user.tool_confirmation.
		unrelRef := contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID}
		_, _ = sl.Bind(unrelRef, nil).RequestTool(ctx, contracts.NewEvent{
			Type: "agent.tool_use",
			Body: contracts.RawJSON(`{"tool_use_id":"tu_unreleased_ask","name":"bash","tool_name":"bash","input":{"command":"id"},"evaluated_permission":"ask","dispatch":{"kind":"sandbox"}}`),
		})
		tok1, _ := api.SignWorkToken(workSecret, sid, 1, time.Hour)
		_, unrelBody, unrelRaw := rpcPost(t, workerHTTP.URL, map[string]string{"Authorization": "Bearer " + tok1}, "sandbox.submitResult", "tu_unreleased_ask", map[string]any{"type": "tool_result", "content": []any{}, "is_error": false})
		if unrelBody["error"] == nil {
			t.Fatalf("expected submitResult to reject unreleased ask tool call, got %s", unrelRaw)
		}

		// Verify 3-port isolation: WorkerRPCServer rejects internal RPC methods, RPCServer rejects work token.
		codeW, bodyW, _ := rpcPost(t, workerHTTP.URL, map[string]string{"Authorization": "Bearer " + tok1}, "log.events.head", map[string]any{"sessionId": sid, "threadId": "main"})
		if codeW != 200 || bodyW["error"] == nil {
			t.Fatalf("expected WorkerRPCServer to reject non-SANDBOX_METHODS, got %d %v", codeW, bodyW)
		}
		codeI, _, _ := rpcPost(t, intRPCSrv.URL, map[string]string{"Authorization": "Bearer " + tok1}, "sandbox.read", map[string]any{})
		if codeI != 403 {
			t.Fatalf("expected /internal/rpc to reject work token with 403, got %d", codeI)
		}

		// Verify /v1/work/{session_id}/state on internal RPC server.
		reqState, _ := http.NewRequest("GET", intRPCSrv.URL+"/v1/work/"+sid+"/state", nil)
		reqState.Header.Set("x-internal-key", "g3-internal-key")
		respState, err := http.DefaultClient.Do(reqState)
		if err != nil || respState.StatusCode != 200 {
			t.Fatalf("GET /v1/work/%s/state failed: err=%v resp=%v", sid, err, respState)
		}
		_ = respState.Body.Close()

		// Delete session -> Reconciler must remove VM first, then remove volume, then ConfirmDeleted sets volume_deleted_at.
		delCode, _, _, delRaw := httpJSON(t, "DELETE", pubSrv.URL+"/v1/sessions/"+sid, key, nil, nil)
		if delCode != 200 {
			t.Fatalf("DELETE session failed %d: %s", delCode, delRaw)
		}
		deadline := time.Now().Add(5 * time.Second)
		var volDelAt sqlNullInt
		for time.Now().Before(deadline) {
			var v *int64
			_ = st.db.QueryRow(`SELECT volume_deleted_at FROM session_metadata WHERE session_id = ?`, sid).Scan(&v)
			if v != nil {
				volDelAt.v = v
				break
			}
			time.Sleep(40 * time.Millisecond)
		}
		if volDelAt.v == nil {
			t.Fatalf("expected Reconciler DELETE cascade to populate session_metadata.volume_deleted_at")
		}
		if _, err := os.Stat(volDir); !os.IsNotExist(err) {
			t.Fatalf("expected volume directory %s removed after ConfirmDeleted", volDir)
		}
	})

	// 2. Yield on slow bash (with attempts=0) then wake on sandbox.submitResult.
	t.Run("RunnerYieldsOnSlowBashAndWakesOnResult", func(t *testing.T) {
		sid := newSession("g3-yield-wake")
		postMsg(sid, "[g3:yield-wake]")
		select {
		case <-llm.bashStarted:
		case <-time.After(6 * time.Second):
			t.Fatalf("timed out waiting for slow bash start")
		}
		// Must enter yielded and release lease with attempts=0 (waiting briefly for Runner post-drive Release).
		deadline := time.Now().Add(4 * time.Second)
		sawYieldedReset := false
		var lastAtt int = -1
		for time.Now().Before(deadline) {
			h, err := es.Head(ctx, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})
			if err == nil && h != nil && h.Status == contracts.ThreadStatusYielded {
				var att int
				var leaseUntil *int64
				if qErr := st.db.QueryRow(`SELECT attempts, lease_until FROM run_leases WHERE session_id = ? AND thread_id = 'main'`, sid).Scan(&att, &leaseUntil); qErr == nil {
					lastAtt = att
					if leaseUntil == nil && att == 0 {
						sawYieldedReset = true
						break
					}
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		if !sawYieldedReset {
			t.Fatalf("expected session %s to yield and release lease with attempts=0 (lastAtt=%d)", sid, lastAtt)
		}
		evRaw := waitSettledAfter(sid, 0)
		if !strings.Contains(evRaw, "WOKE_FROM_YIELD") || !strings.Contains(evRaw, "YIELD_BASH_DONE") {
			t.Fatalf("expected yield-then-wake completion, got: %s", evRaw)
		}
	})

	// A turn runs until the model answers, however many tool calls it makes on the way.
	t.Run("ALongTurnRunsUntilTheModelAnswers", func(t *testing.T) {
		sid := newSession("g3-long-turn")
		postMsg(sid, "[g3:long-turn]")
		deadline := time.Now().Add(90 * time.Second)
		for time.Now().Before(deadline) {
			ref := contracts.ThreadRef{SessionID: sid, ThreadID: "main"}
			if h, err := es.Head(ctx, ref); err == nil && h != nil && h.Status == contracts.ThreadStatusIdle {
				lim := 1
				if evs, _ := es.Read(ctx, ref, contracts.EventQuery{AfterSeq: h.LastSeq - 1, Limit: &lim}); len(evs) > 0 && evs[0].Type == "session.status_idle" {
					break
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		evs, err := es.Read(ctx, contracts.ThreadRef{SessionID: sid, ThreadID: "main"}, contracts.EventQuery{})
		if err != nil || len(evs) < 2 {
			t.Fatalf("read events: %v (%d)", err, len(evs))
		}
		answer, end := string(evs[len(evs)-2].Body), string(evs[len(evs)-1].Body)
		if want := fmt.Sprintf("LONG_TURN_DONE:%d", longTurnSteps); !strings.Contains(answer, want) || !strings.Contains(end, "end_turn") {
			t.Fatalf("expected the turn to end with %s and end_turn, got %s then %s", want, answer, end)
		}
	})

	// 3. Generation takeover + unknown_outcome + old worker fenced + L0 rebuild system.message + persistent /workspace.
	t.Run("GenerationTakeoverUnknownOutcomeAndL0Rebuild", func(t *testing.T) {
		sid := newSession("g3-takeover")
		postMsg(sid, "[g3:crash-takeover]")
		select {
		case <-llm.bashCrashCh:
		case <-time.After(6 * time.Second):
			t.Fatalf("timed out waiting for crash-takeover turn")
		}
		// Wait until gen1 sandbox is running, tu_g3_crash_bash is delivered, and background child wrote pg_child.pid.
		pidFile := filepath.Join(prov.VolumePath("vol-"+sid), "pg_child.pid")
		dlDeadline := time.Now().Add(8 * time.Second)
		pidReady := false
		for time.Now().Before(dlDeadline) {
			ev, _ := es.ByDedupe(ctx, sid, contracts.DedupeSandboxDelivered("tu_g3_crash_bash"))
			row, rErr := tbl.GetBySessionGen(ctx, sid, 1)
			pidBytes, pErr := os.ReadFile(pidFile)
			if ev != nil && rErr == nil && row.State == "running" && pErr == nil && strings.TrimSpace(string(pidBytes)) != "" {
				pidReady = true
				break
			}
			time.Sleep(35 * time.Millisecond)
		}
		if !pidReady {
			t.Fatalf("timed out waiting for pg_child.pid (%s) and running gen1 state", pidFile)
		}
		// Kill gen1 VM abruptly without calling work.stop, then advance clock past 2s lease -> Sweep closes tu_g3_crash_bash as unknown_outcome!
		row1, err := tbl.GetBySessionGen(ctx, sid, 1)
		if err != nil {
			t.Fatalf("missing gen1 sandboxes row: %v", err)
		}
		_ = prov.Stop(ctx, row1.ProviderInstanceRef)
		_ = prov.Remove(ctx, row1.ProviderInstanceRef)
		nowOffset.Add(5_000)

		swept, err := wq.Sweep(ctx, clock())
		if err != nil {
			t.Fatalf("Sweep: %v", err)
		}
		t.Logf("swept expired leases: %v", swept)

		// Old gen1 token must now be fenced on WorkerRPCServer!
		tok1, _ := api.SignWorkToken(workSecret, sid, 1, time.Hour)
		fCode, fBody, _ := rpcPost(t, workerHTTP.URL, map[string]string{"Authorization": "Bearer " + tok1}, "work.heartbeat")
		if fCode == 200 && fBody["error"] == nil {
			t.Fatalf("expected gen1 token fenced after Sweep")
		}

		// Runner resumes cleanly from unknown_outcome and completes turn 1!
		ev1 := waitSettledAfter(sid, 0)
		if !strings.Contains(ev1, "CRASH_RECOVERED") || !strings.Contains(ev1, "unknown_outcome") {
			t.Fatalf("expected unknown_outcome recovery on gen1 crash, got: %s", ev1)
		}

		// Turn 2 boots gen2 VM on same persistent volume, reads gen1_persisted.txt, and emits L0 rebuild system.message!
		hPre, _ := es.Head(ctx, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})
		postMsg(sid, "[g3:gen2-persist]")
		ev2 := waitSettledAfter(sid, hPre.LastSeq)
		if !strings.Contains(ev2, "GEN2_READ_OK") || !strings.Contains(ev2, "FROM_GEN1") {
			t.Fatalf("expected gen2 persistent volume read of FROM_GEN1, got: %s", ev2)
		}
		rebEv, err := es.ByDedupe(ctx, sid, fmt.Sprintf("sandbox_rebuild:%s:2", sid))
		if err != nil || rebEv == nil || rebEv.Type != "system.message" {
			t.Fatalf("expected idempotent L0 rebuild system.message event for gen2, got %+v err=%v", rebEv, err)
		}
		// Verify process-group background child spawned in gen1 was terminated when gen1 stopped.
		pidBytes, pErr := os.ReadFile(pidFile)
		if pErr != nil {
			t.Fatalf("expected pg_child.pid readable at %s: %v", pidFile, pErr)
		}
		var childPID int
		if _, sErr := fmt.Sscanf(strings.TrimSpace(string(pidBytes)), "%d", &childPID); sErr != nil || childPID <= 0 {
			t.Fatalf("invalid pg_child.pid %q: %v", string(pidBytes), sErr)
		}
		if _, statErr := os.Stat(fmt.Sprintf("/proc/%d", childPID)); statErr == nil {
			t.Fatalf("expected process-group background child %d killed when worker/VM stopped", childPID)
		}
		// Verify idempotent read tool survives generation handoff cleanly (re-executed rather than unknown_outcome).
		idemSid := newSession("g3-idem-handoff")
		mainRef := contracts.ThreadRef{SessionID: idemSid, ThreadID: contracts.MainThreadID}
		wroteIdem, err := sl.Bind(mainRef, nil).RequestTool(ctx, contracts.NewEvent{
			Type: "agent.tool_use",
			Body: contracts.RawJSON(`{"tool_use_id":"tu_idem_read_1","name":"read","tool_name":"read","input":{"path":"missing_idem.txt"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
		})
		if err != nil || !wroteIdem {
			t.Fatalf("RequestTool tu_idem_read_1: %v", err)
		}
		_, err = sl.MarkSandboxDelivered(ctx, mainRef, []contracts.SandboxDeliveryCall{{
			ToolUseID: "tu_idem_read_1", ThreadID: contracts.MainThreadID, Name: "read",
		}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		// Closing lost sandbox calls must NOT close idempotent read tool!
		closedLost, err := sl.CloseLostSandboxCalls(ctx, mainRef)
		if err != nil || len(closedLost) != 0 {
			t.Fatalf("expected idempotent read not closed by CloseLostSandboxCalls, got %v err=%v", closedLost, err)
		}
		// Dispatcher + Worker executes tu_idem_read_1 cleanly instead of unknown_outcome.
		idemDL := time.Now().Add(8 * time.Second)
		var idemRes *contracts.StoredToolResult
		for time.Now().Before(idemDL) {
			idemRes, _ = sl.GetToolResult(ctx, idemSid, "tu_idem_read_1")
			if idemRes != nil {
				break
			}
			time.Sleep(40 * time.Millisecond)
		}
		if idemRes == nil || strings.Contains(string(idemRes.Result), "unknown_outcome") {
			t.Fatalf("expected idempotent read executed rather than unknown_outcome, got %+v", idemRes)
		}
	})

	// 4. Child-thread sandbox_pending pickup & sandbox timeout closure.
	t.Run("ChildThreadPollAndSandboxTimeout", func(t *testing.T) {
		sidChild := newSession("g3-child-poll")
		childRef := contracts.ThreadRef{SessionID: sidChild, ThreadID: "child_sub"}
		if err := sl.CreateThread(ctx, childRef); err != nil {
			t.Fatal(err)
		}
		wrote, err := sl.Bind(childRef, nil).RequestTool(ctx, contracts.NewEvent{
			Type: "agent.tool_use",
			Body: contracts.RawJSON(`{"tool_use_id":"tu_child_exec","name":"read","tool_name":"read","input":{"path":"missing.txt"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
		})
		if err != nil || !wrote {
			t.Fatalf("child RequestTool: %v", err)
		}
		// Wait for worker launched via Dispatcher to submit child tool_result!
		cDeadline := time.Now().Add(10 * time.Second)
		var res *contracts.StoredToolResult
		for time.Now().Before(cDeadline) {
			res, _ = sl.GetToolResult(ctx, sidChild, "tu_child_exec")
			if res != nil {
				break
			}
			time.Sleep(40 * time.Millisecond)
		}
		if res == nil {
			t.Fatalf("expected Dispatcher+Worker to execute child-thread sandbox call tu_child_exec")
		}

		// Timeout test: bash sleeps 10s while ResultTimeoutMs = 1800ms -> Runner closes call and recovers.
		sidTO := newSession("g3-timeout")
		postMsg(sidTO, "[g3:timeout-bash]")
		evTO := waitSettledAfter(sidTO, 0)
		if !strings.Contains(evTO, "TIMEOUT_CLOSED_OK") {
			t.Fatalf("expected timeout closure and Runner recovery, got: %s", evTO)
		}
	})
}

type sqlNullInt struct{ v *int64 }

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}
