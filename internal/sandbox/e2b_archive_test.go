package sandbox

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func expirePausedSandbox(t *testing.T, p *E2BProvider, id string) ListedSandbox {
	t.Helper()
	ctx := t.Context()
	paused, err := p.ListPaused(ctx)
	if err != nil || len(paused) != 1 || paused[0].State != "paused" || paused[0].InstanceRef != id {
		t.Fatalf("paused sandboxes: %+v %v", paused, err)
	}
	vm := paused[0]
	if due, err := p.ReconcilePause(ctx, vm, 1, 48*time.Hour, nil); err != nil || due {
		t.Fatalf("first observation: due=%t err=%v", due, err)
	}
	a, err := p.lockWorkspace(ctx, vm.VolumeRef)
	if err != nil {
		t.Fatal(err)
	}
	a.close()
	then := time.Now().Add(-48 * time.Hour)
	if err := os.Chtimes(a.path+".paused", then, then); err != nil {
		t.Fatal(err)
	}
	return vm
}

func releaseExpired(t *testing.T, ctx context.Context, p *E2BProvider, id string, current func() bool) error {
	t.Helper()
	vm := expirePausedSandbox(t, p, id)
	due, err := p.ReconcilePause(ctx, vm, 1, 48*time.Hour, current)
	if !due {
		t.Fatalf("not due after 48h: %v", err)
	}
	return err
}

func TestE2BArchiveAndRestore(t *testing.T) {
	t.Setenv("COPYFILE_DISABLE", "1") // skip AppleDouble entries with BSD tar
	ctx := t.Context()
	cfg := E2BConfig{Scope: "archive", ArchiveDir: t.TempDir()}
	p, f := newTestE2B(t, cfg)
	ws := t.TempDir()
	localSandbox(t, f, ws)
	opts := e2bOpts("cold", 1)
	_, want, err := p.WriteWorkspace(ctx, opts, bytes.NewReader(testTar(t,
		tarEntry{Name: ".home/", Mode: 0o700},
		tarEntry{Name: ".home/settings", Body: "config", Mode: 0o600},
		tarEntry{Name: "report.txt", Body: "kept", Mode: 0o640},
		tarEntry{Name: "link", Target: "report.txt", Mode: 0o777},
	)))
	if err != nil {
		t.Fatal(err)
	}
	// A wake before expiry keeps the original VM. No cold copy is needed.
	first, err := p.Create(ctx, opts)
	if err != nil || first.WorkspaceRestored || first.InstanceRef != "sbx1" || first.StartKind != "resumed_paused" {
		t.Fatalf("resume: %+v %v", first, err)
	}
	id := first.InstanceRef
	if err := p.Stop(ctx, id); err != nil {
		t.Fatal(err)
	}
	current := func() bool { return true }
	if err := releaseExpired(t, ctx, p, id, current); err != nil {
		t.Fatal(err)
	}
	if f.count("DELETE /sandboxes/"+id) != 1 {
		t.Fatal("paused sandbox still on the provider")
	}
	// A normalized volume can name another session. An unexpected instance
	// must not be connected or overwritten even if the session label matches.
	other := e2bOpts("Cold", 1)
	if _, err := p.Create(ctx, other); err == nil {
		t.Fatal("restored an archive into another session")
	}
	if err := p.RemoveVolume(ctx, other.VolumeName); err == nil {
		t.Fatal("deleted another session's archive")
	}
	meta := maps.Clone(f.created[0].Metadata)
	for _, owner := range []string{"other", opts.SessionID} {
		meta["oac.session_id"] = owner
		f.mu.Lock()
		f.boxes["foreign"] = &fakeE2BBox{id: "foreign", state: "paused", meta: maps.Clone(meta)}
		f.mu.Unlock()
		if _, err := p.Create(ctx, opts); err == nil || f.count("POST /sandboxes/foreign/connect") != 0 {
			t.Fatal("reclaimed an unrelated sandbox")
		}
	}
	f.mu.Lock()
	delete(f.boxes, "foreign")
	f.mu.Unlock()
	// Use another provider process and an empty guest. A corrupt archive must
	// block a cold start, even on a retry, and survive for recovery.
	p = newTestE2BOn(t, cfg, p.cfg.APIURL)
	localSandbox(t, f, t.TempDir())
	a, err := p.lockWorkspace(ctx, opts.VolumeName)
	if err != nil {
		t.Fatal(err)
	}
	saved, err := os.ReadFile(a.path)
	a.close()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.path, saved[:len(saved)-1], 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := p.Create(ctx, opts); err == nil {
			t.Fatal("delivered an empty or partially restored workspace")
		}
	}
	if err := os.WriteFile(a.path, saved, 0o600); err != nil {
		t.Fatal(err)
	}
	next, err := p.Create(ctx, opts)
	if err != nil || !next.WorkspaceRestored || next.InstanceRef == id {
		t.Fatalf("cold start: %+v %v", next, err)
	}
	got, err := p.listWorkspace(ctx, next.InstanceRef)
	if err != nil || !maps.Equal(got, want) {
		t.Fatalf("after restore: %v %v", Diff(got, want), err)
	}
	if err := p.Stop(ctx, next.InstanceRef); err != nil {
		t.Fatal(err)
	}
	if err := releaseExpired(t, ctx, p, next.InstanceRef, current); err != nil {
		t.Fatal(err)
	}
	if err := p.RemoveVolume(ctx, opts.VolumeName); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("delete left an archive: %v", err)
	}
}

func TestE2BArchiveKeepsOriginalOnFailure(t *testing.T) {
	t.Setenv("COPYFILE_DISABLE", "1")
	ctx := t.Context()
	p, f := newTestE2B(t, E2BConfig{ArchiveDir: t.TempDir()})
	ws := t.TempDir()
	localSandbox(t, f, ws)
	opts := e2bOpts("paused", 1)
	inst, err := p.Create(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	id := inst.InstanceRef
	if err := p.Stop(ctx, id); err != nil {
		t.Fatal(err)
	}
	always := func() bool { return true }
	vm := ListedSandbox{InstanceRef: id, VolumeRef: opts.VolumeName, State: "paused", Labels: map[string]string{"oac.session_id": "other"}}
	if due, err := p.ReconcilePause(ctx, vm, 1, 48*time.Hour, always); err != nil || due {
		t.Fatal("accepted another session's sandbox")
	}
	// Another client resumed the instance during the ownership check.
	if err := releaseExpired(t, ctx, p, id, func() bool {
		f.mu.Lock()
		f.boxes[id].state = "running"
		f.mu.Unlock()
		return true
	}); err == nil || f.box(id).state != "running" {
		t.Fatal("interrupted a concurrent wake")
	}
	if err := p.Stop(ctx, id); err != nil {
		t.Fatal(err)
	}
	// An external wake and pause can leave the ID and work generation
	// unchanged. Even a stale list must not authorize release.
	vm = expirePausedSandbox(t, p, id)
	if _, err := p.connect(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := p.Stop(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ReconcilePause(ctx, vm, 1, 48*time.Hour, always); err == nil {
		t.Fatal("released a sandbox after a new pause")
	}
	if due, err := p.ReconcilePause(ctx, vm, 1, 48*time.Hour, nil); err != nil || due {
		t.Fatalf("resumed sandbox kept an expired clock: %v", err)
	}
	run := f.run
	f.run = func(proc *fakeE2BProc) int {
		if proc.Start.Process.Cmd == "node" {
			return 1 // a background process is still running
		}
		return run(proc)
	}
	if err := releaseExpired(t, ctx, p, id, always); err == nil || f.box(id).state != "paused" {
		t.Fatal("did not retain a sandbox with an active process")
	}
	f.run = func(proc *fakeE2BProc) int {
		code := run(proc)
		if proc.Start.Process.Cmd == "tar" {
			if err := os.WriteFile(filepath.Join(ws, "late"), []byte("write"), 0o600); err != nil {
				t.Error(err)
			}
		}
		return code
	}
	if err := releaseExpired(t, ctx, p, id, always); err == nil {
		t.Fatal("unverified copy accepted")
	}
	other := newTestE2BOn(t, p.cfg, p.cfg.APIURL)
	if due, err := other.ReconcilePause(ctx, vm, 1, 48*time.Hour, always); err != nil || due {
		t.Fatalf("failed copy did not restart the pause clock: %v", err)
	}
	f.run = run
	calls := 0
	if err := releaseExpired(t, ctx, p, id, func() bool {
		calls++
		return calls == 1
	}); err == nil || calls < 2 {
		t.Fatalf("activity checks before release: %d: %v", calls, err)
	}
	// A wake and write after the copy must invalidate the release even if
	// the same guest has already paused again before the final check.
	calls = 0
	if err := releaseExpired(t, ctx, p, id, func() bool {
		calls++
		if calls == 2 {
			if _, err := p.connect(ctx, id); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(ws, "late"), []byte("updated"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := p.Stop(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		return true
	}); err == nil || f.count("DELETE /sandboxes/"+id) != 0 || f.box(id).state != "paused" {
		t.Fatal("did not leave the original paused")
	}
	// A warm wake keeps the live files rather than replaying the earlier copy.
	warm, err := p.Create(ctx, opts)
	if err != nil || warm.InstanceRef != id || warm.WorkspaceRestored {
		t.Fatalf("resuming original: %+v %v", warm, err)
	}
	if b, err := os.ReadFile(filepath.Join(ws, "late")); err != nil || string(b) != "updated" {
		t.Fatalf("overwrote live files: %q %v", b, err)
	}
	a, err := p.lockWorkspace(ctx, opts.VolumeName)
	if err != nil {
		t.Fatal(err)
	}
	defer a.close()
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := other.Create(short, opts); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("wake did not wait for the archive: %v", err)
	}
}

func TestE2BRealWorkspaceArchive(t *testing.T) {
	sid := fmt.Sprintf("archive%d", time.Now().UnixNano())
	p := newRealE2B(t, E2BConfig{Scope: sid, ArchiveDir: t.TempDir()})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	opts := e2bOpts(sid, 1)
	opts.ImageRef = ""
	s, err := p.Create(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	cleanup := func(id string) {
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			if err := p.kill(ctx, id); err != nil {
				t.Error(err)
			}
		})
	}
	cleanup(s.InstanceRef)
	if _, _, code := runRealE2B(t, p, s.InstanceRef, "", "-ec", "echo memory > /dev/shm/marker && echo file > /workspace/result && echo home > /root/setting"); code != 0 {
		t.Fatalf("write: exit %d", code)
	}
	if err := p.Stop(ctx, s.InstanceRef); err != nil {
		t.Fatal(err)
	}
	warm, err := p.Create(ctx, opts)
	if err != nil || warm.InstanceRef != s.InstanceRef {
		t.Fatalf("warm start: %+v %v", warm, err)
	}
	if out, _, code := runRealE2B(t, p, warm.InstanceRef, "", "-ec", "cat /dev/shm/marker /workspace/result /root/setting"); code != 0 || out != "memory\nfile\nhome\n" {
		t.Fatalf("warm start: %q, exit %d", out, code)
	}
	if err := p.Stop(ctx, s.InstanceRef); err != nil {
		t.Fatal(err)
	}
	if err := releaseExpired(t, ctx, p, s.InstanceRef, func() bool { return true }); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Inspect(ctx, s.InstanceRef); !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("original sandbox still present: %v", err)
	}
	cold, err := p.Create(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	cleanup(cold.InstanceRef)
	if out, _, code := runRealE2B(t, p, cold.InstanceRef, "", "-ec", "test ! -e /dev/shm/marker && cat /workspace/result /root/setting"); code != 0 || out != "file\nhome\n" || cold.InstanceRef == s.InstanceRef || !cold.WorkspaceRestored {
		t.Fatalf("cold start: %q, exit %d, restored %t", out, code, cold.WorkspaceRestored)
	}
}

func TestE2BPauseClock(t *testing.T) {
	ctx := t.Context()
	cfg := E2BConfig{Scope: "clock", ArchiveDir: t.TempDir()}
	p, _ := newTestE2B(t, cfg)
	vm := ListedSandbox{VolumeRef: "vol-history", InstanceRef: "original", State: "paused", leaseEnd: "first", Labels: map[string]string{"oac.session_id": "history"}}
	check := func(generation int64, want bool) {
		t.Helper()
		due, err := p.ReconcilePause(ctx, vm, generation, 48*time.Hour, nil)
		if err != nil || due != want {
			t.Fatalf("expired=%t err=%v, want %t", due, err, want)
		}
	}
	check(1, false)
	a, err := p.lockWorkspace(ctx, vm.VolumeRef)
	if err != nil {
		t.Fatal(err)
	}
	a.close()
	age := func(elapsed time.Duration) {
		then := time.Now().Add(-elapsed)
		if err := os.Chtimes(a.path+".paused", then, then); err != nil {
			t.Fatal(err)
		}
	}
	age(47*time.Hour + 59*time.Minute)
	p = newTestE2BOn(t, cfg, p.cfg.APIURL)
	check(1, false)
	age(48 * time.Hour)
	check(1, true)
	vm.State = "running"
	check(1, false)
	vm.State = "paused"
	check(1, false)
	age(49 * time.Hour)
	check(2, false)
	age(49 * time.Hour)
	vm.InstanceRef = "replacement"
	check(2, false)
	age(49 * time.Hour)
	vm.leaseEnd = "next"
	check(2, false)
	age(49 * time.Hour)
	vm.leaseEnd = ""
	check(2, false)
}
