package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

var envVarSecretNameRegexp = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

func validateEnvVarSecretName(raw string) (string, error) {
	name := strings.TrimSpace(raw)
	if name != raw {
		return "", &InvalidInputError{Message: "environment_variable.secret_name must not have leading or trailing whitespace"}
	}
	if !envVarSecretNameRegexp.MatchString(name) {
		return "", &InvalidInputError{Message: "environment_variable.secret_name must match ^[A-Za-z_][A-Za-z0-9_]{0,127}$"}
	}
	if contracts.SandboxSetsVariable(name) {
		return "", &InvalidInputError{Message: fmt.Sprintf("environment_variable.secret_name %q is reserved for sandbox runtime", name)}
	}
	return name, nil
}

func validateOptionalExpiresAt(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if _, err := time.Parse(time.RFC3339Nano, trimmed); err != nil {
		if _, err2 := time.Parse(time.RFC3339, trimmed); err2 != nil {
			return "", &InvalidInputError{Message: "mcp_oauth.expires_at must be a valid RFC3339 timestamp"}
		}
	}
	return trimmed, nil
}

// VaultRecord mirrors a workspace-scoped credential vault.
type VaultRecord struct {
	VaultID      string            `json:"id"`
	GroupID      string            `json:"-"`
	DisplayName  string            `json:"display_name"`
	MetadataJSON contracts.RawJSON `json:"-"`
	ArchivedAt   *int64            `json:"-"`
	CreatedAt    int64             `json:"-"`
	UpdatedAt    int64             `json:"-"`
}

// VaultCredentialRecord mirrors a single redacted credential inside a vault.
// Secret fields are NEVER included in PublicAuthJSON.
type VaultCredentialRecord struct {
	CredentialID   string            `json:"id"`
	VaultID        string            `json:"vault_id"`
	GroupID        string            `json:"-"`
	AuthType       string            `json:"-"`
	DisplayName    *string           `json:"display_name,omitempty"`
	MetadataJSON   contracts.RawJSON `json:"-"`
	PublicAuthJSON contracts.RawJSON `json:"-"`
	ArchivedAt     *int64            `json:"-"`
	CreatedAt      int64             `json:"-"`
	UpdatedAt      int64             `json:"-"`
}

type encryptedCredentialEnvelope struct {
	EncryptedDEKB64 string `json:"encrypted_dek_b64"`
	CiphertextB64   string `json:"ciphertext_b64"`
}

type storedCredentialSecrets struct {
	Token             string `json:"token,omitempty"`
	SecretValue       string `json:"secret_value,omitempty"`
	AccessToken       string `json:"access_token,omitempty"`
	RefreshToken      string `json:"refresh_token,omitempty"`
	ClientSecret      string `json:"client_secret,omitempty"`
	HasRefreshToken   bool   `json:"has_refresh_token,omitempty"`
}

// VaultStore persists encrypted credentials using per-credential AES-256-GCM DEKs sealed by masterKey.
type VaultStore struct {
	db        *sql.DB
	masterKey []byte
	outbox    *OutboxStore
	clock     func() int64
	oauthMu   sync.RWMutex
	oauthCfg  OAuthConfig
	oauthStop context.CancelFunc
	oauthWg   sync.WaitGroup
}

func NewVaultStore(db *sql.DB, masterKey []byte, clock func() int64) (*VaultStore, error) {
	if len(masterKey) != 32 {
		return nil, fmt.Errorf("vault store master key must be exactly 32 bytes (got %d)", len(masterKey))
	}
	mk := make([]byte, 32)
	copy(mk, masterKey)
	return &VaultStore{db: db, masterKey: mk, clock: clock}, nil
}

func (s *VaultStore) SetOutbox(o *OutboxStore) { s.outbox = o }

func (s *VaultStore) nowMs(ctx context.Context) (int64, error) {
	if s.clock != nil {
		return s.clock(), nil
	}
	return queryDBNowMs(ctx, s.db)
}

func credAAD(groupID, vaultID, credID string) []byte {
	return []byte("oac-vault-cred:" + normGroup(groupID) + "|" + vaultID + "|" + credID)
}

func (s *VaultStore) sealCredentialSecrets(groupID, vaultID, credID string, sec storedCredentialSecrets) ([]byte, error) {
	dek := make([]byte, 32)
	if _, err := rand.Read(dek); err != nil {
		return nil, err
	}
	aad := credAAD(groupID, vaultID, credID)
	plain, err := json.Marshal(sec)
	if err != nil {
		return nil, err
	}
	encDEK, err := sealAESGCM(dek, s.masterKey, aad)
	if err != nil {
		return nil, err
	}
	ct, err := sealAESGCM(plain, dek, aad)
	if err != nil {
		return nil, err
	}
	return json.Marshal(encryptedCredentialEnvelope{
		EncryptedDEKB64: encDEK,
		CiphertextB64:   ct,
	})
}

func (s *VaultStore) openCredentialSecrets(groupID, vaultID, credID string, raw []byte) (*storedCredentialSecrets, error) {
	var env encryptedCredentialEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("corrupt credential ciphertext envelope: %w", err)
	}
	aad := credAAD(groupID, vaultID, credID)
	dek, err := openAESGCM(env.EncryptedDEKB64, s.masterKey, aad)
	if err != nil {
		return nil, err
	}
	plain, err := openAESGCM(env.CiphertextB64, dek, aad)
	if err != nil {
		return nil, err
	}
	var sec storedCredentialSecrets
	if err := json.Unmarshal(plain, &sec); err != nil {
		return nil, err
	}
	return &sec, nil
}

func normalizeStringMetadata(raw contracts.RawJSON) (contracts.RawJSON, error) {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "" || strings.TrimSpace(string(raw)) == "null" {
		return contracts.RawJSON(`{}`), nil
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, &InvalidInputError{Message: "metadata must be a string-to-string object"}
	}
	if m == nil {
		return contracts.RawJSON(`{}`), nil
	}
	if len(m) > 16 {
		return nil, &InvalidInputError{Message: "metadata supports at most 16 entries"}
	}
	for k, v := range m {
		if len(k) == 0 || len(k) > 64 || len(v) > 512 {
			return nil, &InvalidInputError{Message: "metadata keys must be 1..64 chars and values <= 512 chars"}
		}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return contracts.RawJSON(b), nil
}

func scanVaultRow(scanner interface{ Scan(...any) error }) (*VaultRecord, error) {
	var rec VaultRecord
	var meta string
	var arch sql.NullInt64
	if err := scanner.Scan(&rec.VaultID, &rec.GroupID, &rec.DisplayName, &meta, &arch, &rec.CreatedAt, &rec.UpdatedAt); err != nil {
		return nil, err
	}
	if meta == "" {
		meta = "{}"
	}
	rec.MetadataJSON = contracts.RawJSON(meta)
	if arch.Valid {
		v := arch.Int64
		rec.ArchivedAt = &v
	}
	return &rec, nil
}

func (s *VaultStore) CreateVault(ctx context.Context, groupID, displayName string, metadata contracts.RawJSON) (*VaultRecord, error) {
	groupID = normGroup(groupID)
	name := strings.TrimSpace(displayName)
	if len(name) == 0 || len(name) > 255 {
		return nil, &InvalidInputError{Message: "display_name must be 1..255 characters"}
	}
	normMeta, err := normalizeStringMetadata(metadata)
	if err != nil {
		return nil, err
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	vaultID := newRandomID("vlt")
	var outIDs []int64
	if err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO vaults (vault_id, group_id, display_name, metadata_json, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?)`,
			vaultID, groupID, name, string(normMeta), now, now,
		); err != nil {
			return err
		}
		return enqueueAndCollectOutboxTx(ctx, tx, s.outbox, &outIDs, groupID, "vault.created", "vault", vaultID, nil, now)
	}); err != nil {
		return nil, err
	}
	if s.outbox != nil && len(outIDs) > 0 {
		s.outbox.Notify(outIDs...)
	}
	return s.GetVault(ctx, groupID, vaultID)
}

func (s *VaultStore) GetVault(ctx context.Context, groupID, vaultID string) (*VaultRecord, error) {
	groupID = normGroup(groupID)
	row := s.db.QueryRowContext(ctx,
		`SELECT vault_id, group_id, display_name, metadata_json, archived_at, created_at, updated_at
		 FROM vaults WHERE group_id = ? AND vault_id = ? AND deleted_at IS NULL`,
		groupID, vaultID,
	)
	rec, err := scanVaultRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ResourceNotFoundError{Kind: "vault", ID: vaultID}
	}
	if err != nil {
		return nil, err
	}
	return rec, nil
}

func (s *VaultStore) ListVaults(ctx context.Context, groupID string, includeArchived bool, page string, limit int) ([]VaultRecord, string, error) {
	groupID = normGroup(groupID)
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	cTs, cID, err := decodePageCursor(page)
	if err != nil {
		return nil, "", err
	}
	q := `SELECT vault_id, group_id, display_name, metadata_json, archived_at, created_at, updated_at
	      FROM vaults WHERE group_id = ? AND deleted_at IS NULL`
	args := []any{groupID}
	if !includeArchived {
		q += ` AND archived_at IS NULL`
	}
	if cID != "" {
		q += ` AND (created_at < ? OR (created_at = ? AND vault_id < ?))`
		args = append(args, cTs, cTs, cID)
	}
	q += ` ORDER BY created_at DESC, vault_id DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := make([]VaultRecord, 0, limit)
	for rows.Next() {
		rec, err := scanVaultRow(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	var nextPage string
	if len(out) > limit {
		last := out[limit-1]
		nextPage = encodePageCursor(last.CreatedAt, last.VaultID)
		out = out[:limit]
	}
	return out, nextPage, nil
}

func (s *VaultStore) UpdateVault(ctx context.Context, groupID, vaultID string, displayName *string, metadataPatch map[string]*string) (*VaultRecord, error) {
	groupID = normGroup(groupID)
	cur, err := s.GetVault(ctx, groupID, vaultID)
	if err != nil {
		return nil, err
	}
	if cur.ArchivedAt != nil {
		return nil, &InvalidInputError{Message: fmt.Sprintf("vault %s is archived", vaultID)}
	}
	newName := cur.DisplayName
	if displayName != nil {
		t := strings.TrimSpace(*displayName)
		if len(t) == 0 || len(t) > 255 {
			return nil, &InvalidInputError{Message: "display_name must be 1..255 characters"}
		}
		newName = t
	}
	metaMap := map[string]string{}
	_ = json.Unmarshal(cur.MetadataJSON, &metaMap)
	if metadataPatch != nil {
		for k, v := range metadataPatch {
			if len(k) == 0 || len(k) > 64 {
				return nil, &InvalidInputError{Message: "metadata key must be 1..64 chars"}
			}
			if v == nil {
				delete(metaMap, k)
			} else {
				if len(*v) > 512 {
					return nil, &InvalidInputError{Message: "metadata value must be <= 512 chars"}
				}
				metaMap[k] = *v
			}
		}
		if len(metaMap) > 16 {
			return nil, &InvalidInputError{Message: "metadata supports at most 16 entries"}
		}
	}
	metaBytes, err := json.Marshal(metaMap)
	if err != nil {
		return nil, err
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	var outIDs []int64
	if err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE vaults SET display_name = ?, metadata_json = ?, updated_at = ?
			 WHERE group_id = ? AND vault_id = ? AND deleted_at IS NULL`,
			newName, string(metaBytes), now, groupID, vaultID,
		); err != nil {
			return err
		}
		return enqueueAndCollectOutboxTx(ctx, tx, s.outbox, &outIDs, groupID, "vault.updated", "vault", vaultID, nil, now)
	}); err != nil {
		return nil, err
	}
	if s.outbox != nil && len(outIDs) > 0 {
		s.outbox.Notify(outIDs...)
	}
	return s.GetVault(ctx, groupID, vaultID)
}

func (s *VaultStore) ArchiveVault(ctx context.Context, groupID, vaultID string) (*VaultRecord, error) {
	groupID = normGroup(groupID)
	cur, err := s.GetVault(ctx, groupID, vaultID)
	if err != nil {
		return nil, err
	}
	if cur.ArchivedAt != nil {
		return cur, nil
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	var outIDs []int64
	if err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE vaults SET archived_at = ?, updated_at = ? WHERE group_id = ? AND vault_id = ? AND deleted_at IS NULL`,
			now, now, groupID, vaultID,
		); err != nil {
			return err
		}
		return enqueueAndCollectOutboxTx(ctx, tx, s.outbox, &outIDs, groupID, "vault.archived", "vault", vaultID, nil, now)
	}); err != nil {
		return nil, err
	}
	if s.outbox != nil && len(outIDs) > 0 {
		s.outbox.Notify(outIDs...)
	}
	return s.GetVault(ctx, groupID, vaultID)
}

func (s *VaultStore) DeleteVault(ctx context.Context, groupID, vaultID string) error {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return err
	}
	var outIDs []int64
	if err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		var del sql.NullInt64
		err := tx.QueryRowContext(ctx,
			`SELECT deleted_at FROM vaults WHERE group_id = ? AND vault_id = ? FOR UPDATE`,
			groupID, vaultID,
		).Scan(&del)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && del.Valid) {
			return &ResourceNotFoundError{Kind: "vault", ID: vaultID}
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE vaults SET deleted_at = ?, updated_at = ? WHERE group_id = ? AND vault_id = ?`,
			now, now, groupID, vaultID,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE vault_credentials SET deleted_at = ?, updated_at = ? WHERE group_id = ? AND vault_id = ? AND deleted_at IS NULL`,
			now, now, groupID, vaultID,
		); err != nil {
			return err
		}
		return enqueueAndCollectOutboxTx(ctx, tx, s.outbox, &outIDs, groupID, "vault.deleted", "vault", vaultID, nil, now)
	}); err != nil {
		return err
	}
	if s.outbox != nil && len(outIDs) > 0 {
		s.outbox.Notify(outIDs...)
	}
	return nil
}

func (s *VaultStore) VerifyActiveVaults(ctx context.Context, groupID string, vaultIDs []string) error {
	groupID = normGroup(groupID)
	for _, vid := range vaultIDs {
		rec, err := s.GetVault(ctx, groupID, vid)
		if err != nil {
			if errors.As(err, new(*ResourceNotFoundError)) {
				return &InvalidInputError{Message: fmt.Sprintf("vault %q not found", vid)}
			}
			return err
		}
		if rec.ArchivedAt != nil {
			return &InvalidInputError{Message: fmt.Sprintf("vault %q is archived", vid)}
		}
	}
	return nil
}

func validateCredentialNetworking(raw map[string]any) (map[string]any, error) {
	if raw == nil {
		return nil, &InvalidInputError{Message: "networking configuration is required"}
	}
	t, _ := raw["type"].(string)
	switch t {
	case "unrestricted":
		return map[string]any{"type": "unrestricted"}, nil
	case "limited":
		ahRaw, ok := raw["allowed_hosts"].([]any)
		if !ok || len(ahRaw) == 0 || len(ahRaw) > 16 {
			return nil, &InvalidInputError{Message: "limited networking requires 1..16 allowed_hosts"}
		}
		hosts := make([]string, 0, len(ahRaw))
		for _, item := range ahRaw {
			h, ok := item.(string)
			h = strings.TrimSpace(h)
			if !ok || h == "" || strings.Contains(h, "://") || strings.Contains(h, "/") || strings.Contains(h, ":") {
				return nil, &InvalidInputError{Message: fmt.Sprintf("invalid allowed_host %v (must be bare host, IPv4, or *.wildcard)", item)}
			}
			hosts = append(hosts, h)
		}
		return map[string]any{"type": "limited", "allowed_hosts": hosts}, nil
	default:
		return nil, &InvalidInputError{Message: fmt.Sprintf("unsupported credential networking type %q", t)}
	}
}

func validateHTTPSOrHTTPURL(raw string) (string, error) {
	u := strings.TrimSpace(raw)
	parsed, err := url.Parse(u)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
		return "", &InvalidInputError{Message: fmt.Sprintf("invalid URL %q", raw)}
	}
	return u, nil
}

// injectionLocation reads where a secret may stand in a request over where it stood: the
// headers, the body, or, alone, the bearer token of the Authorization header.
func injectionLocation(raw map[string]any, header, body, bearer bool) (map[string]bool, error) {
	if v, ok := raw["bearer"].(bool); ok {
		bearer = v
		if v {
			header, body = false, false
		}
	}
	if v, ok := raw["header"].(bool); ok {
		header = v
	}
	if v, ok := raw["body"].(bool); ok {
		body = v
	}
	switch {
	case bearer && (header || body):
		return nil, &InvalidInputError{Message: "injection_location.bearer stands alone: header and body must be false"}
	case !bearer && !header && !body:
		return nil, &InvalidInputError{Message: "at least one injection_location (header, body or bearer) must be enabled"}
	}
	out := map[string]bool{"header": header, "body": body}
	if bearer {
		out["bearer"] = true
	}
	return out, nil
}

func buildPublicAndSecretForCreate(auth map[string]any) (authType string, pubJSON contracts.RawJSON, sec storedCredentialSecrets, err error) {
	if auth == nil {
		return "", nil, sec, &InvalidInputError{Message: "auth object is required"}
	}
	authType, _ = auth["type"].(string)
	switch authType {
	case "static_bearer":
		tok, _ := auth["token"].(string)
		mcpURL, _ := auth["mcp_server_url"].(string)
		if strings.TrimSpace(tok) == "" {
			return "", nil, sec, &InvalidInputError{Message: "static_bearer.token is required"}
		}
		cleanURL, uerr := validateHTTPSOrHTTPURL(mcpURL)
		if uerr != nil {
			return "", nil, sec, uerr
		}
		sec.Token = tok
		pubBytes, _ := json.Marshal(map[string]any{
			"type":           "static_bearer",
			"mcp_server_url": cleanURL,
		})
		return authType, contracts.RawJSON(pubBytes), sec, nil

	case "environment_variable":
		secNameRaw, _ := auth["secret_name"].(string)
		secName, snErr := validateEnvVarSecretName(secNameRaw)
		if snErr != nil {
			return "", nil, sec, snErr
		}
		secVal, _ := auth["secret_value"].(string)
		// A value that is no secret, an app ID for one, is given as "value": it is stored
		// and shown as it is, and reaches the sandbox as an ordinary environment variable.
		if plain, isPlain := auth["value"].(string); isPlain {
			if plain == "" || secVal != "" {
				return "", nil, sec, &InvalidInputError{Message: "environment_variable takes a non-empty value or a secret_value, not both"}
			}
			if len(plain) > 4096 || strings.ContainsAny(plain, "\x00\n") {
				return "", nil, sec, &InvalidInputError{Message: "environment_variable.value must be one line of at most 4096 characters"}
			}
			pubBytes, _ := json.Marshal(map[string]any{"type": "environment_variable", "secret_name": secName, "value": plain})
			return authType, contracts.RawJSON(pubBytes), sec, nil
		}
		if secVal == "" {
			return "", nil, sec, &InvalidInputError{Message: "environment_variable.secret_value is required"}
		}
		nwRaw, _ := auth["networking"].(map[string]any)
		nw, nwErr := validateCredentialNetworking(nwRaw)
		if nwErr != nil {
			return "", nil, sec, nwErr
		}
		injRaw, _ := auth["injection_location"].(map[string]any)
		inj, injErr := injectionLocation(injRaw, true, true, false)
		if injErr != nil {
			return "", nil, sec, injErr
		}
		sec.SecretValue = secVal
		pubBytes, _ := json.Marshal(map[string]any{
			"type":               "environment_variable",
			"secret_name":        secName,
			"networking":         nw,
			"injection_location": inj,
		})
		return authType, contracts.RawJSON(pubBytes), sec, nil

	case "mcp_oauth":
		accessTok, _ := auth["access_token"].(string)
		mcpURL, _ := auth["mcp_server_url"].(string)
		if strings.TrimSpace(accessTok) == "" {
			return "", nil, sec, &InvalidInputError{Message: "mcp_oauth.access_token is required"}
		}
		cleanURL, uerr := validateHTTPSOrHTTPURL(mcpURL)
		if uerr != nil {
			return "", nil, sec, uerr
		}
		sec.AccessToken = accessTok
		pubMap := map[string]any{
			"type":           "mcp_oauth",
			"mcp_server_url": cleanURL,
		}
		if expRaw, exists := auth["expires_at"]; exists && expRaw != nil {
			expStr, ok := expRaw.(string)
			if !ok {
				return "", nil, sec, &InvalidInputError{Message: "mcp_oauth.expires_at must be a string"}
			}
			cleanExp, eerr := validateOptionalExpiresAt(expStr)
			if eerr != nil {
				return "", nil, sec, eerr
			}
			if cleanExp != "" {
				pubMap["expires_at"] = cleanExp
			}
		}
		if refRaw, ok := auth["refresh"].(map[string]any); ok && refRaw != nil {
			clientID, _ := refRaw["client_id"].(string)
			refTok, _ := refRaw["refresh_token"].(string)
			tokEP, _ := refRaw["token_endpoint"].(string)
			if strings.TrimSpace(clientID) == "" || strings.TrimSpace(refTok) == "" {
				return "", nil, sec, &InvalidInputError{Message: "mcp_oauth.refresh requires client_id and refresh_token"}
			}
			cleanEP, epErr := validateHTTPSOrHTTPURL(tokEP)
			if epErr != nil {
				return "", nil, sec, epErr
			}
			sec.RefreshToken = refTok
			sec.HasRefreshToken = true
			authObj, _ := refRaw["token_endpoint_auth"].(map[string]any)
			teaType, _ := authObj["type"].(string)
			pubAuthMethod := map[string]any{"type": "none"}
			switch teaType {
			case "", "none":
				pubAuthMethod = map[string]any{"type": "none"}
			case "client_secret_basic", "client_secret_post":
				cs, _ := authObj["client_secret"].(string)
				if strings.TrimSpace(cs) == "" {
					return "", nil, sec, &InvalidInputError{Message: "token_endpoint_auth.client_secret is required"}
				}
				sec.ClientSecret = cs
				pubAuthMethod = map[string]any{"type": teaType}
			default:
				return "", nil, sec, &InvalidInputError{Message: fmt.Sprintf("unsupported token_endpoint_auth.type %q", teaType)}
			}
			pubRef := map[string]any{
				"client_id":           strings.TrimSpace(clientID),
				"token_endpoint":      cleanEP,
				"token_endpoint_auth": pubAuthMethod,
			}
			if res, ok := refRaw["resource"].(string); ok && res != "" {
				pubRef["resource"] = res
			}
			if sc, ok := refRaw["scope"].(string); ok && sc != "" {
				pubRef["scope"] = sc
			}
			pubMap["refresh"] = pubRef
		}
		pubBytes, _ := json.Marshal(pubMap)
		return authType, contracts.RawJSON(pubBytes), sec, nil

	default:
		return "", nil, sec, &InvalidInputError{Message: fmt.Sprintf("unsupported credential auth.type %q", authType)}
	}
}

func scanCredentialRow(scanner interface{ Scan(...any) error }) (*VaultCredentialRecord, error) {
	var rec VaultCredentialRecord
	var disp sql.NullString
	var meta, pub string
	var arch sql.NullInt64
	if err := scanner.Scan(&rec.CredentialID, &rec.VaultID, &rec.GroupID, &rec.AuthType, &disp, &meta, &pub, &arch, &rec.CreatedAt, &rec.UpdatedAt); err != nil {
		return nil, err
	}
	if disp.Valid {
		v := disp.String
		rec.DisplayName = &v
	}
	if meta == "" {
		meta = "{}"
	}
	rec.MetadataJSON = contracts.RawJSON(meta)
	rec.PublicAuthJSON = contracts.RawJSON(pub)
	if arch.Valid {
		v := arch.Int64
		rec.ArchivedAt = &v
	}
	return &rec, nil
}

const credSelectCols = `credential_id, vault_id, group_id, auth_type, display_name, metadata_json, public_auth_json, archived_at, created_at, updated_at`

func (s *VaultStore) CreateCredential(ctx context.Context, groupID, vaultID string, displayName *string, metadata contracts.RawJSON, auth map[string]any) (*VaultCredentialRecord, error) {
	groupID = normGroup(groupID)
	v, err := s.GetVault(ctx, groupID, vaultID)
	if err != nil {
		return nil, err
	}
	if v.ArchivedAt != nil {
		return nil, &InvalidInputError{Message: fmt.Sprintf("cannot add credentials to archived vault %s", vaultID)}
	}
	var dispSQL any
	if displayName != nil {
		trimmed := strings.TrimSpace(*displayName)
		if len(trimmed) > 255 {
			return nil, &InvalidInputError{Message: "display_name must be <= 255 characters"}
		}
		if trimmed != "" {
			dispSQL = trimmed
		}
	}
	normMeta, err := normalizeStringMetadata(metadata)
	if err != nil {
		return nil, err
	}
	authType, pubJSON, sec, err := buildPublicAndSecretForCreate(auth)
	if err != nil {
		return nil, err
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	credID := newRandomID("vcrd")
	ct, err := s.sealCredentialSecrets(groupID, vaultID, credID, sec)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO vault_credentials
		 (credential_id, vault_id, group_id, auth_type, display_name, metadata_json, public_auth_json, secret_ciphertext, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		credID, vaultID, groupID, authType, dispSQL, string(normMeta), string(pubJSON), ct, now, now,
	); err != nil {
		return nil, err
	}
	s.recordAudit(ctx, groupID, vaultID, credID, "create", "ok", authType)
	return s.GetCredential(ctx, groupID, vaultID, credID)
}

func (s *VaultStore) GetCredential(ctx context.Context, groupID, vaultID, credID string) (*VaultCredentialRecord, error) {
	groupID = normGroup(groupID)
	row := s.db.QueryRowContext(ctx,
		`SELECT `+credSelectCols+` FROM vault_credentials
		 WHERE group_id = ? AND vault_id = ? AND credential_id = ? AND deleted_at IS NULL`,
		groupID, vaultID, credID,
	)
	rec, err := scanCredentialRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ResourceNotFoundError{Kind: "credential", ID: credID}
	}
	if err != nil {
		return nil, err
	}
	return rec, nil
}

func (s *VaultStore) ListCredentials(ctx context.Context, groupID, vaultID string, includeArchived bool, page string, limit int) ([]VaultCredentialRecord, string, error) {
	groupID = normGroup(groupID)
	if _, err := s.GetVault(ctx, groupID, vaultID); err != nil {
		return nil, "", err
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	cTs, cID, err := decodePageCursor(page)
	if err != nil {
		return nil, "", err
	}
	q := `SELECT ` + credSelectCols + ` FROM vault_credentials WHERE group_id = ? AND vault_id = ? AND deleted_at IS NULL`
	args := []any{groupID, vaultID}
	if !includeArchived {
		q += ` AND archived_at IS NULL`
	}
	if cID != "" {
		q += ` AND (created_at < ? OR (created_at = ? AND credential_id < ?))`
		args = append(args, cTs, cTs, cID)
	}
	q += ` ORDER BY created_at DESC, credential_id DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := make([]VaultCredentialRecord, 0, limit)
	for rows.Next() {
		rec, err := scanCredentialRow(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	var nextPage string
	if len(out) > limit {
		last := out[limit-1]
		nextPage = encodePageCursor(last.CreatedAt, last.CredentialID)
		out = out[:limit]
	}
	return out, nextPage, nil
}

func (s *VaultStore) UpdateCredential(ctx context.Context, groupID, vaultID, credID string, displayNameSet bool, displayName *string, metadataPatch map[string]*string, authPatch map[string]any) (*VaultCredentialRecord, error) {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	err = withTx(ctx, s.db, func(tx *sql.Tx) error {
		var vArch, vDel sql.NullInt64
		verr := tx.QueryRowContext(ctx,
			`SELECT archived_at, deleted_at FROM vaults WHERE group_id = ? AND vault_id = ? FOR UPDATE`,
			groupID, vaultID,
		).Scan(&vArch, &vDel)
		if errors.Is(verr, sql.ErrNoRows) || (verr == nil && vDel.Valid) {
			return &ResourceNotFoundError{Kind: "vault", ID: vaultID}
		}
		if verr != nil {
			return verr
		}
		if vArch.Valid {
			return &InvalidInputError{Message: fmt.Sprintf("vault %s is archived", vaultID)}
		}
		var (
			curAuthType string
			disp        sql.NullString
			metaStr     string
			pubStr      string
			ct          []byte
			arch, del   sql.NullInt64
		)
		err := tx.QueryRowContext(ctx,
			`SELECT auth_type, display_name, metadata_json, public_auth_json, secret_ciphertext, archived_at, deleted_at
			 FROM vault_credentials WHERE group_id = ? AND vault_id = ? AND credential_id = ? FOR UPDATE`,
			groupID, vaultID, credID,
		).Scan(&curAuthType, &disp, &metaStr, &pubStr, &ct, &arch, &del)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && del.Valid) {
			return &ResourceNotFoundError{Kind: "credential", ID: credID}
		}
		if err != nil {
			return err
		}
		if arch.Valid {
			return &InvalidInputError{Message: fmt.Sprintf("credential %s is archived", credID)}
		}
		newDisp := disp
		if displayNameSet {
			if displayName == nil {
				newDisp = sql.NullString{}
			} else {
				trimmed := strings.TrimSpace(*displayName)
				if len(trimmed) > 255 {
					return &InvalidInputError{Message: "display_name must be <= 255 characters"}
				}
				newDisp = sql.NullString{String: trimmed, Valid: trimmed != ""}
			}
		}
		metaMap := map[string]string{}
		_ = json.Unmarshal([]byte(metaStr), &metaMap)
		if metadataPatch != nil {
			for k, v := range metadataPatch {
				if len(k) == 0 || len(k) > 64 {
					return &InvalidInputError{Message: "metadata key must be 1..64 chars"}
				}
				if v == nil {
					delete(metaMap, k)
				} else {
					if len(*v) > 512 {
						return &InvalidInputError{Message: "metadata value must be <= 512 chars"}
					}
					metaMap[k] = *v
				}
			}
			if len(metaMap) > 16 {
				return &InvalidInputError{Message: "metadata supports at most 16 entries"}
			}
		}
		newMetaBytes, err := json.Marshal(metaMap)
		if err != nil {
			return err
		}

		pubMap := map[string]any{}
		_ = json.Unmarshal([]byte(pubStr), &pubMap)
		secPtr, err := s.openCredentialSecrets(groupID, vaultID, credID, ct)
		if err != nil {
			return err
		}
		sec := *secPtr
		newCT := ct

		if authPatch != nil {
			if t, ok := authPatch["type"].(string); ok && t != "" && t != curAuthType {
				return &InvalidInputError{Message: fmt.Sprintf("credential auth.type %q cannot be changed to %q", curAuthType, t)}
			}
			switch curAuthType {
			case "static_bearer":
				if mcpRaw, hasMCP := authPatch["mcp_server_url"]; hasMCP && mcpRaw != nil {
					mcp, ok := mcpRaw.(string)
					if !ok {
						return &InvalidInputError{Message: "mcp_server_url must be a string"}
					}
					if mcp != "" && mcp != pubMap["mcp_server_url"] {
						return &InvalidInputError{Message: "mcp_server_url is immutable after credential creation"}
					}
				}
				if tokRaw, hasTok := authPatch["token"]; hasTok && tokRaw != nil {
					tok, ok := tokRaw.(string)
					if !ok || strings.TrimSpace(tok) == "" {
						return &InvalidInputError{Message: "token must be a non-empty string"}
					}
					sec.Token = tok
				}
			case "environment_variable":
				if snRaw, hasSN := authPatch["secret_name"]; hasSN && snRaw != nil {
					sn, ok := snRaw.(string)
					if !ok {
						return &InvalidInputError{Message: "secret_name must be a string"}
					}
					if sn != "" && sn != pubMap["secret_name"] {
						return &InvalidInputError{Message: "secret_name is immutable after credential creation"}
					}
				}
				_, isPlain := pubMap["value"]
				if vRaw, hasV := authPatch["value"]; hasV && vRaw != nil {
					v, ok := vRaw.(string)
					if !isPlain {
						return &InvalidInputError{Message: "this credential is a secret: update secret_value"}
					}
					if !ok || v == "" || len(v) > 4096 || strings.ContainsAny(v, "\x00\n") {
						return &InvalidInputError{Message: "value must be one non-empty line of at most 4096 characters"}
					}
					pubMap["value"] = v
				}
				if svRaw, hasSV := authPatch["secret_value"]; hasSV && svRaw != nil {
					sv, ok := svRaw.(string)
					if isPlain {
						return &InvalidInputError{Message: "this credential is not a secret: update value"}
					}
					if !ok || sv == "" {
						return &InvalidInputError{Message: "secret_value must be a non-empty string"}
					}
					sec.SecretValue = sv
				}
				if isPlain {
					break
				}
				if nwRaw, ok := authPatch["networking"].(map[string]any); ok && nwRaw != nil {
					nw, nerr := validateCredentialNetworking(nwRaw)
					if nerr != nil {
						return nerr
					}
					pubMap["networking"] = nw
				}
				if injRaw, ok := authPatch["injection_location"].(map[string]any); ok && injRaw != nil {
					curInj, _ := pubMap["injection_location"].(map[string]any)
					h, _ := curInj["header"].(bool)
					b, _ := curInj["body"].(bool)
					bearer, _ := curInj["bearer"].(bool)
					inj, ierr := injectionLocation(injRaw, h, b, bearer)
					if ierr != nil {
						return ierr
					}
					pubMap["injection_location"] = inj
				}
			case "mcp_oauth":
				if mcpRaw, hasMCP := authPatch["mcp_server_url"]; hasMCP && mcpRaw != nil {
					mcp, ok := mcpRaw.(string)
					if !ok {
						return &InvalidInputError{Message: "mcp_server_url must be a string"}
					}
					if mcp != "" && mcp != pubMap["mcp_server_url"] {
						return &InvalidInputError{Message: "mcp_server_url is immutable after credential creation"}
					}
				}
				if atRaw, hasAT := authPatch["access_token"]; hasAT && atRaw != nil {
					at, ok := atRaw.(string)
					if !ok || strings.TrimSpace(at) == "" {
						return &InvalidInputError{Message: "access_token must be a non-empty string"}
					}
					sec.AccessToken = at
				}
				if expRaw, exists := authPatch["expires_at"]; exists {
					if expRaw == nil {
						delete(pubMap, "expires_at")
					} else if expStr, ok := expRaw.(string); ok {
						cleanExp, eerr := validateOptionalExpiresAt(expStr)
						if eerr != nil {
							return eerr
						}
						if cleanExp == "" {
							delete(pubMap, "expires_at")
						} else {
							pubMap["expires_at"] = cleanExp
						}
					} else {
						return &InvalidInputError{Message: "expires_at must be a string or null"}
					}
				}
				if refVal, hasRef := authPatch["refresh"]; hasRef && refVal != nil {
					refRaw, ok := refVal.(map[string]any)
					if !ok {
						return &InvalidInputError{Message: "refresh must be an object"}
					}
					curRef, _ := pubMap["refresh"].(map[string]any)
					if curRef == nil {
						return &InvalidInputError{Message: "refresh config was not configured at creation"}
					}
					if cid, ok := refRaw["client_id"].(string); ok && cid != "" && cid != curRef["client_id"] {
						return &InvalidInputError{Message: "refresh.client_id is immutable after credential creation"}
					}
					if tep, ok := refRaw["token_endpoint"].(string); ok && tep != "" && tep != curRef["token_endpoint"] {
						return &InvalidInputError{Message: "refresh.token_endpoint is immutable after credential creation"}
					}
					if rtRaw, hasRT := refRaw["refresh_token"]; hasRT && rtRaw != nil {
						rt, ok := rtRaw.(string)
						if !ok || strings.TrimSpace(rt) == "" {
							return &InvalidInputError{Message: "refresh.refresh_token must be a non-empty string"}
						}
						sec.RefreshToken = rt
						sec.HasRefreshToken = true
					}
					if scRaw, exists := refRaw["scope"]; exists {
						if scRaw == nil || scRaw == "" {
							delete(curRef, "scope")
						} else if sc, ok := scRaw.(string); ok {
							curRef["scope"] = sc
						} else {
							return &InvalidInputError{Message: "refresh.scope must be a string or null"}
						}
					}
					if teaRaw, exists := refRaw["token_endpoint_auth"]; exists && teaRaw != nil {
						teaObj, ok := teaRaw.(map[string]any)
						if !ok {
							return &InvalidInputError{Message: "refresh.token_endpoint_auth must be an object"}
						}
						curTEA, _ := curRef["token_endpoint_auth"].(map[string]any)
						curTEAType, _ := curTEA["type"].(string)
						if reqType, _ := teaObj["type"].(string); reqType != "" && reqType != curTEAType {
							return &InvalidInputError{Message: "refresh.token_endpoint_auth.type cannot be changed after creation"}
						}
						if csRaw, hasCS := teaObj["client_secret"]; hasCS && csRaw != nil {
							if curTEAType == "none" || curTEAType == "" {
								return &InvalidInputError{Message: "client_secret cannot be set when token_endpoint_auth.type is none"}
							}
							cs, ok := csRaw.(string)
							if !ok || strings.TrimSpace(cs) == "" {
								return &InvalidInputError{Message: "client_secret must be a non-empty string"}
							}
							sec.ClientSecret = cs
						}
					}
					pubMap["refresh"] = curRef
				}
			}
			newCT, err = s.sealCredentialSecrets(groupID, vaultID, credID, sec)
			if err != nil {
				return err
			}
		}

		pubBytes, err := json.Marshal(pubMap)
		if err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`UPDATE vault_credentials
			 SET display_name = ?, metadata_json = ?, public_auth_json = ?, secret_ciphertext = ?, updated_at = ?
			 WHERE group_id = ? AND vault_id = ? AND credential_id = ?`,
			newDisp, string(newMetaBytes), string(pubBytes), newCT, now, groupID, vaultID, credID,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	// Says whether the secret or the settings changed, never what they are.
	detail := "settings"
	if authPatch != nil {
		detail = "auth"
	}
	s.recordAudit(ctx, groupID, vaultID, credID, "update", "ok", detail)
	return s.GetCredential(ctx, groupID, vaultID, credID)
}

func (s *VaultStore) ArchiveCredential(ctx context.Context, groupID, vaultID, credID string) (*VaultCredentialRecord, error) {
	groupID = normGroup(groupID)
	cur, err := s.GetCredential(ctx, groupID, vaultID, credID)
	if err != nil {
		return nil, err
	}
	if cur.ArchivedAt != nil {
		return cur, nil
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := s.db.ExecContext(ctx,
		`UPDATE vault_credentials SET archived_at = ?, updated_at = ?
		 WHERE group_id = ? AND vault_id = ? AND credential_id = ? AND deleted_at IS NULL`,
		now, now, groupID, vaultID, credID,
	); err != nil {
		return nil, err
	}
	s.recordAudit(ctx, groupID, vaultID, credID, "archive", "ok", "")
	return s.GetCredential(ctx, groupID, vaultID, credID)
}

func (s *VaultStore) DeleteCredential(ctx context.Context, groupID, vaultID, credID string) error {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE vault_credentials SET deleted_at = ?, updated_at = ?
		 WHERE group_id = ? AND vault_id = ? AND credential_id = ? AND deleted_at IS NULL`,
		now, now, groupID, vaultID, credID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return &ResourceNotFoundError{Kind: "credential", ID: credID}
	}
	s.recordAudit(ctx, groupID, vaultID, credID, "delete", "ok", "")
	return nil
}

// ValidateCredentialMCPOAuth inspects stored OAuth credential metadata safely without
// probing arbitrary internal/private network destinations (SSRF-safe validation verdict).
func (s *VaultStore) ValidateCredentialMCPOAuth(ctx context.Context, groupID, vaultID, credID string) (map[string]any, error) {
	groupID = normGroup(groupID)
	var authType string
	var ct []byte
	var del sql.NullInt64
	var pubStr string
	err := s.db.QueryRowContext(ctx,
		`SELECT auth_type, public_auth_json, secret_ciphertext, deleted_at FROM vault_credentials
		 WHERE group_id = ? AND vault_id = ? AND credential_id = ?`,
		groupID, vaultID, credID,
	).Scan(&authType, &pubStr, &ct, &del)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && del.Valid) {
		return nil, &ResourceNotFoundError{Kind: "credential", ID: credID}
	}
	if err != nil {
		return nil, err
	}
	if authType != "mcp_oauth" {
		return nil, &InvalidInputError{Message: "mcp_oauth/validate is only valid for mcp_oauth credentials"}
	}
	sec, err := s.openCredentialSecrets(groupID, vaultID, credID, ct)
	if err != nil {
		return nil, err
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	var pub struct {
		ExpiresAt       string `json:"expires_at"`
		NeedsReauth     bool   `json:"needs_reauth"`
		RefreshFailures int    `json:"refresh_failures"`
		Refresh         any    `json:"refresh"`
	}
	_ = json.Unmarshal([]byte(pubStr), &pub)
	status := "valid"
	if strings.TrimSpace(sec.AccessToken) == "" || pub.NeedsReauth || (s.isCredentialExpired(ctx, pub.ExpiresAt) && !sec.HasRefreshToken) {
		status = "invalid"
	}
	return map[string]any{
		"type":              "vault_credential_validation",
		"credential_id":     credID,
		"vault_id":          vaultID,
		"status":            status,
		"needs_reauth":      pub.NeedsReauth,
		"refresh_failures":  pub.RefreshFailures,
		"has_refresh_token": sec.HasRefreshToken,
		"mcp_probe":         nil,
		"refresh":           pub.Refresh,
		"validated_at":      now,
	}, nil
}

func normalizedOrigin(u *url.URL) string {
	if u == nil {
		return ""
	}
	sch := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (sch == "https" && port == "443") || (sch == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		return sch + "://" + host + ":" + port
	}
	return sch + "://" + host
}

func mcpServerURLMatches(targetURL, credURL string) bool {
	tTrim := strings.TrimRight(strings.TrimSpace(targetURL), "/")
	cTrim := strings.TrimRight(strings.TrimSpace(credURL), "/")
	if tTrim == "" || cTrim == "" {
		return false
	}
	if strings.EqualFold(tTrim, cTrim) {
		return true
	}
	uT, errT := url.Parse(tTrim)
	uC, errC := url.Parse(cTrim)
	if errT != nil || errC != nil {
		return false
	}
	return normalizedOrigin(uT) == normalizedOrigin(uC)
}

func (s *VaultStore) isCredentialExpired(ctx context.Context, expiresAt string) bool {
	if strings.TrimSpace(expiresAt) == "" {
		return false
	}
	t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(expiresAt))
	if err != nil {
		t, err = time.Parse(time.RFC3339, strings.TrimSpace(expiresAt))
		if err != nil {
			return true // fail closed on unparseable expiry timestamp
		}
	}
	nowMs, nerr := s.nowMs(ctx)
	if nerr != nil {
		return time.Now().UTC().After(t)
	}
	return nowMs >= t.UnixMilli()
}

// EnvCredential is one environment_variable credential as a sandbox gets it: a secret with
// the hosts it may be sent to, or a plain value.
type EnvCredential struct {
	CredentialID string
	VaultID      string
	Secret       bool
	contracts.SandboxSecretSpec
}

// ResolveSandboxSecrets decrypts the secrets among the active environment_variable
// credentials of the vaults, in the order the vaults are given: the first credential of a
// name wins.
func (s *VaultStore) ResolveSandboxSecrets(ctx context.Context, groupID string, vaultIDs []string) ([]contracts.SandboxSecretSpec, error) {
	if s == nil {
		return nil, nil
	}
	return s.ResolveSandboxSecretsTx(ctx, s.db, groupID, vaultIDs)
}

// ResolveSandboxSecretsTx is ResolveSandboxSecrets on the supplied querier (e.g. a *sql.Tx).
func (s *VaultStore) ResolveSandboxSecretsTx(ctx context.Context, q sqlQuerier, groupID string, vaultIDs []string) ([]contracts.SandboxSecretSpec, error) {
	creds, err := s.ResolveEnvCredentialsTx(ctx, q, groupID, vaultIDs)
	if err != nil {
		return nil, err
	}
	var out []contracts.SandboxSecretSpec
	for _, c := range creds {
		if c.Secret {
			out = append(out, c.SandboxSecretSpec)
		}
	}
	return out, nil
}

// ResolveEnvCredentialsTx reads every active environment_variable credential of the vaults,
// secrets and plain values, in the order the vaults are given: the first credential of a
// name wins.
func (s *VaultStore) ResolveEnvCredentialsTx(ctx context.Context, q sqlQuerier, groupID string, vaultIDs []string) ([]EnvCredential, error) {
	if s == nil || q == nil || len(vaultIDs) == 0 {
		return nil, nil
	}
	groupID = normGroup(groupID)
	seenNames := make(map[string]struct{})
	var out []EnvCredential
	for _, rawVID := range vaultIDs {
		vid := strings.TrimSpace(rawVID)
		if vid == "" {
			continue
		}
		var archivedAt, deletedAt sql.NullInt64
		vErr := q.QueryRowContext(ctx,
			`SELECT archived_at, deleted_at FROM vaults WHERE group_id = ? AND vault_id = ?`,
			groupID, vid,
		).Scan(&archivedAt, &deletedAt)
		if errors.Is(vErr, sql.ErrNoRows) || (vErr == nil && deletedAt.Valid) || (vErr == nil && archivedAt.Valid) {
			continue
		}
		if vErr != nil {
			return nil, vErr
		}
		rows, err := q.QueryContext(ctx,
			`SELECT credential_id, public_auth_json, secret_ciphertext
			 FROM vault_credentials
			 WHERE group_id = ? AND vault_id = ? AND auth_type = 'environment_variable'
			   AND deleted_at IS NULL AND archived_at IS NULL
			 ORDER BY created_at ASC, credential_id ASC`,
			groupID, vid,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var credID, pubStr string
			var ct []byte
			if scanErr := rows.Scan(&credID, &pubStr, &ct); scanErr != nil {
				_ = rows.Close()
				return nil, scanErr
			}
			var pub struct {
				SecretName string  `json:"secret_name"`
				Value      *string `json:"value"`
				Networking struct {
					Type         string   `json:"type"`
					AllowedHosts []string `json:"allowed_hosts"`
				} `json:"networking"`
				InjectionLocation struct {
					Header *bool `json:"header"`
					Body   *bool `json:"body"`
					Bearer bool  `json:"bearer"`
				} `json:"injection_location"`
			}
			if json.Unmarshal([]byte(pubStr), &pub) != nil || strings.TrimSpace(pub.SecretName) == "" {
				continue
			}
			if _, dup := seenNames[pub.SecretName]; dup {
				continue
			}
			seenNames[pub.SecretName] = struct{}{}
			if pub.Value != nil {
				out = append(out, EnvCredential{CredentialID: credID, VaultID: vid,
					SandboxSecretSpec: contracts.SandboxSecretSpec{EnvVar: pub.SecretName, Value: *pub.Value}})
				continue
			}
			sec, decErr := s.openCredentialSecrets(groupID, vid, credID, ct)
			if decErr != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("decrypt credential %s: %w", credID, decErr)
			}
			allow := pub.Networking.AllowedHosts
			if pub.Networking.Type == "unrestricted" {
				allow = []string{"*"}
			}
			injH, injB := true, true
			if pub.InjectionLocation.Header != nil {
				injH = *pub.InjectionLocation.Header
			}
			if pub.InjectionLocation.Body != nil {
				injB = *pub.InjectionLocation.Body
			}
			out = append(out, EnvCredential{CredentialID: credID, VaultID: vid, Secret: true,
				SandboxSecretSpec: contracts.SandboxSecretSpec{
					EnvVar:       pub.SecretName,
					Value:        sec.SecretValue,
					Allow:        allow,
					InjectHeader: injH,
					InjectBody:   injB,
					Bearer:       pub.InjectionLocation.Bearer,
				}})
		}
		if rerr := rows.Err(); rerr != nil {
			_ = rows.Close()
			return nil, rerr
		}
		_ = rows.Close()
	}
	return out, nil
}

// ResolveMCPHeaders resolves HTTP Authorization headers for an MCP server URL from attached vaults.
func (s *VaultStore) ResolveMCPHeaders(ctx context.Context, groupID string, vaultIDs []string, serverURL string) (map[string]string, error) {
	if s == nil || len(vaultIDs) == 0 || strings.TrimSpace(serverURL) == "" {
		return nil, nil
	}
	groupID = normGroup(groupID)
	for _, rawVID := range vaultIDs {
		vid := strings.TrimSpace(rawVID)
		if vid == "" {
			continue
		}
		rec, err := s.GetVault(ctx, groupID, vid)
		if err != nil {
			if errors.As(err, new(*ResourceNotFoundError)) {
				continue
			}
			return nil, err
		}
		if rec.ArchivedAt != nil {
			continue
		}
		rows, err := s.db.QueryContext(ctx,
			`SELECT credential_id, auth_type, public_auth_json, secret_ciphertext
			 FROM vault_credentials
			 WHERE group_id = ? AND vault_id = ? AND auth_type IN ('static_bearer', 'mcp_oauth')
			   AND deleted_at IS NULL AND archived_at IS NULL
			 ORDER BY created_at ASC, credential_id ASC`,
			groupID, vid,
		)
		if err != nil {
			return nil, err
		}
		type mcpCandidate struct {
			credID            string
			authType          string
			expiresAt         string
			needsReauth       bool
			refreshRetryAfter int64
			tokenEndpoint     string
			ct                []byte
		}
		var cands []mcpCandidate
		for rows.Next() {
			var credID, authType, pubStr string
			var ct []byte
			if scanErr := rows.Scan(&credID, &authType, &pubStr, &ct); scanErr != nil {
				_ = rows.Close()
				return nil, scanErr
			}
			var pub struct {
				MCPServerURL      string `json:"mcp_server_url"`
				ExpiresAt         string `json:"expires_at"`
				NeedsReauth       bool   `json:"needs_reauth"`
				RefreshRetryAfter int64  `json:"refresh_retry_after"`
				Refresh           *struct {
					TokenEndpoint string `json:"token_endpoint"`
				} `json:"refresh"`
			}
			if json.Unmarshal([]byte(pubStr), &pub) != nil || !mcpServerURLMatches(serverURL, pub.MCPServerURL) {
				continue
			}
			tep := ""
			if pub.Refresh != nil {
				tep = strings.TrimSpace(pub.Refresh.TokenEndpoint)
			}
			cands = append(cands, mcpCandidate{
				credID:            credID,
				authType:          authType,
				expiresAt:         pub.ExpiresAt,
				needsReauth:       pub.NeedsReauth,
				refreshRetryAfter: pub.RefreshRetryAfter,
				tokenEndpoint:     tep,
				ct:                ct,
			})
		}
		rerr := rows.Err()
		_ = rows.Close()
		if rerr != nil {
			return nil, rerr
		}

		nowMs, _ := s.nowMs(ctx)
		for _, c := range cands {
			if c.authType == "mcp_oauth" {
				if c.needsReauth {
					continue
				}
				if c.expiresAt != "" && s.isCredentialExpiringSoon(ctx, c.expiresAt, 60*time.Second) {
					if c.tokenEndpoint != "" && (c.refreshRetryAfter == 0 || c.refreshRetryAfter <= nowMs) {
						if _, newTok, rErr := s.RefreshMCPOAuthCredential(ctx, groupID, vid, c.credID, false); rErr == nil && strings.TrimSpace(newTok) != "" {
							s.recordAudit(ctx, groupID, vid, c.credID, "resolve", "ok", "lazy_refresh")
							return map[string]string{"Authorization": "Bearer " + newTok}, nil
						}
					}
					if s.isCredentialExpired(ctx, c.expiresAt) {
						continue
					}
				}
			}
			sec, decErr := s.openCredentialSecrets(groupID, vid, c.credID, c.ct)
			if decErr != nil {
				return nil, fmt.Errorf("decrypt mcp credential %s: %w", c.credID, decErr)
			}
			tok := sec.Token
			if c.authType == "mcp_oauth" {
				tok = sec.AccessToken
			}
			if strings.TrimSpace(tok) == "" {
				continue
			}
			s.recordAudit(ctx, groupID, vid, c.credID, "resolve", "ok", c.authType)
			return map[string]string{"Authorization": "Bearer " + tok}, nil
		}
	}
	return nil, nil
}
