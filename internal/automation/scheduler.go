package automation

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// Engine runs background cron scanning, lease-claimed run dispatching, and outbound channel replies.
type Engine struct {
	store  *Store
	port   SessionInvokerPort
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

func NewEngine(s *Store, port SessionInvokerPort) *Engine {
	return &Engine{
		store: s,
		port:  port,
	}
}

func (e *Engine) Start(ctx context.Context) {
	if e == nil || e.store == nil || e.port == nil {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	e.cancel = cancel

	e.wg.Add(3)
	go func() {
		defer e.wg.Done()
		t := time.NewTicker(5 * time.Second)
		defer t.Stop()
		for {
			_, _ = e.ScanDueOnce(runCtx)
			select {
			case <-runCtx.Done():
				return
			case <-t.C:
			}
		}
	}()
	go func() {
		defer e.wg.Done()
		t := time.NewTicker(1 * time.Second)
		defer t.Stop()
		for {
			_, _ = e.DispatchDueOnce(runCtx)
			select {
			case <-runCtx.Done():
				return
			case <-t.C:
			}
		}
	}()
	go func() {
		defer e.wg.Done()
		t := time.NewTicker(1500 * time.Millisecond)
		defer t.Stop()
		for {
			_, _ = e.ProcessRepliesOnce(runCtx)
			select {
			case <-runCtx.Done():
				return
			case <-t.C:
			}
		}
	}()
}

func (e *Engine) Stop() {
	if e != nil && e.cancel != nil {
		e.cancel()
		e.wg.Wait()
	}
}

func deterministicJitterMs(depID string, plannedMs int64, intervalSec int) int64 {
	maxJitter := int64(30_000)
	if intervalSec > 0 {
		quarter := int64(intervalSec) * 1000 / 4
		if quarter < maxJitter {
			maxJitter = quarter
		}
	}
	if maxJitter <= 0 {
		return 0
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d", depID, plannedMs)))
	val := binary.BigEndian.Uint64(sum[:8])
	return int64(val % uint64(maxJitter))
}

// ScanDueOnce scans due cron deployments in bounded `FOR UPDATE SKIP LOCKED` batches,
// registering one idempotent run per (deployment_id, planned_at) and advancing `next_fire_at`.
func (e *Engine) ScanDueOnce(ctx context.Context) (int, error) {
	total := 0
	for {
		n, err := e.scanBatch(ctx)
		total += n
		if err != nil {
			return total, err
		}
		if n == 0 {
			return total, nil
		}
	}
}

func (e *Engine) scanBatch(ctx context.Context) (int, error) {
	nowMs, err := e.store.nowMs(ctx)
	if err != nil {
		return 0, err
	}
	nowTime := time.UnixMilli(nowMs).UTC()

	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx,
		`SELECT deployment_id, group_id, schedule_cron, schedule_timezone, overlap_policy,
		        max_lateness_seconds, next_fire_at, created_by_subject_id, created_by_attrs_json,
		        session_params_json, initial_message_json
		 FROM deployments
		 WHERE enabled = 1 AND status = 'active' AND next_fire_at IS NOT NULL AND next_fire_at <= ?
		 ORDER BY next_fire_at ASC
		 LIMIT 16 FOR UPDATE SKIP LOCKED`,
		nowMs,
	)
	if err != nil {
		return 0, err
	}
	type dueDep struct {
		id, groupID, cronExpr, tz, overlap string
		maxLateSec                         int
		plannedMs                          int64
		subID, attrsJSON, sessJSON, msgJSON string
	}
	var due []dueDep
	for rows.Next() {
		var d dueDep
		if sErr := rows.Scan(
			&d.id, &d.groupID, &d.cronExpr, &d.tz, &d.overlap,
			&d.maxLateSec, &d.plannedMs, &d.subID, &d.attrsJSON,
			&d.sessJSON, &d.msgJSON,
		); sErr != nil {
			rows.Close()
			return 0, sErr
		}
		due = append(due, d)
	}
	if rErr := rows.Err(); rErr != nil {
		rows.Close()
		return 0, rErr
	}
	rows.Close()
	if len(due) == 0 {
		return 0, tx.Commit()
	}

	registered := 0
	for _, d := range due {
		cs, pErr := ParseCron(d.cronExpr, d.tz)
		var nextFire sql.NullInt64
		intervalSec := e.store.cfg.MinIntervalSeconds
		if pErr == nil {
			if nxt, ok := cs.Next(nowTime); ok {
				nextFire = sql.NullInt64{Int64: nxt.UnixMilli(), Valid: true}
			}
			intervalSec = cs.MinIntervalSeconds(nowTime)
		}

		maxLateMs := int64(d.maxLateSec) * 1000
		if maxLateMs <= 0 {
			maxLateMs = int64(e.store.cfg.MaxLatenessSeconds) * 1000
		}
		runID, rErr := newID("run_")
		if rErr != nil {
			return 0, rErr
		}
		fireKey := fmt.Sprintf("cron:%d", d.plannedMs)
		dispAfter := d.plannedMs + deterministicJitterMs(d.id, d.plannedMs, intervalSec)
		if dispAfter < d.plannedMs {
			dispAfter = d.plannedMs
		}
		deadlineAt := dispAfter + DefaultRunDeadlineMs

		status := "pending"
		var skipReason string
		var finishedAt sql.NullInt64
		if nowMs-d.plannedMs > maxLateMs {
			status = "skipped"
			skipReason = fmt.Sprintf("missed max lateness window (%ds)", maxLateMs/1000)
			finishedAt = sql.NullInt64{Int64: nowMs, Valid: true}
		}

		if _, execErr := tx.ExecContext(ctx,
			`INSERT IGNORE INTO deployment_runs
			 (run_id, deployment_id, group_id, fire_key, trigger_source, planned_at, dispatch_after, deadline_at,
			  status, attempt, session_params_snapshot_json, initial_message_snapshot_json, overlap_policy_snapshot,
			  created_by_subject_id, created_by_attrs_json, reply_target_json, reply_status, skip_reason, finished_at, created_at, updated_at)
			 VALUES (?, ?, ?, ?, 'cron', ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, '', 'none', ?, ?, ?, ?)`,
			runID, d.id, d.groupID, fireKey, d.plannedMs, dispAfter, deadlineAt,
			status, d.sessJSON, d.msgJSON, d.overlap, d.subID, d.attrsJSON,
			skipReason, finishedAt, nowMs, nowMs,
		); execErr != nil {
			return 0, execErr
		}
		if _, execErr := tx.ExecContext(ctx,
			`UPDATE deployments SET next_fire_at = ?, updated_at = ? WHERE deployment_id = ?`,
			nextFire, nowMs, d.id,
		); execErr != nil {
			return 0, execErr
		}
		registered++
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return registered, nil
}

type claimedRun struct {
	runID           string
	depID           string
	groupID         string
	triggerSource   string
	deadlineAt      int64
	attempt         int
	claimToken      string
	sessParamsJSON  string
	initMsgJSON     string
	overlap         string
	subID           string
	attrsJSON       string
	existingSessID  string
	existingEventID string
	channelBindID   string
	correlationKey  string
	replyTargetJSON string
}

// DispatchDueOnce claims due pending runs or expired dispatching leases and invokes SessionInvokerPort outside TX.
func (e *Engine) DispatchDueOnce(ctx context.Context) (int, error) {
	dispatched := 0
	for {
		claimed, err := e.claimOneRun(ctx)
		if err != nil {
			return dispatched, err
		}
		if claimed == nil {
			return dispatched, nil
		}
		e.executeClaimedRun(ctx, claimed)
		dispatched++
	}
}

func (e *Engine) claimOneRun(ctx context.Context) (*claimedRun, error) {
	nowMs, err := e.store.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	tok, err := newID("clm_")
	if err != nil {
		return nil, err
	}

	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var c claimedRun
	row := tx.QueryRowContext(ctx,
		`SELECT run_id, deployment_id, group_id, trigger_source, deadline_at, attempt,
		        session_params_snapshot_json, initial_message_snapshot_json, overlap_policy_snapshot,
		        created_by_subject_id, created_by_attrs_json, session_id, input_event_id,
		        channel_binding_id, correlation_key, reply_target_json
		 FROM deployment_runs
		 WHERE (status = 'pending' AND dispatch_after <= ?)
		    OR (status = 'dispatching' AND (lease_until IS NULL OR lease_until <= ?))
		 ORDER BY dispatch_after ASC, id ASC
		 LIMIT 1 FOR UPDATE SKIP LOCKED`,
		nowMs, nowMs,
	)
	err = row.Scan(
		&c.runID, &c.depID, &c.groupID, &c.triggerSource, &c.deadlineAt, &c.attempt,
		&c.sessParamsJSON, &c.initMsgJSON, &c.overlap,
		&c.subID, &c.attrsJSON, &c.existingSessID, &c.existingEventID,
		&c.channelBindID, &c.correlationKey, &c.replyTargetJSON,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, tx.Commit()
	}
	if err != nil {
		return nil, err
	}
	c.attempt++
	c.claimToken = tok
	leaseUntil := nowMs + DefaultClaimLeaseMs

	var outIDs []int64
	if _, err := tx.ExecContext(ctx,
		`UPDATE deployment_runs
		 SET status = 'dispatching', attempt = ?, claim_token = ?, lease_until = ?,
		     started_at = COALESCE(started_at, ?), updated_at = ?
		 WHERE run_id = ?`,
		c.attempt, tok, leaseUntil, nowMs, nowMs, c.runID,
	); err != nil {
		return nil, err
	}
	if e.store.outbox != nil && c.attempt == 1 {
		ids, eErr := e.store.outbox.EnqueueWorkspaceEventInTx(ctx, tx, c.groupID, "deployment_run.started", "deployment_run", c.runID, map[string]any{
			"deployment_id":  c.depID,
			"trigger_source": c.triggerSource,
		}, nowMs)
		if eErr != nil {
			return nil, eErr
		}
		outIDs = append(outIDs, ids...)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if e.store.outbox != nil && len(outIDs) > 0 {
		e.store.outbox.Notify(outIDs...)
	}
	return &c, nil
}

func (e *Engine) finishRunDeadlineExceeded(ctx context.Context, c *claimedRun, nowMs int64) {
	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`UPDATE deployment_runs
		 SET status = 'failed', error_code = 'deadline_exceeded', error_message = 'run expired past deadline before dispatch',
		     lease_until = NULL, finished_at = ?, updated_at = ?
		 WHERE run_id = ? AND group_id = ? AND claim_token = ?`,
		nowMs, nowMs, c.runID, c.groupID, c.claimToken,
	)
	if err != nil {
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return
	}
	if c.triggerSource != "channel" {
		_, _ = tx.ExecContext(ctx,
			`UPDATE deployments SET last_run_id = ?, last_run_status = 'failed', updated_at = ?
			 WHERE deployment_id = ? AND group_id = ?`,
			c.runID, nowMs, c.depID, c.groupID,
		)
	}
	var outIDs []int64
	if e.store.outbox != nil {
		if ids, eErr := e.store.outbox.EnqueueWorkspaceEventInTx(ctx, tx, c.groupID, "deployment_run.failed", "deployment_run", c.runID, map[string]any{
			"deployment_id": c.depID,
			"error_code":    "deadline_exceeded",
		}, nowMs); eErr == nil {
			outIDs = append(outIDs, ids...)
		}
	}
	if err := tx.Commit(); err == nil && e.store.outbox != nil && len(outIDs) > 0 {
		e.store.outbox.Notify(outIDs...)
	}
}

func (e *Engine) executeClaimedRun(ctx context.Context, c *claimedRun) {
	nowMs, _ := e.store.nowMs(ctx)
	if c.deadlineAt > 0 && nowMs >= c.deadlineAt && c.existingSessID == "" {
		e.finishRunDeadlineExceeded(ctx, c, nowMs)
		return
	}
	var attrs map[string]string
	_ = json.Unmarshal([]byte(c.attrsJSON), &attrs)
	principal := contracts.AuthPrincipal{
		GroupID:    c.groupID,
		SubjectID:  c.subID,
		TokenID:    "0",
		TokenType:  "automation",
		Attributes: attrs,
	}

	// 1. Check `forbid` overlap against previous run's session (unless channel reuse_session or already created on crash retry).
	if c.overlap == "forbid" && c.existingSessID == "" && c.triggerSource != "channel" {
		var prevSessID string
		_ = e.store.db.QueryRowContext(ctx,
			`SELECT last_session_id FROM deployments WHERE deployment_id = ? AND group_id = ?`,
			c.depID, c.groupID,
		).Scan(&prevSessID)
		if prevSessID != "" {
			if st, sErr := e.port.GetSessionStatus(ctx, c.groupID, prevSessID); sErr == nil && st != nil && st.Status == "running" {
				e.finishRunSkipped(ctx, c, fmt.Sprintf("previous session %s still running", prevSessID), nowMs)
				return
			}
		}
	}

	// 2. For channel `reuse_session`, check `channel_session_mappings`.
	sessID := c.existingSessID
	if sessID == "" && c.triggerSource == "channel" && c.overlap == "reuse_session" && c.channelBindID != "" && c.correlationKey != "" {
		var mappedSessID string
		if err := e.store.db.QueryRowContext(ctx,
			`SELECT session_id FROM channel_session_mappings WHERE group_id = ? AND binding_id = ? AND correlation_key = ?`,
			c.groupID, c.channelBindID, c.correlationKey,
		).Scan(&mappedSessID); err == nil && mappedSessID != "" {
			if st, sErr := e.port.GetSessionStatus(ctx, c.groupID, mappedSessID); sErr == nil && st != nil && st.Status != "terminated" {
				sessID = mappedSessID
			}
		}
	}

	// 3. Create session (idempotent key `<run_id>:create`), reserving mapping atomically for `reuse_session`.
	if sessID == "" {
		createdID, err := e.port.CreateSession(ctx, principal, c.runID+":create", contracts.RawJSON(c.sessParamsJSON))
		if err != nil {
			e.handleRunFailure(ctx, c, err, nowMs)
			return
		}
		sessID = createdID
		if c.triggerSource == "channel" && c.overlap == "reuse_session" && c.channelBindID != "" && c.correlationKey != "" {
			_, _ = e.store.db.ExecContext(ctx,
				`INSERT IGNORE INTO channel_session_mappings (group_id, binding_id, correlation_key, session_id, last_reply_seq, created_at, updated_at)
				 VALUES (?, ?, ?, ?, 0, ?, ?)`,
				c.groupID, c.channelBindID, c.correlationKey, sessID, nowMs, nowMs,
			)
			var winnerID string
			if err := e.store.db.QueryRowContext(ctx,
				`SELECT session_id FROM channel_session_mappings WHERE group_id = ? AND binding_id = ? AND correlation_key = ?`,
				c.groupID, c.channelBindID, c.correlationKey,
			).Scan(&winnerID); err == nil && winnerID != "" {
				if winnerID != sessID {
					if st, sErr := e.port.GetSessionStatus(ctx, c.groupID, winnerID); sErr == nil && st != nil && st.Status != "terminated" {
						sessID = winnerID
					} else {
						uRes, uErr := e.store.db.ExecContext(ctx,
							`UPDATE channel_session_mappings SET session_id = ?, last_reply_seq = 0, updated_at = ? WHERE group_id = ? AND binding_id = ? AND correlation_key = ? AND session_id = ?`,
							sessID, nowMs, c.groupID, c.channelBindID, c.correlationKey, winnerID,
						)
						if uErr == nil {
							if aff, _ := uRes.RowsAffected(); aff == 0 {
								var finalWinner string
								if e.store.db.QueryRowContext(ctx,
									`SELECT session_id FROM channel_session_mappings WHERE group_id = ? AND binding_id = ? AND correlation_key = ?`,
									c.groupID, c.channelBindID, c.correlationKey,
								).Scan(&finalWinner) == nil && finalWinner != "" {
									sessID = finalWinner
								}
							}
						}
					}
				}
			}
		}
		_, _ = e.store.db.ExecContext(ctx,
			`UPDATE deployment_runs SET session_id = ?, updated_at = ? WHERE run_id = ? AND group_id = ? AND claim_token = ?`,
			sessID, nowMs, c.runID, c.groupID, c.claimToken,
		)
	}

	// 4. Send initial user.message (idempotent key `<run_id>:input`).
	eventID := c.existingEventID
	if eventID == "" {
		eid, err := e.port.SendUserMessage(ctx, principal, sessID, c.runID+":input", contracts.RawJSON(c.initMsgJSON))
		if err != nil {
			e.handleRunFailure(ctx, c, err, nowMs)
			return
		}
		eventID = eid
	}

	// 5. Mark run succeeded atomically with workspace event & channel session mapping.
	e.finishRunSucceeded(ctx, c, sessID, eventID, nowMs)
}

func (e *Engine) finishRunSkipped(ctx context.Context, c *claimedRun, reason string, nowMs int64) {
	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	_, _ = tx.ExecContext(ctx,
		`UPDATE deployment_runs
		 SET status = 'skipped', skip_reason = ?, lease_until = NULL, finished_at = ?, updated_at = ?
		 WHERE run_id = ? AND claim_token = ?`,
		reason, nowMs, nowMs, c.runID, c.claimToken,
	)
	if c.triggerSource != "channel" {
		_, _ = tx.ExecContext(ctx,
			`UPDATE deployments SET last_run_id = ?, last_run_status = 'skipped', updated_at = ?
			 WHERE deployment_id = ? AND group_id = ?`,
			c.runID, nowMs, c.depID, c.groupID,
		)
	}
	_ = tx.Commit()
}

func (e *Engine) finishRunSucceeded(ctx context.Context, c *claimedRun, sessID, eventID string, nowMs int64) {
	replyStatus := "none"
	if c.triggerSource == "channel" && strings.TrimSpace(c.replyTargetJSON) != "" {
		replyStatus = "pending"
	}
	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE deployment_runs
		 SET status = 'succeeded', session_id = ?, input_event_id = ?, reply_status = ?,
		     lease_until = NULL, finished_at = ?, updated_at = ?
		 WHERE run_id = ? AND claim_token = ?`,
		sessID, eventID, replyStatus, nowMs, nowMs, c.runID, c.claimToken,
	)
	if err != nil {
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return // Claim lost before finalize.
	}
	if c.triggerSource == "channel" && c.channelBindID != "" && c.correlationKey != "" {
		_, _ = tx.ExecContext(ctx,
			`INSERT INTO channel_session_mappings (group_id, binding_id, correlation_key, session_id, last_reply_seq, created_at, updated_at)
			 VALUES (?, ?, ?, ?, 0, ?, ?)
			 ON DUPLICATE KEY UPDATE
			   last_reply_seq = IF(session_id = VALUES(session_id), last_reply_seq, 0),
			   session_id = VALUES(session_id),
			   updated_at = VALUES(updated_at)`,
			c.groupID, c.channelBindID, c.correlationKey, sessID, nowMs, nowMs,
		)
	} else {
		_, _ = tx.ExecContext(ctx,
			`UPDATE deployments
			 SET consecutive_402_count = 0, last_session_id = ?, last_run_id = ?, last_run_status = 'succeeded', updated_at = ?
			 WHERE deployment_id = ? AND group_id = ?`,
			sessID, c.runID, nowMs, c.depID, c.groupID,
		)
	}

	var outIDs []int64
	if e.store.outbox != nil {
		ids, eErr := e.store.outbox.EnqueueWorkspaceEventInTx(ctx, tx, c.groupID, "deployment_run.succeeded", "deployment_run", c.runID, map[string]any{
			"deployment_id": c.depID,
			"session_id":    sessID,
		}, nowMs)
		if eErr != nil {
			return
		}
		outIDs = append(outIDs, ids...)
	}
	if err := tx.Commit(); err != nil {
		return
	}
	if e.store.outbox != nil && len(outIDs) > 0 {
		e.store.outbox.Notify(outIDs...)
	}
}

func (e *Engine) handleRunFailure(ctx context.Context, c *claimedRun, rawErr error, nowMs int64) {
	statusCode := 500
	errCode := "internal_error"
	errMsg := rawErr.Error()
	retryable := true

	var invErr *InvokeError
	if errors.As(rawErr, &invErr) {
		statusCode = invErr.StatusCode
		errCode = invErr.Code
		errMsg = invErr.Message
		retryable = invErr.Retryable || statusCode == 429 || statusCode == 503 || statusCode >= 500
	} else if errors.Is(rawErr, context.DeadlineExceeded) {
		retryable = true
	}
	if len(errMsg) > 1000 {
		errMsg = errMsg[:1000]
	}

	// Retry transient errors (429/503/5xx/timeout) until deadline_at.
	if retryable && nowMs < c.deadlineAt {
		backoffMs := int64(2000) << minInt(c.attempt-1, 5)
		if backoffMs > 60_000 {
			backoffMs = 60_000
		}
		nextDisp := nowMs + backoffMs
		if nextDisp < c.deadlineAt {
			_, _ = e.store.db.ExecContext(ctx,
				`UPDATE deployment_runs
				 SET status = 'pending', dispatch_after = ?, lease_until = NULL, claim_token = '',
				     error_code = ?, error_message = ?, updated_at = ?
				 WHERE run_id = ? AND claim_token = ?`,
				nextDisp, errCode, errMsg, nowMs, c.runID, c.claimToken,
			)
			return
		}
	}

	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE deployment_runs
		 SET status = 'failed', error_code = ?, error_message = ?, lease_until = NULL, finished_at = ?, updated_at = ?
		 WHERE run_id = ? AND claim_token = ?`,
		errCode, errMsg, nowMs, nowMs, c.runID, c.claimToken,
	)
	if err != nil {
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return
	}

	var outIDs []int64
	if e.store.outbox != nil {
		ids, eErr := e.store.outbox.EnqueueWorkspaceEventInTx(ctx, tx, c.groupID, "deployment_run.failed", "deployment_run", c.runID, map[string]any{
			"deployment_id": c.depID,
			"error_code":    errCode,
		}, nowMs)
		if eErr != nil {
			return
		}
		outIDs = append(outIDs, ids...)
	}

	pauseImmediate := statusCode >= 400 && statusCode < 500 && statusCode != 429 && statusCode != 402 && statusCode != 409
	is402 := statusCode == 402

	if c.triggerSource != "channel" {
		if is402 {
			var cur402 int
			_ = tx.QueryRowContext(ctx,
				`SELECT consecutive_402_count FROM deployments WHERE deployment_id = ? AND group_id = ? FOR UPDATE`,
				c.depID, c.groupID,
			).Scan(&cur402)
			cur402++
			if cur402 >= 3 {
				_, _ = tx.ExecContext(ctx,
					`UPDATE deployments
					 SET enabled = 0, status = 'paused', paused_reason = ?, consecutive_402_count = ?, next_fire_at = NULL,
					     last_run_id = ?, last_run_status = 'failed', updated_at = ?
					 WHERE deployment_id = ? AND group_id = ? AND archived_at IS NULL`,
					errMsg, cur402, c.runID, nowMs, c.depID, c.groupID,
				)
				if e.store.outbox != nil {
					ids, _ := e.store.outbox.EnqueueWorkspaceEventInTx(ctx, tx, c.groupID, "deployment.paused", "deployment", c.depID, map[string]any{"paused_reason": errMsg}, nowMs)
					outIDs = append(outIDs, ids...)
				}
			} else {
				_, _ = tx.ExecContext(ctx,
					`UPDATE deployments SET consecutive_402_count = ?, last_run_id = ?, last_run_status = 'failed', updated_at = ? WHERE deployment_id = ? AND group_id = ?`,
					cur402, c.runID, nowMs, c.depID, c.groupID,
				)
			}
		} else if pauseImmediate {
			_, _ = tx.ExecContext(ctx,
				`UPDATE deployments
				 SET enabled = 0, status = 'paused', paused_reason = ?, next_fire_at = NULL,
				     last_run_id = ?, last_run_status = 'failed', updated_at = ?
				 WHERE deployment_id = ? AND group_id = ? AND archived_at IS NULL`,
				errMsg, c.runID, nowMs, c.depID, c.groupID,
			)
			if e.store.outbox != nil {
				ids, _ := e.store.outbox.EnqueueWorkspaceEventInTx(ctx, tx, c.groupID, "deployment.paused", "deployment", c.depID, map[string]any{"paused_reason": errMsg}, nowMs)
				outIDs = append(outIDs, ids...)
			}
		} else {
			_, _ = tx.ExecContext(ctx,
				`UPDATE deployments SET last_run_id = ?, last_run_status = 'failed', updated_at = ? WHERE deployment_id = ? AND group_id = ?`,
				c.runID, nowMs, c.depID, c.groupID,
			)
		}
	} else if pauseImmediate && c.channelBindID != "" {
		_, _ = tx.ExecContext(ctx,
			`UPDATE channel_bindings SET status = 'paused', updated_at = ? WHERE binding_id = ? AND group_id = ? AND status = 'active'`,
			nowMs, c.channelBindID, c.groupID,
		)
	}

	if err := tx.Commit(); err != nil {
		return
	}
	if e.store.outbox != nil && len(outIDs) > 0 {
		e.store.outbox.Notify(outIDs...)
	}
}

// ProcessRepliesOnce claims pending channel replies in short FOR UPDATE SKIP LOCKED transactions,
// checks session settlement outside DB transactions, and sends topic replies with sealed bot tokens.
func (e *Engine) ProcessRepliesOnce(ctx context.Context) (int, error) {
	sentCount := 0
	var skipIDs []string
	for len(skipIDs) < 128 {
		item, err := e.claimOnePendingReply(ctx, skipIDs)
		if err != nil {
			return sentCount, err
		}
		if item == nil {
			return sentCount, nil
		}
		st, sErr := e.port.GetSessionStatus(ctx, item.groupID, item.sessionID)
		if sErr != nil || st == nil || st.Status == "running" || st.Status == "rescheduling" {
			skipIDs = append(skipIDs, item.runID)
			nowMs, _ := e.store.nowMs(ctx)
			_, _ = e.store.db.ExecContext(ctx,
				`UPDATE deployment_runs SET reply_status = 'pending', updated_at = ? WHERE run_id = ? AND group_id = ? AND reply_status = 'sending'`,
				nowMs, item.runID, item.groupID,
			)
			continue
		}
		var afterSeq int64
		if item.bindID != "" && item.corrKey != "" {
			_ = e.store.db.QueryRowContext(ctx,
				`SELECT COALESCE(last_reply_seq, 0) FROM channel_session_mappings WHERE group_id = ? AND binding_id = ? AND correlation_key = ? AND session_id = ?`,
				item.groupID, item.bindID, item.corrKey, item.sessionID,
			).Scan(&afterSeq)
		}
		summary, sumErr := e.port.ReadSessionReplySummary(ctx, item.groupID, item.sessionID, afterSeq)
		if sumErr != nil {
			nowMs, _ := e.store.nowMs(ctx)
			var notFound *store.ThreadNotFoundError
			if errors.As(sumErr, &notFound) || item.deadlineAt <= nowMs {
				_, _ = e.store.db.ExecContext(ctx,
					`UPDATE deployment_runs SET reply_status = 'failed', lease_until = NULL, updated_at = ? WHERE run_id = ? AND group_id = ? AND reply_status = 'sending'`,
					nowMs, item.runID, item.groupID,
				)
			} else {
				skipIDs = append(skipIDs, item.runID)
				_, _ = e.store.db.ExecContext(ctx,
					`UPDATE deployment_runs SET reply_status = 'pending', lease_until = ?, updated_at = ? WHERE run_id = ? AND group_id = ? AND reply_status = 'sending'`,
					nowMs+2_000, nowMs, item.runID, item.groupID,
				)
			}
			continue
		}

		var targetMap map[string]any
		_ = json.Unmarshal([]byte(item.targetJSON), &targetMap)
		connID, _ := targetMap["connection_id"].(string)

		var provider, cfgJSON, encDEK, ct string
		if connID == "" || e.store.db.QueryRowContext(ctx,
			`SELECT provider, config_json, encrypted_dek_b64, secret_ciphertext_b64
			 FROM channel_connections WHERE connection_id = ? AND group_id = ?`,
			connID, item.groupID,
		).Scan(&provider, &cfgJSON, &encDEK, &ct) != nil {
			nowMs, _ := e.store.nowMs(ctx)
			_, _ = e.store.db.ExecContext(ctx,
				`UPDATE deployment_runs SET reply_status = 'failed', lease_until = NULL, updated_at = ? WHERE run_id = ? AND group_id = ? AND reply_status = 'sending'`,
				nowMs, item.runID, item.groupID,
			)
			continue
		}
		bundle, bErr := openChannelSecretBundle(encDEK, ct, e.store.masterKey, item.groupID, connID)
		if bErr != nil {
			log.Printf("automation reply secret decrypt error (run=%s): %v", item.runID, bErr)
			nowMs, _ := e.store.nowMs(ctx)
			_, _ = e.store.db.ExecContext(ctx,
				`UPDATE deployment_runs SET reply_status = 'failed', lease_until = NULL, updated_at = ? WHERE run_id = ? AND group_id = ? AND reply_status = 'sending'`,
				nowMs, item.runID, item.groupID,
			)
			continue
		}
		var cfgMap map[string]any
		_ = json.Unmarshal([]byte(cfgJSON), &cfgMap)

		adapter := e.store.adapterForProvider(provider)
		sendErr := adapter.SendReply(ctx, cfgMap, bundle.SigningSecret, OutboundReply{
			ReplyTarget:    targetMap,
			SessionID:      item.sessionID,
			Text:           summary.Text,
			ConsoleURL:     summary.ConsoleURL,
			BotAccessToken: bundle.BotAccessToken,
		})
		nowMs, _ := e.store.nowMs(ctx)
		if sendErr != nil {
			log.Printf("automation reply delivery error (run=%s): %v", item.runID, sendErr)
			if isPermanentReplyError(sendErr) || item.deadlineAt <= nowMs {
				_, _ = e.store.db.ExecContext(ctx,
					`UPDATE deployment_runs SET reply_status = 'failed', lease_until = NULL, updated_at = ? WHERE run_id = ? AND group_id = ? AND reply_status = 'sending'`,
					nowMs, item.runID, item.groupID,
				)
			} else {
				skipIDs = append(skipIDs, item.runID)
				_, _ = e.store.db.ExecContext(ctx,
					`UPDATE deployment_runs SET reply_status = 'pending', lease_until = ?, updated_at = ? WHERE run_id = ? AND group_id = ? AND reply_status = 'sending'`,
					nowMs+2_000, nowMs, item.runID, item.groupID,
				)
			}
			continue
		}
		_, _ = e.store.db.ExecContext(ctx,
			`UPDATE deployment_runs SET reply_status = 'sent', lease_until = NULL, updated_at = ? WHERE run_id = ? AND group_id = ? AND reply_status = 'sending'`,
			nowMs, item.runID, item.groupID,
		)
		if item.bindID != "" && item.corrKey != "" && summary.LastSeq > 0 {
			_, _ = e.store.db.ExecContext(ctx,
				`UPDATE channel_session_mappings SET last_reply_seq = ?, updated_at = ? WHERE group_id = ? AND binding_id = ? AND correlation_key = ? AND session_id = ?`,
				summary.LastSeq, nowMs, item.groupID, item.bindID, item.corrKey, item.sessionID,
			)
		}
		sentCount++
	}
	return sentCount, nil
}

type pendingReplyItem struct {
	runID, groupID, sessionID, bindID, corrKey, targetJSON string
	deadlineAt                                              int64
}

func isPermanentReplyError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, code := range []string{"status 400", "status 401", "status 403", "status 404", "status 410", "status 422"} {
		if strings.Contains(msg, code) {
			return true
		}
	}
	return false
}

func (e *Engine) claimOnePendingReply(ctx context.Context, excludeRunIDs []string) (*pendingReplyItem, error) {
	nowMs, err := e.store.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	tx, err := e.store.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	args := []any{nowMs, nowMs - 30_000}
	excludeSQL := ""
	if len(excludeRunIDs) > 0 {
		placeholders := strings.Repeat("?,", len(excludeRunIDs))
		excludeSQL = " AND run_id NOT IN (" + placeholders[:len(placeholders)-1] + ")"
		for _, rid := range excludeRunIDs {
			args = append(args, rid)
		}
	}
	q := `SELECT run_id, group_id, session_id, channel_binding_id, correlation_key, reply_target_json, deadline_at
		 FROM deployment_runs
		 WHERE ((reply_status = 'pending' AND (lease_until IS NULL OR lease_until <= ?)) OR (reply_status = 'sending' AND updated_at <= ?))
		   AND status = 'succeeded' AND session_id != ''` + excludeSQL + `
		 ORDER BY updated_at ASC, id ASC
		 LIMIT 1 FOR UPDATE SKIP LOCKED`
	var item pendingReplyItem
	err = tx.QueryRowContext(ctx, q, args...).Scan(&item.runID, &item.groupID, &item.sessionID, &item.bindID, &item.corrKey, &item.targetJSON, &item.deadlineAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, tx.Commit()
	}
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE deployment_runs SET reply_status = 'sending', updated_at = ? WHERE run_id = ? AND group_id = ?`,
		nowMs, item.runID, item.groupID,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &item, nil
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
