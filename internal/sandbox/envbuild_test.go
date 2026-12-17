package sandbox

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

func stepNames(plan []EnvStep) string {
	names := make([]string, len(plan))
	for i, st := range plan {
		names[i] = st.Name
	}
	return strings.Join(names, " ")
}

// The plan checks the image first, installs apt before the managers it may bring, runs the
// steps, and ends by checking every package that has a name to look up.
func TestEnvPlanOrderAndCheck(t *testing.T) {
	plan := EnvPlan(contracts.EnvironmentBuildSpec{
		Packages: &contracts.EnvironmentPackagesSpec{
			Go:    []string{"golang.org/x/tools/cmd/goimports@latest", "example.com/tool/v2@v2.0.0"},
			Cargo: []string{"ripgrep@14.1.0"},
			Gem:   []string{"rake:13.0.0"},
			Npm:   []string{"@scope/tool@1.2.3", "semver", "https://example.com/pkg.tgz"},
			Pip:   []string{"pandas==2.2.0", "requests[socks]>=2", "git+https://example.com/x.git"},
			Apt:   []string{"jq", "curl=7.88.1-10", "libc6:amd64"},
		},
		Steps: []contracts.EnvironmentBuildStepSpec{
			{Type: "env", Args: []string{"GREETING", "hello", "there"}},
			{Type: "WORKDIR", Args: []string{"/opt/tool"}},
			{Type: "RUN", Args: []string{"make", "install"}},
		},
	})
	if got, want := stepNames(plan), "base packages.apt packages.pip packages.npm packages.gem packages.cargo packages.go steps[0] steps[1] steps[2] verify"; got != want {
		t.Fatalf("steps = %s\n   want %s", got, want)
	}
	if plan[7].Env != [2]string{"GREETING", "hello there"} || plan[8].Workdir != "/opt/tool" || plan[9].Run != "make install" {
		t.Fatalf("steps: env=%q workdir=%q run=%q", plan[7].Env, plan[8].Workdir, plan[9].Run)
	}
	if got := EnvVars(plan); len(got) != 1 || got["GREETING"] != "hello there" {
		t.Fatalf("EnvVars = %v", got)
	}
	verify := plan[10].Run
	for _, want := range []string{
		"check apt 'jq' ", "check apt 'curl' ", "check apt 'libc6:amd64' ",
		"check pip 'pandas' ", "check pip 'requests' ",
		"check npm '@scope/tool' ", "check npm 'semver' ",
		"check gem 'rake' ", "check cargo 'ripgrep' ",
		"check go 'goimports' ", "'/usr/local/bin/tool'",
		"git+https://example.com/x.git: installed from an address",
		"https://example.com/pkg.tgz: installed from an address",
	} {
		if !strings.Contains(verify, want) {
			t.Errorf("the check lacks %q", want)
		}
	}
	// gem reads what follows "--" as flags for the gems' own build, not as gems.
	if !strings.Contains(plan[4].Run, "gem install --no-document 'rake:13.0.0'") {
		t.Errorf("gem install: %s", plan[4].Run)
	}
	// What go and cargo install must outlive /root, which a sandbox replaces.
	if !strings.Contains(plan[5].Run, "cargo install --root /usr/local ") || !strings.Contains(plan[6].Run, "GOBIN=/usr/local/bin") {
		t.Errorf("cargo and go do not install under /usr/local:\n%s\n%s", plan[5].Run, plan[6].Run)
	}

	if only := EnvPlan(contracts.EnvironmentBuildSpec{FromImage: "node:22"}); stepNames(only) != "base" {
		t.Fatalf("an environment that only names an image: steps = %s, want the image check alone", stepNames(only))
	}
}

func TestEnvDockerfileAndDigest(t *testing.T) {
	spec := contracts.EnvironmentBuildSpec{
		Packages: &contracts.EnvironmentPackagesSpec{Npm: []string{"semver"}},
		Steps: []contracts.EnvironmentBuildStepSpec{
			{Type: "ENV", Args: []string{`GREETING=it's "$HOME"\n`}},
			{Type: "WORKDIR", Args: []string{"/opt/tool"}},
			{Type: "RUN", Args: []string{"echo one\necho <two>"}},
		},
	}
	plan := EnvPlan(spec)
	lines := strings.Split(strings.TrimSpace(envDockerfile("img:1", `my"$scope`, plan, "envb_7")), "\n")
	if len(lines) != envDockerfilePreamble+len(plan)+1 {
		t.Fatalf("%d instructions for %d steps: every step must be exactly one line, and the build adds one", len(lines), len(plan))
	}
	want := map[int]string{
		0: "FROM img:1",
		1: `LABEL oac.managed="true" oac.scope="my\"\$scope"`,
		2: "USER root",
		3: "WORKDIR /",
		6: `ENV GREETING="it's \"\$HOME\"\\n"`,
		7: "WORKDIR /opt/tool",
		8: `RUN ["/bin/sh","-c","echo one\necho <two>"]`,
	}
	for i, w := range want {
		if lines[i] != w {
			t.Errorf("instruction %d = %s\n            want %s", i+1, lines[i], w)
		}
	}
	if !strings.HasPrefix(lines[9], `RUN ["/bin/sh","-c",": envb_7\n`) {
		t.Errorf("the last check does not carry the build, so a cached layer would hide the versions: %s", lines[9])
	}
	if !strings.HasPrefix(lines[10], `RUN ["/bin/sh","-c",": envb_7\n[ -r /etc/os-release ] && `) {
		t.Errorf("the build does not end by naming the operating system: %s", lines[10])
	}
	if strings.Contains(envDockerfile("img:1", "", plan, ""), "os-release") {
		t.Error("a Dockerfile without a build names the operating system: it would change the digest")
	}

	digest := EnvDigest("img:1", plan)
	if digest != EnvDigest("img:1", EnvPlan(spec)) {
		t.Fatal("the same software on the same image has two digests")
	}
	forced := spec
	forced.Force = true
	if digest != EnvDigest("img:1", EnvPlan(forced)) {
		t.Fatal("force changed the digest")
	}
	if digest == EnvDigest("img:2", plan) {
		t.Fatal("another base image has the same digest")
	}
	spec.Packages = &contracts.EnvironmentPackagesSpec{Npm: []string{"semver", "tsx"}}
	if digest == EnvDigest("img:1", EnvPlan(spec)) {
		t.Fatal("another package list has the same digest")
	}

	// A digest names an image a host keeps and a mark a sandbox keeps: the same software
	// has the same digest it had in earlier releases.
	known := contracts.EnvironmentBuildSpec{
		Packages: &contracts.EnvironmentPackagesSpec{Apt: []string{"jq"}, Npm: []string{"semver@7.6.3"}},
		Steps:    []contracts.EnvironmentBuildStepSpec{{Type: "ENV", Args: []string{"GREETING=hello"}}},
	}
	if got := EnvDigest("node:22-bookworm-slim", EnvPlan(known)); got != "f70e555b4cefd5aa0a7db1c847f9fedb496476c4d53159be028fd4a43047bbd6" {
		t.Fatalf("the digest of unchanged software changed: %s", got)
	}
}

// A build's log tells what it found: the version the check printed for each package, and
// the operating system. Lines of other steps, or a check that found nothing, tell nothing.
func TestEnvFoundReadsTheCheckAndTheSystem(t *testing.T) {
	plan := EnvPlan(contracts.EnvironmentBuildSpec{
		Packages: &contracts.EnvironmentPackagesSpec{
			Apt: []string{"jq"},
			Npm: []string{"@larksuite/cli@1.0.92", "https://example.com/pkg.tgz"},
			Gem: []string{"rake"},
		},
		Steps: []contracts.EnvironmentBuildStepSpec{{Type: "RUN", Args: []string{"echo"}}},
	})
	found := NewEnvFound(plan)
	if found.Installed() != nil {
		t.Fatal("found something in an empty log")
	}
	log := strings.Join([]string{
		envMarker(0, len(plan), plan[0]),
		"Node.js 22.11.0",
		envMarker(1, len(plan), plan[1]),
		"  apt   jq 9.9-fake",
		envMarker(4, len(plan), plan[4]),
		"  npm   @larksuite/cli printed by a step",
		envMarker(5, len(plan), plan[5]),
		"  apt   jq 1.6-2.1",
		"  npm   @larksuite/cli 1.0.92",
		"  npm   https://example.com/pkg.tgz: installed from an address, so there is no name to look up",
		"  gem   rake 13.2.1, 13.0.6",
		"Operating system: Debian GNU/Linux 12 (bookworm)",
		"",
	}, "\n")
	// Written in pieces that cut lines, as a stream arrives.
	for len(log) > 0 {
		n := min(7, len(log))
		_, _ = found.Write([]byte(log[:n]))
		log = log[n:]
	}
	got := found.Installed()
	want := &contracts.EnvironmentInstalled{OS: "Debian GNU/Linux 12 (bookworm)", Packages: []contracts.EnvironmentInstalledPackage{
		{Manager: "apt", Name: "jq", Version: "1.6-2.1"},
		{Manager: "npm", Name: "@larksuite/cli", Version: "1.0.92"},
		{Manager: "gem", Name: "rake", Version: "13.2.1, 13.0.6"},
	}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("found %+v\n want %+v", got, want)
	}
}

func runHostScript(t *testing.T, plan []EnvStep, script string) (string, error) {
	t.Helper()
	var log bytes.Buffer
	err := RunEnvScript(plan, script, &log, func(script string, out io.Writer) (int, error) {
		// Whoever runs it may keep new files to themselves.
		cmd := exec.Command("/bin/sh", "-c", "umask 077\n"+script)
		cmd.Stdout = out
		err := cmd.Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return exit.ExitCode(), nil
		}
		return 0, err
	})
	return log.String(), err
}

// The script form, run by a real shell: a step sees the variables and the directory of the
// steps before it, a RUN keeps what it does to its shell to itself, stderr is in the log,
// and the first step that fails ends the script and is named with what it printed.
func TestEnvScriptRunsStepsAndNamesTheFailure(t *testing.T) {
	dir := t.TempDir()
	plan := []EnvStep{
		{Name: "steps[0]", Show: "ENV GREETING=it's here", Env: [2]string{"GREETING", "it's here"}},
		{Name: "steps[1]", Show: "WORKDIR", Workdir: filepath.Join(dir, "work dir")},
		{Name: "steps[2]", Show: "RUN write", Run: `printf '%s' "$GREETING" > out.txt; printf '%s' "$HOME" > home.txt; touch "$HOME/cache"; cd /; OTHER=1`},
		// It also draws progress over itself and writes in colour, as a terminal program does.
		{Name: "steps[3]", Show: "RUN fail", Run: `echo "cwd=$(pwd) other=${OTHER:-unset}"; printf '10%%\r50%%\rfetched\r\n'; printf '\033[1;31mNo such thing\033[0m\n\033[K' >&2; exit 3`},
		{Name: "steps[4]", Show: "RUN never", Run: `echo never > never.txt`},
	}
	log, err := runHostScript(t, plan, EnvScript(plan, ""))
	var be *EnvBuildError
	if !errors.As(err, &be) || be.Step != "steps[3]" || be.Message != "cwd="+filepath.Join(dir, "work dir")+" other=unset\nfetched\nNo such thing" {
		t.Fatalf("err = %#v", err)
	}
	// The log is plain text: the last redraw of a line, and no escape sequences.
	if !strings.HasSuffix(log, "==> [4/5] RUN fail\ncwd="+filepath.Join(dir, "work dir")+" other=unset\nfetched\nNo such thing\n") {
		t.Fatalf("log:\n%q", log)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "work dir", "out.txt")); string(got) != "it's here" {
		t.Fatalf("out.txt = %q", got)
	}
	// What is installed is for another user to use.
	if st, err := os.Stat(filepath.Join(dir, "work dir", "out.txt")); err != nil || st.Mode().Perm() != 0o644 {
		t.Fatalf("a step's file has mode %v, want one every user can read: %v", st.Mode().Perm(), err)
	}
	// The steps' home is not the one of whoever runs the script.
	if home, _ := os.ReadFile(filepath.Join(dir, "work dir", "home.txt")); len(home) == 0 || string(home) == os.Getenv("HOME") {
		t.Fatalf("the steps ran with HOME=%q", home)
	} else {
		t.Cleanup(func() { os.RemoveAll(string(home)) })
	}
	if _, err := os.Stat(filepath.Join(dir, "work dir", "never.txt")); err == nil {
		t.Fatal("a step ran after the one that failed")
	}
	for _, want := range []string{"==> [1/5] ENV GREETING=it's here\n", "==> [4/5] RUN fail\n", "No such thing\n"} {
		if !strings.Contains(log, want) {
			t.Errorf("the log lacks %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "[5/5]") {
		t.Errorf("the log shows a step after the failure:\n%s", log)
	}
}

// With a digest the script installs once per sandbox: a sandbox that is resumed with its
// filesystem already has the software.
func TestEnvScriptSkipsWhatASandboxAlreadyHas(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "env-installed")
	plan := []EnvStep{{Name: "steps[0]", Show: "RUN hello", Run: `echo hello; touch "$HOME/cache"; echo "home=$HOME"`}}
	script := strings.ReplaceAll(EnvScript(plan, "digest-1"), envInstalledMark, mark)
	script = strings.ReplaceAll(script, "mkdir -p /opt/oac && ", "")
	if !strings.Contains(script, mark) {
		t.Fatal("the script does not record what it installed")
	}

	first, err := runHostScript(t, plan, script)
	if err != nil || !strings.Contains(first, "hello\n") {
		t.Fatalf("first run: %v\n%s", err, first)
	}
	// What the steps left in their home goes with it.
	if home := strings.TrimSpace(strings.TrimPrefix(first[strings.Index(first, "home="):], "home=")); home == "" || home == os.Getenv("HOME") {
		t.Fatalf("the steps ran with HOME=%q", home)
	} else if _, err := os.Stat(home); err == nil {
		t.Fatalf("the steps' home %s is still there", home)
	}
	second, err := runHostScript(t, plan, script)
	if err != nil || strings.Contains(second, "hello") || !strings.Contains(second, "already installed") {
		t.Fatalf("second run installed again: %v\n%s", err, second)
	}
	changed, err := runHostScript(t, plan, strings.ReplaceAll(script, "digest-1", "digest-2"))
	if err != nil || !strings.Contains(changed, "hello\n") {
		t.Fatalf("other software was taken for installed: %v\n%s", err, changed)
	}
}

// The last step, as the host's own package managers answer it: a package that is there is
// listed with its version, one that is not fails the step and is named.
func TestEnvCheckAgainstRealPackageManagers(t *testing.T) {
	const absent = "oac-no-such-package"
	cases := []struct {
		mgr, probe, present string
		pkgs                func(names ...string) *contracts.EnvironmentPackagesSpec
	}{
		{"apt", "dpkg-query -W dpkg", "dpkg", func(n ...string) *contracts.EnvironmentPackagesSpec {
			return &contracts.EnvironmentPackagesSpec{Apt: n}
		}},
		{"pip", "python3 -m pip show pip", "pip", func(n ...string) *contracts.EnvironmentPackagesSpec {
			return &contracts.EnvironmentPackagesSpec{Pip: n}
		}},
		{"npm", "npm ls -g --depth=0 npm", "npm", func(n ...string) *contracts.EnvironmentPackagesSpec {
			return &contracts.EnvironmentPackagesSpec{Npm: n}
		}},
	}
	ran := 0
	for _, c := range cases {
		if exec.Command("/bin/sh", "-c", c.probe).Run() != nil {
			t.Logf("%s: this host cannot answer, skipped", c.mgr)
			continue
		}
		ran++
		plan := EnvPlan(contracts.EnvironmentBuildSpec{Packages: c.pkgs(c.present, absent)})
		check := plan[len(plan)-1]
		out, err := exec.Command("/bin/sh", "-c", check.Run).CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 {
			t.Fatalf("%s: a missing package did not fail the check: %v\n%s", c.mgr, err, out)
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(lines) != 3 {
			t.Fatalf("%s: output = %q", c.mgr, out)
		}
		if f := strings.Fields(lines[0]); len(f) != 3 || f[0] != c.mgr || f[1] != c.present || !strings.ContainsAny(f[2], "0123456789") {
			t.Errorf("%s: an installed package is reported as %q, want its name and version", c.mgr, lines[0])
		}
		if strings.Join(strings.Fields(lines[1]), " ") != c.mgr+" "+absent+" is not installed" {
			t.Errorf("%s: a missing package is reported as %q", c.mgr, lines[1])
		}
		if lines[2] != "Not installed after the steps: "+c.mgr+" "+absent {
			t.Errorf("%s: the reason is %q", c.mgr, lines[2])
		}

		plan = EnvPlan(contracts.EnvironmentBuildSpec{Packages: c.pkgs(c.present)})
		out, err = exec.Command("/bin/sh", "-c", plan[len(plan)-1].Run).CombinedOutput()
		if err != nil {
			t.Errorf("%s: the check failed with every package installed: %v\n%s", c.mgr, err, out)
		}
		// What the build records is what the check printed.
		found := NewEnvFound(plan)
		fmt.Fprintln(found, envMarker(len(plan)-1, len(plan), plan[len(plan)-1]))
		_, _ = found.Write(out)
		if got := found.Installed(); got == nil || len(got.Packages) != 1 || got.Packages[0].Name != c.present || got.Packages[0].Version != strings.Fields(string(out))[2] {
			t.Errorf("%s: found %+v in %q", c.mgr, got, out)
		}
	}
	if ran == 0 {
		t.Skip("no package manager on this host")
	}
}
