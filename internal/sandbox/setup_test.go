package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// A fake sandbox for a session with one secret, and the directories that stand for its
// /workspace and /root.
func setupSandbox(t *testing.T) (p *FakeSandboxProvider, ref, workspace, home string) {
	t.Helper()
	p, err := NewFakeSandboxProvider(FakeSandboxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	inst, err := p.Create(context.Background(), contracts.SandboxCreateOptions{
		SandboxName: "oac-sess_setup-g1-a1", SessionID: "sess_setup", Generation: 1, Attempt: 1,
		NetworkingJSON: unrestrictedNet,
		Secrets:        []contracts.SandboxSecretSpec{{EnvVar: "REPORTS_TOKEN", Value: "the-real-token"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	workspace = p.VolumePath(inst.VolumeRef)
	return p, inst.InstanceRef, workspace, filepath.Join(workspace, ".home")
}

func reportsSetup(script string) Setup {
	return Setup{
		Script: script, Cwd: "/workspace", SecretNames: []string{"REPORTS_TOKEN"},
		Env: map[string]string{"REPORTS_APP_ID": "app_41c8", "HOME": "/root", "WORKSPACE": "/workspace"},
	}
}

// The script runs in the session's working directory with the plain credential value, the
// secret's placeholder and the home the agent's commands get.
func TestSetupRunsWithWhatTheAgentsCommandsGet(t *testing.T) {
	p, ref, workspace, home := setupSandbox(t)
	err := RunSetup(context.Background(), p, ref, reportsSetup(
		`printf '%s|%s|%s|%s\n' "$REPORTS_APP_ID" "$REPORTS_TOKEN" "$PWD" "$WORKSPACE" > "$HOME/.reports"`))
	if err != nil {
		t.Fatalf("RunSetup: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(home, ".reports"))
	if err != nil {
		t.Fatalf("the script did not write under the sandbox's home: %v", err)
	}
	if want := "app_41c8|OAC_SECRET_PLACEHOLDER_REPORTS_TOKEN|" + workspace + "|" + workspace + "\n"; string(got) != want {
		t.Fatalf("the script saw %q, want %q", got, want)
	}
}

// A script that fails is an error with its exit status and the end of what it printed, in
// which a placeholder reads as it does in a session's events.
func TestSetupFailureCarriesStatusAndRedactedOutput(t *testing.T) {
	p, ref, _, _ := setupSandbox(t)
	err := RunSetup(context.Background(), p, ref, reportsSetup(
		"echo \"signing in $REPORTS_APP_ID with $REPORTS_TOKEN\"\nprintf '\\033[31mrefused\\033[0m\\n' >&2\nexit 3"))
	var se *SetupError
	if !errors.As(err, &se) {
		t.Fatalf("RunSetup = %v, want a *SetupError", err)
	}
	if want := "the environment's setup script exited with status 3:\nsigning in app_41c8 with [REDACTED_SECRET:REPORTS_TOKEN]\nrefused"; err.Error() != want {
		t.Fatalf("error = %q\nwant    %q", err.Error(), want)
	}

	// A script that prints nothing leaves its status.
	err = RunSetup(context.Background(), p, ref, reportsSetup("exit 7"))
	if err == nil || err.Error() != "the environment's setup script exited with status 7" {
		t.Fatalf("error = %v", err)
	}
}

// A script that does not end is stopped and reported as that, not as a failure of its own.
func TestSetupTimeoutIsReportedAsOne(t *testing.T) {
	old := SetupTimeout
	SetupTimeout = 300 * time.Millisecond
	defer func() { SetupTimeout = old }()

	p, ref, _, _ := setupSandbox(t)
	start := time.Now()
	err := RunSetup(context.Background(), p, ref, reportsSetup("echo waiting for a browser; sleep 30"))
	var se *SetupError
	if !errors.As(err, &se) || err.Error() != "the environment's setup script did not finish in 300ms:\nwaiting for a browser" {
		t.Fatalf("error = %v", err)
	}
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("the script was left running for %s", took)
	}

	// A start that is given up from outside is no verdict on the script.
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := RunSetup(ctx, p, ref, reportsSetup("sleep 30")); err == nil || errors.As(err, &se) {
		t.Fatalf("error of a cancelled start = %v", err)
	}
}

// The setup script is no part of the software: with it or without, the same build and the
// same image, which does not hold it.
func TestSetupIsNotPartOfTheBuild(t *testing.T) {
	const software = `"from_image":"python:3.12","packages":{"npm":["semver"]},"steps":[{"type":"RUN","args":["make"]}]`
	with := contracts.EnvironmentBuildSpecFromConfig(contracts.RawJSON(`{` + software + `,"setup":"reports config init"}`))
	without := contracts.EnvironmentBuildSpecFromConfig(contracts.RawJSON(`{` + software + `}`))
	if !with.SameSoftware(without) {
		t.Fatal("a setup script counts as a change of software")
	}
	if a, b := EnvDigest("python:3.12", EnvPlan(with)), EnvDigest("python:3.12", EnvPlan(without)); a != b {
		t.Fatalf("the digest follows the setup script: %s and %s", a, b)
	}
	if df := envDockerfile("python:3.12", "scope", EnvPlan(with), "envb_1"); strings.Contains(df, "reports config init") {
		t.Fatalf("the image is built with the setup script:\n%s", df)
	}
}

// resumable is a provider whose sandboxes are paused and resumed with their files.
type resumable struct{ *FakeSandboxProvider }

func (resumable) Capabilities() Capabilities { return Capabilities{PauseResume: true} }

// Where a sandbox is resumed with its files, the script runs again only when it has not
// succeeded there or has changed.
func TestSetupRunsOnceInASandboxThatIsResumed(t *testing.T) {
	old := setupDoneMark
	setupDoneMark = filepath.Join(t.TempDir(), "oac", "setup-done")
	defer func() { setupDoneMark = old }()

	fake, ref, _, home := setupSandbox(t)
	p := resumable{fake}
	ran := func() int {
		data, _ := os.ReadFile(filepath.Join(home, "runs"))
		return strings.Count(string(data), "\n")
	}
	run := func(script string) error {
		return RunSetup(context.Background(), p, ref, reportsSetup(script))
	}

	if err := run(`echo run >> "$HOME/runs"; exit 4`); err == nil || !strings.Contains(err.Error(), "exited with status 4") {
		t.Fatalf("a failing script: %v", err)
	}
	const script = `echo it\'s run >> "$HOME/runs"`
	for i := 0; i < 2; i++ {
		if err := run(script); err != nil {
			t.Fatal(err)
		}
	}
	if n := ran(); n != 2 {
		t.Fatalf("the script ran %d times, want once failing and once more", n)
	}
	if err := run(script + " # changed"); err != nil {
		t.Fatal(err)
	}
	if n := ran(); n != 3 {
		t.Fatalf("a changed script ran %d times in all, want 3", n)
	}
}

// On Docker the script is one exec in the session's container: the container's own user,
// /workspace, and the variables given. Its exit status and output come back through the
// Engine, and the container is asked what it holds in place of a secret.
func TestDockerRunsSetupAsOneExecInTheContainer(t *testing.T) {
	var mu sync.Mutex
	var execs []execCreateBody
	mux := http.NewServeMux()
	mux.HandleFunc("POST /containers/sbx/exec", func(w http.ResponseWriter, r *http.Request) {
		var body execCreateBody
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		execs = append(execs, body)
		id := len(execs)
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"e` + string(rune('0'+id)) + `"}`))
	})
	exitCode := 0 // guarded by mu
	mux.HandleFunc("POST /exec/e1/start", func(w http.ResponseWriter, r *http.Request) {
		conn, _ := hijackExec(t, w, r)
		if conn == nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write(dockerFrame(1, "signing in app_41c8\n"))
		_, _ = conn.Write(dockerFrame(2, "refused: OAC_SECRET_0123456789abcdef01234567 is not a token\n"))
	})
	mux.HandleFunc("GET /exec/e1/json", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_, _ = w.Write([]byte(`{"Running":false,"ExitCode":` + string(rune('0'+exitCode)) + `}`))
	})
	mux.HandleFunc("POST /exec/e2/start", func(w http.ResponseWriter, r *http.Request) {
		conn, _ := hijackExec(t, w, r)
		if conn == nil {
			return
		}
		defer conn.Close()
		_, _ = conn.Write(dockerFrame(1, "OAC_SECRET_0123456789abcdef01234567\n"))
	})
	mux.HandleFunc("GET /exec/e2/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Running":false,"ExitCode":0}`))
	})
	p := newTestDocker(t, DockerConfig{}, mux)

	const script = `printf %s "$REPORTS_TOKEN" | reports config init --app-id "$REPORTS_APP_ID" --token-stdin`
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := RunSetup(ctx, p, "sbx", reportsSetup(script)); err != nil {
		t.Fatalf("RunSetup: %v", err)
	}
	mu.Lock()
	if len(execs) != 1 {
		t.Fatalf("a script that succeeds made %d execs, want 1", len(execs))
	}
	got := execs[0]
	execs, exitCode = nil, 3
	mu.Unlock()
	if !slices.Equal(got.Cmd, []string{"sh", "-c", script}) || got.User != "" || got.WorkingDir != "/workspace" || got.AttachStdin ||
		!slices.Contains(got.Env, "REPORTS_APP_ID=app_41c8") || !slices.Contains(got.Env, "HOME=/root") {
		t.Fatalf("exec config = %+v", got)
	}

	err := RunSetup(ctx, p, "sbx", reportsSetup(script))
	if want := "the environment's setup script exited with status 3:\nsigning in app_41c8\nrefused: [REDACTED_SECRET:REPORTS_TOKEN] is not a token"; err == nil || err.Error() != want {
		t.Fatalf("error = %v\nwant    %s", err, want)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(execs) != 2 || !slices.Equal(execs[1].Cmd[len(execs[1].Cmd)-2:], []string{"sh", "REPORTS_TOKEN"}) {
		t.Fatalf("execs of a failing script = %+v", execs)
	}
}
