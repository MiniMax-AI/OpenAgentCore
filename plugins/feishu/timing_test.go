package feishu

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCardTimingCountsOnlyThisMessagesModelRequests(t *testing.T) {
	spans := []timingSpan{
		{Kind: "user_input", Thread: "main", Start: 1000},
		// The preceding turn can finish a model call while this message waits.
		{Kind: "llm", Thread: "main", Start: 1010, End: 1080, Tokens: 800, Status: "ok"},
		{Kind: "user_input", Thread: "main", Start: 1100},
		{Kind: "llm", Thread: "main", Start: 1200, End: 2200, Tokens: 70, Status: "ok"},
		{Kind: "llm", Thread: "child", Start: 1200, End: 2200, Tokens: 800, Status: "ok"},
		{Kind: "sandbox_tool", Thread: "main", Start: 2250, End: 3000, Status: "ok"},
		{Kind: "work", Thread: "main", Name: "ma.sandbox.create", Start: 2260, End: 2430},
		{Kind: "llm", Thread: "main", Start: 3000, End: 3999, Status: "running"},
		{Kind: "turn", Thread: "main", Start: 1101, End: 5000},
	}
	end := time.UnixMilli(5000)
	clock := cardTiming{received: 1000, taken: 1100, spans: spans, live: liveOutput{bytes: 800}}
	if got := clock.footer(false, end, ""); got != "TPS ≈90 · 已用 4s" {
		t.Fatal(got)
	}
	clock.live.bytes += 200
	if got := clock.footer(true, end.Add(time.Second), ""); got != "TPS ≈80 · Elapsed 5s" {
		t.Fatal(got)
	}
	spans[4].End = 4999
	if got := clock.footer(false, end, ""); got != "TPS 70.0 · 已用 4s" {
		t.Fatal(got)
	}
	spans[7].Status, spans[7].End, spans[7].Tokens = "ok", 5000, 170
	// A partial trace must never turn an estimate into a final number.
	if got := clock.footer(false, end, "end_turn"); got != "TPS — · 沙箱 — · 总耗时 4.00s" {
		t.Fatal(got)
	}
	spans[8].Attributes.Stop = "end_turn"
	if got := clock.footer(false, end, "end_turn"); got != "TPS 80.0 · 沙箱启动请求 0.17s · 总耗时 4.00s" {
		t.Fatal(got)
	}
	spans[6] = timingSpan{Kind: "work", Thread: "main", Name: "work.gen_1", Start: 800, End: 900}
	spans[6].Attributes.State = "active"
	if got := clock.footer(true, end, "end_turn"); got != "TPS 80.0 · Sandbox reused · Total 4.00s" {
		t.Fatal(got)
	}
}

func TestDraftsAreCountedOnceAcrossStreamReplay(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := strings.Join(r.URL.Query()["event_deltas"], ","); got != "agent.message,agent.thinking" {
			t.Error(got)
		}
		fmt.Fprint(w, "event: ping\ndata: {}\n\n")
		fmt.Fprint(w, "event: event_delta\ndata: {\"type\":\"event_delta\",\"event_id\":\"m:thinking:0\",\"delta\":{\"thinking\":\"private\"}}\n\n")
		fmt.Fprint(w, "event: event_delta\ndata: {\"type\":\"event_delta\",\"event_id\":\"m:message\",\"delta\":{\"content\":{\"text\":\"草稿\"}}}\n\n")
	}))
	defer server.Close()
	client := newOACClient(server.URL, "test")
	var live liveOutput
	for range 2 {
		var events []sessionEvent
		_ = client.streamOnce(context.Background(), "group", "s", 7, func(ev sessionEvent) { events = append(events, ev); live.observe(ev) })
		if len(events) != 3 || live.bytes != 13 || strings.Contains(toJSON(events), "private") || strings.Contains(toJSON(events), "草稿") {
			t.Fatal("expected only byte counts from the current draft")
		}
	}
	live.observe(sessionEvent{Type: "agent.tool_use"})
	if live.bytes != 0 {
		t.Fatal("a tool kept the preceding draft")
	}
}

func TestChildFinishesAfterMainAndApprovalDoesNotReuseSandbox(t *testing.T) {
	spans := []timingSpan{
		{Kind: "user_input", Thread: "main", Start: 1100},
		{Kind: "work", Thread: "main", Name: "work.gen_1", Start: 900, End: 4500},
		{Kind: "llm", Thread: "main", Start: 1200, End: 2200, Tokens: 70, Status: "ok"},
		{Kind: "turn", Thread: "main", Start: 1100, End: 2500},
		{Kind: "subagent", Thread: "child", Start: 1300, End: 4000, Status: "ok"},
	}
	spans[3].Attributes.Stop = "end_turn"
	clock := cardTiming{received: 1000, taken: 1100, spans: spans}
	// The child's stop reaches the main thread a millisecond later.
	clock.idleID = "child:sevt_8:session_idle"
	if got := clock.footer(true, time.UnixMilli(4001), "end_turn"); !strings.Contains(got, "TPS 70.0") {
		t.Error(got)
	}
	clock.idleID = "other:sevt_8:session_idle"
	if got := clock.footer(true, time.UnixMilli(4000), "end_turn"); !strings.Contains(got, "TPS —") {
		t.Error(got)
	}
	// The main thread finished normally, while a child is waiting for approval.
	spans[4] = timingSpan{Kind: "sandbox_tool", Thread: "child", Start: 2250, End: 2500, Status: "ok"}
	if got := clock.footer(true, time.UnixMilli(2500), "requires_action"); strings.Contains(got, "reused") {
		t.Error(got)
	}
}

func TestChildSandboxUseIsNotReportedAsUnused(t *testing.T) {
	spans := []timingSpan{
		{Kind: "user_input", Thread: "main", Start: 1100},
		{Kind: "llm", Thread: "main", Start: 1200, End: 2200, Tokens: 70, Status: "ok"},
		{Kind: "sandbox_tool", Thread: "child", Start: 2250, End: 2400, Status: "ok"},
		{Kind: "turn", Thread: "main", Start: 1100, End: 2500},
	}
	spans[3].Attributes.Stop = "end_turn"
	clock := cardTiming{received: 1000, taken: 1100, spans: spans}
	if got := clock.footer(true, time.UnixMilli(2500), "end_turn"); strings.Contains(got, "unused") {
		t.Fatal(got)
	}
}

func TestSandboxTimeDescribesAttemptsEvenWhenCreationFails(t *testing.T) {
	clock := cardTiming{received: 1000, taken: 1100, spans: []timingSpan{
		{Kind: "user_input", Thread: "main", Start: 1100},
		{Kind: "turn", Thread: "main", Start: 1100, End: 2500},
		{Kind: "work", Thread: "main", Name: "ma.sandbox.create", Start: 1300, End: 1310, Status: "ok"},
	}}
	clock.spans[1].Attributes.Stop = "error"
	if got := clock.footer(false, time.UnixMilli(2500), "error"); !strings.Contains(got, "沙箱启动请求 0.01s") {
		t.Fatal(got)
	}
	clock.spans = append(clock.spans, timingSpan{Kind: "work", Thread: "main", Name: "ma.sandbox.create", Start: 1500, End: 1600, Status: "ok"})
	if got := clock.footer(true, time.UnixMilli(2500), "error"); !strings.Contains(got, "Sandbox create calls 0.11s") {
		t.Fatal(got)
	}
}

func TestFailedAttemptsLeaveTheThroughputOfTheRequestsThatAnswered(t *testing.T) {
	spans := []timingSpan{
		{Kind: "llm", Thread: "main", Start: 500, End: 4000, Status: "running"},
		{Kind: "user_input", Thread: "main", Start: 1100},
		{Kind: "llm", Thread: "main", Start: 1200, End: 1300, Status: "error"},
		{Kind: "llm", Thread: "main", Start: 1800, End: 1900, Status: "error"},
		{Kind: "llm", Thread: "main", Start: 2000, End: 3000, Tokens: 70, Status: "ok"},
		{Kind: "llm", Thread: "main", Start: 3500, End: 4000, Status: "running"},
		{Kind: "turn", Thread: "main", Start: 1100, End: 4000},
	}
	spans[2].Attributes.Stop = "aborted"
	clock := cardTiming{received: 1000, taken: 1100, spans: spans, live: liveOutput{bytes: 400}}
	if got := clock.footer(false, time.UnixMilli(4000), ""); got != "TPS ≈113 · 已用 3s" {
		t.Error(got)
	}
	spans[0].End, spans[6].End = 5000, 5000
	spans[5].Status, spans[5].End, spans[5].Tokens = "ok", 5000, 100
	spans[6].Attributes.Stop = "end_turn"
	if got := clock.footer(false, time.UnixMilli(5000), "end_turn"); !strings.HasPrefix(got, "TPS 68.0 · ") {
		t.Error(got)
	}
}

func TestCardTimingResumedSandboxReadsAsReuse(t *testing.T) {
	spans := []timingSpan{
		{Kind: "user_input", Thread: "main", Start: 1100},
		{Kind: "sandbox_tool", Thread: "main", Start: 1200, End: 1800, Status: "ok"},
		{Kind: "turn", Thread: "main", Start: 1100, End: 2000},
		{Kind: "work", Thread: "main", Name: "ma.sandbox.create", Start: 1150, End: 1480},
	}
	spans[2].Attributes.Stop = "end_turn"
	clock := cardTiming{received: 1000, taken: 1100, spans: spans}

	spans[3].Attributes.SandboxKind = "resumed_paused"
	if got := clock.footer(false, time.UnixMilli(2000), "end_turn"); !strings.Contains(got, "沙箱复用 0.33s") {
		t.Fatalf("a resumed start should read as a reuse with its duration: %s", got)
	}

	spans[3].Attributes.SandboxKind = ""
	if got := clock.footer(false, time.UnixMilli(2000), "end_turn"); !strings.Contains(got, "沙箱启动请求 0.33s") {
		t.Fatalf("without a kind a start reads as a first start: %s", got)
	}
}
