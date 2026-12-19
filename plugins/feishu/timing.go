package feishu

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Only numeric spans are needed. In particular don't retain trace previews,
// input, tool output, or the contents of a model's thinking.
type timingSpan struct {
	Kind, Name, Status string
	Thread             string `json:"thread_id"`
	Start              int64  `json:"start_ms"`
	End                int64  `json:"end_ms"`
	Tokens             int64  `json:"output_tokens"`
	Attributes         struct {
		Stop  string `json:"stop_reason"`
		State string `json:"state"`
		// On an ma.sandbox.create span: how the start reached a usable sandbox ("new",
		// "resumed_running", "resumed_paused"), set only when it succeeded.
		SandboxKind string `json:"ma.sandbox.kind"`
	} `json:"attributes"`
}

// One instance per Feishu message. Reconnects replay the current draft from
// byte zero, but don't undo a change of draft we already saw on this turn.
type liveOutput struct {
	id       string
	bytes    int64
	replaced bool
}

// A new draft needs a fresh sample of the model request's start time.
func (l *liveOutput) observe(ev sessionEvent) bool {
	if ev.PreviewBytes > 0 {
		if l.id != ev.ID {
			*l = liveOutput{id: ev.ID, replaced: l.id != ""}
		}
		l.bytes += ev.PreviewBytes
		return l.bytes == ev.PreviewBytes
	}
	if ev.Type == streamStart || ev.Type == "agent.message" || ev.Type == "agent.thinking" || strings.HasSuffix(ev.Type, "tool_use") {
		l.bytes = 0
	}
	return false
}

// Read the trace on changes of model request or tool state, not every clock tick.
func (c *oacClient) timingSpans(ctx context.Context, group, session string, timeout time.Duration) []timingSpan {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var trace struct{ Spans []timingSpan }
	err := c.call(ctx, group, http.MethodGet, "/v1/sessions/"+url.PathEscape(session)+"/trace?limit=5000", nil, &trace)
	if err != nil {
		return nil
	}
	return trace.Spans
}

// A model request that failed, or was aborted, answered nothing, so neither its time nor the
// wait before the next attempt counts toward TPS.
func failedAttempt(s timingSpan) bool {
	return s.Kind == "llm" && s.Status == "error"
}

type cardTiming struct {
	received, taken int64
	idleID          string
	spans           []timingSpan
	live            liveOutput
}

// Only the final session event knows whether a child still needs approval.
func (c *cardTiming) footer(english bool, at time.Time, stop string) string {
	received, taken := c.received, c.taken
	running := stop == ""
	end := at.UnixMilli()
	if received <= 0 || end < received {
		return ""
	}
	tps, boot := "—", " —"

	// The stream timestamps a user message when it is taken in. The
	// preceding turn can still be doing work after the message arrived.
	// A truncated trace may contain neither this input nor the final stop.
	var childEnd int64
	var pending int
	var mainEnd, childStop int64
	anchored := false
	for _, s := range c.spans {
		if s.Thread != "main" {
			// A child's stop is forwarded on the main thread with a new
			// timestamp. Its ID keeps the original thread:sevt_… prefix.
			if s.Kind == "subagent" && s.Status != "running" && s.End <= end && strings.HasPrefix(c.idleID, s.Thread+":sevt_") {
				childStop = max(childStop, s.End)
			}
			// Preview frames have no thread ID. Don't estimate during
			// a request that overlaps another thread's model output.
			if s.Kind == "llm" {
				childEnd = max(childEnd, s.End)
			}
			continue
		}
		if s.Start == taken && s.Kind == "user_input" {
			anchored = true
		}
		if s.Kind == "turn" && s.End >= taken && s.End <= end && s.Attributes.Stop != "" {
			mainEnd = s.End
		}
		// The chronological trace can leave interrupted requests open.
		if s.Kind == "llm" {
			if s.Status == "running" {
				pending++
			} else if s.Status == "ok" && s.Tokens > 0 {
				pending = 0
			}
		}
	}
	complete := mainEnd > 0 && (mainEnd == end || childStop >= mainEnd)
	if anchored && (running || complete) && taken > 0 && taken <= end {
		var ms, tokens, active, create int64
		var existing, changedLease, sandboxTool, succeeded, incomplete bool
		var resumed bool
		for _, s := range c.spans {
			// All threads share the sandbox. Count only main-thread model requests for TPS.
			if s.Kind == "sandbox_tool" && s.Start >= taken && s.Start < end {
				sandboxTool = true
				succeeded = succeeded || (s.Status == "ok" && s.End <= end)
			}
			if s.Thread != "main" {
				continue
			}
			if s.Kind == "work" && strings.HasPrefix(s.Name, "work.gen_") && s.Start < end {
				if s.Start < taken {
					// The end of an active lease is its last update, not its expiry.
					existing = existing || s.Attributes.State == "active" || s.End >= end
				} else {
					changedLease = true
				}
			}
			if running && s.Kind == "llm" && s.Status == "running" && s.Start >= taken && s.Start < end {
				active = max(active, s.Start)
				continue
			}
			if s.Start < taken || s.End > end || s.End <= s.Start || failedAttempt(s) {
				continue
			}
			switch s.Kind {
			case "llm":
				if s.Status == "ok" && s.Tokens > 0 {
					tokens += s.Tokens
					ms += s.End - s.Start
				} else {
					incomplete = true
				}
			case "work":
				if s.Name == "ma.sandbox.create" {
					// The trace includes failed create calls and retries.
					create += s.End - s.Start
					switch s.Attributes.SandboxKind {
					case "resumed_running", "resumed_paused":
						resumed = true
					}
				}
			}
		}
		// Effective throughput: sum output tokens / sum model request time.
		if active > 0 && childEnd <= active && c.live.bytes > 0 && !incomplete && (pending == 1 || c.live.replaced) {
			// Output token usage arrives only when a model request commits.
			// Estimate just the open request (~4 UTF-8 bytes/token).
			tps = fmt.Sprintf("≈%.0f", (float64(tokens)+float64(c.live.bytes)/4)*1000/float64(ms+end-active))
		} else if ms > 0 && !incomplete {
			tps = fmt.Sprintf("%.1f", float64(tokens)*1000/float64(ms))
		}
		switch {
		case resumed && create < 10:
			boot = fmt.Sprintf(pick(english, "复用 %dms", " reused %dms"), create)
		case resumed:
			boot = fmt.Sprintf(pick(english, "复用 %.2fs", " reused %.2fs"), float64(create)/1000)
		case create > 0 && create < 10:
			boot = fmt.Sprintf(pick(english, "启动请求 %dms", " create calls %dms"), create)
		case create > 0:
			boot = fmt.Sprintf(pick(english, "启动请求 %.2fs", " create calls %.2fs"), float64(create)/1000)
		// A pending approval also gets a tool span, before any work is done.
		case succeeded && stop == "end_turn" && existing && !changedLease:
			boot = pick(english, "复用", " reused")
		case !sandboxTool && ms > 0 && !changedLease:
			boot = pick(english, "未调用", " unused")
		}
	}
	if running {
		return fmt.Sprintf(pick(english, "TPS %s · 已用 %ds", "TPS %s · Elapsed %ds"), tps, (end-received)/1000)
	}
	return fmt.Sprintf(pick(english, "TPS %s · 沙箱%s · 总耗时 %.2fs", "TPS %s · Sandbox%s · Total %.2fs"), tps, boot, float64(end-received)/1000)
}
