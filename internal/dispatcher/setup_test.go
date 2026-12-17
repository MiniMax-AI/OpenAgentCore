package dispatcher

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
)

const reportsSetup = `printf %s "$REPORTS_TOKEN" | reports config init --app-id "$REPORTS_APP_ID" --token-stdin`

func setupWork() *contracts.WorkItem {
	work := semverWork()
	work.Spec.Setup = reportsSetup
	work.Spec.Env = map[string]string{"REPORTS_APP_ID": "app_41c8"}
	work.Spec.Secrets = []contracts.SandboxSecretSpec{{EnvVar: "REPORTS_TOKEN", Value: "the-real-token"}}
	return work
}

func setupRuns(p *softwareProvider) (n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, e := range p.execs {
		if e.Cmd == "sh" && slices.Contains(e.Args, reportsSetup) {
			n++
		}
	}
	return n
}

// The setup script runs once in a new sandbox: after the software is installed, before the
// worker, as the worker's user and with what the worker gives the agent's commands. The
// sandbox that replaces it runs the script again. A build never runs it.
func TestSetupRunsInEachNewSandboxBeforeTheWorker(t *testing.T) {
	q := &softwareQueue{}
	p := &softwareProvider{caps: sandbox.Capabilities{InstallAtStart: true}}
	d := softwareDispatcher(t, q, p)
	work := setupWork()
	d.handleWorkItem(context.Background(), work)

	if len(p.execs) != 3 || p.execs[0].User != "root" || p.execs[2].Cmd != "node" {
		t.Fatalf("ran in the sandbox: %+v\nwant the installation, the setup script, then the worker", p.execs)
	}
	setup := p.execs[1]
	if setup.Cmd != "sh" || !slices.Equal(setup.Args, []string{"-c", reportsSetup}) || setup.User != "" || setup.Cwd != "/workspace" || len(setup.StdinData) != 0 {
		t.Fatalf("the setup script ran as %+v", setup)
	}
	want := map[string]string{"REPORTS_APP_ID": "app_41c8", "TOOL_HOME": "/opt/tool", "HOME": "/root", "WORKSPACE": "/workspace"}
	if fmt.Sprint(setup.Env) != fmt.Sprint(want) {
		t.Fatalf("the setup script's environment = %v, want %v", setup.Env, want)
	}
	if got := p.execs[2].Env["OAC_SECRET_ENV_NAMES"]; got != "REPORTS_TOKEN" {
		t.Fatalf("the worker was told of the secrets %q", got)
	}
	if len(q.fails) != 0 {
		t.Fatalf("fails = %q", q.fails)
	}

	work.Generation, work.WorkID = 2, "work_2_sess_s"
	d.handleWorkItem(context.Background(), work)
	if n := setupRuns(p); n != 2 {
		t.Fatalf("the setup script ran %d times in two sandboxes", n)
	}

	d.runBuild(context.Background(), q, &semverJob)
	if last, _ := q.outcome(t); last.Error != "" {
		t.Fatalf("the build failed: %s", last.Error)
	}
	if n := setupRuns(p); n != 2 {
		t.Fatal("a build ran the setup script")
	}
}

// A script that fails fails the start at once, with its status and output as the reason.
// A script that could not be run is tried again like any other failed start.
func TestFailingSetupFailsTheStartWithItsReason(t *testing.T) {
	q := &softwareQueue{}
	p := &softwareProvider{}
	p.exec = func(_ contracts.ExecStreamSpec, out io.Writer) (int, error) {
		fmt.Fprint(out, "sign-in refused\n")
		return 3, nil
	}
	work := setupWork()
	work.Spec.EnvironmentBuildID, work.Spec.EnvironmentBuildStatus, work.Spec.EnvironmentBuildSpec, work.Spec.Secrets = "", "", nil, nil
	var logged []string
	d := softwareDispatcher(t, q, p)
	d.cfg.OnError = func(err error) { logged = append(logged, err.Error()) }
	d.handleWorkItem(context.Background(), work)

	if len(q.fails) != 1 || q.fails[0] != "The sandbox could not be started: the environment's setup script exited with status 3:\nsign-in refused" {
		t.Fatalf("fails = %q", q.fails)
	}
	if len(p.execs) != 1 {
		t.Fatalf("the worker was started after the setup script failed: %+v", p.execs)
	}
	if got := strings.Join(p.removed, ", "); got != "stop oac-sess_s-g1-a1, remove oac-sess_s-g1-a1" {
		t.Fatalf("the sandbox of a failed setup script: %s", got)
	}
	if len(logged) != 1 || strings.Contains(logged[0], "sign-in refused") || !strings.Contains(logged[0], "exited with status 3") {
		t.Fatalf("logged %q, want the status without what the script printed", logged)
	}

	q.fails, p.execs = nil, nil
	p.exec = func(contracts.ExecStreamSpec, io.Writer) (int, error) { return 0, errors.New("the sandbox is gone") }
	d.handleWorkItem(context.Background(), work)
	if len(q.fails) != 0 {
		t.Fatalf("a script that could not be run was reported on the first attempt: %q", q.fails)
	}
}

// The queue is told that the start is alive while the script runs.
func TestSetupKeepsTheClaim(t *testing.T) {
	old := claimKeepEvery
	claimKeepEvery = 5 * time.Millisecond
	defer func() { claimKeepEvery = old }()

	q := &softwareQueue{}
	p := &softwareProvider{}
	p.exec = func(contracts.ExecStreamSpec, io.Writer) (int, error) {
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			q.mu.Lock()
			n := q.acks
			q.mu.Unlock()
			if n >= 3 {
				return 0, nil
			}
		}
		return 0, errors.New("the claim was not kept while the setup script ran")
	}
	work := setupWork()
	work.Spec.EnvironmentBuildID, work.Spec.EnvironmentBuildStatus, work.Spec.EnvironmentBuildSpec = "", "", nil
	softwareDispatcher(t, q, p).handleWorkItem(context.Background(), work)
	if len(p.execs) != 2 {
		t.Fatalf("ran in the sandbox: %+v", p.execs)
	}
}

// The setup script and the agent's commands get the environment's ENV steps, its variables
// and the vaults' plain values, each winning over the one before; the store has already
// let a vault win over the environment. A vault secret's variable is the sandbox's own:
// it holds the placeholder, whatever an ENV step says.
func TestVariablesOfTheEnvironmentAndTheVaults(t *testing.T) {
	q := &softwareQueue{}
	p := &softwareProvider{caps: sandbox.Capabilities{InstallAtStart: true}}
	work := setupWork()
	spec := *work.Spec.EnvironmentBuildSpec
	spec.Steps = append(slices.Clone(spec.Steps),
		contracts.EnvironmentBuildStepSpec{Type: "ENV", Args: []string{"REGION=from-an-env-step"}},
		contracts.EnvironmentBuildStepSpec{Type: "ENV", Args: []string{"REPORTS_TOKEN=from-an-env-step"}})
	work.Spec.EnvironmentBuildSpec = &spec
	work.Spec.Env = map[string]string{"REPORTS_APP_ID": "app_41c8", "REGION": "cn-north"}
	softwareDispatcher(t, q, p).handleWorkItem(context.Background(), work)

	if len(p.execs) != 3 {
		t.Fatalf("ran in the sandbox: %+v", p.execs)
	}
	want := map[string]string{"REPORTS_APP_ID": "app_41c8", "REGION": "cn-north", "TOOL_HOME": "/opt/tool", "HOME": "/root", "WORKSPACE": "/workspace"}
	if setup := p.execs[1].Env; fmt.Sprint(setup) != fmt.Sprint(want) {
		t.Fatalf("the setup script's environment = %v\n                           want %v", setup, want)
	}
	worker := p.execs[2].Env
	if worker["REGION"] != "cn-north" || worker["TOOL_HOME"] != "/opt/tool" || worker["REPORTS_APP_ID"] != "app_41c8" {
		t.Fatalf("the worker's environment = %v", worker)
	}
	if _, set := worker["REPORTS_TOKEN"]; set {
		t.Fatalf("the worker was given a value for the secret's variable: %v", worker)
	}
}
