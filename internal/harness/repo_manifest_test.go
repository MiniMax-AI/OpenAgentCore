package harness

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// repoManifest gives a sealed copy of the repository's manifest, next to links to the
// harnesses it lists, with the given entries added.
func repoManifest(t *testing.T, extra ...ManifestEntry) string {
	t.Helper()
	repo, err := filepath.Abs("../../harnesses")
	if err != nil {
		t.Fatal(err)
	}
	m, err := ReadManifest(filepath.Join(repo, "harnesses.json"))
	if err != nil {
		t.Fatal(err)
	}
	m.Harnesses = append(m.Harnesses, extra...)
	dir := t.TempDir()
	for _, e := range m.Harnesses {
		if _, err := os.Lstat(filepath.Join(dir, e.Dir)); err == nil {
			continue
		}
		if err := os.Symlink(filepath.Join(repo, e.Dir), filepath.Join(dir, e.Dir)); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "harnesses.json")
	raw, _ := json.Marshal(m)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Seal(path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRepoManifestLoadsAndItsDriversAnswerTheHandshake(t *testing.T) {
	if _, err := os.Stat("../../harnesses/mcode/core/harness.mjs"); err != nil {
		t.Skip("the mcode core is not built (harnesses/mcode/core)")
	}
	reg := Load(repoManifest(t), "")
	pool := NewDriverPool(reg, HostCallbacks{}, nil)
	defer pool.CloseAll()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool.Warmup(ctx)
	entries, problems := reg.Entries()
	if len(entries) == 0 || len(problems) > 0 {
		t.Fatalf("the manifest's builds %+v, problems %v", entries, problems)
	}
	for _, e := range entries {
		decl := e.Decl
		if e.Failed != "" {
			t.Errorf("%s@%s is not available: %s", decl.ID, decl.Version, e.Failed)
			continue
		}
		if len(decl.WorkerArtifactSHA256) != 64 || len(decl.DriverDigest) != 64 {
			t.Errorf("%s digests %q %q", decl.ID, decl.WorkerArtifactSHA256, decl.DriverDigest)
		}
		if !decl.IsToolIdempotent("read", nil) || decl.IsToolIdempotent("bash", nil) {
			t.Errorf("%s: unexpected idempotent tool defaults", decl.ID)
		}
		if decl.SupportsResumeByCallID != decl.Has(contracts.CapResumeByCallID) || decl.HarnessHandledCustomToolResults != decl.Has(contracts.CapSubmitCustomToolResult) {
			t.Errorf("%s: the capabilities do not set what the runner and the API decide with: %+v", decl.ID, decl)
		}
		dp1, err1 := pool.Acquire(ctx, decl, "sess_a", false)
		dp2, err2 := pool.Acquire(ctx, decl, "sess_b", false)
		if err1 != nil || err2 != nil || dp1 != dp2 || !dp1.IsAlive() {
			t.Errorf("%s: one shared driver process: %v %v %p %p", decl.ID, err1, err2, dp1, dp2)
		}
	}
}

// node comes from the flag, the environment or PATH, never from a version manager's
// directory under the home of whoever runs the server.
func TestNodeIsNotLookedUpUnderHome(t *testing.T) {
	home := t.TempDir()
	full := filepath.Join(home, ".local/share/fnm/node-versions/v24.0.0/installation/bin/node")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("#!/bin/sh\necho 24.0.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("OAC_NODE_BIN", "")
	if got, err := ResolveNodeBinary(""); err == nil {
		t.Errorf("node found at %s", got)
	}
}
