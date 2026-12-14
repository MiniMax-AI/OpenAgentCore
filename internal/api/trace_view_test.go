package api_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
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
	hr, err := harness.NewRegistry(contracts.HarnessDeclaration{
		ID:                   "minimax-code",
		Version:              "1",
		DriverCommand:        []string{"/bin/true"},
		WorkerArtifactPath:   "/bin/true",
		WorkerArtifactSHA256: strings.Repeat("0", 64),
		SupportedProtocols:   []contracts.ModelProtocol{contracts.ModelProtocolAnthropicMessages},
		SupportsThinking:     true,
	})
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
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
	for _, sp := range payload.Spans {
		if sp.IsCriticalPath {
			hasCrit = true
		}
		if sp.Kind == "turn" {
			turnOwner = sp.Attributes["owner"]
		}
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
