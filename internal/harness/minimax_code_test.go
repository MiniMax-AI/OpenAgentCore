package harness

import (
	"context"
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
