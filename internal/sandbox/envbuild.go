package sandbox

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// An environment's software is installed by one ordered list of steps, whatever runs them:
// the Docker provider turns the list into a Dockerfile and builds an image once, the other
// providers run it as a shell script inside a sandbox. Both write the same log.

// EnvStep is one step. Exactly one of Run, Env and Workdir is set.
type EnvStep struct {
	Name    string // names the step in a failure: base, packages.apt, steps[0], verify
	Show    string // the step as the log shows it
	Run     string // a /bin/sh command
	Env     [2]string
	Workdir string
	// checks are the packages the verify step looks up, as manager and name.
	checks [][2]string
}

// EnvBuildError is a build that failed at a step, with the end of that step's output.
type EnvBuildError struct {
	Step    string
	Message string
}

func (e *EnvBuildError) Error() string {
	if e.Step == "" {
		return e.Message
	}
	return e.Step + ": " + e.Message
}

// envNodeMajor is the Node.js the sandbox worker needs.
const envNodeMajor = 22

// envBaseCheck fails with a plain sentence when the image cannot run a sandbox: the worker
// is a Node.js program, and the Docker provider keeps the container alive with sleep and
// ends commands with tr, grep and kill.
var envBaseCheck = fmt.Sprintf(`v=$(node -p process.versions.node 2>/dev/null) || { echo "The image has no Node.js. A sandbox needs Node.js %[1]d or later."; exit 1; }
[ "${v%%%%.*}" -ge %[1]d ] || { echo "The image has Node.js $v. A sandbox needs Node.js %[1]d or later."; exit 1; }
for t in sleep tr grep; do command -v "$t" >/dev/null 2>&1 || { echo "The image has no $t, which a sandbox needs."; exit 1; }; done
echo "Node.js $v"`, envNodeMajor)

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func shellQuoteAll(list []string) string {
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = shellQuote(s)
	}
	return strings.Join(out, " ")
}

// envManager is how one package manager installs a list and reports one package's version.
type envManager struct {
	name    string
	tool    string                   // what must be on PATH
	show    string                   // the command as the log names it
	install func(q string) string    // q is the quoted list
	pkgName func(spec string) string // the name to look up, "" when the spec has none
	version func(name string) string // prints the installed version, or nothing
	list    func(p *contracts.EnvironmentPackagesSpec) []string
}

var (
	pipNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*`)
	npmNamePattern = regexp.MustCompile(`^(@[a-z0-9~-][a-z0-9._~-]*/)?[a-z0-9~-][a-z0-9._~-]*$`)
	goMajorPattern = regexp.MustCompile(`^v[0-9]+$`)
)

func cutAt(s, seps string) string {
	if i := strings.IndexAny(s, seps); i >= 0 {
		return s[:i]
	}
	return s
}

// envBinRoot is where go and cargo put what they install. Their defaults are under /root,
// which a sandbox replaces with the session's home.
const envBinRoot = "/usr/local"

// envManagers is in the order the managers run: apt first, since it can install the others.
var envManagers = []envManager{
	{
		name: "apt", tool: "apt-get", show: "apt-get install",
		install: func(q string) string {
			return "export DEBIAN_FRONTEND=noninteractive; apt-get update && apt-get install -y --no-install-recommends -- " + q + " && rm -rf /var/lib/apt/lists/*"
		},
		pkgName: func(spec string) string { return cutAt(spec, "=/") },
		version: func(n string) string {
			return `dpkg-query -W -f='${db:Status-Status} ${Version}\n' ` + shellQuote(n) + ` 2>/dev/null | sed -n 's/^installed //p' | head -n 1`
		},
		list: func(p *contracts.EnvironmentPackagesSpec) []string { return p.Apt },
	},
	{
		name: "pip", tool: "python3", show: "pip install",
		// Debian marks its Python as managed by apt and pip then refuses to install; the
		// sandbox is the agent's own machine, so the packages go in system-wide.
		install: func(q string) string {
			return "PIP_BREAK_SYSTEM_PACKAGES=1 PIP_ROOT_USER_ACTION=ignore PIP_DISABLE_PIP_VERSION_CHECK=1 python3 -m pip install --no-cache-dir -- " + q
		},
		pkgName: func(spec string) string {
			if strings.Contains(spec, "://") || strings.HasPrefix(spec, "git+") {
				return ""
			}
			return pipNamePattern.FindString(spec)
		},
		version: func(n string) string {
			return "python3 -m pip show " + shellQuote(n) + " 2>/dev/null | sed -n 's/^Version: //p'"
		},
		list: func(p *contracts.EnvironmentPackagesSpec) []string { return p.Pip },
	},
	{
		name: "npm", tool: "npm", show: "npm install -g",
		install: func(q string) string { return "npm install -g --no-fund --no-audit --no-update-notifier -- " + q },
		pkgName: func(spec string) string {
			name := spec
			if i := strings.LastIndex(spec, "@"); i > 0 {
				name = spec[:i]
			}
			if !npmNamePattern.MatchString(name) {
				return ""
			}
			return name
		},
		version: func(n string) string {
			return "npm ls -g --depth=0 --json " + shellQuote(n) + ` 2>/dev/null | node -p '(JSON.parse(require("fs").readFileSync(0,"utf8")).dependencies||{})[process.argv[1]].version' ` + shellQuote(n) + " 2>/dev/null"
		},
		list: func(p *contracts.EnvironmentPackagesSpec) []string { return p.Npm },
	},
	{
		name: "gem", tool: "gem", show: "gem install",
		// No "--" here: gem takes what follows it for the gems' own build flags.
		install: func(q string) string { return "gem install --no-document " + q },
		pkgName: func(spec string) string { return cutAt(spec, ":") },
		version: func(n string) string {
			return "gem list -e " + shellQuote(n) + ` 2>/dev/null | sed -n 's/^[^ ]* (\(.*\))$/\1/p'`
		},
		list: func(p *contracts.EnvironmentPackagesSpec) []string { return p.Gem },
	},
	{
		name: "cargo", tool: "cargo", show: "cargo install",
		install: func(q string) string { return "cargo install --root " + envBinRoot + " -- " + q },
		pkgName: func(spec string) string { return cutAt(spec, "@") },
		version: func(n string) string {
			return "cargo install --root " + envBinRoot + " --list 2>/dev/null | sed -n " + shellQuote(`s/^`+regexp.QuoteMeta(n)+` v\([^ :]*\).*$/\1/p`)
		},
		list: func(p *contracts.EnvironmentPackagesSpec) []string { return p.Cargo },
	},
	{
		name: "go", tool: "go", show: "go install",
		// One command each: go install takes several packages only from one module.
		install: func(q string) string {
			return "export GOBIN=" + envBinRoot + "/bin GOFLAGS=-modcacherw; for p in " + q + `; do go install "$p" || exit 1; done`
		},
		// The program is named after the last element of the package path that is not a
		// major version.
		pkgName: func(spec string) string {
			parts := strings.Split(strings.Trim(cutAt(spec, "@"), "/"), "/")
			for i := len(parts) - 1; i >= 0; i-- {
				if !goMajorPattern.MatchString(parts[i]) {
					return parts[i]
				}
			}
			return ""
		},
		version: func(n string) string {
			return "go version -m " + shellQuote(envBinRoot+"/bin/"+n) + ` 2>/dev/null | awk '$1 == "mod" { print $3; exit }'`
		},
		list: func(p *contracts.EnvironmentPackagesSpec) []string { return p.Go },
	},
}

func firstLine(s string, max int) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i] + " ..."
	}
	if len(s) > max {
		s = s[:max] + "..."
	}
	return s
}

// EnvPlan is the steps that install spec on an image: check the image, install the packages,
// run the steps, then check that every listed package is there.
func EnvPlan(spec contracts.EnvironmentBuildSpec) []EnvStep {
	plan := []EnvStep{{Name: "base", Show: "check the image", Run: envBaseCheck}}
	var verify []string
	var checks [][2]string
	if p := spec.Packages; p != nil {
		for _, m := range envManagers {
			pkgs := m.list(p)
			if len(pkgs) == 0 {
				continue
			}
			need := fmt.Sprintf(`command -v %[1]s >/dev/null 2>&1 || { echo "The image has no %[1]s, which the %[2]s packages need. Install it with an apt package, or start from an image that has it."; exit 1; }; `, m.tool, m.name)
			plan = append(plan, EnvStep{
				Name: "packages." + m.name,
				Show: m.show + " " + strings.Join(pkgs, " "),
				Run:  need + m.install(shellQuoteAll(pkgs)),
			})
			for _, pkg := range pkgs {
				if name := m.pkgName(pkg); name != "" {
					checks = append(checks, [2]string{m.name, name})
					verify = append(verify, fmt.Sprintf("check %s %s \"$(%s)\"", m.name, shellQuote(name), m.version(name)))
				} else {
					verify = append(verify, fmt.Sprintf("echo %s", shellQuote(fmt.Sprintf("  %-5s %s: installed from an address, so there is no name to look up", m.name, pkg))))
				}
			}
		}
	}
	for i, st := range spec.Steps {
		step := EnvStep{Name: fmt.Sprintf("steps[%d]", i)}
		switch strings.ToUpper(strings.TrimSpace(st.Type)) {
		case "RUN":
			step.Run = strings.Join(st.Args, " ")
			step.Show = "RUN " + firstLine(step.Run, 200)
		case "ENV":
			key, value, _ := contracts.ParseEnvironmentEnvStep(st.Args)
			step.Env = [2]string{key, value}
			step.Show = "ENV " + key + "=" + value
		case "WORKDIR":
			step.Workdir = st.Args[0]
			step.Show = "WORKDIR " + step.Workdir
		default:
			continue
		}
		plan = append(plan, step)
	}
	if len(verify) > 0 {
		script := `missing=
check() { if [ -n "$3" ]; then printf '  %-5s %s %s\n' "$1" "$2" "$3"; else printf '  %-5s %s is not installed\n' "$1" "$2"; missing="$missing${missing:+, }$1 $2"; fi; }
` + strings.Join(verify, "\n") + `
[ -z "$missing" ] || { echo "Not installed after the steps: $missing"; exit 1; }`
		plan = append(plan, EnvStep{Name: "verify", Show: "check the installed packages", Run: script, checks: checks})
	}
	return plan
}

// EnvVars is what the ENV steps set, for sandboxes that do not start from a built image.
func EnvVars(plan []EnvStep) map[string]string {
	var out map[string]string
	for _, st := range plan {
		if st.Env[0] != "" {
			if out == nil {
				out = make(map[string]string)
			}
			out[st.Env[0]] = st.Env[1]
		}
	}
	return out
}

func envMarker(i, n int, st EnvStep) string {
	return fmt.Sprintf("==> [%d/%d] %s", i+1, n, st.Show)
}

// envMarkerPattern finds a step's number in a line envMarker wrote.
var envMarkerPattern = regexp.MustCompile(`^==> \[(\d+)/\d+\] `)

// EnvDigest names what a plan installs on a base image: the same digest is the same result.
func EnvDigest(base string, plan []EnvStep) string {
	sum := sha256.Sum256([]byte(envDockerfile(base, "", plan, "")))
	return hex.EncodeToString(sum[:])
}

// envInstalledMark records, inside a sandbox, the digest that was installed there. A sandbox
// that is resumed with its filesystem, as a paused one is, is not installed twice.
const envInstalledMark = "/opt/oac/env-installed"

// EnvScript is the plan as one /bin/sh script that stops at the first step that fails. It
// prints a marker line before each step. With a digest it does nothing in a sandbox that
// already ran it. It is to be run as root.
func EnvScript(plan []EnvStep, digest string) string {
	var b strings.Builder
	b.WriteString("exec 2>&1\nset -e\n")
	if digest != "" {
		fmt.Fprintf(&b, "if [ \"$(cat %s 2>/dev/null)\" = %s ]; then echo 'The software is already installed in this sandbox.'; exit 0; fi\n", envInstalledMark, shellQuote(digest))
	}
	// What root installs here is for the sandbox's own user to use. The steps get a home
	// of their own, removed afterwards: the one they would inherit is the agent's, where
	// the package managers' caches would stay, owned by root.
	b.WriteString("umask 022\noac_home=$(mktemp -d)\nexport HOME=\"$oac_home\"\n")
	for i, st := range plan {
		fmt.Fprintf(&b, "printf '%%s\\n' %s\n", shellQuote(envMarker(i, len(plan), st)))
		switch {
		case st.Env[0] != "":
			fmt.Fprintf(&b, "export %s=%s\n", st.Env[0], shellQuote(st.Env[1]))
		case st.Workdir != "":
			fmt.Fprintf(&b, "mkdir -p %[1]s && cd %[1]s\n", shellQuote(st.Workdir))
		default:
			// A shell of its own, as a Dockerfile RUN is: what a step does to its shell
			// stays in it.
			fmt.Fprintf(&b, "/bin/sh -c %s\n", shellQuote(st.Run))
		}
	}
	b.WriteString("rm -rf \"$oac_home\"\n")
	if digest != "" {
		fmt.Fprintf(&b, "mkdir -p /opt/oac && printf '%%s' %s > %s\n", shellQuote(digest), envInstalledMark)
	}
	return b.String()
}

// envDockerfilePreamble is how many instructions come before the plan's.
const envDockerfilePreamble = 4

// envOSPrefix starts the line of a build's log that names the operating system.
const envOSPrefix = "Operating system: "

// EnvAboutScript prints what a build tells of the image besides the packages: the
// operating system, as /etc/os-release names it. It runs last in every build and is no
// part of the plan, so it changes no digest.
const EnvAboutScript = `[ -r /etc/os-release ] && . /etc/os-release && [ -n "$PRETTY_NAME" ] && echo "` + envOSPrefix + `$PRETTY_NAME" || true`

// EnvCheckScript prints what the plan's verify step finds, under that step's marker, and
// then EnvAboutScript: the end of a build's log, for a build whose own output is not kept.
func EnvCheckScript(plan []EnvStep) string {
	var b strings.Builder
	b.WriteString("exec 2>&1\n")
	for i, st := range plan {
		if st.Name == "verify" {
			fmt.Fprintf(&b, "printf '%%s\\n' %s\n/bin/sh -c %s\n", shellQuote(envMarker(i, len(plan), st)), shellQuote(st.Run))
		}
	}
	return b.String() + EnvAboutScript + "\n"
}

// envDockerfile is the plan as a Dockerfile, one instruction per step. buildID goes into
// the last check so that it runs, and prints the versions, in every build; the layers
// before it are cached as usual. A build then also runs EnvAboutScript.
func envDockerfile(base, scope string, plan []EnvStep, buildID string) string {
	quote := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`).Replace
	var b strings.Builder
	run := func(command string) {
		var js bytes.Buffer
		enc := json.NewEncoder(&js)
		enc.SetEscapeHTML(false)
		_ = enc.Encode([]string{"/bin/sh", "-c", command})
		b.WriteString("RUN " + js.String())
	}
	// The labels come first so that every layer has them: what a failed build leaves
	// behind is then found and removed with the rest of the installation. The steps run
	// as root in /, as they do in a sandbox, whatever the image is set to.
	fmt.Fprintf(&b, "FROM %s\nLABEL %s=\"true\" %s=\"%s\"\nUSER root\nWORKDIR /\n", base, dockerManagedLabel, dockerScopeLabel, quote(scope))
	for _, st := range plan {
		switch {
		case st.Env[0] != "":
			fmt.Fprintf(&b, "ENV %s=\"%s\"\n", st.Env[0], quote(st.Env[1]))
		case st.Workdir != "":
			fmt.Fprintf(&b, "WORKDIR %s\n", st.Workdir)
		case st.Name == "verify" && buildID != "":
			run(": " + buildID + "\n" + st.Run)
		default:
			run(st.Run)
		}
	}
	if buildID != "" {
		run(": " + buildID + "\n" + EnvAboutScript)
	}
	return b.String()
}

// EnvFound reads a build's log as it is written, and keeps what the build found installed:
// the version the check printed for each package, and the operating system.
type EnvFound struct {
	mu   sync.Mutex
	plan []EnvStep
	cur  int
	part []byte
	got  contracts.EnvironmentInstalled
}

// NewEnvFound reads the log of a build of plan.
func NewEnvFound(plan []EnvStep) *EnvFound { return &EnvFound{plan: plan, cur: -1} }

func (f *EnvFound) Write(p []byte) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.part = append(f.part, p...)
	for {
		i := bytes.IndexByte(f.part, '\n')
		if i < 0 {
			return len(p), nil
		}
		f.line(strings.TrimRight(string(f.part[:i]), "\r"))
		f.part = f.part[i+1:]
	}
}

func (f *EnvFound) line(s string) {
	if m := envMarkerPattern.FindStringSubmatch(s); m != nil {
		n, _ := strconv.Atoi(m[1])
		f.cur = n - 1
		return
	}
	if name, ok := strings.CutPrefix(s, envOSPrefix); ok {
		f.got.OS = strings.TrimSpace(name)
		return
	}
	if f.cur < 0 || f.cur >= len(f.plan) {
		return
	}
	// The check prints each package as check() in EnvPlan does.
	for _, c := range f.plan[f.cur].checks {
		if version, ok := strings.CutPrefix(s, fmt.Sprintf("  %-5s %s ", c[0], c[1])); ok && version != "is not installed" {
			f.got.Packages = append(f.got.Packages, contracts.EnvironmentInstalledPackage{Manager: c[0], Name: c[1], Version: strings.TrimSpace(version)})
			return
		}
	}
}

// Installed is what the log has shown so far, or nil for nothing.
func (f *EnvFound) Installed() *contracts.EnvironmentInstalled {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.got.OS == "" && len(f.got.Packages) == 0 {
		return nil
	}
	got := f.got
	got.Packages = slices.Clone(got.Packages)
	return &got
}

// envEscapePattern matches a terminal escape sequence: colours, cursor moves, titles.
var envEscapePattern = regexp.MustCompile(`\x1b(?:\[[0-9;?]*[ -/]*[@-~]|\][^\x07\x1b]*(?:\x07|\x1b\\)|[@-Z\\-_])`)

// envLogLine is one line of a build's output as plain text. Docker's builder colours what
// a command writes to stderr, and package managers redraw a progress line with carriage
// returns; a log is not a terminal, so it keeps the colourless text and the last redraw.
func envLogLine(s string) string {
	s = strings.TrimRight(envEscapePattern.ReplaceAllString(s, ""), "\r")
	return s[strings.LastIndexByte(s, '\r')+1:]
}

// envStepLog follows a build's output: it remembers which step is running and the end of
// what that step printed, which is the reason when the step fails.
type envStepLog struct {
	plan []EnvStep
	cur  int // index into plan; -1 before the first step
	tail []string
}

func newEnvStepLog(plan []EnvStep) *envStepLog { return &envStepLog{plan: plan, cur: -1} }

func (l *envStepLog) start(i int) { l.cur, l.tail = i, nil }

func (l *envStepLog) line(s string) {
	if strings.TrimSpace(s) == "" {
		return
	}
	if len(l.tail) == 8 {
		l.tail = l.tail[1:]
	}
	l.tail = append(l.tail, strings.TrimRight(s, " \t\r"))
}

// fail is the error for the running step; fallback is used when the step printed nothing.
func (l *envStepLog) fail(fallback string) *EnvBuildError {
	// What fails before the first step is the image itself: it could not be fetched or run.
	e := &EnvBuildError{Step: "base", Message: strings.Join(l.tail, "\n")}
	if l.cur >= 0 && l.cur < len(l.plan) {
		e.Step = l.plan[l.cur].Name
	}
	if e.Message == "" {
		e.Message = fallback
	}
	if len(e.Message) > 1200 {
		e.Message = "..." + e.Message[len(e.Message)-1200:]
	}
	return e
}

// envScriptLog copies a script's output to w, a line at a time, and follows its steps.
type envScriptLog struct {
	*envStepLog
	w   io.Writer
	buf bytes.Buffer
}

func (l *envScriptLog) Write(p []byte) (int, error) {
	l.buf.Write(p)
	for {
		line, err := l.buf.ReadString('\n')
		if err != nil {
			// Not a whole line yet.
			l.buf.Reset()
			l.buf.WriteString(line)
			return len(p), nil
		}
		l.take(line)
	}
}

func (l *envScriptLog) take(line string) {
	line = envLogLine(strings.TrimSuffix(line, "\n"))
	fmt.Fprintln(l.w, line)
	if m := envMarkerPattern.FindStringSubmatch(line); m != nil {
		var n int
		_, _ = fmt.Sscanf(m[1], "%d", &n)
		l.start(n - 1)
		return
	}
	l.line(line)
}

// RunEnvScript runs script through exec, which starts `sh -c script` in a sandbox and
// reports its exit code, and writes its output to log. A step that fails is an
// *EnvBuildError naming it.
func RunEnvScript(plan []EnvStep, script string, log io.Writer, exec func(script string, out io.Writer) (int, error)) error {
	sl := &envScriptLog{envStepLog: newEnvStepLog(plan), w: log}
	code, err := exec(script, sl)
	if err != nil {
		return err
	}
	if rest := envLogLine(sl.buf.String()); rest != "" {
		sl.take(rest)
	}
	if code != 0 {
		return sl.fail(fmt.Sprintf("the step exited with status %d", code))
	}
	return nil
}
