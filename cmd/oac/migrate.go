package main

import (
	"archive/tar"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// migratedSettings are the settings of .env the data depends on: the secrets its rows are
// encrypted and signed with and the E2B scope follows from, and the plugins whose tables it
// holds. They move with the data, and nothing else of .env does.
var migratedSettings = []string{"OAC_MASTER_KEY", "OAC_TOKEN_SECRET", "OAC_WORK_SECRET", "OAC_INTERNAL_RPC_KEY", "OAC_PLUGIN_TOKEN", "OAC_PLUGINS"}

const (
	settingsEntry = "settings.env"
	migratePipe   = "ssh <old host> <dir>/oac migrate export | oac migrate import"
)

// migrateCommand is `oac migrate export` and `oac migrate import`: all the data of one
// install goes to another as an archive stream, the first entry of which is settings.env.
func migrateCommand(args []string) error {
	if len(args) == 0 || (args[0] != "export" && args[0] != "import") {
		return errors.New("usage: oac migrate export | oac migrate import [--install-dir <dir>]\n  " + migratePipe)
	}
	fs := flag.NewFlagSet("migrate "+args[0], flag.ContinueOnError)
	dir := fs.String("install-dir", "", "installation directory (default: where this oac is, or ~/.oac/core)")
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
	if env.get("OAC_MYSQL_DSN") != "" {
		return errors.New("this install uses a MySQL of its own (OAC_MYSQL_DSN), which other processes may write to; oac migrate moves an install whose database it runs")
	}
	if args[0] == "export" {
		if f, ok := stdout.(*os.File); ok {
			if info, err := f.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
				return errors.New("the export holds this install's secrets and is not shown here; pipe it: " + migratePipe)
			}
		}
		return migrateExport(home, env)
	}
	return migrateImport(home, env)
}

// stopWrites stops everything that writes the install's data: the server with its
// schedulers, the Feishu plugin with its connections to Feishu, and the Docker sandboxes,
// whose /workspace stays. The sandbox network stays too: the stopped server still joins it.
func stopWrites(home string, env *envSet) error {
	args := []string{"stop", "server"}
	if enabled(env, "feishu") {
		args = append(args, "feishu")
	}
	cmd := composeCmd(home, args...)
	cmd.Stdout, cmd.Stderr = stderr, stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("stop the server: %w", err)
	}
	if env.get("OAC_SANDBOX") == "docker" {
		return removeSandboxes(false, false)
	}
	return nil
}

// runInServer runs oac-server -migrate=<mode> in a one-off container of the server.
func runInServer(home, mode string, flags ...string) *exec.Cmd {
	cmd := composeCmd(home, append([]string{"run", "--rm", "-T", "server", "oac-server", "-migrate=" + mode}, flags...)...)
	cmd.Stderr = stderr
	return cmd
}

// copyEntries copies every entry of tr to tw.
func copyEntries(tw *tar.Writer, tr *tar.Reader) error {
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil
		}
		if err == nil {
			err = tw.WriteHeader(h)
		}
		if err == nil {
			_, err = io.Copy(tw, tr)
		}
		if err != nil {
			return err
		}
	}
}

func migrateExport(home string, env *envSet) error {
	if err := stopWrites(home, env); err != nil {
		return err
	}
	tw := tar.NewWriter(stdout)
	var settings strings.Builder
	for _, k := range migratedSettings {
		settings.WriteString(k + "=" + env.get(k) + "\n")
	}
	if err := tw.WriteHeader(&tar.Header{Name: settingsEntry, Mode: 0o600, Size: int64(settings.Len())}); err != nil {
		return err
	}
	if _, err := io.WriteString(tw, settings.String()); err != nil {
		return err
	}
	flags := []string{"-sandbox-provider=none"}
	if env.get("OAC_SANDBOX") == "docker" {
		// The command of the server's service is not used, so what it says is said again.
		flags = []string{"-sandbox-provider=docker", "-docker-scope=" + project, "-docker-image=" + env.get("OAC_IMAGE")}
	}
	cmd := runInServer(home, "export", flags...)
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	copied := copyEntries(tw, tar.NewReader(out))
	if err := cmd.Wait(); err != nil || copied != nil {
		return fmt.Errorf("the export did not finish (%v): run it again", errors.Join(err, copied))
	}
	if err := tw.Close(); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "Exported. The server stays stopped so the data stays as it was sent; `%s apply` starts it again.\n", filepath.Join(home, "oac"))
	return nil
}

func migrateImport(home string, env *envSet) error {
	tr := tar.NewReader(stdin)
	h, err := tr.Next()
	if err != nil || h.Name != settingsEntry {
		return fmt.Errorf("the input does not start with %s; it is to come from oac migrate export", settingsEntry)
	}
	data, err := io.ReadAll(io.LimitReader(tr, 64<<10))
	if err != nil {
		return err
	}
	next := &envSet{lines: slices.Clone(env.lines)}
	got := map[string]bool{}
	for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
		k, v, _ := strings.Cut(line, "=")
		if !slices.Contains(migratedSettings, k) || strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("%s sets %s, which oac migrate does not move", settingsEntry, k)
		}
		next.set(k, v)
		got[k] = true
	}
	if len(got) != len(migratedSettings) || next.get("OAC_MASTER_KEY") == "" || next.get("OAC_TOKEN_SECRET") == "" {
		return fmt.Errorf("%s lacks some of %s", settingsEntry, strings.Join(migratedSettings, ", "))
	}

	if err := stopWrites(home, env); err != nil {
		return err
	}
	flags := []string{"-sandbox-provider=none"}
	if env.get("OAC_SANDBOX") == "e2b" {
		// Sandboxes are written in the scope of the source's secrets, where the server looks
		// once .env holds them.
		flags = []string{"-sandbox-provider=e2b", "-e2b-scope=" + e2bScope(next), "-e2b-template=" + env.get("OAC_SANDBOX_IMAGE"), "-e2b-image=" + next.get("OAC_IMAGE")}
	}
	cmd := runInServer(home, "import", flags...)
	cmd.Stdout = stdout
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	tw := tar.NewWriter(in)
	copied := copyEntries(tw, tr)
	if copied == nil {
		copied = tw.Close()
	}
	in.Close()
	if err := cmd.Wait(); err != nil || copied != nil {
		return fmt.Errorf("the import did not finish (%v). .env is unchanged and the server stays stopped; run the same command again", errors.Join(err, copied))
	}

	// The data is in: now the secrets it was written with.
	envPath := filepath.Join(home, envFile)
	if err := writeFile(envPath, next.String()); err != nil {
		return err
	}
	written, err := readEnv(envPath)
	if err != nil {
		return err
	}
	for _, k := range migratedSettings {
		if written.get(k) != next.get(k) {
			return fmt.Errorf("MISMATCH  settings  %s in %s is not the source's", k, envPath)
		}
	}
	fmt.Fprintf(stdout, "ok        settings  %s holds the source's %s\n", envPath, strings.Join(migratedSettings, ", "))
	if env.get("OAC_SANDBOX") == "e2b" && e2bScope(env) != e2bScope(next) {
		// The sandboxes of this install's own sessions, whose rows the source's replaced.
		n, err := e2bSandboxes(env, true)
		if err != nil {
			return fmt.Errorf("delete the sandboxes of the sessions this install had before: %w", err)
		}
		fmt.Fprintf(stdout, "Deleted the %d sandboxes of the sessions this install had before.\n", n)
	}
	return apply(home)
}
