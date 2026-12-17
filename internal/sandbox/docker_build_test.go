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
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// buildEngine imitates the Engine's build and image endpoints.
type buildEngine struct {
	mu     sync.Mutex
	images map[string]string // ref -> image ID
	builds []buildCall
	// reply writes the build stream; nil builds every instruction without output.
	reply func(w io.Writer, dockerfile string)
}

type buildCall struct {
	tag, dockerfile string
	labels          map[string]string
	nocache         bool
}

func streamLine(w io.Writer, s string) {
	b, _ := json.Marshal(map[string]string{"stream": s})
	_, _ = w.Write(append(b, '\n'))
}

// stderrChunk is what the classic builder sends for something a command wrote to stderr:
// one message, coloured red, with the colour switched off after the text's own line end.
func stderrChunk(text string) string { return "\x1b[91m" + text + "\x1b[0m" }

// streamSteps writes what the classic builder writes for each instruction: its header,
// then the messages in output[n] for instruction n, or a cache hit for the instructions
// in cached. The instruction failAt, when not 0, ends the build after its output with
// failure, the way the Engine reports a command that exits non-zero or an image it cannot
// get.
func streamSteps(w io.Writer, dockerfile string, output map[int][]string, cached map[int]bool, failAt int, failure string) {
	lines := strings.Split(strings.TrimSpace(dockerfile), "\n")
	for i, l := range lines {
		n := i + 1
		streamLine(w, fmt.Sprintf("Step %d/%d : %s", n, len(lines), l))
		streamLine(w, "\n")
		run := strings.HasPrefix(l, "RUN")
		switch {
		case cached[n]:
			streamLine(w, " ---> Using cache\n")
		case run:
			streamLine(w, " ---> Running in 0123456789ab\n")
			for _, msg := range output[n] {
				streamLine(w, msg)
			}
			streamLine(w, " ---> Removed intermediate container 0123456789ab\n")
		}
		if n == failAt {
			detail := map[string]any{"message": failure}
			if run {
				detail["code"] = 1
			}
			b, _ := json.Marshal(map[string]any{"errorDetail": detail, "error": failure})
			_, _ = w.Write(append(b, '\n'))
			return
		}
		streamLine(w, " ---> ba5eba11\n")
	}
}

func (e *buildEngine) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /images/{name...}", func(w http.ResponseWriter, r *http.Request) {
		ref := strings.TrimSuffix(r.PathValue("name"), "/json")
		e.mu.Lock()
		id, ok := e.images[ref]
		e.mu.Unlock()
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such image"}`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": id})
	})
	mux.HandleFunc("POST /build", func(w http.ResponseWriter, r *http.Request) {
		call := buildCall{tag: r.URL.Query().Get("t"), nocache: r.URL.Query().Get("nocache") == "1"}
		_ = json.Unmarshal([]byte(r.URL.Query().Get("labels")), &call.labels)
		tr := tar.NewReader(r.Body)
		for {
			hdr, err := tr.Next()
			if err != nil {
				break
			}
			if data, _ := io.ReadAll(tr); hdr.Name == "Dockerfile" {
				call.dockerfile = string(data)
			}
		}
		var out bytes.Buffer
		if e.reply != nil {
			e.reply(&out, call.dockerfile)
		} else {
			streamSteps(&out, call.dockerfile, nil, nil, 0, "")
		}
		e.mu.Lock()
		e.builds = append(e.builds, call)
		if !strings.Contains(out.String(), `"error"`) {
			if e.images == nil {
				e.images = map[string]string{}
			}
			e.images[call.tag] = fmt.Sprintf("sha256:%04d", len(e.builds))
		}
		e.mu.Unlock()
		_, _ = w.Write(out.Bytes())
	})
	return mux
}

var semverSpec = contracts.EnvironmentBuildSpec{
	Packages: &contracts.EnvironmentPackagesSpec{Apt: []string{"jq"}, Npm: []string{"semver"}},
	Steps:    []contracts.EnvironmentBuildStepSpec{{Type: "ENV", Args: []string{"A=b"}}, {Type: "RUN", Args: []string{"echo done"}}},
}

// A build sends a Dockerfile of the environment's software to the Engine, tags the image by
// environment and by what is installed, labels it as this installation's, and writes a log
// with one marker per step and what the step printed.
func TestDockerBuildsAnEnvironmentImage(t *testing.T) {
	eng := &buildEngine{}
	eng.reply = func(w io.Writer, dockerfile string) {
		_, _ = w.Write([]byte(`{"status":"Pulling from library/node","id":"22"}` + "\n" + `{"status":"Downloading","progressDetail":{"current":1,"total":2},"id":"aaa"}` + "\n" +
			`{"status":"Digest: sha256:bb1b"}` + "\n" + `{"status":"Status: Downloaded newer image for node:22"}` + "\n"))
		// As a real daemon sent it: stderr in red, dpkg redrawing its progress line, and
		// the first instructions already cached from another environment's build.
		streamSteps(w, dockerfile, map[int][]string{
			5: {"Node.js 22.11.0\n"},
			6: {"Get:1 http://deb.debian.org/debian bookworm InRelease\n",
				stderrChunk("debconf: delaying package configuration, since apt-utils is not installed\n"),
				"Fetched 13.4 MB in 0s (119 MB/s)\n",
				"(Reading database ... \r(Reading database ... 5%\r(Reading database ... 100%\r(Reading database ... 6096 files and directories currently installed.)\r\n",
				"Setting up jq (1.6-2.1) ...\r\n"},
			10: {"  apt   jq 1.6-2.1\n  npm   semver 7.6.3\n"},
			11: {"Operating system: Debian GNU/Linux 12 (bookworm)\n"},
		}, map[int]bool{2: true, 3: true, 4: true, 7: true}, 0, "")
		_, _ = w.Write([]byte(`{"aux":{"ID":"sha256:feed"}}` + "\n"))
		streamLine(w, "Successfully built feed\n")
		streamLine(w, "Successfully tagged x\n")
	}
	p := newTestDocker(t, DockerConfig{DefaultImage: "installation:1", Scope: "oac-core"}, eng.handler())

	var log bytes.Buffer
	img, err := p.BuildEnvironmentImage(context.Background(), EnvImageRequest{EnvironmentID: "env_A1", BuildID: "envb_9", BaseImage: "node:22", Spec: semverSpec}, &log)
	if err != nil {
		t.Fatalf("build: %v\n%s", err, log.String())
	}
	if len(eng.builds) != 1 {
		t.Fatalf("%d builds, want 1", len(eng.builds))
	}
	call := eng.builds[0]
	digest := EnvDigest("node:22", EnvPlan(semverSpec))
	if want := "oac-env/oac-core/env-a1:" + digest[:16]; img.Ref != want || call.tag != want || img.ID != "sha256:0001" || img.Base != "node:22" || img.Digest != digest {
		t.Fatalf("image = %+v, tag sent = %s, want %s", img, call.tag, want)
	}
	if want := map[string]string{"oac.env_id": "env_A1", "oac.env_digest": digest}; fmt.Sprint(call.labels) != fmt.Sprint(want) {
		t.Fatalf("labels = %v, want %v", call.labels, want)
	}
	if call.nocache {
		t.Fatal("a build that was not forced turned the layer cache off")
	}
	// The installation's labels are on the first layer, so that what a failed build
	// leaves is labelled too.
	if !strings.HasPrefix(call.dockerfile, "FROM node:22\nLABEL oac.managed=\"true\" oac.scope=\"oac-core\"\nUSER root\nWORKDIR /\nRUN ") || !strings.Contains(call.dockerfile, "apt-get install -y --no-install-recommends -- 'jq'") ||
		!strings.Contains(call.dockerfile, "npm install -g --no-fund --no-audit --no-update-notifier -- 'semver'") || !strings.Contains(call.dockerfile, "\nENV A=\"b\"\n") || !strings.Contains(call.dockerfile, ": envb_9\\n") {
		t.Fatalf("Dockerfile:\n%s", call.dockerfile)
	}
	want := `==> image node:22
Digest: sha256:bb1b
Status: Downloaded newer image for node:22
==> [1/6] check the image
Node.js 22.11.0
==> [2/6] apt-get install jq
Get:1 http://deb.debian.org/debian bookworm InRelease
debconf: delaying package configuration, since apt-utils is not installed
Fetched 13.4 MB in 0s (119 MB/s)
(Reading database ... 6096 files and directories currently installed.)
Setting up jq (1.6-2.1) ...
==> [3/6] npm install -g semver
(cached)
==> [4/6] ENV A=b
==> [5/6] RUN echo done
==> [6/6] check the installed packages
  apt   jq 1.6-2.1
  npm   semver 7.6.3
Operating system: Debian GNU/Linux 12 (bookworm)
==> built ` + img.Ref + "\n"
	if log.String() != want {
		t.Fatalf("log:\n%s\nwant:\n%s", log.String(), want)
	}
}

// An environment whose software has not changed is not built again; a changed one is, under
// another tag; force builds again with the layer cache off. Without an image of its own the
// environment starts from the installation's.
func TestDockerBuildIsKeyedByTheSoftware(t *testing.T) {
	eng := &buildEngine{}
	p := newTestDocker(t, DockerConfig{DefaultImage: "installation:1"}, eng.handler())
	build := func(spec contracts.EnvironmentBuildSpec) (*EnvImage, string) {
		t.Helper()
		var log bytes.Buffer
		img, err := p.BuildEnvironmentImage(context.Background(), EnvImageRequest{EnvironmentID: "env_1", BuildID: fmt.Sprintf("envb_%d", len(eng.builds)), Spec: spec}, &log)
		if err != nil {
			t.Fatal(err)
		}
		return img, log.String()
	}

	first, _ := build(semverSpec)
	if !strings.HasPrefix(eng.builds[0].dockerfile, "FROM installation:1\n") || first.Base != "installation:1" {
		t.Fatalf("base = %s, Dockerfile starts %q", first.Base, eng.builds[0].dockerfile[:30])
	}
	again, log := build(semverSpec)
	if len(eng.builds) != 1 || again.Ref != first.Ref || again.ID != first.ID || !strings.Contains(log, "already built: "+first.Ref) {
		t.Fatalf("unchanged software: %d builds, image %+v, log %q", len(eng.builds), again, log)
	}

	changed := semverSpec
	changed.Packages = &contracts.EnvironmentPackagesSpec{Apt: []string{"jq"}, Npm: []string{"semver", "tsx"}}
	other, _ := build(changed)
	if len(eng.builds) != 2 || other.Ref == first.Ref {
		t.Fatalf("changed software: %d builds, tag %s (first was %s)", len(eng.builds), other.Ref, first.Ref)
	}
	based := semverSpec
	based.FromImage = "python:3.12"
	if img, _ := build(based); len(eng.builds) != 3 || img.Ref == first.Ref || !strings.HasPrefix(eng.builds[2].dockerfile, "FROM python:3.12\n") {
		t.Fatalf("another base image: %d builds, tag %s", len(eng.builds), img.Ref)
	}

	forced := semverSpec
	forced.Force = true
	rebuilt, _ := build(forced)
	if len(eng.builds) != 4 || !eng.builds[3].nocache || rebuilt.Ref != first.Ref || rebuilt.ID == first.ID {
		t.Fatalf("forced: %d builds, nocache=%v, image %+v", len(eng.builds), eng.builds[len(eng.builds)-1].nocache, rebuilt)
	}
}

// A step that fails ends the build with that step's name and the end of what it printed,
// and no image. The reason is what the step printed, as plain text: not the red the
// builder paints stderr with, and not the builder's line about the container it removed.
func TestDockerBuildFailureNamesTheStep(t *testing.T) {
	cases := []struct {
		name        string
		failAt      int // instruction number
		output      []string
		engineError string
		step, msg   string
	}{
		{"a package that does not exist", 6, []string{"Reading package lists...\n", stderrChunk("E: Unable to locate package jqq\n")},
			"The command '/bin/sh -c apt-get ...' returned a non-zero code: 100", "packages.apt", "Reading package lists...\nE: Unable to locate package jqq"},
		{"a version that does not exist", 7, []string{stderrChunk("npm error code ETARGET\n"), stderrChunk("npm error notarget No matching version found for semver@999.999.999.\n")},
			"The command '/bin/sh -c npm ...' returned a non-zero code: 1", "packages.npm", "npm error code ETARGET\nnpm error notarget No matching version found for semver@999.999.999."},
		{"the check after the steps", 10, []string{"  apt   jq 1.6\n  npm   semver is not installed\nNot installed after the steps: npm semver\n"},
			"The command '/bin/sh -c ...' returned a non-zero code: 1", "verify", "  apt   jq 1.6\n  npm   semver is not installed\nNot installed after the steps: npm semver"},
		{"a base image without Node.js", 5, []string{"The image has no Node.js. A sandbox needs Node.js 22 or later.\n"},
			"The command '/bin/sh -c ...' returned a non-zero code: 1", "base", "The image has no Node.js. A sandbox needs Node.js 22 or later."},
		{"a base image that cannot be pulled", 1, nil, "pull access denied for nope, repository does not exist", "base", "pull access denied for nope, repository does not exist"},
		{"a step that writes to stderr", 9, []string{stderrChunk("This step fails.\n")},
			"The command '/bin/sh -c echo done' returned a non-zero code: 7", "steps[1]", "This step fails."},
		{"a step whose last output has no line end", 9, []string{"half a line", stderrChunk("and no end")},
			"The command '/bin/sh -c echo done' returned a non-zero code: 7", "steps[1]", "half a lineand no end"},
		{"a step that prints nothing", 9, nil, "The command '/bin/sh -c echo done' returned a non-zero code: 2", "steps[1]", "The command '/bin/sh -c echo done' returned a non-zero code: 2"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			eng := &buildEngine{}
			eng.reply = func(w io.Writer, dockerfile string) {
				// What an earlier build made is cached, the first instructions always.
				cached := map[int]bool{2: true, 3: true, 4: true, 5: c.failAt > 5}
				streamSteps(w, dockerfile, map[int][]string{c.failAt: c.output}, cached, c.failAt, c.engineError)
			}
			p := newTestDocker(t, DockerConfig{DefaultImage: "installation:1"}, eng.handler())
			var log bytes.Buffer
			img, err := p.BuildEnvironmentImage(context.Background(), EnvImageRequest{EnvironmentID: "env_1", BuildID: "envb_1", Spec: semverSpec}, &log)
			var be *EnvBuildError
			if img != nil || !errors.As(err, &be) || be.Step != c.step || be.Message != c.msg {
				t.Fatalf("image=%v err=%#v\nwant step %q message %q\nlog:\n%s", img, err, c.step, c.msg, log.String())
			}
			// The log is what the steps printed and nothing of the builder's.
			want := "==> image installation:1\n"
			for i, st := range EnvPlan(semverSpec) {
				n := i + 1 + envDockerfilePreamble
				if n > c.failAt {
					break
				}
				want += envMarker(i, 6, st) + "\n"
				if n == 5 && c.failAt > 5 {
					want += "(cached)\n"
				}
				if n == c.failAt && len(c.output) > 0 {
					want += c.msg + "\n"
				}
			}
			if log.String() != want {
				t.Fatalf("log:\n%q\nwant:\n%q", log.String(), want)
			}
		})
	}
}

// TestDockerRealDaemonEnvironmentImage builds real images with apt, pip and npm packages,
// starts a sandbox from the result, and makes builds fail. At the end it removes the
// images the way `oac uninstall --purge` does, and nothing it built may be left.
func TestDockerRealDaemonEnvironmentImage(t *testing.T) {
	if os.Getenv("OAC_DOCKER_TEST") != "1" {
		t.Skip("set OAC_DOCKER_TEST=1 to run against a real Docker daemon")
	}
	scope := fmt.Sprintf("oac-envtest-%d", time.Now().UnixNano())
	p, err := NewDockerProvider(DockerConfig{Scope: scope})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	sid := "envimg" + scope[len(scope)-8:]

	type image struct {
		Id       string
		RepoTags []string
		Created  int64
		Labels   map[string]string
	}
	// images lists what `docker image ls` does, with all what `docker image ls -a` does:
	// the layers under the images as well.
	images := func(ctx context.Context, all bool, filters map[string][]string) []image {
		t.Helper()
		q := url.Values{}
		if all {
			q.Set("all", "1")
		}
		if filters != nil {
			f, _ := json.Marshal(filters)
			q.Set("filters", string(f))
		}
		var list []image
		if err := p.call(ctx, http.MethodGet, "/images/json?"+q.Encode(), nil, &list); err != nil {
			t.Fatalf("list images: %v", err)
		}
		return list
	}
	mine := map[string][]string{"label": {dockerScopeLabel + "=" + scope}}
	// removeMine removes every image with this test's label, as removeSandboxes in cmd/oac
	// does with the installation's: a layer another one is built on is refused until that
	// one is gone, so it goes round until nothing is listed.
	removeMine := func(ctx context.Context) error {
		var refused error
		for last := ""; ; {
			var ids []string
			for _, img := range images(ctx, true, mine) {
				ids = append(ids, img.Id)
			}
			if len(ids) == 0 {
				return nil
			}
			if strings.Join(ids, " ") == last {
				return fmt.Errorf("docker will not remove %s: %v", last, refused)
			}
			last = strings.Join(ids, " ")
			for _, id := range ids {
				if err := p.call(ctx, http.MethodDelete, "/images/"+id+"?force=true", nil, nil); err != nil {
					refused = err
				}
			}
		}
	}
	removeSandbox := func(ctx context.Context) {
		_ = p.Remove(ctx, "oac-"+sid+"-g1-a1")
		_ = p.RemoveVolume(ctx, "vol-"+sid)
	}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
		defer ccancel()
		removeSandbox(cctx)
		_ = removeMine(cctx)
	})
	// Images this test builds are made after this moment; the ones it pulls are older.
	started := time.Now().Unix()
	var version struct{ Version string }
	var daemon struct {
		Driver       string
		DriverStatus [][2]string
	}
	_ = p.call(ctx, http.MethodGet, "/version", nil, &version)
	_ = p.call(ctx, http.MethodGet, "/info", nil, &daemon)
	t.Logf("Docker %s, storage %s %v", version.Version, daemon.Driver, daemon.DriverStatus)

	// apt brings Python and pip to an image that has neither; pip then installs into the
	// system Python, which Debian marks as managed by apt.
	spec := contracts.EnvironmentBuildSpec{
		Packages: &contracts.EnvironmentPackagesSpec{Apt: []string{"python3-pip"}, Pip: []string{"cowsay==6.1"}, Npm: []string{"semver@7.6.3"}},
		Steps: []contracts.EnvironmentBuildStepSpec{
			{Type: "ENV", Args: []string{`GREETING=it's "$HOME"`}},
			{Type: "WORKDIR", Args: []string{"/opt/tool"}},
			{Type: "RUN", Args: []string{"pwd > where.txt\necho \"$GREETING\" > greeting.txt"}},
		},
	}
	req := EnvImageRequest{EnvironmentID: "env_real", BuildID: "envb_real1", Spec: spec}
	var log bytes.Buffer
	img, err := p.BuildEnvironmentImage(ctx, req, &log)
	if err != nil {
		t.Fatalf("build: %v\n%s", err, log.String())
	}
	t.Logf("build log:\n%s", log.String())
	// Plain text: the builder paints stderr red and dpkg redraws its progress line.
	if strings.ContainsAny(log.String(), "\x1b\r") || strings.Contains(log.String(), "(Reading database ... 5%") {
		t.Errorf("the log has escape sequences or redrawn lines in it: %q", log.String())
	}
	for _, want := range []string{"==> [1/8] check the image\n", "Node.js 22.", "==> [2/8] apt-get install python3-pip\n", "==> [8/8] check the installed packages\n", "pip   cowsay 6.1\n", "npm   semver 7.6.3\n", "apt   python3-pip ", "Operating system: Debian GNU/Linux 12 (bookworm)\n"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the log lacks %q", want)
		}
	}
	var info struct {
		Config struct{ Labels map[string]string }
	}
	if err := p.call(ctx, http.MethodGet, "/images/"+img.Ref+"/json", nil, &info); err != nil || info.Config.Labels[dockerScopeLabel] != scope || info.Config.Labels[dockerEnvLabel] != "env_real" {
		t.Fatalf("image labels = %v, err %v", info.Config.Labels, err)
	}

	// The same software again: nothing is built.
	log.Reset()
	again, err := p.BuildEnvironmentImage(ctx, EnvImageRequest{EnvironmentID: "env_real", BuildID: "envb_real2", Spec: spec}, &log)
	if err != nil || again.ID != img.ID || !strings.Contains(log.String(), "already built") {
		t.Fatalf("second build: %v, image %+v (first %s)\n%s", err, again, img.ID, log.String())
	}

	// A sandbox from the image has the software, although /root is replaced by the
	// session's home, and sees what ENV set.
	inst, err := p.Create(ctx, contracts.SandboxCreateOptions{
		SandboxName: "oac-" + sid + "-g1-a1", SessionID: sid, Generation: 1, VolumeName: "vol-" + sid, ImageRef: img.Ref, NetworkingJSON: unrestrictedNet,
	})
	if err != nil {
		t.Fatalf("create from the built image: %v", err)
	}
	var out bytes.Buffer
	h, err := p.ExecStream(ctx, inst.InstanceRef, contracts.ExecStreamSpec{Cmd: "sh", Args: []string{"-c",
		`semver 1.2.3 -i minor; cowsay -t moo | grep -c moo; echo "$GREETING"; cat /opt/tool/where.txt /opt/tool/greeting.txt; id -u; pwd`}}, &out, &out)
	if err != nil {
		t.Fatal(err)
	}
	if code, err := h.Wait(ctx); err != nil || code != 0 {
		t.Fatalf("commands in the sandbox: code %d, %v\n%s", code, err, out.String())
	}
	_ = h.Close()
	if want := "1.3.0\n1\nit's \"$HOME\"\n/opt/tool\nit's \"$HOME\"\n0\n/workspace\n"; out.String() != want {
		t.Fatalf("in the sandbox:\n%s\nwant:\n%s", out.String(), want)
	}

	// A package that cannot be had fails its step with the manager's own words.
	log.Reset()
	bad := contracts.EnvironmentBuildSpec{Packages: &contracts.EnvironmentPackagesSpec{Npm: []string{"semver@999.999.999"}}}
	var be *EnvBuildError
	if _, err := p.BuildEnvironmentImage(ctx, EnvImageRequest{EnvironmentID: "env_bad", BuildID: "envb_bad", Spec: bad}, &log); !errors.As(err, &be) || be.Step != "packages.npm" || !strings.Contains(be.Message, "semver@999.999.999") || strings.ContainsAny(be.Message, "\x1b\r") || strings.Contains(be.Message, "intermediate container") {
		t.Fatalf("missing package: err = %#v\n%s", err, log.String())
	}
	if id, _ := p.imageID(ctx, p.envImageRef("env_bad", EnvDigest(p.cfg.DefaultImage, EnvPlan(bad)))); id != "" {
		t.Fatal("a failed build left an image under the environment's tag")
	}
	// A step that fails after one that worked leaves that one's layer, under no tag.
	log.Reset()
	half := contracts.EnvironmentBuildSpec{Steps: []contracts.EnvironmentBuildStepSpec{
		{Type: "RUN", Args: []string{"echo " + scope + " > /left.txt"}},
		{Type: "RUN", Args: []string{"echo 'This step fails.' >&2; exit 7"}},
	}}
	if _, err := p.BuildEnvironmentImage(ctx, EnvImageRequest{EnvironmentID: "env_half", BuildID: "envb_half", Spec: half}, &log); !errors.As(err, &be) || be.Step != "steps[1]" || be.Message != "This step fails." {
		t.Fatalf("a step that fails: err = %#v\n%s", err, log.String())
	}

	// An image without Node.js cannot run a sandbox, and the build says so.
	log.Reset()
	noNode := contracts.EnvironmentBuildSpec{FromImage: "debian:bookworm-slim"}
	if _, err := p.BuildEnvironmentImage(ctx, EnvImageRequest{EnvironmentID: "env_nonode", BuildID: "envb_nonode", Spec: noNode}, &log); !errors.As(err, &be) || be.Step != "base" || be.Message != "The image has no Node.js. A sandbox needs Node.js 22 or later." {
		t.Fatalf("image without Node.js: err = %#v\n%s", err, log.String())
	}

	// What all of this left on the daemon, and that removing by label takes all of it:
	// the image, and the layers of the builds that failed.
	listed, withLayers := images(ctx, false, mine), images(ctx, true, mine)
	untagged := 0
	for _, img := range listed {
		if len(img.RepoTags) == 0 || img.RepoTags[0] == "<none>:<none>" {
			untagged++
		}
	}
	t.Logf("the label finds %d images, %d of them under no tag, and %d with the layers under them", len(listed), untagged, len(withLayers))
	if len(listed) == 0 {
		t.Fatal("the label finds no image, not even the one that was built")
	}
	removeSandbox(ctx)
	if err := removeMine(ctx); err != nil {
		t.Fatal(err)
	}
	for _, img := range images(ctx, true, nil) {
		if img.Created >= started {
			t.Errorf("left after removing by label: image %s made during this test, tags %v, labels %v", img.Id, img.RepoTags, img.Labels)
		}
	}
}
