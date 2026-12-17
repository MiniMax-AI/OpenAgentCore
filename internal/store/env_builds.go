package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

const (
	BuildStatusWaiting  = "waiting"
	BuildStatusBuilding = "building"
	BuildStatusReady    = "ready"
	BuildStatusError    = "error"

	// buildLeaseMs is how long a build may go without a report from its dispatcher before
	// another may start it again. A dispatcher reports every few seconds.
	buildLeaseMs = 60_000
	// buildLogMaxBytes is where a build's log stops growing.
	buildLogMaxBytes = 4 << 20
)

// EnvironmentBuildRecord mirrors a row in environment_builds.
type EnvironmentBuildRecord struct {
	BuildID      string            `json:"id"`
	EnvID        string            `json:"environment_id"`
	GroupID      string            `json:"-"`
	BuildSpec    contracts.RawJSON `json:"build_spec"`
	Status       string            `json:"status"`
	Provider     string            `json:"provider"`
	ProviderRef  contracts.RawJSON `json:"provider_ref,omitempty"`
	StatusReason contracts.RawJSON `json:"status_reason,omitempty"`
	LogsText     string            `json:"-"`
	StartedAt    int64             `json:"started_at,omitempty"`
	FinishedAt   int64             `json:"finished_at,omitempty"`
	CreatedAt    int64             `json:"created_at"`
	// Installed is what the build found once it had installed the software.
	Installed contracts.RawJSON `json:"installed,omitempty"`
}

// EnvironmentBuildStore keeps the builds of environments. It runs none of them: a build
// waits here until the dispatcher that runs the sandboxes claims it, and the dispatcher
// reports the log and the outcome back.
type EnvironmentBuildStore struct {
	db     *sql.DB
	outbox *OutboxStore
	clock  func() int64
	// SandboxMaxResources is the most the installation gives a sandbox, a build's too; a
	// field left at zero is the default size.
	SandboxMaxResources contracts.EnvironmentResources
}

var _ contracts.EnvironmentBuildQueue = (*EnvironmentBuildStore)(nil)

func NewEnvironmentBuildStore(db *sql.DB, outbox *OutboxStore, clock ...func() int64) *EnvironmentBuildStore {
	s := &EnvironmentBuildStore{db: db, outbox: outbox}
	if len(clock) > 0 {
		s.clock = clock[0]
	}
	return s
}

func (s *EnvironmentBuildStore) nowMs(ctx context.Context) (int64, error) {
	if s.clock != nil {
		return s.clock(), nil
	}
	return queryDBNowMs(ctx, s.db)
}

// CreateBuild starts a build of the environment's saved software. force rebuilds what a
// dispatcher has cached.
func (s *EnvironmentBuildStore) CreateBuild(ctx context.Context, groupID, envID string, force bool) (*EnvironmentBuildRecord, error) {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	var buildID string
	err = withTx(ctx, s.db, func(tx *sql.Tx) error {
		buildID, err = createBuildTx(ctx, tx, groupID, envID, force, now)
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.GetBuild(ctx, groupID, envID, buildID)
}

// createBuildTx queues a build of the environment as it is saved and returns its id.
func createBuildTx(ctx context.Context, tx *sql.Tx, groupID, envID string, force bool, now int64) (string, error) {
	var config string
	var arch sql.NullInt64
	qErr := tx.QueryRowContext(ctx,
		`SELECT config_json, archived_at FROM environments WHERE env_id = ? AND group_id = ? FOR UPDATE`,
		envID, groupID,
	).Scan(&config, &arch)
	if errors.Is(qErr, sql.ErrNoRows) {
		return "", newValidationErr(404, contracts.ErrorTypeNotFound, fmt.Sprintf("No environment %s.", envID))
	}
	if qErr != nil {
		return "", qErr
	}
	if arch.Valid {
		return "", &InvalidInputError{Message: fmt.Sprintf("Environment %s is archived.", envID)}
	}
	spec := contracts.EnvironmentBuildSpecFromConfig(contracts.RawJSON(config))
	if !spec.HasSoftware() {
		return "", &InvalidInputError{Message: fmt.Sprintf("Environment %s has no base image, packages or steps to build.", envID)}
	}
	spec.Force = force
	specBytes, mErr := json.Marshal(spec)
	if mErr != nil {
		return "", mErr
	}
	buildID := newRandomID("envb")
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO environment_builds
		 (build_id, env_id, group_id, build_spec_json, status, provider, provider_ref_json, status_reason_json, logs_text, started_at, finished_at, created_at)
		 VALUES (?, ?, ?, ?, ?, '', '{}', '{}', '', 0, 0, ?)`,
		buildID, envID, groupID, string(specBytes), BuildStatusWaiting, now,
	); err != nil {
		return "", err
	}
	_, err := tx.ExecContext(ctx,
		`UPDATE environments SET latest_build_id = ?, updated_at = ? WHERE env_id = ? AND group_id = ?`,
		buildID, now, envID, groupID,
	)
	return buildID, err
}

// ClearBuilds is for an environment whose software was removed: its sessions start from
// the installation's image again. The earlier builds stay in the list.
func (s *EnvironmentBuildStore) ClearBuilds(ctx context.Context, groupID, envID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE environments SET active_build_id = '', latest_build_id = '' WHERE env_id = ? AND group_id = ?`,
		envID, normGroup(groupID),
	)
	return err
}

// SetActiveBuild makes an earlier ready build the one new sessions start from.
func (s *EnvironmentBuildStore) SetActiveBuild(ctx context.Context, groupID, envID, buildID string) (*EnvironmentBuildRecord, error) {
	groupID = normGroup(groupID)
	rec, err := s.GetBuild(ctx, groupID, envID, buildID)
	if err != nil {
		return nil, err
	}
	if rec.Status != BuildStatusReady {
		return nil, &ConflictError{Message: fmt.Sprintf("Build %s is %s. Only a ready build can be made active.", buildID, rec.Status)}
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE environments SET active_build_id = ?, updated_at = ? WHERE env_id = ? AND group_id = ? AND archived_at IS NULL`,
		buildID, now, envID, groupID,
	)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, &InvalidInputError{Message: fmt.Sprintf("Environment %s is archived.", envID)}
	}
	return rec, nil
}

// ClaimBuild hands owner the oldest build in its scope that nobody is running: one that
// waits, or one whose dispatcher has stopped reporting.
func (s *EnvironmentBuildStore) ClaimBuild(ctx context.Context, owner string, scope contracts.WorkPollScope) (*contracts.EnvironmentBuildJob, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil, &InvalidInputError{Message: "build claim owner is required"}
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	query := `SELECT b.build_id, b.env_id, b.group_id, b.build_spec_json, b.status, e.networking_json, e.config_json
		 FROM environment_builds b
		 JOIN environments e ON e.env_id = b.env_id AND e.group_id = b.group_id
		 WHERE (b.status = 'waiting' OR (b.status = 'building' AND b.heartbeat_at < ?))`
	args := []any{now - buildLeaseMs}
	if g := strings.TrimSpace(scope.GroupID); g != "" {
		query += ` AND b.group_id = ?`
		args = append(args, g)
	}
	if et := strings.TrimSpace(scope.EnvironmentType); et == "cloud" || et == "self_hosted" {
		query += ` AND ` + normalizeEnvTypeExpr() + ` = ?`
		args = append(args, et)
	}
	query += ` ORDER BY b.created_at, b.id LIMIT 1 FOR UPDATE OF b SKIP LOCKED`

	var job *contracts.EnvironmentBuildJob
	err = withTx(ctx, s.db, func(tx *sql.Tx) error {
		var j contracts.EnvironmentBuildJob
		var spec, status, networking, config string
		qErr := tx.QueryRowContext(ctx, query, args...).Scan(&j.BuildID, &j.EnvironmentID, &j.GroupID, &spec, &status, &networking, &config)
		if errors.Is(qErr, sql.ErrNoRows) {
			return nil
		}
		if qErr != nil {
			return qErr
		}
		if err := json.Unmarshal([]byte(spec), &j.Spec); err != nil {
			return fmt.Errorf("build %s spec: %w", j.BuildID, err)
		}
		j.NetworkingJSON = contracts.RawJSON(networking)
		j.Resources, j.ResourcesRefused = sandboxResources(contracts.EnvironmentRuntimeFromConfig(contracts.RawJSON(config)).Resources, s.SandboxMaxResources)
		note := ""
		if status == BuildStatusBuilding {
			note = "\nThe dispatcher that ran this build stopped reporting. Starting again.\n"
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE environment_builds
			 SET status = 'building', owner = ?, heartbeat_at = ?, started_at = IF(started_at = 0, ?, started_at),
			     logs_text = CONCAT(logs_text, ?)
			 WHERE build_id = ?`,
			owner, now, now, note, j.BuildID,
		); err != nil {
			return err
		}
		job = &j
		return nil
	})
	return job, err
}

// BuildEnvironmentScope reports the group and environment type of a build, for the check
// that holds an edge dispatcher to its own. sql.ErrNoRows when there is no such build.
func (s *EnvironmentBuildStore) BuildEnvironmentScope(ctx context.Context, buildID string) (groupID, envType string, err error) {
	err = s.db.QueryRowContext(ctx,
		`SELECT b.group_id, `+normalizeEnvTypeExpr()+`
		 FROM environment_builds b
		 JOIN environments e ON e.env_id = b.env_id AND e.group_id = b.group_id
		 WHERE b.build_id = ?`, buildID,
	).Scan(&groupID, &envType)
	return groupID, envType, err
}

// ReportBuild appends to the log of a build its owner is running and, when the report is
// the last one, records how it ended. false means the build is not this owner's any more.
func (s *EnvironmentBuildStore) ReportBuild(ctx context.Context, r contracts.EnvironmentBuildReport) (bool, error) {
	now, err := s.nowMs(ctx)
	if err != nil {
		return false, err
	}
	held := false
	var outboxIDs []int64
	err = withTx(ctx, s.db, func(tx *sql.Tx) error {
		var status, owner, envID, groupID string
		var rowID, createdAt, logLen int64
		qErr := tx.QueryRowContext(ctx,
			`SELECT status, owner, env_id, group_id, id, created_at, LENGTH(logs_text) FROM environment_builds WHERE build_id = ? FOR UPDATE`,
			r.BuildID,
		).Scan(&status, &owner, &envID, &groupID, &rowID, &createdAt, &logLen)
		if errors.Is(qErr, sql.ErrNoRows) || (qErr == nil && (status != BuildStatusBuilding || owner != r.Owner)) {
			return nil
		}
		if qErr != nil {
			return qErr
		}
		held = true
		text := r.Log
		if logLen > buildLogMaxBytes {
			text = ""
		} else if logLen+int64(len(text)) > buildLogMaxBytes {
			text = strings.ToValidUTF8(text[:buildLogMaxBytes-logLen], "") + "\nThe log stops here: it reached its size limit.\n"
		}
		if !r.Done {
			_, err := tx.ExecContext(ctx,
				`UPDATE environment_builds SET logs_text = CONCAT(logs_text, ?), heartbeat_at = ? WHERE build_id = ?`,
				text, now, r.BuildID,
			)
			return err
		}

		status, event, reason := BuildStatusReady, "environment_build.ready", "{}"
		if r.Error != "" || r.FailedStep != "" {
			status, event = BuildStatusError, "environment_build.error"
			m := map[string]string{"message": r.Error}
			if r.FailedStep != "" {
				m["step"] = r.FailedStep
			}
			b, _ := json.Marshal(m)
			reason = string(b)
		}
		ref := strings.TrimSpace(string(r.ProviderRef))
		if ref == "" || ref == "null" {
			ref = "{}"
		}
		installed, err := buildInstalledTx(ctx, tx, envID, groupID, status, r, ref)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE environment_builds
			 SET status = ?, provider = ?, provider_ref_json = ?, status_reason_json = ?, installed_json = ?,
			     logs_text = CONCAT(logs_text, ?), heartbeat_at = ?, finished_at = ?
			 WHERE build_id = ?`,
			status, r.Provider, ref, reason, installed, text, now, now, r.BuildID,
		); err != nil {
			return err
		}
		if status == BuildStatusReady {
			// The build becomes the one new sessions start from, unless the environment has
			// since dropped its software or a later build is already active. A failed build
			// leaves the active one alone.
			var active, latest string
			var activeRowID, activeCreatedAt int64
			if err := tx.QueryRowContext(ctx,
				`SELECT active_build_id, latest_build_id FROM environments WHERE env_id = ? AND group_id = ? AND archived_at IS NULL FOR UPDATE`,
				envID, groupID,
			).Scan(&active, &latest); err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if active != "" {
				_ = tx.QueryRowContext(ctx, `SELECT id, created_at FROM environment_builds WHERE build_id = ?`, active).Scan(&activeRowID, &activeCreatedAt)
			}
			if latest != "" && (createdAt > activeCreatedAt || (createdAt == activeCreatedAt && rowID >= activeRowID)) {
				if _, err := tx.ExecContext(ctx,
					`UPDATE environments SET active_build_id = ?, updated_at = ? WHERE env_id = ? AND group_id = ?`,
					r.BuildID, now, envID, groupID,
				); err != nil {
					return err
				}
			}
		}
		return enqueueAndCollectOutboxTx(ctx, tx, s.outbox, &outboxIDs, groupID, event, "environment_build", r.BuildID, map[string]any{
			"environment_id": envID,
			"status":         status,
		}, now)
	})
	if err == nil && len(outboxIDs) > 0 {
		s.outbox.Notify(outboxIDs...)
	}
	return held, err
}

// buildInstalledTx is what a build that ended found installed. A Docker build that found
// the image already built ran no check; what the build that made that image found is
// what this one has.
func buildInstalledTx(ctx context.Context, tx *sql.Tx, envID, groupID, status string, r contracts.EnvironmentBuildReport, ref string) (sql.NullString, error) {
	if status != BuildStatusReady {
		return sql.NullString{}, nil
	}
	if r.Installed != nil {
		b, err := json.Marshal(r.Installed)
		return sql.NullString{String: string(b), Valid: true}, err
	}
	var made struct {
		ImageID string `json:"image_id"`
	}
	if json.Unmarshal([]byte(ref), &made) != nil || made.ImageID == "" {
		return sql.NullString{}, nil
	}
	var installed sql.NullString
	err := tx.QueryRowContext(ctx,
		`SELECT installed_json FROM environment_builds
		 WHERE env_id = ? AND group_id = ? AND status = 'ready' AND installed_json IS NOT NULL
		   AND JSON_UNQUOTE(JSON_EXTRACT(provider_ref_json, '$.image_id')) = ?
		 ORDER BY created_at DESC, id DESC LIMIT 1`,
		envID, groupID, made.ImageID,
	).Scan(&installed)
	if errors.Is(err, sql.ErrNoRows) {
		return sql.NullString{}, nil
	}
	return installed, err
}

func scanEnvBuild(scanner interface{ Scan(...any) error }) (*EnvironmentBuildRecord, error) {
	var rec EnvironmentBuildRecord
	var specStr, refStr, reasonStr string
	var installed sql.NullString
	if err := scanner.Scan(
		&rec.BuildID, &rec.EnvID, &rec.GroupID, &specStr, &rec.Status, &rec.Provider,
		&refStr, &reasonStr, &installed, &rec.LogsText, &rec.StartedAt, &rec.FinishedAt, &rec.CreatedAt,
	); err != nil {
		return nil, err
	}
	if installed.Valid {
		rec.Installed = contracts.RawJSON(installed.String)
	}
	rec.BuildSpec = contracts.RawJSON(specStr)
	if strings.TrimSpace(refStr) != "" && refStr != "{}" {
		rec.ProviderRef = contracts.RawJSON(refStr)
	}
	if strings.TrimSpace(reasonStr) != "" && reasonStr != "{}" {
		rec.StatusReason = contracts.RawJSON(reasonStr)
	}
	return &rec, nil
}

// GetBuild fetches a build scoped strictly to groupID and envID.
func (s *EnvironmentBuildStore) GetBuild(ctx context.Context, groupID, envID, buildID string) (*EnvironmentBuildRecord, error) {
	groupID = normGroup(groupID)
	rec, err := scanEnvBuild(s.db.QueryRowContext(ctx,
		`SELECT build_id, env_id, group_id, build_spec_json, status, provider, provider_ref_json,
		        status_reason_json, installed_json, logs_text, started_at, finished_at, created_at
		 FROM environment_builds
		 WHERE build_id = ? AND env_id = ? AND group_id = ?`,
		buildID, envID, groupID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ResourceNotFoundError{Kind: "environment_build", ID: buildID}
	}
	return rec, err
}

// ListBuilds returns recent builds for envID scoped strictly to groupID.
func (s *EnvironmentBuildStore) ListBuilds(ctx context.Context, groupID, envID string, limit int) ([]EnvironmentBuildRecord, error) {
	groupID = normGroup(groupID)
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var envExists int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM environments WHERE env_id = ? AND group_id = ?`, envID, groupID).Scan(&envExists); errors.Is(err, sql.ErrNoRows) {
		return nil, newValidationErr(404, contracts.ErrorTypeNotFound, fmt.Sprintf("No environment %s.", envID))
	} else if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT build_id, env_id, group_id, build_spec_json, status, provider, provider_ref_json,
		        status_reason_json, installed_json, '', started_at, finished_at, created_at
		 FROM environment_builds
		 WHERE env_id = ? AND group_id = ?
		 ORDER BY created_at DESC, id DESC
		 LIMIT ?`,
		envID, groupID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]EnvironmentBuildRecord, 0)
	for rows.Next() {
		rec, err := scanEnvBuild(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}
