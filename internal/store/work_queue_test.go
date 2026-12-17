package store

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

func TestMySQLWorkQueueLifecycleReclaimAndDeletes(t *testing.T) {
	var fakeNow atomic.Int64
	fakeNow.Store(time.Now().UnixMilli())
	clk := func() int64 { return fakeNow.Load() }

	db, es := openScratchMySQL(t, clk)
	ctx := context.Background()

	bell := NewLocalDoorbell()
	sl := NewSessionLog(es, SessionLogOptions{Doorbell: bell})
	ag := NewAgentRegistry(db, clk)
	envs := NewEnvironmentStore(db, clk)
	sm := NewSessionMetadataStore(db, es, ag, envs, bell, clk)
	sm.SetHarnessResolver(testHarness)

	envRec, err := envs.Create(ctx, "g1", "env-wq", "", "cloud", nil, contracts.RawJSON(`{"type":"limited","allowed_hosts":["example.com"]}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ag.PutAgent(ctx, "g1", "ag1", 1, contracts.RawJSON(`{"id":"ag1","version":1,"name":"a1","harness":{"id":"minimax-code","version":"0.2.0-beta.7"},"model":{"id":"default"}}`)); err != nil {
		t.Fatal(err)
	}

	secret := []byte("0123456789abcdef0123456789abcdef")
	wq := NewWorkQueue(db, es, sl, bell, WorkQueueOptions{
		WorkSecret:         secret,
		ReclaimOlderThanMs: 45_000,
		HandoffWaitMs:      30_000,
		LeaseMs:            30_000,
		Clock:              clk,
	})

	sess, err := sm.CreateSession(ctx, CreateSessionInput{
		GroupID:       "g1",
		AgentRef:      contracts.AgentRef{ID: "ag1"},
		EnvironmentID: envRec.EnvID,
		ModelAlias:    "default",
		Title:         "wq-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	sid := sess.SessionID

	// Child-thread sandbox_pending must also trigger Poll.
	childRef := contracts.ThreadRef{SessionID: sid, ThreadID: "child_1"}
	if err := sl.CreateThread(ctx, childRef); err != nil {
		t.Fatal(err)
	}
	w := sl.Bind(childRef, nil)
	wrote, err := w.RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use",
		Body: contracts.RawJSON(`{"tool_use_id":"tu_child_1","name":"bash","tool_name":"bash","input":{"command":"echo hi"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
	})
	if err != nil || !wrote {
		t.Fatalf("RequestTool: wrote=%v err=%v", wrote, err)
	}

	item1, err := wq.Poll(ctx, "disp-1", 0, 45_000, 30_000)
	if err != nil || item1 == nil {
		t.Fatalf("Poll gen1 failed: item=%v err=%v", item1, err)
	}
	if item1.Generation != 1 || item1.SessionID != sid || item1.WorkID != WorkID(sid, 1) {
		t.Fatalf("unexpected gen1 WorkItem: %+v", item1)
	}
	if string(item1.Spec.NetworkingJSON) == "" {
		t.Fatalf("expected non-empty Spec.NetworkingJSON")
	}
	if _, ok := VerifyWorkTokenAt(secret, item1.Secret, time.Now().UnixMilli()); !ok {
		t.Fatalf("Poll returned invalid WorkToken")
	}

	// Second Poll while starting (< reclaimOlderThanMs) returns nil.
	if itemDup, err := wq.Poll(ctx, "disp-2", 0, 45_000, 30_000); err != nil || itemDup != nil {
		t.Fatalf("expected nil Poll during active starting window, got %+v err=%v", itemDup, err)
	}

	// Ack & Heartbeat gen 1.
	if err := wq.Ack(ctx, item1.WorkID, "disp-1"); err != nil {
		t.Fatalf("Ack gen1: %v", err)
	}
	ext, st, err := wq.Heartbeat(ctx, item1.WorkID, item1.Secret, 30_000)
	if err != nil || !ext || st != contracts.WorkStateActive {
		t.Fatalf("Heartbeat gen1 failed: ext=%v st=%s err=%v", ext, st, err)
	}

	// Simulate delivery to gen 1 worker, then worker crashes without Stop and lease expires.
	closed, err := sl.MarkSandboxDelivered(ctx, childRef, []contracts.SandboxDeliveryCall{{
		ToolUseID: "tu_child_1", ThreadID: "child_1", Name: "bash",
	}}, &contracts.Ownership{Kind: contracts.OwnershipWork, Generation: 1})
	if err != nil || len(closed) != 0 {
		t.Fatalf("MarkSandboxDelivered: closed=%v err=%v", closed, err)
	}

	// Advance clock past lease_until (30_000 ms).
	fakeNow.Add(35_000)
	// Gen 1 heartbeat must now fail with OwnershipLostError.
	if ext, _, err := wq.Heartbeat(ctx, item1.WorkID, item1.Secret, 30_000); ext || err == nil {
		t.Fatalf("expected expired heartbeat failure, got ext=%v err=%v", ext, err)
	}

	// Sweep should bump gen -> 2, set state = 'stopped', and close tu_child_1 as unknown_outcome!
	swept, err := wq.Sweep(ctx, fakeNow.Load())
	if err != nil || len(swept) != 1 || swept[0] != sid {
		t.Fatalf("Sweep failed: swept=%v err=%v", swept, err)
	}
	resEv, err := sl.GetToolResult(ctx, sid, "tu_child_1")
	if err != nil || resEv == nil {
		t.Fatalf("expected unknown_outcome tool_result after Sweep, got %+v err=%v", resEv, err)
	}
	hChild, err := es.Head(ctx, childRef)
	if err != nil || hChild.SandboxPending != 0 {
		t.Fatalf("expected child sandbox_pending=0 after unknown_outcome, got %+v", hChild)
	}

	// Enqueue an idempotent read tool call on main, then test Poll + Stop + Inspect.
	mainRef := contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID}
	wrote, err = sl.Bind(mainRef, nil).RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use",
		Body: contracts.RawJSON(`{"tool_use_id":"tu_main_2","name":"read","tool_name":"read","input":{"path":"a.txt"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
	})
	if err != nil || !wrote {
		t.Fatalf("RequestTool main: wrote=%v err=%v", wrote, err)
	}

	item2, err := wq.Poll(ctx, "disp-1", 0, 45_000, 30_000)
	if err != nil || item2 == nil || item2.Generation != 2 {
		t.Fatalf("expected gen2 Poll after Sweep (where Sweep bumped gen=2 stopped), got %+v err=%v", item2, err)
	}

	ins, err := wq.Inspect(ctx, []string{sid, "sesn_missing"})
	if err != nil || len(ins) != 2 || ins[0].Generation != 2 || !ins[1].Deleted {
		t.Fatalf("Inspect unexpected: %+v err=%v", ins, err)
	}

	stopped, err := wq.Stop(ctx, item2.WorkID, item2.Secret)
	if err != nil || !stopped {
		t.Fatalf("Stop gen2: stopped=%v err=%v", stopped, err)
	}
	// The stopped work row has no owner any more; the trace view must still learn who ran it.
	hist, err := es.SessionWorkHistory(ctx, sid)
	if err != nil || len(hist) != 1 || hist[0].State != "stopped" || hist[0].Owner != "disp-1" {
		t.Fatalf("stopped work should keep its last dispatcher for the trace view: %+v err=%v", hist, err)
	}
	if err := wq.ReportDegradedRebuild(ctx, sid, 2, ""); err != nil {
		t.Fatalf("ReportDegradedRebuild: %v", err)
	}
	// Duplicate call must remain idempotent.
	if err := wq.ReportDegradedRebuild(ctx, sid, 2, ""); err != nil {
		t.Fatalf("ReportDegradedRebuild duplicate: %v", err)
	}

	// Concurrent lock-order stress: PutToolResult racing with Sweep/Poll must not deadlock.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_, _ = wq.Poll(ctx, "disp-race", 0, 10, 10)
			_, _ = wq.Sweep(ctx, fakeNow.Add(100))
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			_, _ = sl.PutToolResult(ctx, mainRef, "tu_main_2", contracts.RawJSON(`{"type":"tool_result","content":[],"is_error":false}`), nil)
		}
	}()
	wg.Wait()

	// Delete session -> PendingDeletes -> ConfirmDeleted.
	if _, err := sm.DeleteSession(ctx, "g1", sid); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	dels, err := wq.PendingDeletes(ctx, 10)
	if err != nil || len(dels) == 0 {
		t.Fatalf("PendingDeletes: %+v err=%v", dels, err)
	}
	found := false
	for _, d := range dels {
		if d.SessionID == sid && d.VolumeRef == "vol-"+sid {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected %s in PendingDeletes: %+v", sid, dels)
	}
	if err := wq.ConfirmDeleted(ctx, sid); err != nil {
		t.Fatalf("ConfirmDeleted: %v", err)
	}
	delsAfter, err := wq.PendingDeletes(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range delsAfter {
		if d.SessionID == sid {
			t.Fatalf("expected %s cleared from PendingDeletes after ConfirmDeleted", sid)
		}
	}

	// Verify Heartbeat on stopped/fenced token fails with OwnershipLostError.
	_, _, fErr := wq.Heartbeat(ctx, item2.WorkID, item2.Secret, 30_000)
	var own *OwnershipLostError
	if !errors.As(fErr, &own) {
		t.Fatalf("expected OwnershipLostError after Stop, got %v", fErr)
	}
	_ = json.Valid
}
