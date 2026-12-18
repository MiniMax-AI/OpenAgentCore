package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// childWorld is a session whose main thread started one child thread with a task, and then went
// idle: the state a parent is in while its background task runs.
type childWorld struct {
	ctx      context.Context
	es       *EventStore
	sl       *MySQLSessionLog
	rq       *MySQLRunQueue
	sessions *SessionMetadataStore
	segs     *UsageSegmentStore
	group    string
	main     contracts.ThreadRef
	child    contracts.ThreadRef
}

func newChildWorld(t *testing.T, maxAttempts int) *childWorld {
	t.Helper()
	ctx, es, sl, _, _, _, _, sessions, segs, grp, agentID, envID := setupMultiagentStoreDeps(t)
	rq := NewRunQueue(sessions.db, es, NewLocalDoorbell(), RunQueueOptions{MaxAttempts: maxAttempts})
	s, err := sessions.CreateSession(ctx, CreateSessionInput{GroupID: grp, AgentRef: contracts.AgentRef{ID: agentID}, EnvironmentID: envID})
	if err != nil {
		t.Fatal(err)
	}
	w := &childWorld{ctx: ctx, es: es, sl: sl, rq: rq, sessions: sessions, segs: segs, group: grp,
		main:  contracts.ThreadRef{SessionID: s.SessionID, ThreadID: contracts.MainThreadID},
		child: contracts.ThreadRef{SessionID: s.SessionID, ThreadID: "sthr_toolu_1"}}
	claim, err := rq.ClaimThread(ctx, w.main, "owner", 30_000)
	if err != nil || claim == nil {
		t.Fatalf("claim main: %+v %v", claim, err)
	}
	own := contracts.Ownership{Kind: contracts.OwnershipThread, Generation: claim.Epoch}
	w.post(t, w.main, "session.status_running", `{}`)
	if err := sl.CreateThreadFenced(ctx, w.main, own, w.child); err != nil {
		t.Fatal(err)
	}
	if _, err := sl.PostEventFenced(ctx, w.main, own, w.child, contracts.NewEvent{
		Type: "session.thread_created", DedupeKey: contracts.DedupeThreadCreated(w.child.ThreadID),
		Body: contracts.RawJSON(`{"session_thread_id":"sthr_toolu_1","parent_thread_id":"main","agent_name":"helper","foreground":false,"tool_use_id":"toolu_1"}`),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := sl.PostEventFenced(ctx, w.main, own, w.child, contracts.NewEvent{
		Type: "agent.thread_message_received", DedupeKey: contracts.DedupeThreadMessage("toolu_1"),
		Body: contracts.RawJSON(`{"task_id":"toolu_1","tool_use_id":"toolu_1","delivery":"message","content":[{"type":"text","text":"work"}]}`),
	}); err != nil {
		t.Fatal(err)
	}
	w.post(t, w.main, "session.status_idle", `{"stop_reason":{"type":"end_turn"}}`)
	if err := rq.Release(ctx, w.main, claim.Epoch, contracts.RunReleaseOptions{ResetAttempts: true}); err != nil {
		t.Fatal(err)
	}
	if h := w.head(t, w.main); h.WakeAt != nil {
		t.Fatalf("main is woken before its child ends: %+v", h)
	}
	return w
}

func (w *childWorld) post(t *testing.T, ref contracts.ThreadRef, typ, body string) {
	t.Helper()
	if _, err := w.sl.PostEvent(w.ctx, ref, contracts.NewEvent{Type: typ, Body: contracts.RawJSON(body)}); err != nil {
		t.Fatalf("post %s on %s: %v", typ, ref.ThreadID, err)
	}
}

func (w *childWorld) head(t *testing.T, ref contracts.ThreadRef) contracts.ThreadHead {
	t.Helper()
	h, err := w.es.Head(w.ctx, ref)
	if err != nil || h == nil {
		t.Fatalf("head %s: %v", ref.ThreadID, err)
	}
	return *h
}

// claimChild takes the child's run lease, as a runner does when its input wakes it.
func (w *childWorld) claimChild(t *testing.T) *contracts.RunClaim {
	t.Helper()
	claim, err := w.rq.Claim(w.ctx, "runner", 30_000, 3)
	if err != nil || claim == nil || claim.ThreadID != w.child.ThreadID {
		t.Fatalf("claim child: %+v %v", claim, err)
	}
	return claim
}

// The end of a child's turn, whichever way it ends, makes its idle parent claimable, and nothing
// is written to the parent for it: the parent's own run reads the end.
func TestChildEndWakesParent(t *testing.T) {
	ends := map[string]func(t *testing.T, w *childWorld){
		"the child's turn ends": func(t *testing.T, w *childWorld) {
			w.claimChild(t)
			w.post(t, w.child, "session.status_running", `{}`)
			w.post(t, w.child, "session.status_idle", `{"stop_reason":{"type":"end_turn"}}`)
		},
		"the child is interrupted": func(t *testing.T, w *childWorld) {
			w.claimChild(t)
			w.post(t, w.child, "session.status_running", `{}`)
			w.post(t, w.child, "user.interrupt", `{}`)
			w.post(t, w.child, "session.status_idle", `{"stop_reason":{"type":"interrupted"}}`)
		},
		"the child's runs are exhausted": func(t *testing.T, w *childWorld) {
			claim := w.claimChild(t)
			w.post(t, w.child, "session.status_running", `{}`)
			if err := w.rq.Release(w.ctx, w.child, claim.Epoch, contracts.RunReleaseOptions{LastError: "boom"}); err != nil {
				t.Fatal(err)
			}
		},
		"the child's driver cannot start": func(t *testing.T, w *childWorld) {
			claim := w.claimChild(t)
			if err := w.rq.Release(w.ctx, w.child, claim.Epoch, contracts.RunReleaseOptions{LastError: "no driver", Stop: true}); err != nil {
				t.Fatal(err)
			}
		},
		"the child is archived while it waits on a confirmation": func(t *testing.T, w *childWorld) {
			claim := w.claimChild(t)
			w.post(t, w.child, "session.status_running", `{}`)
			w.post(t, w.child, "session.status_idle", `{"stop_reason":{"type":"requires_action","event_ids":["toolu_ask"]}}`)
			if err := w.rq.Release(w.ctx, w.child, claim.Epoch, contracts.RunReleaseOptions{ResetAttempts: true}); err != nil {
				t.Fatal(err)
			}
			if h := w.head(t, w.main); h.WakeAt != nil {
				t.Fatalf("a child waiting on a confirmation has not ended its turn, yet main is woken")
			}
			if _, err := w.sessions.ArchiveSessionThread(w.ctx, w.group, w.child.SessionID, w.child.ThreadID, w.segs); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, end := range ends {
		t.Run(name, func(t *testing.T) {
			w := newChildWorld(t, 1)
			end(t, w)
			h := w.head(t, w.main)
			if h.Status != contracts.ThreadStatusIdle || h.WakeAt == nil {
				t.Fatalf("main after its child's end: %+v", h)
			}
			if rebuilt, err := RebuildHead(w.ctx, w.es, w.main); err != nil || rebuilt.WakeAt == nil || *rebuilt.WakeAt != *h.WakeAt {
				t.Fatalf("RebuildHead(main) = %+v %v, live wake %d", rebuilt, err, *h.WakeAt)
			}
			for _, key := range []string{contracts.DedupeToolResult("toolu_1"), "trpt:toolu_1"} {
				if ev, err := w.es.ByDedupe(w.ctx, w.main.SessionID, key); err != nil || ev != nil {
					t.Fatalf("the child's end was pushed to main as %s: %v %v", key, ev, err)
				}
			}
			// A parent that closes without recording the end stays woken.
			w.post(t, w.main, "session.status_running", `{}`)
			w.post(t, w.main, "session.status_idle", `{"stop_reason":{"type":"end_turn"}}`)
			if h := w.head(t, w.main); h.WakeAt == nil {
				t.Fatalf("main closed with its child's end unrecorded and is not woken: %+v", h)
			}
		})
	}
}

// Archiving the session ends an open turn of each child too.
func TestSessionArchiveEndsChildTurns(t *testing.T) {
	w := newChildWorld(t, 3)
	w.claimChild(t)
	w.post(t, w.child, "session.status_running", `{}`)
	if _, err := w.sessions.ArchiveSession(w.ctx, w.group, w.main.SessionID); err != nil {
		t.Fatal(err)
	}
	all, err := ChildCompletions(w.ctx, w.es, w.main)
	if err != nil || len(all) != 1 || all[0].TaskID != "toolu_1" || all[0].Recorded {
		t.Fatalf("completions after the session's archive: %+v %v", all, err)
	}
}

// The parent records an end once, under its key; then it is no longer woken for it. A closing idle
// a driver re-asserts with no turn open ends nothing.
func TestChildCompletionsAreRecordedOnce(t *testing.T) {
	w := newChildWorld(t, 3)
	w.claimChild(t)
	w.post(t, w.child, "session.status_running", `{}`)
	w.post(t, w.child, "session.status_idle", `{"stop_reason":{"type":"end_turn"}}`)
	w.post(t, w.child, "session.status_idle", `{"stop_reason":{"type":"end_turn"}}`)
	all, err := ChildCompletions(w.ctx, w.es, w.main)
	if err != nil || len(all) != 1 {
		t.Fatalf("completions: %+v %v", all, err)
	}
	c := all[0]
	if c.ThreadID != w.child.ThreadID || c.TaskID != "toolu_1" || c.ToolUseID != "toolu_1" || c.AgentName != "helper" || c.Foreground ||
		c.DedupeKey != contracts.DedupeThreadDone(w.child.ThreadID, c.EventID) || !strings.Contains(string(c.StopReason), "end_turn") {
		t.Fatalf("completion %+v", c)
	}
	claim, err := w.rq.Claim(w.ctx, "runner", 30_000, 3)
	if err != nil || claim == nil || claim.ThreadID != contracts.MainThreadID {
		t.Fatalf("main is not claimable for its child's end: %+v %v", claim, err)
	}
	w.post(t, w.main, "session.status_running", `{}`)
	if _, err := w.sl.PostEvent(w.ctx, w.main, contracts.NewEvent{Type: "agent.thread_message_received", DedupeKey: c.DedupeKey,
		Body: contracts.RawJSON(`{"from_session_thread_id":"sthr_toolu_1","task_id":"toolu_1","delivery":"tool_result","content":[]}`)}); err != nil {
		t.Fatal(err)
	}
	w.post(t, w.main, "session.status_idle", `{"stop_reason":{"type":"end_turn"}}`)
	if h := w.head(t, w.main); h.WakeAt != nil {
		t.Fatalf("main is woken for an end it recorded: %+v", h)
	}
	if all, _ := ChildCompletions(w.ctx, w.es, w.main); len(all) != 1 || !all[0].Recorded {
		t.Fatalf("completions after the record: %+v", all)
	}
}

// A message from another thread that came during a turn and was not taken runs the thread again
// when the turn closes, as a user message does.
func TestUntakenThreadMessageRunsTheThreadAgain(t *testing.T) {
	w := newChildWorld(t, 3)
	w.claimChild(t)
	w.post(t, w.child, "session.status_running", `{}`)
	// The turn takes its first input.
	in, _ := w.es.ByDedupe(w.ctx, w.child.SessionID, contracts.DedupeThreadMessage("toolu_1"))
	if _, err := w.sl.PostEvent(w.ctx, w.child, contracts.NewEvent{Type: "agent.thread_message_received", Affects: "context",
		DedupeKey: contracts.DedupeInputUse(w.child.ThreadID, EventIDOf(in.Seq)),
		Body: contracts.RawJSON(fmt.Sprintf(`{"input_event_id":%q,"record":{"message_id":"msg-user-v1-%d","turn_id":"t1","message":{"role":"user","content":[{"type":"text","text":"work"}],"timestamp":1}}}`, EventIDOf(in.Seq), in.Seq))}); err != nil {
		t.Fatal(err)
	}
	if _, err := w.sl.PostEvent(w.ctx, w.child, contracts.NewEvent{Type: "agent.thread_message_received", DedupeKey: contracts.DedupeThreadMessage("toolu_2"),
		Body: contracts.RawJSON(`{"task_id":"toolu_1","tool_use_id":"toolu_2","delivery":"message","content":[{"type":"text","text":"more"}]}`)}); err != nil {
		t.Fatal(err)
	}
	w.post(t, w.child, "session.status_idle", `{"stop_reason":{"type":"end_turn"}}`)
	if h := w.head(t, w.child); h.WakeAt == nil {
		t.Fatalf("the child closed with a message untaken and is not woken: %+v", h)
	}
}

func TestStartChildThread(t *testing.T) {
	ctx, es, sl, _, _, _, _, sessions, _, grp, agentID, envID := setupMultiagentStoreDeps(t)
	rq := NewRunQueue(sessions.db, es, NewLocalDoorbell(), RunQueueOptions{})
	s, err := sessions.CreateSession(ctx, CreateSessionInput{GroupID: grp, AgentRef: contracts.AgentRef{ID: agentID}, EnvironmentID: envID})
	if err != nil {
		t.Fatal(err)
	}
	m := contracts.ThreadRef{SessionID: s.SessionID, ThreadID: contracts.MainThreadID}
	claim, err := rq.ClaimThread(ctx, m, "owner", 30_000)
	if err != nil {
		t.Fatal(err)
	}
	own := contracts.Ownership{Kind: contracts.OwnershipThread, Generation: claim.Epoch}
	input := func(id string) contracts.NewEvent {
		return contracts.NewEvent{Type: "agent.thread_message_received", DedupeKey: contracts.DedupeThreadMessage(id),
			Body: contracts.RawJSON(fmt.Sprintf(`{"task_id":%q,"delivery":"message","content":[{"type":"text","text":"go"}]}`, id))}
	}
	request := contracts.NewEvent{Type: "agent.tool_use", DedupeKey: contracts.DedupeToolUse("tu_0"), ToolUseID: "tu_0",
		Body: contracts.RawJSON(`{"tool_use_id":"tu_0","name":"task","input":{},"evaluated_permission":"allow"}`)}
	started, err := sl.StartChildThreadFenced(ctx, m, own, "sthr_tu_0", contracts.RawJSON(`{"tool_use_id":"tu_0","agent_name":"helper","agent":{"name":"helper","model":{"id":"m2"}}}`), input("tu_0"), &request)
	if err != nil || !started {
		t.Fatalf("start: %v %v", started, err)
	}
	child := contracts.ThreadRef{SessionID: s.SessionID, ThreadID: "sthr_tu_0"}
	evs, _ := es.Read(ctx, child, contracts.EventQuery{})
	if len(evs) != 2 || evs[0].Type != "session.thread_created" || !strings.Contains(string(evs[0].Body), `"parent_thread_id":"main"`) ||
		!strings.Contains(string(evs[0].Body), `"session_thread_id":"sthr_tu_0"`) || evs[1].DedupeKey != "tmsg:tu_0" {
		t.Fatalf("the child's events: %+v", evs)
	}
	if req, _ := es.ByDedupe(ctx, s.SessionID, "req:tu_0"); req == nil || req.ThreadID != contracts.MainThreadID {
		t.Fatalf("the call's request: %+v", req)
	}
	if h, _ := es.Head(ctx, child); h == nil || h.WakeAt == nil {
		t.Fatalf("the child is not claimable for its first input: %+v", h)
	}
	if agent, err := ThreadAgent(ctx, es, child); err != nil || !strings.Contains(string(agent), `"m2"`) {
		t.Fatalf("ThreadAgent: %s %v", agent, err)
	}
	// Again, as after a crash: nothing new.
	if started, err := sl.StartChildThreadFenced(ctx, m, own, "sthr_tu_0", contracts.RawJSON(`{}`), input("tu_0"), nil); err != nil || started {
		t.Fatalf("a repeat started a thread: %v %v", started, err)
	}
	if again, _ := es.Read(ctx, child, contracts.EventQuery{}); len(again) != 2 {
		t.Fatalf("a repeat wrote events: %+v", again)
	}
	// A stale holder starts nothing.
	stale := contracts.Ownership{Kind: contracts.OwnershipThread, Generation: claim.Epoch + 1}
	var lost *OwnershipLostError
	if _, err := sl.StartChildThreadFenced(ctx, m, stale, "sthr_tu_x", contracts.RawJSON(`{}`), input("tu_x"), nil); !errors.As(err, &lost) {
		t.Fatalf("a stale holder: %v", err)
	}
	if h, _ := es.Head(ctx, contracts.ThreadRef{SessionID: s.SessionID, ThreadID: "sthr_tu_x"}); h != nil {
		t.Fatalf("a stale holder left a thread: %+v", h)
	}
	// A child does not start threads.
	if _, err := sl.StartChildThreadFenced(ctx, child, own, "sthr_tu_y", contracts.RawJSON(`{}`), input("tu_y"), nil); err == nil {
		t.Fatal("a child started a thread")
	}
	// A session has at most contracts.MaxChildThreads children.
	for i := 1; i < contracts.MaxChildThreads; i++ {
		id := fmt.Sprintf("tu_%d", i)
		if _, err := sl.StartChildThreadFenced(ctx, m, own, "sthr_"+id, contracts.RawJSON(`{}`), input(id), nil); err != nil {
			t.Fatalf("child %d: %v", i, err)
		}
	}
	var limit *ThreadLimitError
	if _, err := sl.StartChildThreadFenced(ctx, m, own, "sthr_tu_over", contracts.RawJSON(`{}`), input("tu_over"), nil); !errors.As(err, &limit) {
		t.Fatalf("the child over the limit: %v", err)
	}
	if rpc := EncodeJSONRPCError(&ThreadLimitError{Limit: 25}); !strings.Contains(string(rpc.Data), `"ThreadLimitError"`) {
		t.Fatalf("encoded: %s", rpc.Data)
	}
}

// A parent the store stops (its runs exhausted, its budget reached) with a child's end unrecorded
// is not claimable again for that end, or it would be claimed only to be stopped again; a later
// end of a child wakes it once.
func TestStoppedParentIsNotWokenAgain(t *testing.T) {
	stops := map[string]func(t *testing.T, w *childWorld, claim *contracts.RunClaim){
		"its runs are exhausted": func(t *testing.T, w *childWorld, claim *contracts.RunClaim) {
			if err := w.rq.Release(w.ctx, w.main, claim.Epoch, contracts.RunReleaseOptions{LastError: "no driver", Stop: true}); err != nil {
				t.Fatal(err)
			}
		},
		"its budget is reached": func(t *testing.T, w *childWorld, claim *contracts.RunClaim) {
			if _, err := w.sl.SettleBudgetReached(w.ctx, w.main, contracts.Ownership{Kind: contracts.OwnershipThread, Generation: claim.Epoch}); err != nil {
				t.Fatal(err)
			}
			if err := w.rq.Release(w.ctx, w.main, claim.Epoch, contracts.RunReleaseOptions{ResetAttempts: true}); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, stop := range stops {
		t.Run(name, func(t *testing.T) {
			w := newChildWorld(t, 3)
			w.claimChild(t)
			w.post(t, w.child, "session.status_running", `{}`)
			w.post(t, w.child, "session.status_idle", `{"stop_reason":{"type":"end_turn"}}`)
			claim, err := w.rq.ClaimThread(w.ctx, w.main, "runner", 30_000)
			if err != nil || claim == nil {
				t.Fatalf("claim main: %v", err)
			}
			stop(t, w, claim)
			h := w.head(t, w.main)
			if h.WakeAt != nil {
				t.Fatalf("a stopped parent is claimable again: %+v", h)
			}
			if rebuilt, err := RebuildHead(w.ctx, w.es, w.main); err != nil || rebuilt.WakeAt != nil {
				t.Fatalf("RebuildHead(main) = %+v %v", rebuilt, err)
			}
			w.post(t, w.child, "session.status_running", `{}`)
			w.post(t, w.child, "session.status_idle", `{"stop_reason":{"type":"end_turn"}}`)
			h = w.head(t, w.main)
			if h.WakeAt == nil {
				t.Fatalf("a child's later end did not wake its stopped parent: %+v", h)
			}
			if rebuilt, err := RebuildHead(w.ctx, w.es, w.main); err != nil || rebuilt.WakeAt == nil || *rebuilt.WakeAt != *h.WakeAt {
				t.Fatalf("RebuildHead(main) = %+v %v, live %d", rebuilt, err, *h.WakeAt)
			}
		})
	}
}
