//go:build microsandbox

package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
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

func TestMicroSandboxLiveKVME2E(t *testing.T) {
	decl, err := harness.MiniMaxCodeDeclaration(harness.MiniMaxCodeOptions{})
	if err != nil {
		t.Fatalf("MiniMaxCodeDeclaration: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	// Admin honeypot port on host that MicroSandbox VM MUST NOT be able to reach.
	adminLn, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer adminLn.Close()
	adminPort := adminLn.Addr().(*net.TCPAddr).Port
	adminSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("host-admin-secret"))
	})}
	go func() { _ = adminSrv.Serve(adminLn) }()
	defer adminSrv.Close()

	var nowOffset atomic.Int64
	clock := func() int64 { return time.Now().UnixMilli() + nowOffset.Load() }

	st := newTestStack(t, nil, decl)
	st.cancelRun()
	_ = st.runner.Shutdown(context.Background())

	es := store.NewEventStore(st.db, clock)
	sl := store.NewSessionLog(es, store.SessionLogOptions{
		Doorbell: st.bell,
		IdempotentToolsForSession: func(context.Context, string) map[string]struct{} {
			return decl.IdempotentSandboxTools
		},
	})
	rq := store.NewRunQueue(st.db, es, st.bell, store.RunQueueOptions{
		MaxAttempts:    3,
		RetryBackoffMs: 25,
		PollInterval:   40 * time.Millisecond,
		Clock:          clock,
	})
	sessions := store.NewSessionMetadataStore(st.db, es, st.agents, st.envs, st.bell, clock)
	sessions.SetHarnessResolver(func(id, ver string) (string, string, error) {
		d, err := st.harnesses.MustGet(id, ver)
		return d.ID, d.Version, err
	})

	workSecret := []byte("g3-kvm-work-secret-0123456789abc")
	wq := store.NewWorkQueue(st.db, es, sl, st.bell, store.WorkQueueOptions{
		WorkSecret:         workSecret,
		ReclaimOlderThanMs: 45_000,
		HandoffWaitMs:      30_000,
		LeaseMs:            30_000,
		Clock:              clock,
		HarnessResolver: func(id, ver string) (contracts.HarnessDeclaration, bool) {
			return st.harnesses.Get(id, ver)
		},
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

	// Dedicated Worker RPC listener bound to 0.0.0.0 so MicroSandbox VM reaches it on its gateway IP.
	workerLn, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		t.Fatal(err)
	}
	defer workerLn.Close()
	workerPort := workerLn.Addr().(*net.TCPAddr).Port
	workerRPCSrv := api.NewWorkerRPCServer(st.db, es, sl, st.bell, wq, workSecret)
	workerRPCSrv.LeaseMs = 30_000
	workerHTTP := &http.Server{Handler: workerRPCSrv}
	go func() { _ = workerHTTP.Serve(workerLn) }()
	defer workerHTTP.Close()

	msbProv, err := sandbox.NewMicroSandboxProvider(sandbox.MicroSandboxConfig{
		MSBHome:      os.Getenv("MSB_HOME"),
		DefaultImage: envOrDefault("MSB_PROBE_IMAGE", "node:22-bookworm-slim"),
		WorkerArtifacts: map[string]string{
			decl.WorkerArtifactSHA256: decl.WorkerArtifactPath,
		},
	})
	if err != nil {
		t.Fatalf("NewMicroSandboxProvider: %v", err)
	}

	testRunner := runner.New(runner.Config{
		LeaseMs:         10_000,
		HoldMs:          20_000,
		ResultTimeoutMs: 60_000,
		MaxAttempts:     3,
		MaxConcurrency:  4,
	}, es, rq, st.bell, sessions, st.agents, st.models, st.harnesses, dp)
	runCtx, cancelRun := context.WithCancel(ctx)
	defer func() {
		cancelRun()
		_ = testRunner.Shutdown(context.Background())
	}()
	go func() { _ = testRunner.Start(runCtx) }()

	tbl := dispatcher.NewSandboxTable(st.db, clock)
	var workerErrBuf strings.Builder
	var errMu sync.Mutex
	disp := dispatcher.New(dispatcher.Config{
		Owner:           "g3-kvm-disp",
		WorkerRPCURL:    fmt.Sprintf("http://HOST_GATEWAY:%d/rpc", workerPort),
		WorkerPort:      workerPort,
		BlockMs:         500,
		HandoffWaitMs:   30_000,
		SweepInterval:   250 * time.Millisecond,
		WorkerIdleMs:    15_000,
		WorkerWaitMs:    1_000,
		WorkerBusyWaitMs: 150,
		ImageRef:        envOrDefault("MSB_PROBE_IMAGE", "node:22-bookworm-slim"),
		SkipWorkerPatch: true,
		RebuildReporter: wq.ReportDegradedRebuild,
		WorkerStderr:    &safeBuilderWriter{mu: &errMu, sb: &workerErrBuf},
		OnError:         func(e error) { t.Logf("msb dispatcher error: %v", e) },
	}, wq, msbProv, tbl)
	dispCtx, cancelDisp := context.WithCancel(ctx)
	dispDone := make(chan error, 1)
	go func() { dispDone <- disp.Start(dispCtx) }()
	defer func() {
		cancelDisp()
		<-dispDone
	}()

	// Mock Anthropic SSE driving gen1 (write, bash zero-leak + net isolation checks) and gen2 (persistence & /tmp reset checks).
	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		bodyStr := string(bodyBytes)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(bodyBytes, &req)
		var ids []string
		var txts []string
		for _, m := range req.Messages {
			if m.Role != "user" {
				continue
			}
			arr, _ := m.Content.([]any)
			for _, blk := range arr {
				bm, _ := blk.(map[string]any)
				if bm["type"] == "tool_result" {
					ids = append(ids, fmt.Sprint(bm["tool_use_id"]))
					txts = append(txts, fmt.Sprint(bm["content"]))
				}
			}
		}
		has := func(id string) bool {
			for _, x := range ids {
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
		case strings.Contains(bodyStr, "[msb:gen2]"):
			if !has("tu_msb_gen2_verify") {
				cmd := `node -e '
const fs = require("node:fs");
const out = {
  gen1_file: fs.readFileSync("/workspace/gen1_data.txt", "utf8").trim(),
  home_marker: fs.readFileSync("/root/.home_marker", "utf8").trim(),
  events_exists: fs.existsSync("/mnt/session/events/main.jsonl"),
  cursor: fs.existsSync("/mnt/session/events/main.cursor") ? fs.readFileSync("/mnt/session/events/main.cursor", "utf8").trim() : "",
  tmp_exists: fs.existsSync("/tmp/ephemeral_marker"),
  root_link: fs.readlinkSync("/root"),
};
console.log("GEN2_KVM_VERIFY=" + JSON.stringify(out));
'`
				writeSSE(sseAnthropicToolUse("tu_msb_gen2_verify", "bash", map[string]any{"command": cmd}))
				return
			}
			writeSSE(sseAnthropicText("MSB_GEN2_DONE: " + strings.Join(txts, " | ")))

		case strings.Contains(bodyStr, "[msb:gen1]"):
			if !has("tu_msb_gen1_write") {
				writeSSE(sseAnthropicToolUse("tu_msb_gen1_write", "write", map[string]any{
					"path":    "/workspace/gen1_data.txt",
					"content": "kvm-persisted-v1\n",
				}))
				return
			}
			if !has("tu_msb_gen1_probe") {
				cmd := fmt.Sprintf(`node -e '
const fs = require("node:fs");
const net = require("node:net");
const http = require("node:http");
function gw() {
  const rows = fs.readFileSync("/proc/net/route", "utf8").trim().split("\n").slice(1);
  for (const row of rows) {
    const c = row.trim().split(/\s+/);
    if (c[1] === "00000000" && c[2]?.length === 8) return [6,4,2,0].map(i=>parseInt(c[2].slice(i,i+2),16)).join(".");
  }
  return "127.0.0.1";
}
function tcp(host, port) {
  return new Promise((res) => {
    const s = net.createConnection({host, port, timeout: 1000}, () => { s.destroy(); res(true); });
    s.on("timeout", () => { s.destroy(); res(false); });
    s.on("error", () => res(false));
  });
}
function httpGet(url) {
  return new Promise((res) => {
    const rq = http.get(url, {timeout: 1200}, (r) => { let b=""; r.on("data",d=>b+=d); r.on("end",()=>res({status:r.statusCode,body:b})); });
    rq.on("timeout", () => rq.destroy(new Error("timeout")));
    rq.on("error", (e) => res({err: e.message}));
  });
}
(async () => {
  fs.writeFileSync("/root/.home_marker", "home-ok\n");
  fs.writeFileSync("/tmp/ephemeral_marker", "tmp-gone\n");
  const pat = "wrk" + ".eyJ";
  const pp = process.ppid;
  const leakSurfaces = [
    JSON.stringify(process.env),
    fs.readFileSync("/proc/self/environ", "utf8"),
    fs.readFileSync("/proc/self/cmdline", "utf8"),
    fs.readFileSync("/proc/" + pp + "/environ", "utf8"),
    fs.readFileSync("/proc/" + pp + "/cmdline", "utf8"),
  ].join("\n");
  const leaked = leakSurfaces.includes(pat);
  const g = gw();
  const adminOpen = await tcp(g, %d);
  const mysqlOpen = await tcp(g, 33306);
  const metaOpen = await tcp("169.254.169.254", 80);
  const pubRes = await httpGet("http://1.1.1.1/");
  console.log("GEN1_KVM_PROBE=" + JSON.stringify({leaked, adminOpen, mysqlOpen, metaOpen, pubRes}));
})();
'`, adminPort)
				writeSSE(sseAnthropicToolUse("tu_msb_gen1_probe", "bash", map[string]any{"command": cmd}))
				return
			}
			writeSSE(sseAnthropicText("MSB_GEN1_DONE: " + strings.Join(txts, " | ")))
		default:
			writeSSE(sseAnthropicText("msb default"))
		}
	}))
	defer llmSrv.Close()

	const grp = "g3-kvm"
	u, _, err := st.builtin.CreateUser(ctx, "kvm@test.local", "pass123456", grp)
	if err != nil {
		t.Fatal(err)
	}
	ak, err := st.builtin.CreateAPIKey(ctx, grp, u.UserID, "kvm-key", 0)
	if err != nil {
		t.Fatal(err)
	}
	key := ak.PlainKey
	if _, err := st.models.Put(ctx, grp, store.ModelConfigInput{
		ModelAlias:    "kvm-mock",
		ProviderType:  "anthropic-messages",
		UpstreamModel: "claude-test",
		BaseURL:       llmSrv.URL,
		APIKey:        "sk-kvm",
	}); err != nil {
		t.Fatal(err)
	}

	c, _, envResp, envRaw := httpJSON(t, "POST", pubSrv.URL+"/cma/v1/environments?beta=true", key, nil, map[string]any{
		"name":   "kvm-env",
		"config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "limited", "allowed_hosts": []string{"example.com"}}},
	})
	if c != 200 {
		t.Fatalf("create env %d: %s", c, envRaw)
	}
	c, _, agResp, agRaw := httpJSON(t, "POST", pubSrv.URL+"/v1/agents", key, nil, map[string]any{
		"name":    "kvm-agent",
		"harness": map[string]any{"id": decl.ID, "version": decl.Version},
		"model":   map[string]any{"id": "kvm-mock"},
		"tools":   []map[string]any{{"type": "agent_toolset_20260401"}},
	})
	if c != 200 {
		t.Fatalf("create agent %d: %s", c, agRaw)
	}
	c, _, sResp, sRaw := httpJSON(t, "POST", pubSrv.URL+"/v1/sessions", key, nil, map[string]any{
		"agent": agResp["id"], "environment_id": envResp["id"], "title": "kvm-e2e",
	})
	if c != 200 {
		t.Fatalf("create session %d: %s", c, sRaw)
	}
	sid := sResp["id"].(string)

	postAndWait := func(prompt string, minSeq int64) string {
		c, _, _, raw := httpJSON(t, "POST", pubSrv.URL+"/v1/sessions/"+sid+"/events", key, nil, map[string]any{
			"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": prompt}}}},
		})
		if c != 200 {
			t.Fatalf("post %d: %s", c, raw)
		}
		deadline := time.Now().Add(45 * time.Second)
		for time.Now().Before(deadline) {
			h, err := es.Head(ctx, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})
			if err == nil && h != nil && h.LastSeq > minSeq && h.Status == contracts.ThreadStatusIdle {
				lim := 1
				evs, _ := es.Read(ctx, contracts.ThreadRef{SessionID: sid, ThreadID: "main"}, contracts.EventQuery{AfterSeq: h.LastSeq - 1, Limit: &lim})
				if len(evs) > 0 && evs[0].Type == "session.status_idle" {
					_, _, _, evRaw := httpJSON(t, "GET", pubSrv.URL+"/v1/sessions/"+sid+"/events?order=asc", key, nil, nil)
					return evRaw
				}
			}
			time.Sleep(100 * time.Millisecond)
		}
		_, _, _, evRaw := httpJSON(t, "GET", pubSrv.URL+"/v1/sessions/"+sid+"/events?order=asc", key, nil, nil)
		errMu.Lock()
		wLog := workerErrBuf.String()
		errMu.Unlock()
		t.Fatalf("timed out waiting for %q (worker stderr=%s): %s", prompt, wLog, evRaw)
		return ""
	}

	// Gen 1 inside live MicroSandbox KVM VM.
	ev1 := postAndWait("[msb:gen1]", 0)
	if !strings.Contains(ev1, "MSB_GEN1_DONE") ||
		!strings.Contains(ev1, `\"leaked\":false`) ||
		!strings.Contains(ev1, `\"adminOpen\":false`) ||
		!strings.Contains(ev1, `\"mysqlOpen\":false`) ||
		!strings.Contains(ev1, `\"metaOpen\":false`) ||
		!strings.Contains(ev1, `\"status\":403`) {
		t.Fatalf("gen1 MicroSandbox probe assertions failed: %s", ev1)
	}

	// Confirm RemoveVolume is rejected while gen1 VM (or before idle exit) is running — or create+inspect check.
	// Wait for gen1 worker to idle-exit OR force Sweep -> gen 2 rebuild!
	row1, err := tbl.GetBySessionGen(ctx, sid, 1)
	if err != nil {
		t.Fatalf("missing gen1 sandboxes row: %v", err)
	}
	if rmErr := msbProv.RemoveVolume(ctx, row1.VolumeRef); !errors.Is(rmErr, sandbox.ErrVolumeInUse) {
		t.Fatalf("expected ErrVolumeInUse while gen1 VM %s is active, got %v", row1.ProviderInstanceRef, rmErr)
	}

	// Wait until gen1 stops cleanly (idle timeout 15s, or force Stop + Sweep to accelerate test).
	_ = msbProv.Stop(ctx, row1.ProviderInstanceRef)
	_ = msbProv.Remove(ctx, row1.ProviderInstanceRef)
	nowOffset.Add(60_000)
	if _, err := wq.Sweep(ctx, clock()); err != nil {
		t.Fatalf("Sweep: %v", err)
	}

	// Gen 2 inside fresh KVM VM on same persistent volume.
	h1, _ := es.Head(ctx, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})
	ev2 := postAndWait("[msb:gen2]", h1.LastSeq)
	if !strings.Contains(ev2, "MSB_GEN2_DONE") ||
		!strings.Contains(ev2, `\"gen1_file\":\"kvm-persisted-v1\"`) ||
		!strings.Contains(ev2, `\"home_marker\":\"home-ok\"`) ||
		!strings.Contains(ev2, `\"events_exists\":true`) ||
		!strings.Contains(ev2, `\"tmp_exists\":false`) ||
		!strings.Contains(ev2, `\"root_link\":\"/workspace/.home\"`) {
		t.Fatalf("gen2 MicroSandbox persistence/reset assertions failed: %s", ev2)
	}
	rebEv, err := es.ByDedupe(ctx, sid, fmt.Sprintf("sandbox_rebuild:%s:2", sid))
	if err != nil || rebEv == nil || rebEv.Type != "system.message" {
		t.Fatalf("expected gen2 L0 rebuild system.message, got %+v err=%v", rebEv, err)
	}

	// Delete session -> Reconciler destroys VM first and deletes MicroSandbox named volume.
	delCode, _, _, delRaw := httpJSON(t, "DELETE", pubSrv.URL+"/v1/sessions/"+sid, key, nil, nil)
	if delCode != 200 {
		t.Fatalf("DELETE failed %d: %s", delCode, delRaw)
	}
	delDeadline := time.Now().Add(20 * time.Second)
	var volDelAt *int64
	for time.Now().Before(delDeadline) {
		_ = st.db.QueryRow(`SELECT volume_deleted_at FROM session_metadata WHERE session_id = ?`, sid).Scan(&volDelAt)
		if volDelAt != nil {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if volDelAt == nil {
		t.Fatalf("expected Reconciler to remove MicroSandbox VM+volume and set volume_deleted_at")
	}
}

func envOrDefault(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

type safeBuilderWriter struct {
	mu *sync.Mutex
	sb *strings.Builder
}

func (w *safeBuilderWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sb.Write(p)
}
