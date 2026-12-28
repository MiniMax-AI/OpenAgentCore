package sandbox

import (
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// Serialize a cold release with a wake, including across processes sharing the
// data directory. The archive is never extracted on the host.
type workspaceArchive struct {
	dir  *os.File
	path string
}

func (p *E2BProvider) lockWorkspace(ctx context.Context, volume string) (*workspaceArchive, error) {
	if p.cfg.ArchiveDir == "" {
		return nil, nil
	}
	key := sha256.Sum256([]byte(p.home + "\x00" + sanitizeSandboxName(volume)))
	dir := filepath.Join(p.cfg.ArchiveDir, fmt.Sprintf("%x", key))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return &workspaceArchive{f, filepath.Join(dir, "workspace.tar.gz")}, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func (a *workspaceArchive) close() {
	if a != nil {
		a.dir.Close()
	}
}

func (a *workspaceArchive) resetPause() error {
	err := os.Remove(a.path + ".paused")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (a *workspaceArchive) remove() error {
	for _, path := range []string{a.path + ".part", a.path + ".paused", a.path} {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	// A crash must not bring back an old archive over a resumed workspace.
	return a.dir.Sync()
}

// ReconcilePause reports whether a pause expired. A nil current only records
// the observation. Hold the lock from checking the clock through release so a
// second dispatcher cannot act on an interval that already ended.
func (p *E2BProvider) ReconcilePause(ctx context.Context, vm ListedSandbox, generation int64, after time.Duration, current func() bool) (bool, error) {
	sessionID := vm.Labels["oac.session_id"]
	if sessionID == "" || vm.VolumeRef != WorkspaceVolume(sessionID) || after <= 0 {
		return false, nil
	}
	a, err := p.lockWorkspace(ctx, vm.VolumeRef)
	if err != nil || a == nil {
		return false, err
	}
	defer a.close()
	if vm.State != "paused" || vm.leaseEnd == "" {
		return false, a.resetPause()
	}
	// Count from first observation. A changed lease (endAt) invalidates
	// the clock even for a wake outside OAC. It never dates the pause.
	path := a.path + ".paused"
	want := fmt.Sprintf("%s %d %s", vm.InstanceRef, generation, vm.leaseEnd)
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return false, err
	}
	if string(b) != want {
		return false, os.WriteFile(path, []byte(want), 0o600)
	}
	info, err := os.Stat(path)
	if err != nil || time.Since(info.ModTime()) < after {
		return false, err
	}
	if current == nil {
		return true, nil
	}
	return true, p.archivePaused(ctx, a, vm, current)
}

// E2B's file service only runs in a live guest. Recheck ownership before
// waking it and before deleting it. No OAC worker starts during this copy.
func (p *E2BProvider) archivePaused(ctx context.Context, a *workspaceArchive, vm ListedSandbox, current func() bool) error {
	sessionID, id := vm.Labels["oac.session_id"], vm.InstanceRef
	// A failed restore may have left a partially populated replacement.
	// Never archive it over the only verified copy.
	source, err := a.source(sessionID)
	if err != nil {
		return err
	}
	if source != "" && source != id {
		return errors.New("previous restore of /workspace still pending")
	}
	path := "/sandboxes/" + url.PathEscape(id)
	check := func(state, lease string) (string, error) {
		var sb e2bListed
		if _, err := p.api(ctx, http.MethodGet, path, nil, &sb); err != nil {
			return "", err
		}
		if sb.ID != id || sb.State != state || sb.EndAt == "" || (lease != "" && sb.EndAt != lease) ||
			sb.Metadata[dockerManagedLabel] != "true" || sb.Metadata[dockerScopeLabel] != p.cfg.Scope ||
			sb.Metadata[dockerVolumeLabel] != vm.VolumeRef || sb.Metadata["oac.session_id"] != sessionID {
			return "", errors.Join(errors.New("sandbox changed during archive"), a.resetPause())
		}
		return sb.EndAt, nil
	}
	changed := errors.New("session changed during archive")
	if !current() {
		return changed
	}
	if _, err := check("paused", vm.leaseEnd); err != nil {
		return err
	}
	// Even a failed copy wakes the guest. A later pause starts a new interval.
	if err := a.resetPause(); err != nil {
		return err
	}
	var live e2bSandbox
	resp, err := p.api(ctx, http.MethodPost, path+"/connect", p.timeoutBody(), &live)
	if err != nil {
		return err
	}
	if live.ID != id || resp.StatusCode != http.StatusCreated {
		return errors.New("sandbox was already running or changed during resume")
	}
	p.envd.Store(id, live)
	defer p.Detach(id)
	// Our own reconnect changes the lease, and so does our own pause: E2B dates a paused
	// sandbox by its pause. Any other change is somebody else's wake.
	lease, saveErr := check("running", "")
	if saveErr == nil {
		saveErr = p.saveWorkspace(ctx, sessionID, id, a)
	}
	if saveErr == nil {
		_, saveErr = check("running", lease)
	}
	pauseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := errors.Join(saveErr, p.Stop(pauseCtx, id)); err != nil {
		return err
	}
	if lease, err = check("paused", ""); err != nil {
		return err
	}
	if !current() {
		return changed
	}
	if _, err := check("paused", lease); err != nil {
		return err
	}
	return p.kill(ctx, id)
}

// E2B runs commands in a guest cgroup. Only this probe and its parent
// daemon may be there. If the guest cannot establish that, keep the VM.
const e2bIdleGuestJS = `const fs = require("fs");
const group = fs.readFileSync("/proc/self/cgroup", "utf8").match(/^0::(\/.+)$/m);
if (!group) process.exit(1);
const dir = "/sys/fs/cgroup" + group[1];
const jobs = fs.readFileSync(dir + "/cgroup.procs", "utf8").trim().split(/\s+/).map(Number);
if (!jobs.includes(process.pid) || jobs.some(p => p !== process.pid && p !== process.ppid) ||
    !/^nr_descendants 0$/m.test(fs.readFileSync(dir + "/cgroup.stat", "utf8"))) process.exit(1);`

// Read the archive back from durable storage and check names, modes, links
// and file contents against the guest before publishing it.
func (p *E2BProvider) saveWorkspace(ctx context.Context, sessionID, id string, a *workspaceArchive) error {
	// Reconnecting also thaws background processes. A live writer could
	// change a file between verification and pause.
	if _, err := p.output(ctx, id, "node", "-e", e2bIdleGuestJS); err != nil {
		return errors.New("could not confirm the sandbox has no background jobs")
	}
	tmp := a.path + ".part"
	f, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(tmp)
	defer f.Close()
	z, _ := gzip.NewWriterLevel(f, gzip.BestSpeed)
	z.Name, z.Comment = id, sessionID
	h, err := p.ExecStream(ctx, id, contracts.ExecStreamSpec{
		Cmd: "tar", Args: []string{"-cf", "-", "-C", "/workspace", "."}, Cwd: "/",
	}, z, io.Discard)
	if err != nil {
		return err
	}
	defer h.Close()
	if code, err := h.Wait(ctx); err != nil || code != 0 {
		return errors.Join(err, fmt.Errorf("archive /workspace: tar exited with %d", code))
	}
	if err := z.Close(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	r, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer r.Close()
	if r.Name != id || r.Comment != sessionID {
		return errors.New("could not verify the owner of the /workspace archive")
	}
	saved := Listing{}
	if err := listArchive(saved, r); err != nil {
		return err
	}
	current, err := p.listWorkspace(ctx, id)
	if err != nil || !maps.Equal(saved, current) {
		return errors.New("could not verify /workspace against the archive")
	}
	if err := os.Rename(tmp, a.path); err != nil {
		return err
	}
	return a.dir.Sync()
}

func (a *workspaceArchive) read(use func(*gzip.Reader) error) error {
	f, err := os.Open(a.path)
	if err != nil {
		return err
	}
	defer f.Close()
	r, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer r.Close()
	return use(r)
}

// Volume names are normalized. Verify the full session ID as well.
func (a *workspaceArchive) source(sessionID string) (string, error) {
	if a == nil {
		return "", nil
	}
	var id string
	err := a.read(func(r *gzip.Reader) error {
		if r.Comment != sessionID || r.Name == "" {
			return errors.New("the /workspace archive does not belong to this session")
		}
		id = r.Name
		return nil
	})
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return id, err
}

func (p *E2BProvider) restoreWorkspace(ctx context.Context, id string, a *workspaceArchive) error {
	if _, err := p.output(ctx, id, "mkdir", "-p", "/workspace"); err != nil {
		return err
	}
	return a.read(func(r *gzip.Reader) error {
		_, _, err := p.writeWorkspace(ctx, id, r)
		return err
	})
}
