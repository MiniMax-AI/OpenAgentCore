package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

type pendingGitRepoSecret struct {
	ResourceID string
	Token      string
}

type storedGitRepoSecret struct {
	AuthorizationToken string `json:"authorization_token"`
}

func gitRepoSecretAAD(groupID, sessionID, resourceID string) []byte {
	return []byte("oac-srs:" + normGroup(groupID) + "|" + sessionID + "|" + resourceID)
}

func (s *SessionMetadataStore) effectiveMasterKey() []byte {
	if len(s.masterKey) == 32 {
		return s.masterKey
	}
	if s.vaults != nil && len(s.vaults.masterKey) == 32 {
		return s.vaults.masterKey
	}
	return nil
}

// SetMasterKey configures the 32-byte key used to encrypt session_resource_secrets.
func (s *SessionMetadataStore) SetMasterKey(masterKey []byte) error {
	if len(masterKey) != 32 {
		return fmt.Errorf("session metadata master key must be 32 bytes (got %d)", len(masterKey))
	}
	mk := make([]byte, 32)
	copy(mk, masterKey)
	s.masterKey = mk
	return nil
}

func insertGitRepoSecretTx(ctx context.Context, tx *sql.Tx, masterKey []byte, groupID, sessionID, resourceID, token string, now int64) error {
	if strings.TrimSpace(token) == "" {
		return nil
	}
	if len(masterKey) != 32 {
		return fmt.Errorf("session resource secret encryption requires 32-byte master key")
	}
	plain, err := json.Marshal(storedGitRepoSecret{AuthorizationToken: token})
	if err != nil {
		return err
	}
	encDEK, ct, err := sealDEKEnvelope(plain, masterKey, gitRepoSecretAAD(groupID, sessionID, resourceID))
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO session_resource_secrets
		 (resource_id, session_id, group_id, resource_type, encrypted_dek_b64, secret_ciphertext_b64, created_at, updated_at)
		 VALUES (?, ?, ?, 'github_repository', ?, ?, ?, ?)
		 ON DUPLICATE KEY UPDATE
		   encrypted_dek_b64 = VALUES(encrypted_dek_b64),
		   secret_ciphertext_b64 = VALUES(secret_ciphertext_b64),
		   updated_at = VALUES(updated_at)`,
		resourceID, sessionID, normGroup(groupID), encDEK, ct, now, now,
	)
	return err
}

func buildNormalizedGitRepoResource(idx int, item map[string]any, seenPaths map[string]struct{}, ts string) (SessionFileResource, string, error) {
	mp, verr := contracts.ValidateGitHubRepositoryResource(idx, item, seenPaths)
	if verr != nil {
		return SessionFileResource{}, "", verr
	}
	rawURL, _ := item["url"].(string)
	rawURL = strings.TrimSpace(rawURL)

	var checkoutRaw contracts.RawJSON
	if co, hasCO := item["checkout"]; hasCO && co != nil {
		b, merr := json.Marshal(co)
		if merr == nil && string(b) != "null" {
			checkoutRaw = contracts.RawJSON(b)
		}
	}
	tok, _ := item["authorization_token"].(string)
	hasAuth := strings.TrimSpace(tok) != ""
	resID := newRandomID("sesrsc")
	return SessionFileResource{
		ID:               resID,
		Type:             "github_repository",
		URL:              rawURL,
		Checkout:         checkoutRaw,
		HasAuthorization: hasAuth,
		MountPath:        mp,
		CreatedAt:        ts,
		UpdatedAt:        ts,
	}, tok, nil
}

// AddSessionGitHubResource attaches a github_repository resource to an existing active session.
// Plaintext authorization_token is encrypted in session_resource_secrets and stripped from resources_json.
func (s *SessionMetadataStore) AddSessionGitHubResource(ctx context.Context, groupID, sessionID string, rawObj map[string]any) (*SessionFileResource, error) {
	groupID = normGroup(groupID)
	var created SessionFileResource
	err := s.events.WithLockedTx(ctx, func(tx *sql.Tx, _ func(contracts.ThreadRef) (*EventTx, error)) error {
		now, err := s.nowMs(ctx)
		if err != nil {
			return err
		}
		var resStr sql.NullString
		var arch, del sql.NullInt64
		err = tx.QueryRowContext(ctx,
			`SELECT resources_json, archived_at, deleted_at FROM session_metadata WHERE session_id = ? AND group_id = ? FOR UPDATE`,
			sessionID, groupID,
		).Scan(&resStr, &arch, &del)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && del.Valid) {
			return &ThreadNotFoundError{Ref: contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}}
		}
		if err != nil {
			return err
		}
		if arch.Valid {
			return &InvalidInputError{Message: fmt.Sprintf("Session %s is archived.", sessionID)}
		}
		list := decodeSessionFileResources(contracts.RawJSON(resStr.String))
		seenPaths := make(map[string]struct{}, len(list))
		for _, existing := range list {
			if existing.MountPath != "" {
				seenPaths[existing.MountPath] = struct{}{}
			}
		}
		ts := formatISOMs(now)
		resItem, tok, verr := buildNormalizedGitRepoResource(0, rawObj, seenPaths, ts)
		if verr != nil {
			return verr
		}
		if strings.TrimSpace(tok) != "" {
			if err := insertGitRepoSecretTx(ctx, tx, s.effectiveMasterKey(), groupID, sessionID, resItem.ID, tok, now); err != nil {
				return err
			}
		}
		list = append(list, resItem)
		b, err := json.Marshal(list)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE session_metadata SET resources_json = ?, updated_at = ? WHERE session_id = ? AND group_id = ?`,
			string(b), now, sessionID, groupID,
		); err != nil {
			return err
		}
		created = resItem
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &created, nil
}

// ResolveSessionGitRepos resolves all github_repository mounts and tokens for SandboxSpec assembly.
func (s *SessionMetadataStore) ResolveSessionGitRepos(ctx context.Context, groupID, sessionID string) ([]contracts.SandboxGitRepoMount, error) {
	if s == nil {
		return nil, nil
	}
	groupID = normGroup(groupID)
	var resStr, vaultStr sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT resources_json, vault_ids_json FROM session_metadata WHERE session_id = ? AND group_id = ? AND deleted_at IS NULL`,
		sessionID, groupID,
	).Scan(&resStr, &vaultStr)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var vaultIDs []string
	_ = json.Unmarshal([]byte(vaultStr.String), &vaultIDs)
	return ResolveSessionGitReposTx(ctx, s.db, s.effectiveMasterKey(), s.vaults, groupID, sessionID, contracts.RawJSON(resStr.String), vaultIDs)
}

// ResolveSessionGitReposTx resolves github_repository mounts using the supplied querier (safe inside single-conn tx).
func ResolveSessionGitReposTx(
	ctx context.Context,
	q sqlQuerier,
	masterKey []byte,
	vaults *VaultStore,
	groupID, sessionID string,
	resourcesJSON contracts.RawJSON,
	vaultIDs []string,
) ([]contracts.SandboxGitRepoMount, error) {
	groupID = normGroup(groupID)
	if len(masterKey) != 32 && vaults != nil && len(vaults.masterKey) == 32 {
		masterKey = vaults.masterKey
	}
	resources := decodeSessionFileResources(resourcesJSON)
	var mounts []contracts.SandboxGitRepoMount
	for _, r := range resources {
		if r.Type != "github_repository" || strings.TrimSpace(r.URL) == "" {
			continue
		}
		m := contracts.SandboxGitRepoMount{
			ResourceID: r.ID,
			URL:        r.URL,
			MountPath:  r.MountPath,
		}
		if len(r.Checkout) > 0 && string(r.Checkout) != "null" {
			var co struct {
				Type string `json:"type"`
				Name string `json:"name"`
				SHA  string `json:"sha"`
			}
			if json.Unmarshal(r.Checkout, &co) == nil {
				switch co.Type {
				case "branch":
					m.Branch = co.Name
				case "commit":
					m.CommitSHA = co.SHA
				}
			}
		}

		// 1. Explicit encrypted token in session_resource_secrets
		var encDEK, ct string
		qErr := q.QueryRowContext(ctx,
			`SELECT encrypted_dek_b64, secret_ciphertext_b64
			 FROM session_resource_secrets
			 WHERE session_id = ? AND group_id = ? AND resource_id = ?`,
			sessionID, groupID, r.ID,
		).Scan(&encDEK, &ct)
		if qErr == nil {
			plain, decErr := openDEKEnvelope(encDEK, ct, masterKey, gitRepoSecretAAD(groupID, sessionID, r.ID))
			if decErr != nil {
				return nil, fmt.Errorf("decrypt github_repository secret %s: %w", r.ID, decErr)
			}
			var sec storedGitRepoSecret
			if json.Unmarshal(plain, &sec) == nil {
				m.Token = sec.AuthorizationToken
			}
		} else if !errors.Is(qErr, sql.ErrNoRows) {
			return nil, qErr
		}

		// 2. Vault fallback inside the same tx/querier
		if m.Token == "" && vaults != nil && len(vaultIDs) > 0 {
			if tok, verr := resolveGitTokenFromVaultsTx(ctx, q, vaults, groupID, vaultIDs, r.URL); verr == nil && tok != "" {
				m.Token = tok
			}
		}
		mounts = append(mounts, m)
	}
	return mounts, nil
}

func resolveGitTokenFromVaultsTx(ctx context.Context, q sqlQuerier, vaults *VaultStore, groupID string, vaultIDs []string, repoURL string) (string, error) {
	u, err := url.Parse(repoURL)
	if err != nil || u.Host == "" {
		return "", nil
	}
	repoOrigin := u.Scheme + "://" + u.Host + "/"
	// 1. static_bearer / mcp_oauth matching repo URL
	for _, rawVID := range vaultIDs {
		vid := strings.TrimSpace(rawVID)
		if vid == "" {
			continue
		}
		var archAt, delAt sql.NullInt64
		if vErr := q.QueryRowContext(ctx,
			`SELECT archived_at, deleted_at FROM vaults WHERE group_id = ? AND vault_id = ?`,
			groupID, vid,
		).Scan(&archAt, &delAt); vErr != nil || archAt.Valid || delAt.Valid {
			continue
		}
		rows, err := q.QueryContext(ctx,
			`SELECT credential_id, auth_type, public_auth_json, secret_ciphertext
			 FROM vault_credentials
			 WHERE group_id = ? AND vault_id = ? AND auth_type IN ('static_bearer', 'mcp_oauth')
			   AND deleted_at IS NULL AND archived_at IS NULL
			 ORDER BY created_at ASC, credential_id ASC`,
			groupID, vid,
		)
		if err != nil {
			return "", err
		}
		var found string
		for rows.Next() {
			var credID, authType, pubStr string
			var ct []byte
			if sErr := rows.Scan(&credID, &authType, &pubStr, &ct); sErr != nil {
				rows.Close()
				return "", sErr
			}
			var pub struct {
				MCPServerURL string `json:"mcp_server_url"`
			}
			if json.Unmarshal([]byte(pubStr), &pub) != nil || !mcpServerURLMatches(repoOrigin, pub.MCPServerURL) {
				continue
			}
			sec, decErr := vaults.openCredentialSecrets(groupID, vid, credID, ct)
			if decErr != nil {
				rows.Close()
				return "", decErr
			}
			tok := sec.Token
			if authType == "mcp_oauth" {
				tok = sec.AccessToken
			}
			if strings.TrimSpace(tok) != "" {
				found = tok
				break
			}
		}
		rows.Close()
		if found != "" {
			return found, nil
		}
	}

	// 2. Fallback: environment_variable vault secrets (GITHUB_TOKEN / GH_TOKEN / GIT_TOKEN)
	secrets, err := vaults.ResolveSandboxSecretsTx(ctx, q, groupID, vaultIDs)
	if err != nil {
		return "", err
	}
	for _, sec := range secrets {
		upper := strings.ToUpper(sec.EnvVar)
		if upper != "GITHUB_TOKEN" && upper != "GH_TOKEN" && upper != "GIT_TOKEN" {
			continue
		}
		if contracts.HostMatchesAllowList(u.Hostname(), sec.Allow) && strings.TrimSpace(sec.Value) != "" {
			return sec.Value, nil
		}
	}
	return "", nil
}
