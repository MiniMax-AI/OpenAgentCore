package store

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// sandboxOpsFixture seeds a session with a live run lease (epoch 1) on main and a released sandbox
// tool call, and optionally a running work item (generation 1). It returns the log and the call id.
type sandboxOpsFixture struct {
	log  *MySQLSessionLog
	bell *LocalDoorbell
	sid  string
	ref  contracts.ThreadRef
}

func seedSandboxOps(t *testing.T, permission string, confirm string, withWork bool, clock ...func() int64) sandboxOpsFixture {
	t.Helper()
	ctx := context.Background()
	db, es := openScratchMySQL(t, clock...)
	bell := NewLocalDoorbell()
	sl := NewSessionLog(es, SessionLogOptions{Doorbell: bell})

	sid := "sess_sbxops_" + newRandomID("t")
	ref := contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID}
	if err := sl.CreateThread(ctx, ref); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	now, err := es.Now(ctx)
	if err != nil {
		t.Fatalf("Now: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE run_leases SET epoch = 1, owner = 'runner-1', lease_until = ? WHERE session_id = ? AND thread_id = ?`,
		now+60_000, sid, ref.ThreadID,
	); err != nil {
		t.Fatalf("seed run lease: %v", err)
	}
	if withWork {
		if _, err := db.ExecContext(ctx,
			`INSERT INTO work (session_id, generation, state, owner, sandbox_id, lease_until, updated_at)
			 VALUES (?, 1, 'active', 'disp-a', 'sbx_1', ?, ?)`,
			sid, now+60_000, now,
		); err != nil {
			t.Fatalf("seed work: %v", err)
		}
	}
	w := sl.Bind(ref, &contracts.Ownership{Kind: contracts.OwnershipThread, Generation: 1})
	if _, err := w.Append(ctx, []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}}, contracts.AppendOptions{}); err != nil {
		t.Fatalf("status_running: %v", err)
	}
	if permission != "" {
		body, _ := json.Marshal(map[string]any{
			"tool_use_id": "call_1", "name": "bash", "input": map[string]any{"command": "make test"},
			"evaluated_permission": permission,
			"dispatch":             map[string]any{"kind": "sandbox_ops", "idempotent": false, "result_timeout_ms": 120000},
		})
		if _, err := w.RequestTool(ctx, contracts.NewEvent{
			Type: "agent.tool_use", DedupeKey: contracts.DedupeToolUse("call_1"), ToolUseID: "call_1", Body: body,
		}); err != nil {
			t.Fatalf("RequestTool: %v", err)
		}
	}
	if confirm != "" {
		cbody, _ := json.Marshal(map[string]any{"tool_use_id": "call_1", "result": confirm})
		if _, err := w.Append(ctx, []contracts.NewEvent{{
			Type: "user.tool_confirmation", DedupeKey: contracts.DedupeConfirmation(ref.ThreadID, "call_1"), ToolUseID: "call_1", Body: cbody,
		}}, contracts.AppendOptions{}); err != nil {
			t.Fatalf("confirmation: %v", err)
		}
	}
	return sandboxOpsFixture{log: sl, bell: bell, sid: sid, ref: ref}
}

func runOwn(gen int64) *contracts.Ownership  { return &contracts.Ownership{Kind: contracts.OwnershipThread, Generation: gen} }
func workOwn(gen int64) *contracts.Ownership { return &contracts.Ownership{Kind: contracts.OwnershipWork, Generation: gen} }

func TestSandboxOpsEnqueueNeedsRequestAndRelease(t *testing.T) {
	ctx := context.Background()

	// No req: at all.
	f := seedSandboxOps(t, "", "", true)
	if _, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 0, Kind: "exec", Args: contracts.RawJSON(`{"command":"make test"}`)}); err == nil {
		t.Fatal("enqueue without req: should fail")
	} else if _, ok := err.(*InvalidInputError); !ok {
		t.Fatalf("want InvalidInputError, got %T: %v", err, err)
	}

	// req: ask but no confirmation -> not released.
	f = seedSandboxOps(t, "ask", "", true)
	if _, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 0, Kind: "exec", Args: contracts.RawJSON(`{}`)}); err == nil {
		t.Fatal("enqueue of an unconfirmed ask should fail")
	} else if _, ok := err.(*InvalidInputError); !ok {
		t.Fatalf("want InvalidInputError, got %T: %v", err, err)
	}

	// req: ask denied -> closed.
	f = seedSandboxOps(t, "ask", "deny", true)
	if _, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 0, Kind: "exec", Args: contracts.RawJSON(`{}`)}); err == nil {
		t.Fatal("enqueue of a denied call should fail")
	} else if _, ok := err.(*ToolCallClosedError); !ok {
		t.Fatalf("want ToolCallClosedError, got %T: %v", err, err)
	}

	// Allowed -> enqueued.
	f = seedSandboxOps(t, "allow", "", true)
	opID, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 0, Kind: "exec", Args: contracts.RawJSON(`{"command":"make test"}`)})
	if err != nil {
		t.Fatalf("enqueue of a released call: %v", err)
	}
	op, err := f.log.ReadSandboxOp(ctx, opID)
	if err != nil || op == nil {
		t.Fatalf("read op: %v op=%v", err, op)
	}
	if op.State != sandboxOpQueued || !op.Journal {
		t.Fatalf("want queued journaled op, got state=%s journal=%v", op.State, op.Journal)
	}

	// Already answered (res:) -> closed.
	w := f.log.Bind(f.ref, runOwn(1))
	if _, err := w.PutToolResult(ctx, "call_1", contracts.RawJSON(`{"content":[{"type":"text","text":"done"}],"is_error":false}`)); err != nil {
		t.Fatalf("put result: %v", err)
	}
	if _, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 1, Kind: "exec", Args: contracts.RawJSON(`{}`)}); err == nil {
		t.Fatal("enqueue of a closed call should fail")
	} else if _, ok := err.(*ToolCallClosedError); !ok {
		t.Fatalf("want ToolCallClosedError, got %T: %v", err, err)
	}
}

func TestSandboxOpsStaleRunEpochCannotEnqueue(t *testing.T) {
	ctx := context.Background()
	f := seedSandboxOps(t, "allow", "", true)
	// epoch 1 is live; a drive at epoch 2 lost the lease.
	if _, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(2), SandboxOpRequest{ToolUseID: "call_1", Seq: 0, Kind: "exec", Args: contracts.RawJSON(`{}`)}); err == nil {
		t.Fatal("stale run epoch should be fenced")
	} else if _, ok := err.(*OwnershipLostError); !ok {
		t.Fatalf("want OwnershipLostError, got %T: %v", err, err)
	}
}

func TestSandboxOpsSessionOperationNeedsRunningWork(t *testing.T) {
	ctx := context.Background()
	f := seedSandboxOps(t, "", "", false) // no work item
	if _, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "", Seq: 0, Kind: "writeFile", Args: contracts.RawJSON(`{"path":"/workspace/.mavis/x"}`)}); err != ErrNoSandbox {
		t.Fatalf("want ErrNoSandbox, got %v", err)
	}
	f = seedSandboxOps(t, "", "", true) // running work
	if _, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "", Seq: 0, Kind: "writeFile", Args: contracts.RawJSON(`{"path":"/workspace/.mavis/x"}`)}); err != nil {
		t.Fatalf("session op with running work: %v", err)
	}
	assertPending := func(want bool) {
		t.Helper()
		peek, err := f.log.PeekSandboxOps(ctx, f.sid, 1)
		if err != nil || peek.Any != want {
			t.Fatalf("pending artifact write = %t, want %t: %v", peek.Any, want, err)
		}
	}
	assertPending(true)
	ops, err := f.log.ClaimSandboxOps(ctx, f.sid, workOwn(1))
	if err != nil || len(ops) != 1 {
		t.Fatalf("claim artifact write: %d %v", len(ops), err)
	}
	assertPending(true)
	if _, err := f.log.PutSandboxOpResult(ctx, workOwn(1), ops[0].OpID, contracts.RawJSON(`{"result":null}`)); err != nil {
		t.Fatal(err)
	}
	assertPending(false) // A session operation has no tool result to delete its row.
}

func TestSandboxOpsFirstClaimWritesDeliveredOnce(t *testing.T) {
	ctx := context.Background()
	f := seedSandboxOps(t, "allow", "", true)
	if _, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 0, Kind: "stat", Args: contracts.RawJSON(`{"path":"/workspace/a"}`)}); err != nil {
		t.Fatalf("enqueue op 0: %v", err)
	}
	if _, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 1, Kind: "readFileChunk", Args: contracts.RawJSON(`{"path":"/workspace/a"}`)}); err != nil {
		t.Fatalf("enqueue op 1: %v", err)
	}

	claimed, err := f.log.ClaimSandboxOps(ctx, f.sid, workOwn(1))
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	if len(claimed) != 2 {
		t.Fatalf("want 2 claimed ops, got %d", len(claimed))
	}
	for _, op := range claimed {
		if op.State != sandboxOpDelivered || op.Generation == nil || *op.Generation != 1 {
			t.Fatalf("claimed op not delivered to gen 1: %+v", op)
		}
	}
	// dlv: is written exactly once for the call, with the claiming generation.
	dlv, err := f.log.Events().ByDedupe(ctx, f.sid, contracts.DedupeSandboxDelivered("call_1"))
	if err != nil || dlv == nil {
		t.Fatalf("dlv event missing: %v", err)
	}
	var db struct {
		Generation int64 `json:"generation"`
	}
	if err := json.Unmarshal(dlv.Body, &db); err != nil || db.Generation != 1 {
		t.Fatalf("dlv generation wrong: %v body=%s", err, dlv.Body)
	}

	// A second claim finds nothing queued and writes no second dlv:.
	again, err := f.log.ClaimSandboxOps(ctx, f.sid, workOwn(1))
	if err != nil {
		t.Fatalf("second claim: %v", err)
	}
	if len(again) != 0 {
		t.Fatalf("second claim should find nothing queued, got %d", len(again))
	}
	head, err := f.log.Events().Head(ctx, f.ref)
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	if head.SandboxPending != 1 {
		t.Fatalf("want one call pending, got %d", head.SandboxPending)
	}
}

func TestSandboxOpsClaimByStaleGenerationIsFenced(t *testing.T) {
	ctx := context.Background()
	f := seedSandboxOps(t, "allow", "", true) // work is generation 1
	if _, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 0, Kind: "exec", Args: contracts.RawJSON(`{}`)}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if _, err := f.log.ClaimSandboxOps(ctx, f.sid, workOwn(2)); err == nil {
		t.Fatal("claim by a stale generation should be fenced")
	} else if _, ok := err.(*OwnershipLostError); !ok {
		t.Fatalf("want OwnershipLostError, got %T: %v", err, err)
	}
}

func TestSandboxOpsResultDeletesCallRowsOnClose(t *testing.T) {
	ctx := context.Background()
	f := seedSandboxOps(t, "allow", "", true)
	op0, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 0, Kind: "exec", Args: contracts.RawJSON(`{}`)})
	if err != nil {
		t.Fatalf("enqueue op 0: %v", err)
	}
	if _, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 1, Kind: "readFile", Args: contracts.RawJSON(`{}`)}); err != nil {
		t.Fatalf("enqueue op 1: %v", err)
	}
	if _, err := f.log.ClaimSandboxOps(ctx, f.sid, workOwn(1)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	outcome, err := f.log.PutSandboxOpResult(ctx, workOwn(1), op0, contracts.RawJSON(`{"result":{"exitCode":0}}`))
	if err != nil || outcome != "accepted" {
		t.Fatalf("put op result: outcome=%s err=%v", outcome, err)
	}

	// Closing the call drops every transport row for it.
	w := f.log.Bind(f.ref, runOwn(1))
	if _, err := w.PutToolResult(ctx, "call_1", contracts.RawJSON(`{"content":[{"type":"text","text":"done"}],"is_error":false}`)); err != nil {
		t.Fatalf("close call: %v", err)
	}
	left, err := f.log.FindSandboxOpsByCall(ctx, f.sid, "call_1", 0)
	if err != nil {
		t.Fatalf("find by call seq0: %v", err)
	}
	if len(left) != 0 {
		t.Fatalf("res: should delete the call's rows, %d left", len(left))
	}
	left1, _ := f.log.FindSandboxOpsByCall(ctx, f.sid, "call_1", 1)
	if len(left1) != 0 {
		t.Fatalf("res: should delete every seq of the call, %d left", len(left1))
	}
}

func TestSandboxOpsResultOnGoneRowIsDropped(t *testing.T) {
	ctx := context.Background()
	f := seedSandboxOps(t, "allow", "", true)
	outcome, err := f.log.PutSandboxOpResult(ctx, workOwn(1), "sop_does_not_exist", contracts.RawJSON(`{"result":{}}`))
	if err != nil {
		t.Fatalf("put result on missing row: %v", err)
	}
	if outcome != "dropped" {
		t.Fatalf("want dropped, got %s", outcome)
	}
}

func TestSandboxOpsDivergedClosesCallUnknownOutcome(t *testing.T) {
	ctx := context.Background()
	f := seedSandboxOps(t, "allow", "", true)
	opID, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 0, Kind: "exec", Args: contracts.RawJSON(`{}`)})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if _, err := f.log.ClaimSandboxOps(ctx, f.sid, workOwn(1)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	outcome, err := f.log.PutSandboxOpResult(ctx, workOwn(1), opID, contracts.RawJSON(`{"error":{"code":"EDIVERGED","message":"re-run issued a different operation"}}`))
	if err != nil || outcome != "accepted" {
		t.Fatalf("put diverged result: outcome=%s err=%v", outcome, err)
	}
	res, err := f.log.GetToolResult(ctx, f.sid, "call_1")
	if err != nil || res == nil {
		t.Fatalf("call should be closed as unknown_outcome: %v res=%v", err, res)
	}
	if !strings.Contains(string(res.Result), "replay_diverged") || !strings.Contains(string(res.Result), string(UnknownOutcome)) {
		t.Fatalf("result should be unknown_outcome with the replay_diverged cause: %s", res.Result)
	}
	// The transport rows are gone (res: closed the call).
	left, _ := f.log.FindSandboxOpsByCall(ctx, f.sid, "call_1", 0)
	if len(left) != 0 {
		t.Fatalf("diverged close should delete the call's rows, %d left", len(left))
	}
}

func TestSandboxOpsAcquireReattachesByCallSeq(t *testing.T) {
	ctx := context.Background()
	f := seedSandboxOps(t, "allow", "", true)

	// First acquire of (call_1, 0) creates one row and returns pending.
	a1, err := f.log.AcquireSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 0, Kind: "exec", Args: contracts.RawJSON(`{"command":"make test"}`)})
	if err != nil || a1.State != "pending" || a1.OpID == "" {
		t.Fatalf("first acquire: %+v err=%v", a1, err)
	}
	// A re-run issues the same key: it re-attaches to the same row, never a second.
	a2, err := f.log.AcquireSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 0, Kind: "exec", Args: contracts.RawJSON(`{"command":"make test"}`)})
	if err != nil || a2.State != "pending" || a2.OpID != a1.OpID {
		t.Fatalf("re-attach should give the same op: %+v (first %s) err=%v", a2, a1.OpID, err)
	}
	rows, err := f.log.FindSandboxOpsByCall(ctx, f.sid, "call_1", 0)
	if err != nil || len(rows) != 1 {
		t.Fatalf("re-attach must keep one row, got %d err=%v", len(rows), err)
	}

	// Once the worker claims and results it, a later acquire returns done with the result.
	if _, err := f.log.ClaimSandboxOps(ctx, f.sid, workOwn(1)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	if _, err := f.log.PutSandboxOpResult(ctx, workOwn(1), a1.OpID, contracts.RawJSON(`{"result":{"exitCode":0}}`)); err != nil {
		t.Fatalf("op result: %v", err)
	}
	a3, err := f.log.AcquireSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 0, Kind: "exec", Args: contracts.RawJSON(`{"command":"make test"}`)})
	if err != nil || a3.State != "done" {
		t.Fatalf("acquire after result should be done: %+v err=%v", a3, err)
	}
	if !strings.Contains(string(a3.Result), "exitCode") {
		t.Fatalf("done acquire should carry the stored result: %s", a3.Result)
	}
}

func TestSandboxOpsAcquireClosedAfterResult(t *testing.T) {
	ctx := context.Background()
	f := seedSandboxOps(t, "allow", "", true)
	if _, err := f.log.AcquireSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 0, Kind: "exec", Args: contracts.RawJSON(`{}`)}); err != nil {
		t.Fatalf("acquire: %v", err)
	}
	w := f.log.Bind(f.ref, runOwn(1))
	if _, err := w.PutToolResult(ctx, "call_1", contracts.RawJSON(`{"content":[{"type":"text","text":"done"}],"is_error":false}`)); err != nil {
		t.Fatalf("close call: %v", err)
	}
	a, err := f.log.AcquireSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 1, Kind: "exec", Args: contracts.RawJSON(`{}`)})
	if err == nil {
		t.Fatalf("acquire on a closed call should report closed, got %+v", a)
	}
	if _, ok := err.(*ToolCallClosedError); !ok {
		t.Fatalf("want ToolCallClosedError, got %T: %v", err, err)
	}
}

func TestSandboxOpsCancelAndSweep(t *testing.T) {
	ctx := context.Background()
	f := seedSandboxOps(t, "allow", "", true)
	opID, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 0, Kind: "exec", Args: contracts.RawJSON(`{}`)})
	if err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if err := f.log.CancelSandboxOp(ctx, f.ref, runOwn(1), "call_1", 0); err != nil {
		t.Fatalf("cancel: %v", err)
	}
	op, err := f.log.ReadSandboxOp(ctx, opID)
	if err != nil || op == nil || !op.Cancel {
		t.Fatalf("cancel flag not set: %v op=%+v", err, op)
	}
	// A sweep with a cutoff in the future deletes the row (transport only, no outcome change).
	n, err := f.log.SweepSandboxOps(ctx, 1<<62)
	if err != nil {
		t.Fatalf("sweep: %v", err)
	}
	if n < 1 {
		t.Fatalf("sweep should delete the stale row, deleted %d", n)
	}
}

// A sandbox call's time runs from when a sandbox took it. Before that it does not run while
// a dispatcher holds the session's work, which is starting the sandbox and can install an
// environment's software, and it runs from the call's release when none does.
func TestSandboxCallTimeRunsFromItsDelivery(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UnixMilli()
	clock := func() int64 { return now }
	remaining := func(f sandboxOpsFixture) (wait, pending int64) {
		t.Helper()
		tw, err := f.log.ToolWait(ctx, f.ref, "call_1")
		if err != nil {
			t.Fatalf("ToolWait: %v", err)
		}
		ws, err := f.log.PendingSandboxRequests(ctx, f.ref)
		if err != nil || len(ws) != 1 {
			t.Fatalf("PendingSandboxRequests = %+v, %v", ws, err)
		}
		return tw.RemainingMs, ws[0].RemainingMs
	}

	f := seedSandboxOps(t, "allow", "", true, clock)
	now += 50_000 // a dispatcher is starting the sandbox; the work's lease is a minute
	if w, p := remaining(f); w != 120_000 || p != 120_000 {
		t.Fatalf("while the sandbox starts: remaining %d and %d, want all of 120000", w, p)
	}
	if _, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{ToolUseID: "call_1", Seq: 0, Kind: "stat", Args: contracts.RawJSON(`{"path":"/workspace/a"}`)}); err != nil {
		t.Fatalf("enqueue: %v", err)
	}
	if _, err := f.log.ClaimSandboxOps(ctx, f.sid, workOwn(1)); err != nil {
		t.Fatalf("claim: %v", err)
	}
	now += 30_000
	if w, p := remaining(f); w != 90_000 || p != 90_000 {
		t.Fatalf("30s after the sandbox took the call: remaining %d and %d, want 90000", w, p)
	}

	// No dispatcher holds the work: the call's time runs, as it does on an installation
	// with no sandbox.
	g := seedSandboxOps(t, "allow", "", false, clock)
	now += 50_000
	if w, p := remaining(g); w != 70_000 || p != 70_000 {
		t.Fatalf("with no dispatcher: remaining %d and %d, want 70000", w, p)
	}
	h := seedSandboxOps(t, "allow", "", true, clock)
	now += 90_000 // the work's lease ran out
	if w, p := remaining(h); w != 30_000 || p != 30_000 {
		t.Fatalf("after the lease: remaining %d and %d, want 30000", w, p)
	}
}

func TestSandboxIdleRequiresAllThreadsAndOutputs(t *testing.T) {
	ctx := t.Context()
	f := seedSandboxOps(t, "", "", true)
	es := f.log.events
	db := es.DB()
	if err := es.CreateThread(ctx, contracts.ThreadRef{SessionID: f.sid, ThreadID: "child"}); err != nil {
		t.Fatal(err)
	}
	now, _ := es.Now(ctx)
	update := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	claims := &WorkTokenClaims{SessionID: f.sid, Generation: 1, IdleMs: 300_000}
	check := func(idle bool) {
		t.Helper()
		ms, err := sandboxIdleMs(ctx, db, claims)
		if err != nil || (ms >= 300_000) != idle {
			t.Fatalf("idle time %d: %v, want idle=%t", ms, err, idle)
		}
	}
	update("UPDATE sessions SET status='idle',last_created_at=? WHERE session_id=?", now-310_000, f.sid)
	check(true)
	update("UPDATE sessions SET status='running' WHERE thread_id='child'")
	check(false)
	update("UPDATE sessions SET status='idle',sandbox_pending=1 WHERE thread_id='child'")
	check(false)
	update("UPDATE sessions SET sandbox_pending=0, last_created_at=? WHERE thread_id='child'", now)
	check(false)
	update("UPDATE sessions SET last_created_at=? WHERE thread_id='child'", now-310_000)
	idleEvent := func(seq int, body string) {
		update("INSERT INTO events(session_id,thread_id,seq,event_id,type,body,created_at) VALUES(?, 'child', ?, ?, 'session.status_idle', ?, ?)", f.sid, seq, seq, body, now-310_000)
	}
	idleEvent(1, `{"stop_reason":{"type":"requires_action"}}`)
	idleEvent(2, `{"in_place":true}`)
	check(false)
	idleEvent(3, `{"stop_reason":{"type":"end_turn"}}`)
	check(true)
	update("INSERT INTO sandboxes(sandbox_id,group_id,session_id,outputs_pending,created_at,updated_at) VALUES('box','g',?,1,0,0)", f.sid)
	check(false)

	// A change after the first read must still be seen under the work lock.
	q := NewWorkQueue(db, es, f.log, f.bell, WorkQueueOptions{})
	if stopped, err := q.stop(ctx, claims, claims.IdleMs); err != nil || stopped {
		t.Fatalf("stopped with pending output: %v %v", stopped, err)
	}
	update("UPDATE sandboxes SET outputs_pending=0 WHERE session_id=?", f.sid)
	// A session-level write can enter the queue without setting sandbox_pending.
	op, err := f.log.EnqueueSandboxOp(ctx, f.ref, runOwn(1), SandboxOpRequest{Kind: "writeFile", Args: contracts.RawJSON(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if stopped, err := q.stop(ctx, claims, claims.IdleMs); err != nil || stopped {
		t.Fatalf("stopped with a queued write: %v %v", stopped, err)
	}
	update("UPDATE sandbox_ops SET state='done' WHERE op_id=?", op)
	failedSync := func(context.Context, string) error { return context.DeadlineExceeded }
	if left, err := q.StopIfIdle(ctx, claims, failedSync); err != context.DeadlineExceeded || left == 0 {
		t.Fatalf("stopped before memory sync succeeded: %d %v", left, err)
	}
	if left, err := q.StopIfIdle(ctx, claims, nil); err != nil || left != 0 {
		t.Fatalf("idle worker did not stop: %d %v", left, err)
	}
}
