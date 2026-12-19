package dispatcher

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
)

func seedSandboxSession(t *testing.T, db *sql.DB, clk func() int64, wqOpts store.WorkQueueOptions) (*store.MySQLWorkQueue, *SandboxTable, string) {
	t.Helper()
	ctx := context.Background()
	es := store.NewEventStore(db, clk)
	bell := store.NewLocalDoorbell()
	sl := store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell})
	ag := store.NewAgentRegistry(db, clk)
	envs := store.NewEnvironmentStore(db, clk)
	sm := store.NewSessionMetadataStore(db, es, ag, envs, bell, clk)
	sm.SetHarnessResolver(anyHarness)

	envRec, err := envs.Create(ctx, "g1", "start-env", "", "cloud", nil, contracts.RawJSON(`{"type":"unrestricted"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ag.PutAgent(ctx, "g1", "ag1", 1, contracts.RawJSON(`{"id":"ag1","version":1,"name":"a1","harness":{"id":"h","version":"1"},"model":{"id":"default"}}`)); err != nil {
		t.Fatal(err)
	}
	sess, err := sm.CreateSession(ctx, store.CreateSessionInput{
		GroupID: "g1", AgentRef: contracts.AgentRef{ID: "ag1"}, EnvironmentID: envRec.EnvID, ModelAlias: "default", Title: "start-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	wqOpts.Clock = clk
	if len(wqOpts.WorkSecret) == 0 {
		wqOpts.WorkSecret = []byte("0123456789abcdef0123456789abcdef")
	}
	wq := store.NewWorkQueue(db, es, sl, bell, wqOpts)
	tbl := NewSandboxTable(db, clk)

	mainRef := contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: contracts.MainThreadID}
	if _, err := sl.Bind(mainRef, nil).RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use",
		Body: contracts.RawJSON(`{"tool_use_id":"tu_s1","name":"bash","tool_name":"bash","input":{"command":"echo ok"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
	}); err != nil {
		t.Fatal(err)
	}
	return wq, tbl, sess.SessionID
}

func waitRunning(t *testing.T, tbl *SandboxTable, sid string, gen int64, within time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		if row, err := tbl.GetBySessionGen(context.Background(), sid, gen); err == nil && row.State == "running" {
			return true
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func waitAnyRunning(t *testing.T, tbl *SandboxTable, sid string, within time.Duration) bool {
	t.Helper()
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		for gen := int64(1); gen <= 4; gen++ {
			if row, err := tbl.GetBySessionGen(context.Background(), sid, gen); err == nil && row.State == "running" {
				return true
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return false
}

func TestSlowStartCreatesExactlyOneSandbox(t *testing.T) {
	db, _ := openDispatcherTestDB(t)
	clk := func() int64 { return time.Now().UnixMilli() }
	wq, tbl, sid := seedSandboxSession(t, db, clk, store.WorkQueueOptions{
		ReclaimOlderThanMs: 900, HandoffWaitMs: 15_000, LeaseMs: 15_000,
	})

	prov, err := sandbox.NewFakeSandboxProvider(sandbox.FakeSandboxOptions{
		BeforeCreate: func(c context.Context, _ contracts.SandboxCreateOptions) error {
			select {
			case <-time.After(1500 * time.Millisecond):
				return nil
			case <-c.Done():
				return c.Err()
			}
		},
		CustomExecStream: func(_ context.Context, _ sandbox.ListedSandbox, _ contracts.ExecStreamSpec, _, _ io.Writer) (contracts.ExecHandle, error) {
			return &dummyHandle{done: make(chan struct{})}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer prov.Close()

	disp := New(Config{
		Owner: "slow-start", WorkerRPCURL: "http://127.0.0.1:8082/rpc", WorkerPort: 8082,
		BlockMs: 50, SweepInterval: 10 * time.Second, ReclaimOlderThanMs: 900, HandoffWaitMs: 15_000,
	}, wq, prov, tbl)
	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- disp.Start(runCtx) }()
	defer func() { cancel(); <-done }()

	if !waitRunning(t, tbl, sid, 1, 6*time.Second) {
		t.Fatalf("generation 1 never reached running; create history = %d", len(prov.CreateHistory()))
	}
	time.Sleep(300 * time.Millisecond)
	if n := len(prov.CreateHistory()); n != 1 {
		t.Fatalf("a slow start created %d sandboxes, want exactly 1", n)
	}
	if row, err := tbl.GetBySessionGen(context.Background(), sid, 2); err == nil && row.SandboxID != "" {
		t.Fatalf("a second generation was started for one session: %+v", row)
	}
}

func TestSandboxStartTimingSpansRecordKindAndAttempt(t *testing.T) {
	sandboxCreateSpans := func(tel *telemetry.Telemetry, sid string) []telemetry.ExportedSpan {
		var out []telemetry.ExportedSpan
		for _, s := range tel.Tracer.RecentSpansForSession(sid, nil) {
			if s.Name == "ma.sandbox.create" {
				out = append(out, s)
			}
		}
		return out
	}

	run := func(t *testing.T, provOpts sandbox.FakeSandboxOptions) ([]telemetry.ExportedSpan, string) {
		db, _ := openDispatcherTestDB(t)
		clk := func() int64 { return time.Now().UnixMilli() }
		wq, tbl, sid := seedSandboxSession(t, db, clk, store.WorkQueueOptions{
			ReclaimOlderThanMs: 2_000, HandoffWaitMs: 15_000, LeaseMs: 15_000,
		})
		if provOpts.CustomExecStream == nil {
			provOpts.CustomExecStream = func(_ context.Context, _ sandbox.ListedSandbox, _ contracts.ExecStreamSpec, _, _ io.Writer) (contracts.ExecHandle, error) {
				return &dummyHandle{done: make(chan struct{})}, nil
			}
		}
		prov, err := sandbox.NewFakeSandboxProvider(provOpts)
		if err != nil {
			t.Fatal(err)
		}
		defer prov.Close()
		tel := telemetry.New(telemetry.Config{ServiceName: "disp-test", TraceSampleRatio: 1.0})
		disp := New(Config{
			Owner: "timing", WorkerRPCURL: "http://127.0.0.1:8082/rpc", WorkerPort: 8082,
			BlockMs: 50, SweepInterval: 10 * time.Second, ReclaimOlderThanMs: 2_000, HandoffWaitMs: 15_000,
			Telemetry: tel,
		}, wq, prov, tbl)
		runCtx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- disp.Start(runCtx) }()
		defer func() { cancel(); <-done }()
		if !waitAnyRunning(t, tbl, sid, 8*time.Second) {
			t.Fatalf("sandbox never reached running")
		}
		time.Sleep(100 * time.Millisecond)
		return sandboxCreateSpans(tel, sid), sid
	}

	t.Run("first start is new, attempt 0, with a duration", func(t *testing.T) {
		spans, _ := run(t, sandbox.FakeSandboxOptions{})
		if len(spans) != 1 {
			t.Fatalf("got %d ma.sandbox.create spans, want 1", len(spans))
		}
		s := spans[0]
		if s.Attributes["ma.sandbox.kind"] != contracts.SandboxStartNew {
			t.Fatalf("kind = %q, want %q", s.Attributes["ma.sandbox.kind"], contracts.SandboxStartNew)
		}
		if s.Attributes["ma.sandbox.attempt"] != "0" {
			t.Fatalf("attempt = %q, want 0", s.Attributes["ma.sandbox.attempt"])
		}
		if s.EndNs <= s.StartNs {
			t.Fatalf("span has no duration: start=%d end=%d", s.StartNs, s.EndNs)
		}
	})

	t.Run("reuse of a paused sandbox is recorded as such", func(t *testing.T) {
		spans, _ := run(t, sandbox.FakeSandboxOptions{StartKind: contracts.SandboxStartResumedPaused})
		if len(spans) != 1 {
			t.Fatalf("got %d spans, want 1", len(spans))
		}
		if got := spans[0].Attributes["ma.sandbox.kind"]; got != contracts.SandboxStartResumedPaused {
			t.Fatalf("kind = %q, want %q", got, contracts.SandboxStartResumedPaused)
		}
	})

	t.Run("a retry is recorded with a higher attempt", func(t *testing.T) {
		var calls atomic.Int32
		spans, _ := run(t, sandbox.FakeSandboxOptions{
			BeforeCreate: func(_ context.Context, _ contracts.SandboxCreateOptions) error {
				if calls.Add(1) == 1 {
					return fmt.Errorf("first start fails to force a retry")
				}
				return nil
			},
		})
		var attempts []string
		for _, s := range spans {
			attempts = append(attempts, s.Attributes["ma.sandbox.attempt"])
		}
		sawRetry := false
		for _, a := range attempts {
			if a != "" && a != "0" {
				sawRetry = true
			}
		}
		if !sawRetry {
			t.Fatalf("no retry span recorded a non-zero attempt; attempts = %v", attempts)
		}
	})
}
