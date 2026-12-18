package dispatcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
)

// softwareQueue records what the dispatcher tells the queue about builds and starts.
type softwareQueue struct {
	contracts.WorkQueue
	mu      sync.Mutex
	reports []contracts.EnvironmentBuildReport
	refuse  bool // answer reports with "not yours"
	fails   []string
	acks    int
}

func (q *softwareQueue) ClaimBuild(context.Context, string, contracts.WorkPollScope) (*contracts.EnvironmentBuildJob, error) {
	return nil, nil
}

func (q *softwareQueue) ReportBuild(_ context.Context, r contracts.EnvironmentBuildReport) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.reports = append(q.reports, r)
	return !q.refuse, nil
}

func (q *softwareQueue) Fail(_ context.Context, _, _, reason string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.fails = append(q.fails, reason)
	return nil
}

func (q *softwareQueue) Ack(context.Context, string, string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.acks++
	return nil
}

func (q *softwareQueue) Stop(context.Context, string, string) (bool, error) { return true, nil }

// last is the final report, and log everything reported, in order.
func (q *softwareQueue) outcome(t *testing.T) (last contracts.EnvironmentBuildReport, log string) {
	t.Helper()
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.reports) == 0 {
		t.Fatal("the build was never reported")
	}
	for i, r := range q.reports {
		if r.Done != (i == len(q.reports)-1) {
			t.Fatalf("report %d of %d has done=%v", i+1, len(q.reports), r.Done)
		}
		log += r.Log
	}
	return q.reports[len(q.reports)-1], log
}

type scriptHandle struct{ code int }

func (h scriptHandle) Wait(context.Context) (int, error) { return h.code, nil }
func (scriptHandle) Kill(context.Context) error          { return nil }
func (scriptHandle) Close() error                        { return nil }

// softwareProvider records how sandboxes are made and what runs in them. Its commands
// "run" by calling exec, which gets the command line and writes its output.
type softwareProvider struct {
	contracts.SandboxProvider
	caps    sandbox.Capabilities
	mu      sync.Mutex
	creates []contracts.SandboxCreateOptions
	execs   []contracts.ExecStreamSpec
	removed []string
	listed  []sandbox.ListedSandbox
	exec    func(spec contracts.ExecStreamSpec, out io.Writer) (int, error)
}

func (p *softwareProvider) Name() string                       { return "testbox" }
func (p *softwareProvider) Capabilities() sandbox.Capabilities { return p.caps }

func (p *softwareProvider) Create(_ context.Context, o contracts.SandboxCreateOptions) (*contracts.SandboxInstance, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.creates = append(p.creates, o)
	return &contracts.SandboxInstance{InstanceRef: o.SandboxName, VolumeRef: o.VolumeName, State: "running"}, nil
}

func (p *softwareProvider) ExecStream(_ context.Context, _ string, spec contracts.ExecStreamSpec, stdout, _ io.Writer) (contracts.ExecHandle, error) {
	p.mu.Lock()
	p.execs = append(p.execs, spec)
	p.mu.Unlock()
	if spec.Cmd == "node" {
		return nil, errors.New("no worker in this test")
	}
	if p.exec == nil {
		return scriptHandle{}, nil
	}
	code, err := p.exec(spec, stdout)
	return scriptHandle{code: code}, err
}

func (p *softwareProvider) note(what, ref string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.removed = append(p.removed, what+" "+ref)
	return nil
}
func (p *softwareProvider) Stop(_ context.Context, ref string) error   { return p.note("stop", ref) }
func (p *softwareProvider) Remove(_ context.Context, ref string) error { return p.note("remove", ref) }
func (p *softwareProvider) RemoveVolume(_ context.Context, ref string) error {
	return p.note("volume", ref)
}
func (p *softwareProvider) List(context.Context) ([]sandbox.ListedSandbox, error) {
	return p.listed, nil
}

// imageProvider is a provider that keeps environments as images.
type imageProvider struct {
	softwareProvider
	requests []sandbox.EnvImageRequest
	build    func(ctx context.Context, req sandbox.EnvImageRequest, log io.Writer) (*sandbox.EnvImage, error)
}

func (p *imageProvider) BuildEnvironmentImage(ctx context.Context, req sandbox.EnvImageRequest, log io.Writer) (*sandbox.EnvImage, error) {
	p.mu.Lock()
	p.requests = append(p.requests, req)
	p.mu.Unlock()
	return p.build(ctx, req, log)
}

func softwareDispatcher(t *testing.T, q contracts.WorkQueue, p contracts.SandboxProvider) *Dispatcher {
	t.Helper()
	table, err := NewFileSandboxTable(filepath.Join(t.TempDir(), "sandboxes.json"), nil)
	if err != nil {
		t.Fatal(err)
	}
	return NewWithStateStore(Config{Owner: "disp-1", ImageRef: "installation:1", WorkerPort: 8082}, q, p, table)
}

var semverJob = contracts.EnvironmentBuildJob{
	BuildID: "envb_1", EnvironmentID: "env_1", GroupID: "g1",
	Spec: contracts.EnvironmentBuildSpec{
		Packages: &contracts.EnvironmentPackagesSpec{Npm: []string{"semver"}},
		Steps:    []contracts.EnvironmentBuildStepSpec{{Type: "ENV", Args: []string{"TOOL_HOME=/opt/tool"}}},
	},
	NetworkingJSON: contracts.RawJSON(`{"type":"unrestricted"}`),
}

func semverWork() *contracts.WorkItem {
	spec := semverJob.Spec
	return &contracts.WorkItem{WorkID: "work_1_sess_s", SessionID: "sess_s", Generation: 1, Secret: "tok", Spec: contracts.SandboxSpec{
		SessionID: "sess_s", GroupID: "g1", EnvironmentID: "env_1", EnvironmentBuildID: "envb_1", EnvironmentBuildStatus: "ready", EnvironmentBuildSpec: &spec,
	}}
}

// With a provider that builds images, a build is the provider's build: its log is reported
// while it runs and the image it made is recorded.
func TestBuildOnAnImageProviderReportsLogAndImage(t *testing.T) {
	old := buildReportEvery
	buildReportEvery = 5 * time.Millisecond
	defer func() { buildReportEvery = old }()

	q := &softwareQueue{}
	p := &imageProvider{}
	p.build = func(_ context.Context, req sandbox.EnvImageRequest, log io.Writer) (*sandbox.EnvImage, error) {
		fmt.Fprintln(log, "==> [1/2] check the image")
		// The first line reaches the queue before the build ends.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			q.mu.Lock()
			n := len(q.reports)
			q.mu.Unlock()
			if n > 0 {
				break
			}
			time.Sleep(time.Millisecond)
		}
		fmt.Fprintln(log, "==> [2/2] npm install -g semver")
		return &sandbox.EnvImage{Ref: "oac-env/s/env-1:abc", ID: "sha256:1", Base: req.BaseImage, Digest: "abc"}, nil
	}
	d := softwareDispatcher(t, q, p)
	job := semverJob
	d.runBuild(context.Background(), q, &job)

	if len(p.requests) != 1 || p.requests[0].EnvironmentID != "env_1" || p.requests[0].BuildID != "envb_1" || p.requests[0].BaseImage != "installation:1" || p.requests[0].Spec.Packages.Npm[0] != "semver" {
		t.Fatalf("build request = %+v", p.requests)
	}
	q.mu.Lock()
	first := q.reports[0]
	q.mu.Unlock()
	if first.Done || first.Log != "==> [1/2] check the image\n" || first.BuildID != "envb_1" || first.Owner != "disp-1" {
		t.Fatalf("the report sent while the build ran = %+v", first)
	}
	last, log := q.outcome(t)
	if last.Error != "" || last.FailedStep != "" || last.Provider != "testbox" || string(last.ProviderRef) != `{"image":"oac-env/s/env-1:abc","image_id":"sha256:1","base_image":"installation:1","digest":"abc"}` {
		t.Fatalf("final report = %+v", last)
	}
	if log != "==> [1/2] check the image\n==> [2/2] npm install -g semver\n" {
		t.Fatalf("reported log = %q", log)
	}
	if len(p.creates) != 0 || len(p.execs) != 0 {
		t.Fatalf("an image build started a sandbox: %v %v", p.creates, p.execs)
	}

	// A step that fails is reported with its name and reason.
	q2 := &softwareQueue{}
	p.build = func(context.Context, sandbox.EnvImageRequest, io.Writer) (*sandbox.EnvImage, error) {
		return nil, &sandbox.EnvBuildError{Step: "packages.npm", Message: "npm error 404 Not Found"}
	}
	softwareDispatcher(t, q2, p).runBuild(context.Background(), q2, &job)
	if last, log := q2.outcome(t); last.FailedStep != "packages.npm" || last.Error != "npm error 404 Not Found" || len(last.ProviderRef) != 0 || !strings.Contains(log, "The build failed: packages.npm npm error 404 Not Found") {
		t.Fatalf("failed build: report %+v log %q", last, log)
	}
}

// With a provider that keeps no image, a build installs the software in a sandbox of its
// own, with the environment's networking, and removes that sandbox whatever happens.
func TestBuildOnAnInstallAtStartProviderInstallsInItsOwnSandbox(t *testing.T) {
	q := &softwareQueue{}
	p := &softwareProvider{caps: sandbox.Capabilities{InstallAtStart: true}}
	p.exec = func(spec contracts.ExecStreamSpec, out io.Writer) (int, error) {
		fmt.Fprint(out, "==> [1/4] check the image\nNode.js 22.1.0\n==> [2/4] npm install -g semver\nadded 1 package\n")
		return 0, nil
	}
	job := semverJob
	softwareDispatcher(t, q, p).runBuild(context.Background(), q, &job)

	if len(p.creates) != 1 {
		t.Fatalf("%d sandboxes created, want 1", len(p.creates))
	}
	c := p.creates[0]
	if c.ImageRef != "installation:1" || c.Labels[buildSandboxLabel] != "envb_1" || c.SessionID != "envb_1" || string(c.NetworkingJSON) != `{"type":"unrestricted"}` || c.VolumeName != "vol-envb_1" {
		t.Fatalf("build sandbox = %+v", c)
	}
	plan := sandbox.EnvPlan(job.Spec)
	if len(p.execs) != 1 || p.execs[0].Cmd != "sh" || len(p.execs[0].Args) != 2 || p.execs[0].Args[1] != sandbox.EnvScript(plan, "")+sandbox.EnvAboutScript+"\n" {
		t.Fatalf("ran in the sandbox: %+v, want the plan's script once, ending by naming the system", p.execs)
	}
	// The sandbox's own user may not be allowed to install anything.
	if p.execs[0].User != "root" || p.execs[0].Cwd != "/" {
		t.Fatalf("the software is installed as %q in %q, want root in /", p.execs[0].User, p.execs[0].Cwd)
	}
	if got := strings.Join(p.removed, ", "); got != "stop oac-envb_1, remove oac-envb_1, volume vol-envb_1" {
		t.Fatalf("clean-up = %s", got)
	}
	last, log := q.outcome(t)
	if last.Error != "" || last.FailedStep != "" || !strings.Contains(string(last.ProviderRef), `"base_image":"installation:1"`) {
		t.Fatalf("final report = %+v", last)
	}
	if !strings.Contains(log, "every new sandbox then installs it again") || !strings.Contains(log, "added 1 package\n") {
		t.Fatalf("log = %q", log)
	}

	// A step that exits non-zero fails the build with that step and its output, and the
	// sandbox is still removed.
	q, p.creates, p.execs, p.removed = &softwareQueue{}, nil, nil, nil
	p.exec = func(spec contracts.ExecStreamSpec, out io.Writer) (int, error) {
		fmt.Fprint(out, "==> [1/4] check the image\nNode.js 22.1.0\n==> [2/4] npm install -g semver\nnpm error 404 Not Found\n")
		return 1, nil
	}
	softwareDispatcher(t, q, p).runBuild(context.Background(), q, &job)
	if last, _ := q.outcome(t); last.FailedStep != "packages.npm" || last.Error != "npm error 404 Not Found" {
		t.Fatalf("failed build: report %+v", last)
	}
	if len(p.removed) != 3 {
		t.Fatalf("the sandbox of a failed build was left: %v", p.removed)
	}

	// The environment's own image is what the sandbox starts from, where the provider
	// can do that, and a plain failure where it cannot.
	q, p.creates, p.exec = &softwareQueue{}, nil, nil
	job.Spec.FromImage = "python:3.12"
	p.caps.ImageRef = true
	softwareDispatcher(t, q, p).runBuild(context.Background(), q, &job)
	if len(p.creates) != 1 || p.creates[0].ImageRef != "python:3.12" {
		t.Fatalf("with a base image: creates = %+v", p.creates)
	}
	q, p.creates = &softwareQueue{}, nil
	p.caps.ImageRef = false
	softwareDispatcher(t, q, p).runBuild(context.Background(), q, &job)
	if last, _ := q.outcome(t); last.FailedStep != "base" || !strings.Contains(last.Error, "A testbox sandbox does not start from an image named by the environment") || len(p.creates) != 0 {
		t.Fatalf("base image on a provider without images: report %+v creates %v", last, p.creates)
	}
}

// A provider that runs commands on the host installs nothing: the build is recorded as done
// and says that nothing ran.
func TestBuildOnAHostProviderRunsNothing(t *testing.T) {
	q := &softwareQueue{}
	p := &softwareProvider{}
	job := semverJob
	d := softwareDispatcher(t, q, p)
	d.runBuild(context.Background(), q, &job)
	last, log := q.outcome(t)
	if last.Error != "" || last.FailedStep != "" || log != "The testbox sandbox provider runs commands on this host, so nothing is installed.\n" {
		t.Fatalf("report %+v log %q", last, log)
	}
	d.handleWorkItem(context.Background(), semverWork())
	if len(p.creates) != 1 || p.creates[0].ImageRef != "installation:1" {
		t.Fatalf("session sandbox = %+v", p.creates)
	}
	for _, e := range p.execs {
		if e.Cmd != "node" {
			t.Fatalf("a command ran on the host for the environment: %+v", e)
		}
	}
}

// A build the queue has given to someone else stops, and reports no outcome.
func TestBuildStopsWhenItsClaimIsLost(t *testing.T) {
	old := buildReportEvery
	buildReportEvery = 5 * time.Millisecond
	defer func() { buildReportEvery = old }()

	q := &softwareQueue{refuse: true}
	p := &imageProvider{}
	// The provider's build ends only when it is told to stop.
	p.build = func(ctx context.Context, _ sandbox.EnvImageRequest, _ io.Writer) (*sandbox.EnvImage, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	job := semverJob
	done := make(chan struct{})
	go func() {
		defer close(done)
		softwareDispatcher(t, q, p).runBuild(context.Background(), q, &job)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the build went on after the queue refused its reports")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, r := range q.reports {
		if r.Done {
			t.Fatalf("a build that was no longer this dispatcher's reported an outcome: %+v", r)
		}
	}
}

// A session's sandbox starts from the image of its build. A host that does not have the
// image builds it then; if that fails the session is told at once.
func TestSessionSandboxStartsFromTheBuiltImage(t *testing.T) {
	q := &softwareQueue{}
	p := &imageProvider{}
	p.build = func(_ context.Context, req sandbox.EnvImageRequest, _ io.Writer) (*sandbox.EnvImage, error) {
		return &sandbox.EnvImage{Ref: "oac-env/s/env-1:abc"}, nil
	}
	softwareDispatcher(t, q, p).handleWorkItem(context.Background(), semverWork())
	if len(p.requests) != 1 || p.requests[0].EnvironmentID != "env_1" || p.requests[0].BuildID != "" || p.requests[0].BaseImage != "installation:1" || p.requests[0].Spec.Force {
		t.Fatalf("image request at sandbox start = %+v", p.requests)
	}
	if len(p.creates) != 1 || p.creates[0].ImageRef != "oac-env/s/env-1:abc" || p.creates[0].Labels["oac.env_build_id"] != "envb_1" {
		t.Fatalf("session sandbox = %+v", p.creates)
	}
	// The image has the software and what ENV set: nothing is installed in the sandbox
	// and the worker is given no variables for it.
	if len(p.execs) != 1 || p.execs[0].Cmd != "node" || p.execs[0].Env["TOOL_HOME"] != "" {
		t.Fatalf("ran in the sandbox: %+v", p.execs)
	}

	q, p.creates = &softwareQueue{}, nil
	p.build = func(context.Context, sandbox.EnvImageRequest, io.Writer) (*sandbox.EnvImage, error) {
		return nil, &sandbox.EnvBuildError{Step: "packages.npm", Message: "npm error 404 Not Found"}
	}
	softwareDispatcher(t, q, p).handleWorkItem(context.Background(), semverWork())
	if len(q.fails) != 1 || q.fails[0] != "The sandbox could not be started: the environment's software: packages.npm: npm error 404 Not Found" || len(p.creates) != 0 {
		t.Fatalf("fails = %q, creates = %v", q.fails, p.creates)
	}

	// Without a build the sandbox starts from the installation's image and no image is asked for.
	q, p.creates, p.requests = &softwareQueue{}, nil, nil
	plain := semverWork()
	plain.Spec.EnvironmentBuildID, plain.Spec.EnvironmentBuildStatus, plain.Spec.EnvironmentBuildSpec = "", "", nil
	softwareDispatcher(t, q, p).handleWorkItem(context.Background(), plain)
	if len(p.requests) != 0 || len(p.creates) != 1 || p.creates[0].ImageRef != "installation:1" {
		t.Fatalf("session without a build: requests %v creates %+v", p.requests, p.creates)
	}
}

// Where no image is kept, the software is installed in the new sandbox before the worker
// starts, the worker gets what ENV set, and a failed installation fails the start with the
// step and its output.
func TestSessionSandboxInstallsBeforeTheWorkerStarts(t *testing.T) {
	q := &softwareQueue{}
	p := &softwareProvider{caps: sandbox.Capabilities{InstallAtStart: true, ImageRef: true}}
	work := semverWork()
	work.Spec.EnvironmentBuildSpec.FromImage = "python:3.12"
	softwareDispatcher(t, q, p).handleWorkItem(context.Background(), work)

	if len(p.creates) != 1 || p.creates[0].ImageRef != "python:3.12" || p.creates[0].Labels[buildSandboxLabel] != "" {
		t.Fatalf("session sandbox = %+v", p.creates)
	}
	plan := sandbox.EnvPlan(*work.Spec.EnvironmentBuildSpec)
	script := sandbox.EnvScript(plan, sandbox.EnvDigest("python:3.12", plan))
	if len(p.execs) != 2 || p.execs[0].Cmd != "sh" || p.execs[0].Args[1] != script || p.execs[1].Cmd != "node" {
		t.Fatalf("ran in the sandbox: %+v\nwant the installation, then the worker", p.execs)
	}
	// Installing is root's work; the worker, and so the agent's commands, stay the
	// sandbox's own user.
	if p.execs[0].User != "root" || p.execs[1].User != "" {
		t.Fatalf("the installation ran as %q and the worker as %q", p.execs[0].User, p.execs[1].User)
	}
	if !strings.Contains(script, "env-installed") {
		t.Fatal("the installation does not record itself, so a resumed sandbox would install again")
	}
	if p.execs[1].Env["TOOL_HOME"] != "/opt/tool" {
		t.Fatalf("worker environment = %v, want what the ENV step set", p.execs[1].Env)
	}
	if len(q.fails) != 0 {
		t.Fatalf("fails = %q", q.fails)
	}

	q, p.creates, p.execs, p.removed = &softwareQueue{}, nil, nil, nil
	p.exec = func(_ contracts.ExecStreamSpec, out io.Writer) (int, error) {
		fmt.Fprint(out, "==> [1/4] check the image\nThe image has no Node.js. A sandbox needs Node.js 22 or later.\n")
		return 1, nil
	}
	softwareDispatcher(t, q, p).handleWorkItem(context.Background(), work)
	if len(q.fails) != 1 || q.fails[0] != "The sandbox could not be started: installing the environment's software failed at base: The image has no Node.js. A sandbox needs Node.js 22 or later." {
		t.Fatalf("fails = %q", q.fails)
	}
	if len(p.execs) != 1 {
		t.Fatalf("the worker was started after the installation failed: %+v", p.execs)
	}
	if got := strings.Join(p.removed, ", "); got != "stop oac-sess_s-g1-a1, remove oac-sess_s-g1-a1" {
		t.Fatalf("the sandbox of a failed installation: %s", got)
	}
}

// A session whose build failed is told the build's reason instead of getting a sandbox.
func TestSessionOfAFailedBuildIsToldWhy(t *testing.T) {
	q := &softwareQueue{}
	p := &softwareProvider{caps: sandbox.Capabilities{InstallAtStart: true}}
	work := semverWork()
	work.Spec.EnvironmentBuildStatus, work.Spec.EnvironmentBuildSpec, work.Spec.EnvironmentBuildReason = "error", nil, "packages.npm: npm error 404 Not Found"
	softwareDispatcher(t, q, p).handleWorkItem(context.Background(), work)
	if len(q.fails) != 1 || q.fails[0] != "The sandbox could not be started: the build of the environment's software failed: packages.npm: npm error 404 Not Found" {
		t.Fatalf("fails = %q", q.fails)
	}
	if len(p.creates) != 0 {
		t.Fatalf("a sandbox was created for a session whose build failed: %+v", p.creates)
	}
}

// While software is put in place the dispatcher keeps telling the queue that the start is
// alive, and stops telling it once the worker is handed the session.
func TestLongSandboxStartKeepsItsClaim(t *testing.T) {
	old := claimKeepEvery
	claimKeepEvery = 5 * time.Millisecond
	defer func() { claimKeepEvery = old }()

	q := &softwareQueue{}
	p := &softwareProvider{caps: sandbox.Capabilities{InstallAtStart: true}}
	p.exec = func(contracts.ExecStreamSpec, io.Writer) (int, error) {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			q.mu.Lock()
			n := q.acks
			q.mu.Unlock()
			if n >= 3 {
				return 0, nil
			}
			time.Sleep(time.Millisecond)
		}
		return 0, errors.New("the claim was not kept while the installation ran")
	}
	softwareDispatcher(t, q, p).handleWorkItem(context.Background(), semverWork())
	if len(p.execs) != 2 {
		t.Fatalf("ran in the sandbox: %+v", p.execs)
	}
	q.mu.Lock()
	after := q.acks
	q.mu.Unlock()
	time.Sleep(40 * time.Millisecond)
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.acks != after {
		t.Fatalf("the claim was still being kept after the start ended: %d then %d", after, q.acks)
	}
}

// Reconciliation removes sandboxes of sessions the queue does not know, but not the
// sandbox a build is installing in.
func TestReconcileLeavesBuildSandboxesAlone(t *testing.T) {
	p := &softwareProvider{listed: []sandbox.ListedSandbox{
		{InstanceRef: "oac-envb_1", State: "running", Labels: map[string]string{"oac.session_id": "envb_1", buildSandboxLabel: "envb_1"}},
		{InstanceRef: "oac-sess_gone-g1-a1", State: "running", Labels: map[string]string{"oac.session_id": "sess_gone", "oac.generation": "1"}},
	}}
	d := softwareDispatcher(t, &inspectNothingQueue{}, p)
	if err := d.ReconcileOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(p.removed, ", "); got != "stop oac-sess_gone-g1-a1, remove oac-sess_gone-g1-a1" {
		t.Fatalf("reconciliation removed: %s", got)
	}
}

type inspectNothingQueue struct{ contracts.WorkQueue }

func (inspectNothingQueue) Inspect(context.Context, []string) ([]contracts.WorkInspection, error) {
	return nil, nil
}
func (inspectNothingQueue) PendingDeletes(context.Context, int) ([]contracts.PendingVolumeDelete, error) {
	return nil, nil
}

// An environment's resources are what each of its sandboxes is given: a session's, and the
// one a build installs in, as every new sandbox installs again. Without them the provider
// decides.
func TestSandboxesAreGivenTheEnvironmentsResources(t *testing.T) {
	q := &softwareQueue{}
	p := &softwareProvider{caps: sandbox.Capabilities{InstallAtStart: true}}
	d := softwareDispatcher(t, q, p)
	work := semverWork()
	work.Spec.Resources = &contracts.EnvironmentResources{CPUs: 2, MemoryMiB: 1536}
	d.handleWorkItem(context.Background(), work)
	job := semverJob
	job.Resources = &contracts.EnvironmentResources{CPUs: 4}
	d.runBuild(context.Background(), q, &job)
	d.handleWorkItem(context.Background(), semverWork())

	var got []string
	for _, c := range p.creates {
		got = append(got, fmt.Sprintf("%s %d MiB %d CPUs", c.SandboxName, c.MemoryMiB, c.CPUs))
	}
	if want := "oac-sess_s-g1-a1 1536 MiB 2 CPUs, oac-envb_1 0 MiB 4 CPUs, oac-sess_s-g1-a2 0 MiB 0 CPUs"; strings.Join(got, ", ") != want {
		t.Fatalf("sandboxes = %s\n    want %s", strings.Join(got, ", "), want)
	}
}

// A sandbox or a build the control plane refuses, because the environment asks for more
// than the installation now gives a sandbox, does not start, and the reason is the answer.
func TestSandboxRefusedForItsResourcesDoesNotStart(t *testing.T) {
	const why = "the environment's config.resources.cpus is 2, more than the 1 this installation gives a sandbox"
	q := &softwareQueue{}
	p := &softwareProvider{caps: sandbox.Capabilities{InstallAtStart: true}}
	d := softwareDispatcher(t, q, p)
	work := semverWork()
	work.Spec.ResourcesRefused = why
	d.handleWorkItem(context.Background(), work)
	job := semverJob
	job.ResourcesRefused = why
	d.runBuild(context.Background(), q, &job)

	if len(p.creates) != 0 {
		t.Fatalf("sandboxes were made: %+v", p.creates)
	}
	if len(q.fails) != 1 || q.fails[0] != "The sandbox could not be started: "+why {
		t.Fatalf("the session was answered %q", q.fails)
	}
	if last, _ := q.outcome(t); last.Error != why {
		t.Fatalf("the build ended with %+v", last)
	}
}

// A build that succeeds reports what it found installed, whether the provider built an
// image or installed in a sandbox; a build that fails reports nothing found.
func TestBuildReportsWhatItFound(t *testing.T) {
	const out = "==> [4/4] check the installed packages\n  npm   semver 7.6.3\nOperating system: Debian GNU/Linux 12 (bookworm)\n"
	const want = `{"os":"Debian GNU/Linux 12 (bookworm)","packages":[{"manager":"npm","name":"semver","version":"7.6.3"}]}`
	found := func(q *softwareQueue) string {
		t.Helper()
		last, _ := q.outcome(t)
		raw, _ := json.Marshal(last.Installed)
		return string(raw)
	}

	q := &softwareQueue{}
	img := &imageProvider{}
	img.build = func(_ context.Context, _ sandbox.EnvImageRequest, log io.Writer) (*sandbox.EnvImage, error) {
		fmt.Fprint(log, out)
		return &sandbox.EnvImage{Ref: "oac-env/s/env-1:abc", ID: "sha256:1"}, nil
	}
	job := semverJob
	softwareDispatcher(t, q, img).runBuild(context.Background(), q, &job)
	if got := found(q); got != want {
		t.Fatalf("an image build found %s, want %s", got, want)
	}

	q = &softwareQueue{}
	p := &softwareProvider{caps: sandbox.Capabilities{InstallAtStart: true}}
	p.exec = func(_ contracts.ExecStreamSpec, w io.Writer) (int, error) {
		fmt.Fprint(w, out)
		return 0, nil
	}
	softwareDispatcher(t, q, p).runBuild(context.Background(), q, &job)
	if got := found(q); got != want {
		t.Fatalf("a build in a sandbox found %s, want %s", got, want)
	}

	q = &softwareQueue{}
	p.exec = func(_ contracts.ExecStreamSpec, w io.Writer) (int, error) {
		fmt.Fprint(w, out+"Not installed after the steps: npm tsx\n")
		return 1, nil
	}
	softwareDispatcher(t, q, p).runBuild(context.Background(), q, &job)
	if got := found(q); got != "null" {
		t.Fatalf("a failed build found %s", got)
	}
}

// templateProvider installs at start but keeps what an environment build installed as a
// template of its own, which a new sandbox starts from.
type templateProvider struct {
	imageProvider
	found map[string]string // environment ID to template
}

func (p *templateProvider) FindEnvironmentImage(_ context.Context, req sandbox.EnvImageRequest) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, req)
	return p.found[req.EnvironmentID], nil
}

// A sandbox starts from its environment's template when the build kept one, and still runs
// the installation, which does nothing where the software is: a sandbox made before the
// template, or moved from another installation, installs it then. Without a template the
// sandbox installs at start, as before. A start builds nothing.
func TestSessionSandboxStartsFromTheTemplateTheBuildKept(t *testing.T) {
	q := &softwareQueue{}
	p := &templateProvider{found: map[string]string{"env_1": "tpl-env-1"}}
	p.caps = sandbox.Capabilities{InstallAtStart: true}
	p.build = func(context.Context, sandbox.EnvImageRequest, io.Writer) (*sandbox.EnvImage, error) {
		t.Error("a sandbox start built the environment")
		return nil, errors.New("no build at a start")
	}
	work := semverWork()
	softwareDispatcher(t, q, p).handleWorkItem(context.Background(), work)

	if len(p.requests) != 1 || p.requests[0].EnvironmentID != "env_1" || p.requests[0].BaseImage != "installation:1" {
		t.Fatalf("template lookups = %+v", p.requests)
	}
	if len(p.creates) != 1 || p.creates[0].ImageRef != "tpl-env-1" {
		t.Fatalf("session sandbox = %+v", p.creates)
	}
	plan := sandbox.EnvPlan(*work.Spec.EnvironmentBuildSpec)
	script := sandbox.EnvScript(plan, sandbox.EnvDigest("installation:1", plan))
	if len(p.execs) != 2 || p.execs[0].Args[1] != script || p.execs[1].Cmd != "node" || p.execs[1].Env["TOOL_HOME"] != "/opt/tool" {
		t.Fatalf("ran in the sandbox: %+v\nwant the guarded installation, then the worker with what ENV set", p.execs)
	}

	q, p.creates, p.execs, p.requests = &softwareQueue{}, nil, nil, nil
	p.found = nil
	softwareDispatcher(t, q, p).handleWorkItem(context.Background(), work)
	if len(p.creates) != 1 || p.creates[0].ImageRef != "installation:1" || len(p.execs) != 2 || p.execs[0].Args[1] != script {
		t.Fatalf("without a template: creates %+v execs %+v", p.creates, p.execs)
	}
}

// On a provider that installs at start and keeps templates, a build is the provider's
// build, and its digest is the one a sandbox start looks for.
func TestBuildOnATemplateProviderIsTheProvidersBuild(t *testing.T) {
	q := &softwareQueue{}
	p := &templateProvider{}
	p.caps = sandbox.Capabilities{InstallAtStart: true}
	p.build = func(_ context.Context, req sandbox.EnvImageRequest, log io.Writer) (*sandbox.EnvImage, error) {
		fmt.Fprint(log, "built\n")
		return &sandbox.EnvImage{Ref: "tpl-env-1", Base: req.BaseImage}, nil
	}
	job := semverJob
	softwareDispatcher(t, q, p).runBuild(context.Background(), q, &job)
	if len(p.requests) != 1 || p.requests[0].BuildID != "envb_1" || p.requests[0].BaseImage != "installation:1" || len(p.creates) != 0 {
		t.Fatalf("build requests %+v, sandboxes %+v", p.requests, p.creates)
	}
	if last, log := q.outcome(t); last.Error != "" || !strings.Contains(string(last.ProviderRef), `"image":"tpl-env-1"`) || log != "built\n" {
		t.Fatalf("report %+v log %q", last, log)
	}
}
