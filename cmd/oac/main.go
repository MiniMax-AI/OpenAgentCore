// Command oac installs and manages one OpenAgentCore core on a Docker host: the
// oac-server container and, unless an external MySQL is given, a MySQL container.
// Sandboxes, more runners, load balancers and monitoring are attached afterwards.
// It also uses a server, this one or another, over the API: see client.go.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/template"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/egress"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
	"github.com/go-sql-driver/mysql"
)

// version is the release tag, set with -ldflags at release time.
var version = "dev"

const (
	imageRepo = "ghcr.io/minimax-ai/openagentcore/core"
	// project is the Compose project of the one core a Docker host can hold. It is passed to
	// every compose call, so neither the shell nor an edited .env can point oac elsewhere.
	project      = "oac-core"
	dockerSocket = "/var/run/docker.sock"
	kvmDevice    = "/dev/kvm"
	envFile      = ".env"
	composeFile  = "compose.yaml"
	usageHead    = `Usage: oac <command>

Install and manage a server on this Docker host:

  install     Install the core and start it (rerun to upgrade)
  apply       Restart with the settings in .env
  status      Show the containers and the Console address
  logs        Follow the logs
  prune       Delete the workspaces of a sandbox kind this install no longer runs
  migrate     Move all data to another install and check it arrived:
              ssh <old host> <dir>/oac migrate export | oac migrate import
  uninstall   Stop and remove the containers (--purge also deletes data and settings)
  plugin      List the plugins; "plugin enable feishu" and "plugin disable feishu" switch one

Use a server, on this machine or another:

  login                         Sign in to a server and keep the credential in a profile
  logout                        Forget the credential
  profile [list|use|delete]     The stored profiles: a server and a credential each
  space [list | use <space>]    Show or switch the space an account acts in
  sessions run [message]        Start or continue a session and print what happens
  <resource> <command>          One command for each operation of the API. Resources:
`
	usageTail = `  api [METHOD] <path>           Send any request
  open [page]                   Open a Console page in the browser
  completion <bash|zsh>         Print a shell completion script
  feishu add                    Connect an agent to Feishu: scan the code it shows, and the
                                bot it creates answers in private chats and where it is
                                mentioned. Needs the feishu plugin. Also: feishu ls,
                                feishu set <bot>, feishu rm <bot>

  "oac <resource> --help" lists a resource's commands, and "oac <command> --help" shows the
  arguments, the flags and an example of one. A list prints as a table and anything else
  as JSON; --json prints JSON always. The exit status is 0, or 1 with the reason and the
  next step on stderr.

`
)

// usageText is the help of the command itself.
func usageText() string {
	var b strings.Builder
	b.WriteString(usageHead)
	const indent = "                                "
	line := indent
	for i, r := range resources() {
		if i > 0 {
			line += ","
			if len(line)+len(r) > 88 {
				b.WriteString(line + "\n")
				line = indent[1:]
			}
			line += " "
		}
		line += r
	}
	b.WriteString(line + "\n")
	return b.String() + usageTail + connHelp
}

//go:embed compose.yaml.tmpl
var composeTemplate string

func main() {
	err := run(os.Args[1:])
	var exit exitError
	if errors.As(err, &exit) {
		os.Exit(int(exit))
	}
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "oac:", err)
		os.Exit(1)
	}
}

// parse rejects a stray word: the flag package stops at it and would ignore every flag after.
func parse(fs *flag.FlagSet, args []string) error {
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	return nil
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New(usageText())
	}
	switch args[0] {
	case "install":
		return install(args[1:])
	case "apply", "status", "logs", "prune", "uninstall":
		fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
		dir := fs.String("install-dir", "", "installation directory (default: where this oac is, or ~/.oac/core)")
		purge := false
		if args[0] == "uninstall" {
			fs.BoolVar(&purge, "purge", false, "also delete the database volume and the installation directory")
		}
		if err := parse(fs, args[1:]); err != nil {
			return err
		}
		home, err := findInstall(*dir)
		if err != nil {
			return err
		}
		switch args[0] {
		case "apply":
			return apply(home)
		case "status":
			if err := compose(home, "ps"); err != nil {
				return err
			}
			env, err := loadInstall(home)
			if err != nil {
				return err
			}
			fmt.Println("\nConsole:", strings.Join(consoleURLs(env.get("OAC_HOST"), env.get("OAC_WEB_PORT")), "  or  "))
			return nil
		case "logs":
			return compose(home, "logs", "--tail", "100", "-f")
		case "prune":
			return prune(home)
		default:
			return uninstall(home, purge)
		}
	case "plugin":
		return plugin(args[1:])
	case "migrate":
		return migrateCommand(args[1:])
	case "version", "--version":
		fmt.Println(version)
		return nil
	case "help", "-h", "--help":
		if len(args) > 1 { // "oac help agents list" is "oac agents list --help"
			return clientCommand(args[1], append(args[2:], "--help"))
		}
		fmt.Fprintln(stdout, usageText())
		return nil
	}
	return clientCommand(args[0], args[1:])
}

func install(args []string) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	dir := fs.String("install-dir", "", "absolute installation directory (default ~/.oac/core)")
	host := fs.String("host", "0.0.0.0", "address the Console and API listen on")
	port := fs.String("web-port", "8080", "host port of the Console and API")
	dsn := fs.String("mysql-dsn", "", "use this MySQL 8.0 instead of starting one, e.g. user:pass@tcp(db:3306)/oac")
	image := fs.String("image", "", "core image to run instead of the released one")
	tag := fs.String("version", "", "release tag to install (default: the tag of this oac)")
	sandbox := fs.String("sandbox", "", "also set up a sandbox: docker, microsandbox or e2b (default: none, add one later)")
	if err := parse(fs, args); err != nil {
		return err
	}
	home := *dir
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		home = filepath.Join(user, ".oac", "core")
	}
	if !filepath.IsAbs(home) {
		return fmt.Errorf("--install-dir must be an absolute path, got %q", home)
	}
	if n, err := strconv.Atoi(*port); err != nil || n < 1 || n > 65535 {
		return fmt.Errorf("--web-port must be a port number, got %q", *port)
	}
	if !validSandbox(*sandbox) {
		return fmt.Errorf("--sandbox must be docker, microsandbox, e2b or none, got %q", *sandbox)
	}
	// Compose publishes ports on an IP address only; bracketed IPv6 is not handled here.
	if ip := net.ParseIP(*host); ip == nil || ip.To4() == nil {
		return fmt.Errorf("--host must be an IPv4 address such as 0.0.0.0 or 127.0.0.1, got %q", *host)
	}
	if err := checkDocker(); err != nil {
		return err
	}

	ref := *image
	if ref == "" {
		t := *tag
		if t == "" || t == "latest" {
			t = version
		}
		if t == "dev" {
			return errors.New("this oac is a development build with no released image; pass --image <ref>")
		}
		ref = imageRepo + ":" + t
	}

	envPath := filepath.Join(home, envFile)
	env, err := loadInstall(home)
	previous := ""
	switch {
	case err == nil:
		// An existing install keeps its settings and secrets; only the image moves.
		previous = env.get("OAC_IMAGE")
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "host" || f.Name == "web-port" || f.Name == "mysql-dsn" || f.Name == "sandbox" {
				fmt.Printf("--%s is ignored for an existing install. Edit %s and run `oac apply`.\n", f.Name, envPath)
			}
		})
		env.set("OAC_IMAGE", ref)
	case errors.Is(err, os.ErrNotExist):
		if entries, _ := os.ReadDir(home); len(entries) > 0 {
			return fmt.Errorf("%s is not empty. Choose an empty or new directory with --install-dir", home)
		}
		if env, err = newEnv(ref, *host, *port, *dsn); err != nil {
			return err
		}
		if err := checkNoOtherInstall(*dsn == ""); err != nil {
			return err
		}
		l, lerr := net.Listen("tcp", net.JoinHostPort(*host, *port))
		if errors.Is(lerr, syscall.EADDRINUSE) {
			return fmt.Errorf("port %s is not free on %s. Rerun with --web-port <port>", *port, *host)
		}
		if lerr != nil {
			return fmt.Errorf("cannot listen on --host %s: %v", *host, lerr)
		}
		l.Close()
		if *sandbox != "" && *sandbox != "none" {
			env.set("OAC_SANDBOX", *sandbox)
		}
		if *sandbox == "docker" || *sandbox == "e2b" {
			if proxy := os.Getenv("OAC_EGRESS_UPSTREAM_PROXY"); proxy != "" {
				if _, err := egress.UpstreamAddress(proxy); err != nil {
					return err
				}
				env.set("OAC_EGRESS_UPSTREAM_PROXY", proxy)
			}
		}
		if *sandbox == "e2b" {
			if os.Getenv("E2B_API_KEY") == "" {
				return errors.New("--sandbox e2b needs the API key of your E2B account: run this command with E2B_API_KEY set")
			}
			for _, key := range e2bSettings {
				if v := os.Getenv(key); v != "" {
					env.set(key, v)
				}
			}
		}
		if err := os.MkdirAll(home, 0o700); err != nil {
			return err
		}
	default:
		return err
	}
	if err := writeFile(envPath, env.String()); err != nil {
		return err
	}
	if err := copySelf(filepath.Join(home, "oac")); err != nil {
		return err
	}
	if err := apply(home); err != nil {
		if previous == "" {
			// A first install that did not come up leaves nothing behind, so a rerun with
			// other flags starts clean instead of finding settings it then keeps.
			_ = compose(home, "down", "--volumes")
			removeFiles(home)
			return fmt.Errorf("%w\nNothing was installed", err)
		}
		if previous != ref {
			return fmt.Errorf("%w\nThe image before this upgrade was %s; set OAC_IMAGE back to it in %s and run `oac apply` to return", err, previous, envPath)
		}
		return err
	}
	next := "Open the Console and create an account; it walks you through the first agent."
	if previous != "" {
		next = "Settings and data are unchanged; the image is now " + ref + "."
	}
	fmt.Printf(`
OpenAgentCore is running.

  Console   %s
  Settings  %s
  Manage    %s status | logs | apply | uninstall

%s
%s
`, strings.Join(consoleURLs(env.get("OAC_HOST"), env.get("OAC_WEB_PORT")), "  or  "), envPath, filepath.Join(home, "oac"), next, sandboxLine(env))
	return nil
}

func sandboxLine(env *envSet) string {
	switch env.get("OAC_SANDBOX") {
	case "docker":
		return "Agents run commands in Docker containers on this machine."
	case "microsandbox":
		return "Agents run commands in microVMs on this machine."
	case "e2b":
		return "Agents run commands in sandboxes in your E2B account."
	}
	return "No sandbox is attached, so agents cannot run commands or edit files yet.\nTo use Docker on this machine, set OAC_SANDBOX=docker in the settings file and run `oac apply`."
}

// apply writes compose.yaml from .env and brings the containers to that state.
func apply(home string) error {
	env, err := loadInstall(home)
	if err != nil {
		return err
	}
	text, err := renderCompose(env)
	if err != nil {
		return err
	}
	if err := writeFile(filepath.Join(home, composeFile), text); err != nil {
		return err
	}
	if env.get("OAC_SANDBOX") == "docker" {
		// Compose would create a directory at a missing bind-mount source.
		if _, err := os.Stat(dockerSocket); err != nil {
			return fmt.Errorf("OAC_SANDBOX=docker needs the Docker socket at %s, which is not there. Rootless and remote Docker are not supported", dockerSocket)
		}
	}
	if env.get("OAC_SANDBOX") == "microsandbox" {
		if runtime.GOARCH != "amd64" {
			return errors.New("OAC_SANDBOX=microsandbox needs an amd64 host; the microVM runtime does not exist for " + runtime.GOARCH + ". Use OAC_SANDBOX=docker")
		}
		if _, err := os.Stat(kvmDevice); err != nil {
			return fmt.Errorf("OAC_SANDBOX=microsandbox needs %s, which is not there. Turn on virtualization (KVM) for this host, or use OAC_SANDBOX=docker", kvmDevice)
		}
	}
	if env.get("OAC_SANDBOX") == "e2b" && env.get("E2B_API_KEY") == "" {
		return errors.New("OAC_SANDBOX=e2b needs E2B_API_KEY in the settings file: the API key of your E2B account")
	}
	if err := compose(home, "up", "-d", "--wait", "--remove-orphans"); err != nil {
		return fmt.Errorf("the core did not start; the output above and `%s logs` say why", filepath.Join(home, "oac"))
	}
	if env.get("OAC_SANDBOX") != "docker" {
		// Nothing manages the sandboxes of a setting that was just turned off.
		if err := removeSandboxes(false, true); err != nil {
			return err
		}
	}
	if old := oldWorkspaces(env); len(old) > 0 {
		if env.get("OAC_SANDBOX") != "" {
			fmt.Printf("Sessions that ran in %s sandboxes continue in the new kind with an empty /workspace.\n", strings.Join(old, " and "))
		}
		fmt.Printf("Their old files are kept in case you switch back. `%s prune` deletes them.\n", filepath.Join(home, "oac"))
	}
	return nil
}

// oldWorkspaces names the sandbox kinds whose session files are on this host although the
// install no longer runs them.
func oldWorkspaces(env *envSet) []string {
	list := func(what, filter string) bool {
		out, _ := exec.Command("docker", what, "ls", "-q", "--filter", filter).Output()
		return len(bytes.TrimSpace(out)) > 0
	}
	has := func(filter string) bool { return list("volume", filter) }
	var kinds []string
	// An environment's image is the other thing Docker sandboxes leave on the host.
	if env.get("OAC_SANDBOX") != "docker" && (has("label=oac.scope="+project) || list("image", "label=oac.scope="+project)) {
		kinds = append(kinds, "Docker")
	}
	if env.get("OAC_SANDBOX") != "microsandbox" && has("name=^"+project+"_msb$") {
		kinds = append(kinds, "MicroSandbox")
	}
	if env.get("OAC_SANDBOX") != "e2b" {
		if n, _ := e2bSandboxes(env, false); n > 0 {
			kinds = append(kinds, "E2B")
		}
	}
	return kinds
}

// e2bSettings are what `--sandbox e2b` takes from the environment it runs in.
var e2bSettings = []string{"E2B_API_KEY", "E2B_API_URL", "E2B_SANDBOX_URL", "E2B_ACCESS_TOKEN", "OAC_E2B_ARCHIVE_AFTER", "OAC_SANDBOX_IMAGE", "OAC_EGRESS_PUBLIC_ADDR"}

// e2bScope names this install's sandboxes in the E2B account, which other installs may
// share. It follows from a secret of the install, so it needs no setting of its own.
func e2bScope(env *envSet) string {
	sum := sha256.Sum256([]byte("e2b-scope:" + env.get("OAC_TOKEN_SECRET")))
	return project + "-" + hex.EncodeToString(sum[:6])
}

// e2bSandboxes counts this install's sandboxes in the E2B account, and with remove kills
// them, paused ones and their files included. Without a key there is nothing to ask.
func e2bSandboxes(env *envSet, remove bool) (int, error) {
	if env.get("E2B_API_KEY") == "" {
		return 0, nil
	}
	p, err := sandbox.NewE2BProvider(sandbox.E2BConfig{
		APIKey: env.get("E2B_API_KEY"), AccessToken: env.get("E2B_ACCESS_TOKEN"),
		APIURL: env.get("E2B_API_URL"), SandboxURL: env.get("E2B_SANDBOX_URL"), Scope: e2bScope(env),
	})
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if remove {
		return p.Purge(ctx)
	}
	return p.Count(ctx)
}

// prune deletes those files.
func prune(home string) error {
	env, err := loadInstall(home)
	if err != nil {
		return err
	}
	old := oldWorkspaces(env)
	if len(old) == 0 {
		fmt.Println("Nothing to delete: this host has no workspaces of a sandbox kind the install no longer runs.")
		return nil
	}
	if env.get("OAC_SANDBOX") != "docker" {
		if err := removeSandboxes(true, true); err != nil {
			return err
		}
	}
	if env.get("OAC_SANDBOX") != "microsandbox" {
		if err := removeMicroVMFiles(); err != nil {
			return fmt.Errorf("%v. Run `%s apply` first if .env was just changed", err, filepath.Join(home, "oac"))
		}
	}
	if env.get("OAC_SANDBOX") != "e2b" {
		if _, err := e2bSandboxes(env, true); err != nil {
			return fmt.Errorf("remove the E2B sandboxes: %w", err)
		}
	}
	fmt.Printf("Deleted the workspaces of the earlier %s sandboxes.\n", strings.Join(old, " and "))
	return nil
}

// removeMicroVMFiles deletes the volume that holds the microVMs' files. A Compose file that
// no longer runs microVMs does not name it, so `compose down --volumes` leaves it.
func removeMicroVMFiles() error {
	out, err := exec.Command("docker", "volume", "rm", project+"_msb").CombinedOutput()
	if err != nil && !bytes.Contains(bytes.ToLower(out), []byte("no such volume")) {
		return fmt.Errorf("remove the microVM files: %s", strings.TrimSpace(string(out)))
	}
	return nil
}

// removeSandboxes deletes this install's sandbox containers and their network, and with
// workspaces also the files of every session and the images built for environments. The
// server must not be running the Docker provider while this runs, or it would start them
// again.
// removeSandboxes removes the sandbox containers; with network, their network, which a
// stopped server still joins; with workspaces, their volumes and images.
func removeSandboxes(workspaces, network bool) error {
	remove := func(kind string, list, rm []string) error {
		// The layers of an image are images too, and one that another is built on cannot
		// be removed before it. So what is listed is removed, and the list read again,
		// until it is empty or stops changing.
		for last, refused := "", ""; ; {
			out, err := exec.Command("docker", append(list, "-q", "--filter", "label=oac.scope="+project)...).Output()
			if err != nil {
				return fmt.Errorf("list sandbox %ss: %w", kind, err)
			}
			ids := strings.Fields(string(out))
			slices.Sort(ids)
			ids = slices.Compact(ids)
			if len(ids) == 0 {
				return nil
			}
			if strings.Join(ids, " ") == last {
				return fmt.Errorf("remove sandbox %ss: %s", kind, firstOf(refused, "docker removed "+last+" and still lists them"))
			}
			last = strings.Join(ids, " ")
			out, _ = exec.Command("docker", append(rm, ids...)...).CombinedOutput()
			refused = strings.TrimSpace(string(out))
		}
	}
	if err := remove("container", []string{"ps", "-a"}, []string{"rm", "-f"}); err != nil {
		return err
	}
	if network {
		// Absent when the sandbox was never on.
		_ = exec.Command("docker", "network", "rm", project+"_sandbox").Run()
	}
	if !workspaces {
		return nil
	}
	if err := remove("volume", []string{"volume", "ls"}, []string{"volume", "rm"}); err != nil {
		return err
	}
	return remove("image", []string{"image", "ls", "-a"}, []string{"image", "rm", "-f"})
}

func uninstall(home string, purge bool) error {
	env, err := loadInstall(home)
	if err != nil {
		return err
	}
	// The server goes first so it cannot start sandboxes while they are removed.
	if err := compose(home, "stop"); err != nil {
		return err
	}
	if err := removeSandboxes(purge, true); err != nil {
		return err
	}
	args := []string{"down"}
	if purge {
		args = append(args, "--volumes")
	}
	if err := compose(home, args...); err != nil {
		return err
	}
	if !purge {
		fmt.Printf("Stopped. Data and settings are kept in %s; `%s apply` starts it again.\n", home, filepath.Join(home, "oac"))
		return nil
	}
	if err := removeMicroVMFiles(); err != nil {
		return err
	}
	// The settings file is the only record of which E2B sandboxes are this install's, so
	// it stays until they are gone.
	if _, err := e2bSandboxes(env, true); err != nil {
		return fmt.Errorf("the containers are removed, but not the sandboxes in the E2B account: %w. Run this command again to finish", err)
	}
	if !removeFiles(home) {
		fmt.Printf("Removed the install. %s holds other files and is kept.\n", home)
	}
	return nil
}

// removeFiles deletes what oac wrote in home. Anything else there is not ours, so the
// directory itself goes only when that leaves it empty; it reports whether it did.
func removeFiles(home string) bool {
	for _, name := range []string{envFile, composeFile, "oac"} {
		os.Remove(filepath.Join(home, name))
	}
	return os.Remove(home) == nil
}

func renderCompose(env *envSet) (string, error) {
	tmpl, err := template.New("compose").Parse(composeTemplate)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	if !validSandbox(env.get("OAC_SANDBOX")) {
		return "", fmt.Errorf("OAC_SANDBOX must be docker, microsandbox, e2b or empty, got %q", env.get("OAC_SANDBOX"))
	}
	// The server tells administrators where its internal RPC listens. Inside the container
	// that is the port it is published on, or loopback while it is not published.
	rpcAddr := "127.0.0.1:8081"
	if env.get("OAC_RPC_PORT") != "" {
		rpcAddr = ":${OAC_RPC_PORT}"
	}
	// E2B sandboxes reach the egress proxy at this address, whose port is published.
	egressPort := ""
	if addr := env.get("OAC_EGRESS_PUBLIC_ADDR"); addr != "" && env.get("OAC_SANDBOX") == "e2b" {
		_, port, err := net.SplitHostPort(addr)
		if n, perr := strconv.Atoi(port); err != nil || perr != nil || n < 1 || n > 65535 {
			return "", fmt.Errorf("OAC_EGRESS_PUBLIC_ADDR must be host:port, got %q", addr)
		}
		egressPort = port
	}
	if proxy := env.get("OAC_EGRESS_UPSTREAM_PROXY"); proxy != "" {
		if _, err := egress.UpstreamAddress(proxy); err != nil {
			return "", err
		}
		if env.get("OAC_SANDBOX") == "e2b" && egressPort == "" {
			return "", errors.New("OAC_EGRESS_UPSTREAM_PROXY with E2B needs OAC_EGRESS_PUBLIC_ADDR so sandboxes can reach the egress proxy")
		}
	}
	err = tmpl.Execute(&out, map[string]any{
		"Project":       project,
		"DockerSandbox": env.get("OAC_SANDBOX") == "docker",
		"DockerGID":     groupOf(dockerSocket),
		"MicroSandbox":  env.get("OAC_SANDBOX") == "microsandbox",
		"E2B":           env.get("OAC_SANDBOX") == "e2b",
		"E2BScope":      e2bScope(env),
		"KVMGID":        groupOf(kvmDevice),
		"ManagedMySQL":  env.get("OAC_MYSQL_DSN") == "",
		"RPCPort":       env.get("OAC_RPC_PORT") != "",
		"RPCAddr":       rpcAddr,
		"WorkerPort":    env.get("OAC_WORKER_PORT") != "",
		"Feishu":        enabled(env, "feishu"),
		"EgressPort":    egressPort,
	})
	return out.String(), err
}

// groupOf is the group the server joins to use the Docker socket or /dev/kvm. Docker
// Desktop keeps the socket inside its VM, owned by root there.
func groupOf(path string) uint32 {
	if runtime.GOOS == "linux" {
		if info, err := os.Stat(path); err == nil {
			if st, ok := info.Sys().(*syscall.Stat_t); ok {
				return st.Gid
			}
		}
	}
	return 0
}

func validSandbox(s string) bool {
	return s == "" || s == "none" || s == "docker" || s == "microsandbox" || s == "e2b"
}

// checkNoOtherInstall refuses a new install that would take over the containers or the
// database of another one: Compose keys both on the project name, not on the directory.
func checkNoOtherInstall(managedMySQL bool) error {
	out, err := exec.Command("docker", "ps", "-a", "--filter", "label=com.docker.compose.project="+project,
		"--format", `{{.Label "com.docker.compose.project.working_dir"}}`).Output()
	if err != nil {
		return fmt.Errorf("docker ps failed: %w", err)
	}
	if dir, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n"); dir != "" {
		return fmt.Errorf("an OpenAgentCore core is already installed on this Docker host, in %s. Manage it with %s, or uninstall it first", dir, filepath.Join(dir, "oac"))
	}
	if !managedMySQL {
		return nil
	}
	volume := project + "_mysql"
	out, err = exec.Command("docker", "volume", "ls", "-q", "--filter", "name=^"+volume+"$").Output()
	if err != nil {
		return fmt.Errorf("docker volume ls failed: %w", err)
	}
	if strings.TrimSpace(string(out)) != "" {
		return fmt.Errorf("the database of an earlier install is still on this host (volume %s) and its settings file is gone.\nPut that .env back into the install directory, or delete the data with `docker volume rm %s`", volume, volume)
	}
	return nil
}

func checkDocker() error {
	if out, err := exec.Command("docker", "version", "--format", "{{.Server.Version}}").CombinedOutput(); err != nil {
		msg := strings.TrimSpace(string(out))
		if errors.Is(err, exec.ErrNotFound) {
			msg = "docker is not installed"
		}
		return fmt.Errorf("Docker is required and this account must be able to use it (%s).\nInstall and start Docker, or add this account to the docker group, then rerun", msg)
	}
	if err := exec.Command("docker", "compose", "version").Run(); err != nil {
		return errors.New("Docker Compose v2 is required (`docker compose version` failed). Update Docker, then rerun")
	}
	return nil
}

func compose(home string, args ...string) error {
	cmd := composeCmd(home, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// composeCmd is a docker compose command for the install in home.
func composeCmd(home string, args ...string) *exec.Cmd {
	cmd := exec.Command("docker", append([]string{"compose", "-p", project, "-f", composeFile}, args...)...)
	cmd.Dir = home
	// Compose lets a shell variable win over .env. A leftover OAC_MASTER_KEY or
	// COMPOSE_FILE in the operator's shell must not change what this install runs with.
	env, _ := readEnv(filepath.Join(home, envFile))
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(key, "COMPOSE_") || strings.HasPrefix(key, "OAC_") || (env != nil && env.has(key)) {
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	return cmd
}

// findInstall returns the directory of an existing install: the given one, the one this
// binary was started from, or the default.
func findInstall(dir string) (string, error) {
	candidates := []string{dir}
	if dir == "" {
		candidates = nil
		if exe, err := os.Executable(); err == nil {
			candidates = append(candidates, filepath.Dir(exe))
		}
		if user, err := os.UserHomeDir(); err == nil {
			candidates = append(candidates, filepath.Join(user, ".oac", "core"))
		}
	}
	for _, c := range candidates {
		_, err := loadInstall(c)
		if err == nil {
			return c, nil
		}
		if dir != "" && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("no install found in %s; run `oac install` or pass --install-dir", strings.Join(candidates, " or "))
}

// loadInstall reads the settings of the install in home. A .env that oac did not write
// belongs to something else, and oac must not start, stop or delete it.
func loadInstall(home string) (*envSet, error) {
	env, err := readEnv(filepath.Join(home, envFile))
	if err != nil {
		return nil, err
	}
	if env.get("OAC_MASTER_KEY") == "" || env.get("OAC_IMAGE") == "" {
		return nil, fmt.Errorf("%s holds a different installation, such as an earlier OpenAgentCore release. Choose another directory with --install-dir", home)
	}
	return env, nil
}

// writeFile replaces path in one step, so a crash cannot leave half of the secrets behind.
func writeFile(path, text string) error {
	tmp := path + ".new"
	if err := os.WriteFile(tmp, []byte(text), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func copySelf(dst string) error {
	src, err := os.Executable()
	if err != nil {
		return err
	}
	if a, err := filepath.EvalSymlinks(src); err == nil {
		if b, err := filepath.EvalSymlinks(dst); err == nil && a == b {
			return nil
		}
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".new"
	out, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

// consoleURLs lists the addresses a browser can open: this machine, and its address on the
// default route when the Console listens beyond loopback.
func consoleURLs(host, port string) []string {
	urls := []string{"http://localhost:" + port + "/ma/"}
	if host == "127.0.0.1" || host == "localhost" {
		return urls
	}
	lan := host
	if host == "0.0.0.0" || host == "" {
		lan = ""
		// Connecting a UDP socket sends nothing; it only picks the outgoing interface.
		if c, err := net.Dial("udp", "192.0.2.1:9"); err == nil {
			lan = c.LocalAddr().(*net.UDPAddr).IP.String()
			c.Close()
		}
	}
	if lan != "" {
		urls = append(urls, "http://"+net.JoinHostPort(lan, port)+"/ma/")
	}
	return urls
}

// envSet is a .env file that keeps its comments and line order when a value changes.
type envSet struct{ lines []string }

func readEnv(path string) (*envSet, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return &envSet{lines: strings.Split(strings.TrimRight(string(data), "\n"), "\n")}, nil
}

// value returns what line assigns to key, read the way Compose reads a .env file: spaces
// around the name and the value, an `export ` prefix, one pair of quotes and a trailing
// comment are not part of the value.
func value(line, key string) (string, bool) {
	name, v, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(line), "export "), "=")
	if !ok || strings.TrimSpace(name) != key {
		return "", false
	}
	v = strings.TrimSpace(v)
	if len(v) >= 2 && (v[0] == '\'' || v[0] == '"') && strings.IndexByte(v[1:], v[0]) >= 0 {
		return v[1 : 1+strings.IndexByte(v[1:], v[0])], true
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	return v, true
}

// get returns the last assignment, which is the one Compose uses.
func (e *envSet) get(key string) string {
	for i := len(e.lines) - 1; i >= 0; i-- {
		if v, ok := value(e.lines[i], key); ok {
			return v
		}
	}
	return ""
}

func (e *envSet) set(key, val string) {
	for i := len(e.lines) - 1; i >= 0; i-- {
		if _, ok := value(e.lines[i], key); ok {
			e.lines[i] = key + "=" + val
			return
		}
	}
	e.lines = append(e.lines, key+"="+val)
}

func (e *envSet) has(key string) bool {
	for _, line := range e.lines {
		if _, ok := value(line, key); ok {
			return true
		}
	}
	return false
}

func (e *envSet) String() string { return strings.Join(e.lines, "\n") + "\n" }

func newEnv(image, host, port, dsn string) (*envSet, error) {
	secret := func() string {
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			panic(err) // the system random source is unavailable
		}
		return hex.EncodeToString(b)
	}
	database := "MYSQL_PASSWORD=" + secret()
	if dsn != "" {
		cfg, err := mysql.ParseDSN(dsn)
		if err != nil || cfg.Net != "tcp" || cfg.DBName == "" {
			return nil, fmt.Errorf("--mysql-dsn must look like user:pass@tcp(host:3306)/database, got %q", dsn)
		}
		if strings.ContainsAny(dsn, "'\n") {
			return nil, errors.New("--mysql-dsn cannot contain a single quote or a line break")
		}
		if len(cfg.Params) == 0 && !cfg.ParseTime && !cfg.MultiStatements {
			dsn += "?parseTime=true&multiStatements=true"
		}
		// Single quotes keep Compose from expanding a $ in the password.
		database = "OAC_MYSQL_DSN='" + dsn + "'"
	}
	return &envSet{lines: []string{
		"# OpenAgentCore core. After editing, run `oac apply`.",
		"OAC_IMAGE=" + image,
		"",
		"# Where the Console and API listen on this host.",
		"OAC_HOST=" + host,
		"OAC_WEB_PORT=" + port,
		"",
		"# Uncomment to publish the internal RPC (dispatchers connect here with",
		"# OAC_INTERNAL_RPC_KEY) and the worker RPC (sandboxes report tool results here).",
		"#OAC_RPC_PORT=8081",
		"#OAC_WORKER_PORT=8082",
		"",
		"# Where sessions run commands. An install runs one kind of sandbox. Empty: none.",
		"#   docker        each session's commands run in a container here; the server is",
		"#                 given access to the Docker socket.",
		"#   microsandbox  each session runs in a microVM, which can also restrict network",
		"#                 access. Needs an amd64 host with /dev/kvm.",
		"#   e2b           each session runs in a sandbox in your E2B account, which can also",
		"#                 restrict network access. Nothing runs on this host; needs E2B_API_KEY.",
		"OAC_SANDBOX=",
		"# Image the sandboxes start from. It must contain Node.js 22, and microsandbox pulls",
		"# it from its registry. Empty: the core image, with Python 3, Node.js, git and curl.",
		"# With e2b this is the name of an E2B template; empty: one made of the core image.",
		"OAC_SANDBOX_IMAGE=",
		"# Optional trusted HTTP CONNECT proxy for Docker and E2B sandbox egress.",
		"# It must block private destinations after DNS resolution. Example: http://proxy.example.com:3128",
		"OAC_EGRESS_UPSTREAM_PROXY=",
		"# API key of the E2B account, for OAC_SANDBOX=e2b.",
		"E2B_API_KEY=",
		"# With e2b: ip:port at which the sandboxes reach this host. The proxy that puts",
		"# vault secrets into their requests listens on that port. Empty: no vault secrets.",
		"OAC_EGRESS_PUBLIC_ADDR=",
		"# Another E2B-compatible service: its API, the address of the daemons in its",
		"# sandboxes when it routes to them by header, and a token it asks for beside the key.",
		"E2B_API_URL=",
		"E2B_SANDBOX_URL=",
		"E2B_ACCESS_TOKEN=",
		"# Archive /workspace in the data volume and release an E2B sandbox after",
		"# this long paused (default 48h). Set 0 to keep paused sandboxes.",
		"OAC_E2B_ARCHIVE_AFTER=",
		"# The most CPUs and memory (MiB) an environment may give a sandbox. Empty: " + strconv.Itoa(contracts.SandboxDefaultCPUs) + " and",
		"# " + strconv.Itoa(contracts.SandboxDefaultMemoryMiB) + ", what a sandbox has when its environment sets none.",
		"OAC_SANDBOX_MAX_CPUS=",
		"OAC_SANDBOX_MAX_MEMORY_MIB=",
		"# How long one sandbox start may run before it is given up and retried. A cold start",
		"# on the e2b provider can take tens of seconds. Empty: 60s. It shares the ~2-minute",
		"# wait for the first tool result with any environment setup, so keep it well under that.",
		"OAC_SANDBOX_START_TIMEOUT=",
		"",
		"# Sign-up closes once the first account exists. true keeps it open to anyone who",
		"# can reach the Console.",
		"OAC_ALLOW_SIGNUP=",
		"",
		"# Public catalog read for a model's limits and prices. Uncomment to turn it off, or",
		"# to name another address.",
		"#OAC_MODEL_CATALOG_URL=",
		"",
		"# Secrets. OAC_MASTER_KEY decrypts stored model keys: back this file up with the database.",
		database,
		"OAC_INTERNAL_RPC_KEY=" + secret(),
		"OAC_MASTER_KEY=" + secret(),
		"OAC_TOKEN_SECRET=" + secret(),
		"OAC_WORK_SECRET=" + secret(),
	}}, nil
}

// plugins are the optional parts an install can run beside the server.
var plugins = map[string]string{
	"feishu": "People talk to an agent by messaging a Feishu or Lark bot",
}

// enabled reports whether .env turns the plugin on.
func enabled(env *envSet, name string) bool {
	for _, p := range strings.Split(env.get("OAC_PLUGINS"), ",") {
		if strings.TrimSpace(p) == name {
			return true
		}
	}
	return false
}

func plugin(args []string) error {
	fs := flag.NewFlagSet("plugin", flag.ContinueOnError)
	dir := fs.String("install-dir", "", "installation directory (default: where this oac is, or ~/.oac/core)")
	usage := errors.New("usage: oac plugin [ls | enable <name> | disable <name>]")
	if len(args) == 0 {
		args = []string{"ls"}
	}
	action, name := args[0], ""
	if action == "enable" || action == "disable" {
		if len(args) < 2 {
			return usage
		}
		name, args = args[1], args[1:]
	} else if action != "ls" {
		return usage
	}
	if err := parse(fs, args[1:]); err != nil {
		return err
	}
	home, err := findInstall(*dir)
	if err != nil {
		return err
	}
	env, err := loadInstall(home)
	if err != nil {
		return err
	}
	if action == "ls" {
		for _, n := range slices.Sorted(maps.Keys(plugins)) {
			state := "off"
			if enabled(env, n) {
				state = "on"
			}
			fmt.Printf("%-8s %-4s %s\n", n, state, plugins[n])
		}
		return nil
	}
	if plugins[name] == "" {
		return fmt.Errorf("there is no plugin %q. `oac plugin ls` lists them", name)
	}
	var on []string
	for n := range plugins {
		if (n != name && enabled(env, n)) || (n == name && action == "enable") {
			on = append(on, n)
		}
	}
	slices.Sort(on)
	env.set("OAC_PLUGINS", strings.Join(on, ","))
	if env.get("OAC_PLUGIN_TOKEN") == "" {
		// The secret the server and its plugins share.
		b := make([]byte, 32)
		if _, err := rand.Read(b); err != nil {
			return err
		}
		env.set("OAC_PLUGIN_TOKEN", hex.EncodeToString(b))
	}
	if err := writeFile(filepath.Join(home, envFile), env.String()); err != nil {
		return err
	}
	if err := apply(home); err != nil {
		return err
	}
	if action == "enable" && name == "feishu" {
		fmt.Println("\nThe Feishu plugin is on. Connect an agent with: oac feishu add")
	}
	return nil
}
