package dispatcher

import (
	"bytes"
	"context"
	"encoding/json"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
)

const (
	defaultMaxSandboxes       = 32
	defaultBlockMs      int64 = 5_000
	defaultReclaimMs    int64 = 45_000
	defaultHandoffMs    int64 = 30_000
	defaultSweepEvery         = 30 * time.Second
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
	SweepInterval      time.Duration
	WorkerIdleMs       int64
	WorkerWaitMs       int64
	WorkerBusyWaitMs   int64
	WorkerHeartbeatMs  int64
	ImageRef           string
	MemoryMiB          uint32
	CPUs               uint8
	VolumeQuotaMiB     uint32
	OutboundProxyAddr  string
	// SkipWorkerPatch omits inline PatchText when Provider already pre-stages the SHA via CopyFile.
	SkipWorkerPatch     bool
	AllowPrivateGitURLs bool
	ProviderName    string
	PollScope       contracts.WorkPollScope
	Telemetry       *telemetry.Telemetry
	RebuildReporter RebuildReporter
	MemorySyncer    MemorySyncer
	WorkerStdout    io.Writer
	WorkerStderr    io.Writer
	OnError         func(error)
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
// session is told. A slow image pull is one attempt, however long it takes. Retries are
// about 45 seconds apart, so three of them report before the two-minute tool timeout does.
const maxCreateAttempts = 3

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
	if cfg.SweepInterval <= 0 {
		cfg.SweepInterval = defaultSweepEvery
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

	// Reject an environment build that is missing or not ready before creating the sandbox.
	if work.Spec.EnvironmentBuildID != "" && work.Spec.EnvironmentBuildStatus != "ready" {
		msg := fmt.Sprintf("template_not_ready: build %s status=%s", work.Spec.EnvironmentBuildID, work.Spec.EnvironmentBuildStatus)
		d.reportErr(fmt.Errorf("%s", msg))
		mCtx, mCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if row, rErr := d.table.UpsertCreating(slotCtx, work.Spec.GroupID, work.SessionID, work.Generation, provName, volRef, work.Spec.EnvironmentBuildID); rErr == nil {
			_ = d.table.MarkState(mCtx, row.SandboxID, "failed", "template_not_ready")
		}
		_, _ = d.wq.Stop(mCtx, work.WorkID, work.Secret)
		mCancel()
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

	cleanupVM := func(instanceRef, state, detail string) {
		if instanceRef != "" {
			cCtx, cCancel := context.WithTimeout(context.Background(), 15*time.Second)
			_ = d.provider.Stop(cCtx, instanceRef)
			_ = d.provider.Remove(cCtx, instanceRef)
			cCancel()
		}
		mCtx, mCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = d.table.MarkState(mCtx, row.SandboxID, state, detail)
		mCancel()
	}

	// Verify worker artifact integrity if specified and optionally stage via PatchText.
	var patches []contracts.RootfsPatch
	if work.Spec.WorkerEntrypoint != "" && work.Spec.WorkerArtifactSHA != "" {
		bundleBytes, rErr := os.ReadFile(work.Spec.WorkerEntrypoint)
		if rErr != nil {
			d.reportErr(fmt.Errorf("read worker artifact %s: %w", work.Spec.WorkerEntrypoint, rErr))
			cleanupVM("", "failed", rErr.Error())
			return
		}
		sum := sha256.Sum256(bundleBytes)
		gotSHA := hex.EncodeToString(sum[:])
		if !strings.EqualFold(gotSHA, work.Spec.WorkerArtifactSHA) {
			err := fmt.Errorf("worker artifact sha256 mismatch: got %s want %s", gotSHA, work.Spec.WorkerArtifactSHA)
			d.reportErr(err)
			cleanupVM("", "failed", err.Error())
			return
		}
		if !d.cfg.SkipWorkerPatch {
			patches = append(patches, contracts.RootfsPatch{
				Kind:    contracts.PatchText,
				Path:    "/opt/oac/worker.mjs",
				Content: string(bundleBytes),
				Mode:    0o644,
				Replace: true,
			})
		}
	}
	patches = appendEnvBuildPatches(patches, work.Spec.EnvironmentProviderRef)
	patches = appendFileMountPatches(patches, work.Spec.FileMounts)
	patches = appendMemoryMountPatches(patches, work.Spec.MemoryMounts)
	patches = appendSkillMountPatches(patches, work.Spec.SkillMounts)

	// A session that arrives from another home has none of its files here. If it lived here
	// once before, what it left is out of date, so the workspace starts empty as it is told.
	moved := work.PreviousHome != "" && work.PreviousHome != d.cfg.PollScope.Home
	if moved {
		if err := d.clearWorkspace(slotCtx, work.SessionID, volRef); err != nil {
			d.reportErr(fmt.Errorf("clear old workspace %s: %w", volRef, err))
			cleanupVM("", "failed", err.Error())
			return
		}
	}

	if ve, ok := d.provider.(sandbox.VolumeEnsurer); ok {
		if err := ve.EnsureVolume(slotCtx, volRef, d.cfg.VolumeQuotaMiB); err != nil {
			d.reportErr(fmt.Errorf("ensure volume %s: %w", volRef, err))
			cleanupVM("", "failed", err.Error())
			return
		}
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
	if dig := extractProviderRefDigest(work.Spec.EnvironmentProviderRef); dig != "" {
		labels["oac.env_build_digest"] = dig
	}

	sbName := fmt.Sprintf("oac-%s-g%d-a%d", work.SessionID, work.Generation, row.Attempt)
	createOpts := contracts.SandboxCreateOptions{
		SandboxName:       sbName,
		SessionID:         work.SessionID,
		Generation:        work.Generation,
		Attempt:           row.Attempt,
		ImageRef:          d.cfg.ImageRef,
		VolumeName:        volRef,
		MemoryMiB:         d.cfg.MemoryMiB,
		CPUs:              d.cfg.CPUs,
		NetworkingJSON:    work.Spec.NetworkingJSON,
		WorkerPort:        d.cfg.WorkerPort,
		OutboundProxyAddr: d.cfg.OutboundProxyAddr,
		Patches:           patches,
		Secrets:           work.Spec.Secrets,
		Labels:            labels,
	}

	createStart := time.Now()
	handoffCtx, handoffCancel := context.WithTimeout(slotCtx, time.Duration(d.cfg.HandoffWaitMs)*time.Millisecond)
	if work.Spec.Traceparent != "" {
		if sc, ok := telemetry.ParseTraceparent(work.Spec.Traceparent); ok {
			handoffCtx = telemetry.ContextWithSpanContext(handoffCtx, sc)
		}
	}
	var sbSpan *telemetry.Span
	if d.cfg.Telemetry != nil {
		handoffCtx, sbSpan = d.cfg.Telemetry.Tracer.StartSpan(handoffCtx, "ma.sandbox.create", "ma.session_id", work.SessionID)
	}
	inst, err := d.provider.Create(handoffCtx, createOpts)
	if sbSpan != nil {
		sbSpan.End()
	}
	if err == nil && d.cfg.Telemetry != nil && d.cfg.Telemetry.Metrics != nil {
		providerName := d.cfg.ProviderName
		if providerName == "" {
			providerName = "sandbox"
		}
		d.cfg.Telemetry.Metrics.SandboxReadyMs.Observe(float64(time.Since(createStart).Microseconds())/1000.0, providerName, "cold")
	}
	if err != nil {
		handoffCancel()
		d.reportErr(fmt.Errorf("provider.Create (%s): %w", sbName, err))
		// When retrying cannot help, or has not helped, hand the reason to the session
		// instead of leaving it running: a missing image or a stopped Docker daemon would
		// otherwise look like an agent that never answers.
		d.mu.Lock()
		d.createFailures[work.SessionID]++
		giveUp := d.createFailures[work.SessionID] >= maxCreateAttempts || errors.Is(err, sandbox.ErrUnsupported)
		if giveUp {
			delete(d.createFailures, work.SessionID)
		}
		d.mu.Unlock()
		if wf, ok := d.wq.(contracts.WorkFailer); ok && giveUp {
			fCtx, fCancel := context.WithTimeout(context.Background(), 15*time.Second)
			if fErr := wf.Fail(fCtx, work.WorkID, work.Secret, "The sandbox could not be started: "+err.Error()); fErr != nil {
				d.reportErr(fmt.Errorf("fail work (%s): %w", work.WorkID, fErr))
			}
			fCancel()
		}
		cleanupVM(sbName, "failed", err.Error())
		return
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
			cleanupVM(sbName, "failed", gErr.Error())
			return
		}
	}

	// Say so, to the agent and to whoever reads the session, whatever the provider. The
	// session does not run until it has been told: the next attempt is still a move.
	if moved && d.cfg.RebuildReporter != nil {
		if rErr := d.cfg.RebuildReporter(slotCtx, work.SessionID, work.Generation, contracts.RebuildWorkspaceLost); rErr != nil {
			handoffCancel()
			d.reportErr(fmt.Errorf("rebuild reporter (%s g%d): %w", work.SessionID, work.Generation, rErr))
			cleanupVM(sbName, "failed", rErr.Error())
			return
		}
	}

	// L0 degraded rebuild notification: generation > 1 or prior sandboxes row on !PauseResume provider.
	if !moved && !caps.PauseResume && d.cfg.RebuildReporter != nil {
		rebuilt := work.Generation > 1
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

	var workerEnv map[string]string
	if tp := telemetry.TraceparentFromContext(handoffCtx); tp != "" {
		workerEnv = map[string]string{"OAC_TRACEPARENT": tp}
	} else if work.Spec.Traceparent != "" {
		workerEnv = map[string]string{"OAC_TRACEPARENT": work.Spec.Traceparent}
	}
	if len(work.Spec.Secrets) > 0 {
		seenSec := make(map[string]struct{}, len(work.Spec.Secrets))
		var secNames []string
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

	if err := d.wq.Ack(handoffCtx, work.WorkID, d.cfg.Owner); err != nil {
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

	dbRows, err := d.table.ListNonDeleted(ctx)
	if err != nil {
		return fmt.Errorf("sandboxes.ListNonDeleted: %w", err)
	}

	sessionSet := make(map[string]struct{})
	bySessionListed := make(map[string][]sandbox.ListedSandbox)
	for _, vm := range listed {
		sid := sessionIDFromListed(vm)
		if sid == "" {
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

	if len(sessionSet) > 0 {
		allIDs := make([]string, 0, len(sessionSet))
		for sid := range sessionSet {
			allIDs = append(allIDs, sid)
		}
		inspections := make(map[string]contracts.WorkInspection, len(allIDs))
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

func ensurePatchParentDirs(patches []contracts.RootfsPatch, seen map[string]bool, guestFilePath string) []contracts.RootfsPatch {
	clean := path.Clean("/" + strings.TrimLeft(guestFilePath, "/"))
	dir := path.Dir(clean)
	parts := strings.Split(strings.TrimPrefix(dir, "/"), "/")
	cur := ""
	for _, seg := range parts {
		if seg == "" || seg == "." {
			continue
		}
		cur += "/" + seg
		if !seen[cur] {
			seen[cur] = true
			patches = append(patches, contracts.RootfsPatch{
				Kind:    contracts.PatchMkdir,
				Path:    cur,
				Mode:    0o755,
				Replace: false,
			})
		}
	}
	return patches
}

func extractProviderRefDigest(raw contracts.RawJSON) string {
	if len(raw) == 0 {
		return ""
	}
	var m struct {
		Digest string `json:"digest"`
	}
	if json.Unmarshal(raw, &m) == nil {
		return strings.TrimSpace(m.Digest)
	}
	return ""
}

func appendEnvBuildPatches(patches []contracts.RootfsPatch, raw contracts.RawJSON) []contracts.RootfsPatch {
	if len(raw) == 0 {
		return patches
	}
	var ref struct {
		Digest          string            `json:"digest"`
		LayerDir        string            `json:"layer_dir"`
		ProvisionScript string            `json:"provision_script"`
		EnvVars         map[string]string `json:"env_vars"`
	}
	if json.Unmarshal(raw, &ref) != nil {
		return patches
	}
	seenDirs := make(map[string]bool)
	patches = ensurePatchParentDirs(patches, seenDirs, "/opt/oac/env-build/manifest.json")
	patches = append(patches, contracts.RootfsPatch{
		Kind:    contracts.PatchText,
		Path:    "/opt/oac/env-build/manifest.json",
		Content: string(raw),
		Mode:    0o644,
		Replace: true,
	})
	if strings.TrimSpace(ref.ProvisionScript) != "" {
		patches = append(patches, contracts.RootfsPatch{
			Kind:    contracts.PatchText,
			Path:    "/opt/oac/env-build/provision.sh",
			Content: ref.ProvisionScript,
			Mode:    0o755,
			Replace: true,
		})
	}
	if len(ref.EnvVars) > 0 {
		keys := make([]string, 0, len(ref.EnvVars))
		for k := range ref.EnvVars {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var lines []string
		for _, k := range keys {
			val := "'" + strings.ReplaceAll(ref.EnvVars[k], "'", "'\\''") + "'"
			lines = append(lines, "export "+k+"="+val)
		}
		patches = ensurePatchParentDirs(patches, seenDirs, "/etc/profile.d/oac-env-build.sh")
		patches = append(patches, contracts.RootfsPatch{
			Kind:    contracts.PatchText,
			Path:    "/etc/profile.d/oac-env-build.sh",
			Content: strings.Join(lines, "\n") + "\n",
			Mode:    0o644,
			Replace: true,
		})
	}
	if layerDir := strings.TrimSpace(ref.LayerDir); layerDir != "" {
		realLayer, lErr1 := filepath.EvalSymlinks(layerDir)
		rootfsDir := filepath.Join(layerDir, "rootfs")
		lInfo, lErr2 := os.Lstat(rootfsDir)
		realRootfs, lErr3 := filepath.EvalSymlinks(rootfsDir)
		if lErr1 == nil && lErr2 == nil && lErr3 == nil && lInfo.Mode()&os.ModeSymlink == 0 && lInfo.IsDir() &&
			(realRootfs == realLayer || strings.HasPrefix(realRootfs, realLayer+string(filepath.Separator))) {
			_ = filepath.WalkDir(realRootfs, func(fpath string, d os.DirEntry, wErr error) error {
				if wErr != nil || d.IsDir() || d.Type()&os.ModeSymlink != 0 || !d.Type().IsRegular() {
					return nil
				}
				rel, rErr := filepath.Rel(realRootfs, fpath)
				if rErr != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
					return nil
				}
				mode := uint32(0o644)
				if fi, sErr := d.Info(); sErr == nil && fi.Mode().Perm()&0o111 != 0 {
					mode = 0o755
				}
				guestPath := path.Clean("/" + filepath.ToSlash(rel))
				patches = ensurePatchParentDirs(patches, seenDirs, guestPath)
				patches = append(patches, contracts.RootfsPatch{
					Kind:    contracts.PatchCopyFile,
					Src:     fpath,
					Path:    guestPath,
					Mode:    mode,
					Replace: true,
				})
				return nil
			})
		}
	}
	return patches
}
