package main

import (
	"archive/tar"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// installed writes the settings of an install of the given sandbox kind into a new directory.
func installed(t *testing.T, kind string, settings ...string) (string, *envSet) {
	t.Helper()
	home := t.TempDir()
	env, err := newEnv("example/core:1", "127.0.0.1", "8080", "")
	if err != nil {
		t.Fatal(err)
	}
	env.set("OAC_SANDBOX", kind)
	for i := 0; i < len(settings); i += 2 {
		env.set(settings[i], settings[i+1])
	}
	if err := writeFile(filepath.Join(home, envFile), env.String()); err != nil {
		t.Fatal(err)
	}
	return home, env
}

func archive(t *testing.T, entries ...string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for i := 0; i < len(entries); i += 2 {
		_ = tw.WriteHeader(&tar.Header{Name: entries[i], Mode: 0o600, Size: int64(len(entries[i+1]))})
		_, _ = tw.Write([]byte(entries[i+1]))
	}
	_ = tw.Close()
	return buf.Bytes()
}

func entryNames(t *testing.T, data []byte) (names []string, first string) {
	t.Helper()
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return names, first
		}
		if err != nil {
			t.Fatalf("not an archive: %v", err)
		}
		body, _ := io.ReadAll(tr)
		if names = append(names, h.Name); len(names) == 1 {
			first = string(body)
		}
	}
}

// migrateRun runs oac migrate with stdin, and returns what it printed.
func migrateRun(t *testing.T, in []byte, args ...string) (out, errOut string, err error) {
	var o, e bytes.Buffer
	stdin, stdout, stderr = bytes.NewReader(in), &o, &e
	defer func() { stdin, stdout, stderr = os.Stdin, os.Stdout, os.Stderr }()
	err = run(append([]string{"migrate"}, args...))
	return o.String(), e.String(), err
}

func secretsOf(env *envSet) []string {
	var out []string
	for _, k := range migratedSettings {
		if v := env.get(k); len(v) > 8 {
			out = append(out, v)
		}
	}
	return out
}

func TestMigrateExportStopsWritesAndSendsTheSettingsFirst(t *testing.T) {
	home, env := installed(t, "docker", "OAC_PLUGINS", "feishu", "OAC_PLUGIN_TOKEN", "plugin-token-of-the-source")
	tmp := t.TempDir()
	log, container := filepath.Join(tmp, "docker.log"), filepath.Join(tmp, "stream.tar")
	if err := os.WriteFile(container, archive(t, "manifest.json", "{}", "end", ""), 0o600); err != nil {
		t.Fatal(err)
	}
	fakeDocker(t, `echo "$*" >> `+log+`; case "$*" in *" run "*) cat `+container+`;; esac; exit 0`)

	out, errOut, err := migrateRun(t, nil, "export", "--install-dir", home)
	if err != nil {
		t.Fatal(err)
	}
	names, settings := entryNames(t, []byte(out))
	if strings.Join(names, " ") != "settings.env manifest.json end" {
		t.Fatalf("the stream holds %v", names)
	}
	for _, k := range migratedSettings {
		if !strings.Contains(settings, k+"="+env.get(k)+"\n") {
			t.Errorf("settings.env lacks %s", k)
		}
	}
	calls, _ := os.ReadFile(log)
	for _, want := range []string{
		"compose -p oac-core -f compose.yaml stop server feishu\n",
		"ps -a -q --filter label=oac.scope=oac-core\n",
		"compose -p oac-core -f compose.yaml run --rm -T server oac-server -migrate=export -sandbox-provider=docker -docker-scope=oac-core -docker-image=example/core:1\n",
	} {
		if !strings.Contains(string(calls), want) {
			t.Errorf("docker was not called with %q:\n%s", want, calls)
		}
	}
	for _, s := range secretsOf(env) {
		if strings.Contains(errOut, s) {
			t.Errorf("a secret was printed: %s", errOut)
		}
	}
}

// fakeE2BAPI answers that an account has no sandboxes, and records the scopes it was asked about.
func fakeE2BAPI(t *testing.T) (string, func() []string) {
	var mu sync.Mutex
	var scopes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The sandboxes asked about; a purge also lists the templates.
		if r.URL.Path == "/v2/sandboxes" {
			meta, _ := url.ParseQuery(r.URL.Query().Get("metadata"))
			mu.Lock()
			scopes = append(scopes, meta.Get("oac.scope"))
			mu.Unlock()
		}
		_, _ = w.Write([]byte("[]"))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), scopes...)
	}
}

func TestMigrateImportWritesTheSettingsOnceTheDataIsIn(t *testing.T) {
	api, asked := fakeE2BAPI(t)
	home, env := installed(t, "e2b", "E2B_API_KEY", "key", "E2B_API_URL", api)
	oldScope := e2bScope(env)
	source, _ := newEnv("example/core:1", "127.0.0.1", "8080", "")
	source.set("OAC_PLUGINS", "feishu")
	source.set("OAC_PLUGIN_TOKEN", "plugin-token-of-the-source")
	var settings strings.Builder
	for _, k := range migratedSettings {
		settings.WriteString(k + "=" + source.get(k) + "\n")
	}
	stream := archive(t, "settings.env", settings.String(), "manifest.json", "{}", "end", "")

	tmp := t.TempDir()
	log, got := filepath.Join(tmp, "docker.log"), filepath.Join(tmp, "got.tar")
	fakeDocker(t, `echo "$*" >> `+log+`; case "$*" in *" run "*) cat > `+got+`; echo "checked: 0 mismatches";; esac; exit 0`)
	before, _ := os.ReadFile(filepath.Join(home, envFile))

	out, errOut, err := migrateRun(t, stream, "import", "--install-dir", home)
	if err != nil {
		t.Fatalf("%v\n%s", err, errOut)
	}
	after, _ := readEnv(filepath.Join(home, envFile))
	for _, k := range migratedSettings {
		if after.get(k) != source.get(k) {
			t.Errorf("%s was not taken from the source", k)
		}
	}
	if after.get("E2B_API_KEY") != "key" || after.get("OAC_SANDBOX") != "e2b" {
		t.Error("an import changed a setting of this install")
	}
	// The container writes sandboxes in the scope the server will look in once .env has the
	// source's secrets; the scope this install used before is emptied.
	newScope := e2bScope(after)
	calls, _ := os.ReadFile(log)
	composeFile, _ := os.ReadFile(filepath.Join(home, composeFile))
	if !strings.Contains(string(calls), "compose -p oac-core -f compose.yaml stop server\n") ||
		!strings.Contains(string(calls), "run --rm -T server oac-server -migrate=import -sandbox-provider=e2b -e2b-scope="+newScope+" -e2b-template= -e2b-image=example/core:1\n") ||
		!strings.Contains(string(composeFile), "-e2b-scope="+newScope+`"`) || newScope == oldScope {
		t.Errorf("scope %s, docker calls:\n%s", newScope, calls)
	}
	if scopes := asked(); len(scopes) == 0 || scopes[len(scopes)-1] != oldScope {
		t.Errorf("the E2B account was asked about %v, want the old scope %s emptied", scopes, oldScope)
	}
	names, _ := entryNames(t, mustRead(t, got))
	if strings.Join(names, " ") != "manifest.json end" {
		t.Errorf("the container was given %v", names)
	}
	for _, s := range append(secretsOf(source), secretsOf(env)...) {
		if strings.Contains(out+errOut, s) || bytes.Contains(mustRead(t, got), []byte(s)) {
			t.Errorf("a secret left .env: stdout %q stderr %q", out, errOut)
		}
	}
	if !strings.Contains(out, "checked: 0 mismatches") || !strings.Contains(out, "ok        settings") {
		t.Errorf("stdout = %q", out)
	}

	// The container's import failed: .env stays as it was, and so does compose.yaml.
	if err := writeFile(filepath.Join(home, envFile), string(before)); err != nil {
		t.Fatal(err)
	}
	fakeDocker(t, `case "$*" in *" run "*) cat > /dev/null; exit 1;; esac; exit 0`)
	if _, _, err := migrateRun(t, stream, "import", "--install-dir", home); err == nil {
		t.Fatal("a failed import reported success")
	}
	if now, _ := os.ReadFile(filepath.Join(home, envFile)); !bytes.Equal(now, before) {
		t.Error("a failed import changed .env")
	}

	// A stream that would set anything else is refused before anything is stopped.
	_ = os.Remove(log)
	fakeDocker(t, `echo "$*" >> `+log+`; exit 0`)
	odd := archive(t, "settings.env", settings.String()+"OAC_IMAGE=evil/core:1\n", "end", "")
	if _, _, err := migrateRun(t, odd, "import", "--install-dir", home); err == nil || !strings.Contains(err.Error(), "OAC_IMAGE") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(log); err == nil {
		t.Error("a refused stream stopped the server")
	}
}

func TestMigrateRefusesAnExternalDatabase(t *testing.T) {
	fakeDocker(t, "exit 0")
	home, _ := installed(t, "docker", "OAC_MYSQL_DSN", "u:p@tcp(db:3306)/oac")
	if _, _, err := migrateRun(t, nil, "export", "--install-dir", home); err == nil || !strings.Contains(err.Error(), "OAC_MYSQL_DSN") {
		t.Fatalf("err = %v", err)
	}
}

// The export holds the secrets of the install: it is not shown on a terminal, and nothing is
// stopped for it. A character device stands in for the terminal.
func TestMigrateExportIsNotShown(t *testing.T) {
	log := filepath.Join(t.TempDir(), "docker.log")
	fakeDocker(t, `echo "$*" >> `+log)
	home, _ := installed(t, "docker")
	tty, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer tty.Close()
	stdout = tty
	defer func() { stdout = os.Stdout }()
	if err := run([]string{"migrate", "export", "--install-dir", home}); err == nil || !strings.Contains(err.Error(), "| oac migrate import") {
		t.Fatalf("err = %v", err)
	}
	if _, err := os.Stat(log); err == nil {
		t.Error("an export to a terminal stopped the server")
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return data
}
