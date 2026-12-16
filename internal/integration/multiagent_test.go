package integration_test

import (
	"context"
	"net/http"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/runner"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

func TestMultiagentThreadsOutcomesBudgetsAndSegmentsHTTP(t *testing.T) {
	ctx := context.Background()
	st := newTestStack(t, nil)

	u, _, err := st.builtin.CreateUser(ctx, "g6-ma@example.com", "pass1234", "grp_g6_ma")
	if err != nil {
		t.Fatal(err)
	}
	k, err := st.builtin.CreateAPIKey(ctx, "grp_g6_ma", u.UserID, "g6-ma-key", 0)
	if err != nil {
		t.Fatal(err)
	}
	apiKey := k.PlainKey

	// Create worker + coordinator agents and environment.
	connectModel(t, st, "grp_g6_ma", "claude-sonnet-4-5")
	code, _, workerAg, raw := httpJSON(t, "POST", st.srv.URL+"/v1/agents", apiKey, nil, map[string]any{
		"name":  "ma-worker",
		"model": "claude-sonnet-4-5",
	})
	if code != http.StatusOK {
		t.Fatalf("create worker agent: %d %s", code, raw)
	}
	workerID := workerAg["id"].(string)

	code, _, coordAg, raw := httpJSON(t, "POST", st.srv.URL+"/v1/agents", apiKey, nil, map[string]any{
		"name":  "ma-coordinator",
		"model": "claude-sonnet-4-5",
		"multiagent": map[string]any{
			"type":   "coordinator",
			"agents": []string{workerID},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("create coordinator agent: %d %s", code, raw)
	}
	coordID := coordAg["id"].(string)
	// This test writes the session's events itself. With the model disconnected again, no
	// turn runs beside it.
	if err := st.models.Delete(ctx, "grp_g6_ma", "claude-sonnet-4-5"); err != nil {
		t.Fatal(err)
	}

	code, _, envObj, raw := httpJSON(t, "POST", st.srv.URL+"/v1/environments", apiKey, nil, map[string]any{
		"name":        "ma-env",
		"config_type": "cloud",
	})
	if code != http.StatusOK {
		t.Fatalf("create env: %d %s", code, raw)
	}
	envID := envObj["id"].(string)

	// Create primary session with budget + initial_events (user.define_outcome).
	code, _, sessObj, raw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", apiKey, nil, map[string]any{
		"agent":          coordID,
		"environment_id": envID,
		"title":          "Primary Multiagent Session",
		"budget": map[string]any{
			"type":               "limit",
			"max_tokens":         100,
			"max_active_seconds": 60,
		},
		"initial_events": []map[string]any{
			{
				"type":           "user.define_outcome",
				"description":    "Build helper module",
				"rubric":         map[string]any{"type": "text", "content": "Unit tests must pass"},
				"max_iterations": 4,
			},
		},
	})
	if code != http.StatusOK {
		t.Fatalf("create primary session: %d %s", code, raw)
	}
	sessID := sessObj["id"].(string)

	// Verify outcome_evaluations on session + GET /v1/sessions/{id}/outcomes & /{oid}.
	oeList, ok := sessObj["outcome_evaluations"].([]any)
	if !ok || len(oeList) != 1 {
		t.Fatalf("expected 1 outcome_evaluation on session create, got %s", raw)
	}
	oid := oeList[0].(map[string]any)["outcome_id"].(string)

	code, _, outList, raw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sessID+"/outcomes", apiKey, nil, nil)
	if code != http.StatusOK || len(outList["data"].([]any)) != 1 {
		t.Fatalf("GET outcomes failed: %d %s", code, raw)
	}
	code, _, outOne, raw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sessID+"/outcomes/"+oid, apiKey, nil, nil)
	if code != http.StatusOK || outOne["outcome_id"] != oid || outOne["result"] != "pending" {
		t.Fatalf("GET outcome %s failed: %d %s", oid, code, raw)
	}

	// Second user.define_outcome while first is active conflicts (409).
	code, _, _, raw = httpJSON(t, "POST", st.srv.URL+"/cma/v1/sessions/"+sessID+"/events", apiKey, nil, map[string]any{
		"events": []map[string]any{
			{
				"type":        "user.define_outcome",
				"description": "Duplicate outcome",
				"rubric":      map[string]any{"type": "text", "content": "nope"},
			},
		},
	})
	if code != http.StatusConflict {
		t.Fatalf("expected 409 defining second active outcome, got %d %s", code, raw)
	}

	// Complete first outcome cleanly and define a new outcome using /cma/v1 with text rubric or file rubric.
	mainRef := contracts.ThreadRef{SessionID: sessID, ThreadID: contracts.MainThreadID}
	_, _ = st.sl.PostEvent(ctx, mainRef, contracts.NewEvent{
		Type: "span.outcome_evaluation_end",
		Body: contracts.RawJSON(`{"outcome_id":"` + oid + `","iteration":0,"result":"satisfied","explanation":"done","usage":{"input_tokens":10,"output_tokens":5}}`),
	})
	code, _, outDone, raw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sessID+"/outcomes/"+oid, apiKey, nil, nil)
	if code != http.StatusOK || outDone["result"] != "satisfied" {
		t.Fatalf("expected satisfied outcome, got %d %s", code, raw)
	}

	// Seed a hidden grader thread + public child thread and verify /threads API isolation & archive.
	graderRef := contracts.ThreadRef{SessionID: sessID, ThreadID: "ograd_" + oid + "_0"}
	if err := st.sl.CreateThread(ctx, graderRef); err != nil {
		t.Fatal(err)
	}
	childID := "sthr_toolu_sub1"
	childRef := contracts.ThreadRef{SessionID: sessID, ThreadID: childID}
	if err := st.sl.CreateThread(ctx, childRef); err != nil {
		t.Fatal(err)
	}
	if _, err := st.sl.PostEvent(ctx, childRef, contracts.NewEvent{
		Type:      "session.thread_created",
		DedupeKey: contracts.DedupeThreadCreated(childID),
		Body:      contracts.RawJSON(`{"parent_thread_id":"main","agent_name":"worker","agent":{"type":"agent","id":"` + workerID + `","version":1},"description":"run subtask"}`),
	}); err != nil {
		t.Fatal(err)
	}

	code, _, thrList, raw := httpJSON(t, "GET", st.srv.URL+"/cma/v1/sessions/"+sessID+"/threads", apiKey, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET threads: %d %s", code, raw)
	}
	thrData := thrList["data"].([]any)
	if len(thrData) != 2 || thrData[0].(map[string]any)["id"] != "main" || thrData[1].(map[string]any)["id"] != childID {
		t.Fatalf("expected only main + child (never ograd_*), got %s", raw)
	}

	// Hidden grader retrieval / archive / events must 404.
	code, _, _, raw = httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sessID+"/threads/"+graderRef.ThreadID, apiKey, nil, nil)
	if code != http.StatusNotFound {
		t.Fatalf("expected 404 for hidden grader thread, got %d %s", code, raw)
	}
	code, _, _, raw = httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sessID+"/threads/"+childID+"/events", apiKey, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("GET child thread events: %d %s", code, raw)
	}

	// Interrupt fanout hits both child & grader before archiving.
	code, _, _, raw = httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sessID+"/events", apiKey, nil, map[string]any{
		"events": []map[string]any{{"type": "user.interrupt"}},
	})
	if code != http.StatusOK {
		t.Fatalf("POST fanout interrupt: %d %s", code, raw)
	}
	if gevs, _ := st.es.Read(ctx, graderRef, contracts.EventQuery{Types: []string{"user.interrupt"}}); len(gevs) != 1 {
		t.Fatalf("expected fanout interrupt on grader thread, got %d", len(gevs))
	}

	// Archive child thread.
	code, _, archThr, raw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sessID+"/threads/"+childID+"/archive", apiKey, nil, nil)
	if code != http.StatusOK || archThr["status"] != "terminated" || archThr["archived_at"] == nil {
		t.Fatalf("archive child thread failed: %d %s", code, raw)
	}

	// Runtime segment + Budget exceedance & raise & /v1/usage/segments.
	if _, err := st.usageSegs.OpenOrRolloverSegment(ctx, "grp_g6_ma", sessID, "standard", false, 1000); err != nil {
		t.Fatal(err)
	}
	if _, err := st.usageSegs.CloseOpenSegment(ctx, sessID, "session_idle", 2500); err != nil {
		t.Fatal(err)
	}
	// Exceed the 100 token limit with one model request.
	_, _ = st.sl.PostEvent(ctx, mainRef, contracts.NewEvent{
		Type: "span.model_request_end",
		Body: contracts.RawJSON(`{"model_request_id":"mr_budget_1","model_usage":{"input_tokens":80,"output_tokens":40},"stop_reason":"end_turn"}`),
	})
	// Budget gate blocks new user.message until raised.
	code, _, _, raw = httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sessID+"/events", apiKey, nil, map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "blocked"}}}},
	})
	if code != http.StatusBadRequest || !strings.Contains(raw, "budget") {
		t.Fatalf("expected 400 budget exceeded error, got %d %s", code, raw)
	}
	// Lowering/not raising fails with budget_not_raised; raising succeeds.
	code, _, _, raw = httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sessID, apiKey, nil, map[string]any{
		"budget": map[string]any{"type": "limit", "max_tokens": 120},
	})
	if code != http.StatusBadRequest || !strings.Contains(raw, "budget_not_raised") {
		t.Fatalf("expected budget_not_raised, got %d %s", code, raw)
	}
	code, _, raisedSess, raw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sessID, apiKey, nil, map[string]any{
		"budget": map[string]any{"type": "limit", "max_tokens": 500, "max_active_seconds": 60},
	})
	if code != http.StatusOK || raisedSess["budget"] == nil {
		t.Fatalf("expected budget raised, got %d %s", code, raw)
	}

	// Usage segments API.
	code, _, segsRes, raw := httpJSON(t, "GET", st.srv.URL+"/v1/usage/segments?session_id="+sessID, apiKey, nil, nil)
	if code != http.StatusOK || len(segsRes["data"].([]any)) != 1 || int(segsRes["total_active_ms"].(float64)) != 1500 {
		t.Fatalf("GET /v1/usage/segments failed: %d %s", code, raw)
	}

	// Helper session with parent_session_id + filter + budget_create_only rejection.
	code, _, helperSess, raw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", apiKey, nil, map[string]any{
		"agent":             workerID,
		"environment_id":    envID,
		"parent_session_id": sessID,
		"title":             "Helper Session",
	})
	if code != http.StatusOK || helperSess["parent_session_id"] != sessID {
		t.Fatalf("create helper session failed: %d %s", code, raw)
	}
	helperID := helperSess["id"].(string)
	code, _, _, raw = httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+helperID, apiKey, nil, map[string]any{
		"budget": map[string]any{"type": "limit", "max_tokens": 100},
	})
	if code != http.StatusBadRequest || !strings.Contains(raw, "budget_create_only") {
		t.Fatalf("expected budget_create_only, got %d %s", code, raw)
	}
	code, _, helperList, raw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions?parent_session_id="+sessID, apiKey, nil, nil)
	if code != http.StatusOK || len(helperList["data"].([]any)) != 1 {
		t.Fatalf("GET sessions filtered by parent_session_id failed: %d %s", code, raw)
	}
}

func TestPayloadTypeValidationAndMidRunBudgetLostPreemption(t *testing.T) {
	ctx := context.Background()
	st := newTestStack(t, nil)

	u, _, err := st.builtin.CreateUser(ctx, "g6-r2@example.com", "pass1234", "grp_g6_r2")
	if err != nil {
		t.Fatal(err)
	}
	k, err := st.builtin.CreateAPIKey(ctx, "grp_g6_r2", u.UserID, "g6-r2-key", 0)
	if err != nil {
		t.Fatal(err)
	}
	apiKey := k.PlainKey
	if _, err := st.models.Put(ctx, "grp_g6_r2", store.ModelConfigInput{
		ModelAlias:    "claude-sonnet-4-5",
		ProviderType:  "anthropic-messages",
		UpstreamModel: "claude-sonnet-4-5",
		BaseURL:       "http://127.0.0.1:1",
		APIKey:        "sk-r2-test",
		ThinkingLevel: "medium",
	}); err != nil {
		t.Fatal(err)
	}

	code, _, ag, raw := httpJSON(t, "POST", st.srv.URL+"/v1/agents", apiKey, nil, map[string]any{
		"name":  "r2-agent",
		"model": "claude-sonnet-4-5",
	})
	if code != http.StatusOK {
		t.Fatalf("create agent: %d %s", code, raw)
	}
	agentID := ag["id"].(string)

	code, _, envObj, raw := httpJSON(t, "POST", st.srv.URL+"/v1/environments", apiKey, nil, map[string]any{
		"name":        "r2-env",
		"config":      map[string]any{"type": "cloud"},
		"config_type": "cloud",
	})
	if code != http.StatusOK {
		t.Fatalf("create env: %d %s", code, raw)
	}
	envID := envObj["id"].(string)

	code, _, _, raw = httpJSON(t, "POST", st.srv.URL+"/v1/environments/"+envID, apiKey, nil, map[string]any{
		"description": 123,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for mistyped description on env update, got %d %s", code, raw)
	}

	code, _, _, raw = httpJSON(t, "POST", st.srv.URL+"/v1/sessions", apiKey, nil, map[string]any{
		"agent":          agentID,
		"environment_id": envID,
		"initial_events": "not-an-array",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for mistyped initial_events, got %d %s", code, raw)
	}
	code, _, _, raw = httpJSON(t, "POST", st.srv.URL+"/v1/sessions", apiKey, nil, map[string]any{
		"agent":          agentID,
		"environment_id": envID,
		"title":          123,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for mistyped title on create, got %d %s", code, raw)
	}

	shCtx, shCancel := context.WithTimeout(ctx, 5*time.Second)
	st.cancelRun()
	_ = st.runner.Shutdown(shCtx)
	shCancel()

	fastRun := runner.New(runner.Config{
		LeaseMs:         250,
		HoldMs:          5000,
		ResultTimeoutMs: 15_000,
		MaxAttempts:     3,
		MaxConcurrency:  4,
	}, st.es, st.rq, st.bell, st.sessions, st.agents, st.models, st.harnesses, st.driverPool)
	fastRun.SetUsageSegments(st.usageSegs)
	fastCtx, fastCancel := context.WithCancel(ctx)
	defer func() {
		fastCancel()
		c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = fastRun.Shutdown(c)
	}()
	go func() { _ = fastRun.Start(fastCtx) }()

	code, _, sessObj, raw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", apiKey, nil, map[string]any{
		"agent":          agentID,
		"environment_id": envID,
		"title":          "Mid-run budget preemption",
		"budget": map[string]any{
			"type":               "limit",
			"max_active_seconds": 0.25,
		},
	})
	if code != http.StatusOK {
		t.Fatalf("create budgeted session: %d %s", code, raw)
	}
	sessID := sessObj["id"].(string)

	code, _, _, raw = httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sessID, apiKey, nil, map[string]any{
		"title": 456,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("expected 400 for mistyped title on update, got %d %s", code, raw)
	}

	code, _, _, raw = httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sessID+"/events", apiKey, nil, map[string]any{
		"events": []map[string]any{{
			"type": "user.message",
			"content": []map[string]any{{"type": "text", "text": "[directive:hang_cancel]"}},
		}},
	})
	if code != http.StatusOK {
		t.Fatalf("post hang_cancel prompt: %d %s", code, raw)
	}

	deadline := time.Now().Add(10 * time.Second)
	settledBudget := false
	for time.Now().Before(deadline) {
		c2, _, evRes, _ := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sessID+"/events", apiKey, nil, nil)
		if c2 == http.StatusOK {
			if data, ok := evRes["data"].([]any); ok {
				for _, item := range data {
					m, _ := item.(map[string]any)
					if m["type"] == "session.status_idle" {
						sr, _ := m["stop_reason"].(map[string]any)
						if sr["type"] == "budget_reached" {
							settledBudget = true
						}
					}
				}
			}
		}
		if settledBudget {
			break
		}
		time.Sleep(80 * time.Millisecond)
	}
	if !settledBudget {
		_, _, evRes, rawEv := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sessID+"/events", apiKey, nil, nil)
		_, _, segRes, rawSeg := httpJSON(t, "GET", st.srv.URL+"/v1/usage/segments?session_id="+sessID, apiKey, nil, nil)
		_ = evRes
		_ = segRes
		t.Fatalf("expected budget_reached; events=%s segments=%s", rawEv, rawSeg)
	}

	code, _, segRes, raw := httpJSON(t, "GET", st.srv.URL+"/v1/usage/segments?session_id="+sessID, apiKey, nil, nil)
	if code != http.StatusOK {
		t.Fatalf("list segments: %d %s", code, raw)
	}
	segData, _ := segRes["data"].([]any)
	if len(segData) != 1 {
		t.Fatalf("expected 1 segment, got %d (%s)", len(segData), raw)
	}
	seg0, _ := segData[0].(map[string]any)
	if seg0["close_reason"] != "budget_reached" || seg0["ended_at"] == nil {
		t.Fatalf("expected closed budget_reached segment, got %v", seg0)
	}
	eval, err := st.usageSegs.EvaluateSessionBudget(ctx, st.sessions, "grp_g6_r2", sessID, 0)
	if err != nil || !eval.Exceeded || eval.WebhookArmed {
		t.Fatalf("expected Exceeded=true & WebhookArmed=false, got %+v (err=%v)", eval, err)
	}
	var ownerCnt int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM run_leases WHERE session_id = ? AND thread_id = ? AND owner IS NOT NULL`, sessID, contracts.MainThreadID).Scan(&ownerCnt); err != nil || ownerCnt != 0 {
		t.Fatalf("expected released run_lease (ownerCnt=%d, err=%v)", ownerCnt, err)
	}
}
