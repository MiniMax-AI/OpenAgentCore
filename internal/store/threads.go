package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// ThreadStats mirrors CMA/MA BetaManagedAgentsSessionThreadStats.
type ThreadStats struct {
	ActiveSeconds   float64 `json:"active_seconds"`
	DurationSeconds float64 `json:"duration_seconds"`
	StartupSeconds  float64 `json:"startup_seconds,omitempty"`
}

// ThreadUsage mirrors BetaManagedAgentsSessionThreadUsage.
type ThreadUsage struct {
	ActiveSeconds            float64 `json:"active_seconds"`
	InputTokens              int64   `json:"input_tokens"`
	OutputTokens             int64   `json:"output_tokens"`
	CacheCreationInputTokens int64   `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int64   `json:"cache_read_input_tokens"`
	WebSearchRequests        int64   `json:"web_search_requests,omitempty"`
	WebFetchRequests         int64   `json:"web_fetch_requests,omitempty"`
}

// SessionThreadResource matches BetaManagedAgentsSessionThread on the HTTP API.
type SessionThreadResource struct {
	ID             string       `json:"id"`
	Type           string       `json:"type"`
	SessionID      string       `json:"session_id"`
	ParentThreadID *string      `json:"parent_thread_id"`
	Agent          any          `json:"agent"`
	Status         string       `json:"status"`
	Stats          *ThreadStats `json:"stats"`
	Usage          *ThreadUsage `json:"usage"`
	WorkflowRunID  *string      `json:"workflow_run_id"`
	CreatedAt      string       `json:"created_at"`
	UpdatedAt      string       `json:"updated_at"`
	ArchivedAt     *string      `json:"archived_at"`

	CreatedAtMs int64 `json:"-"`
}

type threadRowMeta struct {
	threadID       string
	status         contracts.ThreadStatus
	externalStatus string
	lastSeq        int64
	lastCreatedAt  int64
	settledSeq     int64
	archivedAt     *int64
	updatedAt      int64
}

func listRawSessionThreadRowsQueryer(ctx context.Context, q queryRunner, sessionID string) ([]threadRowMeta, error) {
	rows, err := q.QueryContext(ctx,
		`SELECT thread_id, status, external_status, last_seq, last_created_at, settled_seq, archived_at, updated_at
		 FROM sessions
		 WHERE session_id = ? AND deleted_at IS NULL`,
		sessionID,
	)
	if err != nil {
		return nil, err
	}
	var out []threadRowMeta
	for rows.Next() {
		var r threadRowMeta
		var arch sql.NullInt64
		if err := rows.Scan(&r.threadID, &r.status, &r.externalStatus, &r.lastSeq, &r.lastCreatedAt, &r.settledSeq, &arch, &r.updatedAt); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if arch.Valid {
			v := arch.Int64
			r.archivedAt = &v
		}
		out = append(out, r)
	}
	err = rows.Err()
	_ = rows.Close()
	return out, err
}

func (s *SessionMetadataStore) listRawSessionThreadRows(ctx context.Context, sessionID string) ([]threadRowMeta, error) {
	return listRawSessionThreadRowsQueryer(ctx, s.db, sessionID)
}

func (s *SessionMetadataStore) buildThreadResource(
	ctx context.Context,
	sess *SessionMetadataRecord,
	row threadRowMeta,
	sessAgentObj any,
	segStore *UsageSegmentStore,
	nowMs int64,
) (*SessionThreadResource, error) {
	if contracts.IsGraderThreadID(row.threadID) {
		return nil, &ThreadNotFoundError{Ref: contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: row.threadID}}
	}
	ref := contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: row.threadID}

	var parentThreadID *string
	var agentObj any = sessAgentObj
	var createdAtMs = sess.CreatedAt
	var archivedAtMs *int64 = row.archivedAt

	if row.threadID != contracts.MainThreadID {
		createdEv, err := s.events.ByDedupe(ctx, sess.SessionID, contracts.DedupeThreadCreated(row.threadID))
		if err != nil {
			return nil, err
		}
		if createdEv == nil {
			return nil, &ThreadNotFoundError{Ref: ref}
		}
		createdAtMs = createdEv.CreatedAt
		var cb struct {
			ParentThreadID string `json:"parent_thread_id"`
			Agent          any    `json:"agent"`
		}
		if json.Unmarshal(createdEv.Body, &cb) == nil {
			if cb.ParentThreadID != "" {
				p := cb.ParentThreadID
				parentThreadID = &p
			}
			if cb.Agent != nil {
				agentObj = cb.Agent
			}
		}
		archEv, err := s.events.ByDedupe(ctx, sess.SessionID, contracts.DedupeThreadArchived(row.threadID))
		if err != nil {
			return nil, err
		}
		if archEv != nil {
			v := archEv.CreatedAt
			if archivedAtMs == nil {
				archivedAtMs = &v
			}
		}
	} else {
		if archivedAtMs == nil && sess.ArchivedAt != nil {
			v := *sess.ArchivedAt
			archivedAtMs = &v
		}
	}

	if agentObj == nil {
		agentObj = map[string]any{
			"type":        "inline",
			"name":        row.threadID,
			"description": nil,
			"model":       map[string]any{"id": sess.ModelAlias},
			"system":      nil,
			"tools":       []any{},
			"mcp_servers": []any{},
			"skills":      []any{},
		}
	}

	updatedAtMs := row.updatedAt
	if row.lastCreatedAt > updatedAtMs {
		updatedAtMs = row.lastCreatedAt
	}
	if archivedAtMs != nil && *archivedAtMs > updatedAtMs {
		updatedAtMs = *archivedAtMs
	}
	if updatedAtMs == 0 {
		updatedAtMs = createdAtMs
	}

	statusStr := "idle"
	if archivedAtMs != nil || row.externalStatus == "terminated" || (row.threadID == contracts.MainThreadID && sess.ExternalStatus == "terminated") {
		statusStr = "terminated"
	} else if row.status == contracts.ThreadStatusRunning || row.status == contracts.ThreadStatusYielded {
		statusStr = "running"
	} else if row.externalStatus == "rescheduling" {
		statusStr = "rescheduling"
	}

	var activeSec float64
	if row.threadID == contracts.MainThreadID && segStore != nil {
		if ms, err := segStore.SessionActiveMs(ctx, sess.SessionID, nowMs); err == nil {
			activeSec = float64(ms) / 1000.0
		}
	}

	endForDur := nowMs
	if statusStr == "terminated" {
		if archivedAtMs != nil {
			endForDur = *archivedAtMs
		} else {
			endForDur = updatedAtMs
		}
	}
	durSec := float64(endForDur-createdAtMs) / 1000.0
	if durSec < 0 {
		durSec = 0
	}

	var stats *ThreadStats
	if statusStr != "idle" || row.lastSeq > 0 || archivedAtMs != nil || activeSec > 0 {
		stats = &ThreadStats{
			ActiveSeconds:   activeSec,
			DurationSeconds: durSec,
		}
		if row.threadID != contracts.MainThreadID {
			stats.StartupSeconds = 0
		}
	}

	var usage *ThreadUsage
	if snap, err := s.ProjectUsage(ctx, ref); err == nil {
		if row.settledSeq > 0 || archivedAtMs != nil || snap.InputTokens > 0 || snap.OutputTokens > 0 || snap.CacheReadInputTokens > 0 || snap.CacheCreationInputTokens > 0 || snap.WebFetchRequests > 0 || snap.WebSearchRequests > 0 {
			usage = &ThreadUsage{
				ActiveSeconds:            activeSec,
				InputTokens:              snap.InputTokens,
				OutputTokens:             snap.OutputTokens,
				CacheCreationInputTokens: snap.CacheCreationInputTokens,
				CacheReadInputTokens:     snap.CacheReadInputTokens,
				WebSearchRequests:        snap.WebSearchRequests,
				WebFetchRequests:         snap.WebFetchRequests,
			}
		}
	}

	var archPtr *string
	if archivedAtMs != nil {
		s := formatRFC3339Ms(*archivedAtMs)
		archPtr = &s
	}

	return &SessionThreadResource{
		ID:             row.threadID,
		Type:           "session_thread",
		SessionID:      sess.SessionID,
		ParentThreadID: parentThreadID,
		Agent:          agentObj,
		Status:         statusStr,
		Stats:          stats,
		Usage:          usage,
		WorkflowRunID:  nil,
		CreatedAt:      formatRFC3339Ms(createdAtMs),
		UpdatedAt:      formatRFC3339Ms(updatedAtMs),
		ArchivedAt:     archPtr,
		CreatedAtMs:    createdAtMs,
	}, nil
}

func (s *SessionMetadataStore) loadSessionAgentMap(ctx context.Context, sess *SessionMetadataRecord) any {
	if s.agents == nil {
		return nil
	}
	raw, err := s.agents.GetAgent(ctx, sess.GroupID, contracts.AgentRef{ID: sess.AgentID, Version: &sess.AgentVersion})
	if err != nil || len(raw) == 0 {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil {
		m["type"] = "agent"
		return m
	}
	return nil
}

// ListSessionThreads returns primary + non-grader child threads for a session (main first, then createdAt ASC).
func (s *SessionMetadataStore) ListSessionThreads(ctx context.Context, groupID, sessionID string, segStore *UsageSegmentStore) ([]SessionThreadResource, error) {
	sess, err := s.GetSession(ctx, groupID, sessionID)
	if err != nil {
		return nil, err
	}
	nowMs, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.listRawSessionThreadRows(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	sessAgentObj := s.loadSessionAgentMap(ctx, sess)
	out := make([]SessionThreadResource, 0, len(rows))
	for _, r := range rows {
		if contracts.IsGraderThreadID(r.threadID) {
			continue
		}
		res, err := s.buildThreadResource(ctx, sess, r, sessAgentObj, segStore, nowMs)
		if err != nil {
			var tnf *ThreadNotFoundError
			if errors.As(err, &tnf) {
				continue
			}
			return nil, err
		}
		out = append(out, *res)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ID == contracts.MainThreadID {
			return true
		}
		if out[j].ID == contracts.MainThreadID {
			return false
		}
		if out[i].CreatedAtMs != out[j].CreatedAtMs {
			return out[i].CreatedAtMs < out[j].CreatedAtMs
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

// GetSessionThread retrieves one public thread (rejects hidden ograd_* with ThreadNotFoundError).
func (s *SessionMetadataStore) GetSessionThread(ctx context.Context, groupID, sessionID, threadID string, segStore *UsageSegmentStore) (*SessionThreadResource, error) {
	if contracts.IsGraderThreadID(threadID) {
		return nil, &ThreadNotFoundError{Ref: contracts.ThreadRef{SessionID: sessionID, ThreadID: threadID}}
	}
	sess, err := s.GetSession(ctx, groupID, sessionID)
	if err != nil {
		return nil, err
	}
	nowMs, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.listRawSessionThreadRows(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	sessAgentObj := s.loadSessionAgentMap(ctx, sess)
	for _, r := range rows {
		if r.threadID == threadID {
			return s.buildThreadResource(ctx, sess, r, sessAgentObj, segStore, nowMs)
		}
	}
	return nil, &ThreadNotFoundError{Ref: contracts.ThreadRef{SessionID: sessionID, ThreadID: threadID}}
}

// ArchiveSessionThread terminates & archives an idle child thread (rejects main with 400, ograd_* with 404, running/yielded with 400).
func (s *SessionMetadataStore) ArchiveSessionThread(ctx context.Context, groupID, sessionID, threadID string, segStore *UsageSegmentStore) (*SessionThreadResource, error) {
	if threadID == contracts.MainThreadID {
		return nil, &InvalidInputError{Message: "Cannot archive primary thread 'main'; archive the session instead."}
	}
	ref := contracts.ThreadRef{SessionID: sessionID, ThreadID: threadID}
	if contracts.IsGraderThreadID(threadID) {
		return nil, &ThreadNotFoundError{Ref: ref}
	}
	groupID = normGroup(groupID)
	if _, err := s.GetSession(ctx, groupID, sessionID); err != nil {
		return nil, err
	}
	createdEv, err := s.events.ByDedupe(ctx, sessionID, contracts.DedupeThreadCreated(threadID))
	if err != nil {
		return nil, err
	}
	if createdEv == nil {
		return nil, &ThreadNotFoundError{Ref: ref}
	}

	var touched []contracts.Ring
	dedupeKey := contracts.DedupeThreadArchived(threadID)

	err = s.events.WithLockedTx(ctx, func(tx *sql.Tx, lockThread func(contracts.ThreadRef) (*EventTx, error)) error {
		etx, err := lockThread(ref)
		if err != nil {
			return err
		}
		existing, err := etx.ByDedupe(ctx, sessionID, dedupeKey)
		if err != nil {
			return err
		}
		if existing != nil {
			now, _ := etx.Now(ctx)
			_, _ = tx.ExecContext(ctx,
				`UPDATE sessions SET archived_at = COALESCE(archived_at, ?), external_status = 'terminated', updated_at = ?
				 WHERE session_id = ? AND thread_id = ?`,
				existing.CreatedAt, now, sessionID, threadID,
			)
			return nil
		}
		head := etx.Current()
		if err := contracts.ValidateSessionMutableState(head.ArchivedAt, head.DeletedAt); err != nil {
			return err
		}
		if head.Status != contracts.ThreadStatusIdle {
			return &ThreadBusyError{Ref: ref, Message: fmt.Sprintf("Thread %s cannot be archived while %s.", threadID, head.Status)}
		}

		// A turn still open (waiting on a confirmation, or an input not yet taken) is closed first,
		// so the thread's parent reads its end like any other.
		var appended []contracts.StoredEvent
		settled, err := isThreadIdleAndSettled(ctx, etx, ref)
		if err != nil {
			return err
		}
		if !settled {
			appendHead := func(evs []contracts.NewEvent) ([]contracts.StoredEvent, error) {
				out, err := AppendAndAdvanceTx(ctx, etx, evs)
				appended = append(appended, out...)
				return out, err
			}
			if _, err := SettleThreadTerminalTx(ctx, etx, appendHead, ref, contracts.SettleThreadTerminalOptions{
				WriteInterrupt: true,
				StopReason:     contracts.RawJSON(`{"type":"interrupted"}`),
			}); err != nil {
				return err
			}
		}
		terminated, err := AppendAndAdvanceTx(ctx, etx, []contracts.NewEvent{{
			Type:      "session.thread_status_terminated",
			DedupeKey: dedupeKey,
			Body:      contracts.RawJSON(`{"reason":"archived"}`),
		}})
		if err != nil {
			return err
		}
		appended = append(appended, terminated...)
		now, err := etx.Now(ctx)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE sessions SET archived_at = COALESCE(archived_at, ?), external_status = 'terminated', updated_at = ?
			 WHERE session_id = ? AND thread_id = ?`,
			now, now, sessionID, threadID,
		); err != nil {
			return err
		}
		if len(appended) > 0 {
			types := make([]string, 0, len(appended))
			for _, ev := range appended {
				types = append(types, ev.Type)
			}
			touched = append(touched, contracts.Ring{
				SessionID: sessionID,
				ThreadID:  threadID,
				Seq:       etx.Current().LastSeq,
				Types:     types,
			})
			mainTx, feedAppended, ferr := writeThreadFeedTx(ctx, etx, appended)
			if ferr != nil {
				return ferr
			}
			if mainTx != nil && len(feedAppended) > 0 {
				ftypes := make([]string, 0, len(feedAppended))
				for _, ev := range feedAppended {
					ftypes = append(ftypes, ev.Type)
				}
				touched = append(touched, contracts.Ring{
					SessionID: sessionID,
					ThreadID:  contracts.MainThreadID,
					Seq:       mainTx.Current().LastSeq,
					Types:     ftypes,
				})
			}
		}
		var dummyEpoch int64
		_ = tx.QueryRowContext(ctx,
			`SELECT epoch FROM run_leases WHERE session_id = ? AND thread_id = ? FOR UPDATE`,
			sessionID, threadID,
		).Scan(&dummyEpoch)
		if _, err := tx.ExecContext(ctx,
			`UPDATE run_leases SET lease_until = NULL, owner = NULL, epoch = epoch + 1 WHERE session_id = ? AND thread_id = ?`,
			sessionID, threadID,
		); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if s.doorbell != nil {
		for _, ring := range touched {
			_ = s.doorbell.Notify(ctx, ring)
		}
	}
	return s.GetSessionThread(ctx, groupID, sessionID, threadID, segStore)
}

// PostClientInterrupt handles user.interrupt on either a specific thread or main + fanout to all active child/grader threads.
func (s *SessionMetadataStore) PostClientInterrupt(ctx context.Context, sl *MySQLSessionLog, groupID, sessionID, threadID string) (*contracts.StoredEvent, error) {
	sess, err := s.GetSession(ctx, groupID, sessionID)
	if err != nil {
		return nil, err
	}
	if err := contracts.ValidateSessionMutableState(sess.ArchivedAt, sess.DeletedAt); err != nil {
		return nil, err
	}
	if threadID != "" && threadID != contracts.MainThreadID {
		ref := contracts.ThreadRef{SessionID: sessionID, ThreadID: threadID}
		if contracts.IsGraderThreadID(threadID) {
			return nil, &ThreadNotFoundError{Ref: ref}
		}
		rows, err := s.listRawSessionThreadRows(ctx, sessionID)
		if err != nil {
			return nil, err
		}
		var target *threadRowMeta
		for i := range rows {
			if rows[i].threadID == threadID {
				target = &rows[i]
				break
			}
		}
		if target == nil {
			return nil, &ThreadNotFoundError{Ref: ref}
		}
		createdEv, err := s.events.ByDedupe(ctx, sessionID, contracts.DedupeThreadCreated(threadID))
		if err != nil {
			return nil, err
		}
		if createdEv == nil {
			return nil, &ThreadNotFoundError{Ref: ref}
		}
		archEv, _ := s.events.ByDedupe(ctx, sessionID, contracts.DedupeThreadArchived(threadID))
		if target.archivedAt != nil || target.externalStatus == "terminated" || archEv != nil {
			return nil, &ThreadTerminatedError{Ref: ref}
		}
		return sl.PostInterrupt(ctx, ref)
	}

	mainRef := contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}
	mainEv, err := sl.PostInterrupt(ctx, mainRef)
	if err != nil {
		return nil, err
	}
	if threadID == "" {
		rows, rErr := s.listRawSessionThreadRows(ctx, sessionID)
		if rErr == nil {
			for _, r := range rows {
				if r.threadID == contracts.MainThreadID {
					continue
				}
				if r.archivedAt != nil || r.externalStatus == "terminated" {
					continue
				}
				if archEv, _ := s.events.ByDedupe(ctx, sessionID, contracts.DedupeThreadArchived(r.threadID)); archEv != nil {
					continue
				}
				childRef := contracts.ThreadRef{SessionID: sessionID, ThreadID: r.threadID}
				_, _ = sl.PostEvent(ctx, childRef, contracts.NewEvent{
					Type: "user.interrupt",
					Body: contracts.RawJSON(`{"fanout":true}`),
				})
			}
		}
	}
	return mainEv, nil
}

type threadEventReader interface {
	Head(ctx context.Context, ref contracts.ThreadRef) (*contracts.ThreadHead, error)
	Read(ctx context.Context, ref contracts.ThreadRef, q contracts.EventQuery) ([]contracts.StoredEvent, error)
}

// isThreadAwaitingClientActionWithReader inspects if the given thread stopped at idle requires_action.
func isThreadAwaitingClientActionWithReader(ctx context.Context, r threadEventReader, ref contracts.ThreadRef) (bool, error) {
	head, err := r.Head(ctx, ref)
	if err != nil || head == nil {
		return false, err
	}
	if head.Status == contracts.ThreadStatusRunning || head.Status == contracts.ThreadStatusYielded {
		return false, nil
	}
	lim := 8
	evs, err := r.Read(ctx, ref, contracts.EventQuery{
		Types: []string{"session.status_idle"},
		Order: "desc",
		Limit: &lim,
	})
	if err != nil {
		return false, err
	}
	for _, ev := range evs {
		var body struct {
			InPlace    bool `json:"in_place"`
			StopReason struct {
				Type string `json:"type"`
			} `json:"stop_reason"`
		}
		if json.Unmarshal(ev.Body, &body) == nil {
			if body.InPlace {
				continue
			}
			return body.StopReason.Type == "requires_action", nil
		}
	}
	return false, nil
}

func isSessionAwaitingClientActionWithReader(ctx context.Context, q queryRunner, r threadEventReader, sessionID string) (bool, error) {
	mainAwaiting, err := isThreadAwaitingClientActionWithReader(ctx, r, contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID})
	if err != nil || mainAwaiting {
		return mainAwaiting, err
	}
	rows, err := listRawSessionThreadRowsQueryer(ctx, q, sessionID)
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		if row.threadID == contracts.MainThreadID || contracts.IsGraderThreadID(row.threadID) || row.archivedAt != nil || row.externalStatus == "terminated" {
			continue
		}
		awaiting, err := isThreadAwaitingClientActionWithReader(ctx, r, contracts.ThreadRef{SessionID: sessionID, ThreadID: row.threadID})
		if err != nil {
			return false, err
		}
		if awaiting {
			return true, nil
		}
	}
	return false, nil
}

var _ = fmt.Sprintf

// HasActiveOtherThreads returns true if any other non-deleted thread in the session is running or yielded.
func (s *SessionMetadataStore) HasActiveOtherThreads(ctx context.Context, sessionID, excludeThreadID string) (bool, error) {
	if s == nil {
		return false, nil
	}
	var cnt int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM sessions
		 WHERE session_id = ? AND thread_id != ? AND deleted_at IS NULL AND archived_at IS NULL
		   AND thread_id NOT LIKE 'ograd\\_%' AND status IN ('running', 'yielded')`,
		sessionID, excludeThreadID,
	).Scan(&cnt)
	return cnt > 0, err
}
