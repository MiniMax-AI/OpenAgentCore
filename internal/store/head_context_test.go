package store

import (
	"context"
	"slices"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// A message can land after the engine last looked for input and before it closes the turn.
// The thread runs again for it, as for a message that lands just after the close, and only
// once however the run that follows ends.
func TestAMessageTheTurnClosedOnRunsTheThreadAgain(t *testing.T) {
	ctx := context.Background()
	db, es := openScratchMySQL(t)
	sl := NewSessionLog(es)
	rq := NewRunQueue(db, es, nil, RunQueueOptions{})

	runnable := func(ref contracts.ThreadRef) bool {
		t.Helper()
		refs, err := rq.Runnable(ctx, 100)
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(refs, ref)
	}
	// turn runs a turn of the engine that owns the thread: running, then whatever lands
	// while it runs, then the close.
	turn := func(ref contracts.ThreadRef, epoch int64, during func(), stop string) {
		t.Helper()
		now, err := es.Now(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE run_leases SET epoch = ?, owner = 'runner', lease_until = ? WHERE session_id = ? AND thread_id = ?`,
			epoch, now+600_000, ref.SessionID, ref.ThreadID); err != nil {
			t.Fatal(err)
		}
		w := sl.Bind(ref, &contracts.Ownership{Kind: contracts.OwnershipThread, Generation: epoch})
		if _, err := w.Append(ctx, []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}}, contracts.AppendOptions{}); err != nil {
			t.Fatal(err)
		}
		during()
		if _, err := w.Append(ctx, []contracts.NewEvent{{Type: "session.status_idle", Body: contracts.RawJSON(`{"stop_reason":{"type":"` + stop + `"}}`)}}, contracts.AppendOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE run_leases SET owner = NULL, lease_until = NULL WHERE session_id = ? AND thread_id = ?`, ref.SessionID, ref.ThreadID); err != nil {
			t.Fatal(err)
		}
	}
	late := func(ref contracts.ThreadRef) func() {
		return func() {
			if _, err := sl.PostMessage(ctx, ref, contracts.RawJSON(`[{"type":"text","text":"one more thing"}]`)); err != nil {
				t.Fatal(err)
			}
		}
	}
	sameHead := func(ref contracts.ThreadRef) {
		t.Helper()
		live, err := es.Head(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		rebuilt, err := RebuildHead(ctx, es, ref)
		if err != nil {
			t.Fatal(err)
		}
		if rebuilt.Status != live.Status || !int64PtrEqual(rebuilt.WakeAt, live.WakeAt) {
			t.Errorf("rebuilt head %s wake %v, live %s wake %v", rebuilt.Status, rebuilt.WakeAt, live.Status, live.WakeAt)
		}
	}

	for _, stop := range []string{"end_turn", "interrupted", "retries_exhausted"} {
		ref := contracts.ThreadRef{SessionID: "sess_late_" + stop, ThreadID: contracts.MainThreadID}
		if err := sl.CreateThread(ctx, ref); err != nil {
			t.Fatal(err)
		}
		turn(ref, 1, late(ref), stop)
		if !runnable(ref) {
			t.Errorf("after a turn closed with %s on a message it did not take, the thread does not run again", stop)
		}
		sameHead(ref)
		// An engine that closes the next turn without taking the message either is not run
		// a third time.
		turn(ref, 2, func() {}, "end_turn")
		if runnable(ref) {
			t.Errorf("after %s, a second turn that did not take the message runs the thread again", stop)
		}
		sameHead(ref)
	}

	// A message the turn took in before it closed leaves nothing behind.
	taken := contracts.ThreadRef{SessionID: "sess_late_taken", ThreadID: contracts.MainThreadID}
	if err := sl.CreateThread(ctx, taken); err != nil {
		t.Fatal(err)
	}
	turn(taken, 1, func() {
		ev, err := sl.PostMessage(ctx, taken, contracts.RawJSON(`[{"type":"text","text":"one more thing"}]`))
		if err != nil {
			t.Fatal(err)
		}
		id := EventIDOf(ev.Seq)
		w := sl.Bind(taken, &contracts.Ownership{Kind: contracts.OwnershipThread, Generation: 1})
		if _, err := w.Append(ctx, []contracts.NewEvent{{Type: "user.message", Affects: "context", DedupeKey: contracts.DedupeInputUse(taken.ThreadID, id),
			Body: contracts.RawJSON(`{"input_event_id":"` + id + `","record":{"message_id":"msg-user-v1-` + id + `","turn_id":"turn_1","message":{"role":"user","content":[{"type":"text","text":"one more thing"}]}}}`)}}, contracts.AppendOptions{}); err != nil {
			t.Fatal(err)
		}
	}, "end_turn")
	if runnable(taken) {
		t.Error("a turn that took the message in runs the thread again")
	}
	sameHead(taken)

	// A turn that closes waiting for a tool confirmation takes the message in once the
	// confirmation comes.
	ref := contracts.ThreadRef{SessionID: "sess_late_action", ThreadID: contracts.MainThreadID}
	if err := sl.CreateThread(ctx, ref); err != nil {
		t.Fatal(err)
	}
	turn(ref, 1, late(ref), "requires_action")
	if runnable(ref) {
		t.Error("a turn waiting for a confirmation runs again for a message")
	}
	sameHead(ref)
}
