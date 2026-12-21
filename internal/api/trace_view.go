package api

import (
	"encoding/json"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
)

// TraceSpan models one normalized span node rendered in the distributed waterfall and inspector.
type TraceSpan struct {
	SpanID         string            `json:"span_id"`
	ParentSpanID   string            `json:"parent_span_id,omitempty"`
	TraceID        string            `json:"trace_id,omitempty"`
	Service        string            `json:"service"`
	Component      string            `json:"component"`
	Kind           string            `json:"kind"` // turn | llm | sandbox_tool | mcp_tool | custom_tool | loop_tool | subagent | work | http | rpc | user_input
	Name           string            `json:"name"`
	ThreadID       string            `json:"thread_id"`
	StartMs        int64             `json:"start_ms"`
	EndMs          int64             `json:"end_ms"`
	DurationMs     int64             `json:"duration_ms"`
	Status         string            `json:"status"` // ok | error | running | paused
	IsCriticalPath bool              `json:"is_critical_path"`
	Model          string            `json:"model,omitempty"`
	InputTokens    int64             `json:"input_tokens,omitempty"`
	OutputTokens   int64             `json:"output_tokens,omitempty"`
	InputPreview   string            `json:"input_preview,omitempty"`
	OutputPreview  string            `json:"output_preview,omitempty"`
	Attributes     map[string]string `json:"attributes,omitempty"`
}

// TraceTopologyNode summarizes one architectural node participating in this session.
type TraceTopologyNode struct {
	ID         string `json:"id"`
	Label      string `json:"label"`
	Layer      string `json:"layer"` // client | control | runner | driver | execution | upstream
	Count      int    `json:"count"`
	TotalMs    int64  `json:"total_ms"`
	ErrorCount int    `json:"error_count"`
	Status     string `json:"status"` // ok | error | active | idle
}

// TraceTopologyEdge describes observed calls and average latency between two nodes.
type TraceTopologyEdge struct {
	From       string `json:"from"`
	To         string `json:"to"`
	Protocol   string `json:"protocol"`
	Count      int    `json:"count"`
	AvgMs      int64  `json:"avg_ms"`
	ErrorCount int    `json:"error_count"`
}

// TraceSummary aggregates key latency, token, tool, and error metrics for the session.
type TraceSummary struct {
	TotalDurationMs int64 `json:"total_duration_ms"`
	CriticalPathMs  int64 `json:"critical_path_ms"`
	TurnCount       int   `json:"turn_count"`
	LLMCalls        int   `json:"llm_calls"`
	ToolCalls       int   `json:"tool_calls"`
	SandboxCalls    int   `json:"sandbox_calls"`
	MCPCalls        int   `json:"mcp_calls"`
	ChildThreads    int   `json:"child_threads"`
	ErrorCount      int   `json:"error_count"`
	InputTokens     int64 `json:"input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
}

// SessionTraceResponse is returned by GET /v1/sessions/:id/trace.
type SessionTraceResponse struct {
	SessionID          string              `json:"session_id"`
	SessionStatus      string              `json:"session_status"`
	StartMs            int64               `json:"start_ms"`
	EndMs              int64               `json:"end_ms"`
	TraceIDs           []string            `json:"trace_ids"`
	TraceUIURLTemplate string              `json:"trace_ui_url_template,omitempty"`
	Summary            TraceSummary        `json:"summary"`
	Nodes              []TraceTopologyNode `json:"nodes"`
	Edges              []TraceTopologyEdge `json:"edges"`
	Spans              []TraceSpan         `json:"spans"`
}

func truncatePreview(s string, maxLen int) string {
	s = strings.TrimSpace(telemetry.ScrubSecrets(s))
	if s == "" || maxLen <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + "..."
}

func sanitizeTraceAttributes(attrs map[string]string) map[string]string {
	if len(attrs) == 0 {
		return nil
	}
	out := make(map[string]string, len(attrs))
	for k, v := range attrs {
		out[k] = telemetry.ScrubSecrets(v)
	}
	return out
}

func extractTraceIDFromHeader(tp string) string {
	if sc, ok := telemetry.ParseTraceparent(tp); ok {
		return sc.TraceIDHex()
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// A provider error can echo arbitrary headers and URLs. Only return a known
// status or category to the inspector, never text copied from the response.
var modelHTTPStatus = regexp.MustCompile(`(?i)(?:^|\b(?:http(?:/\d(?:\.\d)?)?|status(?:[_ ]code)?|answered)[:= ]+)([45][0-9]{2})\b`)

func modelFailurePreview(message string) string {
	message = strings.ToLower(strings.TrimSpace(message))
	if match := modelHTTPStatus.FindStringSubmatch(message); match != nil {
		code, _ := strconv.Atoi(match[1])
		return strings.TrimSpace("HTTP " + match[1] + " " + http.StatusText(code))
	}
	switch {
	case strings.Contains(message, "timeout"), strings.Contains(message, "timed out"), strings.Contains(message, "deadline exceeded"):
		return "Request timed out"
	case strings.Contains(message, "rate limit"):
		return "Rate limited"
	case strings.Contains(message, "network"), strings.Contains(message, "connection"):
		return "Network error"
	default:
		return "Model request failed"
	}
}

// Request IDs are <call>:<attempt>. Keep opaque IDs distinct and leave their
// retry count unknown.
func modelAttempt(id string) (string, int) {
	if i := strings.LastIndexByte(id, ':'); i > 0 {
		if n, err := strconv.Atoi(id[i+1:]); err == nil && n > 0 {
			return id[:i], n
		}
	}
	return id, 0
}

func (cp *ControlPlane) handleSessionTrace(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, groupID, sessionID string) {
	if err := checkQueryParams(r, dialect, "limit"); err != nil {
		writeStoreError(w, err)
		return
	}
	limit := 2000
	if rawLim := strings.TrimSpace(r.URL.Query().Get("limit")); rawLim != "" {
		parsed, pErr := strconv.Atoi(rawLim)
		if pErr != nil || parsed <= 0 || parsed > 5000 {
			writeStoreError(w, &store.InvalidInputError{Message: "limit must be an integer between 1 and 5000"})
			return
		}
		limit = parsed
	}

	sess, err := cp.Sessions.GetSession(r.Context(), groupID, sessionID)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	evRows, err := cp.Events.SessionTraceEvents(r.Context(), sessionID, limit)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	workRows, err := cp.Events.SessionWorkHistory(r.Context(), sessionID)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	claimRows, err := cp.Events.SessionRunClaims(r.Context(), sessionID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	// runnerAt names the runner whose claim was the latest one on threadID when a turn started.
	runnerAt := func(threadID string, atMs int64) string {
		owner := ""
		for _, c := range claimRows {
			if c.ThreadID == threadID && c.ClaimedAt <= atMs {
				owner = c.Owner
			}
		}
		return owner
	}

	nowMs := time.Now().UnixMilli()
	traceIDSet := make(map[string]struct{})
	traceIDs := make([]string, 0)
	addTraceID := func(tid string) {
		if tid == "" {
			return
		}
		if _, ok := traceIDSet[tid]; !ok {
			traceIDSet[tid] = struct{}{}
			traceIDs = append(traceIDs, tid)
		}
	}

	threadSet := make(map[string]struct{})
	activeTurnByThread := make(map[string]int) // threadId -> index in spans
	llmSpanByReqID := make(map[string]int)
	activeLLMByThread := make(map[string]int)
	latestLLM := make(map[string]int)
	// Attach a switch to the failed primary request. Follow just the first
	// fallback call, including its retries, without creating extra LLM spans.
	type switchTrace struct {
		at      int64
		attrs   map[string]string
		call    string
		attempt int
	}
	switches := make(map[string]*switchTrace)
	// Starts and receipts can be missing independently. A later receipt can
	// supply a result but only attempt one's start can supply the delay.
	observeFallback := func(thread, id, alias string, at int64, result string) {
		sw := switches[thread]
		if sw == nil {
			return
		}
		call, attempt := modelAttempt(id)
		if id == "" || sw.attrs["fallback_model"] != alias || (sw.call != "" && sw.call != call) {
			delete(switches, thread)
			return
		}
		if attempt < sw.attempt {
			return
		}
		if sw.call == "" && result == "" && attempt == 1 {
			sw.attrs["switch_delay_ms"] = strconv.FormatInt(at-sw.at, 10)
		}
		sw.call, sw.attempt = call, attempt
		sw.attrs["fallback_request_id"] = id
		sw.attrs["fallback_result"] = firstNonEmpty(result, "unknown")
		if result == "ok" {
			delete(switches, thread)
		}
	}
	toolSpanByUseID := make(map[string]int)
	spawnTaskByThread := make(map[string]string) // childThreadId -> task span_id

	spans := make([]TraceSpan, 0)
	var minStartMs, maxEndMs int64
	updateBounds := func(sMs, eMs int64) {
		if sMs > 0 && (minStartMs == 0 || sMs < minStartMs) {
			minStartMs = sMs
		}
		if eMs > maxEndMs {
			maxEndMs = eMs
		}
	}
	// When its thread moved on from each model request still open then.
	movedOnAt := make(map[int]int64)
	threadMovedOn := func(threadID string, atMs int64) {
		if idx, ok := activeLLMByThread[threadID]; ok {
			movedOnAt[idx] = atMs
			delete(activeLLMByThread, threadID)
		}
	}

	for _, ev := range evRows {
		if contracts.IsGraderThreadID(ev.ThreadID) {
			continue
		}
		threadID := firstNonEmpty(ev.ThreadID, contracts.MainThreadID)
		threadSet[threadID] = struct{}{}
		tid := extractTraceIDFromHeader(ev.TraceCtx)
		addTraceID(tid)
		parentTurnSpanID := ""
		if idx, ok := activeTurnByThread[threadID]; ok {
			parentTurnSpanID = spans[idx].SpanID
		}

		switch ev.Type {
		case "session.thread_created":
			var b struct {
				ToolUseID string `json:"tool_use_id"`
			}
			_ = json.Unmarshal(ev.Body, &b)
			if b.ToolUseID != "" {
				spawnTaskByThread[threadID] = "tool:" + b.ToolUseID
			}

		case "user.message", "user.interrupt":
			var b struct {
				Content json.RawMessage `json:"content"`
			}
			_ = json.Unmarshal(ev.Body, &b)
			preview := truncatePreview(string(b.Content), 280)
			if ev.Type == "user.interrupt" {
				preview = "user.interrupt"
			}
			spans = append(spans, TraceSpan{
				SpanID:       "ev:" + ev.EventID,
				ParentSpanID: spawnTaskByThread[threadID],
				TraceID:      tid,
				Service:      "oac-api",
				Component:    "EventLog Ingress",
				Kind:         "user_input",
				Name:         ev.Type,
				ThreadID:     threadID,
				StartMs:      ev.CreatedAt,
				EndMs:        ev.CreatedAt + 1,
				DurationMs:   1,
				Status:       "ok",
				InputPreview: preview,
				Attributes: map[string]string{
					"event_id": ev.EventID,
					"seq":      strconv.FormatInt(ev.Seq, 10),
				},
			})
			updateBounds(ev.CreatedAt, ev.CreatedAt+1)

		case "session.status_running":
			threadMovedOn(threadID, ev.CreatedAt)
			// Close any previously open turn on the same thread cleanly.
			if prevIdx, ok := activeTurnByThread[threadID]; ok {
				if spans[prevIdx].EndMs < ev.CreatedAt {
					spans[prevIdx].EndMs = ev.CreatedAt
					spans[prevIdx].DurationMs = maxInt64(1, ev.CreatedAt-spans[prevIdx].StartMs)
				}
				spans[prevIdx].Status = "ok"
			}
			turnIdx := len(spans)
			pSpan := spawnTaskByThread[threadID]
			kind := "turn"
			svc := "oac-runner"
			comp := "Runner Turn"
			name := "turn." + threadID
			if threadID != contracts.MainThreadID {
				kind = "subagent"
				svc = "subagent"
				comp = "Child Thread"
			}
			spans = append(spans, TraceSpan{
				SpanID:       "turn:" + ev.EventID,
				ParentSpanID: pSpan,
				TraceID:      tid,
				Service:      svc,
				Component:    comp,
				Kind:         kind,
				Name:         name,
				ThreadID:     threadID,
				StartMs:      ev.CreatedAt,
				EndMs:        nowMs,
				DurationMs:   maxInt64(1, nowMs-ev.CreatedAt),
				Status:       "running",
				Attributes: map[string]string{
					"thread_id": threadID,
					"seq":       strconv.FormatInt(ev.Seq, 10),
				},
			})
			if owner := runnerAt(threadID, ev.CreatedAt); owner != "" {
				spans[turnIdx].Attributes["owner"] = owner
			}
			activeTurnByThread[threadID] = turnIdx
			updateBounds(ev.CreatedAt, ev.CreatedAt+1)

		case "session.status_idle", "session.status_yielded", "session.thread_status_terminated":
			threadMovedOn(threadID, ev.CreatedAt)
			if ev.Type == "session.thread_status_terminated" || store.EndsTurn(contracts.StoredEvent{Type: ev.Type, Body: ev.Body}) {
				delete(latestLLM, threadID)
				delete(switches, threadID)
			}
			statusVal := "ok"
			stopReasonType := ""
			var b struct {
				StopReason struct {
					Type string `json:"type"`
				} `json:"stop_reason"`
			}
			_ = json.Unmarshal(ev.Body, &b)
			stopReasonType = b.StopReason.Type
			if stopReasonType == "retries_exhausted" || stopReasonType == "error" {
				statusVal = "error"
			} else if stopReasonType == "requires_action" || ev.Type == "session.status_yielded" {
				statusVal = "paused"
			}
			if idx, ok := activeTurnByThread[threadID]; ok {
				spans[idx].EndMs = maxInt64(ev.CreatedAt, spans[idx].StartMs+1)
				spans[idx].DurationMs = maxInt64(1, spans[idx].EndMs-spans[idx].StartMs)
				spans[idx].Status = statusVal
				if stopReasonType != "" {
					spans[idx].Attributes["stop_reason"] = stopReasonType
				}
				delete(activeTurnByThread, threadID)
				updateBounds(spans[idx].StartMs, spans[idx].EndMs)
			}

		case contracts.EventModelSwitched:
			idx, ok := latestLLM[threadID]
			if !ok || spans[idx].Status != "error" {
				continue
			}
			var b struct {
				Model         struct{ ID string }      `json:"model"`
				FallbackModel struct{ ID string }      `json:"fallback_model"`
				Error         struct{ Message string } `json:"error"`
			}
			_ = json.Unmarshal(ev.Body, &b)
			a := spans[idx].Attributes
			if b.Model.ID == "" || b.FallbackModel.ID == "" || a["model_alias"] != b.Model.ID {
				continue
			}
			spans[idx].OutputPreview = modelFailurePreview(b.Error.Message)
			a["fallback_model"] = telemetry.ScrubModelLabel(b.FallbackModel.ID)
			if _, attempt := modelAttempt(a["model_request_id"]); attempt > 0 {
				a["primary_retries"] = strconv.Itoa(attempt - 1)
			}
			a["fallback_result"] = "unknown"
			switches[threadID] = &switchTrace{at: ev.CreatedAt, attrs: a}

		case "span.model_request_start":
			var b struct {
				ModelRequestID string `json:"model_request_id"`
				ModelAlias     string `json:"model_alias"`
				Scope          string `json:"scope"`
			}
			_ = json.Unmarshal(ev.Body, &b)
			reqID := firstNonEmpty(b.ModelRequestID, ev.EventID)
			threadMovedOn(threadID, ev.CreatedAt)
			idx := len(spans)
			spans = append(spans, TraceSpan{
				SpanID:       "llm:" + reqID,
				ParentSpanID: parentTurnSpanID,
				TraceID:      tid,
				Service:      "llm-upstream",
				Component:    "Model Request",
				Kind:         "llm",
				Name:         "llm.request",
				ThreadID:     threadID,
				StartMs:      ev.CreatedAt,
				EndMs:        nowMs,
				DurationMs:   maxInt64(1, nowMs-ev.CreatedAt),
				Status:       "running",
				Attributes: map[string]string{
					"model_request_id": reqID,
				},
			})
			llmSpanByReqID[reqID] = idx
			activeLLMByThread[threadID] = idx
			if b.ModelAlias != "" {
				spans[idx].Attributes["model_alias"] = telemetry.ScrubModelLabel(b.ModelAlias)
			}
			if b.Scope != "compaction" {
				latestLLM[threadID] = idx
				observeFallback(threadID, reqID, spans[idx].Attributes["model_alias"], ev.CreatedAt, "")
			}
			updateBounds(ev.CreatedAt, ev.CreatedAt+1)

		case "span.model_request_end":
			var b struct {
				ModelRequestID string           `json:"model_request_id"`
				Scope          string           `json:"scope"`
				ModelAlias     string           `json:"model_alias"`
				Outcome        string           `json:"outcome"`
				Model          string           `json:"model"`
				StopReason     string           `json:"stop_reason"`
				ModelUsage     store.TokenUsage `json:"model_usage"`
			}
			_ = json.Unmarshal(ev.Body, &b)
			idx, ok := llmSpanByReqID[b.ModelRequestID]
			if !ok && b.Scope != "compaction" {
				// The driver can backfill an earlier receipt when it settles
				// the whole call. It cannot supersede a later attempt.
				if latest, found := latestLLM[threadID]; found {
					call, n := modelAttempt(b.ModelRequestID)
					current, attempt := modelAttempt(spans[latest].Attributes["model_request_id"])
					if call == current && n > 0 && n < attempt {
						continue
					}
				}
				delete(latestLLM, threadID)
				status := "unknown"
				if b.Outcome == "success" {
					status = "ok"
				} else if b.Outcome == "error" || b.StopReason == "error" {
					status = "error"
				}
				observeFallback(threadID, b.ModelRequestID, telemetry.ScrubModelLabel(b.ModelAlias), ev.CreatedAt, status)
			}
			if ok {
				spans[idx].EndMs = maxInt64(ev.CreatedAt, spans[idx].StartMs+1)
				spans[idx].DurationMs = maxInt64(1, spans[idx].EndMs-spans[idx].StartMs)
				if b.StopReason == "error" {
					spans[idx].Status = "error"
				} else {
					spans[idx].Status = "ok"
				}
				if b.Model != "" {
					spans[idx].Model = b.Model
					spans[idx].Name = "llm." + b.Model
				}
				spans[idx].InputTokens = b.ModelUsage.InputTokens
				spans[idx].OutputTokens = b.ModelUsage.OutputTokens
				if b.StopReason != "" {
					spans[idx].Attributes["stop_reason"] = b.StopReason
				}
				if sw := switches[threadID]; sw != nil && sw.attrs["fallback_request_id"] == b.ModelRequestID {
					observeFallback(threadID, b.ModelRequestID, spans[idx].Attributes["model_alias"], ev.CreatedAt, spans[idx].Status)
				}
				if open, isOpen := activeLLMByThread[threadID]; isOpen && open == idx {
					delete(activeLLMByThread, threadID)
				}
				updateBounds(spans[idx].StartMs, spans[idx].EndMs)
			}

		case "agent.tool_use", "agent.mcp_tool_use", "agent.custom_tool_use":
			var b struct {
				ToolUseID string          `json:"tool_use_id"`
				Name      string          `json:"name"`
				ToolName  string          `json:"tool_name"`
				MCPServer string          `json:"mcp_server_name"`
				Input     json.RawMessage `json:"input"`
				Dispatch  *struct {
					Kind string `json:"kind"`
				} `json:"dispatch"`
			}
			_ = json.Unmarshal(ev.Body, &b)
			tID := firstNonEmpty(b.ToolUseID, ev.ToolUseID, ev.EventID)
			tName := firstNonEmpty(b.ToolName, b.Name, "tool")
			kind := "loop_tool"
			svc := "harness-driver"
			comp := "Driver Loop Tool"
			switch {
			case ev.Type == "agent.mcp_tool_use":
				kind = "mcp_tool"
				svc = "mcp-server"
				comp = firstNonEmpty(b.MCPServer, "MCP Server")
			case ev.Type == "agent.custom_tool_use":
				kind = "custom_tool"
				svc = "client"
				comp = "Client Custom Tool"
			case tName == "task":
				kind = "subagent"
				svc = "subagent"
				comp = "Subagent Spawn"
			case tName == "web_fetch":
				kind = "loop_tool"
				svc = "web-fetch"
				comp = "Web Fetch Gateway"
			case b.Dispatch != nil && (b.Dispatch.Kind == "sandbox" || b.Dispatch.Kind == "sandbox_ops"):
				kind = "sandbox_tool"
				svc = "microvm-worker"
				comp = "Sandbox Worker"
			}
			idx := len(spans)
			spans = append(spans, TraceSpan{
				SpanID:       "tool:" + tID,
				ParentSpanID: parentTurnSpanID,
				TraceID:      tid,
				Service:      svc,
				Component:    comp,
				Kind:         kind,
				Name:         "tool." + tName,
				ThreadID:     threadID,
				StartMs:      ev.CreatedAt,
				EndMs:        nowMs,
				DurationMs:   maxInt64(1, nowMs-ev.CreatedAt),
				Status:       "running",
				InputPreview: truncatePreview(string(b.Input), 360),
				Attributes: map[string]string{
					"tool_use_id": tID,
					"tool_name":   tName,
				},
			})
			toolSpanByUseID[tID] = idx
			updateBounds(ev.CreatedAt, ev.CreatedAt+1)

		case "agent.tool_result", "agent.mcp_tool_result", "user.tool_result", "user.custom_tool_result":
			var b struct {
				ToolUseID       string          `json:"tool_use_id"`
				CustomToolUseID string          `json:"custom_tool_use_id"`
				IsError         bool            `json:"is_error"`
				IsErrorCamel    bool            `json:"isError"`
				Content         json.RawMessage `json:"content"`
				Result          *struct {
					Content json.RawMessage `json:"content"`
					IsError bool            `json:"is_error"`
					IsErrC  bool            `json:"isError"`
				} `json:"result"`
				Record *struct {
					Message struct {
						ToolCallID string          `json:"toolCallId"`
						Content    json.RawMessage `json:"content"`
						IsError    bool            `json:"isError"`
					} `json:"message"`
				} `json:"record"`
			}
			_ = json.Unmarshal(ev.Body, &b)
			recCallID := ""
			if b.Record != nil {
				recCallID = b.Record.Message.ToolCallID
			}
			tID := firstNonEmpty(ev.ToolUseID, b.ToolUseID, b.CustomToolUseID, recCallID)
			if idx, ok := toolSpanByUseID[tID]; ok {
				spans[idx].EndMs = maxInt64(ev.CreatedAt, spans[idx].StartMs+1)
				spans[idx].DurationMs = maxInt64(1, spans[idx].EndMs-spans[idx].StartMs)
				isErr := b.IsError || b.IsErrorCamel
				var outRaw json.RawMessage
				if b.Result != nil {
					isErr = isErr || b.Result.IsError || b.Result.IsErrC
					outRaw = b.Result.Content
				}
				if len(outRaw) == 0 && b.Record != nil {
					isErr = isErr || b.Record.Message.IsError
					outRaw = b.Record.Message.Content
				}
				if len(outRaw) == 0 {
					outRaw = b.Content
				}
				spans[idx].OutputPreview = truncatePreview(string(outRaw), 360)
				if isErr {
					spans[idx].Status = "error"
				} else {
					spans[idx].Status = "ok"
				}
				updateBounds(spans[idx].StartMs, spans[idx].EndMs)
			}

		case "session.error":
			var b struct {
				Error struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal(ev.Body, &b)
			spans = append(spans, TraceSpan{
				SpanID:        "err:" + ev.EventID,
				ParentSpanID:  parentTurnSpanID,
				TraceID:       tid,
				Service:       "oac-runner",
				Component:     "Error",
				Kind:          "turn",
				Name:          firstNonEmpty(b.Error.Type, "session.error"),
				ThreadID:      threadID,
				StartMs:       ev.CreatedAt,
				EndMs:         ev.CreatedAt + 1,
				DurationMs:    1,
				Status:        "error",
				OutputPreview: truncatePreview(b.Error.Message, 360),
			})
			updateBounds(ev.CreatedAt, ev.CreatedAt+1)
		}
	}

	// A model request with no end of its id anywhere in the log was aborted when its thread
	// moved on from it.
	for idx, at := range movedOnAt {
		if spans[idx].Status == "running" {
			spans[idx].EndMs = maxInt64(at, spans[idx].StartMs+1)
			spans[idx].DurationMs = maxInt64(1, spans[idx].EndMs-spans[idx].StartMs)
			spans[idx].Status = "error"
			spans[idx].Attributes["stop_reason"] = "aborted"
			updateBounds(spans[idx].StartMs, spans[idx].EndMs)
		}
	}

	// Close any still-open child/turn spans relative to session status.
	for i := range spans {
		if spans[i].Status == "running" && sess.MainHead.Status != contracts.ThreadStatusRunning {
			end := maxEndMs
			if end <= spans[i].StartMs {
				end = spans[i].StartMs + 1
			}
			spans[i].EndMs = end
			spans[i].DurationMs = maxInt64(1, end-spans[i].StartMs)
			if sess.MainHead.Status == contracts.ThreadStatusYielded {
				spans[i].Status = "paused"
			} else {
				spans[i].Status = "ok"
			}
		}
	}

	// Append work / sandbox VM lease lifecycle spans.
	for _, wr := range workRows {
		startMs := wr.CreatedAt
		endMs := wr.UpdatedAt
		st := "ok"
		switch wr.State {
		case "failed", "expired":
			st = "error"
		case "queued", "leased", "running":
			st = "running"
			if endMs < nowMs {
				endMs = nowMs
			}
		}
		if endMs <= startMs {
			endMs = startMs + 1
		}
		spans = append(spans, TraceSpan{
			SpanID:     "work:" + wr.WorkID,
			Service:    "oac-dispatcher",
			Component:  "Sandbox Lease",
			Kind:       "work",
			Name:       "work.gen_" + strconv.FormatInt(wr.Generation, 10),
			ThreadID:   contracts.MainThreadID,
			StartMs:    startMs,
			EndMs:      endMs,
			DurationMs: maxInt64(1, endMs-startMs),
			Status:     st,
			Attributes: map[string]string{
				"work_id":    wr.WorkID,
				"generation": strconv.FormatInt(wr.Generation, 10),
				"owner":      wr.Owner,
				"state":      wr.State,
			},
		})
		updateBounds(startMs, endMs)
	}

	// Merge live in-memory OTel spans collected by Tracer (HTTP, ma.turn, ma.sandbox.create, worker.rpc.*).
	if cp.Telemetry != nil && cp.Telemetry.Tracer != nil {
		liveSpans := cp.Telemetry.Tracer.RecentSpansForSession(sessionID, traceIDs)
		existingIDs := make(map[string]struct{}, len(spans))
		for _, sp := range spans {
			existingIDs[sp.SpanID] = struct{}{}
		}
		for _, ls := range liveSpans {
			if contracts.IsGraderThreadID(ls.Attributes["ma.thread_id"]) {
				continue
			}
			sid := "otel:" + ls.SpanID
			if _, dup := existingIDs[sid]; dup {
				continue
			}
			existingIDs[sid] = struct{}{}
			addTraceID(ls.TraceID)
			sMs := ls.StartNs / int64(time.Millisecond)
			eMs := ls.EndNs / int64(time.Millisecond)
			if eMs <= sMs {
				eMs = sMs + 1
			}
			svc := firstNonEmpty(ls.ServiceName, "oac-server")
			kind := "rpc"
			comp := "OTel Span"
			status := "ok"
			switch {
			case strings.HasPrefix(ls.Name, "http."):
				kind = "http"
				svc = "oac-api"
				comp = "HTTP Endpoint"
			case ls.Name == "ma.turn":
				kind = "turn"
				svc = "oac-runner"
				comp = "Runner Lease"
			case ls.Name == "ma.sandbox.create":
				kind = "work"
				svc = "oac-dispatcher"
				comp = "Sandbox Boot"
				if ls.Attributes["ma.sandbox.outcome"] == "error" {
					status = "error"
				}
			case strings.HasPrefix(ls.Name, "worker.rpc."):
				kind = "rpc"
				svc = "microvm-worker"
				comp = "Worker RPC"
			}
			pID := ""
			if ls.ParentSpanID != "" {
				pID = "otel:" + ls.ParentSpanID
			}
			spans = append(spans, TraceSpan{
				SpanID:       sid,
				ParentSpanID: pID,
				TraceID:      ls.TraceID,
				Service:      svc,
				Component:    comp,
				Kind:         kind,
				Name:         ls.Name,
				ThreadID:     firstNonEmpty(ls.Attributes["ma.thread_id"], contracts.MainThreadID),
				StartMs:      sMs,
				EndMs:        eMs,
				DurationMs:   maxInt64(1, eMs-sMs),
				Status:       status,
				Attributes:   sanitizeTraceAttributes(ls.Attributes),
			})
			updateBounds(sMs, eMs)
		}
	}

	// Sort spans chronologically (parents before children when timestamps tie).
	sort.SliceStable(spans, func(i, j int) bool {
		if spans[i].StartMs != spans[j].StartMs {
			return spans[i].StartMs < spans[j].StartMs
		}
		if spans[i].SpanID == spans[j].ParentSpanID {
			return true
		}
		if spans[j].SpanID == spans[i].ParentSpanID {
			return false
		}
		return spans[i].EndMs > spans[j].EndMs
	})

	critMs := markCriticalPath(spans)
	summary, nodes, edges := buildTraceAnalytics(spans, minStartMs, maxEndMs, critMs, len(threadSet))

	wrapResp := SessionTraceResponse{
		SessionID:          sessionID,
		SessionStatus:      string(sess.MainHead.Status),
		StartMs:            minStartMs,
		EndMs:              maxEndMs,
		TraceIDs:           traceIDs,
		TraceUIURLTemplate: sanitizeTraceUIURL(cp.TraceUIURL),
		Summary:            summary,
		Nodes:              nodes,
		Edges:              edges,
		Spans:              spans,
	}
	writeJSON(w, http.StatusOK, wrapResp)
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// markCriticalPath highlights the primary blocking execution path across execution spans,
// preferring non-lease execution roots over background work leases and breaking cycles safely.
func markCriticalPath(spans []TraceSpan) int64 {
	if len(spans) == 0 {
		return 0
	}
	byID := make(map[string]int, len(spans))
	children := make(map[string][]int)
	var roots []int
	for i := range spans {
		byID[spans[i].SpanID] = i
	}
	for i := range spans {
		p := spans[i].ParentSpanID
		if p != "" && p != spans[i].SpanID {
			if _, ok := byID[p]; ok {
				children[p] = append(children[p], i)
				continue
			}
		}
		roots = append(roots, i)
	}

	// Prefer execution roots (turns, HTTP, user_input, LLM, tools) over standalone work lease spans.
	hasExecRoot := false
	for _, idx := range roots {
		if spans[idx].Kind != "work" {
			hasExecRoot = true
			break
		}
	}

	visiting := make(map[int]bool)
	memoScore := make(map[int]int64)
	memoNext := make(map[int][]int)

	var bestChain func(idx int) int64
	bestChain = func(idx int) int64 {
		if v, ok := memoScore[idx]; ok {
			return v
		}
		if visiting[idx] {
			return 0
		}
		visiting[idx] = true
		kids := children[spans[idx].SpanID]
		// Sort children indices chronologically for weighted interval DP on non-overlapping blocking chain.
		ordered := append([]int(nil), kids...)
		sort.SliceStable(ordered, func(a, b int) bool {
			ia, ib := ordered[a], ordered[b]
			if spans[ia].StartMs != spans[ib].StartMs {
				return spans[ia].StartMs < spans[ib].StartMs
			}
			return spans[ia].EndMs < spans[ib].EndMs
		})
		n := len(ordered)
		var chosen []int
		var childTotal int64
		if n > 0 {
			weights := make([]int64, n)
			for i, cIdx := range ordered {
				weights[i] = bestChain(cIdx)
			}
			dp := make([]int64, n+1)
			take := make([]bool, n)
			nextCompat := make([]int, n)
			for i := 0; i < n; i++ {
				endI := spans[ordered[i]].EndMs
				nc := n
				for j := i + 1; j < n; j++ {
					if spans[ordered[j]].StartMs >= endI {
						nc = j
						break
					}
				}
				nextCompat[i] = nc
			}
			for i := n - 1; i >= 0; i-- {
				withI := weights[i] + dp[nextCompat[i]]
				withoutI := dp[i+1]
				if withI >= withoutI {
					dp[i] = withI
					take[i] = true
				} else {
					dp[i] = withoutI
				}
			}
			childTotal = dp[0]
			for i := 0; i < n; {
				if take[i] {
					chosen = append(chosen, ordered[i])
					i = nextCompat[i]
				} else {
					i++
				}
			}
		}
		visiting[idx] = false
		score := maxInt64(spans[idx].DurationMs, childTotal)
		memoScore[idx] = score
		memoNext[idx] = chosen
		return score
	}

	bestRoot := -1
	var bestScore int64
	for _, idx := range roots {
		if hasExecRoot && spans[idx].Kind == "work" {
			continue
		}
		sc := bestChain(idx)
		if bestRoot < 0 || sc > bestScore {
			bestScore = sc
			bestRoot = idx
		}
	}
	if bestRoot < 0 {
		return 0
	}

	marked := make(map[int]bool)
	var markWalk func(idx int)
	markWalk = func(idx int) {
		if marked[idx] {
			return
		}
		marked[idx] = true
		spans[idx].IsCriticalPath = true
		for _, cIdx := range memoNext[idx] {
			markWalk(cIdx)
		}
	}
	markWalk(bestRoot)
	return bestScore
}

func buildTraceAnalytics(spans []TraceSpan, minMs, maxMs, critMs int64, totalThreads int) (TraceSummary, []TraceTopologyNode, []TraceTopologyEdge) {
	var sum TraceSummary
	if maxMs > minMs {
		sum.TotalDurationMs = maxMs - minMs
	}
	sum.CriticalPathMs = critMs
	if totalThreads > 1 {
		sum.ChildThreads = totalThreads - 1
	}

	meta := []struct {
		id    string
		label string
		layer string
	}{
		{"client", "Client / Custom UI", "client"},
		{"oac-api", "oac-server HTTP/SSE", "control"},
		{"event-log", "MySQL EventLog", "control"},
		{"oac-runner", "oac-server Runner", "runner"},
		{"harness-driver", "Harness Driver", "driver"},
		{"llm-upstream", "LLM Upstream", "upstream"},
		{"mcp-server", "MCP Server", "upstream"},
		{"web-fetch", "Web Fetch Proxy", "upstream"},
		{"oac-dispatcher", "oac-dispatcher", "execution"},
		{"microvm-worker", "MicroVM Worker", "execution"},
		{"subagent", "Child Subagents", "driver"},
	}
	nodeMap := make(map[string]*TraceTopologyNode, len(meta))
	for _, m := range meta {
		nodeMap[m.id] = &TraceTopologyNode{
			ID:     m.id,
			Label:  m.label,
			Layer:  m.layer,
			Status: "idle",
		}
	}

	type edgeKey struct{ from, to, proto string }
	edgeStats := make(map[edgeKey]*struct {
		count int
		total int64
		errs  int
	})
	addEdge := func(from, to, proto string, dur int64, isErr bool) {
		k := edgeKey{from, to, proto}
		st, ok := edgeStats[k]
		if !ok {
			st = &struct {
				count int
				total int64
				errs  int
			}{}
			edgeStats[k] = st
		}
		st.count++
		st.total += dur
		if isErr {
			st.errs++
		}
	}
	markNode := func(id string, dur int64, status string) {
		n, ok := nodeMap[id]
		if !ok {
			return
		}
		n.Count++
		n.TotalMs += dur
		if status == "error" {
			n.ErrorCount++
			n.Status = "error"
		} else if status == "running" && n.Status != "error" {
			n.Status = "active"
		} else if n.Status == "idle" {
			n.Status = "ok"
		}
	}

	for _, sp := range spans {
		isErr := sp.Status == "error"
		if isErr {
			sum.ErrorCount++
		}
		sum.InputTokens += sp.InputTokens
		sum.OutputTokens += sp.OutputTokens

		switch sp.Kind {
		case "user_input":
			markNode("client", sp.DurationMs, sp.Status)
			markNode("oac-api", sp.DurationMs, sp.Status)
			markNode("event-log", 1, "ok")
			addEdge("client", "oac-api", "HTTP POST", sp.DurationMs, isErr)
			addEdge("oac-api", "event-log", "SQL Write", 1, false)
		case "http":
			markNode("oac-api", sp.DurationMs, sp.Status)
			addEdge("client", "oac-api", "HTTP/SSE", sp.DurationMs, isErr)
		case "turn":
			sum.TurnCount++
			markNode("oac-runner", sp.DurationMs, sp.Status)
			markNode("harness-driver", sp.DurationMs, sp.Status)
			addEdge("event-log", "oac-runner", "Lease/Doorbell", 1, false)
			addEdge("oac-runner", "harness-driver", "Stdio RPC", sp.DurationMs, isErr)
		case "llm":
			sum.LLMCalls++
			markNode("llm-upstream", sp.DurationMs, sp.Status)
			addEdge("harness-driver", "llm-upstream", "SSE Model", sp.DurationMs, isErr)
		case "sandbox_tool":
			sum.ToolCalls++
			sum.SandboxCalls++
			markNode("microvm-worker", sp.DurationMs, sp.Status)
			addEdge("harness-driver", "microvm-worker", "WorkQueue/RPC", sp.DurationMs, isErr)
		case "work":
			markNode("oac-dispatcher", sp.DurationMs, sp.Status)
			addEdge("oac-dispatcher", "microvm-worker", "Firecracker VM", sp.DurationMs, isErr)
		case "rpc":
			markNode("microvm-worker", sp.DurationMs, sp.Status)
			addEdge("microvm-worker", "oac-api", "Worker RPC", sp.DurationMs, isErr)
		case "mcp_tool":
			sum.ToolCalls++
			sum.MCPCalls++
			markNode("mcp-server", sp.DurationMs, sp.Status)
			addEdge("harness-driver", "mcp-server", "MCP HTTPS", sp.DurationMs, isErr)
		case "loop_tool":
			sum.ToolCalls++
			markNode("web-fetch", sp.DurationMs, sp.Status)
			addEdge("harness-driver", "web-fetch", "Pinned HTTP", sp.DurationMs, isErr)
		case "custom_tool":
			sum.ToolCalls++
			markNode("client", sp.DurationMs, sp.Status)
			addEdge("harness-driver", "client", "Requires Action", sp.DurationMs, isErr)
		case "subagent":
			markNode("subagent", sp.DurationMs, sp.Status)
			addEdge("harness-driver", "subagent", "Child Thread", sp.DurationMs, isErr)
		}
	}

	nodes := make([]TraceTopologyNode, 0, len(meta))
	for _, m := range meta {
		n := nodeMap[m.id]
		if n.Count > 0 || m.id == "oac-api" || m.id == "event-log" || m.id == "oac-runner" || m.id == "harness-driver" {
			nodes = append(nodes, *n)
		}
	}
	edges := make([]TraceTopologyEdge, 0, len(edgeStats))
	for k, st := range edgeStats {
		avg := st.total / int64(maxInt64(1, int64(st.count)))
		edges = append(edges, TraceTopologyEdge{
			From:       k.from,
			To:         k.to,
			Protocol:   k.proto,
			Count:      st.count,
			AvgMs:      avg,
			ErrorCount: st.errs,
		})
	}
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].From != edges[j].From {
			return edges[i].From < edges[j].From
		}
		return edges[i].To < edges[j].To
	})
	return sum, nodes, edges
}
