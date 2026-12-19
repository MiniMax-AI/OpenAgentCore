package runner

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

const (
	DefaultLeaseMs         int64 = 30_000
	DefaultHoldMs          int64 = 30_000
	DefaultResultTimeoutMs int64 = 120_000
	DefaultMaxConcurrency  int   = 16
)

type Config struct {
	OwnerID         string
	LeaseMs         int64
	HoldMs          int64
	ResultTimeoutMs int64
	MaxAttempts     int
	MaxConcurrency  int
	ShutdownGrace   time.Duration
}

type Runner struct {
	cfg        Config
	events     *store.EventStore
	runQueue   *store.MySQLRunQueue
	doorbell   contracts.Doorbell
	sessions   *store.SessionMetadataStore
	agents     *store.MySQLAgentRegistry
	models     *store.ModelConfigStore
	harnesses     *harness.Registry
	driverPool    *harness.DriverPool
	usageSegments *store.UsageSegmentStore
	tel           *telemetry.Telemetry

	mu           sync.Mutex
	active       map[string]*activeDrive
	shuttingDown bool
	loopCancel   context.CancelFunc
	wg           sync.WaitGroup
	sem          chan struct{}
}

type activeDrive struct {
	ref                contracts.ThreadRef
	epoch              int64
	dp                 *harness.DriverProcess
	canceledByShutdown bool
}

func New(
	cfg Config,
	events *store.EventStore,
	runQueue *store.MySQLRunQueue,
	doorbell contracts.Doorbell,
	sessions *store.SessionMetadataStore,
	agents *store.MySQLAgentRegistry,
	models *store.ModelConfigStore,
	harnesses *harness.Registry,
	driverPool *harness.DriverPool,
) *Runner {
	if cfg.OwnerID == "" {
		cfg.OwnerID = "runner_" + randomHex(6)
	}
	if cfg.LeaseMs <= 0 {
		cfg.LeaseMs = DefaultLeaseMs
	}
	if cfg.HoldMs <= 0 {
		cfg.HoldMs = DefaultHoldMs
	}
	if cfg.ResultTimeoutMs <= 0 {
		cfg.ResultTimeoutMs = DefaultResultTimeoutMs
	}
	if cfg.MaxAttempts <= 0 {
		cfg.MaxAttempts = store.DefaultMaxRunAttempts
	}
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = DefaultMaxConcurrency
	}
	return &Runner{
		cfg:        cfg,
		events:     events,
		runQueue:   runQueue,
		doorbell:   doorbell,
		sessions:   sessions,
		agents:     agents,
		models:     models,
		harnesses:  harnesses,
		driverPool: driverPool,
		active:     make(map[string]*activeDrive),
		sem:        make(chan struct{}, cfg.MaxConcurrency),
	}
}

func (r *Runner) SetUsageSegments(u *store.UsageSegmentStore) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.usageSegments = u
}

func (r *Runner) SetTelemetry(t *telemetry.Telemetry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tel = t
}

func (r *Runner) getTelemetry() *telemetry.Telemetry {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.tel
}

func (r *Runner) getUsageSegments() *store.UsageSegmentStore {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.usageSegments
}

func (r *Runner) cancelActiveClaim(ref contracts.ThreadRef, epoch int64, reason string) {
	var targetScope string
	var targetDP *harness.DriverProcess
	r.mu.Lock()
	for sID, drv := range r.active {
		if drv.ref == ref && drv.epoch == epoch {
			targetScope = sID
			targetDP = drv.dp
			break
		}
	}
	r.mu.Unlock()
	if targetDP != nil {
		_ = targetDP.Cancel(context.Background(), targetScope, reason)
	}
}

// OwnerID is the name this runner claims leases under.
func (r *Runner) OwnerID() string { return r.cfg.OwnerID }

func (r *Runner) Start(ctx context.Context) error {
	loopCtx, cancel := context.WithCancel(ctx)
	r.mu.Lock()
	r.loopCancel = cancel
	r.shuttingDown = false
	r.mu.Unlock()

	ringDone := make(chan struct{})
	go r.relayRings(loopCtx, ringDone)
	defer func() {
		cancel()
		<-ringDone
	}()

	for {
		if loopCtx.Err() != nil {
			return nil
		}
		select {
		case r.sem <- struct{}{}:
		case <-loopCtx.Done():
			return nil
		}

		claim, err := r.runQueue.Claim(loopCtx, r.cfg.OwnerID, r.cfg.LeaseMs, r.cfg.MaxAttempts)
		if err != nil {
			<-r.sem
			if loopCtx.Err() != nil {
				return nil
			}
			_ = sleepWithContext(loopCtx, 100*time.Millisecond)
			continue
		}
		if claim == nil {
			<-r.sem
			_ = r.runQueue.Wait(loopCtx, 500*time.Millisecond)
			continue
		}

		r.wg.Add(1)
		go func(c *contracts.RunClaim) {
			defer func() {
				<-r.sem
				r.wg.Done()
			}()
			r.executeClaim(c)
		}(claim)
	}
}

func (r *Runner) relayRings(ctx context.Context, done chan<- struct{}) {
	defer close(done)
	if r.doorbell == nil {
		<-ctx.Done()
		return
	}
	ch, closeSub, err := r.doorbell.Subscribe(ctx)
	if err != nil {
		<-ctx.Done()
		return
	}
	defer closeSub()
	for {
		select {
		case <-ctx.Done():
			return
		case ring, ok := <-ch:
			if !ok {
				return
			}
			r.driverPool.BroadcastRing(ctx, ring)
		}
	}
}

func (r *Runner) isShuttingDown() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.shuttingDown
}

// Shutdown stops claiming new work immediately (T=0), grants an optional grace period for
// active turns to finish naturally, then sends cancel preemption to remaining active drives
// and waits up to ctx for clean lease release (RestoreAttempts=true) before closing drivers.
func (r *Runner) Shutdown(ctx context.Context) error {
	r.mu.Lock()
	r.shuttingDown = true
	if r.loopCancel != nil {
		r.loopCancel()
	}
	r.mu.Unlock()

	waitDone := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(waitDone)
	}()

	grace := r.cfg.ShutdownGrace
	deadline, hasDeadline := ctx.Deadline()
	if grace == 0 && hasDeadline {
		rem := time.Until(deadline)
		if rem > 5*time.Second {
			grace = rem - 5*time.Second
			if grace > 20*time.Second {
				grace = 20 * time.Second
			}
		}
	}
	if grace > 0 {
		graceTimer := time.NewTimer(grace)
		select {
		case <-waitDone:
			graceTimer.Stop()
			r.driverPool.CloseAll()
			return nil
		case <-ctx.Done():
			graceTimer.Stop()
			r.driverPool.CloseAll()
			return ctx.Err()
		case <-graceTimer.C:
		}
	}

	r.mu.Lock()
	actives := make([]struct {
		scopeID string
		drv     *activeDrive
	}, 0, len(r.active))
	for k, v := range r.active {
		v.canceledByShutdown = true
		actives = append(actives, struct {
			scopeID string
			drv     *activeDrive
		}{scopeID: k, drv: v})
	}
	r.mu.Unlock()

	cancelBudget := 3 * time.Second
	if hasDeadline {
		if left := time.Until(deadline); left > 0 && left < cancelBudget {
			cancelBudget = left
		}
	}
	cancelCtx, cCancel := context.WithTimeout(ctx, cancelBudget)
	defer cCancel()

	var cancelWg sync.WaitGroup
	for _, item := range actives {
		cancelWg.Add(1)
		go func(scopeID string, dp *harness.DriverProcess) {
			defer cancelWg.Done()
			_ = dp.Cancel(cancelCtx, scopeID, "shutdown")
		}(item.scopeID, item.drv.dp)
	}
	cancelWg.Wait()

	var retErr error
	select {
	case <-waitDone:
	case <-ctx.Done():
		retErr = ctx.Err()
	}
	r.driverPool.CloseAll()
	return retErr
}

type driveAttemptOutcome struct {
	res                contracts.DriveResult
	skip               bool
	lostBeforeDrive    bool
	canceledByShutdown bool
	err                error
}

// The attempts of a thread's turn in one claim: the first, the in-place retry on an isolated
// driver after a shared driver failed, and the same two on the agent's fallback model.
const (
	FirstAttempt          = "0"
	IsolatedRetry         = "iso"
	FallbackAttempt       = "fb"
	FallbackIsolatedRetry = "fbiso"
)

// ScopeID names the driver scope of one attempt of a thread's turn.
func ScopeID(sessionID, threadID string, epoch int64, attempt string) string {
	return fmt.Sprintf("sc_%s_%s_%d_%s", sessionID, threadID, epoch, attempt)
}

func (r *Runner) executeClaim(claim *contracts.RunClaim) {
	ctx := context.Background()
	ref := contracts.ThreadRef{SessionID: claim.SessionID, ThreadID: claim.ThreadID}
	if r.events != nil {
		if tp, err := r.events.LatestTraceparentForThread(ctx, ref); err == nil && tp != "" {
			if sc, ok := telemetry.ParseTraceparent(tp); ok {
				ctx = telemetry.ContextWithSpanContext(ctx, sc)
			}
		}
	}
	tel := r.getTelemetry()
	var turnSpan *telemetry.Span
	if tel != nil {
		ctx, turnSpan = tel.Tracer.StartSpan(ctx, "ma.turn", "ma.session_id", claim.SessionID, "ma.thread_id", claim.ThreadID)
		defer turnSpan.End()
		if tel.Metrics != nil {
			wakeSrc := "input"
			if claim.Attempts > 1 {
				wakeSrc = "recovery"
				tel.Metrics.TurnTakeoverTotal.Inc("runner")
			}
			tel.Metrics.TurnQueueDurationMs.Observe(float64(claim.QueueWaitMs), wakeSrc)
		}
	}
	turnStart := time.Now()
	var fenceRecorded atomic.Bool
	recordFenceConflict := func() {
		if tel != nil && tel.Metrics != nil && fenceRecorded.CompareAndSwap(false, true) {
			tel.Metrics.LeaseFenceConflict.Inc("runner")
		}
	}
	recordTurnWait := func(reason string) {
		if tel != nil && tel.Metrics != nil {
			tel.Metrics.TurnWaitDurationMs.Observe(float64(time.Since(turnStart).Milliseconds()), reason)
		}
	}
	ownership := contracts.Ownership{Kind: contracts.OwnershipThread, Generation: claim.Epoch}

	releaseWith := func(opts contracts.RunReleaseOptions) {
		relCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = r.runQueue.Release(relCtx, ref, claim.Epoch, opts)
	}

	routing, err := r.sessions.GetSessionRouting(ctx, claim.SessionID)
	if err != nil {
		releaseWith(contracts.RunReleaseOptions{LastError: fmt.Sprintf("session lookup: %v", err)})
		return
	}

	// The session runs with the build it is bound to, or not at all: a turn whose build is
	// gone or changed ends with the reason.
	decl, err := r.harnesses.Bound(routing.Harness)
	if err != nil {
		opts := contracts.RunReleaseOptions{LastError: err.Error(), Stop: true}
		var gone *harness.NotInstalledError
		if errors.As(err, &gone) {
			opts.ErrorType = contracts.SessionErrorHarnessNotInstalled
		}
		releaseWith(opts)
		return
	}
	if routing.Harness.DriverDigest == "" && decl.DriverDigest != "" {
		if err := r.sessions.BindHarness(ctx, claim.SessionID, decl); err != nil {
			releaseWith(contracts.RunReleaseOptions{LastError: fmt.Sprintf("bind harness: %v", err)})
			return
		}
	}

	agentRaw, err := r.agents.GetSessionAgent(ctx, claim.SessionID)
	if err != nil || len(agentRaw) == 0 {
		releaseWith(contracts.RunReleaseOptions{LastError: fmt.Sprintf("missing session agent: %v", err)})
		return
	}
	var childAgent contracts.RawJSON
	if r.events != nil {
		if childAgent, err = store.ThreadAgent(ctx, r.events, ref); err != nil {
			releaseWith(contracts.RunReleaseOptions{LastError: fmt.Sprintf("thread agent: %v", err)})
			return
		}
	}
	var agentMeta struct {
		Model struct {
			ID string `json:"id"`
		} `json:"model"`
		FallbackModel struct {
			ID string `json:"id"`
		} `json:"fallback_model"`
	}
	alias := routing.ModelAlias
	if len(childAgent) > 0 {
		_ = json.Unmarshal(childAgent, &agentMeta)
		alias = agentMeta.Model.ID
	} else {
		_ = json.Unmarshal(agentRaw, &agentMeta)
	}
	if alias == "" {
		alias = agentMeta.Model.ID
	}
	llmCfg, err := r.models.ResolveDriverLLMConfig(ctx, routing.GroupID, alias)
	if err != nil {
		releaseWith(contracts.RunReleaseOptions{LastError: fmt.Sprintf("resolve model_config: %v", err)})
		return
	}
	// A fallback model that no longer resolves is no fallback: the turn runs as it would
	// without one.
	fallbackAlias := agentMeta.FallbackModel.ID
	var fallbackCfg contracts.DriverLLMConfig
	hasFallback := fallbackAlias != "" && fallbackAlias != alias
	if hasFallback {
		if fallbackCfg, err = r.models.ResolveDriverLLMConfig(ctx, routing.GroupID, fallbackAlias); err != nil {
			hasFallback = false
		}
	}
	onFallback := false
	if hasFallback {
		if onFallback, err = turnOnFallback(ctx, r.events, ref); err != nil {
			releaseWith(contracts.RunReleaseOptions{LastError: fmt.Sprintf("read model switch: %v", err)})
			return
		}
	}

	segStore := r.getUsageSegments()
	sl := store.NewSessionLog(r.events, store.SessionLogOptions{Doorbell: r.doorbell})
	handleBudgetExceeded := func() bool {
		if segStore == nil {
			return false
		}
		settled, sErr := sl.SettleBudgetReached(ctx, ref, ownership)
		if sErr != nil {
			var ownErr *store.OwnershipLostError
			if errors.As(sErr, &ownErr) {
				recordFenceConflict()
				return true
			}
			releaseWith(contracts.RunReleaseOptions{LastError: fmt.Sprintf("budget settle: %v", sErr)})
			return true
		}
		if settled {
			_, _ = sl.SettleUnownedYieldedOnBudgetReached(ctx, claim.SessionID)
			if claim.ThreadID != contracts.MainThreadID {
				if mh, mErr := r.events.Head(ctx, contracts.ThreadRef{SessionID: claim.SessionID, ThreadID: contracts.MainThreadID}); mErr == nil && mh != nil && mh.Status == contracts.ThreadStatusIdle {
					_, _ = segStore.DisarmAndEmitBudgetWebhook(ctx, routing.GroupID, claim.SessionID)
				}
			}
			if activeOther, aErr := r.sessions.HasActiveOtherThreads(ctx, claim.SessionID, claim.ThreadID); aErr == nil && !activeOther {
				_, _ = segStore.CloseOpenSegment(ctx, claim.SessionID, "budget_reached", 0)
			}
		}
		releaseWith(contracts.RunReleaseOptions{ResetAttempts: true})
		return true
	}
	if segStore != nil {
		if eval, bErr := segStore.EvaluateSessionBudget(ctx, r.sessions, routing.GroupID, claim.SessionID, 0); bErr == nil && eval.HasBudget && eval.Exceeded {
			handleBudgetExceeded()
			return
		}
		activeOther, aErr := r.sessions.HasActiveOtherThreads(ctx, claim.SessionID, claim.ThreadID)
		if aErr != nil {
			activeOther = true
		}
		_, _ = segStore.OpenOrRolloverSegment(ctx, routing.GroupID, claim.SessionID, "standard", claim.Attempts > 1 && !activeOther, 0)
	}
	var budgetExceeded atomic.Bool

	// Hold and periodically renew (session_id, thread_id, epoch) across both the initial
	// shared attempt and any in-place isolated single-session retry.
	renewStop := make(chan struct{})
	renewDone := make(chan struct{})
	go func() {
		defer close(renewDone)
		interval := time.Duration(r.cfg.LeaseMs/3) * time.Millisecond
		if interval < 50*time.Millisecond {
			interval = 50 * time.Millisecond
		}
		budgetCancelSent := false
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-renewStop:
				return
			case <-t.C:
				ok, rErr := r.runQueue.Renew(context.Background(), ref, claim.Epoch, r.cfg.OwnerID, r.cfg.LeaseMs)
				if rErr == nil && !ok {
					recordFenceConflict()
					r.cancelActiveClaim(ref, claim.Epoch, "lease_lost")
					return
				}
				if rErr == nil && ok && segStore != nil {
					_, _ = segStore.HeartbeatSegment(context.Background(), routing.GroupID, claim.SessionID, "standard", 0)
					if !budgetCancelSent {
						if eval, bErr := segStore.EvaluateSessionBudget(context.Background(), r.sessions, routing.GroupID, claim.SessionID, 0); bErr == nil && eval.HasBudget && eval.Exceeded {
							budgetCancelSent = true
							budgetExceeded.Store(true)
							go r.cancelActiveClaim(ref, claim.Epoch, "budget_reached")
						}
					}
				}
			}
		}
	}()

	runOnce := func(isolate bool, suffix string, isRetryAttempt bool, llmCfg contracts.DriverLLMConfig, modelFallback bool) driveAttemptOutcome {
		if !decl.SupportsResumeByCallID {
			skip, pErr := PrepareNonResumableDrive(ctx, r.events, r.doorbell, ref, ownership)
			if pErr != nil {
				var ownErr *store.OwnershipLostError
				if errors.As(pErr, &ownErr) {
					return driveAttemptOutcome{lostBeforeDrive: true, err: pErr}
				}
				return driveAttemptOutcome{err: fmt.Errorf("non-resumable prepare: %w", pErr)}
			}
			if skip {
				return driveAttemptOutcome{skip: true}
			}
		}

		dp, aErr := r.driverPool.Acquire(ctx, decl, claim.SessionID, isolate)
		if isolate && dp != nil {
			defer r.driverPool.ReleaseQuarantine(claim.SessionID)
		}
		if aErr != nil {
			return driveAttemptOutcome{err: fmt.Errorf("acquire driver: %w", aErr)}
		}

		scopeID := ScopeID(claim.SessionID, claim.ThreadID, claim.Epoch, suffix)
		turnTP := telemetry.TraceparentFromContext(ctx)
		binding := harness.ScopeBinding{
			ScopeID:      scopeID,
			GroupID:      routing.GroupID,
			Ref:          ref,
			Ownership:    ownership,
			Traceparent:  turnTP,
			Capabilities: decl.Capabilities,
		}
		ad := &activeDrive{ref: ref, epoch: claim.Epoch, dp: dp}

		r.mu.Lock()
		if r.shuttingDown {
			r.mu.Unlock()
			return driveAttemptOutcome{canceledByShutdown: true}
		}
		if budgetExceeded.Load() {
			r.mu.Unlock()
			return driveAttemptOutcome{}
		}
		r.active[scopeID] = ad
		r.mu.Unlock()

		driveStart := time.Now()
		res, driveErr := dp.Drive(ctx, binding, contracts.DriveParams{
			ScopeID:         scopeID,
			Traceparent:     turnTP,
			SessionID:       claim.SessionID,
			ThreadID:        claim.ThreadID,
			HoldMs:          r.cfg.HoldMs,
			ResultTimeoutMs: r.cfg.ResultTimeoutMs,
			LLM:             llmCfg,
			Sandbox:         &contracts.DriveSandbox{Workspace: contracts.SandboxWorkspace, Home: contracts.SandboxHome},
			ModelFallback:   modelFallback,
		})
		if tel != nil && tel.Metrics != nil {
			modelLabel := telemetry.NormalizeModelLabel(llmCfg.Model)
			errType := "none"
			if driveErr != nil {
				errType = "driver_error"
			} else if res.Error != "" {
				errType = "upstream_error"
			}
			tel.Metrics.ModelDurationMs.Observe(float64(time.Since(driveStart).Milliseconds()), modelLabel, errType)
			if res.RetryAfterMs != nil || isRetryAttempt || (errType != "none" && claim.Attempts > 1) {
				tel.Metrics.ModelRetryTotal.Inc(modelLabel, errType)
			}
		}

		r.mu.Lock()
		wasShutdown := ad.canceledByShutdown
		delete(r.active, scopeID)
		r.mu.Unlock()

		return driveAttemptOutcome{
			res:                res,
			canceledByShutdown: wasShutdown,
			err:                driveErr,
		}
	}

	isolated := claim.Attempts >= 2
	// driveOn drives the turn on one model. Per design.md: if a shared DriverProcess crashes
	// or dies mid-drive, keep holding the active lease and retry once in-place in an isolated
	// single-session driver before allowing release (so healthy co-tenants finish and
	// poison-pills are contained).
	driveOn := func(cfg contracts.DriverLLMConfig, modelFallback bool, attempt, isolatedRetry string) driveAttemptOutcome {
		outcome := runOnce(isolated, attempt, false, cfg, modelFallback)
		if !isolated &&
			!budgetExceeded.Load() &&
			!outcome.skip &&
			!outcome.lostBeforeDrive &&
			!outcome.canceledByShutdown &&
			!r.isShuttingDown() &&
			(errors.Is(outcome.err, harness.ErrDriverProcessExited) || errors.Is(outcome.err, harness.ErrCoTenantProcessKilled)) {
			isolated = true
			outcome = runOnce(true, isolatedRetry, true, cfg, modelFallback)
		}
		return outcome
	}
	var outcome driveAttemptOutcome
	if onFallback {
		outcome = driveOn(fallbackCfg, false, FirstAttempt, IsolatedRetry)
	} else {
		outcome = driveOn(llmCfg, hasFallback, FirstAttempt, IsolatedRetry)
	}

	// The model failed: the rest of the turn goes on with the fallback model, from where
	// the failed drive left it.
	if hasFallback && !onFallback &&
		outcome.err == nil && outcome.res.ModelFailed && !outcome.res.Lost &&
		!outcome.skip && !outcome.lostBeforeDrive && !outcome.canceledByShutdown &&
		!budgetExceeded.Load() && !r.isShuttingDown() {
		body, _ := json.Marshal(map[string]any{
			"model":          map[string]string{"id": alias},
			"fallback_model": map[string]string{"id": fallbackAlias},
			"error":          map[string]string{"message": outcome.res.Error},
		})
		_, wErr := sl.PostEventFenced(ctx, ref, ownership, ref, contracts.NewEvent{
			Type:      contracts.EventModelSwitched,
			Body:      body,
			DedupeKey: contracts.DedupeModelSwitched(ref.ThreadID, claim.Epoch),
		})
		switch {
		case wErr == nil:
			outcome = driveOn(fallbackCfg, false, FallbackAttempt, FallbackIsolatedRetry)
		case errors.As(wErr, new(*store.OwnershipLostError)):
			outcome = driveAttemptOutcome{err: wErr}
		}
	}

	close(renewStop)
	<-renewDone

	if segStore != nil {
		if agg, aErr := r.sessions.AggregateSessionUsage(ctx, claim.SessionID); aErr == nil {
			_ = segStore.SyncSegmentTokens(ctx, claim.SessionID, agg)
		}
		if !budgetExceeded.Load() {
			if eval, bErr := segStore.EvaluateSessionBudget(ctx, r.sessions, routing.GroupID, claim.SessionID, 0); bErr == nil && eval.HasBudget && eval.Exceeded {
				budgetExceeded.Store(true)
			}
		}
		if budgetExceeded.Load() {
			handleBudgetExceeded()
			return
		}
	}

	closeSegIfSessionIdle := func(reason string) {
		if segStore == nil {
			return
		}
		if activeOther, err := r.sessions.HasActiveOtherThreads(ctx, claim.SessionID, claim.ThreadID); err == nil && !activeOther {
			_, _ = segStore.CloseOpenSegment(ctx, claim.SessionID, reason, 0)
		}
	}

	if outcome.skip {
		closeSegIfSessionIdle("session_idle")
		releaseWith(contracts.RunReleaseOptions{ResetAttempts: true})
		return
	}
	if outcome.lostBeforeDrive {
		recordFenceConflict()
		recordTurnWait("lease_lost")
		return
	}
	if outcome.canceledByShutdown || (r.isShuttingDown() && (outcome.err != nil || outcome.res.Lost)) {
		closeSegIfSessionIdle("shutdown")
		releaseWith(contracts.RunReleaseOptions{RestoreAttempts: true})
		return
	}
	if errors.Is(outcome.err, harness.ErrCoTenantProcessKilled) {
		closeSegIfSessionIdle("error")
		releaseWith(contracts.RunReleaseOptions{RestoreAttempts: true})
		return
	}
	var ownErr *store.OwnershipLostError
	if outcome.res.Lost || errors.As(outcome.err, &ownErr) {
		recordFenceConflict()
		recordTurnWait("lease_lost")
		return
	}
	if outcome.err != nil {
		recordTurnWait("error")
		closeSegIfSessionIdle("error")
		releaseWith(contracts.RunReleaseOptions{LastError: outcome.err.Error()})
		return
	}
	if outcome.res.Error != "" {
		recordTurnWait("error")
		closeSegIfSessionIdle("error")
		releaseWith(contracts.RunReleaseOptions{LastError: outcome.res.Error, Stop: outcome.res.Stop})
		return
	}
	if outcome.res.Yielded {
		if outcome.res.WaitingSandbox {
			recordTurnWait("sandbox_tool")
		} else {
			recordTurnWait("yielded")
		}
	} else {
		recordTurnWait("turn_complete")
		closeSegIfSessionIdle("session_idle")
	}
	releaseWith(contracts.RunReleaseOptions{ResetAttempts: true})
}

// turnOnFallback says whether the thread's turn has switched to the fallback model: a
// switch is recorded since the turn began, at the thread's last idle that is not a wait for
// the caller.
func turnOnFallback(ctx context.Context, events *store.EventStore, ref contracts.ThreadRef) (bool, error) {
	if events == nil {
		return false, nil
	}
	limit := 256
	rows, err := events.Read(ctx, ref, contracts.EventQuery{Types: []string{contracts.EventModelSwitched, "session.status_idle"}, Order: "desc", Limit: &limit})
	if err != nil {
		return false, err
	}
	for _, ev := range rows {
		if ev.Type == contracts.EventModelSwitched {
			return true, nil
		}
		var idle struct {
			StopReason struct {
				Type string `json:"type"`
			} `json:"stop_reason"`
		}
		if json.Unmarshal(ev.Body, &idle) == nil && idle.StopReason.Type != "requires_action" {
			return false, nil
		}
	}
	return false, nil
}

func sleepWithContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
