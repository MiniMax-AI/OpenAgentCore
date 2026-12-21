package dispatcher

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
	"github.com/MiniMax-AI/OpenAgentCore/internal/testmysql"
)

func openDispatcherTestDB(t *testing.T, clock ...func() int64) (*sql.DB, *store.EventStore) {
	t.Helper()
	ctx := context.Background()
	db, err := store.OpenMySQL(ctx, testmysql.New(t, "oac_disp_"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := store.ApplySchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	return db, store.NewEventStore(db, clock...)
}

func TestDispatcherWritesSandboxesFirstOrphansAndDeleteCascade(t *testing.T) {
	var nowMs atomic.Int64
	nowMs.Store(time.Now().UnixMilli())
	clk := func() int64 { return nowMs.Load() }

	db, es := openDispatcherTestDB(t, clk)
	ctx := context.Background()
	bell := store.NewLocalDoorbell()
	sl := store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell})
	ag := store.NewAgentRegistry(db, clk)
	envs := store.NewEnvironmentStore(db, clk)
	sm := store.NewSessionMetadataStore(db, es, ag, envs, bell, clk)
	sm.SetHarnessResolver(anyHarness)

	envRec, err := envs.Create(ctx, "g1", "disp-env", "", "cloud", nil, contracts.RawJSON(`{"type":"limited","allowed_hosts":["api.example.com"]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ag.PutAgent(ctx, "g1", "ag1", 1, contracts.RawJSON(`{"id":"ag1","version":1,"name":"a1","harness":{"id":"builtin","version":"0.2.0-beta.7"},"model":{"id":"default"}}`)); err != nil {
		t.Fatal(err)
	}
	sess, err := sm.CreateSession(ctx, store.CreateSessionInput{
		GroupID:       "g1",
		AgentRef:      contracts.AgentRef{ID: "ag1"},
		EnvironmentID: envRec.EnvID,
		ModelAlias:    "default",
		Title:         "disp-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	sid := sess.SessionID

	secret := []byte("0123456789abcdef0123456789abcdef")
	wq := store.NewWorkQueue(db, es, sl, bell, store.WorkQueueOptions{
		WorkSecret: secret,
		Clock:      clk,
	})
	tbl := NewSandboxTable(db, clk)

	mainRef := contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID}
	if _, err := sl.Bind(mainRef, nil).RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use",
		Body: contracts.RawJSON(`{"tool_use_id":"tu_d1","name":"bash","tool_name":"bash","input":{"command":"echo ok"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
	}); err != nil {
		t.Fatal(err)
	}

	var sawSandboxesRowBeforeCreate atomic.Bool
	var sawStdinSecret atomic.Value
	var volDeleteAttempt int32

	prov, err := sandbox.NewFakeSandboxProvider(sandbox.FakeSandboxOptions{
		BeforeCreate: func(c context.Context, opts contracts.SandboxCreateOptions) error {
			row, rErr := tbl.GetBySessionGen(c, opts.SessionID, opts.Generation)
			if rErr == nil && row.State == "creating" {
				sawSandboxesRowBeforeCreate.Store(true)
			}
			return nil
		},
		CustomExecStream: func(c context.Context, vmState sandbox.ListedSandbox, spec contracts.ExecStreamSpec, _, _ io.Writer) (contracts.ExecHandle, error) {
			sawStdinSecret.Store(string(spec.StdinData))
			if len(spec.Env) > 0 {
				for _, v := range spec.Env {
					if strings.Contains(v, string(spec.StdinData)) {
						return nil, errors.New("token leaked into env")
					}
				}
			}
			return &dummyHandle{done: make(chan struct{})}, nil
		},
		BeforeRemoveVolume: func(_ context.Context, _ string) error {
			if atomic.AddInt32(&volDeleteAttempt, 1) == 1 {
				return errors.New("transient storage error")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer prov.Close()

	// Seed an orphan VM for a non-existent session before Start so startup sweep cleans it.
	if err := prov.SeedOrphan("oac-sesn_orphan-g1-a1", "vol-sesn_orphan", "sesn_orphan", "running", nil); err != nil {
		t.Fatal(err)
	}

	disp := New(Config{
		Owner:         "disp-test-1",
		WorkerRPCURL:  "http://127.0.0.1:8082/rpc",
		WorkerPort:    8082,
		BlockMs:       100,
		SweepInterval: 100 * time.Millisecond,
		HandoffWaitMs: 5_000,
		RebuildReporter: func(c context.Context, s string, g int64, detail string) error {
			return wq.ReportDegradedRebuild(c, s, g, detail)
		},
	}, wq, prov, tbl)

	runCtx, cancelRun := context.WithCancel(ctx)
	doneCh := make(chan error, 1)
	go func() {
		doneCh <- disp.Start(runCtx)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		row, rErr := tbl.GetBySessionGen(ctx, sid, 1)
		if rErr == nil && row.State == "running" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	row1, err := tbl.GetBySessionGen(ctx, sid, 1)
	if err != nil || row1.State != "running" {
		t.Fatalf("expected sandboxes row gen=1 running, got %+v err=%v", row1, err)
	}
	if !sawSandboxesRowBeforeCreate.Load() {
		t.Fatalf("expected sandboxes row written BEFORE Provider.Create")
	}
	if gotTok, _ := sawStdinSecret.Load().(string); !strings.HasPrefix(gotTok, "wrk.") {
		t.Fatalf("expected work token delivered via StdinData, got %q", gotTok)
	}

	listed, err := prov.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, vm := range listed {
		if vm.InstanceRef == "oac-sesn_orphan-g1-a1" {
			t.Fatalf("expected orphan VM cleaned up on ReconcileOnce")
		}
	}

	cancelRun()
	if err := <-doneCh; err != nil {
		t.Fatalf("Dispatcher.Start exit: %v", err)
	}

	if _, err := sm.DeleteSession(ctx, "g1", sid); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if err := disp.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce 1: %v", err)
	}
	delsAfterFail, err := wq.PendingDeletes(ctx, 10)
	if err != nil || len(delsAfterFail) != 1 {
		t.Fatalf("expected pending delete retained on RemoveVolume error, got %+v err=%v", delsAfterFail, err)
	}

	if err := disp.ReconcileOnce(ctx); err != nil {
		t.Fatalf("ReconcileOnce 2: %v", err)
	}
	delsAfterOK, err := wq.PendingDeletes(ctx, 10)
	if err != nil || len(delsAfterOK) != 0 {
		t.Fatalf("expected pending delete cleared after ConfirmDeleted, got %+v err=%v", delsAfterOK, err)
	}
	rowAfterDel, err := tbl.GetBySessionGen(ctx, sid, 1)
	if err != nil || rowAfterDel.VolumeDeletedAt == nil || rowAfterDel.State != "deleted" {
		t.Fatalf("expected sandboxes row marked deleted with volume_deleted_at, got %+v err=%v", rowAfterDel, err)
	}
}

func TestDispatcherOwnsOnlySandboxesTable(t *testing.T) {
	for _, fname := range []string{"store.go", "dispatcher.go"} {
		data, err := os.ReadFile(fname)
		if err != nil {
			t.Fatal(err)
		}
		txt := string(data)
		for _, forbidden := range []string{"FROM events", "INTO events", "FROM sessions", "UPDATE sessions", "FROM work", "UPDATE work", "FROM session_metadata", "FROM run_leases"} {
			if strings.Contains(txt, forbidden) {
				t.Fatalf("%s reaches past the dispatcher table boundary (%s)", fname, forbidden)
			}
		}
	}
}

type dummyHandle struct {
	once sync.Once
	done chan struct{}
}

func (d *dummyHandle) Wait(ctx context.Context) (int, error) {
	select {
	case <-d.done:
		return 0, nil
	case <-ctx.Done():
		return -1, ctx.Err()
	}
}

func (d *dummyHandle) Kill(_ context.Context) error {
	d.once.Do(func() { close(d.done) })
	return nil
}

func (d *dummyHandle) Close() error { return nil }

func TestDispatcherAcquireLocalSlotGenerationFence(t *testing.T) {
	d := &Dispatcher{active: make(map[string]*activeSandbox)}

	// Acquire gen 2 first and attach a dummy handle + worker exit goroutine.
	act2, ctx2, cancel2, ok := d.acquireLocalSlot(context.Background(), "sess_race", 2)
	if !ok || act2 == nil {
		t.Fatalf("expected gen 2 slot acquisition")
	}
	h2 := &dummyHandle{done: make(chan struct{})}
	d.mu.Lock()
	act2.handle = h2
	d.mu.Unlock()
	go func() {
		<-ctx2.Done()
		d.mu.Lock()
		if cur, exists := d.active["sess_race"]; exists && cur == act2 {
			delete(d.active, "sess_race")
		}
		d.mu.Unlock()
		close(act2.done)
	}()

	// Stale generation 1 must be rejected without touching gen 2.
	act1, _, _, ok1 := d.acquireLocalSlot(context.Background(), "sess_race", 1)
	if ok1 || act1 != nil {
		t.Fatalf("expected stale gen 1 to be rejected while gen 2 is active")
	}
	select {
	case <-ctx2.Done():
		t.Fatalf("stale gen 1 should not have canceled gen 2")
	default:
	}

	// Newer generation 3 preempts gen 2, waits for act2.done, and registers cleanly.
	act3, _, cancel3, ok3 := d.acquireLocalSlot(context.Background(), "sess_race", 3)
	if !ok3 || act3 == nil {
		t.Fatalf("expected gen 3 slot acquisition")
	}
	select {
	case <-act2.done:
	default:
		t.Fatalf("expected gen 2 fully finished before gen 3 registered")
	}
	select {
	case <-h2.done:
	default:
		t.Fatalf("expected gen 2 handle killed during preemption")
	}
	cancel2()
	cancel3()
	close(act3.done)
}

func TestDispatcherShutdownStopsWorkQueueImmediately(t *testing.T) {
	var nowMs atomic.Int64
	nowMs.Store(time.Now().UnixMilli())
	clk := func() int64 { return nowMs.Load() }

	db, es := openDispatcherTestDB(t, clk)
	ctx := context.Background()
	bell := store.NewLocalDoorbell()
	sl := store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell})
	ag := store.NewAgentRegistry(db, clk)
	envs := store.NewEnvironmentStore(db, clk)
	sm := store.NewSessionMetadataStore(db, es, ag, envs, bell, clk)
	sm.SetHarnessResolver(anyHarness)

	envRec, err := envs.Create(ctx, "g1", "stop-env", "", "cloud", nil, contracts.RawJSON(`{"type":"unrestricted"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ag.PutAgent(ctx, "g1", "ag_stop", 1, contracts.RawJSON(`{"id":"ag_stop","version":1,"name":"a1","harness":{"id":"builtin","version":"1"},"model":{"id":"default"}}`)); err != nil {
		t.Fatal(err)
	}
	sess, err := sm.CreateSession(ctx, store.CreateSessionInput{
		GroupID:       "g1",
		AgentRef:      contracts.AgentRef{ID: "ag_stop"},
		EnvironmentID: envRec.EnvID,
		ModelAlias:    "default",
		Title:         "stop-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	sid := sess.SessionID

	secret := []byte("0123456789abcdef0123456789abcdef")
	wq := store.NewWorkQueue(db, es, sl, bell, store.WorkQueueOptions{
		WorkSecret: secret,
		Clock:      clk,
	})
	tbl := NewSandboxTable(db, clk)

	mainRef := contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID}
	if _, err := sl.Bind(mainRef, nil).RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use",
		Body: contracts.RawJSON(`{"tool_use_id":"tu_stop_1","name":"bash","tool_name":"bash","input":{"command":"sleep 30"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
	}); err != nil {
		t.Fatal(err)
	}

	acked := make(chan struct{})
	var ackOnce sync.Once
	prov, err := sandbox.NewFakeSandboxProvider(sandbox.FakeSandboxOptions{
		CustomExecStream: func(c context.Context, vmState sandbox.ListedSandbox, spec contracts.ExecStreamSpec, _, _ io.Writer) (contracts.ExecHandle, error) {
			ackOnce.Do(func() { close(acked) })
			return &dummyHandle{done: make(chan struct{})}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer prov.Close()

	disp := New(Config{
		Owner:         "disp-stop-test",
		WorkerRPCURL:  "http://127.0.0.1:8082/rpc",
		WorkerPort:    8082,
		BlockMs:       100,
		SweepInterval: time.Second,
		HandoffWaitMs: 5_000,
	}, wq, prov, tbl)

	dispCtx, dispCancel := context.WithCancel(context.Background())
	dispDone := make(chan error, 1)
	go func() {
		dispDone <- disp.Start(dispCtx)
	}()

	select {
	case <-acked:
	case <-time.After(5 * time.Second):
		dispCancel()
		t.Fatalf("timed out waiting for ExecStream")
	}

	// Wait briefly until Ack transitions work state to active.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ins, iErr := wq.Inspect(ctx, []string{sid})
		if iErr == nil && len(ins) == 1 && ins[0].State == string(contracts.WorkStateActive) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Cancel dispatcher without advancing clock; work state must become stopped immediately.
	dispCancel()
	select {
	case err := <-dispDone:
		if err != nil {
			t.Fatalf("disp.Start: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for dispatcher shutdown")
	}

	ins, err := wq.Inspect(ctx, []string{sid})
	if err != nil || len(ins) != 1 {
		t.Fatalf("Inspect: %+v err=%v", ins, err)
	}
	if ins[0].State != string(contracts.WorkStateStopped) || ins[0].Generation < 2 {
		t.Fatalf("expected immediate stopped state & gen>=2 after shutdown, got %+v", ins[0])
	}
}

// failRecorder is a queue that only expects Fail; any other call panics on the nil embed.
type failRecorder struct {
	contracts.WorkQueue
	calls [][3]string
}

func (f *failRecorder) Fail(_ context.Context, workID, token, reason string) error {
	f.calls = append(f.calls, [3]string{workID, token, reason})
	return nil
}

// Ack is a no-op: keepClaim runs for every start now, so it may ack while a start is in
// flight, and these tests only care about Fail.
func (f *failRecorder) Ack(context.Context, string, string) error { return nil }

type refusingProvider struct {
	contracts.SandboxProvider
	err error
}

func (p refusingProvider) Create(context.Context, contracts.SandboxCreateOptions) (*contracts.SandboxInstance, error) {
	return nil, p.err
}
func (p refusingProvider) Stop(context.Context, string) error   { return nil }
func (p refusingProvider) Remove(context.Context, string) error { return nil }

// countingRefuser refuses every Create with the same error and counts the attempts.
type countingRefuser struct {
	contracts.SandboxProvider
	err   error
	calls atomic.Int32
}

type startCooldown time.Duration

func (startCooldown) Error() string               { return "no capacity" }
func (e startCooldown) RetryAfter() time.Duration { return time.Duration(e) }

func TestStartRetryWaitsWithinBudgetAndCanBeCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		latest := start.Add(sandboxStartBudget - minStartAttempt)
		err := fmt.Errorf("sandbox lookup: %w", startCooldown(30*time.Second))
		if !sandbox.WaitForRetry(t.Context(), err, latest) || time.Since(start) != 30*time.Second {
			t.Fatal("did not honor the provider's requested delay")
		}
		if sandbox.WaitForRetry(t.Context(), startCooldown(time.Minute), latest) || time.Since(start) != 30*time.Second {
			t.Fatal("waited when the remaining budget could not fit the delay and an attempt")
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if sandbox.WaitForRetry(ctx, err, latest) || time.Since(start) != 31*time.Second {
			t.Fatal("cancellation did not interrupt the wait")
		}
	})
}

func (p *countingRefuser) Create(context.Context, contracts.SandboxCreateOptions) (*contracts.SandboxInstance, error) {
	p.calls.Add(1)
	return nil, p.err
}
func (p *countingRefuser) Stop(context.Context, string) error   { return nil }
func (p *countingRefuser) Remove(context.Context, string) error { return nil }

// A start that cannot work (unsupported) is reported to the session at once; a start that
// fails for a retryable reason is retried in place up to the cap and then reported. Both
// happen within one claim, not across reclaim-spaced generations, so the reason reaches the
// session well before its first tool call times out.
func TestDispatcherRetriesRetryableStartsThenReports(t *testing.T) {
	work := &contracts.WorkItem{WorkID: "work_1_sess_x", SessionID: "sess_x", Generation: 1, Secret: "tok_x"}
	run := func(createErr error) ([][3]string, int32) {
		table, err := NewFileSandboxTable(filepath.Join(t.TempDir(), "sandboxes.json"), nil)
		if err != nil {
			t.Fatal(err)
		}
		wq := &failRecorder{}
		prov := &countingRefuser{err: createErr}
		NewWithStateStore(Config{}, wq, prov, table).handleWorkItem(context.Background(), work)
		return wq.calls, prov.calls.Load()
	}

	calls, tries := run(fmt.Errorf("no limited networking here: %w", sandbox.ErrUnsupported))
	want := [3]string{work.WorkID, work.Secret, "The sandbox could not be started: no limited networking here: " + sandbox.ErrUnsupported.Error()}
	if len(calls) != 1 || calls[0] != want || tries != 1 {
		t.Fatalf("unsupported sandbox: Fail=%q tries=%d, want one fail after one attempt", calls, tries)
	}

	calls, tries = run(errors.New("pull image nope:1: manifest unknown"))
	wantReason := "The sandbox could not be started: pull image nope:1: manifest unknown"
	if len(calls) != 1 || calls[0][2] != wantReason {
		t.Fatalf("retryable: Fail=%q, want the reason reported once", calls)
	}
	if tries != maxCreateAttempts {
		t.Fatalf("retryable: tried %d times, want %d in-claim attempts before reporting", tries, maxCreateAttempts)
	}
	calls, tries = run(startCooldown(2 * time.Minute))
	if len(calls) != 1 || tries != 1 || !strings.Contains(calls[0][2], "no capacity") {
		t.Fatalf("cooldown beyond the start budget: Fail=%q tries=%d", calls, tries)
	}
}

type renewalQueue struct {
	failRecorder
	firstOK bool
	err     error
}

func (q *renewalQueue) Ack(context.Context, string, string) error {
	if q.firstOK {
		q.firstOK = false
		return nil
	}
	err := q.err
	q.err = nil
	return err
}

func TestStartRetryStopsWhenTheClaimIsLost(t *testing.T) {
	for _, lost := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			table, err := NewFileSandboxTable(filepath.Join(t.TempDir(), "sandboxes.json"), nil)
			if err != nil {
				t.Fatal(err)
			}
			q := &renewalQueue{err: errors.New("temporary network failure")}
			if lost {
				q.err = fmt.Errorf("renew: %w", &store.OwnershipLostError{})
			}
			p := &countingRefuser{err: startCooldown(31 * time.Second)}
			work := &contracts.WorkItem{WorkID: "work_1_sess_x", SessionID: "sess_x", Generation: 1, Secret: "tok_x"}
			start := time.Now()
			NewWithStateStore(Config{}, q, p, table).handleWorkItem(t.Context(), work)
			if lost {
				if p.calls.Load() != 1 || len(q.calls) != 0 || time.Since(start) >= 31*time.Second {
					t.Fatalf("stale holder: attempts=%d failures=%v elapsed=%s", p.calls.Load(), q.calls, time.Since(start))
				}
			} else if p.calls.Load() != maxCreateAttempts || len(q.calls) != 1 {
				t.Fatalf("transient error: attempts=%d failures=%v", p.calls.Load(), q.calls)
			}
		})
	}
}

type blockedRenewal struct{ failRecorder }

func (*blockedRenewal) Ack(ctx context.Context, _, _ string) error {
	<-ctx.Done()
	return ctx.Err()
}

func TestRetryStopsBeforeAnUnansweredRenewalCanLoseTheClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := &blockedRenewal{}
		p := &countingRefuser{err: startCooldown(50 * time.Second)}
		start := time.Now()
		softwareDispatcher(t, q, p).handleWorkItem(t.Context(), semverWork())
		if p.calls.Load() != 1 || len(q.calls) != 0 || time.Since(start) >= time.Duration(defaultReclaimMs)*time.Millisecond {
			t.Fatalf("stale holder: attempts=%d failures=%v elapsed=%v", p.calls.Load(), q.calls, time.Since(start))
		}
	})
}

type sharedSoftwareProvider struct{ softwareProvider }

func (p *sharedSoftwareProvider) Detach(ref string) { _ = p.note("detach", ref) }

func TestSharedWorkspaceNeedsACurrentClaimBeforeCleanup(t *testing.T) {
	q := &renewalQueue{err: contracts.ErrOwnershipLost}
	p := &sharedSoftwareProvider{}
	work := semverWork()
	work.PreviousHome = "another-home"
	softwareDispatcher(t, q, p).handleWorkItem(t.Context(), work)
	if len(p.removed) != 0 || len(p.creates) != 0 || len(q.calls) != 0 {
		t.Fatalf("stale holder: cleanup=%v creates=%d failures=%v", p.removed, len(p.creates), q.calls)
	}
}

type releaseQueue struct {
	failRecorder
	onRelease func()
}

func (q *releaseQueue) Fail(context.Context, string, string, string) error {
	q.onRelease()
	return nil
}

func TestFailedInstallCleansUpBeforeReleasingTheClaim(t *testing.T) {
	p := &sharedSoftwareProvider{}
	p.caps.InstallAtStart = true
	p.exec = func(contracts.ExecStreamSpec, io.Writer) (int, error) { return 3, nil }
	released := false
	q := &releaseQueue{onRelease: func() {
		released = true
		if len(p.removed) != 2 {
			t.Fatalf("released before cleanup: %v", p.removed)
		}
	}}
	softwareDispatcher(t, q, p).handleWorkItem(t.Context(), semverWork())
	if !released || len(p.removed) != 2 {
		t.Fatalf("released=%v cleanup=%v", released, p.removed)
	}
}

type slowStopProvider struct{ sharedSoftwareProvider }

func (p *slowStopProvider) Stop(ctx context.Context, ref string) error {
	time.Sleep(2 * claimKeepEvery)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return p.softwareProvider.Stop(ctx, ref)
}

func TestClaimLostDuringCleanupCancelsThePause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := &renewalQueue{firstOK: true, err: contracts.ErrOwnershipLost}
		p := &slowStopProvider{}
		p.caps.InstallAtStart = true
		p.exec = func(contracts.ExecStreamSpec, io.Writer) (int, error) { return 3, nil }
		softwareDispatcher(t, q, p).handleWorkItem(t.Context(), semverWork())
		if len(p.removed) != 1 || p.removed[0] != "detach "+p.creates[0].SandboxName || len(q.calls) != 0 {
			t.Fatalf("stale holder: cleanup=%v failures=%v", p.removed, q.calls)
		}
	})
}

func TestClaimLostDuringInstallOnlyDetaches(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := &renewalQueue{firstOK: true, err: contracts.ErrOwnershipLost}
		p := &sharedSoftwareProvider{}
		p.caps.InstallAtStart = true
		p.exec = func(contracts.ExecStreamSpec, io.Writer) (int, error) {
			time.Sleep(2 * claimKeepEvery)
			return 1, context.Canceled
		}
		softwareDispatcher(t, q, p).handleWorkItem(t.Context(), semverWork())
		if len(p.removed) != 1 || p.removed[0] != "detach "+p.creates[0].SandboxName || len(q.calls) != 0 {
			t.Fatalf("stale holder: cleanup=%v failures=%v", p.removed, q.calls)
		}
	})
}

type delayedHandoff struct {
	softwareQueue
	calls atomic.Int32
}

func (q *delayedHandoff) Ack(context.Context, string, string) error {
	switch q.calls.Add(1) {
	case 1:
		return nil // initial claim
	case 2:
		time.Sleep(2 * claimKeepEvery)
		return nil // delayed handoff response
	default:
		return contracts.ErrOwnershipLost
	}
}

type sharedWorker struct{ sharedSoftwareProvider }

func (*sharedWorker) ExecStream(context.Context, string, contracts.ExecStreamSpec, io.Writer, io.Writer) (contracts.ExecHandle, error) {
	return scriptHandle{}, nil
}

func TestLateHandoffAckCannotReviveALostClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := &sharedWorker{}
		softwareDispatcher(t, &delayedHandoff{}, p).handleWorkItem(t.Context(), semverWork())
		if len(p.removed) != 1 || p.removed[0] != "detach "+p.creates[0].SandboxName {
			t.Fatalf("stale holder: cleanup=%v", p.removed)
		}
	})
}

func TestFailedE2BLookupDoesNotStopByName(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "120")
		http.Error(w, "no capacity", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	p, err := sandbox.NewE2BProvider(sandbox.E2BConfig{APIKey: "test", APIURL: srv.URL, ControlPlaneURL: "http://control.test/rpc"})
	if err != nil {
		t.Fatal(err)
	}
	for _, previous := range []string{"", "another-home"} {
		q := &failRecorder{}
		work := &contracts.WorkItem{WorkID: "work_1_sess_x", SessionID: "sess_x", Generation: 1, Secret: "tok_x", PreviousHome: previous}
		d := softwareDispatcher(t, q, p)
		d.cfg.Telemetry = telemetry.New(telemetry.Config{ServiceName: "dispatcher"})
		d.handleWorkItem(t.Context(), work)
		spans := d.cfg.Telemetry.Tracer.RecentSpansForSession(work.SessionID, nil)
		// A failed move never reaches Create.
		if previous != "" && len(spans) != 0 || previous == "" && (len(spans) != 1 || spans[0].Attributes["ma.sandbox.attempt"] != "0") {
			t.Fatalf("previous=%q: unexpected create spans %v", previous, spans)
		}
		if calls.Load() != 1 || len(q.calls) != 1 || !strings.Contains(q.calls[0][2], "no capacity") {
			t.Fatalf("previous=%q: want just the startup probe and one failure, got calls=%d failures=%v", previous, calls.Load(), q.calls)
		}
	}
}

// startOnlyProvider creates a sandbox and then fails to start the worker, which ends
// handleWorkItem right after the notices have been sent.
type startOnlyProvider struct {
	refusingProvider
	cleared *[]string // volumes removed
}

func (p startOnlyProvider) RemoveVolume(_ context.Context, ref string) error {
	*p.cleared = append(*p.cleared, ref)
	return nil
}

func (startOnlyProvider) Create(_ context.Context, o contracts.SandboxCreateOptions) (*contracts.SandboxInstance, error) {
	return &contracts.SandboxInstance{InstanceRef: o.SandboxName, VolumeRef: o.VolumeName, State: "running"}, nil
}
func (startOnlyProvider) ExecStream(context.Context, string, contracts.ExecStreamSpec, io.Writer, io.Writer) (contracts.ExecHandle, error) {
	return nil, errors.New("no worker in this test")
}

// A session that comes from another home is told its files are gone, and what it may have
// left on this host earlier is removed first; one that runs where its files are is told the
// sandbox restarted and the files are still there.
func TestDispatcherTellsAMovedSessionItsFilesAreGone(t *testing.T) {
	var cleared []string
	notice := func(previousHome string) string {
		table, err := NewFileSandboxTable(filepath.Join(t.TempDir(), "sandboxes.json"), nil)
		if err != nil {
			t.Fatal(err)
		}
		got := "none"
		cfg := Config{
			PollScope:       contracts.WorkPollScope{Home: "docker:host-b:default"},
			RebuildReporter: func(_ context.Context, _ string, _ int64, detail string) error { got = detail; return nil },
		}
		cleared = nil
		NewWithStateStore(cfg, &failRecorder{}, startOnlyProvider{cleared: &cleared}, table).handleWorkItem(context.Background(),
			&contracts.WorkItem{WorkID: "work_2_sess_z", SessionID: "sess_z", Generation: 2, Secret: "tok_z", PreviousHome: previousHome})
		return got
	}
	if got := notice("docker:host-a:default"); got != contracts.RebuildWorkspaceLost || len(cleared) != 1 {
		t.Fatalf("from another home: notice %q, cleared %v; want %q and its old volume cleared", got, cleared, contracts.RebuildWorkspaceLost)
	}
	if got := notice(""); got != "" || len(cleared) != 0 {
		t.Fatalf("in its own home: notice %q, cleared %v; want the plain restart notice and the volume kept", got, cleared)
	}
}

// anyHarness is the one harness build of a dispatcher test: every session is bound to it.
func anyHarness(*contracts.HarnessRef) (contracts.HarnessDeclaration, error) {
	return contracts.HarnessDeclaration{
		ID: "test-harness", Version: "1", Protocol: contracts.HarnessProtocolVersion,
		DriverDigest: strings.Repeat("d", 64), WorkerArtifactSHA256: strings.Repeat("w", 64),
		Capabilities:       contracts.HarnessCapabilities,
		SupportedProtocols: []contracts.ModelProtocol{contracts.ModelProtocolAnthropicMessages, contracts.ModelProtocolOpenAICompletions},
	}, nil
}

func TestParseStartTimeout(t *testing.T) {
	def := time.Duration(contracts.DefaultSandboxStartMs) * time.Millisecond
	if d, err := ParseStartTimeout(""); err != nil || d != def {
		t.Fatalf("empty = (%v, %v), want (%v, nil)", d, err, def)
	}
	if d, err := ParseStartTimeout(" 90s "); err != nil || d != 90*time.Second {
		t.Fatalf("90s = (%v, %v), want (90s, nil)", d, err)
	}
	for _, bad := range []string{"nope", "0", "-5s"} {
		if _, err := ParseStartTimeout(bad); err == nil {
			t.Fatalf("%q was accepted, want an error", bad)
		}
	}
}
