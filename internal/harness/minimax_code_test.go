package harness

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMiniMaxCodeDeclarationAndDriverPing(t *testing.T) {
	decl, err := MiniMaxCodeDeclaration(MiniMaxCodeOptions{})
	if err != nil {
		t.Fatalf("MiniMaxCodeDeclaration: %v", err)
	}
	if len(decl.WorkerArtifactSHA256) != 64 {
		t.Fatalf("unexpected sha256: %q", decl.WorkerArtifactSHA256)
	}
	if !decl.IsToolIdempotent("read", nil) || decl.IsToolIdempotent("bash", nil) {
		t.Fatalf("unexpected idempotent tool defaults")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dp, err := SpawnDriverProcess(ctx, decl, HostCallbacks{}, nil)
	if err != nil {
		t.Fatalf("SpawnDriverProcess: %v", err)
	}
	defer dp.Close()
	if !dp.IsAlive() {
		t.Fatalf("expected live driver process after ping")
	}
}

func TestDriverPoolWarmupReusesSharedProcess(t *testing.T) {
	decl, err := MiniMaxCodeDeclaration(MiniMaxCodeOptions{})
	if err != nil {
		t.Fatalf("MiniMaxCodeDeclaration: %v", err)
	}
	reg, err := NewRegistry(decl)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	pool := NewDriverPool(reg, HostCallbacks{}, nil)
	defer pool.CloseAll()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := pool.Warmup(ctx, reg.List()...); err != nil {
		t.Fatalf("Warmup: %v", err)
	}
	dp1, err := pool.Acquire(ctx, decl, "sess_a", false)
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}
	dp2, err := pool.Acquire(ctx, decl, "sess_b", false)
	if err != nil {
		t.Fatalf("Acquire 2: %v", err)
	}
	if dp1 != dp2 || !dp1.IsAlive() {
		t.Fatalf("expected Warmup shared driver process reuse: dp1=%p dp2=%p alive=%v", dp1, dp2, dp1.IsAlive())
	}
}

// node and mcode come from the flags, the environment or PATH, never from a version
// manager's directory under the home of whoever runs the server.
func TestNodeAndMcodeAreNotLookedUpUnderHome(t *testing.T) {
	home := t.TempDir()
	for path, script := range map[string]string{
		".local/share/fnm/node-versions/v24.0.0/installation/bin/node":  "#!/bin/sh\necho 24.0.0\n",
		".local/share/fnm/node-versions/v24.0.0/installation/bin/mcode": "#!/bin/sh\n",
		".local/share/fnm/aliases/default/bin/mcode":                    "#!/bin/sh\n",
	} {
		full := filepath.Join(home, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("OAC_NODE_BIN", "")
	t.Setenv("OAC_MCODE_BIN", "")
	if got, err := ResolveNodeBinary(""); err == nil {
		t.Errorf("node found at %s", got)
	}
	if got, err := ResolveMcodeBinary(""); err == nil {
		t.Errorf("mcode found at %s", got)
	}
}

// A model config that names no model is an error in the harness; it does not call the
// endpoint with a name of its own.
func TestHarnessRefusesAConfigWithoutAModelName(t *testing.T) {
	dir, err := DefaultMiniMaxCodeDir()
	if err != nil {
		t.Fatal(err)
	}
	node, err := ResolveNodeBinary("")
	if err != nil {
		t.Fatal(err)
	}
	script := `import { endpointLlm } from ` + strconv.Quote(filepath.Join(dir, "runtime", "llm.mjs")) + `;
try { console.log('model=' + endpointLlm({ baseUrl: 'http://127.0.0.1:1' }).model); } catch (e) { console.log('error=' + e.message); }`
	out, err := exec.Command(node, "--input-type=module", "-e", script).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "error=The model config names no model." {
		t.Fatalf("%v: %s", err, out)
	}
}
