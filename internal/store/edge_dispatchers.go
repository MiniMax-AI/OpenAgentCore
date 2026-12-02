package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

// EdgeDispatcherRecord represents a registered Mode-D self_hosted VPC edge dispatcher credential.
type EdgeDispatcherRecord struct {
	ID         string            `json:"id"`
	Type       string            `json:"type"`
	GroupID    string            `json:"-"`
	Name       string            `json:"name"`
	Status     string            `json:"status"` // "active" | "revoked"
	Labels     map[string]string `json:"labels,omitempty"`
	Token      string            `json:"token,omitempty"` // returned ONCE on create
	LastSeenAt *string           `json:"last_seen_at,omitempty"`
	CreatedAt  string            `json:"created_at"`
	UpdatedAt  string            `json:"updated_at"`
	RevokedAt  *string           `json:"revoked_at,omitempty"`
}

// EdgeDispatcherPrincipal identifies the verified Mode-D tenant edge credential.
type EdgeDispatcherPrincipal struct {
	DispatcherID string
	GroupID      string
	Name         string
}

// EdgeDispatcherStore manages tenant-scoped Mode-D self_hosted edge dispatcher tokens.
type EdgeDispatcherStore struct {
	db *sql.DB
}

func NewEdgeDispatcherStore(db *sql.DB) *EdgeDispatcherStore {
	return &EdgeDispatcherStore{db: db}
}

func hashEdgeToken(raw string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(raw)))
	return hex.EncodeToString(sum[:])
}

func (s *EdgeDispatcherStore) Create(ctx context.Context, groupID, name string, labels map[string]string) (*EdgeDispatcherRecord, error) {
	if s == nil || s.db == nil {
		return nil, &InvalidInputError{Message: "edge dispatcher store not configured"}
	}
	name = strings.TrimSpace(name)
	if groupID == "" || name == "" {
		return nil, &InvalidInputError{Message: "group_id and name are required"}
	}
	var rnd [24]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	id := "edg_" + hex.EncodeToString(rnd[:8])
	rawTok := "oac_edge_" + hex.EncodeToString(rnd[8:])
	hash := hashEdgeToken(rawTok)

	if labels == nil {
		labels = map[string]string{}
	}
	labelsBytes, _ := json.Marshal(labels)
	now, err := queryDBNowMs(ctx, s.db)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO edge_dispatchers
		 (dispatcher_id, group_id, name, token_hash, status, labels_json, last_seen_at, created_at, updated_at, revoked_at)
		 VALUES (?, ?, ?, ?, 'active', ?, 0, ?, ?, NULL)`,
		id, groupID, name, hash, string(labelsBytes), now, now,
	); err != nil {
		return nil, err
	}
	return &EdgeDispatcherRecord{
		ID:        id,
		Type:      "edge_dispatcher",
		GroupID:   groupID,
		Name:      name,
		Status:    "active",
		Labels:    labels,
		Token:     rawTok,
		CreatedAt: formatRFC3339Ms(now),
		UpdatedAt: formatRFC3339Ms(now),
	}, nil
}

func scanEdgeDispatcher(row interface{ Scan(...any) error }) (*EdgeDispatcherRecord, error) {
	var rec EdgeDispatcherRecord
	var labelsStr string
	var lastSeen, created, updated int64
	var revoked sql.NullInt64
	if err := row.Scan(&rec.ID, &rec.GroupID, &rec.Name, &rec.Status, &labelsStr, &lastSeen, &created, &updated, &revoked); err != nil {
		return nil, err
	}
	rec.Type = "edge_dispatcher"
	if labelsStr != "" {
		_ = json.Unmarshal([]byte(labelsStr), &rec.Labels)
	}
	if lastSeen > 0 {
		ls := formatRFC3339Ms(lastSeen)
		rec.LastSeenAt = &ls
	}
	rec.CreatedAt = formatRFC3339Ms(created)
	rec.UpdatedAt = formatRFC3339Ms(updated)
	if revoked.Valid {
		rv := formatRFC3339Ms(revoked.Int64)
		rec.RevokedAt = &rv
	}
	return &rec, nil
}

func (s *EdgeDispatcherStore) Get(ctx context.Context, groupID, dispatcherID string) (*EdgeDispatcherRecord, error) {
	row := s.db.QueryRowContext(ctx,
		`SELECT dispatcher_id, group_id, name, status, labels_json, last_seen_at, created_at, updated_at, revoked_at
		 FROM edge_dispatchers WHERE group_id = ? AND dispatcher_id = ?`,
		groupID, dispatcherID,
	)
	rec, err := scanEdgeDispatcher(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ResourceNotFoundError{Kind: "edge_dispatcher", ID: dispatcherID}
	}
	return rec, err
}

func (s *EdgeDispatcherStore) List(ctx context.Context, groupID string) ([]*EdgeDispatcherRecord, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT dispatcher_id, group_id, name, status, labels_json, last_seen_at, created_at, updated_at, revoked_at
		 FROM edge_dispatchers WHERE group_id = ? ORDER BY created_at DESC, id DESC LIMIT 200`,
		groupID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]*EdgeDispatcherRecord, 0)
	for rows.Next() {
		rec, err := scanEdgeDispatcher(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *EdgeDispatcherStore) Revoke(ctx context.Context, groupID, dispatcherID string) (*EdgeDispatcherRecord, error) {
	now, err := queryDBNowMs(ctx, s.db)
	if err != nil {
		return nil, err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE edge_dispatchers SET status = 'revoked', revoked_at = COALESCE(revoked_at, ?), updated_at = ?
		 WHERE group_id = ? AND dispatcher_id = ?`,
		now, now, groupID, dispatcherID,
	)
	if err != nil {
		return nil, err
	}
	if aff, _ := res.RowsAffected(); aff == 0 {
		return nil, &ResourceNotFoundError{Kind: "edge_dispatcher", ID: dispatcherID}
	}
	return s.Get(ctx, groupID, dispatcherID)
}

func (s *EdgeDispatcherStore) Authenticate(ctx context.Context, rawToken string) (*EdgeDispatcherPrincipal, error) {
	if s == nil || s.db == nil {
		return nil, nil
	}
	tok := strings.TrimSpace(rawToken)
	if !strings.HasPrefix(tok, "oac_edge_") {
		return nil, nil
	}
	hash := hashEdgeToken(tok)
	var p EdgeDispatcherPrincipal
	err := s.db.QueryRowContext(ctx,
		`SELECT dispatcher_id, group_id, name
		 FROM edge_dispatchers
		 WHERE token_hash = ? AND status = 'active' AND revoked_at IS NULL`,
		hash,
	).Scan(&p.DispatcherID, &p.GroupID, &p.Name)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if now, nErr := queryDBNowMs(ctx, s.db); nErr == nil {
		_, _ = s.db.ExecContext(ctx,
			`UPDATE edge_dispatchers SET last_seen_at = ?, updated_at = ? WHERE dispatcher_id = ?`,
			now, now, p.DispatcherID,
		)
	}
	return &p, nil
}
