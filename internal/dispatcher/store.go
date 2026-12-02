// Package dispatcher implements the Feishu-aligned Sandbox Dispatcher and Reconciler.
// By architecture invariant, this package ONLY writes/reads the `sandboxes` table and
// communicates with Control Plane strictly through contracts.WorkQueue and RebuildReporter.
package dispatcher

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"time"
)

// SandboxRow mirrors a row of the `sandboxes` desired-state table.
type SandboxRow struct {
	SandboxID           string
	GroupID             string
	SessionID           string
	Generation          int64
	Attempt             int
	Provider            string
	ProviderInstanceRef string
	VolumeRef           string
	EnvironmentBuildID  string
	State               string
	StateDetail         string
	IdleSince           int64
	PausedAt            int64
	OutputsPending      int
	VolumeDeletedAt     *int64
	CreatedAt           int64
	UpdatedAt           int64
}

// SandboxStateStore persists the dispatcher's local/remote desired-state table (`sandboxes`).
type SandboxStateStore interface {
	UpsertCreating(ctx context.Context, groupID, sessionID string, generation int64, provider, volumeRef, envBuildID string) (SandboxRow, error)
	MarkRunning(ctx context.Context, sandboxID, instanceRef string) error
	MarkState(ctx context.Context, sandboxID, state, detail string) error
	MarkVolumeDeleted(ctx context.Context, sessionID string) error
	HasPriorGeneration(ctx context.Context, sessionID string, generation int64) (bool, error)
	ListNonDeleted(ctx context.Context) ([]SandboxRow, error)
	ListBySession(ctx context.Context, sessionID string) ([]SandboxRow, error)
}

// SandboxTable exclusively owns reads and writes to the `sandboxes` MySQL table.
type SandboxTable struct {
	db    *sql.DB
	clock func() int64
}

func NewSandboxTable(db *sql.DB, clock func() int64) *SandboxTable {
	return &SandboxTable{db: db, clock: clock}
}

func (t *SandboxTable) nowMs() int64 {
	if t.clock != nil {
		return t.clock()
	}
	return time.Now().UnixMilli()
}

func newSandboxID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "sbx_" + hex.EncodeToString(b[:])
}

// UpsertCreating writes the desired-state `sandboxes` row BEFORE calling SandboxProvider.Create.
// Because uk_sandboxes_session_gen is unique on (session_id, generation), retries on the same
// generation atomically increment `attempt` and reset `state = 'creating'`.
func (t *SandboxTable) UpsertCreating(
	ctx context.Context,
	groupID, sessionID string,
	generation int64,
	provider, volumeRef, envBuildID string,
) (SandboxRow, error) {
	now := t.nowMs()
	id := newSandboxID()
	_, err := t.db.ExecContext(ctx,
		`INSERT INTO sandboxes (
		   sandbox_id, group_id, session_id, generation, attempt,
		   provider, provider_instance_ref, volume_ref, environment_build_id,
		   state, state_detail, idle_since, paused_at, outputs_pending,
		   volume_deleted_at, created_at, updated_at
		 ) VALUES (?, ?, ?, ?, 1, ?, '', ?, ?, 'creating', '', 0, 0, 0, NULL, ?, ?)
		 ON DUPLICATE KEY UPDATE
		   attempt = attempt + 1,
		   provider = VALUES(provider),
		   provider_instance_ref = '',
		   volume_ref = VALUES(volume_ref),
		   environment_build_id = VALUES(environment_build_id),
		   state = 'creating',
		   state_detail = '',
		   updated_at = VALUES(updated_at)`,
		id, groupID, sessionID, generation, provider, volumeRef, envBuildID, now, now,
	)
	if err != nil {
		return SandboxRow{}, err
	}
	return t.GetBySessionGen(ctx, sessionID, generation)
}

func (t *SandboxTable) GetBySessionGen(ctx context.Context, sessionID string, generation int64) (SandboxRow, error) {
	row := t.db.QueryRowContext(ctx,
		`SELECT sandbox_id, group_id, session_id, generation, attempt,
		        provider, provider_instance_ref, volume_ref, environment_build_id,
		        state, state_detail, idle_since, paused_at, outputs_pending,
		        volume_deleted_at, created_at, updated_at
		 FROM sandboxes
		 WHERE session_id = ? AND generation = ?`,
		sessionID, generation,
	)
	return scanSandboxRow(row)
}

func scanSandboxRow(scanner interface{ Scan(...any) error }) (SandboxRow, error) {
	var r SandboxRow
	var volDel sql.NullInt64
	err := scanner.Scan(
		&r.SandboxID, &r.GroupID, &r.SessionID, &r.Generation, &r.Attempt,
		&r.Provider, &r.ProviderInstanceRef, &r.VolumeRef, &r.EnvironmentBuildID,
		&r.State, &r.StateDetail, &r.IdleSince, &r.PausedAt, &r.OutputsPending,
		&volDel, &r.CreatedAt, &r.UpdatedAt,
	)
	if err != nil {
		return SandboxRow{}, err
	}
	if volDel.Valid {
		v := volDel.Int64
		r.VolumeDeletedAt = &v
	}
	return r, nil
}

func (t *SandboxTable) MarkRunning(ctx context.Context, sandboxID, instanceRef string) error {
	now := t.nowMs()
	_, err := t.db.ExecContext(ctx,
		`UPDATE sandboxes
		 SET provider_instance_ref = ?, state = 'running', state_detail = '', updated_at = ?
		 WHERE sandbox_id = ?`,
		instanceRef, now, sandboxID,
	)
	return err
}

func (t *SandboxTable) MarkState(ctx context.Context, sandboxID, state, detail string) error {
	now := t.nowMs()
	idleSince := int64(0)
	if state == "stopped" {
		idleSince = now
	}
	_, err := t.db.ExecContext(ctx,
		`UPDATE sandboxes
		 SET state = ?, state_detail = ?, idle_since = CASE WHEN ? > 0 THEN ? ELSE idle_since END, updated_at = ?
		 WHERE sandbox_id = ?`,
		state, detail, idleSince, idleSince, now, sandboxID,
	)
	return err
}

func (t *SandboxTable) MarkVolumeDeleted(ctx context.Context, sessionID string) error {
	now := t.nowMs()
	_, err := t.db.ExecContext(ctx,
		`UPDATE sandboxes
		 SET state = 'deleted', volume_deleted_at = COALESCE(volume_deleted_at, ?), updated_at = ?
		 WHERE session_id = ?`,
		now, now, sessionID,
	)
	return err
}

func (t *SandboxTable) HasPriorGeneration(ctx context.Context, sessionID string, generation int64) (bool, error) {
	var dummy int
	err := t.db.QueryRowContext(ctx,
		`SELECT 1 FROM sandboxes WHERE session_id = ? AND generation < ? LIMIT 1`,
		sessionID, generation,
	).Scan(&dummy)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (t *SandboxTable) ListNonDeleted(ctx context.Context) ([]SandboxRow, error) {
	rows, err := t.db.QueryContext(ctx,
		`SELECT sandbox_id, group_id, session_id, generation, attempt,
		        provider, provider_instance_ref, volume_ref, environment_build_id,
		        state, state_detail, idle_since, paused_at, outputs_pending,
		        volume_deleted_at, created_at, updated_at
		 FROM sandboxes
		 WHERE volume_deleted_at IS NULL AND state <> 'deleted'`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SandboxRow
	for rows.Next() {
		r, err := scanSandboxRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (t *SandboxTable) ListBySession(ctx context.Context, sessionID string) ([]SandboxRow, error) {
	rows, err := t.db.QueryContext(ctx,
		`SELECT sandbox_id, group_id, session_id, generation, attempt,
		        provider, provider_instance_ref, volume_ref, environment_build_id,
		        state, state_detail, idle_since, paused_at, outputs_pending,
		        volume_deleted_at, created_at, updated_at
		 FROM sandboxes
		 WHERE session_id = ?`,
		sessionID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []SandboxRow
	for rows.Next() {
		r, err := scanSandboxRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
