package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// OAuthConfig configures MCP OAuth discovery, redirect allowlisting, SSRF policy, and refresh cadence.
type OAuthConfig struct {
	AllowPrivateIPs    bool
	RedirectAllowlist  []string
	DefaultRedirectURI string
	RefreshInterval    time.Duration
}

// OAuthClientRegistration describes a redacted OAuth client registration in `vault_oauth_client_regs`.
type OAuthClientRegistration struct {
	RegID        string `json:"id"`
	GroupID      string `json:"group_id"`
	ServerOrigin string `json:"server_origin"`
	ClientID     string `json:"client_id"`
	HasSecret    bool   `json:"has_secret"`
	RedirectURI  string `json:"redirect_uri,omitempty"`
	CreatedAt    int64  `json:"created_at"`
	UpdatedAt    int64  `json:"updated_at"`
}

// OAuthDiscoveryMetadata captures validated RFC 8414 / RFC 9728 endpoints.
type OAuthDiscoveryMetadata struct {
	Issuer                string   `json:"issuer,omitempty"`
	AuthorizationEndpoint string   `json:"authorization_endpoint"`
	TokenEndpoint         string   `json:"token_endpoint"`
	RegistrationEndpoint  string   `json:"registration_endpoint,omitempty"`
	ScopesSupported       []string `json:"scopes_supported,omitempty"`
}

// StartOAuthConnectInput starts an MCP OAuth PKCE authorization flow.
type StartOAuthConnectInput struct {
	MCPServerURL string `json:"mcp_server_url"`
	RedirectURI  string `json:"redirect_uri,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
	Scopes       string `json:"scopes,omitempty"`
	DisplayName  string `json:"display_name,omitempty"`
}

// StartOAuthConnectResult contains the authorization URL and discovery metadata (never exposes verifier).
type StartOAuthConnectResult struct {
	Type                  string `json:"type"`
	State                 string `json:"state"`
	AuthorizationURL      string `json:"authorization_url"`
	AuthorizationEndpoint string `json:"authorization_endpoint"`
	TokenEndpoint         string `json:"token_endpoint"`
	ClientID              string `json:"client_id"`
	RedirectURI           string `json:"redirect_uri"`
	ExpiresAt             int64  `json:"expires_at"`
}

// VaultAuditRecord mirrors a row in `vault_audit`.
type VaultAuditRecord struct {
	AuditID      string `json:"id"`
	VaultID      string `json:"vault_id"`
	CredentialID string `json:"credential_id,omitempty"`
	SessionID    string `json:"session_id,omitempty"`
	Action       string `json:"action"`
	Status       string `json:"status"`
	Detail       string `json:"detail,omitempty"`
	CreatedAt    int64  `json:"created_at"`
}

func (s *VaultStore) SetOAuthConfig(cfg OAuthConfig) {
	s.oauthMu.Lock()
	defer s.oauthMu.Unlock()
	s.oauthCfg = cfg
}

func (s *VaultStore) getOAuthConfig() OAuthConfig {
	s.oauthMu.RLock()
	defer s.oauthMu.RUnlock()
	return s.oauthCfg
}

// StartOAuthRefreshLoop starts a single background refresh loop (no-op if already running).
func (s *VaultStore) StartOAuthRefreshLoop(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 60 * time.Second
	}
	s.oauthMu.Lock()
	if s.oauthStop != nil {
		s.oauthMu.Unlock()
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	s.oauthStop = cancel
	s.oauthWg.Add(1)
	s.oauthMu.Unlock()

	go func() {
		defer s.oauthWg.Done()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-t.C:
				cCtx, cCancel := context.WithTimeout(runCtx, 25*time.Second)
				_, _ = s.RefreshDueMCPOAuthCredentials(cCtx)
				cCancel()
			}
		}
	}()
}

// Close stops the background OAuth refresh loop if started and waits for it to exit.
func (s *VaultStore) Close() {
	s.oauthMu.Lock()
	stop := s.oauthStop
	s.oauthStop = nil
	s.oauthMu.Unlock()
	if stop != nil {
		stop()
	}
	s.oauthWg.Wait()
}

func (s *VaultStore) oauthHTTPClient(cfg OAuthConfig) *http.Client {
	return contracts.NewSSRFSafeHTTPClient(cfg.AllowPrivateIPs, nil, 15*time.Second)
}

func sha256HexOAuth(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func randomOAuthToken(byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

func pkceS256Challenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

func oauthClientRegAAD(groupID, serverOrigin string) []byte {
	return []byte("oac-oauth-client:" + normGroupOrWildcard(groupID) + "|" + serverOrigin)
}

func oauthStatePKCEAAD(groupID, vaultID, stateHash string) []byte {
	return []byte("oac-oauth-pkce:" + normGroup(groupID) + "|" + vaultID + "|" + stateHash)
}

func normGroupOrWildcard(g string) string {
	g = strings.TrimSpace(g)
	if g == "*" {
		return "*"
	}
	return normGroup(g)
}

func (s *VaultStore) recordAudit(ctx context.Context, groupID, vaultID, credID, action, status, detail string) {
	if s == nil || s.db == nil {
		return
	}
	s.recordAuditOn(ctx, s.db, groupID, vaultID, credID, "", action, status, detail)
}

// recordAuditOn writes an audit row on db, which may be a transaction. sessionID names the
// session a credential was handed to and is empty otherwise.
func (s *VaultStore) recordAuditOn(ctx context.Context, db interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, groupID, vaultID, credID, sessionID, action, status, detail string) {
	now, err := s.nowMs(ctx)
	if err != nil {
		now = time.Now().UnixMilli()
	}
	if len(detail) > 1000 {
		detail = detail[:1000]
	}
	_, _ = db.ExecContext(ctx,
		`INSERT INTO vault_audit (audit_id, group_id, vault_id, credential_id, session_id, action, status, detail, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		newRandomID("vaud"), normGroup(groupID), strings.TrimSpace(vaultID), strings.TrimSpace(credID), sessionID,
		action, status, detail, now,
	)
}

// ListVaultAudit lists recent audit records for a workspace vault.
func (s *VaultStore) ListVaultAudit(ctx context.Context, groupID, vaultID string, limit int) ([]VaultAuditRecord, error) {
	groupID = normGroup(groupID)
	if _, err := s.GetVault(ctx, groupID, vaultID); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT audit_id, vault_id, credential_id, session_id, action, status, detail, created_at
		 FROM vault_audit WHERE group_id = ? AND vault_id = ?
		 ORDER BY id DESC LIMIT ?`,
		groupID, vaultID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]VaultAuditRecord, 0, limit)
	for rows.Next() {
		var r VaultAuditRecord
		if err := rows.Scan(&r.AuditID, &r.VaultID, &r.CredentialID, &r.SessionID, &r.Action, &r.Status, &r.Detail, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RedactSecretVariants replaces raw secrets and their common base64 / URL-encoded forms in text.
func RedactSecretVariants(text string, secrets []string) string {
	if text == "" || len(secrets) == 0 {
		return text
	}
	out := text
	for _, sec := range secrets {
		if len(sec) < 4 {
			continue
		}
		variants := []string{
			sec,
			base64.StdEncoding.EncodeToString([]byte(sec)),
			base64.RawStdEncoding.EncodeToString([]byte(sec)),
			base64.URLEncoding.EncodeToString([]byte(sec)),
			base64.RawURLEncoding.EncodeToString([]byte(sec)),
			url.QueryEscape(sec),
			url.PathEscape(sec),
		}
		for _, v := range variants {
			if len(v) >= 4 && strings.Contains(out, v) {
				out = strings.ReplaceAll(out, v, "[REDACTED]")
			}
		}
	}
	return out
}

// UpsertOAuthClientReg stores an OAuth client registration for `groupID` (or "*" global static).
func (s *VaultStore) UpsertOAuthClientReg(ctx context.Context, groupID, serverOrigin, clientID, clientSecret, redirectURI string) (*OAuthClientRegistration, error) {
	cfg := s.getOAuthConfig()
	u, err := contracts.ValidateOutboundURL(serverOrigin, cfg.AllowPrivateIPs)
	if err != nil {
		return nil, &InvalidInputError{Message: fmt.Sprintf("invalid server_origin: %v", err)}
	}
	origin := normalizedOrigin(u)
	cid := strings.TrimSpace(clientID)
	if cid == "" || len(cid) > 255 {
		return nil, &InvalidInputError{Message: "client_id is required (<= 255 chars)"}
	}
	redir := strings.TrimSpace(redirectURI)
	if redir != "" {
		if _, err := contracts.ValidateOutboundURL(redir, true); err != nil {
			return nil, &InvalidInputError{Message: fmt.Sprintf("invalid redirect_uri: %v", err)}
		}
	}
	gid := normGroupOrWildcard(groupID)
	var encDEK, ct string
	if strings.TrimSpace(clientSecret) != "" {
		encDEK, ct, err = SealDEKEnvelope([]byte(clientSecret), s.masterKey, oauthClientRegAAD(gid, origin))
		if err != nil {
			return nil, err
		}
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	regID := newRandomID("vocr")
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO vault_oauth_client_regs
		 (reg_id, group_id, server_origin, client_id, encrypted_dek_b64, secret_ciphertext_b64, redirect_uri, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON DUPLICATE KEY UPDATE
		   client_id = VALUES(client_id),
		   encrypted_dek_b64 = VALUES(encrypted_dek_b64),
		   secret_ciphertext_b64 = VALUES(secret_ciphertext_b64),
		   redirect_uri = VALUES(redirect_uri),
		   updated_at = VALUES(updated_at)`,
		regID, gid, origin, cid, encDEK, ct, redir, now, now,
	); err != nil {
		return nil, err
	}
	var out OAuthClientRegistration
	var dek string
	err = s.db.QueryRowContext(ctx,
		`SELECT reg_id, group_id, server_origin, client_id, encrypted_dek_b64, redirect_uri, created_at, updated_at
		 FROM vault_oauth_client_regs WHERE group_id = ? AND server_origin = ?`,
		gid, origin,
	).Scan(&out.RegID, &out.GroupID, &out.ServerOrigin, &out.ClientID, &dek, &out.RedirectURI, &out.CreatedAt, &out.UpdatedAt)
	if err != nil {
		return nil, err
	}
	out.HasSecret = strings.TrimSpace(dek) != ""
	return &out, nil
}

// ListOAuthClientRegs lists workspace and global ("*") OAuth client registrations (secrets omitted).
func (s *VaultStore) ListOAuthClientRegs(ctx context.Context, groupID string) ([]OAuthClientRegistration, error) {
	gid := normGroup(groupID)
	rows, err := s.db.QueryContext(ctx,
		`SELECT reg_id, group_id, server_origin, client_id, encrypted_dek_b64, redirect_uri, created_at, updated_at
		 FROM vault_oauth_client_regs WHERE group_id IN (?, '*')
		 ORDER BY server_origin ASC, group_id DESC`,
		gid,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]OAuthClientRegistration, 0, 8)
	for rows.Next() {
		var r OAuthClientRegistration
		var dek string
		if err := rows.Scan(&r.RegID, &r.GroupID, &r.ServerOrigin, &r.ClientID, &dek, &r.RedirectURI, &r.CreatedAt, &r.UpdatedAt); err != nil {
			return nil, err
		}
		r.HasSecret = strings.TrimSpace(dek) != ""
		out = append(out, r)
	}
	return out, rows.Err()
}

// DeleteOAuthClientReg deletes a tenant-scoped OAuth client registration.
func (s *VaultStore) DeleteOAuthClientReg(ctx context.Context, groupID, regID string) error {
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM vault_oauth_client_regs WHERE group_id = ? AND reg_id = ?`,
		normGroup(groupID), strings.TrimSpace(regID),
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return &ResourceNotFoundError{Kind: "oauth_client_reg", ID: regID}
	}
	return nil
}

func (s *VaultStore) lookupOAuthClientReg(ctx context.Context, groupID, serverOrigin, wantClientID string) (clientID, clientSecret, redirectURI string, ok bool, err error) {
	gid := normGroup(groupID)
	wantClientID = strings.TrimSpace(wantClientID)
	query := `SELECT group_id, client_id, encrypted_dek_b64, secret_ciphertext_b64, redirect_uri
		 FROM vault_oauth_client_regs
		 WHERE server_origin = ? AND group_id IN (?, '*')`
	args := []any{serverOrigin, gid}
	if wantClientID != "" {
		query += ` AND client_id = ?`
		args = append(args, wantClientID)
	}
	query += ` ORDER BY CASE WHEN group_id = ? THEN 0 ELSE 1 END ASC LIMIT 1`
	args = append(args, gid)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return "", "", "", false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return "", "", "", false, rows.Err()
	}
	var rowGroup, cid, encDEK, ct, redir string
	if err := rows.Scan(&rowGroup, &cid, &encDEK, &ct, &redir); err != nil {
		return "", "", "", false, err
	}
	var secret string
	if strings.TrimSpace(encDEK) != "" && strings.TrimSpace(ct) != "" {
		plain, decErr := OpenDEKEnvelope(encDEK, ct, s.masterKey, oauthClientRegAAD(rowGroup, serverOrigin))
		if decErr != nil {
			return "", "", "", false, fmt.Errorf("decrypt oauth client secret: %w", decErr)
		}
		secret = string(plain)
	}
	return cid, secret, redir, true, nil
}

func (s *VaultStore) fetchJSONSSRFSafe(ctx context.Context, client *http.Client, cfg OAuthConfig, rawURL string, dst any) (int, error) {
	if _, err := contracts.ValidateOutboundURL(rawURL, cfg.AllowPrivateIPs); err != nil {
		return 0, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return resp.StatusCode, fmt.Errorf("%w: discovery redirect refused (%d)", contracts.ErrSSRFBlocked, resp.StatusCode)
	}
	body, rErr := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if rErr != nil {
		return resp.StatusCode, rErr
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, fmt.Errorf("metadata fetch returned status %d", resp.StatusCode)
	}
	if err := json.Unmarshal(body, dst); err != nil {
		return resp.StatusCode, fmt.Errorf("invalid metadata JSON: %w", err)
	}
	return resp.StatusCode, nil
}

// DiscoverOAuthMetadata discovers and SSRF-validates OAuth endpoints via RFC 8414 / RFC 9728.
func (s *VaultStore) DiscoverOAuthMetadata(ctx context.Context, mcpServerURL string) (*OAuthDiscoveryMetadata, error) {
	cfg := s.getOAuthConfig()
	u, err := contracts.ValidateOutboundURL(mcpServerURL, cfg.AllowPrivateIPs)
	if err != nil {
		return nil, &InvalidInputError{Message: fmt.Sprintf("invalid mcp_server_url: %v", err)}
	}
	client := s.oauthHTTPClient(cfg)
	origin := normalizedOrigin(u)

	validateMeta := func(m *OAuthDiscoveryMetadata) (*OAuthDiscoveryMetadata, error) {
		if m == nil || strings.TrimSpace(m.AuthorizationEndpoint) == "" || strings.TrimSpace(m.TokenEndpoint) == "" {
			return nil, fmt.Errorf("oauth metadata missing authorization_endpoint or token_endpoint")
		}
		if _, err := contracts.CheckOutboundHostSSRF(ctx, m.AuthorizationEndpoint, cfg.AllowPrivateIPs, nil); err != nil {
			return nil, fmt.Errorf("invalid authorization_endpoint in discovery: %w", err)
		}
		if _, err := contracts.CheckOutboundHostSSRF(ctx, m.TokenEndpoint, cfg.AllowPrivateIPs, nil); err != nil {
			return nil, fmt.Errorf("invalid token_endpoint in discovery: %w", err)
		}
		if strings.TrimSpace(m.RegistrationEndpoint) != "" {
			if _, err := contracts.CheckOutboundHostSSRF(ctx, m.RegistrationEndpoint, cfg.AllowPrivateIPs, nil); err != nil {
				return nil, fmt.Errorf("invalid registration_endpoint in discovery: %w", err)
			}
		}
		return m, nil
	}

	// 1. Try RFC 8414 directly on MCP server origin.
	var meta OAuthDiscoveryMetadata
	asURL := origin + "/.well-known/oauth-authorization-server"
	if code, dErr := s.fetchJSONSSRFSafe(ctx, client, cfg, asURL, &meta); dErr == nil && code == http.StatusOK {
		if valid, vErr := validateMeta(&meta); vErr == nil {
			return valid, nil
		} else {
			return nil, &InvalidInputError{Message: vErr.Error()}
		}
	} else if dErr != nil && errors.Is(dErr, contracts.ErrSSRFBlocked) {
		return nil, &InvalidInputError{Message: dErr.Error()}
	}

	// 2. Fallback to RFC 9728 protected-resource metadata -> authorization_servers[0] -> RFC 8414.
	var pr struct {
		AuthorizationServers []string `json:"authorization_servers"`
	}
	prURL := origin + "/.well-known/oauth-protected-resource"
	if code, pErr := s.fetchJSONSSRFSafe(ctx, client, cfg, prURL, &pr); pErr == nil && code == http.StatusOK && len(pr.AuthorizationServers) > 0 {
		asOriginRaw := strings.TrimSpace(pr.AuthorizationServers[0])
		asU, uErr := contracts.ValidateOutboundURL(asOriginRaw, cfg.AllowPrivateIPs)
		if uErr != nil {
			return nil, &InvalidInputError{Message: fmt.Sprintf("invalid authorization_server from RFC 9728: %v", uErr)}
		}
		var asMeta OAuthDiscoveryMetadata
		asWellKnown := normalizedOrigin(asU) + "/.well-known/oauth-authorization-server"
		if cleanPath := strings.Trim(asU.Path, "/"); cleanPath != "" {
			asWellKnown = normalizedOrigin(asU) + "/.well-known/oauth-authorization-server/" + cleanPath
		}
		if code2, aErr := s.fetchJSONSSRFSafe(ctx, client, cfg, asWellKnown, &asMeta); aErr == nil && code2 == http.StatusOK {
			valid, vErr := validateMeta(&asMeta)
			if vErr != nil {
				return nil, &InvalidInputError{Message: vErr.Error()}
			}
			return valid, nil
		} else if aErr != nil {
			if code2, aErr2 := s.fetchJSONSSRFSafe(ctx, client, cfg, normalizedOrigin(asU)+"/.well-known/oauth-authorization-server", &asMeta); aErr2 == nil && code2 == http.StatusOK {
				valid, vErr := validateMeta(&asMeta)
				if vErr != nil {
					return nil, &InvalidInputError{Message: vErr.Error()}
				}
				return valid, nil
			} else if errors.Is(aErr, contracts.ErrSSRFBlocked) || (aErr2 != nil && errors.Is(aErr2, contracts.ErrSSRFBlocked)) {
				return nil, &InvalidInputError{Message: "authorization server discovery blocked by SSRF policy"}
			}
		}
	} else if pErr != nil && errors.Is(pErr, contracts.ErrSSRFBlocked) {
		return nil, &InvalidInputError{Message: pErr.Error()}
	}

	return nil, &InvalidInputError{Message: fmt.Sprintf("OAuth discovery failed for %s (neither RFC 8414 nor RFC 9728 metadata found)", origin)}
}

func parseNormalizedRedirectURL(raw string) (schemeHost string, cleanPath string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", false
	}
	u, err := contracts.ValidateOutboundURL(trimmed, true)
	if err != nil || u.Fragment != "" {
		return "", "", false
	}
	// Reject explicit or percent-encoded dot segments, backslashes, and encoded slashes
	// so proxies/AS servers that percent-decode paths cannot traverse out of allowlisted prefixes.
	rawPath := u.EscapedPath()
	lowerRaw := strings.ToLower(rawPath)
	if strings.ContainsAny(trimmed, `\`) ||
		strings.Contains(lowerRaw, "%2e") ||
		strings.Contains(lowerRaw, "%2f") ||
		strings.Contains(lowerRaw, "%5c") ||
		strings.Contains(lowerRaw, "%25") {
		return "", "", false
	}
	for _, rawSeg := range strings.Split(rawPath, "/") {
		seg := rawSeg
		for pass := 0; pass < 2; pass++ {
			dec, dErr := url.PathUnescape(seg)
			if dErr != nil {
				return "", "", false
			}
			if dec == ".." || dec == "." || strings.ContainsAny(dec, `/\`) {
				return "", "", false
			}
			seg = dec
		}
	}
	sch := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (sch == "https" && port == "443") || (sch == "http" && port == "80") {
		port = ""
	}
	hostPort := host
	if port != "" {
		hostPort = host + ":" + port
	}
	cp := path.Clean("/" + strings.TrimPrefix(rawPath, "/"))
	return sch + "://" + hostPort, cp, true
}

func redirectURIAllowed(redir, regRedir, defaultRedir string, allowlist []string) bool {
	rOrigin, rPath, ok := parseNormalizedRedirectURL(redir)
	if !ok {
		return false
	}
	if len(allowlist) > 0 {
		for _, item := range allowlist {
			iOrigin, iPath, iOk := parseNormalizedRedirectURL(item)
			if !iOk || rOrigin != iOrigin {
				continue
			}
			if iPath == "/" || rPath == iPath || strings.HasPrefix(rPath, strings.TrimRight(iPath, "/")+"/") {
				return true
			}
		}
		return false
	}
	// When no explicit allowlist is configured, allow only an exact match against the configured
	// DefaultRedirectURI or registered client redirect_uri.
	for _, candidate := range []string{regRedir, defaultRedir} {
		if strings.TrimSpace(candidate) == "" {
			continue
		}
		cOrigin, cPath, cOk := parseNormalizedRedirectURL(candidate)
		if cOk && rOrigin == cOrigin && rPath == cPath {
			return true
		}
	}
	return false
}

// StartOAuthConnect performs discovery + PKCE generation and persists a 10-minute encrypted state row.
func (s *VaultStore) StartOAuthConnect(ctx context.Context, groupID, vaultID string, in StartOAuthConnectInput) (*StartOAuthConnectResult, error) {
	groupID = normGroup(groupID)
	rec, err := s.GetVault(ctx, groupID, vaultID)
	if err != nil {
		return nil, err
	}
	if rec.ArchivedAt != nil {
		return nil, &InvalidInputError{Message: fmt.Sprintf("Vault %s is archived.", vaultID)}
	}
	cfg := s.getOAuthConfig()
	u, err := contracts.ValidateOutboundURL(in.MCPServerURL, cfg.AllowPrivateIPs)
	if err != nil {
		return nil, &InvalidInputError{Message: fmt.Sprintf("invalid mcp_server_url: %v", err)}
	}
	origin := normalizedOrigin(u)
	meta, err := s.DiscoverOAuthMetadata(ctx, in.MCPServerURL)
	if err != nil {
		s.recordAudit(ctx, groupID, vaultID, "", "connect_start", "error", err.Error())
		return nil, err
	}
	if strings.TrimSpace(in.ClientSecret) != "" {
		return nil, &InvalidInputError{Message: "inline client_secret on connect is unsupported; register confidential clients via /v1/vaults/{id}/oauth/clients"}
	}
	cid := strings.TrimSpace(in.ClientID)
	regRedir := ""
	if cid == "" {
		regCID, _, rr, found, lErr := s.lookupOAuthClientReg(ctx, groupID, origin, "")
		if lErr != nil {
			return nil, lErr
		}
		if !found || regCID == "" {
			return nil, &InvalidInputError{Message: fmt.Sprintf("no OAuth client registration configured for %s; pass client_id or register via /v1/vaults/{id}/oauth/clients", origin)}
		}
		cid = regCID
		regRedir = rr
	} else {
		_, _, rr, found, lErr := s.lookupOAuthClientReg(ctx, groupID, origin, cid)
		if lErr != nil {
			return nil, lErr
		}
		if found {
			regRedir = rr
		}
	}
	redir := strings.TrimSpace(in.RedirectURI)
	if redir == "" {
		redir = strings.TrimSpace(regRedir)
	}
	if redir == "" {
		redir = strings.TrimSpace(cfg.DefaultRedirectURI)
	}
	if redir == "" && len(cfg.RedirectAllowlist) > 0 {
		redir = cfg.RedirectAllowlist[0]
	}
	if redir == "" {
		return nil, &InvalidInputError{Message: "redirect_uri is required"}
	}
	if _, _, ok := parseNormalizedRedirectURL(redir); !ok {
		return nil, &InvalidInputError{Message: "invalid redirect_uri"}
	}
	if !redirectURIAllowed(redir, regRedir, cfg.DefaultRedirectURI, cfg.RedirectAllowlist) {
		return nil, &InvalidInputError{Message: "redirect_uri is not allowed by vaults.oauth_redirect_allowlist or client registration"}
	}

	state, err := randomOAuthToken(32)
	if err != nil {
		return nil, err
	}
	verifier, err := randomOAuthToken(32)
	if err != nil {
		return nil, err
	}
	stateHash := sha256HexOAuth(state)
	encDEK, ct, err := SealDEKEnvelope([]byte(verifier), s.masterKey, oauthStatePKCEAAD(groupID, vaultID, stateHash))
	if err != nil {
		return nil, err
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	expiresAt := now + 10*60*1000
	scopes := strings.TrimSpace(in.Scopes)
	dispName := strings.TrimSpace(in.DisplayName)
	if len(dispName) > 255 {
		dispName = dispName[:255]
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO vault_oauth_states
		 (state_hash, group_id, vault_id, server_origin, mcp_server_url, client_id, authorization_endpoint, token_endpoint, redirect_uri, scopes, display_name, encrypted_dek_b64, verifier_ciphertext_b64, used_at, expires_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?)`,
		stateHash, groupID, vaultID, origin, strings.TrimSpace(in.MCPServerURL), cid,
		meta.AuthorizationEndpoint, meta.TokenEndpoint, redir, scopes, dispName, encDEK, ct, expiresAt, now,
	); err != nil {
		return nil, err
	}

	authU, _ := url.Parse(meta.AuthorizationEndpoint)
	q := authU.Query()
	q.Set("response_type", "code")
	q.Set("client_id", cid)
	q.Set("redirect_uri", redir)
	q.Set("state", state)
	q.Set("code_challenge", pkceS256Challenge(verifier))
	q.Set("code_challenge_method", "S256")
	if scopes != "" {
		q.Set("scope", scopes)
	}
	authU.RawQuery = q.Encode()

	s.recordAudit(ctx, groupID, vaultID, "", "connect_start", "ok", origin)
	return &StartOAuthConnectResult{
		Type:                  "vault_oauth_connect",
		State:                 state,
		AuthorizationURL:      authU.String(),
		AuthorizationEndpoint: meta.AuthorizationEndpoint,
		TokenEndpoint:         meta.TokenEndpoint,
		ClientID:              cid,
		RedirectURI:           redir,
		ExpiresAt:             expiresAt,
	}, nil
}

// CompleteOAuthCallback atomically consumes state, exchanges the authorization code with PKCE,
// seals the resulting tokens, and persists an `mcp_oauth` credential.
func (s *VaultStore) CompleteOAuthCallback(ctx context.Context, state, code string) (*VaultCredentialRecord, error) {
	state = strings.TrimSpace(state)
	code = strings.TrimSpace(code)
	if state == "" || code == "" {
		return nil, &InvalidInputError{Message: "oauth callback requires state and code"}
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	stateHash := sha256HexOAuth(state)

	var groupID, vaultID, origin, mcpURL, clientID, tokenEP, redir, scopes, dispName, encDEK, ct string
	err = withTx(ctx, s.db, func(tx *sql.Tx) error {
		res, uErr := tx.ExecContext(ctx,
			`UPDATE vault_oauth_states
			 SET used_at = ?
			 WHERE state_hash = ? AND used_at IS NULL AND expires_at > ?`,
			now, stateHash, now,
		)
		if uErr != nil {
			return uErr
		}
		aff, _ := res.RowsAffected()
		if aff == 0 {
			return &InvalidInputError{Message: "invalid, expired, or already used OAuth state"}
		}
		if qErr := tx.QueryRowContext(ctx,
			`SELECT group_id, vault_id, server_origin, mcp_server_url, client_id, token_endpoint, redirect_uri, scopes, display_name, encrypted_dek_b64, verifier_ciphertext_b64
			 FROM vault_oauth_states WHERE state_hash = ?`,
			stateHash,
		).Scan(&groupID, &vaultID, &origin, &mcpURL, &clientID, &tokenEP, &redir, &scopes, &dispName, &encDEK, &ct); qErr != nil {
			return qErr
		}
		var vDel, vArch sql.NullInt64
		if vErr := tx.QueryRowContext(ctx,
			`SELECT deleted_at, archived_at FROM vaults WHERE group_id = ? AND vault_id = ?`,
			groupID, vaultID,
		).Scan(&vDel, &vArch); errors.Is(vErr, sql.ErrNoRows) || (vErr == nil && vDel.Valid) {
			return &InvalidInputError{Message: "target vault no longer exists"}
		} else if vErr != nil {
			return vErr
		} else if vArch.Valid {
			return &InvalidInputError{Message: "target vault is archived"}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	verifierBytes, err := OpenDEKEnvelope(encDEK, ct, s.masterKey, oauthStatePKCEAAD(groupID, vaultID, stateHash))
	if err != nil {
		s.recordAudit(ctx, groupID, vaultID, "", "connect_complete", "error", "pkce verifier decrypt failed")
		return nil, fmt.Errorf("open oauth pkce verifier: %w", err)
	}
	_, clientSecret, _, _, lErr := s.lookupOAuthClientReg(ctx, groupID, origin, clientID)
	if lErr != nil {
		s.recordAudit(ctx, groupID, vaultID, "", "connect_complete", "error", "oauth client secret decrypt failed")
		return nil, lErr
	}

	cfg := s.getOAuthConfig()
	if _, uErr := contracts.ValidateOutboundURL(tokenEP, cfg.AllowPrivateIPs); uErr != nil {
		s.recordAudit(ctx, groupID, vaultID, "", "connect_complete", "error", uErr.Error())
		return nil, &InvalidInputError{Message: uErr.Error()}
	}
	client := s.oauthHTTPClient(cfg)

	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redir)
	form.Set("client_id", clientID)
	form.Set("code_verifier", string(verifierBytes))
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEP, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		safeMsg := RedactSecretVariants(err.Error(), []string{string(verifierBytes), clientSecret})
		s.recordAudit(ctx, groupID, vaultID, "", "connect_complete", "error", safeMsg)
		if errors.Is(err, contracts.ErrSSRFBlocked) {
			return nil, &InvalidInputError{Message: safeMsg}
		}
		return nil, &contracts.ValidationError{
			Status:  http.StatusBadGateway,
			Payload: contracts.NewAPIError(contracts.ErrorTypeAPI, fmt.Sprintf("oauth token exchange failed: %s", safeMsg)),
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		s.recordAudit(ctx, groupID, vaultID, "", "connect_complete", "error", "token endpoint redirect refused")
		return nil, &InvalidInputError{Message: "oauth token endpoint redirect refused by SSRF policy"}
	}
	rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg := RedactSecretVariants(fmt.Sprintf("oauth token exchange failed (%d)", resp.StatusCode), []string{string(verifierBytes), clientSecret})
		s.recordAudit(ctx, groupID, vaultID, "", "connect_complete", "error", msg)
		return nil, &InvalidInputError{Message: msg}
	}

	var tokResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Scope        string `json:"scope"`
	}
	if err := json.Unmarshal(rawBody, &tokResp); err != nil || strings.TrimSpace(tokResp.AccessToken) == "" {
		s.recordAudit(ctx, groupID, vaultID, "", "connect_complete", "error", "invalid token response JSON")
		return nil, &InvalidInputError{Message: "oauth token endpoint did not return an access_token"}
	}
	if strings.TrimSpace(tokResp.Scope) != "" {
		scopes = strings.TrimSpace(tokResp.Scope)
	}
	expiresAtRFC := ""
	if tokResp.ExpiresIn > 0 {
		expiresAtRFC = time.UnixMilli(now).UTC().Add(time.Duration(tokResp.ExpiresIn) * time.Second).Format(time.RFC3339)
	}

	sec := storedCredentialSecrets{
		AccessToken:     tokResp.AccessToken,
		RefreshToken:    tokResp.RefreshToken,
		ClientSecret:    clientSecret,
		HasRefreshToken: strings.TrimSpace(tokResp.RefreshToken) != "",
	}
	teaType := "none"
	if clientSecret != "" {
		teaType = "client_secret_post"
	}
	pubMap := map[string]any{
		"type":             "mcp_oauth",
		"mcp_server_url":   mcpURL,
		"needs_reauth":     false,
		"refresh_failures": 0,
		"refresh": map[string]any{
			"client_id":           clientID,
			"token_endpoint":      tokenEP,
			"token_endpoint_auth": map[string]any{"type": teaType},
		},
	}
	if expiresAtRFC != "" {
		pubMap["expires_at"] = expiresAtRFC
	}
	if scopes != "" {
		pubMap["scopes"] = scopes
	}
	pubBytes, _ := json.Marshal(pubMap)

	credID := newRandomID("vcrd")
	sealedCT, err := s.sealCredentialSecrets(groupID, vaultID, credID, sec)
	if err != nil {
		return nil, err
	}
	var dispSQL any
	if dispName != "" {
		dispSQL = dispName
	}
	if err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		var vDel, vArch sql.NullInt64
		if vErr := tx.QueryRowContext(ctx,
			`SELECT deleted_at, archived_at FROM vaults WHERE group_id = ? AND vault_id = ? FOR UPDATE`,
			groupID, vaultID,
		).Scan(&vDel, &vArch); errors.Is(vErr, sql.ErrNoRows) || (vErr == nil && vDel.Valid) {
			return &InvalidInputError{Message: "target vault no longer exists"}
		} else if vErr != nil {
			return vErr
		} else if vArch.Valid {
			return &InvalidInputError{Message: "target vault is archived"}
		}
		_, iErr := tx.ExecContext(ctx,
			`INSERT INTO vault_credentials
			 (credential_id, vault_id, group_id, auth_type, display_name, metadata_json, public_auth_json, secret_ciphertext, created_at, updated_at)
			 VALUES (?, ?, ?, 'mcp_oauth', ?, '{}', ?, ?, ?, ?)`,
			credID, vaultID, groupID, dispSQL, string(pubBytes), sealedCT, now, now,
		)
		return iErr
	}); err != nil {
		return nil, err
	}
	s.recordAudit(ctx, groupID, vaultID, credID, "connect_complete", "ok", origin)
	return s.GetCredential(ctx, groupID, vaultID, credID)
}

func (s *VaultStore) isCredentialExpiringSoon(ctx context.Context, expiresAt string, skew time.Duration) bool {
	if strings.TrimSpace(expiresAt) == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(expiresAt))
	if err != nil {
		t, err = time.Parse(time.RFC3339, strings.TrimSpace(expiresAt))
		if err != nil {
			return true
		}
	}
	nowMs, nerr := s.nowMs(ctx)
	if nerr != nil {
		return time.Now().UTC().Add(skew).After(t)
	}
	return nowMs+skew.Milliseconds() >= t.UnixMilli()
}

// RefreshMCPOAuthCredential refreshes an `mcp_oauth` credential under a short DB row lease
// to prevent concurrent stampedes, updating `needs_reauth` on permanent failures or >=3 consecutive failures.
func (s *VaultStore) RefreshMCPOAuthCredential(ctx context.Context, groupID, vaultID, credID string, force bool) (*VaultCredentialRecord, string, error) {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, "", err
	}
	leaseOwner, err := randomOAuthToken(16)
	if err != nil {
		return nil, "", err
	}

	var pubStr string
	var ct []byte
	var leaseAcquired bool
	var alreadyNeedsReauth bool
	var backoffUntil int64
	err = withTx(ctx, s.db, func(tx *sql.Tx) error {
		var authType string
		var del, arch, vDel, vArch sql.NullInt64
		if qErr := tx.QueryRowContext(ctx,
			`SELECT vc.auth_type, vc.public_auth_json, vc.secret_ciphertext, vc.deleted_at, vc.archived_at, v.deleted_at, v.archived_at
			 FROM vault_credentials vc
			 JOIN vaults v ON v.group_id = vc.group_id AND v.vault_id = vc.vault_id
			 WHERE vc.group_id = ? AND vc.vault_id = ? AND vc.credential_id = ? FOR UPDATE`,
			groupID, vaultID, credID,
		).Scan(&authType, &pubStr, &ct, &del, &arch, &vDel, &vArch); errors.Is(qErr, sql.ErrNoRows) || (qErr == nil && (del.Valid || vDel.Valid)) {
			return &ResourceNotFoundError{Kind: "credential", ID: credID}
		} else if qErr != nil {
			return qErr
		}
		if arch.Valid || vArch.Valid {
			return &InvalidInputError{Message: "credential or vault is archived"}
		}
		if authType != "mcp_oauth" {
			return &InvalidInputError{Message: "refresh is only supported for mcp_oauth credentials"}
		}
		var pubMap map[string]any
		_ = json.Unmarshal([]byte(pubStr), &pubMap)
		if pubMap == nil {
			pubMap = map[string]any{}
		}
		if nr, _ := pubMap["needs_reauth"].(bool); nr && !force {
			alreadyNeedsReauth = true
			return nil
		}
		if !force {
			if ra, ok := pubMap["refresh_retry_after"].(float64); ok && int64(ra) > now {
				backoffUntil = int64(ra)
				return nil
			}
		}
		if lu, ok := pubMap["refresh_lease_until"].(float64); ok && int64(lu) > now {
			return nil
		}
		// Lease (>15s HTTP client timeout) + owner nonce fence against concurrent takeover.
		pubMap["refresh_lease_until"] = now + 20_000
		pubMap["refresh_lease_owner"] = leaseOwner
		updPub, _ := json.Marshal(pubMap)
		if _, uErr := tx.ExecContext(ctx,
			`UPDATE vault_credentials SET public_auth_json = ?, updated_at = ? WHERE group_id = ? AND vault_id = ? AND credential_id = ?`,
			string(updPub), now, groupID, vaultID, credID,
		); uErr != nil {
			return uErr
		}
		leaseAcquired = true
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	if alreadyNeedsReauth {
		return nil, "", &InvalidInputError{Message: "credential requires OAuth reconnection (needs_reauth=true)"}
	}
	if backoffUntil > 0 {
		return nil, "", &InvalidInputError{Message: fmt.Sprintf("oauth refresh backoff active until %d", backoffUntil)}
	}
	if !leaseAcquired {
		// Another worker currently holds the refresh lease; wait up to 15s for its updated token or lease expiry.
		initialCT := append([]byte(nil), ct...)
		leaseCleared := false
		var lastPM map[string]any
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return nil, "", ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
			var curPub string
			var curCT []byte
			var curDel, curArch sql.NullInt64
			if qErr := s.db.QueryRowContext(ctx,
				`SELECT public_auth_json, secret_ciphertext, deleted_at, archived_at FROM vault_credentials WHERE group_id = ? AND vault_id = ? AND credential_id = ?`,
				groupID, vaultID, credID,
			).Scan(&curPub, &curCT, &curDel, &curArch); qErr != nil || curDel.Valid {
				return nil, "", &ResourceNotFoundError{Kind: "credential", ID: credID}
			} else if curArch.Valid {
				return nil, "", &InvalidInputError{Message: "credential is archived"}
			} else {
				ct = curCT
				var pm map[string]any
				_ = json.Unmarshal([]byte(curPub), &pm)
				lastPM = pm
				curNow, _ := s.nowMs(ctx)
				lu, _ := pm["refresh_lease_until"].(float64)
				if pm["refresh_lease_until"] == nil || int64(lu) <= curNow {
					if nr, _ := pm["needs_reauth"].(bool); nr {
						return nil, "", &InvalidInputError{Message: "credential requires OAuth reconnection (needs_reauth=true)"}
					}
					leaseCleared = true
					break
				}
			}
		}
		if !leaseCleared {
			return nil, "", &contracts.ValidationError{
				Status:  http.StatusBadGateway,
				Payload: contracts.NewAPIError(contracts.ErrorTypeAPI, "timed out waiting for concurrent oauth token refresh"),
			}
		}
		if bytes.Equal(ct, initialCT) {
			expAt, _ := lastPM["expires_at"].(string)
			if expAt == "" || s.isCredentialExpiringSoon(ctx, expAt, 60*time.Second) {
				return nil, "", &contracts.ValidationError{
					Status:  http.StatusBadGateway,
					Payload: contracts.NewAPIError(contracts.ErrorTypeAPI, "concurrent oauth token refresh failed transiently"),
				}
			}
		}
		sec, decErr := s.openCredentialSecrets(groupID, vaultID, credID, ct)
		if decErr != nil {
			return nil, "", decErr
		}
		rec, gErr := s.GetCredential(ctx, groupID, vaultID, credID)
		if gErr != nil {
			return nil, "", gErr
		}
		return rec, sec.AccessToken, nil
	}

	var pubMap map[string]any
	_ = json.Unmarshal([]byte(pubStr), &pubMap)
	if pubMap == nil {
		pubMap = map[string]any{}
	}
	releaseLease := func(markReauth bool, failCount int, retryAfter int64) {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = withTx(cleanupCtx, s.db, func(tx *sql.Tx) error {
			var curPub string
			var del sql.NullInt64
			if qErr := tx.QueryRowContext(cleanupCtx,
				`SELECT public_auth_json, deleted_at FROM vault_credentials WHERE group_id = ? AND vault_id = ? AND credential_id = ? FOR UPDATE`,
				groupID, vaultID, credID,
			).Scan(&curPub, &del); qErr != nil || del.Valid {
				return nil
			}
			var pm map[string]any
			_ = json.Unmarshal([]byte(curPub), &pm)
			if pm == nil {
				return nil
			}
			if owner, _ := pm["refresh_lease_owner"].(string); owner != leaseOwner {
				return nil
			}
			delete(pm, "refresh_lease_until")
			delete(pm, "refresh_lease_owner")
			if markReauth {
				pm["needs_reauth"] = true
			}
			if failCount >= 0 {
				pm["refresh_failures"] = failCount
			}
			if retryAfter > 0 {
				pm["refresh_retry_after"] = retryAfter
			} else {
				delete(pm, "refresh_retry_after")
			}
			b, _ := json.Marshal(pm)
			nowUp, nErr := s.nowMs(cleanupCtx)
			if nErr != nil {
				nowUp = time.Now().UnixMilli()
			}
			_, _ = tx.ExecContext(cleanupCtx,
				`UPDATE vault_credentials SET public_auth_json = ?, updated_at = ? WHERE group_id = ? AND vault_id = ? AND credential_id = ?`,
				string(b), nowUp, groupID, vaultID, credID,
			)
			return nil
		})
	}

	sec, err := s.openCredentialSecrets(groupID, vaultID, credID, ct)
	if err != nil {
		releaseLease(false, -1, 0)
		return nil, "", err
	}
	refObj, _ := pubMap["refresh"].(map[string]any)
	tokEP, _ := refObj["token_endpoint"].(string)
	clientID, _ := refObj["client_id"].(string)
	if strings.TrimSpace(tokEP) == "" || strings.TrimSpace(sec.RefreshToken) == "" {
		releaseLease(true, -1, 0)
		s.recordAudit(ctx, groupID, vaultID, credID, "refresh", "needs_reauth", "missing token_endpoint or refresh_token")
		return nil, "", &InvalidInputError{Message: "mcp_oauth credential cannot be refreshed without token_endpoint and refresh_token"}
	}

	cfg := s.getOAuthConfig()
	if _, uErr := contracts.ValidateOutboundURL(tokEP, cfg.AllowPrivateIPs); uErr != nil {
		releaseLease(true, -1, 0)
		s.recordAudit(ctx, groupID, vaultID, credID, "refresh", "error", uErr.Error())
		return nil, "", &InvalidInputError{Message: uErr.Error()}
	}

	clientSecret := sec.ClientSecret
	if clientSecret == "" {
		if mcpURL, _ := pubMap["mcp_server_url"].(string); mcpURL != "" {
			if mu, mErr := url.Parse(mcpURL); mErr == nil {
				_, cs, _, _, lErr := s.lookupOAuthClientReg(ctx, groupID, normalizedOrigin(mu), clientID)
				if lErr == nil {
					clientSecret = cs
				}
			}
		}
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", sec.RefreshToken)
	if clientID != "" {
		form.Set("client_id", clientID)
	}
	if clientSecret != "" {
		form.Set("client_secret", clientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokEP, strings.NewReader(form.Encode()))
	if err != nil {
		releaseLease(false, -1, 0)
		return nil, "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	client := s.oauthHTTPClient(cfg)
	resp, doErr := client.Do(req)

	prevFails := 0
	if pf, ok := pubMap["refresh_failures"].(float64); ok {
		prevFails = int(pf)
	}

	recordFail := func(permanent bool, reason string) (*VaultCredentialRecord, string, error) {
		fails := prevFails + 1
		markReauth := permanent || fails >= 3
		retryAt := int64(0)
		if !markReauth {
			nowAfter, nErr := s.nowMs(context.WithoutCancel(ctx))
			if nErr != nil {
				nowAfter = time.Now().UnixMilli()
			}
			backoffSec := int64(5) << uint(fails-1)
			retryAt = nowAfter + backoffSec*1000
		}
		releaseLease(markReauth, fails, retryAt)
		statusStr := "retry_scheduled"
		if markReauth {
			statusStr = "needs_reauth"
		}
		redacted := RedactSecretVariants(reason, []string{sec.RefreshToken, clientSecret})
		s.recordAudit(ctx, groupID, vaultID, credID, "refresh", statusStr, redacted)
		msg := fmt.Sprintf("oauth refresh failed: %s", redacted)
		if markReauth {
			return nil, "", &InvalidInputError{Message: msg}
		}
		return nil, "", &contracts.ValidationError{
			Status:  http.StatusBadGateway,
			Payload: contracts.NewAPIError(contracts.ErrorTypeAPI, msg),
		}
	}

	if doErr != nil {
		return recordFail(errors.Is(doErr, contracts.ErrSSRFBlocked), doErr.Error())
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return recordFail(true, fmt.Sprintf("redirect refused (%d)", resp.StatusCode))
	}
	rawBody, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		permanent := resp.StatusCode == http.StatusBadRequest || resp.StatusCode == http.StatusUnauthorized ||
			strings.Contains(string(rawBody), "invalid_grant") || strings.Contains(string(rawBody), "invalid_client")
		return recordFail(permanent, fmt.Sprintf("status %d", resp.StatusCode))
	}
	var tokResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
		Scope        string `json:"scope"`
	}
	if err := json.Unmarshal(rawBody, &tokResp); err != nil || strings.TrimSpace(tokResp.AccessToken) == "" {
		return recordFail(false, "invalid token refresh JSON")
	}

	sec.AccessToken = tokResp.AccessToken
	if strings.TrimSpace(tokResp.RefreshToken) != "" {
		sec.RefreshToken = tokResp.RefreshToken
	}
	sec.HasRefreshToken = true
	newCT, err := s.sealCredentialSecrets(groupID, vaultID, credID, *sec)
	if err != nil {
		releaseLease(false, -1, 0)
		return nil, "", err
	}
	nowDone, nErr := s.nowMs(ctx)
	if nErr != nil {
		nowDone = time.Now().UnixMilli()
	}
	if err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		var curPub string
		var del sql.NullInt64
		if qErr := tx.QueryRowContext(ctx,
			`SELECT public_auth_json, deleted_at FROM vault_credentials WHERE group_id = ? AND vault_id = ? AND credential_id = ? FOR UPDATE`,
			groupID, vaultID, credID,
		).Scan(&curPub, &del); errors.Is(qErr, sql.ErrNoRows) || (qErr == nil && del.Valid) {
			return &ResourceNotFoundError{Kind: "credential", ID: credID}
		} else if qErr != nil {
			return qErr
		}
		var pm map[string]any
		_ = json.Unmarshal([]byte(curPub), &pm)
		if pm == nil {
			pm = map[string]any{}
		}
		if owner, _ := pm["refresh_lease_owner"].(string); owner != leaseOwner {
			return &ConflictError{Message: "refresh lease superseded"}
		}
		delete(pm, "refresh_lease_until")
		delete(pm, "refresh_lease_owner")
		delete(pm, "refresh_retry_after")
		pm["needs_reauth"] = false
		pm["refresh_failures"] = 0
		if tokResp.ExpiresIn > 0 {
			pm["expires_at"] = time.UnixMilli(nowDone).UTC().Add(time.Duration(tokResp.ExpiresIn) * time.Second).Format(time.RFC3339)
		}
		if strings.TrimSpace(tokResp.Scope) != "" {
			pm["scopes"] = strings.TrimSpace(tokResp.Scope)
		}
		newPub, _ := json.Marshal(pm)
		_, uErr := tx.ExecContext(ctx,
			`UPDATE vault_credentials SET public_auth_json = ?, secret_ciphertext = ?, updated_at = ?
			 WHERE group_id = ? AND vault_id = ? AND credential_id = ?`,
			string(newPub), newCT, nowDone, groupID, vaultID, credID,
		)
		return uErr
	}); err != nil {
		return nil, "", err
	}
	s.recordAudit(ctx, groupID, vaultID, credID, "refresh", "ok", "token refreshed")
	rec, gErr := s.GetCredential(ctx, groupID, vaultID, credID)
	if gErr != nil {
		return nil, "", gErr
	}
	return rec, sec.AccessToken, nil
}

// RefreshDueMCPOAuthCredentials proactively refreshes `mcp_oauth` credentials expiring within 5 minutes
// using keyset cursor pagination so large credential tables are processed without starvation.
func (s *VaultStore) RefreshDueMCPOAuthCredentials(ctx context.Context) (int, error) {
	now, err := s.nowMs(ctx)
	if err != nil {
		return 0, err
	}
	const pageSize = 200
	type candidate struct {
		groupID, vaultID, credID string
	}
	var due []candidate
	lastID := int64(0)
	for {
		if ctx.Err() != nil {
			break
		}
		rows, qErr := s.db.QueryContext(ctx,
			`SELECT vc.seq, vc.group_id, vc.vault_id, vc.credential_id, vc.public_auth_json
			 FROM vault_credentials vc
			 JOIN vaults v ON v.group_id = vc.group_id AND v.vault_id = vc.vault_id
			 WHERE vc.seq > ? AND vc.auth_type = 'mcp_oauth'
			   AND vc.deleted_at IS NULL AND vc.archived_at IS NULL
			   AND v.deleted_at IS NULL AND v.archived_at IS NULL
			   AND (NOT JSON_VALID(vc.public_auth_json) OR COALESCE(JSON_UNQUOTE(JSON_EXTRACT(vc.public_auth_json, '$.needs_reauth')), 'false') != 'true')
			 ORDER BY vc.seq ASC
			 LIMIT ?`,
			lastID, pageSize,
		)
		if qErr != nil {
			return 0, qErr
		}
		count := 0
		for rows.Next() {
			count++
			var rowID int64
			var gid, vid, cid, pubStr string
			if sErr := rows.Scan(&rowID, &gid, &vid, &cid, &pubStr); sErr != nil {
				_ = rows.Close()
				return 0, sErr
			}
			lastID = rowID
			var pub struct {
				ExpiresAt         string `json:"expires_at"`
				NeedsReauth       bool   `json:"needs_reauth"`
				RefreshRetryAfter int64  `json:"refresh_retry_after"`
				Refresh           *struct {
					TokenEndpoint string `json:"token_endpoint"`
				} `json:"refresh"`
			}
			if json.Unmarshal([]byte(pubStr), &pub) != nil {
				continue
			}
			if pub.NeedsReauth || pub.Refresh == nil || strings.TrimSpace(pub.Refresh.TokenEndpoint) == "" {
				continue
			}
			if pub.RefreshRetryAfter > now {
				continue
			}
			if pub.ExpiresAt != "" && s.isCredentialExpiringSoon(ctx, pub.ExpiresAt, 5*time.Minute) {
				due = append(due, candidate{groupID: gid, vaultID: vid, credID: cid})
			}
		}
		rErr := rows.Err()
		_ = rows.Close()
		if rErr != nil {
			return 0, rErr
		}
		if count < pageSize {
			break
		}
	}

	refreshed := 0
	for _, c := range due {
		if ctx.Err() != nil {
			break
		}
		if _, _, rErr := s.RefreshMCPOAuthCredential(ctx, c.groupID, c.vaultID, c.credID, false); rErr == nil {
			refreshed++
		}
	}
	return refreshed, nil
}
