package store

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

var userMessageIDPattern = regexp.MustCompile(`^msg-user-v1-[A-Za-z0-9_-]+$`)
var wholeTurnRecalls = map[string]bool{
	"output-final-recall": true,
	"input-safety-recall": true,
}

var cmaFields = map[string][]string{
	"user.message":                    {"content"},
	"user.define_outcome":             {"outcome_id", "description", "rubric", "max_iterations"},
	"user.interrupt":                  {"session_thread_id"},
	"span.outcome_evaluation_start":   {"outcome_id", "iteration"},
	"span.outcome_evaluation_ongoing": {"outcome_id", "iteration"},
	"span.outcome_evaluation_end":     {"outcome_evaluation_start_id", "outcome_id", "result", "explanation", "iteration", "usage"},
	"user.tool_confirmation":          {"tool_use_id", "result", "deny_message", "session_thread_id"},
	"user.custom_tool_result":         {"custom_tool_use_id", "content", "is_error", "session_thread_id"},
	"agent.message":                   {"content"},
	"agent.thinking":                  {},
	"agent.tool_use":                  {"name", "input", "evaluated_permission", "evaluation", "session_thread_id"},
	"agent.mcp_tool_use":              {"name", "input", "mcp_server_name", "evaluated_permission", "evaluation", "session_thread_id"},
	"agent.custom_tool_use":           {"name", "input", "session_thread_id"},
	"agent.thread_message_sent":       {"to_session_thread_id", "to_agent_name", "content"},
	"agent.thread_message_received":   {"from_session_thread_id", "from_agent_name", "content"},
	"session.thread_created":          {"session_thread_id", "agent_name", "workflow_run_id"},
	"session.thread_status_running":   {"session_thread_id", "agent_name"},
	"session.thread_status_idle":      {"session_thread_id", "agent_name", "stop_reason", "stop_details"},
	"session.thread_status_terminated": {"session_thread_id", "agent_name"},
	"agent.tool_result":               {"tool_use_id", "content", "is_error"},
	"agent.mcp_tool_result":           {"mcp_tool_use_id", "content", "is_error"},
	"agent.thread_context_compacted":  {},
	"session.status_running":          {},
	"session.status_idle":             {"stop_reason", "stop_details"},
	"session.error":                   {"error"},
}

type CreatedAtBounds struct {
	GT  *int64
	GTE *int64
	LT  *int64
	LTE *int64
}

type ListEventsOptions struct {
	Dialect        contracts.Dialect
	Limit          int
	Order          string
	Page           string
	AfterSeq       *int64
	Types          []string
	CreatedAt      *CreatedAtBounds
	IncludePending bool
}

type ListEventsPage struct {
	Data     []map[string]any `json:"data"`
	NextPage *string          `json:"next_page"`
}

type ReadTailOptions struct {
	Dialect      contracts.Dialect
	After        string
	AfterEventID string
	AfterSeq     *int64
	Limit        int
}

type ReadTailResult struct {
	Data   []map[string]any
	Cursor string
}

type positionedEvent struct {
	event  map[string]any
	seq    int64
	sub    float64
	thread string
}

type cursorPos struct {
	seq int64
	sub float64
}

var pageCursorPattern = regexp.MustCompile(`^c(\d+)_(\d+(?:\.5)?)$`)

func EncodeCursor(seq int64, sub float64) string {
	if math.Abs(sub-math.Trunc(sub)) < 1e-9 {
		return fmt.Sprintf("c%d_%d", seq, int64(sub))
	}
	return fmt.Sprintf("c%d_%.1f", seq, sub)
}

func decodeCursor(page string) (cursorPos, error) {
	m := pageCursorPattern.FindStringSubmatch(page)
	if m == nil {
		return cursorPos{}, &InvalidCursorError{Message: fmt.Sprintf("Invalid page cursor: %s", page)}
	}
	seq, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil {
		return cursorPos{}, &InvalidCursorError{Message: fmt.Sprintf("Invalid page cursor: %s", page)}
	}
	sub, err := strconv.ParseFloat(m[2], 64)
	if err != nil {
		return cursorPos{}, &InvalidCursorError{Message: fmt.Sprintf("Invalid page cursor: %s", page)}
	}
	return cursorPos{seq: seq, sub: sub}, nil
}

func cursorAfter(seq int64, sub float64, cur cursorPos) bool {
	return seq > cur.seq || (seq == cur.seq && sub > cur.sub)
}

func cursorBefore(seq int64, sub float64, cur cursorPos) bool {
	return seq < cur.seq || (seq == cur.seq && sub < cur.sub)
}

func formatRFC3339Ms(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

func ToDialect(raw map[string]any, dialect contracts.Dialect) map[string]any {
	ev := make(map[string]any, len(raw))
	for k, v := range raw {
		if k == "__fanout" {
			continue
		}
		ev[k] = v
	}
	if dialect == contracts.DialectMA || dialect == "" {
		return ev
	}
	typ, _ := ev["type"].(string)
	fields, ok := cmaFields[typ]
	if !ok {
		return nil
	}
	out := map[string]any{
		"type":         typ,
		"id":           ev["id"],
		"processed_at": ev["processed_at"],
	}
	for _, f := range fields {
		if v, exists := ev[f]; exists {
			out[f] = v
		}
	}
	return out
}

func withinBounds(ev map[string]any, bounds *CreatedAtBounds) bool {
	if bounds == nil || (bounds.GT == nil && bounds.GTE == nil && bounds.LT == nil && bounds.LTE == nil) {
		return true
	}
	pat, ok := ev["processed_at"].(string)
	if !ok || pat == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, pat)
	if err != nil {
		return false
	}
	ms := t.UnixMilli()
	if bounds.GT != nil && !(ms > *bounds.GT) {
		return false
	}
	if bounds.GTE != nil && !(ms >= *bounds.GTE) {
		return false
	}
	if bounds.LT != nil && !(ms < *bounds.LT) {
		return false
	}
	if bounds.LTE != nil && !(ms <= *bounds.LTE) {
		return false
	}
	return true
}

type rewriteSet struct {
	hidden   map[string]bool
	redacted map[string]bool
	replaced map[string]map[string]any
}

func loadRewrites(ctx context.Context, r eventReader, ref contracts.ThreadRef) (*rewriteSet, error) {
	rw := &rewriteSet{
		hidden:   make(map[string]bool),
		redacted: make(map[string]bool),
		replaced: make(map[string]map[string]any),
	}
	rows, err := r.Read(ctx, ref, contracts.EventQuery{Types: []string{"agent.thread_context_replaced"}})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		var body struct {
			Operation struct {
				Kind   string `json:"kind"`
				Reason struct {
					Kind string `json:"kind"`
				} `json:"reason"`
			} `json:"operation"`
			DeletedMessageIDs []string          `json:"deleted_message_ids"`
			Context           []contracts.RawJSON `json:"context"`
		}
		if err := json.Unmarshal(row.Body, &body); err != nil {
			continue
		}
		if body.Operation.Kind == "compaction" {
			continue
		}
		for _, id := range body.DeletedMessageIDs {
			if body.Operation.Kind != "retract-turn" {
				rw.hidden[id] = true
			} else if wholeTurnRecalls[body.Operation.Reason.Kind] {
				rw.redacted[id] = true
			} else if !userMessageIDPattern.MatchString(id) {
				rw.hidden[id] = true
			}
		}
		for _, rawEntry := range body.Context {
			var entry struct {
				Record map[string]any `json:"record"`
			}
			if json.Unmarshal(rawEntry, &entry) == nil && entry.Record != nil {
				if mid, ok := entry.Record["message_id"].(string); ok && mid != "" {
					rw.replaced[mid] = entry.Record
				}
			}
		}
	}
	return rw, nil
}

type projectorState struct {
	Answered       []string `json:"answered"`
	Awaiting       []string `json:"awaiting"`
	InPlace        []string `json:"inPlace"`
	Shown          string   `json:"shown,omitempty"`
	Running        bool     `json:"running"`
	Deferred       string   `json:"deferred,omitempty"`
	ExhaustedError bool     `json:"exhaustedError,omitempty"`
}

type Projector struct {
	rewrites       *rewriteSet
	out            []positionedEvent
	answered       map[string]bool
	consumed       map[string]bool
	awaiting       []string
	inPlace        []string
	shown          string
	hasShown       bool
	running        bool
	deferred       string
	hasDeferred    bool
	exhaustedError bool
	at             string
	seq            int64
	sub            float64
}

func newProjector(rw *rewriteSet, st *projectorState) *Projector {
	p := &Projector{
		rewrites: rw,
		answered: make(map[string]bool),
		consumed: make(map[string]bool),
	}
	if st != nil {
		for _, id := range st.Answered {
			p.answered[id] = true
		}
		p.awaiting = slices.Clone(st.Awaiting)
		p.inPlace = slices.Clone(st.InPlace)
		if st.Shown != "" {
			p.shown = st.Shown
			p.hasShown = true
		}
		p.running = st.Running
		if st.Deferred != "" {
			p.deferred = st.Deferred
			p.hasDeferred = true
		}
		p.exhaustedError = st.ExhaustedError
	}
	return p
}

func (p *Projector) state() projectorState {
	ans := make([]string, 0, len(p.answered))
	for k := range p.answered {
		ans = append(ans, k)
	}
	sort.Strings(ans)
	if len(ans) > 64 {
		ans = ans[len(ans)-64:]
	}
	st := projectorState{
		Answered:       ans,
		Awaiting:       slices.Clone(p.awaiting),
		InPlace:        slices.Clone(p.inPlace),
		Running:        p.running,
		ExhaustedError: p.exhaustedError,
	}
	if p.hasShown {
		st.Shown = p.shown
	}
	if p.hasDeferred {
		st.Deferred = p.deferred
	}
	return st
}

func (p *Projector) emitRaw(ev map[string]any) {
	ev["processed_at"] = p.at
	p.out = append(p.out, positionedEvent{
		event: ev,
		seq:   p.seq,
		sub:   p.sub,
	})
	p.sub++
}

func (p *Projector) emit(ev map[string]any) {
	p.flushRunning()
	p.emitRaw(ev)
}

func (p *Projector) flushRunning() {
	if !p.hasDeferred {
		return
	}
	id := p.deferred
	p.deferred = ""
	p.hasDeferred = false
	p.shown = ""
	p.hasShown = false
	p.emitRaw(map[string]any{"type": "session.status_running", "id": id})
}

func (p *Projector) currentRecord(rec map[string]any) map[string]any {
	if p.rewrites == nil {
		return rec
	}
	if mid, ok := rec["message_id"].(string); ok {
		if repl, exists := p.rewrites.replaced[mid]; exists {
			return repl
		}
	}
	return rec
}

func (p *Projector) project(rows []contracts.StoredEvent) []positionedEvent {
	for _, row := range rows {
		p.at = formatRFC3339Ms(row.CreatedAt)
		p.seq = row.Seq
		p.sub = 0
		id := EventIDOf(row.Seq)

		var body map[string]any
		_ = json.Unmarshal(row.Body, &body)
		if body == nil {
			body = map[string]any{}
		}
		rec, _ := body["record"].(map[string]any)

		switch row.Type {
		case "user.message":
			if rec != nil {
				if inID, ok := body["input_event_id"].(string); ok && inID != "" && !p.consumed[inID] {
					p.consumed[inID] = true
					mid, _ := rec["message_id"].(string)
					var content any
					switch {
					case p.rewrites != nil && p.rewrites.redacted[mid]:
						content = []map[string]any{{"type": "redacted"}}
					case body["content"] != nil && (p.rewrites == nil || p.rewrites.replaced[mid] == nil):
						content = cmaContentFromMessage(body["content"])
					default:
						msg, _ := p.currentRecord(rec)["message"].(map[string]any)
						content = cmaContentFromMessage(msg["content"])
					}
					p.emitRaw(withModel(map[string]any{
						"type":    "user.message",
						"id":      inID,
						"content": content,
					}, body))
				}
			}
			p.flushRunning()

		case "user.define_outcome":
			if rec == nil {
				oid, _ := body["outcome_id"].(string)
				if oid == "" {
					oid = "outc_" + strconv.FormatInt(row.Seq, 10)
				}
				maxIt := 3.0
				if v, ok := body["max_iterations"].(float64); ok {
					maxIt = v
				}
				p.emit(map[string]any{
					"type":           "user.define_outcome",
					"id":             id,
					"outcome_id":     oid,
					"description":    body["description"],
					"rubric":         body["rubric"],
					"max_iterations": maxIt,
				})
			} else {
				p.flushRunning()
			}

		case "system.message":
			p.flushRunning()
			// A notice about the sandbox (restarted, or moved without its files). Managed
			// Agents has no such event; it is shown because whoever reads the session
			// needs to know why files or packages are gone. The copy that goes to the
			// model is a record and is not shown twice.
			if text, _ := body["text"].(string); rec == nil && text != "" {
				p.emit(map[string]any{
					"type":    "system.message",
					"id":      id,
					"content": []map[string]any{{"type": "text", "text": text}},
				})
			}

		case "span.outcome_evaluation_start", "span.outcome_evaluation_ongoing":
			p.emit(map[string]any{
				"type":       row.Type,
				"id":         id,
				"outcome_id": body["outcome_id"],
				"iteration":  body["iteration"],
			})

		case "span.outcome_evaluation_end":
			ev := map[string]any{
				"type":                        row.Type,
				"id":                          id,
				"outcome_evaluation_start_id": body["outcome_evaluation_start_id"],
				"outcome_id":                  body["outcome_id"],
				"result":                      body["result"],
				"explanation":                 body["explanation"],
				"iteration":                   body["iteration"],
				"usage":                       body["usage"],
			}
			if v, exists := body["missing"]; exists {
				ev["missing"] = v
			}
			p.emit(ev)

		case "user.custom_tool_result":
			if rec != nil {
				break
			}
			cid, _ := body["custom_tool_use_id"].(string)
			content := body["content"]
			if content == nil {
				content = []any{}
			}
			ev := map[string]any{
				"type":               "user.custom_tool_result",
				"id":                 id,
				"custom_tool_use_id": cid,
				"content":            content,
			}
			if isErr, ok := body["is_error"].(bool); ok && isErr {
				ev["is_error"] = true
			}
			p.emit(ev)
			p.resolve(cid, id)

		case "user.tool_confirmation":
			tid, _ := body["tool_use_id"].(string)
			ev := map[string]any{
				"type":        "user.tool_confirmation",
				"id":          id,
				"tool_use_id": tid,
				"result":      body["result"],
			}
			if dm, exists := body["deny_message"]; exists && dm != nil {
				ev["deny_message"] = dm
			}
			p.emit(ev)
			p.resolve(tid, id)

		case "user.interrupt":
			ev := map[string]any{
				"type": "user.interrupt",
				"id":   id,
			}
			if fo, ok := body["fanout"].(bool); ok && fo {
				ev["__fanout"] = true
			}
			p.emit(ev)

		case "agent.thread_message_received":
			if rec == nil {
				content := body["content"]
				if content == nil {
					content = []any{}
				}
				ev := map[string]any{
					"type":                   "agent.thread_message_received",
					"id":                     id,
					"from_session_thread_id": body["from_session_thread_id"],
					"content":                content,
				}
				if fn, exists := body["from_agent_name"]; exists && fn != nil {
					ev["from_agent_name"] = fn
				}
				p.emit(ev)
			}
			p.flushRunning()

		case "agent.thread_message_sent":
			content := body["content"]
			if content == nil {
				content = []any{}
			}
			ev := map[string]any{
				"type":                 "agent.thread_message_sent",
				"id":                   id,
				"to_session_thread_id": body["to_session_thread_id"],
				"content":              content,
			}
			if tn, exists := body["to_agent_name"]; exists && tn != nil {
				ev["to_agent_name"] = tn
			}
			p.emit(ev)

		case "session.thread_created":
			p.emit(map[string]any{
				"type":              "session.thread_created",
				"id":                id,
				"session_thread_id": row.ThreadID,
				"agent_name":        body["agent_name"],
				"workflow_run_id":   nil,
			})

		case "session.thread_status_terminated":
			p.emit(map[string]any{
				"type":              "session.thread_status_terminated",
				"id":                id,
				"session_thread_id": row.ThreadID,
			})

		case "session.status_running":
			p.awaiting = nil
			p.inPlace = nil
			p.shown = ""
			p.hasShown = false
			p.exhaustedError = false
			if !p.running {
				p.deferred = id
				p.hasDeferred = true
			}
			p.running = true
			entry, _ := body["entry"].(string)
			if entry != "input" {
				p.flushRunning()
			}

		case "session.error":
			if errObj, ok := body["error"].(map[string]any); ok && errObj != nil {
				if rs, ok := errObj["retry_status"].(map[string]any); ok {
					if rt, _ := rs["type"].(string); rt == "exhausted" {
						p.exhaustedError = true
					}
				}
				p.emit(map[string]any{
					"type":  "session.error",
					"id":    id,
					"error": errObj,
				})
			}

		case "session.status_idle":
			p.idleRow(body, id)

		case "agent.message":
			if rec != nil {
				p.assistant(rec, body)
			}

		case "agent.tool_use", "agent.mcp_tool_use", "agent.custom_tool_use":
			p.toolUse(row.Type, body)

		case "agent.tool_result", "agent.mcp_tool_result":
			if rec != nil {
				p.toolResult(row.Type, rec, id)
			}

		case "agent.thread_context_compacted":
			p.emit(map[string]any{
				"type": "agent.thread_context_compacted",
				"id":   id,
			})

		case contracts.EventModelSwitched:
			p.emit(withModel(map[string]any{
				"type":  contracts.EventModelSwitched,
				"id":    id,
				"error": body["error"],
			}, body))

		case ThreadFeedType:
			feedThread, _ := body["session_thread_id"].(string)
			events, _ := body["events"].([]any)
			for _, rawEv := range events {
				evMap, ok := rawEv.(map[string]any)
				if !ok {
					continue
				}
				cloned := make(map[string]any, len(evMap)+1)
				for k, v := range evMap {
					cloned[k] = v
				}
				cloned["processed_at"] = p.at
				p.out = append(p.out, positionedEvent{
					event:  cloned,
					seq:    p.seq,
					sub:    p.sub,
					thread: feedThread,
				})
				p.sub++
			}
		}
	}
	return p.out
}

func withModel(ev, body map[string]any) map[string]any {
	for _, key := range []string{"model", "fallback_model"} {
		ref, _ := body[key].(map[string]any)
		if id, _ := ref["id"].(string); id != "" {
			ev[key] = map[string]any{"id": id}
		}
	}
	if level, _ := body["thinking_level"].(string); level != "" {
		ev["thinking_level"] = level
	}
	return ev
}

func (p *Projector) assistant(original, body map[string]any) {
	recordID, _ := original["message_id"].(string)
	if p.rewrites != nil && p.rewrites.hidden[recordID] {
		return
	}
	redacted := p.rewrites != nil && p.rewrites.redacted[recordID]
	record := p.currentRecord(original)
	messageID := recordID
	if runtimeID, _ := body["msg_id"].(string); runtimeID != "" {
		messageID = runtimeID
	}
	msg, _ := record["message"].(map[string]any)
	blocks, _ := msg["content"].([]any)
	thinkingIndex := 0
	for _, rawBlk := range blocks {
		blk, ok := rawBlk.(map[string]any)
		if !ok {
			continue
		}
		if typ, _ := blk["type"].(string); typ != "thinking" {
			continue
		}
		ev := map[string]any{
			"type": "agent.thinking",
			"id":   fmt.Sprintf("%s:thinking:%d", messageID, thinkingIndex),
		}
		isBlkRedacted, _ := blk["redacted"].(bool)
		if !redacted && !isBlkRedacted {
			th, _ := blk["thinking"].(string)
			ev["thinking"] = th
		}
		p.emit(withModel(ev, body))
		thinkingIndex++
	}

	var texts []map[string]any
	hasRedactedBlk := false
	for _, rawBlk := range blocks {
		blk, ok := rawBlk.(map[string]any)
		if !ok {
			continue
		}
		flatTyp, _ := blk["type"].(string)
		switch flatTyp {
		case "text":
			if txt, _ := blk["text"].(string); txt != "" {
				texts = append(texts, map[string]any{"type": "text", "text": txt})
			}
		case "redacted":
			hasRedactedBlk = true
		}
	}
	if len(texts) > 0 || hasRedactedBlk {
		var content any = texts
		if redacted || hasRedactedBlk {
			content = []map[string]any{{"type": "redacted"}}
		}
		p.emit(withModel(map[string]any{
			"type":    "agent.message",
			"id":      messageID + ":message",
			"content": content,
		}, body))
	}
}

func (p *Projector) toolUse(typ string, body map[string]any) {
	id, _ := body["tool_use_id"].(string)
	ev := map[string]any{
		"type":  typ,
		"id":    id,
		"name":  body["name"],
		"input": body["input"],
	}
	if ptid, exists := body["parent_tool_use_id"]; exists && ptid != nil && ptid != "" {
		ev["parent_tool_use_id"] = ptid
	}
	if typ != "agent.custom_tool_use" {
		if ep, exists := body["evaluated_permission"]; exists && ep != nil && ep != "" {
			ev["evaluated_permission"] = ep
		}
		if eval, exists := body["evaluation"]; exists && eval != nil {
			ev["evaluation"] = eval
		}
		if r, exists := body["reason"]; exists && r != nil && r != "" {
			ev["reason"] = r
		}
	}
	if typ == "agent.mcp_tool_use" {
		ev["mcp_server_name"] = body["mcp_server_name"]
	}
	p.emit(withModel(ev, body))

	ep, _ := body["evaluated_permission"].(string)
	exec, _ := body["executor"].(string)
	waitsForClient := ep == "ask" || (typ == "agent.custom_tool_use" && exec == "client")
	if ptid, _ := body["parent_tool_use_id"].(string); waitsForClient && ptid != "" && p.running {
		p.inPlace = append(p.inPlace, id)
		p.requiresAction(EventIDOf(p.seq)+"_idle", p.inPlace)
	}
}

func (p *Projector) toolResult(typ string, record map[string]any, id string) {
	msg, _ := record["message"].(map[string]any)
	toolUseID, _ := msg["toolCallId"].(string)
	p.release(toolUseID, id)
	recordID, _ := record["message_id"].(string)
	if p.rewrites != nil && (p.rewrites.hidden[recordID] || p.rewrites.redacted[recordID]) {
		return
	}
	cur := p.currentRecord(record)
	curMsg, _ := cur["message"].(map[string]any)
	content := cmaContentFromMessage(curMsg["content"])
	isError, _ := curMsg["isError"].(bool)
	if typ == "agent.mcp_tool_result" {
		p.emit(map[string]any{
			"type":            typ,
			"id":              id,
			"mcp_tool_use_id": toolUseID,
			"content":         content,
			"is_error":        isError,
		})
		return
	}
	p.emit(map[string]any{
		"type":        typ,
		"id":          id,
		"tool_use_id": toolUseID,
		"content":     content,
		"is_error":    isError,
	})
}

func (p *Projector) resolve(toolUseID, id string) {
	p.answered[toolUseID] = true
	if idx := slices.Index(p.inPlace, toolUseID); idx >= 0 {
		p.inPlace = slices.Delete(p.inPlace, idx, idx+1)
		if len(p.inPlace) > 0 {
			p.requiresAction(id+"_idle", p.inPlace)
		} else {
			p.shown = ""
			p.hasShown = false
			p.emit(map[string]any{"type": "session.status_running", "id": id + "_running"})
		}
		return
	}
	if !slices.Contains(p.awaiting, toolUseID) {
		return
	}
	next := make([]string, 0, len(p.awaiting))
	for _, x := range p.awaiting {
		if x != toolUseID {
			next = append(next, x)
		}
	}
	p.awaiting = next
	if len(p.awaiting) > 0 {
		p.requiresAction(id+"_idle", p.awaiting)
	}
}

func (p *Projector) release(toolUseID, id string) {
	idx := slices.Index(p.inPlace, toolUseID)
	if idx < 0 {
		return
	}
	p.inPlace = slices.Delete(p.inPlace, idx, idx+1)
	if len(p.inPlace) > 0 {
		p.requiresAction(id+"_idle", p.inPlace)
	} else {
		p.shown = ""
		p.hasShown = false
		p.emit(map[string]any{"type": "session.status_running", "id": id + "_running"})
	}
}

func (p *Projector) requiresAction(id string, eventIDs []string) {
	keyBytes, _ := json.Marshal(eventIDs)
	key := string(keyBytes)
	if p.hasShown && p.shown == key {
		return
	}
	p.idle(id, map[string]any{"type": "requires_action", "event_ids": slices.Clone(eventIDs)}, nil)
	p.shown = key
	p.hasShown = true
}

func (p *Projector) idle(id string, stopReason any, stopDetails any) {
	p.shown = ""
	p.hasShown = false
	p.emit(map[string]any{
		"type":         "session.status_idle",
		"id":           id,
		"stop_reason":  stopReason,
		"stop_details": stopDetails,
	})
}

func (p *Projector) idleRow(body map[string]any, id string) {
	stop, _ := body["stop_reason"].(map[string]any)
	stopType, _ := stop["type"].(string)
	inPlace, _ := body["in_place"].(bool)

	if inPlace {
		if !p.running || stopType != "requires_action" {
			return
		}
		rawIDs, _ := stop["event_ids"].([]any)
		var fresh []string
		for _, r := range rawIDs {
			item, _ := r.(string)
			if item != "" && !p.answered[item] && !slices.Contains(p.inPlace, item) {
				fresh = append(fresh, item)
			}
		}
		if len(fresh) == 0 {
			return
		}
		p.inPlace = append(p.inPlace, fresh...)
		p.requiresAction(id, p.inPlace)
		return
	}

	p.running = false
	p.inPlace = nil
	if stopType == "requires_action" {
		rawIDs, _ := stop["event_ids"].([]any)
		p.awaiting = nil
		for _, r := range rawIDs {
			item, _ := r.(string)
			if item != "" && !p.answered[item] {
				p.awaiting = append(p.awaiting, item)
			}
		}
		p.requiresAction(id, p.awaiting)
		return
	}

	if stopType == "retries_exhausted" && !p.exhaustedError {
		errMsg, errType := "The session stopped after repeated failures.", "unknown_error"
		switch ev := body["error"].(type) {
		case string:
			if ev != "" {
				errMsg = ev
			}
		case map[string]any:
			if em, ok := ev["message"].(string); ok && em != "" {
				errMsg = em
			}
			if et, ok := ev["type"].(string); ok && et != "" && et != contracts.SessionErrorUntyped {
				errType = et
			}
		}
		p.emit(map[string]any{
			"type": "session.error",
			"id":   id + "_error",
			"error": map[string]any{
				"type":         errType,
				"message":      errMsg,
				"retry_status": map[string]any{"type": "exhausted"},
			},
		})
	}
	p.exhaustedError = false
	p.idle(id, map[string]any{"type": stopType}, body["stop_details"])
}

func cmaContentFromMessage(content any) []map[string]any {
	if s, ok := content.(string); ok {
		return []map[string]any{{"type": "text", "text": s}}
	}
	arr, ok := content.([]any)
	if !ok {
		return []map[string]any{}
	}
	out := make([]map[string]any, 0, len(arr))
	for _, rawBlk := range arr {
		blk, ok := rawBlk.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := blk["type"].(string)
		switch typ {
		case "image":
			// An image a client posted in a user message is in this form already.
			if _, posted := blk["source"].(map[string]any); posted {
				out = append(out, blk)
				continue
			}
			data, _ := blk["data"].(string)
			mimeType, _ := blk["mimeType"].(string)
			if data != "" && mimeType != "" {
				out = append(out, map[string]any{
					"type":   "image",
					"source": map[string]any{"type": "base64", "media_type": mimeType, "data": data},
				})
				continue
			}
		case "text":
			txt, _ := blk["text"].(string)
			out = append(out, map[string]any{"type": "text", "text": txt})
			continue
		}
		b, _ := json.Marshal(blk)
		out = append(out, map[string]any{"type": "text", "text": string(b)})
	}
	return out
}

// -----------------------------------------------------------------------------
// Multi-thread SessionStatus fold & view transform
// -----------------------------------------------------------------------------

type threadFeedEntry struct {
	AgentName string         `json:"agent_name,omitempty"`
	Projector projectorState `json:"projector"`
	Running   bool           `json:"running"`
	Waiting   []string       `json:"waiting"`
}

type sessionStatusFold struct {
	mainRunning bool
	mainIdle    map[string]any
	session     string
	lastIdleKey string
	running     map[string]bool
	waiting     map[string][]string
}

func newSessionStatusFold(snapshot map[string]threadFeedEntry, mainRunning bool) *sessionStatusFold {
	f := &sessionStatusFold{
		mainRunning: mainRunning,
		running:     make(map[string]bool),
		waiting:     make(map[string][]string),
	}
	for tid, st := range snapshot {
		if st.Running {
			f.running[tid] = true
		}
		if len(st.Waiting) > 0 {
			f.waiting[tid] = slices.Clone(st.Waiting)
		}
	}
	if mainRunning || len(f.running) > 0 {
		f.session = "running"
	} else {
		f.session = "idle"
	}
	return f
}

func (f *sessionStatusFold) idleOf(base map[string]any, id string) map[string]any {
	own, _ := base["stop_reason"].(map[string]any)
	ownType, _ := own["type"].(string)
	var ids []string
	if ownType == "requires_action" {
		if rawIDs, ok := own["event_ids"].([]string); ok {
			ids = append(ids, rawIDs...)
		} else if rawAny, ok := own["event_ids"].([]any); ok {
			for _, x := range rawAny {
				if s, ok := x.(string); ok {
					ids = append(ids, s)
				}
			}
		}
	}
	threads := make([]string, 0, len(f.waiting))
	for t := range f.waiting {
		threads = append(threads, t)
	}
	sort.Strings(threads)
	for _, t := range threads {
		ids = append(ids, f.waiting[t]...)
	}
	var stop any
	if len(ids) > 0 {
		stop = map[string]any{"type": "requires_action", "event_ids": ids}
	} else if own != nil {
		stop = own
	} else {
		stop = map[string]any{"type": "end_turn"}
	}
	stopDetails := base["stop_details"]
	if len(ids) > 0 && ownType != "requires_action" {
		stopDetails = nil
	}
	out := make(map[string]any, len(base)+4)
	for k, v := range base {
		out[k] = v
	}
	out["type"] = "session.status_idle"
	out["id"] = id
	out["stop_reason"] = stop
	out["stop_details"] = stopDetails
	return out
}

func (f *sessionStatusFold) fold(item positionedEvent) []positionedEvent {
	ev := item.event
	evType, _ := ev["type"].(string)
	if item.thread == "" {
		if evType == "session.status_running" {
			f.mainRunning = true
			if len(f.running) > 0 {
				return nil
			}
			f.session = "running"
			f.lastIdleKey = ""
			return []positionedEvent{item}
		}
		if evType == "session.status_idle" {
			f.mainRunning = false
			f.mainIdle = ev
			if len(f.running) > 0 {
				return nil
			}
			merged := ev
			if len(f.waiting) > 0 {
				evID, _ := ev["id"].(string)
				merged = f.idleOf(ev, evID)
			}
			f.session = "idle"
			b, _ := json.Marshal(merged["stop_reason"])
			f.lastIdleKey = string(b)
			item.event = merged
			return []positionedEvent{item}
		}
		return []positionedEvent{item}
	}

	out := []positionedEvent{item}
	thread := item.thread
	hadRunning := f.running[thread]
	prevWaiting := f.waiting[thread]

	next, changed, terminated := applyThreadStatusEvent(hadRunning, prevWaiting, ev)
	if !changed {
		return out
	}
	if terminated {
		delete(f.running, thread)
		delete(f.waiting, thread)
	} else {
		if next.running {
			f.running[thread] = true
		} else {
			delete(f.running, thread)
		}
		if len(next.waiting) > 0 {
			f.waiting[thread] = next.waiting
		} else {
			delete(f.waiting, thread)
		}
	}

	evID, _ := ev["id"].(string)
	pat := ev["processed_at"]
	if evType == "session.thread_status_running" {
		if f.session == "idle" && !f.mainRunning {
			out = append(out, positionedEvent{
				seq: item.seq,
				sub: item.sub + 0.5,
				event: map[string]any{
					"type":         "session.status_running",
					"id":           evID + ":session_running",
					"processed_at": pat,
				},
			})
			f.session = "running"
			f.lastIdleKey = ""
		}
		return out
	}
	if f.mainRunning || len(f.running) > 0 {
		return out
	}
	base := map[string]any{
		"type":         "session.status_idle",
		"id":           "",
		"processed_at": pat,
	}
	if f.mainIdle != nil {
		base = make(map[string]any, len(f.mainIdle)+1)
		for k, v := range f.mainIdle {
			base[k] = v
		}
		base["processed_at"] = pat
	}
	idle := f.idleOf(base, evID+":session_idle")
	kb, _ := json.Marshal(idle["stop_reason"])
	key := string(kb)
	if f.session == "idle" && f.lastIdleKey == key {
		return out
	}
	out = append(out, positionedEvent{
		seq:   item.seq,
		sub:   item.sub + 0.5,
		event: idle,
	})
	f.session = "idle"
	f.lastIdleKey = key
	return out
}

type simpleThreadState struct {
	running bool
	waiting []string
}

func applyThreadStatusEvent(curRunning bool, curWaiting []string, ev map[string]any) (simpleThreadState, bool, bool) {
	evType, _ := ev["type"].(string)
	switch evType {
	case "session.thread_status_running":
		return simpleThreadState{running: true}, true, false
	case "session.thread_status_terminated":
		return simpleThreadState{}, true, true
	case "session.thread_status_idle":
		var waiting []string
		if stop, ok := ev["stop_reason"].(map[string]any); ok {
			if st, _ := stop["type"].(string); st == "requires_action" {
				switch rawIDs := stop["event_ids"].(type) {
				case []string:
					waiting = slices.Clone(rawIDs)
				case []any:
					for _, x := range rawIDs {
						if s, ok := x.(string); ok {
							waiting = append(waiting, s)
						}
					}
				}
			}
		}
		return simpleThreadState{running: false, waiting: waiting}, true, false
	default:
		return simpleThreadState{running: curRunning, waiting: curWaiting}, false, false
	}
}

func feedSnapshotBefore(ctx context.Context, r eventReader, sessionID string, beforeSeq *int64) (map[string]threadFeedEntry, error) {
	lim1 := 1
	q := contracts.EventQuery{
		Types: []string{ThreadFeedType},
		Order: "desc",
		Limit: &lim1,
	}
	if beforeSeq != nil {
		q.BeforeSeq = *beforeSeq
	}
	rows, err := r.Read(ctx, contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}, q)
	if err != nil || len(rows) == 0 {
		return map[string]threadFeedEntry{}, err
	}
	var body struct {
		Threads map[string]threadFeedEntry `json:"threads"`
	}
	if err := json.Unmarshal(rows[0].Body, &body); err != nil || body.Threads == nil {
		return map[string]threadFeedEntry{}, nil
	}
	return body.Threads, nil
}

func primaryView(ev map[string]any, threadID, agentName string) map[string]any {
	clone := func() map[string]any {
		m := make(map[string]any, len(ev)+3)
		for k, v := range ev {
			m[k] = v
		}
		return m
	}
	evType, _ := ev["type"].(string)
	evID, _ := ev["id"].(string)
	switch evType {
	case "session.thread_created":
		m := clone()
		m["id"] = threadID + ":" + evID
		return m
	case "session.status_running":
		m := clone()
		m["id"] = threadID + ":" + evID
		m["type"] = "session.thread_status_running"
		m["session_thread_id"] = threadID
		if agentName != "" {
			m["agent_name"] = agentName
		}
		return m
	case "session.status_idle":
		m := clone()
		m["id"] = threadID + ":" + evID
		m["type"] = "session.thread_status_idle"
		m["session_thread_id"] = threadID
		if agentName != "" {
			m["agent_name"] = agentName
		}
		return m
	case "session.thread_status_terminated":
		m := clone()
		m["id"] = threadID + ":" + evID
		m["session_thread_id"] = threadID
		if agentName != "" {
			m["agent_name"] = agentName
		}
		return m
	case "agent.tool_use", "agent.mcp_tool_use":
		if ep, _ := ev["evaluated_permission"].(string); ep == "ask" {
			m := clone()
			m["session_thread_id"] = threadID
			return m
		}
		return nil
	case "agent.custom_tool_use":
		m := clone()
		m["session_thread_id"] = threadID
		return m
	case contracts.EventModelSwitched:
		m := clone()
		m["id"] = threadID + ":" + evID
		m["session_thread_id"] = threadID
		if agentName != "" {
			m["agent_name"] = agentName
		}
		return m
	case "user.tool_confirmation", "user.custom_tool_result":
		m := clone()
		m["id"] = threadID + ":" + evID
		m["session_thread_id"] = threadID
		return m
	case "user.interrupt":
		if _, fo := ev["__fanout"]; fo {
			return nil
		}
		m := clone()
		m["id"] = threadID + ":" + evID
		m["session_thread_id"] = threadID
		return m
	default:
		return nil
	}
}

func writeThreadFeedTx(ctx context.Context, childTx *EventTx, appended []contracts.StoredEvent) (*EventTx, []contracts.StoredEvent, error) {
	ref := childTx.Ref()
	if ref.ThreadID == contracts.MainThreadID || isGraderThreadID(ref.ThreadID) {
		return nil, nil, nil
	}
	var rows []contracts.StoredEvent
	for _, ev := range appended {
		if slices.Contains(childPrimaryTypes, ev.Type) {
			rows = append(rows, ev)
		}
	}
	if len(rows) == 0 {
		return nil, nil, nil
	}
	first := rows[0]

	resolveAgentName := func(snap map[string]threadFeedEntry) string {
		if known, ok := snap[ref.ThreadID]; ok && known.AgentName != "" {
			return known.AgentName
		}
		for _, r := range rows {
			if r.Type == "session.thread_created" {
				var b struct {
					AgentName string `json:"agent_name"`
				}
				if json.Unmarshal(r.Body, &b) == nil && b.AgentName != "" {
					return b.AgentName
				}
			}
		}
		created, err := childTx.ByDedupe(ctx, ref.SessionID, contracts.DedupeThreadCreated(ref.ThreadID))
		if err == nil && created != nil {
			var b struct {
				AgentName string `json:"agent_name"`
			}
			if json.Unmarshal(created.Body, &b) == nil {
				return b.AgentName
			}
		}
		return ""
	}

	feedStep := func(snap map[string]threadFeedEntry, agentName string) ([]map[string]any, map[string]threadFeedEntry, bool) {
		prev, hasPrev := snap[ref.ThreadID]
		var prevState *projectorState
		if hasPrev {
			prevState = &prev.Projector
		}
		proj := newProjector(nil, prevState)
		projected := proj.project(rows)
		events := []map[string]any{}
		for _, item := range projected {
			pv := primaryView(item.event, ref.ThreadID, agentName)
			if pv == nil {
				continue
			}
			delete(pv, "processed_at")
			events = append(events, pv)
		}

		curRunning := prev.Running
		curWaiting := prev.Waiting
		terminated := false
		for _, ev := range events {
			st, ch, term := applyThreadStatusEvent(curRunning, curWaiting, ev)
			if term {
				terminated = true
				curRunning = false
				curWaiting = nil
			} else if ch {
				curRunning = st.running
				curWaiting = st.waiting
			}
		}

		var next *threadFeedEntry
		if !terminated {
			w := curWaiting
			if w == nil {
				w = []string{}
			}
			next = &threadFeedEntry{
				AgentName: agentName,
				Projector: proj.state(),
				Running:   curRunning,
				Waiting:   w,
			}
		}

		if len(events) == 0 && !hasPrev {
			return nil, nil, false
		}
		if len(events) == 0 && next != nil && hasPrev {
			b1, _ := json.Marshal(next)
			b2, _ := json.Marshal(prev)
			if string(b1) == string(b2) {
				return nil, nil, false
			}
		}

		threads := make(map[string]threadFeedEntry, len(snap)+1)
		for k, v := range snap {
			threads[k] = v
		}
		if next != nil {
			threads[ref.ThreadID] = *next
		} else {
			delete(threads, ref.ThreadID)
		}
		return events, threads, true
	}

	peek, err := feedSnapshotBefore(ctx, childTx, ref.SessionID, nil)
	if err != nil {
		return nil, nil, err
	}
	if _, _, changed := feedStep(peek, resolveAgentName(peek)); !changed {
		return nil, nil, nil
	}

	mainTx, err := childTx.Lock(contracts.ThreadRef{SessionID: ref.SessionID, ThreadID: contracts.MainThreadID})
	if err != nil {
		return nil, nil, err
	}
	snap, err := feedSnapshotBefore(ctx, mainTx, ref.SessionID, nil)
	if err != nil {
		return nil, nil, err
	}
	events, threads, changed := feedStep(snap, resolveAgentName(snap))
	if !changed {
		return nil, nil, nil
	}
	seqs := make([]int64, len(rows))
	for i, r := range rows {
		seqs[i] = r.Seq
	}
	bodyBytes, err := json.Marshal(map[string]any{
		"session_thread_id": ref.ThreadID,
		"source_seqs":       seqs,
		"events":            events,
		"threads":           threads,
	})
	if err != nil {
		return nil, nil, err
	}
	out, err := mainTx.Append(ctx, []contracts.NewEvent{{
		Type:      ThreadFeedType,
		DedupeKey: "tfd:" + ref.ThreadID + ":" + strconv.FormatInt(first.Seq, 10),
		Body:      contracts.RawJSON(bodyBytes),
	}})
	if err != nil {
		return nil, nil, err
	}
	if err := AdvanceHead(ctx, mainTx, out); err != nil {
		return nil, nil, err
	}
	return mainTx, out, nil
}

// -----------------------------------------------------------------------------
// Public read & tail projection APIs (ListEvents, ReadTail, ProjectCMAEvents)
// -----------------------------------------------------------------------------

func runningBefore(ctx context.Context, r eventReader, ref contracts.ThreadRef, seq int64) (bool, error) {
	before := seq
	lim := 20
	for {
		rows, err := r.Read(ctx, ref, contracts.EventQuery{
			Types:     []string{"session.status_running", "session.status_idle"},
			BeforeSeq: before,
			Order:     "desc",
			Limit:     &lim,
		})
		if err != nil {
			return false, err
		}
		for _, row := range rows {
			if row.Type == "session.status_running" {
				return true, nil
			}
			if !IsClosureEvent(row) {
				continue
			}
			return false, nil
		}
		if len(rows) < lim || len(rows) == 0 {
			return false, nil
		}
		before = rows[len(rows)-1].Seq
	}
}

func settledEnd(ctx context.Context, r eventReader, ref contracts.ThreadRef) (int64, error) {
	head, err := r.Head(ctx, ref)
	if err != nil || head == nil {
		return 0, err
	}
	last := head.LastSeq
	end := last
	held := false
	scan := last
	lim := 20
	for {
		tail, err := r.Read(ctx, ref, contracts.EventQuery{
			BeforeSeq: scan + 1,
			Order:     "desc",
			Limit:     &lim,
		})
		if err != nil {
			return 0, err
		}
		for _, row := range tail {
			if row.Type == "agent.message" {
				end = row.Seq - 1
				held = true
			} else if row.Type != ThreadFeedType {
				if held {
					return end, nil
				}
				return last, nil
			}
			scan = row.Seq - 1
		}
		if len(tail) < lim {
			if held {
				return end, nil
			}
			return last, nil
		}
	}
}

func turnStart(ctx context.Context, r eventReader, ref contracts.ThreadRef, seq int64) (int64, error) {
	lim1 := 1
	rows, err := r.Read(ctx, ref, contracts.EventQuery{
		Types:     []string{"session.status_running"},
		BeforeSeq: seq + 1,
		Order:     "desc",
		Limit:     &lim1,
	})
	if err != nil || len(rows) == 0 {
		return 1, err
	}
	return rows[0].Seq, nil
}

type streamProjector interface {
	project([]contracts.StoredEvent) []positionedEvent
}

type mainStreamProjector struct {
	proj   *Projector
	status *sessionStatusFold
	out    []positionedEvent
	seen   int
}

func (m *mainStreamProjector) project(rows []contracts.StoredEvent) []positionedEvent {
	all := m.proj.project(rows)
	for _, item := range all[m.seen:] {
		m.out = append(m.out, m.status.fold(item)...)
	}
	m.seen = len(all)
	return m.out
}

func openStreamProjector(ctx context.Context, r eventReader, ref contracts.ThreadRef, rw *rewriteSet, fromSeq int64) (streamProjector, error) {
	running, err := runningBefore(ctx, r, ref, fromSeq)
	if err != nil {
		return nil, err
	}
	var st *projectorState
	if running {
		st = &projectorState{Running: true}
	}
	proj := newProjector(rw, st)
	if ref.ThreadID != contracts.MainThreadID {
		return proj, nil
	}
	snap, err := feedSnapshotBefore(ctx, r, ref.SessionID, &fromSeq)
	if err != nil {
		return nil, err
	}
	return &mainStreamProjector{
		proj:   proj,
		status: newSessionStatusFold(snap, running),
	}, nil
}

func viewTransformOf(ctx context.Context, r eventReader, ref contracts.ThreadRef) (func(map[string]any) map[string]any, error) {
	if ref.ThreadID == contracts.MainThreadID {
		return func(ev map[string]any) map[string]any { return ev }, nil
	}
	var agentName string
	if created, err := r.ByDedupe(ctx, ref.SessionID, contracts.DedupeThreadCreated(ref.ThreadID)); err == nil && created != nil {
		var b struct {
			AgentName string `json:"agent_name"`
		}
		if json.Unmarshal(created.Body, &b) == nil {
			agentName = b.AgentName
		}
	}
	return func(ev map[string]any) map[string]any {
		t, _ := ev["type"].(string)
		switch t {
		case "session.thread_created":
			return nil
		case "session.status_running", "session.status_idle", "session.thread_status_terminated":
			m := make(map[string]any, len(ev)+2)
			for k, v := range ev {
				m[k] = v
			}
			if t == "session.status_running" {
				m["type"] = "session.thread_status_running"
			} else if t == "session.status_idle" {
				m["type"] = "session.thread_status_idle"
			}
			m["session_thread_id"] = ref.ThreadID
			if agentName != "" {
				m["agent_name"] = agentName
			}
			return m
		default:
			return ev
		}
	}, nil
}

func pendingMessages(ctx context.Context, log *MySQLSessionLog, ref contracts.ThreadRef, dialect contracts.Dialect, afterSeq *int64) ([]map[string]any, error) {
	inputs, err := log.UnconsumedInputs(ctx, ref)
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for _, ev := range inputs {
		if ev.Type != "user.message" {
			continue
		}
		if afterSeq != nil && ev.Seq <= *afterSeq {
			continue
		}
		var b struct {
			Content any `json:"content"`
		}
		_ = json.Unmarshal(ev.Body, &b)
		if b.Content == nil {
			b.Content = []any{}
		}
		raw := map[string]any{
			"type":         "user.message",
			"id":           EventIDOf(ev.Seq),
			"content":      b.Content,
			"processed_at": nil,
		}
		if d := ToDialect(raw, dialect); d != nil {
			out = append(out, d)
		}
	}
	return out, nil
}

func ascendingProjection(
	ctx context.Context,
	r eventReader,
	ref contracts.ThreadRef,
	rw *rewriteSet,
	keep func(positionedEvent) map[string]any,
	cursor *cursorPos,
	limit int,
) ([]positionedEvent, bool, error) {
	var picked []positionedEvent
	batch := max(200, min(limit*4, 2000))
	end, err := settledEnd(ctx, r, ref)
	if err != nil {
		return nil, false, err
	}
	var from int64
	if cursor != nil {
		ts, err := turnStart(ctx, r, ref, cursor.seq)
		if err != nil {
			return nil, false, err
		}
		from = ts - 1
	}
	sp, err := openStreamProjector(ctx, r, ref, rw, from+1)
	if err != nil {
		return nil, false, err
	}
	seen := 0
	for {
		lim := batch
		rows, err := r.Read(ctx, ref, contracts.EventQuery{
			AfterSeq:  from,
			BeforeSeq: end + 1,
			Limit:     &lim,
		})
		if err != nil {
			return nil, false, err
		}
		proj := sp.project(rows)
		for _, item := range proj[seen:] {
			if cursor != nil && !cursorAfter(item.seq, item.sub, *cursor) {
				continue
			}
			if ev := keep(item); ev != nil {
				picked = append(picked, positionedEvent{event: ev, seq: item.seq, sub: item.sub})
			}
		}
		seen = len(proj)
		if len(picked) > limit || len(rows) < batch {
			break
		}
		from = rows[len(rows)-1].Seq
	}
	more := len(picked) > limit
	if more {
		picked = picked[:limit]
	}
	return picked, more, nil
}

func ListEvents(ctx context.Context, log *MySQLSessionLog, ref contracts.ThreadRef, opts ListEventsOptions) (*ListEventsPage, error) {
	dialect := opts.Dialect
	if dialect == "" {
		dialect = contracts.DialectMA
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		limit = 1000
	}
	order := opts.Order
	if order == "" {
		order = "asc"
	}
	if opts.AfterSeq != nil && *opts.AfterSeq < 0 {
		return nil, &InvalidCursorError{Message: fmt.Sprintf("Invalid after_seq: %d", *opts.AfterSeq)}
	}
	var pageCursor *cursorPos
	if opts.Page != "" {
		c, err := decodeCursor(opts.Page)
		if err != nil {
			return nil, err
		}
		pageCursor = &c
	}
	var minCursor *cursorPos
	if opts.AfterSeq != nil {
		minCursor = &cursorPos{seq: *opts.AfterSeq, sub: math.MaxFloat64}
	}

	view, err := viewTransformOf(ctx, log.events, ref)
	if err != nil {
		return nil, err
	}
	rw, err := loadRewrites(ctx, log.events, ref)
	if err != nil {
		return nil, err
	}

	keep := func(pos positionedEvent) map[string]any {
		if opts.AfterSeq != nil && pos.seq <= *opts.AfterSeq {
			return nil
		}
		viewed := view(pos.event)
		if viewed == nil {
			return nil
		}
		ev := ToDialect(viewed, dialect)
		if ev == nil {
			return nil
		}
		if len(opts.Types) > 0 {
			typ, _ := ev["type"].(string)
			if !slices.Contains(opts.Types, typ) {
				return nil
			}
		}
		if !withinBounds(ev, opts.CreatedAt) {
			return nil
		}
		return ev
	}

	if order == "asc" {
		startCursor := pageCursor
		if pageCursor != nil && minCursor != nil {
			if !cursorAfter(pageCursor.seq, pageCursor.sub, *minCursor) {
				startCursor = minCursor
			}
		} else if startCursor == nil {
			startCursor = minCursor
		}

		items, more, err := ascendingProjection(ctx, log.events, ref, rw, keep, startCursor, limit)
		if err != nil {
			return nil, err
		}
		data := make([]map[string]any, 0, len(items))
		for _, it := range items {
			data = append(data, it.event)
		}
		if !more && opts.IncludePending && ref.ThreadID == contracts.MainThreadID {
			pend, err := pendingMessages(ctx, log, ref, dialect, opts.AfterSeq)
			if err != nil {
				return nil, err
			}
			for _, ev := range pend {
				if len(opts.Types) > 0 {
					typ, _ := ev["type"].(string)
					if !slices.Contains(opts.Types, typ) {
						continue
					}
				}
				if !withinBounds(ev, opts.CreatedAt) {
					continue
				}
				data = append(data, ev)
			}
			return &ListEventsPage{Data: data, NextPage: nil}, nil
		}
		var nextPage *string
		if more && len(items) > 0 {
			tail := items[len(items)-1]
			c := EncodeCursor(tail.seq, tail.sub)
			nextPage = &c
		}
		return &ListEventsPage{Data: data, NextPage: nextPage}, nil
	}

	// Descending order: walk turn by turn from settledEnd.
	end, err := settledEnd(ctx, log.events, ref)
	if err != nil {
		return nil, err
	}
	var floor int64 = 1
	if opts.AfterSeq != nil {
		floor = *opts.AfterSeq + 1
	}
	before := end + 1
	if pageCursor != nil && pageCursor.seq+1 < before {
		before = pageCursor.seq + 1
	}
	var picked []positionedEvent
	if opts.IncludePending && ref.ThreadID == contracts.MainThreadID {
		pend, err := pendingMessages(ctx, log, ref, dialect, opts.AfterSeq)
		if err != nil {
			return nil, err
		}
		for i := len(pend) - 1; i >= 0; i-- {
			ev := pend[i]
			idStr, _ := ev["id"].(string)
			seq, ok := SeqOfEventID(idStr)
			if !ok {
				continue
			}
			if pageCursor != nil && !cursorBefore(seq, 0, *pageCursor) {
				continue
			}
			if len(opts.Types) > 0 {
				typ, _ := ev["type"].(string)
				if !slices.Contains(opts.Types, typ) {
					continue
				}
			}
			if !withinBounds(ev, opts.CreatedAt) {
				continue
			}
			picked = append(picked, positionedEvent{event: ev, seq: seq, sub: 0})
		}
	}
	for len(picked) <= limit && before > floor {
		start, err := turnStart(ctx, log.events, ref, before-1)
		if err != nil {
			return nil, err
		}
		rows, err := log.events.Read(ctx, ref, contracts.EventQuery{
			AfterSeq:  max(0, start-1),
			BeforeSeq: before,
		})
		if err != nil {
			return nil, err
		}
		sp, err := openStreamProjector(ctx, log.events, ref, rw, start)
		if err != nil {
			return nil, err
		}
		proj := sp.project(rows)
		for i := len(proj) - 1; i >= 0; i-- {
			it := proj[i]
			if pageCursor != nil && !cursorBefore(it.seq, it.sub, *pageCursor) {
				continue
			}
			if ev := keep(it); ev != nil {
				picked = append(picked, positionedEvent{event: ev, seq: it.seq, sub: it.sub})
			}
		}
		before = start
	}
	more := len(picked) > limit
	if more {
		picked = picked[:limit]
	}
	data := make([]map[string]any, len(picked))
	for i, it := range picked {
		data[i] = it.event
	}
	var nextPage *string
	if more && len(picked) > 0 {
		tail := picked[len(picked)-1]
		c := EncodeCursor(tail.seq, tail.sub)
		nextPage = &c
	}
	return &ListEventsPage{Data: data, NextPage: nextPage}, nil
}

func ReadTail(ctx context.Context, log *MySQLSessionLog, ref contracts.ThreadRef, opts ReadTailOptions) (*ReadTailResult, error) {
	dialect := opts.Dialect
	if dialect == "" {
		dialect = contracts.DialectMA
	}
	afterCursor := opts.After
	if afterCursor == "" && opts.AfterEventID != "" {
		var err error
		afterCursor, err = cursorAfterEventID(ctx, log.events, ref, opts.AfterEventID, dialect)
		if err != nil {
			return nil, err
		}
	} else if afterCursor == "" && opts.AfterSeq != nil {
		if *opts.AfterSeq < 0 {
			return nil, &InvalidCursorError{Message: fmt.Sprintf("Invalid after_seq: %d", *opts.AfterSeq)}
		}
		afterCursor = EncodeCursor(*opts.AfterSeq, 1e12)
	}
	if afterCursor == "" {
		end, err := settledEnd(ctx, log.events, ref)
		if err != nil {
			return nil, err
		}
		return &ReadTailResult{
			Data:   []map[string]any{},
			Cursor: EncodeCursor(end, 1e12),
		}, nil
	}

	view, err := viewTransformOf(ctx, log.events, ref)
	if err != nil {
		return nil, err
	}
	cur, err := decodeCursor(afterCursor)
	if err != nil {
		return nil, err
	}
	rw, err := loadRewrites(ctx, log.events, ref)
	if err != nil {
		return nil, err
	}
	lim := opts.Limit
	if lim <= 0 {
		lim = 1000
	}
	items, _, err := ascendingProjection(ctx, log.events, ref, rw, func(pos positionedEvent) map[string]any {
		viewed := view(pos.event)
		if viewed == nil {
			return nil
		}
		return ToDialect(viewed, dialect)
	}, &cur, lim)
	if err != nil {
		return nil, err
	}
	data := make([]map[string]any, len(items))
	for i, it := range items {
		data[i] = it.event
	}
	nextCursor := afterCursor
	if len(items) > 0 {
		tail := items[len(items)-1]
		nextCursor = EncodeCursor(tail.seq, tail.sub)
	}
	return &ReadTailResult{Data: data, Cursor: nextCursor}, nil
}

var sevtPrefixPattern = regexp.MustCompile(`^sevt_(\d+)(?:[_:].*)?$`)
var msgEventIDPattern = regexp.MustCompile(`^(.+):(?:message|thinking:\d+)$`)

func cursorAfterEventID(ctx context.Context, r eventReader, ref contracts.ThreadRef, eventID string, dialect contracts.Dialect) (string, error) {
	if eventID == "" {
		return "", &InvalidCursorError{Message: "Invalid Last-Event-ID: empty"}
	}
	end, err := settledEnd(ctx, r, ref)
	if err != nil {
		return "", err
	}
	if end == 0 {
		return "", &InvalidCursorError{Message: fmt.Sprintf("Unknown Last-Event-ID: %s", eventID)}
	}
	view, err := viewTransformOf(ctx, r, ref)
	if err != nil {
		return "", err
	}
	rw, err := loadRewrites(ctx, r, ref)
	if err != nil {
		return "", err
	}
	targetSeq, ok, err := locateEventSeq(ctx, r, ref, eventID, end, rw)
	if err != nil {
		return "", err
	}
	if !ok || targetSeq < 1 || targetSeq > end {
		return "", &InvalidCursorError{Message: fmt.Sprintf("Unknown Last-Event-ID: %s", eventID)}
	}
	start, err := turnStart(ctx, r, ref, targetSeq)
	if err != nil {
		return "", err
	}
	sp, err := openStreamProjector(ctx, r, ref, rw, start)
	if err != nil {
		return "", err
	}
	batch := 200
	from := start - 1
	seen := 0
	for {
		rows, err := r.Read(ctx, ref, contracts.EventQuery{
			AfterSeq:  from,
			BeforeSeq: end + 1,
			Limit:     &batch,
		})
		if err != nil {
			return "", err
		}
		proj := sp.project(rows)
		for _, item := range proj[seen:] {
			viewed := view(item.event)
			if viewed == nil {
				continue
			}
			ev := ToDialect(viewed, dialect)
			if ev != nil {
				if id, _ := ev["id"].(string); id == eventID {
					return EncodeCursor(item.seq, item.sub), nil
				}
			}
		}
		seen = len(proj)
		if len(rows) < batch {
			break
		}
		stopTurn := false
		for _, row := range rows {
			if row.Seq > targetSeq && row.Type == "session.status_running" {
				stopTurn = true
				break
			}
		}
		if stopTurn {
			break
		}
		from = rows[len(rows)-1].Seq
	}
	return "", &InvalidCursorError{Message: fmt.Sprintf("Unknown Last-Event-ID: %s", eventID)}
}

func locateEventSeq(ctx context.Context, r eventReader, ref contracts.ThreadRef, eventID string, end int64, rw *rewriteSet) (int64, bool, error) {
	if m := sevtPrefixPattern.FindStringSubmatch(eventID); m != nil {
		seq, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil || seq < 1 {
			return 0, false, nil
		}
		if eventID == EventIDOf(seq) {
			if consumed, err := r.ByDedupe(ctx, ref.SessionID, contracts.DedupeInputUse(ref.ThreadID, eventID)); err == nil && consumed != nil && consumed.ThreadID == ref.ThreadID && consumed.Type == "user.message" {
				return consumed.Seq, true, nil
			}
		}
		return seq, true, nil
	}
	if m := msgEventIDPattern.FindStringSubmatch(eventID); m != nil {
		messageID := m[1]
		lim := 50
		for scan := end; scan >= 1; {
			rows, err := r.Read(ctx, ref, contracts.EventQuery{
				Types:     []string{"agent.message"},
				BeforeSeq: scan + 1,
				Order:     "desc",
				Limit:     &lim,
			})
			if err != nil {
				return 0, false, err
			}
			for _, row := range rows {
				var b struct {
					MsgID  string `json:"msg_id"`
					Record struct {
						MessageID string `json:"message_id"`
					} `json:"record"`
				}
				if json.Unmarshal(row.Body, &b) != nil || b.Record.MessageID == "" {
					continue
				}
				if rw != nil && rw.hidden[b.Record.MessageID] {
					continue
				}
				id := b.Record.MessageID
				if b.MsgID != "" {
					id = b.MsgID
				}
				if id == messageID {
					return row.Seq, true, nil
				}
			}
			if len(rows) < lim || len(rows) == 0 {
				break
			}
			scan = rows[len(rows)-1].Seq - 1
		}
	}
	if ref.ThreadID == contracts.MainThreadID && strings.Contains(eventID, ":") {
		lim := 50
		for scan := end; scan >= 1; {
			rows, err := r.Read(ctx, ref, contracts.EventQuery{
				Types:     []string{ThreadFeedType},
				BeforeSeq: scan + 1,
				Order:     "desc",
				Limit:     &lim,
			})
			if err != nil {
				return 0, false, err
			}
			for _, row := range rows {
				var feed struct {
					Events []struct {
						ID string `json:"id"`
					} `json:"events"`
				}
				if json.Unmarshal(row.Body, &feed) == nil {
					for _, e := range feed.Events {
						if e.ID == eventID || e.ID+":session_running" == eventID || e.ID+":session_idle" == eventID {
							return row.Seq, true, nil
						}
					}
				}
			}
			if len(rows) < lim || len(rows) == 0 {
				break
			}
			scan = rows[len(rows)-1].Seq - 1
		}
	}
	if tool, err := r.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolUse(eventID)); err == nil && tool != nil {
		if tool.ThreadID == ref.ThreadID {
			return tool.Seq, true, nil
		}
		if ref.ThreadID == contracts.MainThreadID {
			if feed, err := r.ByDedupe(ctx, ref.SessionID, "tfd:"+tool.ThreadID+":"+strconv.FormatInt(tool.Seq, 10)); err == nil && feed != nil {
				return feed.Seq, true, nil
			}
		}
	}
	if consumed, err := r.ByDedupe(ctx, ref.SessionID, contracts.DedupeInputUse(ref.ThreadID, eventID)); err == nil && consumed != nil && consumed.ThreadID == ref.ThreadID && consumed.Type == "user.message" {
		return consumed.Seq, true, nil
	}
	return 0, false, nil
}

// WriteThreadFeedTx projects child-thread primary events onto main inside the active transaction.
func WriteThreadFeedTx(ctx context.Context, childTx *EventTx, appended []contracts.StoredEvent) (*EventTx, []contracts.StoredEvent, error) {
	return writeThreadFeedTx(ctx, childTx, appended)
}
