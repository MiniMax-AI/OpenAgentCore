package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// OwnershipVerifier checks inside an active write transaction whether ownership is still valid.
type OwnershipVerifier func(ctx context.Context, tx *EventTx, ref contracts.ThreadRef, ownership contracts.Ownership) (bool, error)

// SessionLogOptions configures SessionLog behavior on top of EventStore.
type SessionLogOptions struct {
	Doorbell                  contracts.Doorbell
	IdempotentToolsForSession func(ctx context.Context, sessionID string) map[string]struct{}
	Verifiers                 map[contracts.OwnershipKind]OwnershipVerifier
}

// MySQLSessionLog implements contracts.SessionLog with READ COMMITTED pessimistic row locking,
// dual-side active lease fencing, Doorbell post-commit notifications, and SettleThreadTerminal.
type MySQLSessionLog struct {
	events         *EventStore
	doorbell       contracts.Doorbell
	idempotentFn   func(ctx context.Context, sessionID string) map[string]struct{}
	verifiers      map[contracts.OwnershipKind]OwnershipVerifier
	onThreadFeedFn func(ctx context.Context, tx *EventTx, appended []contracts.StoredEvent) (*EventTx, error)
}

var _ contracts.SessionLog = (*MySQLSessionLog)(nil)

// NewSessionLog creates a contracts.SessionLog backed by EventStore.
// By default it registers VerifyThreadLease and VerifyWorkLease against DB lease tables.
func NewSessionLog(events *EventStore, opts ...SessionLogOptions) *MySQLSessionLog {
	var o SessionLogOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	bell := o.Doorbell
	if bell == nil {
		bell = NewLocalDoorbell()
	}
	verifiers := map[contracts.OwnershipKind]OwnershipVerifier{
		contracts.OwnershipThread: VerifyThreadLease,
		contracts.OwnershipWork:   VerifyWorkLease,
	}
	for k, fn := range o.Verifiers {
		if fn != nil {
			verifiers[k] = fn
		}
	}
	return &MySQLSessionLog{
		events:       events,
		doorbell:     bell,
		idempotentFn: o.IdempotentToolsForSession,
		verifiers:    verifiers,
	}
}

func (l *MySQLSessionLog) Events() contracts.EventReader { return l.events }
func (l *MySQLSessionLog) Doorbell() contracts.Doorbell  { return l.doorbell }
func (l *MySQLSessionLog) EventStore() *EventStore       { return l.events }

func (l *MySQLSessionLog) RegisterVerifier(kind contracts.OwnershipKind, fn OwnershipVerifier) {
	if l.verifiers == nil {
		l.verifiers = make(map[contracts.OwnershipKind]OwnershipVerifier)
	}
	l.verifiers[kind] = fn
}

// VerifyThreadLease checks in-tx that run_leases holds an active non-expired epoch
// and the session thread is neither archived nor deleted.
func VerifyThreadLease(ctx context.Context, tx *EventTx, ref contracts.ThreadRef, ownership contracts.Ownership) (bool, error) {
	if tx.Current().ArchivedAt != nil || tx.Current().DeletedAt != nil {
		return false, nil
	}
	nowMs, err := tx.Now(ctx)
	if err != nil {
		return false, err
	}
	var (
		epoch      int64
		leaseUntil sql.NullInt64
	)
	err = tx.SQLTx().QueryRowContext(ctx,
		`SELECT epoch, lease_until
		 FROM run_leases
		 WHERE session_id = ? AND thread_id = ? FOR UPDATE`,
		ref.SessionID, ref.ThreadID,
	).Scan(&epoch, &leaseUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !leaseUntil.Valid {
		return false, nil
	}
	return epoch == ownership.Generation && leaseUntil.Int64 > nowMs, nil
}

// VerifyWorkLease checks in-tx that work holds an active non-stopped, non-expired generation
// and the session is not deleted.
func VerifyWorkLease(ctx context.Context, tx *EventTx, ref contracts.ThreadRef, ownership contracts.Ownership) (bool, error) {
	if tx.Current().DeletedAt != nil {
		return false, nil
	}
	nowMs, err := tx.Now(ctx)
	if err != nil {
		return false, err
	}
	var (
		generation int64
		state      string
		leaseUntil sql.NullInt64
	)
	err = tx.SQLTx().QueryRowContext(ctx,
		`SELECT generation, state, lease_until
		 FROM work
		 WHERE session_id = ? FOR UPDATE`,
		ref.SessionID,
	).Scan(&generation, &state, &leaseUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !leaseUntil.Valid || state == string(contracts.WorkStateStopped) {
		return false, nil
	}
	return generation == ownership.Generation && leaseUntil.Int64 > nowMs, nil
}

func (l *MySQLSessionLog) holdsTx(ctx context.Context, tx *EventTx, ref contracts.ThreadRef, ownership contracts.Ownership) (bool, error) {
	fn, ok := l.verifiers[ownership.Kind]
	if !ok || fn == nil {
		return false, fmt.Errorf("no verifier registered for %s ownership", ownership.Kind)
	}
	return fn(ctx, tx, ref, ownership)
}

func (l *MySQLSessionLog) guardTx(ctx context.Context, tx *EventTx, ref contracts.ThreadRef, ownership *contracts.Ownership) error {
	if ownership == nil {
		return nil
	}
	leaseRef := ref
	if contracts.IsGraderThreadID(ref.ThreadID) {
		leaseRef = contracts.ThreadRef{SessionID: ref.SessionID, ThreadID: contracts.MainThreadID}
	}
	ok, err := l.holdsTx(ctx, tx, leaseRef, *ownership)
	if err != nil {
		return err
	}
	if !ok {
		return &OwnershipLostError{Ref: ref}
	}
	return nil
}

// CreateThreadFenced atomically verifies scopeRef's active lease inside WithLockedTx before creating targetRef.
func (l *MySQLSessionLog) CreateThreadFenced(ctx context.Context, scopeRef contracts.ThreadRef, ownership contracts.Ownership, targetRef contracts.ThreadRef) error {
	if targetRef.SessionID == "" || targetRef.ThreadID == "" ||
		strings.TrimSpace(targetRef.SessionID) != targetRef.SessionID || strings.TrimSpace(targetRef.ThreadID) != targetRef.ThreadID {
		return &InvalidInputError{Message: "sessionId and threadId must be non-empty without leading or trailing whitespace"}
	}
	return l.events.WithLockedTx(ctx, func(tx *sql.Tx, lockThread func(contracts.ThreadRef) (*EventTx, error)) error {
		orderCmp := 0
		if targetRef != scopeRef {
			orderCmp = contracts.CompareThreadLockOrder(targetRef.ThreadID, scopeRef.ThreadID)
		}
		ensureTargetSession := func() error {
			if targetRef == scopeRef {
				return nil
			}
			_, err := tx.ExecContext(ctx,
				`INSERT INTO sessions (session_id, thread_id) VALUES (?, ?)
				 ON DUPLICATE KEY UPDATE session_id = session_id`,
				targetRef.SessionID, targetRef.ThreadID,
			)
			return err
		}
		ensureTargetLease := func() error {
			if targetRef == scopeRef || contracts.IsGraderThreadID(targetRef.ThreadID) {
				return nil
			}
			_, err := tx.ExecContext(ctx,
				`INSERT INTO run_leases (session_id, thread_id) VALUES (?, ?)
				 ON DUPLICATE KEY UPDATE session_id = session_id`,
				targetRef.SessionID, targetRef.ThreadID,
			)
			return err
		}

		// LockRankSessions (non-main ASC before main) then LockRankRunLeases (non-main ASC before main).
		if orderCmp < 0 {
			if err := ensureTargetSession(); err != nil {
				return err
			}
		}
		stx, err := lockThread(scopeRef)
		if err != nil {
			return err
		}
		if orderCmp > 0 {
			if err := ensureTargetSession(); err != nil {
				return err
			}
		}
		if orderCmp < 0 {
			if err := ensureTargetLease(); err != nil {
				return err
			}
		}
		ok, err := l.holdsTx(ctx, stx, scopeRef, ownership)
		if err != nil {
			return err
		}
		if !ok {
			return &OwnershipLostError{Ref: scopeRef}
		}
		if orderCmp > 0 {
			if err := ensureTargetLease(); err != nil {
				return err
			}
		}
		return nil
	})
}

// PostEventFenced appends an event onto targetRef while fencing scopeRef's active lease in the same transaction.
func (l *MySQLSessionLog) PostEventFenced(ctx context.Context, scopeRef contracts.ThreadRef, ownership contracts.Ownership, targetRef contracts.ThreadRef, event contracts.NewEvent) (*contracts.StoredEvent, error) {
	var out *contracts.StoredEvent
	err := l.write(ctx, targetRef, func(tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		ok, err := l.holdsTx(ctx, tx, scopeRef, ownership)
		if err != nil {
			return err
		}
		if !ok {
			return &OwnershipLostError{Ref: scopeRef}
		}
		if event.DedupeKey != "" {
			existing, err := tx.ByDedupe(ctx, targetRef.SessionID, event.DedupeKey)
			if err != nil {
				return err
			}
			if existing != nil {
				out = existing
				return nil
			}
		}
		if event.Affects != "" {
			if err := validateBatchContextRecords([]contracts.NewEvent{event}); err != nil {
				return err
			}
		}
		res, err := appendHead([]contracts.NewEvent{event})
		if err != nil {
			return err
		}
		ev := res[0]
		out = &ev
		return nil
	})
	return out, err
}

func (l *MySQLSessionLog) CreateThread(ctx context.Context, ref contracts.ThreadRef) error {
	return l.events.CreateThread(ctx, ref)
}

func (l *MySQLSessionLog) Read(ctx context.Context, ref contracts.ThreadRef, q contracts.EventQuery) ([]contracts.StoredEvent, error) {
	return l.events.Read(ctx, ref, q)
}

func (l *MySQLSessionLog) Holds(ctx context.Context, ref contracts.ThreadRef, ownership contracts.Ownership) (bool, error) {
	var held bool
	err := l.events.Write(ctx, ref, func(tx *EventTx) error {
		var err error
		held, err = l.holdsTx(ctx, tx, ref, ownership)
		return err
	})
	return held, err
}


// AppendAndAdvanceTx appends events inside etx and advances the thread head row in the same transaction.
func AppendAndAdvanceTx(ctx context.Context, etx *EventTx, batch []contracts.NewEvent) ([]contracts.StoredEvent, error) {
	out, err := etx.Append(ctx, batch)
	if err != nil {
		return nil, err
	}
	if err := AdvanceHead(ctx, etx, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (l *MySQLSessionLog) write(ctx context.Context, ref contracts.ThreadRef, fn func(tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error) error {
	var (
		appended     []contracts.StoredEvent
		after        contracts.ThreadHead
		feedAppended []contracts.StoredEvent
		feedAfter    contracts.ThreadHead
		hasFeed      bool
	)
	runOnce := func() error {
		appended = nil
		feedAppended = nil
		hasFeed = false
		return l.events.Write(ctx, ref, func(tx *EventTx) error {
			// Pre-lock 'main' before any run_leases/work ownership guard when operating on a child thread
			// so canonical order sessions(non-main ASC, main) -> run_leases -> work is preserved.
			if ref.ThreadID != contracts.MainThreadID {
				if _, err := tx.Lock(contracts.ThreadRef{SessionID: ref.SessionID, ThreadID: contracts.MainThreadID}); err != nil {
					var tnf *ThreadNotFoundError
					if !errors.As(err, &tnf) {
						return err
					}
				}
			}
			appendHead := func(batch []contracts.NewEvent) ([]contracts.StoredEvent, error) {
				out, err := AppendAndAdvanceTx(ctx, tx, batch)
				if err != nil {
					return nil, err
				}
				appended = append(appended, out...)
				after = tx.Current()
				return out, nil
			}
			if err := fn(tx, appendHead); err != nil {
				return err
			}
			if len(appended) > 0 {
				var mainTx *EventTx
				var err error
				if l.onThreadFeedFn != nil {
					mainTx, err = l.onThreadFeedFn(ctx, tx, appended)
				} else {
					mainTx, feedAppended, err = writeThreadFeedTx(ctx, tx, appended)
				}
				if err != nil {
					return err
				}
				if mainTx != nil && len(feedAppended) > 0 {
					hasFeed = true
					feedAfter = mainTx.Current()
				}
			}
			return nil
		})
	}

	err := runOnce()
	var dupErr *DuplicateEventError
	if errors.As(err, &dupErr) {
		err = runOnce()
	}
	if err != nil {
		return err
	}

	if l.doorbell != nil {
		if len(appended) > 0 {
			_ = l.doorbell.Notify(ctx, BuildRing(ref, after, appended))
		}
		if hasFeed {
			mainRef := contracts.ThreadRef{SessionID: ref.SessionID, ThreadID: contracts.MainThreadID}
			_ = l.doorbell.Notify(ctx, BuildRing(mainRef, feedAfter, feedAppended))
		}
	}
	return nil
}

// BuildRing builds a Doorbell Ring for committed events and the post-write thread head.
func BuildRing(ref contracts.ThreadRef, head contracts.ThreadHead, appended []contracts.StoredEvent) contracts.Ring {
	seen := make(map[string]struct{}, len(appended))
	types := make([]string, 0, len(appended))
	for _, ev := range appended {
		if _, ok := seen[ev.Type]; !ok {
			seen[ev.Type] = struct{}{}
			types = append(types, ev.Type)
		}
	}
	return contracts.Ring{
		SessionID:      ref.SessionID,
		ThreadID:       ref.ThreadID,
		Seq:            head.LastSeq,
		Types:          types,
		WakeAt:         head.WakeAt,
		SandboxPending: head.SandboxPending,
	}
}

func (l *MySQLSessionLog) PostMessage(ctx context.Context, ref contracts.ThreadRef, content contracts.RawJSON) (*contracts.StoredEvent, error) {
	if len(strings.TrimSpace(string(content))) == 0 {
		content = contracts.RawJSON(`[]`)
	}
	bodyBytes, err := json.Marshal(struct {
		Content contracts.RawJSON `json:"content"`
	}{Content: content})
	if err != nil {
		return nil, &InvalidInputError{Message: "invalid message content"}
	}
	var out *contracts.StoredEvent
	err = l.write(ctx, ref, func(_ *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		res, err := appendHead([]contracts.NewEvent{{Type: "user.message", Body: contracts.RawJSON(bodyBytes)}})
		if err != nil {
			return err
		}
		ev := res[0]
		out = &ev
		return nil
	})
	return out, err
}

func (l *MySQLSessionLog) PostInterrupt(ctx context.Context, ref contracts.ThreadRef) (*contracts.StoredEvent, error) {
	var out *contracts.StoredEvent
	err := l.write(ctx, ref, func(_ *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		res, err := appendHead([]contracts.NewEvent{{Type: "user.interrupt", Body: contracts.RawJSON(`{}`)}})
		if err != nil {
			return err
		}
		ev := res[0]
		out = &ev
		return nil
	})
	return out, err
}

func (l *MySQLSessionLog) PostEvent(ctx context.Context, ref contracts.ThreadRef, event contracts.NewEvent) (*contracts.StoredEvent, error) {
	var out *contracts.StoredEvent
	err := l.write(ctx, ref, func(tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		if event.DedupeKey != "" {
			existing, err := tx.ByDedupe(ctx, ref.SessionID, event.DedupeKey)
			if err != nil {
				return err
			}
			if existing != nil {
				out = existing
				return nil
			}
		}
		if event.Affects != "" {
			if err := validateBatchContextRecords([]contracts.NewEvent{event}); err != nil {
				return err
			}
		}
		res, err := appendHead([]contracts.NewEvent{event})
		if err != nil {
			return err
		}
		ev := res[0]
		out = &ev
		return nil
	})
	return out, err
}

func (l *MySQLSessionLog) UnconsumedInputs(ctx context.Context, ref contracts.ThreadRef) ([]contracts.StoredEvent, error) {
	head, err := l.events.Head(ctx, ref)
	if err != nil {
		return nil, err
	}
	var settled int64
	if head != nil {
		settled = head.SettledSeq
	}
	return UnconsumedInputsAfter(ctx, l.events, ref, settled, nil)
}

func (l *MySQLSessionLog) RecordClientToolResult(ctx context.Context, ref contracts.ThreadRef, w contracts.ClientToolResultWrite) (*contracts.RecordedClientToolResult, error) {
	var delivery string
	err := l.write(ctx, ref, func(tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		resEv, err := tx.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolResult(w.ToolUseID))
		if err != nil {
			return err
		}
		ansEv, err := tx.ByDedupe(ctx, ref.SessionID, contracts.DedupeCustomToolResult(ref.ThreadID, w.ToolUseID))
		if err != nil {
			return err
		}
		hasClaim := len(strings.TrimSpace(string(w.Claim))) > 0 && string(w.Claim) != "null"
		if ansEv != nil || (resEv != nil && (hasClaim || resEv.Type == "user.custom_tool_result")) {
			return &ToolCallClosedError{Ref: ref, ToolUseID: w.ToolUseID}
		}

		delivery = w.Otherwise
		if delivery == "" {
			delivery = "dropped"
		}
		dk := contracts.DedupeCustomToolResult(ref.ThreadID, w.ToolUseID)
		if hasClaim {
			delivery = "tool_result"
			dk = contracts.DedupeToolResult(w.ToolUseID)
		}

		bodyMap := make(map[string]any)
		if len(strings.TrimSpace(string(w.Body))) > 0 {
			if err := json.Unmarshal(w.Body, &bodyMap); err != nil {
				return &InvalidInputError{Message: "client tool result body must be a JSON object"}
			}
		}
		bodyMap["custom_tool_use_id"] = w.ToolUseID
		bodyMap["delivery"] = delivery
		if delivery == "tool_result" && hasClaim {
			bodyMap["claim"] = json.RawMessage(w.Claim)
		} else {
			delete(bodyMap, "claim")
		}
		bodyBytes, err := json.Marshal(bodyMap)
		if err != nil {
			return err
		}
		_, err = appendHead([]contracts.NewEvent{{
			Type:      "user.custom_tool_result",
			DedupeKey: dk,
			ToolUseID: w.ToolUseID,
			Body:      contracts.RawJSON(bodyBytes),
		}})
		return err
	})
	if err != nil {
		return nil, err
	}
	return &contracts.RecordedClientToolResult{Delivery: delivery}, nil
}

func (l *MySQLSessionLog) RecordToolConfirmation(ctx context.Context, ref contracts.ThreadRef, toolUseID string, body contracts.RawJSON) error {
	return l.write(ctx, ref, func(tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		key := contracts.DedupeConfirmation(ref.ThreadID, toolUseID)
		if cfm, err := tx.ByDedupe(ctx, ref.SessionID, key); err != nil {
			return err
		} else if cfm != nil {
			return &ToolCallClosedError{Ref: ref, ToolUseID: toolUseID}
		}
		if res, err := tx.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolResult(toolUseID)); err != nil {
			return err
		} else if res != nil {
			return &ToolCallClosedError{Ref: ref, ToolUseID: toolUseID}
		}

		bodyMap := make(map[string]any)
		if len(strings.TrimSpace(string(body))) > 0 {
			if err := json.Unmarshal(body, &bodyMap); err != nil {
				return &InvalidInputError{Message: "confirmation body must be a JSON object"}
			}
		}
		bodyMap["tool_use_id"] = toolUseID
		// Carry the confirmed tool's name from its req: event, so the usage fold can meter a
		// confirmed web_fetch (an asked-then-allowed call the agent.tool_use allow rule misses).
		if use, uErr := tx.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolUse(toolUseID)); uErr == nil && use != nil {
			var ub struct {
				ToolName string `json:"tool_name"`
				Name     string `json:"name"`
			}
			if json.Unmarshal(use.Body, &ub) == nil {
				if name := ub.ToolName; name != "" {
					bodyMap["tool_name"] = name
				} else if ub.Name != "" {
					bodyMap["tool_name"] = ub.Name
				}
			}
		}
		bodyBytes, err := json.Marshal(bodyMap)
		if err != nil {
			return err
		}
		_, err = appendHead([]contracts.NewEvent{{
			Type:      "user.tool_confirmation",
			DedupeKey: key,
			ToolUseID: toolUseID,
			Body:      contracts.RawJSON(bodyBytes),
		}})
		return err
	})
}

func insertToolResultTx(ctx context.Context, tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error), toolUseID string, result contracts.RawJSON) (bool, error) {
	key := contracts.DedupeToolResult(toolUseID)
	existing, err := tx.ByDedupe(ctx, tx.Ref().SessionID, key)
	if err != nil {
		return false, err
	}
	if existing != nil {
		return false, nil
	}
	resJSON, err := contracts.MarshalPreservingRaw(result)
	if err != nil {
		return false, &InvalidInputError{Message: fmt.Sprintf("invalid tool result JSON: %v", err)}
	}
	bodyBytes, err := json.Marshal(struct {
		ToolUseID string            `json:"tool_use_id"`
		Result    contracts.RawJSON `json:"result"`
	}{ToolUseID: toolUseID, Result: resJSON})
	if err != nil {
		return false, err
	}
	_, err = appendHead([]contracts.NewEvent{{
		Type:      "user.tool_result",
		DedupeKey: key,
		ToolUseID: toolUseID,
		Body:      contracts.RawJSON(bodyBytes),
	}})
	if err != nil {
		return false, err
	}
	// Closing a call drops its sandbox_ops transport rows in the same transaction. Every path
	// that writes res:<id> goes through here, so no closed call keeps queued operations.
	if _, err := tx.SQLTx().ExecContext(ctx,
		`DELETE FROM sandbox_ops WHERE session_id = ? AND tool_use_id = ?`,
		tx.Ref().SessionID, toolUseID,
	); err != nil {
		return false, err
	}
	return true, nil
}

func (l *MySQLSessionLog) PutToolResult(ctx context.Context, ref contracts.ThreadRef, toolUseID string, result contracts.RawJSON, ownership *contracts.Ownership) (bool, error) {
	var wrote bool
	err := l.write(ctx, ref, func(tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		if err := l.guardTx(ctx, tx, ref, ownership); err != nil {
			return err
		}
		var err error
		wrote, err = insertToolResultTx(ctx, tx, appendHead, toolUseID, result)
		return err
	})
	return wrote, err
}

func (l *MySQLSessionLog) GetToolResult(ctx context.Context, sessionID, toolUseID string) (*contracts.StoredToolResult, error) {
	ev, err := l.events.ByDedupe(ctx, sessionID, contracts.DedupeToolResult(toolUseID))
	if err != nil || ev == nil {
		return nil, err
	}
	return storedResultOf(ev), nil
}

func (l *MySQLSessionLog) ToolUse(ctx context.Context, sessionID, toolUseID string) (*contracts.StoredEvent, error) {
	return l.events.ByDedupe(ctx, sessionID, contracts.DedupeToolUse(toolUseID))
}

func (l *MySQLSessionLog) ToolWait(ctx context.Context, ref contracts.ThreadRef, toolUseID string) (*contracts.ToolWait, error) {
	use, err := l.events.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolUse(toolUseID))
	if err != nil || use == nil || use.ThreadID != ref.ThreadID {
		return nil, err
	}
	nowMs, err := l.events.Now(ctx)
	if err != nil {
		return nil, err
	}
	return l.toolWaitOf(ctx, ref, *use, nowMs)
}

func (l *MySQLSessionLog) toolWaitOf(ctx context.Context, ref contracts.ThreadRef, use contracts.StoredEvent, nowMs int64) (*contracts.ToolWait, error) {
	b := parseToolUseBody(use.Body)
	var conf *contracts.StoredEvent
	if b.EvaluatedPermission == "ask" {
		var err error
		conf, err = l.events.ByDedupe(ctx, ref.SessionID, contracts.DedupeConfirmation(ref.ThreadID, b.ToolUseID))
		if err != nil {
			return nil, err
		}
	}
	resEv, err := l.events.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolResult(b.ToolUseID))
	if err != nil {
		return nil, err
	}
	var dlv *contracts.StoredEvent
	held := false
	if b.Dispatch != nil && resEv == nil {
		if dlv, err = l.events.ByDedupe(ctx, ref.SessionID, contracts.DedupeSandboxDelivered(b.ToolUseID)); err != nil {
			return nil, err
		}
		if dlv == nil {
			if held, err = sandboxHeld(ctx, l.events.db, ref.SessionID, nowMs); err != nil {
				return nil, err
			}
		}
	}
	w := ToToolWait(use, conf, dlv, held, storedResultOf(resEv), nowMs)
	return &w, nil
}

func (l *MySQLSessionLog) PendingSandboxRequests(ctx context.Context, ref contracts.ThreadRef) ([]contracts.ToolWait, error) {
	head, err := l.events.Head(ctx, ref)
	if err != nil {
		return nil, err
	}
	var settled int64
	if head != nil {
		settled = head.SettledSeq
	}
	states, err := ToolCallStates(ctx, l.events, ref, settled)
	if err != nil {
		return nil, err
	}
	nowMs, err := l.events.Now(ctx)
	if err != nil {
		return nil, err
	}
	held, err := sandboxHeld(ctx, l.events.db, ref.SessionID, nowMs)
	if err != nil {
		return nil, err
	}
	out := []contracts.ToolWait{}
	for _, st := range states {
		if st.Result != nil {
			continue
		}
		b := parseToolUseBody(st.Use.Body)
		if b.Dispatch == nil || b.EvaluatedPermission == "deny" {
			continue
		}
		out = append(out, ToToolWait(st.Use, st.Confirmation, st.Delivered, held, nil, nowMs))
	}
	return out, nil
}

func (l *MySQLSessionLog) isToolIdempotentForSession(ctx context.Context, sessionID, toolName string, explicit *bool) bool {
	if explicit != nil {
		return *explicit
	}
	var set map[string]struct{}
	if l.idempotentFn != nil {
		set = l.idempotentFn(ctx, sessionID)
	}
	if set == nil {
		set = DefaultIdempotentSandboxTools
	}
	_, ok := set[toolName]
	return ok
}

// CloseLostSandboxCallsInTx closes delivered, released, non-idempotent open sandbox calls
// inside an already-locked thread EventTx. When beforeGen > 0, only deliveries from prior
// generations (< beforeGen) or unversioned deliveries are closed.
func (l *MySQLSessionLog) CloseLostSandboxCallsInTx(
	ctx context.Context,
	tx *EventTx,
	appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error),
	beforeGen int64,
) ([]string, error) {
	ref := tx.Ref()
	nowMs, err := tx.Now(ctx)
	if err != nil {
		return nil, err
	}
	states, err := ToolCallStates(ctx, tx, ref, tx.Current().SettledSeq)
	if err != nil {
		return nil, err
	}
	closed := []string{}
	for _, st := range states {
		b := parseToolUseBody(st.Use.Body)
		if st.Result != nil || b.Dispatch == nil || b.EvaluatedPermission == "deny" {
			continue
		}
		var dispatchIdem *bool
		if b.Dispatch != nil {
			dispatchIdem = b.Dispatch.Idempotent
		}
		name := b.ToolName
		if name == "" {
			name = b.Name
		}
		if l.isToolIdempotentForSession(ctx, ref.SessionID, name, dispatchIdem) {
			continue
		}
		if !ToToolWait(st.Use, st.Confirmation, st.Delivered, false, nil, nowMs).Released {
			continue
		}
		dlv, err := tx.ByDedupe(ctx, ref.SessionID, contracts.DedupeSandboxDelivered(b.ToolUseID))
		if err != nil {
			return nil, err
		}
		if dlv == nil {
			continue
		}
		if beforeGen > 0 && !staleDelivery(dlv, &contracts.Ownership{Kind: contracts.OwnershipWork, Generation: beforeGen}) {
			var gb struct {
				Generation *int64 `json:"generation"`
			}
			if json.Unmarshal(dlv.Body, &gb) == nil && gb.Generation != nil {
				continue
			}
		}
		wrote, err := insertToolResultTx(ctx, tx, appendHead, b.ToolUseID, UnknownOutcomeResult(name, b.ToolUseID, "worker_lost"))
		if err != nil {
			return nil, err
		}
		if wrote {
			closed = append(closed, b.ToolUseID)
		}
	}
	return closed, nil
}

func (l *MySQLSessionLog) CloseLostSandboxCalls(ctx context.Context, ref contracts.ThreadRef) ([]string, error) {
	var closed []string
	err := l.write(ctx, ref, func(tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		var err error
		closed, err = l.CloseLostSandboxCallsInTx(ctx, tx, appendHead, 0)
		return err
	})
	return closed, err
}

func staleDelivery(marked *contracts.StoredEvent, ownership *contracts.Ownership) bool {
	if ownership == nil || marked == nil {
		return false
	}
	var b struct {
		Generation *int64 `json:"generation"`
	}
	if err := json.Unmarshal(marked.Body, &b); err != nil || b.Generation == nil {
		return false
	}
	return *b.Generation < ownership.Generation
}

func (l *MySQLSessionLog) MarkSandboxDelivered(ctx context.Context, ref contracts.ThreadRef, calls []contracts.SandboxDeliveryCall, ownership *contracts.Ownership) ([]string, error) {
	byThread := make(map[string][]string)
	threadOrder := []string{}
	for _, call := range calls {
		marked, err := l.events.ByDedupe(ctx, ref.SessionID, contracts.DedupeSandboxDelivered(call.ToolUseID))
		if err != nil {
			return nil, err
		}
		if marked != nil {
			var explicitIdem *bool
			if useEv, _ := l.events.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolUse(call.ToolUseID)); useEv != nil {
				ub := parseToolUseBody(useEv.Body)
				if ub.Dispatch != nil {
					explicitIdem = ub.Dispatch.Idempotent
				}
			}
			if !staleDelivery(marked, ownership) || l.isToolIdempotentForSession(ctx, ref.SessionID, call.Name, explicitIdem) {
				continue
			}
		}
		if _, exists := byThread[call.ThreadID]; !exists {
			threadOrder = append(threadOrder, call.ThreadID)
		}
		byThread[call.ThreadID] = append(byThread[call.ThreadID], call.ToolUseID)
	}
	slices.SortFunc(threadOrder, contracts.CompareThreadLockOrder)

	closed := []string{}
	for _, tid := range threadOrder {
		threadRef := contracts.ThreadRef{SessionID: ref.SessionID, ThreadID: tid}
		ids := byThread[tid]
		var lostInThread []string
		err := l.write(ctx, threadRef, func(tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
			if err := l.guardTx(ctx, tx, threadRef, ownership); err != nil {
				return err
			}
			lostInThread = nil
			for _, id := range ids {
				use, err := tx.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolUse(id))
				if err != nil {
					return err
				}
				if use == nil || use.ThreadID != tid {
					continue
				}
				b := parseToolUseBody(use.Body)
				if b.Dispatch == nil {
					continue
				}
				marked, err := tx.ByDedupe(ctx, ref.SessionID, contracts.DedupeSandboxDelivered(id))
				if err != nil {
					return err
				}
				if marked == nil {
					var genVal any
					if ownership != nil {
						genVal = ownership.Generation
					}
					bodyBytes, err := json.Marshal(struct {
						ToolUseID  string `json:"tool_use_id"`
						Generation any    `json:"generation"`
					}{ToolUseID: id, Generation: genVal})
					if err != nil {
						return err
					}
					if _, err := appendHead([]contracts.NewEvent{{
						Type:      "session.sandbox_delivered",
						DedupeKey: contracts.DedupeSandboxDelivered(id),
						ToolUseID: id,
						Body:      contracts.RawJSON(bodyBytes),
					}}); err != nil {
						return err
					}
					continue
				}
				var explicitIdem *bool
				if b.Dispatch != nil {
					explicitIdem = b.Dispatch.Idempotent
				}
				name := b.ToolName
				if name == "" {
					name = b.Name
				}
				if !staleDelivery(marked, ownership) || l.isToolIdempotentForSession(ctx, ref.SessionID, name, explicitIdem) {
					continue
				}
				wrote, err := insertToolResultTx(ctx, tx, appendHead, id, UnknownOutcomeResult(name, id, "worker_lost"))
				if err != nil {
					return err
				}
				if wrote {
					lostInThread = append(lostInThread, id)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		closed = append(closed, lostInThread...)
	}
	return closed, nil
}

func (l *MySQLSessionLog) Context(ctx context.Context, ref contracts.ThreadRef) (*contracts.ContextHead, error) {
	return ReadContext(ctx, l.events, ref)
}

func (l *MySQLSessionLog) ContextBefore(ctx context.Context, ref contracts.ThreadRef, seq int64) ([]contracts.LocatedRecord, error) {
	return ContextBefore(ctx, l.events, ref, seq)
}

func (l *MySQLSessionLog) Archives(ctx context.Context, ref contracts.ThreadRef) ([]contracts.DerivedArchive, error) {
	rows, err := l.events.Read(ctx, ref, contracts.EventQuery{Types: []string{"agent.thread_context_archived"}})
	if err != nil {
		return nil, err
	}
	out := make([]contracts.DerivedArchive, 0, len(rows))
	for _, r := range rows {
		var da contracts.DerivedArchive
		if err := json.Unmarshal(r.Body, &da); err != nil {
			return nil, err
		}
		da.Seq = r.Seq
		out = append(out, da)
	}
	return out, nil
}

func (l *MySQLSessionLog) ArchiveRecords(ctx context.Context, ref contracts.ThreadRef, archive contracts.DerivedArchive) ([]contracts.LocatedRecord, error) {
	if len(archive.Context) == 0 {
		return ContextBefore(ctx, l.events, ref, archive.Seq)
	}
	rows, err := l.events.ReadSeqs(ctx, ref, []int64{archive.Seq})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("Archive declaration %d is missing", archive.Seq)
	}
	return ResolveEntries(ctx, l.events, ref, rows[0], archive.Context)
}

func (l *MySQLSessionLog) Bind(ref contracts.ThreadRef, ownership *contracts.Ownership) contracts.BoundSessionWriter {
	return &boundSessionWriter{
		log:       l,
		ref:       ref,
		ownership: ownership,
	}
}

type boundSessionWriter struct {
	log       *MySQLSessionLog
	ref       contracts.ThreadRef
	ownership *contracts.Ownership
}

func (w *boundSessionWriter) Ref() contracts.ThreadRef          { return w.ref }
func (w *boundSessionWriter) Ownership() *contracts.Ownership { return w.ownership }

func (w *boundSessionWriter) Append(ctx context.Context, batch []contracts.NewEvent, opts contracts.AppendOptions) ([]contracts.StoredEvent, error) {
	var out []contracts.StoredEvent
	err := w.log.write(ctx, w.ref, func(tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		if err := w.log.guardTx(ctx, tx, w.ref, w.ownership); err != nil {
			return err
		}
		if err := validateBatchContextRecords(batch); err != nil {
			return err
		}
		if err := keepPostedContent(ctx, tx, w.ref, batch); err != nil {
			return err
		}
		if opts.ExpectedSeq != nil && tx.Current().LastSeq != *opts.ExpectedSeq {
			onlyPassive, err := onlyPassiveAfter(ctx, tx, w.ref, *opts.ExpectedSeq)
			if err != nil {
				return err
			}
			if !onlyPassive {
				return &SeqConflictError{Ref: w.ref, ExpectedSeq: *opts.ExpectedSeq}
			}
		}
		if opts.ExpectedRevision != nil && tx.Current().ContextSeq != *opts.ExpectedRevision {
			return &RevisionConflictError{Ref: w.ref, ExpectedRevision: *opts.ExpectedRevision}
		}
		var err error
		out, err = appendHead(batch)
		return err
	})
	return out, err
}

func (w *boundSessionWriter) AppendContext(ctx context.Context, expectedRevision int64, batch []contracts.NewEvent) ([]contracts.StoredEvent, error) {
	var out []contracts.StoredEvent
	err := w.log.write(ctx, w.ref, func(tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		if err := w.log.guardTx(ctx, tx, w.ref, w.ownership); err != nil {
			return err
		}
		if err := validateBatchContextRecords(batch); err != nil {
			return err
		}
		if err := keepPostedContent(ctx, tx, w.ref, batch); err != nil {
			return err
		}
		if tx.Current().ContextSeq != expectedRevision {
			return &RevisionConflictError{Ref: w.ref, ExpectedRevision: expectedRevision}
		}
		var err error
		out, err = appendHead(batch)
		return err
	})
	return out, err
}

func (w *boundSessionWriter) RequestTool(ctx context.Context, event contracts.NewEvent) (bool, error) {
	var wrote bool
	err := w.log.write(ctx, w.ref, func(tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		if err := w.log.guardTx(ctx, tx, w.ref, w.ownership); err != nil {
			return err
		}
		id := extractToolUseID(event.Body)
		if id == "" {
			return &InvalidInputError{Message: "requestTool requires body.tool_use_id"}
		}
		key := contracts.DedupeToolUse(id)
		existing, err := tx.ByDedupe(ctx, w.ref.SessionID, key)
		if err != nil {
			return err
		}
		if existing != nil {
			wrote = false
			return nil
		}
		event.DedupeKey = key
		event.ToolUseID = id
		if _, err := appendHead([]contracts.NewEvent{event}); err != nil {
			return err
		}
		wrote = true
		return nil
	})
	return wrote, err
}

func (w *boundSessionWriter) PutToolResult(ctx context.Context, toolUseID string, result contracts.RawJSON) (bool, error) {
	var wrote bool
	err := w.log.write(ctx, w.ref, func(tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		if err := w.log.guardTx(ctx, tx, w.ref, w.ownership); err != nil {
			return err
		}
		var err error
		wrote, err = insertToolResultTx(ctx, tx, appendHead, toolUseID, result)
		return err
	})
	return wrote, err
}

// keepPostedContent gives each user.message in batch that consumes a posted input, and whose record
// holds other than what was posted (an engine's attachment reminder, its inline copy of an image),
// the posted content beside the record. The event is listed with it (projection.go), so a client
// sees what the user sent. The record is not touched: the content is added after the body's last
// field, byte for byte as the input holds it. An event that carries content already keeps its own.
func keepPostedContent(ctx context.Context, tx *EventTx, ref contracts.ThreadRef, batch []contracts.NewEvent) error {
	for i, ev := range batch {
		if ev.Type != "user.message" {
			continue
		}
		var b struct {
			InputEventID string          `json:"input_event_id"`
			Record       json.RawMessage `json:"record"`
			Content      json.RawMessage `json:"content"`
		}
		if json.Unmarshal(ev.Body, &b) != nil || len(b.Record) == 0 || string(b.Record) == "null" || b.Content != nil {
			continue
		}
		seq, ok := SeqOfEventID(b.InputEventID)
		if !ok {
			continue
		}
		rows, err := tx.ReadSeqs(ctx, ref, []int64{seq})
		if err != nil {
			return err
		}
		if len(rows) != 1 || rows[0].Type != "user.message" || !IsRawInput(rows[0]) {
			continue
		}
		var in struct {
			Content json.RawMessage `json:"content"`
		}
		var rec struct {
			Message struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(rows[0].Body, &in) != nil || len(in.Content) == 0 || json.Unmarshal(b.Record, &rec) != nil || sameJSON(in.Content, rec.Message.Content) {
			continue
		}
		body := bytes.TrimRight(ev.Body, " \t\r\n")
		if len(body) == 0 || body[len(body)-1] != '}' {
			continue
		}
		withContent := make([]byte, 0, len(body)+len(in.Content)+12)
		withContent = append(withContent, body[:len(body)-1]...)
		withContent = append(withContent, `,"content":`...)
		withContent = append(withContent, in.Content...)
		batch[i].Body = contracts.RawJSON(append(withContent, '}'))
	}
	return nil
}

// sameJSON reports whether two JSON values are equal as values.
func sameJSON(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

func validateBatchContextRecords(batch []contracts.NewEvent) error {
	for _, ev := range batch {
		if ev.Affects == "context" {
			var b struct {
				Record contracts.RawJSON `json:"record"`
			}
			if err := json.Unmarshal(ev.Body, &b); err == nil && len(b.Record) > 0 && string(b.Record) != "null" {
				if err := validateContextRecord(b.Record); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func onlyPassiveAfter(ctx context.Context, tx *EventTx, ref contracts.ThreadRef, expectedSeq int64) (bool, error) {
	if tx.Current().LastSeq < expectedSeq {
		return false, nil
	}
	own, err := LastOwnEvent(ctx, tx, ref)
	if err != nil {
		return false, err
	}
	var ownSeq int64
	if own != nil {
		ownSeq = own.Seq
	}
	return ownSeq == expectedSeq, nil
}

// ToolCallState captures a tool_use row with its confirmation and final res:<id> result.
type ToolCallState struct {
	Use          contracts.StoredEvent
	Confirmation *contracts.StoredEvent
	Delivered    *contracts.StoredEvent // when a sandbox took the call
	Result       *contracts.StoredToolResult
	ResultEvent  *contracts.StoredEvent
}

func ToolCallStates(ctx context.Context, r eventReader, ref contracts.ThreadRef, afterSeq int64) ([]ToolCallState, error) {
	types := make([]string, 0, len(ToolUseTypes)+5)
	types = append(types, ToolUseTypes...)
	types = append(types, "user.tool_result", "user.custom_tool_result", "user.tool_confirmation", "agent.thread_message_received", "session.sandbox_delivered")

	rows, err := r.Read(ctx, ref, contracts.EventQuery{
		AfterSeq: afterSeq,
		Types:    types,
	})
	if err != nil {
		return nil, err
	}
	results := make(map[string]*contracts.StoredToolResult)
	resultEvents := make(map[string]*contracts.StoredEvent)
	confirmations := make(map[string]*contracts.StoredEvent)
	delivered := make(map[string]*contracts.StoredEvent)

	for i := range rows {
		row := rows[i]
		switch row.Type {
		case "user.tool_result":
			var b struct {
				ToolUseID string            `json:"tool_use_id"`
				Result    contracts.RawJSON `json:"result"`
			}
			if json.Unmarshal(row.Body, &b) == nil && b.ToolUseID != "" {
				if _, ok := results[b.ToolUseID]; !ok && len(b.Result) > 0 {
					results[b.ToolUseID] = &contracts.StoredToolResult{Result: b.Result}
					ev := row
					resultEvents[b.ToolUseID] = &ev
				}
			}
		case "user.custom_tool_result":
			var b struct {
				CustomToolUseID string `json:"custom_tool_use_id"`
				Claim           struct {
					Result contracts.RawJSON `json:"result"`
				} `json:"claim"`
			}
			if json.Unmarshal(row.Body, &b) == nil && b.CustomToolUseID != "" && len(b.Claim.Result) > 0 {
				if _, ok := results[b.CustomToolUseID]; !ok {
					results[b.CustomToolUseID] = &contracts.StoredToolResult{Result: b.Claim.Result}
					ev := row
					resultEvents[b.CustomToolUseID] = &ev
				}
			}
		case "agent.thread_message_received":
			if strings.HasPrefix(row.DedupeKey, "res:") {
				id := strings.TrimPrefix(row.DedupeKey, "res:")
				var b struct {
					Claim struct {
						Result contracts.RawJSON `json:"result"`
					} `json:"claim"`
				}
				if json.Unmarshal(row.Body, &b) == nil && len(b.Claim.Result) > 0 {
					if _, ok := results[id]; !ok {
						results[id] = &contracts.StoredToolResult{Result: b.Claim.Result}
						ev := row
						resultEvents[id] = &ev
					}
				}
			}
		case "session.sandbox_delivered":
			ev := row
			delivered[strings.TrimPrefix(row.DedupeKey, contracts.DedupeSandboxDelivered(""))] = &ev
		case "user.tool_confirmation":
			var b struct {
				ToolUseID string `json:"tool_use_id"`
			}
			if json.Unmarshal(row.Body, &b) == nil && b.ToolUseID != "" {
				if _, ok := confirmations[b.ToolUseID]; !ok {
					ev := row
					confirmations[b.ToolUseID] = &ev
				}
			}
		}
	}

	out := []ToolCallState{}
	for _, row := range rows {
		if !IsToolUseType(row.Type) {
			continue
		}
		id := extractToolUseID(row.Body)
		res := results[id]
		resEv := resultEvents[id]
		if res == nil && afterSeq > 0 {
			ev, err := r.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolResult(id))
			if err != nil {
				return nil, err
			}
			if ev != nil {
				res = storedResultOf(ev)
				resEv = ev
			}
		}
		out = append(out, ToolCallState{
			Use:          row,
			Confirmation: confirmations[id],
			Delivered:    delivered[id],
			Result:       res,
			ResultEvent:  resEv,
		})
	}
	return out, nil
}

func storedResultOf(ev *contracts.StoredEvent) *contracts.StoredToolResult {
	if ev == nil {
		return nil
	}
	if ev.Type == "user.tool_result" {
		var b struct {
			Result contracts.RawJSON `json:"result"`
		}
		if json.Unmarshal(ev.Body, &b) == nil && len(b.Result) > 0 {
			return &contracts.StoredToolResult{Result: b.Result}
		}
		return nil
	}
	var b struct {
		Claim *struct {
			Result contracts.RawJSON `json:"result"`
		} `json:"claim"`
	}
	if json.Unmarshal(ev.Body, &b) == nil && b.Claim != nil && len(b.Claim.Result) > 0 {
		return &contracts.StoredToolResult{Result: b.Claim.Result}
	}
	return nil
}

// -----------------------------------------------------------------------------
// Unified Terminal Settlement (settleThreadTerminal)
// -----------------------------------------------------------------------------

// SettleThreadTerminal atomically settles an open thread turn under optional ownership fencing.
func (l *MySQLSessionLog) SettleThreadTerminal(ctx context.Context, ref contracts.ThreadRef, ownership *contracts.Ownership, opts contracts.SettleThreadTerminalOptions) (*contracts.StoredEvent, error) {
	var closure *contracts.StoredEvent
	err := l.write(ctx, ref, func(tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		if err := l.guardTx(ctx, tx, ref, ownership); err != nil {
			return err
		}
		var err error
		closure, err = SettleThreadTerminalTx(ctx, tx, appendHead, ref, opts)
		return err
	})
	return closure, err
}

// SettleThreadTerminalTx executes the 4 terminal settlement invariants inside an already-locked
// thread transaction (used by SessionLog, RunQueue exhaustion, and control-plane archive/DELETE).
func SettleThreadTerminalTx(
	ctx context.Context,
	tx *EventTx,
	appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error),
	ref contracts.ThreadRef,
	opts contracts.SettleThreadTerminalOptions,
) (*contracts.StoredEvent, error) {
	ctxHead, err := ReadContext(ctx, tx, ref)
	if err != nil {
		return nil, err
	}

	// Step 1: Optionally append user.interrupt {} if none exists unresolved since settled_seq/context.revision.
	if opts.WriteInterrupt {
		afterCheck := max(tx.Current().SettledSeq, ctxHead.Revision)
		interrupts, err := tx.Read(ctx, ref, contracts.EventQuery{
			Types:    []string{"user.interrupt"},
			AfterSeq: afterCheck,
			Order:    "desc",
		})
		if err != nil {
			return nil, err
		}
		if len(interrupts) == 0 {
			if _, err := appendHead([]contracts.NewEvent{{
				Type: "user.interrupt",
				Body: contracts.RawJSON(`{}`),
			}}); err != nil {
				return nil, err
			}
		}
	}

	// Step 2: Partition pending context calls P and open log calls T.
	rawRecs := make([]contracts.RawJSON, len(ctxHead.Records))
	for i := range ctxHead.Records {
		rawRecs[i] = ctxHead.Records[i].Record
	}
	pendingP := PendingToolCalls(rawRecs)
	states, err := ToolCallStates(ctx, tx, ref, tx.Current().SettledSeq)
	if err != nil {
		return nil, err
	}

	deniedSet := make(map[string]string) // id -> name
	hasResultInT := make(map[string]bool)
	nameByID := make(map[string]string)
	tOpen := []string{}

	for _, st := range states {
		b := parseToolUseBody(st.Use.Body)
		id := b.ToolUseID
		if id == "" {
			continue
		}
		name := b.ToolName
		if name == "" {
			name = b.Name
		}
		nameByID[id] = name

		isDenied := b.EvaluatedPermission == "deny"
		if !isDenied && st.Confirmation != nil {
			var cb struct {
				Result string `json:"result"`
			}
			if json.Unmarshal(st.Confirmation.Body, &cb) == nil && cb.Result == "deny" {
				isDenied = true
			}
		}
		if isDenied {
			deniedSet[id] = name
			continue
		}
		if st.Result != nil {
			hasResultInT[id] = true
			continue
		}
		tOpen = append(tOpen, id)
	}

	cancelWritten := make(map[string]bool)
	// Write res:<id> cancellation for every non-denied, unanswered call in P U T.
	for _, pc := range pendingP {
		if _, denied := deniedSet[pc.ID]; denied {
			continue
		}
		name := pc.Name
		if name == "" {
			name = nameByID[pc.ID]
		}
		nameByID[pc.ID] = name
		if _, err := insertToolResultTx(ctx, tx, appendHead, pc.ID, CancelledResult(name)); err != nil {
			return nil, err
		}
		cancelWritten[pc.ID] = true
	}
	for _, id := range tOpen {
		if cancelWritten[id] {
			continue
		}
		if _, err := insertToolResultTx(ctx, tx, appendHead, id, CancelledResult(nameByID[id])); err != nil {
			return nil, err
		}
		cancelWritten[id] = true
	}

	if err := FoldPendingToolResultsTx(ctx, tx, appendHead, ref, pendingP, deniedSet, nameByID); err != nil {
		return nil, err
	}

	// Step 3: Consume all unconsumed inputs preserving original event types.
	unconsumed, err := UnconsumedInputsAfter(ctx, tx, ref, tx.Current().SettledSeq, nil)
	if err != nil {
		return nil, err
	}
	for _, in := range unconsumed {
		inputEventID := EventIDOf(in.Seq)
		dk := contracts.DedupeInputUse(ref.ThreadID, inputEventID)
		if existing, err := tx.ByDedupe(ctx, ref.SessionID, dk); err != nil {
			return nil, err
		} else if existing != nil {
			continue
		}

		contentJSON := userContextContentForInput(in)
		recBytes, err := json.Marshal(struct {
			MessageID string `json:"message_id"`
			TurnID    string `json:"turn_id"`
			Message   struct {
				Role      string            `json:"role"`
				Content   contracts.RawJSON `json:"content"`
				Timestamp int64             `json:"timestamp"`
			} `json:"message"`
		}{
			MessageID: "msg-user-v1-" + inputEventID,
			TurnID:    "turn_settle_" + inputEventID,
			Message: struct {
				Role      string            `json:"role"`
				Content   contracts.RawJSON `json:"content"`
				Timestamp int64             `json:"timestamp"`
			}{
				Role:      "user",
				Content:   contentJSON,
				Timestamp: in.CreatedAt,
			},
		})
		if err != nil {
			return nil, err
		}

		bodyMap := map[string]any{
			"input_event_id": inputEventID,
			"record":         json.RawMessage(recBytes),
		}
		if in.Type == "agent.thread_message_received" {
			var tm map[string]any
			if json.Unmarshal(in.Body, &tm) == nil {
				if v, ok := tm["from_session_thread_id"]; ok {
					bodyMap["from_session_thread_id"] = v
				}
				if v, ok := tm["from_agent_name"]; ok {
					bodyMap["from_agent_name"] = v
				}
				if v, ok := tm["content"]; ok {
					bodyMap["content"] = v
				}
			}
		} else if in.Type == "user.define_outcome" {
			var udo map[string]any
			if json.Unmarshal(in.Body, &udo) == nil {
				for _, k := range []string{"outcome_id", "description", "rubric", "max_iterations"} {
					if v, ok := udo[k]; ok {
						bodyMap[k] = v
					}
				}
			}
		}
		bodyBytes, err := json.Marshal(bodyMap)
		if err != nil {
			return nil, err
		}
		if _, err := appendHead([]contracts.NewEvent{{
			Type:      in.Type,
			Affects:   "context",
			DedupeKey: dk,
			Body:      contracts.RawJSON(bodyBytes),
		}}); err != nil {
			return nil, err
		}
	}

	// Step 4: Append terminal session.status_idle closing the thread.
	stopReason := opts.StopReason
	if len(strings.TrimSpace(string(stopReason))) == 0 {
		stopReason = contracts.RawJSON(`{"type":"end_turn"}`)
	}
	idleBodyMap := map[string]any{
		"stop_reason": json.RawMessage(stopReason),
	}
	if len(strings.TrimSpace(string(opts.Error))) > 0 && string(opts.Error) != "null" {
		idleBodyMap["error"] = json.RawMessage(opts.Error)
	}
	idleBytes, err := json.Marshal(idleBodyMap)
	if err != nil {
		return nil, err
	}
	app, err := appendHead([]contracts.NewEvent{{
		Type: "session.status_idle",
		Body: contracts.RawJSON(idleBytes),
	}})
	if err != nil {
		return nil, err
	}
	ev := app[0]
	return &ev, nil
}

func extractToolResultContent(toolUseID, toolName string, resEv *contracts.StoredEvent, deniedSet map[string]string) (contracts.RawJSON, bool) {
	if _, denied := deniedSet[toolUseID]; denied {
		raw := DeniedResult(toolName)
		var r struct {
			Content contracts.RawJSON `json:"content"`
			IsError bool              `json:"isError"`
		}
		_ = json.Unmarshal(raw, &r)
		return r.Content, true
	}
	stored := storedResultOf(resEv)
	if stored != nil && len(stored.Result) > 0 {
		var r struct {
			Content      contracts.RawJSON `json:"content"`
			Text         *string           `json:"text"`
			IsError      bool              `json:"isError"`
			IsErrorSnake bool              `json:"is_error"`
		}
		if json.Unmarshal(stored.Result, &r) == nil {
			isErr := r.IsError || r.IsErrorSnake
			if len(r.Content) > 0 && string(r.Content) != "null" {
				return r.Content, isErr
			}
			if r.Text != nil {
				b, _ := json.Marshal([]map[string]any{{"type": "text", "text": *r.Text}})
				return b, isErr
			}
		}
		return contracts.RawJSON(`[{"type":"text","text":""}]`), false
	}
	raw := CancelledResult(toolName)
	var r struct {
		Content contracts.RawJSON `json:"content"`
	}
	_ = json.Unmarshal(raw, &r)
	return r.Content, true
}

func userContextContentForInput(in contracts.StoredEvent) contracts.RawJSON {
	if in.Type == "user.message" || in.Type == "user.custom_tool_result" || in.Type == "agent.thread_message_received" {
		var b struct {
			Content contracts.RawJSON `json:"content"`
		}
		if json.Unmarshal(in.Body, &b) == nil && len(b.Content) > 0 && string(b.Content) != "null" {
			return b.Content
		}
	}
	var tb struct {
		Text string `json:"text"`
	}
	_ = json.Unmarshal(in.Body, &tb)
	b, _ := json.Marshal([]map[string]any{{"type": "text", "text": tb.Text}})
	return b
}


// InsertToolResultTx records a res:<id> tool result inside an active thread transaction (first-writer-wins).
func InsertToolResultTx(ctx context.Context, tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error), toolUseID string, result contracts.RawJSON) (bool, error) {
	return insertToolResultTx(ctx, tx, appendHead, toolUseID, result)
}

// ParseToolUseBody extracts tool_use_id, name, dispatch, and evaluated_permission from a stored tool_use body.
func ParseToolUseBody(body contracts.RawJSON) (toolUseID, name, evaluatedPermission string, hasDispatch bool) {
	b := parseToolUseBody(body)
	n := b.ToolName
	if n == "" {
		n = b.Name
	}
	return b.ToolUseID, n, b.EvaluatedPermission, b.Dispatch != nil
}

// FoldPendingToolResultsTx backfills missing req:<id> events for context pending calls P
// and appends affects:"context" toolResult records preserving original result types (never touching T \ P).
func FoldPendingToolResultsTx(
	ctx context.Context,
	tx *EventTx,
	appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error),
	ref contracts.ThreadRef,
	pendingP []PendingCall,
	deniedSet map[string]string,
	nameByID map[string]string,
) error {
	// Only for calls in P (never for T \ P absent from context): backfill missing req:<id>,
	// then append affects="context" toolResult record preserving exact content & event type.
	nowMs, err := tx.Now(ctx)
	if err != nil {
		return err
	}
	for _, pc := range pendingP {
		name := pc.Name
		if name == "" {
			name = nameByID[pc.ID]
		}
		useEv, err := tx.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolUse(pc.ID))
		if err != nil {
			return err
		}
		if useEv == nil {
			tuBody, err := json.Marshal(struct {
				ToolUseID string            `json:"tool_use_id"`
				Name      string            `json:"name"`
				Input     contracts.RawJSON `json:"input"`
			}{
				ToolUseID: pc.ID,
				Name:      name,
				Input:     pc.Arguments,
			})
			if err != nil {
				return err
			}
			app, err := appendHead([]contracts.NewEvent{{
				Type:      "agent.tool_use",
				DedupeKey: contracts.DedupeToolUse(pc.ID),
				ToolUseID: pc.ID,
				Body:      contracts.RawJSON(tuBody),
			}})
			if err != nil {
				return err
			}
			useEv = &app[0]
		}

		resEv, err := tx.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolResult(pc.ID))
		if err != nil {
			return err
		}
		contentJSON, isErr := extractToolResultContent(pc.ID, name, resEv, deniedSet)
		recBytes, err := json.Marshal(struct {
			MessageID string `json:"message_id"`
			TurnID    string `json:"turn_id"`
			Message   struct {
				Role       string            `json:"role"`
				ToolCallID string            `json:"toolCallId"`
				ToolName   string            `json:"toolName"`
				Content    contracts.RawJSON `json:"content"`
				IsError    bool              `json:"isError"`
				Timestamp  int64             `json:"timestamp"`
			} `json:"message"`
		}{
			MessageID: "msg-tr-" + pc.ID,
			TurnID:    "turn_settle_" + ref.ThreadID,
			Message: struct {
				Role       string            `json:"role"`
				ToolCallID string            `json:"toolCallId"`
				ToolName   string            `json:"toolName"`
				Content    contracts.RawJSON `json:"content"`
				IsError    bool              `json:"isError"`
				Timestamp  int64             `json:"timestamp"`
			}{
				Role:       "toolResult",
				ToolCallID: pc.ID,
				ToolName:   name,
				Content:    contentJSON,
				IsError:    isErr,
				Timestamp:  nowMs,
			},
		})
		if err != nil {
			return err
		}

		var (
			evType  string
			evBody  contracts.RawJSON
		)
		if resEv != nil && resEv.Type == "user.custom_tool_result" {
			evType = "user.custom_tool_result"
			evBody, err = json.Marshal(struct {
				InputEventID string            `json:"input_event_id"`
				Record       contracts.RawJSON `json:"record"`
			}{
				InputEventID: EventIDOf(resEv.Seq),
				Record:       contracts.RawJSON(recBytes),
			})
		} else if useEv != nil && useEv.Type == "agent.mcp_tool_use" {
			evType = "agent.mcp_tool_result"
			evBody, err = json.Marshal(struct {
				Record contracts.RawJSON `json:"record"`
			}{Record: contracts.RawJSON(recBytes)})
		} else {
			evType = "agent.tool_result"
			evBody, err = json.Marshal(struct {
				Record contracts.RawJSON `json:"record"`
			}{Record: contracts.RawJSON(recBytes)})
		}
		if err != nil {
			return err
		}
		if _, err := appendHead([]contracts.NewEvent{{
			Type:      evType,
			Affects:   "context",
			ToolUseID: pc.ID,
			Body:      evBody,
		}}); err != nil {
			return err
		}
	}

	return nil
}

// SettleBudgetReached atomically verifies ownership, settles thread terminal with stop_reason=budget_reached, and relays child feed to main.
func (l *MySQLSessionLog) SettleBudgetReached(ctx context.Context, ref contracts.ThreadRef, ownership contracts.Ownership) (bool, error) {
	var settled bool
	err := l.write(ctx, ref, func(tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		ok, err := l.holdsTx(ctx, tx, ref, ownership)
		if err != nil {
			return err
		}
		if !ok {
			return &OwnershipLostError{Ref: ref}
		}
		if _, err := SettleThreadTerminalTx(ctx, tx, appendHead, ref, contracts.SettleThreadTerminalOptions{
			WriteInterrupt: true,
			StopReason:     contracts.RawJSON(`{"type":"budget_reached"}`),
		}); err != nil {
			return err
		}
		settled = true
		return nil
	})
	return settled, err
}

// SettleUnownedYieldedOnBudgetReached settles unowned yielded non-grader threads (such as main awaiting children)
// in canonical lock order when a session hits budget_reached so yielded parents and segments do not stay wedged.
func (l *MySQLSessionLog) SettleUnownedYieldedOnBudgetReached(ctx context.Context, sessionID string) (int, error) {
	var count int
	var rings []contracts.Ring
	err := l.events.WithLockedTx(ctx, func(tx *sql.Tx, lockThread func(contracts.ThreadRef) (*EventTx, error)) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT thread_id FROM sessions
			 WHERE session_id = ? AND deleted_at IS NULL AND archived_at IS NULL
			   AND thread_id NOT LIKE 'ograd\_%' AND status = 'yielded'`,
			sessionID,
		)
		if err != nil {
			return err
		}
		var tids []string
		for rows.Next() {
			var tid string
			if err := rows.Scan(&tid); err != nil {
				_ = rows.Close()
				return err
			}
			if !contracts.IsGraderThreadID(tid) {
				tids = append(tids, tid)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		_ = rows.Close()
		if len(tids) == 0 {
			return nil
		}

		// LockRankSessions: non-main ASC, then main; include main at end if any child might relay thread feed.
		hasMain := false
		for _, tid := range tids {
			if tid == contracts.MainThreadID {
				hasMain = true
				break
			}
		}
		lockOrder := contracts.SortThreadsForLock(tids)
		if !hasMain {
			lockOrder = append(lockOrder, contracts.MainThreadID)
		}
		lockedTxs := make(map[string]*EventTx, len(lockOrder))
		for _, tid := range lockOrder {
			etx, lErr := lockThread(contracts.ThreadRef{SessionID: sessionID, ThreadID: tid})
			if lErr != nil {
				var tnf *ThreadNotFoundError
				if errors.As(lErr, &tnf) && !hasMain && tid == contracts.MainThreadID {
					continue
				}
				return lErr
			}
			lockedTxs[tid] = etx
		}

		nowMs, err := queryDBNowMs(ctx, tx)
		if err != nil {
			return err
		}
		for _, tid := range contracts.SortThreadsForLock(tids) {
			tTx := lockedTxs[tid]
			if tTx == nil {
				continue
			}
			head := tTx.Current()
			if head.Status != contracts.ThreadStatusYielded || head.ArchivedAt != nil || head.DeletedAt != nil {
				continue
			}
			var owner sql.NullString
			var leaseUntil sql.NullInt64
			lErr := tx.QueryRowContext(ctx,
				`SELECT owner, lease_until FROM run_leases WHERE session_id = ? AND thread_id = ? FOR UPDATE`,
				sessionID, tid,
			).Scan(&owner, &leaseUntil)
			if lErr != nil && !errors.Is(lErr, sql.ErrNoRows) {
				return lErr
			}
			if owner.Valid && owner.String != "" && (!leaseUntil.Valid || leaseUntil.Int64 > nowMs) {
				continue
			}
			tRef := contracts.ThreadRef{SessionID: sessionID, ThreadID: tid}
			var appended []contracts.StoredEvent
			appendHead := func(evs []contracts.NewEvent) ([]contracts.StoredEvent, error) {
				out, aErr := AppendAndAdvanceTx(ctx, tTx, evs)
				if aErr != nil {
					return nil, aErr
				}
				appended = append(appended, out...)
				return out, nil
			}
			if _, sErr := SettleThreadTerminalTx(ctx, tTx, appendHead, tRef, contracts.SettleThreadTerminalOptions{
				WriteInterrupt: true,
				StopReason:     contracts.RawJSON(`{"type":"budget_reached"}`),
			}); sErr != nil {
				return sErr
			}
			count++
			if len(appended) > 0 {
				rings = append(rings, ringFromHead(tTx.Current(), appended))
				if tid != contracts.MainThreadID {
					mainTx, feedAppended, fErr := writeThreadFeedTx(ctx, tTx, appended)
					if fErr != nil {
						return fErr
					}
					if mainTx != nil && len(feedAppended) > 0 {
						rings = append(rings, ringFromHead(mainTx.Current(), feedAppended))
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	if l.doorbell != nil {
		for _, rg := range rings {
			_ = l.doorbell.Notify(ctx, rg)
		}
	}
	return count, nil
}

func marshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSpace(buf.Bytes()), nil
}

// deliverTerminalReportOnChildStopTx relays canonical foreground tool results / background thread reports / grader failures
// to the parent thread inside the locked transaction so yielded parents wake with runnable state and zero busy-spin.
// Caller must invoke this while LockRankSessions is active (before LockRankRunLeases writes on main).
func deliverTerminalReportOnChildStopTx(
	ctx context.Context,
	childTx *EventTx,
	stopType string,
	statusText string,
	errMessage string,
	foregroundOnly bool,
) (*EventTx, []contracts.StoredEvent, error) {
	ref := childTx.Ref()
	if ref.ThreadID == contracts.MainThreadID {
		return nil, nil, nil
	}
	if contracts.IsGraderThreadID(ref.ThreadID) {
		if foregroundOnly {
			return nil, nil, nil
		}
		withoutPrefix := strings.TrimPrefix(ref.ThreadID, "ograd_")
		lastIdx := strings.LastIndex(withoutPrefix, "_")
		if lastIdx <= 0 {
			return nil, nil, nil
		}
		outcomeID := withoutPrefix[:lastIdx]
		var iter int
		if _, sErr := fmt.Sscanf(withoutPrefix[lastIdx+1:], "%d", &iter); sErr != nil || outcomeID == "" {
			return nil, nil, nil
		}
		mainRef := contracts.ThreadRef{SessionID: ref.SessionID, ThreadID: contracts.MainThreadID}
		mainTx, err := childTx.Lock(mainRef)
		if err != nil {
			return nil, nil, err
		}
		endKey := fmt.Sprintf("oee:%s:%d", outcomeID, iter)
		if existing, err := mainTx.ByDedupe(ctx, ref.SessionID, endKey); err != nil || existing != nil {
			return mainTx, nil, err
		}
		startID := ""
		if startEv, sErr := mainTx.ByDedupe(ctx, ref.SessionID, fmt.Sprintf("oes:%s:%d", outcomeID, iter)); sErr == nil && startEv != nil {
			startID = EventIDOf(startEv.Seq)
		}
		var used SessionUsageSnapshot
		if gRows, gErr := childTx.Read(ctx, ref, contracts.EventQuery{Types: []string{"span.model_request_end"}}); gErr == nil {
			for _, gev := range gRows {
				used.addEvent(gev)
			}
		}
		expl := errMessage
		if expl == "" {
			expl = fmt.Sprintf("The outcome grader stopped (%s).", stopType)
		}
		bodyBytes, _ := json.Marshal(map[string]any{
			"outcome_evaluation_start_id": startID,
			"outcome_id":                  outcomeID,
			"iteration":                   iter,
			"result":                      "failed",
			"explanation":                 expl,
			"usage":                       used.TokenUsage,
		})
		appended, err := AppendAndAdvanceTx(ctx, mainTx, []contracts.NewEvent{{
			Type:      "span.outcome_evaluation_end",
			DedupeKey: endKey,
			Body:      contracts.RawJSON(bodyBytes),
		}})
		return mainTx, appended, err
	}

	created, err := childTx.ByDedupe(ctx, ref.SessionID, contracts.DedupeThreadCreated(ref.ThreadID))
	if err != nil || created == nil {
		return nil, nil, err
	}
	var cMeta struct {
		ParentThreadID string `json:"parent_thread_id"`
		AgentName      string `json:"agent_name"`
		Foreground     bool   `json:"foreground"`
		ToolUseID      string `json:"tool_use_id"`
	}
	if json.Unmarshal(created.Body, &cMeta) != nil {
		return nil, nil, nil
	}
	if foregroundOnly && !cMeta.Foreground {
		return nil, nil, nil
	}
	parentID := cMeta.ParentThreadID
	if parentID == "" {
		parentID = contracts.MainThreadID
	}
	if contracts.CompareThreadLockOrder(ref.ThreadID, parentID) >= 0 {
		return nil, nil, nil
	}

	lim := 32
	acts, err := childTx.Read(ctx, ref, contracts.EventQuery{
		Types: []string{"agent.thread_message_received"},
		Order: "desc",
		Limit: &lim,
	})
	if err != nil {
		return nil, nil, err
	}
	var taskID, toolUseID, desc string
	for _, ev := range acts {
		var ab struct {
			TaskID      string `json:"task_id"`
			ToolUseID   string `json:"tool_use_id"`
			Description string `json:"description"`
		}
		if json.Unmarshal(ev.Body, &ab) == nil && ab.TaskID != "" {
			taskID = ab.TaskID
			toolUseID = ab.ToolUseID
			desc = ab.Description
			break
		}
	}
	if toolUseID == "" {
		toolUseID = cMeta.ToolUseID
	}

	parentRef := contracts.ThreadRef{SessionID: ref.SessionID, ThreadID: parentID}
	parentTx, err := childTx.Lock(parentRef)
	if err != nil {
		return nil, nil, err
	}

	if errMessage == "" {
		errMessage = fmt.Sprintf("The subagent stopped (%s).", stopType)
	}
	if cMeta.Foreground && toolUseID != "" {
		resKey := contracts.DedupeToolResult(toolUseID)
		if existing, err := parentTx.ByDedupe(ctx, ref.SessionID, resKey); err != nil || existing != nil {
			return parentTx, nil, err
		}
		taskAttr := ""
		if taskID != "" {
			taskAttr = fmt.Sprintf(` task_id="%s"`, taskID)
		}
		resultText := fmt.Sprintf("<task_error%s>\n%s\n</task_error>", taskAttr, errMessage)
		details := map[string]any{
			"agent_name":    cMeta.AgentName,
			"status":        statusText,
			"error_message": errMessage,
			"is_error":      true,
		}
		if taskID != "" {
			details["task_id"] = taskID
		}
		if cMeta.AgentName != "" {
			details["requested_agent_name"] = cMeta.AgentName
			details["resolved_agent_name"] = cMeta.AgentName
		}
		bodyMap := map[string]any{
			"from_session_thread_id": ref.ThreadID,
			"from_agent_name":        cMeta.AgentName,
			"content":                []map[string]any{{"type": "text", "text": errMessage}},
			"status":                 statusText,
			"text":                   resultText,
			"delivery":               "tool_result",
			"claim": map[string]any{
				"result": map[string]any{
					"tool_name": "task",
					"text":      resultText,
					"content":   []map[string]any{{"type": "text", "text": resultText}},
					"details":   details,
					"isError":   true,
				},
			},
		}
		if taskID != "" {
			bodyMap["task_id"] = taskID
		}
		bodyBytes, _ := marshalJSONNoEscape(bodyMap)
		appended, err := AppendAndAdvanceTx(ctx, parentTx, []contracts.NewEvent{{
			Type:      "agent.thread_message_received",
			DedupeKey: resKey,
			Body:      contracts.RawJSON(bodyBytes),
		}})
		return parentTx, appended, err
	}

	if !cMeta.Foreground && taskID != "" {
		reportKey := "trpt:" + taskID
		if existing, err := parentTx.ByDedupe(ctx, ref.SessionID, reportKey); err != nil || existing != nil {
			return parentTx, nil, err
		}
		descSuffix := ""
		if strings.TrimSpace(desc) != "" {
			descSuffix = " \u2014 " + strings.TrimSpace(desc)
		}
		textVal := fmt.Sprintf("<background-task-finished>\nThese background tasks you started have finished since you last looked. Read each\none's result with the `task_output` tool (by task_id) and report what's relevant to\nthe user. This notice will not repeat for these tasks.\n  - %s [%s]%s\n</background-task-finished>", taskID, statusText, descSuffix)
		bodyMap := map[string]any{
			"from_session_thread_id": ref.ThreadID,
			"from_agent_name":        cMeta.AgentName,
			"content":                []map[string]any{{"type": "text", "text": textVal}},
			"task_id":                taskID,
			"status":                 statusText,
			"text":                   textVal,
			"delivery":               "message",
		}
		if desc != "" {
			bodyMap["description"] = desc
		}
		bodyBytes, _ := marshalJSONNoEscape(bodyMap)
		appended, err := AppendAndAdvanceTx(ctx, parentTx, []contracts.NewEvent{{
			Type:      "agent.thread_message_received",
			DedupeKey: reportKey,
			Body:      contracts.RawJSON(bodyBytes),
		}})
		return parentTx, appended, err
	}
	return parentTx, nil, nil
}
