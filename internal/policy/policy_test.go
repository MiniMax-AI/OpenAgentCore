package policy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"time"
)

func TestLimitsQPSRunningSessionsSSEAndStorage(t *testing.T) {
	now := time.Unix(1763800000, 0)
	var mu sync.Mutex
	curRunning := 0

	lim := NewLimiter(LimitsConfig{
		DefaultQPS:              2,
		DefaultBurst:            2,
		MaxRunningSessions:      1,
		MaxConcurrentSSE:        1,
		MaxStorageBytesPerGroup: 100,
		MaxFileBytes:            60,
		RunningSessionCounter: func(ctx context.Context, groupID string) (int, error) {
			mu.Lock()
			defer mu.Unlock()
			return curRunning, nil
		},
		GroupStorageBytesFunc: func(ctx context.Context, groupID string) (int64, error) {
			return 50, nil
		},
		Clock: func() time.Time { return now },
	})

	// QPS burst 2 succeeds, 3rd returns 429 + Retry-After >= 1
	if err := lim.CheckQPS("g1", nil); err != nil {
		t.Fatalf("req 1 should pass: %v", err)
	}
	if err := lim.CheckQPS("g1", nil); err != nil {
		t.Fatalf("req 2 should pass: %v", err)
	}
	if err := lim.CheckQPS("g1", nil); err == nil || err.Status != http.StatusTooManyRequests || err.RetryAfterSeconds < 1 {
		t.Fatalf("expected 429 with Retry-After, got %+v", err)
	}

	// Concurrent running session cap
	if err := lim.CheckRunningSessions(context.Background(), "g1", nil); err != nil {
		t.Fatalf("expected running=0 < 1 to pass: %v", err)
	}
	mu.Lock()
	curRunning = 1
	mu.Unlock()
	if err := lim.CheckRunningSessions(context.Background(), "g1", nil); err == nil || err.Status != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on running limit, got %+v", err)
	}

	// SSE stream cap + release
	rel, sseErr := lim.AcquireSSE("s1")
	if sseErr != nil {
		t.Fatalf("first SSE failed: %v", sseErr)
	}
	if _, sseErr2 := lim.AcquireSSE("s1"); sseErr2 == nil || sseErr2.Status != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on second concurrent SSE, got %+v", sseErr2)
	}
	rel()
	rel2, sseErr3 := lim.AcquireSSE("s1")
	if sseErr3 != nil {
		t.Fatalf("expected SSE re-acquire after release: %v", sseErr3)
	}
	rel2()

	// Storage upload checks: 413 oversized file & 429 group quota
	if err := lim.CheckStorageUpload(context.Background(), "g1", 61); err == nil || err.Status != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 on oversized file, got %+v", err)
	}
	if err := lim.CheckStorageUpload(context.Background(), "g1", 51); err == nil || err.Status != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on storage quota (50+51>100), got %+v", err)
	}
	if err := lim.CheckStorageUpload(context.Background(), "g1", 50); err != nil {
		t.Fatalf("expected 50+50<=100 to pass: %v", err)
	}
}

func TestGuardsSingleflightCacheFailModesAndBrakeExemption(t *testing.T) {
	var httpCalls atomic.Int32
	var denyAll atomic.Bool
	var down atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls.Add(1)
		time.Sleep(15 * time.Millisecond)
		if down.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if denyAll.Load() {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"allow":       false,
				"status":      402,
				"ttl_seconds": 0,
				"error": map[string]any{
					"type":    "insufficient_balance_error",
					"code":    "insufficient_balance",
					"message": "Top up required.",
				},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"allow": true})
	}))
	defer srv.Close()

	var fakeNow atomic.Int64
	fakeNow.Store(time.Unix(1763800000, 0).UnixNano())
	chain := NewGuardChain([]GuardEntry{
		{
			Name:     "billing",
			On:       []string{ActionSessionCreate, ActionSessionSendInput},
			CacheTTL: 15 * time.Second,
			FailMode: FailModeClosed,
			Guard:    NewHTTPGuard(srv.URL, 2*time.Second),
		},
	}, func() time.Time { return time.Unix(0, fakeNow.Load()) })

	// 1. Concurrent callers coalesce via singleflight & cache_ttl=15s
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := chain.Check(context.Background(), GuardCommand{GroupID: "g1", Action: ActionSessionCreate}); err != nil {
				t.Errorf("concurrent guard check failed: %v", err)
			}
		}()
	}
	wg.Wait()
	if httpCalls.Load() != 1 {
		t.Fatalf("expected singleflight + cache to make exactly 1 HTTP call, got %d", httpCalls.Load())
	}

	// Unmatched action skips with zero HTTP calls
	if err := chain.Check(context.Background(), GuardCommand{GroupID: "g1", Action: "unrelated.read"}); err != nil {
		t.Fatalf("unrelated action failed: %v", err)
	}
	if httpCalls.Load() != 1 {
		t.Fatalf("expected 0 extra calls for unmatched action, got %d", httpCalls.Load())
	}

	// 2. Expire cache & deny with 402
	fakeNow.Add(int64(20 * time.Second))
	denyAll.Store(true)
	if err := chain.Check(context.Background(), GuardCommand{GroupID: "g1", Action: ActionSessionCreate}); err == nil || err.Status != 402 {
		t.Fatalf("expected 402 deny, got %+v", err)
	}

	// 3. Engine with exhausted QPS + 402 denying guard:
	// normal user.message MUST be rejected (429 or 402),
	// whereas brake-only batches MUST bypass BOTH limits and guards!
	lim := NewLimiter(LimitsConfig{DefaultQPS: 1, DefaultBurst: 1})
	_ = lim.CheckQPS("g_brake", nil) // exhaust burst!
	eng := &Engine{Limits: lim, Guards: chain}

	if err := eng.EnforceSessionSendInput(context.Background(), "g_brake", []byte(`{"events":[{"type":"user.message"}]}`), false, nil, nil); err == nil {
		t.Fatal("expected user.message to be blocked when QPS exhausted / guard denies")
	}
	for _, brakeJSON := range [][]byte{
		[]byte(`{"events":[{"type":"user.interrupt"}]}`),
		[]byte(`{"events":[{"type":"user.tool_confirmation","tool_use_id":"t1","result":"deny"}]}`),
		[]byte(`{"events":[{"type":"user.tool_confirmation","tool_use_id":"t1","result":"deny"},{"type":"user.interrupt"}]}`),
	} {
		if err := eng.EnforceSessionSendInput(context.Background(), "g_brake", brakeJSON, false, nil, nil); err != nil {
			t.Fatalf("brake batch %s MUST be exempt, got %v", brakeJSON, err)
		}
	}
	// Mixed interrupt + user.message MUST NOT be exempt!
	if err := eng.EnforceSessionSendInput(context.Background(), "g_brake", []byte(`{"events":[{"type":"user.interrupt"},{"type":"user.message"}]}`), false, nil, nil); err == nil {
		t.Fatal("mixed interrupt + user.message MUST NOT bypass policy")
	}

	// 4. fail_mode: closed -> 503 vs fail_mode: open -> allow
	down.Store(true)
	if err := chain.Check(context.Background(), GuardCommand{GroupID: "g_down", Action: ActionSessionCreate}); err == nil || err.Status != 503 {
		t.Fatalf("expected 503 on fail_mode=closed error, got %+v", err)
	}
	openChain := NewGuardChain([]GuardEntry{{
		Name: "open", On: []string{ActionSessionCreate}, FailMode: FailModeOpen, Guard: NewHTTPGuard(srv.URL, time.Second),
	}})
	if err := openChain.Check(context.Background(), GuardCommand{GroupID: "g_down", Action: ActionSessionCreate}); err != nil {
		t.Fatalf("expected nil on fail_mode=open error, got %v", err)
	}
}

func TestGuardCacheSeparatesCommandAttributes(t *testing.T) {
	var calls atomic.Int32
	chain := NewGuardChain([]GuardEntry{{
		Name:     "role-guard",
		CacheTTL: time.Minute,
		FailMode: FailModeClosed,
		Guard: GuardFunc(func(_ context.Context, cmd GuardCommand) (*GuardDecision, error) {
			calls.Add(1)
			return &GuardDecision{Allow: cmd.Attributes["role"] == "admin"}, nil
		}),
	}})

	admin := GuardCommand{GroupID: "g1", Action: ActionSessionCreate, Attributes: map[string]string{"role": "admin"}}
	member := GuardCommand{GroupID: "g1", Action: ActionSessionCreate, Attributes: map[string]string{"role": "member"}}
	if err := chain.Check(context.Background(), admin); err != nil {
		t.Fatalf("admin should pass: %v", err)
	}
	if err := chain.Check(context.Background(), member); err == nil || err.Status != http.StatusPaymentRequired {
		t.Fatalf("member should be denied independently of admin cache, got %+v", err)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected one guard evaluation per attribute set, got %d", got)
	}
}

func TestGuardCacheKeyCanonicalizesAttributeMaps(t *testing.T) {
	first := guardCacheKey(0, GuardCommand{
		GroupID: "g1", Action: ActionSessionCreate,
		Attributes: map[string]string{"role": "admin", "email": "admin@example.com"},
	})
	secondAttributes := map[string]string{}
	secondAttributes["email"] = "admin@example.com"
	secondAttributes["role"] = "admin"
	second := guardCacheKey(0, GuardCommand{
		GroupID: "g1", Action: ActionSessionCreate, Attributes: secondAttributes,
	})
	member := guardCacheKey(0, GuardCommand{
		GroupID: "g1", Action: ActionSessionCreate,
		Attributes: map[string]string{"role": "member", "email": "admin@example.com"},
	})
	if first != second {
		t.Fatalf("equivalent attribute maps produced different keys: %q vs %q", first, second)
	}
	if first == member {
		t.Fatal("different command attributes produced the same key")
	}
}

func TestGuardSingleflightSeparatesCommandAttributes(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})
	var calls atomic.Int32
	chain := NewGuardChain([]GuardEntry{{
		Name:     "role-guard",
		FailMode: FailModeClosed,
		Guard: GuardFunc(func(_ context.Context, cmd GuardCommand) (*GuardDecision, error) {
			calls.Add(1)
			started <- struct{}{}
			<-release
			return &GuardDecision{Allow: cmd.Attributes["role"] == "admin"}, nil
		}),
	}})

	admin := GuardCommand{GroupID: "g1", Action: ActionSessionCreate, Attributes: map[string]string{"role": "admin"}}
	member := GuardCommand{GroupID: "g1", Action: ActionSessionCreate, Attributes: map[string]string{"role": "member"}}
	results := make(chan *PolicyError, 2)
	var wg sync.WaitGroup
	check := func(cmd GuardCommand) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- chain.Check(context.Background(), cmd)
		}()
	}

	check(admin)
	<-started
	check(member)
	select {
	case <-started:
	case <-time.After(time.Second):
		close(release)
		wg.Wait()
		t.Fatal("member check was coalesced with the admin singleflight call")
	}
	close(release)
	wg.Wait()
	var allowed, denied int
	for range 2 {
		if err := <-results; err == nil {
			allowed++
		} else if err.Status == http.StatusPaymentRequired {
			denied++
		}
	}
	if allowed != 1 || denied != 1 || calls.Load() != 2 {
		t.Fatalf("expected independent admin/member calls, allowed=%d denied=%d calls=%d", allowed, denied, calls.Load())
	}
}

func TestSafetyReviewerPassthroughAndHTTP(t *testing.T) {
	ctx := context.Background()
	// Nil reviewer passes through zero-latency
	dec, err := ReviewOrPassthrough(ctx, nil, SafetyReviewRequest{Content: "hello"})
	if err != nil || dec.Verdict != VerdictPass {
		t.Fatalf("expected nil reviewer passthrough, got %+v err=%v", dec, err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(SafetyReviewDecision{
			Verdict:     VerdictReplace,
			Replacement: "[redacted]",
			Reason:      "policy_match",
		})
	}))
	defer srv.Close()

	rev := NewHTTPSafetyReviewer(srv.URL, 2*time.Second, FailModeClosed)
	dec2, err := ReviewOrPassthrough(ctx, rev, SafetyReviewRequest{GroupID: "g1", SessionID: "s1", Stage: "stream_output", Content: "secret"})
	if err != nil || dec2.Verdict != VerdictReplace || dec2.Replacement != "[redacted]" {
		t.Fatalf("expected replace verdict, got %+v err=%v", dec2, err)
	}
}

func TestSafetyReviewerRejects3xx4xxAndInvalidSchemesAndEvictsGuardCache(t *testing.T) {
	ctx := context.Background()

	// 1. Invalid URL scheme MUST fail under FailModeClosed and pass under FailModeOpen
	badClosed := NewHTTPSafetyReviewer("file:///etc/passwd", time.Second, FailModeClosed)
	if _, err := badClosed.Review(ctx, SafetyReviewRequest{Content: "hi"}); err == nil {
		t.Fatal("expected error for file:// scheme under FailModeClosed")
	}
	badOpen := NewHTTPSafetyReviewer("ftp://example.com/rev", time.Second, FailModeOpen)
	if dec, err := badOpen.Review(ctx, SafetyReviewRequest{Content: "hi"}); err != nil || dec.Verdict != VerdictPass {
		t.Fatalf("expected fail-open pass for invalid scheme, got %+v err=%v", dec, err)
	}

	// 2. HTTP 4xx error JSON MUST NOT fail-open to VerdictPass under FailModeClosed
	srv4xx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"bad token"}`))
	}))
	defer srv4xx.Close()
	revClosed := NewHTTPSafetyReviewer(srv4xx.URL, time.Second, FailModeClosed)
	if dec, err := revClosed.Review(ctx, SafetyReviewRequest{Content: "secret"}); err == nil {
		t.Fatalf("expected error on HTTP 401 under FailModeClosed, got dec=%+v", dec)
	}

	// 3. HTTP 3xx redirect MUST be blocked (no redirect following) and fail under FailModeClosed
	srv3xx := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:9/evil", http.StatusFound)
	}))
	defer srv3xx.Close()
	revRedir := NewHTTPSafetyReviewer(srv3xx.URL, time.Second, FailModeClosed)
	if _, err := revRedir.Review(ctx, SafetyReviewRequest{Content: "secret"}); err == nil {
		t.Fatal("expected error on HTTP 302 redirect under FailModeClosed")
	}
	gBadScheme := NewHTTPGuard("file:///etc/passwd", time.Second)
	if _, err := gBadScheme.Check(ctx, GuardCommand{GroupID: "g1", Action: ActionSessionCreate}); err == nil {
		t.Fatal("expected HTTPGuard error for file:// scheme")
	}

	// 4. GuardChain cache eviction clears expired entries at threshold
	now := time.Now()
	chain := NewGuardChain([]GuardEntry{{
		Name: "ok", On: []string{ActionSessionCreate}, CacheTTL: time.Second, FailMode: FailModeClosed,
		Guard: GuardFunc(func(_ context.Context, _ GuardCommand) (*GuardDecision, error) {
			return &GuardDecision{Allow: true}, nil
		}),
	}})
	chain.clock = func() time.Time { return now }
	for i := 0; i < 260; i++ {
		if err := chain.Check(ctx, GuardCommand{GroupID: fmt.Sprintf("g_%d", i), Action: ActionSessionCreate}); err != nil {
			t.Fatal(err)
		}
	}
	now = now.Add(5 * time.Second)
	if err := chain.Check(ctx, GuardCommand{GroupID: "g_fresh", Action: ActionSessionCreate}); err != nil {
		t.Fatal(err)
	}
	chain.mu.RLock()
	cacheLen := len(chain.cache)
	chain.mu.RUnlock()
	if cacheLen != 1 {
		t.Fatalf("expected expired cache entries evicted leaving only 1 entry, got %d", cacheLen)
	}
}

func TestHTTPGuard3xxActiveSessionAndReviewOutputRecordEnvelope(t *testing.T) {
	ctx := context.Background()

	srv302 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:9/evil", http.StatusFound)
	}))
	defer srv302.Close()
	cClosed := NewGuardChain([]GuardEntry{{Name: "redir", On: []string{ActionSessionCreate}, FailMode: FailModeClosed, Guard: NewHTTPGuard(srv302.URL, time.Second)}})
	if err := cClosed.Check(ctx, GuardCommand{GroupID: "g1", Action: ActionSessionCreate}); err == nil || err.Status != 503 {
		t.Fatalf("expected 503 on guard 302 redirect under FailModeClosed, got %+v", err)
	}
	cOpen := NewGuardChain([]GuardEntry{{Name: "redir", On: []string{ActionSessionCreate}, FailMode: FailModeOpen, Guard: NewHTTPGuard(srv302.URL, time.Second)}})
	if err := cOpen.Check(ctx, GuardCommand{GroupID: "g1", Action: ActionSessionCreate}); err != nil {
		t.Fatalf("expected nil on guard 302 redirect under FailModeOpen, got %v", err)
	}

	lim := NewLimiter(LimitsConfig{
		DefaultQPS: 100, DefaultBurst: 100, MaxRunningSessions: 1,
		RunningSessionCounter: func(context.Context, string) (int, error) { return 1, nil },
	})
	eng := &Engine{Limits: lim}
	if err := eng.EnforceSessionSendInput(ctx, "g1", []byte(`{"events":[{"type":"user.tool_confirmation","tool_use_id":"t1","result":"allow"}]}`), true, nil, nil); err != nil {
		t.Fatalf("expected active session allow confirmation not to deadlock at cap, got %v", err)
	}
	if err := eng.EnforceSessionSendInput(ctx, "g1", []byte(`{"events":[{"type":"user.message"}]}`), false, nil, nil); err == nil || err.Status != 429 {
		t.Fatalf("expected waking idle session at cap to hit 429, got %+v", err)
	}

	// ReviewOutputEvents handles the builtin harness's record.message.content envelope + agent.mcp_tool_use/custom_tool_use
	rev := SafetyReviewerFunc(func(_ context.Context, req SafetyReviewRequest) (*SafetyReviewDecision, error) {
		if req.Stage == "stream_output" && req.Content == "bad_text" {
			return &SafetyReviewDecision{Verdict: VerdictBlock, Reason: "blocked"}, nil
		}
		if req.Stage == "tool_call" && req.ToolName == "mcp_danger" {
			return &SafetyReviewDecision{Verdict: VerdictBlock, Reason: "danger"}, nil
		}
		return &SafetyReviewDecision{Verdict: VerdictPass}, nil
	})
	recEv := contracts.NewEvent{
		Type: "agent.message",
		Body: contracts.RawJSON(`{"record":{"role":"assistant","message":{"content":[{"type":"thinking","thinking":"ok"},{"type":"text","text":"bad_text"},{"type":"toolCall","id":"call_1","name":"bash","arguments":{}}]}}}`),
	}
	outEvs, err := ReviewOutputEvents(ctx, rev, "g1", "s1", []contracts.NewEvent{recEv})
	if err != nil {
		t.Fatalf("ReviewOutputEvents agent.message: %v", err)
	}
	bStr := string(outEvs[0].Body)
	if !strings.Contains(bStr, `"redacted"`) || strings.Contains(bStr, "bad_text") || !strings.Contains(bStr, `"toolCall"`) || !strings.Contains(bStr, `"thinking"`) {
		t.Fatalf("expected text redacted while preserving thinking/toolCall blocks, got %s", bStr)
	}
	if _, err := ReviewOutputEvents(ctx, rev, "g1", "s1", []contracts.NewEvent{{
		Type: "agent.mcp_tool_use",
		Body: contracts.RawJSON(`{"name":"mcp_danger","input":{"x":1}}`),
	}}); err == nil {
		t.Fatal("expected agent.mcp_tool_use to be blocked by SafetyReviewer")
	}
}
