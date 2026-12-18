package harness

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// A driver for tests: it answers ping with the protocol and the capabilities it is given,
// or, given "old", as drivers did before the handshake.
const pingDriver = `const [protocol, caps] = process.argv.slice(2);
require('readline').createInterface({ input: process.stdin }).on('line', (line) => {
  const m = JSON.parse(line);
  if (m.method !== 'ping') return;
  const result = protocol === 'old' ? { ok: true } : { protocol: Number(protocol), capabilities: caps ? caps.split(',') : [] };
  process.stdout.write(JSON.stringify({ jsonrpc: '2.0', id: m.id, result }) + '\n');
});
`

// testBuild writes a build's files under dir/name and gives its manifest entry, whose
// driver answers ping with protocol and caps.
func testBuild(t *testing.T, dir, name, version, protocol, caps string, declared ...string) ManifestEntry {
	t.Helper()
	files := map[string]string{"driver.cjs": pingDriver, "worker.mjs": "// worker of " + name}
	for f, content := range files {
		path := filepath.Join(dir, name, f)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	e := ManifestEntry{ID: strings.SplitN(name, "-v", 2)[0], Version: version, Dir: name, Worker: "worker.mjs", Protocol: 1,
		Capabilities: declared, ModelProtocols: []string{"anthropic-messages"}}
	e.Driver.Runtime = "node"
	e.Driver.Command = []string{"driver.cjs", protocol, caps}
	return e
}

func writeManifest(t *testing.T, dir string, entries ...ManifestEntry) string {
	t.Helper()
	path := filepath.Join(dir, "harnesses.json")
	raw, _ := json.Marshal(Manifest{Harnesses: entries})
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Seal(path); err != nil {
		t.Fatal(err)
	}
	return path
}

func failures(r *Registry) map[string]string {
	out := map[string]string{}
	entries, _ := r.Entries()
	for _, e := range entries {
		if e.Failed != "" {
			out[e.Decl.ID+"@"+e.Decl.Version] = e.Failed
		}
	}
	return out
}

// An entry that does not match its files, or that the manifest cannot hold, is not
// available, with the reason; the others are.
func TestAManifestEntryThatDoesNotMatchItsFilesIsNotAvailable(t *testing.T) {
	dir := t.TempDir()
	good := testBuild(t, dir, "good", "1", "1", "")
	swapped := testBuild(t, dir, "swapped", "1", "1", "")
	future := testBuild(t, dir, "future", "1", "1", "")
	future.Protocol = 2
	unknown := testBuild(t, dir, "unknown", "1", "1", "", "telepathy.v1")
	outside := testBuild(t, dir, "outside", "1", "1", "")
	twiceA := testBuild(t, dir, "twice-va", "1", "1", "")
	twiceB := testBuild(t, dir, "twice-vb", "1", "1", "")
	path := writeManifest(t, dir, good, swapped, future, unknown, outside, twiceA, twiceB)
	// After sealing: a worker swapped for another file, and a path that leaves the directory.
	if err := os.WriteFile(filepath.Join(dir, "swapped", "worker.mjs"), []byte("// another worker"), 0o644); err != nil {
		t.Fatal(err)
	}
	m, _ := ReadManifest(path)
	m.Harnesses[4].Dir = "../outside"
	raw, _ := json.Marshal(m)
	_ = os.WriteFile(path, raw, 0o644)

	r := Load(path, "")
	got := failures(r)
	for name, want := range map[string]string{
		"swapped@1": "the worker",
		"future@1":  "speaks driver protocol 2, and this server speaks 1",
		"unknown@1": `unknown capability "telepathy.v1"`,
		"outside@1": "not a path inside the manifest's directory",
		"twice@1":   "listed more than once",
	} {
		if !strings.Contains(got[name], want) {
			t.Errorf("%s: %q does not say %q", name, got[name], want)
		}
	}
	if avail := r.Available(); len(avail) != 1 || avail[0].ID != "good" {
		t.Fatalf("available: %+v", avail)
	}
	// What is not available is never given in its place.
	if _, err := r.Resolve(&contracts.HarnessRef{ID: "swapped"}); err == nil || !strings.Contains(err.Error(), "not available: the worker") {
		t.Errorf("resolving a failed build: %v", err)
	}
}

// Without a default version marked, an id's default is its highest version; a default
// harness that is not available refuses with the reason, and none set refuses too.
func TestDefaultsAreStatedAndNeverReplaced(t *testing.T) {
	dir := t.TempDir()
	var entries []ManifestEntry
	for _, v := range []string{"1.2.0", "1.10.0", "1.10.1-rc.1", "nightly"} {
		entries = append(entries, testBuild(t, dir, "eng-v"+v, v, "1", ""))
	}
	marked := testBuild(t, dir, "pinned-v1", "1", "1", "")
	marked.Default = true
	newer := testBuild(t, dir, "pinned-v2", "2", "1", "")
	r := Load(writeManifest(t, dir, append(entries, marked, newer)...), "")
	if v := r.DefaultVersionOf("eng"); v != "1.10.1-rc.1" {
		t.Errorf("default version of eng: %s", v)
	}
	if v := r.DefaultVersionOf("pinned"); v != "1" {
		t.Errorf("default version of pinned: %s", v)
	}
	if _, err := r.Resolve(nil); err == nil || !strings.Contains(err.Error(), "sets no default") {
		t.Errorf("no default set: %v", err)
	}
	r.SetDefault("eng@1.2.0")
	if d, err := r.Resolve(nil); err != nil || d.Version != "1.2.0" {
		t.Errorf("default eng@1.2.0: %+v %v", d.Version, err)
	}
	r.SetDefault("pinned")
	if d, err := r.Resolve(&contracts.HarnessRef{}); err != nil || d.ID != "pinned" || d.Version != "1" {
		t.Errorf("default pinned: %+v %v", d, err)
	}
	r.Disable(contracts.HarnessDeclaration{ID: "pinned", Version: "1"}, "for the test")
	if _, err := r.Resolve(nil); err == nil || !strings.Contains(err.Error(), "pinned@1 is not available: for the test") {
		t.Errorf("a failed default is not replaced by another version: %v", err)
	}
	if _, err := r.Resolve(&contracts.HarnessRef{ID: "eng", Version: "9"}); err == nil || !strings.Contains(err.Error(), "Installed: eng@1.10.0") {
		t.Errorf("an unknown version lists what is installed: %v", err)
	}
	if _, err := r.Resolve(&contracts.HarnessRef{ID: "other"}); err == nil || !strings.Contains(err.Error(), `"other" is not installed`) {
		t.Errorf("an unknown id: %v", err)
	}
}

// A driver must speak the build's protocol and confirm every capability it declares. What
// it offers beyond them is not used.
func TestTheHandshakeDecidesWhatRuns(t *testing.T) {
	dir := t.TempDir()
	path := writeManifest(t, dir,
		testBuild(t, dir, "matches", "1", "1", "mcp.v1,skills.v1", "mcp.v1"),
		testBuild(t, dir, "other-protocol", "1", "2", ""),
		testBuild(t, dir, "unconfirmed", "1", "1", "mcp.v1", "mcp.v1", "subagents.v1"),
		testBuild(t, dir, "before-handshakes", "1", "old", ""),
	)
	r := Load(path, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r.Probe(ctx, nil)
	got := failures(r)
	for name, want := range map[string]string{
		"other-protocol@1":    "the driver speaks protocol 2, and the manifest says 1",
		"unconfirmed@1":       "the driver does not confirm subagents.v1",
		"before-handshakes@1": "does not say which protocol it speaks",
	} {
		if !strings.Contains(got[name], want) {
			t.Errorf("%s: %q does not say %q", name, got[name], want)
		}
	}
	d, err := r.Resolve(&contracts.HarnessRef{ID: "matches"})
	if err != nil || !slices.Equal(d.Capabilities, []string{"mcp.v1"}) {
		t.Fatalf("matches: %+v %v", d.Capabilities, err)
	}
}

// A session runs only with the build it is bound to: not after the build is gone or its
// files changed, and a build whose files change while the server runs stops starting.
func TestASessionRunsOnlyWithItsBuild(t *testing.T) {
	dir := t.TempDir()
	r := Load(writeManifest(t, dir, testBuild(t, dir, "eng", "1", "1", "")), "")
	d, err := r.Resolve(&contracts.HarnessRef{ID: "eng"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Bound(d.Binding()); err != nil {
		t.Fatalf("its own build: %v", err)
	}
	if _, err := r.Bound(contracts.HarnessBinding{ID: "eng", Version: "1"}); err != nil {
		t.Fatalf("a session from before bindings, by id and version: %v", err)
	}
	other := d.Binding()
	other.WorkerSHA256 = strings.Repeat("a", 64)
	if _, err := r.Bound(other); err == nil || !strings.Contains(err.Error(), "has changed since the session started") {
		t.Errorf("another build of eng@1: %v", err)
	}
	gone := d.Binding()
	gone.Version = "2"
	if _, err := r.Bound(gone); err == nil || !strings.Contains(err.Error(), "eng@2 this session runs with is no longer installed") {
		t.Errorf("a version that is not installed: %v", err)
	}
	// A session from before bindings ran what was installed: it gets the default version.
	if got, err := r.Bound(contracts.HarnessBinding{ID: "eng", Version: "2"}); err != nil || got.Version != "1" {
		t.Errorf("a session from before bindings, of a version that is not installed: %+v %v", got.Version, err)
	}
	if _, err := r.Bound(contracts.HarnessBinding{ID: "other", Version: "1"}); err == nil || !strings.Contains(err.Error(), "other@1 this session runs with is no longer installed") {
		t.Errorf("a session from before bindings, of a harness that is not installed: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dir, "eng", "driver.cjs"), []byte(pingDriver+"\n// changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pool := NewDriverPool(r, HostCallbacks{}, nil)
	defer pool.CloseAll()
	if _, err := pool.Acquire(ctx, d, "", false); err == nil || !strings.Contains(err.Error(), "have changed since the server started") {
		t.Fatalf("a driver whose files changed: %v", err)
	}
	if _, err := r.Bound(d.Binding()); err == nil {
		t.Fatal("the changed build is still available")
	}
}

// A release keeps a copy of the builds it lists. The next release runs the sessions bound
// to a build it no longer lists, or lists with other files, from that copy, and offers it
// to nothing else; once no session is bound to the copy, it is deleted.
func TestAReleaseKeepsTheBuildsOfItsSessions(t *testing.T) {
	store := t.TempDir()
	one := t.TempDir()
	r1 := Load(writeManifest(t, one, testBuild(t, one, "eng", "1", "1", "")), "")
	r1.Keep(store, nil, "")
	v1, err := r1.Resolve(&contracts.HarnessRef{ID: "eng"})
	if err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(store, "eng", "1", v1.DriverDigest)

	two := t.TempDir()
	path := writeManifest(t, two, testBuild(t, two, "eng", "2", "1", ""), testBuild(t, two, "eng-v1-rebuilt", "1", "1", ""))
	r2 := Load(path, "")
	r2.Keep(store, []contracts.HarnessBinding{v1.Binding()}, "")
	kept, err := r2.Bound(v1.Binding())
	if err != nil || kept.DriverDir != copied || kept.DriverDigest != v1.DriverDigest {
		t.Fatalf("the session's build: %s %v", kept.DriverDir, err)
	}
	listed, err := r2.Resolve(&contracts.HarnessRef{ID: "eng", Version: "1"})
	if err != nil || listed.DriverDigest == v1.DriverDigest {
		t.Fatalf("eng@1 for an agent: %+v %v", listed, err)
	}
	if entries, _ := r2.Entries(); len(entries) != 2 {
		t.Errorf("the listed builds: %+v", entries)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	pool := NewDriverPool(r2, HostCallbacks{}, nil)
	defer pool.CloseAll()
	a, errA := pool.Acquire(ctx, kept, "", false)
	b, errB := pool.Acquire(ctx, listed, "", false)
	if errA != nil || errB != nil || a == b {
		t.Fatalf("the drivers of the two builds of eng@1: %v %v", errA, errB)
	}

	// A copy whose files changed does not run.
	if err := os.WriteFile(filepath.Join(copied, "worker.mjs"), []byte("// changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	r3 := Load(path, "")
	r3.Keep(store, []contracts.HarnessBinding{v1.Binding()}, "")
	if _, problems := r3.Entries(); len(problems) != 1 || !strings.Contains(problems[0], "kept for the sessions bound to it, is not available") {
		t.Errorf("the problems: %v", problems)
	}
	if _, err := r3.Bound(v1.Binding()); err == nil || !strings.Contains(err.Error(), "this session runs with is not available") {
		t.Errorf("a changed copy: %v", err)
	}

	r4 := Load(path, "")
	r4.Keep(store, nil, "")
	if _, err := os.Stat(copied); !os.IsNotExist(err) {
		t.Errorf("a copy no session is bound to is still there: %v", err)
	}
	if _, err := os.Stat(copied + ".json"); !os.IsNotExist(err) {
		t.Errorf("its entry is still there: %v", err)
	}
	if _, err := r4.Bound(v1.Binding()); err == nil || !strings.Contains(err.Error(), "has changed since the session started") {
		t.Errorf("after the copy is deleted: %v", err)
	}
	for _, v := range []string{"1", "2"} {
		d, _ := r4.Resolve(&contracts.HarnessRef{ID: "eng", Version: v})
		if _, err := os.Stat(filepath.Join(store, "eng", v, d.DriverDigest+".json")); err != nil {
			t.Errorf("the copy of the listed eng@%s: %v", v, err)
		}
	}
}

// A harness the manifest retires runs nowhere: the copies of it are deleted whatever session
// is bound to them, and those sessions stop. A harness the manifest only drops still runs its
// sessions from its copy. A manifest that both lists and retires an id is refused.
func TestARetiredHarnessIsNotKept(t *testing.T) {
	store := t.TempDir()
	one := t.TempDir()
	r1 := Load(writeManifest(t, one, testBuild(t, one, "old", "1", "1", ""), testBuild(t, one, "eng", "1", "1", "")), "")
	r1.Keep(store, nil, "")
	old, errOld := r1.Resolve(&contracts.HarnessRef{ID: "old"})
	eng, errEng := r1.Resolve(&contracts.HarnessRef{ID: "eng"})
	if errOld != nil || errEng != nil {
		t.Fatal(errOld, errEng)
	}

	two := t.TempDir()
	path := filepath.Join(two, "harnesses.json")
	raw, _ := json.Marshal(Manifest{Harnesses: []ManifestEntry{testBuild(t, two, "eng", "2", "1", "")}, Retired: []string{"old"}})
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Seal(path); err != nil {
		t.Fatal(err)
	}
	r2 := Load(path, "")
	r2.Keep(store, []contracts.HarnessBinding{old.Binding(), {ID: "old", Version: "1"}, eng.Binding()}, "")
	if _, err := r2.Bound(old.Binding()); err == nil || !strings.Contains(err.Error(), "the harness old@1 this session runs with is no longer installed") {
		t.Errorf("a session of the retired harness: %v", err)
	}
	if _, err := r2.Bound(contracts.HarnessBinding{ID: "old", Version: "1"}); err == nil {
		t.Errorf("a session of the retired harness from before bindings runs")
	}
	if _, err := os.Stat(filepath.Join(store, "old")); !os.IsNotExist(err) {
		t.Errorf("the copy of the retired harness is still there: %v", err)
	}
	if kept, err := r2.Bound(eng.Binding()); err != nil || kept.DriverDigest != eng.DriverDigest {
		t.Errorf("a session of the dropped eng@1: %v", err)
	}

	raw, _ = json.Marshal(Manifest{Harnesses: []ManifestEntry{testBuild(t, two, "eng", "2", "1", "")}, Retired: []string{"eng"}})
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Seal(path); err == nil || !strings.Contains(err.Error(), "eng is both listed and retired") {
		t.Errorf("a manifest that lists and retires eng: %v", err)
	}
}
