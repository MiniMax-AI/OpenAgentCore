package dispatcher

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
)

const (
	defaultMaxSandboxes         = 32
	defaultBlockMs        int64 = 5_000
	defaultReclaimMs      int64 = 45_000
	defaultHandoffMs      int64 = 30_000
	defaultSweepEvery           = 30 * time.Second
	defaultBuildPollEvery       = 2 * time.Second
)

// RebuildReporter notifies Control Plane when an L0 sandbox is rebuilt for a later generation.
type RebuildReporter func(ctx context.Context, sessionID string, generation int64, detail string) error

// MemorySyncer reconciles observed read-write mount files from a live sandbox into persistent MemoryStore.
type MemorySyncer interface {
	SyncFromSession(ctx context.Context, groupID, sessionID, storeID string, observed map[string]string, preservePaths ...map[string]struct{}) error
}

// Config configures the Sandbox Dispatcher and Reconciler.
type Config struct {
	Owner              string
	WorkerRPCURL       string
	WorkerPort         int
	MaxSandboxes       int
	BlockMs            int64
	ReclaimOlderThanMs int64
	HandoffWaitMs      int64
	// SandboxStartTimeoutMs bounds one Provider.Create call, apart from the queue's
	// handoff wait. Zero means contracts.DefaultSandboxStartMs.
	SandboxStartTimeoutMs int64
	SweepInterval         time.Duration
	// BuildPollInterval is how often the dispatcher asks for an environment build to run.
	BuildPollInterval time.Duration
	WorkerIdleMs      int64
	ArchiveAfter      time.Duration
	WorkerWaitMs      int64
	WorkerBusyWaitMs  int64
	WorkerHeartbeatMs int64
	ImageRef          string
	VolumeQuotaMiB    uint32
	OutboundProxyAddr string
	// CopyWorkerFile stages the worker as a copy of its file instead of inline text.
	CopyWorkerFile      bool
	AllowPrivateGitURLs bool
	ProviderName        string
	PollScope           contracts.WorkPollScope
	Telemetry           *telemetry.Telemetry
	RebuildReporter     RebuildReporter
	MemorySyncer        MemorySyncer
	WorkerStdout        io.Writer
	WorkerStderr        io.Writer
	OnError             func(error)
}

type activeSandbox struct {
	sessionID    string
	generation   int64
	groupID      string
	sandboxID    string
	instanceRef  string
	memoryMounts []contracts.SandboxMemoryMount
	syncMu       sync.Mutex
	handle       contracts.ExecHandle
	cancel       context.CancelFunc
	done         chan struct{}
}

// Dispatcher consumes WorkQueue demand, maintains the `sandboxes` desired-state table,
// drives SandboxProvider L0 VMs + worker processes, and reconciles orphans and deletes.
type Dispatcher struct {
	cfg      Config
	wq       contracts.WorkQueue
	provider contracts.SandboxProvider
	table    SandboxStateStore

	sem    chan struct{}
	mu     sync.Mutex
	active map[string]*activeSandbox
	// createFailures counts consecutive failed sandbox starts per session. Each retry is a
	// new generation with a new work ID, so the session is what stays the same.
	createFailures map[string]int

	wg sync.WaitGroup
}

// maxCreateAttempts is how many times in a row a sandbox may fail to start before the
// session is told.
const maxCreateAttempts = 3

// sandboxStartBudget bounds all create attempts of one start. A failing start must tell the
// session why before the runner's wait for the first tool result (~2 minutes), which the
// dispatcher must not import, so this stays well under it, leaving room for poll latency
// and for the failure to reach the session. Attempts run in this one claim with no reclaim
// wait between them.
const sandboxStartBudget = 90 * time.Second

// minStartAttempt is the least budget left that is worth another create attempt.
const minStartAttempt = 2 * time.Second

// ParseStartTimeout reads a sandbox-start timeout from raw (a Go duration such as "90s"),
// giving contracts.DefaultSandboxStartMs when raw is empty and an error when it is
// malformed or not positive. Both binaries use it so a bad OAC_SANDBOX_START_TIMEOUT is
// refused the same way rather than silently falling back in one and exiting in the other.
func ParseStartTimeout(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Duration(contracts.DefaultSandboxStartMs) * time.Millisecond, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, fmt.Errorf("sandbox start timeout %q is not a duration like 90s: %w", raw, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("sandbox start timeout %q must be positive", raw)
	}
	return d, nil
}

func New(cfg Config, wq contracts.WorkQueue, provider contracts.SandboxProvider, table *SandboxTable) *Dispatcher {
	var st SandboxStateStore
	if table != nil {
		st = table
	}
	return NewWithStateStore(cfg, wq, provider, st)
}

// NewWithStateStore constructs a Dispatcher backed by any SandboxStateStore (MySQL or local file).
func NewWithStateStore(cfg Config, wq contracts.WorkQueue, provider contracts.SandboxProvider, table SandboxStateStore) *Dispatcher {
	if cfg.Owner == "" {
		cfg.Owner = "disp_" + newSandboxID()[4:]
	}
	if cfg.MaxSandboxes <= 0 {
		cfg.MaxSandboxes = defaultMaxSandboxes
	}
	if cfg.BlockMs <= 0 {
		cfg.BlockMs = defaultBlockMs
	}
	if cfg.ReclaimOlderThanMs <= 0 {
		cfg.ReclaimOlderThanMs = defaultReclaimMs
	}
	if cfg.HandoffWaitMs <= 0 {
		cfg.HandoffWaitMs = defaultHandoffMs
	}
	if cfg.SandboxStartTimeoutMs <= 0 {
		cfg.SandboxStartTimeoutMs = contracts.DefaultSandboxStartMs
	}
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = defaultSweepEvery
	}
	if cfg.BuildPollInterval <= 0 {
		cfg.BuildPollInterval = defaultBuildPollEvery
	}
	return &Dispatcher{
		cfg:      cfg,
		wq:       wq,
		provider: provider,
		table:    table,
		sem:      make(chan struct{}, cfg.MaxSandboxes),
		active:   make(map[string]*activeSandbox),

		createFailures: make(map[string]int),
	}
}

func (d *Dispatcher) reportErr(err error) {
	if err != nil && d.cfg.OnError != nil {
		d.cfg.OnError(err)
	}
}

// Owner is the name this dispatcher polls for work under.
func (d *Dispatcher) Owner() string { return d.cfg.Owner }

func (d *Dispatcher) ActiveCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.active)
}

func (d *Dispatcher) isActiveLocally(sessionID string, generation int64) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	act, ok := d.active[sessionID]
	if !ok {
		return false
	}
	return generation == 0 || act.generation == generation
}

// Start runs the Poll loop and Reconciler loop until ctx is cancelled, then waits for
// active worker handlers to stop cleanly.
func (d *Dispatcher) Start(ctx context.Context) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Tell the queue which sandboxes this dispatcher runs and where it keeps their files.
	// Without a home the dispatcher still works; its sessions are then not tied to it.
	d.cfg.PollScope.Provider = sandbox.ProviderName(d.provider)
	d.cfg.PollScope.IdleMs = d.cfg.WorkerIdleMs
	if hp, ok := d.provider.(sandbox.HomeProvider); ok {
		home, err := hp.Home(runCtx)
		if err != nil {
			return fmt.Errorf("sandbox provider home: %w", err)
		}
		d.cfg.PollScope.Home = home
	}

	// Initial startup sweep reconciles any leftovers from prior process crashes.
	if err := d.ReconcileOnce(runCtx); err != nil && runCtx.Err() == nil {
		d.reportErr(fmt.Errorf("startup reconcile: %w", err))
	}

	reconcileDone := make(chan struct{})
	go func() {
		defer close(reconcileDone)
		ticker := time.NewTicker(d.cfg.SweepInterval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				if err := d.ReconcileOnce(runCtx); err != nil && runCtx.Err() == nil {
					d.reportErr(fmt.Errorf("periodic reconcile: %w", err))
				}
			}
		}
	}()

	buildsDone := make(chan struct{})
	go func() {
		defer close(buildsDone)
		d.runBuilds(runCtx)
	}()

	for {
		if runCtx.Err() != nil {
			break
		}
		select {
		case d.sem <- struct{}{}:
		case <-time.After(time.Duration(d.cfg.BlockMs) * time.Millisecond):
			// Every slot is busy, so nothing polls. Say we are alive anyway: a dispatcher
			// that goes quiet loses its sessions to another home.
			if b, ok := d.wq.(contracts.DispatcherBeater); ok {
				if err := b.Beat(runCtx, d.cfg.Owner, d.cfg.PollScope); err != nil && runCtx.Err() == nil {
					d.reportErr(fmt.Errorf("dispatcher beat: %w", err))
				}
			}
			continue
		case <-runCtx.Done():
			goto shutdown
		}

		var item *contracts.WorkItem
		var err error
		if swq, ok := d.wq.(contracts.ScopedWorkQueue); ok {
			item, err = swq.PollScoped(runCtx, d.cfg.Owner, d.cfg.BlockMs, d.cfg.ReclaimOlderThanMs, d.cfg.HandoffWaitMs, d.cfg.PollScope)
		} else {
			item, err = d.wq.Poll(runCtx, d.cfg.Owner, d.cfg.BlockMs, d.cfg.ReclaimOlderThanMs, d.cfg.HandoffWaitMs)
		}
		if err != nil {
			<-d.sem
			if runCtx.Err() != nil {
				break
			}
			d.reportErr(fmt.Errorf("work queue poll: %w", err))
			select {
			case <-time.After(200 * time.Millisecond):
			case <-runCtx.Done():
			}
			continue
		}
		if item == nil {
			<-d.sem
			continue
		}

		d.wg.Add(1)
		go func(work *contracts.WorkItem) {
			defer d.wg.Done()
			defer func() { <-d.sem }()
			d.handleWorkItem(runCtx, work)
		}(item)
	}

shutdown:
	cancel()
	<-reconcileDone
	<-buildsDone
	d.stopAllLocal()
	d.wg.Wait()
	return nil
}

func (d *Dispatcher) stopAllLocal() {
	d.mu.Lock()
	type stopTarget struct {
		cancel context.CancelFunc
		handle contracts.ExecHandle
		done   chan struct{}
	}
	list := make([]stopTarget, 0, len(d.active))
	for _, a := range d.active {
		list = append(list, stopTarget{cancel: a.cancel, handle: a.handle, done: a.done})
	}
	d.mu.Unlock()
	for _, t := range list {
		t.cancel()
		if t.handle != nil {
			_ = t.handle.Kill(context.Background())
		}
		<-t.done
	}
}

func (d *Dispatcher) stopLocalSession(sessionID string, maxGenExclusive int64) {
	for {
		d.mu.Lock()
		act, ok := d.active[sessionID]
		if !ok || (maxGenExclusive > 0 && act.generation >= maxGenExclusive) {
			d.mu.Unlock()
			return
		}
		cancelFn := act.cancel
		h := act.handle
		done := act.done
		d.mu.Unlock()

		cancelFn()
		if h != nil {
			_ = h.Kill(context.Background())
		}
		<-done
	}
}

func (d *Dispatcher) acquireLocalSlot(parentCtx context.Context, sessionID string, generation int64) (*activeSandbox, context.Context, context.CancelFunc, bool) {
	for {
		d.mu.Lock()
		if cur, ok := d.active[sessionID]; ok {
			if cur.generation > generation {
				d.mu.Unlock()
				return nil, nil, nil, false
			}
			cancelFn := cur.cancel
			h := cur.handle
			done := cur.done
			d.mu.Unlock()

			cancelFn()
			if h != nil {
				_ = h.Kill(context.Background())
			}
			<-done
			continue
		}
		slotCtx, slotCancel := context.WithCancel(parentCtx)
		act := &activeSandbox{
			sessionID:  sessionID,
			generation: generation,
			cancel:     slotCancel,
			done:       make(chan struct{}),
		}
		d.active[sessionID] = act
		d.mu.Unlock()
		return act, slotCtx, slotCancel, true
	}
}

func (d *Dispatcher) handleWorkItem(parentCtx context.Context, work *contracts.WorkItem) {
	// Atomically fence against newer local generations and tear down older generations before registering.
	act, slotCtx, slotCancel, ok := d.acquireLocalSlot(parentCtx, work.SessionID, work.Generation)
	if !ok {
		return
	}

	defer func() {
		slotCancel()
		d.mu.Lock()
		if cur, ok := d.active[work.SessionID]; ok && cur == act {
			delete(d.active, work.SessionID)
		}
		d.mu.Unlock()
		close(act.done)
	}()

	volRef := "vol-" + work.SessionID
	provName := sandbox.ProviderName(d.provider)
	caps := sandbox.ProviderCapabilities(d.provider)

	// The queue holds a session back while its build runs, so a build that is not ready
	// here has failed or is gone. The session is told why; starting again cannot help.
	if work.Spec.EnvironmentBuildID != "" && work.Spec.EnvironmentBuildStatus != "ready" {
		reason := "the build of the environment's software failed: " + work.Spec.EnvironmentBuildReason
		if work.Spec.EnvironmentBuildStatus != "error" {
			reason = fmt.Sprintf("the environment's build %s is %s", work.Spec.EnvironmentBuildID, work.Spec.EnvironmentBuildStatus)
		}
		d.reportErr(fmt.Errorf("session %s: %s", work.SessionID, reason))
		d.startFailed(work, errors.New(reason), true)
		return
	}
	if work.Spec.ResourcesRefused != "" {
		d.startFailed(work, errors.New(work.Spec.ResourcesRefused), true)
		return
	}
	if work.Spec.HarnessRefused != "" {
		d.startFailed(work, errors.New(work.Spec.HarnessRefused), true)
		return
	}

	// Step 1: Write `sandboxes` desired-state row BEFORE calling Provider.Create.
	row, err := d.table.UpsertCreating(
		slotCtx,
		work.Spec.GroupID,
		work.SessionID,
		work.Generation,
		provName,
		volRef,
		work.Spec.EnvironmentBuildID,
	)
	if err != nil {
		d.reportErr(fmt.Errorf("sandboxes upsert creating (%s g%d): %w", work.SessionID, work.Generation, err))
		return
	}
	act.sandboxID = row.SandboxID

	slotCtx, cancelClaim := context.WithCancelCause(slotCtx)
	defer cancelClaim(nil)
	shared, isShared := d.provider.(sandbox.SharedInstanceProvider)
	cleanupVM := func(instanceRef, state, detail string) {
		if instanceRef != "" {
			// An owner can change while Stop is closing the worker relay.
			// Keep shared startup cleanup inside the claim until the last RPC.
			parent := context.Background()
			if isShared && state == "failed" {
				parent = slotCtx
			}
			cCtx, cCancel := context.WithTimeout(parent, 15*time.Second)
			if cCtx.Err() == nil {
				_ = d.provider.Stop(cCtx, instanceRef)
			}
			if isShared && parent.Err() != nil {
				shared.Detach(instanceRef)
			} else {
				_ = d.provider.Remove(cCtx, instanceRef)
			}
			cCancel()
		}
		mCtx, mCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = d.table.MarkState(mCtx, row.SandboxID, state, detail)
		mCancel()
	}

	// The worker starts only as the build the session is bound to: its file must have the
	// digest the session holds.
	var patches []contracts.RootfsPatch
	if work.Spec.WorkerEntrypoint != "" && work.Spec.WorkerArtifactSHA != "" {
		bundleBytes, rErr := os.ReadFile(work.Spec.WorkerEntrypoint)
		if rErr != nil {
			d.reportErr(fmt.Errorf("read worker artifact %s: %w", work.Spec.WorkerEntrypoint, rErr))
			cleanupVM("", "failed", rErr.Error())
			d.startFailed(work, fmt.Errorf("the harness worker %s cannot be read: %w", work.Spec.WorkerEntrypoint, rErr), true)
			return
		}
		sum := sha256.Sum256(bundleBytes)
		gotSHA := hex.EncodeToString(sum[:])
		if !strings.EqualFold(gotSHA, work.Spec.WorkerArtifactSHA) {
			err := fmt.Errorf("the worker of the harness %s@%s has changed since the session started: its sha256 is %s, and the session runs with %s",
				work.Spec.HarnessID, work.Spec.HarnessVersion, gotSHA, work.Spec.WorkerArtifactSHA)
			d.reportErr(err)
			cleanupVM("", "failed", err.Error())
			d.startFailed(work, err, true)
			return
		}
		if d.cfg.CopyWorkerFile {
			patches = append(patches, contracts.RootfsPatch{
				Kind:    contracts.PatchCopyFile,
				Src:     work.Spec.WorkerEntrypoint,
				Path:    "/opt/oac/worker.mjs",
				Mode:    0o644,
				Replace: true,
			})
		} else {
			patches = append(patches, contracts.RootfsPatch{
				Kind:    contracts.PatchText,
				Path:    "/opt/oac/worker.mjs",
				Content: string(bundleBytes),
				Mode:    0o644,
				Replace: true,
			})
		}
	}
	patches = appendFileMountPatches(patches, work.Spec.FileMounts)
	patches = appendMemoryMountPatches(patches, work.Spec.MemoryMounts)
	patches = appendSkillMountPatches(patches, work.Spec.SkillMounts)

	// A session that arrives from another home must not reuse stale files here.
	moved := work.PreviousHome != "" && work.PreviousHome != d.cfg.PollScope.Home
	prepare := func(ctx context.Context) error {
		if moved {
			if err := d.clearWorkspace(ctx, work.SessionID, volRef); err != nil {
				return fmt.Errorf("clear old workspace %s: %w", volRef, err)
			}
		}
		if ve, ok := d.provider.(sandbox.VolumeEnsurer); ok {
			if err := ve.EnsureVolume(ctx, volRef, d.cfg.VolumeQuotaMiB); err != nil {
				return fmt.Errorf("ensure volume %s: %w", volRef, err)
			}
		}
		return nil
	}
	// A shared instance is itself the volume. Its lookup can be cooling down
	// and belongs inside the same claim and retry budget as Create.
	if !isShared {
		if err := prepare(slotCtx); err != nil {
			d.reportErr(err)
			cleanupVM("", "failed", err.Error())
			return
		}
		prepare = nil
	}

	stopKeep, err := d.keepClaim(slotCtx, work, cancelClaim)
	if err != nil {
		d.reportErr(fmt.Errorf("verify work claim (%s): %w", work.WorkID, err))
		cleanupVM("", "failed", err.Error())
		return
	}
	defer stopKeep()
	// Fail releases the claim. Finish cleanup first: the next owner can
	// reuse this same instance before the queue's response reaches us.
	startFailed := func(instanceRef string, err error, final bool, detail string) {
		cleanupVM(instanceRef, "failed", detail)
		if slotCtx.Err() == nil {
			d.startFailed(work, err, final)
		}
	}

	swCtx, swCancel := context.WithTimeout(slotCtx, envInstallTimeout)
	sw, err := d.software(swCtx, work)
	swCancel()
	if err != nil {
		err = fmt.Errorf("the environment's software: %w", err)
		d.reportErr(fmt.Errorf("session %s: %w", work.SessionID, err))
		startFailed("", err, isBuildError(err), err.Error())
		return
	}

	labels := map[string]string{
		"oac.session_id": work.SessionID,
		"oac.generation": strconv.FormatInt(work.Generation, 10),
		"oac.attempt":    strconv.Itoa(row.Attempt),
		"oac.volume_ref": volRef,
	}
	if work.Spec.WorkerArtifactSHA != "" {
		labels["oac.worker_artifact_sha256"] = work.Spec.WorkerArtifactSHA
	}
	if work.Spec.EnvironmentBuildID != "" {
		labels["oac.env_build_id"] = work.Spec.EnvironmentBuildID
	}

	sbName := fmt.Sprintf("oac-%s-g%d-a%d", work.SessionID, work.Generation, row.Attempt)
	createOpts := contracts.SandboxCreateOptions{
		SandboxName:       sbName,
		SessionID:         work.SessionID,
		Generation:        work.Generation,
		Attempt:           row.Attempt,
		ImageRef:          sw.image,
		VolumeName:        volRef,
		NetworkingJSON:    work.Spec.NetworkingJSON,
		WorkerPort:        d.cfg.WorkerPort,
		OutboundProxyAddr: d.cfg.OutboundProxyAddr,
		Patches:           patches,
		Secrets:           work.Spec.Secrets,
		Labels:            labels,
	}
	createOpts.MemoryMiB, createOpts.CPUs = sandboxSize(work.Spec.Resources)

	createStart := time.Now()
	startTimeout := time.Duration(d.cfg.SandboxStartTimeoutMs) * time.Millisecond
	handoffWait := time.Duration(d.cfg.HandoffWaitMs) * time.Millisecond
	// handoffCtx spans every create attempt within the start budget, then the handoff wait
	// for the steps after a create succeeds (worker exec, mark running, ack).
	startWait := sandboxStartBudget + handoffWait
	if sw.script != "" {
		startWait += envInstallTimeout
	}
	if work.Spec.Setup != "" {
		startWait += sandbox.SetupTimeout
	}
	handoffCtx, handoffCancel := context.WithTimeout(slotCtx, startWait)
	if work.Spec.Traceparent != "" {
		if sc, ok := telemetry.ParseTraceparent(work.Spec.Traceparent); ok {
			handoffCtx = telemetry.ContextWithSpanContext(handoffCtx, sc)
		}
	}

	// Create the sandbox. A non-final failure is retried here, in this one claim with no
	// reclaim wait, until the attempt cap or the start budget runs out; then the reason is
	// given to the session, so a doomed start is reported well before the first tool call's
	// wait rather than a reclaim window per attempt. keepClaim holds the lease throughout.
	var inst *contracts.SandboxInstance
	startCtx := sandbox.WithStartRetries(handoffCtx)
	createCalls := 0
	for attempt := 0; ; attempt++ {
		attemptTimeout := startTimeout
		if left := sandboxStartBudget - time.Since(createStart); left < attemptTimeout {
			attemptTimeout = left
		}
		createCtx, createCancel := context.WithTimeout(startCtx, attemptTimeout)
		var sbSpan *telemetry.Span
		var got *contracts.SandboxInstance
		var cErr error
		if prepare != nil {
			cErr = prepare(createCtx)
			if cErr == nil {
				prepare = nil
			}
		}
		if cErr == nil {
			if d.cfg.Telemetry != nil {
				createCtx, sbSpan = d.cfg.Telemetry.Tracer.StartSpan(createCtx, "ma.sandbox.create",
					"ma.session_id", work.SessionID, "ma.sandbox.attempt", strconv.Itoa(createCalls))
			}
			createCalls++
			got, cErr = d.provider.Create(createCtx, createOpts)
		}
		createCancel()
		startKind := contracts.SandboxStartNew
		if cErr == nil && got != nil && got.StartKind != "" {
			startKind = got.StartKind
		}
		if sbSpan != nil {
			if cErr != nil {
				sbSpan.SetAttr("ma.sandbox.outcome", "error")
			} else {
				sbSpan.SetAttr("ma.sandbox.outcome", "ok")
				sbSpan.SetAttr("ma.sandbox.kind", startKind)
			}
			sbSpan.End()
		}
		if cErr == nil {
			inst = got
			if d.cfg.Telemetry != nil && d.cfg.Telemetry.Metrics != nil {
				providerName := d.cfg.ProviderName
				if providerName == "" {
					providerName = "sandbox"
				}
				mode := "cold"
				if startKind != contracts.SandboxStartNew {
					mode = "warm"
				}
				d.cfg.Telemetry.Metrics.SandboxReadyMs.Observe(float64(time.Since(createStart).Microseconds())/1000.0, providerName, mode)
			}
			break
		}
		d.reportErr(fmt.Errorf("provider.Create (%s): %w", sbName, cErr))
		if attempt+1 >= maxCreateAttempts || !sandbox.WaitForRetry(handoffCtx, cErr, createStart.Add(sandboxStartBudget-minStartAttempt)) {
			handoffCancel()
			if isShared {
				sbName = ""
			}
			startFailed(sbName, cErr, true, cErr.Error())
			return
		}
	}
	d.mu.Lock()
	delete(d.createFailures, work.SessionID)
	act.instanceRef = inst.InstanceRef
	act.groupID = work.Spec.GroupID
	act.memoryMounts = append([]contracts.SandboxMemoryMount(nil), work.Spec.MemoryMounts...)
	d.mu.Unlock()

	if len(work.Spec.GitRepos) > 0 {
		if gErr := d.stageGitRepos(handoffCtx, inst.InstanceRef, work.Spec.GitRepos); gErr != nil {
			handoffCancel()
			d.reportErr(fmt.Errorf("stage git repos (%s): %w", sbName, gErr))
			cleanupVM(inst.InstanceRef, "failed", gErr.Error())
			return
		}
	}

	if sw.script != "" {
		installCtx, installCancel := context.WithTimeout(handoffCtx, envInstallTimeout)
		iErr := d.install(installCtx, inst.InstanceRef, sw.plan, sw.script, d.cfg.WorkerStderr)
		installCancel()
		if iErr != nil {
			handoffCancel()
			iErr = fmt.Errorf("installing the environment's software failed at %w", iErr)
			d.reportErr(fmt.Errorf("session %s: %w", work.SessionID, iErr))
			startFailed(inst.InstanceRef, iErr, isBuildError(iErr), iErr.Error())
			return
		}
	}
	// What the environment's ENV steps set reaches the agent's commands through the worker,
	// and so do the environment's variables and the vaults' plain values, which win over the
	// ENV steps. A vault secret's variable is the sandbox's own: it holds the placeholder.
	workerEnv := maps.Clone(sw.env)
	if len(work.Spec.Env) > 0 {
		if workerEnv == nil {
			workerEnv = make(map[string]string, len(work.Spec.Env))
		}
		maps.Copy(workerEnv, work.Spec.Env)
	}
	for _, sec := range work.Spec.Secrets {
		delete(workerEnv, strings.TrimSpace(sec.EnvVar))
	}
	tp := telemetry.TraceparentFromContext(handoffCtx)
	if tp == "" {
		tp = work.Spec.Traceparent
	}
	if tp != "" {
		if workerEnv == nil {
			workerEnv = make(map[string]string)
		}
		workerEnv["OAC_TRACEPARENT"] = tp
	}
	var secNames []string
	if len(work.Spec.Secrets) > 0 {
		seenSec := make(map[string]struct{}, len(work.Spec.Secrets))
		for _, sec := range work.Spec.Secrets {
			name := strings.TrimSpace(sec.EnvVar)
			if name == "" {
				continue
			}
			if _, ok := seenSec[name]; ok {
				continue
			}
			seenSec[name] = struct{}{}
			secNames = append(secNames, name)
		}
		if len(secNames) > 0 {
			if workerEnv == nil {
				workerEnv = make(map[string]string)
			}
			workerEnv["OAC_SECRET_ENV_NAMES"] = strings.Join(secNames, ",")
		}
	}

	// The setup script gets what the worker gives the agent's commands.
	if work.Spec.Setup != "" {
		env := maps.Clone(workerEnv)
		if env == nil {
			env = make(map[string]string, 2)
		}
		delete(env, "OAC_SECRET_ENV_NAMES")
		env["HOME"], env["WORKSPACE"] = "/root", "/workspace"
		sErr := sandbox.RunSetup(handoffCtx, d.provider, inst.InstanceRef, sandbox.Setup{
			Script: work.Spec.Setup, Cwd: "/workspace", Env: env, SecretNames: secNames,
		})
		if sErr != nil {
			handoffCancel()
			logged := sErr
			var se *sandbox.SetupError
			if errors.As(sErr, &se) {
				// What the script printed is for the session, not for this log.
				logged = errors.New("the environment's setup script " + se.Reason)
			}
			d.reportErr(fmt.Errorf("session %s: %w", work.SessionID, logged))
			startFailed(inst.InstanceRef, sErr, se != nil, logged.Error())
			return
		}
	}

	// Say so, to the agent and to whoever reads the session, whatever the provider. The
	// session does not run until it has been told: the next attempt is still a move.
	if moved && d.cfg.RebuildReporter != nil {
		if rErr := d.cfg.RebuildReporter(slotCtx, work.SessionID, work.Generation, contracts.RebuildWorkspaceLost); rErr != nil {
			handoffCancel()
			d.reportErr(fmt.Errorf("rebuild reporter (%s g%d): %w", work.SessionID, work.Generation, rErr))
			cleanupVM(inst.InstanceRef, "failed", rErr.Error())
			return
		}
	}

	// Restoring an archive, like an L0 rebuild, keeps the files but loses processes.
	if !moved && (!caps.PauseResume || inst.WorkspaceRestored) && d.cfg.RebuildReporter != nil {
		rebuilt := inst.WorkspaceRestored || work.Generation > 1
		if !rebuilt {
			if hasPrior, hErr := d.table.HasPriorGeneration(slotCtx, work.SessionID, work.Generation); hErr == nil && hasPrior {
				rebuilt = true
			}
		}
		if rebuilt {
			if d.cfg.Telemetry != nil && d.cfg.Telemetry.Metrics != nil {
				d.cfg.Telemetry.Metrics.RebuildTotal.Inc("L0")
			}
			if rErr := d.cfg.RebuildReporter(slotCtx, work.SessionID, work.Generation, ""); rErr != nil {
				d.reportErr(fmt.Errorf("rebuild reporter (%s g%d): %w", work.SessionID, work.Generation, rErr))
			}
		}
	}

	args := []string{
		"/opt/oac/worker.mjs",
		"--url", d.cfg.WorkerRPCURL,
		"--session-id", work.SessionID,
		"--generation", strconv.FormatInt(work.Generation, 10),
		"--workspace", "/workspace",
		"--home", "/root",
		"--events-dir", "/mnt/session/events",
	}
	if d.cfg.WorkerIdleMs > 0 {
		args = append(args, "--idle-ms", strconv.FormatInt(d.cfg.WorkerIdleMs, 10))
	}
	if d.cfg.WorkerWaitMs > 0 {
		args = append(args, "--wait-ms", strconv.FormatInt(d.cfg.WorkerWaitMs, 10))
	}
	if d.cfg.WorkerBusyWaitMs > 0 {
		args = append(args, "--busy-wait-ms", strconv.FormatInt(d.cfg.WorkerBusyWaitMs, 10))
	}
	if d.cfg.WorkerHeartbeatMs > 0 {
		args = append(args, "--heartbeat-ms", strconv.FormatInt(d.cfg.WorkerHeartbeatMs, 10))
	}

	handle, err := d.provider.ExecStream(handoffCtx, inst.InstanceRef, contracts.ExecStreamSpec{
		Cmd:       "node",
		Args:      args,
		Cwd:       "/workspace",
		Env:       workerEnv,
		StdinData: []byte(work.Secret),
	}, d.cfg.WorkerStdout, d.cfg.WorkerStderr)
	if err != nil {
		handoffCancel()
		d.reportErr(fmt.Errorf("provider.ExecStream (%s): %w", inst.InstanceRef, err))
		cleanupVM(inst.InstanceRef, "failed", err.Error())
		return
	}
	d.mu.Lock()
	act.handle = handle
	d.mu.Unlock()

	if err := d.table.MarkRunning(handoffCtx, row.SandboxID, inst.InstanceRef); err != nil {
		handoffCancel()
		_ = handle.Kill(context.Background())
		_ = handle.Close()
		d.reportErr(fmt.Errorf("sandboxes mark running (%s): %w", row.SandboxID, err))
		cleanupVM(inst.InstanceRef, "failed", err.Error())
		return
	}

	// A renewal can report a lost claim while a successful Ack is in flight.
	err = d.wq.Ack(handoffCtx, work.WorkID, d.cfg.Owner)
	stopKeep()
	if err == nil && isShared {
		err = context.Cause(slotCtx)
	}
	if err != nil {
		cancelClaim(err)
		handoffCancel()
		_ = handle.Kill(context.Background())
		_ = handle.Close()
		d.reportErr(fmt.Errorf("work ack (%s): %w", work.WorkID, err))
		cleanupVM(inst.InstanceRef, "failed", err.Error())
		return
	}
	handoffCancel()

	// Wait until worker exits (idle / lost / stopped / crash) or Dispatcher shuts down.
	waitDone := make(chan struct{})
	var exitCode int
	var waitErr error
	go func() {
		defer close(waitDone)
		exitCode, waitErr = handle.Wait(context.Background())
	}()

	select {
	case <-waitDone:
	case <-slotCtx.Done():
		_ = handle.Kill(context.Background())
		<-waitDone
	}
	_ = handle.Close()

	if len(work.Spec.MemoryMounts) > 0 && d.cfg.MemorySyncer != nil {
		syncCtx, syncCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if sErr := d.SyncSessionMemories(syncCtx, work.SessionID); sErr != nil {
			d.reportErr(fmt.Errorf("sync session memories (%s): %w", work.SessionID, sErr))
		}
		syncCancel()
	}

	stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, _ = d.wq.Stop(stopCtx, work.WorkID, work.Secret)
	stopCancel()

	detail := fmt.Sprintf("worker_exit_code=%d", exitCode)
	if waitErr != nil {
		detail = fmt.Sprintf("worker_exit_code=%d err=%v", exitCode, waitErr)
	}
	cleanupVM(inst.InstanceRef, "stopped", detail)
}

// ReconcileOnce performs one full Reconciler pass: orphan/stale VM cleanup and
// DELETE cascade (destroy VMs BEFORE RemoveVolume -> ConfirmDeleted).
func (d *Dispatcher) ReconcileOnce(ctx context.Context) error {
	var listed []sandbox.ListedSandbox
	if lister, ok := d.provider.(sandbox.SandboxLister); ok {
		var err error
		listed, err = lister.List(ctx)
		if err != nil {
			return fmt.Errorf("provider.List: %w", err)
		}
	}

	archiver, _ := d.provider.(workspaceArchiver)
	if d.cfg.ArchiveAfter > 0 && archiver != nil {
		paused, err := archiver.ListPaused(ctx)
		if err != nil {
			d.reportErr(fmt.Errorf("list paused sandboxes: %w", err))
		} else {
			listed = append(listed, paused...)
		}
	}
	dbRows, err := d.table.ListNonDeleted(ctx)
	if err != nil {
		return fmt.Errorf("sandboxes.ListNonDeleted: %w", err)
	}

	sessionSet := make(map[string]struct{})
	bySessionListed := make(map[string][]sandbox.ListedSandbox)
	for _, vm := range listed {
		sid := sessionIDFromListed(vm)
		// A build's sandbox belongs to no session; the build removes it.
		if sid == "" || vm.Labels[buildSandboxLabel] != "" {
			continue
		}
		sessionSet[sid] = struct{}{}
		bySessionListed[sid] = append(bySessionListed[sid], vm)
	}
	bySessionRows := make(map[string][]SandboxRow)
	for _, r := range dbRows {
		sessionSet[r.SessionID] = struct{}{}
		bySessionRows[r.SessionID] = append(bySessionRows[r.SessionID], r)
	}

	var inspections map[string]contracts.WorkInspection
	if len(sessionSet) > 0 {
		allIDs := make([]string, 0, len(sessionSet))
		for sid := range sessionSet {
			allIDs = append(allIDs, sid)
		}
		inspections = make(map[string]contracts.WorkInspection, len(allIDs))
		for start := 0; start < len(allIDs); start += 1000 {
			end := start + 1000
			if end > len(allIDs) {
				end = len(allIDs)
			}
			batch, err := d.wq.Inspect(ctx, allIDs[start:end])
			if err != nil {
				return fmt.Errorf("workQueue.Inspect: %w", err)
			}
			for _, ins := range batch {
				inspections[ins.SessionID] = ins
			}
		}

		for sid, vms := range bySessionListed {
			ins, ok := inspections[sid]
			for _, vm := range vms {
				if vm.State == "paused" && archiver != nil {
					continue
				}
				vmGen, _ := strconv.ParseInt(vm.Labels["oac.generation"], 10, 64)
				if ok && !ins.Deleted && ins.State != string(contracts.WorkStateStopped) &&
					(vmGen == 0 || vmGen >= ins.Generation) && d.isActiveLocally(sid, vmGen) {
					continue
				}
				shouldDestroy := !ok || ins.Deleted || ins.State == string(contracts.WorkStateStopped) || (vmGen > 0 && vmGen < ins.Generation)
				if shouldDestroy {
					_ = d.provider.Stop(ctx, vm.InstanceRef)
					_ = d.provider.Remove(ctx, vm.InstanceRef)
					if d.cfg.Telemetry != nil && d.cfg.Telemetry.Metrics != nil {
						d.cfg.Telemetry.Metrics.OrphanReconciledTotal.Inc()
					}
					for _, r := range bySessionRows[sid] {
						if r.ProviderInstanceRef == vm.InstanceRef || (vmGen > 0 && r.Generation == vmGen) {
							_ = d.table.MarkState(ctx, r.SandboxID, "stopped", "reconciled")
						}
					}
				}
			}
		}

		// Clean DB rows whose session work stopped, moved to a newer generation, or was deleted.
		// Preserve current-generation creating/active rows owned by another live dispatcher.
		for sid, rows := range bySessionRows {
			ins, hasIns := inspections[sid]
			for _, r := range rows {
				if r.State != "creating" && r.State != "running" {
					continue
				}
				if d.isActiveLocally(sid, r.Generation) {
					continue
				}
				otherLive := hasIns && !ins.Deleted &&
					(ins.State == string(contracts.WorkStateStarting) || ins.State == string(contracts.WorkStateActive)) &&
					r.Generation == ins.Generation
				if otherLive {
					continue
				}
				if !hasIns || ins.Deleted || ins.State == string(contracts.WorkStateStopped) || r.Generation < ins.Generation {
					_ = d.table.MarkState(ctx, r.SandboxID, "stopped", "reconciled_stale_db")
					if d.cfg.Telemetry != nil && d.cfg.Telemetry.Metrics != nil {
						d.cfg.Telemetry.Metrics.OrphanReconciledTotal.Inc()
					}
				}
			}
		}
	}

	// Process DELETE cascade: destroy all VMs BEFORE RemoveVolume, then ConfirmDeleted.
	type scopedPendingDeleteQueue interface {
		PendingDeletesScoped(ctx context.Context, limit int, scope contracts.WorkPollScope) ([]contracts.PendingVolumeDelete, error)
	}
	var dels []contracts.PendingVolumeDelete
	if sdq, ok := d.wq.(scopedPendingDeleteQueue); ok {
		dels, err = sdq.PendingDeletesScoped(ctx, 100, d.cfg.PollScope)
	} else {
		dels, err = d.wq.PendingDeletes(ctx, 100)
	}
	if err != nil {
		return fmt.Errorf("workQueue.PendingDeletes: %w", err)
	}
	for _, del := range dels {
		d.stopLocalSession(del.SessionID, 0)

		instRefs := make(map[string]struct{})
		if del.InstanceRef != "" {
			instRefs[del.InstanceRef] = struct{}{}
		}
		for _, vm := range bySessionListed[del.SessionID] {
			if vm.InstanceRef != "" {
				instRefs[vm.InstanceRef] = struct{}{}
			}
		}
		if rows, rErr := d.table.ListBySession(ctx, del.SessionID); rErr == nil {
			for _, r := range rows {
				if r.ProviderInstanceRef != "" {
					instRefs[r.ProviderInstanceRef] = struct{}{}
				}
			}
		}

		var stopRemoveErr error
		for instRef := range instRefs {
			if sErr := d.provider.Stop(ctx, instRef); sErr != nil {
				stopRemoveErr = sErr
			}
			if rErr := d.provider.Remove(ctx, instRef); rErr != nil {
				stopRemoveErr = rErr
			}
		}
		if stopRemoveErr != nil {
			d.reportErr(fmt.Errorf("destroy VMs before volume delete (%s): %w", del.SessionID, stopRemoveErr))
			continue
		}

		volRef := del.VolumeRef
		if volRef == "" {
			volRef = "vol-" + del.SessionID
		}
		if err := d.provider.RemoveVolume(ctx, volRef); err != nil {
			d.reportErr(fmt.Errorf("remove volume %s (%s): %w", volRef, del.SessionID, err))
			continue
		}
		if err := d.table.MarkVolumeDeleted(ctx, del.SessionID); err != nil {
			d.reportErr(fmt.Errorf("mark volume deleted (%s): %w", del.SessionID, err))
			continue
		}
		if err := d.wq.ConfirmDeleted(ctx, del.SessionID); err != nil {
			d.reportErr(fmt.Errorf("confirm deleted (%s): %w", del.SessionID, err))
			continue
		}
	}
	if archiver != nil && d.cfg.ArchiveAfter > 0 {
		d.reconcilePauses(ctx, archiver, bySessionListed, inspections)
	}
	return nil
}

// clearWorkspace removes what a session left on this host: its old sandboxes, which hold
// the volume, and the volume.
func (d *Dispatcher) clearWorkspace(ctx context.Context, sessionID, volRef string) error {
	if lister, ok := d.provider.(sandbox.SandboxLister); ok {
		listed, err := lister.List(ctx)
		if err != nil {
			return err
		}
		for _, vm := range listed {
			if sessionIDFromListed(vm) != sessionID || vm.InstanceRef == "" {
				continue
			}
			_ = d.provider.Stop(ctx, vm.InstanceRef)
			if err := d.provider.Remove(ctx, vm.InstanceRef); err != nil {
				return err
			}
		}
	}
	return d.provider.RemoveVolume(ctx, volRef)
}

func sessionIDFromListed(vm sandbox.ListedSandbox) string {
	if vm.Labels != nil {
		if sid := strings.TrimSpace(vm.Labels["oac.session_id"]); sid != "" {
			return sid
		}
	}
	if strings.HasPrefix(vm.InstanceRef, "oac-") {
		rest := strings.TrimPrefix(vm.InstanceRef, "oac-")
		if idx := strings.Index(rest, "-g"); idx > 0 {
			return rest[:idx]
		}
	}
	return ""
}

func appendFileMountPatches(patches []contracts.RootfsPatch, mounts []contracts.SandboxFileMount) []contracts.RootfsPatch {
	if len(mounts) == 0 {
		return patches
	}
	seenDirs := make(map[string]bool)
	for _, m := range mounts {
		if strings.TrimSpace(m.HostPath) == "" || strings.TrimSpace(m.MountPath) == "" {
			continue
		}
		cleanMount := path.Clean("/" + strings.TrimLeft(m.MountPath, "/"))
		dir := path.Dir(cleanMount)
		parts := strings.Split(strings.TrimPrefix(dir, "/"), "/")
		cur := ""
		for _, seg := range parts {
			if seg == "" || seg == "." {
				continue
			}
			cur += "/" + seg
			if !seenDirs[cur] {
				seenDirs[cur] = true
				patches = append(patches, contracts.RootfsPatch{
					Kind:    contracts.PatchMkdir,
					Path:    cur,
					Mode:    0o755,
					Replace: false,
				})
			}
		}
		mode := m.Mode
		if mode == 0 {
			mode = 0o644
		}
		patches = append(patches, contracts.RootfsPatch{
			Kind:    contracts.PatchCopyFile,
			Src:     m.HostPath,
			Path:    cleanMount,
			Mode:    mode,
			Replace: true,
		})
	}
	return patches
}

func appendMemoryMountPatches(patches []contracts.RootfsPatch, mounts []contracts.SandboxMemoryMount) []contracts.RootfsPatch {
	if len(mounts) == 0 {
		return patches
	}
	seenDirs := make(map[string]bool)
	patches = append(patches, contracts.RootfsPatch{
		Kind:    contracts.PatchMkdir,
		Path:    "/mnt/memory",
		Mode:    0o755,
		Replace: false,
	})
	seenDirs["/mnt/memory"] = true
	for _, m := range mounts {
		if strings.TrimSpace(m.MountPath) == "" {
			continue
		}
		baseMount := path.Clean("/" + strings.TrimLeft(m.MountPath, "/"))
		dirMode := uint32(0o755)
		fileMode := uint32(0o644)
		if m.Access == "read_only" {
			dirMode = 0o555
			fileMode = 0o444
		}
		if !seenDirs[baseMount] {
			seenDirs[baseMount] = true
			patches = append(patches, contracts.RootfsPatch{
				Kind:    contracts.PatchMkdir,
				Path:    baseMount,
				Mode:    dirMode,
				Replace: false,
			})
		}
		for _, f := range m.Files {
			cleanRel := path.Clean("/" + strings.TrimLeft(f.Path, "/"))
			if cleanRel == "/" {
				continue
			}
			fullPath := strings.TrimRight(baseMount, "/") + cleanRel
			parentDir := path.Dir(fullPath)
			if parentDir != baseMount && strings.HasPrefix(parentDir, baseMount+"/") {
				relParent := strings.TrimPrefix(parentDir, baseMount+"/")
				cur := baseMount
				for _, seg := range strings.Split(relParent, "/") {
					if seg == "" || seg == "." {
						continue
					}
					cur += "/" + seg
					if !seenDirs[cur] {
						seenDirs[cur] = true
						patches = append(patches, contracts.RootfsPatch{
							Kind:    contracts.PatchMkdir,
							Path:    cur,
							Mode:    dirMode,
							Replace: false,
						})
					}
				}
			}
			patches = append(patches, contracts.RootfsPatch{
				Kind:    contracts.PatchText,
				Path:    fullPath,
				Content: f.Content,
				Mode:    fileMode,
				Replace: true,
			})
		}
	}
	return patches
}

const memoryScanScript = `const fs=require("fs"),path=require("path");const mp=process.env.OAC_SCAN_MP||"";const fr=process.env.OAC_FAKE_ROOTFS||"";const root=fr?path.join(fr,mp.replace(/^\/+/, "")):mp;let rst;try{rst=fs.lstatSync(root)}catch(e){console.error("lstat root:",e.message);process.exit(1)}if(rst.isSymbolicLink()||!rst.isDirectory()){console.error("root must be regular directory, not symlink/file");process.exit(1)}const files={},oversized=[];function walk(d,p){const ents=fs.readdirSync(d,{withFileTypes:true});for(const e of ents){if(e.isSymbolicLink())continue;const f=path.join(d,e.name);const r=p+"/"+e.name;const st=fs.lstatSync(f);if(st.isSymbolicLink())continue;if(st.isDirectory()){walk(f,r)}else if(st.isFile()){if(st.size<=102400){files[r]=fs.readFileSync(f,"utf8")}else{oversized.push(r)}}}}walk(root,"");process.stdout.write(JSON.stringify({files,oversized}));`

// SyncSessionMemories reads writable memory mount directories from the active sandbox and persists changes.
func (d *Dispatcher) SyncSessionMemories(ctx context.Context, sessionID string) error {
	if d == nil || d.cfg.MemorySyncer == nil {
		return nil
	}
	d.mu.Lock()
	act := d.active[sessionID]
	if act == nil || act.instanceRef == "" || len(act.memoryMounts) == 0 {
		d.mu.Unlock()
		return nil
	}
	instRef := act.instanceRef
	groupID := act.groupID
	var rwMounts []contracts.SandboxMemoryMount
	for _, m := range act.memoryMounts {
		if m.Access == "read_write" && strings.TrimSpace(m.MemoryStoreID) != "" && strings.TrimSpace(m.MountPath) != "" {
			rwMounts = append(rwMounts, m)
		}
	}
	d.mu.Unlock()
	if len(rwMounts) == 0 {
		return nil
	}

	act.syncMu.Lock()
	defer act.syncMu.Unlock()

	for _, m := range rwMounts {
		subCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		var outBuf, errBuf bytes.Buffer
		h, err := d.provider.ExecStream(subCtx, instRef, contracts.ExecStreamSpec{
			Cmd:  "node",
			Args: []string{"-e", memoryScanScript},
			Env: map[string]string{
				"OAC_SCAN_MP": m.MountPath,
			},
		}, &outBuf, &errBuf)
		if err != nil {
			cancel()
			return fmt.Errorf("exec memory scan (%s): %w", m.MountPath, err)
		}
		code, waitErr := h.Wait(subCtx)
		_ = h.Close()
		cancel()
		if waitErr != nil || code != 0 {
			return fmt.Errorf("memory scan exited code=%d err=%v stderr=%s", code, waitErr, strings.TrimSpace(errBuf.String()))
		}
		var scanOut struct {
			Files     map[string]string `json:"files"`
			Oversized []string          `json:"oversized"`
		}
		if len(bytes.TrimSpace(outBuf.Bytes())) > 0 {
			if jErr := json.Unmarshal(outBuf.Bytes(), &scanOut); jErr != nil {
				return fmt.Errorf("decode memory scan output (%s): %w", m.MountPath, jErr)
			}
		}
		preserve := make(map[string]struct{}, len(scanOut.Oversized))
		for _, op := range scanOut.Oversized {
			preserve[op] = struct{}{}
		}
		if sErr := d.cfg.MemorySyncer.SyncFromSession(ctx, groupID, sessionID, m.MemoryStoreID, scanOut.Files, preserve); sErr != nil {
			return fmt.Errorf("sync store %s: %w", m.MemoryStoreID, sErr)
		}
	}
	return nil
}

func appendSkillMountPatches(patches []contracts.RootfsPatch, mounts []contracts.SandboxSkillMount) []contracts.RootfsPatch {
	if len(mounts) == 0 {
		return patches
	}
	seenDirs := make(map[string]bool)
	for _, dir := range []string{"/mnt", "/mnt/session", "/mnt/session/skills"} {
		seenDirs[dir] = true
		patches = append(patches, contracts.RootfsPatch{
			Kind:    contracts.PatchMkdir,
			Path:    dir,
			Mode:    0o755,
			Replace: false,
		})
	}
	for _, m := range mounts {
		if strings.TrimSpace(m.MountPath) == "" {
			continue
		}
		baseMount := path.Clean("/" + strings.TrimLeft(m.MountPath, "/"))
		if !strings.HasPrefix(baseMount, "/mnt/session/skills/") || baseMount == "/mnt/session/skills" {
			continue
		}
		if !seenDirs[baseMount] {
			seenDirs[baseMount] = true
			patches = append(patches, contracts.RootfsPatch{
				Kind:    contracts.PatchMkdir,
				Path:    baseMount,
				Mode:    0o555,
				Replace: false,
			})
		}
		for _, f := range m.Files {
			cleanRel := path.Clean("/" + strings.TrimLeft(f.RelPath, "/"))
			if cleanRel == "/" {
				continue
			}
			fullPath := strings.TrimRight(baseMount, "/") + cleanRel
			if !strings.HasPrefix(fullPath, baseMount+"/") {
				continue
			}
			parentDir := path.Dir(fullPath)
			if parentDir != baseMount && strings.HasPrefix(parentDir, baseMount+"/") {
				relParent := strings.TrimPrefix(parentDir, baseMount+"/")
				cur := baseMount
				for _, seg := range strings.Split(relParent, "/") {
					if seg == "" || seg == "." {
						continue
					}
					cur += "/" + seg
					if !seenDirs[cur] {
						seenDirs[cur] = true
						patches = append(patches, contracts.RootfsPatch{
							Kind:    contracts.PatchMkdir,
							Path:    cur,
							Mode:    0o555,
							Replace: false,
						})
					}
				}
			}
			fileMode := uint32(0o444)
			if f.Executable {
				fileMode = 0o555
			}
			p := contracts.RootfsPatch{
				Kind:    contracts.PatchText,
				Path:    fullPath,
				Mode:    fileMode,
				Replace: true,
			}
			if utf8.Valid(f.Content) {
				p.Content = string(f.Content)
			} else {
				p.RawBytes = f.Content
			}
			patches = append(patches, p)
		}
	}
	return patches
}
