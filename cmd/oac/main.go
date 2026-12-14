// Command oac installs and manages one OpenAgentCore core on a Docker host: the
// oac-server container and, unless an external MySQL is given, a MySQL container.
// Sandboxes, more runners, load balancers and monitoring are attached afterwards.
package main

import (
	"bytes"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"text/template"
)

// version is the release tag, set with -ldflags at release time.
var version = "dev"

const (
	imageRepo   = "ghcr.io/minimax-ai/openagentcore/core"
	envFile     = ".env"
	composeFile = "compose.yaml"
	usageText   = `Usage: oac <command>

  install     Install the core and start it (rerun to upgrade)
  apply       Restart with the settings in .env
  status      Show the containers and the Console address
  logs        Follow the logs
  uninstall   Stop and remove the containers (--purge also deletes data and settings)

Run "oac <command> -h" for the flags of a command.`
)

//go:embed compose.yaml.tmpl
var composeTemplate string

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "oac:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New(usageText)
	}
	switch args[0] {
	case "install":
		return install(args[1:])
	case "apply", "status", "logs", "uninstall":
		fs := flag.NewFlagSet(args[0], flag.ContinueOnError)
		dir := fs.String("install-dir", "", "installation directory (default: where this oac is, or ~/.oac/core)")
		purge := false
		if args[0] == "uninstall" {
			fs.BoolVar(&purge, "purge", false, "also delete the database volume and the installation directory")
		}
		if err := fs.Parse(args[1:]); err != nil {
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
			env, err := readEnv(filepath.Join(home, envFile))
			if err != nil {
				return err
			}
			fmt.Println("\nConsole:", strings.Join(consoleURLs(env.get("OAC_HOST"), env.get("OAC_WEB_PORT")), "  or  "))
			return nil
		case "logs":
			return compose(home, "logs", "--tail", "100", "-f")
		default:
			return uninstall(home, purge)
		}
	case "version", "--version":
		fmt.Println(version)
		return nil
	case "help", "-h", "--help":
		fmt.Println(usageText)
		return nil
	}
	return fmt.Errorf("unknown command %q\n%s", args[0], usageText)
}

func install(args []string) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	dir := fs.String("install-dir", "", "absolute installation directory (default ~/.oac/core)")
	host := fs.String("host", "0.0.0.0", "address the Console and API listen on")
	port := fs.String("web-port", "8080", "host port of the Console and API")
	dsn := fs.String("mysql-dsn", "", "use this MySQL 8.0 instead of starting one, e.g. user:pass@tcp(db:3306)/oac")
	image := fs.String("image", "", "core image to run instead of the released one")
	tag := fs.String("version", "", "release tag to install (default: the tag of this oac)")
	if err := fs.Parse(args); err != nil {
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
	env, err := readEnv(envPath)
	switch {
	case err == nil:
		if env.get("OAC_MASTER_KEY") == "" {
			return fmt.Errorf("%s holds a different installation, such as an earlier OpenAgentCore release. Choose another directory with --install-dir", home)
		}
		// An existing install keeps its settings and secrets; only the image moves.
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "host" || f.Name == "web-port" || f.Name == "mysql-dsn" {
				fmt.Printf("--%s is ignored for an existing install. Edit %s and run `oac apply`.\n", f.Name, envPath)
			}
		})
		env.set("OAC_IMAGE", ref)
	case errors.Is(err, os.ErrNotExist):
		l, lerr := net.Listen("tcp", net.JoinHostPort(*host, *port))
		if lerr != nil {
			return fmt.Errorf("port %s is not free on %s. Rerun with --web-port <port>", *port, *host)
		}
		l.Close()
		if env, err = newEnv(ref, *host, *port, *dsn); err != nil {
			return err
		}
		if err := os.MkdirAll(home, 0o700); err != nil {
			return err
		}
	default:
		return err
	}
	if err := os.WriteFile(envPath, []byte(env.String()), 0o600); err != nil {
		return err
	}
	if err := copySelf(filepath.Join(home, "oac")); err != nil {
		return err
	}
	if err := apply(home); err != nil {
		return err
	}
	fmt.Printf(`
OpenAgentCore is running.

  Console   %s
  Settings  %s
  Manage    %s status | logs | apply | uninstall

Open the Console, create an account, then add a model under Model Configs.
No sandbox is attached yet, so agents cannot run commands or edit files until you add one.
`, strings.Join(consoleURLs(env.get("OAC_HOST"), env.get("OAC_WEB_PORT")), "  or  "), envPath, filepath.Join(home, "oac"))
	return nil
}

// apply writes compose.yaml from .env and brings the containers to that state.
func apply(home string) error {
	env, err := readEnv(filepath.Join(home, envFile))
	if err != nil {
		return err
	}
	text, err := renderCompose(env)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(home, composeFile), []byte(text), 0o600); err != nil {
		return err
	}
	if err := compose(home, "up", "-d", "--wait", "--remove-orphans"); err != nil {
		return fmt.Errorf("the core did not become healthy; see `%s logs`", filepath.Join(home, "oac"))
	}
	return nil
}

func uninstall(home string, purge bool) error {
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
	return os.RemoveAll(home)
}

func renderCompose(env *envSet) (string, error) {
	tmpl, err := template.New("compose").Parse(composeTemplate)
	if err != nil {
		return "", err
	}
	var out bytes.Buffer
	err = tmpl.Execute(&out, map[string]any{
		"Project":      env.get("COMPOSE_PROJECT_NAME"),
		"ManagedMySQL": env.get("OAC_MYSQL_DSN") == "",
		"RPCPort":      env.get("OAC_RPC_PORT") != "",
		"WorkerPort":   env.get("OAC_WORKER_PORT") != "",
	})
	return out.String(), err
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
	cmd := exec.Command("docker", append([]string{"compose", "-f", composeFile}, args...)...)
	cmd.Dir = home
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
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
		if _, err := os.Stat(filepath.Join(c, envFile)); err == nil {
			return c, nil
		}
	}
	return "", fmt.Errorf("no install found in %s; run `oac install` or pass --install-dir", strings.Join(candidates, " or "))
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

func (e *envSet) get(key string) string {
	for _, line := range e.lines {
		if v, ok := strings.CutPrefix(line, key+"="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (e *envSet) set(key, value string) {
	for i, line := range e.lines {
		if strings.HasPrefix(line, key+"=") {
			e.lines[i] = key + "=" + value
			return
		}
	}
	e.lines = append(e.lines, key+"="+value)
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
		if !strings.Contains(dsn, "@") || !strings.Contains(dsn, "/") {
			return nil, fmt.Errorf("--mysql-dsn must look like user:pass@tcp(host:3306)/database, got %q", dsn)
		}
		if !strings.Contains(dsn, "?") {
			dsn += "?parseTime=true&multiStatements=true"
		}
		database = "OAC_MYSQL_DSN=" + dsn
	}
	return &envSet{lines: []string{
		"# OpenAgentCore core. After editing, run `oac apply`.",
		"COMPOSE_PROJECT_NAME=oac-core",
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
		"# Secrets. OAC_MASTER_KEY decrypts stored model keys: back this file up with the database.",
		database,
		"OAC_INTERNAL_RPC_KEY=" + secret(),
		"OAC_MASTER_KEY=" + secret(),
		"OAC_TOKEN_SECRET=" + secret(),
		"OAC_WORK_SECRET=" + secret(),
	}}, nil
}
