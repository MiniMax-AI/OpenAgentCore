package store

import (
	"context"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// A session's files live with the dispatcher home that ran its sandbox. The session goes
// back there while that home is alive, and moves on, told about it, once the home is gone.
func TestASessionStaysWithTheHomeThatHasItsFiles(t *testing.T) {
	ctx := context.Background()
	db, es := openScratchMySQL(t)
	bell := NewLocalDoorbell()
	sl := NewSessionLog(es, SessionLogOptions{Doorbell: bell})
	ag := NewAgentRegistry(db, nil)
	envs := NewEnvironmentStore(db, nil)
	sm := NewSessionMetadataStore(db, es, ag, envs, bell, nil)
	sm.SetHarnessResolver(testHarness)
	env, err := envs.Create(ctx, "g1", "env", "", "cloud", nil, contracts.RawJSON(`{"type":"unrestricted"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ag.PutAgent(ctx, "g1", "ag1", 1, contracts.RawJSON(`{"id":"ag1","version":1,"name":"a1","harness":{"id":"minimax-code","version":"0.2.0-beta.7"},"model":{"id":"default"}}`)); err != nil {
		t.Fatal(err)
	}
	wq := NewWorkQueue(db, es, sl, bell, WorkQueueOptions{WorkSecret: []byte("0123456789abcdef0123456789abcdef")})
	wq.SetCluster(NewClusterRegistry(db))
	sess, err := sm.CreateSession(ctx, CreateSessionInput{GroupID: "g1", AgentRef: contracts.AgentRef{ID: "ag1"}, EnvironmentID: env.EnvID, ModelAlias: "default"})
	if err != nil {
		t.Fatal(err)
	}
	main := contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: contracts.MainThreadID}
	if wrote, err := sl.Bind(main, nil).RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use",
		Body: contracts.RawJSON(`{"tool_use_id":"tu_1","name":"bash","tool_name":"bash","input":{"command":"echo hi"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
	}); err != nil || !wrote {
		t.Fatalf("RequestTool: wrote=%v err=%v", wrote, err)
	}

	homeA := contracts.WorkPollScope{Provider: "docker", Home: "docker:host-a:default"}
	homeB := contracts.WorkPollScope{Provider: "docker", Home: "docker:host-b:default"}
	poll := func(owner string, scope contracts.WorkPollScope) *contracts.WorkItem {
		t.Helper()
		item, err := wq.PollScoped(ctx, owner, 0, 0, 0, scope)
		if err != nil {
			t.Fatalf("poll as %s: %v", owner, err)
		}
		return item
	}
	stop := func(item *contracts.WorkItem) {
		t.Helper()
		if _, err := wq.Stop(ctx, item.WorkID, item.Secret); err != nil {
			t.Fatalf("stop: %v", err)
		}
	}

	first := poll("disp-a", homeA)
	if first == nil || first.PreviousHome != "" {
		t.Fatalf("first sandbox: got %+v, want a work item with no previous home", first)
	}
	stop(first)

	if got := poll("disp-b", homeB); got != nil {
		t.Fatalf("home B took a session whose files are on a live home A: %+v", got)
	}
	back := poll("disp-a", homeA)
	if back == nil || back.PreviousHome != "" {
		t.Fatalf("home A did not get its session back as its own: %+v", back)
	}
	stop(back)

	// Home A is not heard from any more.
	if _, err := db.ExecContext(ctx, `UPDATE cluster_instances SET last_heartbeat_ms = last_heartbeat_ms - ? WHERE instance_id = 'disp-a'`, clusterPruneAfterMs+1_000); err != nil {
		t.Fatal(err)
	}
	moved := poll("disp-b", homeB)
	if moved == nil || moved.PreviousHome != homeA.Home {
		t.Fatalf("home B did not take over from a home that is gone: %+v", moved)
	}

	// The sandbox on home B did not start, so the session was not told. The next attempt
	// is still a move.
	stop(moved)
	moved = poll("disp-b", homeB)
	if moved == nil || moved.PreviousHome != homeA.Home {
		t.Fatalf("a second attempt on home B forgot that the session moved: %+v", moved)
	}

	// What the dispatcher of home B then reports reaches the session once.
	for range 2 {
		if err := wq.ReportDegradedRebuild(ctx, sess.SessionID, moved.Generation, contracts.RebuildWorkspaceLost); err != nil {
			t.Fatal(err)
		}
	}
	var notices int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE session_id = ? AND type = 'system.message' AND body LIKE '%/workspace is empty%'`, sess.SessionID).Scan(&notices); err != nil {
		t.Fatal(err)
	}
	if notices != 1 {
		t.Fatalf("lost-workspace notices: got %d, want 1", notices)
	}

	// Once told, the session's files are on home B.
	stop(moved)
	settled := poll("disp-b", homeB)
	if settled == nil || settled.PreviousHome != "" {
		t.Fatalf("home B still treats its session as moved: %+v", settled)
	}

	// A deleted session's files can only be removed where they are.
	stop(settled)
	if _, err := db.ExecContext(ctx, `UPDATE session_metadata SET deleted_at = 1 WHERE session_id = ?`, sess.SessionID); err != nil {
		t.Fatal(err)
	}
	for owner, want := range map[string]int{"docker:host-b:default": 1, "docker:host-c:default": 0} {
		dels, err := wq.PendingDeletesScoped(ctx, 10, contracts.WorkPollScope{Home: owner})
		if err != nil {
			t.Fatal(err)
		}
		if len(dels) != want {
			t.Fatalf("pending deletes for %s: got %d, want %d", strings.Split(owner, ":")[1], len(dels), want)
		}
	}
}
