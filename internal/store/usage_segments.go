package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

const DefaultMaxSegmentWindowMs int64 = 12 * 60 * 60 * 1000

// RuntimeSegment represents a persisted billing segment row in runtime_segments.
type RuntimeSegment struct {
	SegmentID           string  `json:"id"`
	Type                string  `json:"type"`
	GroupID             string  `json:"group_id"`
	SessionID           string  `json:"session_id"`
	SpecTier            string  `json:"spec_tier"`
	StartedAt           string  `json:"started_at"`
	EndedAt             *string `json:"ended_at"`
	LastHeartbeatAt     string  `json:"last_heartbeat_at"`
	ActiveMs            int64   `json:"active_ms"`
	CloseReason         string  `json:"close_reason"`
	InputTokens         int64   `json:"input_tokens"`
	OutputTokens        int64   `json:"output_tokens"`
	CacheReadTokens     int64   `json:"cache_read_tokens"`
	CacheCreationTokens int64   `json:"cache_creation_tokens"`

	StartedAtMs       int64  `json:"-"`
	EndedAtMs         *int64 `json:"-"`
	LastHeartbeatAtMs int64  `json:"-"`
}

// ListSegmentsResult is returned by GET /v1/usage/segments.
type ListSegmentsResult struct {
	Data          []RuntimeSegment `json:"data"`
	HasMore       bool             `json:"has_more"`
	NextPage      *string          `json:"next_page"`
	TotalActiveMs int64            `json:"total_active_ms"`
}

// BudgetLimitConfig parses session_metadata.budget_json.
type BudgetLimitConfig struct {
	Type        string `json:"type"`
	MaxListCost *struct {
		Amount   any    `json:"amount"`
		Currency string `json:"currency"`
	} `json:"max_list_cost,omitempty"`
	MaxActiveSeconds *float64 `json:"max_active_seconds,omitempty"`
	MaxTokens        *int64   `json:"max_tokens,omitempty"`
}

// BudgetEvaluation describes whether a session has exceeded its configured spend/runtime budget.
type BudgetEvaluation struct {
	HasBudget    bool
	Exceeded     bool
	Reason       string
	WebhookArmed bool
	BudgetJSON   contracts.RawJSON
	// Model is the session's model, and ConsumedListCostUSD what the session has used, each
	// model's tokens at that model's price: nil when the session's model has none.
	// UnpricedModels are the models without a price whose tokens were counted at the
	// session's model's price.
	Model                 string
	ConsumedListCostUSD   *float64
	UnpricedModels        []string
	ConsumedActiveSeconds float64
	ConsumedTokens        int64
	Usage                 SessionUsageSnapshot
}

type UsageSegmentStore struct {
	db          *sql.DB
	outbox      *OutboxStore
	clock       func() int64
	maxWindowMs int64
}

func NewUsageSegmentStore(db *sql.DB) *UsageSegmentStore {
	return &UsageSegmentStore{
		db:          db,
		maxWindowMs: DefaultMaxSegmentWindowMs,
	}
}

func (s *UsageSegmentStore) SetClock(fn func() int64) { s.clock = fn }

func (s *UsageSegmentStore) SetOutbox(o *OutboxStore) { s.outbox = o }

func (s *UsageSegmentStore) SetMaxWindowMs(ms int64) {
	if ms > 0 {
		s.maxWindowMs = ms
	}
}

func (s *UsageSegmentStore) nowMs(ctx context.Context) (int64, error) {
	if s.clock != nil {
		return s.clock(), nil
	}
	return queryDBNowMs(ctx, s.db)
}

func parseBudgetAmountFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x) && !math.IsInf(x, 0)
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
	default:
		return 0, false
	}
}

// OpenOrRolloverSegment opens an active segment or rolls over an open segment if stale (lease_timeout) or >= MaxWindowMs (window_12h).
func (s *UsageSegmentStore) OpenOrRolloverSegment(ctx context.Context, groupID, sessionID, specTier string, staleTakeover bool, nowMs int64) (string, error) {
	return s.openOrHeartbeatSegment(ctx, groupID, sessionID, specTier, staleTakeover, true, nowMs)
}

// HeartbeatSegment advances last_heartbeat_at on an existing open segment and rolls over at the 12h boundary (never resurrects a closed segment).
func (s *UsageSegmentStore) HeartbeatSegment(ctx context.Context, groupID, sessionID, specTier string, nowMs int64) (string, error) {
	return s.openOrHeartbeatSegment(ctx, groupID, sessionID, specTier, false, false, nowMs)
}

func (s *UsageSegmentStore) openOrHeartbeatSegment(ctx context.Context, groupID, sessionID, specTier string, staleTakeover, createIfMissing bool, nowMs int64) (string, error) {
	if s == nil {
		return "", nil
	}
	groupID = normGroup(groupID)
	if specTier == "" {
		specTier = "standard"
	}
	if nowMs <= 0 {
		var err error
		nowMs, err = s.nowMs(ctx)
		if err != nil {
			return "", err
		}
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	var outboxIDs []int64
	segID, err := s.openOrRolloverTx(ctx, tx, &outboxIDs, groupID, sessionID, specTier, staleTakeover, createIfMissing, nowMs)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	if s.outbox != nil && len(outboxIDs) > 0 {
		s.outbox.Notify(outboxIDs...)
	}
	return segID, nil
}

func (s *UsageSegmentStore) openOrRolloverTx(ctx context.Context, tx *sql.Tx, outboxIDs *[]int64, groupID, sessionID, specTier string, staleTakeover, createIfMissing bool, nowMs int64) (string, error) {
	var archAt, delAt sql.NullInt64
	metaErr := tx.QueryRowContext(ctx,
		`SELECT archived_at, deleted_at FROM session_metadata WHERE session_id = ? FOR UPDATE`,
		sessionID,
	).Scan(&archAt, &delAt)
	if metaErr == nil {
		if archAt.Valid || delAt.Valid {
			return "", nil
		}
	} else if !errors.Is(metaErr, sql.ErrNoRows) {
		return "", metaErr
	}

	var openID string
	var startedAt, lastHB int64
	err := tx.QueryRowContext(ctx,
		`SELECT segment_id, started_at, last_heartbeat_at
		 FROM runtime_segments
		 WHERE session_id = ? AND ended_at IS NULL
		 ORDER BY started_at DESC
		 LIMIT 1
		 FOR UPDATE`,
		sessionID,
	).Scan(&openID, &startedAt, &lastHB)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	nextStart := nowMs
	if err == nil {
		if staleTakeover {
			endAt := lastHB
			if endAt < startedAt {
				endAt = startedAt
			}
			active := endAt - startedAt
			if _, err := tx.ExecContext(ctx,
				`UPDATE runtime_segments SET ended_at = ?, active_ms = ?, close_reason = 'lease_timeout', updated_at = ?
				 WHERE segment_id = ? AND ended_at IS NULL`,
				endAt, active, nowMs, openID,
			); err != nil {
				return "", err
			}
			if err := enqueueUsageSegmentOutboxTx(ctx, tx, s.outbox, outboxIDs, sessionID, openID, groupID, specTier, startedAt, endAt, active, nowMs); err != nil {
				return "", err
			}
		} else if s.maxWindowMs > 0 && nowMs-startedAt >= s.maxWindowMs {
			closeAt := startedAt + s.maxWindowMs
			if closeAt > nowMs {
				closeAt = nowMs
			}
			active := closeAt - startedAt
			if active < 0 {
				active = 0
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE runtime_segments SET ended_at = ?, active_ms = ?, close_reason = 'window_12h', updated_at = ?
				 WHERE segment_id = ? AND ended_at IS NULL`,
				closeAt, active, nowMs, openID,
			); err != nil {
				return "", err
			}
			if err := enqueueUsageSegmentOutboxTx(ctx, tx, s.outbox, outboxIDs, sessionID, openID, groupID, specTier, startedAt, closeAt, active, nowMs); err != nil {
				return "", err
			}
			nextStart = closeAt
		} else {
			hb := lastHB
			if nowMs > hb {
				hb = nowMs
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE runtime_segments SET last_heartbeat_at = ?, updated_at = ?
				 WHERE segment_id = ? AND ended_at IS NULL`,
				hb, nowMs, openID,
			); err != nil {
				return "", err
			}
			return openID, nil
		}
	}

	if errors.Is(err, sql.ErrNoRows) && !createIfMissing {
		return "", nil
	}
	newID := newRandomID("seg")
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO runtime_segments
		 (segment_id, group_id, session_id, spec_tier, started_at, ended_at, last_heartbeat_at, active_ms, close_reason,
		  input_tokens, output_tokens, cache_read_tokens, cache_creation_tokens, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, NULL, ?, 0, '', 0, 0, 0, 0, ?, ?)`,
		newID, groupID, sessionID, specTier, nextStart, nowMs, nowMs, nowMs,
	); err != nil {
		return "", err
	}
	return newID, nil
}

// CloseOpenSegment closes any currently open segment for sessionID.
// When closeReason == "lease_timeout", ended_at is truncated to last_heartbeat_at (never charging crash windows).
func (s *UsageSegmentStore) CloseOpenSegment(ctx context.Context, sessionID, closeReason string, nowMs int64) (int64, error) {
	if s == nil {
		return 0, nil
	}
	if closeReason == "" {
		closeReason = "session_idle"
	}
	if nowMs <= 0 {
		var err error
		nowMs, err = s.nowMs(ctx)
		if err != nil {
			return 0, err
		}
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var segID, segGroupID, segTier string
	var startedAt, lastHB int64
	err = tx.QueryRowContext(ctx,
		`SELECT segment_id, group_id, spec_tier, started_at, last_heartbeat_at
		 FROM runtime_segments
		 WHERE session_id = ? AND ended_at IS NULL
		 ORDER BY started_at DESC
		 LIMIT 1
		 FOR UPDATE`,
		sessionID,
	).Scan(&segID, &segGroupID, &segTier, &startedAt, &lastHB)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}

	endAt := nowMs
	if closeReason == "lease_timeout" {
		endAt = lastHB
	}
	if endAt < startedAt {
		endAt = startedAt
	}
	active := endAt - startedAt
	if _, err := tx.ExecContext(ctx,
		`UPDATE runtime_segments SET ended_at = ?, active_ms = ?, close_reason = ?, updated_at = ?
		 WHERE segment_id = ? AND ended_at IS NULL`,
		endAt, active, closeReason, nowMs, segID,
	); err != nil {
		return 0, err
	}
	var outboxIDs []int64
	if err := enqueueUsageSegmentOutboxTx(ctx, tx, s.outbox, &outboxIDs, sessionID, segID, segGroupID, segTier, startedAt, endAt, active, nowMs); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if s.outbox != nil && len(outboxIDs) > 0 {
		s.outbox.Notify(outboxIDs...)
	}
	return active, nil
}

// SyncSegmentTokens allocates incremental session usage deltas onto the currently open segment (or latest segment).
func (s *UsageSegmentStore) SyncSegmentTokens(ctx context.Context, sessionID string, total SessionUsageSnapshot) error {
	if s == nil {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var segID string
	err = tx.QueryRowContext(ctx,
		`SELECT segment_id FROM runtime_segments WHERE session_id = ? ORDER BY (ended_at IS NULL) DESC, started_at DESC LIMIT 1 FOR UPDATE`,
		sessionID,
	).Scan(&segID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	var prevIn, prevOut, prevCR, prevCC int64
	if err := tx.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(input_tokens), 0), COALESCE(SUM(output_tokens), 0),
		        COALESCE(SUM(cache_read_tokens), 0), COALESCE(SUM(cache_creation_tokens), 0)
		 FROM runtime_segments WHERE session_id = ? AND segment_id != ?`,
		sessionID, segID,
	).Scan(&prevIn, &prevOut, &prevCR, &prevCC); err != nil {
		return err
	}
	clamp := func(a, b int64) int64 {
		if a > b {
			return a - b
		}
		return 0
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE runtime_segments
		 SET input_tokens = GREATEST(input_tokens, ?),
		     output_tokens = GREATEST(output_tokens, ?),
		     cache_read_tokens = GREATEST(cache_read_tokens, ?),
		     cache_creation_tokens = GREATEST(cache_creation_tokens, ?)
		 WHERE segment_id = ?`,
		clamp(total.InputTokens, prevIn),
		clamp(total.OutputTokens, prevOut),
		clamp(total.CacheReadInputTokens, prevCR),
		clamp(total.CacheCreationInputTokens, prevCC),
		segID,
	); err != nil {
		return err
	}
	return tx.Commit()
}

// SessionActiveMs sums all closed segment active_ms plus any currently open segment's in-flight duration.
func sessionActiveMsQuery(ctx context.Context, q queryRunner, sessionID string, nowMs int64) (int64, error) {
	if nowMs <= 0 {
		var err error
		nowMs, err = queryDBNowMs(ctx, q)
		if err != nil {
			return 0, err
		}
	}
	var total int64
	err := q.QueryRowContext(ctx,
		`SELECT COALESCE(SUM(CASE WHEN ended_at IS NOT NULL THEN active_ms ELSE GREATEST(0, ? - started_at) END), 0)
		 FROM runtime_segments WHERE session_id = ?`,
		nowMs, sessionID,
	).Scan(&total)
	return total, err
}

func (s *UsageSegmentStore) SessionActiveMs(ctx context.Context, sessionID string, nowMs int64) (int64, error) {
	if s == nil {
		return 0, nil
	}
	return sessionActiveMsQuery(ctx, s.db, sessionID, nowMs)
}

// ListSegments returns cursor-paginated segments scoped to groupID with optional session_id and [fromMs, toMs] bounds.
func (s *UsageSegmentStore) ListSegments(ctx context.Context, groupID, sessionID string, fromMs, toMs *int64, limit int, cursor string) (*ListSegmentsResult, error) {
	groupID = normGroup(groupID)
	if limit <= 0 {
		limit = 50
	} else if limit > 200 {
		limit = 200
	}
	where := `WHERE group_id = ?`
	args := []any{groupID}
	if sid := strings.TrimSpace(sessionID); sid != "" {
		where += ` AND session_id = ?`
		args = append(args, sid)
	}
	if fromMs != nil {
		where += ` AND started_at >= ?`
		args = append(args, *fromMs)
	}
	if toMs != nil {
		where += ` AND started_at <= ?`
		args = append(args, *toMs)
	}

	nowMs, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	var totalActive int64
	sumQ := `SELECT COALESCE(SUM(CASE WHEN ended_at IS NOT NULL THEN active_ms ELSE GREATEST(0, ? - started_at) END), 0) FROM runtime_segments ` + where
	sumArgs := append([]any{nowMs}, args...)
	if err := s.db.QueryRowContext(ctx, sumQ, sumArgs...).Scan(&totalActive); err != nil {
		return nil, err
	}

	pageWhere := where
	pageArgs := append([]any{}, args...)
	if cursor != "" {
		raw, decErr := base64.RawURLEncoding.DecodeString(cursor)
		parts := strings.SplitN(string(raw), "|", 2)
		if decErr != nil || len(parts) != 2 {
			return nil, &InvalidCursorError{Message: fmt.Sprintf("invalid cursor: %q", cursor)}
		}
		cStarted, pErr := strconv.ParseInt(parts[0], 10, 64)
		if pErr != nil {
			return nil, &InvalidCursorError{Message: fmt.Sprintf("invalid cursor: %q", cursor)}
		}
		pageWhere += ` AND (started_at < ? OR (started_at = ? AND segment_id < ?))`
		pageArgs = append(pageArgs, cStarted, cStarted, parts[1])
	}

	q := `SELECT segment_id, group_id, session_id, spec_tier, started_at, ended_at, last_heartbeat_at, active_ms, close_reason,
	             input_tokens, output_tokens, cache_read_tokens, cache_creation_tokens
	      FROM runtime_segments ` + pageWhere + `
	      ORDER BY started_at DESC, segment_id DESC
	      LIMIT ?`
	pageArgs = append(pageArgs, limit+1)

	rows, err := s.db.QueryContext(ctx, q, pageArgs...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := make([]RuntimeSegment, 0, limit)
	for rows.Next() {
		var seg RuntimeSegment
		var ended sql.NullInt64
		if err := rows.Scan(
			&seg.SegmentID, &seg.GroupID, &seg.SessionID, &seg.SpecTier,
			&seg.StartedAtMs, &ended, &seg.LastHeartbeatAtMs, &seg.ActiveMs, &seg.CloseReason,
			&seg.InputTokens, &seg.OutputTokens, &seg.CacheReadTokens, &seg.CacheCreationTokens,
		); err != nil {
			return nil, err
		}
		seg.Type = "runtime_segment"
		seg.StartedAt = formatRFC3339Ms(seg.StartedAtMs)
		seg.LastHeartbeatAt = formatRFC3339Ms(seg.LastHeartbeatAtMs)
		if ended.Valid {
			v := ended.Int64
			seg.EndedAtMs = &v
			s := formatRFC3339Ms(v)
			seg.EndedAt = &s
		}
		list = append(list, seg)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	hasMore := len(list) > limit
	var nextPage *string
	if hasMore {
		list = list[:limit]
		last := list[len(list)-1]
		tok := base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d|%s", last.StartedAtMs, last.SegmentID)))
		nextPage = &tok
	}
	return &ListSegmentsResult{
		Data:          list,
		HasMore:       hasMore,
		NextPage:      nextPage,
		TotalActiveMs: totalActive,
	}, nil
}

// DisarmBudgetWebhook atomically flips budget_webhook_armed 1 -> 0, returning true only if it was previously armed.
func (s *UsageSegmentStore) DisarmBudgetWebhook(ctx context.Context, sessionID string) (bool, error) {
	res, err := s.db.ExecContext(ctx,
		`UPDATE session_metadata SET budget_webhook_armed = 0 WHERE session_id = ? AND budget_webhook_armed = 1`,
		sessionID,
	)
	if err != nil {
		return false, err
	}
	aff, err := res.RowsAffected()
	return aff > 0, err
}

// DisarmAndEmitBudgetWebhook atomically disarms budget_webhook_armed when the main thread
// will not settle via AdvanceHead (e.g., child thread hit budget after main was already idle),
// emitting a single session.budget_reached webhook.
func (s *UsageSegmentStore) DisarmAndEmitBudgetWebhook(ctx context.Context, groupID, sessionID string) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx,
		`UPDATE session_metadata SET budget_webhook_armed = 0 WHERE session_id = ? AND budget_webhook_armed = 1`,
		sessionID,
	)
	if err != nil {
		return false, err
	}
	aff, err := res.RowsAffected()
	if err != nil || aff == 0 {
		return false, err
	}
	var outboxIDs []int64
	if s.outbox != nil && groupID != "" {
		now := time.Now().UnixMilli()
		ids, oerr := s.outbox.EnqueueWebhookEventsTx(ctx, tx, groupID, "session.budget_reached", map[string]any{
			"type":        "session",
			"id":          sessionID,
			"status":      "idle",
			"stop_reason": map[string]any{"type": "budget_reached"},
		}, now)
		if oerr != nil {
			return false, oerr
		}
		outboxIDs = append(outboxIDs, ids...)
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	if len(outboxIDs) > 0 && s.outbox != nil {
		s.outbox.Notify(outboxIDs...)
	}
	return true, nil
}

// EvaluateSessionBudget checks a session's cumulative tokens, active runtime, and list cost against session_metadata.budget_json.
func (s *UsageSegmentStore) EvaluateSessionBudget(ctx context.Context, sessions *SessionMetadataStore, groupID, sessionID string, nowMs int64) (*BudgetEvaluation, error) {
	sess, err := sessions.GetSession(ctx, groupID, sessionID)
	if err != nil {
		return nil, err
	}
	if nowMs <= 0 {
		nowMs, err = s.nowMs(ctx)
		if err != nil {
			return nil, err
		}
	}
	var armedInt int
	_ = s.db.QueryRowContext(ctx,
		`SELECT budget_webhook_armed FROM session_metadata WHERE session_id = ? AND deleted_at IS NULL`,
		sessionID,
	).Scan(&armedInt)

	usage, err := sessions.AggregateSessionUsage(ctx, sessionID)
	if err != nil {
		usage = sess.Usage
	}
	var activeMs int64
	if s != nil {
		activeMs, _ = s.SessionActiveMs(ctx, sessionID, nowMs)
	}
	model, _ := sessions.sessionModel(ctx, sessions.db, sess.GroupID, sess.ModelAlias, sess.AgentID, sess.AgentVersion)
	usage, usd, unpriced := sessions.priceUsage(ctx, sessions.db, sess.GroupID, model, usage)
	return evaluateBudgetFromInputs(sess.BudgetJSON, armedInt != 0, model, usd, unpriced, usage, activeMs)
}

// sessionModel gives the model a session runs with, its own or its agent's, and its agent.
func (s *SessionMetadataStore) sessionModel(ctx context.Context, q queryRunner, groupID, modelAlias, agentID string, agentVersion int64) (string, []byte) {
	var rawAgent string
	_ = q.QueryRowContext(ctx,
		`SELECT body FROM agents WHERE group_id = ? AND agent_id = ? AND version = ?`,
		groupID, agentID, agentVersion,
	).Scan(&rawAgent)
	if modelAlias == "" {
		modelAlias = agentModelID([]byte(rawAgent))
	}
	return modelAlias, []byte(rawAgent)
}

// priceUsage splits usage by the model that served it and prices each part at that model's
// cost. Tokens whose span names no model (written before spans named one, or an outcome
// grader's) are the session's model's. A model without a price, such as one whose price was
// removed after it served, has its tokens counted at the session's model's price and is
// named in unpriced. The cost is nil only when the session's model has no price.
func (s *SessionMetadataStore) priceUsage(ctx context.Context, q queryRunner, groupID, model string, usage SessionUsageSnapshot) (SessionUsageSnapshot, *float64, []string) {
	rest := usage.TokenUsage
	for _, t := range usage.ByModel {
		rest.sub(t)
	}
	priced := usage
	priced.ByModel = nil
	priced.addModel(model, rest)
	for alias, t := range usage.ByModel {
		priced.addModel(alias, t)
	}
	aliases := []string{model}
	for alias := range priced.ByModel {
		if alias != model {
			aliases = append(aliases, alias)
		}
	}
	sort.Strings(aliases[1:])
	base, _ := s.models.costOf(ctx, q, groupID, model)
	if base == nil {
		return priced, nil, nil
	}
	var usd float64
	var unpriced []string
	for _, alias := range aliases {
		cost, _ := s.models.costOf(ctx, q, groupID, alias)
		if cost == nil {
			cost, unpriced = base, append(unpriced, alias)
		}
		t := priced.ByModel[alias]
		usd += cost.USD(t.InputTokens, t.OutputTokens, t.CacheReadInputTokens, t.CacheCreationInputTokens)
	}
	return priced, &usd, unpriced
}

// unpricedModel names a model a session can run on that has no price: its model, its agent's
// fallback model, or the model or fallback model of an agent its agent can call. Of these,
// only the session's own model must be connected.
func (s *SessionMetadataStore) unpricedModel(ctx context.Context, q queryRunner, groupID, model string, agentRaw []byte) string {
	if cost, _ := s.models.costOf(ctx, q, groupID, model); cost == nil {
		return model
	}
	reachable := []string{agentFallbackModelID(agentRaw)}
	refs, _, _ := extractPredefinedRefsFromRaw(contracts.RawJSON(agentRaw))
	for _, ref := range refs {
		var called contracts.AgentRef
		switch r := ref.(type) {
		case string:
			called.ID = r
		case map[string]any:
			called.ID, _ = r["id"].(string)
			if v, ok := safePositiveInt(r["version"]); ok {
				called.Version = &v
			}
		}
		if called.ID == "" || s.agents == nil {
			continue
		}
		if raw, err := s.agents.GetAgent(ctx, groupID, called); err == nil && len(raw) > 0 {
			reachable = append(reachable, agentModelID(raw), agentFallbackModelID(raw))
		}
	}
	for _, alias := range reachable {
		if alias == "" || alias == model {
			continue
		}
		if cost, found := s.models.costOf(ctx, q, groupID, alias); found && cost == nil {
			return alias
		}
	}
	return ""
}

func agentModelID(rawAgent []byte) string {
	var am struct {
		Model struct {
			ID string `json:"id"`
		} `json:"model"`
	}
	_ = json.Unmarshal(rawAgent, &am)
	return am.Model.ID
}

func agentFallbackModelID(rawAgent []byte) string {
	var am struct {
		FallbackModel *struct {
			ID string `json:"id"`
		} `json:"fallback_model"`
	}
	if json.Unmarshal(rawAgent, &am) != nil || am.FallbackModel == nil {
		return ""
	}
	return am.FallbackModel.ID
}

// noPrice refuses a cost budget on a model whose cost nobody has stated.
func noPrice(model string) error {
	return &InvalidInputError{Message: fmt.Sprintf("budget.max_list_cost needs a price, and the model %q has none. Its administrator can set one in the model config.", model)}
}

// ListCost is what a session has used across its threads, split by the model that served it;
// what that cost at each model's price, nil when the session's model has none; and the models
// without a price whose tokens were counted at the session's model's price.
func (s *SessionMetadataStore) ListCost(ctx context.Context, rec *SessionMetadataRecord) (SessionUsageSnapshot, *float64, []string) {
	usage, err := aggregateSessionUsageWithQueryer(ctx, s.db, rec.SessionID, false)
	if err != nil {
		usage = rec.Usage
	}
	model, _ := s.sessionModel(ctx, s.db, rec.GroupID, rec.ModelAlias, rec.AgentID, rec.AgentVersion)
	return s.priceUsage(ctx, s.db, rec.GroupID, model, usage)
}

func evaluateSessionBudgetTx(
	ctx context.Context,
	tx *sql.Tx,
	sessions *SessionMetadataStore,
	groupID, sessionID, modelAlias, agentID string,
	agentVersion int64,
	budgetJSON contracts.RawJSON,
	webhookArmed bool,
	nowMs int64,
) (*BudgetEvaluation, error) {
	usage, err := aggregateSessionUsageWithQueryer(ctx, tx, sessionID, false)
	if err != nil {
		return nil, err
	}
	activeMs, err := sessionActiveMsQuery(ctx, tx, sessionID, nowMs)
	if err != nil {
		return nil, err
	}
	model, _ := sessions.sessionModel(ctx, tx, groupID, modelAlias, agentID, agentVersion)
	usage, usd, unpriced := sessions.priceUsage(ctx, tx, groupID, model, usage)
	return evaluateBudgetFromInputs(budgetJSON, webhookArmed, model, usd, unpriced, usage, activeMs)
}

func evaluateBudgetFromInputs(
	budgetJSON contracts.RawJSON,
	webhookArmed bool,
	model string,
	listCostUSD *float64,
	unpriced []string,
	usage SessionUsageSnapshot,
	activeMs int64,
) (*BudgetEvaluation, error) {
	activeSec := float64(activeMs) / 1000.0
	totalTokens := usage.InputTokens + usage.OutputTokens + usage.CacheCreationInputTokens + usage.CacheReadInputTokens

	ev := &BudgetEvaluation{
		WebhookArmed:          webhookArmed,
		BudgetJSON:            budgetJSON,
		Model:                 model,
		ConsumedListCostUSD:   listCostUSD,
		UnpricedModels:        unpriced,
		ConsumedActiveSeconds: activeSec,
		ConsumedTokens:        totalTokens,
		Usage:                 usage,
	}

	rawBudget := strings.TrimSpace(string(budgetJSON))
	if rawBudget == "" || rawBudget == "null" {
		return ev, nil
	}
	var cfg BudgetLimitConfig
	if err := json.Unmarshal([]byte(rawBudget), &cfg); err != nil {
		return nil, fmt.Errorf("invalid persisted budget config: %w", err)
	}
	if cfg.Type != "limit" {
		return ev, nil
	}
	ev.HasBudget = true

	// A cost limit on a model that has lost its price cannot be held; the others still are.
	if cfg.MaxListCost != nil && listCostUSD != nil {
		if amt, ok := parseBudgetAmountFloat(cfg.MaxListCost.Amount); ok && *listCostUSD >= amt {
			ev.Exceeded = true
			ev.Reason = "max_list_cost"
			return ev, nil
		}
	}
	if cfg.MaxActiveSeconds != nil && *cfg.MaxActiveSeconds > 0 && activeSec >= *cfg.MaxActiveSeconds {
		ev.Exceeded = true
		ev.Reason = "max_active_seconds"
		return ev, nil
	}
	if cfg.MaxTokens != nil && *cfg.MaxTokens > 0 && totalTokens >= *cfg.MaxTokens {
		ev.Exceeded = true
		ev.Reason = "max_tokens"
		return ev, nil
	}
	return ev, nil
}

// BudgetLimitRejectError represents SDK budget update rejections (budget_create_only, budget_not_raised).
type BudgetLimitRejectError struct {
	Reason  string
	Message string
}

func (e *BudgetLimitRejectError) Error() string { return e.Message }

var _ = time.Millisecond
