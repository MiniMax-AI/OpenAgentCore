package store

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

type buildFixture struct {
	t      *testing.T
	ctx    context.Context
	envs   *EnvironmentStore
	builds *EnvironmentBuildStore
	now    *atomic.Int64
	group  string
}

func newBuildFixture(t *testing.T) *buildFixture {
	t.Helper()
	db, _ := openScratchMySQL(t)
	now := &atomic.Int64{}
	now.Store(time.Now().UnixMilli())
	return &buildFixture{
		t: t, ctx: context.Background(), now: now, group: "g1",
		envs:   NewEnvironmentStore(db, nil),
		builds: NewEnvironmentBuildStore(db, nil, now.Load),
	}
}

func (f *buildFixture) env(config string) *EnvironmentRecord {
	f.t.Helper()
	env, err := f.envs.Create(f.ctx, f.group, "env", "", "cloud", contracts.RawJSON(config), contracts.RawJSON(`{"type":"unrestricted"}`), nil)
	if err != nil {
		f.t.Fatal(err)
	}
	return env
}

func (f *buildFixture) create(envID string) *EnvironmentBuildRecord {
	f.t.Helper()
	// Builds are ordered by the millisecond they were created in.
	f.now.Add(10)
	b, err := f.builds.CreateBuild(f.ctx, f.group, envID, false)
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

func (f *buildFixture) claim(owner string) *contracts.EnvironmentBuildJob {
	f.t.Helper()
	job, err := f.builds.ClaimBuild(f.ctx, owner, contracts.WorkPollScope{})
	if err != nil {
		f.t.Fatal(err)
	}
	return job
}

func (f *buildFixture) report(r contracts.EnvironmentBuildReport) bool {
	f.t.Helper()
	held, err := f.builds.ReportBuild(f.ctx, r)
	if err != nil {
		f.t.Fatal(err)
	}
	return held
}

func (f *buildFixture) get(envID, buildID string) *EnvironmentBuildRecord {
	f.t.Helper()
	b, err := f.builds.GetBuild(f.ctx, f.group, envID, buildID)
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

func (f *buildFixture) active(envID string) string {
	f.t.Helper()
	env, err := f.envs.Get(f.ctx, f.group, envID)
	if err != nil {
		f.t.Fatal(err)
	}
	return env.ActiveBuildID
}

// A build is of the environment's saved software, waits until a dispatcher claims it, and
// its log can be read while it runs. Only its owner can report it.
func TestBuildWaitsForADispatcherAndItsLogGrows(t *testing.T) {
	f := newBuildFixture(t)
	env := f.env(`{"type":"cloud","from_image":"python:3.12-slim","packages":{"npm":["semver"]},"steps":[{"type":"RUN","args":["true"]}]}`)

	b := f.create(env.EnvID)
	if b.Status != BuildStatusWaiting || !strings.Contains(string(b.BuildSpec), `"from_image":"python:3.12-slim"`) || !strings.Contains(string(b.BuildSpec), `"npm":["semver"]`) {
		t.Fatalf("new build = %s %s, want waiting with the environment's software", b.Status, b.BuildSpec)
	}

	job := f.claim("disp-a")
	if job == nil || job.BuildID != b.BuildID || job.EnvironmentID != env.EnvID || job.Spec.FromImage != "python:3.12-slim" || len(job.Spec.Steps) != 1 || string(job.NetworkingJSON) != `{"type":"unrestricted"}` {
		t.Fatalf("claimed job = %+v", job)
	}
	if again := f.claim("disp-b"); again != nil {
		t.Fatalf("a build that is running was claimed again: %+v", again)
	}
	if got := f.get(env.EnvID, b.BuildID); got.Status != BuildStatusBuilding || got.StartedAt == 0 {
		t.Fatalf("claimed build = %s started_at=%d, want building", got.Status, got.StartedAt)
	}

	if !f.report(contracts.EnvironmentBuildReport{BuildID: b.BuildID, Owner: "disp-a", Log: "step one\n"}) {
		t.Fatal("the owner's report was refused")
	}
	if got := f.get(env.EnvID, b.BuildID); got.Status != BuildStatusBuilding || got.LogsText != "step one\n" {
		t.Fatalf("while building: status=%s log=%q", got.Status, got.LogsText)
	}
	if f.report(contracts.EnvironmentBuildReport{BuildID: b.BuildID, Owner: "disp-b", Log: "not mine\n", Done: true}) {
		t.Fatal("a report from a dispatcher that does not run the build was accepted")
	}

	if !f.report(contracts.EnvironmentBuildReport{BuildID: b.BuildID, Owner: "disp-a", Log: "step two\n", Done: true, Provider: "docker", ProviderRef: contracts.RawJSON(`{"image":"oac-env/x:1"}`)}) {
		t.Fatal("the final report was refused")
	}
	got := f.get(env.EnvID, b.BuildID)
	if got.Status != BuildStatusReady || got.LogsText != "step one\nstep two\n" || got.Provider != "docker" || string(got.ProviderRef) != `{"image":"oac-env/x:1"}` || got.FinishedAt == 0 {
		t.Fatalf("finished build = %+v", got)
	}
	if f.active(env.EnvID) != b.BuildID {
		t.Fatalf("active build = %q, want the ready build %s", f.active(env.EnvID), b.BuildID)
	}
	if f.report(contracts.EnvironmentBuildReport{BuildID: b.BuildID, Owner: "disp-a", Log: "late\n"}) {
		t.Fatal("a report after the build ended was accepted")
	}
}

// A failed build keeps its reason and leaves the active build alone. An earlier ready build
// can be made active again; one that is not ready cannot.
func TestBuildFailureKeepsTheActiveBuildAndRollBack(t *testing.T) {
	f := newBuildFixture(t)
	env := f.env(`{"type":"cloud","packages":{"apt":["jq"]}}`)
	finish := func(b *EnvironmentBuildRecord, r contracts.EnvironmentBuildReport) {
		t.Helper()
		if job := f.claim("disp"); job == nil || job.BuildID != b.BuildID {
			t.Fatalf("claim = %+v, want %s", job, b.BuildID)
		}
		r.BuildID, r.Owner, r.Done = b.BuildID, "disp", true
		if !f.report(r) {
			t.Fatal("report refused")
		}
	}

	b1 := f.create(env.EnvID)
	finish(b1, contracts.EnvironmentBuildReport{})
	b2 := f.create(env.EnvID)
	finish(b2, contracts.EnvironmentBuildReport{})
	if f.active(env.EnvID) != b2.BuildID {
		t.Fatalf("active = %q, want the newer build", f.active(env.EnvID))
	}

	b3 := f.create(env.EnvID)
	finish(b3, contracts.EnvironmentBuildReport{FailedStep: "packages.apt", Error: "E: Unable to locate package jqq"})
	got := f.get(env.EnvID, b3.BuildID)
	if got.Status != BuildStatusError || string(got.StatusReason) != `{"message":"E: Unable to locate package jqq","step":"packages.apt"}` {
		t.Fatalf("failed build = %s %s", got.Status, got.StatusReason)
	}
	if f.active(env.EnvID) != b2.BuildID {
		t.Fatalf("a failed build changed the active build to %q", f.active(env.EnvID))
	}

	if _, err := f.builds.SetActiveBuild(f.ctx, f.group, env.EnvID, b3.BuildID); err == nil || !strings.Contains(err.Error(), "Only a ready build") {
		t.Fatalf("making a failed build active: err = %v", err)
	}
	if _, err := f.builds.SetActiveBuild(f.ctx, f.group, env.EnvID, b1.BuildID); err != nil {
		t.Fatal(err)
	}
	if f.active(env.EnvID) != b1.BuildID {
		t.Fatalf("active after roll back = %q, want %s", f.active(env.EnvID), b1.BuildID)
	}
	other := f.env(`{"type":"cloud","packages":{"apt":["jq"]}}`)
	if _, err := f.builds.SetActiveBuild(f.ctx, f.group, other.EnvID, b1.BuildID); err == nil {
		t.Fatal("a build of another environment was made active")
	}
}

// A build whose dispatcher stops reporting is started again by the next one that asks, and
// the first dispatcher's reports are then refused.
func TestBuildOfASilentDispatcherIsStartedAgain(t *testing.T) {
	f := newBuildFixture(t)
	env := f.env(`{"type":"cloud","packages":{"apt":["jq"]}}`)
	b := f.create(env.EnvID)
	if f.claim("disp-a") == nil {
		t.Fatal("no build to claim")
	}
	f.report(contracts.EnvironmentBuildReport{BuildID: b.BuildID, Owner: "disp-a", Log: "half\n"})

	f.now.Add(buildLeaseMs - 1)
	if job := f.claim("disp-b"); job != nil {
		t.Fatalf("a build was taken from a dispatcher that reported %d ms ago", buildLeaseMs-1)
	}
	f.now.Add(2)
	job := f.claim("disp-b")
	if job == nil || job.BuildID != b.BuildID {
		t.Fatalf("claim after the lease = %+v", job)
	}
	if f.report(contracts.EnvironmentBuildReport{BuildID: b.BuildID, Owner: "disp-a", Log: "stale\n"}) {
		t.Fatal("the dispatcher that lost the build could still report it")
	}
	got := f.get(env.EnvID, b.BuildID)
	if got.Status != BuildStatusBuilding || !strings.HasPrefix(got.LogsText, "half\n") || !strings.Contains(got.LogsText, "Starting again") || strings.Contains(got.LogsText, "stale") {
		t.Fatalf("restarted build: status=%s log=%q", got.Status, got.LogsText)
	}
}

// A dispatcher claims only the builds of environments in its scope.
func TestBuildClaimKeepsToTheDispatchersScope(t *testing.T) {
	f := newBuildFixture(t)
	cloud := f.env(`{"type":"cloud","packages":{"apt":["jq"]}}`)
	f.create(cloud.EnvID)
	claim := func(scope contracts.WorkPollScope) *contracts.EnvironmentBuildJob {
		t.Helper()
		job, err := f.builds.ClaimBuild(f.ctx, "disp", scope)
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	if job := claim(contracts.WorkPollScope{GroupID: "g1", EnvironmentType: "self_hosted"}); job != nil {
		t.Fatalf("an edge dispatcher claimed the build of a cloud environment: %+v", job)
	}
	if job := claim(contracts.WorkPollScope{GroupID: "g2"}); job != nil {
		t.Fatalf("a dispatcher of another group claimed the build: %+v", job)
	}
	if job := claim(contracts.WorkPollScope{GroupID: "g1", EnvironmentType: "cloud"}); job == nil {
		t.Fatal("the build was not claimed by a dispatcher whose scope holds it")
	}
}

// An environment with nothing to install has nothing to build, and one that drops its
// software sends new sessions back to the installation's image.
func TestBuildNeedsSoftwareAndClearing(t *testing.T) {
	f := newBuildFixture(t)
	plain := f.env(`{"type":"cloud","packages":{"apt":[]}}`)
	if _, err := f.builds.CreateBuild(f.ctx, f.group, plain.EnvID, false); err == nil || !strings.Contains(err.Error(), "no base image, packages or steps") {
		t.Fatalf("build of an environment without software: err = %v", err)
	}

	env := f.env(`{"type":"cloud","packages":{"apt":["jq"]}}`)
	b := f.create(env.EnvID)
	f.claim("disp")
	if err := f.builds.ClearBuilds(f.ctx, f.group, env.EnvID); err != nil {
		t.Fatal(err)
	}
	// The build was already running when the software was removed.
	f.report(contracts.EnvironmentBuildReport{BuildID: b.BuildID, Owner: "disp", Done: true})
	if got, _ := f.envs.Get(f.ctx, f.group, env.EnvID); got.ActiveBuildID != "" || got.LatestBuildID != "" {
		t.Fatalf("after the software was removed: active=%q latest=%q, want neither", got.ActiveBuildID, got.LatestBuildID)
	}
}

// The log stops growing at its limit and says so.
func TestBuildLogStopsAtItsLimit(t *testing.T) {
	f := newBuildFixture(t)
	env := f.env(`{"type":"cloud","packages":{"apt":["jq"]}}`)
	b := f.create(env.EnvID)
	f.claim("disp")
	chunk := strings.Repeat("x", 1<<20)
	for range 6 {
		if !f.report(contracts.EnvironmentBuildReport{BuildID: b.BuildID, Owner: "disp", Log: chunk}) {
			t.Fatal("report refused")
		}
	}
	got := f.get(env.EnvID, b.BuildID)
	if len(got.LogsText) > buildLogMaxBytes+100 || !strings.HasSuffix(got.LogsText, "it reached its size limit.\n") {
		t.Fatalf("log is %d bytes and ends %q", len(got.LogsText), got.LogsText[len(got.LogsText)-40:])
	}
}

// A session keeps the build it started with: the active one; the running one when it is
// created during a build, which it then waits for; and the failed one when the environment's
// software has never built, so that it is told instead of running without the software.
func TestSessionTakesItsBuildAndWaitsForIt(t *testing.T) {
	ctx := context.Background()
	db, es := openScratchMySQL(t)
	bell := NewLocalDoorbell()
	sl := NewSessionLog(es, SessionLogOptions{Doorbell: bell})
	ag := NewAgentRegistry(db, nil)
	envs := NewEnvironmentStore(db, nil)
	sm := NewSessionMetadataStore(db, es, ag, envs, bell, nil)
	sm.SetHarnessResolver(testHarness)
	builds := NewEnvironmentBuildStore(db, nil)
	wq := NewWorkQueue(db, es, sl, bell, WorkQueueOptions{WorkSecret: []byte("0123456789abcdef0123456789abcdef")})
	if err := ag.PutAgent(ctx, "g1", "ag1", 1, contracts.RawJSON(`{"id":"ag1","version":1,"name":"a1","harness":{"id":"minimax-code","version":"0.2.0-beta.7"},"model":{"id":"default"}}`)); err != nil {
		t.Fatal(err)
	}
	env, err := envs.Create(ctx, "g1", "env", "", "cloud", contracts.RawJSON(`{"type":"cloud","packages":{"npm":["semver"]}}`), contracts.RawJSON(`{"type":"unrestricted"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	session := func() string {
		t.Helper()
		sess, err := sm.CreateSession(ctx, CreateSessionInput{GroupID: "g1", AgentRef: contracts.AgentRef{ID: "ag1"}, EnvironmentID: env.EnvID, ModelAlias: "default"})
		if err != nil {
			t.Fatal(err)
		}
		if wrote, err := sl.Bind(contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: contracts.MainThreadID}, nil).RequestTool(ctx, contracts.NewEvent{
			Type: "agent.tool_use",
			Body: contracts.RawJSON(`{"tool_use_id":"tu_1","name":"bash","tool_name":"bash","input":{"command":"semver 1.2.3"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
		}); err != nil || !wrote {
			t.Fatalf("RequestTool: wrote=%v err=%v", wrote, err)
		}
		return sess.SessionID
	}
	poll := func() *contracts.WorkItem {
		t.Helper()
		item, err := wq.PollScoped(ctx, "disp", 0, 0, 0, contracts.WorkPollScope{})
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	end := func(b *EnvironmentBuildRecord, r contracts.EnvironmentBuildReport) {
		t.Helper()
		r.BuildID, r.Owner, r.Done = b.BuildID, "disp", true
		if held, err := builds.ReportBuild(ctx, r); err != nil || !held {
			t.Fatalf("report: held=%v err=%v", held, err)
		}
	}

	// Created while the first build waits and then runs: the session is held back.
	b1, err := builds.CreateBuild(ctx, "g1", env.EnvID, false)
	if err != nil {
		t.Fatal(err)
	}
	early := session()
	if item := poll(); item != nil {
		t.Fatalf("a session was started while its build waited: %+v", item.Spec)
	}
	if job, err := builds.ClaimBuild(ctx, "disp", contracts.WorkPollScope{}); err != nil || job == nil {
		t.Fatalf("claim: %+v %v", job, err)
	}
	if item := poll(); item != nil {
		t.Fatalf("a session was started while its build ran: %+v", item.Spec)
	}
	end(b1, contracts.EnvironmentBuildReport{FailedStep: "packages.npm", Error: "404 Not Found"})

	// The build failed: the session starts and carries the reason.
	item := poll()
	if item == nil || item.SessionID != early || item.Spec.EnvironmentBuildID != b1.BuildID || item.Spec.EnvironmentBuildStatus != BuildStatusError ||
		item.Spec.EnvironmentBuildReason != "packages.npm: 404 Not Found" || item.Spec.EnvironmentBuildSpec != nil {
		t.Fatalf("work of a session whose build failed = %+v", item)
	}

	// The software has never built, so a new session is given the failed build too.
	late := session()
	if item = poll(); item == nil || item.SessionID != late || item.Spec.EnvironmentBuildID != b1.BuildID || item.Spec.EnvironmentBuildStatus != BuildStatusError {
		t.Fatalf("work of a session created after the only build failed = %+v", item)
	}

	// A build that succeeds becomes the active one, and a session created during the next
	// build waits for that next build.
	time.Sleep(2 * time.Millisecond)
	b2, err := builds.CreateBuild(ctx, "g1", env.EnvID, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := builds.ClaimBuild(ctx, "disp", contracts.WorkPollScope{}); err != nil {
		t.Fatal(err)
	}
	end(b2, contracts.EnvironmentBuildReport{})
	onActive := session()
	time.Sleep(2 * time.Millisecond)
	b3, err := builds.CreateBuild(ctx, "g1", env.EnvID, false)
	if err != nil {
		t.Fatal(err)
	}
	duringB3 := session()

	item = poll()
	if item == nil || item.SessionID != onActive || item.Spec.EnvironmentBuildID != b2.BuildID || item.Spec.EnvironmentBuildStatus != BuildStatusReady ||
		item.Spec.EnvironmentBuildSpec == nil || item.Spec.EnvironmentBuildSpec.Packages.Npm[0] != "semver" || item.Spec.EnvironmentBuildSpec.Force {
		t.Fatalf("work of a session on the active build = %+v", item)
	}
	if again := poll(); again != nil {
		t.Fatalf("the session created during build %s did not wait for it: %+v", b3.BuildID, again.Spec)
	}
	if _, err := builds.ClaimBuild(ctx, "disp", contracts.WorkPollScope{}); err != nil {
		t.Fatal(err)
	}
	end(b3, contracts.EnvironmentBuildReport{})
	if item = poll(); item == nil || item.SessionID != duringB3 || item.Spec.EnvironmentBuildID != b3.BuildID || item.Spec.EnvironmentBuildStatus != BuildStatusReady {
		t.Fatalf("work of the session that waited for build %s = %+v", b3.BuildID, item)
	}
}

// A build is given the environment's resources, and keeps what it found installed. A
// build that found its image already built keeps what the build that made it found.
func TestBuildRecordsWhatItFound(t *testing.T) {
	f := newBuildFixture(t)
	f.builds.SandboxMaxResources = contracts.EnvironmentResources{CPUs: 2, MemoryMiB: 2048}
	env := f.env(`{"type":"cloud","packages":{"npm":["semver"]},"resources":{"cpus":2,"memory_mib":1536},"env":{"REGION":"cn"}}`)
	finish := func(r contracts.EnvironmentBuildReport) *EnvironmentBuildRecord {
		t.Helper()
		b := f.create(env.EnvID)
		if job := f.claim("disp-a"); job == nil || job.Resources == nil || *job.Resources != (contracts.EnvironmentResources{CPUs: 2, MemoryMiB: 1536}) {
			t.Fatalf("claimed job = %+v", job)
		}
		r.BuildID, r.Owner, r.Done = b.BuildID, "disp-a", true
		f.report(r)
		return f.get(env.EnvID, b.BuildID)
	}
	const made = `{"image":"oac-env/x:1","image_id":"sha256:1"}`
	const found = `{"os":"Debian GNU/Linux 12 (bookworm)","packages":[{"manager":"npm","name":"semver","version":"7.6.3"}]}`
	installed := &contracts.EnvironmentInstalled{OS: "Debian GNU/Linux 12 (bookworm)", Packages: []contracts.EnvironmentInstalledPackage{{Manager: "npm", Name: "semver", Version: "7.6.3"}}}

	first := finish(contracts.EnvironmentBuildReport{Provider: "docker", ProviderRef: contracts.RawJSON(made), Installed: installed})
	if string(first.Installed) != found {
		t.Fatalf("found = %s, want %s", first.Installed, found)
	}
	if again := finish(contracts.EnvironmentBuildReport{Provider: "docker", ProviderRef: contracts.RawJSON(made)}); string(again.Installed) != found {
		t.Fatalf("a build of an image already built found %s, want what the first found", again.Installed)
	}
	if other := finish(contracts.EnvironmentBuildReport{Provider: "docker", ProviderRef: contracts.RawJSON(`{"image_id":"sha256:2"}`)}); other.Installed != nil {
		t.Fatalf("a build of another image found %s", other.Installed)
	}
	if failed := finish(contracts.EnvironmentBuildReport{FailedStep: "verify", Error: "Not installed", Installed: installed}); failed.Installed != nil || failed.Status != BuildStatusError {
		t.Fatalf("a failed build = %s found %s", failed.Status, failed.Installed)
	}
	list, err := f.builds.ListBuilds(f.ctx, f.group, env.EnvID, 10)
	if err != nil || len(list) != 4 || string(list[3].Installed) != found {
		t.Fatalf("list = %+v %v", list, err)
	}

	// Where the operator gives a sandbox less than the environment was saved with, the job
	// says why its sandbox must not start, and carries nothing beyond the default.
	f.builds.SandboxMaxResources = contracts.EnvironmentResources{}
	f.create(env.EnvID)
	if job := f.claim("disp-a"); job == nil || job.Resources != nil ||
		job.ResourcesRefused != "the environment's config.resources.cpus is 2, more than the 1 this installation gives a sandbox" {
		t.Fatalf("a job under the default limits = %+v", job)
	}
}
