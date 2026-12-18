package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

func TestSettleThreadTerminalAndProjection(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()

	es := NewEventStore(db, nil)
	bell := NewLocalDoorbell()
	sl := NewSessionLog(es, SessionLogOptions{Doorbell: bell})

	sid := "sess_settle_" + newRandomID("t")
	ref := contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID}
	if err := sl.CreateThread(ctx, ref); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	// Fake active thread lease so Bind succeeds and writes are fenced.
	now, err := es.Now(ctx)
	if err != nil {
		t.Fatalf("Now: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`UPDATE run_leases SET epoch = 1, owner = 'runner-1', lease_until = ? WHERE session_id = ? AND thread_id = ?`,
		now+60_000, sid, ref.ThreadID,
	); err != nil {
		t.Fatalf("seed lease: %v", err)
	}

	w := sl.Bind(ref, &contracts.Ownership{Kind: contracts.OwnershipThread, Generation: 1})
	if _, err := w.Append(ctx, []contracts.NewEvent{{
		Type: "session.status_running",
		Body: contracts.RawJSON(`{}`),
	}}, contracts.AppendOptions{}); err != nil {
		t.Fatalf("append status_running: %v", err)
	}

	// Open call in log ONLY (T \ P) without context toolCall yet.
	if _, err := w.RequestTool(ctx, contracts.NewEvent{
		Type:      "agent.tool_use",
		DedupeKey: "req:call_t_only",
		ToolUseID: "call_t_only",
		Body:      contracts.RawJSON(`{"tool_use_id":"call_t_only","name":"bash","input":{"cmd":"ls"}}`),
	}); err != nil {
		t.Fatalf("RequestTool call_t_only: %v", err)
	}

	// Context-only pending toolCall call_p_only (no req:call_p_only in events log yet!)
	head, err := es.Head(ctx, ref)
	if err != nil {
		t.Fatalf("Head: %v", err)
	}
	if _, err := w.AppendContext(ctx, head.ContextSeq, []contracts.NewEvent{{
		Type:    "agent.message",
		Affects: "context",
		Body:    contracts.RawJSON(`{"record":{"message_id":"m1","turn_id":"t1","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hmm"},{"type":"toolCall","id":"call_p_only","name":"read","arguments":{"path":"a.txt"}}]}}}`),
	}}); err != nil {
		t.Fatalf("AppendContext thinking+toolCall: %v", err)
	}

	// Enqueue an unconsumed user message and a user custom tool result while running.
	if _, err := sl.PostMessage(ctx, ref, contracts.RawJSON(`{"content":[{"type":"text","text":"interrupt me"}]}`)); err != nil {
		t.Fatalf("PostMessage: %v", err)
	}

	closure, err := sl.SettleThreadTerminal(ctx, ref, &contracts.Ownership{Kind: contracts.OwnershipThread, Generation: 1}, contracts.SettleThreadTerminalOptions{
		WriteInterrupt: true,
		StopReason:     contracts.RawJSON(`{"type":"end_turn"}`),
	})
	if err != nil {
		t.Fatalf("SettleThreadTerminal: %v", err)
	}
	if closure == nil || closure.Type != "session.status_idle" {
		t.Fatalf("expected session.status_idle closure, got %+v", closure)
	}

	// Verify RebuildHead == Head invariant.
	liveHead, err := es.Head(ctx, ref)
	if err != nil {
		t.Fatalf("live Head: %v", err)
	}
	rebuilt, err := RebuildHead(ctx, es, ref)
	if err != nil {
		t.Fatalf("RebuildHead: %v", err)
	}
	if rebuilt.LastSeq != liveHead.LastSeq || rebuilt.SettledSeq != liveHead.SettledSeq || rebuilt.ContextSeq != liveHead.ContextSeq || rebuilt.Status != liveHead.Status {
		t.Fatalf("head mismatch: live=%+v rebuilt=%+v", liveHead, rebuilt)
	}

	// Both call_t_only and call_p_only must have cancelled res:<id>, and req:call_p_only must be backfilled.
	if resT, err := sl.GetToolResult(ctx, sid, "call_t_only"); err != nil || resT == nil {
		t.Fatalf("expected cancelled result for call_t_only, err=%v", err)
	}
	if useP, err := sl.ToolUse(ctx, sid, "call_p_only"); err != nil || useP == nil {
		t.Fatalf("expected backfilled req:call_p_only, err=%v", err)
	}
	// Context must now have zero pending tool calls.
	ctxHead, err := sl.Context(ctx, ref)
	if err != nil {
		t.Fatalf("Context: %v", err)
	}
	rawRecs := make([]contracts.RawJSON, len(ctxHead.Records))
	for i := range ctxHead.Records {
		rawRecs[i] = ctxHead.Records[i].Record
	}
	if pending := PendingToolCalls(rawRecs); len(pending) != 0 {
		t.Fatalf("expected 0 pending tool calls after settlement, got %+v", pending)
	}

	// Projector: /cma/v1 omits agent.thinking & affects; /v1 keeps agent.thinking.
	cmaPage, err := ListEvents(ctx, sl, ref, ListEventsOptions{Dialect: contracts.DialectCMA, Order: "asc"})
	if err != nil {
		t.Fatalf("ListEvents CMA: %v", err)
	}
	maPage, err := ListEvents(ctx, sl, ref, ListEventsOptions{Dialect: contracts.DialectMA, Order: "asc"})
	if err != nil {
		t.Fatalf("ListEvents MA: %v", err)
	}
	foundCMAThinking := false
	for _, m := range cmaPage.Data {
		if m["type"] == "agent.thinking" {
			foundCMAThinking = true
			if _, hasText := m["thinking"]; hasText {
				t.Fatalf("CMA dialect should strip thinking text from agent.thinking: %+v", m)
			}
		}
		if _, hasAffects := m["affects"]; hasAffects {
			t.Fatalf("CMA dialect should strip internal affects field")
		}
	}
	if !foundCMAThinking {
		t.Fatalf("CMA dialect should project redacted agent.thinking")
	}
	foundMAThinking := false
	for _, m := range maPage.Data {
		if m["type"] == "agent.thinking" {
			if m["thinking"] == "hmm" {
				foundMAThinking = true
			}
		}
	}
	if !foundMAThinking {
		t.Fatalf("MA dialect should preserve agent.thinking text")
	}
}

func TestRegistriesAndSessionLifecycle(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()

	es := NewEventStore(db, nil)
	bell := NewLocalDoorbell()
	agents := NewAgentRegistry(db, nil)
	skills := NewSkillRegistry(db, nil)
	envs := NewEnvironmentStore(db, nil)
	sessions := NewSessionMetadataStore(db, es, agents, envs, bell, nil)
	sessions.SetHarnessResolver(testHarness)

	grp := "grp_" + newRandomID("r")
	subID := "sub_" + newRandomID("a")
	parentID := "parent_" + newRandomID("a")

	subSnap := contracts.RawJSON(`{"id":"` + subID + `","version":1,"name":"Worker","model":{"id":"m1"},"tools":[{"type":"custom","name":"do_x","description":"x","input_schema":{"z":1,"a":2}}],"custom_extra":"keep"}`)
	if err := agents.PutAgent(ctx, grp, subID, 1, subSnap); err != nil {
		t.Fatalf("PutAgent sub: %v", err)
	}
	// Key order & unknown field preservation + cross-group isolation.
	gotSub, err := agents.GetAgent(ctx, grp, contracts.AgentRef{ID: subID})
	if err != nil || string(gotSub) != string(subSnap) {
		t.Fatalf("expected byte-identical snapshot %s, got %s (err=%v)", subSnap, gotSub, err)
	}
	otherSub, err := agents.GetAgent(ctx, "other_group", contracts.AgentRef{ID: subID})
	if err != nil || otherSub != nil {
		t.Fatalf("cross-group isolation failed: got %s err=%v", otherSub, err)
	}

	parentSnap := contracts.RawJSON(`{"id":"` + parentID + `","version":1,"name":"Lead","model":{"id":"m1"},"multiagent":{"type":"multiagent_20261001","subagents":{"predefined_agents":["` + subID + `"]}}}`)
	if err := agents.PutAgent(ctx, grp, parentID, 1, parentSnap); err != nil {
		t.Fatalf("PutAgent parent with pinSubagents: %v", err)
	}
	// Republishing same content must succeed; conflicting update under same version must fail.
	if err := agents.PutAgent(ctx, grp, parentID, 1, parentSnap); err != nil {
		t.Fatalf("Republish same agent failed: %v", err)
	}
	badUpdate := contracts.RawJSON(`{"id":"` + parentID + `","version":1,"name":"ChangedLead","model":{"id":"m1"}}`)
	if err := agents.PutAgent(ctx, grp, parentID, 1, badUpdate); err == nil {
		t.Fatalf("expected AgentConflictError on mutating v1")
	}

	// Skill registry immutability & seq-ordered latest.
	if err := skills.PutSkill(ctx, grp, contracts.SkillRecord{Name: "pdf", Version: "b1", Description: "d1", SkillMd: "# s1"}); err != nil {
		t.Fatalf("PutSkill 1: %v", err)
	}
	if err := skills.PutSkill(ctx, grp, contracts.SkillRecord{Name: "pdf", Version: "a2", Description: "d2", SkillMd: "# s2"}); err != nil {
		t.Fatalf("PutSkill 2: %v", err)
	}
	gotSkills, err := skills.GetSkills(ctx, grp, []contracts.SkillRef{{Name: "pdf"}})
	if err != nil || len(gotSkills) != 1 || gotSkills[0].Version != "a2" {
		t.Fatalf("expected latest published version a2, got %+v err=%v", gotSkills, err)
	}
	if gotSkills[0].MountPath != "/mnt/session/skills/pdf" {
		t.Fatalf("GetSkills mount_path = %q, want /mnt/session/skills/pdf", gotSkills[0].MountPath)
	}

	env, err := envs.Create(ctx, grp, "dev-env", "desc", "cloud", contracts.RawJSON(`{"type":"cloud"}`), contracts.RawJSON(`{"type":"limited"}`), nil)
	if err != nil {
		t.Fatalf("Create environment: %v", err)
	}
	sess, err := sessions.CreateSession(ctx, CreateSessionInput{
		GroupID:       grp,
		PrincipalID:   "usr_1",
		AgentRef:      contracts.AgentRef{ID: subID},
		EnvironmentID: env.EnvID,
		ModelAlias:    "default",
		Title:         "t1",
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	// Enqueue an unconsumed message so session is !isIdleAndSettled when ArchiveSession runs.
	sl := NewSessionLog(es, SessionLogOptions{Doorbell: bell})
	if _, err := sl.PostEvent(ctx, contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: contracts.MainThreadID}, contracts.NewEvent{Type: "system.message", Body: contracts.RawJSON(`{"text":"queued"}`)}); err != nil {
		t.Fatalf("PostMessage: %v", err)
	}
	archived, err := sessions.ArchiveSession(ctx, grp, sess.SessionID)
	if err != nil {
		t.Fatalf("ArchiveSession: %v", err)
	}
	if archived.ArchivedAt == nil || archived.MainHead.SettledSeq == 0 {
		t.Fatalf("expected settled archived session, got %+v", archived)
	}
	if _, err := sessions.GetSession(ctx, "wrong-group", sess.SessionID); err == nil {
		t.Fatalf("expected cross-group 404")
	}
	if _, err := sessions.DeleteSession(ctx, grp, sess.SessionID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := sessions.GetSession(ctx, grp, sess.SessionID); err == nil {
		t.Fatalf("expected ThreadNotFoundError after DeleteSession")
	}
}

func TestModelConfigIdempotencyAndAuthProviders(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()

	masterKey := []byte("0123456789abcdef0123456789abcdef")
	mc, err := NewModelConfigStore(db, masterKey, nil)
	if err != nil {
		t.Fatalf("NewModelConfigStore: %v", err)
	}
	grp := "grp_" + newRandomID("m")
	view, err := mc.Put(ctx, grp, ModelConfigInput{
		ModelAlias:    "sonnet",
		ProviderType:  "anthropic-messages",
		UpstreamModel: "claude-test",
		BaseURL:       "https://api.example.com",
		APIKey:        "sk-secret-value-1234",
		ThinkingLevel: "high",
		Headers:       map[string]string{"x-custom": "1"},
	})
	if err != nil {
		t.Fatalf("ModelConfig Put: %v", err)
	}
	if view.MaskedAPIKey == "sk-secret-value-1234" || !view.HasAPIKey {
		t.Fatalf("masked key broken: %+v", view)
	}
	cfg, err := mc.ResolveDriverLLMConfig(ctx, grp, "sonnet")
	if err != nil || cfg.APIKey != "sk-secret-value-1234" || cfg.ThinkingLevel != "high" {
		t.Fatalf("ResolveDriverLLMConfig failed: %+v err=%v", cfg, err)
	}
	// AAD binding: changing model_alias directly in DB must fail GCM authentication.
	if _, err := db.ExecContext(ctx, `UPDATE model_configs SET model_alias = 'tampered' WHERE group_id = ? AND model_alias = 'sonnet'`, grp); err != nil {
		t.Fatalf("tamper update: %v", err)
	}
	if _, err := mc.ResolveDriverLLMConfig(ctx, grp, "tampered"); err == nil {
		t.Fatalf("expected AAD mismatch failure after DB tamper")
	}

	// IdempotencyStore
	idem := NewIdempotencyStore(db, nil)
	sum := sha256.Sum256([]byte(`{"a":1}`))
	h1 := hex.EncodeToString(sum[:])
	res, err := idem.Begin(ctx, grp, "POST", "/v1/sessions", "k1", h1)
	if err != nil || !res.Acquired {
		t.Fatalf("expected Acquired=true, got %+v err=%v", res, err)
	}
	if _, err := idem.Begin(ctx, grp, "POST", "/v1/sessions", "k1", h1); err == nil {
		t.Fatalf("expected 409 conflict while in_progress")
	}
	if err := idem.Complete(ctx, grp, "POST", "/v1/sessions", "k1", 200, "application/json", []byte(`{"id":"s1"}`)); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	rep, err := idem.Begin(ctx, grp, "POST", "/v1/sessions", "k1", h1)
	if err != nil || !rep.Replayed || string(rep.Body) != `{"id":"s1"}` {
		t.Fatalf("expected replay, got %+v err=%v", rep, err)
	}
	if _, err := idem.Begin(ctx, grp, "POST", "/v1/sessions", "k1", hex.EncodeToString(make([]byte, 32))); err == nil {
		t.Fatalf("expected 409 conflict_error on payload mismatch")
	}

	// BuiltinAuthProvider
	bp, err := NewBuiltinAuthProvider(db, []byte("builtin-signing-secret-32-bytes!"), nil)
	if err != nil {
		t.Fatalf("NewBuiltinAuthProvider: %v", err)
	}
	email := newRandomID("user") + "@example.com"
	uInfo, sessTok, err := bp.CreateUser(ctx, email, "strongpass123", grp)
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	pr, vErr := bp.Verify(ctx, sessTok, grp)
	if vErr != nil || pr.GroupID != grp || pr.SubjectID != uInfo.UserID {
		t.Fatalf("Verify session token failed: %+v %v", pr, vErr)
	}
	if _, _, err := bp.Login(ctx, email, "wrongpass"); err == nil {
		t.Fatalf("expected login failure on wrong password")
	}
	if _, loginTok, err := bp.Login(ctx, email, "strongpass123"); err != nil || loginTok == "" {
		t.Fatalf("expected login success, err=%v", err)
	}
	apiKey, err := bp.CreateAPIKey(ctx, grp, uInfo.UserID, "ci", 0)
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	if pr2, vErr := bp.Verify(ctx, apiKey.PlainKey, ""); vErr != nil || pr2.GroupID != grp {
		t.Fatalf("Verify API key failed: %+v %v", pr2, vErr)
	}
	if err := bp.RevokeAPIKey(ctx, grp, apiKey.KeyID); err != nil {
		t.Fatalf("RevokeAPIKey: %v", err)
	}
	if _, vErr := bp.Verify(ctx, apiKey.PlainKey, ""); vErr == nil {
		t.Fatalf("expected revoked API key rejection")
	}
	if err := bp.BumpSessionVersion(ctx, uInfo.UserID); err != nil {
		t.Fatalf("BumpSessionVersion: %v", err)
	}
	if _, vErr := bp.Verify(ctx, sessTok, grp); vErr == nil {
		t.Fatalf("expected bumped session_ver invalidation")
	}

	// StaticKeyAuthProvider
	sp := NewStaticKeyAuthProvider(map[string]contracts.AuthPrincipal{
		"static-1": {GroupID: "g1", SubjectID: "sub1"},
	})
	if p, vErr := sp.Verify(ctx, "static-1", ""); vErr != nil || p.GroupID != "g1" {
		t.Fatalf("static verify failed: %+v %v", p, vErr)
	}
	if p2, vErr := sp.Verify(ctx, "static-1", "g2"); vErr != nil || p2.GroupID != "g1" {
		t.Fatalf("static key should ignore explicitGroupID g2 and return g1: %+v %v", p2, vErr)
	}

	// HTTPAuthProvider singleflight + TTL cache
	var upstreamCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		time.Sleep(25 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"allow":true,"group_id":"grp_ext","principal":{"id":"u_ext","type":"user"},"role":"admin","ttl_seconds":60}`))
	}))
	defer srv.Close()

	hp := NewHTTPAuthProvider(srv.URL, srv.Client(), 128, nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			reqCtx := WithHTTPAuthMeta(ctx, HTTPAuthRequestMeta{Scheme: "bearer", Method: "GET", Path: "/cma/v1/sessions"})
			p, ve := hp.Verify(reqCtx, "tok-burst", "")
			if ve != nil || p.GroupID != "grp_ext" {
				t.Errorf("HTTPAuthProvider verify failed: %+v %v", p, ve)
			}
		}()
	}
	wg.Wait()
	if got := upstreamCalls.Load(); got != 1 {
		t.Fatalf("expected singleflight+cache to issue 1 upstream call, got %d", got)
	}
}


func TestRunQueueReleaseResetAttemptsDoorbell(t *testing.T) {
	ctx := context.Background()
	nowMs := int64(1_700_000_000_000)
	db, es := openScratchMySQL(t, func() int64 { return nowMs })
	bell := NewLocalDoorbell()
	sl := NewSessionLog(es, SessionLogOptions{Doorbell: bell})
	rq := NewRunQueue(db, es, bell, RunQueueOptions{Clock: func() int64 { return nowMs }})

	sid := "sess_rq_ring_" + newRandomID("t")
	ref := contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID}
	if err := sl.CreateThread(ctx, ref); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}
	if _, err := sl.PostEvent(ctx, ref, contracts.NewEvent{
		Type: "user.message",
		Body: contracts.RawJSON(`{"content":[{"type":"text","text":"first"}]}`),
	}); err != nil {
		t.Fatalf("post first: %v", err)
	}

	claim, err := rq.Claim(ctx, "runner_a", 5000, 3)
	if err != nil || claim == nil {
		t.Fatalf("claim failed: %v claim=%+v", err, claim)
	}

	ringCh, unsub, err := bell.Subscribe(ctx)
	if err != nil {
		t.Fatalf("subscribe: %v", err)
	}
	defer unsub()

	// Append a queued user.message while worker holds the lease -> sets WakeAt <= nowMs.
	nowMs += 10
	if _, err := sl.PostEvent(ctx, ref, contracts.NewEvent{
		Type: "user.message",
		Body: contracts.RawJSON(`{"content":[{"type":"text","text":"second"}]}`),
	}); err != nil {
		t.Fatalf("post second: %v", err)
	}
	select {
	case <-ringCh:
	case <-time.After(time.Second):
		t.Fatalf("expected ring from post")
	}

	// Release with ResetAttempts while due WakeAt is set must ring the doorbell immediately.
	if err := rq.Release(ctx, ref, claim.Epoch, contracts.RunReleaseOptions{ResetAttempts: true}); err != nil {
		t.Fatalf("release due: %v", err)
	}
	select {
	case r := <-ringCh:
		if r.SessionID != sid {
			t.Fatalf("unexpected ring session %q", r.SessionID)
		}
	case <-time.After(time.Second):
		t.Fatalf("expected immediate doorbell ring on ResetAttempts with due wake_at")
	}

	// Claim again, set future wake_at > nowMs: Release(ResetAttempts) must NOT ring.
	claim2, err := rq.Claim(ctx, "runner_b", 5000, 3)
	if err != nil || claim2 == nil {
		t.Fatalf("claim2 failed: %v claim2=%+v", err, claim2)
	}
	futureWake := nowMs + 60_000
	if _, err := db.ExecContext(ctx,
		`UPDATE sessions SET wake_at = ?, status = ? WHERE session_id = ? AND thread_id = ?`,
		futureWake, contracts.ThreadStatusIdle, sid, contracts.MainThreadID,
	); err != nil {
		t.Fatalf("set future wake_at: %v", err)
	}
	if err := rq.Release(ctx, ref, claim2.Epoch, contracts.RunReleaseOptions{ResetAttempts: true}); err != nil {
		t.Fatalf("release future: %v", err)
	}
	select {
	case r := <-ringCh:
		t.Fatalf("did not expect doorbell ring for future wake_at, got %+v", r)
	case <-time.After(80 * time.Millisecond):
	}
}


func TestHasPendingToolCallsFastParity(t *testing.T) {
	ctx := context.Background()
	_, es := openScratchMySQL(t)
	sl := NewSessionLog(es, SessionLogOptions{})

	sid := "sess_fast_pending_" + newRandomID("t")
	ref := contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID}
	if err := sl.CreateThread(ctx, ref); err != nil {
		t.Fatalf("CreateThread: %v", err)
	}

	assertParity := func(label string, want bool) {
		t.Helper()
		ch, err := ReadContext(ctx, es, ref)
		if err != nil {
			t.Fatalf("%s ReadContext: %v", label, err)
		}
		recs := make([]contracts.RawJSON, len(ch.Records))
		for i := range ch.Records {
			recs[i] = ch.Records[i].Record
		}
		gotRef := len(PendingToolCalls(recs)) > 0
		gotFast, err := hasPendingToolCallsFast(ctx, es, ref)
		if err != nil {
			t.Fatalf("%s hasPendingToolCallsFast: %v", label, err)
		}
		if gotRef != want || gotFast != want {
			t.Fatalf("%s mismatch: want=%v ref=%v fast=%v", label, want, gotRef, gotFast)
		}
	}

	// Empty thread
	assertParity("empty", false)

	// Plain assistant turn
	if _, err := sl.PostEvent(ctx, ref, contracts.NewEvent{
		Type:    "agent.message",
		Affects: "context",
		Body:    contracts.RawJSON(`{"record":{"message_id":"m1","turn_id":"t1","message":{"role":"assistant","content":[{"type":"text","text":"hi"}]}}}`),
	}); err != nil {
		t.Fatalf("post plain: %v", err)
	}
	assertParity("plain", false)

	// Pending tool call
	if _, err := sl.PostEvent(ctx, ref, contracts.NewEvent{
		Type:    "agent.message",
		Affects: "context",
		Body:    contracts.RawJSON(`{"record":{"message_id":"m2","turn_id":"t2","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_1","name":"bash","arguments":{"command":"echo 1"}}]}}}`),
	}); err != nil {
		t.Fatalf("post pending toolCall: %v", err)
	}
	assertParity("pending_toolCall", true)

	// Settled tool call
	if _, err := sl.PostEvent(ctx, ref, contracts.NewEvent{
		Type:    "agent.tool_result",
		Affects: "context",
		Body:    contracts.RawJSON(`{"record":{"message_id":"m3","turn_id":"t2","message":{"role":"toolResult","toolCallId":"call_1","content":[{"type":"text","text":"1"}]}}}`),
	}); err != nil {
		t.Fatalf("post toolResult: %v", err)
	}
	assertParity("settled_toolCall", false)

	// Compacted base carrying an unsettled assistant toolCall followed by settled_at fallback check
	if _, err := sl.PostEvent(ctx, ref, contracts.NewEvent{
		Type:    "agent.thread_context_compacted",
		Affects: "base",
		Body: contracts.RawJSON(`{"operation":{"kind":"compaction","id":"cmp_1"},"context":[{"kind":"record","record":{"message_id":"m_base","turn_id":"t3","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_base","name":"bash","arguments":{"command":"echo 2"}}]}}}]}`),
	}); err != nil {
		t.Fatalf("post compacted base: %v", err)
	}
	assertParity("compacted_pending_base", true)

	// Tool result after BaseSeq settling the toolCall inside compacted BaseSeq (tests BaseSeq fallback)
	if _, err := sl.PostEvent(ctx, ref, contracts.NewEvent{
		Type:    "agent.tool_result",
		Affects: "context",
		Body:    contracts.RawJSON(`{"record":{"message_id":"m_res_base","turn_id":"t3","message":{"role":"toolResult","toolCallId":"call_base","content":[{"type":"text","text":"2"}]}}}`),
	}); err != nil {
		t.Fatalf("post base toolResult: %v", err)
	}
	assertParity("compacted_settled_base", false)

	// String content assistant message + record:null skip
	if _, err := sl.PostEvent(ctx, ref, contracts.NewEvent{
		Type:    "agent.message",
		Affects: "context",
		Body:    contracts.RawJSON(`{"record":{"message_id":"m_str","turn_id":"t4","message":{"role":"assistant","content":"plain string"}}}`),
	}); err != nil {
		t.Fatalf("post string content: %v", err)
	}
	if _, err := sl.PostEvent(ctx, ref, contracts.NewEvent{
		Type:    "agent.message",
		Affects: "context",
		Body:    contracts.RawJSON(`{"record":null}`),
	}); err != nil {
		t.Fatalf("post null record: %v", err)
	}
	assertParity("string_content_and_null_record", false)

	// >32 consecutive toolResults settling calls in an earlier assistant turn (tests lim=32 fallback)
	if _, err := sl.PostEvent(ctx, ref, contracts.NewEvent{
		Type:    "agent.message",
		Affects: "context",
		Body:    contracts.RawJSON(`{"record":{"message_id":"m_many","turn_id":"t5","message":{"role":"assistant","content":[{"type":"toolCall","id":"call_open","name":"bash","arguments":{"command":"echo 3"}},{"type":"toolCall","id":"call_done","name":"bash","arguments":{"command":"echo 4"}}]}}}`),
	}); err != nil {
		t.Fatalf("post multi toolCall: %v", err)
	}
	for i := 0; i < 34; i++ {
		if _, err := sl.PostEvent(ctx, ref, contracts.NewEvent{
			Type:    "agent.tool_result",
			Affects: "context",
			Body:    contracts.RawJSON(`{"record":{"message_id":"m_tr_` + string(rune('a'+i%26)) + `","turn_id":"t5","message":{"role":"toolResult","toolCallId":"call_done","content":[{"type":"text","text":"ok"}]}}}`),
		}); err != nil {
			t.Fatalf("post toolResult %d: %v", i, err)
		}
	}
	assertParity("gt32_tool_results_pending_fallback", true)
}

func TestBuiltinAuthConsoleGroupAndKeyQueries(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()

	bp, err := NewBuiltinAuthProvider(db, []byte("builtin-signing-secret-32-bytes!"), nil)
	if err != nil {
		t.Fatalf("NewBuiltinAuthProvider: %v", err)
	}

	u1Email := newRandomID("owner") + "@example.com"
	u1, _, err := bp.CreateUser(ctx, u1Email, "strongpass123", "")
	if err != nil {
		t.Fatalf("CreateUser u1: %v", err)
	}
	u2Email := newRandomID("member") + "@example.com"
	u2, _, err := bp.CreateUser(ctx, u2Email, "strongpass123", "")
	if err != nil {
		t.Fatalf("CreateUser u2: %v", err)
	}

	profile, groups, err := bp.GetUserProfile(ctx, u1.UserID)
	if err != nil {
		t.Fatalf("GetUserProfile: %v", err)
	}
	if profile.Email != u1Email || len(groups) != 1 || groups[0].GroupID != u1.GroupID || groups[0].Role != "owner" {
		t.Fatalf("unexpected profile/groups: %+v %+v", profile, groups)
	}

	newGrp, err := bp.CreateGroup(ctx, u1.UserID, "Research Team")
	if err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	if newGrp.GroupName != "Research Team" || newGrp.Role != "owner" {
		t.Fatalf("unexpected newGrp: %+v", newGrp)
	}
	_, groupsAfter, err := bp.GetUserProfile(ctx, u1.UserID)
	if err != nil || len(groupsAfter) != 2 {
		t.Fatalf("expected 2 groups after CreateGroup, got %+v err=%v", groupsAfter, err)
	}

	// AddGroupMember rejects invalid roles, unknown email (404), and duplicate members (409).
	if _, err := bp.AddGroupMember(ctx, newGrp.GroupID, u2Email, "owner"); err == nil {
		t.Fatalf("expected error assigning owner role via AddGroupMember")
	}
	if _, err := bp.AddGroupMember(ctx, newGrp.GroupID, "missing@example.com", "member"); err == nil {
		t.Fatalf("expected 404 adding nonexistent user")
	}
	mem, err := bp.AddGroupMember(ctx, newGrp.GroupID, u2Email, "admin")
	if err != nil {
		t.Fatalf("AddGroupMember: %v", err)
	}
	if mem.UserID != u2.UserID || mem.Role != "admin" || mem.Email != u2Email {
		t.Fatalf("unexpected member view: %+v", mem)
	}
	if _, err := bp.AddGroupMember(ctx, newGrp.GroupID, u2Email, "member"); err == nil {
		t.Fatalf("expected 409 adding duplicate member")
	}

	members, err := bp.ListGroupMembers(ctx, newGrp.GroupID)
	if err != nil || len(members) != 2 {
		t.Fatalf("expected 2 members in %s, got %+v err=%v", newGrp.GroupID, members, err)
	}

	// ListAPIKeys isolates groups and exposes revoked_at without secrets.
	k1, err := bp.CreateAPIKey(ctx, newGrp.GroupID, u1.UserID, "key-one", 0)
	if err != nil {
		t.Fatalf("CreateAPIKey k1: %v", err)
	}
	k2, err := bp.CreateAPIKey(ctx, u1.GroupID, u1.UserID, "key-other-group", 0)
	if err != nil {
		t.Fatalf("CreateAPIKey k2: %v", err)
	}
	if err := bp.RevokeAPIKey(ctx, newGrp.GroupID, k1.KeyID); err != nil {
		t.Fatalf("RevokeAPIKey k1: %v", err)
	}

	listedNew, err := bp.ListAPIKeys(ctx, newGrp.GroupID)
	if err != nil || len(listedNew) != 1 || listedNew[0].KeyID != k1.KeyID || listedNew[0].RevokedAt == 0 {
		t.Fatalf("unexpected listed keys for newGrp: %+v err=%v", listedNew, err)
	}
	listedOrig, err := bp.ListAPIKeys(ctx, u1.GroupID)
	if err != nil || len(listedOrig) != 1 || listedOrig[0].KeyID != k2.KeyID || listedOrig[0].RevokedAt != 0 {
		t.Fatalf("unexpected listed keys for orig group: %+v err=%v", listedOrig, err)
	}
}

// A model config update that names only some fields keeps the rest, and an address a
// model call could never use is refused when it is saved, not when a session fails.
func TestModelConfigPartialUpdateAndAddressValidation(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()
	mc, err := NewModelConfigStore(db, []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	grp := "grp_" + newRandomID("m")
	off := false
	if _, err := mc.Put(ctx, grp, ModelConfigInput{
		ModelAlias: "m", ProviderType: "openai-completions", UpstreamModel: "old", BaseURL: "https://llm.example.com/v1",
		APIKey: "sk-secret", ThinkingLevel: "high", Headers: map[string]string{"x-a": "1"}, Enabled: &off,
	}); err != nil {
		t.Fatal(err)
	}
	view, err := mc.Put(ctx, grp, ModelConfigInput{ModelAlias: "m", UpstreamModel: "new"})
	if err != nil {
		t.Fatalf("partial update: %v", err)
	}
	if view.UpstreamModel != "new" || view.ProviderType != "openai-completions" || view.BaseURL != "https://llm.example.com/v1" ||
		view.ThinkingLevel != "high" || view.Headers["x-a"] != "1" || view.Enabled || !view.HasAPIKey {
		t.Fatalf("partial update reset other fields: %+v", view)
	}

	for _, addr := range []string{"", "llm.example.com", "file:///etc/passwd", "ftp://llm.example.com", "http://", "http://:8080/v1", "http://host:80:80/v1", "http://host:99999/v1"} {
		_, err := mc.Put(ctx, grp, ModelConfigInput{ModelAlias: "new-" + newRandomID("a"), UpstreamModel: "x", BaseURL: addr, APIKey: "k"})
		var invalid *InvalidInputError
		if !errors.As(err, &invalid) {
			t.Errorf("base_url %q: err = %v, want InvalidInputError", addr, err)
		}
	}
	for _, addr := range []string{"http://host.docker.internal:11434/v1/", "http://[::1]:11434/v1", "HTTPS://Example.com"} {
		if _, err := mc.Put(ctx, grp, ModelConfigInput{ModelAlias: "ok-" + newRandomID("a"), UpstreamModel: "x", BaseURL: addr, APIKey: "k"}); err != nil {
			t.Errorf("base_url %q was refused: %v", addr, err)
		}
	}

	// A row saved before addresses were validated can still be switched off.
	if _, err := db.ExecContext(ctx, `UPDATE model_configs SET base_url = '' WHERE group_id = ? AND model_alias = 'm'`, grp); err != nil {
		t.Fatal(err)
	}
	if view, err := mc.Put(ctx, grp, ModelConfigInput{ModelAlias: "m", Enabled: &off}); err != nil || view.Enabled {
		t.Errorf("disabling a config with an old empty address: %+v, %v", view, err)
	}
}

// A user message is listed with the blocks it was posted with: an image stays an image.
func TestAPostedImageIsListedAsAnImage(t *testing.T) {
	posted := []any{
		map[string]any{"type": "text", "text": "what is this?"},
		map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "aGk="}},
	}
	got, _ := json.Marshal(cmaContentFromMessage(posted))
	if want := `[{"text":"what is this?","type":"text"},{"source":{"data":"aGk=","media_type":"image/png","type":"base64"},"type":"image"}]`; string(got) != want {
		t.Errorf("listed as %s, want %s", got, want)
	}
}

func TestATakenMessageIsListedAsPosted(t *testing.T) {
	posted := `[{"type":"text","text":"[img] look"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}]`
	record := `{"message_id":"msg-user-v1-1","turn_id":"t1","message":{"role":"user","content":[{"type":"text","text":"<system-reminder>\nattachments\n</system-reminder>\n\n[img] look"},{"type":"image","data":"QUJD","mimeType":"image/png"}]}}`
	plain := `[{"type":"text","text":"plain"}]`
	rows := []contracts.StoredEvent{
		{Seq: 1, Type: "user.message", Body: contracts.RawJSON(`{"content":` + posted + `}`)},
		{Seq: 2, Type: "user.message", Body: contracts.RawJSON(`{"input_event_id":"sevt_1","record":` + record + `,"content":` + posted + `}`)},
		{Seq: 3, Type: "user.message", Body: contracts.RawJSON(`{"content":` + plain + `}`)},
		{Seq: 4, Type: "user.message", Body: contracts.RawJSON(`{"input_event_id":"sevt_3","record":{"message_id":"msg-user-v1-3","turn_id":"t2","message":{"role":"user","content":` + plain + `}}}`)},
	}
	listed := func(p *Projector) map[string]string {
		out := map[string]string{}
		for _, it := range p.project(rows) {
			if it.event["type"] == "user.message" {
				b, _ := json.Marshal(it.event["content"])
				out[it.event["id"].(string)] = string(b)
			}
		}
		return out
	}
	canon := func(s string) string {
		var v any
		_ = json.Unmarshal([]byte(s), &v)
		b, _ := json.Marshal(v)
		return string(b)
	}
	got := listed(newProjector(nil, nil))
	if got["sevt_1"] != canon(posted) {
		t.Errorf("the image message is listed as %s, want what was posted %s", got["sevt_1"], canon(posted))
	}
	if got["sevt_3"] != canon(plain) {
		t.Errorf("the text message is listed as %s, want %s", got["sevt_3"], canon(plain))
	}
	rw := &rewriteSet{hidden: map[string]bool{}, redacted: map[string]bool{"msg-user-v1-1": true}, replaced: map[string]map[string]any{}}
	if got := listed(newProjector(rw, nil)); got["sevt_1"] != `[{"type":"redacted"}]` {
		t.Errorf("a redacted message is listed as %s", got["sevt_1"])
	}
}

// A turn that ends retries_exhausted is listed with a session.error. Its type is unknown_error,
// unless the server gave the error a type of its own that tells the client what to do.
func TestAnExhaustedTurnListsTheTypeTheServerGaveItsError(t *testing.T) {
	for stored, want := range map[string]string{
		`{"type":"server_error","message":"model call failed"}`:                      "unknown_error",
		`{"type":"harness_not_installed_error","message":"the harness x@1 is gone"}`: "harness_not_installed_error",
		`"a plain message"`: "unknown_error",
	} {
		rows := []contracts.StoredEvent{{Seq: 1, Type: "session.status_idle", Body: contracts.RawJSON(`{"stop_reason":{"type":"retries_exhausted"},"error":` + stored + `}`)}}
		var got []string
		for _, it := range newProjector(nil, nil).project(rows) {
			if it.event["type"] == "session.error" {
				got = append(got, it.event["error"].(map[string]any)["type"].(string))
			}
		}
		if len(got) != 1 || got[0] != want {
			t.Errorf("an idle with the error %s is listed with session.error types %v, want [%s]", stored, got, want)
		}
	}
}

func TestTheStoreKeepsWhatWasPostedBesideAUserRecord(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()
	es := NewEventStore(db, nil)
	sl := NewSessionLog(es, SessionLogOptions{Doorbell: NewLocalDoorbell()})
	ref := contracts.ThreadRef{SessionID: "sess_posted_" + newRandomID("t"), ThreadID: contracts.MainThreadID}
	if err := sl.CreateThread(ctx, ref); err != nil {
		t.Fatal(err)
	}
	now, err := es.Now(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE run_leases SET epoch = 1, owner = 'runner-1', lease_until = ? WHERE session_id = ? AND thread_id = ?`, now+60_000, ref.SessionID, ref.ThreadID); err != nil {
		t.Fatal(err)
	}
	w := sl.Bind(ref, &contracts.Ownership{Kind: contracts.OwnershipThread, Generation: 1})

	posted := `[{"type":"text","text":"[img] look"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"QUJD"}}]`
	plain := `[{"type":"text","text":"plain"}]`
	img, err := sl.PostMessage(ctx, ref, contracts.RawJSON(posted))
	if err != nil {
		t.Fatal(err)
	}
	txt, err := sl.PostMessage(ctx, ref, contracts.RawJSON(plain))
	if err != nil {
		t.Fatal(err)
	}
	imgID, txtID := EventIDOf(img.Seq), EventIDOf(txt.Seq)
	record := `{"message_id":"msg-user-v1-` + strconv.FormatInt(img.Seq, 10) + `","turn_id":"t1","message":{"role":"user","content":[{"type":"text","text":"<system-reminder>\nattachments & paths\n</system-reminder>\n\n[img] look"},{"type":"image","data":"QUJD","mimeType":"image/png"}]}}`
	head, err := es.Head(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.AppendContext(ctx, head.ContextSeq, []contracts.NewEvent{{
		Type: "user.message", Affects: "context", DedupeKey: contracts.DedupeInputUse(ref.ThreadID, imgID),
		Body: contracts.RawJSON(`{"input_event_id":"` + imgID + `","record":` + record + `}`),
	}}); err != nil {
		t.Fatalf("AppendContext: %v", err)
	}
	if _, err := w.Append(ctx, []contracts.NewEvent{{
		Type: "user.message", Affects: "context", DedupeKey: contracts.DedupeInputUse(ref.ThreadID, txtID),
		Body: contracts.RawJSON(`{"input_event_id":"` + txtID + `","record":{"message_id":"msg-user-` + strconv.FormatInt(txt.Seq, 10) + `","turn_id":"t2","message":{"role":"user","content":` + plain + `}}}`),
	}}, contracts.AppendOptions{}); err != nil {
		t.Fatalf("Append: %v", err)
	}

	rows, err := es.Read(ctx, ref, contracts.EventQuery{Types: []string{"user.message"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, row := range rows {
		var b struct {
			InputEventID string          `json:"input_event_id"`
			Content      json.RawMessage `json:"content"`
		}
		_ = json.Unmarshal(row.Body, &b)
		switch b.InputEventID {
		case imgID:
			if !sameJSON(b.Content, json.RawMessage(posted)) {
				t.Errorf("the image record's event carries %s, want what was posted", b.Content)
			}
			if !strings.Contains(string(row.Body), `"record":`+record) {
				t.Errorf("the record was not stored as written: %s", row.Body)
			}
		case txtID:
			if b.Content != nil {
				t.Errorf("a record that is the post got a copy: %s", row.Body)
			}
		}
	}

	page, err := ListEvents(ctx, sl, ref, ListEventsOptions{Dialect: contracts.DialectMA, Order: "asc"})
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]string{}
	for _, ev := range page.Data {
		if ev["type"] == "user.message" {
			b, _ := json.Marshal(ev["content"])
			listed[ev["id"].(string)] = string(b)
		}
	}
	for id, want := range map[string]string{imgID: posted, txtID: plain} {
		if !sameJSON(json.RawMessage(listed[id]), json.RawMessage(want)) {
			t.Errorf("user.message %s is listed as %s, want %s", id, listed[id], want)
		}
	}
}
