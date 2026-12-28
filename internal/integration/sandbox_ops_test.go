package integration_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
)

// mcodeEngine builds an installation whose single harness runs the fake-harness driver (with the
// sandbox_ops.v1 capability) over the real mcode worker. The driver's probe directive issues file
// and process operations over the channel; the worker runs them in the session's sandbox.
func mcodeEngine(in *installation, version string) {
	in.t.Helper()
	dir := filepath.Join(in.dir, "mcode")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		in.t.Fatal(err)
	}
	driver, err := os.ReadFile(fakeHarnessBinPath)
	if err != nil {
		in.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fake-harness"), driver, 0o755); err != nil {
		in.t.Fatal(err)
	}
	workerSrc, err := os.ReadFile("../../harnesses/mcode/worker.mjs")
	if err != nil {
		in.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "worker.mjs"), workerSrc, 0o644); err != nil {
		in.t.Fatal(err)
	}
	e := harness.ManifestEntry{
		ID: "mcode", Version: version, Dir: "mcode", Worker: "worker.mjs",
		Protocol: contracts.HarnessProtocolVersion, Capabilities: []string{contracts.CapSandboxOps},
		ModelProtocols: []string{"anthropic-messages"},
	}
	e.Driver.Command = []string{"fake-harness", "-capabilities", contracts.CapSandboxOps}
	in.manifest(true, e)
}

type probeResult struct {
	MarkerSeen bool   `json:"marker_seen"`
	Stdout     string `json:"stdout"`
	Ops        []struct {
		Kind string `json:"kind"`
		Ms   int64  `json:"ms"`
	} `json:"ops"`
}

// probeOutcome drives a probe session to completion and returns the parsed summary.
func probeOutcome(t *testing.T, in *installation, sid string) probeResult {
	t.Helper()
	raw := in.waitFor(sid, "sandbox ops probe completed")
	_, evs := in.events(sid)
	for _, e := range evs {
		if e["type"] != "agent.message" {
			continue
		}
		content, _ := e["content"].([]any)
		if len(content) == 0 {
			continue
		}
		for _, block := range content {
			text, _ := block.(map[string]any)["text"].(string)
			i := strings.Index(text, "sandbox ops probe completed ")
			if i < 0 {
				continue
			}
			var out probeResult
			if err := json.Unmarshal([]byte(text[i+len("sandbox ops probe completed "):]), &out); err != nil {
				t.Fatalf("probe summary parse: %v\n%s", err, text)
			}
			return out
		}
	}
	t.Fatalf("no probe summary in events:\n%s", raw)
	return probeResult{}
}

func reportProbe(t *testing.T, mode string, r probeResult) {
	t.Helper()
	if !r.MarkerSeen {
		t.Fatalf("%s: the sandbox did not run the operations (marker not read back): stdout=%q", mode, r.Stdout)
	}
	if !strings.Contains(r.Stdout, "ran-in") {
		t.Fatalf("%s: the exec operation did not run in the sandbox: %q", mode, r.Stdout)
	}
	parts := make([]string, 0, len(r.Ops))
	for _, op := range r.Ops {
		parts = append(parts, fmt.Sprintf("%s=%dms", op.Kind, op.Ms))
	}
	t.Logf("SANDBOX_OPS_LATENCY mode=%s %s stdout=%q", mode, strings.Join(parts, " "), strings.TrimSpace(r.Stdout))
}

func probeSession(t *testing.T, in *installation) string {
	t.Helper()
	env := in.call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	agent := in.call("POST", "/v1/agents", map[string]any{"name": "probe", "model": "m", "tools": []any{map[string]any{"type": "agent_toolset_20260401"}}}, 200)
	s := in.call("POST", "/v1/sessions", map[string]any{"agent": agent["id"], "environment_id": env["id"], "initial_events": []any{message("[directive:sandbox_ops_probe]")}}, 200)
	return s["id"].(string)
}

// TestSandboxOpsProbeModeA runs the probe against a single-process installation (role=all), where
// the runner's wait and the worker's poll share one doorbell.
func TestSandboxOpsProbeModeA(t *testing.T) {
	in := newInstallation(t)
	mcodeEngine(in, "1")
	in.start("mcode")
	in.firstAccount()
	r := probeOutcome(t, in, probeSession(t, in))
	reportProbe(t, "single-process", r)
}

// --- split mode: control plane, runner and dispatcher as separate processes -------------------

type splitInstallation struct {
	t        *testing.T
	bin      string
	dir      string
	dsn      string
	url      string
	env      []string
	procs    []*exec.Cmd
	logs     []*processLog
	adminKey string
}

// freePorts returns n distinct loopback addresses. Every listener stays open until all n are
// chosen, so the kernel cannot hand the same port out twice.
func freePorts(t testing.TB, n int) []string {
	t.Helper()
	addrs := make([]string, n)
	for i := range addrs {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		addrs[i] = ln.Addr().String()
	}
	return addrs
}

func startInGroup(cmd *exec.Cmd) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = 10 * time.Second
	return cmd.Start()
}

func stopGroup(cmd *exec.Cmd, grace time.Duration) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	group := -cmd.Process.Pid
	_ = cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(grace):
		_ = syscall.Kill(group, syscall.SIGKILL)
		<-done
	}
	_ = syscall.Kill(group, syscall.SIGKILL)
}

// processLog is what a process printed, read while it still prints.
type processLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *processLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *processLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

func (s *splitInstallation) spawn(name string, env []string, args ...string) {
	s.t.Helper()
	cmd := exec.Command(s.bin, args...)
	buf := &processLog{}
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = buf, buf
	if err := startInGroup(cmd); err != nil {
		s.t.Fatalf("start %s: %v", name, err)
	}
	s.procs = append(s.procs, cmd)
	s.logs = append(s.logs, buf)
}

func (s *splitInstallation) waitLog(idx int, marker string) {
	s.t.Helper()
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if strings.Contains(s.logs[idx].String(), marker) {
			return
		}
	}
	s.t.Fatalf("process %d never logged %q:\n%s", idx, marker, s.logs[idx])
}

func (s *splitInstallation) stop() {
	for _, c := range s.procs {
		stopGroup(c, 15*time.Second)
	}
	s.procs = nil
}

func newSplitInstallation(t *testing.T) *splitInstallation {
	return newSplitInstallationWith(t, func(in *installation) { mcodeEngine(in, "1") })
}

// newSplitInstallationWith builds a three-process installation whose engine is installed by setup.
func newSplitInstallationWith(t *testing.T, setup func(*installation)) *splitInstallation {
	t.Helper()
	base := newInstallation(t) // builds the oac-server binary and the harness dir
	setup(base)
	s := &splitInstallation{t: t, bin: base.bin, dir: base.dir, dsn: base.dsn}
	t.Cleanup(s.stop)

	secret := func() string {
		b := make([]byte, 24)
		f, err := os.Open("/dev/urandom")
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if _, err := f.Read(b); err != nil {
			t.Fatal(err)
		}
		return base64.StdEncoding.EncodeToString(b)
	}
	shared := []string{
		"OAC_MASTER_KEY=" + secret(), "OAC_TOKEN_SECRET=" + secret(),
		"OAC_WORK_SECRET=" + secret(), "OAC_INTERNAL_RPC_KEY=" + secret(),
		"OAC_HARNESS_MANIFEST=" + filepath.Join(s.dir, "harnesses.json"), "OAC_DEFAULT_HARNESS=mcode",
	}
	var clean []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "OAC_") {
			clean = append(clean, kv)
		}
	}
	node, _ := exec.LookPath("node")

	ports := freePorts(t, 3)
	addr, rpc, worker := ports[0], ports[1], ports[2]
	s.url = "http://" + addr
	workerURL := "http://" + worker + "/rpc"

	cpEnv := append(append([]string{}, clean...), shared...)
	s.spawn("control-plane", cpEnv, "-role=control-plane", "-dsn", s.dsn,
		"-addr", addr, "-rpc-addr", rpc, "-worker-addr", worker, "-worker-public-url", workerURL)

	runnerEnv := append(append([]string{}, clean...), shared...)
	s.spawn("runner", runnerEnv, "-role=runner", "-dsn", s.dsn)

	dispEnv := append(append([]string{}, clean...), shared...)
	dispArgs := []string{"-role=dispatcher", "-rpc-url", "http://" + rpc, "-sandbox-provider=fake", "-worker-public-url", workerURL,
		"-state-file", filepath.Join(s.t.TempDir(), "dispatcher-sandboxes.json")}
	if node != "" {
		dispArgs = append(dispArgs, "-node-bin", node)
	}
	s.spawn("dispatcher", dispEnv, dispArgs...)

	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if resp, err := http.Get(s.url + "/readyz"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				break
			}
		}
	}
	s.waitLog(1, "runner started")
	s.waitLog(2, "dispatcher role started")
	return s
}

// splitInstallation reuses installation's HTTP helpers by borrowing a thin wrapper.
func (s *splitInstallation) as() *installation {
	return &installation{t: s.t, url: s.url, adminKey: s.adminKey}
}

// TestSandboxOpsProbeSplitMode runs the probe with the control plane, runner and dispatcher in
// three processes, so the runner's wait and the worker's poll use different doorbells and fall back
// to the cross-process poll. It prints the per-operation latency for comparison with mode A.
func TestSandboxOpsProbeSplitMode(t *testing.T) {
	s := newSplitInstallation(t)
	base := s.as()
	base.firstAccount()
	r := probeOutcome(t, base, probeSession(t, base))
	reportProbe(t, "split-process", r)
}
