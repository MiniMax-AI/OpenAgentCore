package store

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

var confCounter atomic.Int64

func freshConfRef() contracts.ThreadRef {
	n := confCounter.Add(1)
	return contracts.ThreadRef{
		SessionID: fmt.Sprintf("conf_%d", n),
		ThreadID:  contracts.MainThreadID,
	}
}

func assertDefaultHotHead(t *testing.T, h *contracts.ThreadHead, wantLast, wantCtx, wantBase int64) {
	t.Helper()
	if h == nil {
		t.Fatal("expected non-nil head")
	}
	if h.LastSeq != wantLast || h.ContextSeq != wantCtx || h.BaseSeq != wantBase {
		t.Fatalf("unexpected seqs: got (%d,%d,%d) want (%d,%d,%d)",
			h.LastSeq, h.ContextSeq, h.BaseSeq, wantLast, wantCtx, wantBase)
	}
	if h.SettledSeq != 0 || h.Status != contracts.ThreadStatusIdle || h.WakeAt != nil || h.SandboxPending != 0 {
		t.Fatalf("unexpected hot columns: %+v", *h)
	}
}

func seqsOf(evs []contracts.StoredEvent) []int64 {
	out := make([]int64, len(evs))
	for i, e := range evs {
		out[i] = e.Seq
	}
	return out
}

func TestEventStoreConformance(t *testing.T) {
	ctx := context.Background()
	db, es := openScratchMySQL(t)

	t.Run("uses READ COMMITTED on pooled connections", func(t *testing.T) {
		var iso string
		if err := db.QueryRowContext(ctx, "SELECT @@SESSION.transaction_isolation").Scan(&iso); err != nil {
			t.Fatal(err)
		}
		if iso != "READ-COMMITTED" {
			t.Fatalf("got isolation %q, want READ-COMMITTED", iso)
		}
	})

	t.Run("1 threadIds lists every thread of a session and only it", func(t *testing.T) {
		main := freshConfRef()
		if err := es.CreateThread(ctx, main); err != nil {
			t.Fatal(err)
		}
		child := contracts.ThreadRef{SessionID: main.SessionID, ThreadID: "sthr_child"}
		if err := es.CreateThread(ctx, child); err != nil {
			t.Fatal(err)
		}
		if err := es.CreateThread(ctx, child); err != nil {
			t.Fatal(err)
		}
		other := freshConfRef()
		if err := es.CreateThread(ctx, other); err != nil {
			t.Fatal(err)
		}

		gotMain, err := es.ThreadIDs(ctx, main.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		wantMain := []string{child.ThreadID, main.ThreadID}
		slices.Sort(wantMain)
		slices.Sort(gotMain)
		if !reflect.DeepEqual(gotMain, wantMain) {
			t.Fatalf("got %v, want %v", gotMain, wantMain)
		}
		gotOther, err := es.ThreadIDs(ctx, other.SessionID)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(gotOther, []string{other.ThreadID}) {
			t.Fatalf("got %v, want %v", gotOther, []string{other.ThreadID})
		}
		gotUnknown, err := es.ThreadIDs(ctx, freshConfRef().SessionID)
		if err != nil {
			t.Fatal(err)
		}
		if len(gotUnknown) != 0 {
			t.Fatalf("expected empty threadIds for unknown session, got %v", gotUnknown)
		}
	})

	t.Run("2 createThread idempotent; empty head; missing thread errors", func(t *testing.T) {
		ref := freshConfRef()
		if err := es.CreateThread(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if err := es.CreateThread(ctx, ref); err != nil {
			t.Fatal(err)
		}
		h, err := es.Head(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		assertDefaultHotHead(t, h, 0, 0, 0)

		evs, err := es.Read(ctx, ref, contracts.EventQuery{})
		if err != nil || len(evs) != 0 {
			t.Fatalf("expected empty read, got %v err=%v", evs, err)
		}
		missing := freshConfRef()
		mh, err := es.Head(ctx, missing)
		if err != nil || mh != nil {
			t.Fatalf("expected nil head for missing thread, got %+v err=%v", mh, err)
		}
		mevs, err := es.Read(ctx, missing, contracts.EventQuery{})
		if err != nil || len(mevs) != 0 {
			t.Fatalf("expected empty read for missing thread, got %v err=%v", mevs, err)
		}
		err = es.Write(ctx, freshConfRef(), func(tx *EventTx) error {
			_, err := tx.Append(ctx, []contracts.NewEvent{{Type: "user.interrupt", Body: contracts.RawJSON(`{}`)}})
			return err
		})
		var tnf *ThreadNotFoundError
		if !errors.As(err, &tnf) {
			t.Fatalf("expected ThreadNotFoundError, got %v", err)
		}
	})

	t.Run("3 append assigns contiguous per-thread seq and advances head pointers", func(t *testing.T) {
		ref := freshConfRef()
		if err := es.CreateThread(ctx, ref); err != nil {
			t.Fatal(err)
		}
		other := contracts.ThreadRef{SessionID: ref.SessionID, ThreadID: "sub"}
		if err := es.CreateThread(ctx, other); err != nil {
			t.Fatal(err)
		}

		var written []contracts.StoredEvent
		err := es.Write(ctx, ref, func(tx *EventTx) error {
			var err error
			written, err = tx.Append(ctx, []contracts.NewEvent{
				{Type: "user.message", Body: contracts.RawJSON(`{"content":[]}`)},
				{Type: "agent.message", Affects: "context", Body: contracts.RawJSON(`{"record":{}}`)},
				{Type: "agent.thread_context_compacted", Affects: "base", Body: contracts.RawJSON(`{"context":[]}`)},
				{Type: "session.status_idle", Body: contracts.RawJSON(`{"stop_reason":{"type":"end_turn"}}`)},
			})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(seqsOf(written), []int64{1, 2, 3, 4}) {
			t.Fatalf("unexpected seqs %v", seqsOf(written))
		}
		h, _ := es.Head(ctx, ref)
		assertDefaultHotHead(t, h, 4, 3, 3)

		if err := es.Write(ctx, other, func(tx *EventTx) error {
			_, err := tx.Append(ctx, []contracts.NewEvent{{Type: "user.interrupt", Body: contracts.RawJSON(`{}`)}})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		otherEvs, _ := es.Read(ctx, other, contracts.EventQuery{})
		if !reflect.DeepEqual(seqsOf(otherEvs), []int64{1}) {
			t.Fatalf("expected other seq [1], got %v", seqsOf(otherEvs))
		}

		if err := es.Write(ctx, ref, func(tx *EventTx) error {
			cur := tx.Current()
			assertDefaultHotHead(t, &cur, 4, 3, 3)
			if _, err := tx.Append(ctx, []contracts.NewEvent{
				{Type: "agent.tool_result", Affects: "context", Body: contracts.RawJSON(`{"record":{}}`)},
			}); err != nil {
				return err
			}
			after := tx.Current()
			assertDefaultHotHead(t, &after, 5, 5, 3)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		h2, _ := es.Head(ctx, ref)
		assertDefaultHotHead(t, h2, 5, 5, 3)
	})

	t.Run("4 concurrent writers serialize cleanly and keep tx pairs together", func(t *testing.T) {
		ref := freshConfRef()
		if err := es.CreateThread(ctx, ref); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		errs := make(chan error, 20)
		for i := range 20 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				errs <- es.Write(ctx, ref, func(tx *EventTx) error {
					if _, err := tx.Append(ctx, []contracts.NewEvent{
						{Type: "user.message", Body: contracts.RawJSON(fmt.Sprintf(`{"content":[{"type":"text","text":"%d"}]}`, idx))},
					}); err != nil {
						return err
					}
					_, err := tx.Append(ctx, []contracts.NewEvent{{Type: "user.interrupt", Body: contracts.RawJSON(`{}`)}})
					return err
				})
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		evs, err := es.Read(ctx, ref, contracts.EventQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) != 40 {
			t.Fatalf("expected 40 events, got %d", len(evs))
		}
		for i := range 40 {
			if evs[i].Seq != int64(i+1) {
				t.Fatalf("gap at index %d: seq=%d", i, evs[i].Seq)
			}
		}
		for i := 0; i < 40; i += 2 {
			if evs[i].Type != "user.message" || evs[i+1].Type != "user.interrupt" {
				t.Fatalf("pair interleaved at %d: %s, %s", i, evs[i].Type, evs[i+1].Type)
			}
		}
	})

	t.Run("5 createdAt never decreases and comes from store clock", func(t *testing.T) {
		ref := freshConfRef()
		if err := es.CreateThread(ctx, ref); err != nil {
			t.Fatal(err)
		}
		for range 5 {
			if err := es.Write(ctx, ref, func(tx *EventTx) error {
				_, err := tx.Append(ctx, []contracts.NewEvent{{Type: "user.interrupt", Body: contracts.RawJSON(`{}`)}})
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		evs, _ := es.Read(ctx, ref, contracts.EventQuery{})
		for i := 1; i < len(evs); i++ {
			if evs[i].CreatedAt < evs[i-1].CreatedAt {
				t.Fatalf("createdAt decreased at %d: %d < %d", i, evs[i].CreatedAt, evs[i-1].CreatedAt)
			}
		}
		nowMs, err := es.Now(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(float64(nowMs-evs[len(evs)-1].CreatedAt)) >= 60_000 {
			t.Fatalf("createdAt %d too far from store clock %d", evs[len(evs)-1].CreatedAt, nowMs)
		}
	})

	t.Run("6 rollback on error and unique session-scoped dedupe key", func(t *testing.T) {
		ref := freshConfRef()
		if err := es.CreateThread(ctx, ref); err != nil {
			t.Fatal(err)
		}
		boom := errors.New("boom")
		err := es.Write(ctx, ref, func(tx *EventTx) error {
			if _, err := tx.Append(ctx, []contracts.NewEvent{{Type: "user.interrupt", Body: contracts.RawJSON(`{}`)}}); err != nil {
				return err
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("expected boom, got %v", err)
		}
		h, _ := es.Head(ctx, ref)
		assertDefaultHotHead(t, h, 0, 0, 0)

		if err := es.Write(ctx, ref, func(tx *EventTx) error {
			_, err := tx.Append(ctx, []contracts.NewEvent{{Type: "user.tool_result", DedupeKey: "res:a", Body: contracts.RawJSON(`{}`)}})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		err = es.Write(ctx, ref, func(tx *EventTx) error {
			_, err := tx.Append(ctx, []contracts.NewEvent{
				{Type: "user.interrupt", Body: contracts.RawJSON(`{}`)},
				{Type: "user.tool_result", DedupeKey: "res:a", Body: contracts.RawJSON(`{}`)},
			})
			return err
		})
		var dup *DuplicateEventError
		if !errors.As(err, &dup) {
			t.Fatalf("expected DuplicateEventError, got %v", err)
		}
		evs, _ := es.Read(ctx, ref, contracts.EventQuery{})
		if len(evs) != 1 || evs[0].Type != "user.tool_result" {
			t.Fatalf("failed batch leaked rows: %+v", evs)
		}

		// Session-wide uniqueness across threads; separate sessions isolated.
		otherThread := contracts.ThreadRef{SessionID: ref.SessionID, ThreadID: "sub"}
		if err := es.CreateThread(ctx, otherThread); err != nil {
			t.Fatal(err)
		}
		err = es.Write(ctx, otherThread, func(tx *EventTx) error {
			_, err := tx.Append(ctx, []contracts.NewEvent{{Type: "user.tool_result", DedupeKey: "res:a", Body: contracts.RawJSON(`{}`)}})
			return err
		})
		if !errors.As(err, &dup) {
			t.Fatalf("expected cross-thread DuplicateEventError, got %v", err)
		}

		elsewhere := freshConfRef()
		if err := es.CreateThread(ctx, elsewhere); err != nil {
			t.Fatal(err)
		}
		if err := es.Write(ctx, elsewhere, func(tx *EventTx) error {
			_, err := tx.Append(ctx, []contracts.NewEvent{{Type: "user.tool_result", DedupeKey: "res:a", Body: contracts.RawJSON(`{}`)}})
			return err
		}); err != nil {
			t.Fatal(err)
		}

		found, err := es.ByDedupe(ctx, ref.SessionID, "res:a")
		if err != nil || found == nil || found.Seq != 1 {
			t.Fatalf("unexpected byDedupe: %+v err=%v", found, err)
		}
		missing, err := es.ByDedupe(ctx, ref.SessionID, "res:b")
		if err != nil || missing != nil {
			t.Fatalf("expected nil for missing dedupe, got %+v err=%v", missing, err)
		}
		// Null dedupe_key rows do not collide.
		if err := es.Write(ctx, ref, func(tx *EventTx) error {
			_, err := tx.Append(ctx, []contracts.NewEvent{
				{Type: "user.interrupt", Body: contracts.RawJSON(`{}`)},
				{Type: "user.interrupt", Body: contracts.RawJSON(`{}`)},
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("7 tx.Lock joins another thread atomically and returns same handle", func(t *testing.T) {
		first := freshConfRef()
		if err := es.CreateThread(ctx, first); err != nil {
			t.Fatal(err)
		}
		second := contracts.ThreadRef{SessionID: first.SessionID, ThreadID: first.ThreadID + "_other"}
		if err := es.CreateThread(ctx, second); err != nil {
			t.Fatal(err)
		}
		if err := es.Write(ctx, first, func(tx *EventTx) error {
			if _, err := tx.Append(ctx, []contracts.NewEvent{{Type: "user.interrupt", Body: contracts.RawJSON(`{}`)}}); err != nil {
				return err
			}
			other, err := tx.Lock(second)
			if err != nil {
				return err
			}
			if other.Ref() != second {
				t.Fatalf("wrong ref: %+v", other.Ref())
			}
			otherAgain, err := tx.Lock(second)
			if err != nil || otherAgain != other {
				t.Fatalf("expected identical handle on second Lock")
			}
			if _, err := other.Append(ctx, []contracts.NewEvent{
				{Type: "user.message", Body: contracts.RawJSON(`{}`)},
				{Type: "user.message", Body: contracts.RawJSON(`{}`)},
			}); err != nil {
				return err
			}
			if other.Current().LastSeq != 2 || tx.Current().LastSeq != 1 {
				t.Fatalf("unexpected seqs other=%d first=%d", other.Current().LastSeq, tx.Current().LastSeq)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		h2, _ := es.Head(ctx, second)
		if h2.LastSeq != 2 {
			t.Fatalf("expected second lastSeq=2, got %d", h2.LastSeq)
		}

		boom := errors.New("boom")
		err := es.Write(ctx, first, func(tx *EventTx) error {
			if _, err := tx.Append(ctx, []contracts.NewEvent{{Type: "user.interrupt", Body: contracts.RawJSON(`{}`)}}); err != nil {
				return err
			}
			other, err := tx.Lock(second)
			if err != nil {
				return err
			}
			if _, err := other.Append(ctx, []contracts.NewEvent{{Type: "user.message", Body: contracts.RawJSON(`{}`)}}); err != nil {
				return err
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("expected boom, got %v", err)
		}
		h1After, _ := es.Head(ctx, first)
		h2After, _ := es.Head(ctx, second)
		if h1After.LastSeq != 1 || h2After.LastSeq != 2 {
			t.Fatalf("rollback failed: first=%d second=%d", h1After.LastSeq, h2After.LastSeq)
		}
		err = es.Write(ctx, first, func(tx *EventTx) error {
			_, err := tx.Lock(contracts.ThreadRef{SessionID: first.SessionID, ThreadID: "nope"})
			return err
		})
		var tnf *ThreadNotFoundError
		if !errors.As(err, &tnf) {
			t.Fatalf("expected ThreadNotFoundError, got %v", err)
		}
	})

	t.Run("8 setHead updates hot columns atomically and rolls back on error", func(t *testing.T) {
		ref := freshConfRef()
		if err := es.CreateThread(ctx, ref); err != nil {
			t.Fatal(err)
		}
		running := contracts.ThreadStatusRunning
		wake := int64(1234)
		settled := int64(1)
		sp := 2
		if err := es.Write(ctx, ref, func(tx *EventTx) error {
			if err := tx.SetHead(ctx, HeadPatch{Status: &running, WakeAtSet: true, WakeAt: &wake}); err != nil {
				return err
			}
			cur := tx.Current()
			if cur.Status != contracts.ThreadStatusRunning || cur.WakeAt == nil || *cur.WakeAt != 1234 {
				t.Fatalf("patch not reflected in Current: %+v", cur)
			}
			if _, err := tx.Append(ctx, []contracts.NewEvent{{Type: "session.status_running", Body: contracts.RawJSON(`{}`)}}); err != nil {
				return err
			}
			return tx.SetHead(ctx, HeadPatch{SettledSeq: &settled, SandboxPending: &sp})
		}); err != nil {
			t.Fatal(err)
		}
		h, _ := es.Head(ctx, ref)
		if h.LastSeq != 1 || h.SettledSeq != 1 || h.Status != contracts.ThreadStatusRunning || h.WakeAt == nil || *h.WakeAt != 1234 || h.SandboxPending != 2 {
			t.Fatalf("unexpected committed head: %+v", h)
		}
		if err := es.Write(ctx, ref, func(tx *EventTx) error {
			return tx.SetHead(ctx, HeadPatch{WakeAtSet: true, WakeAt: nil})
		}); err != nil {
			t.Fatal(err)
		}
		hNil, _ := es.Head(ctx, ref)
		if hNil.WakeAt != nil {
			t.Fatalf("expected wakeAt nil, got %v", *hNil.WakeAt)
		}
		idle := contracts.ThreadStatusIdle
		zero := 0
		boom := errors.New("boom")
		err := es.Write(ctx, ref, func(tx *EventTx) error {
			if err := tx.SetHead(ctx, HeadPatch{Status: &idle, SandboxPending: &zero}); err != nil {
				return err
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("expected boom, got %v", err)
		}
		hRoll, _ := es.Head(ctx, ref)
		if hRoll.Status != contracts.ThreadStatusRunning || hRoll.SandboxPending != 2 {
			t.Fatalf("setHead rollback failed: %+v", hRoll)
		}
	})

	t.Run("9 reads by primary key after/before/types/order/limit and point reads", func(t *testing.T) {
		ref := freshConfRef()
		if err := es.CreateThread(ctx, ref); err != nil {
			t.Fatal(err)
		}
		batch := make([]contracts.NewEvent, 10)
		for i := range 10 {
			typ := "user.interrupt"
			if i%3 == 0 {
				typ = "session.status_running"
			}
			batch[i] = contracts.NewEvent{Type: typ, Body: contracts.RawJSON(fmt.Sprintf(`{"index":%d}`, i))}
		}
		if err := es.Write(ctx, ref, func(tx *EventTx) error {
			_, err := tx.Append(ctx, batch)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		r1, _ := es.Read(ctx, ref, contracts.EventQuery{AfterSeq: 7})
		if !reflect.DeepEqual(seqsOf(r1), []int64{8, 9, 10}) {
			t.Fatalf("after: %v", seqsOf(r1))
		}
		r2, _ := es.Read(ctx, ref, contracts.EventQuery{BeforeSeq: 3})
		if !reflect.DeepEqual(seqsOf(r2), []int64{1, 2}) {
			t.Fatalf("before: %v", seqsOf(r2))
		}
		lim3 := 3
		r3, _ := es.Read(ctx, ref, contracts.EventQuery{Order: "desc", Limit: &lim3})
		if !reflect.DeepEqual(seqsOf(r3), []int64{10, 9, 8}) {
			t.Fatalf("desc: %v", seqsOf(r3))
		}
		lim1 := 1
		r4, _ := es.Read(ctx, ref, contracts.EventQuery{
			Types:     []string{"session.status_running"},
			BeforeSeq: 8,
			Order:     "desc",
			Limit:     &lim1,
		})
		if !reflect.DeepEqual(seqsOf(r4), []int64{7}) {
			t.Fatalf("last running before 8: %v", seqsOf(r4))
		}
		rEmpty, _ := es.Read(ctx, ref, contracts.EventQuery{Types: []string{}})
		if len(rEmpty) != 0 {
			t.Fatalf("empty types expected [], got %v", rEmpty)
		}
		rPts, _ := es.ReadSeqs(ctx, ref, []int64{9, 2, 42})
		if !reflect.DeepEqual(seqsOf(rPts), []int64{2, 9}) {
			t.Fatalf("point reads: %v", seqsOf(rPts))
		}
	})

	t.Run("10 bodies round-trip byte for byte (key order, unicode, nesting, large)", func(t *testing.T) {
		ref := freshConfRef()
		if err := es.CreateThread(ctx, ref); err != nil {
			t.Fatal(err)
		}
		big := strings.Repeat("x", 200_000)
		raw := []byte(fmt.Sprintf(`{"z":1,"a":{"y":[3,2,1],"b":null,"nested":{"😀":"é\u0000x","quote":"\"\\"}},"big":%q,"float":1.5,"neg":-0.25}`, big))
		if err := es.Write(ctx, ref, func(tx *EventTx) error {
			_, err := tx.Append(ctx, []contracts.NewEvent{{Type: "agent.message", Body: contracts.RawJSON(raw)}})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		evs, err := es.Read(ctx, ref, contracts.EventQuery{})
		if err != nil {
			t.Fatal(err)
		}
		if len(evs) != 1 || !bytes.Equal(evs[0].Body, raw) {
			t.Fatalf("body mismatch: len got=%d want=%d equal=%v", len(evs[0].Body), len(raw), bytes.Equal(evs[0].Body, raw))
		}
	})
}
