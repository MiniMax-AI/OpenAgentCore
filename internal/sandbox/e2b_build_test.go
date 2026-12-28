package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// fakeE2BTemplate is one template of the fake service, with its one build.
type fakeE2BTemplate struct {
	id, name, status, reason string
	cpu, mem                 int
	from, image              string
	steps                    []e2bBuildStep
}

// templateRoutes imitates the service's template builds: a template is asked for by name,
// then its build is started from another template with steps, and asked how it went.
// Handlers run with f.mu held.
func (f *fakeE2B) templateRoutes(api func(string, func(http.ResponseWriter, *http.Request))) {
	byName := func(name string) *fakeE2BTemplate {
		for _, t := range f.templates {
			if t.name == name {
				return t
			}
		}
		return nil
	}
	reply := func(w http.ResponseWriter, status int, v any) {
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	}
	api("GET /templates/aliases/{name}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("name") == "base" {
			fakeE2BError(w, http.StatusForbidden, "You don't have access to this template alias")
			return
		}
		if t := byName(r.PathValue("name")); t != nil {
			reply(w, http.StatusOK, map[string]any{"templateID": t.id, "public": false})
			return
		}
		fakeE2BError(w, http.StatusNotFound, "template alias not found")
	})
	api("GET /templates/{tid}", func(w http.ResponseWriter, r *http.Request) {
		t := f.templates[r.PathValue("tid")]
		if t == nil {
			fakeE2BError(w, http.StatusNotFound, "template not found")
			return
		}
		reply(w, http.StatusOK, map[string]any{"templateID": t.id, "names": []string{t.name}, "builds": []map[string]any{
			{"buildID": t.id, "status": t.status, "cpuCount": t.cpu, "memoryMB": t.mem},
		}})
	})
	api("POST /v3/templates", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Name     string `json:"name"`
			CPUCount int    `json:"cpuCount"`
			MemoryMB int    `json:"memoryMB"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		t := byName(body.Name)
		if t == nil || t.status == "error" {
			// A name whose build failed is given a new template.
			if t != nil {
				delete(f.templates, t.id)
			}
			t = &fakeE2BTemplate{id: fmt.Sprintf("made%d", len(f.calls)), name: body.Name, status: "waiting", cpu: body.CPUCount, mem: body.MemoryMB}
			f.templates[t.id] = t
		}
		reply(w, http.StatusAccepted, map[string]any{"templateID": t.id, "buildID": t.id, "names": []string{t.name}})
	})
	api("POST /v2/templates/{tid}/builds/{bid}", func(w http.ResponseWriter, r *http.Request) {
		t := f.templates[r.PathValue("tid")]
		if t == nil || r.PathValue("bid") != t.id || t.status != "waiting" {
			fakeE2BError(w, http.StatusBadRequest, "template build is missing or is not waiting")
			return
		}
		var body struct {
			FromTemplate string         `json:"fromTemplate"`
			FromImage    string         `json:"fromImage"`
			Steps        []e2bBuildStep `json:"steps"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		t.from, t.image, t.steps, t.status = body.FromTemplate, body.FromImage, body.Steps, "building"
		base := byName(body.FromTemplate)
		if base == nil {
			base = f.templates[body.FromTemplate]
		}
		if known := body.FromImage != "" || body.FromTemplate == "base"; !known && (base == nil || base.cpu != t.cpu || base.mem != t.mem) {
			t.status, t.reason = "error", "snapshot-based build cannot change CPU or memory because it resumes from a committed snapshot"
		}
		w.WriteHeader(http.StatusAccepted)
	})
	api("GET /templates/{tid}/builds/{bid}/status", func(w http.ResponseWriter, r *http.Request) {
		t := f.templates[r.PathValue("tid")]
		if t == nil || r.PathValue("bid") != t.id {
			fakeE2BError(w, http.StatusNotFound, "build not found")
			return
		}
		if t.status == "building" {
			t.status = "ready"
			if f.buildFails != "" {
				t.status, t.reason = "error", f.buildFails
			}
		}
		st := map[string]any{"templateID": t.id, "buildID": t.id, "status": t.status, "logs": []string{}}
		if t.reason != "" {
			st["reason"] = map[string]any{"message": t.reason}
		}
		if offset, _ := strconv.Atoi(r.URL.Query().Get("logsOffset")); t.status == "error" && offset < len(f.buildLog) {
			st["logEntries"] = []map[string]any{{"level": "info", "message": f.buildLog[offset]}}
		}
		reply(w, http.StatusOK, st)
	})
	api("GET /templates", func(w http.ResponseWriter, _ *http.Request) {
		out := []map[string]any{}
		for _, t := range f.templates {
			out = append(out, map[string]any{"templateID": t.id, "names": []string{t.name}})
		}
		reply(w, http.StatusOK, out)
	})
	api("DELETE /templates/{tid}", func(w http.ResponseWriter, r *http.Request) {
		delete(f.templates, r.PathValue("tid"))
		w.WriteHeader(http.StatusNoContent)
	})
}

func testTemplateE2B(t *testing.T) (*E2BProvider, *fakeE2B) {
	t.Helper()
	p, f := newTestE2B(t, E2BConfig{Scope: "s1"})
	f.mu.Lock()
	f.templates["tpl-id"] = &fakeE2BTemplate{id: "tpl-id", name: "tpl", status: "ready", cpu: 2, mem: 4096}
	f.mu.Unlock()
	return p, f
}

var semverEnv = contracts.EnvironmentBuildSpec{
	Packages: &contracts.EnvironmentPackagesSpec{Npm: []string{"semver"}},
	Steps:    []contracts.EnvironmentBuildStepSpec{{Type: "ENV", Args: []string{"TOOL_HOME=/opt/tool"}}},
}

// An environment build is a template of the environment's own, made by the service from
// the installation's template, at its size, with the plan's script as its step. The script
// marks the template as having the software, so a sandbox started from it installs
// nothing. What the build found is read in a sandbox of the new template, which is then
// removed. A sandbox start finds the template by what it installs; a second build of the
// same software makes none.
func TestE2BBuildsAnEnvironmentIntoATemplate(t *testing.T) {
	p, f := testTemplateE2B(t)
	plan := EnvPlan(semverEnv)
	f.run = func(proc *fakeE2BProc) int {
		fmt.Fprint(proc.Stdout, "==> [4/4] check the installed packages\n  npm   semver 7.6.3\nOperating system: Debian GNU/Linux 12 (bookworm)\n")
		return 0
	}
	req := EnvImageRequest{EnvironmentID: "env_1", BuildID: "envb_1", BaseImage: "tpl", Spec: semverEnv}
	if ref, err := p.FindEnvironmentImage(context.Background(), req); err != nil || ref != "" {
		t.Fatalf("before the build, FindEnvironmentImage = %q, %v", ref, err)
	}
	var log bytes.Buffer
	img, err := p.BuildEnvironmentImage(context.Background(), req, &log)
	if err != nil {
		t.Fatalf("BuildEnvironmentImage: %v\n%s", err, log.String())
	}

	digest := EnvDigest("tpl", plan)
	f.mu.Lock()
	built := f.templates[img.Ref]
	f.mu.Unlock()
	if built == nil || built.name != "oac-env-s1_env-1-"+digest[:16] || built.from != "tpl" || built.status != "ready" {
		t.Fatalf("template = %+v (image %+v)", built, img)
	}
	if want := "/bin/sh -c " + shellQuote(EnvScript(plan, digest)) + " 1>&2"; len(built.steps) != 1 || built.steps[0].Type != "RUN" || !slices.Equal(built.steps[0].Args, []string{want, "root"}) {
		t.Fatalf("steps = %+v\nwant one RUN of the plan's script as root, marked with its digest", built.steps)
	}
	if img.Base != "tpl" || img.Digest != digest {
		t.Fatalf("image = %+v", img)
	}
	f.mu.Lock()
	checked := len(f.created) == 1 && f.created[0].TemplateID == img.Ref && len(f.boxes) == 0
	f.mu.Unlock()
	if !checked {
		t.Fatalf("the check sandbox: created %+v, left %d", f.created, len(f.boxes))
	}
	found := NewEnvFound(plan)
	_, _ = found.Write(log.Bytes())
	if got := found.Installed(); got == nil || got.OS != "Debian GNU/Linux 12 (bookworm)" || len(got.Packages) != 1 || got.Packages[0].Version != "7.6.3" {
		t.Fatalf("found %+v in log %q", got, log.String())
	}

	if ref, err := p.FindEnvironmentImage(context.Background(), EnvImageRequest{EnvironmentID: "env_1", BaseImage: "tpl", Spec: semverEnv}); err != nil || ref != img.Ref {
		t.Fatalf("FindEnvironmentImage = %q, %v; want %q", ref, err, img.Ref)
	}
	before := f.count("POST /v3/templates")
	if again, err := p.BuildEnvironmentImage(context.Background(), req, &log); err != nil || again.Ref != img.Ref || f.count("POST /v3/templates") != before {
		t.Fatalf("a second build: %+v, %v, %d template requests", again, err, f.count("POST /v3/templates")-before)
	}
	// Force builds it again.
	forced := req
	forced.Spec.Force = true
	if again, err := p.BuildEnvironmentImage(context.Background(), forced, &log); err != nil || again.Ref == img.Ref || f.count("DELETE /templates/"+img.Ref) != 1 {
		t.Fatalf("a forced build: %+v, %v", again, err)
	}
}

// A step that fails names itself with the end of its output, as the service reports it,
// and the failed template is removed. A failure before the steps is the base's.
func TestE2BTemplateBuildFailure(t *testing.T) {
	p, f := testTemplateE2B(t)
	f.buildFails = "build step failed: command exited with status 1; stderr: ==> [1/4] check the image\nNode.js 22.1.0\n==> [2/4] npm install -g semver\nnpm error 404 Not Found"
	req := EnvImageRequest{EnvironmentID: "env_1", BuildID: "envb_1", BaseImage: "tpl", Spec: semverEnv}
	var log bytes.Buffer
	_, err := p.BuildEnvironmentImage(context.Background(), req, &log)
	var be *EnvBuildError
	if !errors.As(err, &be) || be.Step != "packages.npm" || be.Message != "npm error 404 Not Found" {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(log.String(), "npm error 404 Not Found\n") || len(f.templates) != 1 || f.count("POST /sandboxes") != 0 {
		t.Fatalf("log %q, templates %d", log.String(), len(f.templates))
	}

	// E2B itself gives the output in the build's log only.
	f.buildFails = "failed to run command: exit status 100"
	f.buildLog = []string{"FROM TEMPLATE tpl", "[builder 1/1] [stderr]: ==> [2/4] npm install -g semver", "[builder 1/1] [stderr]: npm error 404 Not Found"}
	if _, err = p.BuildEnvironmentImage(context.Background(), req, &log); !errors.As(err, &be) || be.Step != "packages.npm" || be.Message != "npm error 404 Not Found" {
		t.Fatalf("err = %v", err)
	}

	f.buildFails, f.buildLog = "the build node is gone", nil
	if _, err = p.BuildEnvironmentImage(context.Background(), req, &log); !errors.As(err, &be) || be.Step != "base" || be.Message != "the build node is gone" {
		t.Fatalf("err = %v", err)
	}

	// An environment that names an image of its own is refused before anything is built.
	withImage := req
	withImage.Spec.FromImage = "python:3.12"
	if _, err = p.BuildEnvironmentImage(context.Background(), withImage, &log); !errors.As(err, &be) || be.Step != "base" || !strings.Contains(be.Message, "does not start from an image named by the environment") {
		t.Fatalf("err = %v", err)
	}
}

// Without a template of the account to start from, the sandboxes and the environments of a
// deployment share one that is made of its image, once.
func TestE2BMakesATemplateOfTheImage(t *testing.T) {
	ctx := context.Background()
	p, f := newTestE2B(t, E2BConfig{Scope: "s1", Image: "example/core:1"})
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := p.Create(ctx, e2bOpts(fmt.Sprintf("sess_%d", i), 1)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	own, _ := p.own.Load().(string)
	if tpl := f.templates[own]; f.count("POST /v3/templates") != 1 || tpl == nil || tpl.image != "example/core:1" || !strings.HasPrefix(tpl.name, p.envTemplatePrefix()) {
		t.Fatalf("templates = %+v after %d requests", f.templates, f.count("POST /v3/templates"))
	}
	for _, c := range f.created {
		if c.TemplateID != own {
			t.Fatalf("a sandbox started from %q, want %q", c.TemplateID, own)
		}
	}
	img, err := p.BuildEnvironmentImage(ctx, EnvImageRequest{EnvironmentID: "env_1", Spec: semverEnv}, io.Discard)
	if err != nil || f.templates[img.Ref].from != own || img.Base != "example/core:1" {
		t.Fatalf("the environment's template: %+v, %v", img, err)
	}

	// Another process finds the template. One that was asked for and never built is built.
	next := newTestE2BOn(t, E2BConfig{Scope: "s1", Image: "example/core:1"}, p.cfg.APIURL)
	if id, err := next.defaultTemplate(ctx); err != nil || id != own {
		t.Fatalf("another process starts from %q, %v; want %q", id, err, own)
	}
	f.mu.Lock()
	f.templates[own].status = "waiting"
	f.mu.Unlock()
	next = newTestE2BOn(t, E2BConfig{Scope: "s1", Image: "example/core:1"}, p.cfg.APIURL)
	if id, err := next.defaultTemplate(ctx); err != nil || f.templates[id].status != "ready" {
		t.Fatalf("an unbuilt template: %q, %v", id, err)
	}

	// A template deleted in the account costs one start.
	f.mu.Lock()
	delete(f.templates, own)
	f.mu.Unlock()
	if _, err := p.Create(ctx, e2bOpts("sess_new", 1)); e2bStatus(err) != http.StatusNotFound {
		t.Fatalf("err = %v, want the service's 404", err)
	}
	if _, err := p.Create(ctx, e2bOpts("sess_new", 1)); err != nil {
		t.Fatal(err)
	}

	bad, bf := newTestE2B(t, E2BConfig{Scope: "s1", Image: "example/private:1"})
	bf.buildFails = "cannot pull"
	if _, err := bad.Create(ctx, e2bOpts("sess_a", 1)); err == nil || !strings.Contains(err.Error(), "example/private:1: cannot pull") {
		t.Fatalf("err = %v, want why there is no template", err)
	}
}

// An environment can be built from a template of another team, which the service does not
// describe.
func TestE2BBuildsFromATemplateItCannotSee(t *testing.T) {
	p, f := newTestE2B(t, E2BConfig{Template: "base"})
	img, err := p.BuildEnvironmentImage(context.Background(), EnvImageRequest{EnvironmentID: "env_1", BaseImage: "base", Spec: semverEnv}, io.Discard)
	if err != nil || f.templates[img.Ref].from != "base" {
		t.Fatalf("%+v, %v", img, err)
	}
}

// A sandbox starts from the template it is given, and from the installation's otherwise.
func TestE2BCreateStartsFromTheTemplateItIsGiven(t *testing.T) {
	p, f := newTestE2B(t, E2BConfig{})
	opts := e2bOpts("sess_a", 1)
	opts.ImageRef = "tpl-env-1"
	if _, err := p.Create(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Create(context.Background(), e2bOpts("sess_b", 1)); err != nil {
		t.Fatal(err)
	}
	if f.created[0].TemplateID != "tpl-env-1" || f.created[1].TemplateID != "tpl" {
		t.Fatalf("templates = %q, %q", f.created[0].TemplateID, f.created[1].TemplateID)
	}
}

// TestE2BRealEnvironmentTemplate builds an environment into a template on the real service,
// starts a sandbox from it, and removes both. It only runs against the real E2B API.
func TestE2BRealEnvironmentTemplate(t *testing.T) {
	sid := fmt.Sprintf("e2btest%d", time.Now().UnixNano())
	p := newRealE2B(t, E2BConfig{Scope: sid})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	req := EnvImageRequest{EnvironmentID: "env_1", BuildID: "envb_1", BaseImage: p.cfg.Template, Spec: semverEnv}
	var log bytes.Buffer
	img, err := p.BuildEnvironmentImage(ctx, req, &log)
	if img != nil {
		t.Cleanup(func() { _ = p.deleteTemplate(context.Background(), img.Ref) })
	}
	if err != nil {
		t.Fatalf("BuildEnvironmentImage: %v\n%s", err, log.String())
	}
	t.Logf("build log:\n%s", log.String())
	found := NewEnvFound(EnvPlan(semverEnv))
	_, _ = found.Write(log.Bytes())
	if got := found.Installed(); got == nil || got.OS == "" || len(got.Packages) != 1 {
		t.Fatalf("found %+v", got)
	}
	if ref, err := p.FindEnvironmentImage(ctx, req); err != nil || ref != img.Ref {
		t.Fatalf("FindEnvironmentImage = %q, %v; want %q", ref, err, img.Ref)
	}

	opts := e2bOpts(sid, 1)
	opts.ImageRef = img.Ref
	t.Cleanup(func() { _ = p.RemoveVolume(context.Background(), opts.VolumeName) })
	inst, err := p.Create(ctx, opts)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	digest := EnvDigest(p.cfg.Template, EnvPlan(semverEnv))
	if out, _, code := runRealE2B(t, p, inst.InstanceRef, "", "-c", "semver 1.2.3 && cat "+envInstalledMark); code != 0 || out != "1.2.3\n"+digest {
		t.Fatalf("in a sandbox of the template: %q, exit %d", out, code)
	}
}

// Purge removes the templates of the installation's environments with its sandboxes, and
// leaves every other template alone.
func TestE2BPurgeRemovesTheEnvironmentTemplates(t *testing.T) {
	p, f := testTemplateE2B(t)
	img, err := p.BuildEnvironmentImage(context.Background(), EnvImageRequest{EnvironmentID: "env_1", BuildID: "envb_1", BaseImage: "tpl", Spec: semverEnv}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.templates["other"] = &fakeE2BTemplate{id: "other", name: "oac-env-s2_env-1-0123456789abcdef", status: "ready"}
	f.templates["longer"] = &fakeE2BTemplate{id: "longer", name: "oac-env-s1-eu_env-1-0123456789abcdef", status: "ready"}
	f.mu.Unlock()
	if _, err := p.Purge(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.templates[img.Ref] != nil || f.templates["tpl-id"] == nil || f.templates["other"] == nil || f.templates["longer"] == nil {
		t.Fatalf("templates after Purge: %v", f.templates)
	}
}

// TestE2BRealImportedSandboxGetsTheBuildOnResume is a sandbox that `oac migrate import`
// made from the installation's template, holding a session's files and paused. Its session
// resumes it, not the environment's template, and the installation then puts the software
// in, once, with the files kept. It only runs against the real E2B API.
func TestE2BRealImportedSandboxGetsTheBuildOnResume(t *testing.T) {
	sid := fmt.Sprintf("e2btest%d", time.Now().UnixNano())
	p := newRealE2B(t, E2BConfig{Scope: sid})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	req := EnvImageRequest{EnvironmentID: "env_1", BuildID: "envb_1", BaseImage: p.cfg.Template, Spec: semverEnv}
	img, err := p.BuildEnvironmentImage(ctx, req, io.Discard)
	if img != nil {
		t.Cleanup(func() { _ = p.deleteTemplate(context.Background(), img.Ref) })
	}
	if err != nil {
		t.Fatalf("BuildEnvironmentImage: %v", err)
	}

	var files bytes.Buffer
	tw := tar.NewWriter(&files)
	_ = tw.WriteHeader(&tar.Header{Name: "notes.md", Typeflag: tar.TypeReg, Mode: 0o644, Size: 6})
	_, _ = tw.Write([]byte("notes\n"))
	_ = tw.Close()
	opts := e2bOpts(sid, 1)
	t.Cleanup(func() { _ = p.RemoveVolume(context.Background(), opts.VolumeName) })
	if _, _, err := p.WriteWorkspace(ctx, contracts.SandboxCreateOptions{SessionID: sid}, &files); err != nil {
		t.Fatalf("WriteWorkspace: %v", err)
	}

	opts.ImageRef = img.Ref
	plan := EnvPlan(semverEnv)
	script := EnvScript(plan, EnvDigest(p.cfg.Template, plan))
	for i, want := range []string{"==> [1/4]", "already installed"} {
		inst, err := p.Create(ctx, opts)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		if out, _, code := runRealE2B(t, p, inst.InstanceRef, "", "-c", script); code != 0 || !strings.Contains(out, want) {
			t.Fatalf("start %d: the installation printed %q, exit %d; want %q", i+1, out, code, want)
		}
		if out, _, code := runRealE2B(t, p, inst.InstanceRef, "", "-c", "semver 1.2.3 && sha256sum /workspace/notes.md"); code != 0 || out != "1.2.3\n444e0fffbd825e9610ff5b199485707a0c895339ae80c15cc8a8aee41b106fda  /workspace/notes.md\n" {
			t.Fatalf("start %d: %q, exit %d", i+1, out, code)
		}
		if err := p.Stop(ctx, inst.InstanceRef); err != nil {
			t.Fatal(err)
		}
	}
}
