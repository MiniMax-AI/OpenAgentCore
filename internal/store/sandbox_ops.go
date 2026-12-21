package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// The sandbox_ops table is the transport of the sandbox_ops.v1 channel: fine-grained file and
// process operations of an engine (mcode) whose tools are built from them, carried between the
// runner and the session's worker. It is transport only. No recovery decision reads it, and any
// row may be deleted at any time without changing an outcome: a call's facts live in the event
// log (req:, dlv:, res:), and a closed call's rows are dropped in the res: transaction
// (insertToolResultTx). The journal that lets a re-run re-attach to a live execution lives in the
// worker, not here.

const (
	sandboxOpQueued    = "queued"
	sandboxOpDelivered = "delivered"
	sandboxOpDone      = "done"
)

// ErrNoSandbox is returned by EnqueueSandboxOp for a session operation (no tool_use_id) when no
// work item is running to execute it. The caller maps it to the channel's no_sandbox reply.
var ErrNoSandbox = errors.New("no running sandbox for session operation")

// SandboxOpRequest is one operation the runner enqueues on behalf of a drive.
type SandboxOpRequest struct {
	ToolUseID string            // "" for a session operation (artifact or image write)
	Seq       int               // the call's operation counter, from the gate's run scope
	Kind      string            // stat | readFile | readFileChunk | writeFile | ... | exec
	Args      contracts.RawJSON // operation arguments, opaque to OAC
}

// SandboxOp is a transport row as stored.
type SandboxOp struct {
	OpID       string
	SessionID  string
	ThreadID   string
	ToolUseID  string
	Seq        int
	Kind       string
	Args       contracts.RawJSON
	Journal    bool
	State      string
	Generation *int64
	Cancel     bool
	Result     contracts.RawJSON
}

func newSandboxOpID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return "sop_" + hex.EncodeToString(b[:])
}

func scanSandboxOp(scan func(dest ...any) error) (SandboxOp, error) {
	var (
		op      SandboxOp
		args    sql.NullString
		gen     sql.NullInt64
		journal int
		cancel  int
		result  sql.NullString
	)
	if err := scan(&op.OpID, &op.SessionID, &op.ThreadID, &op.ToolUseID, &op.Seq, &op.Kind,
		&args, &journal, &op.State, &gen, &cancel, &result); err != nil {
		return SandboxOp{}, err
	}
	op.Args = contracts.RawJSON(args.String)
	op.Journal = journal != 0
	op.Cancel = cancel != 0
	if gen.Valid {
		g := gen.Int64
		op.Generation = &g
	}
	if result.Valid {
		op.Result = contracts.RawJSON(result.String)
	}
	return op, nil
}

const sandboxOpCols = "op_id, session_id, thread_id, tool_use_id, seq, kind, args, journal, state, generation, cancel, result"

// EnqueueSandboxOp records one operation of an open, released tool call (or a session operation)
// as queued, guarded by the drive's run lease on ref. It needs the call requested (req:<id>),
// released (allow, or ask with a cfm allow) and not yet closed (no res:<id>); otherwise it returns
// ToolCallClosedError (closed) or InvalidInputError. A session operation (empty tool_use_id) needs
// a running work item, else ErrNoSandbox. journal is set when the call is open and not idempotent,
// so the worker keeps that call's operations for a re-run to re-attach to. It returns the new op's
// id.
func (l *MySQLSessionLog) EnqueueSandboxOp(ctx context.Context, ref contracts.ThreadRef, ownership *contracts.Ownership, req SandboxOpRequest) (string, error) {
	opID := newSandboxOpID()
	err := l.write(ctx, ref, func(tx *EventTx, _ func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		if err := l.guardTx(ctx, tx, ref, ownership); err != nil {
			return err
		}
		journal, err := l.checkSandboxCallTx(ctx, tx, ref, req.ToolUseID)
		if err != nil {
			return err
		}
		nowMs, err := tx.Now(ctx)
		if err != nil {
			return err
		}
		return insertSandboxOpTx(ctx, tx.SQLTx(), opID, ref, req, journal, nowMs)
	})
	if err != nil {
		return "", err
	}
	l.ringSession(ctx, ref.SessionID)
	return opID, nil
}

// checkSandboxCallTx validates that an operation may be enqueued for its call and returns whether
// the call is journaled (open, not idempotent). A session operation (empty tool_use_id) needs a
// running work item. A tool operation needs the call requested on this thread, released and not
// closed; otherwise ToolCallClosedError (closed or denied) or InvalidInputError.
func (l *MySQLSessionLog) checkSandboxCallTx(ctx context.Context, tx *EventTx, ref contracts.ThreadRef, toolUseID string) (bool, error) {
	if toolUseID == "" {
		nowMs, err := tx.Now(ctx)
		if err != nil {
			return false, err
		}
		running, err := workIsRunningTx(ctx, tx.SQLTx(), ref.SessionID, nowMs)
		if err != nil {
			return false, err
		}
		if !running {
			return false, ErrNoSandbox
		}
		return false, nil
	}
	use, err := tx.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolUse(toolUseID))
	if err != nil {
		return false, err
	}
	if use == nil || use.ThreadID != ref.ThreadID {
		return false, &InvalidInputError{Message: fmt.Sprintf("Tool call %s is not requested on this thread.", toolUseID)}
	}
	res, err := tx.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolResult(toolUseID))
	if err != nil {
		return false, err
	}
	if res != nil {
		return false, &ToolCallClosedError{Ref: ref, ToolUseID: toolUseID}
	}
	b := parseToolUseBody(use.Body)
	if b.EvaluatedPermission == "deny" {
		return false, &ToolCallClosedError{Ref: ref, ToolUseID: toolUseID}
	}
	released := b.EvaluatedPermission != "ask"
	if b.EvaluatedPermission == "ask" {
		conf, err := tx.ByDedupe(ctx, ref.SessionID, contracts.DedupeConfirmation(ref.ThreadID, toolUseID))
		if err != nil {
			return false, err
		}
		if conf != nil {
			var cb struct {
				Result string `json:"result"`
			}
			_ = json.Unmarshal(conf.Body, &cb)
			if cb.Result == "deny" {
				return false, &ToolCallClosedError{Ref: ref, ToolUseID: toolUseID}
			}
			released = cb.Result == "allow"
		}
	}
	if !released {
		return false, &InvalidInputError{Message: fmt.Sprintf("Tool call %s is not released for execution.", toolUseID)}
	}
	name := b.ToolName
	if name == "" {
		name = b.Name
	}
	var dispatchIdem *bool
	if b.Dispatch != nil {
		dispatchIdem = b.Dispatch.Idempotent
	}
	return !l.isToolIdempotentForSession(ctx, ref.SessionID, name, dispatchIdem), nil
}

func insertSandboxOpTx(ctx context.Context, tx *sql.Tx, opID string, ref contracts.ThreadRef, req SandboxOpRequest, journal bool, nowMs int64) error {
	args := req.Args
	if len(args) == 0 {
		args = contracts.RawJSON("{}")
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO sandbox_ops (op_id, session_id, thread_id, tool_use_id, seq, kind, args, journal, state, generation, cancel, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, 0, ?, ?)`,
		opID, ref.SessionID, ref.ThreadID, req.ToolUseID, req.Seq, req.Kind, string(args), boolToInt(journal), sandboxOpQueued, nowMs, nowMs,
	)
	return err
}

func (l *MySQLSessionLog) ringSession(ctx context.Context, sessionID string) {
	if l.doorbell != nil {
		_ = l.doorbell.Notify(ctx, contracts.Ring{SessionID: sessionID})
	}
}

// SandboxOpAcquire is the outcome of acquiring an operation: either it is already done (State done,
// Result set to the stored {result} or {error} payload), its call is closed (State closed), or it
// is queued or re-attached and the caller waits on OpID (State pending).
type SandboxOpAcquire struct {
	State  string // done | pending | closed
	OpID   string
	Result contracts.RawJSON
}

// AcquireSandboxOp enqueues one operation of a call, or re-attaches to the row the live sandbox
// already ran or is running for the same (tool_use_id, seq), run-lease guarded. A done row is
// returned at once. A closed call (res:) returns closed. A row delivered to a generation that is no
// longer current is re-enqueued when the call is idempotent (journal=0), or kept pending when it is
// journaled (takeover closes the call). It never creates a second live row for one key.
func (l *MySQLSessionLog) AcquireSandboxOp(ctx context.Context, ref contracts.ThreadRef, ownership *contracts.Ownership, req SandboxOpRequest) (SandboxOpAcquire, error) {
	var out SandboxOpAcquire
	err := l.write(ctx, ref, func(tx *EventTx, _ func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		out = SandboxOpAcquire{}
		if err := l.guardTx(ctx, tx, ref, ownership); err != nil {
			return err
		}
		journal, err := l.checkSandboxCallTx(ctx, tx, ref, req.ToolUseID)
		if err != nil {
			return err
		}
		nowMs, err := tx.Now(ctx)
		if err != nil {
			return err
		}
		// Session operations are idempotent writes with no re-attach: always a fresh row.
		if req.ToolUseID == "" {
			opID := newSandboxOpID()
			if err := insertSandboxOpTx(ctx, tx.SQLTx(), opID, ref, req, false, nowMs); err != nil {
				return err
			}
			out = SandboxOpAcquire{State: "pending", OpID: opID}
			return nil
		}
		currentGen, _, err := workGenerationTx(ctx, tx.SQLTx(), ref.SessionID)
		if err != nil {
			return err
		}
		rows, err := lockCallOpsTx(ctx, tx.SQLTx(), ref.SessionID, req.ToolUseID, req.Seq)
		if err != nil {
			return err
		}
		var staleJournaled *SandboxOp
		for i := range rows {
			op := &rows[i]
			switch {
			case op.State == sandboxOpDone:
				out = SandboxOpAcquire{State: sandboxOpDone, OpID: op.OpID, Result: op.Result}
				return nil
			case op.State == sandboxOpQueued:
				out = SandboxOpAcquire{State: "pending", OpID: op.OpID}
				return nil
			case op.State == sandboxOpDelivered && op.Generation != nil && *op.Generation == currentGen:
				out = SandboxOpAcquire{State: "pending", OpID: op.OpID}
				return nil
			case op.State == sandboxOpDelivered && op.Journal:
				staleJournaled = op
			}
		}
		if staleJournaled != nil {
			// The live execution died with its generation; takeover closes the call. Wait on the
			// same row rather than running the command again.
			out = SandboxOpAcquire{State: "pending", OpID: staleJournaled.OpID}
			return nil
		}
		opID := newSandboxOpID()
		if err := insertSandboxOpTx(ctx, tx.SQLTx(), opID, ref, req, journal, nowMs); err != nil {
			return err
		}
		out = SandboxOpAcquire{State: "pending", OpID: opID}
		return nil
	})
	if err != nil {
		return SandboxOpAcquire{}, err
	}
	if out.State == "pending" {
		l.ringSession(ctx, ref.SessionID)
	}
	return out, nil
}

func workGenerationTx(ctx context.Context, tx *sql.Tx, sessionID string) (int64, bool, error) {
	var (
		gen   int64
		state string
	)
	err := tx.QueryRowContext(ctx, `SELECT generation, state FROM work WHERE session_id = ?`, sessionID).Scan(&gen, &state)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return gen, state != string(contracts.WorkStateStopped), nil
}

func lockCallOpsTx(ctx context.Context, tx *sql.Tx, sessionID, toolUseID string, seq int) ([]SandboxOp, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT `+sandboxOpCols+` FROM sandbox_ops WHERE session_id = ? AND tool_use_id = ? AND seq = ? ORDER BY created_at, op_id FOR UPDATE`,
		sessionID, toolUseID, seq,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SandboxOp
	for rows.Next() {
		op, err := scanSandboxOp(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

func workIsRunningTx(ctx context.Context, tx *sql.Tx, sessionID string, nowMs int64) (bool, error) {
	var (
		state      string
		leaseUntil sql.NullInt64
	)
	err := tx.QueryRowContext(ctx,
		`SELECT state, lease_until FROM work WHERE session_id = ?`, sessionID,
	).Scan(&state, &leaseUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return state != string(contracts.WorkStateStopped) && leaseUntil.Valid && leaseUntil.Int64 > nowMs, nil
}

// ClaimSandboxOps claims every queued operation of a session for the worker that holds the work
// lease (ownership). It sets each to delivered with the claiming generation, and for the first
// operation of a tool call it appends dlv:<id> once with that generation, in the same
// transaction, so OAC's SandboxPending and takeover see the call as delivered. A claim by a stale
// generation is fenced (OwnershipLostError).
func (l *MySQLSessionLog) ClaimSandboxOps(ctx context.Context, sessionID string, ownership *contracts.Ownership) ([]SandboxOp, error) {
	var claimed []SandboxOp
	err := l.events.WithLockedTx(ctx, func(dbTx *sql.Tx, lockThread func(contracts.ThreadRef) (*EventTx, error)) error {
		claimed = nil
		threads, err := queuedOpThreads(ctx, dbTx, sessionID)
		if err != nil {
			return err
		}
		// Lock every thread with queued operations, plus main, in canonical lock order
		// (non-main ascending, then main) before the work row the guard locks.
		if !containsString(threads, contracts.MainThreadID) {
			threads = append(threads, contracts.MainThreadID)
		}
		contracts.SortThreadsForLock(threads)
		txByThread := make(map[string]*EventTx, len(threads))
		for _, tid := range contracts.SortThreadsForLock(threads) {
			tx, err := lockThread(contracts.ThreadRef{SessionID: sessionID, ThreadID: tid})
			if err != nil {
				return err
			}
			txByThread[tid] = tx
		}
		mainTx := txByThread[contracts.MainThreadID]
		if err := l.guardTx(ctx, mainTx, contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}, ownership); err != nil {
			return err
		}
		nowMs, err := mainTx.Now(ctx)
		if err != nil {
			return err
		}
		rows, err := dbTx.QueryContext(ctx,
			`SELECT `+sandboxOpCols+` FROM sandbox_ops WHERE session_id = ? AND state = ? ORDER BY created_at, op_id FOR UPDATE`,
			sessionID, sandboxOpQueued,
		)
		if err != nil {
			return err
		}
		var pending []SandboxOp
		for rows.Next() {
			op, err := scanSandboxOp(rows.Scan)
			if err != nil {
				rows.Close()
				return err
			}
			pending = append(pending, op)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		rows.Close()

		gen := ownership.Generation
		for i := range pending {
			op := &pending[i]
			if _, err := dbTx.ExecContext(ctx,
				`UPDATE sandbox_ops SET state = ?, generation = ?, updated_at = ? WHERE op_id = ?`,
				sandboxOpDelivered, gen, nowMs, op.OpID,
			); err != nil {
				return err
			}
			op.State = sandboxOpDelivered
			op.Generation = &gen
			if op.ToolUseID == "" {
				claimed = append(claimed, *op)
				continue
			}
			tx := txByThread[op.ThreadID]
			if tx == nil {
				return &InvalidInputError{Message: fmt.Sprintf("operation %s names thread %s with no locked head", op.OpID, op.ThreadID)}
			}
			dlv, err := tx.ByDedupe(ctx, sessionID, contracts.DedupeSandboxDelivered(op.ToolUseID))
			if err != nil {
				return err
			}
			if dlv == nil {
				body, err := json.Marshal(struct {
					ToolUseID  string `json:"tool_use_id"`
					Generation int64  `json:"generation"`
				}{ToolUseID: op.ToolUseID, Generation: gen})
				if err != nil {
					return err
				}
				if _, err := AppendAndAdvanceTx(ctx, tx, []contracts.NewEvent{{
					Type:      "session.sandbox_delivered",
					DedupeKey: contracts.DedupeSandboxDelivered(op.ToolUseID),
					ToolUseID: op.ToolUseID,
					Body:      contracts.RawJSON(body),
				}}); err != nil {
					return err
				}
			}
			claimed = append(claimed, *op)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return claimed, nil
}

// PutSandboxOpResult records the result the worker reported for one operation, guarded by the work
// lease. It returns "accepted", or "dropped" when the row is gone (its call was closed). An
// EDIVERGED error on a journaled operation also closes its call with an unknown_outcome result in
// the same transaction, so OAC stays the only author of unknown_outcome. It rings the doorbell so
// a waiter wakes.
func (l *MySQLSessionLog) PutSandboxOpResult(ctx context.Context, ownership *contracts.Ownership, opID string, result contracts.RawJSON) (string, error) {
	resJSON, err := contracts.MarshalPreservingRaw(result)
	if err != nil {
		return "", &InvalidInputError{Message: fmt.Sprintf("invalid sandbox op result JSON: %v", err)}
	}
	// Peek the row's session and thread without a lock so the locks are taken in order.
	var sessionID, threadID, toolUseID string
	var journal int
	err = l.events.DB().QueryRowContext(ctx,
		`SELECT session_id, thread_id, tool_use_id, journal FROM sandbox_ops WHERE op_id = ?`, opID,
	).Scan(&sessionID, &threadID, &toolUseID, &journal)
	if errors.Is(err, sql.ErrNoRows) {
		return "dropped", nil
	}
	if err != nil {
		return "", err
	}

	outcome := "accepted"
	err = l.events.WithLockedTx(ctx, func(dbTx *sql.Tx, lockThread func(contracts.ThreadRef) (*EventTx, error)) error {
		outcome = "accepted"
		threads := []string{contracts.MainThreadID}
		if threadID != "" && threadID != contracts.MainThreadID {
			threads = append(threads, threadID)
		}
		txByThread := make(map[string]*EventTx, len(threads))
		for _, tid := range contracts.SortThreadsForLock(threads) {
			tx, err := lockThread(contracts.ThreadRef{SessionID: sessionID, ThreadID: tid})
			if err != nil {
				return err
			}
			txByThread[tid] = tx
		}
		mainTx := txByThread[contracts.MainThreadID]
		if err := l.guardTx(ctx, mainTx, contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}, ownership); err != nil {
			return err
		}
		nowMs, err := mainTx.Now(ctx)
		if err != nil {
			return err
		}
		var exists string
		err = dbTx.QueryRowContext(ctx, `SELECT state FROM sandbox_ops WHERE op_id = ? FOR UPDATE`, opID).Scan(&exists)
		if errors.Is(err, sql.ErrNoRows) {
			outcome = "dropped"
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := dbTx.ExecContext(ctx,
			`UPDATE sandbox_ops SET state = ?, result = ?, updated_at = ? WHERE op_id = ?`,
			sandboxOpDone, string(resJSON), nowMs, opID,
		); err != nil {
			return err
		}
		if journal != 0 && toolUseID != "" && resultErrorCode(resJSON) == "EDIVERGED" {
			callTx := txByThread[threadID]
			if callTx == nil {
				callTx = mainTx
			}
			use, err := callTx.ByDedupe(ctx, sessionID, contracts.DedupeToolUse(toolUseID))
			if err != nil {
				return err
			}
			name := ""
			if use != nil {
				b := parseToolUseBody(use.Body)
				if name = b.ToolName; name == "" {
					name = b.Name
				}
			}
			appendHead := func(batch []contracts.NewEvent) ([]contracts.StoredEvent, error) {
				return AppendAndAdvanceTx(ctx, callTx, batch)
			}
			if _, err := insertToolResultTx(ctx, callTx, appendHead, toolUseID, UnknownOutcomeResult(name, toolUseID, "replay_diverged")); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if outcome == "accepted" && l.doorbell != nil {
		_ = l.doorbell.Notify(ctx, contracts.Ring{SessionID: sessionID})
	}
	return outcome, nil
}

// ReadSandboxOp returns one operation's current row, or nil when it is gone (its call closed). It
// takes no lock and guards nothing: it is the poll a waiter uses between doorbell rings.
func (l *MySQLSessionLog) ReadSandboxOp(ctx context.Context, opID string) (*SandboxOp, error) {
	op, err := scanSandboxOp(l.events.DB().QueryRowContext(ctx,
		`SELECT `+sandboxOpCols+` FROM sandbox_ops WHERE op_id = ?`, opID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &op, nil
}

// A requires_action idle leaves the turn open. Like IsClosureEvent, ignore
// in-place notices when finding the latest real idle for each thread.
const sandboxThreadIdle = `s.status = 'idle' AND s.sandbox_pending = 0 AND s.wake_at IS NULL
	AND COALESCE((SELECT JSON_UNQUOTE(JSON_EXTRACT(e.body, '$.stop_reason.type'))
		FROM events e WHERE e.session_id=s.session_id AND e.thread_id=s.thread_id
		AND e.type = 'session.status_idle' AND COALESCE(JSON_UNQUOTE(JSON_EXTRACT(e.body, '$.in_place')), 'false') <> 'true'
		ORDER BY e.seq DESC LIMIT 1), '') <> 'requires_action'`

const pendingSandboxOp = `(state = 'queued' OR (state = 'delivered' AND generation = ?))`

// sandboxIdleMs counts from the last event of the last thread to finish. An empty
// worker poll alone says nothing about model calls or other threads of the session.
func sandboxIdleMs(ctx context.Context, db queryRunner, claims *WorkTokenClaims) (int64, error) {
	var idle int64
	err := db.QueryRowContext(ctx, `
		SELECT IF(MIN(`+sandboxThreadIdle+`)
		       AND NOT EXISTS (SELECT 1 FROM sandboxes WHERE session_id = ? AND outputs_pending <> 0)
		       AND NOT EXISTS (SELECT 1 FROM sandbox_ops WHERE session_id = ? AND `+pendingSandboxOp+`),
		       GREATEST(0, `+nowMsSQL+` - MAX(last_created_at)), 0)
		FROM sessions s WHERE session_id = ? AND archived_at IS NULL AND deleted_at IS NULL`,
		claims.SessionID, claims.SessionID, claims.Generation, claims.SessionID).Scan(&idle)
	return idle, err
}

// SandboxOpsPeek summarizes a session's transport rows for the worker's long poll, in one read:
// how many are queued to claim, which delivered rows the current generation should kill (cancel
// set), and whether any operation is still pending. Completed artifact writes can
// remain readable after a turn and must not keep the worker alive.
type SandboxOpsPeek struct {
	Queued  int
	Cancels []string
	Any     bool
}

// PeekSandboxOps reads a session's transport rows without a lock. It is the worker poll's cheap
// check before it claims.
func (l *MySQLSessionLog) PeekSandboxOps(ctx context.Context, sessionID string, generation int64) (SandboxOpsPeek, error) {
	rows, err := l.events.DB().QueryContext(ctx,
		`SELECT state, cancel, op_id FROM sandbox_ops WHERE session_id = ? AND `+pendingSandboxOp, sessionID, generation)
	if err != nil {
		return SandboxOpsPeek{}, err
	}
	defer rows.Close()
	var out SandboxOpsPeek
	for rows.Next() {
		var (
			state  string
			cancel int
			opID   string
		)
		if err := rows.Scan(&state, &cancel, &opID); err != nil {
			return SandboxOpsPeek{}, err
		}
		out.Any = true
		if state == sandboxOpQueued {
			out.Queued++
		}
		if state == sandboxOpDelivered && cancel != 0 {
			out.Cancels = append(out.Cancels, opID)
		}
	}
	return out, rows.Err()
}

// FindSandboxOpsByCall returns the rows of one (tool_use_id, seq) of a session, oldest first, so
// the runner can decide whether to re-attach, re-enqueue or report the call closed.
func (l *MySQLSessionLog) FindSandboxOpsByCall(ctx context.Context, sessionID, toolUseID string, seq int) ([]SandboxOp, error) {
	rows, err := l.events.DB().QueryContext(ctx,
		`SELECT `+sandboxOpCols+` FROM sandbox_ops WHERE session_id = ? AND tool_use_id = ? AND seq = ? ORDER BY created_at, op_id`,
		sessionID, toolUseID, seq,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SandboxOp
	for rows.Next() {
		op, err := scanSandboxOp(rows.Scan)
		if err != nil {
			return nil, err
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

// CancelSandboxOp sets the cancel flag on an operation of a call, guarded by the drive's run
// lease. The worker reads the flag on its next poll and kills the operation's process group.
func (l *MySQLSessionLog) CancelSandboxOp(ctx context.Context, ref contracts.ThreadRef, ownership *contracts.Ownership, toolUseID string, seq int) error {
	err := l.write(ctx, ref, func(tx *EventTx, _ func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		if err := l.guardTx(ctx, tx, ref, ownership); err != nil {
			return err
		}
		nowMs, err := tx.Now(ctx)
		if err != nil {
			return err
		}
		_, err = tx.SQLTx().ExecContext(ctx,
			`UPDATE sandbox_ops SET cancel = 1, updated_at = ? WHERE session_id = ? AND tool_use_id = ? AND seq = ?`,
			nowMs, ref.SessionID, toolUseID, seq,
		)
		return err
	})
	if err != nil {
		return err
	}
	l.ringSession(ctx, ref.SessionID)
	return nil
}

// SweepSandboxOps deletes rows older than olderThanMs and rows of deleted sessions. It changes no
// outcome: the table is transport only.
func (l *MySQLSessionLog) SweepSandboxOps(ctx context.Context, olderThanMs int64) (int64, error) {
	var total int64
	res, err := l.events.DB().ExecContext(ctx, `DELETE FROM sandbox_ops WHERE updated_at < ?`, olderThanMs)
	if err != nil {
		return total, err
	}
	if n, err := res.RowsAffected(); err == nil {
		total += n
	}
	res, err = l.events.DB().ExecContext(ctx,
		`DELETE FROM sandbox_ops WHERE session_id IN (SELECT session_id FROM session_metadata WHERE deleted_at IS NOT NULL)`)
	if err != nil {
		return total, err
	}
	if n, err := res.RowsAffected(); err == nil {
		total += n
	}
	return total, nil
}

func resultErrorCode(result contracts.RawJSON) string {
	var b struct {
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(result, &b) != nil || b.Error == nil {
		return ""
	}
	return b.Error.Code
}

func queuedOpThreads(ctx context.Context, tx *sql.Tx, sessionID string) ([]string, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT DISTINCT thread_id FROM sandbox_ops WHERE session_id = ? AND state = ?`, sessionID, sandboxOpQueued)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err != nil {
			return nil, err
		}
		out = append(out, tid)
	}
	return out, rows.Err()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func containsString(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}
