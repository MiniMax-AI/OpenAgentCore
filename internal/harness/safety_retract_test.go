package harness

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

func TestEnrichRetractTurnPreservesBatchContextAndSkipsInPlaceIdle(t *testing.T) {
	ref := contracts.ThreadRef{SessionID: "sess_1", ThreadID: contracts.MainThreadID}
	batch := []contracts.NewEvent{
		{
			Type:    "user.message",
			Affects: "context",
			Body:    contracts.RawJSON(`{"record":{"message_id":"msg_keep_batch","message":{"role":"user","content":[{"type":"text","text":"keep me"}]}}}`),
		},
		{
			Type:    "agent.message",
			Affects: "context",
			Body:    contracts.RawJSON(`{"record":{"message_id":"msg_retract_1","message":{"role":"assistant","content":[{"type":"text","text":"bad"}]}}}`),
		},
		{
			Type:    "agent.thread_context_replaced",
			Affects: "base",
			Body:    contracts.RawJSON(`{"operation":{"kind":"retract-turn","reason":{"kind":"output-final-recall"}},"deleted_message_ids":["msg_retract_1"],"context":[]}`),
		},
	}

	enriched, sawRecall := enrichRetractTurnContextEvents(context.Background(), nil, ref, batch)
	if !sawRecall {
		t.Fatalf("expected sawRecall=true for output-final-recall")
	}
	var retractObj struct {
		DeletedMessageIDs []string          `json:"deleted_message_ids"`
		Context           []json.RawMessage `json:"context"`
	}
	if err := json.Unmarshal(enriched[2].Body, &retractObj); err != nil {
		t.Fatal(err)
	}
	ctxBytes, _ := json.Marshal(retractObj.Context)
	if !strings.Contains(string(ctxBytes), "msg_keep_batch") || strings.Contains(string(ctxBytes), "msg_retract_1") {
		t.Fatalf("expected uncommitted batch record kept in context and retracted message omitted, got context=%s", string(ctxBytes))
	}

	// Verify in_place: true idle does NOT consume refusal flag, while final idle DOES consume & rewrite stop_reason.
	scope := &ScopeBinding{refusal: &scopeRefusalTracker{}}
	idleBatch := []contracts.NewEvent{
		{
			Type: "session.status_idle",
			Body: contracts.RawJSON(`{"in_place":true,"stop_reason":{"type":"requires_action"}}`),
		},
		{
			Type: "session.status_idle",
			Body: contracts.RawJSON(`{"stop_reason":{"type":"end_turn"}}`),
		},
	}
	rewritten, rewrote := rewriteRefusalStopReason(idleBatch, sawRecall)
	if !rewrote {
		t.Fatalf("expected final idle rewritten with refusal")
	}
	var b0, b1 map[string]any
	_ = json.Unmarshal(rewritten[0].Body, &b0)
	_ = json.Unmarshal(rewritten[1].Body, &b1)
	if b0["stop_reason"].(map[string]any)["type"] != "requires_action" {
		t.Fatalf("expected in_place idle stop_reason preserved, got %+v", b0["stop_reason"])
	}
	if b1["stop_reason"].(map[string]any)["type"] != "refusal" {
		t.Fatalf("expected final idle stop_reason=refusal, got %+v", b1["stop_reason"])
	}
	// Scope tracker stays clean unless explicitly committed.
	if scope.hasThreadRefused(contracts.MainThreadID) {
		t.Fatalf("expected clean refusal tracker before commit")
	}
}

func TestEnrichRetractTurnMultiRetractDoesNotResurrectEarlierRetracted(t *testing.T) {
	ref := contracts.ThreadRef{SessionID: "sess_multi", ThreadID: contracts.MainThreadID}
	batch := []contracts.NewEvent{
		{
			Type:    "agent.message",
			Affects: "context",
			Body:    contracts.RawJSON(`{"record":{"message_id":"msg_unsafe_0","message":{"role":"assistant","content":[{"type":"text","text":"unsafe-0"}]}}}`),
		},
		{
			Type:    "agent.thread_context_replaced",
			Affects: "base",
			Body:    contracts.RawJSON(`{"operation":{"kind":"retract-turn","reason":{"kind":"output-guide-retry"}},"deleted_message_ids":["msg_unsafe_0"],"context":[]}`),
		},
		{
			Type:    "agent.message",
			Affects: "context",
			Body:    contracts.RawJSON(`{"record":{"message_id":"msg_unsafe_0-retry","message":{"role":"assistant","content":[{"type":"text","text":"safe-0"}]}}}`),
		},
		{
			Type:    "agent.message",
			Affects: "context",
			Body:    contracts.RawJSON(`{"record":{"message_id":"msg_unsafe_1","message":{"role":"assistant","content":[{"type":"text","text":"unsafe-1"}]}}}`),
		},
		{
			Type:    "agent.thread_context_replaced",
			Affects: "base",
			Body:    contracts.RawJSON(`{"operation":{"kind":"retract-turn","reason":{"kind":"output-final-recall"}},"deleted_message_ids":["msg_unsafe_1"],"context":[]}`),
		},
	}

	enriched, sawRecall := enrichRetractTurnContextEvents(context.Background(), nil, ref, batch)
	if !sawRecall {
		t.Fatalf("expected sawRecall=true")
	}
	var lastRetract struct {
		Context []json.RawMessage `json:"context"`
	}
	if err := json.Unmarshal(enriched[4].Body, &lastRetract); err != nil {
		t.Fatal(err)
	}
	ctxStr := string(func() []byte { b, _ := json.Marshal(lastRetract.Context); return b }())
	if strings.Contains(ctxStr, `"msg_unsafe_0"`) || strings.Contains(ctxStr, `"msg_unsafe_1"`) {
		t.Fatalf("second retract-turn must not resurrect earlier retracted unsafe message: %s", ctxStr)
	}
	if !strings.Contains(ctxStr, `"msg_unsafe_0-retry"`) {
		t.Fatalf("expected safe retry message preserved in context: %s", ctxStr)
	}
}
