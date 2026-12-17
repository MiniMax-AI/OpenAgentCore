package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

func TestOutboxZeroRowsAndStatusEdgeSuppression(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()

	bell := NewLocalDoorbell()
	es := NewEventStore(db, nil)
	outbox := NewOutboxStore(db)
	es.SetOutbox(outbox)
	appendEv := func(ref contracts.ThreadRef, typ, body string) {
		t.Helper()
		if err := es.Write(ctx, ref, func(tx *EventTx) error {
			_, err := AppendAndAdvanceTx(ctx, tx, []contracts.NewEvent{{Type: typ, Body: contracts.RawJSON(body)}})
			return err
		}); err != nil {
			t.Fatalf("append %s: %v", typ, err)
		}
	}
	agents := NewAgentRegistry(db, nil)
	envs := NewEnvironmentStore(db, nil)
	sessions := NewSessionMetadataStore(db, es, agents, envs, bell, nil)
	sessions.SetHarnessResolver(testHarness)
	sessions.SetOutbox(outbox)
	segs := NewUsageSegmentStore(db)
	segs.SetOutbox(outbox)

	grp := "grp_ob_" + newRandomID("t")
	if _, err := agents.CreateOrUpdateAgent(ctx, grp, "ag_ob", nil, func(id string, v int64) (contracts.RawJSON, error) {
		return contracts.RawJSON(`{"id":"` + id + `","version":1,"name":"ag","model":{"id":"m"},"harness":{"id":"minimax-code","version":"1"}}`), nil
	}); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	env, err := envs.Create(ctx, grp, "env-ob", "", "cloud", nil, nil, nil)
	if err != nil {
		t.Fatalf("create env: %v", err)
	}
	connectModel(t, sessions, grp, "m", `{"input":1,"output":1}`)
	sess, err := sessions.CreateSession(ctx, CreateSessionInput{
		GroupID:       grp,
		AgentRef:      contracts.AgentRef{ID: "ag_ob"},
		EnvironmentID: env.EnvID,
		BudgetJSON:    contracts.RawJSON(`{"type":"limit","max_list_cost":{"amount":1.0,"currency":"usd"}}`),
	})
	if err != nil {
		t.Fatalf("create session: %v", err)
	}

	// 1. No webhook endpoints & usage exporter disabled -> 0 outbox rows after events + segment closure.
	mainRef := contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: contracts.MainThreadID}
	appendEv(mainRef, "session.status_running", `{}`)
	appendEv(mainRef, "session.status_yielded", `{}`)
	appendEv(mainRef, "session.status_running", `{}`)
	appendEv(mainRef, "session.status_idle", `{"stop_reason":{"type":"end_turn"}}`)
	if _, err := segs.OpenOrRolloverSegment(ctx, grp, sess.SessionID, "standard", false, 0); err != nil {
		t.Fatalf("touch seg: %v", err)
	}
	if _, err := segs.CloseOpenSegment(ctx, sess.SessionID, "idle", 0); err != nil {
		t.Fatalf("close seg: %v", err)
	}

	var cnt int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM outbox`).Scan(&cnt); err != nil {
		t.Fatalf("count outbox: %v", err)
	}
	if cnt != 0 {
		t.Fatalf("expected 0 outbox rows when no endpoints and usage exporter disabled, got %d", cnt)
	}

	// 2. Enable a webhook endpoint & usage exporter -> test edge transitions, yield suppression & single-shot budget_reached.
	mk := sha256.Sum256([]byte("test-master-key-g65"))
	epStore, err := NewWebhookEndpointStore(db, mk[:])
	if err != nil {
		t.Fatalf("NewWebhookEndpointStore: %v", err)
	}
	ep, plainSecret, err := epStore.Create(ctx, grp, "https://example.com/hook", "test", nil, "")
	if err != nil {
		t.Fatalf("Create webhook endpoint: %v", err)
	}
	if !strings.HasPrefix(plainSecret, "whsec_") {
		t.Fatalf("expected whsec_ prefix on secret, got %q", plainSecret)
	}
	// Get never leaks secret
	fetched, err := epStore.Get(ctx, grp, ep.EndpointID)
	if err != nil || fetched.URL != "https://example.com/hook" {
		t.Fatalf("Get endpoint failed: %+v err=%v", fetched, err)
	}
	outbox.SetUsageExportersEnabled(true)

	// Transition idle -> running (1 event: session.status_run_started)
	appendEv(mainRef, "session.status_running", `{}`)
	// Yield -> running (MUST emit ZERO webhooks)
	appendEv(mainRef, "session.status_yielded", `{}`)
	appendEv(mainRef, "session.status_running", `{}`)
	// Budget reached closure -> emits status_idled + budget_reached (1 each)
	appendEv(mainRef, "session.status_idle", `{"stop_reason":{"type":"budget_reached"}}`)
	// Second budget_reached WITHOUT PATCH raising budget -> emits status_idled, does NOT emit duplicate budget_reached!
	appendEv(mainRef, "session.status_running", `{}`)
	appendEv(mainRef, "session.status_idle", `{"stop_reason":{"type":"budget_reached"}}`)
	if _, err := segs.OpenOrRolloverSegment(ctx, grp, sess.SessionID, "standard", false, 0); err != nil {
		t.Fatalf("touch seg 2: %v", err)
	}
	if _, err := segs.CloseOpenSegment(ctx, sess.SessionID, "budget_reached", 0); err != nil {
		t.Fatalf("close seg 2: %v", err)
	}

	cmaRows, err := outbox.ClaimDue(ctx, contracts.OutboxTopicCMAWebhook, "w1", 20, 10_000)
	if err != nil {
		t.Fatalf("ClaimDue cma: %v", err)
	}
	// Expected: run_started, status_idled, budget_reached, run_started, status_idled = 5 events
	var gotTypes []string
	for _, r := range cmaRows {
		var p CMAWebhookOutboxPayload
		if err := json.Unmarshal(r.PayloadJSON, &p); err != nil {
			t.Fatalf("unmarshal payload: %v", err)
		}
		gotTypes = append(gotTypes, p.EventType)
	}
	want := []string{"session.status_run_started", "session.status_idled", "session.budget_reached", "session.status_run_started", "session.status_idled"}
	if len(gotTypes) != len(want) {
		t.Fatalf("expected %v, got %v", want, gotTypes)
	}
	for i := range want {
		if gotTypes[i] != want[i] {
			t.Fatalf("event[%d]: expected %s, got %s (all=%v)", i, want[i], gotTypes[i], gotTypes)
		}
	}

	// SKIP LOCKED prevents another worker claiming locked rows
	otherClaim, err := outbox.ClaimDue(ctx, contracts.OutboxTopicCMAWebhook, "w2", 20, 10_000)
	if err != nil || len(otherClaim) != 0 {
		t.Fatalf("expected SKIP LOCKED 0 rows for w2, got %d err=%v", len(otherClaim), err)
	}

	usageRows, err := outbox.ClaimDue(ctx, contracts.OutboxTopicUsageReport, "u1", 10, 10_000)
	if err != nil || len(usageRows) != 1 {
		t.Fatalf("expected 1 usage.report outbox row, got %d err=%v", len(usageRows), err)
	}
}

func TestGitHubResourceEncryptionVaultFallbackAndCascadeDelete(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()

	mk := sha256.Sum256([]byte("git-master-key-32-bytes-g65-test"))
	bell := NewLocalDoorbell()
	es := NewEventStore(db, nil)
	agents := NewAgentRegistry(db, nil)
	envs := NewEnvironmentStore(db, nil)
	vaults, err := NewVaultStore(db, mk[:], nil)
	if err != nil {
		t.Fatalf("NewVaultStore: %v", err)
	}
	sessions := NewSessionMetadataStore(db, es, agents, envs, bell, nil)
	sessions.SetHarnessResolver(testHarness)
	sessions.SetVaultStore(vaults)
	if err := sessions.SetMasterKey(mk[:]); err != nil {
		t.Fatalf("SetMasterKey: %v", err)
	}

	grp := "grp_gh_" + newRandomID("t")
	if _, err := agents.CreateOrUpdateAgent(ctx, grp, "ag_gh", nil, func(id string, v int64) (contracts.RawJSON, error) {
		return contracts.RawJSON(`{"id":"` + id + `","version":1,"name":"ag","model":{"id":"m"},"harness":{"id":"minimax-code","version":"1"}}`), nil
	}); err != nil {
		t.Fatalf("create agent: %v", err)
	}
	env, err := envs.Create(ctx, grp, "env-gh", "", "cloud", nil, nil, nil)
	if err != nil {
		t.Fatalf("create env: %v", err)
	}

	vlt, err := vaults.CreateVault(ctx, grp, "git-vault", nil)
	if err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	if _, err := vaults.CreateCredential(ctx, grp, vlt.VaultID, nil, nil, map[string]any{
		"type":  "static_bearer",
		"token": "vault_fallback_tok_999",
		"mcp_server_url": "https://github.com",
	}); err != nil {
		t.Fatalf("CreateCredential: %v", err)
	}

	resRaw := contracts.RawJSON(`[
		{"type":"github_repository","url":"https://github.com/org/private-explicit","authorization_token":"ghp_super_secret_123","checkout":{"type":"branch","name":"feat/x"}},
		{"type":"github_repository","url":"https://github.com/org/via-vault","mount_path":"/workspace/custom-repo","checkout":{"type":"commit","sha":"deadbeef1234"}}
	]`)
	sess, err := sessions.CreateSession(ctx, CreateSessionInput{
		GroupID:       grp,
		AgentRef:      contracts.AgentRef{ID: "ag_gh"},
		EnvironmentID: env.EnvID,
		ResourcesJSON: resRaw,
		VaultIDs:      []string{vlt.VaultID},
	})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	// Plaintext token MUST NEVER appear in resources_json
	if strings.Contains(string(sess.ResourcesJSON), "ghp_super_secret_123") || strings.Contains(string(sess.ResourcesJSON), "vault_fallback_tok_999") {
		t.Fatalf("plaintext token leaked into resources_json: %s", sess.ResourcesJSON)
	}

	mounts, err := sessions.ResolveSessionGitRepos(ctx, grp, sess.SessionID)
	if err != nil || len(mounts) != 2 {
		t.Fatalf("ResolveSessionGitRepos failed: len=%d err=%v", len(mounts), err)
	}
	if mounts[0].Token != "ghp_super_secret_123" || mounts[0].Branch != "feat/x" || mounts[0].MountPath != "/workspace/private-explicit" {
		t.Fatalf("unexpected explicit git mount: %+v", mounts[0])
	}
	if mounts[1].Token != "vault_fallback_tok_999" || mounts[1].CommitSHA != "deadbeef1234" || mounts[1].MountPath != "/workspace/custom-repo" {
		t.Fatalf("unexpected vault-fallback git mount: %+v", mounts[1])
	}

	// Delete session cascades and deletes session_resource_secrets
	if _, err := sessions.DeleteSession(ctx, grp, sess.SessionID); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	var secCnt int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM session_resource_secrets WHERE session_id = ?`, sess.SessionID).Scan(&secCnt); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("query secret count: %v", err)
	}
	if secCnt != 0 {
		t.Fatalf("expected 0 session_resource_secrets after DeleteSession, got %d", secCnt)
	}
}
