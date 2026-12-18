package store

import (
	"context"
	"errors"
	"time"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

func setupMultiagentStoreDeps(t *testing.T) (
	ctx context.Context,
	es *EventStore,
	sl *MySQLSessionLog,
	rq *MySQLRunQueue,
	agents *MySQLAgentRegistry,
	envs *EnvironmentStore,
	files *FileStore,
	sessions *SessionMetadataStore,
	segs *UsageSegmentStore,
	groupID string,
	agentID string,
	envID string,
) {
	t.Helper()
	ctx = context.Background()
	db, _ := openScratchMySQL(t)
	t.Cleanup(func() { _ = db.Close() })

	bell := NewLocalDoorbell()
	es = NewEventStore(db, nil)
	sl = NewSessionLog(es, SessionLogOptions{Doorbell: bell})
	rq = NewRunQueue(db, es, bell, RunQueueOptions{})
	agents = NewAgentRegistry(db, nil)
	envs = NewEnvironmentStore(db, nil)
	var ferr error
	files, ferr = NewFileStore(db, t.TempDir(), nil)
	if ferr != nil {
		t.Fatalf("NewFileStore: %v", ferr)
	}
	sessions = NewSessionMetadataStore(db, es, agents, envs, bell, nil)
	sessions.SetHarnessResolver(testHarness)
	segs = NewUsageSegmentStore(db)
	groupID = "grp_g6_" + newRandomID("t")

	subID := "sub_" + newRandomID("a")
	if err := agents.PutAgent(ctx, groupID, subID, 1, contracts.RawJSON(`{
		"id": "`+subID+`",
		"version": 1,
		"name": "g6-worker",
		"harness": {"id": "builtin", "version": "1"},
		"model": {"id": "claude-sonnet-4-5"}
	}`)); err != nil {
		t.Fatalf("PutAgent sub: %v", err)
	}
	agentID = "agent_" + newRandomID("a")
	rawAgent := contracts.RawJSON(`{
		"id": "` + agentID + `",
		"version": 1,
		"name": "g6-coordinator",
		"harness": {"id": "builtin", "version": "1"},
		"model": {"id": "claude-sonnet-4-5"},
		"tools": [{"type": "agent_toolset_20260401"}],
		"multiagent": {"type": "coordinator", "agents": ["` + subID + `"]}
	}`)
	if err := agents.PutAgent(ctx, groupID, agentID, 1, rawAgent); err != nil {
		t.Fatalf("PutAgent: %v", err)
	}

	envRec, err := envs.Create(ctx, groupID, "g6-env", "desc", "microsandbox", contracts.RawJSON(`{"type":"cloud"}`), contracts.RawJSON(`{"type":"limited"}`), nil)
	if err != nil {
		t.Fatalf("CreateEnv: %v", err)
	}
	envID = envRec.EnvID
	return
}

func TestGraderIsolationThreadsAndInterruptFanout(t *testing.T) {
	ctx, es, sl, rq, _, _, _, sessions, segs, grp, agentID, envID := setupMultiagentStoreDeps(t)

	sess, err := sessions.CreateSession(ctx, CreateSessionInput{
		GroupID:       grp,
		AgentRef:      contracts.AgentRef{ID: agentID},
		EnvironmentID: envID,
		Title:         "primary",
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// 1. Grader thread should NOT get a run_leases row and NEVER appear in Runnable().
	graderRef := contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: "ograd_outc_1_0"}
	if err := sl.CreateThread(ctx, graderRef); err != nil {
		t.Fatalf("CreateThread grader: %v", err)
	}
	if _, err := sl.PostEvent(ctx, graderRef, contracts.NewEvent{
		Type: "user.message",
		Body: contracts.RawJSON(`{"content":[{"type":"text","text":"grade"}]}`),
	}); err != nil {
		t.Fatalf("PostEvent grader: %v", err)
	}
	runnable, err := rq.Runnable(ctx, 50)
	if err != nil {
		t.Fatalf("Runnable: %v", err)
	}
	for _, r := range runnable {
		if contracts.IsGraderThreadID(r.ThreadID) {
			t.Fatalf("Runnable leaked grader thread: %+v", r)
		}
	}

	// 2. Child thread creation with session.thread_created & listing.
	childID := "sthr_toolu_1"
	childRef := contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: childID}
	if err := sl.CreateThread(ctx, childRef); err != nil {
		t.Fatalf("CreateThread child: %v", err)
	}
	if _, err := sl.PostEvent(ctx, childRef, contracts.NewEvent{
		Type:      "session.thread_created",
		DedupeKey: contracts.DedupeThreadCreated(childID),
		Body: contracts.RawJSON(`{
			"parent_thread_id":"main",
			"agent_name":"worker",
			"agent":{"type":"inline","name":"worker","model":{"id":"claude-sonnet-4-5"},"description":null,"system":"help","tools":[],"mcp_servers":[],"skills":[]},
			"description":"subtask"
		}`),
	}); err != nil {
		t.Fatalf("PostEvent session.thread_created: %v", err)
	}

	// One model request on each thread. A thread reports its own, and the session the sum
	// of the threads it lists: a grader's tokens reach it with the outcome evaluation.
	for ref, usage := range map[contracts.ThreadRef]string{
		{SessionID: sess.SessionID, ThreadID: contracts.MainThreadID}: `{"input_tokens":5,"output_tokens":2}`,
		childRef:  `{"input_tokens":7,"output_tokens":3,"cache_read_input_tokens":9}`,
		graderRef: `{"input_tokens":11,"output_tokens":1}`,
	} {
		if _, err := sl.PostEvent(ctx, ref, contracts.NewEvent{Type: "span.model_request_end", Body: contracts.RawJSON(`{"model_usage":` + usage + `}`)}); err != nil {
			t.Fatal(err)
		}
	}
	threads, err := sessions.ListSessionThreads(ctx, grp, sess.SessionID, segs)
	if err != nil {
		t.Fatalf("ListSessionThreads: %v", err)
	}
	if len(threads) != 2 || threads[0].ID != contracts.MainThreadID || threads[1].ID != childID {
		t.Fatalf("unexpected thread list: %+v", threads)
	}
	if main, child := threads[0].Usage, threads[1].Usage; main == nil || child == nil || main.InputTokens != 5 || main.OutputTokens != 2 ||
		child.InputTokens != 7 || child.OutputTokens != 3 || child.CacheReadInputTokens != 9 {
		t.Fatalf("thread usage: main %+v, child %+v", main, child)
	}
	if total, err := sessions.AggregateSessionUsage(ctx, sess.SessionID); err != nil || total.InputTokens != 12 || total.OutputTokens != 5 || total.CacheReadInputTokens != 9 {
		t.Fatalf("session usage %+v, %v", total, err)
	}
	if _, err := sessions.GetSessionThread(ctx, grp, sess.SessionID, graderRef.ThreadID, segs); err == nil {
		t.Fatalf("expected ThreadNotFoundError for direct grader lookup")
	} else {
		var tnf *ThreadNotFoundError
		if !errors.As(err, &tnf) {
			t.Fatalf("expected ThreadNotFoundError, got %T: %v", err, err)
		}
	}

	// 3. Interrupt fanout hits main, child, AND grader!
	if _, err := sessions.PostClientInterrupt(ctx, sl, grp, sess.SessionID, ""); err != nil {
		t.Fatalf("PostClientInterrupt fanout: %v", err)
	}
	childEvs, err := es.Read(ctx, childRef, contracts.EventQuery{Types: []string{"user.interrupt"}})
	if err != nil || len(childEvs) != 1 || !strings.Contains(string(childEvs[0].Body), `"fanout":true`) {
		t.Fatalf("expected fanout interrupt on child, got %+v err=%v", childEvs, err)
	}
	graderEvs, err := es.Read(ctx, graderRef, contracts.EventQuery{Types: []string{"user.interrupt"}})
	if err != nil || len(graderEvs) != 1 || !strings.Contains(string(graderEvs[0].Body), `"fanout":true`) {
		t.Fatalf("expected fanout interrupt on grader, got %+v err=%v", graderEvs, err)
	}

	// 4. Archive child fails if busy, succeeds when idle, and rejects main & grader.
	if _, err := sessions.ArchiveSessionThread(ctx, grp, sess.SessionID, contracts.MainThreadID, segs); err == nil {
		t.Fatalf("expected error archiving main thread")
	}
	if _, err := sessions.ArchiveSessionThread(ctx, grp, sess.SessionID, graderRef.ThreadID, segs); err == nil {
		t.Fatalf("expected error archiving grader thread")
	}
	// Mark child running via session.status_running, verify ThreadBusyError.
	if _, err := es.db.ExecContext(ctx, `UPDATE sessions SET status = 'running' WHERE session_id = ? AND thread_id = ?`, sess.SessionID, childID); err != nil {
		t.Fatalf("set running: %v", err)
	}
	if _, err := sessions.ArchiveSessionThread(ctx, grp, sess.SessionID, childID, segs); err == nil {
		t.Fatalf("expected ThreadBusyError archiving running child")
	} else {
		var busy *ThreadBusyError
		if !errors.As(err, &busy) {
			t.Fatalf("expected ThreadBusyError, got %T: %v", err, err)
		}
	}
	// Restore idle & archive cleanly.
	_, _ = es.db.ExecContext(ctx, `UPDATE sessions SET status = 'idle' WHERE session_id = ? AND thread_id = ?`, sess.SessionID, childID)
	arch, err := sessions.ArchiveSessionThread(ctx, grp, sess.SessionID, childID, segs)
	if err != nil {
		t.Fatalf("ArchiveSessionThread: %v", err)
	}
	if arch.Status != "terminated" || arch.ArchivedAt == nil {
		t.Fatalf("expected archived terminated thread, got %+v", arch)
	}
	// Idempotent archive succeeds, while targeting archived thread with interrupt returns ThreadTerminatedError.
	if _, err := sessions.ArchiveSessionThread(ctx, grp, sess.SessionID, childID, segs); err != nil {
		t.Fatalf("idempotent ArchiveSessionThread: %v", err)
	}
	if _, err := sessions.PostClientInterrupt(ctx, sl, grp, sess.SessionID, childID); err == nil {
		t.Fatalf("expected ThreadTerminatedError on archived child interrupt")
	} else {
		var term *ThreadTerminatedError
		if !errors.As(err, &term) {
			t.Fatalf("expected ThreadTerminatedError, got %T: %v", err, err)
		}
	}
}

func TestOutcomesValidationAndDerivation(t *testing.T) {
	ctx, _, sl, _, _, _, files, sessions, _, grp, agentID, envID := setupMultiagentStoreDeps(t)
	sess, err := sessions.CreateSession(ctx, CreateSessionInput{
		GroupID:       grp,
		AgentRef:      contracts.AgentRef{ID: agentID},
		EnvironmentID: envID,
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// File rubric upload + define outcome.
	fRec, err := files.UploadFile(ctx, grp, "rubric.txt", "text/plain", "", "", nil, []byte("Must output hello & <world>"))
	if err != nil {
		t.Fatalf("UploadFile: %v", err)
	}
	ev, oid, err := sessions.ValidateAndPostDefineOutcome(ctx, sl, files, grp, sess.SessionID, contracts.RawJSON(`{
		"type":"user.define_outcome",
		"description":"Write <greet> file",
		"rubric":{"type":"file","file_id":"`+fRec.FileID+`"}
	}`))
	if err != nil {
		t.Fatalf("ValidateAndPostDefineOutcome: %v", err)
	}
	if !strings.Contains(string(ev.Body), "&lt;greet&gt;") || !strings.Contains(string(ev.Body), "Must output hello") {
		t.Fatalf("expected escaped prompt_text and resolved_rubric_text in %s", string(ev.Body))
	}

	// Second active outcome conflicts.
	if _, _, err := sessions.ValidateAndPostDefineOutcome(ctx, sl, files, grp, sess.SessionID, contracts.RawJSON(`{
		"type":"user.define_outcome",
		"description":"Second",
		"rubric":{"type":"text","content":"criteria"}
	}`)); err == nil {
		t.Fatalf("expected conflict defining second outcome while first is active")
	}

	// Pending state -> Evaluating -> Needs Revision -> Satisfied.
	list, err := sessions.ListSessionOutcomes(ctx, grp, sess.SessionID, contracts.DialectMA)
	if err != nil || len(list) != 1 || list[0].Result != "pending" || list[0].OutcomeID != oid {
		t.Fatalf("expected pending outcome %s, got %+v (err=%v)", oid, list, err)
	}
	mainRef := contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: contracts.MainThreadID}
	_, _ = sl.PostEvent(ctx, mainRef, contracts.NewEvent{
		Type: "span.outcome_evaluation_start",
		Body: contracts.RawJSON(`{"outcome_id":"` + oid + `","iteration":0}`),
	})
	got, err := sessions.GetSessionOutcome(ctx, grp, sess.SessionID, oid, contracts.DialectCMA)
	if err != nil || got.Result != "evaluating" || got.Iteration != 0 {
		t.Fatalf("expected evaluating iter 0, got %+v (err=%v)", got, err)
	}
	_, _ = sl.PostEvent(ctx, mainRef, contracts.NewEvent{
		Type: "span.outcome_evaluation_end",
		Body: contracts.RawJSON(`{"outcome_id":"` + oid + `","iteration":0,"result":"needs_revision","explanation":"missing check","usage":{"input_tokens":10,"output_tokens":5}}`),
	})
	_, _ = sl.PostEvent(ctx, mainRef, contracts.NewEvent{
		Type: "span.outcome_evaluation_end",
		Body: contracts.RawJSON(`{"outcome_id":"` + oid + `","iteration":1,"result":"satisfied","explanation":"all good","usage":{"input_tokens":20,"output_tokens":10}}`),
	})
	gotFinal, err := sessions.GetSessionOutcome(ctx, grp, sess.SessionID, oid, contracts.DialectMA)
	if err != nil || gotFinal.Result != "satisfied" || gotFinal.Iteration != 1 || gotFinal.CompletedAt == nil || gotFinal.Usage.InputTokens != 30 {
		t.Fatalf("unexpected final outcome: %+v (err=%v)", gotFinal, err)
	}
}

func TestSegmentsBudgetsAndHelperSessions(t *testing.T) {
	ctx, es, sl, _, _, _, _, sessions, segs, grp, agentID, envID := setupMultiagentStoreDeps(t)

	// Configure tiny rollover window for deterministic testing.
	segs.SetMaxWindowMs(1000)
	var fakeNow int64 = 10_000
	segs.SetClock(func() int64 { return fakeNow })

	parent, err := sessions.CreateSession(ctx, CreateSessionInput{
		GroupID:       grp,
		AgentRef:      contracts.AgentRef{ID: agentID},
		EnvironmentID: envID,
		BudgetJSON:    contracts.RawJSON(`{"type":"limit","max_tokens":100,"max_active_seconds":10}`),
	})
	if err != nil {
		t.Fatalf("CreateSession parent: %v", err)
	}

	// Open segment at t=10_000, heartbeat at t=10_400, crash/lease_timeout takeover at t=15_000.
	seg1, err := segs.OpenOrRolloverSegment(ctx, grp, parent.SessionID, "standard", false, 10_000)
	if err != nil {
		t.Fatalf("OpenOrRolloverSegment: %v", err)
	}
	if _, err := segs.HeartbeatSegment(ctx, grp, parent.SessionID, "standard", 10_400); err != nil {
		t.Fatalf("HeartbeatSegment: %v", err)
	}
	// Stale takeover must truncate seg1 to last_heartbeat_at=10_400 (active_ms=400, NOT 5000!).
	seg2, err := segs.OpenOrRolloverSegment(ctx, grp, parent.SessionID, "standard", true, 15_000)
	if err != nil || seg2 == seg1 {
		t.Fatalf("expected new segment on stale takeover, seg1=%s seg2=%s err=%v", seg1, seg2, err)
	}
	// Exceeding maxWindowMs (1000ms) at t=16_500 rolls over with close_reason='window_12h' (1000ms).
	seg3, err := segs.HeartbeatSegment(ctx, grp, parent.SessionID, "standard", 16_500)
	if err != nil || seg3 == seg2 {
		t.Fatalf("expected 12h window rollover, seg2=%s seg3=%s err=%v", seg2, seg3, err)
	}
	if _, err := segs.CloseOpenSegment(ctx, parent.SessionID, "session_idle", 16_700); err != nil {
		t.Fatalf("CloseOpenSegment: %v", err)
	}
	res, err := segs.ListSegments(ctx, grp, parent.SessionID, nil, nil, 2, "")
	if err != nil || len(res.Data) != 2 || !res.HasMore || res.NextPage == nil {
		t.Fatalf("expected first page of 2 segments with cursor, got %+v err=%v", res, err)
	}
	// seg1=400ms + seg2=1000ms + seg3=(16700-16000)=700ms => total_active_ms = 2100.
	if res.TotalActiveMs != 2100 {
		t.Fatalf("expected total_active_ms=2100 (400+1000+700), got %d", res.TotalActiveMs)
	}

	// Token usage of a model request + budget exceeded + raise/remove rules.
	mainRef := contracts.ThreadRef{SessionID: parent.SessionID, ThreadID: contracts.MainThreadID}
	_, _ = sl.PostEvent(ctx, mainRef, contracts.NewEvent{
		Type: "span.model_request_end",
		Body: contracts.RawJSON(`{"model_request_id":"mr_1","model_usage":{"input_tokens":70,"output_tokens":40},"stop_reason":"end_turn"}`),
	})
	eval, err := segs.EvaluateSessionBudget(ctx, sessions, grp, parent.SessionID, 16_700)
	if err != nil {
		t.Fatalf("EvaluateSessionBudget: %v", err)
	}
	if !eval.Exceeded || eval.Reason != "max_tokens" || eval.ConsumedTokens != 110 {
		t.Fatalf("expected budget exceeded (max_tokens, 110), got %+v", eval)
	}
	// A web_fetch call that ran is one request; a call the agent was refused is none.
	for _, permission := range []string{"allow", "deny"} {
		_, _ = sl.PostEvent(ctx, mainRef, contracts.NewEvent{
			Type: "agent.tool_use",
			Body: contracts.RawJSON(`{"tool_use_id":"tu_` + permission + `","name":"web_fetch","input":{"url":"https://example.com"},"evaluated_permission":"` + permission + `"}`),
		})
	}
	if used, err := sessions.AggregateSessionUsage(ctx, parent.SessionID); err != nil || used.WebFetchRequests != 1 || used.InputTokens != 70 {
		t.Fatalf("usage %+v, %v", used, err)
	}
	// An asked-then-allowed web_fetch: the ask req: is not counted (evaluated "ask"), the allowed
	// confirmation is, and the confirmation carries the tool name read from its req:.
	_, _ = sl.PostEvent(ctx, mainRef, contracts.NewEvent{
		Type:      "agent.tool_use",
		DedupeKey: contracts.DedupeToolUse("tu_ask"),
		Body:      contracts.RawJSON(`{"tool_use_id":"tu_ask","name":"web_fetch","tool_name":"web_fetch","input":{"url":"https://example.com"},"evaluated_permission":"ask"}`),
	})
	if err := sl.RecordToolConfirmation(ctx, mainRef, "tu_ask", contracts.RawJSON(`{"result":"allow"}`)); err != nil {
		t.Fatalf("RecordToolConfirmation: %v", err)
	}
	cfm, _ := es.ByDedupe(ctx, parent.SessionID, contracts.DedupeConfirmation(mainRef.ThreadID, "tu_ask"))
	if cfm == nil || !strings.Contains(string(cfm.Body), `"tool_name":"web_fetch"`) {
		t.Fatalf("confirmation did not carry the tool name from its req: %v", cfm)
	}
	if used, err := sessions.AggregateSessionUsage(ctx, parent.SessionID); err != nil || used.WebFetchRequests != 2 {
		t.Fatalf("asked-then-allowed web_fetch not metered once: %+v, %v", used, err)
	}
	// Disarm once returns true, second returns false.
	if armed, _ := segs.DisarmBudgetWebhook(ctx, parent.SessionID); !armed {
		t.Fatalf("expected first DisarmBudgetWebhook=true")
	}
	if armed, _ := segs.DisarmBudgetWebhook(ctx, parent.SessionID); armed {
		t.Fatalf("expected second DisarmBudgetWebhook=false")
	}
	// Lowering/equal budget fails with budget_not_raised; raising re-arms webhook.
	if _, err := sessions.UpdateSessionWithBudget(ctx, grp, parent.SessionID, nil, nil, true, contracts.RawJSON(`{"type":"limit","max_tokens":100}`), segs); err == nil {
		t.Fatalf("expected budget_not_raised")
	} else {
		var br *BudgetLimitRejectError
		if !errors.As(err, &br) || br.Reason != "budget_not_raised" {
			t.Fatalf("expected BudgetLimitRejectError(budget_not_raised), got %T: %v", err, err)
		}
	}
	if _, err := sessions.UpdateSessionWithBudget(ctx, grp, parent.SessionID, nil, nil, true, contracts.RawJSON(`{"type":"limit","max_tokens":500,"max_active_seconds":20}`), segs); err != nil {
		t.Fatalf("raise budget: %v", err)
	}
	if eval2, _ := segs.EvaluateSessionBudget(ctx, sessions, grp, parent.SessionID, 16_700); eval2.Exceeded || !eval2.WebhookArmed {
		t.Fatalf("expected raised budget not exceeded & re-armed, got %+v", eval2)
	}
	// Null removes budget; adding afterward fails with budget_create_only.
	if _, err := sessions.UpdateSessionWithBudget(ctx, grp, parent.SessionID, nil, nil, true, contracts.RawJSON(`null`), segs); err != nil {
		t.Fatalf("remove budget: %v", err)
	}
	if _, err := sessions.UpdateSessionWithBudget(ctx, grp, parent.SessionID, nil, nil, true, contracts.RawJSON(`{"type":"limit","max_tokens":999}`), segs); err == nil {
		t.Fatalf("expected budget_create_only after removal")
	} else {
		var br *BudgetLimitRejectError
		if !errors.As(err, &br) || br.Reason != "budget_create_only" {
			t.Fatalf("expected BudgetLimitRejectError(budget_create_only), got %T: %v", err, err)
		}
	}

	// Helper session parent_session_id create + filter.
	childSess, err := sessions.CreateSession(ctx, CreateSessionInput{
		GroupID:         grp,
		ParentSessionID: parent.SessionID,
		AgentRef:        contracts.AgentRef{ID: agentID},
		EnvironmentID:   envID,
		Title:           "helper",
	})
	if err != nil {
		t.Fatalf("CreateSession helper: %v", err)
	}
	filtered, err := sessions.ListSessionsWithFilters(ctx, grp, false, "", parent.SessionID, 20)
	if err != nil || len(filtered) != 1 || filtered[0].SessionID != childSess.SessionID {
		t.Fatalf("expected 1 child session for parent %s, got %+v (err=%v)", parent.SessionID, filtered, err)
	}
	_ = es
}

func TestTxSingleConnRetriesExhaustedAndFencedOrder(t *testing.T) {
	ctx, es, sl, _, _, _, files, sessions, segs, grp, agentID, envID := setupMultiagentStoreDeps(t)
	connectModel(t, sessions, grp, "claude-sonnet-4-5", `{"input":3,"output":15}`)

	sess, err := sessions.CreateSession(ctx, CreateSessionInput{
		GroupID:       grp,
		AgentRef:      contracts.AgentRef{ID: agentID},
		EnvironmentID: envID,
		BudgetJSON:    contracts.RawJSON(`{"type":"limit","max_tokens":100,"max_active_seconds":60,"max_list_cost":{"amount":"1.00","currency":"USD"}}`),
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if _, err := segs.OpenOrRolloverSegment(ctx, grp, sess.SessionID, "standard", false, 0); err != nil {
		t.Fatalf("OpenOrRolloverSegment: %v", err)
	}

	sessions.db.SetMaxOpenConns(1)
	sessions.db.SetMaxIdleConns(1)
	defer sessions.db.SetMaxOpenConns(0)

	tctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	if _, err := sessions.UpdateSessionWithBudget(tctx, grp, sess.SessionID, nil, nil, true, contracts.RawJSON(`{"type":"limit","max_tokens":200,"max_active_seconds":120}`), segs); err != nil {
		t.Fatalf("UpdateSessionWithBudget under MaxOpenConns=1: %v", err)
	}
	if _, _, err := sessions.ValidateAndPostDefineOutcome(tctx, sl, files, grp, sess.SessionID, contracts.RawJSON(`{"type":"user.define_outcome","description":"single-conn test","rubric":{"type":"text","content":"check"},"max_iterations":2}`)); err != nil {
		t.Fatalf("ValidateAndPostDefineOutcome under MaxOpenConns=1: %v", err)
	}
	if _, _, err := sessions.ValidateAndPostDefineOutcome(tctx, sl, files, grp, sess.SessionID, contracts.RawJSON(`{"type":"user.define_outcome","description":"second","rubric":{"type":"text","content":"check"}}`)); err == nil {
		t.Fatalf("expected ConflictError for second active outcome under MaxOpenConns=1")
	}

	sessions.db.SetMaxOpenConns(0)

	rqOne := NewRunQueue(sessions.db, es, NewLocalDoorbell(), RunQueueOptions{MaxAttempts: 1})
	mainRef := contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: contracts.MainThreadID}
	claim, err := rqOne.Claim(ctx, "r2_owner", 5000, 5000)
	if err != nil || claim == nil || claim.SessionID != sess.SessionID {
		t.Fatalf("Claim: claim=%+v err=%v", claim, err)
	}
	own := contracts.Ownership{Kind: contracts.OwnershipThread, Generation: claim.Epoch}
	childRef := contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: "sthr_r2_dup"}
	if err := sl.CreateThreadFenced(ctx, mainRef, own, childRef); err != nil {
		t.Fatalf("CreateThreadFenced #1: %v", err)
	}
	if err := sl.CreateThreadFenced(ctx, mainRef, own, childRef); err != nil {
		t.Fatalf("CreateThreadFenced #2 (idempotent retry): %v", err)
	}
	if err := rqOne.Release(ctx, mainRef, claim.Epoch, contracts.RunReleaseOptions{LastError: "fatal failure"}); err != nil {
		t.Fatalf("Release retries_exhausted: %v", err)
	}
	segList, err := segs.ListSegments(ctx, grp, sess.SessionID, nil, nil, 10, "")
	if err != nil || len(segList.Data) != 1 || segList.Data[0].CloseReason != "retries_exhausted" || segList.Data[0].EndedAt == nil {
		t.Fatalf("expected closed retries_exhausted segment, got %+v (err=%v)", segList, err)
	}
}

func TestYieldedMainSettleOnBudgetForegroundExhaustAndArchiveNoSpin(t *testing.T) {
	ctx, es, sl, _, _, _, _, sessions, segs, grp, agentID, envID := setupMultiagentStoreDeps(t)

	s1, err := sessions.CreateSession(ctx, CreateSessionInput{
		GroupID: grp, AgentRef: contracts.AgentRef{ID: agentID}, EnvironmentID: envID,
	})
	if err != nil {
		t.Fatalf("CreateSession s1: %v", err)
	}
	m1 := contracts.ThreadRef{SessionID: s1.SessionID, ThreadID: contracts.MainThreadID}
	_, _ = sl.PostEvent(ctx, m1, contracts.NewEvent{
		Type: "user.message", Body: contracts.RawJSON(`{"content":[{"type":"text","text":"go"}]}`),
	})
	rq1 := NewRunQueue(sessions.db, es, NewLocalDoorbell(), RunQueueOptions{MaxAttempts: 1})
	mc1, err := rq1.Claim(ctx, "r4_owner", 5000, 1)
	if err != nil || mc1 == nil {
		t.Fatalf("Claim m1: %v", err)
	}
	mOwn1 := contracts.Ownership{Kind: contracts.OwnershipThread, Generation: mc1.Epoch}

	bgIdle := contracts.ThreadRef{SessionID: s1.SessionID, ThreadID: "sthr_r4_bg_idle"}
	if err := sl.CreateThreadFenced(ctx, m1, mOwn1, bgIdle); err != nil {
		t.Fatalf("CreateThreadFenced bgIdle: %v", err)
	}
	_, _ = sl.PostEventFenced(ctx, m1, mOwn1, bgIdle, contracts.NewEvent{
		Type: "session.thread_created", DedupeKey: contracts.DedupeThreadCreated(bgIdle.ThreadID),
		Body: contracts.RawJSON(`{"session_thread_id":"sthr_r4_bg_idle","parent_thread_id":"main","agent_name":"w","foreground":false}`),
	})

	fgChild := contracts.ThreadRef{SessionID: s1.SessionID, ThreadID: "sthr_r4_fg"}
	if err := sl.CreateThreadFenced(ctx, m1, mOwn1, fgChild); err != nil {
		t.Fatalf("CreateThreadFenced fgChild: %v", err)
	}
	_, _ = sl.PostEventFenced(ctx, m1, mOwn1, fgChild, contracts.NewEvent{
		Type: "session.thread_created", DedupeKey: contracts.DedupeThreadCreated(fgChild.ThreadID),
		Body: contracts.RawJSON(`{"session_thread_id":"sthr_r4_fg","parent_thread_id":"main","agent_name":"w","foreground":true,"tool_use_id":"toolu_r4_fg"}`),
	})
	_, _ = sl.PostEventFenced(ctx, m1, mOwn1, fgChild, contracts.NewEvent{
		Type: "agent.thread_message_received", DedupeKey: contracts.DedupeThreadMessage("toolu_r4_fg"),
		Body: contracts.RawJSON(`{"task_id":"task_r4_fg","tool_use_id":"toolu_r4_fg","content":[{"type":"text","text":"work"}]}`),
	})

	_, _ = sl.PostEvent(ctx, m1, contracts.NewEvent{
		Type: "session.status_yielded", Body: contracts.RawJSON(`{"wake_at":null,"awaiting_threads":["sthr_r4_fg"]}`),
	})
	_ = rq1.Release(ctx, m1, mc1.Epoch, contracts.RunReleaseOptions{ResetAttempts: true})

	if _, err := sessions.ArchiveSessionThread(ctx, grp, s1.SessionID, bgIdle.ThreadID, segs); err != nil {
		t.Fatalf("ArchiveSessionThread bgIdle: %v", err)
	}
	m1Head, _ := es.Head(ctx, m1)
	if m1Head.WakeAt != nil {
		t.Fatalf("expected yielded main WakeAt to stay nil after archiving unrelated idle bg thread, got %v", *m1Head.WakeAt)
	}

	fgClaim, err := rq1.Claim(ctx, "r4_owner", 5000, 1)
	if err != nil || fgClaim == nil || fgClaim.ThreadID != fgChild.ThreadID {
		t.Fatalf("Claim fgChild: %+v err=%v", fgClaim, err)
	}
	if err := rq1.Release(ctx, fgChild, fgClaim.Epoch, contracts.RunReleaseOptions{LastError: "fg child boom"}); err != nil {
		t.Fatalf("Release fgChild retries_exhausted: %v", err)
	}
	// Nothing is written to main for it: the end of the child's turn wakes main, whose own run
	// reads it (ChildCompletions).
	if resEv, err := es.ByDedupe(ctx, s1.SessionID, contracts.DedupeToolResult("toolu_r4_fg")); err != nil || resEv != nil {
		t.Fatalf("a foreground child's end must not be pushed to main as res:toolu_r4_fg, ev=%v err=%v", resEv, err)
	}
	m1After, _ := es.Head(ctx, m1)
	if m1After.WakeAt == nil {
		t.Fatalf("expected yielded main WakeAt to be set by the foreground child's end")
	}
	if ends, err := ChildCompletions(ctx, es, m1); err != nil || len(ends) != 1 || ends[0].ThreadID != fgChild.ThreadID || ends[0].Recorded || ends[0].TaskID != "task_r4_fg" || !strings.Contains(string(ends[0].StopReason), "retries_exhausted") {
		t.Fatalf("expected one unrecorded end of the foreground child, got %+v err=%v", ends, err)
	}

	// Background child & grader retries_exhausted emit <background-task-finished> and oee with outcome_evaluation_start_id+usage.
	_, _ = sl.PostEvent(ctx, m1, contracts.NewEvent{Type: "span.outcome_evaluation_start", DedupeKey: "oes:outc_1:0", Body: contracts.RawJSON(`{"outcome_id":"outc_1","iteration":0}`)})
	mcBg, err := rq1.Claim(ctx, "r4_owner", 5000, 5)
	if err != nil || mcBg == nil {
		t.Fatalf("Claim m1 for bg+grader: %v", err)
	}
	mOwnBg := contracts.Ownership{Kind: contracts.OwnershipThread, Generation: mcBg.Epoch}
	bgChild := contracts.ThreadRef{SessionID: s1.SessionID, ThreadID: "sthr_r5_bg"}
	_ = sl.CreateThreadFenced(ctx, m1, mOwnBg, bgChild)
	_, _ = sl.PostEventFenced(ctx, m1, mOwnBg, bgChild, contracts.NewEvent{
		Type: "session.thread_created", DedupeKey: contracts.DedupeThreadCreated(bgChild.ThreadID),
		Body: contracts.RawJSON(`{"session_thread_id":"sthr_r5_bg","parent_thread_id":"main","agent_name":"w","foreground":false}`),
	})
	_, _ = sl.PostEventFenced(ctx, m1, mOwnBg, bgChild, contracts.NewEvent{
		Type: "agent.thread_message_received", DedupeKey: contracts.DedupeThreadMessage("toolu_r5_bg"),
		Body: contracts.RawJSON(`{"task_id":"task_r5_bg","tool_use_id":"toolu_r5_bg","description":"bg job","content":[{"type":"text","text":"bg"}]}`),
	})
	graderRef := contracts.ThreadRef{SessionID: s1.SessionID, ThreadID: "ograd_outc_1_0"}
	_ = sl.CreateThreadFenced(ctx, m1, mOwnBg, graderRef)
	// The grader made one model request before it failed.
	_, _ = sl.PostEventFenced(ctx, m1, mOwnBg, graderRef, contracts.NewEvent{
		Type: "span.model_request_end",
		Body: contracts.RawJSON(`{"model_request_id":"mr_g","model_usage":{"input_tokens":9,"output_tokens":3},"stop_reason":"end_turn"}`),
	})
	_ = rq1.Release(ctx, m1, mcBg.Epoch, contracts.RunReleaseOptions{})

	bgClaim, err := rq1.Claim(ctx, "r4_owner", 5000, 1)
	if err != nil || bgClaim == nil || bgClaim.ThreadID != bgChild.ThreadID {
		t.Fatalf("Claim bgChild: %+v err=%v", bgClaim, err)
	}
	if err := rq1.Release(ctx, bgChild, bgClaim.Epoch, contracts.RunReleaseOptions{LastError: "bg boom"}); err != nil {
		t.Fatalf("Release bgChild: %v", err)
	}
	if trptEv, err := es.ByDedupe(ctx, s1.SessionID, "trpt:task_r5_bg"); err != nil || trptEv != nil {
		t.Fatalf("a background child's end must not be pushed to main, got %v err=%v", trptEv, err)
	}
	if ends, err := ChildCompletions(ctx, es, m1); err != nil || len(ends) != 2 || ends[1].ThreadID != bgChild.ThreadID || ends[1].TaskID != "task_r5_bg" || ends[1].Recorded {
		t.Fatalf("expected the background child's end unrecorded, got %+v err=%v", ends, err)
	}

	if err := sl.events.Write(ctx, graderRef, func(gtx *EventTx) error {
		pTx, oeeAppended, gErr := reportGraderStopTx(ctx, gtx, "retries_exhausted", "grader boom")
		if gErr != nil {
			return gErr
		}
		if pTx == nil || len(oeeAppended) != 1 || !strings.Contains(string(oeeAppended[0].Body), `"outcome_evaluation_start_id":"sevt_`) || !strings.Contains(string(oeeAppended[0].Body), `"usage":{"input_tokens":9,"output_tokens":3,"cache_creation_input_tokens":0,"cache_read_input_tokens":0}`) {
			t.Fatalf("expected oee with outcome_evaluation_start_id and usage, got %+v", oeeAppended)
		}
		return nil
	}); err != nil {
		t.Fatalf("grader exhaust helper: %v", err)
	}

	s2, err := sessions.CreateSession(ctx, CreateSessionInput{
		GroupID: grp, AgentRef: contracts.AgentRef{ID: agentID}, EnvironmentID: envID,
		BudgetJSON: contracts.RawJSON(`{"type":"limit","max_tokens":10}`),
	})
	if err != nil {
		t.Fatalf("CreateSession s2: %v", err)
	}
	m2 := contracts.ThreadRef{SessionID: s2.SessionID, ThreadID: contracts.MainThreadID}
	_, _ = sl.PostEvent(ctx, m2, contracts.NewEvent{Type: "user.message", Body: contracts.RawJSON(`{"content":[{"type":"text","text":"go"}]}`)})
	mc2, err := rq1.Claim(ctx, "r4_owner", 5000, 3)
	if err != nil || mc2 == nil {
		t.Fatalf("Claim m2: %v", err)
	}
	mOwn2 := contracts.Ownership{Kind: contracts.OwnershipThread, Generation: mc2.Epoch}
	c2 := contracts.ThreadRef{SessionID: s2.SessionID, ThreadID: "sthr_r4_c2"}
	_ = sl.CreateThreadFenced(ctx, m2, mOwn2, c2)
	_, _ = sl.PostEventFenced(ctx, m2, mOwn2, c2, contracts.NewEvent{Type: "session.thread_created", DedupeKey: contracts.DedupeThreadCreated(c2.ThreadID), Body: contracts.RawJSON(`{"session_thread_id":"sthr_r4_c2","parent_thread_id":"main","agent_name":"w"}`)})
	_, _ = sl.PostEventFenced(ctx, m2, mOwn2, c2, contracts.NewEvent{Type: "user.message", Body: contracts.RawJSON(`{"content":[{"type":"text","text":"work"}]}`)})
	_, _ = sl.PostEvent(ctx, m2, contracts.NewEvent{Type: "session.status_yielded", Body: contracts.RawJSON(`{"wake_at":null,"awaiting_threads":["sthr_r4_c2"]}`)})
	_ = rq1.Release(ctx, m2, mc2.Epoch, contracts.RunReleaseOptions{})

	cc2, err := rq1.Claim(ctx, "r4_owner", 5000, 3)
	if err != nil || cc2 == nil || cc2.ThreadID != c2.ThreadID {
		t.Fatalf("Claim c2: %+v err=%v", cc2, err)
	}
	cOwn2 := contracts.Ownership{Kind: contracts.OwnershipThread, Generation: cc2.Epoch}
	if _, err := sl.SettleBudgetReached(ctx, c2, cOwn2); err != nil {
		t.Fatalf("SettleBudgetReached c2: %v", err)
	}
	if n, err := sl.SettleUnownedYieldedOnBudgetReached(ctx, s2.SessionID); err != nil || n != 1 {
		t.Fatalf("SettleUnownedYieldedOnBudgetReached: n=%d err=%v", n, err)
	}
	_ = rq1.Release(ctx, c2, cc2.Epoch, contracts.RunReleaseOptions{ResetAttempts: true})
	m2After, _ := es.Head(ctx, m2)
	if m2After.Status != contracts.ThreadStatusIdle {
		t.Fatalf("expected yielded main to settle idle on budget_reached, got %s", m2After.Status)
	}
	activeOther, err := sessions.HasActiveOtherThreads(ctx, s2.SessionID, c2.ThreadID)
	if err != nil || activeOther {
		t.Fatalf("expected activeOther=false after SettleUnownedYieldedOnBudgetReached, got %v (err=%v)", activeOther, err)
	}

	_, _ = sessions.ArchiveSession(ctx, grp, s2.SessionID)
	if _, err := sessions.ArchiveSessionThread(ctx, grp, s2.SessionID, c2.ThreadID, segs); err == nil {
		t.Fatalf("expected ArchiveSessionThread to reject archived session")
	}
}
