package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// A child thread is a thread of a session that another thread of it started: its
// session.thread_created record (thr:<thread>) names the parent. A child's turn ends at a closing
// session.status_idle that is not requires_action, or at its archiving while a turn is open. Each
// end is a completion its parent records once, with an event keyed tdone:<child>:<end event id>.
// While a completion is unrecorded, the parent is claimable: a child's end wakes an idle or yielded
// parent, and a parent that closes or yields with one unrecorded stays woken. Nothing is written to
// the parent for it; the parent's own run reads the completions and records them.

// ThreadLimitError is returned when a session already has contracts.MaxChildThreads child threads.
type ThreadLimitError struct {
	Ref   contracts.ThreadRef
	Limit int
}

func (e *ThreadLimitError) Error() string {
	return fmt.Sprintf("Session %s already has %d child threads, the most a session may have.", e.Ref.SessionID, e.Limit)
}

// ChildCompletion is one end of a child thread's turn, as its parent reads it.
type ChildCompletion struct {
	ThreadID string `json:"thread_id"`
	// EventID is the id of the event that ended the turn on the child (sevt_<seq>).
	EventID    string          `json:"event_id"`
	Seq        int64           `json:"seq"`
	EndedAt    int64           `json:"ended_at"`
	StopReason json.RawMessage `json:"stop_reason,omitempty"`
	// TaskID is the task_id of the first input of the turn, when it carries one.
	TaskID string `json:"task_id,omitempty"`
	// ToolUseID, AgentName, Description and Foreground come from the child's
	// session.thread_created record.
	ToolUseID   string `json:"tool_use_id,omitempty"`
	AgentName   string `json:"agent_name,omitempty"`
	Description string `json:"description,omitempty"`
	Foreground  bool   `json:"foreground"`
	// DedupeKey is the key the parent records this completion under; Recorded says it has.
	DedupeKey string `json:"dedupe_key"`
	Recorded  bool   `json:"recorded"`
}

type childThreadRecord struct {
	ParentThreadID string `json:"parent_thread_id"`
	ToolUseID      string `json:"tool_use_id"`
	AgentName      string `json:"agent_name"`
	Description    string `json:"description"`
	Foreground     bool   `json:"foreground"`
}

// parentOf gives the parent of a child thread from its session.thread_created record, or false
// when the thread is not a child.
func parentOf(ctx context.Context, r contracts.EventReader, ref contracts.ThreadRef) (contracts.ThreadRef, childThreadRecord, bool, error) {
	if ref.ThreadID == contracts.MainThreadID || contracts.IsGraderThreadID(ref.ThreadID) {
		return contracts.ThreadRef{}, childThreadRecord{}, false, nil
	}
	created, err := r.ByDedupe(ctx, ref.SessionID, contracts.DedupeThreadCreated(ref.ThreadID))
	if err != nil || created == nil {
		return contracts.ThreadRef{}, childThreadRecord{}, false, err
	}
	var rec childThreadRecord
	_ = json.Unmarshal(created.Body, &rec)
	parent := rec.ParentThreadID
	if parent == "" {
		parent = contracts.MainThreadID
	}
	return contracts.ThreadRef{SessionID: ref.SessionID, ThreadID: parent}, rec, true, nil
}

// ChildCompletions gives every end of a turn of the child threads of parent, in the order of the
// children's ids and then of the ends, each saying whether the parent has recorded it.
func ChildCompletions(ctx context.Context, r contracts.EventReader, parent contracts.ThreadRef) ([]ChildCompletion, error) {
	tids, err := r.ThreadIDs(ctx, parent.SessionID)
	if err != nil {
		return nil, err
	}
	slices.Sort(tids)
	out := []ChildCompletion{}
	for _, tid := range tids {
		child := contracts.ThreadRef{SessionID: parent.SessionID, ThreadID: tid}
		p, rec, ok, err := parentOf(ctx, r, child)
		if err != nil {
			return nil, err
		}
		if !ok || p.ThreadID != parent.ThreadID || tid == parent.ThreadID {
			continue
		}
		evs, err := r.Read(ctx, child, contracts.EventQuery{Types: []string{
			"session.status_running", "session.status_idle", "session.thread_status_terminated", "agent.thread_message_received",
		}})
		if err != nil {
			return nil, err
		}
		for _, end := range turnEnds(evs) {
			c := ChildCompletion{
				ThreadID:    tid,
				EventID:     EventIDOf(end.ev.Seq),
				Seq:         end.ev.Seq,
				EndedAt:     end.ev.CreatedAt,
				StopReason:  end.stopReason,
				TaskID:      end.taskID,
				ToolUseID:   rec.ToolUseID,
				AgentName:   rec.AgentName,
				Description: rec.Description,
				Foreground:  rec.Foreground,
				DedupeKey:   contracts.DedupeThreadDone(tid, EventIDOf(end.ev.Seq)),
			}
			done, err := r.ByDedupe(ctx, parent.SessionID, c.DedupeKey)
			if err != nil {
				return nil, err
			}
			c.Recorded = done != nil
			out = append(out, c)
		}
	}
	return out, nil
}

type turnEnd struct {
	ev         contracts.StoredEvent
	stopReason json.RawMessage
	taskID     string
}

// turnEnds reads the ends of a thread's turns from its status and input events, in order. A turn
// is open from a status_running, a requires_action pause or an untaken input until a closing idle,
// or until the thread is archived. A closing idle with no open turn (a driver re-asserting the
// idle of a turn already closed) ends nothing.
func turnEnds(evs []contracts.StoredEvent) []turnEnd {
	var out []turnEnd
	open := false
	taskID := ""
	for _, ev := range evs {
		switch {
		case ev.Type == "agent.thread_message_received":
			if !IsRawInput(ev) {
				continue
			}
			open = true
			if taskID == "" {
				var b struct {
					TaskID string `json:"task_id"`
				}
				_ = json.Unmarshal(ev.Body, &b)
				taskID = b.TaskID
			}
		case ev.Type == "session.status_running":
			open = true
		case IsClosureEvent(ev):
			var b struct {
				StopReason json.RawMessage `json:"stop_reason"`
			}
			_ = json.Unmarshal(ev.Body, &b)
			var sr struct {
				Type string `json:"type"`
			}
			_ = json.Unmarshal(b.StopReason, &sr)
			if sr.Type == "requires_action" {
				open = true
				continue
			}
			if open {
				out = append(out, turnEnd{ev: ev, stopReason: b.StopReason, taskID: taskID})
			}
			open, taskID = false, ""
		case ev.Type == "session.thread_status_terminated":
			if open {
				out = append(out, turnEnd{ev: ev, stopReason: json.RawMessage(`{"type":"archived"}`), taskID: taskID})
			}
			open, taskID = false, ""
		}
	}
	return out
}

// earliestUnrecordedChildEnd gives when the earliest completion of a child of ref that ref has
// not recorded, and that ended at or after floor, ended; nil when there is none.
func earliestUnrecordedChildEnd(ctx context.Context, r eventReader, ref contracts.ThreadRef, floor int64) (*int64, error) {
	if contracts.IsGraderThreadID(ref.ThreadID) {
		return nil, nil
	}
	if _, _, isChild, err := parentOf(ctx, r, ref); err != nil || isChild {
		return nil, err
	}
	all, err := ChildCompletions(ctx, r, ref)
	if err != nil {
		return nil, err
	}
	var at *int64
	for _, c := range all {
		if !c.Recorded && c.EndedAt >= floor && (at == nil || c.EndedAt < *at) {
			v := c.EndedAt
			at = &v
		}
	}
	return at, nil
}

// rearmsForChildren reports whether a closing idle or yield keeps its thread woken for every
// unrecorded child completion. A closure the store writes to stop a thread that cannot run
// (retries exhausted, budget reached) does not, or the thread would be claimed only to be stopped
// again: after it, only a child's later end wakes the thread, once.
func rearmsForChildren(ev contracts.StoredEvent) bool {
	if !IsClosureEvent(ev) {
		return ev.Type == "session.status_yielded"
	}
	var b struct {
		StopReason struct {
			Type string `json:"type"`
		} `json:"stop_reason"`
	}
	_ = json.Unmarshal(ev.Body, &b)
	return b.StopReason.Type != "retries_exhausted" && b.StopReason.Type != "budget_reached"
}

// childWakeFloor gives the time from which an unrecorded child completion wakes a thread whose
// last status event is last: all of them after a closure or yield that re-arms, only the later
// ones after one that does not.
func childWakeFloor(last contracts.StoredEvent) int64 {
	if rearmsForChildren(last) {
		return 0
	}
	return last.CreatedAt
}

// keepWokenForChildren lowers head's wake to the earliest unrecorded child completion from floor.
func keepWokenForChildren(ctx context.Context, r eventReader, ref contracts.ThreadRef, head *contracts.ThreadHead, floor int64) error {
	at, err := earliestUnrecordedChildEnd(ctx, r, ref, floor)
	if err != nil || at == nil {
		return err
	}
	if head.WakeAt == nil || *at < *head.WakeAt {
		head.WakeAt = at
	}
	return nil
}

var statusEventTypes = []string{"session.status_running", "session.status_yielded", "session.status_idle", "session.thread_status_terminated"}

// wakeParentOnChildEndTx makes the parent of the child tx writes claimable when the batch just
// appended may have ended a turn the parent has not recorded. A running parent is left alone: its
// own closing idle or yield keeps it woken (stepHead). The parent's row is locked after the
// child's, which is the canonical order; every path that closes a child locks main before any
// run_leases row.
func wakeParentOnChildEndTx(ctx context.Context, tx *EventTx, appended []contracts.StoredEvent) error {
	ends := false
	for _, ev := range appended {
		if IsClosureEvent(ev) || ev.Type == "session.thread_status_terminated" {
			ends = true
			break
		}
	}
	if !ends {
		return nil
	}
	parentRef, _, ok, err := parentOf(ctx, tx, tx.Ref())
	if err != nil || !ok {
		return err
	}
	ptx, err := tx.Lock(parentRef)
	if err != nil {
		return err
	}
	head := ptx.Current()
	if head.ArchivedAt != nil || head.DeletedAt != nil || head.Status == contracts.ThreadStatusRunning {
		return nil
	}
	lim := 1
	last, err := tx.Read(ctx, parentRef, contracts.EventQuery{Types: statusEventTypes, Order: "desc", Limit: &lim})
	if err != nil {
		return err
	}
	floor := int64(0)
	if len(last) == 1 {
		floor = childWakeFloor(last[0])
	}
	next := head
	if err := keepWokenForChildren(ctx, tx, parentRef, &next, floor); err != nil {
		return err
	}
	if int64PtrEqual(next.WakeAt, head.WakeAt) {
		return nil
	}
	return ptx.SetHead(ctx, HeadPatch{WakeAtSet: true, WakeAt: next.WakeAt})
}

// StartChildThreadFenced starts a child of scopeRef in one transaction fenced on scopeRef's lease:
// the child's sessions and run_leases rows, its session.thread_created record (thr:<thread>, the
// created body with session_thread_id and parent_thread_id set), its first input, and, when given,
// the request event of the call that starts it on scopeRef (skipped when its key exists). A repeat
// for a thread that exists writes nothing and returns false. A session has at most
// contracts.MaxChildThreads children; one more is refused with ThreadLimitError.
func (l *MySQLSessionLog) StartChildThreadFenced(ctx context.Context, scopeRef contracts.ThreadRef, ownership contracts.Ownership, childID string, created contracts.RawJSON, input contracts.NewEvent, request *contracts.NewEvent) (bool, error) {
	if childID == "" || strings.TrimSpace(childID) != childID || childID == contracts.MainThreadID || contracts.IsGraderThreadID(childID) || len(childID) > 96 {
		return false, &InvalidInputError{Message: "a child thread needs an id of at most 96 characters other than main"}
	}
	if childID == scopeRef.ThreadID {
		return false, &InvalidInputError{Message: "a thread cannot start itself"}
	}
	if !slices.Contains(InputEventTypes, input.Type) || input.DedupeKey == "" || input.Affects != "" {
		return false, &InvalidInputError{Message: "a child thread's first input must be an input event with a dedupe key"}
	}
	var body map[string]any
	if err := json.Unmarshal(created, &body); err != nil || body == nil {
		return false, &InvalidInputError{Message: "the thread's created record must be a JSON object"}
	}
	body["session_thread_id"] = childID
	body["parent_thread_id"] = scopeRef.ThreadID
	createdBody, err := marshalJSONNoEscape(body)
	if err != nil {
		return false, err
	}
	childRef := contracts.ThreadRef{SessionID: scopeRef.SessionID, ThreadID: childID}

	started := false
	var rings []contracts.Ring
	err = l.events.WithLockedTx(ctx, func(tx *sql.Tx, lockThread func(contracts.ThreadRef) (*EventTx, error)) error {
		// sessions rows in lock order: the child's sorts before the scope's (main).
		if contracts.CompareThreadLockOrder(childID, scopeRef.ThreadID) > 0 {
			return &InvalidInputError{Message: "a child thread's id must sort before its parent's"}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO sessions (session_id, thread_id) VALUES (?, ?) ON DUPLICATE KEY UPDATE session_id = session_id`,
			childRef.SessionID, childRef.ThreadID,
		); err != nil {
			return err
		}
		childTx, err := lockThread(childRef)
		if err != nil {
			return err
		}
		stx, err := lockThread(scopeRef)
		if err != nil {
			return err
		}
		if _, _, isChild, err := parentOf(ctx, stx, scopeRef); err != nil {
			return err
		} else if isChild {
			return &InvalidInputError{Message: "a child thread cannot start threads"}
		}
		existing, err := childTx.ByDedupe(ctx, childRef.SessionID, contracts.DedupeThreadCreated(childID))
		if err != nil {
			return err
		}
		if existing == nil {
			var n int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM sessions WHERE session_id = ? AND thread_id != ? AND thread_id NOT LIKE 'ograd\_%'`,
				scopeRef.SessionID, contracts.MainThreadID,
			).Scan(&n); err != nil {
				return err
			}
			if n > contracts.MaxChildThreads {
				return &ThreadLimitError{Ref: scopeRef, Limit: contracts.MaxChildThreads}
			}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT IGNORE INTO run_leases (session_id, thread_id) VALUES (?, ?)`,
			childRef.SessionID, childRef.ThreadID,
		); err != nil {
			return err
		}
		ok, err := l.holdsTx(ctx, stx, scopeRef, ownership)
		if err != nil {
			return err
		}
		if !ok {
			return &OwnershipLostError{Ref: scopeRef}
		}
		if existing != nil {
			return nil
		}
		if request != nil && request.DedupeKey != "" {
			have, err := stx.ByDedupe(ctx, scopeRef.SessionID, request.DedupeKey)
			if err != nil {
				return err
			}
			if have == nil {
				out, err := AppendAndAdvanceTx(ctx, stx, []contracts.NewEvent{*request})
				if err != nil {
					return err
				}
				rings = append(rings, ringFromHead(stx.Current(), out))
			}
		}
		appended, err := AppendAndAdvanceTx(ctx, childTx, []contracts.NewEvent{
			{Type: "session.thread_created", DedupeKey: contracts.DedupeThreadCreated(childID), Body: contracts.RawJSON(createdBody)},
			input,
		})
		if err != nil {
			return err
		}
		rings = append(rings, ringFromHead(childTx.Current(), appended))
		mainTx, feed, err := writeThreadFeedTx(ctx, childTx, appended)
		if err != nil {
			return err
		}
		if mainTx != nil && len(feed) > 0 {
			rings = append(rings, ringFromHead(mainTx.Current(), feed))
		}
		started = true
		return nil
	})
	if err != nil {
		return false, err
	}
	if l.doorbell != nil {
		for _, rg := range rings {
			_ = l.doorbell.Notify(ctx, rg)
		}
	}
	return started, nil
}

// ThreadAgent gives the agent a child thread runs, from its session.thread_created record, or
// nil when the thread is not a child or its record names no agent (it runs the session's agent).
func ThreadAgent(ctx context.Context, r contracts.EventReader, ref contracts.ThreadRef) (contracts.RawJSON, error) {
	if ref.ThreadID == contracts.MainThreadID || contracts.IsGraderThreadID(ref.ThreadID) {
		return nil, nil
	}
	created, err := r.ByDedupe(ctx, ref.SessionID, contracts.DedupeThreadCreated(ref.ThreadID))
	if err != nil || created == nil {
		return nil, err
	}
	var b struct {
		Agent json.RawMessage `json:"agent"`
	}
	if json.Unmarshal(created.Body, &b) != nil || len(b.Agent) == 0 || b.Agent[0] != '{' {
		return nil, nil
	}
	return contracts.RawJSON(b.Agent), nil
}
