package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// A connect link lets whoever opens it enter the credentials an agent still needs, once.
// It is a capability: it carries no sign-in, so all it can do is write those named values
// into one vault of that one agent, it never shows a value, and it stops working when it
// has been used or after ConnectLinkTTL.
const ConnectLinkTTL = 30 * time.Minute

// AgentConnect is one connect link. Token is set only when the link is created.
type AgentConnect struct {
	ID        string
	GroupID   string
	AgentID   string
	VaultID   string
	Token     string
	ExpiresAt int64
	UsedAt    *int64
}

// Status is "pending", "used" or "expired".
func (c *AgentConnect) Status(nowMs int64) string {
	switch {
	case c.UsedAt != nil:
		return "used"
	case nowMs >= c.ExpiresAt:
		return "expired"
	}
	return "pending"
}

func connectTokenHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// CreateAgentConnect makes a link for agentID whose values go into vaultID. Only the hash
// of its token is kept.
func (s *VaultStore) CreateAgentConnect(ctx context.Context, groupID, agentID, vaultID string) (*AgentConnect, error) {
	groupID = normGroup(groupID)
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	c := &AgentConnect{
		ID: newRandomID("acon"), GroupID: groupID, AgentID: agentID, VaultID: vaultID,
		Token: base64.RawURLEncoding.EncodeToString(raw), ExpiresAt: now + ConnectLinkTTL.Milliseconds(),
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO agent_connects (connect_id, group_id, agent_id, vault_id, token_hash, expires_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		c.ID, groupID, agentID, vaultID, connectTokenHash(c.Token), c.ExpiresAt, now,
	); err != nil {
		return nil, err
	}
	// Old links are of no use to anyone.
	_, _ = s.db.ExecContext(ctx, `DELETE FROM agent_connects WHERE expires_at < ?`, now-7*24*time.Hour.Milliseconds())
	s.recordAudit(ctx, groupID, vaultID, "", "connect_link", "ok", "created "+c.ID+" for agent "+agentID)
	return c, nil
}

func scanAgentConnect(row *sql.Row) (*AgentConnect, error) {
	var c AgentConnect
	var used sql.NullInt64
	err := row.Scan(&c.ID, &c.GroupID, &c.AgentID, &c.VaultID, &c.ExpiresAt, &used)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ResourceNotFoundError{Kind: "connect link", ID: ""}
	}
	if err != nil {
		return nil, err
	}
	if used.Valid {
		c.UsedAt = &used.Int64
	}
	return &c, nil
}

const agentConnectCols = `connect_id, group_id, agent_id, vault_id, expires_at, used_at`

// GetAgentConnect returns a link of an agent by its ID, for whoever created it to see
// whether it has been used.
func (s *VaultStore) GetAgentConnect(ctx context.Context, groupID, agentID, connectID string) (*AgentConnect, int64, error) {
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, 0, err
	}
	c, err := scanAgentConnect(s.db.QueryRowContext(ctx,
		`SELECT `+agentConnectCols+` FROM agent_connects WHERE group_id = ? AND agent_id = ? AND connect_id = ?`,
		normGroup(groupID), agentID, connectID))
	if err != nil {
		return nil, 0, &ResourceNotFoundError{Kind: "connect link", ID: connectID}
	}
	return c, now, nil
}

// OpenAgentConnect returns the link a token belongs to while it can still be used.
func (s *VaultStore) OpenAgentConnect(ctx context.Context, token string) (*AgentConnect, error) {
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	c, err := scanAgentConnect(s.db.QueryRowContext(ctx,
		`SELECT `+agentConnectCols+` FROM agent_connects WHERE token_hash = ?`, connectTokenHash(strings.TrimSpace(token))))
	if err != nil {
		return nil, err
	}
	if c.Status(now) != "pending" {
		return nil, &ResourceNotFoundError{Kind: "connect link", ID: ""}
	}
	return c, nil
}

// ConnectValue is one value entered through a link.
type ConnectValue struct {
	Need  AgentCredentialNeed
	Value string
}

// UseAgentConnect seals values into the link's vault and ends the link. The link is ended
// first, so two submissions cannot both write.
func (s *VaultStore) UseAgentConnect(ctx context.Context, c *AgentConnect, values []ConnectValue) error {
	for _, v := range values {
		if v.Value == "" || (!v.Need.Secret && (len(v.Value) > 4096 || strings.ContainsAny(v.Value, "\x00\n"))) {
			return &InvalidInputError{Message: fmt.Sprintf("%s needs a value of one line", v.Need.Name)}
		}
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE agent_connects SET used_at = ? WHERE connect_id = ? AND used_at IS NULL AND expires_at > ?`, now, c.ID, now)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return &ResourceNotFoundError{Kind: "connect link", ID: ""}
	}
	for _, v := range values {
		auth := map[string]any{"type": "environment_variable", "secret_name": v.Need.Name, "value": v.Value}
		if v.Need.Secret {
			hosts := make([]any, len(v.Need.AllowedHosts))
			for i, h := range v.Need.AllowedHosts {
				hosts[i] = h
			}
			auth = map[string]any{
				"type": "environment_variable", "secret_name": v.Need.Name, "secret_value": v.Value,
				"networking": map[string]any{"type": "limited", "allowed_hosts": hosts},
			}
		}
		name := v.Need.Name
		if _, err := s.CreateCredential(ctx, c.GroupID, c.VaultID, &name, nil, auth); err != nil {
			s.recordAudit(ctx, c.GroupID, c.VaultID, "", "connect_link", "error", "used "+c.ID+": "+v.Need.Name+" was not stored")
			return err
		}
	}
	s.recordAudit(ctx, c.GroupID, c.VaultID, "", "connect_link", "ok", "used "+c.ID+" for agent "+c.AgentID)
	return nil
}
