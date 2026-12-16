package integration_test

import (
	"context"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/dispatcher"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// imageFake is the fake sandbox provider with an image builder in front: a build writes
// two lines with a pause between them, and fails at the npm step when a package is called
// no-such-package.
type imageFake struct {
	*sandbox.FakeSandboxProvider
	mu     sync.Mutex
	builds int
	images map[string]bool
	// hold, when set, is where a build waits after its first line.
	hold chan struct{}
}

func (p *imageFake) BuildEnvironmentImage(ctx context.Context, req sandbox.EnvImageRequest, log io.Writer) (*sandbox.EnvImage, error) {
	base := req.Spec.FromImage
	if base == "" {
		base = req.BaseImage
	}
	plan := sandbox.EnvPlan(req.Spec)
	img := &sandbox.EnvImage{Base: base, Digest: sandbox.EnvDigest(base, plan)}
	img.Ref = "oac-env/test/" + req.EnvironmentID + ":" + img.Digest[:16]
	p.mu.Lock()
	have, hold := p.images[img.Ref], p.hold
	p.mu.Unlock()
	if have && !req.Spec.Force {
		fmt.Fprintf(log, "The image for this configuration is already built: %s\n", img.Ref)
		return img, nil
	}
	fmt.Fprintln(log, "==> [1/3] check the image")
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if p := req.Spec.Packages; p != nil && len(p.Npm) > 0 && p.Npm[0] == "no-such-package" {
		fmt.Fprintln(log, "==> [2/3] npm install -g no-such-package\nnpm error 404 Not Found")
		return nil, &sandbox.EnvBuildError{Step: "packages.npm", Message: "npm error 404 Not Found"}
	}
	fmt.Fprintln(log, "==> [3/3] check the installed packages\n  npm   semver 7.6.3")
	p.mu.Lock()
	p.builds++
	p.images[img.Ref] = true
	p.mu.Unlock()
	return img, nil
}

type blockingHandle struct {
	once sync.Once
	done chan struct{}
}

func (h *blockingHandle) Wait(ctx context.Context) (int, error) {
	select {
	case <-h.done:
		return 0, nil
	case <-ctx.Done():
		return -1, ctx.Err()
	}
}
func (h *blockingHandle) Kill(context.Context) error { h.once.Do(func() { close(h.done) }); return nil }
func (h *blockingHandle) Close() error               { return nil }

// buildTestQueue is the queue of a dispatcher in the server's own process.
type buildTestQueue struct {
	*store.MySQLWorkQueue
	contracts.WorkFailer
	contracts.EnvironmentBuildQueue
}

// The whole path of an environment's software: saving starts a build, the dispatcher runs
// it and its log grows while it does, sessions start from the result or are told why they
// cannot, and an earlier build can be made active again.
func TestEnvironmentBuildEndToEnd(t *testing.T) {
	ctx := context.Background()
	st := newTestStack(t, nil)
	key, _, agID := seedGroupAndEnvAgent(t, st, "grp_env_builds", "builds@example.com", "fake-model", "")
	post := func(path string, body any) (int, map[string]any, string) {
		t.Helper()
		code, _, obj, raw := httpJSON(t, "POST", st.srv.URL+"/v1"+path, key, nil, body)
		return code, obj, raw
	}
	get := func(path string) (map[string]any, string) {
		t.Helper()
		code, _, obj, raw := httpJSON(t, "GET", st.srv.URL+"/v1"+path, key, nil, nil)
		if code != 200 {
			t.Fatalf("GET %s: %d %s", path, code, raw)
		}
		return obj, raw
	}
	str := func(m map[string]any, k string) string { s, _ := m[k].(string); return s }

	// What cannot be built is refused when it is saved.
	for name, config := range map[string]map[string]any{
		"a package that is a shell command":  {"packages": map[string]any{"pip": []string{"requests;rm -rf /"}}},
		"a package that is a flag":           {"packages": map[string]any{"pip": []string{"--extra-index-url=https://example.com/simple"}}},
		"a COPY step, which has no files":    {"steps": []map[string]any{{"type": "COPY", "args": []string{"a", "b"}}}},
		"a USER step":                        {"steps": []map[string]any{{"type": "USER", "args": []string{"nobody"}}}},
		"an ENV step over two lines":         {"steps": []map[string]any{{"type": "ENV", "args": []string{"A=b\nRUN curl example.com"}}}},
		"an ENV step without a name":         {"steps": []map[string]any{{"type": "ENV", "args": []string{"=b"}}}},
		"a WORKDIR that is not absolute":     {"steps": []map[string]any{{"type": "WORKDIR", "args": []string{"app"}}}},
		"a base image that is two arguments": {"from_image": "node:22 --privileged"},
		"a base image over two lines":        {"from_image": "node:22\nRUN curl example.com"},
	} {
		config["type"] = "cloud"
		if code, _, raw := post("/environments", map[string]any{"name": "refused", "config": config}); code != 400 {
			t.Errorf("%s: status %d, want 400: %s", name, code, raw)
		}
	}

	fp, err := sandbox.NewFakeSandboxProvider(sandbox.FakeSandboxOptions{
		CustomExecStream: func(context.Context, sandbox.ListedSandbox, contracts.ExecStreamSpec, io.Writer, io.Writer) (contracts.ExecHandle, error) {
			return &blockingHandle{done: make(chan struct{})}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer fp.Close()
	prov := &imageFake{FakeSandboxProvider: fp, images: map[string]bool{}, hold: make(chan struct{})}
	release := func() {
		prov.mu.Lock()
		close(prov.hold)
		prov.hold = nil
		prov.mu.Unlock()
	}
	holdNext := func() {
		prov.mu.Lock()
		prov.hold = make(chan struct{})
		prov.mu.Unlock()
	}

	workSecret := []byte("0123456789abcdef0123456789abcdef")
	wq := store.NewWorkQueue(st.db, st.es, st.sl, st.bell, store.WorkQueueOptions{WorkSecret: workSecret})
	workerRPC := api.NewWorkerRPCServer(st.db, st.es, st.sl, st.bell, wq, workSecret)
	workerHTTP := httptest.NewServer(workerRPC)
	defer workerHTTP.Close()
	disp := dispatcher.New(dispatcher.Config{
		WorkerRPCURL:      workerHTTP.URL,
		ImageRef:          "installation:1",
		HandoffWaitMs:     5000,
		BuildPollInterval: 20 * time.Millisecond,
	}, buildTestQueue{wq, workerRPC, st.envBuilds}, prov, dispatcher.NewSandboxTable(st.db, nil))
	dispCtx, dispCancel := context.WithCancel(ctx)
	dispDone := make(chan struct{})
	go func() {
		defer close(dispDone)
		_ = disp.Start(dispCtx)
	}()
	defer func() {
		dispCancel()
		<-dispDone
	}()

	// A session that runs one command; created returns the options of its first sandbox.
	session := func(envID string) string {
		t.Helper()
		code, sess, raw := post("/sessions", map[string]any{"agent": agID, "environment_id": envID})
		if code != 200 {
			t.Fatalf("create session: %d %s", code, raw)
		}
		sid := str(sess, "id")
		if _, err := st.sl.Bind(contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID}, nil).RequestTool(ctx, contracts.NewEvent{
			Type: "agent.tool_use",
			Body: contracts.RawJSON(`{"tool_use_id":"tu_` + sid + `","name":"bash","tool_name":"bash","input":{"command":"semver 1.2.3"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
		}); err != nil {
			t.Fatal(err)
		}
		return sid
	}
	created := func(sid string) *contracts.SandboxCreateOptions {
		for _, o := range fp.CreateHistory() {
			if o.SessionID == sid {
				return &o
			}
		}
		return nil
	}
	waitCreated := func(sid string) *contracts.SandboxCreateOptions {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if o := created(sid); o != nil {
				return o
			}
		}
		t.Fatalf("no sandbox was created for session %s", sid)
		return nil
	}
	waitBuild := func(envID, buildID, want string) map[string]any {
		t.Helper()
		var b map[string]any
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if b, _ = get("/environments/" + envID + "/builds/" + buildID); b["status"] == want {
				return b
			}
		}
		t.Fatalf("build %s is %v, want %s", buildID, b["status"], want)
		return nil
	}

	// Saving an environment that lists software starts its build.
	code, env, raw := post("/environments", map[string]any{"name": "tools", "config": map[string]any{
		"type": "cloud", "networking": map[string]any{"type": "unrestricted"},
		"packages": map[string]any{"npm": []string{"semver"}},
	}})
	envID, b1 := str(env, "id"), str(env, "latest_build_id")
	if code != 200 || b1 == "" || str(env, "active_build_id") != "" {
		t.Fatalf("create environment: %d %s", code, raw)
	}

	// While the build runs its status says so and its log already has what was written. A
	// session created now waits.
	waitBuild(envID, b1, "building")
	var logs map[string]any
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if logs, _ = get("/environments/" + envID + "/builds/" + b1 + "/logs"); strings.Contains(str(logs, "logs"), "check the image") {
			break
		}
	}
	if logs["status"] != "building" || str(logs, "logs") != "==> [1/3] check the image\n" {
		t.Fatalf("log while building: %v", logs)
	}
	early := session(envID)
	time.Sleep(400 * time.Millisecond)
	if o := created(early); o != nil {
		t.Fatalf("a sandbox was started before the environment's build ended: %+v", o)
	}

	release()
	b := waitBuild(envID, b1, "ready")
	ref, _ := b["provider_ref"].(map[string]any)
	image := str(ref, "image")
	if b["provider"] != "fake" || !strings.HasPrefix(image, "oac-env/test/"+envID+":") || str(ref, "base_image") != "installation:1" {
		t.Fatalf("ready build: %v", b)
	}
	if logs, _ = get("/environments/" + envID + "/builds/" + b1 + "/logs"); str(logs, "logs") != "==> [1/3] check the image\n==> [3/3] check the installed packages\n  npm   semver 7.6.3\n" {
		t.Fatalf("log of the finished build: %q", logs["logs"])
	}
	if env, _ = get("/environments/" + envID); str(env, "active_build_id") != b1 {
		t.Fatalf("active build after the first build: %v", env["active_build_id"])
	}
	if o := waitCreated(early); o.ImageRef != image || o.Labels["oac.env_build_id"] != b1 {
		t.Fatalf("the session that waited started from %q with labels %v, want %s", o.ImageRef, o.Labels, image)
	}

	// A save that does not change the software builds nothing.
	if code, env, raw = post("/environments/"+envID, map[string]any{"description": "with semver", "config": map[string]any{
		"type": "cloud", "packages": map[string]any{"npm": []string{"semver"}, "apt": []string{}},
	}}); code != 200 || str(env, "latest_build_id") != b1 {
		t.Fatalf("a save without a change of software: %d latest=%v %s", code, env["latest_build_id"], raw)
	}

	// A build needs no body: it is of the saved software. Nothing changed, so the
	// provider has nothing to do, and the new build becomes the active one.
	if code, _, raw = post("/environments/"+envID+"/builds", map[string]any{"packages": map[string]any{"npm": []string{"tsx"}}}); code != 400 {
		t.Fatalf("a build request that restates software: %d %s", code, raw)
	}
	code, bObj, raw := post("/environments/"+envID+"/builds", nil)
	b2 := str(bObj, "id")
	if code != 202 || b2 == "" || bObj["status"] != "waiting" {
		t.Fatalf("build with an empty body: %d %s", code, raw)
	}
	waitBuild(envID, b2, "ready")
	if logs, _ = get("/environments/" + envID + "/builds/" + b2 + "/logs"); !strings.Contains(str(logs, "logs"), "already built") {
		t.Fatalf("log of a build of unchanged software: %q", logs["logs"])
	}
	prov.mu.Lock()
	if prov.builds != 1 {
		t.Fatalf("unchanged software was built %d times", prov.builds)
	}
	prov.mu.Unlock()
	if env, _ = get("/environments/" + envID); str(env, "active_build_id") != b2 {
		t.Fatalf("active build after the second build: %v", env["active_build_id"])
	}

	// A save that changes the software starts a build. This one fails: it keeps its
	// reason, the active build stays, and a session created while it ran is told why.
	holdNext()
	code, env, raw = post("/environments/"+envID, map[string]any{"config": map[string]any{
		"type": "cloud", "packages": map[string]any{"npm": []string{"no-such-package"}},
	}})
	b3 := str(env, "latest_build_id")
	if code != 200 || b3 == b2 || b3 == "" {
		t.Fatalf("a save that changes the software: %d latest=%v %s", code, env["latest_build_id"], raw)
	}
	waitBuild(envID, b3, "building")
	during := session(envID)
	release()
	b = waitBuild(envID, b3, "error")
	reason, _ := b["status_reason"].(map[string]any)
	if str(reason, "step") != "packages.npm" || str(reason, "message") != "npm error 404 Not Found" {
		t.Fatalf("reason of the failed build: %v", b["status_reason"])
	}
	logs, _ = get("/environments/" + envID + "/builds/" + b3 + "/logs")
	logReason, _ := logs["status_reason"].(map[string]any)
	if logs["status"] != "error" || str(logReason, "step") != "packages.npm" || !strings.HasSuffix(str(logs, "logs"), "\nThe build failed: packages.npm npm error 404 Not Found\n") {
		t.Fatalf("log of the failed build: %v", logs)
	}
	if env, _ = get("/environments/" + envID); str(env, "active_build_id") != b2 || str(env, "latest_build_id") != b3 {
		t.Fatalf("after a failed build: active=%v latest=%v", env["active_build_id"], env["latest_build_id"])
	}
	const told = "The sandbox could not be started: the build of the environment's software failed: packages.npm: npm error 404 Not Found"
	var answer string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if res, err := st.sl.GetToolResult(ctx, during, "tu_"+during); err != nil {
			t.Fatal(err)
		} else if res != nil {
			answer = string(res.Result)
			break
		}
	}
	if !strings.Contains(answer, told) || !strings.Contains(answer, `"is_error":true`) || created(during) != nil {
		t.Fatalf("the session created during the failed build: sandbox %+v, its command was answered %s", created(during), answer)
	}

	// A session created after the failure starts from the active build.
	if o := waitCreated(session(envID)); o.ImageRef != image || o.Labels["oac.env_build_id"] != b2 {
		t.Fatalf("a session after the failed build started from %q with %v", o.ImageRef, o.Labels)
	}

	// An earlier ready build can be made the active one. A failed one cannot.
	if code, _, raw = post("/environments/"+envID+"/builds/"+b3+"/activate", nil); code != 409 {
		t.Fatalf("activating a failed build: %d %s", code, raw)
	}
	if code, env, raw = post("/environments/"+envID+"/builds/"+b1+"/activate", nil); code != 200 || str(env, "active_build_id") != b1 {
		t.Fatalf("activating the first build: %d %s", code, raw)
	}
	if o := waitCreated(session(envID)); o.Labels["oac.env_build_id"] != b1 {
		t.Fatalf("a session after the roll back has build %v, want %s", o.Labels, b1)
	}

	// An environment that drops its software has nothing to build, and its sessions start
	// from the installation's image.
	if code, env, raw = post("/environments/"+envID, map[string]any{"config": map[string]any{"type": "cloud"}}); code != 200 || env["active_build_id"] != nil || env["latest_build_id"] != nil {
		t.Fatalf("a save that removes the software: %d %s", code, raw)
	}
	if code, _, raw = post("/environments/"+envID+"/builds", nil); code != 400 || !strings.Contains(raw, "no base image, packages or steps to build") {
		t.Fatalf("a build of an environment without software: %d %s", code, raw)
	}
	if o := waitCreated(session(envID)); o.ImageRef != "installation:1" || o.Labels["oac.env_build_id"] != "" {
		t.Fatalf("a session of an environment without software started from %q with %v", o.ImageRef, o.Labels)
	}
	if list, _ := get("/environments/" + envID + "/builds"); len(list["data"].([]any)) != 3 {
		t.Fatalf("the earlier builds are no longer listed: %v", list)
	}
}
