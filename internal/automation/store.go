package automation

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

const (
	DefaultMinIntervalSeconds = 300
	DefaultMaxPerGroup        = 100
	DefaultMaxLatenessSeconds = 600
	DefaultRunDeadlineMs      = 600_000
	DefaultClaimLeaseMs       = 60_000
)

// Config controls workspace limits and scheduling bounds for Automation.
type Config struct {
	MinIntervalSeconds int
	MaxPerGroup        int
	MaxLatenessSeconds int
	AllowPrivateIPs    bool
}

// Store manages MySQL persistence for deployments, runs, and channel triggers.
type Store struct {
	db        *sql.DB
	outbox    *store.OutboxStore
	masterKey []byte
	cfg       Config
	clock     func() int64
}

func NewStore(db *sql.DB, outbox *store.OutboxStore, masterKey []byte, cfg Config) *Store {
	if cfg.MinIntervalSeconds <= 0 {
		cfg.MinIntervalSeconds = DefaultMinIntervalSeconds
	}
	if cfg.MaxPerGroup <= 0 {
		cfg.MaxPerGroup = DefaultMaxPerGroup
	}
	if cfg.MaxLatenessSeconds <= 0 {
		cfg.MaxLatenessSeconds = DefaultMaxLatenessSeconds
	}
	return &Store{
		db:        db,
		outbox:    outbox,
		masterKey: append([]byte(nil), masterKey...),
		cfg:       cfg,
	}
}

func (s *Store) nowMs(ctx context.Context) (int64, error) {
	if s.clock != nil {
		return s.clock(), nil
	}
	if s.db != nil {
		var ts int64
		if err := s.db.QueryRowContext(ctx, `SELECT CAST(UNIX_TIMESTAMP(NOW(3)) * 1000 AS SIGNED)`).Scan(&ts); err == nil && ts > 0 {
			return ts, nil
		}
	}
	return time.Now().UnixMilli(), nil
}

func normGroup(g string) string {
	g = strings.TrimSpace(g)
	if g == "" {
		return "default"
	}
	return g
}

func newID(prefix string) (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b[:]), nil
}

func newSecret(prefix string) (string, error) {
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return prefix + hex.EncodeToString(b[:]), nil
}

type channelSecretBundle struct {
	SigningSecret  string `json:"signing_secret"`
	BotAccessToken string `json:"bot_access_token,omitempty"`
}

func sealChannelSecretBundle(bundle channelSecretBundle, masterKey []byte, groupID, connID string) (string, string, error) {
	raw, err := json.Marshal(bundle)
	if err != nil {
		return "", "", err
	}
	return store.SealDEKEnvelope(raw, masterKey, channelConnAAD(groupID, connID))
}

func openChannelSecretBundle(encDEKB64, ctB64 string, masterKey []byte, groupID, connID string) (*channelSecretBundle, error) {
	plain, err := store.OpenDEKEnvelope(encDEKB64, ctB64, masterKey, channelConnAAD(groupID, connID))
	if err != nil {
		return nil, err
	}
	var b channelSecretBundle
	if json.Unmarshal(plain, &b) == nil && (b.SigningSecret != "" || b.BotAccessToken != "") {
		return &b, nil
	}
	return &channelSecretBundle{SigningSecret: string(plain)}, nil
}

func sanitizeChannelConfig(raw map[string]any) (clean map[string]any, botToken string) {
	if len(raw) == 0 {
		return nil, ""
	}
	clean = make(map[string]any, len(raw))
	for k, v := range raw {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "bot_access_token" {
			if s, ok := v.(string); ok {
				botToken = strings.TrimSpace(s)
			}
			continue
		}
		if strings.Contains(lk, "secret") || strings.Contains(lk, "token") || strings.Contains(lk, "password") {
			continue
		}
		clean[k] = v
	}
	return clean, botToken
}

func deploymentAAD(groupID, depID string) []byte {
	return []byte("oac-dep:" + normGroup(groupID) + "|" + depID)
}

func channelConnAAD(groupID, connID string) []byte {
	return []byte("oac-chc:" + normGroup(groupID) + "|" + connID)
}

type DeploymentRecord struct {
	ID                 string            `json:"id"`
	Type               string            `json:"type"`
	GroupID            string            `json:"-"`
	Name               string            `json:"name"`
	Description        string            `json:"description,omitempty"`
	CreatedBySubjectID string            `json:"created_by_subject_id"`
	SessionParams      contracts.RawJSON `json:"session_params"`
	InitialMessage     contracts.RawJSON `json:"initial_message"`
	ScheduleCron       string            `json:"schedule_cron,omitempty"`
	ScheduleTimezone   string            `json:"schedule_timezone"`
	OverlapPolicy      string            `json:"overlap_policy"`
	MaxLatenessSeconds int               `json:"max_lateness_seconds"`
	WebhookEndpointID  string            `json:"webhook_endpoint_id,omitempty"`
	TriggerEnabled     bool              `json:"trigger_enabled"`
	TriggerSecret      string            `json:"trigger_secret,omitempty"` // returned ONCE on create/rotate
	Enabled            bool              `json:"enabled"`
	Status             string            `json:"status"` // active | paused | archived
	PausedReason       string            `json:"paused_reason,omitempty"`
	NextFireAt         *string           `json:"next_fire_at,omitempty"`
	NextFireTimes      []string          `json:"next_fire_times,omitempty"`
	LastSessionID      string            `json:"last_session_id,omitempty"`
	LastRunID          string            `json:"last_run_id,omitempty"`
	LastRunStatus      string            `json:"last_run_status,omitempty"`
	ArchivedAt         *string           `json:"archived_at,omitempty"`
	CreatedAt          string            `json:"created_at"`
	UpdatedAt          string            `json:"updated_at"`
}

type DeploymentRunRecord struct {
	ID              string  `json:"id"`
	Type            string  `json:"type"`
	DeploymentID    string  `json:"deployment_id"`
	TriggerSource   string  `json:"trigger_source"`
	FireKey         string  `json:"fire_key"`
	PlannedAt       string  `json:"planned_at"`
	DispatchAfter   string  `json:"dispatch_after"`
	Status          string  `json:"status"` // pending | dispatching | succeeded | failed | skipped
	Attempt         int     `json:"attempt"`
	SessionID       string  `json:"session_id,omitempty"`
	InputEventID    string  `json:"input_event_id,omitempty"`
	ReplyStatus     string  `json:"reply_status,omitempty"`
	ErrorCode       string  `json:"error_code,omitempty"`
	ErrorMessage    string  `json:"error_message,omitempty"`
	SkipReason      string  `json:"skip_reason,omitempty"`
	StartedAt       *string `json:"started_at,omitempty"`
	FinishedAt      *string `json:"finished_at,omitempty"`
	CreatedAt       string  `json:"created_at"`
	UpdatedAt       string  `json:"updated_at"`
}

type ChannelConnectionRecord struct {
	ID        string         `json:"id"`
	Type      string         `json:"type"`
	Provider  string         `json:"provider"`
	Name      string         `json:"name"`
	Config    map[string]any `json:"config,omitempty"`
	Secret    string         `json:"secret,omitempty"` // returned ONCE on create
	Status    string         `json:"status"`
	CreatedAt string         `json:"created_at"`
	UpdatedAt string         `json:"updated_at"`
}

type ChannelBindingRecord struct {
	ID            string            `json:"id"`
	Type          string            `json:"type"`
	ConnectionID  string            `json:"connection_id"`
	ChatID        string            `json:"chat_id"`
	SessionParams contracts.RawJSON `json:"session_params"`
	SessionMode   string            `json:"session_mode"` // new_session | reuse_session
	Status        string            `json:"status"`
	CreatedAt     string            `json:"created_at"`
	UpdatedAt     string            `json:"updated_at"`
}

type CreateDeploymentInput struct {
	Name               string            `json:"name"`
	Description        string            `json:"description,omitempty"`
	SessionParams      contracts.RawJSON `json:"session_params"`
	InitialMessage     contracts.RawJSON `json:"initial_message"`
	ScheduleCron       string            `json:"schedule_cron,omitempty"`
	ScheduleTimezone   string            `json:"schedule_timezone,omitempty"`
	OverlapPolicy      string            `json:"overlap_policy,omitempty"`
	MaxLatenessSeconds *int              `json:"max_lateness_seconds,omitempty"`
	WebhookEndpointID  string            `json:"webhook_endpoint_id,omitempty"`
	EnableTrigger      bool              `json:"enable_trigger,omitempty"`
}

type UpdateDeploymentInput struct {
	Name               *string            `json:"name,omitempty"`
	Description        *string            `json:"description,omitempty"`
	SessionParams      *contracts.RawJSON `json:"session_params,omitempty"`
	InitialMessage     *contracts.RawJSON `json:"initial_message,omitempty"`
	ScheduleCron       *string            `json:"schedule_cron,omitempty"`
	ScheduleTimezone   *string            `json:"schedule_timezone,omitempty"`
	OverlapPolicy      *string            `json:"overlap_policy,omitempty"`
	MaxLatenessSeconds *int               `json:"max_lateness_seconds,omitempty"`
	WebhookEndpointID  *string            `json:"webhook_endpoint_id,omitempty"`
	RotateTrigger      *bool              `json:"rotate_trigger,omitempty"`
}

func formatISO(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

func formatISOPtr(ms sql.NullInt64) *string {
	if !ms.Valid || ms.Int64 == 0 {
		return nil
	}
	s := formatISO(ms.Int64)
	return &s
}

func sanitizePrincipalAttrs(attrs map[string]string) string {
	if len(attrs) == 0 {
		return "{}"
	}
	clean := make(map[string]string, len(attrs))
	for k, v := range attrs {
		lk := strings.ToLower(k)
		if strings.Contains(lk, "secret") || strings.Contains(lk, "token") || strings.Contains(lk, "cookie") || strings.Contains(lk, "key") {
			continue
		}
		clean[k] = v
	}
	b, _ := json.Marshal(clean)
	return string(b)
}

func validateSessionParamsAndInitMsg(sessionParams, initMsg contracts.RawJSON) error {
	if len(sessionParams) == 0 {
		return &store.InvalidInputError{Message: "session_params is required"}
	}
	if err := contracts.ValidateCreateSessionRequest(sessionParams); err != nil {
		return err
	}
	if len(initMsg) == 0 {
		return &store.InvalidInputError{Message: "initial_message is required"}
	}
	var msgObj map[string]any
	if err := json.Unmarshal(initMsg, &msgObj); err != nil {
		return &store.InvalidInputError{Message: "initial_message must be valid JSON"}
	}
	if typ, _ := msgObj["type"].(string); typ != "user.message" {
		return &store.InvalidInputError{Message: "initial_message.type must be user.message"}
	}
	wrapped, _ := json.Marshal(map[string]any{"events": []json.RawMessage{json.RawMessage(initMsg)}})
	return contracts.ValidateSendEventsRequest(wrapped)
}

func validateOverlapPolicy(raw string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(raw))
	if p == "" {
		return "forbid", nil
	}
	switch p {
	case "forbid", "allow":
		return p, nil
	case "queue", "reuse_session":
		return "", &store.InvalidInputError{Message: fmt.Sprintf("overlap_policy %q is not supported on automations API (use forbid or allow)", raw)}
	default:
		return "", &store.InvalidInputError{Message: fmt.Sprintf("invalid overlap_policy %q", raw)}
	}
}

func (s *Store) validateSchedule(cronExpr, tz string, now time.Time) (*CronSchedule, string, error) {
	cronExpr = strings.TrimSpace(cronExpr)
	tz = strings.TrimSpace(tz)
	if tz == "" {
		tz = "UTC"
	}
	if cronExpr == "" {
		if _, err := time.LoadLocation(tz); err != nil {
			return nil, "", &store.InvalidInputError{Message: fmt.Sprintf("invalid timezone %q: %v", tz, err)}
		}
		return nil, tz, nil
	}
	cs, err := ParseCron(cronExpr, tz)
	if err != nil {
		return nil, "", &store.InvalidInputError{Message: err.Error()}
	}
	if minSec := cs.MinIntervalSeconds(now); minSec < s.cfg.MinIntervalSeconds {
		return nil, "", &store.InvalidInputError{Message: fmt.Sprintf("cron schedule interval %ds is below minimum allowed %ds", minSec, s.cfg.MinIntervalSeconds)}
	}
	return cs, tz, nil
}

func computeNextFireTimes(cronExpr, tz string, from time.Time) []string {
	if strings.TrimSpace(cronExpr) == "" {
		return nil
	}
	cs, err := ParseCron(cronExpr, tz)
	if err != nil {
		return nil
	}
	times := cs.NextN(from, 3)
	out := make([]string, 0, len(times))
	for _, t := range times {
		out = append(out, formatISO(t.UnixMilli()))
	}
	return out
}

func (s *Store) ValidateSchedulePreview(cronExpr, tz string) ([]string, error) {
	nowMs, _ := s.nowMs(context.Background())
	nowTime := time.UnixMilli(nowMs).UTC()
	cs, cleanTZ, err := s.validateSchedule(cronExpr, tz, nowTime)
	if err != nil {
		return nil, err
	}
	if cs == nil {
		return []string{}, nil
	}
	return computeNextFireTimes(cs.Raw, cleanTZ, nowTime), nil
}

func (s *Store) verifyWebhookEndpointExists(ctx context.Context, groupID, endpointID string) error {
	endpointID = strings.TrimSpace(endpointID)
	if endpointID == "" {
		return nil
	}
	var exists int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM webhook_endpoints WHERE endpoint_id = ? AND group_id = ? AND archived_at = 0`,
		endpointID, normGroup(groupID),
	).Scan(&exists)
	if err != nil {
		return err
	}
	if exists == 0 {
		return &store.InvalidInputError{Message: fmt.Sprintf("unknown or archived webhook_endpoint_id %q", endpointID)}
	}
	return nil
}

func (s *Store) CreateDeployment(ctx context.Context, principal contracts.AuthPrincipal, in CreateDeploymentInput) (*DeploymentRecord, error) {
	groupID := normGroup(principal.GroupID)
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 255 {
		return nil, &store.InvalidInputError{Message: "name is required and must be <= 255 characters"}
	}
	if len(strings.TrimSpace(in.Description)) > 1024 {
		return nil, &store.InvalidInputError{Message: "description must be <= 1024 characters"}
	}
	if err := validateSessionParamsAndInitMsg(in.SessionParams, in.InitialMessage); err != nil {
		return nil, err
	}
	overlap, err := validateOverlapPolicy(in.OverlapPolicy)
	if err != nil {
		return nil, err
	}
	nowMs, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	nowTime := time.UnixMilli(nowMs).UTC()
	cs, tz, err := s.validateSchedule(in.ScheduleCron, in.ScheduleTimezone, nowTime)
	if err != nil {
		return nil, err
	}
	if err := s.verifyWebhookEndpointExists(ctx, groupID, in.WebhookEndpointID); err != nil {
		return nil, err
	}
	maxLate := s.cfg.MaxLatenessSeconds
	if in.MaxLatenessSeconds != nil {
		if *in.MaxLatenessSeconds <= 0 {
			return nil, &store.InvalidInputError{Message: "max_lateness_seconds must be positive"}
		}
		maxLate = *in.MaxLatenessSeconds
	}

	depID, err := newID("auto_")
	if err != nil {
		return nil, err
	}
	var trigSecret, encDEK, ct string
	if in.EnableTrigger {
		trigSecret, err = newSecret("whsec_trig_")
		if err != nil {
			return nil, err
		}
		encDEK, ct, err = store.SealDEKEnvelope([]byte(trigSecret), s.masterKey, deploymentAAD(groupID, depID))
		if err != nil {
			return nil, err
		}
	}

	var nextFire sql.NullInt64
	if cs != nil {
		if nxt, ok := cs.Next(nowTime); ok {
			nextFire = sql.NullInt64{Int64: nxt.UnixMilli(), Valid: true}
		}
	}

	attrsJSON := sanitizePrincipalAttrs(principal.Attributes)
	var outIDs []int64

	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var count int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM deployments WHERE group_id = ? AND archived_at IS NULL`,
		groupID,
	).Scan(&count); err != nil {
		return nil, err
	}
	if count >= s.cfg.MaxPerGroup {
		return nil, &store.InvalidInputError{Message: fmt.Sprintf("workspace automation limit reached (%d)", s.cfg.MaxPerGroup)}
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO deployments
		 (deployment_id, group_id, name, description, created_by_subject_id, created_by_attrs_json,
		  session_params_json, initial_message_json, schedule_cron, schedule_timezone, overlap_policy,
		  max_lateness_seconds, webhook_endpoint_id, trigger_secret_encrypted_dek_b64, trigger_secret_ciphertext_b64,
		  enabled, status, paused_reason, consecutive_402_count, next_fire_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, 'active', '', 0, ?, ?, ?)`,
		depID, groupID, name, strings.TrimSpace(in.Description), principal.SubjectID, attrsJSON,
		string(in.SessionParams), string(in.InitialMessage), strings.TrimSpace(in.ScheduleCron), tz, overlap,
		maxLate, strings.TrimSpace(in.WebhookEndpointID), encDEK, ct,
		nextFire, nowMs, nowMs,
	); err != nil {
		return nil, err
	}
	if s.outbox != nil {
		ids, eErr := s.outbox.EnqueueWorkspaceEventInTx(ctx, tx, groupID, "deployment.created", "deployment", depID, map[string]any{"status": "active"}, nowMs)
		if eErr != nil {
			return nil, eErr
		}
		outIDs = append(outIDs, ids...)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if s.outbox != nil && len(outIDs) > 0 {
		s.outbox.Notify(outIDs...)
	}
	rec, err := s.GetDeployment(ctx, groupID, depID)
	if err != nil {
		return nil, err
	}
	rec.TriggerSecret = trigSecret
	return rec, nil
}

func scanDeployment(row interface{ Scan(dest ...any) error }) (*DeploymentRecord, error) {
	var (
		rec                            DeploymentRecord
		sessJSON, msgJSON, encDEK      string
		enabledInt                     int
		nextFire, archivedAt           sql.NullInt64
		createdMs, updatedMs           int64
	)
	if err := row.Scan(
		&rec.ID, &rec.GroupID, &rec.Name, &rec.Description, &rec.CreatedBySubjectID,
		&sessJSON, &msgJSON, &rec.ScheduleCron, &rec.ScheduleTimezone, &rec.OverlapPolicy,
		&rec.MaxLatenessSeconds, &rec.WebhookEndpointID, &encDEK,
		&enabledInt, &rec.Status, &rec.PausedReason, &nextFire,
		&rec.LastSessionID, &rec.LastRunID, &rec.LastRunStatus,
		&archivedAt, &createdMs, &updatedMs,
	); err != nil {
		return nil, err
	}
	rec.Type = "deployment"
	rec.SessionParams = contracts.RawJSON(sessJSON)
	rec.InitialMessage = contracts.RawJSON(msgJSON)
	rec.TriggerEnabled = encDEK != ""
	rec.Enabled = enabledInt != 0
	rec.NextFireAt = formatISOPtr(nextFire)
	rec.ArchivedAt = formatISOPtr(archivedAt)
	rec.CreatedAt = formatISO(createdMs)
	rec.UpdatedAt = formatISO(updatedMs)
	return &rec, nil
}

func (s *Store) GetDeployment(ctx context.Context, groupID, depID string) (*DeploymentRecord, error) {
	groupID = normGroup(groupID)
	row := s.db.QueryRowContext(ctx,
		`SELECT deployment_id, group_id, name, description, created_by_subject_id,
		        session_params_json, initial_message_json, schedule_cron, schedule_timezone, overlap_policy,
		        max_lateness_seconds, webhook_endpoint_id, trigger_secret_encrypted_dek_b64,
		        enabled, status, paused_reason, next_fire_at,
		        last_session_id, last_run_id, last_run_status,
		        archived_at, created_at, updated_at
		 FROM deployments WHERE deployment_id = ? AND group_id = ?`,
		depID, groupID,
	)
	rec, err := scanDeployment(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &store.ResourceNotFoundError{Kind: "automation", ID: depID}
	}
	if err != nil {
		return nil, err
	}
	nowMs, _ := s.nowMs(ctx)
	rec.NextFireTimes = computeNextFireTimes(rec.ScheduleCron, rec.ScheduleTimezone, time.UnixMilli(nowMs).UTC())
	return rec, nil
}

func (s *Store) ListDeployments(ctx context.Context, groupID string, includeArchived bool, limit int) ([]DeploymentRecord, error) {
	groupID = normGroup(groupID)
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	q := `SELECT deployment_id, group_id, name, description, created_by_subject_id,
	             session_params_json, initial_message_json, schedule_cron, schedule_timezone, overlap_policy,
	             max_lateness_seconds, webhook_endpoint_id, trigger_secret_encrypted_dek_b64,
	             enabled, status, paused_reason, next_fire_at,
	             last_session_id, last_run_id, last_run_status,
	             archived_at, created_at, updated_at
	      FROM deployments WHERE group_id = ?`
	if !includeArchived {
		q += ` AND archived_at IS NULL`
	}
	q += ` ORDER BY created_at DESC, deployment_id DESC LIMIT ?`
	rows, err := s.db.QueryContext(ctx, q, groupID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	nowMs, _ := s.nowMs(ctx)
	nowTime := time.UnixMilli(nowMs).UTC()
	out := make([]DeploymentRecord, 0)
	for rows.Next() {
		rec, sErr := scanDeployment(rows)
		if sErr != nil {
			return nil, sErr
		}
		if rec.Enabled {
			rec.NextFireTimes = computeNextFireTimes(rec.ScheduleCron, rec.ScheduleTimezone, nowTime)
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}

func (s *Store) UpdateDeployment(ctx context.Context, groupID, depID string, in UpdateDeploymentInput) (*DeploymentRecord, error) {
	groupID = normGroup(groupID)
	cur, err := s.GetDeployment(ctx, groupID, depID)
	if err != nil {
		return nil, err
	}
	if cur.Status == "archived" {
		return nil, &store.InvalidInputError{Message: fmt.Sprintf("Automation %s is archived.", depID)}
	}
	newName := cur.Name
	if in.Name != nil {
		newName = strings.TrimSpace(*in.Name)
		if newName == "" || len(newName) > 255 {
			return nil, &store.InvalidInputError{Message: "name must be 1..255 characters"}
		}
	}
	newDesc := cur.Description
	if in.Description != nil {
		newDesc = strings.TrimSpace(*in.Description)
		if len(newDesc) > 1024 {
			return nil, &store.InvalidInputError{Message: "description must be <= 1024 characters"}
		}
	}
	newSess := cur.SessionParams
	if in.SessionParams != nil {
		newSess = *in.SessionParams
	}
	newMsg := cur.InitialMessage
	if in.InitialMessage != nil {
		newMsg = *in.InitialMessage
	}
	if err := validateSessionParamsAndInitMsg(newSess, newMsg); err != nil {
		return nil, err
	}
	newOverlap := cur.OverlapPolicy
	if in.OverlapPolicy != nil {
		newOverlap, err = validateOverlapPolicy(*in.OverlapPolicy)
		if err != nil {
			return nil, err
		}
	}
	newCron := cur.ScheduleCron
	if in.ScheduleCron != nil {
		newCron = strings.TrimSpace(*in.ScheduleCron)
	}
	newTZ := cur.ScheduleTimezone
	if in.ScheduleTimezone != nil {
		newTZ = strings.TrimSpace(*in.ScheduleTimezone)
	}
	newLate := cur.MaxLatenessSeconds
	if in.MaxLatenessSeconds != nil {
		if *in.MaxLatenessSeconds <= 0 {
			return nil, &store.InvalidInputError{Message: "max_lateness_seconds must be positive"}
		}
		newLate = *in.MaxLatenessSeconds
	}
	newWebhookID := cur.WebhookEndpointID
	if in.WebhookEndpointID != nil {
		newWebhookID = strings.TrimSpace(*in.WebhookEndpointID)
		if err := s.verifyWebhookEndpointExists(ctx, groupID, newWebhookID); err != nil {
			return nil, err
		}
	}

	nowMs, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	nowTime := time.UnixMilli(nowMs).UTC()
	cs, newTZ, err := s.validateSchedule(newCron, newTZ, nowTime)
	if err != nil {
		return nil, err
	}
	var nextFire sql.NullInt64
	if cur.Enabled && cs != nil {
		if nxt, ok := cs.Next(nowTime); ok {
			nextFire = sql.NullInt64{Int64: nxt.UnixMilli(), Valid: true}
		}
	}

	var rotatedSecret string
	updateTrigger := in.RotateTrigger != nil && *in.RotateTrigger
	var encDEK, ct string
	if updateTrigger {
		rotatedSecret, err = newSecret("whsec_trig_")
		if err != nil {
			return nil, err
		}
		encDEK, ct, err = store.SealDEKEnvelope([]byte(rotatedSecret), s.masterKey, deploymentAAD(groupID, depID))
		if err != nil {
			return nil, err
		}
	}

	var outIDs []int64
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if updateTrigger {
		_, err = tx.ExecContext(ctx,
			`UPDATE deployments
			 SET name = ?, description = ?, session_params_json = ?, initial_message_json = ?,
			     schedule_cron = ?, schedule_timezone = ?, overlap_policy = ?, max_lateness_seconds = ?,
			     webhook_endpoint_id = ?, next_fire_at = ?,
			     trigger_secret_encrypted_dek_b64 = ?, trigger_secret_ciphertext_b64 = ?, updated_at = ?
			 WHERE deployment_id = ? AND group_id = ? AND archived_at IS NULL`,
			newName, newDesc, string(newSess), string(newMsg),
			newCron, newTZ, newOverlap, newLate, newWebhookID, nextFire,
			encDEK, ct, nowMs, depID, groupID,
		)
	} else {
		_, err = tx.ExecContext(ctx,
			`UPDATE deployments
			 SET name = ?, description = ?, session_params_json = ?, initial_message_json = ?,
			     schedule_cron = ?, schedule_timezone = ?, overlap_policy = ?, max_lateness_seconds = ?,
			     webhook_endpoint_id = ?, next_fire_at = ?, updated_at = ?
			 WHERE deployment_id = ? AND group_id = ? AND archived_at IS NULL`,
			newName, newDesc, string(newSess), string(newMsg),
			newCron, newTZ, newOverlap, newLate, newWebhookID, nextFire,
			nowMs, depID, groupID,
		)
	}
	if err != nil {
		return nil, err
	}
	if s.outbox != nil {
		ids, eErr := s.outbox.EnqueueWorkspaceEventInTx(ctx, tx, groupID, "deployment.updated", "deployment", depID, map[string]any{"status": cur.Status}, nowMs)
		if eErr != nil {
			return nil, eErr
		}
		outIDs = append(outIDs, ids...)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if s.outbox != nil && len(outIDs) > 0 {
		s.outbox.Notify(outIDs...)
	}
	rec, err := s.GetDeployment(ctx, groupID, depID)
	if err != nil {
		return nil, err
	}
	rec.TriggerSecret = rotatedSecret
	return rec, nil
}

func (s *Store) PauseDeployment(ctx context.Context, groupID, depID, reason string) (*DeploymentRecord, error) {
	return s.transitionDeployment(ctx, groupID, depID, "paused", reason)
}

func (s *Store) ResumeDeployment(ctx context.Context, groupID, depID string) (*DeploymentRecord, error) {
	return s.transitionDeployment(ctx, groupID, depID, "active", "")
}

func (s *Store) ArchiveDeployment(ctx context.Context, groupID, depID string) (*DeploymentRecord, error) {
	return s.transitionDeployment(ctx, groupID, depID, "archived", "")
}

// DeleteDeployment removes an automation and its run history. A run already dispatched
// keeps the session it started; one still waiting never starts.
func (s *Store) DeleteDeployment(ctx context.Context, groupID, depID string) error {
	groupID = normGroup(groupID)
	nowMs, err := s.nowMs(ctx)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `DELETE FROM deployments WHERE deployment_id = ? AND group_id = ?`, depID, groupID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return &store.ResourceNotFoundError{Kind: "automation", ID: depID}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM deployment_runs WHERE deployment_id = ? AND group_id = ?`, depID, groupID); err != nil {
		return err
	}
	var outIDs []int64
	if s.outbox != nil {
		if outIDs, err = s.outbox.EnqueueWorkspaceEventInTx(ctx, tx, groupID, "deployment.deleted", "deployment", depID, nil, nowMs); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if s.outbox != nil && len(outIDs) > 0 {
		s.outbox.Notify(outIDs...)
	}
	return nil
}

func (s *Store) transitionDeployment(ctx context.Context, groupID, depID, targetStatus, reason string) (*DeploymentRecord, error) {
	groupID = normGroup(groupID)
	cur, err := s.GetDeployment(ctx, groupID, depID)
	if err != nil {
		return nil, err
	}
	if cur.Status == "archived" {
		return nil, &store.InvalidInputError{Message: fmt.Sprintf("Automation %s is archived and cannot transition.", depID)}
	}
	nowMs, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	nowTime := time.UnixMilli(nowMs).UTC()

	var (
		enabled    int
		nextFire   sql.NullInt64
		archivedAt sql.NullInt64
		eventType  string
	)
	switch targetStatus {
	case "paused":
		enabled = 0
		if strings.TrimSpace(reason) == "" {
			reason = "manual pause"
		}
		eventType = "deployment.paused"
	case "active":
		enabled = 1
		reason = ""
		if cur.ScheduleCron != "" {
			cs, pErr := ParseCron(cur.ScheduleCron, cur.ScheduleTimezone)
			if pErr != nil {
				return nil, &store.InvalidInputError{Message: pErr.Error()}
			}
			if nxt, ok := cs.Next(nowTime); ok {
				nextFire = sql.NullInt64{Int64: nxt.UnixMilli(), Valid: true}
			}
		}
		eventType = "deployment.unpaused"
	case "archived":
		enabled = 0
		reason = ""
		archivedAt = sql.NullInt64{Int64: nowMs, Valid: true}
		eventType = "deployment.archived"
	default:
		return nil, &store.InvalidInputError{Message: "unsupported target status"}
	}

	var outIDs []int64
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if targetStatus == "active" {
		_, err = tx.ExecContext(ctx,
			`UPDATE deployments
			 SET enabled = ?, status = ?, paused_reason = ?, consecutive_402_count = 0, next_fire_at = ?, updated_at = ?
			 WHERE deployment_id = ? AND group_id = ? AND archived_at IS NULL`,
			enabled, targetStatus, reason, nextFire, nowMs, depID, groupID,
		)
	} else {
		_, err = tx.ExecContext(ctx,
			`UPDATE deployments
			 SET enabled = ?, status = ?, paused_reason = ?, next_fire_at = ?,
			     archived_at = COALESCE(?, archived_at), updated_at = ?
			 WHERE deployment_id = ? AND group_id = ? AND archived_at IS NULL`,
			enabled, targetStatus, reason, nextFire, archivedAt, nowMs, depID, groupID,
		)
	}
	if err != nil {
		return nil, err
	}
	if s.outbox != nil {
		ids, eErr := s.outbox.EnqueueWorkspaceEventInTx(ctx, tx, groupID, eventType, "deployment", depID, map[string]any{"status": targetStatus}, nowMs)
		if eErr != nil {
			return nil, eErr
		}
		outIDs = append(outIDs, ids...)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if s.outbox != nil && len(outIDs) > 0 {
		s.outbox.Notify(outIDs...)
	}
	return s.GetDeployment(ctx, groupID, depID)
}

func (s *Store) TriggerManualRun(ctx context.Context, groupID, depID string) (*DeploymentRunRecord, error) {
	groupID = normGroup(groupID)
	cur, err := s.GetDeployment(ctx, groupID, depID)
	if err != nil {
		return nil, err
	}
	if cur.Status == "archived" {
		return nil, &store.InvalidInputError{Message: fmt.Sprintf("Automation %s is archived.", depID)}
	}
	nowMs, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	runID, err := newID("run_")
	if err != nil {
		return nil, err
	}

	var subID, attrsJSON, sessJSON, msgJSON, overlap string
	if err := s.db.QueryRowContext(ctx,
		`SELECT created_by_subject_id, created_by_attrs_json, session_params_json, initial_message_json, overlap_policy
		 FROM deployments WHERE deployment_id = ? AND group_id = ?`,
		depID, groupID,
	).Scan(&subID, &attrsJSON, &sessJSON, &msgJSON, &overlap); err != nil {
		return nil, err
	}

	fireKey := "manual:" + runID
	deadline := nowMs + DefaultRunDeadlineMs
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO deployment_runs
		 (run_id, deployment_id, group_id, fire_key, trigger_source, planned_at, dispatch_after, deadline_at,
		  status, attempt, session_params_snapshot_json, initial_message_snapshot_json, overlap_policy_snapshot,
		  created_by_subject_id, created_by_attrs_json, reply_target_json, reply_status, created_at, updated_at)
		 VALUES (?, ?, ?, ?, 'manual', ?, ?, ?, 'pending', 0, ?, ?, ?, ?, ?, '', 'none', ?, ?)`,
		runID, depID, groupID, fireKey, nowMs, nowMs, deadline,
		sessJSON, msgJSON, overlap, subID, attrsJSON, nowMs, nowMs,
	); err != nil {
		return nil, err
	}
	return s.GetRun(ctx, groupID, runID)
}

// RegisterWebhookTriggerRun verifies an inbound HMAC webhook trigger and creates a deduplicated pending run.
func (s *Store) RegisterWebhookTriggerRun(ctx context.Context, depID, eventID string, headers http.Header, rawBody []byte) (*DeploymentRunRecord, bool, error) {
	var (
		groupID, encDEK, ct, status, subID, attrsJSON, sessJSON, msgJSON, overlap string
		enabledInt                                                              int
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT group_id, trigger_secret_encrypted_dek_b64, trigger_secret_ciphertext_b64,
		        enabled, status, created_by_subject_id, created_by_attrs_json,
		        session_params_json, initial_message_json, overlap_policy
		 FROM deployments WHERE deployment_id = ?`,
		depID,
	).Scan(&groupID, &encDEK, &ct, &enabledInt, &status, &subID, &attrsJSON, &sessJSON, &msgJSON, &overlap)
	if errors.Is(err, sql.ErrNoRows) || status == "archived" {
		return nil, false, &store.ResourceNotFoundError{Kind: "automation", ID: depID}
	}
	if err != nil {
		return nil, false, err
	}
	if encDEK == "" || ct == "" {
		return nil, false, &store.PermissionError{Message: "webhook trigger is not enabled for this automation"}
	}
	secretBytes, err := store.OpenDEKEnvelope(encDEK, ct, s.masterKey, deploymentAAD(groupID, depID))
	if err != nil {
		return nil, false, err
	}
	nowMs, err := s.nowMs(ctx)
	if err != nil {
		return nil, false, err
	}
	ts := strings.TrimSpace(headers.Get("X-OAC-Timestamp"))
	sig := strings.TrimSpace(headers.Get("X-OAC-Signature"))
	if !VerifyTriggerHMAC(string(secretBytes), ts, rawBody, sig, time.UnixMilli(nowMs).UTC()) {
		return nil, false, &contracts.ValidationError{Status: http.StatusUnauthorized, Payload: contracts.NewAPIError(contracts.ErrorTypeAuthentication, "invalid webhook trigger HMAC signature or timestamp")}
	}
	if enabledInt == 0 || status != "active" {
		return nil, false, &store.InvalidInputError{Message: "automation is paused"}
	}

	// Allow optional inbound JSON override of initial_message text (`{"event_id":"...","text":"..."}`).
	var payload struct {
		EventID string `json:"event_id"`
		Text    string `json:"text"`
	}
	_ = json.Unmarshal(rawBody, &payload)
	if strings.TrimSpace(eventID) == "" {
		eventID = strings.TrimSpace(payload.EventID)
	}
	if strings.TrimSpace(eventID) == "" {
		eventID = strings.TrimSpace(headers.Get("X-OAC-Event-Id"))
	}
	if strings.TrimSpace(eventID) == "" {
		return nil, false, &store.InvalidInputError{Message: "event_id (or X-OAC-Event-Id header) is required"}
	}
	if txt := strings.TrimSpace(payload.Text); txt != "" {
		override, _ := json.Marshal(map[string]any{
			"type": "user.message",
			"content": []map[string]any{{
				"type": "text",
				"text": txt,
			}},
		})
		msgJSON = string(override)
	}

	runID, err := newID("run_")
	if err != nil {
		return nil, false, err
	}
	fireKey := "wh:" + eventID
	if len(fireKey) > 191 {
		fireKey = fireKey[:191]
	}
	deadline := nowMs + DefaultRunDeadlineMs
	res, err := s.db.ExecContext(ctx,
		`INSERT IGNORE INTO deployment_runs
		 (run_id, deployment_id, group_id, fire_key, trigger_source, planned_at, dispatch_after, deadline_at,
		  status, attempt, session_params_snapshot_json, initial_message_snapshot_json, overlap_policy_snapshot,
		  created_by_subject_id, created_by_attrs_json, reply_target_json, reply_status, created_at, updated_at)
		 VALUES (?, ?, ?, ?, 'webhook', ?, ?, ?, 'pending', 0, ?, ?, ?, ?, ?, '', 'none', ?, ?)`,
		runID, depID, groupID, fireKey, nowMs, nowMs, deadline,
		sessJSON, msgJSON, overlap, subID, attrsJSON, nowMs, nowMs,
	)
	if err != nil {
		return nil, false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		var existingRunID string
		if gErr := s.db.QueryRowContext(ctx,
			`SELECT run_id FROM deployment_runs WHERE deployment_id = ? AND fire_key = ?`,
			depID, fireKey,
		).Scan(&existingRunID); gErr == nil && existingRunID != "" {
			rec, _ := s.GetRun(ctx, groupID, existingRunID)
			return rec, true, nil
		}
		return nil, true, nil
	}
	rec, err := s.GetRun(ctx, groupID, runID)
	return rec, false, err
}

func scanDeploymentRun(row interface{ Scan(dest ...any) error }) (*DeploymentRunRecord, error) {
	var (
		rec                    DeploymentRunRecord
		startedAt, finishedAt  sql.NullInt64
		plannedMs, dispMs      int64
		createdMs, updatedMs   int64
	)
	if err := row.Scan(
		&rec.ID, &rec.DeploymentID, &rec.TriggerSource, &rec.FireKey,
		&plannedMs, &dispMs, &rec.Status, &rec.Attempt,
		&rec.SessionID, &rec.InputEventID, &rec.ReplyStatus,
		&rec.ErrorCode, &rec.ErrorMessage, &rec.SkipReason,
		&startedAt, &finishedAt, &createdMs, &updatedMs,
	); err != nil {
		return nil, err
	}
	rec.Type = "deployment_run"
	rec.PlannedAt = formatISO(plannedMs)
	rec.DispatchAfter = formatISO(dispMs)
	rec.StartedAt = formatISOPtr(startedAt)
	rec.FinishedAt = formatISOPtr(finishedAt)
	rec.CreatedAt = formatISO(createdMs)
	rec.UpdatedAt = formatISO(updatedMs)
	return &rec, nil
}

func (s *Store) GetRun(ctx context.Context, groupID, runID string) (*DeploymentRunRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT run_id, deployment_id, trigger_source, fire_key,
		        planned_at, dispatch_after, status, attempt,
		        session_id, input_event_id, reply_status,
		        error_code, error_message, skip_reason,
		        started_at, finished_at, created_at, updated_at
		 FROM deployment_runs WHERE run_id = ? AND group_id = ?`,
		runID, normGroup(groupID),
	)
	rec, err := scanDeploymentRun(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &store.ResourceNotFoundError{Kind: "deployment_run", ID: runID}
	}
	return rec, err
}

func (s *Store) ListRuns(ctx context.Context, groupID, depID string, limit int) ([]DeploymentRunRecord, error) {
	groupID = normGroup(groupID)
	if _, err := s.GetDeployment(ctx, groupID, depID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT run_id, deployment_id, trigger_source, fire_key,
		        planned_at, dispatch_after, status, attempt,
		        session_id, input_event_id, reply_status,
		        error_code, error_message, skip_reason,
		        started_at, finished_at, created_at, updated_at
		 FROM deployment_runs WHERE group_id = ? AND deployment_id = ?
		 ORDER BY created_at DESC, id DESC LIMIT ?`,
		groupID, depID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]DeploymentRunRecord, 0)
	for rows.Next() {
		rec, sErr := scanDeploymentRun(rows)
		if sErr != nil {
			return nil, sErr
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}

// Channel Connections & Bindings

type CreateChannelConnectionInput struct {
	Provider string         `json:"provider"` // webhook
	Name     string         `json:"name"`
	Config   map[string]any `json:"config,omitempty"`
	Secret   string         `json:"secret,omitempty"`
}

func (s *Store) CreateChannelConnection(ctx context.Context, principal contracts.AuthPrincipal, in CreateChannelConnectionInput) (*ChannelConnectionRecord, error) {
	groupID := normGroup(principal.GroupID)
	provider := strings.ToLower(strings.TrimSpace(in.Provider))
	if provider != "webhook" {
		return nil, &store.InvalidInputError{Message: "provider must be webhook"}
	}
	name := strings.TrimSpace(in.Name)
	if name == "" || len(name) > 255 {
		return nil, &store.InvalidInputError{Message: "name is required"}
	}
	secret := strings.TrimSpace(in.Secret)
	generated := false
	var err error
	if secret == "" {
		secret, err = newSecret("chsec_")
		if err != nil {
			return nil, err
		}
		generated = true
	}
	connID, err := newID("chc_")
	if err != nil {
		return nil, err
	}
	cleanCfg, botToken := sanitizeChannelConfig(in.Config)
	encDEK, ct, err := sealChannelSecretBundle(channelSecretBundle{
		SigningSecret:  secret,
		BotAccessToken: botToken,
	}, s.masterKey, groupID, connID)
	if err != nil {
		return nil, err
	}
	cfgJSON := "{}"
	if len(cleanCfg) > 0 {
		b, mErr := json.Marshal(cleanCfg)
		if mErr != nil {
			return nil, &store.InvalidInputError{Message: "invalid config JSON"}
		}
		cfgJSON = string(b)
	}
	nowMs, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO channel_connections
		 (connection_id, group_id, provider, name, config_json, encrypted_dek_b64, secret_ciphertext_b64, status, created_by_subject_id, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 'active', ?, ?, ?)`,
		connID, groupID, provider, name, cfgJSON, encDEK, ct, principal.SubjectID, nowMs, nowMs,
	); err != nil {
		return nil, err
	}
	rec, err := s.GetChannelConnection(ctx, groupID, connID)
	if err != nil {
		return nil, err
	}
	if generated {
		rec.Secret = secret
	}
	return rec, nil
}

func (s *Store) GetChannelConnection(ctx context.Context, groupID, connID string) (*ChannelConnectionRecord, error) {
	var (
		rec                  ChannelConnectionRecord
		cfgJSON              string
		createdMs, updatedMs int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT connection_id, provider, name, config_json, status, created_at, updated_at
		 FROM channel_connections WHERE connection_id = ? AND group_id = ?`,
		connID, normGroup(groupID),
	).Scan(&rec.ID, &rec.Provider, &rec.Name, &cfgJSON, &rec.Status, &createdMs, &updatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &store.ResourceNotFoundError{Kind: "channel_connection", ID: connID}
	}
	if err != nil {
		return nil, err
	}
	rec.Type = "channel_connection"
	var parsedCfg map[string]any
	_ = json.Unmarshal([]byte(cfgJSON), &parsedCfg)
	rec.Config, _ = sanitizeChannelConfig(parsedCfg)
	rec.CreatedAt = formatISO(createdMs)
	rec.UpdatedAt = formatISO(updatedMs)
	return &rec, nil
}

func (s *Store) ListChannelConnections(ctx context.Context, groupID string) ([]ChannelConnectionRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT connection_id, provider, name, config_json, status, created_at, updated_at
		 FROM channel_connections WHERE group_id = ? AND status != 'deleted' ORDER BY created_at DESC`,
		normGroup(groupID),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ChannelConnectionRecord, 0)
	for rows.Next() {
		var rec ChannelConnectionRecord
		var cfgJSON string
		var createdMs, updatedMs int64
		if err := rows.Scan(&rec.ID, &rec.Provider, &rec.Name, &cfgJSON, &rec.Status, &createdMs, &updatedMs); err != nil {
			return nil, err
		}
		rec.Type = "channel_connection"
		var parsedCfg map[string]any
	_ = json.Unmarshal([]byte(cfgJSON), &parsedCfg)
	rec.Config, _ = sanitizeChannelConfig(parsedCfg)
		rec.CreatedAt = formatISO(createdMs)
		rec.UpdatedAt = formatISO(updatedMs)
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) DeleteChannelConnection(ctx context.Context, groupID, connID string) error {
	groupID = normGroup(groupID)
	nowMs, err := s.nowMs(ctx)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE channel_connections SET status = 'deleted', updated_at = ? WHERE connection_id = ? AND group_id = ? AND status != 'deleted'`,
		nowMs, connID, groupID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return &store.ResourceNotFoundError{Kind: "channel_connection", ID: connID}
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE channel_bindings SET status = 'paused', updated_at = ? WHERE connection_id = ? AND group_id = ? AND status = 'active'`,
		nowMs, connID, groupID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

type CreateChannelBindingInput struct {
	ConnectionID  string            `json:"connection_id"`
	ChatID        string            `json:"chat_id"`
	SessionParams contracts.RawJSON `json:"session_params"`
	SessionMode   string            `json:"session_mode,omitempty"` // new_session | reuse_session
}

func (s *Store) CreateChannelBinding(ctx context.Context, principal contracts.AuthPrincipal, in CreateChannelBindingInput) (*ChannelBindingRecord, error) {
	groupID := normGroup(principal.GroupID)
	conn, err := s.GetChannelConnection(ctx, groupID, strings.TrimSpace(in.ConnectionID))
	if err != nil {
		return nil, err
	}
	if conn.Status != "active" {
		return nil, &store.InvalidInputError{Message: "channel_connection is not active"}
	}
	chatID := strings.TrimSpace(in.ChatID)
	if chatID == "" || len(chatID) > 255 {
		return nil, &store.InvalidInputError{Message: "chat_id is required"}
	}
	if len(in.SessionParams) == 0 {
		return nil, &store.InvalidInputError{Message: "session_params is required"}
	}
	if err := contracts.ValidateCreateSessionRequest(in.SessionParams); err != nil {
		return nil, err
	}
	mode := strings.ToLower(strings.TrimSpace(in.SessionMode))
	if mode == "" {
		mode = "reuse_session"
	}
	if mode != "new_session" && mode != "reuse_session" {
		return nil, &store.InvalidInputError{Message: "session_mode must be new_session or reuse_session"}
	}
	bindID, err := newID("chb_")
	if err != nil {
		return nil, err
	}
	nowMs, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	attrsJSON := sanitizePrincipalAttrs(principal.Attributes)
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO channel_bindings
		 (binding_id, group_id, connection_id, chat_id, session_params_json, session_mode, created_by_subject_id, created_by_attrs_json, status, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'active', ?, ?)`,
		bindID, groupID, conn.ID, chatID, string(in.SessionParams), mode, principal.SubjectID, attrsJSON, nowMs, nowMs,
	); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "duplicate") {
			return nil, &store.ConflictError{Message: fmt.Sprintf("binding already exists for chat_id %q on connection %s", chatID, conn.ID)}
		}
		return nil, err
	}
	return s.GetChannelBinding(ctx, groupID, bindID)
}

func (s *Store) GetChannelBinding(ctx context.Context, groupID, bindID string) (*ChannelBindingRecord, error) {
	var (
		rec                  ChannelBindingRecord
		sessJSON             string
		createdMs, updatedMs int64
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT binding_id, connection_id, chat_id, session_params_json, session_mode, status, created_at, updated_at
		 FROM channel_bindings WHERE binding_id = ? AND group_id = ?`,
		bindID, normGroup(groupID),
	).Scan(&rec.ID, &rec.ConnectionID, &rec.ChatID, &sessJSON, &rec.SessionMode, &rec.Status, &createdMs, &updatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &store.ResourceNotFoundError{Kind: "channel_binding", ID: bindID}
	}
	if err != nil {
		return nil, err
	}
	rec.Type = "channel_binding"
	rec.SessionParams = contracts.RawJSON(sessJSON)
	rec.CreatedAt = formatISO(createdMs)
	rec.UpdatedAt = formatISO(updatedMs)
	return &rec, nil
}

func (s *Store) ListChannelBindings(ctx context.Context, groupID string) ([]ChannelBindingRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT binding_id, connection_id, chat_id, session_params_json, session_mode, status, created_at, updated_at
		 FROM channel_bindings WHERE group_id = ? AND status != 'deleted' ORDER BY created_at DESC`,
		normGroup(groupID),
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ChannelBindingRecord, 0)
	for rows.Next() {
		var rec ChannelBindingRecord
		var sessJSON string
		var createdMs, updatedMs int64
		if err := rows.Scan(&rec.ID, &rec.ConnectionID, &rec.ChatID, &sessJSON, &rec.SessionMode, &rec.Status, &createdMs, &updatedMs); err != nil {
			return nil, err
		}
		rec.Type = "channel_binding"
		rec.SessionParams = contracts.RawJSON(sessJSON)
		rec.CreatedAt = formatISO(createdMs)
		rec.UpdatedAt = formatISO(updatedMs)
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) DeleteChannelBinding(ctx context.Context, groupID, bindID string) error {
	groupID = normGroup(groupID)
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM channel_session_mappings WHERE binding_id = ? AND group_id = ?`,
		bindID, groupID,
	); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx,
		`DELETE FROM channel_bindings WHERE binding_id = ? AND group_id = ?`,
		bindID, groupID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return &store.ResourceNotFoundError{Kind: "channel_binding", ID: bindID}
	}
	return tx.Commit()
}

func (s *Store) adapterForProvider(provider string) ChannelAdapter {
	return NewWebhookChannelAdapter(s.cfg.AllowPrivateIPs)
}

// RegisterChannelInbound verifies an inbound channel webhook/event, looks up its binding,
// ignores unbound chats silently, and enqueues an idempotent channel-triggered run.
func (s *Store) RegisterChannelInbound(ctx context.Context, connID string, headers http.Header, rawBody []byte) (run *DeploymentRunRecord, ignored bool, deduplicated bool, err error) {
	var (
		groupID, provider, encDEK, ct, status string
	)
	err = s.db.QueryRowContext(ctx,
		`SELECT group_id, provider, encrypted_dek_b64, secret_ciphertext_b64, status
		 FROM channel_connections WHERE connection_id = ?`,
		connID,
	).Scan(&groupID, &provider, &encDEK, &ct, &status)
	if errors.Is(err, sql.ErrNoRows) || status != "active" {
		return nil, false, false, &store.ResourceNotFoundError{Kind: "channel_connection", ID: connID}
	}
	if err != nil {
		return nil, false, false, err
	}
	bundle, err := openChannelSecretBundle(encDEK, ct, s.masterKey, groupID, connID)
	if err != nil {
		return nil, false, false, err
	}
	nowMs, err := s.nowMs(ctx)
	if err != nil {
		return nil, false, false, err
	}
	adapter := s.adapterForProvider(provider)
	ev, vErr := adapter.VerifyAndParse(headers, rawBody, bundle.SigningSecret, time.UnixMilli(nowMs).UTC())
	if vErr != nil {
		return nil, false, false, &contracts.ValidationError{Status: http.StatusUnauthorized, Payload: contracts.NewAPIError(contracts.ErrorTypeAuthentication, vErr.Error())}
	}

	var bindID, sessParamsJSON, sessionMode, subID, attrsJSON, bindStatus string
	err = s.db.QueryRowContext(ctx,
		`SELECT binding_id, session_params_json, session_mode, created_by_subject_id, created_by_attrs_json, status
		 FROM channel_bindings WHERE group_id = ? AND connection_id = ? AND chat_id = ?`,
		groupID, connID, ev.ChatID,
	).Scan(&bindID, &sessParamsJSON, &sessionMode, &subID, &attrsJSON, &bindStatus)
	if errors.Is(err, sql.ErrNoRows) || bindStatus != "active" {
		return nil, true, false, nil // An unbound or paused chat is ignored without an error.
	}
	if err != nil {
		return nil, false, false, err
	}

	initMsg, _ := json.Marshal(map[string]any{
		"type": "user.message",
		"content": []map[string]any{{
			"type": "text",
			"text": ev.Text,
		}},
	})
	replyTargetMap := map[string]any{
		"connection_id": connID,
		"provider":      provider,
	}
	for k, v := range ev.ReplyTarget {
		replyTargetMap[k] = v
	}
	replyTargetJSON, _ := json.Marshal(replyTargetMap)

	overlapMode := "allow"
	if sessionMode == "reuse_session" {
		overlapMode = "reuse_session"
	}
	runID, err := newID("run_")
	if err != nil {
		return nil, false, false, err
	}
	fireKey := "ch:" + ev.EventID
	if len(fireKey) > 191 {
		fireKey = fireKey[:191]
	}
	deadline := nowMs + DefaultRunDeadlineMs
	res, err := s.db.ExecContext(ctx,
		`INSERT IGNORE INTO deployment_runs
		 (run_id, deployment_id, group_id, fire_key, trigger_source, planned_at, dispatch_after, deadline_at,
		  status, attempt, session_params_snapshot_json, initial_message_snapshot_json, overlap_policy_snapshot,
		  created_by_subject_id, created_by_attrs_json, channel_binding_id, correlation_key, reply_target_json, reply_status, created_at, updated_at)
		 VALUES (?, ?, ?, ?, 'channel', ?, ?, ?, 'pending', 0, ?, ?, ?, ?, ?, ?, ?, ?, 'none', ?, ?)`,
		runID, bindID, groupID, fireKey, nowMs, nowMs, deadline,
		sessParamsJSON, string(initMsg), overlapMode,
		subID, attrsJSON, bindID, ev.CorrelationKey, string(replyTargetJSON), nowMs, nowMs,
	)
	if err != nil {
		return nil, false, false, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		var existingID string
		_ = s.db.QueryRowContext(ctx,
			`SELECT run_id FROM deployment_runs WHERE deployment_id = ? AND fire_key = ?`,
			bindID, fireKey,
		).Scan(&existingID)
		if existingID != "" {
			rec, _ := s.GetRun(ctx, groupID, existingID)
			return rec, false, true, nil
		}
		return nil, false, true, nil
	}
	rec, err := s.GetRun(ctx, groupID, runID)
	return rec, false, false, err
}
