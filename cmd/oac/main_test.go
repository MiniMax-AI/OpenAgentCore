package main

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewInstallIsCoreAndMySQLOnly(t *testing.T) {
	env, err := newEnv("example/core:1", "0.0.0.0", "8080", "")
	if err != nil {
		t.Fatal(err)
	}
	text, err := renderCompose(env)
	if err != nil {
		t.Fatal(err)
	}
	// Unpublished, the internal RPC listens on loopback, so the server can say it is closed.
	for _, want := range []string{"name: oac-core", "  mysql:", "  server:", "-sandbox-provider=none", `"${OAC_HOST}:${OAC_WEB_PORT}:8080"`, `"-rpc-addr=127.0.0.1:8081"`,
		"- data:/var/lib/oac", "OAC_DATA_DIR: /var/lib/oac", "\n  data:\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("compose file lacks %q:\n%s", want, text)
		}
	}
	// The RPC ports stay closed until the operator asks for them.
	if strings.Contains(text, "OAC_RPC_PORT") || strings.Contains(text, "OAC_WORKER_PORT") {
		t.Errorf("a new install publishes an RPC port:\n%s", text)
	}
	if a, b := env.get("OAC_MASTER_KEY"), env.get("OAC_TOKEN_SECRET"); len(a) != 64 || a == b {
		t.Errorf("secrets are not distinct 32-byte values: %q %q", a, b)
	}
}

func TestExternalMySQLAndPublishedRPC(t *testing.T) {
	env, err := newEnv("example/core:1", "127.0.0.1", "9000", "oac:pw@tcp(db.internal:3306)/oac")
	if err != nil {
		t.Fatal(err)
	}
	env.set("OAC_RPC_PORT", "8081")
	text, err := renderCompose(env)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "mysql:") {
		t.Errorf("an external MySQL still starts a MySQL container:\n%s", text)
	}
	if got := env.get("OAC_MYSQL_DSN"); got != "oac:pw@tcp(db.internal:3306)/oac?parseTime=true&multiStatements=true" {
		t.Errorf("DSN = %q", got)
	}
	// Published, it listens on the number it is published under, which is the one the server reports.
	if !strings.Contains(text, `"${OAC_HOST}:${OAC_RPC_PORT}:${OAC_RPC_PORT}"`) || !strings.Contains(text, `"-rpc-addr=:${OAC_RPC_PORT}"`) || strings.Contains(text, "OAC_WORKER_PORT") {
		t.Errorf("only the RPC port should be published:\n%s", text)
	}
	if _, err := newEnv("example/core:1", "0.0.0.0", "8080", "not-a-dsn"); err == nil {
		t.Error("a malformed DSN was accepted")
	}
}

func TestEnvFileKeepsCommentsAndOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), envFile)
	before := "# note\nOAC_IMAGE=old\n\n#OAC_RPC_PORT=8081\nOAC_WEB_PORT=8080\n"
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := readEnv(path)
	if err != nil {
		t.Fatal(err)
	}
	if env.get("OAC_RPC_PORT") != "" {
		t.Error("a commented setting was read as set")
	}
	env.set("OAC_IMAGE", "new")
	if got, want := env.String(), strings.Replace(before, "old", "new", 1); got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestConsoleURLs(t *testing.T) {
	if got := consoleURLs("127.0.0.1", "9000"); len(got) != 1 || got[0] != "http://localhost:9000/ma/" {
		t.Errorf("loopback install: %v", got)
	}
	if got := consoleURLs("10.1.2.3", "8080"); len(got) != 2 || got[1] != "http://10.1.2.3:8080/ma/" {
		t.Errorf("fixed address: %v", got)
	}
}

func TestInstallLeavesAForeignDirectoryAlone(t *testing.T) {
	dir := t.TempDir()
	foreign := "OAC_IMAGE_CORE=ghcr.io/example/core@sha256:abc\n"
	if err := os.WriteFile(filepath.Join(dir, envFile), []byte(foreign), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeDocker(t, "exit 0")
	err := install([]string{"--install-dir", dir, "--image", "example/core:1"})
	if err == nil || !strings.Contains(err.Error(), "different installation") {
		t.Fatalf("err = %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, envFile)); string(got) != foreign {
		t.Errorf("the foreign .env was changed: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, composeFile)); err == nil {
		t.Error("a compose file was written into the foreign directory")
	}
}

func TestDockerSandboxIsOptIn(t *testing.T) {
	env, err := newEnv("example/core:1", "0.0.0.0", "8080", "")
	if err != nil {
		t.Fatal(err)
	}
	if text, _ := renderCompose(env); strings.Contains(text, "docker.sock") {
		t.Errorf("a new install gives the server the Docker socket:\n%s", text)
	}
	env.set("OAC_SANDBOX", "docker")
	text, err := renderCompose(env)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"/var/run/docker.sock:/var/run/docker.sock", "-sandbox-provider=docker", "-docker-image=${OAC_SANDBOX_IMAGE:-${OAC_IMAGE}}", "-docker-network=oac-core_sandbox", "-docker-scope=oac-core", "-sandbox-idle=30m", "networks: [default, sandbox]", "-worker-public-url=http://server:8082/rpc", "group_add:"} {
		if !strings.Contains(text, want) {
			t.Errorf("compose file lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "-sandbox-provider=none") {
		t.Errorf("both providers are set:\n%s", text)
	}
	env.set("OAC_SANDBOX", "podman")
	if _, err := renderCompose(env); err == nil {
		t.Error("an unknown sandbox was accepted")
	}
}

func TestEgressUpstreamInstallAndApply(t *testing.T) {
	const key = "OAC_EGRESS_UPSTREAM_PROXY"
	const upstream = "http://proxy.example.com:3128"
	const setting = `OAC_EGRESS_UPSTREAM_PROXY: "${OAC_EGRESS_UPSTREAM_PROXY:-}"`
	dir := filepath.Join(t.TempDir(), "core")
	fakeDocker(t, "exit 0")
	t.Setenv(key, upstream)
	t.Setenv("E2B_API_KEY", "test")
	t.Setenv("OAC_EGRESS_PUBLIC_ADDR", "server.example.com:8083")
	if err := install([]string{"--install-dir", dir, "--image", "example/core:1", "--sandbox", "e2b", "--host", "127.0.0.1", "--web-port", freePort(t)}); err != nil {
		t.Fatal(err)
	}
	env, err := loadInstall(dir)
	if err != nil || env.get(key) != upstream {
		t.Fatalf("the initial install did not save the upstream: %v", err)
	}
	env.set("OAC_PLUGINS", "feishu")
	env.set(key, "http://second.example.com:8080")
	if err := writeFile(filepath.Join(dir, envFile), env.String()); err != nil {
		t.Fatal(err)
	}
	if err := apply(dir); err != nil {
		t.Fatal(err)
	}
	rendered, err := os.ReadFile(filepath.Join(dir, composeFile))
	if err != nil {
		t.Fatal(err)
	}
	server, plugin, ok := strings.Cut(string(rendered), "\n  feishu:")
	if !ok || !strings.Contains(server, setting) || strings.Contains(plugin, key) {
		t.Error("only the server should receive the upstream from .env")
	}
	env.set("OAC_EGRESS_PUBLIC_ADDR", "")
	if _, err := renderCompose(env); err == nil || !strings.Contains(err.Error(), "OAC_EGRESS_PUBLIC_ADDR") {
		t.Errorf("missing E2B egress address: %v", err)
	}
	env.set("OAC_SANDBOX", "docker")
	if text, err := renderCompose(env); err != nil || !strings.Contains(text, setting) {
		t.Errorf("Docker server missing upstream: %v", err)
	}
	env.set(key, "http://user:password@proxy:3128")
	if _, err := renderCompose(env); err == nil || !strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "password") {
		t.Errorf("invalid upstream: %v", err)
	}
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return port
}

// fakeDocker puts a docker on PATH that runs the given shell script.
func fakeDocker(t *testing.T, script string) {
	t.Helper()
	fake := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(fake)+":/usr/bin:/bin")
}

func TestInstallRejectsBadFlagsBeforeTouchingDisk(t *testing.T) {
	fakeDocker(t, "exit 0")
	for _, args := range [][]string{
		{"--web-port", "http"},
		{"--web-port", "70000"},
		{"--sandbox", "podman"},
		{"--host", "localhost"},
		{"--host", "::1"},
		{"--mysql-dsn", "localhost"},
		{"--mysql-dsn", "oac:pw@db:3306/oac"},
		{"--mysql-dsn", "mysql://oac:pw@db:3306/oac"},
		{"core"},
	} {
		dir := filepath.Join(t.TempDir(), "core")
		if err := install(append([]string{"--install-dir", dir, "--image", "example/core:1"}, args...)); err == nil {
			t.Errorf("%v was accepted", args)
		}
		if _, err := os.Stat(dir); err == nil {
			t.Errorf("%v left an install directory behind", args)
		}
	}
}

func TestSecondInstallOnTheSameHostIsRefused(t *testing.T) {
	// The first install's containers answer `docker ps` with their directory.
	fakeDocker(t, `[ "$1" = ps ] && echo /srv/first; exit 0`)
	dir := filepath.Join(t.TempDir(), "second")
	err := install([]string{"--install-dir", dir, "--image", "example/core:1", "--host", "127.0.0.1", "--web-port", freePort(t)})
	if err == nil || !strings.Contains(err.Error(), "/srv/first") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("the refused install wrote its directory")
	}
}

func TestOrphanedDatabaseVolumeIsNotAdopted(t *testing.T) {
	fakeDocker(t, `[ "$1" = volume ] && echo oac-core_mysql; exit 0`)
	dir := filepath.Join(t.TempDir(), "core")
	err := install([]string{"--install-dir", dir, "--image", "example/core:1", "--host", "127.0.0.1", "--web-port", freePort(t)})
	if err == nil || !strings.Contains(err.Error(), "oac-core_mysql") {
		t.Fatalf("err = %v", err)
	}
	// An external database has no local volume to collide with.
	if err := install([]string{"--install-dir", dir, "--image", "example/core:1", "--host", "127.0.0.1", "--web-port", freePort(t), "--mysql-dsn", "u:p@tcp(db:3306)/oac"}); err != nil {
		t.Fatalf("install with an external database: %v", err)
	}
}

func TestInstallTwiceKeepsSecretsAndPurgeKeepsOtherFiles(t *testing.T) {
	fakeDocker(t, "exit 0")
	dir := filepath.Join(t.TempDir(), "core")
	args := []string{"--install-dir", dir, "--image", "example/core:1", "--host", "127.0.0.1", "--web-port", freePort(t)}
	if err := install(args); err != nil {
		t.Fatal(err)
	}
	first, _ := readEnv(filepath.Join(dir, envFile))
	if err := install(append(args[:2:2], "--image", "example/core:2", "--web-port", "9")); err != nil {
		t.Fatal(err)
	}
	second, _ := readEnv(filepath.Join(dir, envFile))
	if second.get("OAC_MASTER_KEY") != first.get("OAC_MASTER_KEY") || second.get("OAC_WEB_PORT") != first.get("OAC_WEB_PORT") {
		t.Error("a rerun changed the secrets or the settings")
	}
	if second.get("OAC_IMAGE") != "example/core:2" {
		t.Errorf("a rerun did not move the image: %q", second.get("OAC_IMAGE"))
	}

	mine := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(mine, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"uninstall", "--purge", "--install-dir", dir}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(mine); err != nil {
		t.Error("purge deleted a file oac did not write")
	}
	if _, err := os.Stat(filepath.Join(dir, envFile)); err == nil {
		t.Error("purge left the settings behind")
	}
}

// The images built for environments go with the install on --purge, and stay without it.
// After the sandbox is switched off they count as what `oac prune` deletes.
func TestEnvironmentImagesAreRemovedWithTheInstall(t *testing.T) {
	tmp := t.TempDir()
	log, left := filepath.Join(tmp, "docker.log"), filepath.Join(tmp, "images")
	// A docker with three images, each built on the one before: it lists them all and
	// removes only the one nothing is built on, refusing the others.
	fakeDocker(t, `echo "$*" >> `+log+`
if [ "$1 $2" = "image ls" ]; then cat `+left+`; fi
if [ "$1 $2" = "image rm" ]; then
  top=$(tail -n 1 `+left+`); sed -i '$d' `+left+`
  [ -s `+left+` ] && { echo "conflict: unable to delete $(head -n 1 `+left+`) - image has dependent child images"; exit 1; }
fi
exit 0`)
	calls := func() string {
		raw, _ := os.ReadFile(log)
		os.Remove(log)
		os.WriteFile(left, []byte("sha256:aa\nsha256:bb\nsha256:cc\n"), 0o644)
		return string(raw)
	}
	calls()
	dir := filepath.Join(t.TempDir(), "core")
	if err := install([]string{"--install-dir", dir, "--image", "example/core:1", "--host", "127.0.0.1", "--web-port", freePort(t)}); err != nil {
		t.Fatal(err)
	}
	if got := calls(); !strings.Contains(got, "image ls -q --filter label=oac.scope=oac-core\n") || strings.Contains(got, "image rm") {
		t.Errorf("apply without the Docker sandbox: it looks for images an earlier setting left and removes none:\n%s", got)
	}
	const all = "image ls -a -q --filter label=oac.scope=oac-core\n"
	removed := all + "image rm -f sha256:aa sha256:bb sha256:cc\n" + all + "image rm -f sha256:aa sha256:bb\n" + all + "image rm -f sha256:aa\n" + all
	if err := run([]string{"prune", "--install-dir", dir}); err != nil {
		t.Fatal(err)
	}
	if got := calls(); !strings.Contains(got, removed) {
		t.Errorf("prune left images:\n%s", got)
	}
	if err := run([]string{"uninstall", "--install-dir", dir}); err != nil {
		t.Fatal(err)
	}
	if got := calls(); strings.Contains(got, "image rm") {
		t.Errorf("uninstall without --purge removed images:\n%s", got)
	}
	if err := run([]string{"uninstall", "--purge", "--install-dir", dir}); err != nil {
		t.Fatal(err)
	}
	if got := calls(); !strings.Contains(got, removed) {
		t.Errorf("uninstall --purge left images:\n%s", got)
	}
}

// What docker will not remove is an error with docker's own words, not an endless loop.
func TestRemovingSandboxesStopsWhenDockerRemovesNothing(t *testing.T) {
	fakeDocker(t, `[ "$1" = ps ] && echo abc123; [ "$1" = rm ] && { echo "container abc123 is locked"; exit 1; }; exit 0`)
	if err := removeSandboxes(false, true); err == nil || err.Error() != "remove sandbox containers: container abc123 is locked" {
		t.Fatalf("err = %v", err)
	}
	fakeDocker(t, `[ "$1" = ps ] && echo abc123; exit 0`)
	if err := removeSandboxes(false, true); err == nil || !strings.Contains(err.Error(), "docker removed abc123 and still lists them") {
		t.Fatalf("err = %v", err)
	}
}

func TestCommandsRefuseADirectoryOacDidNotInstall(t *testing.T) {
	fakeDocker(t, "exit 0")
	dir := t.TempDir()
	for _, name := range []string{envFile, composeFile} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("FOO=bar\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"apply"}, {"status"}, {"uninstall", "--purge"}} {
		if err := run(append(args, "--install-dir", dir)); err == nil {
			t.Errorf("%v ran against a foreign directory", args)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, composeFile)); err != nil {
		t.Error("a foreign compose file was removed")
	}
}

// oac and Compose read the same .env, so they must agree on what a hand-edited line means.
func TestEnvIsReadTheWayComposeReadsIt(t *testing.T) {
	env := &envSet{lines: []string{
		`OAC_SANDBOX=`,
		`export OAC_HOST="127.0.0.1"`,
		"OAC_WEB_PORT='9000' \r",
		`OAC_SANDBOX = docker # runs commands in containers`,
		` OAC_RPC_PORT=8081`,
		`#OAC_WORKER_PORT=8082`,
	}}
	for key, want := range map[string]string{"OAC_HOST": "127.0.0.1", "OAC_WEB_PORT": "9000", "OAC_SANDBOX": "docker", "OAC_RPC_PORT": "8081", "OAC_WORKER_PORT": ""} {
		if got := env.get(key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
	env.set("OAC_HOST", "0.0.0.0")
	if got := env.get("OAC_HOST"); got != "0.0.0.0" || len(env.lines) != 6 {
		t.Errorf("set did not replace the existing line: %q", env.lines)
	}

	withDollar, err := newEnv("example/core:1", "0.0.0.0", "8080", "u:p$ss@tcp(db:3306)/oac")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(withDollar.String(), "OAC_MYSQL_DSN='u:p$ss@tcp(db:3306)/oac?") {
		t.Errorf("a $ in the DSN is open to expansion by Compose:\n%s", withDollar)
	}
	if got := withDollar.get("OAC_MYSQL_DSN"); !strings.HasPrefix(got, "u:p$ss@tcp") {
		t.Errorf("DSN read back as %q", got)
	}
	if _, err := newEnv("example/core:1", "0.0.0.0", "8080", "u:it's@tcp(db:3306)/oac"); err == nil {
		t.Error("a DSN that cannot be quoted was accepted")
	}
}

func TestInstallNeedsAnEmptyDirectory(t *testing.T) {
	fakeDocker(t, "exit 0")
	dir := t.TempDir()
	theirs := filepath.Join(dir, composeFile)
	if err := os.WriteFile(theirs, []byte("services: {web: {image: nginx}}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := install([]string{"--install-dir", dir, "--image", "example/core:1", "--host", "127.0.0.1", "--web-port", freePort(t)})
	if err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("err = %v", err)
	}
	if got, _ := os.ReadFile(theirs); !strings.Contains(string(got), "nginx") {
		t.Errorf("a compose file oac did not write was replaced: %s", got)
	}
}

func TestAFirstInstallThatFailsLeavesNothing(t *testing.T) {
	fakeDocker(t, `[ "$1" = compose ] && [ "$6" = up ] && exit 1; exit 0`)
	dir := filepath.Join(t.TempDir(), "core")
	args := []string{"--install-dir", dir, "--image", "example/core:1", "--host", "127.0.0.1", "--web-port", freePort(t)}
	if err := install(args); err == nil {
		t.Fatal("install reported success although the containers did not start")
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("the failed install left its directory, so a rerun would keep its settings")
	}
}

// Compose prefers a shell variable over .env, and takes its project from the shell too.
func TestComposeRunsWithTheSettingsFileNotTheShell(t *testing.T) {
	log := filepath.Join(t.TempDir(), "calls")
	fakeDocker(t, `echo "$* key=$OAC_MASTER_KEY project=$COMPOSE_PROJECT_NAME path=${PATH:+set}" >> `+log)
	t.Setenv("OAC_MASTER_KEY", "from-the-shell")
	t.Setenv("COMPOSE_PROJECT_NAME", "someone-elses")
	dir := filepath.Join(t.TempDir(), "core")
	if err := install([]string{"--install-dir", dir, "--image", "example/core:1", "--host", "127.0.0.1", "--web-port", freePort(t)}); err != nil {
		t.Fatal(err)
	}
	calls, _ := os.ReadFile(log)
	up := ""
	for _, line := range strings.Split(string(calls), "\n") {
		if strings.HasPrefix(line, "compose ") && strings.Contains(line, " up ") {
			up = line
		}
	}
	if !strings.HasPrefix(up, "compose -p oac-core -f compose.yaml up ") || !strings.HasSuffix(up, "key= project= path=set") {
		t.Errorf("compose up ran as %q", up)
	}
}

func TestAnUnrelatedEnvBesideTheBinaryIsNotAnInstall(t *testing.T) {
	fakeDocker(t, "exit 0")
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := install([]string{"--image", "example/core:1", "--host", "127.0.0.1", "--web-port", freePort(t)}); err != nil {
		t.Fatal(err)
	}
	// The test binary's own directory stands in for "a project with its own .env".
	exe, _ := os.Executable()
	theirs := filepath.Join(filepath.Dir(exe), envFile)
	if err := os.WriteFile(theirs, []byte("DATABASE_URL=x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(theirs)
	got, err := findInstall("")
	if err != nil || got != filepath.Join(home, ".oac", "core") {
		t.Errorf("findInstall = %q, %v", got, err)
	}
	if _, err := findInstall(filepath.Dir(exe)); err == nil {
		t.Error("a directory named explicitly was accepted although oac did not install it")
	}
}

// MicroSandbox is the other kind an install can run: the server gets /dev/kvm and a volume
// for the microVMs' files, and not the Docker socket.
func TestMicroSandboxInstall(t *testing.T) {
	env, err := newEnv("example/core:1", "127.0.0.1", "8080", "oac:pw@tcp(db.internal:3306)/oac")
	if err != nil {
		t.Fatal(err)
	}
	env.set("OAC_SANDBOX", "microsandbox")
	text, err := renderCompose(env)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"-sandbox-provider=microsandbox", "-msb-image=${OAC_SANDBOX_IMAGE:-${OAC_IMAGE}}", `devices: ["/dev/kvm"]`, "msb:/var/lib/oac-msb", "\nvolumes:\n  msb:\n"} {
		if !strings.Contains(text, want) {
			t.Errorf("compose file lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "docker.sock") || strings.Contains(text, "mysql:") {
		t.Errorf("a MicroSandbox install with its own database has the Docker socket or a MySQL volume:\n%s", text)
	}
	env.set("OAC_SANDBOX", "firecracker")
	if _, err := renderCompose(env); err == nil {
		t.Error("an unknown sandbox kind was accepted")
	}
}

// E2B sandboxes run in the user's E2B account: the server gets the key and a name for this
// install's sandboxes there, and nothing of the host.
func TestE2BInstall(t *testing.T) {
	env, err := newEnv("example/core:1", "127.0.0.1", "8080", "")
	if err != nil {
		t.Fatal(err)
	}
	env.set("OAC_SANDBOX", "e2b")
	text, err := renderCompose(env)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"-sandbox-provider=e2b", "-sandbox-idle=5m", `OAC_E2B_ARCHIVE_AFTER: "${OAC_E2B_ARCHIVE_AFTER:-}"`, "-e2b-template=${OAC_SANDBOX_IMAGE:-}", "-e2b-image=${OAC_IMAGE}", "-e2b-scope=" + e2bScope(env), `E2B_API_KEY: "${E2B_API_KEY}"`, `E2B_API_URL: "${E2B_API_URL:-}"`, `E2B_SANDBOX_URL: "${E2B_SANDBOX_URL:-}"`, `E2B_ACCESS_TOKEN: "${E2B_ACCESS_TOKEN:-}"`} {
		if !strings.Contains(text, want) {
			t.Errorf("compose file lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, "docker.sock") || strings.Contains(text, "/dev/kvm") || strings.Contains(text, "worker-public-url") {
		t.Errorf("an E2B install is given part of the host, or asks for an address:\n%s", text)
	}
	// Two installs that share an E2B account must not see each other's sandboxes.
	other, _ := newEnv("example/core:1", "127.0.0.1", "8080", "")
	if a, b := e2bScope(env), e2bScope(other); a == b || !strings.HasPrefix(a, "oac-core-") {
		t.Errorf("scopes %q and %q: want distinct names of this install", a, b)
	}
	if strings.Contains(text, "-egress-addr") || strings.Contains(text, ":8083\"") {
		t.Errorf("an E2B install without a proxy address publishes the proxy:\n%s", text)
	}
	// With the address at which its sandboxes reach this host, the proxy listens there.
	env.set("OAC_EGRESS_PUBLIC_ADDR", "10.0.0.5:18083")
	text, err = renderCompose(env)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"-egress-addr=:8083", "-egress-public-addr=${OAC_EGRESS_PUBLIC_ADDR}", `"${OAC_HOST}:18083:8083"`} {
		if !strings.Contains(text, want) {
			t.Errorf("compose file lacks %q:\n%s", want, text)
		}
	}
	env.set("OAC_EGRESS_PUBLIC_ADDR", "no-port")
	if _, err := renderCompose(env); err == nil || !strings.Contains(err.Error(), "OAC_EGRESS_PUBLIC_ADDR") {
		t.Errorf("an address without a port: err = %v", err)
	}
	env.set("OAC_SANDBOX", "")
	if text, _ := renderCompose(env); strings.Contains(text, "E2B_API_KEY") {
		t.Errorf("an install without E2B passes the key to the server:\n%s", text)
	}
}
