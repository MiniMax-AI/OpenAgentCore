package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/testmysql"
)

// fakeHarness is a build of the test harness that says it has caps, and declares them.
// Without resume_by_call_id.v1 the runner drives it as a harness that cannot resume.
func fakeHarness(id, version string, caps ...string) contracts.HarnessDeclaration {
	return contracts.HarnessDeclaration{
		ID:                              id,
		Version:                         version,
		DriverCommand:                   []string{fakeHarnessBinPath, "-capabilities", strings.Join(caps, ",")},
		SupportedProtocols:              []contracts.ModelProtocol{contracts.ModelProtocolAnthropicMessages, contracts.ModelProtocolOpenAICompletions},
		SupportsResumeByCallID:          slices.Contains(caps, contracts.CapResumeByCallID),
		HarnessHandledCustomToolResults: slices.Contains(caps, contracts.CapSubmitCustomToolResult),
		SupportsThinking:                true,
		Protocol:                        contracts.HarnessProtocolVersion,
		Capabilities:                    caps,
	}
}

// repoHarness gives a build of the repository's manifest, sealed in a copy next to links
// to the harnesses it lists.
func repoHarness(t *testing.T, id string) (contracts.HarnessDeclaration, error) {
	t.Helper()
	reg := harness.Load(sealedManifest(t, "../../harnesses/harnesses.json", nil), "")
	return reg.Resolve(&contracts.HarnessRef{ID: id})
}

// sealedManifest copies the manifest at from, with the entries of more added, into a new
// directory beside links to the directories of its entries, and seals it.
func sealedManifest(t *testing.T, from string, more []harness.ManifestEntry) string {
	t.Helper()
	src, err := filepath.Abs(filepath.Dir(from))
	if err != nil {
		t.Fatal(err)
	}
	m, err := harness.ReadManifest(from)
	if err != nil {
		t.Fatal(err)
	}
	m.Harnesses = append(m.Harnesses, more...)
	dir := t.TempDir()
	for _, e := range m.Harnesses {
		link := filepath.Join(dir, e.Dir)
		if _, err := os.Lstat(link); err == nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(src, e.Dir)); err != nil {
			continue
		}
		if err := os.Symlink(filepath.Join(src, e.Dir), link); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "harnesses.json")
	raw, _ := json.Marshal(m)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := harness.Seal(path); err != nil {
		t.Fatal(err)
	}
	return path
}

// installation is a real oac-server process over its own database, with the harnesses of
// a manifest in a directory of its own.
type installation struct {
	t        *testing.T
	bin      string // oac-server
	dir      string // the manifest's directory
	dsn      string
	data     string
	url      string
	cmd      *exec.Cmd
	log      *bytes.Buffer
	adminKey string
}

func newInstallation(t *testing.T) *installation {
	t.Helper()
	root := t.TempDir()
	in := &installation{t: t, bin: filepath.Join(root, "oac-server"), dir: filepath.Join(root, "harnesses"), data: filepath.Join(root, "data"),
		dsn: testmysql.New(t, "oac_engines_")}
	build := exec.Command(filepath.Join(runtime.GOROOT(), "bin", "go"), "build", "-o", in.bin, "../../cmd/oac-server")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build oac-server: %v\n%s", err, out)
	}
	t.Cleanup(in.stop)
	return in
}

// build puts a copy of the test harness under dir/name, as program, with a copy of the
// repository's sandbox worker.
func (in *installation) build(name, program string) {
	in.t.Helper()
	for src, dst := range map[string]string{fakeHarnessBinPath: program, "../../harnesses/builtin/dist/worker.bundle.mjs": "worker.mjs"} {
		raw, err := os.ReadFile(src)
		if err != nil {
			in.t.Fatalf("%v (build the sandbox worker with node harnesses/builtin/build.mjs)", err)
		}
		if err := os.MkdirAll(filepath.Join(in.dir, name), 0o755); err != nil {
			in.t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(in.dir, name, dst), raw, 0o755); err != nil {
			in.t.Fatal(err)
		}
	}
}

// entry is the manifest entry of a build that build made.
func entry(name, version string, command ...string) harness.ManifestEntry {
	// It declares no capability: the runner sends its commands to the sandbox itself.
	e := harness.ManifestEntry{ID: "fake-harness", Version: version, Dir: name, Worker: "worker.mjs", Protocol: contracts.HarnessProtocolVersion,
		Capabilities: []string{}, ModelProtocols: []string{"anthropic-messages", "openai-completions"}}
	e.Driver.Command = command
	return e
}

// manifest writes the manifest, and seals it with the server's own command unless seal is false.
func (in *installation) manifest(seal bool, entries ...harness.ManifestEntry) {
	in.t.Helper()
	raw, _ := json.MarshalIndent(harness.Manifest{Harnesses: entries}, "", "  ")
	path := filepath.Join(in.dir, "harnesses.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		in.t.Fatal(err)
	}
	if seal {
		if out, err := exec.Command(in.bin, "-seal-harness-manifest", path).CombinedOutput(); err != nil {
			in.t.Fatalf("seal: %v\n%s", err, out)
		}
	}
}

// start runs the server with defaultHarness as the default, and waits until it is ready.
func (in *installation) start(defaultHarness string) {
	in.t.Helper()
	in.stop()
	ports := freePorts(in.t, 3)
	var env []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "OAC_") {
			env = append(env, kv)
		}
	}
	env = append(env, "OAC_HARNESS_MANIFEST="+filepath.Join(in.dir, "harnesses.json"), "OAC_DEFAULT_HARNESS="+defaultHarness)
	// Forward the mcode fault-injection vars (stripped above with the other OAC_*) so the driver,
	// which inherits the server's environment, can see them.
	for _, key := range []string{"OAC_MCODE_CRASH_AT", "OAC_MCODE_CRASH_SENTINEL", "OAC_ALLOW_LOOPBACK_WEB_FETCH"} {
		if v := os.Getenv(key); v != "" {
			env = append(env, key+"="+v)
		}
	}
	in.log = &bytes.Buffer{}
	in.cmd = exec.Command(in.bin, "-role=all", "-sandbox-provider=fake", "-dsn", in.dsn, "-data-dir", in.data,
		"-addr", ports[0], "-rpc-addr", ports[1], "-worker-addr", ports[2], "-worker-public-url", "http://"+ports[2]+"/rpc")
	in.cmd.Env, in.cmd.Stdout, in.cmd.Stderr = env, in.log, in.log
	if err := in.cmd.Start(); err != nil {
		in.t.Fatal(err)
	}
	in.url = "http://" + ports[0]
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if resp, err := http.Get(in.url + "/readyz"); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				return
			}
		}
	}
	in.t.Fatalf("the server is not ready:\n%s", in.log)
}

func (in *installation) stop() {
	if in.cmd != nil && in.cmd.Process != nil {
		_ = in.cmd.Process.Signal(syscall.SIGTERM)
		done := make(chan struct{})
		go func() { _ = in.cmd.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			_ = in.cmd.Process.Kill()
			<-done
		}
		in.cmd = nil
	}
}

// call sends a request with the administrator's key and expects the status.
func (in *installation) call(method, path string, body any, want int) map[string]any {
	in.t.Helper()
	code, _, out, raw := httpJSON(in.t, method, in.url+path, in.adminKey, nil, body)
	if code != want {
		in.t.Fatalf("%s %s: %d, want %d: %s", method, path, code, want, raw)
	}
	return out
}

// firstAccount signs up the first account, makes it a key, and connects a model.
func (in *installation) firstAccount() {
	in.t.Helper()
	code, _, _, raw := httpJSON(in.t, "POST", in.url+"/v1/console/signup", "", nil, map[string]any{"email": "admin@example.com", "password": "password123"})
	if code != 200 {
		in.t.Fatalf("sign up: %d %s", code, raw)
	}
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	login, _ := json.Marshal(map[string]any{"email": "admin@example.com", "password": "password123"})
	if resp, err := client.Post(in.url+"/v1/console/auth/login", "application/json", bytes.NewReader(login)); err != nil || resp.StatusCode != 200 {
		in.t.Fatalf("sign in: %v %v", resp, err)
	}
	keyReq, _ := json.Marshal(map[string]any{"name": "ops"})
	resp, err := client.Post(in.url+"/v1/console/api_keys", "application/json", bytes.NewReader(keyReq))
	if err != nil {
		in.t.Fatal(err)
	}
	defer resp.Body.Close()
	var key map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&key)
	in.adminKey, _ = key["api_key"].(string)
	if in.adminKey == "" {
		in.t.Fatalf("a key: %d %v", resp.StatusCode, key)
	}
	in.call("POST", "/v1/model_configs", map[string]any{"model_alias": "m", "provider_type": "anthropic-messages", "upstream_model": "m", "base_url": "http://127.0.0.1:1", "api_key": "sk-test"}, 200)
}

// events gives a session's events in order, as one text and as a list.
func (in *installation) events(sid string) (string, []map[string]any) {
	in.t.Helper()
	_, _, out, raw := httpJSON(in.t, "GET", in.url+"/v1/sessions/"+sid+"/events?order=asc&limit=500", in.adminKey, nil, nil)
	var list []map[string]any
	for _, e := range out["data"].([]any) {
		list = append(list, e.(map[string]any))
	}
	return raw, list
}

// waitFor waits until the session's events hold text, and gives them.
func (in *installation) waitFor(sid, text string) string {
	in.t.Helper()
	var raw string
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if raw, _ = in.events(sid); strings.Contains(raw, text) {
			return raw
		}
	}
	in.t.Fatalf("session %s never showed %q:\n%s\n%s", sid, text, raw, in.log)
	return ""
}

func (in *installation) send(sid string, events ...map[string]any) {
	in.t.Helper()
	in.call("POST", "/v1/sessions/"+sid+"/events", map[string]any{"events": events}, 200)
}

// approve waits until the session asks to run a command, and allows it.
func (in *installation) approve(sid string) {
	in.t.Helper()
	in.waitFor(sid, `"requires_action"`)
	_, evs := in.events(sid)
	var callID string
	for _, e := range evs {
		if e["type"] == "agent.tool_use" {
			callID, _ = e["id"].(string)
		}
	}
	in.send(sid, map[string]any{"type": "user.tool_confirmation", "tool_use_id": callID, "result": "allow"})
}

// ranInSandbox approves the command of a session sent [directive:sandbox_ask], and checks
// that the sandbox ran it.
func (in *installation) ranInSandbox(sid string) {
	in.t.Helper()
	in.approve(sid)
	raw := in.waitFor(sid, "sandbox ask completed")
	var result map[string]any
	_, evs := in.events(sid)
	for _, e := range evs {
		if e["type"] == "agent.tool_result" {
			result = e
		}
	}
	if content, _ := result["content"].([]any); len(content) == 0 || result["is_error"] == true || !strings.HasPrefix(content[0].(map[string]any)["text"].(string), "hi") {
		in.t.Fatalf("the command's result: %v\n%s", result, raw)
	}
}

func message(text string) map[string]any {
	return map[string]any{"type": "user.message", "content": []map[string]any{{"type": "text", "text": text}}}
}

// An installation whose only harness is the test harness runs sessions, cancels one, and
// runs an approved command in a sandbox with its worker. Its sessions keep the build they
// started with when the default changes, stop with the reason when that build is gone,
// and a worker or a driver that is not what the manifest says does not run.
func TestAnInstallationRunsTheHarnessesOfItsManifest(t *testing.T) {
	in := newInstallation(t)
	in.build("v1", "fake-harness")
	in.manifest(true, entry("v1", "1", "fake-harness"))
	in.start("fake-harness")
	in.firstAccount()

	listed := in.call("GET", "/v1/harnesses", nil, 200)
	if data := listed["data"].([]any); len(data) != 1 || data[0].(map[string]any)["version"] != "1" || data[0].(map[string]any)["status"] != "available" ||
		!reflect.DeepEqual(listed["default_harness"], map[string]any{"id": "fake-harness", "version": nil, "status": "available"}) {
		t.Fatalf("the harnesses: %v", listed)
	}
	env := in.call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	agent := in.call("POST", "/v1/agents", map[string]any{"name": "plain", "model": "m", "tools": []any{map[string]any{"type": "agent_toolset_20260401"}}}, 200)
	newSession := func(text string) string {
		s := in.call("POST", "/v1/sessions", map[string]any{"agent": agent["id"], "environment_id": env["id"], "initial_events": []any{message(text)}}, 200)
		return s["id"].(string)
	}
	harnessOf := func(sid string) any { return in.call("GET", "/v1/sessions/"+sid, nil, 200)["harness"] }
	v1 := map[string]any{"id": "fake-harness", "version": "1"}

	// A session runs.
	first := newSession("hello")
	in.waitFor(first, "fake-harness reply: hello")
	if got := harnessOf(first); !reflect.DeepEqual(got, v1) {
		t.Errorf("the harness of a session: %v", got)
	}

	// A session is cancelled.
	held := newSession("[directive:slow_hold]")
	in.waitFor(held, `"session.status_running"`)
	in.send(held, map[string]any{"type": "user.interrupt"})
	if raw := in.waitFor(held, `"session.status_idle"`); strings.Contains(raw, "hold completed") {
		t.Errorf("the cancelled turn went on: %s", raw)
	}

	// An approved command runs in a sandbox, by the worker of the manifest.
	in.ranInSandbox(newSession("[directive:sandbox_ask]"))

	// The operator adds version 2 and makes it the default. The session that is there
	// goes on with version 1; a new one runs with version 2.
	in.build("v2", "fake-harness-2")
	in.manifest(true, entry("v1", "1", "fake-harness"), entry("v2", "2", "fake-harness-2"))
	in.start("fake-harness@2")
	in.send(first, message("again"))
	in.waitFor(first, "fake-harness reply: again")
	second := newSession("hi")
	in.waitFor(second, "fake-harness-2 reply: hi")
	if got := harnessOf(second); !reflect.DeepEqual(got, map[string]any{"id": "fake-harness", "version": "2"}) {
		t.Errorf("a session after the default changed: %v", got)
	}

	// Version 1 is removed, and the copy the installation kept too: its session stops with
	// the reason, and nothing else runs it.
	in.manifest(true, entry("v2", "2", "fake-harness-2"))
	if err := os.RemoveAll(filepath.Join(in.data, "harnesses", "fake-harness", "1")); err != nil {
		t.Fatal(err)
	}
	in.start("fake-harness")
	in.send(first, message("after removal"))
	raw := in.waitFor(first, "the harness fake-harness@1 this session runs with is no longer installed. Start a new session to continue.")
	// The error says what kind it is, so a client can tell the person to start over.
	_, evs := in.events(first)
	var errType any
	for _, e := range evs {
		if e["type"] == "session.error" {
			errType = e["error"].(map[string]any)["type"]
		}
	}
	if errType != contracts.SessionErrorHarnessNotInstalled {
		t.Errorf("the session.error of the turn is of type %v: %s", errType, raw)
	}
	time.Sleep(time.Second)
	if raw, _ = in.events(first); strings.Contains(raw, "reply: after removal") {
		t.Fatalf("the turn ran on another build: %s", raw)
	}
	if got := harnessOf(first); !reflect.DeepEqual(got, v1) {
		t.Errorf("the session's harness after removal: %v", got)
	}

	// The worker is swapped while the server runs: the sandbox of a session bound to the
	// worker it had does not start.
	worker := filepath.Join(in.dir, "v2", "worker.mjs")
	f, err := os.OpenFile(worker, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("\n// swapped\n")
	f.Close()
	swapped := newSession("[directive:sandbox_ask]")
	in.approve(swapped)
	in.waitFor(swapped, "the worker of the harness fake-harness@2 has changed since the session started")

	// After a restart the swapped build, and a driver that speaks another protocol, are
	// not available, with the reasons; the server starts and refuses their sessions.
	in.build("v3", "fake-harness")
	m, _ := harness.ReadManifest(filepath.Join(in.dir, "harnesses.json"))
	m.Harnesses = append(m.Harnesses, entry("v3", "3", "fake-harness", "-protocol", "2"))
	raw2, _ := json.Marshal(m)
	_ = os.WriteFile(filepath.Join(in.dir, "harnesses.json"), raw2, 0o644)
	if err := harness.Seal(filepath.Join(in.dir, "harnesses.json")); err != nil {
		t.Fatal(err)
	}
	// Sealing again would take the swapped worker in; put back the digest it was sealed with.
	m3, _ := harness.ReadManifest(filepath.Join(in.dir, "harnesses.json"))
	m3.Harnesses[0] = m.Harnesses[0]
	raw3, _ := json.Marshal(m3)
	_ = os.WriteFile(filepath.Join(in.dir, "harnesses.json"), raw3, 0o644)
	in.start("fake-harness@2")
	listed = in.call("GET", "/v1/harnesses", nil, 200)
	reasons := map[string]string{}
	for _, d := range listed["data"].([]any) {
		v := d.(map[string]any)
		if v["status"] == "failed" {
			reasons[v["version"].(string)] = v["reason"].(string)
		}
	}
	if !strings.Contains(reasons["2"], "worker.mjs has sha256") || !strings.Contains(reasons["3"], "the driver speaks protocol 2, and the manifest says 1") {
		t.Errorf("the reasons: %v", listed)
	}
	if d := listed["default_harness"].(map[string]any); d["status"] != "unavailable" || !strings.Contains(d["reason"].(string), "fake-harness@2 is not available") {
		t.Errorf("the default: %v", d)
	}
	code, _, _, raw := httpJSON(t, "POST", in.url+"/v1/sessions", in.adminKey, nil, map[string]any{"agent": agent["id"], "environment_id": env["id"]})
	if code != 400 || !strings.Contains(raw, "the harness fake-harness@2 is not available: the worker") {
		t.Errorf("a session on the swapped build: %d %s", code, raw)
	}
}

// An upgrade leaves the sessions it finds running. A release that no longer lists the build
// of a session runs the session, its sandbox too, from the copy the installation kept, and
// offers that build to nothing else; a copy that no session that is not archived is bound
// to is deleted at start. The agents a server before harness manifests saved with its one
// build follow the default, and a session from before bindings is bound to the build it
// runs with next.
func TestAnUpgradeKeepsTheBuildsOfItsSessions(t *testing.T) {
	in := newInstallation(t)
	in.build("v1", "fake-harness")
	in.build("v0", "old-harness")
	in.manifest(true, entry("v1", "1", "fake-harness"), entry("v0", "0.9", "old-harness"))
	in.start("fake-harness")
	in.firstAccount()
	env := in.call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	agent := func(name string, harness any) string {
		body := map[string]any{"name": name, "model": "m", "tools": []any{map[string]any{"type": "agent_toolset_20260401"}}}
		if harness != nil {
			body["harness"] = harness
		}
		return in.call("POST", "/v1/agents", body, 200)["id"].(string)
	}
	v1 := map[string]any{"id": "fake-harness", "version": "1"}
	plain, pinned, older := agent("plain", nil), agent("pinned", v1), agent("older", map[string]any{"id": "fake-harness", "version": "0.9"})

	// The database as the server before harness manifests left it: sessions without
	// digests, and that server's one build in every agent it saved.
	in.stop()
	db, err := store.OpenMySQL(context.Background(), in.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`ALTER TABLE session_metadata DROP COLUMN harness_driver_digest, DROP COLUMN harness_worker_sha256`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE agents SET harness_id = 'minimax-code', harness_version = '0.2.0-beta.7',
		body = JSON_SET(body, '$.harness', JSON_OBJECT('id', 'minimax-code', 'version', '0.2.0-beta.7')) WHERE agent_id = ?`, plain); err != nil {
		t.Fatal(err)
	}
	in.start("fake-harness")
	if a := in.call("GET", "/v1/agents/"+plain, nil, 200); a["harness"] != nil || a["name"] != "plain" {
		t.Errorf("an agent saved with the earlier server's build: %v", a)
	}
	if a := in.call("GET", "/v1/agents/"+pinned, nil, 200); !reflect.DeepEqual(a["harness"], v1) {
		t.Errorf("an agent that names a build: %v", a)
	}

	session := func(agent, text string) string {
		return in.call("POST", "/v1/sessions", map[string]any{"agent": agent, "environment_id": env["id"], "initial_events": []any{message(text)}}, 200)["id"].(string)
	}
	harnessOf := func(sid string) any { return in.call("GET", "/v1/sessions/"+sid, nil, 200)["harness"] }
	kept := session(plain, "one")
	in.waitFor(kept, "fake-harness reply: one")
	archived := session(older, "zero")
	in.waitFor(archived, "old-harness reply: zero")
	in.call("POST", "/v1/sessions/"+archived+"/archive", nil, 200)
	early := session(plain, "early")
	in.waitFor(early, "fake-harness reply: early")

	// The next release lists only version 2, its default. The session early is as a server
	// before bindings left it: no digests, and a version the release does not have.
	in.stop()
	if _, err := db.Exec(`UPDATE session_metadata SET harness_version = '0.5', harness_driver_digest = '', harness_worker_sha256 = '' WHERE session_id = ?`, early); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"v0", "v1"} {
		if err := os.RemoveAll(filepath.Join(in.dir, dir)); err != nil {
			t.Fatal(err)
		}
	}
	in.build("v2", "fake-harness-2")
	in.manifest(true, entry("v2", "2", "fake-harness-2"))
	in.start("fake-harness")
	in.send(kept, message("two"))
	in.waitFor(kept, "fake-harness reply: two")
	in.send(kept, message("[directive:sandbox_ask]"))
	in.ranInSandbox(kept)
	if got := harnessOf(kept); !reflect.DeepEqual(got, v1) {
		t.Errorf("the session's harness after the upgrade: %v", got)
	}
	v2 := map[string]any{"id": "fake-harness", "version": "2"}
	fresh := session(plain, "three")
	in.waitFor(fresh, "fake-harness-2 reply: three")
	if got := harnessOf(fresh); !reflect.DeepEqual(got, v2) {
		t.Errorf("a new session of the migrated agent: %v", got)
	}
	// It ran what was installed at each turn: now the default version, which it is bound to.
	in.send(early, message("later"))
	in.waitFor(early, "fake-harness-2 reply: later")
	var digest string
	if err := db.QueryRow(`SELECT harness_driver_digest FROM session_metadata WHERE session_id = ?`, early).Scan(&digest); err != nil || digest == "" || !reflect.DeepEqual(harnessOf(early), v2) {
		t.Errorf("a session from before bindings after the upgrade: %v %q %v", harnessOf(early), digest, err)
	}
	code, _, _, raw := httpJSON(t, "POST", in.url+"/v1/sessions", in.adminKey, nil, map[string]any{"agent": pinned, "environment_id": env["id"]})
	if code != 400 || !strings.Contains(raw, `the harness fake-harness has no version \"1\". Installed: fake-harness@2.`) {
		t.Errorf("a new session on the kept build: %d %s", code, raw)
	}
	if data := in.call("GET", "/v1/harnesses", nil, 200)["data"].([]any); len(data) != 1 || data[0].(map[string]any)["version"] != "2" {
		t.Errorf("the harnesses: %v", data)
	}
	stored := func(version string) bool {
		files, _ := os.ReadDir(filepath.Join(in.data, "harnesses", "fake-harness", version))
		return len(files) > 0
	}
	if !stored("1") || stored("0.9") || !stored("2") {
		t.Errorf("kept: 1 %v, 0.9 %v, 2 %v", stored("1"), stored("0.9"), stored("2"))
	}

	// Once its session is archived, the copy is deleted at the next start.
	in.call("POST", "/v1/sessions/"+kept+"/archive", nil, 200)
	in.start("fake-harness")
	if stored("1") || !stored("2") {
		t.Errorf("kept after the archive: 1 %v, 2 %v", stored("1"), stored("2"))
	}
}

// The release that renamed the bundled harness from minimax-code to builtin stops nothing.
// A session bound to minimax-code@0.2.0-beta.8 runs, its sandbox too, from the copy the
// installation kept, and so does a session from before bindings; a new session of the same
// agent runs on builtin, the image's default. An agent that names minimax-code is refused
// with what is installed.
func TestTheRenamedBundledHarnessLeavesItsSessionsRunning(t *testing.T) {
	in := newInstallation(t)
	llm := newScriptedAnthropicServer(t)
	// The release before: its bundled build under the former id, and the default naming it.
	in.build("minimax-code", "minimax-code")
	former := entry("minimax-code", "0.2.0-beta.8", "minimax-code")
	former.ID = "minimax-code"
	in.manifest(true, former)
	in.start("minimax-code")
	in.firstAccount()
	in.call("POST", "/v1/model_configs", map[string]any{"model_alias": "scripted", "provider_type": "anthropic-messages", "upstream_model": "claude-test", "base_url": llm.srv.URL, "api_key": "sk-test"}, 200)
	env := in.call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	agent := func(name string, harness any) string {
		body := map[string]any{"name": name, "model": "scripted", "tools": []any{map[string]any{"type": "agent_toolset_20260401"}}}
		if harness != nil {
			body["harness"] = harness
		}
		return in.call("POST", "/v1/agents", body, 200)["id"].(string)
	}
	plain, named := agent("plain", nil), agent("named", map[string]any{"id": "minimax-code"})
	session := func(agent, text string) string {
		return in.call("POST", "/v1/sessions", map[string]any{"agent": agent, "environment_id": env["id"], "initial_events": []any{message(text)}}, 200)["id"].(string)
	}
	harnessOf := func(sid string) any { return in.call("GET", "/v1/sessions/"+sid, nil, 200)["harness"] }
	former8 := map[string]any{"id": "minimax-code", "version": "0.2.0-beta.8"}
	bound := session(plain, "before")
	in.waitFor(bound, "minimax-code reply: before")
	if got := harnessOf(bound); !reflect.DeepEqual(got, former8) {
		t.Fatalf("the session before the rename: %v", got)
	}
	early := session(plain, "early")
	in.waitFor(early, "minimax-code reply: early")

	// This release: the image's manifest, which lists only builtin, and its default. The
	// former build's files are gone. The session early is as a server before bindings left
	// it: no digests, and the version that server had.
	in.stop()
	db, err := store.OpenMySQL(context.Background(), in.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE session_metadata SET harness_version = '0.2.0-beta.7', harness_driver_digest = '', harness_worker_sha256 = '' WHERE session_id = ?`, early); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(in.dir); err != nil {
		t.Fatal(err)
	}
	in.dir = filepath.Dir(sealedManifest(t, "../../harnesses/harnesses.json", nil))
	in.start("builtin")
	listed := in.call("GET", "/v1/harnesses", nil, 200)
	// The shipped manifest lists builtin (the default) and mcode; builtin must be available and
	// the default. mcode is also listed (its availability depends on whether its core is built).
	builtinAvailable := false
	for _, h := range listed["data"].([]any) {
		m := h.(map[string]any)
		if m["id"] == "builtin" && m["status"] == "available" {
			builtinAvailable = true
		}
	}
	if !builtinAvailable || !reflect.DeepEqual(listed["default_harness"], map[string]any{"id": "builtin", "version": nil, "status": "available"}) {
		t.Fatalf("the harnesses after the rename: %v", listed)
	}
	in.send(bound, message("after"))
	in.waitFor(bound, "minimax-code reply: after")
	in.send(bound, message("[directive:sandbox_ask]"))
	in.ranInSandbox(bound)
	if got := harnessOf(bound); !reflect.DeepEqual(got, former8) {
		t.Errorf("the session after the rename: %v", got)
	}
	if files, _ := os.ReadDir(filepath.Join(in.data, "harnesses", "minimax-code", "0.2.0-beta.8")); len(files) == 0 {
		t.Errorf("no copy of the former build is kept")
	}
	in.send(early, message("later"))
	in.waitFor(early, "minimax-code reply: later")
	var digest string
	if err := db.QueryRow(`SELECT harness_driver_digest FROM session_metadata WHERE session_id = ?`, early).Scan(&digest); err != nil || digest == "" || !reflect.DeepEqual(harnessOf(early), former8) {
		t.Errorf("a session from before bindings after the rename: %v %q %v", harnessOf(early), digest, err)
	}

	fresh := session(plain, "new")
	in.waitFor(fresh, "plain text ok")
	if got := harnessOf(fresh); !reflect.DeepEqual(got, map[string]any{"id": "builtin", "version": "0.2.0-beta.9"}) {
		t.Errorf("a new session of the same agent: %v", got)
	}
	refused := `the harness \"minimax-code\" is not installed.`
	if code, _, _, raw := httpJSON(t, "POST", in.url+"/v1/sessions", in.adminKey, nil, map[string]any{"agent": named, "environment_id": env["id"]}); code != 400 || !strings.Contains(raw, refused) {
		t.Errorf("a session of an agent that names minimax-code: %d %s", code, raw)
	}
	if code, _, _, raw := httpJSON(t, "POST", in.url+"/v1/agents", in.adminKey, nil, map[string]any{"name": "again", "model": "scripted", "harness": map[string]any{"id": "minimax-code"}}); code != 400 || !strings.Contains(raw, refused) {
		t.Errorf("an agent that names minimax-code: %d %s", code, raw)
	}
}

// Sessions on two harnesses run at once, and each keeps its own events, replies and usage.
func TestSessionsOnTwoHarnessesRunAtOnce(t *testing.T) {
	builtin, err := repoHarness(t, "builtin")
	if err != nil {
		t.Fatal(err)
	}
	st := newTestStack(t, nil, builtin)
	llm := newScriptedAnthropicServer(t)
	key, envID, fakeAgent := seedGroupAndEnvAgent(t, st, "grp_two", "two@example.com", "scripted", "")
	if _, err := st.models.Put(context.Background(), "grp_two", store.ModelConfigInput{
		ModelAlias: "scripted", ProviderType: "anthropic-messages", UpstreamModel: "claude-test", BaseURL: llm.srv.URL, APIKey: "sk-two",
	}); err != nil {
		t.Fatal(err)
	}
	_, _, builtinAgent, raw := httpJSON(t, "POST", st.srv.URL+"/v1/agents", key, nil, map[string]any{
		"name": "on-builtin", "model": "scripted", "harness": map[string]any{"id": "builtin"}, "tools": []any{map[string]any{"type": "agent_toolset_20260401"}},
	})
	if builtinAgent["id"] == nil {
		t.Fatalf("an agent on builtin: %s", raw)
	}

	type run struct{ sid, agent, prompt, harness string }
	var runs []run
	for i := range 3 {
		runs = append(runs, run{agent: fakeAgent, prompt: fmt.Sprintf("fake turn %d", i), harness: "fake-harness"},
			run{agent: builtinAgent["id"].(string), prompt: fmt.Sprintf("builtin turn %d", i), harness: "builtin"})
	}
	for i := range runs {
		_, _, s, raw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", key, nil, map[string]any{"agent": runs[i].agent, "environment_id": envID})
		if s["id"] == nil {
			t.Fatalf("a session: %s", raw)
		}
		runs[i].sid = s["id"].(string)
	}
	var wg sync.WaitGroup
	for _, r := range runs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			body, _ := json.Marshal(map[string]any{"events": []any{map[string]any{"type": "user.message", "content": []any{map[string]any{"type": "text", "text": r.prompt}}}}})
			req, _ := http.NewRequest("POST", st.srv.URL+"/v1/sessions/"+r.sid+"/events", bytes.NewReader(body))
			req.Header.Set("x-api-key", key)
			req.Header.Set("Content-Type", "application/json")
			if resp, err := http.DefaultClient.Do(req); err == nil {
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()

	for _, r := range runs {
		var raw string
		for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			_, _, _, raw = httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+r.sid+"/events?order=asc&limit=200", key, nil, nil)
			if strings.Contains(raw, `"session.status_idle"`) {
				break
			}
		}
		_, _, sess, _ := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+r.sid, key, nil, nil)
		usage, _ := sess["usage"].(map[string]any)
		if h, _ := sess["harness"].(map[string]any); h["id"] != r.harness {
			t.Errorf("%s runs with %v", r.prompt, sess["harness"])
		}
		// Its own reply and nobody else's.
		for _, other := range runs {
			if other.sid != r.sid && strings.Contains(raw, other.prompt) {
				t.Errorf("the events of %q hold %q: %s", r.prompt, other.prompt, raw)
			}
		}
		switch r.harness {
		case "fake-harness":
			reply := "fake-harness reply: " + r.prompt
			if !strings.Contains(raw, reply) || usage["input_tokens"] != float64(1) || usage["output_tokens"] != float64(len(reply)) {
				t.Errorf("%s: usage %v, events %s", r.prompt, usage, raw)
			}
		case "builtin":
			// The scripted model reports 8 tokens in and 4 out for its one reply.
			if !strings.Contains(raw, "plain text ok") || strings.Contains(raw, "fake-harness reply") || usage["input_tokens"] != float64(8) || usage["output_tokens"] != float64(4) {
				t.Errorf("%s: usage %v, events %s", r.prompt, usage, raw)
			}
		}
	}
}
