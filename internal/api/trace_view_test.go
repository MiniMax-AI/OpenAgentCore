package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
)

func TestSessionTraceEndpointAndTopology(t *testing.T) {
	ctx := context.Background()
	db := openConsoleTestDB(t)
	es := store.NewEventStore(db, nil)
	bell := store.NewLocalDoorbell()
	sl := store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell})
	agents := store.NewAgentRegistry(db, nil)
	envs := store.NewEnvironmentStore(db, nil)
	sessions := store.NewSessionMetadataStore(db, es, agents, envs, bell, nil)
	rq := store.NewRunQueue(db, es, bell, store.RunQueueOptions{})
	builtinAuth, err := store.NewBuiltinAuthProvider(db, []byte("test-token-secret-32-bytes-long!"), nil)
	if err != nil {
		t.Fatalf("NewBuiltinAuthProvider: %v", err)
	}
	hr := installed(t, testBuild("builtin", "1", contracts.HarnessCapabilities...))
	sessions.SetHarnessResolver(hr.Resolve)

	tel := telemetry.New(telemetry.Config{ServiceName: "oac-server", MetricsEnabled: false})
	defer func() { _ = tel.Shutdown(ctx) }()

	cp := &api.ControlPlane{
		Events:      es,
		Log:         sl,
		Doorbell:    bell,
		Agents:      agents,
		Envs:        envs,
		Sessions:    sessions,
		BuiltinAuth: builtinAuth,
		Auth:        builtinAuth,
		Harnesses:   hr,
		Telemetry:   tel,
		TraceUIURL:  "http://127.0.0.1:16686/trace/{trace_id}",
	}

	srv := httptest.NewServer(cp.Handler())
	defer srv.Close()

	cl := &http.Client{}
	signupResp1, _, signupRaw1 := doReq(t, cl, "POST", srv.URL+"/v1/console/signup", "", "", nil, map[string]string{
		"email": "trace-user@example.com", "password": "password123",
	})
	if signupResp1.StatusCode != http.StatusOK {
		t.Fatalf("signup1 failed: %d %s", signupResp1.StatusCode, signupRaw1)
	}
	cookies1 := signupResp1.Cookies()

	// Verify /v1/console/bootstrap exposes trace_ui_url
	_, bootObj, bootRaw := doReq(t, cl, "GET", srv.URL+"/v1/console/bootstrap", "", "", cookies1, nil)
	if bootObj["trace_ui_url"] != "http://127.0.0.1:16686/trace/{trace_id}" {
		t.Fatalf("expected trace_ui_url in bootstrap, got %s", bootRaw)
	}

	// Create agent, env, and session
	_, agObj, agRaw := doReq(t, cl, "POST", srv.URL+"/v1/agents", "", "", cookies1, map[string]any{
		"name": "trace-agent", "model": "MiniMax-M2", "system": "be concise",
	})
	agID, _ := agObj["id"].(string)
	if agID == "" {
		t.Fatalf("create agent failed: %s", agRaw)
	}
	_, envObj, envRaw := doReq(t, cl, "POST", srv.URL+"/v1/environments", "", "", cookies1, map[string]any{
		"name": "trace-env",
	})
	envID, _ := envObj["id"].(string)
	if envID == "" {
		t.Fatalf("create env failed: %s", envRaw)
	}
	_, sessObj, sessRaw := doReq(t, cl, "POST", srv.URL+"/v1/sessions", "", "", cookies1, map[string]any{
		"agent": agID, "environment_id": envID, "title": "trace-demo",
	})
	sid, _ := sessObj["id"].(string)
	if sid == "" {
		t.Fatalf("create session failed: %s", sessRaw)
	}

	// Record representative multi-layer spans + EventLog trace_ctx into DB
	traceParent := "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	sc, _ := telemetry.ParseTraceparent(traceParent)
	tCtx := telemetry.ContextWithSpanContext(ctx, sc)

	runnerCtx, turnSpan := tel.Tracer.StartSpan(tCtx, "ma.turn", "ma.session_id", sid, "ma.thread_id", "main")
	_, failed := tel.Tracer.StartSpan(runnerCtx, "ma.sandbox.create", "ma.session_id", sid, "ma.sandbox.outcome", "error")
	failed.End()
	_, dspSpan := tel.Tracer.StartSpan(runnerCtx, "ma.sandbox.create", "ma.session_id", sid)
	dspSpan.End()
	turnSpan.End()

	claim, err := rq.ClaimThread(ctx, contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID}, "test-runner", 60_000)
	if err != nil {
		t.Fatalf("ClaimThread: %v", err)
	}
	w := sl.Bind(contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID}, &contracts.Ownership{Kind: contracts.OwnershipThread, Generation: claim.Epoch})

	if _, err := w.Append(tCtx, []contracts.NewEvent{
		{Type: "session.status_running", Body: contracts.RawJSON(`{}`)},
		{Type: "span.model_request_start", Body: contracts.RawJSON(`{"model_request_id":"mr_1","turn_id":"turn_1"}`)},
		{Type: "span.model_request_end", Body: contracts.RawJSON(`{"model_request_id":"mr_1","model":"MiniMax-M2","model_usage":{"input_tokens":120,"output_tokens":45},"stop_reason":"tool_use"}`)},
		{Type: "agent.tool_use", ToolUseID: "tu_1", DedupeKey: "req:tu_1", Body: contracts.RawJSON(`{"tool_use_id":"tu_1","name":"bash","tool_name":"bash","input":{"command":"ls"},"dispatch":{"kind":"sandbox"}}`)},
		{Type: "agent.mcp_tool_use", ToolUseID: "tu_mcp_1", DedupeKey: "req:tu_mcp_1", Body: contracts.RawJSON(`{"tool_use_id":"tu_mcp_1","name":"search","mcp_server_name":"docs","input":{"q":"oac"}}`)},
		{Type: "agent.mcp_tool_result", ToolUseID: "tu_mcp_1", Affects: "context", Body: contracts.RawJSON(`{"tool_use_id":"tu_mcp_1","is_error":true,"content":[{"type":"text","text":"mcp timeout"}]}`)},
		{Type: "agent.tool_result", ToolUseID: "tu_1", Affects: "context", Body: contracts.RawJSON(`{"tool_use_id":"tu_1","is_error":false,"content":[{"type":"text","text":"ok"}]}`)},
		{Type: "session.status_idle", Body: contracts.RawJSON(`{"stop_reason":{"type":"end_turn"}}`)},
	}, contracts.AppendOptions{}); err != nil {
		t.Fatalf("append trace events: %v", err)
	}

	tp, err := es.LatestTraceparentForThread(ctx, contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID})
	if err != nil || tp == "" {
		t.Fatalf("LatestTraceparentForThread: tp=%q err=%v", tp, err)
	}

	time.Sleep(10 * time.Millisecond)

	trResp, _, trRaw := doReq(t, cl, "GET", srv.URL+"/v1/sessions/"+sid+"/trace", "", "", cookies1, nil)
	if trResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 from /trace, got %d: %s", trResp.StatusCode, trRaw)
	}
	var payload api.SessionTraceResponse
	if err := json.Unmarshal([]byte(trRaw), &payload); err != nil {
		t.Fatalf("decode trace response: %v", err)
	}
	if payload.Summary.LLMCalls != 1 || payload.Summary.ToolCalls != 2 || payload.Summary.SandboxCalls != 1 || payload.Summary.MCPCalls != 1 {
		t.Fatalf("unexpected trace summary: %+v", payload.Summary)
	}
	if payload.Summary.InputTokens != 120 || payload.Summary.OutputTokens != 45 || payload.Summary.ErrorCount == 0 {
		t.Fatalf("unexpected tokens/errors summary: %+v", payload.Summary)
	}
	hasCrit := false
	turnOwner := ""
	starts := map[string]int{}
	for _, sp := range payload.Spans {
		if sp.Name == "ma.sandbox.create" {
			starts[sp.Status]++
		}
		if sp.IsCriticalPath {
			hasCrit = true
		}
		if sp.Kind == "turn" {
			turnOwner = sp.Attributes["owner"]
		}
	}
	if starts["error"] != 1 || starts["ok"] != 1 {
		t.Fatalf("sandbox starts: %v, want one failure and one success", starts)
	}
	if turnOwner != "test-runner" {
		t.Fatalf("turn span should name the runner that claimed it, got %q", turnOwner)
	}
	if !hasCrit || len(payload.Nodes) == 0 || len(payload.Edges) == 0 || len(payload.TraceIDs) == 0 {
		t.Fatalf("missing critical path/nodes/edges/traceIDs: crit=%v nodes=%d edges=%d traceIDs=%v", hasCrit, len(payload.Nodes), len(payload.Edges), payload.TraceIDs)
	}

	// Cross-group tenant isolation must return 404
	signupResp2, _, _ := doReq(t, cl, "POST", srv.URL+"/v1/console/signup", "", "", nil, map[string]string{
		"email": "other-trace@example.com", "password": "password123",
	})
	isoResp, _, isoRaw := doReq(t, cl, "GET", srv.URL+"/v1/sessions/"+sid+"/trace", "", "", signupResp2.Cookies(), nil)
	if isoResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for cross-group /trace access, got %d: %s", isoResp.StatusCode, isoRaw)
	}
}

func TestSessionTraceSecurityRedactionEmptyAndBootstrapAuth(t *testing.T) {
	ctx := context.Background()
	db := openConsoleTestDB(t)
	es := store.NewEventStore(db, nil)
	bell := store.NewLocalDoorbell()
	sl := store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell})
	agents := store.NewAgentRegistry(db, nil)
	envs := store.NewEnvironmentStore(db, nil)
	sessions := store.NewSessionMetadataStore(db, es, agents, envs, bell, nil)
	sessions.SetHarnessResolver(anyHarness)
	rq := store.NewRunQueue(db, es, bell, store.RunQueueOptions{})
	builtinAuth, err := store.NewBuiltinAuthProvider(db, []byte("test-token-secret-32-bytes-long!"), nil)
	if err != nil {
		t.Fatalf("NewBuiltinAuthProvider: %v", err)
	}
	tel := telemetry.New(telemetry.Config{ServiceName: "oac-server", MetricsEnabled: false})
	defer func() { _ = tel.Shutdown(ctx) }()

	cp := &api.ControlPlane{
		Events:      es,
		Log:         sl,
		Doorbell:    bell,
		Agents:      agents,
		Envs:        envs,
		Sessions:    sessions,
		BuiltinAuth: builtinAuth,
		Auth:        builtinAuth,
		Telemetry:   tel,
		TraceUIURL:  "http://127.0.0.1:16686/trace/{trace_id}",
	}
	srv := httptest.NewServer(cp.Handler())
	defer srv.Close()
	cl := &http.Client{}

	// Unauthenticated bootstrap MUST NOT disclose trace_ui_url
	_, unauthBoot, unauthRaw := doReq(t, cl, "GET", srv.URL+"/v1/console/bootstrap", "", "", nil, nil)
	if _, exists := unauthBoot["trace_ui_url"]; exists {
		t.Fatalf("expected trace_ui_url omitted pre-auth, got: %s", unauthRaw)
	}

	signupResp, _, _ := doReq(t, cl, "POST", srv.URL+"/v1/console/signup", "", "", nil, map[string]string{
		"email": "sec-trace@example.com", "password": "password123",
	})
	cookies := signupResp.Cookies()

	_, agObj, _ := doReq(t, cl, "POST", srv.URL+"/v1/agents", "", "", cookies, map[string]any{
		"name": "sec-agent", "model": "MiniMax-M2", "system": "be concise",
	})
	_, envObj, _ := doReq(t, cl, "POST", srv.URL+"/v1/environments", "", "", cookies, map[string]any{"name": "sec-env"})
	_, emptySess, _ := doReq(t, cl, "POST", srv.URL+"/v1/sessions", "", "", cookies, map[string]any{
		"agent": agObj["id"], "environment_id": envObj["id"], "title": "empty-sess",
	})
	emptyID := emptySess["id"].(string)

	// Empty session must return non-null [] arrays (never JSON null)
	_, _, emptyRaw := doReq(t, cl, "GET", srv.URL+"/v1/sessions/"+emptyID+"/trace", "", "", cookies, nil)
	if strings.Contains(emptyRaw, `"spans":null`) || strings.Contains(emptyRaw, `"trace_ids":null`) {
		t.Fatalf("expected [] instead of null slices in empty trace response: %s", emptyRaw)
	}

	// Invalid limit returns 400
	badResp, _, _ := doReq(t, cl, "GET", srv.URL+"/v1/sessions/"+emptyID+"/trace?limit=bad", "", "", cookies, nil)
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for invalid limit, got %d", badResp.StatusCode)
	}

	// Append secret in tool input & hidden ograd_* thread event
	claim, err := rq.ClaimThread(ctx, contracts.ThreadRef{SessionID: emptyID, ThreadID: contracts.MainThreadID}, "runner", 60_000)
	if err != nil {
		t.Fatalf("ClaimThread: %v", err)
	}
	w := sl.Bind(contracts.ThreadRef{SessionID: emptyID, ThreadID: contracts.MainThreadID}, &contracts.Ownership{Kind: contracts.OwnershipThread, Generation: claim.Epoch})
	_, err = w.Append(ctx, []contracts.NewEvent{
		{Type: "agent.tool_use", ToolUseID: "tu_sec", DedupeKey: "k_sec", Body: contracts.RawJSON(`{"tool_use_id":"tu_sec","name":"bash","input":{"token":"sk-1234567890abcdef"}}`)},
	}, contracts.AppendOptions{})
	if err != nil {
		t.Fatalf("append main: %v", err)
	}
	graderRef := contracts.ThreadRef{SessionID: emptyID, ThreadID: "ograd_outc_1_0"}
	if err := sl.CreateThread(ctx, graderRef); err != nil {
		t.Fatalf("CreateThread grader: %v", err)
	}
	if _, err := sl.PostEvent(ctx, graderRef, contracts.NewEvent{
		Type: "user.message",
		Body: contracts.RawJSON(`{"content":"SECRET_GRADER_RUBRIC"}`),
	}); err != nil {
		t.Fatalf("PostEvent grader: %v", err)
	}
	_, gSpan := tel.Tracer.StartSpan(ctx, "ma.turn", "ma.session_id", emptyID, "ma.thread_id", "ograd_outc_1_0")
	gSpan.End()

	_, _, filteredRaw := doReq(t, cl, "GET", srv.URL+"/v1/sessions/"+emptyID+"/trace", "", "", cookies, nil)
	if strings.Contains(filteredRaw, "sk-1234567890abcdef") {
		t.Fatalf("expected secret scrubbed in trace preview: %s", filteredRaw)
	}
	if strings.Contains(filteredRaw, "ograd_outc_1_0") || strings.Contains(filteredRaw, "SECRET_GRADER_RUBRIC") {
		t.Fatalf("expected internal ograd_* thread excluded from /trace: %s", filteredRaw)
	}
}

func TestTraceModelRequestsPairOnlyByTheirID(t *testing.T) {
	ctx := context.Background()
	db := openConsoleTestDB(t)
	es := store.NewEventStore(db, nil)
	bell := store.NewLocalDoorbell()
	sl := store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell})
	agents := store.NewAgentRegistry(db, nil)
	envs := store.NewEnvironmentStore(db, nil)
	sessions := store.NewSessionMetadataStore(db, es, agents, envs, bell, nil)
	builtinAuth, err := store.NewBuiltinAuthProvider(db, []byte("test-token-secret-32-bytes-long!"), nil)
	if err != nil {
		t.Fatal(err)
	}
	hr := installed(t, testBuild("builtin", "1", contracts.HarnessCapabilities...))
	sessions.SetHarnessResolver(hr.Resolve)
	cp := &api.ControlPlane{Events: es, Log: sl, Doorbell: bell, Agents: agents, Envs: envs, Sessions: sessions, BuiltinAuth: builtinAuth, Auth: builtinAuth, Harnesses: hr}
	srv := httptest.NewServer(cp.Handler())
	defer srv.Close()
	cl := &http.Client{}
	signup, _, _ := doReq(t, cl, "POST", srv.URL+"/v1/console/signup", "", "", nil, map[string]string{"email": "pair@example.com", "password": "password123"})
	cookies := signup.Cookies()
	_, agent, _ := doReq(t, cl, "POST", srv.URL+"/v1/agents", "", "", cookies, map[string]any{"name": "pair", "model": "m"})
	_, env, _ := doReq(t, cl, "POST", srv.URL+"/v1/environments", "", "", cookies, map[string]any{"name": "pair"})
	_, sess, raw := doReq(t, cl, "POST", srv.URL+"/v1/sessions", "", "", cookies, map[string]any{"agent": agent["id"], "environment_id": env["id"]})
	sid, _ := sess["id"].(string)
	if sid == "" {
		t.Fatalf("create session: %s", raw)
	}

	ref := contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID}
	for _, ev := range []contracts.NewEvent{
		{Type: "session.status_running", Body: contracts.RawJSON(`{}`)},
		{Type: "span.model_request_start", Body: contracts.RawJSON(`{"model_request_id":"c1:1"}`)},
		{Type: "span.model_request_end", Body: contracts.RawJSON(`{"model_request_id":"c2:1","scope":"compaction","model_usage":{"output_tokens":999}}`)},
		{Type: "span.model_request_start", Body: contracts.RawJSON(`{"model_request_id":"c3:1"}`)},
		{Type: "span.model_request_end", Body: contracts.RawJSON(`{"model_request_id":"c3:1","model":"m","model_usage":{"output_tokens":45}}`)},
		// An end stored after its thread's next start still closes its own request.
		{Type: "span.model_request_start", Body: contracts.RawJSON(`{"model_request_id":"c5:1"}`)},
		{Type: "span.model_request_start", Body: contracts.RawJSON(`{"model_request_id":"c6:1"}`)},
		{Type: "span.model_request_end", Body: contracts.RawJSON(`{"model_request_id":"c5:1","model":"m","model_usage":{"output_tokens":7}}`)},
		{Type: "span.model_request_end", Body: contracts.RawJSON(`{"model_request_id":"c6:1","model":"m","model_usage":{"output_tokens":8}}`)},
		{Type: "span.model_request_start", Body: contracts.RawJSON(`{"model_request_id":"c4:1"}`)},
		{Type: "session.status_idle", Body: contracts.RawJSON(`{"stop_reason":{"type":"end_turn"}}`)},
	} {
		if _, err := sl.PostEvent(ctx, ref, ev); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	resp, _, trRaw := doReq(t, cl, "GET", srv.URL+"/v1/sessions/"+sid+"/trace", "", "", cookies, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("trace: %d %s", resp.StatusCode, trRaw)
	}
	var trace api.SessionTraceResponse
	if err := json.Unmarshal([]byte(trRaw), &trace); err != nil {
		t.Fatal(err)
	}
	var got []string
	var turnEnd, tokens, ms int64
	llm := map[string]api.TraceSpan{}
	for _, s := range trace.Spans {
		if s.Kind == "turn" {
			turnEnd = s.EndMs
		}
		if s.Kind != "llm" {
			continue
		}
		id := s.Attributes["model_request_id"]
		llm[id] = s
		got = append(got, id+" "+s.Status+" "+s.Attributes["stop_reason"]+" "+strconv.FormatInt(s.OutputTokens, 10))
		if s.Status == "ok" && s.OutputTokens > 0 {
			tokens, ms = tokens+s.OutputTokens, ms+s.EndMs-s.StartMs
		}
	}
	if want := "[c1:1 error aborted 0 c3:1 ok  45 c5:1 ok  7 c6:1 ok  8 c4:1 error aborted 0]"; fmt.Sprint(got) != want {
		t.Fatalf("model requests %q, want %q", got, want)
	}
	if llm["c1:1"].EndMs != llm["c3:1"].StartMs || llm["c4:1"].EndMs != turnEnd {
		t.Errorf("c1:1 ended at %d, want the next request's start %d; c4:1 at %d, want the turn's end %d", llm["c1:1"].EndMs, llm["c3:1"].StartMs, llm["c4:1"].EndMs, turnEnd)
	}
	answered := int64(0)
	for _, id := range []string{"c3:1", "c5:1", "c6:1"} {
		answered += llm[id].EndMs - llm[id].StartMs
	}
	if trace.Summary.OutputTokens != 60 || tokens != 60 || ms != answered {
		t.Errorf("output tokens %d in the summary and %d over %d ms for TPS, want 60 over the %d ms of the requests that answered", trace.Summary.OutputTokens, tokens, ms, answered)
	}

	post := func(typ, body string) {
		t.Helper()
		if _, err := sl.PostEvent(ctx, ref, contracts.NewEvent{Type: typ, Body: contracts.RawJSON(body)}); err != nil {
			t.Fatal(err)
		}
	}
	const sw = `{"model":{"id":"p"},"fallback_model":{"id":"b"},"error":{"message":"HTTP 401 x-api-key: privateValue123 ?api_key=privateValue123"}}`
	for _, call := range []string{"gap", "missing", "resume", "partial", "second", "late"} {
		post("session.status_running", "{}")
		post("span.model_request_start", `{"model_request_id":"`+call+`:1","model_alias":"p"}`)
		post("span.model_request_end", `{"model_request_id":"`+call+`:1","stop_reason":"error"}`)
		switch call {
		case "gap": // A failed retry without a start is not the first attempt.
			post("span.model_request_end", `{"model_request_id":"gap:2","stop_reason":"error"}`)
			post(contracts.EventModelSwitched, sw)
		case "missing": // A later model call cannot stand in for the first.
			post(contracts.EventModelSwitched, sw)
			post("span.model_request_end", `{"model_request_id":"orphan:1","model_alias":"b"}`)
			post("span.model_request_start", `{"model_request_id":"later:1","model_alias":"b"}`)
			post("span.model_request_end", `{"model_request_id":"later:1"}`)
		case "resume":
			post(contracts.EventModelSwitched, sw)
			post("session.status_yielded", "{}")
			post("session.status_running", "{}")
			post("session.status_idle", `{"stop_reason":{"type":"requires_action"}}`)
			post("session.status_running", "{}")
			post("span.model_request_end", `{"model_request_id":"compact:1","scope":"compaction"}`)
			post("span.model_request_start", `{"model_request_id":"resumed:1","model_alias":"b"}`)
			post("span.model_request_end", `{"model_request_id":"resumed:1"}`)
		case "partial":
			post(contracts.EventModelSwitched, sw)
			post("span.model_request_start", `{"model_request_id":"b:1","model_alias":"b"}`)
			post("span.model_request_end", `{"model_request_id":"b:1","stop_reason":"error"}`)
			post("span.model_request_end", `{"model_request_id":"b:2","model_alias":"b","outcome":"success"}`)
		case "second":
			post(contracts.EventModelSwitched, sw)
			post("span.model_request_start", `{"model_request_id":"retry:2","model_alias":"b"}`)
			post("span.model_request_end", `{"model_request_id":"retry:2"}`)
		case "late":
			post("span.model_request_start", `{"model_request_id":"latePrimary:2","model_alias":"p"}`)
			post("span.model_request_end", `{"model_request_id":"latePrimary:1","stop_reason":"error"}`)
			post("span.model_request_end", `{"model_request_id":"latePrimary:2","stop_reason":"error"}`)
			post(contracts.EventModelSwitched, sw)
		}
		post("session.status_idle", `{"stop_reason":{"type":"end_turn"}}`)
	}
	_, _, trRaw = doReq(t, cl, "GET", srv.URL+"/v1/sessions/"+sid+"/trace", "", "", cookies, nil)
	if strings.Contains(trRaw, "privateValue123") {
		t.Error("trace exposed upstream credentials")
	}
	if err := json.Unmarshal([]byte(trRaw), &trace); err != nil {
		t.Fatal(err)
	}
	for _, s := range trace.Spans {
		llm[s.Attributes["model_request_id"]] = s
	}
	if llm["gap:1"].Attributes["fallback_model"] != "" || llm["missing:1"].Attributes["switch_delay_ms"] != "" {
		t.Error("an unmatched end borrowed another request")
	}
	if resumed := llm["resume:1"]; resumed.Attributes["fallback_result"] != "ok" || !strings.Contains(resumed.OutputPreview, "401") {
		t.Errorf("switch did not survive a pause: %+v", resumed)
	}
	if a := llm["partial:1"].Attributes; a["fallback_result"] != "ok" || a["fallback_request_id"] != "b:2" {
		t.Errorf("lost the retry receipt: %v", a)
	}
	if a := llm["second:1"].Attributes; a["switch_delay_ms"] != "" || a["fallback_result"] != "ok" {
		t.Errorf("retry supplied the first request's timing: %v", a)
	}
	if a := llm["latePrimary:2"].Attributes; a["fallback_model"] != "b" || a["primary_retries"] != "1" {
		t.Errorf("a late receipt hid the latest attempt: %v", a)
	}
}
