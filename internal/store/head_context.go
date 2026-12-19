package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

const DefaultResultTimeoutMs int64 = 60_000
const UnknownOutcome = "unknown_outcome"

var DefaultIdempotentSandboxTools = map[string]struct{}{
	"read": {},
	"grep": {},
	"glob": {},
}

var ContextBaseTypes = []string{
	"agent.thread_context_compacted",
	"agent.thread_context_replaced",
}

var ContextRecordTypes = []string{
	"user.message",
	"user.define_outcome",
	"user.custom_tool_result",
	"agent.thread_message_received",
	"agent.message",
	"agent.tool_result",
	"agent.mcp_tool_result",
	"system.message",
}

var ToolUseTypes = []string{
	"agent.tool_use",
	"agent.mcp_tool_use",
	"agent.custom_tool_use",
}

var PassiveEventTypes = []string{
	"session.thread_event",
	"span.outcome_evaluation_ongoing",
	"session.sandbox_delivered",
}

var InputEventTypes = []string{
	"user.message",
	"user.define_outcome",
	"user.custom_tool_result",
	"agent.thread_message_received",
	"system.message",
}

var childPrimaryTypes = []string{
	"session.thread_created",
	"session.status_running",
	"session.status_idle",
	"session.thread_status_terminated",
	"agent.tool_use",
	"agent.mcp_tool_use",
	"agent.custom_tool_use",
	"agent.tool_result",
	"agent.mcp_tool_result",
	"user.tool_confirmation",
	"user.custom_tool_result",
	"user.interrupt",
	"agent.thread_message_received",
	contracts.EventModelSwitched,
}

const ThreadFeedType = "session.thread_event"

func EventIDOf(seq int64) string {
	return "sevt_" + strconv.FormatInt(seq, 10)
}

func SeqOfEventID(id string) (int64, bool) {
	if !strings.HasPrefix(id, "sevt_") {
		return 0, false
	}
	v, err := strconv.ParseInt(strings.TrimPrefix(id, "sevt_"), 10, 64)
	if err != nil || v < 1 {
		return 0, false
	}
	return v, true
}

func IsPassiveEventType(typ string) bool {
	return slices.Contains(PassiveEventTypes, typ)
}

func IsToolUseType(typ string) bool {
	return slices.Contains(ToolUseTypes, typ)
}

func IsClosureEvent(ev contracts.StoredEvent) bool {
	if ev.Type != "session.status_idle" {
		return false
	}
	var b struct {
		InPlace bool `json:"in_place"`
	}
	_ = json.Unmarshal(ev.Body, &b)
	return !b.InPlace
}

// WaitsForCaller says whether ev is an idle that waits for the caller to answer
// (requires_action): the turn goes on once the answer comes.
func WaitsForCaller(ev contracts.StoredEvent) bool {
	if ev.Type != "session.status_idle" {
		return false
	}
	var b struct {
		StopReason struct {
			Type string `json:"type"`
		} `json:"stop_reason"`
	}
	return json.Unmarshal(ev.Body, &b) == nil && b.StopReason.Type == "requires_action"
}

// EndsTurn says whether ev ends the thread's turn: a closure that does not wait for the caller.
func EndsTurn(ev contracts.StoredEvent) bool {
	return IsClosureEvent(ev) && !WaitsForCaller(ev)
}

func IsRawInput(ev contracts.StoredEvent) bool {
	var b map[string]any
	if err := json.Unmarshal(ev.Body, &b); err != nil {
		return false
	}
	if _, hasRec := b["record"]; hasRec && b["record"] != nil {
		return false
	}
	switch ev.Type {
	case "user.message", "user.define_outcome":
		return true
	case "system.message":
		_, ok := b["text"].(string)
		return ok
	case "user.custom_tool_result":
		del, _ := b["delivery"].(string)
		return del == "message"
	case "agent.thread_message_received":
		del, _ := b["delivery"].(string)
		return del != "tool_result"
	default:
		return false
	}
}

func isClientWakeEvent(ev contracts.StoredEvent) bool {
	if ev.Type == "user.tool_confirmation" || ev.Type == "user.interrupt" {
		return true
	}
	var b map[string]any
	if err := json.Unmarshal(ev.Body, &b); err != nil {
		return false
	}
	if _, hasRec := b["record"]; hasRec && b["record"] != nil {
		return false
	}
	switch ev.Type {
	case "user.message", "user.define_outcome", "user.custom_tool_result", "agent.thread_message_received":
		return true
	case "system.message":
		_, ok := b["text"].(string)
		return ok
	default:
		return false
	}
}

type eventReader interface {
	Head(ctx context.Context, ref contracts.ThreadRef) (*contracts.ThreadHead, error)
	Read(ctx context.Context, ref contracts.ThreadRef, q contracts.EventQuery) ([]contracts.StoredEvent, error)
	ReadSeqs(ctx context.Context, ref contracts.ThreadRef, seqs []int64) ([]contracts.StoredEvent, error)
	ByDedupe(ctx context.Context, sessionID, dedupeKey string) (*contracts.StoredEvent, error)
	ThreadIDs(ctx context.Context, sessionID string) ([]string, error)
	Now(ctx context.Context) (int64, error)
}

func LastOwnEvent(ctx context.Context, r eventReader, ref contracts.ThreadRef) (*contracts.StoredEvent, error) {
	var before int64
	lim := 20
	for {
		q := contracts.EventQuery{Order: "desc", Limit: &lim, BeforeSeq: before}
		page, err := r.Read(ctx, ref, q)
		if err != nil {
			return nil, err
		}
		for i := range page {
			if !IsPassiveEventType(page[i].Type) {
				ev := page[i]
				return &ev, nil
			}
		}
		if len(page) < 20 {
			return nil, nil
		}
		before = page[len(page)-1].Seq
	}
}

func UnconsumedInputsAfter(ctx context.Context, r eventReader, ref contracts.ThreadRef, afterSeq int64, beforeSeq *int64) ([]contracts.StoredEvent, error) {
	q := contracts.EventQuery{
		Types:    InputEventTypes,
		AfterSeq: afterSeq,
	}
	if beforeSeq != nil {
		q.BeforeSeq = *beforeSeq
	}
	rows, err := r.Read(ctx, ref, q)
	if err != nil {
		return nil, err
	}
	consumed := make(map[string]struct{})
	for _, row := range rows {
		var b struct {
			Record       contracts.RawJSON `json:"record"`
			InputEventID string            `json:"input_event_id"`
		}
		if err := json.Unmarshal(row.Body, &b); err == nil && len(b.Record) > 0 && string(b.Record) != "null" && b.InputEventID != "" {
			consumed[b.InputEventID] = struct{}{}
		}
	}
	out := []contracts.StoredEvent{}
	for _, row := range rows {
		if !IsRawInput(row) {
			continue
		}
		if _, done := consumed[EventIDOf(row.Seq)]; !done {
			out = append(out, row)
		}
	}
	return out, nil
}

// -----------------------------------------------------------------------------
// Context folding & pending tool calls (context.js parity)
// -----------------------------------------------------------------------------

type ContextRecordEnvelope struct {
	MessageID       string            `json:"message_id"`
	TurnID          string            `json:"turn_id"`
	Message         contracts.RawJSON `json:"message"`
	TurnConfig      contracts.RawJSON `json:"turn_config,omitempty"`
	HistoryArtifact contracts.RawJSON `json:"history_artifact,omitempty"`
}

func validateContextRecord(raw contracts.RawJSON) error {
	var env ContextRecordEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return &InvalidInputError{Message: "context record must be a JSON object"}
	}
	var msg struct {
		Role    string            `json:"role"`
		Content contracts.RawJSON `json:"content"`
	}
	if len(env.Message) == 0 || json.Unmarshal(env.Message, &msg) != nil {
		return &InvalidInputError{Message: "context record.message must be a JSON object"}
	}
	switch msg.Role {
	case "user", "assistant", "toolResult", "custom", "compactionSummary":
	case "":
		return &InvalidInputError{Message: "context record.message.role is required"}
	default:
		return &InvalidInputError{Message: fmt.Sprintf("unsupported message role %q", msg.Role)}
	}
	if msg.Role == "assistant" || msg.Role == "toolResult" {
		trimmed := strings.TrimSpace(string(msg.Content))
		if strings.HasPrefix(trimmed, "[") {
			var blocks []struct {
				Type string `json:"type"`
			}
			if err := json.Unmarshal(msg.Content, &blocks); err != nil {
				return &InvalidInputError{Message: "invalid message.content array"}
			}
			for _, blk := range blocks {
				switch blk.Type {
				case "text", "thinking", "image", "toolCall", "toolResult", "redacted_thinking", "redacted":
				default:
					return &InvalidInputError{Message: fmt.Sprintf("unknown content block type %q in %s message", blk.Type, msg.Role)}
				}
			}
		}
	}
	return nil
}

type PendingCall struct {
	ID        string
	Name      string
	Arguments contracts.RawJSON
}

func PendingToolCalls(records []contracts.RawJSON) []PendingCall {
	settled := make(map[string]struct{})
	for i := len(records) - 1; i >= 0; i-- {
		var rec struct {
			Message struct {
				Role       string            `json:"role"`
				ToolCallID string            `json:"toolCallId"`
				Content    contracts.RawJSON `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(records[i], &rec); err != nil || rec.Message.Role == "" {
			continue
		}
		if rec.Message.Role == "toolResult" && rec.Message.ToolCallID != "" {
			settled[rec.Message.ToolCallID] = struct{}{}
			continue
		}
		if rec.Message.Role != "assistant" {
			return nil
		}
		var parts []struct {
			Type      string            `json:"type"`
			ID        string            `json:"id"`
			Name      string            `json:"name"`
			Arguments contracts.RawJSON `json:"arguments"`
		}
		if err := json.Unmarshal(rec.Message.Content, &parts); err != nil {
			return nil
		}
		var out []PendingCall
		for _, p := range parts {
			if p.Type == "toolCall" && p.ID != "" {
				if _, ok := settled[p.ID]; !ok {
					args := p.Arguments
					if len(args) == 0 {
						args = contracts.RawJSON(`{}`)
					}
					out = append(out, PendingCall{ID: p.ID, Name: p.Name, Arguments: args})
				}
			}
		}
		return out
	}
	return nil
}

func ToolCallOf(records []contracts.RawJSON, toolUseID string) *PendingCall {
	for i := len(records) - 1; i >= 0; i-- {
		var rec struct {
			Message struct {
				Role    string `json:"role"`
				Content []struct {
					Type      string            `json:"type"`
					ID        string            `json:"id"`
					Name      string            `json:"name"`
					Arguments contracts.RawJSON `json:"arguments"`
				} `json:"content"`
			} `json:"message"`
		}
		if err := json.Unmarshal(records[i], &rec); err != nil || rec.Message.Role != "assistant" {
			continue
		}
		for _, p := range rec.Message.Content {
			if p.Type == "toolCall" && p.ID == toolUseID {
				args := p.Arguments
				if len(args) == 0 {
					args = contracts.RawJSON(`{}`)
				}
				return &PendingCall{ID: p.ID, Name: p.Name, Arguments: args}
			}
		}
	}
	return nil
}

func ReadContext(ctx context.Context, r eventReader, ref contracts.ThreadRef) (*contracts.ContextHead, error) {
	head, err := r.Head(ctx, ref)
	if err != nil {
		return nil, err
	}
	if head == nil {
		return &contracts.ContextHead{Revision: 0, Records: []contracts.LocatedRecord{}}, nil
	}
	var base *contracts.StoredEvent
	if head.BaseSeq > 0 {
		rows, err := r.ReadSeqs(ctx, ref, []int64{head.BaseSeq})
		if err != nil {
			return nil, err
		}
		if len(rows) > 0 {
			base = &rows[0]
		}
	}
	records, err := foldFrom(ctx, r, ref, base, head.ContextSeq)
	if err != nil {
		return nil, err
	}
	return &contracts.ContextHead{Revision: head.ContextSeq, Records: records}, nil
}

func ContextBefore(ctx context.Context, r eventReader, ref contracts.ThreadRef, seq int64) ([]contracts.LocatedRecord, error) {
	lim1 := 1
	var latest *contracts.StoredEvent
	for _, typ := range ContextBaseTypes {
		rows, err := r.Read(ctx, ref, contracts.EventQuery{
			Types:     []string{typ},
			BeforeSeq: seq,
			Order:     "desc",
			Limit:     &lim1,
		})
		if err != nil {
			return nil, err
		}
		if len(rows) > 0 && (latest == nil || rows[0].Seq > latest.Seq) {
			ev := rows[0]
			latest = &ev
		}
	}
	return foldFrom(ctx, r, ref, latest, seq-1)
}

func foldFrom(ctx context.Context, r eventReader, ref contracts.ThreadRef, base *contracts.StoredEvent, untilSeq int64) ([]contracts.LocatedRecord, error) {
	records := []contracts.LocatedRecord{}
	var baseSeq int64
	if base != nil {
		baseSeq = base.Seq
		var body struct {
			Context []contracts.RawJSON `json:"context"`
		}
		if err := json.Unmarshal(base.Body, &body); err != nil {
			return nil, err
		}
		resolved, err := ResolveEntries(ctx, r, ref, *base, body.Context)
		if err != nil {
			return nil, err
		}
		records = append(records, resolved...)
	}
	if untilSeq <= baseSeq {
		return records, nil
	}
	rows, err := r.Read(ctx, ref, contracts.EventQuery{
		Types:     ContextRecordTypes,
		AfterSeq:  baseSeq,
		BeforeSeq: untilSeq + 1,
	})
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		var body struct {
			Record contracts.RawJSON `json:"record"`
		}
		if err := json.Unmarshal(row.Body, &body); err == nil && len(body.Record) > 0 && string(body.Record) != "null" {
			records = append(records, contracts.LocatedRecord{Seq: row.Seq, Record: body.Record})
		}
	}
	return records, nil
}

func ResolveEntries(ctx context.Context, r eventReader, ref contracts.ThreadRef, base contracts.StoredEvent, entries []contracts.RawJSON) ([]contracts.LocatedRecord, error) {
	wantedSet := make(map[int64]struct{})
	type entryShape struct {
		Record          contracts.RawJSON `json:"record"`
		MessageID       string            `json:"message_id"`
		Seq             int64             `json:"seq"`
		HistoryArtifact contracts.RawJSON `json:"history_artifact"`
	}
	parsed := make([]entryShape, len(entries))
	var wanted []int64
	for i, raw := range entries {
		if err := json.Unmarshal(raw, &parsed[i]); err != nil {
			return nil, err
		}
		e := parsed[i]
		if len(e.Record) == 0 && e.Seq > 0 && e.Seq != base.Seq {
			if _, ok := wantedSet[e.Seq]; !ok {
				wantedSet[e.Seq] = struct{}{}
				wanted = append(wanted, e.Seq)
			}
		}
	}

	sources := map[int64]contracts.StoredEvent{base.Seq: base}
	if len(wanted) > 0 {
		rows, err := r.ReadSeqs(ctx, ref, wanted)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			sources[row.Seq] = row
		}
	}

	out := make([]contracts.LocatedRecord, 0, len(parsed))
	for _, e := range parsed {
		if len(e.Record) > 0 && string(e.Record) != "null" {
			out = append(out, contracts.LocatedRecord{Seq: base.Seq, Record: e.Record})
			continue
		}
		src, ok := sources[e.Seq]
		var foundRec contracts.RawJSON
		if ok {
			foundRec = recordInEvent(src, e.MessageID)
		}
		if len(foundRec) == 0 {
			return nil, fmt.Errorf("Context reference %s@%d is missing from %s/%s", e.MessageID, e.Seq, ref.SessionID, ref.ThreadID)
		}
		rewritten, err := rewriteHistoryArtifact(foundRec, e.HistoryArtifact)
		if err != nil {
			return nil, err
		}
		out = append(out, contracts.LocatedRecord{Seq: e.Seq, Record: rewritten})
	}
	return out, nil
}

func recordInEvent(ev contracts.StoredEvent, messageID string) contracts.RawJSON {
	var single struct {
		Record  contracts.RawJSON   `json:"record"`
		Context []contracts.RawJSON `json:"context"`
	}
	if err := json.Unmarshal(ev.Body, &single); err != nil {
		return nil
	}
	if len(single.Record) > 0 && string(single.Record) != "null" {
		var hdr struct {
			MessageID string `json:"message_id"`
		}
		if json.Unmarshal(single.Record, &hdr) == nil && hdr.MessageID == messageID {
			return single.Record
		}
		return nil
	}
	for _, entryRaw := range single.Context {
		var entry struct {
			Record contracts.RawJSON `json:"record"`
		}
		if json.Unmarshal(entryRaw, &entry) == nil && len(entry.Record) > 0 && string(entry.Record) != "null" {
			var hdr struct {
				MessageID string `json:"message_id"`
			}
			if json.Unmarshal(entry.Record, &hdr) == nil && hdr.MessageID == messageID {
				return entry.Record
			}
		}
	}
	return nil
}

func rewriteHistoryArtifact(rec contracts.RawJSON, historyArtifact contracts.RawJSON) (contracts.RawJSON, error) {
	var env ContextRecordEnvelope
	if err := json.Unmarshal(rec, &env); err != nil {
		return nil, err
	}
	env.HistoryArtifact = nil
	if len(historyArtifact) > 0 && string(historyArtifact) != "null" {
		env.HistoryArtifact = historyArtifact
	}
	return json.Marshal(env)
}

// -----------------------------------------------------------------------------
// ToolWait, dispatch timing, and standard results
// -----------------------------------------------------------------------------

type toolUseBody struct {
	ToolUseID           string            `json:"tool_use_id"`
	Name                string            `json:"name"`
	ToolName            string            `json:"tool_name"`
	Input               contracts.RawJSON `json:"input"`
	EvaluatedPermission string            `json:"evaluated_permission"`
	Executor            string            `json:"executor"`
	ParentToolUseID     string            `json:"parent_tool_use_id"`
	Dispatch            *struct {
		ResultTimeoutMs *int64 `json:"result_timeout_ms"`
		PTCRemainingMs  *int64 `json:"ptc_remaining_ms"`
		Idempotent      *bool  `json:"idempotent"`
	} `json:"dispatch"`
}

func parseToolUseBody(raw contracts.RawJSON) toolUseBody {
	var b toolUseBody
	_ = json.Unmarshal(raw, &b)
	return b
}

func releasedOnUse(b toolUseBody) bool {
	return b.Dispatch != nil && b.EvaluatedPermission != "ask" && b.EvaluatedPermission != "deny"
}

func DispatchStartedAt(toolUse contracts.StoredEvent, confirmation *contracts.StoredEvent) (int64, bool) {
	b := parseToolUseBody(toolUse.Body)
	if b.EvaluatedPermission == "deny" {
		return 0, false
	}
	if b.EvaluatedPermission != "ask" {
		return toolUse.CreatedAt, true
	}
	if confirmation == nil {
		return 0, false
	}
	var cb struct {
		Result string `json:"result"`
	}
	_ = json.Unmarshal(confirmation.Body, &cb)
	if cb.Result != "allow" {
		return 0, false
	}
	if confirmation.CreatedAt > toolUse.CreatedAt {
		return confirmation.CreatedAt, true
	}
	return toolUse.CreatedAt, true
}

// ToToolWait is where a call stands. A sandbox call's time runs from when a sandbox took it
// (delivered). Until then it does not run while a dispatcher holds the session's work
// (held), which is starting the sandbox, and it runs from the call's release otherwise.
func ToToolWait(toolUse contracts.StoredEvent, confirmation, delivered *contracts.StoredEvent, held bool, res *contracts.StoredToolResult, nowMs int64) contracts.ToolWait {
	b := parseToolUseBody(toolUse.Body)
	name := b.ToolName
	if name == "" {
		name = b.Name
	}
	timeoutMs := DefaultResultTimeoutMs
	if b.Dispatch != nil && b.Dispatch.ResultTimeoutMs != nil {
		timeoutMs = *b.Dispatch.ResultTimeoutMs
	}
	startedAt, released := DispatchStartedAt(toolUse, confirmation)
	remaining := timeoutMs
	if released {
		switch {
		case delivered != nil:
			startedAt = max(startedAt, delivered.CreatedAt)
		case held && b.Dispatch != nil:
			startedAt = nowMs
		}
		remaining = timeoutMs - max(0, nowMs-startedAt)
	}
	denied := false
	if b.EvaluatedPermission == "ask" && confirmation != nil {
		var cb struct {
			Result string `json:"result"`
		}
		_ = json.Unmarshal(confirmation.Body, &cb)
		denied = cb.Result == "deny"
	}
	return contracts.ToolWait{
		ToolUseID:       b.ToolUseID,
		Name:            name,
		Sandbox:         b.Dispatch != nil,
		Executor:        b.Executor,
		ParentToolUseID: b.ParentToolUseID,
		TimeoutMs:       timeoutMs,
		RemainingMs:     remaining,
		Released:        released,
		Denied:          denied,
		Result:          res,
	}
}

// sandboxHeld reports whether a dispatcher holds the session's work: it is starting the
// session's sandbox, or the sandbox runs.
func sandboxHeld(ctx context.Context, q sqlQuerier, sessionID string, nowMs int64) (bool, error) {
	var state string
	var lease sql.NullInt64
	err := q.QueryRowContext(ctx, `SELECT state, lease_until FROM work WHERE session_id = ?`, sessionID).Scan(&state, &lease)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return (state == string(contracts.WorkStateStarting) || state == string(contracts.WorkStateActive)) && lease.Valid && lease.Int64 > nowMs, nil
}

// SandboxHeld is sandboxHeld in tx.
func (tx *EventTx) SandboxHeld(ctx context.Context, sessionID string, nowMs int64) (bool, error) {
	return sandboxHeld(ctx, tx.tx, sessionID, nowMs)
}

func AwaitsSandbox(pending []contracts.ToolWait) bool {
	for _, w := range pending {
		if w.Sandbox && w.Released && w.ParentToolUseID == "" && w.Result == nil && w.RemainingMs > 0 {
			return true
		}
	}
	return false
}

func PtcRemainingMs(toolUse contracts.StoredEvent, confirmation *contracts.StoredEvent, nowMs int64) *int64 {
	b := parseToolUseBody(toolUse.Body)
	if b.Dispatch == nil || b.Dispatch.PTCRemainingMs == nil {
		return nil
	}
	startedAt, ok := DispatchStartedAt(toolUse, confirmation)
	if !ok {
		startedAt = nowMs
	}
	elapsed := nowMs - startedAt
	if elapsed < 0 {
		elapsed = 0
	}
	rem := *b.Dispatch.PTCRemainingMs - elapsed
	return &rem
}

type toolResultTextPart struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

func UnknownOutcomeResult(name, toolUseID, cause string) contracts.RawJSON {
	if cause == "" {
		cause = "worker_lost"
	}
	lead := fmt.Sprintf("The sandbox process running %s (%s) ended without recording how it finished while its worker was down", name, toolUseID)
	switch cause {
	case "worker_lost":
		lead = fmt.Sprintf("The sandbox worker running %s (%s) was lost before it reported a result", name, toolUseID)
	case "replay_diverged":
		lead = fmt.Sprintf("A re-run of %s (%s) issued a different operation than the one the live sandbox already ran for it, so the call was not run a second time", name, toolUseID)
	}
	text := fmt.Sprintf("%s; the call may have partially executed. Its outcome is unknown (%s); check its effects before retrying.", lead, UnknownOutcome)
	payload := struct {
		ToolName string               `json:"tool_name"`
		Text     string               `json:"text"`
		Content  []toolResultTextPart `json:"content"`
		IsError  bool                 `json:"isError"`
		Details  struct {
			ErrorCode string `json:"error_code"`
			Cause     string `json:"cause"`
			ToolUseID string `json:"tool_use_id"`
		} `json:"details"`
	}{
		ToolName: name,
		Text:     text,
		Content:  []toolResultTextPart{{Type: "text", Text: text}},
		IsError:  true,
	}
	payload.Details.ErrorCode = UnknownOutcome
	payload.Details.Cause = cause
	payload.Details.ToolUseID = toolUseID
	b, _ := json.Marshal(payload)
	return b
}

func ErrorToolResult(name, text string) contracts.RawJSON {
	payload := struct {
		ToolName string               `json:"tool_name"`
		Text     string               `json:"text"`
		Content  []toolResultTextPart `json:"content"`
		IsError  bool                 `json:"isError"`
	}{
		ToolName: name,
		Text:     text,
		Content:  []toolResultTextPart{{Type: "text", Text: text}},
		IsError:  true,
	}
	b, _ := json.Marshal(payload)
	return b
}

func SandboxTimeoutResult(name, toolUseID string, timeoutMs int64) contracts.RawJSON {
	return ErrorToolResult(name, fmt.Sprintf("No sandbox result for %s (%s) within %dms.", name, toolUseID, timeoutMs))
}

func CancelledResult(name string) contracts.RawJSON {
	return ErrorToolResult(name, "Tool call was cancelled.")
}

func DeniedResult(name string) contracts.RawJSON {
	return ErrorToolResult(name, fmt.Sprintf("Permission denied by user for %s.", name))
}

// -----------------------------------------------------------------------------
// AdvanceHead & RebuildHead (head.js parity)
// -----------------------------------------------------------------------------

func AdvanceHead(ctx context.Context, tx *EventTx, appended []contracts.StoredEvent) error {
	if len(appended) == 0 {
		return nil
	}
	cur := tx.Current()
	head := cur
	for _, ev := range appended {
		var err error
		head, err = stepHead(ctx, tx, head, ev)
		if err != nil {
			return err
		}
	}
	if err := wakeParentOnChildEndTx(ctx, tx, appended); err != nil {
		return err
	}
	var patch HeadPatch
	changed := false
	if head.SettledSeq != cur.SettledSeq {
		v := head.SettledSeq
		patch.SettledSeq = &v
		changed = true
	}
	if head.Status != cur.Status {
		v := head.Status
		patch.Status = &v
		changed = true
	}
	if !int64PtrEqual(head.WakeAt, cur.WakeAt) {
		patch.WakeAtSet = true
		if head.WakeAt != nil {
			v := *head.WakeAt
			patch.WakeAt = &v
		}
		changed = true
	}
	if head.SandboxPending != cur.SandboxPending {
		v := head.SandboxPending
		patch.SandboxPending = &v
		changed = true
	}

	// Control-plane outbound webhooks strictly on main-thread external_status edge transitions.
	if tx.ref.ThreadID == contracts.MainThreadID {
		ext := cur.ExternalStatus
		if ext == "" {
			ext = "idle"
		}
		var groupID string
		groupLoaded := false
		loadGroup := func() string {
			if groupLoaded {
				return groupID
			}
			groupLoaded = true
			_ = tx.tx.QueryRowContext(ctx,
				`SELECT group_id FROM session_metadata WHERE session_id = ?`,
				tx.ref.SessionID,
			).Scan(&groupID)
			return groupID
		}
		for _, ev := range appended {
			switch {
			case ev.Type == "session.status_running":
				// Only idle / rescheduled -> running emits session.status_run_started;
				// 30s status_yielded -> running keeps ext=="running" and emits ZERO webhooks.
				if ext != "running" && ext != "terminated" {
					ext = "running"
					if tx.store != nil && tx.store.outbox != nil {
						if gid := loadGroup(); gid != "" {
							ids, err := tx.store.outbox.EnqueueWebhookEventsTx(ctx, tx.tx, gid, "session.status_run_started", map[string]any{
								"type":   "session",
								"id":     tx.ref.SessionID,
								"status": "running",
							}, ev.CreatedAt)
							if err != nil {
								return err
							}
							tx.AddPostCommitOutboxIDs(ids...)
						}
					}
				}
			case IsClosureEvent(ev):
				if ext != "terminated" {
					ext = "idle"
				}
				var srBody struct {
					StopReason json.RawMessage `json:"stop_reason"`
				}
				var stopReasonAny any
				var stopReasonType string
				if json.Unmarshal(ev.Body, &srBody) == nil && len(srBody.StopReason) > 0 && string(srBody.StopReason) != "null" {
					_ = json.Unmarshal(srBody.StopReason, &stopReasonAny)
					var srObj struct {
						Type string `json:"type"`
					}
					if json.Unmarshal(srBody.StopReason, &srObj) == nil {
						stopReasonType = srObj.Type
					}
				}
				if tx.store != nil && tx.store.outbox != nil {
					if gid := loadGroup(); gid != "" {
						data := map[string]any{
							"type":   "session",
							"id":     tx.ref.SessionID,
							"status": "idle",
						}
						if stopReasonAny != nil {
							data["stop_reason"] = stopReasonAny
						}
						ids, err := tx.store.outbox.EnqueueWebhookEventsTx(ctx, tx.tx, gid, "session.status_idled", data, ev.CreatedAt)
						if err != nil {
							return err
						}
						tx.AddPostCommitOutboxIDs(ids...)

						if stopReasonType == "budget_reached" {
							res, err := tx.tx.ExecContext(ctx,
								`UPDATE session_metadata SET budget_webhook_armed = 0 WHERE session_id = ? AND budget_webhook_armed = 1`,
								tx.ref.SessionID,
							)
							if err != nil {
								return err
							}
							if n, _ := res.RowsAffected(); n > 0 {
								bids, err := tx.store.outbox.EnqueueWebhookEventsTx(ctx, tx.tx, gid, "session.budget_reached", data, ev.CreatedAt)
								if err != nil {
									return err
								}
								tx.AddPostCommitOutboxIDs(bids...)
							}
						}
					}
				}
			}
		}
		if ext != cur.ExternalStatus {
			v := ext
			patch.ExternalStatus = &v
			changed = true
		}
	}

	if !changed {
		return nil
	}
	return tx.SetHead(ctx, patch)
}

func stepHead(ctx context.Context, r eventReader, head contracts.ThreadHead, ev contracts.StoredEvent) (contracts.ThreadHead, error) {
	ref := contracts.ThreadRef{SessionID: ev.SessionID, ThreadID: ev.ThreadID}
	next := head

	switch {
	case ev.Type == "session.status_running":
		next.Status = contracts.ThreadStatusRunning
		next.WakeAt = nil
	case ev.Type == "session.status_yielded":
		next.Status = contracts.ThreadStatusYielded
		var b struct {
			WakeAt *int64 `json:"wake_at"`
		}
		_ = json.Unmarshal(ev.Body, &b)
		next.WakeAt = b.WakeAt
		if rearmsForChildren(ev) {
			if err := keepWokenForChildren(ctx, r, ref, &next, everyChildEnd); err != nil {
				return head, err
			}
		}
	case IsClosureEvent(ev) || ev.Type == "session.thread_status_terminated":
		next.Status = contracts.ThreadStatusIdle
		next.WakeAt = nil
		if IsClosureEvent(ev) {
			left, err := leftInput(ctx, r, ref, ev, next.SettledSeq)
			if err != nil {
				return head, err
			}
			if left {
				next.WakeAt = &ev.CreatedAt
			}
			if rearmsForChildren(ev) {
				if err := keepWokenForChildren(ctx, r, ref, &next, everyChildEnd); err != nil {
					return head, err
				}
			}
		}
	}

	if IsClosureEvent(ev) || ev.Type == "agent.thread_context_compacted" {
		settled, err := settledAt(ctx, r, ref, next.SettledSeq)
		if err != nil {
			return head, err
		}
		if settled {
			next.SettledSeq = ev.Seq
			next.SandboxPending = 0
		}
	}

	if IsToolUseType(ev.Type) {
		b := parseToolUseBody(ev.Body)
		if releasedOnUse(b) {
			res, err := r.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolResult(b.ToolUseID))
			if err != nil {
				return head, err
			}
			if res == nil {
				next.SandboxPending++
			}
		}
	} else if ev.Type == "user.tool_confirmation" {
		var cb struct {
			Result    string `json:"result"`
			ToolUseID string `json:"tool_use_id"`
		}
		_ = json.Unmarshal(ev.Body, &cb)
		if cb.Result == "allow" && cb.ToolUseID != "" {
			use, err := r.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolUse(cb.ToolUseID))
			if err != nil {
				return head, err
			}
			if use != nil && use.ThreadID == ref.ThreadID && use.Seq > next.SettledSeq {
				ub := parseToolUseBody(use.Body)
				if ub.Dispatch != nil && ub.EvaluatedPermission == "ask" {
					res, err := r.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolResult(cb.ToolUseID))
					if err != nil {
						return head, err
					}
					if res == nil {
						next.SandboxPending++
					}
				}
			}
		}
	}

	if strings.HasPrefix(ev.DedupeKey, "res:") {
		id := strings.TrimPrefix(ev.DedupeKey, "res:")
		rel, err := wasReleased(ctx, r, ref, id, next.SettledSeq, ev.Seq)
		if err != nil {
			return head, err
		}
		if rel && next.SandboxPending > 0 {
			next.SandboxPending--
		}
	}

	if wakes(next.Status, ev, next.SandboxPending) {
		at := ev.CreatedAt
		if next.WakeAt == nil || at < *next.WakeAt {
			next.WakeAt = &at
		}
	}
	return next, nil
}

// leftInput reports whether the turn that closure closes left a message, a user's or another
// thread's, without an answer, so that the thread runs again for it. One such message arrived
// while the turn ran, after the previous closure, and nothing took it: it came after the engine
// last looked, and is woken for as a message posted just after the close is. The other is older,
// when the turn took an input: an engine that takes one message a turn answers the ones that came
// during a turn one after another. A turn that took nothing does not run again for an older
// message, so an engine that never takes one is not run forever. A turn that waits for a tool
// confirmation has not ended: it takes new input once the confirmation comes, and the turn it
// resumes closes for it.
//
// A notice, such as that the sandbox was restarted, rides along with the next turn and does not
// start one of its own. settled is the thread's settled seq before the closure: no input before it
// is left untaken.
func leftInput(ctx context.Context, r eventReader, ref contracts.ThreadRef, closure contracts.StoredEvent, settled int64) (bool, error) {
	if WaitsForCaller(closure) {
		return false, nil
	}
	var previous int64
	for before, lim := closure.Seq, 16; previous == 0; {
		idles, err := r.Read(ctx, ref, contracts.EventQuery{Types: []string{"session.status_idle"}, BeforeSeq: before, Order: "desc", Limit: &lim})
		if err != nil {
			return false, err
		}
		for _, ev := range idles {
			if EndsTurn(ev) {
				previous = ev.Seq
				break
			}
		}
		if len(idles) < lim {
			break
		}
		before = idles[len(idles)-1].Seq
	}
	rows, err := r.Read(ctx, ref, contracts.EventQuery{Types: InputEventTypes, AfterSeq: min(settled, previous), BeforeSeq: closure.Seq})
	if err != nil {
		return false, err
	}
	taken, took := map[string]bool{}, false
	for _, row := range rows {
		var use struct {
			Record       contracts.RawJSON `json:"record"`
			InputEventID string            `json:"input_event_id"`
		}
		if json.Unmarshal(row.Body, &use) == nil && len(use.Record) > 0 && string(use.Record) != "null" && use.InputEventID != "" {
			taken[use.InputEventID] = true
			took = took || row.Seq > previous
		}
	}
	older := false
	for _, row := range rows {
		if (row.Type != "user.message" && row.Type != "agent.thread_message_received") || !IsRawInput(row) || taken[EventIDOf(row.Seq)] {
			continue
		}
		if row.Seq > previous {
			return true, nil
		}
		older = true
	}
	return older && took, nil
}

func settledAt(ctx context.Context, r eventReader, ref contracts.ThreadRef, settledSeq int64) (bool, error) {
	unconsumed, err := UnconsumedInputsAfter(ctx, r, ref, settledSeq, nil)
	if err != nil || len(unconsumed) > 0 {
		return false, err
	}
	pending, err := hasPendingToolCallsFast(ctx, r, ref)
	if err != nil {
		return false, err
	}
	return !pending, nil
}

func hasPendingToolCallsFast(ctx context.Context, r eventReader, ref contracts.ThreadRef) (bool, error) {
	head, err := r.Head(ctx, ref)
	if err != nil || head == nil || head.ContextSeq == 0 {
		return false, err
	}
	if head.ContextSeq > head.BaseSeq {
		lim := 32
		rows, err := r.Read(ctx, ref, contracts.EventQuery{
			Types:     ContextRecordTypes,
			AfterSeq:  head.BaseSeq,
			BeforeSeq: head.ContextSeq + 1,
			Order:     "desc",
			Limit:     &lim,
		})
		if err != nil {
			return false, err
		}
		settled := make(map[string]struct{})
		for _, row := range rows {
			var body struct {
				Record contracts.RawJSON `json:"record"`
			}
			if err := json.Unmarshal(row.Body, &body); err != nil || len(body.Record) == 0 || string(body.Record) == "null" {
				continue
			}
			var rec struct {
				Message struct {
					Role       string            `json:"role"`
					ToolCallID string            `json:"toolCallId"`
					Content    contracts.RawJSON `json:"content"`
				} `json:"message"`
			}
			if err := json.Unmarshal(body.Record, &rec); err != nil || rec.Message.Role == "" {
				continue
			}
			if rec.Message.Role == "toolResult" && rec.Message.ToolCallID != "" {
				settled[rec.Message.ToolCallID] = struct{}{}
				continue
			}
			if rec.Message.Role != "assistant" {
				return false, nil
			}
			var parts []struct {
				Type      string            `json:"type"`
				ID        string            `json:"id"`
				Name      string            `json:"name"`
				Arguments contracts.RawJSON `json:"arguments"`
			}
			if err := json.Unmarshal(rec.Message.Content, &parts); err != nil {
				return false, nil
			}
			for _, p := range parts {
				if p.Type == "toolCall" && p.ID != "" {
					if _, ok := settled[p.ID]; !ok {
						return true, nil
					}
				}
			}
			return false, nil
		}
		if head.BaseSeq == 0 && len(rows) < lim {
			return false, nil
		}
	}
	ch, err := ReadContext(ctx, r, ref)
	if err != nil {
		return false, err
	}
	recs := make([]contracts.RawJSON, len(ch.Records))
	for i := range ch.Records {
		recs[i] = ch.Records[i].Record
	}
	return len(PendingToolCalls(recs)) > 0, nil
}

func wasReleased(ctx context.Context, r eventReader, ref contracts.ThreadRef, toolUseID string, settledSeq, beforeSeq int64) (bool, error) {
	use, err := r.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolUse(toolUseID))
	if err != nil || use == nil || use.ThreadID != ref.ThreadID || use.Seq > beforeSeq || use.Seq <= settledSeq {
		return false, err
	}
	b := parseToolUseBody(use.Body)
	if releasedOnUse(b) {
		return true, nil
	}
	if b.Dispatch == nil || b.EvaluatedPermission != "ask" {
		return false, nil
	}
	conf, err := r.ByDedupe(ctx, ref.SessionID, contracts.DedupeConfirmation(ref.ThreadID, toolUseID))
	if err != nil || conf == nil {
		return false, err
	}
	var cb struct {
		Result string `json:"result"`
	}
	_ = json.Unmarshal(conf.Body, &cb)
	return cb.Result == "allow" && conf.Seq < beforeSeq, nil
}

func wakes(status contracts.ThreadStatus, ev contracts.StoredEvent, afterPending int) bool {
	if status == contracts.ThreadStatusIdle {
		return isClientWakeEvent(ev)
	}
	if status == contracts.ThreadStatusYielded {
		if ev.Type == "user.interrupt" {
			return true
		}
		if afterPending == 0 {
			if strings.HasPrefix(ev.DedupeKey, "res:") || ev.Type == "span.outcome_evaluation_end" {
				return true
			}
			if ev.Type == "agent.thread_message_received" {
				var b struct {
					Record contracts.RawJSON `json:"record"`
				}
				_ = json.Unmarshal(ev.Body, &b)
				return len(b.Record) == 0 || string(b.Record) == "null"
			}
		}
	}
	return false
}

// RebuildHead independently replays the thread log to compute hot state columns (head.js:191).
func RebuildHead(ctx context.Context, r eventReader, ref contracts.ThreadRef) (contracts.ThreadHead, error) {
	events, err := r.Read(ctx, ref, contracts.EventQuery{})
	if err != nil {
		return contracts.ThreadHead{}, err
	}
	if len(events) == 0 {
		return contracts.ThreadHead{
			SessionID: ref.SessionID,
			ThreadID:  ref.ThreadID,
			Status:    contracts.ThreadStatusIdle,
		}, nil
	}
	var settledPoints []int64
	for _, ev := range events {
		if !IsClosureEvent(ev) && ev.Type != "agent.thread_context_compacted" {
			continue
		}
		until := ev.Seq + 1
		unconsumed, err := UnconsumedInputsAfter(ctx, r, ref, 0, &until)
		if err != nil {
			return contracts.ThreadHead{}, err
		}
		if len(unconsumed) > 0 {
			continue
		}
		beforeRecs, err := ContextBefore(ctx, r, ref, until)
		if err != nil {
			return contracts.ThreadHead{}, err
		}
		rawRecs := make([]contracts.RawJSON, len(beforeRecs))
		for i := range beforeRecs {
			rawRecs[i] = beforeRecs[i].Record
		}
		if len(PendingToolCalls(rawRecs)) == 0 {
			settledPoints = append(settledPoints, ev.Seq)
		}
	}
	settledBy := func(seq int64) int64 {
		var out int64
		for _, pt := range settledPoints {
			if pt <= seq {
				out = pt
			}
		}
		return out
	}

	allowed := make(map[string]int64)
	results := make(map[string]int64)
	for _, ev := range events {
		if ev.Type == "user.tool_confirmation" {
			var cb struct {
				Result    string `json:"result"`
				ToolUseID string `json:"tool_use_id"`
			}
			_ = json.Unmarshal(ev.Body, &cb)
			if cb.Result == "allow" && cb.ToolUseID != "" {
				allowed[cb.ToolUseID] = ev.Seq
			}
		}
		if strings.HasPrefix(ev.DedupeKey, "res:") {
			id := strings.TrimPrefix(ev.DedupeKey, "res:")
			if _, ok := results[id]; !ok {
				results[id] = ev.Seq
			}
		}
	}

	pendingAt := func(seq int64) int {
		settled := settledBy(seq)
		cnt := 0
		for _, use := range events {
			if use.Seq > seq || use.Seq <= settled || !IsToolUseType(use.Type) {
				continue
			}
			b := parseToolUseBody(use.Body)
			var at int64
			hasAt := false
			if releasedOnUse(b) {
				at = use.Seq
				hasAt = true
			} else if b.Dispatch != nil && b.EvaluatedPermission == "ask" {
				at, hasAt = allowed[b.ToolUseID]
			}
			if !hasAt || at > seq {
				continue
			}
			resSeq, hasRes := results[b.ToolUseID]
			if !hasRes || (resSeq > seq && resSeq > at) {
				cnt++
			}
		}
		return cnt
	}

	statusIdx := -1
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if ev.Type == "session.status_running" || ev.Type == "session.status_yielded" || ev.Type == "session.thread_status_terminated" || IsClosureEvent(ev) {
			statusIdx = i
			break
		}
	}
	status := contracts.ThreadStatusIdle
	var wakeAt *int64
	if statusIdx >= 0 {
		last := events[statusIdx]
		switch last.Type {
		case "session.status_running":
			status = contracts.ThreadStatusRunning
		case "session.status_yielded":
			status = contracts.ThreadStatusYielded
			var b struct {
				WakeAt *int64 `json:"wake_at"`
			}
			_ = json.Unmarshal(last.Body, &b)
			wakeAt = b.WakeAt
		}
		if IsClosureEvent(last) {
			left, err := leftInput(ctx, r, ref, last, settledBy(last.Seq-1))
			if err != nil {
				return contracts.ThreadHead{}, err
			}
			if left {
				wakeAt = &last.CreatedAt
			}
		}
	}
	for _, ev := range events[statusIdx+1:] {
		if wakes(status, ev, pendingAt(ev.Seq)) {
			at := ev.CreatedAt
			if wakeAt == nil || at < *wakeAt {
				v := at
				wakeAt = &v
			}
		}
	}
	if statusIdx >= 0 && (status == contracts.ThreadStatusYielded || IsClosureEvent(events[statusIdx])) {
		h := contracts.ThreadHead{WakeAt: wakeAt}
		if err := keepWokenForChildren(ctx, r, ref, &h, childWakeFloor(events[statusIdx])); err != nil {
			return contracts.ThreadHead{}, err
		}
		wakeAt = h.WakeAt
	}
	lastEv := events[len(events)-1]
	lastSeq := lastEv.Seq
	var contextSeq, baseSeq int64
	for _, ev := range events {
		if slices.Contains(ContextBaseTypes, ev.Type) {
			baseSeq = ev.Seq
			contextSeq = ev.Seq
		} else if slices.Contains(ContextRecordTypes, ev.Type) {
			var rb struct {
				Record contracts.RawJSON `json:"record"`
			}
			if json.Unmarshal(ev.Body, &rb) == nil && len(rb.Record) > 0 && string(rb.Record) != "null" {
				contextSeq = ev.Seq
			}
		}
	}
	return contracts.ThreadHead{
		SessionID:      ref.SessionID,
		ThreadID:       ref.ThreadID,
		LastSeq:        lastSeq,
		LastCreatedAt:  lastEv.CreatedAt,
		ContextSeq:     contextSeq,
		BaseSeq:        baseSeq,
		SettledSeq:     settledBy(lastSeq),
		Status:         status,
		WakeAt:         wakeAt,
		SandboxPending: pendingAt(lastSeq),
	}, nil
}

func int64PtrEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func ToolCallIDFromBody(body contracts.RawJSON) string {
	return extractToolUseID(body)
}

func isGraderThreadID(threadID string) bool {
	return contracts.IsGraderThreadID(threadID)
}

// HashCanonicalSHA256 hashes arbitrary bytes to lowercase hex.
func HashCanonicalSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func copyStringSet(in map[string]struct{}) map[string]struct{} {
	if len(in) == 0 {
		return maps.Clone(DefaultIdempotentSandboxTools)
	}
	return maps.Clone(in)
}
