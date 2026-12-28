package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
)

const (
	DefaultWorkReclaimOlderThanMs int64 = 45_000
	DefaultWorkHandoffWaitMs      int64 = 30_000
	DefaultWorkPollBlockMaxMs     int64 = 25_000
	DefaultWorkTokenTTL                 = 24 * time.Hour
	MaxWorkInspectBatch                 = 1000
)

// WorkQueueOptions configures MySQLWorkQueue timing, token signing, and harness metadata lookup.
type WorkQueueOptions struct {
	WorkSecret         []byte
	ReclaimOlderThanMs int64
	HandoffWaitMs      int64
	LeaseMs            int64
	PollFallback       time.Duration
	Clock              func() int64
	HarnessResolver    func(b contracts.HarnessBinding) (contracts.HarnessDeclaration, error)
	Vaults             *VaultStore
	Skills             *MySQLSkillRegistry
	MasterKey          []byte
	Telemetry          *telemetry.Telemetry
	// SandboxMaxResources is the most the installation gives a sandbox; a field left at
	// zero is the default size.
	SandboxMaxResources contracts.EnvironmentResources
}

// SessionSandboxStatus mirrors Control Plane's /v1/work/{session_id}/state inspection payload.
type SessionSandboxStatus struct {
	Type           string `json:"type"`
	SessionID      string `json:"session_id"`
	Exists         bool   `json:"exists"`
	Deleted        bool   `json:"deleted"`
	Archived       bool   `json:"archived"`
	Live           bool   `json:"live"`
	Generation     int64  `json:"generation"`
	State          string `json:"state"`
	SandboxPending int    `json:"sandbox_pending"`
	Status         string `json:"status,omitempty"`
}

// MySQLWorkQueue implements contracts.WorkQueue and Control-Plane work coordination over MySQL 8.
type MySQLWorkQueue struct {
	db                 *sql.DB
	events             *EventStore
	log                *MySQLSessionLog
	doorbell           contracts.Doorbell
	workSecret         []byte
	reclaimOlderThanMs int64
	handoffWaitMs      int64
	leaseMs            int64
	pollFallback       time.Duration
	clock              func() int64
	harnessResolver    func(b contracts.HarnessBinding) (contracts.HarnessDeclaration, error)
	vaults             *VaultStore
	skills             *MySQLSkillRegistry
	masterKey          []byte
	telemetry          *telemetry.Telemetry
	cluster            *ClusterRegistry
	sandboxMax         contracts.EnvironmentResources
}

var _ contracts.WorkQueue = (*MySQLWorkQueue)(nil)

// SetCluster makes every polling dispatcher register itself as a cluster instance.
func (q *MySQLWorkQueue) SetCluster(c *ClusterRegistry) { q.cluster = c }

func NewWorkQueue(
	db *sql.DB,
	events *EventStore,
	log *MySQLSessionLog,
	doorbell contracts.Doorbell,
	opts WorkQueueOptions,
) *MySQLWorkQueue {
	reclaim := opts.ReclaimOlderThanMs
	if reclaim <= 0 {
		reclaim = DefaultWorkReclaimOlderThanMs
	}
	handoff := opts.HandoffWaitMs
	if handoff <= 0 {
		handoff = DefaultWorkHandoffWaitMs
	}
	lease := opts.LeaseMs
	if lease <= 0 {
		lease = contracts.DefaultWorkLeaseMs
	}
	fallback := opts.PollFallback
	if fallback <= 0 {
		fallback = 200 * time.Millisecond
	}
	return &MySQLWorkQueue{
		db:                 db,
		events:             events,
		log:                log,
		doorbell:           doorbell,
		workSecret:         append([]byte(nil), opts.WorkSecret...),
		reclaimOlderThanMs: reclaim,
		handoffWaitMs:      handoff,
		leaseMs:            lease,
		pollFallback:       fallback,
		clock:              opts.Clock,
		harnessResolver:    opts.HarnessResolver,
		vaults:             opts.Vaults,
		skills:             opts.Skills,
		masterKey:          append([]byte(nil), opts.MasterKey...),
		telemetry:          opts.Telemetry,
		sandboxMax:         opts.SandboxMaxResources,
	}
}

func (q *MySQLWorkQueue) nowMs(ctx context.Context) (int64, error) {
	if q.clock != nil {
		return q.clock(), nil
	}
	return queryDBNowMs(ctx, q.db)
}

type txBellRing struct {
	ref      contracts.ThreadRef
	head     contracts.ThreadHead
	appended []contracts.StoredEvent
}

// lockAllThreadsTx locks all session thread rows in canonical order (non-main ASC, then main)
// BEFORE acquiring any row lock on `work`.
func (q *MySQLWorkQueue) lockAllThreadsTx(
	ctx context.Context,
	tx *sql.Tx,
	lockThread func(contracts.ThreadRef) (*EventTx, error),
	sessionID string,
) (lockedETXs []*EventTx, totalPending int, err error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT thread_id FROM sessions
		 WHERE session_id = ?
		 ORDER BY CASE WHEN thread_id = ? THEN 1 ELSE 0 END ASC, thread_id ASC`,
		sessionID, contracts.MainThreadID,
	)
	if err != nil {
		return nil, 0, err
	}
	var tids []string
	for rows.Next() {
		var tid string
		if err := rows.Scan(&tid); err != nil {
			rows.Close()
			return nil, 0, err
		}
		tids = append(tids, tid)
	}
	if err := rows.Close(); err != nil {
		return nil, 0, err
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	for _, tid := range tids {
		etx, err := lockThread(contracts.ThreadRef{SessionID: sessionID, ThreadID: tid})
		if err != nil {
			return nil, 0, err
		}
		lockedETXs = append(lockedETXs, etx)
		cur := etx.Current()
		if cur.ArchivedAt == nil && cur.DeletedAt == nil {
			totalPending += cur.SandboxPending
		}
	}
	return lockedETXs, totalPending, nil
}

// closeLockedThreadsTx closes delivered non-idempotent open sandbox calls across already-locked
// thread EventTx handles (without re-querying `sessions`), returning updated sandbox_pending and rings.
func (q *MySQLWorkQueue) closeLockedThreadsTx(
	ctx context.Context,
	lockedETXs []*EventTx,
	closingBeforeGen int64,
) (totalPending int, closedCount int, rings []txBellRing, err error) {
	if closingBeforeGen > 0 && q.log != nil {
		for _, etx := range lockedETXs {
			ref := etx.Ref()
			var appended []contracts.StoredEvent
			appendHead := func(batch []contracts.NewEvent) ([]contracts.StoredEvent, error) {
				out, err := AppendAndAdvanceTx(ctx, etx, batch)
				if err != nil {
					return nil, err
				}
				appended = append(appended, out...)
				return out, nil
			}
			closed, err := q.log.CloseLostSandboxCallsInTx(ctx, etx, appendHead, closingBeforeGen)
			if err != nil {
				return 0, 0, nil, err
			}
			closedCount += len(closed)
			if len(closed) > 0 && len(appended) > 0 {
				rings = append(rings, txBellRing{
					ref:      ref,
					head:     etx.Current(),
					appended: appended,
				})
				if ref.ThreadID != contracts.MainThreadID {
					mainTx, feedAppended, err := writeThreadFeedTx(ctx, etx, appended)
					if err != nil {
						return 0, 0, nil, err
					}
					if mainTx != nil && len(feedAppended) > 0 {
						rings = append(rings, txBellRing{
							ref:      mainTx.Ref(),
							head:     mainTx.Current(),
							appended: feedAppended,
						})
					}
				}
			}
		}
	}

	for _, etx := range lockedETXs {
		cur := etx.Current()
		if cur.ArchivedAt != nil || cur.DeletedAt != nil {
			continue
		}
		totalPending += cur.SandboxPending
	}
	return totalPending, closedCount, rings, nil
}

func (q *MySQLWorkQueue) notifyRings(ctx context.Context, rings []txBellRing) {
	if q.doorbell == nil || len(rings) == 0 {
		return
	}
	for _, r := range rings {
		_ = q.doorbell.Notify(ctx, BuildRing(r.ref, r.head, r.appended))
	}
}

// homeReachableExpr keeps a session with the dispatcher home that has its files. Another
// home may take the session only once no dispatcher of its own home has been heard from
// for clusterPruneAfterMs: a restart or a short outage must not cost a session its files,
// and a machine that is gone must not hold its sessions forever.
const homeReachableExpr = `(
	   w.session_id IS NULL OR w.home = '' OR w.home = ?
	   OR NOT EXISTS (
	     SELECT 1 FROM cluster_instances ci
	     WHERE ci.role = 'dispatcher' AND ci.home = w.home AND ci.last_heartbeat_ms > ` + nowMsSQL + ` - ?
	   )
	 )`

func normalizeEnvTypeExpr() string {
	return "COALESCE(NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(e.config_json, '$.type')), 'null'), ''), NULLIF(e.kind, ''), 'cloud')"
}

func (q *MySQLWorkQueue) candidateSessionsScoped(ctx context.Context, nowMs, reclaimOlderThanMs int64, limit int, scope contracts.WorkPollScope) ([]string, error) {
	if limit <= 0 {
		limit = 16
	}
	query := `SELECT sm.session_id
		 FROM session_metadata sm
		 JOIN sessions s ON s.session_id = sm.session_id
		 LEFT JOIN environments e ON e.env_id = sm.environment_id AND e.group_id = sm.group_id
		 LEFT JOIN work w ON w.session_id = sm.session_id
		 WHERE sm.deleted_at IS NULL
		   AND sm.archived_at IS NULL
		   AND s.deleted_at IS NULL
		   AND s.archived_at IS NULL
		   AND s.sandbox_pending > 0
		   AND NOT EXISTS (
		     SELECT 1 FROM environment_builds eb
		     WHERE eb.build_id = sm.environment_build_id AND eb.status IN ('waiting', 'building')
		   )
		   AND (
		     w.session_id IS NULL
		     OR w.state IN ('stopped', 'queued')
		     OR (w.state = 'starting' AND w.updated_at <= ?)
		     OR (w.state = 'active' AND (w.lease_until IS NULL OR w.lease_until <= ?))
		   )`
	args := []any{nowMs - reclaimOlderThanMs, nowMs}
	if strings.TrimSpace(scope.GroupID) != "" {
		query += ` AND sm.group_id = ?`
		args = append(args, strings.TrimSpace(scope.GroupID))
	}
	if et := strings.TrimSpace(scope.EnvironmentType); et == "cloud" || et == "self_hosted" {
		query += ` AND ` + normalizeEnvTypeExpr() + ` = ?`
		args = append(args, et)
	}
	query += ` AND ` + homeReachableExpr
	args = append(args, strings.TrimSpace(scope.Home), clusterPruneAfterMs)
	query += `
		 GROUP BY sm.session_id, sm.updated_at
		 ORDER BY sm.updated_at ASC, sm.session_id ASC
		 LIMIT ?`
	args = append(args, limit)
	rows, err := q.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return nil, err
		}
		out = append(out, sid)
	}
	return out, rows.Err()
}

func (q *MySQLWorkQueue) tryPollSession(ctx context.Context, sessionID, owner string, scope contracts.WorkPollScope, reclaimOlderThanMs, handoffWaitMs int64) (*contracts.WorkItem, error) {
	home := strings.TrimSpace(scope.Home)
	var item *contracts.WorkItem
	var rings []txBellRing
	var closedRecoveryCount int

	err := q.events.WithLockedTx(ctx, func(tx *sql.Tx, lockThread func(contracts.ThreadRef) (*EventTx, error)) error {
		nowMs, err := q.nowMs(ctx)
		if err != nil {
			return err
		}

		// Canonical Lock Order Step 1: session_metadata(session_id) FOR UPDATE
		var (
			groupID, envID, envBuildID  string
			bound                       contracts.HarnessBinding
			envSnap, resSnap, vaultSnap sql.NullString
			archivedAt, deletedAt       sql.NullInt64
		)
		err = tx.QueryRowContext(ctx,
			`SELECT group_id, environment_id, environment_build_id, environment_snapshot_json,
			        resources_json, vault_ids_json, harness_id, harness_version, harness_driver_digest, harness_worker_sha256,
			        archived_at, deleted_at
			 FROM session_metadata
			 WHERE session_id = ? FOR UPDATE`,
			sessionID,
		).Scan(&groupID, &envID, &envBuildID, &envSnap, &resSnap, &vaultSnap, &bound.ID, &bound.Version, &bound.DriverDigest, &bound.WorkerSHA256, &archivedAt, &deletedAt)
		if errors.Is(err, sql.ErrNoRows) || deletedAt.Valid || archivedAt.Valid {
			return nil
		}
		if err != nil {
			return err
		}

		// Canonical Lock Order Step 2: lock all threads (non-main ASC, then main) BEFORE locking work.
		lockedETXs, totalPending, err := q.lockAllThreadsTx(ctx, tx, lockThread, sessionID)
		if err != nil {
			return err
		}
		if totalPending <= 0 {
			return nil
		}

		// Canonical Lock Order Step 3: work(session_id) FOR UPDATE
		var (
			curGen     int64
			curState   string
			leaseUntil sql.NullInt64
			updatedAt  int64
			hadRow     bool
			prevHome   string
			movedFrom  string
		)
		err = tx.QueryRowContext(ctx,
			`SELECT generation, state, lease_until, updated_at, home, moved_from
			 FROM work WHERE session_id = ? FOR UPDATE`,
			sessionID,
		).Scan(&curGen, &curState, &leaseUntil, &updatedAt, &prevHome, &movedFrom)
		if errors.Is(err, sql.ErrNoRows) {
			hadRow = false
			curGen = 0
			curState = string(contracts.WorkStateStopped)
		} else if err != nil {
			return err
		} else {
			hadRow = true
		}
		// The files are where the session last ran and was told so. A claim from anywhere
		// else is a move, and stays one through failed attempts until the session is told.
		filesAt := prevHome
		if movedFrom != "" {
			filesAt = movedFrom
		}
		movedFrom = ""
		if filesAt != "" && filesAt != home {
			movedFrom = filesAt
		}

		reclaimed := false
		if hadRow {
			switch curState {
			case string(contracts.WorkStateStopped), string(contracts.WorkStateQueued):
				// eligible cleanly
			case string(contracts.WorkStateStarting):
				if updatedAt > nowMs-reclaimOlderThanMs {
					return nil
				}
				reclaimed = true
			case string(contracts.WorkStateActive):
				if leaseUntil.Valid && leaseUntil.Int64 > nowMs {
					return nil
				}
				reclaimed = true
			default:
				return nil
			}
		}

		var newGen int64
		if !hadRow {
			newGen = 1
		} else if reclaimed {
			newGen = curGen + 1
		} else {
			newGen = curGen
			if newGen < 1 {
				newGen = 1
			}
		}

		if reclaimed {
			var closedRings []txBellRing
			var closedN int
			totalPending, closedN, closedRings, err = q.closeLockedThreadsTx(ctx, lockedETXs, newGen)
			closedRecoveryCount += closedN
			if err != nil {
				return err
			}
			rings = append(rings, closedRings...)
			if totalPending <= 0 {
				_, err := tx.ExecContext(ctx,
					`UPDATE work
					 SET generation = ?, state = 'stopped', owner = NULL, lease_until = NULL, updated_at = ?
					 WHERE session_id = ?`,
					newGen, nowMs, sessionID,
				)
				return err
			}
		}

		if !hadRow {
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO work (session_id, generation, state, owner, sandbox_id, home, lease_until, last_heartbeat_ms, last_active_ms, started_at, updated_at)
				 VALUES (?, ?, 'starting', ?, '', ?, ?, 0, ?, ?, ?)`,
				sessionID, newGen, owner, home, nowMs+handoffWaitMs, nowMs, nowMs, nowMs,
			); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx,
				`UPDATE work
				 SET generation = ?, state = 'starting', owner = ?, home = ?, moved_from = ?, lease_until = ?, started_at = ?, updated_at = ?
				 WHERE session_id = ?`,
				newGen, owner, home, movedFrom, nowMs+handoffWaitMs, nowMs, nowMs, sessionID,
			); err != nil {
				return err
			}
		}
		// The work row forgets its owner when the sandbox stops; this keeps the name for the
		// trace view. A failed write must not fail the claim.
		_, _ = tx.ExecContext(ctx,
			`INSERT IGNORE INTO work_claims (session_id, generation, owner, claimed_at) VALUES (?, ?, ?, ?)`,
			sessionID, newGen, owner, nowMs,
		)

		spec := contracts.SandboxSpec{
			SessionID:          sessionID,
			GroupID:            groupID,
			Generation:         newGen,
			EnvironmentID:      envID,
			EnvironmentBuildID: envBuildID,
		}
		q.bindWorker(&spec, bound)
		if resSnap.Valid && strings.TrimSpace(resSnap.String) != "" {
			var items []struct {
				Type          string `json:"type"`
				FileID        string `json:"file_id"`
				MemoryStoreID string `json:"memory_store_id"`
				Access        string `json:"access"`
				MountPath     string `json:"mount_path"`
			}
			if json.Unmarshal([]byte(resSnap.String), &items) == nil {
				for _, item := range items {
					switch item.Type {
					case "file":
						if strings.TrimSpace(item.FileID) == "" {
							continue
						}
						mp, merr := contracts.ValidateSessionFileMountPath(item.MountPath)
						if merr != nil {
							continue
						}
						if mp == "" {
							mp = contracts.SessionFileUploadPrefix + strings.TrimSpace(item.FileID)
						}
						var storagePath, filename string
						var fDel, fExp sql.NullInt64
						fErr := tx.QueryRowContext(ctx,
							`SELECT storage_path, filename, deleted_at, expires_at FROM files WHERE group_id = ? AND file_id = ?`,
							groupID, strings.TrimSpace(item.FileID),
						).Scan(&storagePath, &filename, &fDel, &fExp)
						if fErr != nil || fDel.Valid || (fExp.Valid && fExp.Int64 <= nowMs) || strings.TrimSpace(storagePath) == "" {
							continue
						}
						spec.FileMounts = append(spec.FileMounts, contracts.SandboxFileMount{
							FileID:    strings.TrimSpace(item.FileID),
							MountPath: mp,
							HostPath:  storagePath,
							Filename:  filename,
							Mode:      0o644,
						})
					case "memory_store":
						storeID := strings.TrimSpace(item.MemoryStoreID)
						if storeID == "" {
							continue
						}
						var storeName string
						var msDel sql.NullInt64
						msErr := tx.QueryRowContext(ctx,
							`SELECT name, deleted_at FROM memory_stores WHERE group_id = ? AND memory_store_id = ?`,
							groupID, storeID,
						).Scan(&storeName, &msDel)
						if msErr != nil || msDel.Valid {
							continue
						}
						mp := strings.TrimSpace(item.MountPath)
						if mp == "" {
							mp = contracts.SessionMemoryMountPrefix + contracts.SlugifyMemoryStoreName(storeName)
						}
						access := strings.TrimSpace(item.Access)
						if access != "read_write" && access != "read_only" {
							access = "read_write"
						}
						// Read before the files, so that no version it counts is missing from them.
						var memSeq int64
						if sErr := tx.QueryRowContext(ctx, memoryStoreSeqSQL, groupID, storeID).Scan(&memSeq); sErr != nil {
							return fmt.Errorf("load memory store version (%s): %w", storeID, sErr)
						}
						mRows, mErr := tx.QueryContext(ctx,
							`SELECT path, content, content_sha256 FROM memories WHERE group_id = ? AND memory_store_id = ? AND deleted_at IS NULL ORDER BY path ASC`,
							groupID, storeID,
						)
						if mErr != nil {
							return fmt.Errorf("load memory mount files (%s): %w", storeID, mErr)
						}
						var files []contracts.SandboxMemoryFile
						for mRows.Next() {
							var mf contracts.SandboxMemoryFile
							if sErr := mRows.Scan(&mf.Path, &mf.Content, &mf.SHA256); sErr != nil {
								_ = mRows.Close()
								return fmt.Errorf("scan memory mount file (%s): %w", storeID, sErr)
							}
							files = append(files, mf)
						}
						if rErr := mRows.Err(); rErr != nil {
							_ = mRows.Close()
							return fmt.Errorf("iterate memory mount files (%s): %w", storeID, rErr)
						}
						_ = mRows.Close()
						spec.MemoryMounts = append(spec.MemoryMounts, contracts.SandboxMemoryMount{
							MemoryStoreID: storeID,
							MountPath:     mp,
							Access:        access,
							Seq:           memSeq,
							Files:         files,
						})
					}
				}
			}
		}
		var parsedVaultIDs []string
		if vaultSnap.Valid && strings.TrimSpace(vaultSnap.String) != "" {
			_ = json.Unmarshal([]byte(vaultSnap.String), &parsedVaultIDs)
		}
		if q.vaults != nil && len(parsedVaultIDs) > 0 {
			creds, sErr := q.vaults.ResolveEnvCredentialsTx(ctx, tx, groupID, parsedVaultIDs)
			if sErr != nil {
				return fmt.Errorf("resolve session vault secrets: %w", sErr)
			}
			addEnvCredentials(&spec, creds)
			// One row for each credential a sandbox of this session is started with.
			for _, c := range creds {
				q.vaults.recordAuditOn(ctx, tx, groupID, c.VaultID, c.CredentialID, sessionID, "deliver", "ok", c.EnvVar)
			}
		}
		if resSnap.Valid && strings.TrimSpace(resSnap.String) != "" {
			gitMounts, gErr := ResolveSessionGitReposTx(ctx, tx, q.masterKey, q.vaults, groupID, sessionID, contracts.RawJSON(resSnap.String), parsedVaultIDs)
			if gErr != nil {
				return fmt.Errorf("resolve session git repos: %w", gErr)
			}
			spec.GitRepos = gitMounts
		}
		if q.skills != nil {
			var agID string
			var agVer int64
			if aErr := tx.QueryRowContext(ctx, `SELECT agent_id, version FROM session_agents WHERE session_id = ? AND group_id = ?`, sessionID, groupID).Scan(&agID, &agVer); aErr != nil && !errors.Is(aErr, sql.ErrNoRows) {
				return fmt.Errorf("load session agent ref: %w", aErr)
			} else if aErr == nil && agID != "" {
				var bodyStr string
				if bErr := tx.QueryRowContext(ctx, `SELECT body FROM agents WHERE group_id = ? AND agent_id = ? AND version = ?`, groupID, agID, agVer).Scan(&bodyStr); bErr != nil && !errors.Is(bErr, sql.ErrNoRows) {
					return fmt.Errorf("load session agent body: %w", bErr)
				} else if bErr == nil && bodyStr != "" {
					var ag struct {
						Skills []struct {
							Type    string `json:"type"`
							SkillID string `json:"skill_id"`
							Name    string `json:"name"`
							Version string `json:"version"`
						} `json:"skills"`
					}
					if json.Unmarshal([]byte(bodyStr), &ag) == nil {
						seenSkills := make(map[string]struct{}, len(ag.Skills))
						for _, sk := range ag.Skills {
							if sk.Type == "anthropic" {
								continue
							}
							key := strings.TrimSpace(sk.SkillID)
							if key == "" {
								key = strings.TrimSpace(sk.Name)
							}
							if key == "" {
								continue
							}
							if _, dup := seenSkills[key]; dup {
								continue
							}
							seenSkills[key] = struct{}{}
							bnd, sbErr := q.skills.LoadSkillMountBundleTx(ctx, tx, groupID, key, sk.Version)
							if sbErr != nil {
								return fmt.Errorf("load skill mount bundle (%s): %w", key, sbErr)
							}
							if bnd != nil {
								spec.SkillMounts = append(spec.SkillMounts, *bnd)
							}
						}
					}
				}
			}
		}
		if envSnap.Valid && strings.TrimSpace(envSnap.String) != "" {
			var snap struct {
				Networking    contracts.RawJSON `json:"networking"`
				ActiveBuildID string            `json:"active_build_id"`
			}
			if json.Unmarshal([]byte(envSnap.String), &snap) == nil {
				if len(snap.Networking) > 0 {
					spec.NetworkingJSON = snap.Networking
				}
				if spec.EnvironmentBuildID == "" && snap.ActiveBuildID != "" {
					spec.EnvironmentBuildID = snap.ActiveBuildID
				}
			}
		}
		loadBuildSnapshotTx(ctx, tx, groupID, &spec)
		environmentRuntimeTx(ctx, tx, groupID, envID, q.sandboxMax, &spec)
		if len(spec.NetworkingJSON) == 0 && envID != "" {
			var netStr sql.NullString
			if err := tx.QueryRowContext(ctx, `SELECT networking_json FROM environments WHERE env_id = ? AND group_id = ?`, envID, groupID).Scan(&netStr); err == nil && netStr.Valid && netStr.String != "" {
				spec.NetworkingJSON = contracts.RawJSON(netStr.String)
			}
		}
		if len(spec.NetworkingJSON) == 0 {
			spec.NetworkingJSON = contracts.RawJSON(`{"type":"limited"}`)
		}

		token, err := signWorkToken(q.workSecret, sessionID, newGen, DefaultWorkTokenTTL, scope.IdleMs)
		if err != nil {
			return err
		}
		if q.events != nil {
			if tp, _ := q.events.LatestTraceparentForThread(ctx, contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}); tp != "" {
				spec.Traceparent = tp
			}
		}
		item = &contracts.WorkItem{
			WorkID:     WorkID(sessionID, newGen),
			SessionID:  sessionID,
			Generation: newGen,
			Secret:     token,
			Spec:       spec,

			PreviousHome: movedFrom,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	q.notifyRings(ctx, rings)
	if closedRecoveryCount > 0 && q.telemetry != nil && q.telemetry.Metrics != nil {
		q.telemetry.Metrics.ToolRecoveryTotal.Add(float64(closedRecoveryCount), "unknown_outcome")
	}
	return item, nil
}

func (q *MySQLWorkQueue) Poll(ctx context.Context, owner string, blockMs, reclaimOlderThanMs, handoffWaitMs int64) (*contracts.WorkItem, error) {
	return q.PollScoped(ctx, owner, blockMs, reclaimOlderThanMs, handoffWaitMs, contracts.WorkPollScope{})
}

// Beat registers a dispatcher that is alive but has no free slot to poll with.
func (q *MySQLWorkQueue) Beat(ctx context.Context, owner string, scope contracts.WorkPollScope) error {
	q.cluster.TouchDispatcher(ctx, owner, scope)
	return nil
}

func (q *MySQLWorkQueue) PollScoped(ctx context.Context, owner string, blockMs, reclaimOlderThanMs, handoffWaitMs int64, scope contracts.WorkPollScope) (*contracts.WorkItem, error) {
	if strings.TrimSpace(owner) == "" {
		return nil, &InvalidInputError{Message: "work poll owner is required"}
	}
	q.cluster.TouchDispatcher(ctx, owner, scope)
	if blockMs < 0 {
		blockMs = 0
	}
	if blockMs > DefaultWorkPollBlockMaxMs {
		blockMs = DefaultWorkPollBlockMaxMs
	}
	if reclaimOlderThanMs <= 0 {
		reclaimOlderThanMs = q.reclaimOlderThanMs
	}
	if handoffWaitMs <= 0 {
		handoffWaitMs = q.handoffWaitMs
	}

	var bellCh <-chan contracts.Ring
	var unsub func()
	if blockMs > 0 && q.doorbell != nil {
		if ch, u, err := q.doorbell.Subscribe(ctx); err == nil {
			bellCh = ch
			unsub = u
			defer unsub()
		}
	}

	deadline := time.Now().Add(time.Duration(blockMs) * time.Millisecond)
	for {
		nowMs, err := q.nowMs(ctx)
		if err != nil {
			return nil, err
		}
		candidates, err := q.candidateSessionsScoped(ctx, nowMs, reclaimOlderThanMs, 16, scope)
		if err != nil {
			return nil, err
		}
		for _, sid := range candidates {
			item, err := q.tryPollSession(ctx, sid, owner, scope, reclaimOlderThanMs, handoffWaitMs)
			if err != nil {
				return nil, err
			}
			if item != nil {
				return item, nil
			}
		}

		rem := time.Until(deadline)
		if blockMs == 0 || rem <= 0 {
			return nil, nil
		}
		step := q.pollFallback
		if rem < step {
			step = rem
		}
		timer := time.NewTimer(step)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case ring, ok := <-bellCh:
			timer.Stop()
			if ok && ring.SessionID != "" && ring.SandboxPending == 0 {
				// Non-sandbox wake only matters if it wasn't a plain turn message; still safe to continue cleanly.
			}
		case <-timer.C:
		}
	}
}

func (q *MySQLWorkQueue) lockWorkRowTx(
	ctx context.Context,
	sessionID string,
	fn func(tx *sql.Tx, nowMs int64, gen int64, state string, owner sql.NullString, leaseUntil sql.NullInt64) error,
) error {
	nowMs, err := q.nowMs(ctx)
	if err != nil {
		return err
	}
	tx, err := q.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	var (
		gen        int64
		state      string
		owner      sql.NullString
		leaseUntil sql.NullInt64
	)
	err = tx.QueryRowContext(ctx,
		`SELECT generation, state, owner, lease_until FROM work WHERE session_id = ? FOR UPDATE`,
		sessionID,
	).Scan(&gen, &state, &owner, &leaseUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return &OwnershipLostError{
			Ref:    contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID},
			Detail: "work lease missing",
		}
	}
	if err != nil {
		return err
	}
	if err := fn(tx, nowMs, gen, state, owner, leaseUntil); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

func (q *MySQLWorkQueue) verifyWorkClaims(workID, token string) (*WorkTokenClaims, error) {
	claims, ok := VerifyWorkToken(q.workSecret, token)
	if !ok {
		return nil, &OwnershipLostError{Detail: "invalid work token"}
	}
	if workID != "" {
		sid, gen, parsed := ParseWorkID(workID)
		if !parsed || sid != claims.SessionID || gen != claims.Generation {
			return nil, &OwnershipLostError{
				Ref:    contracts.ThreadRef{SessionID: claims.SessionID, ThreadID: contracts.MainThreadID},
				Detail: "work token does not match work_id",
			}
		}
	}
	return claims, nil
}

// addEnvCredentials puts the vaults' credentials into a sandbox spec: secrets for the
// sandbox provider to keep out of the sandbox, plain values as environment variables. Both
// win over a variable of the environment with the same name.
func addEnvCredentials(spec *contracts.SandboxSpec, creds []EnvCredential) {
	for _, c := range creds {
		if c.Secret {
			spec.Secrets = append(spec.Secrets, c.SandboxSecretSpec)
			delete(spec.Env, c.EnvVar)
			continue
		}
		if spec.Env == nil {
			spec.Env = map[string]string{}
		}
		spec.Env[c.EnvVar] = c.Value
	}
}

// SandboxSecrets implements contracts.SandboxSecretReader: the secrets of the vaults of a
// session, read now, for the sandbox of its work item of this generation. A work item that
// has stopped or been replaced gets none.
func (q *MySQLWorkQueue) SandboxSecrets(ctx context.Context, sessionID string, generation int64) ([]contracts.SandboxSecretSpec, error) {
	var groupID, state string
	var vaultSnap sql.NullString
	err := q.db.QueryRowContext(ctx,
		`SELECT sm.group_id, sm.vault_ids_json, w.state
		 FROM work w JOIN session_metadata sm ON sm.session_id = w.session_id
		 WHERE w.session_id = ? AND w.generation = ? AND sm.deleted_at IS NULL`,
		sessionID, generation,
	).Scan(&groupID, &vaultSnap, &state)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && state == string(contracts.WorkStateStopped)) {
		return nil, &OwnershipLostError{Ref: contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}, Detail: "the work item is no longer running"}
	}
	if err != nil {
		return nil, err
	}
	var vaultIDs []string
	_ = json.Unmarshal([]byte(vaultSnap.String), &vaultIDs)
	return q.vaults.ResolveSandboxSecrets(ctx, groupID, vaultIDs)
}

func (q *MySQLWorkQueue) Ack(ctx context.Context, workID, owner string) error {
	sid, gen, ok := ParseWorkID(workID)
	if !ok || strings.TrimSpace(owner) == "" {
		return &InvalidInputError{Message: "valid work_id and owner are required"}
	}
	return q.lockWorkRowTx(ctx, sid, func(tx *sql.Tx, nowMs int64, curGen int64, state string, curOwner sql.NullString, leaseUntil sql.NullInt64) error {
		if curGen != gen || curOwner.String != owner || (state != string(contracts.WorkStateStarting) && state != string(contracts.WorkStateActive)) {
			return &OwnershipLostError{
				Ref:    contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID},
				Detail: "work ack fenced out",
			}
		}
		if !leaseUntil.Valid || leaseUntil.Int64 <= nowMs {
			return &OwnershipLostError{
				Ref:    contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID},
				Detail: "work lease expired before ack",
			}
		}
		_, err := tx.ExecContext(ctx,
			`UPDATE work
			 SET lease_until = GREATEST(COALESCE(lease_until, 0), ? + ?),
			     updated_at = ?
			 WHERE session_id = ?`,
			nowMs, q.leaseMs, nowMs, sid,
		)
		return err
	})
}

func (q *MySQLWorkQueue) Heartbeat(ctx context.Context, workID, token string, leaseMs int64) (bool, contracts.WorkState, error) {
	claims, err := q.verifyWorkClaims(workID, token)
	if err != nil {
		return false, contracts.WorkStateStopped, err
	}
	if leaseMs <= 0 {
		leaseMs = q.leaseMs
	}
	err = q.lockWorkRowTx(ctx, claims.SessionID, func(tx *sql.Tx, nowMs int64, curGen int64, state string, _ sql.NullString, leaseUntil sql.NullInt64) error {
		if curGen != claims.Generation || (state != string(contracts.WorkStateStarting) && state != string(contracts.WorkStateActive)) || !leaseUntil.Valid || leaseUntil.Int64 <= nowMs {
			return &OwnershipLostError{
				Ref:    contracts.ThreadRef{SessionID: claims.SessionID, ThreadID: contracts.MainThreadID},
				Detail: "work generation lost or lease expired",
			}
		}
		_, execErr := tx.ExecContext(ctx,
			`UPDATE work
			 SET state = 'active',
			     last_heartbeat_ms = ?,
			     lease_until = ? + ?,
			     updated_at = ?
			 WHERE session_id = ?`,
			nowMs, nowMs, leaseMs, nowMs, claims.SessionID,
		)
		return execErr
	})
	if err != nil {
		return false, contracts.WorkStateStopped, err
	}
	return true, contracts.WorkStateActive, nil
}

func (q *MySQLWorkQueue) Stop(ctx context.Context, workID, token string) (bool, error) {
	claims, err := q.verifyWorkClaims(workID, token)
	if err != nil {
		return false, err
	}
	return q.stop(ctx, claims, 0)
}

// StopIfIdle is called by an authenticated worker before its next long poll.
// Flush writable mounts before releasing work, outside the transaction. Return
// how long the worker may wait, or zero once this generation has stopped.
func (q *MySQLWorkQueue) StopIfIdle(ctx context.Context, claims *WorkTokenClaims, flush func(context.Context, string) error) (int64, error) {
	idle, err := sandboxIdleMs(ctx, q.db, claims)
	if err != nil || idle < claims.IdleMs {
		return claims.IdleMs - idle, err
	}
	if flush != nil {
		if err := flush(ctx, claims.SessionID); err != nil {
			return claims.IdleMs, err
		}
	}
	stopped, err := q.stop(ctx, claims, claims.IdleMs)
	if !stopped {
		return claims.IdleMs, err
	}
	return 0, nil
}

func (q *MySQLWorkQueue) stop(ctx context.Context, claims *WorkTokenClaims, idleMs int64) (bool, error) {
	var rings []txBellRing
	var closedRecoveryCount int
	var stopped bool
	err := q.events.WithLockedTx(ctx, func(tx *sql.Tx, lockThread func(contracts.ThreadRef) (*EventTx, error)) error {
		nowMs, err := q.nowMs(ctx)
		if err != nil {
			return err
		}
		var dummy string
		if err := tx.QueryRowContext(ctx, `SELECT session_id FROM session_metadata WHERE session_id = ? FOR UPDATE`, claims.SessionID).Scan(&dummy); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		lockedETXs, _, err := q.lockAllThreadsTx(ctx, tx, lockThread, claims.SessionID)
		if err != nil {
			return err
		}
		var (
			curGen     int64
			state      string
			leaseUntil sql.NullInt64
		)
		err = tx.QueryRowContext(ctx,
			`SELECT generation, state, lease_until FROM work WHERE session_id = ? FOR UPDATE`,
			claims.SessionID,
		).Scan(&curGen, &state, &leaseUntil)
		if errors.Is(err, sql.ErrNoRows) {
			return &OwnershipLostError{
				Ref:    contracts.ThreadRef{SessionID: claims.SessionID, ThreadID: contracts.MainThreadID},
				Detail: "work lease missing",
			}
		}
		if err != nil {
			return err
		}
		if curGen != claims.Generation || state == string(contracts.WorkStateStopped) || !leaseUntil.Valid || leaseUntil.Int64 <= nowMs {
			return &OwnershipLostError{
				Ref:    contracts.ThreadRef{SessionID: claims.SessionID, ThreadID: contracts.MainThreadID},
				Detail: "work stop fenced out",
			}
		}
		// A new input or a child may have arrived since the poll checked.
		if idleMs > 0 {
			idle, err := sandboxIdleMs(ctx, tx, claims)
			if err != nil || idle < idleMs {
				return err
			}
		}
		stopped = true
		newGen := curGen + 1
		if _, execErr := tx.ExecContext(ctx,
			`UPDATE work
			 SET state = 'stopped',
			     generation = ?,
			     lease_until = NULL,
			     owner = NULL,
			     updated_at = ?
			 WHERE session_id = ?`,
			newGen, nowMs, claims.SessionID,
		); execErr != nil {
			return execErr
		}
		_, closedN, closedRings, cErr := q.closeLockedThreadsTx(ctx, lockedETXs, newGen)
		closedRecoveryCount = closedN
		if cErr != nil {
			return cErr
		}
		rings = closedRings
		return nil
	})
	if err != nil {
		return false, err
	}
	q.notifyRings(ctx, rings)
	if closedRecoveryCount > 0 && q.telemetry != nil && q.telemetry.Metrics != nil {
		q.telemetry.Metrics.ToolRecoveryTotal.Add(float64(closedRecoveryCount), "unknown_outcome")
	}
	return stopped, nil
}

func (q *MySQLWorkQueue) Sweep(ctx context.Context, nowMs int64) ([]string, error) {
	if nowMs <= 0 {
		var err error
		nowMs, err = q.nowMs(ctx)
		if err != nil {
			return nil, err
		}
	}
	rows, err := q.db.QueryContext(ctx,
		`SELECT session_id
		 FROM work
		 WHERE (state = 'active' AND (lease_until IS NULL OR lease_until <= ?))
		    OR (state = 'starting' AND updated_at <= ?)`,
		nowMs, nowMs-q.reclaimOlderThanMs,
	)
	if err != nil {
		return nil, err
	}
	var candidates []string
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			rows.Close()
			return nil, err
		}
		candidates = append(candidates, sid)
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var swept []string
	for _, sid := range candidates {
		var didSweep bool
		var rings []txBellRing
		var closedRecoveryCount int
		err := q.events.WithLockedTx(ctx, func(tx *sql.Tx, lockThread func(contracts.ThreadRef) (*EventTx, error)) error {
			// Canonical lock order: session_metadata -> sessions -> work.
			var dummy string
			err := tx.QueryRowContext(ctx, `SELECT session_id FROM session_metadata WHERE session_id = ? FOR UPDATE`, sid).Scan(&dummy)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}

			lockedETXs, _, err := q.lockAllThreadsTx(ctx, tx, lockThread, sid)
			if err != nil {
				return err
			}

			var curGen int64
			var curState string
			var leaseUntil sql.NullInt64
			var updatedAt int64
			err = tx.QueryRowContext(ctx,
				`SELECT generation, state, lease_until, updated_at FROM work WHERE session_id = ? FOR UPDATE`,
				sid,
			).Scan(&curGen, &curState, &leaseUntil, &updatedAt)
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			if err != nil {
				return err
			}
			expired := (curState == string(contracts.WorkStateActive) && (!leaseUntil.Valid || leaseUntil.Int64 <= nowMs)) ||
				(curState == string(contracts.WorkStateStarting) && updatedAt <= nowMs-q.reclaimOlderThanMs)
			if !expired {
				return nil
			}

			newGen := curGen + 1
			if _, err := tx.ExecContext(ctx,
				`UPDATE work
				 SET generation = ?, state = 'stopped', lease_until = NULL, owner = NULL, updated_at = ?
				 WHERE session_id = ?`,
				newGen, nowMs, sid,
			); err != nil {
				return err
			}

			_, closedN, closedRings, cErr := q.closeLockedThreadsTx(ctx, lockedETXs, newGen)
			closedRecoveryCount = closedN
			if cErr != nil {
				return cErr
			}
			rings = append(rings, closedRings...)
			didSweep = true
			return nil
		})
		if err != nil {
			return swept, err
		}
		if didSweep {
			swept = append(swept, sid)
			q.notifyRings(ctx, rings)
			if closedRecoveryCount > 0 && q.telemetry != nil && q.telemetry.Metrics != nil {
				q.telemetry.Metrics.ToolRecoveryTotal.Add(float64(closedRecoveryCount), "unknown_outcome")
			}
		}
	}
	return swept, nil
}

func (q *MySQLWorkQueue) Inspect(ctx context.Context, sessionIDs []string) ([]contracts.WorkInspection, error) {
	if len(sessionIDs) == 0 {
		return []contracts.WorkInspection{}, nil
	}
	if len(sessionIDs) > MaxWorkInspectBatch {
		return nil, &InvalidInputError{Message: fmt.Sprintf("inspect accepts at most %d session_ids", MaxWorkInspectBatch)}
	}
	placeholders := strings.Repeat("?,", len(sessionIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, 0, len(sessionIDs))
	for _, id := range sessionIDs {
		args = append(args, id)
	}
	rows, err := q.db.QueryContext(ctx,
		`SELECT sm.session_id, sm.deleted_at, sm.archived_at, w.generation, w.state, COALESCE(NULLIF(w.moved_from,''), w.home, ''),
		        NOT EXISTS (SELECT 1 FROM sessions s WHERE s.session_id = sm.session_id
		            AND s.archived_at IS NULL AND s.deleted_at IS NULL AND NOT (`+sandboxThreadIdle+`))
		        AND NOT EXISTS (SELECT 1 FROM sandboxes sb WHERE sb.session_id = sm.session_id AND sb.outputs_pending <> 0)
		 FROM session_metadata sm
		 LEFT JOIN work w ON w.session_id = sm.session_id
		 WHERE sm.session_id IN (`+placeholders+`)`,
		args...,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byID := make(map[string]contracts.WorkInspection, len(sessionIDs))
	for rows.Next() {
		var (
			sid        string
			deletedAt  sql.NullInt64
			archivedAt sql.NullInt64
			gen        sql.NullInt64
			state      sql.NullString
		)
		var idle bool
		var home string
		if err := rows.Scan(&sid, &deletedAt, &archivedAt, &gen, &state, &home, &idle); err != nil {
			return nil, err
		}
		st := string(contracts.WorkStateStopped)
		if state.Valid && state.String != "" {
			st = state.String
		}
		byID[sid] = contracts.WorkInspection{
			Idle:       idle,
			Home:       home,
			SessionID:  sid,
			Deleted:    deletedAt.Valid,
			Archived:   archivedAt.Valid,
			Generation: gen.Int64,
			State:      st,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]contracts.WorkInspection, 0, len(sessionIDs))
	for _, sid := range sessionIDs {
		if ins, ok := byID[sid]; ok {
			out = append(out, ins)
		} else {
			out = append(out, contracts.WorkInspection{
				SessionID: sid,
				Deleted:   true,
				State:     string(contracts.WorkStateStopped),
			})
		}
	}
	return out, nil
}

// SessionSandboxState returns detailed session work & sandbox status for /v1/work/{session_id}/state.
func (q *MySQLWorkQueue) SessionSandboxState(ctx context.Context, sessionID string) (*SessionSandboxStatus, error) {
	nowMs, err := q.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	var (
		deletedAt  sql.NullInt64
		archivedAt sql.NullInt64
		gen        sql.NullInt64
		state      sql.NullString
		leaseUntil sql.NullInt64
	)
	err = q.db.QueryRowContext(ctx,
		`SELECT sm.deleted_at, sm.archived_at, w.generation, w.state, w.lease_until
		 FROM session_metadata sm
		 LEFT JOIN work w ON w.session_id = sm.session_id
		 WHERE sm.session_id = ?`,
		sessionID,
	).Scan(&deletedAt, &archivedAt, &gen, &state, &leaseUntil)
	if errors.Is(err, sql.ErrNoRows) {
		return &SessionSandboxStatus{
			Type:      "session_sandbox",
			SessionID: sessionID,
			Exists:    false,
			Deleted:   true,
			State:     string(contracts.WorkStateStopped),
		}, nil
	}
	if err != nil {
		return nil, err
	}

	var pending int
	var mainStatus sql.NullString
	if err := q.db.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(CASE WHEN archived_at IS NULL AND deleted_at IS NULL THEN sandbox_pending ELSE 0 END), 0),
		        MAX(CASE WHEN thread_id = ? THEN status ELSE NULL END)
		 FROM sessions WHERE session_id = ?`,
		contracts.MainThreadID, sessionID,
	).Scan(&pending, &mainStatus); err != nil {
		return nil, err
	}

	st := string(contracts.WorkStateStopped)
	if state.Valid && state.String != "" {
		st = state.String
	}
	live := !deletedAt.Valid && !archivedAt.Valid &&
		(st == string(contracts.WorkStateStarting) || st == string(contracts.WorkStateActive)) &&
		leaseUntil.Valid && leaseUntil.Int64 > nowMs
	return &SessionSandboxStatus{
		Type:           "session_sandbox",
		SessionID:      sessionID,
		Exists:         true,
		Deleted:        deletedAt.Valid,
		Archived:       archivedAt.Valid,
		Live:           live,
		Generation:     gen.Int64,
		State:          st,
		SandboxPending: pending,
		Status:         mainStatus.String,
	}, nil
}

func (q *MySQLWorkQueue) PendingDeletes(ctx context.Context, limit int) ([]contracts.PendingVolumeDelete, error) {
	return q.PendingDeletesScoped(ctx, limit, contracts.WorkPollScope{})
}

func (q *MySQLWorkQueue) PendingDeletesScoped(ctx context.Context, limit int, scope contracts.WorkPollScope) ([]contracts.PendingVolumeDelete, error) {
	if limit <= 0 {
		limit = 100
	}
	query := `SELECT sm.session_id,
		        COALESCE(sb.sandbox_id, ''),
		        COALESCE(NULLIF(sb.volume_ref, ''), CONCAT('vol-', sm.session_id)),
		        COALESCE(sb.provider_instance_ref, '')
		 FROM session_metadata sm
		 LEFT JOIN environments e ON e.env_id = sm.environment_id AND e.group_id = sm.group_id
		 LEFT JOIN work w ON w.session_id = sm.session_id
		 LEFT JOIN sandboxes sb
		   ON sb.session_id = sm.session_id
		  AND sb.generation = (
		        SELECT MAX(s2.generation) FROM sandboxes s2 WHERE s2.session_id = sm.session_id
		      )
		 WHERE sm.deleted_at IS NOT NULL
		   AND sm.volume_deleted_at IS NULL
		   AND ` + homeReachableExpr
	// Only the home that has the files can delete them.
	args := []any{strings.TrimSpace(scope.Home), clusterPruneAfterMs}
	if strings.TrimSpace(scope.GroupID) != "" {
		query += ` AND sm.group_id = ?`
		args = append(args, strings.TrimSpace(scope.GroupID))
	}
	if et := strings.TrimSpace(scope.EnvironmentType); et == "cloud" || et == "self_hosted" {
		query += ` AND ` + normalizeEnvTypeExpr() + ` = ?`
		args = append(args, et)
	}
	query += `
		 ORDER BY sm.deleted_at ASC, sm.session_id ASC
		 LIMIT ?`
	args = append(args, limit)
	rows, err := q.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contracts.PendingVolumeDelete
	for rows.Next() {
		var d contracts.PendingVolumeDelete
		if err := rows.Scan(&d.SessionID, &d.SandboxID, &d.VolumeRef, &d.InstanceRef); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if out == nil {
		out = []contracts.PendingVolumeDelete{}
	}
	return out, nil
}

func (q *MySQLWorkQueue) ConfirmDeleted(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return &InvalidInputError{Message: "session_id is required"}
	}
	nowMs, err := q.nowMs(ctx)
	if err != nil {
		return err
	}
	_, err = q.db.ExecContext(ctx,
		`UPDATE session_metadata
		 SET volume_deleted_at = ?, updated_at = ?
		 WHERE session_id = ? AND deleted_at IS NOT NULL AND volume_deleted_at IS NULL`,
		nowMs, nowMs, sessionID,
	)
	return err
}

// ReportDegradedRebuild emits an idempotent system.message on the session main thread
// through Control Plane's SessionLog when an L0 sandbox is rebuilt for a later generation.
func (q *MySQLWorkQueue) ReportDegradedRebuild(ctx context.Context, sessionID string, generation int64, detail string) error {
	if q.log == nil {
		return nil
	}
	ref := contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}
	msg, dk := strings.TrimSpace(detail), fmt.Sprintf("sandbox_rebuild:%s:%d", sessionID, generation)
	if msg == contracts.RebuildWorkspaceLost {
		// Read by the model and shown to the user: the files are gone, and nothing else is wrong.
		msg = "This session continues in a new sandbox, and the files from before did not come with it: /workspace is empty, and installed packages and running processes are gone too. Recreate what the task still needs."
		dk = fmt.Sprintf("sandbox_moved:%s:%d", sessionID, generation)
	}
	if msg == "" {
		// Read by the model: say what changed, and that nothing needs doing about it.
		msg = "The sandbox was restarted since the last command. Files under /workspace are unchanged; running processes, installed packages and files outside /workspace are gone. Carry on with the task; there is nothing to verify unless it depends on those."
	}
	body, err := json.Marshal(map[string]any{
		"text": msg,
	})
	if err != nil {
		return err
	}
	err = q.log.write(ctx, ref, func(tx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		if tx.Current().DeletedAt != nil {
			return nil
		}
		if existing, err := tx.ByDedupe(ctx, sessionID, dk); err != nil {
			return err
		} else if existing != nil {
			return nil
		}
		_, err := appendHead([]contracts.NewEvent{{
			Type:      "system.message",
			DedupeKey: dk,
			Body:      contracts.RawJSON(body),
		}})
		return err
	})
	var tnf *ThreadNotFoundError
	if errors.As(err, &tnf) {
		return nil
	}
	if err == nil && strings.TrimSpace(detail) == contracts.RebuildWorkspaceLost {
		// Told once: from here on the files are where the session runs now.
		_, err = q.db.ExecContext(ctx, `UPDATE work SET moved_from = '' WHERE session_id = ?`, sessionID)
	}
	return err
}

// SessionEnvironmentScope returns the owning group_id and normalized environment type ("cloud" or "self_hosted")
// for a session or work_id (e.g. sessionID when workID is passed as work_<sid>:<gen>).
// SessionHasWritableMemoryStore reports whether storeID is attached to sessionID with write access.
func (q *MySQLWorkQueue) SessionHasWritableMemoryStore(ctx context.Context, sessionID, storeID string) (bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	storeID = strings.TrimSpace(storeID)
	if sessionID == "" || storeID == "" {
		return false, nil
	}
	var resJSON sql.NullString
	if err := q.db.QueryRowContext(ctx,
		`SELECT resources_json FROM session_metadata WHERE session_id = ? AND deleted_at IS NULL`,
		sessionID,
	).Scan(&resJSON); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	if !resJSON.Valid || strings.TrimSpace(resJSON.String) == "" {
		return false, nil
	}
	var items []struct {
		Type          string `json:"type"`
		MemoryStoreID string `json:"memory_store_id"`
		Access        string `json:"access"`
	}
	if err := json.Unmarshal([]byte(resJSON.String), &items); err != nil {
		return false, nil
	}
	for _, item := range items {
		if item.Type == "memory_store" && strings.TrimSpace(item.MemoryStoreID) == storeID {
			return strings.ToLower(strings.TrimSpace(item.Access)) != "read_only", nil
		}
	}
	return false, nil
}

func (q *MySQLWorkQueue) SessionEnvironmentScope(ctx context.Context, sessionOrWorkID string) (groupID, envType string, err error) {
	sid := strings.TrimSpace(sessionOrWorkID)
	if parsedSID, _, ok := ParseWorkID(sid); ok {
		sid = parsedSID
	}
	if sid == "" {
		return "", "", &InvalidInputError{Message: "session_id is required"}
	}
	query := `SELECT sm.group_id, ` + normalizeEnvTypeExpr() + `
		FROM session_metadata sm
		LEFT JOIN environments e ON e.env_id = sm.environment_id AND e.group_id = sm.group_id
		WHERE sm.session_id = ?`
	if err := q.db.QueryRowContext(ctx, query, sid).Scan(&groupID, &envType); err != nil {
		return "", "", err
	}
	return groupID, envType, nil
}

// bindWorker puts the worker of the session's harness build into a spec, with the digest
// the session is bound to, or says why the worker must not start.
func (q *MySQLWorkQueue) bindWorker(spec *contracts.SandboxSpec, bound contracts.HarnessBinding) {
	spec.HarnessID, spec.HarnessVersion = bound.ID, bound.Version
	if q.harnessResolver == nil {
		return
	}
	decl, err := q.harnessResolver(bound)
	if err != nil {
		spec.HarnessRefused = err.Error()
		return
	}
	if decl.WorkerArtifactPath == "" {
		spec.HarnessRefused = fmt.Sprintf("the harness %s@%s has no sandbox worker", decl.ID, decl.Version)
		return
	}
	spec.HarnessVersion = decl.Version
	spec.WorkerEntrypoint = decl.WorkerArtifactPath
	spec.WorkerArtifactSHA = decl.WorkerArtifactSHA256
	if bound.DriverDigest != "" {
		spec.WorkerArtifactSHA = bound.WorkerSHA256
	}
}

// GetSandboxSpecReadOnly reads the frozen SandboxSpec for a session without altering work queue state.
func (q *MySQLWorkQueue) GetSandboxSpecReadOnly(ctx context.Context, sessionID string) (*contracts.SandboxSpec, string, error) {
	tx, err := q.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = tx.Rollback() }()
	var groupID, envID, envBuildID string
	var bound contracts.HarnessBinding
	var resSnap, envSnap, vaultSnap sql.NullString
	var gen sql.NullInt64
	err = tx.QueryRowContext(ctx,
		`SELECT sm.group_id, sm.environment_id, COALESCE(sm.environment_build_id, ''),
		        sm.harness_id, sm.harness_version, sm.harness_driver_digest, sm.harness_worker_sha256,
		        sm.resources_json, sm.environment_snapshot_json, sm.vault_ids_json,
		        w.generation
		 FROM session_metadata sm
		 LEFT JOIN work w ON w.session_id = sm.session_id
		 WHERE sm.session_id = ? AND sm.deleted_at IS NULL`,
		sessionID,
	).Scan(&groupID, &envID, &envBuildID, &bound.ID, &bound.Version, &bound.DriverDigest, &bound.WorkerSHA256, &resSnap, &envSnap, &vaultSnap, &gen)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, "", &ResourceNotFoundError{Kind: "session", ID: sessionID}
	}
	if err != nil {
		return nil, "", err
	}
	spec := contracts.SandboxSpec{
		SessionID:          sessionID,
		GroupID:            groupID,
		Generation:         gen.Int64,
		EnvironmentID:      envID,
		EnvironmentBuildID: envBuildID,
	}
	q.bindWorker(&spec, bound)
	if envSnap.Valid && strings.TrimSpace(envSnap.String) != "" {
		var snap struct {
			Networking    contracts.RawJSON `json:"networking"`
			ActiveBuildID string            `json:"active_build_id"`
		}
		if json.Unmarshal([]byte(envSnap.String), &snap) == nil {
			if len(snap.Networking) > 0 {
				spec.NetworkingJSON = snap.Networking
			}
			if spec.EnvironmentBuildID == "" && snap.ActiveBuildID != "" {
				spec.EnvironmentBuildID = snap.ActiveBuildID
			}
		}
	}
	loadBuildSnapshotTx(ctx, tx, groupID, &spec)
	environmentRuntimeTx(ctx, tx, groupID, envID, q.sandboxMax, &spec)
	if len(spec.NetworkingJSON) == 0 && envID != "" {
		var netStr sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT networking_json FROM environments WHERE group_id = ? AND env_id = ?`, groupID, envID).Scan(&netStr); err == nil && netStr.Valid && netStr.String != "" {
			spec.NetworkingJSON = contracts.RawJSON(netStr.String)
		}
	}
	if len(spec.NetworkingJSON) == 0 {
		spec.NetworkingJSON = contracts.RawJSON(`{"type":"limited"}`)
	}
	var parsedVaultIDs []string
	if vaultSnap.Valid && strings.TrimSpace(vaultSnap.String) != "" {
		_ = json.Unmarshal([]byte(vaultSnap.String), &parsedVaultIDs)
	}
	if q.vaults != nil && len(parsedVaultIDs) > 0 {
		if creds, sErr := q.vaults.ResolveEnvCredentialsTx(ctx, tx, groupID, parsedVaultIDs); sErr == nil {
			addEnvCredentials(&spec, creds)
		}
	}
	if resSnap.Valid && strings.TrimSpace(resSnap.String) != "" {
		if gitMounts, gErr := ResolveSessionGitReposTx(ctx, tx, q.masterKey, q.vaults, groupID, sessionID, contracts.RawJSON(resSnap.String), parsedVaultIDs); gErr == nil {
			spec.GitRepos = gitMounts
		}
	}
	_ = tx.Commit()
	return &spec, groupID, nil
}

// environmentRuntimeTx puts into spec what the environment's config says of its sandboxes
// as it is saved now: the setup script, the resources and the variables. Unlike the build,
// none of it is frozen with the session: the sandbox that replaces an older one gets it as
// it is by then. A variable a vault of the session also fills is the vault's.
func environmentRuntimeTx(ctx context.Context, q sqlQuerier, groupID, envID string, sandboxMax contracts.EnvironmentResources, spec *contracts.SandboxSpec) {
	var config string
	if err := q.QueryRowContext(ctx,
		`SELECT config_json FROM environments WHERE env_id = ? AND group_id = ?`, envID, normGroup(groupID),
	).Scan(&config); err != nil {
		return
	}
	rt := contracts.EnvironmentRuntimeFromConfig(contracts.RawJSON(config))
	spec.Setup = rt.Setup
	spec.Resources, spec.ResourcesRefused = sandboxResources(rt.Resources, sandboxMax)
	for name, value := range rt.Env {
		if _, filled := spec.Env[name]; filled || slices.ContainsFunc(spec.Secrets, func(s contracts.SandboxSecretSpec) bool { return s.EnvVar == name }) {
			continue
		}
		if spec.Env == nil {
			spec.Env = make(map[string]string, len(rt.Env))
		}
		spec.Env[name] = value
	}
}

// sandboxResources is what an environment gives its sandboxes, or, when it asks for more
// than the installation gives a sandbox, which can be so when it was saved before the
// operator lowered that, none and why.
func sandboxResources(r *contracts.EnvironmentResources, sandboxMax contracts.EnvironmentResources) (*contracts.EnvironmentResources, string) {
	if why := contracts.ResourcesBeyond(r, sandboxMax); why != "" {
		return nil, "the environment's " + why
	}
	return r, ""
}

// loadBuildSnapshotTx fills in the state of the build a session started with: the software
// of a ready one, the reason of a failed one. A build that no longer exists is "missing".
func loadBuildSnapshotTx(ctx context.Context, q sqlQuerier, groupID string, spec *contracts.SandboxSpec) {
	if spec.EnvironmentBuildID == "" {
		return
	}
	var status, specStr, reasonStr string
	if err := q.QueryRowContext(ctx,
		`SELECT status, build_spec_json, status_reason_json FROM environment_builds WHERE build_id = ? AND group_id = ?`,
		spec.EnvironmentBuildID, normGroup(groupID),
	).Scan(&status, &specStr, &reasonStr); err != nil {
		spec.EnvironmentBuildStatus = "missing"
		return
	}
	spec.EnvironmentBuildStatus = status
	switch status {
	case BuildStatusReady:
		var bs contracts.EnvironmentBuildSpec
		if json.Unmarshal([]byte(specStr), &bs) == nil {
			// Force belongs to the build that was asked for it, not to the sandboxes after it.
			bs.Force = false
			spec.EnvironmentBuildSpec = &bs
		}
	case BuildStatusError:
		var reason struct{ Step, Message string }
		_ = json.Unmarshal([]byte(reasonStr), &reason)
		spec.EnvironmentBuildReason = strings.TrimSpace(reason.Step + ": " + reason.Message)
		if reason.Step == "" {
			spec.EnvironmentBuildReason = reason.Message
		}
	}
}
