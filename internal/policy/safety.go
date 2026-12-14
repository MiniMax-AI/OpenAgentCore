package policy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// SafetyVerdict represents the decision returned by a pluggable SafetyReviewer.
type SafetyVerdict string

const (
	VerdictPass    SafetyVerdict = "pass"
	VerdictGuide   SafetyVerdict = "guide"
	VerdictReplace SafetyVerdict = "replace"
	VerdictBlock   SafetyVerdict = "block"
)

// SafetyReviewRequest is passed to a pluggable SafetyReviewer (input / stream_output / tool_call).
type SafetyReviewRequest struct {
	GroupID    string            `json:"group_id"`
	SessionID  string            `json:"session_id"`
	Stage      string            `json:"stage"`
	Content    string            `json:"content"`
	ToolName   string            `json:"tool_name,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// SafetyReviewDecision defines the action to take on the reviewed content.
type SafetyReviewDecision struct {
	Verdict     SafetyVerdict `json:"verdict"`
	Guidance    string        `json:"guidance,omitempty"`
	Replacement string        `json:"replacement,omitempty"`
	Reason      string        `json:"reason,omitempty"`
}

// SafetyReviewer is the single-method SPI for content safety moderation.
// Self-hosted deployments default to nil (zero external requests, zero latency).
type SafetyReviewer interface {
	Review(ctx context.Context, req SafetyReviewRequest) (*SafetyReviewDecision, error)
}

// SafetyReviewerFunc adapts a function to SafetyReviewer.
type SafetyReviewerFunc func(ctx context.Context, req SafetyReviewRequest) (*SafetyReviewDecision, error)

func (f SafetyReviewerFunc) Review(ctx context.Context, req SafetyReviewRequest) (*SafetyReviewDecision, error) {
	return f(ctx, req)
}

// ReviewOrPassthrough executes SafetyReviewer when configured, or zero-latency passes through when nil.
func ReviewOrPassthrough(ctx context.Context, reviewer SafetyReviewer, req SafetyReviewRequest) (*SafetyReviewDecision, error) {
	if reviewer == nil {
		return &SafetyReviewDecision{Verdict: VerdictPass}, nil
	}
	dec, err := reviewer.Review(ctx, req)
	if err != nil {
		return nil, err
	}
	if dec == nil || dec.Verdict == "" {
		return &SafetyReviewDecision{Verdict: VerdictPass}, nil
	}
	return dec, nil
}

// HTTPSafetyReviewer implements SafetyReviewer over HTTP/HTTPS/Unix (`use: http`).
type HTTPSafetyReviewer struct {
	url      string
	failMode string
	initErr  error
	client   *http.Client
}

func configureHTTPOrUnixClient(rawEndpoint string, timeout time.Duration, defaultUnixPath string) (string, *http.Client, error) {
	target := strings.TrimSpace(rawEndpoint)
	if target == "" {
		return "", nil, fmt.Errorf("empty HTTP endpoint URL")
	}
	if timeout <= 0 {
		timeout = 3 * time.Second
	}
	tr := &http.Transport{DisableKeepAlives: false}
	noRedirect := func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	if strings.HasPrefix(target, "unix://") {
		rest := strings.TrimPrefix(target, "unix://")
		sockPath, reqPath, hasPipe := strings.Cut(rest, "|")
		sockPath = strings.TrimSpace(sockPath)
		if sockPath == "" {
			return "", nil, fmt.Errorf("invalid unix socket endpoint %q", rawEndpoint)
		}
		if !hasPipe || strings.TrimSpace(reqPath) == "" {
			reqPath = defaultUnixPath
		}
		if !strings.HasPrefix(reqPath, "/") {
			reqPath = "/" + reqPath
		}
		dialer := &net.Dialer{Timeout: timeout}
		tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", sockPath)
		}
		return "http://unix" + reqPath, &http.Client{
			Timeout:       timeout,
			Transport:     tr,
			CheckRedirect: noRedirect,
		}, nil
	}
	u, err := url.Parse(target)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return "", nil, fmt.Errorf("unsupported endpoint URL scheme %q (want http, https, or unix)", rawEndpoint)
	}
	return target, &http.Client{
		Timeout:       timeout,
		Transport:     tr,
		CheckRedirect: noRedirect,
	}, nil
}

// NewHTTPSafetyReviewer creates an HTTP-backed SafetyReviewer supporting http://, https://, or unix://.
func NewHTTPSafetyReviewer(endpointURL string, timeout time.Duration, failMode string) *HTTPSafetyReviewer {
	if failMode == "" {
		failMode = FailModeOpen
	}
	target, client, err := configureHTTPOrUnixClient(endpointURL, timeout, "/review")
	return &HTTPSafetyReviewer{
		url:      target,
		failMode: failMode,
		initErr:  err,
		client:   client,
	}
}

func (r *HTTPSafetyReviewer) failOrError(reason string, err error) (*SafetyReviewDecision, error) {
	if strings.EqualFold(r.failMode, FailModeOpen) {
		return &SafetyReviewDecision{Verdict: VerdictPass, Reason: reason}, nil
	}
	return nil, err
}

func (r *HTTPSafetyReviewer) Review(ctx context.Context, req SafetyReviewRequest) (*SafetyReviewDecision, error) {
	if r == nil {
		return &SafetyReviewDecision{Verdict: VerdictPass}, nil
	}
	if r.initErr != nil {
		return r.failOrError("fail_open_invalid_config", r.initErr)
	}
	if r.url == "" || r.client == nil {
		return &SafetyReviewDecision{Verdict: VerdictPass}, nil
	}
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url, bytes.NewReader(payload))
	if err != nil {
		return r.failOrError("fail_open_request", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := r.client.Do(httpReq)
	if err != nil {
		return r.failOrError("fail_open_transport", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return r.failOrError(
			fmt.Sprintf("fail_open_http_%d", resp.StatusCode),
			fmt.Errorf("safety reviewer returned unexpected HTTP %d", resp.StatusCode),
		)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return r.failOrError("fail_open_read", err)
	}
	var dec SafetyReviewDecision
	if err := json.Unmarshal(raw, &dec); err != nil {
		return r.failOrError("fail_open_decode", err)
	}
	switch dec.Verdict {
	case "":
		dec.Verdict = VerdictPass
	case VerdictPass, VerdictGuide, VerdictReplace, VerdictBlock:
	default:
		return r.failOrError("fail_open_invalid_verdict", fmt.Errorf("unknown safety verdict %q", dec.Verdict))
	}
	return &dec, nil
}

// ReviewOutputEvents checks harness-emitted events (agent.message / agent.tool_use) before persistence.
// When reviewer is nil it returns the slice unchanged with zero external calls.
func extractAgentMessageBlocks(full map[string]any) ([]any, bool) {
	if rec, ok := full["record"].(map[string]any); ok {
		if msg, ok := rec["message"].(map[string]any); ok {
			if content, ok := msg["content"].([]any); ok {
				return content, true
			}
		}
	}
	if content, ok := full["content"].([]any); ok {
		return content, false
	}
	return nil, false
}

func rewriteAgentMessageTextBlocks(full map[string]any, useRecordEnvelope bool, newTextBlk map[string]any) {
	origBlocks, _ := extractAgentMessageBlocks(full)
	rewritten := make([]any, 0, len(origBlocks))
	inserted := false
	for _, rawBlk := range origBlocks {
		blk, ok := rawBlk.(map[string]any)
		if ok {
			if typ, _ := blk["type"].(string); typ == "text" {
				if !inserted {
					rewritten = append(rewritten, newTextBlk)
					inserted = true
				}
				continue
			}
		}
		rewritten = append(rewritten, rawBlk)
	}
	if !inserted {
		rewritten = append(rewritten, newTextBlk)
	}
	if useRecordEnvelope {
		rec, _ := full["record"].(map[string]any)
		msg, _ := rec["message"].(map[string]any)
		if msg != nil {
			msg["content"] = rewritten
			return
		}
	}
	full["content"] = rewritten
}

// SafetyOutputOutcome captures reviewed events along with any retract-turn metadata produced.
type SafetyOutputOutcome struct {
	Events              []contracts.NewEvent
	RetractedMessageIDs []string
	Verdict             SafetyVerdict
	Guidance            string
	Reason              string
	WholeTurnRefusal    bool
}

func extractOrAssignAgentMessageID(full map[string]any, useRecord bool, idx int) string {
	if useRecord {
		if rec, ok := full["record"].(map[string]any); ok && rec != nil {
			if mid, _ := rec["message_id"].(string); strings.TrimSpace(mid) != "" {
				return strings.TrimSpace(mid)
			}
			mid := fmt.Sprintf("msg-safety-%d", idx+1)
			rec["message_id"] = mid
			return mid
		}
	}
	if mid, _ := full["msg_id"].(string); strings.TrimSpace(mid) != "" {
		return strings.TrimSpace(mid)
	}
	if mid, _ := full["id"].(string); strings.TrimSpace(mid) != "" {
		return strings.TrimSpace(mid)
	}
	mid := fmt.Sprintf("msg-safety-%d", idx+1)
	full["msg_id"] = mid
	return mid
}

func buildRetractTurnEvent(reasonKind string, deletedIDs []string, contextEntries []any) contracts.NewEvent {
	bodyBytes, _ := json.Marshal(map[string]any{
		"operation": map[string]any{
			"kind":   "retract-turn",
			"reason": map[string]any{"kind": reasonKind},
		},
		"deleted_message_ids": deletedIDs,
		"context":             contextEntries,
	})
	return contracts.NewEvent{
		Type:    "agent.thread_context_replaced",
		Affects: "base",
		Body:    contracts.RawJSON(bodyBytes),
	}
}

// ReviewOutputBatch reviews harness-emitted events before persistence, emitting
// `agent.thread_context_replaced` (`retract-turn`) events on guide/replace/block verdicts.
func ReviewOutputBatch(ctx context.Context, reviewer SafetyReviewer, groupID, sessionID string, events []contracts.NewEvent) (*SafetyOutputOutcome, error) {
	outcome := &SafetyOutputOutcome{Verdict: VerdictPass}
	if reviewer == nil || len(events) == 0 {
		outcome.Events = events
		return outcome, nil
	}
	out := make([]contracts.NewEvent, 0, len(events)+2)
	for i := range events {
		ev := events[i]
		switch ev.Type {
		case "agent.message":
			var full map[string]any
			if err := json.Unmarshal(ev.Body, &full); err != nil || full == nil {
				out = append(out, ev)
				continue
			}
			blocks, useRecord := extractAgentMessageBlocks(full)
			if len(blocks) == 0 {
				out = append(out, ev)
				continue
			}
			var texts []string
			for _, rawBlk := range blocks {
				blk, ok := rawBlk.(map[string]any)
				if !ok {
					continue
				}
				if t, _ := blk["type"].(string); t == "text" {
					if txt, _ := blk["text"].(string); txt != "" {
						texts = append(texts, txt)
					}
				}
			}
			if len(texts) == 0 {
				out = append(out, ev)
				continue
			}
			dec, err := ReviewOrPassthrough(ctx, reviewer, SafetyReviewRequest{
				GroupID:   groupID,
				SessionID: sessionID,
				Stage:     "stream_output",
				Content:   strings.Join(texts, "\n"),
			})
			if err != nil {
				return nil, err
			}
			switch dec.Verdict {
			case VerdictBlock:
				origID := extractOrAssignAgentMessageID(full, useRecord, i)
				rewriteAgentMessageTextBlocks(full, useRecord, map[string]any{"type": "redacted"})
				redactedBytes, mErr := json.Marshal(full)
				if mErr == nil {
					ev.Body = redactedBytes
				}
				out = append(out, ev)
				ctxEntries := []any{}
				if useRecord {
					if recObj, ok := full["record"].(map[string]any); ok && recObj != nil {
						ctxEntries = []any{map[string]any{"record": recObj}}
					}
				}
				out = append(out, buildRetractTurnEvent("output-final-recall", []string{origID}, ctxEntries))
				outcome.RetractedMessageIDs = append(outcome.RetractedMessageIDs, origID)
				outcome.Verdict = VerdictBlock
				outcome.Reason = dec.Reason
				outcome.WholeTurnRefusal = true

			case VerdictReplace, VerdictGuide:
				repText := strings.TrimSpace(dec.Replacement)
				if repText == "" && dec.Verdict == VerdictGuide {
					repText = strings.TrimSpace(dec.Guidance)
				}
				if repText == "" {
					repText = "Response adjusted to comply with content safety policy."
				}
				origID := extractOrAssignAgentMessageID(full, useRecord, i)
				if origBytes, oErr := json.Marshal(full); oErr == nil {
					ev.Body = origBytes
				}
				out = append(out, ev)
				out = append(out, buildRetractTurnEvent("output-guide-retry", []string{origID}, []any{}))

				// Clone full payload for replacement event with a distinct retry message_id.
				var repFull map[string]any
				_ = json.Unmarshal(ev.Body, &repFull)
				if useRecord {
					if recObj, ok := repFull["record"].(map[string]any); ok && recObj != nil {
						recObj["message_id"] = origID + "-retry"
					}
				} else {
					repFull["msg_id"] = origID + "-retry"
				}
				rewriteAgentMessageTextBlocks(repFull, useRecord, map[string]any{"type": "text", "text": repText})
				repEv := contracts.NewEvent{
					Type:    "agent.message",
					Affects: ev.Affects,
				}
				if b, mErr := json.Marshal(repFull); mErr == nil {
					repEv.Body = b
				}
				out = append(out, repEv)
				outcome.RetractedMessageIDs = append(outcome.RetractedMessageIDs, origID)
				outcome.Verdict = dec.Verdict
				outcome.Guidance = dec.Guidance
				outcome.Reason = dec.Reason

			default:
				out = append(out, ev)
			}

		case "agent.tool_use", "agent.mcp_tool_use", "agent.custom_tool_use":
			var body struct {
				Name  string          `json:"name"`
				Input json.RawMessage `json:"input"`
			}
			if err := json.Unmarshal(ev.Body, &body); err != nil {
				out = append(out, ev)
				continue
			}
			dec, err := ReviewOrPassthrough(ctx, reviewer, SafetyReviewRequest{
				GroupID:   groupID,
				SessionID: sessionID,
				Stage:     "tool_call",
				ToolName:  body.Name,
				Content:   string(body.Input),
			})
			if err != nil {
				return nil, err
			}
			if dec.Verdict == VerdictBlock {
				return nil, fmt.Errorf("tool call %q blocked by safety reviewer: %s", body.Name, dec.Reason)
			}
			out = append(out, ev)

		default:
			out = append(out, ev)
		}
	}
	outcome.Events = out
	return outcome, nil
}

// ReviewOutputEvents checks harness-emitted events before persistence.
// When reviewer is nil it returns the slice unchanged with zero external calls.
func ReviewOutputEvents(ctx context.Context, reviewer SafetyReviewer, groupID, sessionID string, events []contracts.NewEvent) ([]contracts.NewEvent, error) {
	out, err := ReviewOutputBatch(ctx, reviewer, groupID, sessionID, events)
	if err != nil {
		return nil, err
	}
	return out.Events, nil
}
