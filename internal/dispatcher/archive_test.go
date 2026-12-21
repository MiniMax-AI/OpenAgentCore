package dispatcher

import (
	"context"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
)

type archiveQueue struct {
	inspectNothingQueue
	inspection contracts.WorkInspection
}

func (q *archiveQueue) Inspect(context.Context, []string) ([]contracts.WorkInspection, error) {
	return []contracts.WorkInspection{q.inspection}, nil
}

type archiveProvider struct {
	softwareProvider
	paused       []sandbox.ListedSandbox
	expired      bool
	beforeDelete func()
	released     int
}

func (p *archiveProvider) ListPaused(context.Context) ([]sandbox.ListedSandbox, error) {
	return p.paused, nil
}

func (p *archiveProvider) ReconcilePause(_ context.Context, vm sandbox.ListedSandbox, gen int64, after time.Duration, current func() bool) (bool, error) {
	if vm.State == "running" {
		p.expired = false
	}
	if !p.expired || gen != 2 || after != 48*time.Hour || current == nil || !current() {
		return false, nil
	}
	if p.beforeDelete != nil {
		p.beforeDelete()
	}
	if current() {
		p.released++
	}
	return true, nil
}

func TestArchiveHistoricalPause(t *testing.T) {
	ctx := t.Context()
	const sid = "session"
	stopped := contracts.WorkInspection{SessionID: sid, Generation: 2, State: "stopped", Idle: true, Home: "ours"}
	q := &archiveQueue{inspection: stopped}
	vm := sandbox.ListedSandbox{InstanceRef: "remote", VolumeRef: "vol-session", State: "paused", Labels: map[string]string{"oac.session_id": sid}}
	p := &archiveProvider{paused: []sandbox.ListedSandbox{vm}}
	d := softwareDispatcher(t, q, p)
	d.cfg.PollScope.Home = "ours"
	// The import moved the files and work home, but kept the original history.
	r, err := d.table.UpsertCreating(ctx, "g", sid, 1, "docker", "vol-session", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := d.table.MarkState(ctx, r.SandboxID, "stopped", ""); err != nil {
		t.Fatal(err)
	}
	sweep := func(want int) {
		t.Helper()
		if err := d.ReconcileOnce(ctx); err != nil || p.released != want || len(p.removed) != 0 {
			t.Fatalf("sweep: %v, releases=%d, removed=%v", err, p.released, p.removed)
		}
	}
	p.expired = true
	sweep(0) // disabled
	d.cfg.ArchiveAfter = 48 * time.Hour
	p.expired = false
	sweep(0)
	p.expired = true
	q.inspection.Idle = false
	sweep(0)
	p.paused = nil
	running := vm
	running.State = "running"
	p.listed = []sandbox.ListedSandbox{running}
	if err := d.ReconcileOnce(ctx); err != nil || p.expired {
		t.Fatalf("running sandbox kept its expired clock: %v", err)
	}
	p.listed, p.removed, p.paused = nil, nil, []sandbox.ListedSandbox{vm}
	q.inspection = stopped
	sweep(0)
	p.expired = true
	q.inspection.Home = "elsewhere"
	sweep(0)
	q.inspection = stopped
	p.beforeDelete = func() { q.inspection.Generation++ }
	sweep(0) // new work during backup
	q.inspection = stopped
	p.beforeDelete = nil
	q.inspection.Archived = true
	sweep(1) // an archived conversation can release its VM too
}
