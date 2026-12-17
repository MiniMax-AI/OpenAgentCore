package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/go-sql-driver/mysql"
)

const nowMsSQL = "CAST(UNIX_TIMESTAMP(NOW(3)) * 1000 AS SIGNED)"

// NormalizeMySQLDSN ensures READ-COMMITTED isolation, utf8mb4_bin collation,
// and safe pooled MySQL settings on every new connection.
func NormalizeMySQLDSN(dsn string) string {
	sep := "?"
	// Parameters start at the first '?' after the database name; one before the last
	// '/' belongs to the password.
	idx := strings.IndexByte(dsn[strings.LastIndexByte(dsn, '/')+1:], '?')
	if idx >= 0 {
		idx += strings.LastIndexByte(dsn, '/') + 1
		sep = "&"
		base := dsn[:idx]
		q, err := url.ParseQuery(dsn[idx+1:])
		if err == nil {
			q.Set("transaction_isolation", "'READ-COMMITTED'")
			q.Set("collation", "utf8mb4_bin")
			q.Set("parseTime", "false")
			if !q.Has("multiStatements") {
				q.Set("multiStatements", "false")
			}
			if !q.Has("interpolateParams") {
				q.Set("interpolateParams", "true")
			}
			return base + "?" + q.Encode()
		}
	}
	return dsn + sep + "transaction_isolation=%27READ-COMMITTED%27&collation=utf8mb4_bin&parseTime=false&multiStatements=false&interpolateParams=true"
}

// OpenMySQL opens a configured *sql.DB pool and verifies READ-COMMITTED isolation.
func OpenMySQL(ctx context.Context, dsn string) (*sql.DB, error) {
	norm := NormalizeMySQLDSN(dsn)
	db, err := sql.Open("mysql", norm)
	if err != nil {
		return nil, fmt.Errorf("open mysql: %w", err)
	}
	db.SetMaxOpenConns(32)
	db.SetMaxIdleConns(16)
	db.SetConnMaxLifetime(30 * time.Minute)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping mysql: %w", err)
	}
	var iso string
	if err := db.QueryRowContext(ctx, "SELECT @@SESSION.transaction_isolation").Scan(&iso); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("check transaction_isolation: %w", err)
	}
	if iso != "READ-COMMITTED" {
		_ = db.Close()
		return nil, fmt.Errorf("expected READ-COMMITTED isolation, got %q", iso)
	}
	return db, nil
}

// ApplySchema executes every DDL statement in contracts.SchemaSQL sequentially
// without requiring multiStatements=true on the runtime pool.
func ApplySchema(ctx context.Context, db *sql.DB) error {
	stmts := splitSQLStatements(contracts.SchemaSQL)
	for i, stmt := range stmts {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("apply schema statement %d: %w", i+1, err)
		}
	}
	return applyAdditiveMigrations(ctx, db)
}

func applyAdditiveMigrations(ctx context.Context, db *sql.DB) error {
	// A database without session_metadata.harness_driver_digest was last written by a
	// server that put its harness into every agent it saved.
	var bindsBuilds int
	if err := db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = 'session_metadata' AND COLUMN_NAME = 'harness_driver_digest'`,
	).Scan(&bindsBuilds); err != nil {
		return fmt.Errorf("check column session_metadata.harness_driver_digest: %w", err)
	}
	if bindsBuilds == 0 {
		if err := forgetFilledInHarness(ctx, db); err != nil {
			return fmt.Errorf("migrate the harness of agents: %w", err)
		}
	}
	checks := []struct {
		table string
		col   string
		alter string
	}{
		{"session_metadata", "vault_ids_json", "ALTER TABLE session_metadata ADD COLUMN vault_ids_json LONGTEXT NULL AFTER budget_json"},
		{"session_metadata", "budget_webhook_armed", "ALTER TABLE session_metadata ADD COLUMN budget_webhook_armed TINYINT(1) NOT NULL DEFAULT 1 AFTER budget_json"},
		{"skill_heads", "display_name", "ALTER TABLE skill_heads ADD COLUMN display_name VARCHAR(255) NOT NULL DEFAULT '' AFTER name"},
		{"skill_heads", "source_type", "ALTER TABLE skill_heads ADD COLUMN source_type VARCHAR(32) NOT NULL DEFAULT 'custom' AFTER display_name"},
		{"skill_heads", "active_guard", "ALTER TABLE skill_heads ADD COLUMN active_guard VARCHAR(64) NOT NULL DEFAULT '' AFTER latest_version"},
		{"skill_heads", "deleted_at", "ALTER TABLE skill_heads ADD COLUMN deleted_at BIGINT NULL AFTER archived_at"},
		{"skills", "active_guard", "ALTER TABLE skills ADD COLUMN active_guard VARCHAR(64) NOT NULL DEFAULT '' AFTER skill_md"},
		{"skills", "deleted_at", "ALTER TABLE skills ADD COLUMN deleted_at BIGINT NULL AFTER active_guard"},
		{"events", "trace_ctx", "ALTER TABLE events ADD COLUMN trace_ctx VARCHAR(128) NULL DEFAULT NULL AFTER body"},
		{"cluster_instances", "provider", "ALTER TABLE cluster_instances ADD COLUMN provider VARCHAR(32) NOT NULL DEFAULT '' AFTER addr"},
		{"cluster_instances", "home", "ALTER TABLE cluster_instances ADD COLUMN home VARCHAR(191) NOT NULL DEFAULT '' AFTER provider"},
		{"work", "home", "ALTER TABLE work ADD COLUMN home VARCHAR(191) NOT NULL DEFAULT '' AFTER sandbox_id"},
		{"work", "moved_from", "ALTER TABLE work ADD COLUMN moved_from VARCHAR(191) NOT NULL DEFAULT '' AFTER home"},
		{"model_configs", "info_json", "ALTER TABLE model_configs ADD COLUMN info_json LONGTEXT NULL AFTER enabled"},
		{"environment_builds", "owner", "ALTER TABLE environment_builds ADD COLUMN owner VARCHAR(128) NOT NULL DEFAULT '' AFTER logs_text"},
		{"environment_builds", "heartbeat_at", "ALTER TABLE environment_builds ADD COLUMN heartbeat_at BIGINT NOT NULL DEFAULT 0 AFTER owner"},
		{"environment_builds", "installed_json", "ALTER TABLE environment_builds ADD COLUMN installed_json LONGTEXT NULL AFTER logs_text"},
		{"vault_audit", "session_id", "ALTER TABLE vault_audit ADD COLUMN session_id VARCHAR(64) NOT NULL DEFAULT '' AFTER credential_id"},
		{"session_metadata", "harness_driver_digest", "ALTER TABLE session_metadata ADD COLUMN harness_driver_digest VARCHAR(64) NOT NULL DEFAULT '' AFTER harness_version"},
		{"session_metadata", "harness_worker_sha256", "ALTER TABLE session_metadata ADD COLUMN harness_worker_sha256 VARCHAR(64) NOT NULL DEFAULT '' AFTER harness_driver_digest"},
	}
	for _, c := range checks {
		var cnt int
		err := db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND COLUMN_NAME = ?`,
			c.table, c.col,
		).Scan(&cnt)
		if err != nil {
			return fmt.Errorf("check column %s.%s: %w", c.table, c.col, err)
		}
		if cnt == 0 {
			if _, err := db.ExecContext(ctx, c.alter); err != nil {
				return fmt.Errorf("migrate %s.%s: %w", c.table, c.col, err)
			}
		}
	}
	idxChecks := []struct {
		table   string
		idxName string
		dropSQL string
		addSQL  string
	}{
		{
			table:   "skill_heads",
			idxName: "uk_skill_heads_group_name",
			dropSQL: "ALTER TABLE skill_heads DROP INDEX uk_skill_heads_group_name",
			addSQL:  "ALTER TABLE skill_heads ADD UNIQUE KEY uk_skill_heads_group_name (group_id, name, active_guard)",
		},
		{
			table:   "skills",
			idxName: "uk_skills_group_name_ver",
			dropSQL: "ALTER TABLE skills DROP INDEX uk_skills_group_name_ver",
			addSQL:  "ALTER TABLE skills ADD UNIQUE KEY uk_skills_group_name_ver (group_id, name, version, active_guard)",
		},
	}
	for _, ic := range idxChecks {
		var hasGuard int
		err := db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM INFORMATION_SCHEMA.STATISTICS WHERE TABLE_SCHEMA = DATABASE() AND TABLE_NAME = ? AND INDEX_NAME = ? AND COLUMN_NAME = 'active_guard'`,
			ic.table, ic.idxName,
		).Scan(&hasGuard)
		if err != nil {
			return fmt.Errorf("check index %s.%s: %w", ic.table, ic.idxName, err)
		}
		if hasGuard == 0 {
			_, _ = db.ExecContext(ctx, ic.dropSQL)
			if _, err := db.ExecContext(ctx, ic.addSQL); err != nil {
				return fmt.Errorf("migrate index %s.%s: %w", ic.table, ic.idxName, err)
			}
		}
	}
	return nil
}

// forgetFilledInHarness removes the harness {"id":"minimax-code","version":"0.2.0-beta.7"}
// from the agent versions that hold it. The server before harness manifests wrote that
// pair, its only build, into every agent it saved, named or not, so it records no choice.
// Without it the agents run with the installation's default harness. The pair is data
// that server left, not a name the code depends on; any other harness stays.
func forgetFilledInHarness(ctx context.Context, db *sql.DB) error {
	filled := map[string]any{"id": "minimax-code", "version": "0.2.0-beta.7"}
	rows, err := db.QueryContext(ctx, `SELECT agent_id, version, body FROM agents WHERE harness_id = ? AND harness_version = ?`, filled["id"], filled["version"])
	if err != nil {
		return err
	}
	type version struct {
		id   string
		n    int64
		body string
	}
	var found []version
	for rows.Next() {
		var v version
		if err := rows.Scan(&v.id, &v.n, &v.body); err != nil {
			rows.Close()
			return err
		}
		found = append(found, v)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, v := range found {
		obj, err := ParseOrderedObject([]byte(v.body))
		if err != nil {
			continue
		}
		var h map[string]any
		if json.Unmarshal(obj.Fields["harness"], &h) != nil || !reflect.DeepEqual(h, filled) {
			continue
		}
		obj.Delete("harness")
		body, err := obj.MarshalRaw()
		if err != nil {
			return err
		}
		if _, err := db.ExecContext(ctx, `UPDATE agents SET harness_id = '', harness_version = '', body = ? WHERE agent_id = ? AND version = ?`, string(body), v.id, v.n); err != nil {
			return err
		}
	}
	return nil
}

func splitSQLStatements(sqlText string) []string {
	lines := strings.Split(sqlText, "\n")
	var cleaned []string
	for _, line := range lines {
		trim := strings.TrimSpace(line)
		if trim == "" || strings.HasPrefix(trim, "--") {
			continue
		}
		cleaned = append(cleaned, line)
	}
	joined := strings.Join(cleaned, "\n")
	parts := strings.Split(joined, ";")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

type queryRunner interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func queryDBNowMs(ctx context.Context, q queryRunner) (int64, error) {
	var now int64
	if err := q.QueryRowContext(ctx, "SELECT "+nowMsSQL).Scan(&now); err != nil {
		return 0, err
	}
	return now, nil
}

func withTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() {
		_ = tx.Rollback()
	}()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func isMySQLDuplicateKey(err error) bool {
	var myErr *mysql.MySQLError
	return errors.As(err, &myErr) && myErr.Number == 1062
}
