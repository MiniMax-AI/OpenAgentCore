package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

func sealDEKEnvelope(plain, masterKey, aad []byte) (string, string, error) {
	if len(masterKey) != 32 {
		return "", "", fmt.Errorf("envelope master key must be 32 bytes (got %d)", len(masterKey))
	}
	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		return "", "", err
	}
	encDEK, err := sealAESGCM(dek, masterKey, aad)
	if err != nil {
		return "", "", err
	}
	ct, err := sealAESGCM(plain, dek, aad)
	if err != nil {
		return "", "", err
	}
	return encDEK, ct, nil
}

func openDEKEnvelope(encDEKB64, ctB64 string, masterKey, aad []byte) ([]byte, error) {
	if len(masterKey) != 32 {
		return nil, fmt.Errorf("envelope master key must be 32 bytes (got %d)", len(masterKey))
	}
	dek, err := openAESGCM(encDEKB64, masterKey, aad)
	if err != nil {
		return nil, err
	}
	return openAESGCM(ctB64, dek, aad)
}

// SealDEKEnvelope wraps a plaintext secret under a random 32-byte DEK sealed by masterKey.
func SealDEKEnvelope(plain, masterKey, aad []byte) (string, string, error) {
	return sealDEKEnvelope(plain, masterKey, aad)
}

// OpenDEKEnvelope decrypts an envelope-sealed secret using masterKey and matching AAD.
func OpenDEKEnvelope(encDEKB64, ctB64 string, masterKey, aad []byte) ([]byte, error) {
	return openDEKEnvelope(encDEKB64, ctB64, masterKey, aad)
}

func webhookEndpointAAD(groupID, endpointID string) []byte {
	return []byte("oac-whk:" + normGroup(groupID) + "|" + endpointID)
}

// WebhookEndpointRecord represents a tenant-configured outbound webhook subscription.
type WebhookEndpointRecord struct {
	EndpointID     string   `json:"id"`
	GroupID        string   `json:"-"`
	URL            string   `json:"url"`
	Description    string   `json:"description"`
	EventTypes     []string `json:"event_types"`
	Status         string   `json:"status"`
	DisabledReason string   `json:"disabled_reason,omitempty"`
	FailingSinceMs int64    `json:"failing_since_ms,omitempty"`
	ArchivedAt     int64    `json:"archived_at,omitempty"`
	CreatedAt      int64    `json:"created_at"`
	UpdatedAt      int64    `json:"updated_at"`
}

// WebhookEndpointStore manages encrypted webhook_endpoints in MySQL.
type WebhookEndpointStore struct {
	db        *sql.DB
	masterKey []byte
	clock     func() int64
}

// NewWebhookEndpointStore constructs a WebhookEndpointStore using a 32-byte KEK master key.
func NewWebhookEndpointStore(db *sql.DB, masterKey []byte, clock ...func() int64) (*WebhookEndpointStore, error) {
	if len(masterKey) != 32 {
		return nil, fmt.Errorf("webhook endpoint store master key must be 32 bytes (got %d)", len(masterKey))
	}
	mk := make([]byte, 32)
	copy(mk, masterKey)
	var clk func() int64
	if len(clock) > 0 {
		clk = clock[0]
	}
	return &WebhookEndpointStore{db: db, masterKey: mk, clock: clk}, nil
}

func (s *WebhookEndpointStore) nowMs(ctx context.Context) (int64, error) {
	if s.clock != nil {
		return s.clock(), nil
	}
	return queryDBNowMs(ctx, s.db)
}

func generateWebhookSecret() (string, []byte, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", nil, err
	}
	return "whsec_" + base64.StdEncoding.EncodeToString(raw), raw, nil
}

// DecodeWebhookSecret strips the "whsec_" prefix and decodes the HMAC signing key.
func DecodeWebhookSecret(secret string) ([]byte, error) {
	raw := strings.TrimPrefix(strings.TrimSpace(secret), "whsec_")
	if raw == "" {
		return nil, fmt.Errorf("empty webhook secret")
	}
	b, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		b, err = base64.RawStdEncoding.DecodeString(raw)
	}
	if err != nil || len(b) == 0 {
		return nil, fmt.Errorf("invalid base64 webhook secret")
	}
	return b, nil
}

// Create creates a new webhook endpoint and returns the plaintext whsec_* secret ONCE.
func (s *WebhookEndpointStore) Create(ctx context.Context, groupID, targetURL, description string, eventTypes []string, status string) (*WebhookEndpointRecord, string, error) {
	groupID = normGroup(groupID)
	if status == "" {
		status = contracts.WebhookStatusEnabled
	}
	if eventTypes == nil {
		eventTypes = []string{}
	}
	eventsJSON, err := json.Marshal(eventTypes)
	if err != nil {
		return nil, "", err
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, "", err
	}
	endpointID := newRandomID("whk")
	plainSecret, _, err := generateWebhookSecret()
	if err != nil {
		return nil, "", err
	}
	encDEK, ct, err := sealDEKEnvelope([]byte(plainSecret), s.masterKey, webhookEndpointAAD(groupID, endpointID))
	if err != nil {
		return nil, "", err
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO webhook_endpoints
		 (endpoint_id, group_id, url, description, encrypted_dek_b64, secret_ciphertext_b64,
		  event_types_json, status, disabled_reason, failing_since_ms, archived_at, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, '', 0, 0, ?, ?)`,
		endpointID, groupID, targetURL, description, encDEK, ct, string(eventsJSON), status, now, now,
	); err != nil {
		return nil, "", err
	}
	rec, err := s.Get(ctx, groupID, endpointID)
	if err != nil {
		return nil, "", err
	}
	return rec, plainSecret, nil
}

func scanWebhookEndpoint(scanner interface{ Scan(...any) error }) (*WebhookEndpointRecord, error) {
	var rec WebhookEndpointRecord
	var eventsStr string
	if err := scanner.Scan(
		&rec.EndpointID, &rec.GroupID, &rec.URL, &rec.Description,
		&eventsStr, &rec.Status, &rec.DisabledReason, &rec.FailingSinceMs,
		&rec.ArchivedAt, &rec.CreatedAt, &rec.UpdatedAt,
	); err != nil {
		return nil, err
	}
	if err := json.Unmarshal([]byte(eventsStr), &rec.EventTypes); err != nil || rec.EventTypes == nil {
		rec.EventTypes = []string{}
	}
	return &rec, nil
}

// Get retrieves an active (non-archived) webhook endpoint scoped by groupID.
func (s *WebhookEndpointStore) Get(ctx context.Context, groupID, endpointID string) (*WebhookEndpointRecord, error) {
	groupID = normGroup(groupID)
	rec, err := scanWebhookEndpoint(s.db.QueryRowContext(ctx,
		`SELECT endpoint_id, group_id, url, description, event_types_json, status, disabled_reason,
		        failing_since_ms, archived_at, created_at, updated_at
		 FROM webhook_endpoints
		 WHERE endpoint_id = ? AND group_id = ? AND archived_at = 0`,
		endpointID, groupID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ResourceNotFoundError{Kind: "webhook_endpoint", ID: endpointID}
	}
	return rec, err
}

// List lists non-archived webhook endpoints for groupID using keyset pagination on internal id.
func (s *WebhookEndpointStore) List(ctx context.Context, groupID string, page string, limit int) ([]WebhookEndpointRecord, string, error) {
	groupID = normGroup(groupID)
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var cursorID uint64
	hasCursor := false
	if p := strings.TrimSpace(page); p != "" {
		v, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return nil, "", &InvalidCursorError{Message: "invalid webhook endpoint page cursor"}
		}
		cursorID = v
		hasCursor = true
	}
	query := `SELECT id, endpoint_id, group_id, url, description, event_types_json, status, disabled_reason,
	                 failing_since_ms, archived_at, created_at, updated_at
	          FROM webhook_endpoints
	          WHERE group_id = ? AND archived_at = 0`
	args := []any{groupID}
	if hasCursor {
		query += ` AND id < ?`
		args = append(args, cursorID)
	}
	query += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	type rowWithID struct {
		id  uint64
		rec WebhookEndpointRecord
	}
	items := make([]rowWithID, 0, limit+1)
	for rows.Next() {
		var rid uint64
		var rec WebhookEndpointRecord
		var eventsStr string
		if err := rows.Scan(
			&rid, &rec.EndpointID, &rec.GroupID, &rec.URL, &rec.Description,
			&eventsStr, &rec.Status, &rec.DisabledReason, &rec.FailingSinceMs,
			&rec.ArchivedAt, &rec.CreatedAt, &rec.UpdatedAt,
		); err != nil {
			return nil, "", err
		}
		if err := json.Unmarshal([]byte(eventsStr), &rec.EventTypes); err != nil || rec.EventTypes == nil {
			rec.EventTypes = []string{}
		}
		items = append(items, rowWithID{id: rid, rec: rec})
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	var nextPage string
	if len(items) > limit {
		items = items[:limit]
		nextPage = strconv.FormatUint(items[len(items)-1].id, 10)
	}
	out := make([]WebhookEndpointRecord, len(items))
	for i := range items {
		out[i] = items[i].rec
	}
	return out, nextPage, nil
}

// Update modifies URL, description, event_types, and/or enabled status.
// Setting status="enabled" clears disabled_reason and failing_since_ms.
func (s *WebhookEndpointStore) Update(ctx context.Context, groupID, endpointID string, targetURL, desc *string, eventTypes []string, hasEventTypes bool, status *string) (*WebhookEndpointRecord, error) {
	groupID = normGroup(groupID)
	cur, err := s.Get(ctx, groupID, endpointID)
	if err != nil {
		return nil, err
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	newURL := cur.URL
	if targetURL != nil {
		newURL = *targetURL
	}
	newDesc := cur.Description
	if desc != nil {
		newDesc = *desc
	}
	newEvents := cur.EventTypes
	if hasEventTypes {
		if eventTypes == nil {
			newEvents = []string{}
		} else {
			newEvents = eventTypes
		}
	}
	eventsJSON, err := json.Marshal(newEvents)
	if err != nil {
		return nil, err
	}
	newStatus := cur.Status
	newReason := cur.DisabledReason
	newFailingSince := cur.FailingSinceMs
	if status != nil {
		newStatus = *status
		if newStatus == contracts.WebhookStatusEnabled {
			newReason = ""
			newFailingSince = 0
		}
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE webhook_endpoints
		 SET url = ?, description = ?, event_types_json = ?, status = ?,
		     disabled_reason = ?, failing_since_ms = ?, updated_at = ?
		 WHERE endpoint_id = ? AND group_id = ? AND archived_at = 0`,
		newURL, newDesc, string(eventsJSON), newStatus, newReason, newFailingSince, now, endpointID, groupID,
	); err != nil {
		return nil, err
	}
	return s.Get(ctx, groupID, endpointID)
}

// Delete soft-archives an endpoint and deletes pending outbox notifications for it.
func (s *WebhookEndpointStore) Delete(ctx context.Context, groupID, endpointID string) error {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	res, err := tx.ExecContext(ctx,
		`UPDATE webhook_endpoints SET archived_at = ?, status = 'disabled', updated_at = ?
		 WHERE endpoint_id = ? AND group_id = ? AND archived_at = 0`,
		now, now, endpointID, groupID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return &ResourceNotFoundError{Kind: "webhook_endpoint", ID: endpointID}
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM outbox WHERE topic = ? AND target_key = ?`,
		contracts.OutboxTopicCMAWebhook, endpointID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// Disable trips a circuit breaker on an endpoint with a diagnostic reason.
func (s *WebhookEndpointStore) Disable(ctx context.Context, groupID, endpointID, reason string) error {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE webhook_endpoints
		 SET status = 'disabled', disabled_reason = ?, updated_at = ?
		 WHERE endpoint_id = ? AND group_id = ? AND archived_at = 0`,
		reason, now, endpointID, groupID,
	)
	return err
}

// RecordDeliverySuccess clears any ongoing failure streak on endpointID.
func (s *WebhookEndpointStore) RecordDeliverySuccess(ctx context.Context, groupID, endpointID string) error {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx,
		`UPDATE webhook_endpoints SET failing_since_ms = 0, updated_at = ?
		 WHERE endpoint_id = ? AND group_id = ? AND archived_at = 0 AND failing_since_ms != 0`,
		now, endpointID, groupID,
	)
	return err
}

// RecordDeliveryFailure tracks the continuous failure start timestamp and disables the endpoint
// when maxFailWindowMs has elapsed continuously without a 2xx delivery.
func (s *WebhookEndpointStore) RecordDeliveryFailure(ctx context.Context, groupID, endpointID string, nowMs, maxFailWindowMs int64) (disabled bool, err error) {
	groupID = normGroup(groupID)
	if nowMs <= 0 {
		nowMs, err = s.nowMs(ctx)
		if err != nil {
			return false, err
		}
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var failingSince int64
	var status string
	err = tx.QueryRowContext(ctx,
		`SELECT failing_since_ms, status FROM webhook_endpoints
		 WHERE endpoint_id = ? AND group_id = ? AND archived_at = 0
		 FOR UPDATE`,
		endpointID, groupID,
	).Scan(&failingSince, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if failingSince == 0 {
		failingSince = nowMs
	}
	newStatus := status
	newReason := ""
	if maxFailWindowMs > 0 && nowMs-failingSince >= maxFailWindowMs {
		newStatus = contracts.WebhookStatusDisabled
		newReason = "consecutive_failures"
		disabled = true
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE webhook_endpoints
		 SET failing_since_ms = ?, status = ?, disabled_reason = CASE WHEN ? != '' THEN ? ELSE disabled_reason END, updated_at = ?
		 WHERE endpoint_id = ? AND group_id = ? AND archived_at = 0`,
		failingSince, newStatus, newReason, newReason, nowMs, endpointID, groupID,
	); err != nil {
		return false, err
	}
	return disabled, tx.Commit()
}

// OpenSecret decrypts and decodes the active signing secret and URL for delivery.
func (s *WebhookEndpointStore) OpenSecret(ctx context.Context, groupID, endpointID string) (plainSecret string, key []byte, targetURL string, status string, err error) {
	groupID = normGroup(groupID)
	var encDEK, ct string
	err = s.db.QueryRowContext(ctx,
		`SELECT url, status, encrypted_dek_b64, secret_ciphertext_b64
		 FROM webhook_endpoints
		 WHERE endpoint_id = ? AND group_id = ? AND archived_at = 0`,
		endpointID, groupID,
	).Scan(&targetURL, &status, &encDEK, &ct)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, "", "", &ResourceNotFoundError{Kind: "webhook_endpoint", ID: endpointID}
	}
	if err != nil {
		return "", nil, "", "", err
	}
	plainBytes, err := openDEKEnvelope(encDEK, ct, s.masterKey, webhookEndpointAAD(groupID, endpointID))
	if err != nil {
		return "", nil, "", "", err
	}
	key, err = DecodeWebhookSecret(string(plainBytes))
	if err != nil {
		return "", nil, "", "", err
	}
	return string(plainBytes), key, targetURL, status, nil
}

// -----------------------------------------------------------------------------
// Single-table transactional Outbox (cma.webhook + usage.report)
// -----------------------------------------------------------------------------

// CMAWebhookOutboxPayload is persisted inside outbox.payload_json for topic="cma.webhook".
type CMAWebhookOutboxPayload struct {
	EventJSON  contracts.RawJSON `json:"event_json"`
	EventID    string            `json:"event_id"`
	EventType  string            `json:"event_type"`
	GroupID    string            `json:"group_id"`
	EndpointID string            `json:"endpoint_id"`
	URL        string            `json:"url"`
}

// UsageOutboxSegment mirrors doc §Contract-4 2A usage payload.
type UsageOutboxSegment struct {
	SessionID     string `json:"session_id"`
	AgentID       string `json:"agent_id"`
	EnvironmentID string `json:"environment_id"`
	SpecTier      string `json:"spec_tier"`
	ActiveMs      int64  `json:"active_ms"`
	PeriodStartMs int64  `json:"period_start_ms"`
	PeriodEndMs   int64  `json:"period_end_ms"`
	Seq           int64  `json:"seq"`
}

// UsageOutboxPayload is persisted inside outbox.payload_json for topic="usage.report".
type UsageOutboxPayload struct {
	IdempotencyKey string             `json:"idempotency_key"`
	TransactionID  string             `json:"transaction_id"`
	GroupID        string             `json:"group_id"`
	Usage          UsageOutboxSegment `json:"usage"`
	Attributes     map[string]string  `json:"attributes,omitempty"`
}

// OutboxRow represents a claimed row from outbox.
type OutboxRow struct {
	ID             int64
	Topic          string
	TargetKey      string
	IdempotencyKey string
	PayloadJSON    contracts.RawJSON
	Attempts       int
	CreatedAt      int64
}

// WebhookDeliverySummary projects an in-flight/DLQ webhook delivery scoped to a group.
type WebhookDeliverySummary struct {
	ID          string `json:"id"`
	EventType   string `json:"event_type"`
	EndpointID  string `json:"endpoint_id"`
	URL         string `json:"url"`
	Topic       string `json:"topic"`
	Status      string `json:"status"`
	Attempts    int    `json:"attempts"`
	NextRetryAt int64  `json:"next_retry_at"`
	CreatedAt   int64  `json:"created_at"`
}

// OutboxStore manages transactional outbox inserts, SKIP LOCKED claiming, and delete-on-ack lifecycle.
type OutboxStore struct {
	db                    *sql.DB
	usageExportersEnabled atomic.Bool
	notifyMu              sync.RWMutex
	notifyFn              func([]int64)
	clock                 func() int64
}

// NewOutboxStore constructs an OutboxStore.
func NewOutboxStore(db *sql.DB, clock ...func() int64) *OutboxStore {
	var clk func() int64
	if len(clock) > 0 {
		clk = clock[0]
	}
	return &OutboxStore{db: db, clock: clk}
}

func (s *OutboxStore) nowMs(ctx context.Context) (int64, error) {
	if s.clock != nil {
		return s.clock(), nil
	}
	return queryDBNowMs(ctx, s.db)
}

// SetUsageExportersEnabled toggles transactional insertion of topic="usage.report" outbox rows.
func (s *OutboxStore) SetUsageExportersEnabled(enabled bool) {
	if s == nil {
		return
	}
	s.usageExportersEnabled.Store(enabled)
}

// UsageExportersEnabled reports whether usage.report rows should be enqueued on segment closure.
func (s *OutboxStore) UsageExportersEnabled() bool {
	return s != nil && s.usageExportersEnabled.Load()
}

// SetNotifyCallback registers the dispatcher fast-path callback triggered after tx commit.
func (s *OutboxStore) SetNotifyCallback(fn func([]int64)) {
	if s == nil {
		return
	}
	s.notifyMu.Lock()
	s.notifyFn = fn
	s.notifyMu.Unlock()
}

// Notify triggers immediate in-memory delivery for newly committed outbox row IDs.
func (s *OutboxStore) Notify(ids ...int64) {
	if s == nil || len(ids) == 0 {
		return
	}
	s.notifyMu.RLock()
	fn := s.notifyFn
	s.notifyMu.RUnlock()
	if fn != nil {
		fn(ids)
	}
}

func randomHexSuffix(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// EnqueueWebhookEventsTx checks enabled matching endpoints within q's transaction and inserts outbox rows.
// Inserts ZERO rows if no enabled endpoint matches eventType for groupID.
func (s *OutboxStore) EnqueueWebhookEventsTx(ctx context.Context, q queryRunner, groupID, eventType string, data map[string]any, nowMs int64) ([]int64, error) {
	if s == nil {
		return nil, nil
	}
	groupID = normGroup(groupID)
	rows, err := q.QueryContext(ctx,
		`SELECT endpoint_id, url, event_types_json
		 FROM webhook_endpoints
		 WHERE group_id = ? AND status = 'enabled' AND archived_at = 0`,
		groupID,
	)
	if err != nil {
		return nil, err
	}
	type targetEp struct {
		id  string
		url string
	}
	var matched []targetEp
	for rows.Next() {
		var epID, epURL, typesStr string
		if err := rows.Scan(&epID, &epURL, &typesStr); err != nil {
			rows.Close()
			return nil, err
		}
		var subTypes []string
		_ = json.Unmarshal([]byte(typesStr), &subTypes)
		if len(subTypes) == 0 || slices.Contains(subTypes, eventType) {
			matched = append(matched, targetEp{id: epID, url: epURL})
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(matched) == 0 {
		return nil, nil
	}

	wheID := "whe_" + randomHexSuffix(12)
	envelope := map[string]any{
		"id":         wheID,
		"type":       eventType,
		"created_at": formatISOMs(nowMs),
		"data":       data,
	}
	envelopeBytes, err := json.Marshal(envelope)
	if err != nil {
		return nil, err
	}

	var inserted []int64
	for _, ep := range matched {
		payload := CMAWebhookOutboxPayload{
			EventJSON:  contracts.RawJSON(envelopeBytes),
			EventID:    wheID,
			EventType:  eventType,
			GroupID:    groupID,
			EndpointID: ep.id,
			URL:        ep.url,
		}
		pBytes, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		idemKey := wheID + ":" + ep.id
		res, err := q.ExecContext(ctx,
			`INSERT INTO outbox (topic, target_key, idempotency_key, payload_json, status, attempts, next_retry_at, locked_by, locked_until, created_at)
			 VALUES (?, ?, ?, ?, 0, 0, ?, '', 0, ?)`,
			contracts.OutboxTopicCMAWebhook, ep.id, idemKey, string(pBytes), nowMs, nowMs,
		)
		if err != nil {
			return nil, err
		}
		if id, err := res.LastInsertId(); err == nil && id > 0 {
			inserted = append(inserted, id)
		}
	}
	return inserted, nil
}

// EnqueueWorkspaceEventTx is a convenience wrapper for 6 workspace resources + environment_build events.
func (s *OutboxStore) EnqueueWorkspaceEventTx(ctx context.Context, q queryRunner, groupID, eventType, resourceType, resourceID string, extra map[string]any, nowMs int64) ([]int64, error) {
	if s == nil {
		return nil, nil
	}
	data := map[string]any{
		"type": resourceType,
		"id":   resourceID,
	}
	for k, v := range extra {
		data[k] = v
	}
	return s.EnqueueWebhookEventsTx(ctx, q, groupID, eventType, data, nowMs)
}

// EnqueueWorkspaceEventInTx enqueues a workspace event inside an existing SQL transaction.
func (s *OutboxStore) EnqueueWorkspaceEventInTx(ctx context.Context, tx *sql.Tx, groupID, eventType, resourceType, resourceID string, extra map[string]any, nowMs int64) ([]int64, error) {
	return s.EnqueueWorkspaceEventTx(ctx, tx, groupID, eventType, resourceType, resourceID, extra, nowMs)
}

// EnqueueUsageReportTx inserts a topic="usage.report" outbox row when usage exporters are enabled.
// Inserts ZERO rows when usage exporters are disabled.
func (s *OutboxStore) EnqueueUsageReportTx(ctx context.Context, q queryRunner, payload UsageOutboxPayload, nowMs int64) (int64, error) {
	if !s.UsageExportersEnabled() {
		return 0, nil
	}
	payload.GroupID = normGroup(payload.GroupID)
	pBytes, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	res, err := q.ExecContext(ctx,
		`INSERT IGNORE INTO outbox
		 (topic, target_key, idempotency_key, payload_json, status, attempts, next_retry_at, locked_by, locked_until, created_at)
		 VALUES (?, ?, ?, ?, 0, 0, ?, '', 0, ?)`,
		contracts.OutboxTopicUsageReport, payload.GroupID, payload.IdempotencyKey, string(pBytes), nowMs, nowMs,
	)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	return id, nil
}

func (s *OutboxStore) claimRowsTx(ctx context.Context, query string, args []any, workerID string, leaseUntil int64) ([]OutboxRow, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var claimed []OutboxRow
	for rows.Next() {
		var r OutboxRow
		var bodyStr string
		if err := rows.Scan(&r.ID, &r.Topic, &r.TargetKey, &r.IdempotencyKey, &bodyStr, &r.Attempts, &r.CreatedAt); err != nil {
			rows.Close()
			return nil, err
		}
		r.PayloadJSON = contracts.RawJSON(bodyStr)
		claimed = append(claimed, r)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	if len(claimed) == 0 {
		return nil, nil
	}
	ph := make([]string, len(claimed))
	updArgs := make([]any, 0, 2+len(claimed))
	updArgs = append(updArgs, workerID, leaseUntil)
	for i, c := range claimed {
		ph[i] = "?"
		updArgs = append(updArgs, c.ID)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE outbox SET locked_by = ?, locked_until = ? WHERE id IN (`+strings.Join(ph, ",")+`)`,
		updArgs...,
	); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return claimed, nil
}

// ClaimDue claims up to limit due active rows for topic using FOR UPDATE SKIP LOCKED.
func (s *OutboxStore) ClaimDue(ctx context.Context, topic, workerID string, limit int, leaseMs int64) ([]OutboxRow, error) {
	if limit <= 0 {
		limit = 32
	}
	nowMs, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	q := `SELECT id, topic, target_key, idempotency_key, payload_json, attempts, created_at
	      FROM outbox
	      WHERE topic = ? AND status = 0 AND next_retry_at <= ? AND locked_until <= ?
	      ORDER BY id ASC
	      LIMIT ?
	      FOR UPDATE SKIP LOCKED`
	return s.claimRowsTx(ctx, q, []any{topic, nowMs, nowMs, limit}, workerID, nowMs+leaseMs)
}

// ClaimByIDs claims specific active unlocked outbox IDs for immediate post-commit delivery.
func (s *OutboxStore) ClaimByIDs(ctx context.Context, ids []int64, workerID string, leaseMs int64) ([]OutboxRow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	nowMs, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	ph := make([]string, len(ids))
	args := make([]any, 0, len(ids)+1)
	for i, id := range ids {
		ph[i] = "?"
		args = append(args, id)
	}
	args = append(args, nowMs)
	q := `SELECT id, topic, target_key, idempotency_key, payload_json, attempts, created_at
	      FROM outbox
	      WHERE id IN (` + strings.Join(ph, ",") + `) AND status = 0 AND locked_until <= ?
	      FOR UPDATE SKIP LOCKED`
	return s.claimRowsTx(ctx, q, args, workerID, nowMs+leaseMs)
}

// DeleteByID deletes an acknowledged or exhausted cma.webhook outbox row by primary key.
func (s *OutboxStore) DeleteByID(ctx context.Context, id int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM outbox WHERE id = ?`, id)
	return err
}

// CountPendingByTopic returns the current count of pending (status=0) outbox rows for topic.
func (s *OutboxStore) CountPendingByTopic(ctx context.Context, topic string) (int64, error) {
	if s == nil || s.db == nil {
		return 0, nil
	}
	var cnt int64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM outbox WHERE topic = ? AND status = 0`, topic).Scan(&cnt)
	return cnt, err
}

// RescheduleOrFinalize advances attempts; for cma.webhook deletes on reaching maxAttempts,
// and for usage.report transitions to status=2 (DLQ) on reaching maxAttempts.
func (s *OutboxStore) RescheduleOrFinalize(ctx context.Context, id int64, topic string, nextAttempt int, nextRetryAtMs int64, maxAttempts int) (string, error) {
	if maxAttempts > 0 && nextAttempt >= maxAttempts {
		if topic == contracts.OutboxTopicCMAWebhook {
			if err := s.DeleteByID(ctx, id); err != nil {
				return "", err
			}
			return "deleted", nil
		}
		if _, err := s.db.ExecContext(ctx,
			`UPDATE outbox SET status = 2, attempts = ?, locked_by = '', locked_until = 0 WHERE id = ?`,
			nextAttempt, id,
		); err != nil {
			return "", err
		}
		return "dlq", nil
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE outbox SET attempts = ?, next_retry_at = ?, locked_by = '', locked_until = 0 WHERE id = ? AND status = 0`,
		nextAttempt, nextRetryAtMs, id,
	); err != nil {
		return "", err
	}
	return "rescheduled", nil
}

// ListDeliveries lists in-flight or DLQ outbox rows strictly filtered by groupID.
func (s *OutboxStore) ListDeliveries(ctx context.Context, groupID, topic string, limit int) ([]WebhookDeliverySummary, error) {
	groupID = normGroup(groupID)
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	q := `SELECT topic, idempotency_key, payload_json, status, attempts, next_retry_at, created_at
	      FROM outbox
	      WHERE JSON_UNQUOTE(JSON_EXTRACT(payload_json, '$.group_id')) = ?`
	args := []any{groupID}
	if topic != "" {
		q += ` AND topic = ?`
		args = append(args, topic)
	}
	q += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []WebhookDeliverySummary
	for rows.Next() {
		var rowTopic, idem, bodyStr string
		var stInt, attempts int
		var nextRetry, createdAt int64
		if err := rows.Scan(&rowTopic, &idem, &bodyStr, &stInt, &attempts, &nextRetry, &createdAt); err != nil {
			return nil, err
		}
		stLabel := "pending"
		if stInt == 2 {
			stLabel = "dlq"
		}
		item := WebhookDeliverySummary{
			ID:          idem,
			Topic:       rowTopic,
			Status:      stLabel,
			Attempts:    attempts,
			NextRetryAt: nextRetry,
			CreatedAt:   createdAt,
		}
		if rowTopic == contracts.OutboxTopicCMAWebhook {
			var p CMAWebhookOutboxPayload
			if json.Unmarshal([]byte(bodyStr), &p) == nil {
				if p.EventID != "" {
					item.ID = p.EventID
				}
				item.EventType = p.EventType
				item.EndpointID = p.EndpointID
				item.URL = p.URL
			}
		} else {
			item.EventType = rowTopic
		}
		out = append(out, item)
	}
	if out == nil {
		out = []WebhookDeliverySummary{}
	}
	return out, rows.Err()
}
func enqueueAndCollectOutboxTx(ctx context.Context, q queryRunner, outbox *OutboxStore, outIDs *[]int64, groupID, eventType, resourceType, resourceID string, extra map[string]any, nowMs int64) error {
	if outbox == nil {
		return nil
	}
	ids, err := outbox.EnqueueWorkspaceEventTx(ctx, q, groupID, eventType, resourceType, resourceID, extra, nowMs)
	if err != nil {
		return err
	}
	if len(ids) > 0 && outIDs != nil {
		*outIDs = append(*outIDs, ids...)
	}
	return nil
}

func enqueueUsageSegmentOutboxTx(ctx context.Context, q queryRunner, outbox *OutboxStore, outIDs *[]int64, sessionID, segmentID, groupID, specTier string, startedAt, endAt, activeMs, nowMs int64) error {
	if !outbox.UsageExportersEnabled() || segmentID == "" {
		return nil
	}
	var agentID, envID string
	_ = q.QueryRowContext(ctx,
		`SELECT agent_id, environment_id FROM session_metadata WHERE session_id = ?`,
		sessionID,
	).Scan(&agentID, &envID)
	payload := UsageOutboxPayload{
		IdempotencyKey: sessionID + ":" + segmentID,
		TransactionID:  "txn_" + segmentID,
		GroupID:        normGroup(groupID),
		Usage: UsageOutboxSegment{
			SessionID:     sessionID,
			AgentID:       agentID,
			EnvironmentID: envID,
			SpecTier:      specTier,
			ActiveMs:      activeMs,
			PeriodStartMs: startedAt,
			PeriodEndMs:   endAt,
			Seq:           endAt,
		},
	}
	id, err := outbox.EnqueueUsageReportTx(ctx, q, payload, nowMs)
	if err != nil {
		return err
	}
	if id > 0 && outIDs != nil {
		*outIDs = append(*outIDs, id)
	}
	return nil
}

// enqueueOpenSegmentsUsageReportTx captures currently open runtime_segments before an atomic close UPDATE
// in the same tx so usage.report outbox rows are guaranteed to reflect exact closed bounds.
func enqueueOpenSegmentsUsageReportTx(ctx context.Context, q queryRunner, outbox *OutboxStore, outIDs *[]int64, sessionID string, useLastHeartbeat bool, nowMs int64) error {
	if !outbox.UsageExportersEnabled() {
		return nil
	}
	rows, err := q.QueryContext(ctx,
		`SELECT segment_id, group_id, spec_tier, started_at, last_heartbeat_at
		 FROM runtime_segments
		 WHERE session_id = ? AND ended_at IS NULL`,
		sessionID,
	)
	if err != nil {
		return err
	}
	type segRow struct {
		id, groupID, tier string
		started, lastHB   int64
	}
	var list []segRow
	for rows.Next() {
		var r segRow
		if serr := rows.Scan(&r.id, &r.groupID, &r.tier, &r.started, &r.lastHB); serr != nil {
			rows.Close()
			return serr
		}
		list = append(list, r)
	}
	if rerr := rows.Err(); rerr != nil {
		rows.Close()
		return rerr
	}
	rows.Close()
	for _, r := range list {
		endAt := nowMs
		if useLastHeartbeat {
			endAt = r.lastHB
		}
		if endAt < r.started {
			endAt = r.started
		}
		active := endAt - r.started
		if active < 0 {
			active = 0
		}
		if err := enqueueUsageSegmentOutboxTx(ctx, q, outbox, outIDs, sessionID, r.id, r.groupID, r.tier, r.started, endAt, active, nowMs); err != nil {
			return err
		}
	}
	return nil
}
