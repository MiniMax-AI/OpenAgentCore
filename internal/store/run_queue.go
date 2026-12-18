package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

const (
	DefaultMaxRunAttempts  = 3
	DefaultRetryBackoffMs  = 100
	DefaultRunPollInterval = 200 * time.Millisecond
)

type RunQueueOptions struct {
	MaxAttempts    int
	RetryBackoffMs int64
	PollInterval   time.Duration
	Clock          func() int64
}

// MySQLRunQueue implements contracts.RunQueue backed by sessions and run_leases
// under DB-clock fencing and unified SettleThreadTerminal exhaustion.
type MySQLRunQueue struct {
	db             *sql.DB
	events         *EventStore
	outbox         *OutboxStore
	doorbell       contracts.Doorbell
	maxAttempts    int
	retryBackoffMs int64
	pollInterval   time.Duration
	clock          func() int64
	cluster        *ClusterRegistry
}

var _ contracts.RunQueue = (*MySQLRunQueue)(nil)

func (q *MySQLRunQueue) SetOutbox(o *OutboxStore) { q.outbox = o }

// SetCluster makes every claiming runner register itself as a cluster instance.
func (q *MySQLRunQueue) SetCluster(c *ClusterRegistry) { q.cluster = c }

func NewRunQueue(db *sql.DB, events *EventStore, doorbell contracts.Doorbell, opts RunQueueOptions) *MySQLRunQueue {
	maxAtt := opts.MaxAttempts
	if maxAtt <= 0 {
		maxAtt = DefaultMaxRunAttempts
	}
	backoff := opts.RetryBackoffMs
	if backoff <= 0 {
		backoff = DefaultRetryBackoffMs
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = DefaultRunPollInterval
	}
	return &MySQLRunQueue{
		db:             db,
		events:         events,
		doorbell:       doorbell,
		maxAttempts:    maxAtt,
		retryBackoffMs: backoff,
		pollInterval:   poll,
		clock:          opts.Clock,
	}
}

func (q *MySQLRunQueue) nowMs(ctx context.Context) (int64, error) {
	if q.clock != nil {
		return q.clock(), nil
	}
	return queryDBNowMs(ctx, q.db)
}

// Runnable returns up to limit unarchived/undeleted threads with a due wake_at or expired run lease.
func (q *MySQLRunQueue) Runnable(ctx context.Context, limit int) ([]contracts.ThreadRef, error) {
	if limit <= 0 {
		limit = 16
	}
	nowMs, err := q.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := q.db.QueryContext(ctx,
		`(SELECT h.session_id, h.thread_id
		    FROM sessions h
		    LEFT JOIN run_leases l ON l.session_id = h.session_id AND l.thread_id = h.thread_id
		   WHERE h.archived_at IS NULL AND h.deleted_at IS NULL
		     AND h.thread_id NOT LIKE 'ograd\\_%'
		     AND ((h.wake_at IS NOT NULL AND h.wake_at <= ?) OR h.status = 'running')
		     AND (l.lease_until IS NULL OR l.lease_until <= ?)
		   LIMIT ?)
		 UNION
		 (SELECT l.session_id, l.thread_id
		    FROM run_leases l
		    JOIN sessions h ON h.session_id = l.session_id AND h.thread_id = l.thread_id
		   WHERE l.lease_until IS NOT NULL AND l.lease_until <= ?
		     AND h.thread_id NOT LIKE 'ograd\\_%'
		     AND h.archived_at IS NULL AND h.deleted_at IS NULL
		   LIMIT ?)`,
		nowMs, nowMs, limit, nowMs, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contracts.ThreadRef
	for rows.Next() {
		var ref contracts.ThreadRef
		if err := rows.Scan(&ref.SessionID, &ref.ThreadID); err != nil {
			return nil, err
		}
		out = append(out, ref)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// Wait blocks until at least one thread appears runnable, a Doorbell ring arrives, or maxWait elapses.
func (q *MySQLRunQueue) Wait(ctx context.Context, maxWait time.Duration) error {
	deadline := time.Now().Add(maxWait)
	var ch <-chan contracts.Ring
	var closeSub func()
	if q.doorbell != nil {
		var err error
		ch, closeSub, err = q.doorbell.Subscribe(ctx)
		if err != nil {
			ch = nil
			closeSub = nil
		}
	}
	if closeSub != nil {
		defer closeSub()
	}

	for {
		refs, err := q.Runnable(ctx, 1)
		if err != nil {
			return err
		}
		if len(refs) > 0 {
			return nil
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return nil
		}
		wait := q.pollInterval
		if rem < wait {
			wait = rem
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-ch:
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

func (q *MySQLRunQueue) Claim(ctx context.Context, owner string, leaseMs int64, maxAttempts int) (*contracts.RunClaim, error) {
	if maxAttempts <= 0 {
		maxAttempts = q.maxAttempts
	}
	q.cluster.Touch(ctx, ClusterRoleRunner, owner, "", clusterAddr(ctx))
	candidates, err := q.Runnable(ctx, 16)
	if err != nil || len(candidates) == 0 {
		return nil, err
	}
	for _, ref := range candidates {
		claim, ok, err := q.claimOne(ctx, ref, owner, leaseMs, maxAttempts, false)
		if err != nil {
			return nil, err
		}
		if ok {
			return claim, nil
		}
	}
	return nil, nil
}

// ClaimThread acquires or steals the lease on ref directly (used by testFacade).
func (q *MySQLRunQueue) ClaimThread(ctx context.Context, ref contracts.ThreadRef, owner string, leaseMs int64) (*contracts.RunClaim, error) {
	claim, _, err := q.claimOne(ctx, ref, owner, leaseMs, q.maxAttempts, true)
	return claim, err
}

func (q *MySQLRunQueue) claimOne(ctx context.Context, ref contracts.ThreadRef, owner string, leaseMs int64, maxAttempts int, force bool) (*contracts.RunClaim, bool, error) {
	var claim *contracts.RunClaim
	var ok bool
	var rings []contracts.Ring

	err := q.events.WithLockedTx(ctx, func(tx *sql.Tx, lockThread func(contracts.ThreadRef) (*EventTx, error)) error {
		etx, err := lockThread(ref)
		if err != nil {
			var tnf *ThreadNotFoundError
			if errors.As(err, &tnf) && !force {
				return nil
			}
			return err
		}
		head := etx.Current()
		if !force && (head.ArchivedAt != nil || head.DeletedAt != nil) {
			return nil
		}
		if ref.ThreadID != contracts.MainThreadID {
			if _, err := lockThread(contracts.ThreadRef{SessionID: ref.SessionID, ThreadID: contracts.MainThreadID}); err != nil {
				var tnf *ThreadNotFoundError
				if !errors.As(err, &tnf) {
					return err
				}
			}
		}

		if _, err := tx.ExecContext(ctx,
			`INSERT IGNORE INTO run_leases (session_id, thread_id) VALUES (?, ?)`,
			ref.SessionID, ref.ThreadID,
		); err != nil {
			return err
		}

		var curEpoch int64
		var curOwner, lastErr sql.NullString
		var leaseUntil sql.NullInt64
		var curAttempts int
		if err := tx.QueryRowContext(ctx,
			`SELECT epoch, owner, lease_until, attempts, last_error
			 FROM run_leases WHERE session_id = ? AND thread_id = ? FOR UPDATE`,
			ref.SessionID, ref.ThreadID,
		).Scan(&curEpoch, &curOwner, &leaseUntil, &curAttempts, &lastErr); err != nil {
			return err
		}

		nowMs, err := etx.Now(ctx)
		if err != nil {
			return err
		}

		if !force {
			leaseExpired := !leaseUntil.Valid || leaseUntil.Int64 <= nowMs
			if !leaseExpired {
				return nil
			}
			dueWake := head.WakeAt != nil && *head.WakeAt <= nowMs
			runningAbandoned := head.Status == contracts.ThreadStatusRunning
			if !dueWake && !runningAbandoned {
				if leaseUntil.Valid && leaseUntil.Int64 <= nowMs {
					_, _ = tx.ExecContext(ctx,
						`UPDATE run_leases SET epoch = epoch + 1, owner = NULL, lease_until = NULL, attempts = 0, last_error = NULL
						 WHERE session_id = ? AND thread_id = ?`,
						ref.SessionID, ref.ThreadID,
					)
				}
				return nil
			}

			// 3rd attempt crashed without releasing -> settle retries_exhausted on next claim.
			if curAttempts >= maxAttempts {
				errMsg := lastErr.String
				if errMsg == "" {
					errMsg = "thread run attempts exhausted after repeated failures or crashes"
				}
				errJSON, _ := json.Marshal(map[string]string{
					"type":    "server_error",
					"message": errMsg,
				})
				var appended []contracts.StoredEvent
				appendHead := func(evs []contracts.NewEvent) ([]contracts.StoredEvent, error) {
					out, err := AppendAndAdvanceTx(ctx, etx, evs)
					if err != nil {
						return nil, err
					}
					appended = append(appended, out...)
					return out, nil
				}
				if _, err := SettleThreadTerminalTx(ctx, etx, appendHead, ref, contracts.SettleThreadTerminalOptions{
					WriteInterrupt: false,
					StopReason:     contracts.RawJSON(`{"type":"retries_exhausted"}`),
					Error:          contracts.RawJSON(errJSON),
				}); err != nil {
					return err
				}
				rings = append(rings, ringFromHead(etx.Current(), appended))
				if len(appended) > 0 && ref.ThreadID != contracts.MainThreadID {
					mainTx, feedAppended, err := writeThreadFeedTx(ctx, etx, appended)
					if err != nil {
						return err
					}
					if mainTx != nil && len(feedAppended) > 0 {
						rings = append(rings, ringFromHead(mainTx.Current(), feedAppended))
					}
					pTx, rptAppended, rErr := reportStopIfGraderTx(ctx, etx, "retries_exhausted", "The subagent stopped (lease_timeout).")
					if rErr != nil {
						return rErr
					}
					if pTx != nil && len(rptAppended) > 0 {
						rings = append(rings, ringFromHead(pTx.Current(), rptAppended))
					}
				}
				if _, err := tx.ExecContext(ctx,
					`UPDATE run_leases
					 SET epoch = epoch + 1, owner = NULL, lease_until = NULL, attempts = 0, last_error = NULL
					 WHERE session_id = ? AND thread_id = ?`,
					ref.SessionID, ref.ThreadID,
				); err != nil {
					return err
				}
				var otherActive int
				if err := tx.QueryRowContext(ctx,
					`SELECT COUNT(*) FROM sessions
					 WHERE session_id = ? AND thread_id != ? AND deleted_at IS NULL AND archived_at IS NULL
					   AND thread_id NOT LIKE 'ograd\\_%' AND status IN ('running', 'yielded')`,
					ref.SessionID, ref.ThreadID,
				).Scan(&otherActive); err == nil && otherActive == 0 {
					var obIDs []int64
					_ = enqueueOpenSegmentsUsageReportTx(ctx, tx, q.outbox, &obIDs, ref.SessionID, true, nowMs)
					_, _ = tx.ExecContext(ctx,
						`UPDATE runtime_segments
						 SET ended_at = GREATEST(started_at, last_heartbeat_at),
						     active_ms = GREATEST(0, last_heartbeat_at - started_at),
						     close_reason = 'lease_timeout',
						     updated_at = ?
						 WHERE session_id = ? AND ended_at IS NULL`,
						nowMs, ref.SessionID,
					)
					etx.AddPostCommitOutboxIDs(obIDs...)
				}
				return nil
			}
		}

		var modelAlias sql.NullString
		_ = tx.QueryRowContext(ctx,
			`SELECT model_alias FROM session_metadata WHERE session_id = ?`,
			ref.SessionID,
		).Scan(&modelAlias)

		newEpoch := curEpoch + 1
		newAttempts := curAttempts + 1
		newUntil := nowMs + leaseMs
		if _, err := tx.ExecContext(ctx,
			`UPDATE run_leases
			 SET epoch = ?, owner = ?, lease_until = ?, last_heartbeat_ms = ?, attempts = ?
			 WHERE session_id = ? AND thread_id = ?`,
			newEpoch, owner, newUntil, nowMs, newAttempts, ref.SessionID, ref.ThreadID,
		); err != nil {
			return err
		}
		// Claim history only feeds the trace view's owner label, so a failed write must not fail the claim.
		_, _ = tx.ExecContext(ctx,
			`INSERT IGNORE INTO run_claims (session_id, thread_id, epoch, owner, claimed_at) VALUES (?, ?, ?, ?, ?)`,
			ref.SessionID, ref.ThreadID, newEpoch, owner, nowMs,
		)

		var queueWaitMs int64
		if lc := etx.Current().LastCreatedAt; lc > 0 && nowMs > lc {
			queueWaitMs = nowMs - lc
		}
		claim = &contracts.RunClaim{
			SessionID:   ref.SessionID,
			ThreadID:    ref.ThreadID,
			Epoch:       newEpoch,
			Attempts:    newAttempts,
			LastError:   lastErr.String,
			LeaseUntil:  newUntil,
			QueueWaitMs: queueWaitMs,
			ModelAlias:  modelAlias.String,
		}
		ok = true
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	if q.doorbell != nil {
		for _, r := range rings {
			_ = q.doorbell.Notify(ctx, r)
		}
	}
	return claim, ok, nil
}

func (q *MySQLRunQueue) Renew(ctx context.Context, ref contracts.ThreadRef, epoch int64, owner string, leaseMs int64) (bool, error) {
	q.cluster.Touch(ctx, ClusterRoleRunner, owner, "", clusterAddr(ctx))
	var renewed bool
	err := q.events.WithLockedTx(ctx, func(tx *sql.Tx, lockThread func(contracts.ThreadRef) (*EventTx, error)) error {
		etx, err := lockThread(ref)
		if err != nil {
			var tnf *ThreadNotFoundError
			if errors.As(err, &tnf) {
				return nil
			}
			return err
		}
		head := etx.Current()
		if head.ArchivedAt != nil || head.DeletedAt != nil {
			return nil
		}
		nowMs, err := etx.Now(ctx)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE run_leases
			 SET lease_until = ? + ?, last_heartbeat_ms = ?
			 WHERE session_id = ? AND thread_id = ? AND epoch = ? AND owner = ?
			   AND lease_until IS NOT NULL AND lease_until > ?`,
			nowMs, leaseMs, nowMs, ref.SessionID, ref.ThreadID, epoch, owner, nowMs,
		)
		if err != nil {
			return err
		}
		n, _ := res.RowsAffected()
		renewed = n == 1
		return nil
	})
	return renewed, err
}

func (q *MySQLRunQueue) Release(ctx context.Context, ref contracts.ThreadRef, epoch int64, opts contracts.RunReleaseOptions) error {
	var rings []contracts.Ring
	err := q.events.WithLockedTx(ctx, func(tx *sql.Tx, lockThread func(contracts.ThreadRef) (*EventTx, error)) error {
		etx, err := lockThread(ref)
		if err != nil {
			var tnf *ThreadNotFoundError
			if errors.As(err, &tnf) {
				return nil
			}
			return err
		}
		if ref.ThreadID != contracts.MainThreadID {
			if _, err := lockThread(contracts.ThreadRef{SessionID: ref.SessionID, ThreadID: contracts.MainThreadID}); err != nil {
				var tnf *ThreadNotFoundError
				if !errors.As(err, &tnf) {
					return err
				}
			}
		}
		var curEpoch int64
		var curAttempts int
		var leaseUntil sql.NullInt64
		err = tx.QueryRowContext(ctx,
			`SELECT epoch, attempts, lease_until FROM run_leases WHERE session_id = ? AND thread_id = ? FOR UPDATE`,
			ref.SessionID, ref.ThreadID,
		).Scan(&curEpoch, &curAttempts, &leaseUntil)
		if errors.Is(err, sql.ErrNoRows) {
			return &OwnershipLostError{Ref: ref, Detail: "run lease missing before release"}
		}
		if err != nil {
			return err
		}
		nowMs, err := etx.Now(ctx)
		if err != nil {
			return err
		}
		if curEpoch != epoch || !leaseUntil.Valid || leaseUntil.Int64 <= nowMs {
			return &OwnershipLostError{Ref: ref, Detail: "run lease lost or expired before release"}
		}
		head := etx.Current()
		archived := head.ArchivedAt != nil || head.DeletedAt != nil

		switch {
		case opts.RestoreAttempts:
			newAttempts := curAttempts - 1
			if newAttempts < 0 {
				newAttempts = 0
			}
			if !archived && (head.Status == contracts.ThreadStatusRunning || head.WakeAt != nil) {
				if _, err := tx.ExecContext(ctx,
					`UPDATE run_leases
					 SET epoch = epoch + 1, owner = NULL, lease_until = ?, attempts = ?
					 WHERE session_id = ? AND thread_id = ?`,
					nowMs, newAttempts, ref.SessionID, ref.ThreadID,
				); err != nil {
					return err
				}
				rings = append(rings, ringFromHead(head, nil))
			} else {
				if _, err := tx.ExecContext(ctx,
					`UPDATE run_leases
					 SET epoch = epoch + 1, owner = NULL, lease_until = NULL, attempts = ?
					 WHERE session_id = ? AND thread_id = ?`,
					newAttempts, ref.SessionID, ref.ThreadID,
				); err != nil {
					return err
				}
			}

		case opts.LastError != "":
			if archived {
				if _, err := tx.ExecContext(ctx,
					`UPDATE run_leases
					 SET epoch = epoch + 1, owner = NULL, lease_until = NULL, attempts = 0, last_error = NULL
					 WHERE session_id = ? AND thread_id = ?`,
					ref.SessionID, ref.ThreadID,
				); err != nil {
					return err
				}
			} else if curAttempts >= q.maxAttempts || opts.Stop {
				errType := opts.ErrorType
				if errType == "" {
					errType = "server_error"
				}
				errJSON, _ := json.Marshal(map[string]string{
					"type":    errType,
					"message": opts.LastError,
				})
				var appended []contracts.StoredEvent
				appendHead := func(evs []contracts.NewEvent) ([]contracts.StoredEvent, error) {
					out, err := AppendAndAdvanceTx(ctx, etx, evs)
					if err != nil {
						return nil, err
					}
					appended = append(appended, out...)
					return out, nil
				}
				if _, err := SettleThreadTerminalTx(ctx, etx, appendHead, ref, contracts.SettleThreadTerminalOptions{
					WriteInterrupt: false,
					StopReason:     contracts.RawJSON(`{"type":"retries_exhausted"}`),
					Error:          contracts.RawJSON(errJSON),
				}); err != nil {
					return err
				}
				rings = append(rings, ringFromHead(etx.Current(), appended))
				if len(appended) > 0 && ref.ThreadID != contracts.MainThreadID {
					mainTx, feedAppended, err := writeThreadFeedTx(ctx, etx, appended)
					if err != nil {
						return err
					}
					if mainTx != nil && len(feedAppended) > 0 {
						rings = append(rings, ringFromHead(mainTx.Current(), feedAppended))
					}
					pTx, rptAppended, rErr := reportStopIfGraderTx(ctx, etx, "retries_exhausted", opts.LastError)
					if rErr != nil {
						return rErr
					}
					if pTx != nil && len(rptAppended) > 0 {
						rings = append(rings, ringFromHead(pTx.Current(), rptAppended))
					}
				}
				if _, err := tx.ExecContext(ctx,
					`UPDATE run_leases
					 SET epoch = epoch + 1, owner = NULL, lease_until = NULL, attempts = 0, last_error = NULL
					 WHERE session_id = ? AND thread_id = ?`,
					ref.SessionID, ref.ThreadID,
				); err != nil {
					return err
				}
				var otherActive int
				if err := tx.QueryRowContext(ctx,
					`SELECT COUNT(*) FROM sessions
					 WHERE session_id = ? AND thread_id != ? AND deleted_at IS NULL AND archived_at IS NULL
					   AND thread_id NOT LIKE 'ograd\_%' AND status IN ('running', 'yielded')`,
					ref.SessionID, ref.ThreadID,
				).Scan(&otherActive); err == nil && otherActive == 0 {
					var obIDs []int64
					_ = enqueueOpenSegmentsUsageReportTx(ctx, tx, q.outbox, &obIDs, ref.SessionID, false, nowMs)
					_, _ = tx.ExecContext(ctx,
						`UPDATE runtime_segments
						 SET ended_at = ?,
						     active_ms = GREATEST(0, ? - started_at),
						     close_reason = 'retries_exhausted',
						     updated_at = ?
						 WHERE session_id = ? AND ended_at IS NULL`,
						nowMs, nowMs, nowMs, ref.SessionID,
					)
					etx.AddPostCommitOutboxIDs(obIDs...)
				}
			} else {
				shift := curAttempts - 1
				if shift < 0 {
					shift = 0
				}
				if shift > 4 {
					shift = 4
				}
				retryAt := nowMs + q.retryBackoffMs*(1<<shift)
				if _, err := tx.ExecContext(ctx,
					`UPDATE run_leases
					 SET epoch = epoch + 1, owner = NULL, lease_until = ?, last_error = ?
					 WHERE session_id = ? AND thread_id = ?`,
					retryAt, opts.LastError, ref.SessionID, ref.ThreadID,
				); err != nil {
					return err
				}
			}

		case opts.ResetAttempts:
			if _, err := tx.ExecContext(ctx,
				`UPDATE run_leases
				 SET epoch = epoch + 1, owner = NULL, lease_until = NULL, attempts = 0, last_error = NULL
				 WHERE session_id = ? AND thread_id = ?`,
				ref.SessionID, ref.ThreadID,
			); err != nil {
				return err
			}
			if !archived && (head.Status == contracts.ThreadStatusRunning || (head.WakeAt != nil && *head.WakeAt <= nowMs)) {
				rings = append(rings, ringFromHead(head, nil))
			}

		default:
			if _, err := tx.ExecContext(ctx,
				`UPDATE run_leases
				 SET epoch = epoch + 1, owner = NULL, lease_until = NULL
				 WHERE session_id = ? AND thread_id = ?`,
				ref.SessionID, ref.ThreadID,
			); err != nil {
				return err
			}
			if !archived && (head.Status == contracts.ThreadStatusRunning || (head.WakeAt != nil && *head.WakeAt <= nowMs)) {
				rings = append(rings, ringFromHead(head, nil))
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	if q.doorbell != nil {
		for _, r := range rings {
			_ = q.doorbell.Notify(ctx, r)
		}
	}
	return nil
}

func ringFromHead(head contracts.ThreadHead, appended []contracts.StoredEvent) contracts.Ring {
	types := make([]string, 0, len(appended))
	for _, ev := range appended {
		types = append(types, ev.Type)
	}
	return contracts.Ring{
		SessionID:      head.SessionID,
		ThreadID:       head.ThreadID,
		Seq:            head.LastSeq,
		Types:          types,
		WakeAt:         head.WakeAt,
		SandboxPending: head.SandboxPending,
	}
}
