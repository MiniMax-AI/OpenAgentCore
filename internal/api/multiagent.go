package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func (cp *ControlPlane) handleSessionThreads(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, groupID, sessionID string, rest []string) {
	if len(rest) == 0 {
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "GET required"))
			return
		}
		if err := checkQueryParams(r, dialect, "limit", "page"); err != nil {
			writeStoreError(w, err)
			return
		}
		list, err := cp.Sessions.ListSessionThreads(r.Context(), groupID, sessionID, cp.UsageSegments)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		for i := range list {
			projectThreadAgentForDialect(&list[i], dialect)
		}
		hasMore := false
		var nextPage *string
		if lim > 0 && len(list) > lim {
			list = list[:lim]
			hasMore = true
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": list, "has_more": hasMore, "next_page": nextPage})
		return
	}

	threadID := rest[0]
	if contracts.IsGraderThreadID(threadID) {
		writeStoreError(w, &store.ThreadNotFoundError{Ref: contracts.ThreadRef{SessionID: sessionID, ThreadID: threadID}})
		return
	}

	if len(rest) == 1 {
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "GET required"))
			return
		}
		if err := checkQueryParams(r, dialect); err != nil {
			writeStoreError(w, err)
			return
		}
		th, err := cp.Sessions.GetSessionThread(r.Context(), groupID, sessionID, threadID, cp.UsageSegments)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		projectThreadAgentForDialect(th, dialect)
		writeJSON(w, http.StatusOK, th)
		return
	}

	switch rest[1] {
	case "archive":
		if len(rest) != 2 {
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown thread archive endpoint"))
			return
		}
		if r.Method != http.MethodPost {
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
			return
		}
		if err := checkQueryParams(r, dialect); err != nil {
			writeStoreError(w, err)
			return
		}
		th, err := cp.Sessions.ArchiveSessionThread(r.Context(), groupID, sessionID, threadID, cp.UsageSegments)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		projectThreadAgentForDialect(th, dialect)
		writeJSON(w, http.StatusOK, th)

	case "events":
		if len(rest) == 3 && rest[2] == "stream" && r.Method == http.MethodGet {
			if _, err := cp.Sessions.GetSessionThread(r.Context(), groupID, sessionID, threadID, cp.UsageSegments); err != nil {
				writeStoreError(w, err)
				return
			}
			cp.handleThreadStream(w, r, dialect, groupID, sessionID, threadID)
			return
		}
		if len(rest) != 2 || r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "GET required"))
			return
		}
		if err := checkQueryParams(r, dialect, "limit", "order", "page", "after_seq", "types", "types[]", "created_at[gt]", "created_at[gte]", "created_at[lt]", "created_at[lte]"); err != nil {
			writeStoreError(w, err)
			return
		}
		if _, err := cp.Sessions.GetSessionThread(r.Context(), groupID, sessionID, threadID, cp.UsageSegments); err != nil {
			writeStoreError(w, err)
			return
		}
		opts, err := parseListEventsQuery(r)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		opts.Dialect = dialect
		opts.IncludePending = true
		page, err := store.ListEvents(r.Context(), cp.Log, contracts.ThreadRef{SessionID: sessionID, ThreadID: threadID}, opts)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, page)

	case "stream":
		if len(rest) != 2 || r.Method != http.MethodGet {
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown thread stream endpoint"))
			return
		}
		if _, err := cp.Sessions.GetSessionThread(r.Context(), groupID, sessionID, threadID, cp.UsageSegments); err != nil {
			writeStoreError(w, err)
			return
		}
		cp.handleThreadStream(w, r, dialect, groupID, sessionID, threadID)

	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown session thread endpoint"))
	}
}

func (cp *ControlPlane) handleSessionOutcomes(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, groupID, sessionID string, rest []string) {
	if r.Method != http.MethodGet {
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "GET required"))
		return
	}
	if err := checkQueryParams(r, dialect); err != nil {
		writeStoreError(w, err)
		return
	}
	if len(rest) == 0 {
		list, err := cp.Sessions.ListSessionOutcomes(r.Context(), groupID, sessionID, dialect)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": list})
		return
	}
	if len(rest) == 1 {
		item, err := cp.Sessions.GetSessionOutcome(r.Context(), groupID, sessionID, rest[0], dialect)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, item)
		return
	}
	writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown session outcome endpoint"))
}

func parseTimeOrMsQuery(v string) (*int64, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil, nil
	}
	if ms, err := strconv.ParseInt(v, 10, 64); err == nil {
		return &ms, nil
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		t, err = time.Parse(time.RFC3339, v)
	}
	if err != nil {
		return nil, &store.InvalidInputError{Message: fmt.Sprintf("invalid timestamp %q", v)}
	}
	ms := t.UnixMilli()
	return &ms, nil
}

func (cp *ControlPlane) handleUsage(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, rest []string) {
	if len(rest) != 1 || rest[0] != "segments" {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown usage endpoint"))
		return
	}
	if r.Method != http.MethodGet {
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "GET required"))
		return
	}
	if err := checkQueryParams(r, dialect, "session_id", "start", "end", "limit", "page"); err != nil {
		writeStoreError(w, err)
		return
	}
	if cp.UsageSegments == nil {
		writeJSON(w, http.StatusOK, store.ListSegmentsResult{Data: []store.RuntimeSegment{}})
		return
	}
	p, _ := PrincipalFromContext(r.Context())
	q := r.URL.Query()
	fromMs, err := parseTimeOrMsQuery(q.Get("start"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	toMs, err := parseTimeOrMsQuery(q.Get("end"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	lim, _ := strconv.Atoi(q.Get("limit"))
	res, err := cp.UsageSegments.ListSegments(r.Context(), p.GroupID, q.Get("session_id"), fromMs, toMs, lim, q.Get("page"))
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

type parsedSessionEvent struct {
	typ string
	raw contracts.RawJSON
	m   map[string]any
}

func validateSessionInputBatch(dialect contracts.Dialect, rawEvents []contracts.RawJSON) ([]parsedSessionEvent, error) {
	parsed := make([]parsedSessionEvent, 0, len(rawEvents))
	for i, rawEv := range rawEvents {
		var m map[string]any
		if err := json.Unmarshal(rawEv, &m); err != nil || m == nil {
			return nil, &store.InvalidInputError{Message: fmt.Sprintf("events[%d] must be a JSON object", i)}
		}
		typ, _ := m["type"].(string)
		allowed := cmaInputFields[typ]
		if dialect == contracts.DialectCMA && allowed != nil {
			for k := range m {
				if !allowed[k] {
					return nil, &store.InvalidInputError{Message: fmt.Sprintf("events[%d]: %s has fields outside CMA: %s", i, typ, k)}
				}
			}
		}
		switch typ {
		case "user.message":
			arr, ok := m["content"].([]any)
			if !ok || len(arr) == 0 {
				return nil, &store.InvalidInputError{Message: fmt.Sprintf("events[%d]: user.message needs non-empty content", i)}
			}
		case "user.tool_confirmation":
			if tid, _ := m["tool_use_id"].(string); tid == "" {
				return nil, &store.InvalidInputError{Message: fmt.Sprintf("events[%d]: tool_use_id is required", i)}
			}
			if res, _ := m["result"].(string); res != "allow" && res != "deny" {
				return nil, &store.InvalidInputError{Message: fmt.Sprintf("events[%d]: result must be allow or deny", i)}
			}
		case "user.custom_tool_result":
			if cid, _ := m["custom_tool_use_id"].(string); cid == "" {
				return nil, &store.InvalidInputError{Message: fmt.Sprintf("events[%d]: custom_tool_use_id is required", i)}
			}
		case "user.define_outcome":
			// Structure validated by contracts.ValidateSendEventsRequest and store.ValidateAndPostDefineOutcome.
		}
		parsed = append(parsed, parsedSessionEvent{typ: typ, raw: rawEv, m: m})
	}
	return parsed, nil
}

func (cp *ControlPlane) checkSessionBudgetGate(ctx context.Context, groupID, sessionID string, parsed []parsedSessionEvent) error {
	if cp.UsageSegments == nil {
		return nil
	}
	needsBudget := false
	for _, ev := range parsed {
		if ev.typ == "user.message" || ev.typ == "user.define_outcome" {
			needsBudget = true
			break
		}
	}
	if !needsBudget {
		return nil
	}
	eval, err := cp.UsageSegments.EvaluateSessionBudget(ctx, cp.Sessions, groupID, sessionID, 0)
	if err != nil {
		return err
	}
	if eval.HasBudget && eval.Exceeded {
		return &store.InvalidInputError{
			Message: fmt.Sprintf("Session %s budget reached (%s); raise or remove session budget before sending new inputs.", sessionID, eval.Reason),
		}
	}
	return nil
}

func (cp *ControlPlane) dispatchSessionEvents(
	ctx context.Context,
	sess *store.SessionMetadataRecord,
	parsed []parsedSessionEvent,
) ([]map[string]any, error) {
	ref := contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: contracts.MainThreadID}
	outData := make([]map[string]any, 0, len(parsed))
	for _, ev := range parsed {
		switch ev.typ {
		case "user.message":
			cb, _ := json.Marshal(ev.m["content"])
			stored, err := cp.Log.PostMessage(ctx, ref, cb)
			if err != nil {
				return nil, err
			}
			outData = append(outData, cloneEventWithMeta(ev.m, stored))

		case "user.define_outcome":
			stored, oid, err := cp.Sessions.ValidateAndPostDefineOutcome(ctx, cp.Log, cp.Files, sess.GroupID, sess.SessionID, ev.raw)
			if err != nil {
				return nil, err
			}
			row := cloneEventWithMeta(ev.m, stored)
			row["outcome_id"] = oid
			outData = append(outData, row)

		case "user.interrupt":
			reqThread, _ := ev.m["session_thread_id"].(string)
			stored, err := cp.Sessions.PostClientInterrupt(ctx, cp.Log, sess.GroupID, sess.SessionID, reqThread)
			if err != nil {
				return nil, err
			}
			outData = append(outData, cloneEventWithMeta(ev.m, stored))

		case "user.tool_confirmation":
			tuID, _ := ev.m["tool_use_id"].(string)
			reqThread, _ := ev.m["session_thread_id"].(string)
			target, err := cp.routeToolCall(ctx, sess.SessionID, tuID, reqThread)
			if err != nil {
				return nil, err
			}
			if err := cp.Log.RecordToolConfirmation(ctx, target, tuID, ev.raw); err != nil {
				return nil, err
			}
			stored, _ := cp.Events.ByDedupe(ctx, sess.SessionID, contracts.DedupeConfirmation(target.ThreadID, tuID))
			outData = append(outData, cloneEventWithMeta(ev.m, stored))

		case "user.custom_tool_result":
			cid, _ := ev.m["custom_tool_use_id"].(string)
			reqThread, _ := ev.m["session_thread_id"].(string)
			target, err := cp.routeToolCall(ctx, sess.SessionID, cid, reqThread)
			if err != nil {
				return nil, err
			}
			decl, err := cp.Harnesses.Bound(sess.HarnessBinding())
			if err != nil {
				return nil, &store.InvalidInputError{Message: err.Error()}
			}
			var delivery string
			if decl.HarnessHandledCustomToolResults && cp.AnswerPool != nil {
				outcome, err := cp.AnswerPool.SubmitCustomToolResult(ctx, decl, contracts.SubmitCustomToolResultParams{
					SessionID: sess.SessionID,
					ThreadID:  target.ThreadID,
					Input:     ev.raw,
				})
				if err != nil {
					return nil, err
				}
				delivery = outcome.Delivery
			} else {
				claimBytes, _ := json.Marshal(map[string]any{
					"result": map[string]any{
						"type":     "tool_result",
						"content":  ev.m["content"],
						"is_error": ev.m["is_error"] == true,
					},
				})
				existingRes, err := cp.Log.GetToolResult(ctx, sess.SessionID, cid)
				if err != nil {
					return nil, err
				}
				var cBytes contracts.RawJSON
				if existingRes == nil {
					cBytes = claimBytes
				}
				rec, err := cp.Log.RecordClientToolResult(ctx, target, contracts.ClientToolResultWrite{
					ToolUseID: cid,
					Body:      ev.raw,
					Claim:     cBytes,
					Otherwise: "message",
				})
				if err != nil {
					return nil, err
				}
				delivery = rec.Delivery
			}
			dk := contracts.DedupeCustomToolResult(target.ThreadID, cid)
			if delivery == "tool_result" {
				dk = contracts.DedupeToolResult(cid)
			}
			stored, _ := cp.Events.ByDedupe(ctx, sess.SessionID, dk)
			if delivery == "tool_result" && cp.Telemetry != nil && cp.Telemetry.Metrics != nil {
				status := "ok"
				if ev.m["is_error"] == true {
					status = "error"
				}
				var durMs float64
				if useEv, uErr := cp.Log.ToolUse(ctx, sess.SessionID, cid); uErr == nil && useEv != nil && useEv.CreatedAt > 0 {
					endMs := int64(0)
					if stored != nil && stored.CreatedAt > 0 {
						endMs = stored.CreatedAt
					} else if nowMs, nErr := cp.Events.Now(ctx); nErr == nil {
						endMs = nowMs
					}
					if endMs > useEv.CreatedAt {
						durMs = float64(endMs - useEv.CreatedAt)
					}
				}
				cp.Telemetry.Metrics.ToolDurationMs.Observe(durMs, "client", "_custom", status)
				cp.Telemetry.Metrics.ToolTotal.Inc("client", "_custom", status)
			}
			outData = append(outData, cloneEventWithMeta(ev.m, stored))
		}
	}
	return outData, nil
}

func projectThreadAgentForDialect(th *store.SessionThreadResource, dialect contracts.Dialect) {
	if th == nil {
		return
	}
	if m, ok := th.Agent.(map[string]any); ok {
		if dialect == contracts.DialectCMA {
			delete(m, "harness")
		}
		projectAgentSkillsForWire(m)
	}
}
