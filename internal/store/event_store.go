package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
	"github.com/go-sql-driver/mysql"
)

const headSelectCols = "last_seq, last_created_at, context_seq, base_seq, settled_seq, status, external_status, wake_at, sandbox_pending, archived_at, deleted_at"

// HeadPatch updates only explicit hot columns on a thread head row.
type HeadPatch struct {
	SettledSeq     *int64
	Status         *contracts.ThreadStatus
	WakeAtSet      bool
	WakeAt         *int64
	SandboxPending *int
	ExternalStatus *string
}

// EventStore implements transactional MySQL 8 append-only event storage with
// per-thread pessimistic row locking and byte-identical raw JSON bodies.
type EventStore struct {
	db     *sql.DB
	outbox *OutboxStore
	clock  func() int64
}

// NewEventStore wraps a configured MySQL 8 database pool. Optional clock overrides
// DB time in deterministic tests.
func NewEventStore(db *sql.DB, clock ...func() int64) *EventStore {
	var clk func() int64
	if len(clock) > 0 {
		clk = clock[0]
	}
	return &EventStore{db: db, clock: clk}
}

// DB returns the underlying *sql.DB pool for coordinated same-DB stores.
func (s *EventStore) DB() *sql.DB { return s.db }

// SetOutbox attaches an OutboxStore for same-transaction webhook enqueuing & post-commit wakeups.
func (s *EventStore) SetOutbox(o *OutboxStore) { s.outbox = o }

// Now implements contracts.EventReader.
func (s *EventStore) Now(ctx context.Context) (int64, error) {
	if s.clock != nil {
		return s.clock(), nil
	}
	return queryDBNowMs(ctx, s.db)
}

// CreateThread idempotently creates the thread head row and matching run_leases row.
func (s *EventStore) CreateThread(ctx context.Context, ref contracts.ThreadRef) error {
	if ref.SessionID == "" || ref.ThreadID == "" || strings.TrimSpace(ref.SessionID) != ref.SessionID || strings.TrimSpace(ref.ThreadID) != ref.ThreadID {
		return &InvalidInputError{Message: "sessionId and threadId must be non-empty without leading or trailing whitespace"}
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO sessions (session_id, thread_id) VALUES (?, ?)
		 ON DUPLICATE KEY UPDATE session_id = session_id`,
		ref.SessionID, ref.ThreadID,
	); err != nil {
		return err
	}
	if !contracts.IsGraderThreadID(ref.ThreadID) {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO run_leases (session_id, thread_id) VALUES (?, ?)
			 ON DUPLICATE KEY UPDATE session_id = session_id`,
			ref.SessionID, ref.ThreadID,
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Head returns the thread's current head row, or (nil, nil) if not found.
func (s *EventStore) Head(ctx context.Context, ref contracts.ThreadRef) (*contracts.ThreadHead, error) {
	head, _, err := scanHeadRow(ctx, s.db, ref, false)
	return head, err
}

// Read returns matching events ordered by seq. Empty non-nil q.Types returns no events.
func (s *EventStore) Read(ctx context.Context, ref contracts.ThreadRef, q contracts.EventQuery) ([]contracts.StoredEvent, error) {
	return readEvents(ctx, s.db, ref, q)
}

// ReadSeqs performs point lookups by sequence number, ordered ascending by seq.
func (s *EventStore) ReadSeqs(ctx context.Context, ref contracts.ThreadRef, seqs []int64) ([]contracts.StoredEvent, error) {
	return readSeqs(ctx, s.db, ref, seqs)
}

// ByDedupe returns the unique event within sessionID for dedupeKey, or (nil, nil).
func (s *EventStore) ByDedupe(ctx context.Context, sessionID, dedupeKey string) (*contracts.StoredEvent, error) {
	return byDedupe(ctx, s.db, sessionID, dedupeKey)
}

// ThreadIDs returns all thread IDs belonging to sessionID, ordered ascending.
func (s *EventStore) ThreadIDs(ctx context.Context, sessionID string) ([]string, error) {
	return threadIDs(ctx, s.db, sessionID)
}

// WithLockedTx runs fn inside a READ COMMITTED transaction and supplies lockThread to
// lock session thread rows in canonical order (after any session_metadata lock, before run_leases/work).
func (s *EventStore) WithLockedTx(ctx context.Context, fn func(dbTx *sql.Tx, lockThread func(contracts.ThreadRef) (*EventTx, error)) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var postCommitIDs []int64
	locked := make(map[string]*EventTx)
	var open func(target contracts.ThreadRef) (*EventTx, error)
	open = func(target contracts.ThreadRef) (*EventTx, error) {
		key := lockKey(target)
		if existing, ok := locked[key]; ok {
			return existing, nil
		}
		head, meta, err := scanHeadRow(ctx, tx, target, true)
		if err != nil {
			return nil, err
		}
		if head == nil {
			return nil, &ThreadNotFoundError{Ref: target}
		}
		etx := &EventTx{
			store:         s,
			tx:            tx,
			ref:           target,
			current:       *head,
			lastCreatedAt: meta.lastCreatedAt,
			lockedNowMs:   meta.nowMs,
			openFn:        open,
			locked:        locked,
			recordOutbox:  func(ids ...int64) { postCommitIDs = append(postCommitIDs, ids...) },
		}
		locked[key] = etx
		return etx, nil
	}

	if err := fn(tx, open); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	if s.outbox != nil && len(postCommitIDs) > 0 {
		s.outbox.Notify(postCommitIDs...)
	}
	return nil
}

// Write runs fn inside a READ COMMITTED transaction after locking ref's head row FOR UPDATE.
func (s *EventStore) Write(ctx context.Context, ref contracts.ThreadRef, fn func(tx *EventTx) error) error {
	return s.WithLockedTx(ctx, func(_ *sql.Tx, lockThread func(contracts.ThreadRef) (*EventTx, error)) error {
		rootTx, err := lockThread(ref)
		if err != nil {
			return err
		}
		return fn(rootTx)
	})
}

// EventTx is an active transaction bound to a locked thread head row.
type EventTx struct {
	store         *EventStore
	tx            *sql.Tx
	ref           contracts.ThreadRef
	current       contracts.ThreadHead
	lastCreatedAt int64
	lockedNowMs   int64
	openFn        func(contracts.ThreadRef) (*EventTx, error)
	locked        map[string]*EventTx
	recordOutbox  func(ids ...int64)
}

func lockKey(ref contracts.ThreadRef) string { return ref.SessionID + "\x00" + ref.ThreadID }

// holds reports whether the transaction has locked other's head row.
func (t *EventTx) holds(other contracts.ThreadRef) bool {
	_, ok := t.locked[lockKey(other)]
	return ok
}

func (t *EventTx) Ref() contracts.ThreadRef         { return t.ref }
func (t *EventTx) SQLTx() *sql.Tx                   { return t.tx }
func (t *EventTx) Current() contracts.ThreadHead    { return t.current }
func (t *EventTx) Lock(other contracts.ThreadRef) (*EventTx, error) { return t.openFn(other) }
func (t *EventTx) AddPostCommitOutboxIDs(ids ...int64) {
	if t.recordOutbox != nil && len(ids) > 0 {
		t.recordOutbox(ids...)
	}
}

func (t *EventTx) Now(ctx context.Context) (int64, error) {
	if t.store.clock != nil {
		return t.store.clock(), nil
	}
	return t.lockedNowMs, nil
}

func (t *EventTx) Head(ctx context.Context, other contracts.ThreadRef) (*contracts.ThreadHead, error) {
	head, _, err := scanHeadRow(ctx, t.tx, other, false)
	return head, err
}

func (t *EventTx) Read(ctx context.Context, other contracts.ThreadRef, q contracts.EventQuery) ([]contracts.StoredEvent, error) {
	return readEvents(ctx, t.tx, other, q)
}

func (t *EventTx) ReadSeqs(ctx context.Context, other contracts.ThreadRef, seqs []int64) ([]contracts.StoredEvent, error) {
	return readSeqs(ctx, t.tx, other, seqs)
}

func (t *EventTx) ByDedupe(ctx context.Context, sessionID, dedupeKey string) (*contracts.StoredEvent, error) {
	return byDedupe(ctx, t.tx, sessionID, dedupeKey)
}

func (t *EventTx) ThreadIDs(ctx context.Context, sessionID string) ([]string, error) {
	return threadIDs(ctx, t.tx, sessionID)
}

// Append validates raw JSON payloads, assigns contiguous seqs and monotonic timestamps,
// inserts events atomically, and updates head pointers.
func (t *EventTx) Append(ctx context.Context, batch []contracts.NewEvent) ([]contracts.StoredEvent, error) {
	if len(batch) == 0 {
		return []contracts.StoredEvent{}, nil
	}
	nowMs, err := t.Now(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]contracts.StoredEvent, 0, len(batch))
	placeholders := make([]string, 0, len(batch))
	args := make([]any, 0, len(batch)*9)
	head := t.current
	lastCreated := t.lastCreatedAt

	for _, ev := range batch {
		rawBody := ev.Body
		if len(strings.TrimSpace(string(rawBody))) == 0 {
			rawBody = contracts.RawJSON(`{}`)
		}
		rawBody, err := contracts.MarshalPreservingRaw(rawBody)
		if err != nil {
			return nil, &InvalidInputError{Message: fmt.Sprintf("invalid JSON in event %q body: %v", ev.Type, err)}
		}
		seq := head.LastSeq + 1
		if nowMs > lastCreated {
			lastCreated = nowMs
		}
		eventID := "sevt_" + strconv.FormatInt(seq, 10)
		toolUseID := ev.ToolUseID
		if toolUseID == "" {
			toolUseID = extractToolUseID(rawBody)
		}

		var dkParam sql.NullString
		if ev.DedupeKey != "" {
			dkParam = sql.NullString{String: ev.DedupeKey, Valid: true}
		}
		var tuParam sql.NullString
		if toolUseID != "" {
			tuParam = sql.NullString{String: toolUseID, Valid: true}
		}
		var tcParam sql.NullString
		tc := strings.TrimSpace(ev.TraceCtx)
		if tc == "" {
			tc = telemetry.TraceparentFromContext(ctx)
		}
		if tc != "" {
			tcParam = sql.NullString{String: tc, Valid: true}
		}

		placeholders = append(placeholders, "(?, ?, ?, ?, ?, ?, ?, ?, ?, ?)")
		args = append(args,
			t.ref.SessionID, t.ref.ThreadID, seq, eventID, ev.Type,
			dkParam, tuParam, string(rawBody), tcParam, lastCreated,
		)

		head.LastSeq = seq
		head.LastCreatedAt = lastCreated
		if ev.Affects != "" {
			head.ContextSeq = seq
			if ev.Affects == "base" {
				head.BaseSeq = seq
			}
		}

		out = append(out, contracts.StoredEvent{
			SessionID: t.ref.SessionID,
			ThreadID:  t.ref.ThreadID,
			Seq:       seq,
			Type:      ev.Type,
			DedupeKey: ev.DedupeKey,
			Body:      rawBody,
			CreatedAt: lastCreated,
		})
	}

	insertSQL := `INSERT INTO events
		(session_id, thread_id, seq, event_id, type, dedupe_key, tool_use_id, body, trace_ctx, created_at)
		VALUES ` + strings.Join(placeholders, ", ")
	if _, err := t.tx.ExecContext(ctx, insertSQL, args...); err != nil {
		if dupErr := classifyDuplicateEntry(err, t.ref.SessionID, batch); dupErr != nil {
			return nil, dupErr
		}
		return nil, err
	}

	if _, err := t.tx.ExecContext(ctx,
		`UPDATE sessions
		 SET last_seq = ?, last_created_at = ?, context_seq = ?, base_seq = ?, updated_at = ?
		 WHERE session_id = ? AND thread_id = ?`,
		head.LastSeq, lastCreated, head.ContextSeq, head.BaseSeq, lastCreated,
		t.ref.SessionID, t.ref.ThreadID,
	); err != nil {
		return nil, err
	}

	t.current = head
	t.lastCreatedAt = lastCreated
	return out, nil
}

// SetHead updates only explicit hot columns on the locked thread head row.
func (t *EventTx) SetHead(ctx context.Context, patch HeadPatch) error {
	var sets []string
	var args []any
	next := t.current

	if patch.SettledSeq != nil {
		sets = append(sets, "settled_seq = ?")
		args = append(args, *patch.SettledSeq)
		next.SettledSeq = *patch.SettledSeq
	}
	if patch.Status != nil {
		sets = append(sets, "status = ?")
		args = append(args, string(*patch.Status))
		next.Status = *patch.Status
	}
	if patch.WakeAtSet {
		sets = append(sets, "wake_at = ?")
		if patch.WakeAt == nil {
			args = append(args, nil)
			next.WakeAt = nil
		} else {
			v := *patch.WakeAt
			args = append(args, v)
			next.WakeAt = &v
		}
	}
	if patch.SandboxPending != nil {
		sets = append(sets, "sandbox_pending = ?")
		args = append(args, *patch.SandboxPending)
		next.SandboxPending = *patch.SandboxPending
	}
	if patch.ExternalStatus != nil {
		sets = append(sets, "external_status = ?")
		args = append(args, *patch.ExternalStatus)
		next.ExternalStatus = *patch.ExternalStatus
	}
	if len(sets) == 0 {
		return nil
	}

	args = append(args, t.ref.SessionID, t.ref.ThreadID)
	q := "UPDATE sessions SET " + strings.Join(sets, ", ") + " WHERE session_id = ? AND thread_id = ?"
	if _, err := t.tx.ExecContext(ctx, q, args...); err != nil {
		return err
	}
	t.current = next
	return nil
}

type headRowMeta struct {
	lastCreatedAt int64
	nowMs         int64
}

func scanHeadRow(ctx context.Context, q queryRunner, ref contracts.ThreadRef, forUpdate bool) (*contracts.ThreadHead, headRowMeta, error) {
	var query string
	if forUpdate {
		query = "SELECT " + headSelectCols + ", " + nowMsSQL + " AS now_ms FROM sessions WHERE session_id = ? AND thread_id = ? FOR UPDATE"
	} else {
		query = "SELECT " + headSelectCols + ", 0 AS now_ms FROM sessions WHERE session_id = ? AND thread_id = ?"
	}
	var (
		head          contracts.ThreadHead
		statusStr     string
		wakeAt        sql.NullInt64
		archivedAt    sql.NullInt64
		deletedAt     sql.NullInt64
		lastCreatedAt int64
		nowMs         int64
	)
	err := q.QueryRowContext(ctx, query, ref.SessionID, ref.ThreadID).Scan(
		&head.LastSeq,
		&lastCreatedAt,
		&head.ContextSeq,
		&head.BaseSeq,
		&head.SettledSeq,
		&statusStr,
		&head.ExternalStatus,
		&wakeAt,
		&head.SandboxPending,
		&archivedAt,
		&deletedAt,
		&nowMs,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, headRowMeta{}, nil
	}
	if err != nil {
		return nil, headRowMeta{}, err
	}
	head.SessionID = ref.SessionID
	head.ThreadID = ref.ThreadID
	head.LastCreatedAt = lastCreatedAt
	head.Status = contracts.ThreadStatus(statusStr)
	if wakeAt.Valid {
		v := wakeAt.Int64
		head.WakeAt = &v
	}
	if archivedAt.Valid {
		v := archivedAt.Int64
		head.ArchivedAt = &v
	}
	if deletedAt.Valid {
		v := deletedAt.Int64
		head.DeletedAt = &v
	}
	return &head, headRowMeta{lastCreatedAt: lastCreatedAt, nowMs: nowMs}, nil
}

func readEvents(ctx context.Context, q queryRunner, ref contracts.ThreadRef, query contracts.EventQuery) ([]contracts.StoredEvent, error) {
	if query.Types != nil && len(query.Types) == 0 {
		return []contracts.StoredEvent{}, nil
	}
	where := []string{"session_id = ?", "thread_id = ?"}
	args := []any{ref.SessionID, ref.ThreadID}
	if query.AfterSeq > 0 {
		where = append(where, "seq > ?")
		args = append(args, query.AfterSeq)
	}
	if query.BeforeSeq > 0 {
		where = append(where, "seq < ?")
		args = append(args, query.BeforeSeq)
	}
	if len(query.Types) > 0 {
		ph := make([]string, len(query.Types))
		for i, t := range query.Types {
			ph[i] = "?"
			args = append(args, t)
		}
		where = append(where, "type IN ("+strings.Join(ph, ", ")+")")
	}
	order := "ASC"
	if strings.EqualFold(query.Order, "desc") {
		order = "DESC"
	}
	limitSQL := ""
	if query.Limit != nil {
		lim := *query.Limit
		if lim < 0 {
			lim = 0
		}
		limitSQL = " LIMIT ?"
		args = append(args, lim)
	}
	sqlStr := "SELECT session_id, thread_id, seq, type, dedupe_key, body, created_at FROM events WHERE " +
		strings.Join(where, " AND ") + " ORDER BY seq " + order + limitSQL
	rows, err := q.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanStoredEvents(rows)
}

func readSeqs(ctx context.Context, q queryRunner, ref contracts.ThreadRef, seqs []int64) ([]contracts.StoredEvent, error) {
	if len(seqs) == 0 {
		return []contracts.StoredEvent{}, nil
	}
	ph := make([]string, 0, len(seqs))
	args := make([]any, 0, 2+len(seqs))
	args = append(args, ref.SessionID, ref.ThreadID)
	seen := make(map[int64]struct{}, len(seqs))
	for _, s := range seqs {
		if _, dup := seen[s]; dup {
			continue
		}
		seen[s] = struct{}{}
		ph = append(ph, "?")
		args = append(args, s)
	}
	sqlStr := "SELECT session_id, thread_id, seq, type, dedupe_key, body, created_at FROM events WHERE session_id = ? AND thread_id = ? AND seq IN (" +
		strings.Join(ph, ", ") + ") ORDER BY seq ASC"
	rows, err := q.QueryContext(ctx, sqlStr, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanStoredEvents(rows)
}

func byDedupe(ctx context.Context, q queryRunner, sessionID, dedupeKey string) (*contracts.StoredEvent, error) {
	if dedupeKey == "" {
		return nil, nil
	}
	var (
		ev        contracts.StoredEvent
		dedupeCol sql.NullString
		rawBody   []byte
	)
	err := q.QueryRowContext(ctx,
		"SELECT session_id, thread_id, seq, type, dedupe_key, body, created_at FROM events WHERE session_id = ? AND dedupe_key = ?",
		sessionID, dedupeKey,
	).Scan(&ev.SessionID, &ev.ThreadID, &ev.Seq, &ev.Type, &dedupeCol, &rawBody, &ev.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if dedupeCol.Valid {
		ev.DedupeKey = dedupeCol.String
	}
	ev.Body = contracts.RawJSON(rawBody)
	return &ev, nil
}

func threadIDs(ctx context.Context, q queryRunner, sessionID string) ([]string, error) {
	rows, err := q.QueryContext(ctx, "SELECT thread_id FROM sessions WHERE session_id = ? ORDER BY thread_id ASC", sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err != nil {
			return nil, err
		}
		out = append(out, tid)
	}
	return out, rows.Err()
}

func scanStoredEvents(rows *sql.Rows) ([]contracts.StoredEvent, error) {
	out := []contracts.StoredEvent{}
	for rows.Next() {
		var (
			ev        contracts.StoredEvent
			dedupeCol sql.NullString
			rawBody   []byte
		)
		if err := rows.Scan(&ev.SessionID, &ev.ThreadID, &ev.Seq, &ev.Type, &dedupeCol, &rawBody, &ev.CreatedAt); err != nil {
			return nil, err
		}
		if dedupeCol.Valid {
			ev.DedupeKey = dedupeCol.String
		}
		ev.Body = contracts.RawJSON(rawBody)
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func classifyDuplicateEntry(err error, sessionID string, batch []contracts.NewEvent) error {
	var myErr *mysql.MySQLError
	if !errors.As(err, &myErr) || myErr.Number != 1062 {
		return nil
	}
	if !strings.Contains(myErr.Message, "uk_events_dedupe") {
		return nil
	}
	for _, ev := range batch {
		if ev.DedupeKey != "" && strings.Contains(myErr.Message, ev.DedupeKey) {
			return &DuplicateEventError{SessionID: sessionID, DedupeKey: ev.DedupeKey}
		}
	}
	for _, ev := range batch {
		if ev.DedupeKey != "" {
			return &DuplicateEventError{SessionID: sessionID, DedupeKey: ev.DedupeKey}
		}
	}
	return &DuplicateEventError{SessionID: sessionID, DedupeKey: ""}
}

func extractToolUseID(raw contracts.RawJSON) string {
	var fields struct {
		ToolUseID       string `json:"tool_use_id"`
		CustomToolUseID string `json:"custom_tool_use_id"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return ""
	}
	if fields.ToolUseID != "" {
		return fields.ToolUseID
	}
	return fields.CustomToolUseID
}

// TraceEventRow captures event columns needed to reconstruct a distributed session trace timeline.
type TraceEventRow struct {
	Seq       int64
	ThreadID  string
	EventID   string
	Type      string
	ToolUseID string
	Body      contracts.RawJSON
	TraceCtx  string
	CreatedAt int64
}

// WorkTraceRow captures sandbox work lease lifecycle metadata for a session.
type WorkTraceRow struct {
	WorkID     string
	Generation int64
	Owner      string
	State      string
	CreatedAt  int64
	UpdatedAt  int64
}

// LatestTraceparentForThread returns the most recent non-empty W3C traceparent recorded on ref.
func (s *EventStore) LatestTraceparentForThread(ctx context.Context, ref contracts.ThreadRef) (string, error) {
	var tc sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT trace_ctx FROM events WHERE session_id = ? AND thread_id = ? AND trace_ctx IS NOT NULL AND trace_ctx != '' ORDER BY seq DESC LIMIT 1`,
		ref.SessionID, ref.ThreadID,
	).Scan(&tc)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", err
	}
	return strings.TrimSpace(tc.String), nil
}

// SessionTraceEvents reads ordered event rows across all threads belonging to sessionID.
func (s *EventStore) SessionTraceEvents(ctx context.Context, sessionID string, limit int) ([]TraceEventRow, error) {
	if limit <= 0 || limit > 5000 {
		limit = 2000
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT seq, thread_id, event_id, type, COALESCE(tool_use_id, ''), body, COALESCE(trace_ctx, ''), created_at
		 FROM events WHERE session_id = ? AND SUBSTR(thread_id, 1, 6) <> 'ograd_'
		 ORDER BY created_at ASC, seq ASC LIMIT ?`,
		sessionID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TraceEventRow
	for rows.Next() {
		var r TraceEventRow
		var rawBody []byte
		if err := rows.Scan(&r.Seq, &r.ThreadID, &r.EventID, &r.Type, &r.ToolUseID, &rawBody, &r.TraceCtx, &r.CreatedAt); err != nil {
			return nil, err
		}
		if contracts.IsGraderThreadID(r.ThreadID) {
			continue
		}
		r.Body = contracts.RawJSON(append([]byte(nil), rawBody...))
		out = append(out, r)
	}
	return out, rows.Err()
}

// RunClaimRow records that a runner claimed a thread at one lease epoch.
type RunClaimRow struct {
	ThreadID  string
	Epoch     int64
	Owner     string
	ClaimedAt int64
}

// SessionRunClaims reads which runner claimed each thread of sessionID, oldest first.
func (s *EventStore) SessionRunClaims(ctx context.Context, sessionID string) ([]RunClaimRow, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT thread_id, epoch, owner, claimed_at FROM run_claims WHERE session_id = ? ORDER BY claimed_at ASC, epoch ASC`,
		sessionID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunClaimRow
	for rows.Next() {
		var c RunClaimRow
		if err := rows.Scan(&c.ThreadID, &c.Epoch, &c.Owner, &c.ClaimedAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SessionWorkHistory reads sandbox work generation records for sessionID ordered chronologically.
func (s *EventStore) SessionWorkHistory(ctx context.Context, sessionID string) ([]WorkTraceRow, error) {
	rows, err := s.db.QueryContext(ctx,
		// A stopped work row has no owner and a bumped generation, so fall back to the dispatcher
		// that made the latest claim.
		`SELECT CONCAT(w.session_id, ':g', w.generation), w.generation,
		        COALESCE(w.owner, (SELECT c.owner FROM work_claims c
		                           WHERE c.session_id = w.session_id AND c.generation <= w.generation
		                           ORDER BY c.generation DESC LIMIT 1), ''),
		        w.state, CASE WHEN w.started_at > 0 THEN w.started_at ELSE w.updated_at END, w.updated_at
		 FROM work w WHERE w.session_id = ? ORDER BY w.generation ASC`,
		sessionID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []WorkTraceRow
	for rows.Next() {
		var w WorkTraceRow
		if err := rows.Scan(&w.WorkID, &w.Generation, &w.Owner, &w.State, &w.CreatedAt, &w.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}
