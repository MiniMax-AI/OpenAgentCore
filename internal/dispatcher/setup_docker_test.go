package dispatcher

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
)

// setupEngine imitates the Docker Engine for a sandbox start: it records what was asked
// of it, in order, and lets a test decide how the setup script's exec ends.
type setupEngine struct {
	mu    sync.Mutex
	calls []string // "create <container>", "setup in <container>", "worker in <container>", "remove <container>"
	execs map[string]setupEngineExec
	// setup is how the script's exec ends: its output, and its exit status once done is closed.
	setup func(container string) (output string, status int, done <-chan struct{})
}

type setupEngineExec struct {
	Cmd        []string
	Env        []string
	WorkingDir string
	User       string
	container  string
}

func (e *setupEngine) note(format string, a ...any) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, fmt.Sprintf(format, a...))
}

func (e *setupEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.URL.Path == "/_ping":
		_, _ = w.Write([]byte("OK"))
	case r.Method == "POST" && r.URL.Path == "/containers/create":
		e.note("create %s", r.URL.Query().Get("name"))
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"c"}`))
	case r.Method == "POST" && r.URL.Path == "/volumes/create":
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	case r.Method == "POST" && len(parts) == 3 && parts[0] == "containers" && parts[2] == "exec":
		var body setupEngineExec
		_ = json.NewDecoder(r.Body).Decode(&body)
		body.container = parts[1]
		e.mu.Lock()
		id := fmt.Sprintf("e%d", len(e.execs)+1)
		e.execs[id] = body
		// The provider's own execs, which end a command that is still running, are not noted.
		switch {
		case slices.Contains(body.Cmd, reportsSetup):
			e.calls = append(e.calls, "setup in "+parts[1])
		case body.Cmd[0] == "node":
			e.calls = append(e.calls, "worker in "+parts[1])
		}
		e.mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprintf(w, `{"Id":%q}`, id)
	case r.Method == "POST" && len(parts) == 3 && parts[0] == "exec" && parts[2] == "start":
		var start struct{ Detach bool }
		_ = json.NewDecoder(r.Body).Decode(&start)
		if start.Detach {
			return
		}
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write([]byte("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n"))
		e.mu.Lock()
		ex := e.execs[parts[1]]
		e.mu.Unlock()
		if !slices.Contains(ex.Cmd, reportsSetup) {
			return
		}
		output, _, done := e.setup(ex.container)
		frame := make([]byte, 8, 8+len(output))
		frame[0] = 1
		binary.BigEndian.PutUint32(frame[4:], uint32(len(output)))
		_, _ = conn.Write(append(frame, output...))
		<-done
	case r.Method == "GET" && len(parts) == 3 && parts[0] == "exec" && parts[2] == "json":
		e.mu.Lock()
		ex := e.execs[parts[1]]
		e.mu.Unlock()
		status := 0
		if slices.Contains(ex.Cmd, reportsSetup) {
			_, status, _ = e.setup(ex.container)
		}
		_, _ = fmt.Fprintf(w, `{"Running":false,"ExitCode":%d}`, status)
	case r.Method == "DELETE" && len(parts) == 2 && parts[0] == "containers":
		e.note("remove %s", parts[1])
		w.WriteHeader(http.StatusNoContent)
	default:
		// Starting and stopping a container, and the files Create puts in it.
		w.WriteHeader(http.StatusNoContent)
	}
}

func setupDocker(t *testing.T, e *setupEngine) *sandbox.DockerProvider {
	t.Helper()
	e.execs = map[string]setupEngineExec{}
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	p, err := sandbox.NewDockerProvider(sandbox.DockerConfig{
		DefaultImage: "installation:1",
		Dial: func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
		},
	})
	if err != nil {
		t.Fatalf("NewDockerProvider: %v", err)
	}
	return p
}

func dockerSetupWork(generation int64) *contracts.WorkItem {
	return &contracts.WorkItem{WorkID: fmt.Sprintf("work_%d_sess_s", generation), SessionID: "sess_s", Generation: generation, Secret: "tok", Spec: contracts.SandboxSpec{
		SessionID: "sess_s", GroupID: "g1", EnvironmentID: "env_1", NetworkingJSON: contracts.RawJSON(`{"type":"unrestricted"}`),
		Setup: reportsSetup, Env: map[string]string{"REPORTS_APP_ID": "app_41c8"},
	}}
}

var closedChan = func() <-chan struct{} { c := make(chan struct{}); close(c); return c }()

// On Docker the script is one exec in the session's new container, between its start and
// the worker's, as the container's user in /workspace with the plain credential value. The
// container that replaces it gets the script again.
func TestDockerSandboxRunsSetupOnceBeforeTheWorker(t *testing.T) {
	e := &setupEngine{setup: func(string) (string, int, <-chan struct{}) { return "signed in\n", 0, closedChan }}
	q := &softwareQueue{}
	d := softwareDispatcher(t, q, setupDocker(t, e))
	d.handleWorkItem(context.Background(), dockerSetupWork(1))
	d.handleWorkItem(context.Background(), dockerSetupWork(2))

	want := []string{
		"create oac-sess-s-g1-a1", "setup in oac-sess-s-g1-a1", "worker in oac-sess-s-g1-a1", "remove oac-sess-s-g1-a1",
		"create oac-sess-s-g2-a1", "setup in oac-sess-s-g2-a1", "worker in oac-sess-s-g2-a1", "remove oac-sess-s-g2-a1",
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !slices.Equal(e.calls, want) {
		t.Fatalf("the Engine was asked:\n  %s\nwant:\n  %s", strings.Join(e.calls, "\n  "), strings.Join(want, "\n  "))
	}
	setup := e.execs["e1"]
	if !slices.Equal(setup.Cmd, []string{"sh", "-c", reportsSetup}) || setup.User != "" || setup.WorkingDir != "/workspace" ||
		!slices.Contains(setup.Env, "REPORTS_APP_ID=app_41c8") || !slices.Contains(setup.Env, "HOME=/root") {
		t.Fatalf("the setup script's exec = %+v", setup)
	}
	if len(q.fails) != 0 {
		t.Fatalf("fails = %q", q.fails)
	}
}

// A script that fails in the container, or does not end, fails the start with its reason;
// the container is removed and no worker is started in it.
func TestDockerSandboxOfAFailingSetupIsNotStarted(t *testing.T) {
	old := sandbox.SetupTimeout
	sandbox.SetupTimeout = 300 * time.Millisecond
	defer func() { sandbox.SetupTimeout = old }()

	hang := make(chan struct{})
	defer close(hang)
	e := &setupEngine{setup: func(container string) (string, int, <-chan struct{}) {
		if strings.Contains(container, "-g2-") {
			return "waiting for a browser\n", 0, hang
		}
		return "\x1b[31msign-in refused\x1b[0m\n", 3, closedChan
	}}
	q := &softwareQueue{}
	d := softwareDispatcher(t, q, setupDocker(t, e))
	d.handleWorkItem(context.Background(), dockerSetupWork(1))
	d.handleWorkItem(context.Background(), dockerSetupWork(2))

	want := []string{
		"The sandbox could not be started: the environment's setup script exited with status 3:\nsign-in refused",
		"The sandbox could not be started: the environment's setup script did not finish in 300ms:\nwaiting for a browser",
	}
	if !slices.Equal(q.fails, want) {
		t.Fatalf("fails = %q\nwant    %q", q.fails, want)
	}
	wantCalls := []string{
		"create oac-sess-s-g1-a1", "setup in oac-sess-s-g1-a1", "remove oac-sess-s-g1-a1",
		"create oac-sess-s-g2-a1", "setup in oac-sess-s-g2-a1", "remove oac-sess-s-g2-a1",
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if !slices.Equal(e.calls, wantCalls) {
		t.Fatalf("the Engine was asked:\n  %s\nwant:\n  %s", strings.Join(e.calls, "\n  "), strings.Join(wantCalls, "\n  "))
	}
}
