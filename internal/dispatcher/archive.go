package dispatcher

import (
	"context"
	"fmt"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
)

type workspaceArchiver interface {
	ListPaused(context.Context) ([]sandbox.ListedSandbox, error)
	ReconcilePause(context.Context, sandbox.ListedSandbox, int64, time.Duration, func() bool) (bool, error)
}

// Observe the whole backlog, but only wake one expired sandbox per sweep.
func (d *Dispatcher) reconcilePauses(ctx context.Context, p workspaceArchiver, listed map[string][]sandbox.ListedSandbox, inspections map[string]contracts.WorkInspection) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	attempted := false
	for sid, vms := range listed {
		// The work home follows a migrated workspace. Its previous sandboxes
		// row may still name a different provider and instance.
		w := inspections[sid]
		if w.Home == "" || w.Home != d.cfg.PollScope.Home {
			continue
		}
		for _, vm := range vms {
			// A running guest resets the clock even during an open turn.
			if vm.State == "paused" && (len(vms) != 1 || w.Generation <= 0 || w.Deleted ||
				!w.Idle || w.State != string(contracts.WorkStateStopped) || d.isActiveLocally(sid, 0)) {
				continue
			}
			var current func() bool
			if !attempted {
				current = func() bool {
					ins, err := d.wq.Inspect(ctx, []string{sid})
					return err == nil && len(ins) == 1 && ins[0] == w && !d.isActiveLocally(sid, 0)
				}
			}
			due, err := p.ReconcilePause(ctx, vm, w.Generation, d.cfg.ArchiveAfter, current)
			attempted = attempted || due
			if err != nil {
				d.reportErr(fmt.Errorf("archive sandbox %s: %w", vm.InstanceRef, err))
			}
		}
	}
}
