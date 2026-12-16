package telemetry

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRegistryRejectsHighCardinalityLabelsAndRendersPrometheus(t *testing.T) {
	reg := NewRegistry()
	for _, bad := range []string{"group_id", "session_id", "sandbox_id", "error_message", "tool_name"} {
		if _, err := reg.RegisterCounter("bad_metric", "help", bad); err == nil {
			t.Fatalf("expected error registering high-cardinality label %q", bad)
		}
	}
	c, err := reg.RegisterCounter("test_requests_total", "test help", "route", "status_code")
	if err != nil {
		t.Fatal(err)
	}
	c.Inc("/v1/sessions", "200")
	c.Add(2, "/v1/sessions", "200")
	text := reg.Text()
	if !strings.Contains(text, `test_requests_total{route="/v1/sessions",status_code="200"} 3`) {
		t.Fatalf("unexpected prometheus output:\n%s", text)
	}

	routeCases := [][2]string{
		{"/v1/sessions/sess_abc123/threads/sthr_xyz/events", "/v1/sessions/:id/threads/:id/events"},
		{"/v1/model_configs/claude-sonnet-4-5", "/v1/model_configs/:alias"},
		{"/v1/memory_stores/ms_1/memories/nested/dir/notes.md", "/v1/memory_stores/:id/memories/:path"},
		{"/v1/skills/skill_1/versions/1.2.3/content", "/v1/skills/:id/versions/:version/content"},
		{"/v1/work/sess_1/sandbox-spec", "/v1/work/:id/sandbox-spec"},
		{"/v1/console/groups/grp_1/members", "/v1/console/groups/:id/members"},
		{"/v1/console/groups/grp_1/members/usr_1", "/v1/console/groups/:id/members/:id"},
		{"/v1/console/auth/login", "/v1/console/auth/login"},
		{"/v1/automations/auto_1/runs/run_1", "/v1/automations/:id/runs/:id"},
		{"/v1/automations/auto_1/resume", "/v1/automations/:id/resume"},
		{"/v1/agents/agent_1/versions", "/v1/agents/:id/versions"},
		{"/v1/models/default", "/v1/models/:id"},
		{"/v1/sessions/sess_1/events/stream", "/v1/sessions/:id/events/stream"},
		{"/v1/sessions/sess_1/outcomes/ograd_1", "/v1/sessions/:id/outcomes/:id"},
		{"/v1/sessions/sess_1/threads/sthr_1/archive", "/v1/sessions/:id/threads/:id/archive"},
		{"/v1/sessions/sess_1/threads/sthr_1/events/stream", "/v1/sessions/:id/threads/:id/events/stream"},
		{"/v1/vaults/vlt_1/credentials/vcrd_1/archive", "/v1/vaults/:id/credentials/:id/archive"},
		{"/v1/vaults/vlt_1/credentials/vcrd_1/mcp_oauth_validate", "/v1/vaults/:id/credentials/:id/mcp_oauth_validate"},
		{"/v1/oauth/callback", "/v1/oauth/callback"},
		// A connect link's token never becomes a metric label or a span name.
		{"/v1/connect/tok-en_123", "/v1/connect/:token"},
		{"/v1/agents/agent_1/connect", "/v1/agents/:id/connect"},
		{"/v1/agents/agent_1/connect/acon_1", "/v1/agents/:id/connect/:id"},
		{"/v1/vaults/vlt_1/credentials:connect", "/v1/vaults/:id/credentials:connect"},
		{"/v1/vaults/vlt_1/audit", "/v1/vaults/:id/audit"},
		{"/v1/vaults/vlt_1/oauth/clients", "/v1/vaults/:id/oauth/clients"},
		{"/v1/vaults/vlt_1/oauth/clients/vocr_1", "/v1/vaults/:id/oauth/clients/:id"},
		{"/v1/vaults/vlt_1/credentials/oauth/connect", "/v1/vaults/:id/credentials/oauth/connect"},
		{"/v1/vaults/vlt_1/credentials/vcrd_1/refresh", "/v1/vaults/:id/credentials/:id/refresh"},
		{"/probe-arbitrary-404/secret", "_unmatched"},
	}
	for _, rc := range routeCases {
		if got := NormalizeRoute(rc[0]); got != rc[1] {
			t.Fatalf("NormalizeRoute(%q) = %q, want %q", rc[0], got, rc[1])
		}
	}
	if got := NormalizeToolBucket("agent.mcp_tool_use", "my_secret_tool"); got != "_mcp" {
		t.Fatalf("expected _mcp bucket, got %q", got)
	}
	if got := NormalizeToolBucket("agent.custom_tool_use", "ask_user"); got != "_custom" {
		t.Fatalf("expected _custom bucket, got %q", got)
	}
	if got := NormalizeToolBucket("agent.tool_use", "bash"); got != "bash" {
		t.Fatalf("expected bash bucket, got %q", got)
	}
	if got := NormalizeToolBucket("agent.tool_use", "arbitrary_unknown_tool"); got != "_other" {
		t.Fatalf("expected _other bucket, got %q", got)
	}
}

func TestW3CTraceparentOTLPExportMiddlewareAndScrubbing(t *testing.T) {
	var mu sync.Mutex
	var bodies []string
	otlpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/traces" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, string(b))
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	defer otlpSrv.Close()

	tel := New(Config{
		ServiceName:      "oac-test",
		MetricsEnabled:   true,
		OTLPEndpoint:     otlpSrv.URL,
		TraceSampleRatio: 1.0,
	})
	h := tel.HTTPMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tid := TraceIDFromContext(r.Context()); len(tid) != 32 {
			t.Fatalf("expected 32-char trace id, got %q", tid)
		}
		w.WriteHeader(http.StatusCreated)
	}))

	req := httptest.NewRequest(http.MethodPost, "/v1/sessions/sess_123/events", nil)
	req.Header.Set("traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != 201 {
		t.Fatalf("expected 201, got %d", rec.Code)
	}
	tp := rec.Header().Get("traceparent")
	sc, ok := ParseTraceparent(tp)
	if !ok || sc.TraceIDHex() != "4bf92f3577b34da6a3ce929d0e0e4736" || !sc.Sampled {
		t.Fatalf("unexpected propagated traceparent %q", tp)
	}

	shCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := tel.Shutdown(shCtx); err != nil {
		t.Fatalf("telemetry shutdown: %v", err)
	}

	mu.Lock()
	joined := strings.Join(bodies, "\n")
	mu.Unlock()
	if !strings.Contains(joined, "4bf92f3577b34da6a3ce929d0e0e4736") {
		t.Fatalf("expected OTLP trace export containing traceId, got: %s", joined)
	}

	promText := tel.Registry.Text()
	if !strings.Contains(promText, `ma_server_http_request_total{route="/v1/sessions/:id/events",status_code="201",error_type="none"} 1`) {
		t.Fatalf("expected normalized http metric in prometheus text:\n%s", promText)
	}

	var logBuf bytes.Buffer
	lg := NewLogger(&logBuf)
	lg.Log(context.Background(), "INFO", "api", "token leaked sk-1234567890abcdef whsec_abcdef12345 oac_edge_abcdef12 wrk.abcDEF12.0123456789abcdef sess.xyz_99.fedcba9876543210", map[string]any{"auth": "bearer my+secret/token=123"})
	out := logBuf.String()
	for _, secret := range []string{"sk-1234567890abcdef", "whsec_abcdef12345", "oac_edge_abcdef12", "my+secret/token=123", "wrk.abcDEF12", "sess.xyz_99"} {
		if strings.Contains(out, secret) {
			t.Fatalf("secret %q leaked into log: %s", secret, out)
		}
	}
}


func TestTracerRecordSpanAndLocalRingBuffer(t *testing.T) {
	tr := NewTracer(TracerConfig{ServiceName: "oac-test"}) // OTLPEndpoint empty; local buffer still captures
	parentSC, ok := ParseTraceparent("00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
	if !ok {
		t.Fatalf("parse parent traceparent failed")
	}
	ctx := ContextWithSpanContext(context.Background(), parentSC)
	now := time.Now().UnixNano()
	tr.RecordSpan(ctx, "ma.llm.generate", now-5_000_000, now, "ma.session_id", "sess_ring_1", "ma.model", "MiniMax-M2.7")
	tr.RecordSpan(ctx, "worker.rpc.fetch", now-2_000_000, now, "ma.work_generation", "3")
	tr.RecordSpan(context.Background(), "other.op", now-1_000_000, now, "ma.session_id", "sess_other")

	gotBySess := tr.RecentSpansForSession("sess_ring_1", nil)
	if len(gotBySess) != 1 || gotBySess[0].Name != "ma.llm.generate" || gotBySess[0].ParentSpanID != "00f067aa0ba902b7" {
		t.Fatalf("unexpected spans matched by session id: %+v", gotBySess)
	}

	gotByTrace := tr.RecentSpansForSession("sess_ring_1", []string{"4bf92f3577b34da6a3ce929d0e0e4736"})
	if len(gotByTrace) != 2 {
		t.Fatalf("expected 2 spans matching trace id, got %d: %+v", len(gotByTrace), gotByTrace)
	}
}


func TestTracerCrossSessionIsolationLowerHexRingAndNormalizeRoute(t *testing.T) {
	if _, ok := ParseTraceparent("00-4BF92F3577B34DA6A3CE929D0E0E4736-00f067aa0ba902b7-01"); ok {
		t.Fatalf("expected ParseTraceparent to reject uppercase hex")
	}
	if got := NormalizeRoute("/v1/sessions/sess_1/trace"); got != "/v1/sessions/:id/trace" {
		t.Fatalf("unexpected NormalizeRoute for session trace: %q", got)
	}

	tr := NewTracer(TracerConfig{ServiceName: "oac-test"})
	sharedTraceID := "4bf92f3577b34da6a3ce929d0e0e4736"
	sc, ok := ParseTraceparent("00-" + sharedTraceID + "-00f067aa0ba902b7-01")
	if !ok {
		t.Fatalf("ParseTraceparent lowercase failed")
	}
	ctx := ContextWithSpanContext(context.Background(), sc)
	now := time.Now().UnixNano()
	tr.RecordSpan(ctx, "ma.turn", now-5_000_000, now, "ma.session_id", "sess_A")
	tr.RecordSpan(ctx, "worker.rpc.sandbox.read", now-4_000_000, now) // untagged span sharing trace_id
	tr.RecordSpan(ctx, "ma.turn", now-3_000_000, now, "ma.session_id", "sess_B") // MUST NOT leak into sess_A

	spansA := tr.RecentSpansForSession("sess_A", []string{sharedTraceID})
	if len(spansA) != 2 {
		t.Fatalf("expected 2 spans for sess_A (excluding sess_B), got %d: %+v", len(spansA), spansA)
	}
	for _, sp := range spansA {
		if sp.Attributes["ma.session_id"] == "sess_B" {
			t.Fatalf("cross-session span leaked into sess_A: %+v", sp)
		}
	}

	// Verify circular buffer wrap-around preserves latest 2048 spans
	for i := 0; i < 2100; i++ {
		tr.RecordSpan(context.Background(), "wrap.op", now+int64(i), now+int64(i)+1, "ma.session_id", "sess_wrap")
	}
	wrapped := tr.RecentSpansForSession("sess_wrap", nil)
	if len(wrapped) != 2048 {
		t.Fatalf("expected 2048 retained spans after ring wrap, got %d", len(wrapped))
	}
	if wrapped[0].StartNs != now+52 || wrapped[len(wrapped)-1].StartNs != now+2099 {
		t.Fatalf("unexpected wrapped ring bounds: first=%d last=%d (now=%d)", wrapped[0].StartNs-now, wrapped[len(wrapped)-1].StartNs-now, now)
	}
}
