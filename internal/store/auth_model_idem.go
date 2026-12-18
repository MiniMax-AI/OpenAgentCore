package store

import (
	"bytes"
	"container/list"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/modelinfo"
	"github.com/go-sql-driver/mysql"
	"golang.org/x/crypto/scrypt"
)

// -----------------------------------------------------------------------------
// ModelConfigStore (AES-256-GCM Two-Layer DEK Envelope Encryption)
// -----------------------------------------------------------------------------

type ModelConfigInput struct {
	GroupID       string            `json:"group_id,omitempty"`
	ModelAlias    string            `json:"model_alias"`
	ProviderType  string            `json:"provider_type"` // "anthropic-messages" | "openai-completions"
	UpstreamModel string            `json:"upstream_model"`
	BaseURL       string            `json:"base_url,omitempty"`
	APIKey        string            `json:"api_key"`
	ThinkingLevel string            `json:"thinking_level,omitempty"`
	Headers       map[string]string `json:"headers,omitempty"`
	Enabled       *bool             `json:"enabled,omitempty"`
	// What the administrator states about the model: which catalog model it is, and any
	// value of its record. A value left out keeps what is stored, and null clears it.
	CatalogModel json.RawMessage `json:"catalog_model,omitempty"`
	Info         json.RawMessage `json:"info,omitempty"`
}

type ModelConfigView struct {
	GroupID       string            `json:"group_id"`
	ModelAlias    string            `json:"model_alias"`
	ProviderType  string            `json:"provider_type"`
	UpstreamModel string            `json:"upstream_model"`
	BaseURL       string            `json:"base_url"`
	ThinkingLevel string            `json:"thinking_level"`
	Headers       map[string]string `json:"headers,omitempty"`
	Enabled       bool              `json:"enabled"`
	HasAPIKey     bool              `json:"has_api_key"`
	MaskedAPIKey  string            `json:"masked_api_key,omitempty"`
	CreatedAt     int64             `json:"created_at"`
	UpdatedAt     int64             `json:"updated_at"`
	// CatalogModel is the catalog model this is, "<provider>/<model>", and Info the model's
	// record, each value null while nobody has stated it.
	CatalogModel *string        `json:"catalog_model"`
	Info         modelinfo.Info `json:"info"`
}

// stored is the record as it is kept: with the catalog model in it.
func (v *ModelConfigView) stored() modelinfo.Info {
	info := v.Info
	info.CatalogModel = v.CatalogModel
	return info
}

type ModelConfigStore struct {
	db        *sql.DB
	masterKey []byte
	clock     func() int64
	admin     adminWorkspace
	info      *modelinfo.Resolver
}

// SetInfoResolver makes the store ask the model's endpoint and the catalog for a model's
// limits and prices when it is connected. Without one, a config holds only what the
// administrator states.
func (s *ModelConfigStore) SetInfoResolver(r *modelinfo.Resolver) { s.info = r }

// adminWorkspace finds the installation's admin workspace: the first workspace ever
// created, which is the first account's own. Its members administer the installation.
// It never changes once it exists, so it is looked up once.
type adminWorkspace struct {
	db *sql.DB
	id atomic.Pointer[string]
}

// ID returns "" while the installation has no workspace yet.
func (a *adminWorkspace) ID(ctx context.Context) (string, error) { return a.in(ctx, a.db) }

// in looks it up on q, for a caller inside a transaction.
func (a *adminWorkspace) in(ctx context.Context, q queryRunner) (string, error) {
	if id := a.id.Load(); id != nil {
		return *id, nil
	}
	var id string
	err := q.QueryRowContext(ctx,
		`SELECT group_id FROM local_groups ORDER BY created_at ASC, group_id ASC LIMIT 1`).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	a.id.Store(&id)
	return id, nil
}

func NewModelConfigStore(db *sql.DB, masterKey []byte, clock func() int64) (*ModelConfigStore, error) {
	if len(masterKey) != 32 {
		return nil, fmt.Errorf("master encryption key must be exactly 32 bytes (got %d)", len(masterKey))
	}
	mk := make([]byte, 32)
	copy(mk, masterKey)
	return &ModelConfigStore{db: db, masterKey: mk, clock: clock, admin: adminWorkspace{db: db}}, nil
}

// installGroup is the group a model config is stored under. Model configs belong to the
// installation, not to a workspace: they are kept under the admin workspace and every
// workspace reads the same ones. Static-key and http auth have no accounts and so no
// admin workspace; there each group keeps its own, as before.
func (s *ModelConfigStore) installGroup(ctx context.Context, groupID string) (string, error) {
	return s.installGroupIn(ctx, s.db, groupID)
}

func (s *ModelConfigStore) installGroupIn(ctx context.Context, q queryRunner, groupID string) (string, error) {
	admin, err := s.admin.in(ctx, q)
	if err != nil || admin != "" {
		return admin, err
	}
	return normGroup(groupID), nil
}

func (s *ModelConfigStore) nowMs(ctx context.Context) (int64, error) {
	if s.clock != nil {
		return s.clock(), nil
	}
	return queryDBNowMs(ctx, s.db)
}

func sealAESGCM(plaintext, key32, aad []byte) (string, error) {
	if len(key32) != 32 {
		return "", fmt.Errorf("encryption key must be 32 bytes")
	}
	block, err := aes.NewCipher(key32)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, plaintext, aad)
	return base64.StdEncoding.EncodeToString(sealed), nil
}

func openAESGCM(b64 string, key32, aad []byte) ([]byte, error) {
	if len(key32) != 32 {
		return nil, fmt.Errorf("decryption key must be 32 bytes")
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(key32)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ns := gcm.NonceSize()
	if len(raw) < ns+gcm.Overhead() {
		return nil, fmt.Errorf("ciphertext too short")
	}
	return gcm.Open(nil, raw[:ns], raw[ns:], aad)
}

func maskSecret(secret string) string {
	if secret == "" {
		return ""
	}
	if len(secret) <= 10 {
		return "******"
	}
	return secret[:3] + "..." + secret[len(secret)-4:]
}

func validModelAddress(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return false
	}
	// url.Parse lets "host:80:80" through as a hostname with a colon in it.
	if strings.Contains(u.Hostname(), ":") && !strings.HasPrefix(u.Host, "[") {
		return false
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return false
		}
	}
	return true
}

func (s *ModelConfigStore) Put(ctx context.Context, groupID string, in ModelConfigInput) (*ModelConfigView, error) {
	groupID, err := s.installGroup(ctx, groupID)
	if err != nil {
		return nil, err
	}
	alias := strings.TrimSpace(in.ModelAlias)
	if alias == "" {
		return nil, &InvalidInputError{Message: "model_alias is required"}
	}
	var info modelinfo.Info
	thinkingNamed := strings.TrimSpace(in.ThinkingLevel)
	// An update keeps the stored value of every field the request leaves out. Without
	// this a body naming one field would reset the protocol and the address and turn a
	// disabled config back on.
	cur, err := s.Get(ctx, groupID, alias)
	// A stored address is only checked when the request changes it, so a config saved
	// before addresses were validated can still be disabled or get a new key.
	checkAddress := err != nil || strings.TrimSpace(in.BaseURL) != ""
	var missing *contracts.ValidationError
	switch {
	case err == nil:
		info = cur.stored()
		if in.ProviderType == "" {
			in.ProviderType = cur.ProviderType
		}
		if in.UpstreamModel == "" {
			in.UpstreamModel = cur.UpstreamModel
		}
		if in.BaseURL == "" {
			in.BaseURL = cur.BaseURL
		}
		if in.ThinkingLevel == "" {
			in.ThinkingLevel = cur.ThinkingLevel
		}
		if in.Headers == nil {
			in.Headers = cur.Headers
		}
		if in.Enabled == nil {
			in.Enabled = &cur.Enabled
		}
	case !errors.As(err, &missing):
		return nil, err
	case alias == "discover":
		// POST /model_configs/discover lists an endpoint's models.
		return nil, &InvalidInputError{Message: "model_alias discover is taken by the API; choose another"}
	}
	if strings.TrimSpace(in.UpstreamModel) == "" {
		return nil, &InvalidInputError{Message: "upstream_model is required"}
	}
	in.BaseURL = strings.TrimSpace(in.BaseURL)
	if checkAddress && !validModelAddress(in.BaseURL) {
		return nil, &InvalidInputError{Message: "base_url must be an http or https address, such as https://api.example.com/v1"}
	}
	provider := strings.TrimSpace(in.ProviderType)
	if provider == "" {
		provider = string(contracts.ModelProtocolAnthropicMessages)
	}
	if provider != string(contracts.ModelProtocolAnthropicMessages) && provider != string(contracts.ModelProtocolOpenAICompletions) {
		return nil, &InvalidInputError{Message: fmt.Sprintf("unsupported provider_type %q", provider)}
	}
	thinking := strings.TrimSpace(in.ThinkingLevel)
	if thinking == "" {
		thinking = "medium"
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	// What was pulled describes the model the config pointed at. It is pulled again for a
	// new config, a new address or model, and a new key, which may open the endpoint.
	repointed := cur != nil && (cur.UpstreamModel != in.UpstreamModel || cur.BaseURL != in.BaseURL || cur.ProviderType != provider)
	if repointed {
		info.DropPulled()
	}
	was := info.CatalogModel
	if err := info.Set(in.Info); err != nil {
		return nil, &InvalidInputError{Message: err.Error()}
	}
	if raw := in.CatalogModel; raw != nil {
		if string(raw) == `""` {
			raw = json.RawMessage(`null`)
		}
		if err := info.Set(json.RawMessage(`{"catalog_model":` + string(raw) + `}`)); err != nil {
			return nil, &InvalidInputError{Message: err.Error()}
		}
	}
	renamed := (was == nil) != (info.CatalogModel == nil) || (was != nil && *was != *info.CatalogModel)
	// A model that lists its thinking levels is given one of them. A level stored before
	// the list was known stays until it is changed.
	if levels := info.EffortValues(); levels != nil && thinkingNamed != "" && thinkingNamed != "off" &&
		(cur == nil || cur.ThinkingLevel != thinkingNamed) && !slices.Contains(levels, thinkingNamed) {
		return nil, &InvalidInputError{Message: fmt.Sprintf("thinking_level %q is not one this model lists: off, %s", thinkingNamed, strings.Join(levels, ", "))}
	}
	infoJSON, err := json.Marshal(info)
	if err != nil {
		return nil, err
	}
	pull := func() (*ModelConfigView, error) {
		if s.info != nil && (cur == nil || repointed || renamed || in.APIKey != "") {
			s.pullInfo(ctx, groupID, alias)
		}
		return s.Get(ctx, groupID, alias)
	}

	var encDEK, apiKeyCipher string
	if in.APIKey != "" {
		dek := make([]byte, 32)
		if _, err := rand.Read(dek); err != nil {
			return nil, err
		}
		aad := []byte(groupID + ":" + alias)
		var err error
		encDEK, err = sealAESGCM(dek, s.masterKey, aad)
		if err != nil {
			return nil, err
		}
		apiKeyCipher, err = sealAESGCM([]byte(in.APIKey), dek, aad)
		if err != nil {
			return nil, err
		}
	}

	headersJSON := "{}"
	if len(in.Headers) > 0 {
		hb, err := json.Marshal(in.Headers)
		if err != nil {
			return nil, err
		}
		headersJSON = string(hb)
	}

	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	enInt := 0
	if enabled {
		enInt = 1
	}

	if in.APIKey == "" && cur != nil {
		// An update that names no key keeps the stored one.
		if _, err := s.db.ExecContext(ctx,
			`UPDATE model_configs
			 SET provider_type = ?, upstream_model = ?, base_url = ?, thinking_level = ?,
			     extra_headers_json = ?, enabled = ?, info_json = ?, updated_at = ?
			 WHERE group_id = ? AND model_alias = ?`,
			provider, in.UpstreamModel, in.BaseURL, thinking, headersJSON, enInt, string(infoJSON), now, groupID, alias,
		); err != nil {
			return nil, err
		}
		return pull()
	}

	if _, err := s.db.ExecContext(ctx,
		`INSERT INTO model_configs
		 (group_id, model_alias, provider_type, upstream_model, base_url,
		  encrypted_dek_b64, api_key_ciphertext_b64, thinking_level, extra_headers_json,
		  enabled, info_json, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON DUPLICATE KEY UPDATE
		   provider_type = VALUES(provider_type),
		   upstream_model = VALUES(upstream_model),
		   base_url = VALUES(base_url),
		   encrypted_dek_b64 = VALUES(encrypted_dek_b64),
		   api_key_ciphertext_b64 = VALUES(api_key_ciphertext_b64),
		   thinking_level = VALUES(thinking_level),
		   extra_headers_json = VALUES(extra_headers_json),
		   enabled = VALUES(enabled),
		   info_json = VALUES(info_json),
		   updated_at = VALUES(updated_at)`,
		groupID, alias, provider, in.UpstreamModel, in.BaseURL,
		encDEK, apiKeyCipher, thinking, headersJSON, enInt, string(infoJSON), now, now,
	); err != nil {
		return nil, err
	}
	return pull()
}

// pullInfo asks the model's endpoint and the catalog about the model and keeps what they
// say beside what the administrator stated. It is best effort: a source that does not
// answer in time changes nothing.
func (s *ModelConfigStore) pullInfo(ctx context.Context, groupID, alias string) {
	cfg, err := s.driverConfig(ctx, groupID, alias, false)
	if err != nil {
		return
	}
	cur, err := s.Get(ctx, groupID, alias)
	if err != nil {
		return
	}
	// A catalog model the administrator named is looked up; any other is worked out again.
	var named *string
	if cur.Info.Source["catalog_model"] == modelinfo.FromManual {
		named = cur.CatalogModel
	}
	endpoint, catalog := s.info.Pull(ctx, modelinfo.Endpoint{
		Protocol: string(cfg.API), BaseURL: cfg.BaseURL, APIKey: cfg.APIKey, Headers: cfg.Headers,
	}, cfg.Model, named)
	if endpoint == nil && catalog == nil {
		return
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return
	}
	defer func() { _ = tx.Rollback() }()
	var raw sql.NullString
	// The answers are about the model that was asked for; a config changed meanwhile is left.
	if err := tx.QueryRowContext(ctx,
		`SELECT info_json FROM model_configs
		 WHERE group_id = ? AND model_alias = ? AND upstream_model = ? AND base_url = ? AND provider_type = ? FOR UPDATE`,
		groupID, alias, cfg.Model, cfg.BaseURL, string(cfg.API),
	).Scan(&raw); err != nil {
		return
	}
	var info modelinfo.Info
	_ = json.Unmarshal([]byte(raw.String), &info)
	if endpoint != nil {
		info.Fill(*endpoint, modelinfo.FromEndpoint)
	}
	if catalog != nil {
		info.Fill(*catalog, modelinfo.FromCatalog)
	}
	infoJSON, err := json.Marshal(info)
	if err != nil {
		return
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE model_configs SET info_json = ? WHERE group_id = ? AND model_alias = ?`,
		string(infoJSON), groupID, alias,
	); err == nil {
		_ = tx.Commit()
	}
}

// Refresh pulls a model's information again.
func (s *ModelConfigStore) Refresh(ctx context.Context, groupID, modelAlias string) (*ModelConfigView, error) {
	groupID, err := s.installGroup(ctx, groupID)
	if err != nil {
		return nil, err
	}
	if _, err := s.Get(ctx, groupID, modelAlias); err != nil {
		return nil, err
	}
	if s.info != nil {
		s.pullInfo(ctx, groupID, modelAlias)
	}
	return s.Get(ctx, groupID, modelAlias)
}

// Discover lists the models served at an address, with what is known of each. An endpoint
// that gives no list is not an error, since a model can be connected without one: the
// list is empty and reason says why.
func (s *ModelConfigStore) Discover(ctx context.Context, in ModelConfigInput) (models []modelinfo.Model, reason string, err error) {
	in.BaseURL = strings.TrimSpace(in.BaseURL)
	if !validModelAddress(in.BaseURL) {
		return nil, "", &InvalidInputError{Message: "base_url must be an http or https address, such as https://api.example.com/v1"}
	}
	if in.ProviderType != string(contracts.ModelProtocolAnthropicMessages) && in.ProviderType != string(contracts.ModelProtocolOpenAICompletions) {
		return nil, "", &InvalidInputError{Message: fmt.Sprintf("unsupported provider_type %q", in.ProviderType)}
	}
	if s.info == nil {
		return []modelinfo.Model{}, "", nil
	}
	models, err = s.info.Discover(ctx, modelinfo.Endpoint{Protocol: in.ProviderType, BaseURL: in.BaseURL, APIKey: in.APIKey, Headers: in.Headers})
	if err != nil {
		return []modelinfo.Model{}, err.Error(), nil
	}
	return models, "", nil
}

// SearchCatalog finds catalog models by the words of q.
func (s *ModelConfigStore) SearchCatalog(ctx context.Context, q string) []modelinfo.Match {
	if s.info == nil {
		return []modelinfo.Match{}
	}
	return s.info.Search(ctx, q, 20)
}

// costOf is the price of a model, nil when it has none or is not connected.
func (s *ModelConfigStore) costOf(ctx context.Context, q queryRunner, groupID, modelAlias string) *modelinfo.Cost {
	if s == nil || modelAlias == "" {
		return nil
	}
	groupID, err := s.installGroupIn(ctx, q, groupID)
	if err != nil {
		return nil
	}
	var raw sql.NullString
	var info modelinfo.Info
	if err := q.QueryRowContext(ctx,
		`SELECT info_json FROM model_configs WHERE group_id = ? AND model_alias = ?`, groupID, modelAlias,
	).Scan(&raw); err != nil || json.Unmarshal([]byte(raw.String), &info) != nil {
		return nil
	}
	return info.Cost
}

func (s *ModelConfigStore) scanRow(row interface{ Scan(...any) error }) (ModelConfigView, string, string, error) {
	var v ModelConfigView
	var encDEK, cipherKey string
	var hdrRaw, infoRaw sql.NullString
	var enInt int
	err := row.Scan(
		&v.GroupID, &v.ModelAlias, &v.ProviderType, &v.UpstreamModel, &v.BaseURL,
		&encDEK, &cipherKey, &v.ThinkingLevel, &hdrRaw, &enInt, &v.CreatedAt, &v.UpdatedAt, &infoRaw,
	)
	if err != nil {
		return v, "", "", err
	}
	v.Enabled = enInt != 0
	_ = json.Unmarshal([]byte(infoRaw.String), &v.Info)
	v.CatalogModel = v.Info.Lift()
	if hdrRaw.Valid && hdrRaw.String != "" && hdrRaw.String != "null" {
		_ = json.Unmarshal([]byte(hdrRaw.String), &v.Headers)
	}
	v.HasAPIKey = cipherKey != "" && encDEK != ""
	if v.HasAPIKey {
		aad := []byte(v.GroupID + ":" + v.ModelAlias)
		if dek, err := openAESGCM(encDEK, s.masterKey, aad); err == nil {
			if plain, err := openAESGCM(cipherKey, dek, aad); err == nil {
				v.MaskedAPIKey = maskSecret(string(plain))
			}
		}
	}
	return v, encDEK, cipherKey, nil
}

func (s *ModelConfigStore) Get(ctx context.Context, groupID, modelAlias string) (*ModelConfigView, error) {
	groupID, err := s.installGroup(ctx, groupID)
	if err != nil {
		return nil, err
	}
	v, _, _, err := s.scanRow(s.db.QueryRowContext(ctx,
		`SELECT group_id, model_alias, provider_type, upstream_model, base_url,
		        encrypted_dek_b64, api_key_ciphertext_b64, thinking_level, extra_headers_json,
		        enabled, created_at, updated_at, info_json
		 FROM model_configs WHERE group_id = ? AND model_alias = ?`,
		groupID, modelAlias,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, newValidationErr(http.StatusNotFound, contracts.ErrorTypeNotFound, fmt.Sprintf("No model_config %s.", modelAlias))
	}
	if err != nil {
		return nil, err
	}
	return &v, nil
}

func (s *ModelConfigStore) List(ctx context.Context, groupID string) ([]ModelConfigView, error) {
	groupID, err := s.installGroup(ctx, groupID)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT group_id, model_alias, provider_type, upstream_model, base_url,
		        encrypted_dek_b64, api_key_ciphertext_b64, thinking_level, extra_headers_json,
		        enabled, created_at, updated_at, info_json
		 FROM model_configs WHERE group_id = ? ORDER BY model_alias ASC`,
		groupID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ModelConfigView
	for rows.Next() {
		v, _, _, err := s.scanRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *ModelConfigStore) Delete(ctx context.Context, groupID, modelAlias string) error {
	groupID, err := s.installGroup(ctx, groupID)
	if err != nil {
		return err
	}
	res, err := s.db.ExecContext(ctx,
		`DELETE FROM model_configs WHERE group_id = ? AND model_alias = ?`,
		groupID, modelAlias,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return newValidationErr(http.StatusNotFound, contracts.ErrorTypeNotFound, fmt.Sprintf("No model_config %s.", modelAlias))
	}
	return nil
}

// ResolveDriverLLMConfig decrypts the enabled model_config a session in groupID runs with.
func (s *ModelConfigStore) ResolveDriverLLMConfig(ctx context.Context, groupID, modelAlias string) (contracts.DriverLLMConfig, error) {
	return s.driverConfig(ctx, groupID, modelAlias, true)
}

func (s *ModelConfigStore) driverConfig(ctx context.Context, groupID, modelAlias string, enabledOnly bool) (contracts.DriverLLMConfig, error) {
	groupID, err := s.installGroup(ctx, groupID)
	if err != nil {
		return contracts.DriverLLMConfig{}, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT group_id, model_alias, provider_type, upstream_model, base_url,
		        encrypted_dek_b64, api_key_ciphertext_b64, thinking_level, extra_headers_json,
		        enabled, created_at, updated_at, info_json
		 FROM model_configs
		 WHERE group_id = ? AND model_alias = ? AND (enabled = 1 OR ?)`,
		groupID, modelAlias, !enabledOnly,
	)
	if err != nil {
		return contracts.DriverLLMConfig{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		return contracts.DriverLLMConfig{}, newValidationErr(http.StatusNotFound, contracts.ErrorTypeNotFound, fmt.Sprintf("No enabled model_config for alias %q.", modelAlias))
	}
	v, encDEK, cipherKey, err := s.scanRow(rows)
	if err != nil {
		return contracts.DriverLLMConfig{}, err
	}
	// A config saved without a key, for an endpoint that asks for none, has nothing to decrypt.
	var plainKey []byte
	if v.HasAPIKey {
		aad := []byte(v.GroupID + ":" + v.ModelAlias)
		dek, err := openAESGCM(encDEK, s.masterKey, aad)
		if err != nil {
			return contracts.DriverLLMConfig{}, fmt.Errorf("decrypt model_config DEK: %w", err)
		}
		if plainKey, err = openAESGCM(cipherKey, dek, aad); err != nil {
			return contracts.DriverLLMConfig{}, fmt.Errorf("decrypt model_config API key: %w", err)
		}
	}
	cfg := contracts.DriverLLMConfig{
		BaseURL:       driverBaseURL(contracts.ModelProtocol(v.ProviderType), v.BaseURL),
		APIKey:        string(plainKey),
		Model:         v.UpstreamModel,
		API:           contracts.ModelProtocol(v.ProviderType),
		ThinkingLevel: v.ThinkingLevel,
		Headers:       v.Headers,
	}
	// A limit nobody stated is left out, and the harness keeps its own.
	if l := v.Info.Limit; l != nil && l.Context != nil {
		cfg.ContextWindow = int(*l.Context)
	}
	if l := v.Info.Limit; l != nil && l.Output != nil {
		cfg.MaxTokens = int(*l.Output)
	}
	if m := v.Info.Modalities; m != nil && len(m.Input) > 0 {
		cfg.InputModalities = append([]string(nil), m.Input...)
	}
	// The harness asks a model to think when it is given a thinking level, whichever it
	// is. A model said not to reason is given none, and neither is one whose level is off,
	// or none where the model lists that.
	if r := v.Info.Reasoning; v.ThinkingLevel == "off" || v.ThinkingLevel == "none" || (r != nil && !*r) {
		cfg.ThinkingLevel = ""
	}
	return cfg, nil
}

// driverBaseURL gives a driver a model's base URL in the form docs/contracts.md documents for its
// protocol, so every engine calls the same address: an openai-completions base URL ends in its
// API version, /v1 when it names none, and an anthropic-messages one does not end in /v1. A
// trailing slash is dropped. Nothing else in the URL changes, so a provider whose path names
// another version (/api/v3, /v1beta/openai) is called as saved.
func driverBaseURL(protocol contracts.ModelProtocol, baseURL string) string {
	u, err := url.Parse(strings.TrimSpace(baseURL))
	if err != nil || u.Host == "" {
		return baseURL
	}
	u.Path = strings.TrimRight(u.Path, "/")
	if protocol == contracts.ModelProtocolOpenAICompletions {
		if !slices.ContainsFunc(strings.Split(u.Path, "/"), apiVersion.MatchString) {
			u.Path += "/v1"
		}
	} else {
		u.Path = strings.TrimSuffix(u.Path, "/v1")
	}
	u.RawPath = ""
	return u.String()
}

// apiVersion is a path segment that names an API version: v1, v4, v1beta.
var apiVersion = regexp.MustCompile(`^v[0-9]+[a-z0-9]*$`)

// -----------------------------------------------------------------------------
// IdempotencyStore (24h TTL per group + method + path + key)
// -----------------------------------------------------------------------------

const idempotencyTTLMs int64 = 24 * 60 * 60 * 1000

type IdempotencyBeginResult struct {
	Acquired    bool
	Replayed    bool
	ClaimToken  string
	StatusCode  int
	ContentType string
	Body        []byte
}

type IdempotencyStore struct {
	db    *sql.DB
	clock func() int64
}

func NewIdempotencyStore(db *sql.DB, clock func() int64) *IdempotencyStore {
	return &IdempotencyStore{db: db, clock: clock}
}

func (s *IdempotencyStore) nowMs(ctx context.Context) (int64, error) {
	if s.clock != nil {
		return s.clock(), nil
	}
	return queryDBNowMs(ctx, s.db)
}

func newIdemClaimToken() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return "idem_" + hex.EncodeToString(b[:]), nil
}

// Begin claims the key for a new request, replays a finished one, or refuses: 400 when the
// key was used for a different request, 409 while the first request is still running.
func (s *IdempotencyStore) Begin(ctx context.Context, groupID, method, path, key, reqSHA256 string) (*IdempotencyBeginResult, error) {
	return s.BeginWait(ctx, groupID, method, path, key, reqSHA256, 0)
}

// BeginWait is Begin for a caller that can wait: while the first request is still running
// it waits up to wait for it to finish and then replays its answer. A duplicate sent
// because the first seemed lost then gets the answer, not an error to retry on.
func (s *IdempotencyStore) BeginWait(ctx context.Context, groupID, method, path, key, reqSHA256 string, wait time.Duration) (*IdempotencyBeginResult, error) {
	groupID = normGroup(groupID)
	deadline := time.Now().Add(wait)
	for freed := 0; ; {
		res, held, err := s.beginOnce(ctx, groupID, method, path, key, reqSHA256)
		if err != nil || held == idemSettled {
			return res, err
		}
		if held == idemFreed && freed < 2 {
			freed++
			continue
		}
		if !time.Now().Before(deadline) {
			return nil, newValidationErr(http.StatusConflict, contracts.ErrorTypeConflict, "A request with this Idempotency-Key is currently in progress.")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// What beginOnce found: the key settled (claimed, replayed or refused), held by a request
// that has not finished, or given up by its holder between the insert and the read.
const (
	idemSettled = iota
	idemRunning
	idemFreed
)

func (s *IdempotencyStore) beginOnce(ctx context.Context, groupID, method, path, key, reqSHA256 string) (res *IdempotencyBeginResult, held int, err error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, idemSettled, err
	}
	defer func() { _ = tx.Rollback() }()

	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, idemSettled, err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM idempotency_keys
		 WHERE group_id = ? AND method = ? AND path = ? AND idempotency_key = ?
		   AND (expires_at <= ? OR (state = 'in_progress' AND created_at <= ?))`,
		groupID, method, path, key, now, now-60_000,
	); err != nil {
		return nil, idemSettled, err
	}

	claimToken, err := newIdemClaimToken()
	if err != nil {
		return nil, idemSettled, err
	}
	ins, err := tx.ExecContext(ctx,
		`INSERT IGNORE INTO idempotency_keys
		 (group_id, method, path, idempotency_key, request_sha256, response_content_type, state, created_at, expires_at)
		 VALUES (?, ?, ?, ?, ?, ?, 'in_progress', ?, ?)`,
		groupID, method, path, key, reqSHA256, claimToken, now, now+idempotencyTTLMs,
	)
	if err != nil {
		return nil, idemSettled, err
	}
	if n, _ := ins.RowsAffected(); n > 0 {
		if err := tx.Commit(); err != nil {
			return nil, idemSettled, err
		}
		return &IdempotencyBeginResult{Acquired: true, ClaimToken: claimToken}, idemSettled, nil
	}

	var storedSHA, state, ctype string
	var statusCode int
	var respBody sql.NullString
	err = tx.QueryRowContext(ctx,
		`SELECT request_sha256, state, status_code, response_content_type, response_body
		 FROM idempotency_keys
		 WHERE group_id = ? AND method = ? AND path = ? AND idempotency_key = ? FOR UPDATE`,
		groupID, method, path, key,
	).Scan(&storedSHA, &state, &statusCode, &ctype, &respBody)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, idemFreed, nil
	}
	if err != nil {
		return nil, idemSettled, err
	}
	if err := tx.Commit(); err != nil {
		return nil, idemSettled, err
	}
	if storedSHA != reqSHA256 {
		return nil, idemSettled, newValidationErr(http.StatusBadRequest, contracts.ErrorTypeInvalidRequest, "Idempotency-Key reused with a different request payload.")
	}
	if state != "completed" {
		return nil, idemRunning, nil
	}
	return &IdempotencyBeginResult{
		Replayed:    true,
		StatusCode:  statusCode,
		ContentType: ctype,
		Body:        []byte(respBody.String),
	}, idemSettled, nil
}

func (s *IdempotencyStore) Complete(ctx context.Context, groupID, method, path, key string, statusCode int, contentType string, body []byte) error {
	return s.CompleteClaimed(ctx, groupID, method, path, key, "", statusCode, contentType, body)
}

func (s *IdempotencyStore) CompleteClaimed(ctx context.Context, groupID, method, path, key, claimToken string, statusCode int, contentType string, body []byte) error {
	groupID = normGroup(groupID)
	if contentType == "" {
		contentType = "application/json"
	}
	if claimToken != "" {
		_, err := s.db.ExecContext(ctx,
			`UPDATE idempotency_keys
			 SET state = 'completed', status_code = ?, response_content_type = ?, response_body = ?
			 WHERE group_id = ? AND method = ? AND path = ? AND idempotency_key = ? AND state = 'in_progress' AND response_content_type = ?`,
			statusCode, contentType, string(body), groupID, method, path, key, claimToken,
		)
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE idempotency_keys
		 SET state = 'completed', status_code = ?, response_content_type = ?, response_body = ?
		 WHERE group_id = ? AND method = ? AND path = ? AND idempotency_key = ? AND state = 'in_progress'`,
		statusCode, contentType, string(body), groupID, method, path, key,
	)
	return err
}

func (s *IdempotencyStore) Abort(ctx context.Context, groupID, method, path, key string) error {
	return s.AbortClaimed(ctx, groupID, method, path, key, "")
}

func (s *IdempotencyStore) AbortClaimed(ctx context.Context, groupID, method, path, key, claimToken string) error {
	groupID = normGroup(groupID)
	if claimToken != "" {
		_, err := s.db.ExecContext(ctx,
			`DELETE FROM idempotency_keys
			 WHERE group_id = ? AND method = ? AND path = ? AND idempotency_key = ? AND state = 'in_progress' AND response_content_type = ?`,
			groupID, method, path, key, claimToken,
		)
		return err
	}
	_, err := s.db.ExecContext(ctx,
		`DELETE FROM idempotency_keys
		 WHERE group_id = ? AND method = ? AND path = ? AND idempotency_key = ? AND state = 'in_progress'`,
		groupID, method, path, key,
	)
	return err
}

// -----------------------------------------------------------------------------
// AuthContextMetadata & Pluggable AuthProviders (Builtin, StaticKey, HTTP)
// -----------------------------------------------------------------------------

type HTTPAuthRequestMeta struct {
	Scheme   string              // "api_key" | "bearer" | "cookie"
	Method   string
	Path     string
	ClientIP string
	Headers  map[string][]string // already sanitized of forged identity headers
}

type authMetaContextKey struct{}

func WithHTTPAuthMeta(ctx context.Context, meta HTTPAuthRequestMeta) context.Context {
	return context.WithValue(ctx, authMetaContextKey{}, meta)
}

func HTTPAuthMetaFromContext(ctx context.Context) (HTTPAuthRequestMeta, bool) {
	v, ok := ctx.Value(authMetaContextKey{}).(HTTPAuthRequestMeta)
	return v, ok
}

func authErr401(msg string) *contracts.ValidationError {
	return newValidationErr(http.StatusUnauthorized, contracts.ErrorTypeAuthentication, msg)
}

func authErr403(msg string) *contracts.ValidationError {
	return newValidationErr(http.StatusForbidden, contracts.ErrorTypePermission, msg)
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// BuiltinAuthProvider implements local_users + local_groups + local_api_keys authentication.
type BuiltinAuthProvider struct {
	db          *sql.DB
	tokenSecret []byte
	tokenTTL    time.Duration
	clock       func() int64
	admin       adminWorkspace
}

func NewBuiltinAuthProvider(db *sql.DB, tokenSecret []byte, clock func() int64) (*BuiltinAuthProvider, error) {
	if len(tokenSecret) < 16 {
		return nil, fmt.Errorf("builtin auth tokenSecret must be at least 16 bytes")
	}
	sec := make([]byte, len(tokenSecret))
	copy(sec, tokenSecret)
	return &BuiltinAuthProvider{
		db:          db,
		tokenSecret: sec,
		tokenTTL:    7 * 24 * time.Hour,
		clock:       clock,
		admin:       adminWorkspace{db: db},
	}, nil
}

func (p *BuiltinAuthProvider) Name() string { return "builtin" }

func (p *BuiltinAuthProvider) nowMs(ctx context.Context) (int64, error) {
	if p.clock != nil {
		return p.clock(), nil
	}
	return queryDBNowMs(ctx, p.db)
}

func hashPasswordScrypt(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	dk, err := scrypt.Key([]byte(password), salt, 16384, 8, 1, 32)
	if err != nil {
		return "", err
	}
	return "scrypt$" + hex.EncodeToString(salt) + "$" + hex.EncodeToString(dk), nil
}

func verifyPasswordScrypt(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 3 || parts[0] != "scrypt" {
		return false
	}
	salt, err1 := hex.DecodeString(parts[1])
	want, err2 := hex.DecodeString(parts[2])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	got, err := scrypt.Key([]byte(password), salt, 16384, 8, 1, len(want))
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(got, want) == 1
}

type builtinSessionClaims struct {
	UserID     string `json:"uid"`
	Email      string `json:"email"`
	SessionVer int    `json:"ver"`
	ExpMs      int64  `json:"exp"`
}

func (p *BuiltinAuthProvider) mintSessionToken(claims builtinSessionClaims) (string, error) {
	b, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	payload := base64.RawURLEncoding.EncodeToString(b)
	mac := hmac.New(sha256.New, p.tokenSecret)
	mac.Write([]byte(payload))
	sig := hex.EncodeToString(mac.Sum(nil))
	return "sess." + payload + "." + sig, nil
}

func (p *BuiltinAuthProvider) parseSessionToken(token string, nowMs int64) (*builtinSessionClaims, bool) {
	if !strings.HasPrefix(token, "sess.") {
		return nil, false
	}
	rest := strings.TrimPrefix(token, "sess.")
	dot := strings.IndexByte(rest, '.')
	if dot <= 0 {
		return nil, false
	}
	payload, sigHex := rest[:dot], rest[dot+1:]
	sig, err := hex.DecodeString(sigHex)
	if err != nil {
		return nil, false
	}
	mac := hmac.New(sha256.New, p.tokenSecret)
	mac.Write([]byte(payload))
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, false
	}
	var claims builtinSessionClaims
	if err := json.Unmarshal(raw, &claims); err != nil {
		return nil, false
	}
	if claims.ExpMs > 0 && nowMs > claims.ExpMs {
		return nil, false
	}
	return &claims, claims.UserID != ""
}

type BuiltinUserInfo struct {
	UserID     string `json:"user_id"`
	Email      string `json:"email"`
	GroupID    string `json:"group_id"`
	SessionVer int    `json:"session_ver"`
}

// CreateUser registers a local user and its first space, and returns a signed session token.
// The space is named after the account: the part of the email before the @.
func (p *BuiltinAuthProvider) CreateUser(ctx context.Context, email, password, defaultGroupID string) (*BuiltinUserInfo, string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	groupName, _, _ := strings.Cut(email, "@")
	if groupName == "" || len(groupName) > 128 || len(password) < 6 {
		return nil, "", &InvalidInputError{Message: "valid email and password (min 6 chars) are required"}
	}
	hash, err := hashPasswordScrypt(password)
	if err != nil {
		return nil, "", err
	}
	now, err := p.nowMs(ctx)
	if err != nil {
		return nil, "", err
	}
	userID := newRandomID("usr")
	groupID := strings.TrimSpace(defaultGroupID)
	if groupID == "" {
		groupID = newRandomID("grp")
	}

	tx, err := p.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return nil, "", err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO local_users (user_id, email, password_hash, status, session_ver, created_at, updated_at)
		 VALUES (?, ?, ?, 'active', 1, ?, ?)`,
		userID, email, hash, now, now,
	); err != nil {
		var myErr *mysql.MySQLError
		if errors.As(err, &myErr) && myErr.Number == 1062 {
			return nil, "", newValidationErr(http.StatusConflict, contracts.ErrorTypeConflict, "email already registered")
		}
		return nil, "", err
	}
	var grpExists int
	if gErr := tx.QueryRowContext(ctx, `SELECT 1 FROM local_groups WHERE group_id = ? LIMIT 1 FOR UPDATE`, groupID).Scan(&grpExists); gErr == nil {
		return nil, "", newValidationErr(http.StatusConflict, contracts.ErrorTypeConflict, fmt.Sprintf("group %s already exists", groupID))
	} else if !errors.Is(gErr, sql.ErrNoRows) {
		return nil, "", gErr
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO local_groups (group_id, user_id, group_name, role, status, created_at, updated_at)
		 VALUES (?, ?, ?, 'owner', 'active', ?, ?)`,
		groupID, userID, groupName, now, now,
	); err != nil {
		return nil, "", err
	}
	if err := tx.Commit(); err != nil {
		return nil, "", err
	}
	committed = true

	tok, err := p.mintSessionToken(builtinSessionClaims{
		UserID:     userID,
		Email:      email,
		SessionVer: 1,
		ExpMs:      now + p.tokenTTL.Milliseconds(),
	})
	if err != nil {
		return nil, "", err
	}
	return &BuiltinUserInfo{UserID: userID, Email: email, GroupID: groupID, SessionVer: 1}, tok, nil
}

// HasUsers reports whether any account exists, so a fresh install can open on sign-up.
func (p *BuiltinAuthProvider) HasUsers(ctx context.Context) (bool, error) {
	var one int
	err := p.db.QueryRowContext(ctx, `SELECT 1 FROM local_users LIMIT 1`).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (p *BuiltinAuthProvider) Login(ctx context.Context, email, password string) (*BuiltinUserInfo, string, error) {
	email = strings.ToLower(strings.TrimSpace(email))
	var userID, hash, status string
	var sessionVer int
	err := p.db.QueryRowContext(ctx,
		`SELECT user_id, password_hash, status, session_ver FROM local_users WHERE email = ?`,
		email,
	).Scan(&userID, &hash, &status, &sessionVer)
	if errors.Is(err, sql.ErrNoRows) || !verifyPasswordScrypt(password, hash) {
		return nil, "", authErr401("Invalid email or password.")
	}
	if err != nil {
		return nil, "", err
	}
	if status != "active" {
		return nil, "", authErr403("User account is disabled.")
	}
	var groupID string
	_ = p.db.QueryRowContext(ctx,
		`SELECT group_id FROM local_groups WHERE user_id = ? AND status = 'active' ORDER BY created_at ASC LIMIT 1`,
		userID,
	).Scan(&groupID)

	now, err := p.nowMs(ctx)
	if err != nil {
		return nil, "", err
	}
	tok, err := p.mintSessionToken(builtinSessionClaims{
		UserID:     userID,
		Email:      email,
		SessionVer: sessionVer,
		ExpMs:      now + p.tokenTTL.Milliseconds(),
	})
	if err != nil {
		return nil, "", err
	}
	return &BuiltinUserInfo{UserID: userID, Email: email, GroupID: groupID, SessionVer: sessionVer}, tok, nil
}

func (p *BuiltinAuthProvider) BumpSessionVersion(ctx context.Context, userID string) error {
	now, err := p.nowMs(ctx)
	if err != nil {
		return err
	}
	_, err = p.db.ExecContext(ctx,
		`UPDATE local_users SET session_ver = session_ver + 1, updated_at = ? WHERE user_id = ?`,
		now, userID,
	)
	return err
}

type BuiltinAPIKeyCreated struct {
	KeyID     string `json:"key_id"`
	GroupID   string `json:"group_id"`
	Name      string `json:"name"`
	KeyPrefix string `json:"key_prefix"`
	PlainKey  string `json:"api_key"`
	ExpiresAt int64  `json:"expires_at"`
	CreatedAt int64  `json:"created_at"`
}

func (p *BuiltinAuthProvider) CreateAPIKey(ctx context.Context, groupID, createdBy, name string, ttlMs int64) (*BuiltinAPIKeyCreated, error) {
	groupID = normGroup(groupID)
	now, err := p.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	plain := "oac_" + hex.EncodeToString(raw)
	prefix := plain[:12]
	digest := sha256Hex(plain)
	keyID := newRandomID("key")
	var expiresAt int64
	if ttlMs > 0 {
		expiresAt = now + ttlMs
	}
	if _, err := p.db.ExecContext(ctx,
		`INSERT INTO local_api_keys (key_id, group_id, created_by, name, key_prefix, key_sha256, expires_at, revoked_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, 0, ?)`,
		keyID, groupID, createdBy, name, prefix, digest, expiresAt, now,
	); err != nil {
		return nil, err
	}
	return &BuiltinAPIKeyCreated{
		KeyID:     keyID,
		GroupID:   groupID,
		Name:      name,
		KeyPrefix: prefix,
		PlainKey:  plain,
		ExpiresAt: expiresAt,
		CreatedAt: now,
	}, nil
}

type BuiltinGroupInfo struct {
	GroupID   string `json:"group_id"`
	GroupName string `json:"group_name"`
	Role      string `json:"role"`
	Status    string `json:"status"`
	CreatedAt int64  `json:"created_at"`
	UpdatedAt int64  `json:"updated_at"`
}

type BuiltinGroupMemberView struct {
	GroupID   string `json:"group_id"`
	UserID    string `json:"user_id"`
	Email     string `json:"email"`
	Role      string `json:"role"`
	Status    string `json:"status"`
	CreatedAt int64  `json:"created_at"`
}

type BuiltinAPIKeyView struct {
	KeyID     string `json:"key_id"`
	GroupID   string `json:"group_id"`
	CreatedBy string `json:"created_by"`
	Name      string `json:"name"`
	KeyPrefix string `json:"key_prefix"`
	ExpiresAt int64  `json:"expires_at"`
	RevokedAt int64  `json:"revoked_at"`
	CreatedAt int64  `json:"created_at"`
}

// GetUserProfile returns the active user info and all active workspace memberships.
func (p *BuiltinAuthProvider) GetUserProfile(ctx context.Context, userID string) (*BuiltinUserInfo, []BuiltinGroupInfo, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, nil, authErr401("Missing user identity.")
	}
	var email, status string
	var sessionVer int
	err := p.db.QueryRowContext(ctx,
		`SELECT email, status, session_ver FROM local_users WHERE user_id = ?`,
		userID,
	).Scan(&email, &status, &sessionVer)
	if errors.Is(err, sql.ErrNoRows) || status != "active" {
		return nil, nil, authErr401("User account not found or disabled.")
	}
	if err != nil {
		return nil, nil, err
	}

	rows, err := p.db.QueryContext(ctx,
		`SELECT group_id, group_name, role, status, created_at, updated_at
		 FROM local_groups
		 WHERE user_id = ? AND status = 'active'
		 ORDER BY created_at ASC`,
		userID,
	)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	groups := make([]BuiltinGroupInfo, 0, 4)
	for rows.Next() {
		var g BuiltinGroupInfo
		if scanErr := rows.Scan(&g.GroupID, &g.GroupName, &g.Role, &g.Status, &g.CreatedAt, &g.UpdatedAt); scanErr != nil {
			return nil, nil, scanErr
		}
		groups = append(groups, g)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	defaultGrp := ""
	if len(groups) > 0 {
		defaultGrp = groups[0].GroupID
	}
	return &BuiltinUserInfo{
		UserID:     userID,
		Email:      email,
		GroupID:    defaultGrp,
		SessionVer: sessionVer,
	}, groups, nil
}

// CreateGroup creates a new workspace owned by userID.
func (p *BuiltinAuthProvider) CreateGroup(ctx context.Context, userID, groupName string) (*BuiltinGroupInfo, error) {
	userID = strings.TrimSpace(userID)
	groupName = strings.TrimSpace(groupName)
	if userID == "" {
		return nil, authErr401("Missing user identity.")
	}
	if groupName == "" || len(groupName) > 128 {
		return nil, &InvalidInputError{Message: "group name must be 1..128 characters"}
	}
	var status string
	if err := p.db.QueryRowContext(ctx, `SELECT status FROM local_users WHERE user_id = ?`, userID).Scan(&status); errors.Is(err, sql.ErrNoRows) || status != "active" {
		return nil, authErr401("User account not found or disabled.")
	} else if err != nil {
		return nil, err
	}
	now, err := p.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	groupID := newRandomID("grp")
	if _, err := p.db.ExecContext(ctx,
		`INSERT INTO local_groups (group_id, user_id, group_name, role, status, created_at, updated_at)
		 VALUES (?, ?, ?, 'owner', 'active', ?, ?)`,
		groupID, userID, groupName, now, now,
	); err != nil {
		return nil, err
	}
	return &BuiltinGroupInfo{
		GroupID:   groupID,
		GroupName: groupName,
		Role:      "owner",
		Status:    "active",
		CreatedAt: now,
		UpdatedAt: now,
	}, nil
}

// AdminGroupID returns the admin workspace: the first workspace ever created. Accounts
// that are members of it, and its API keys, administer the installation. It is "" until
// the first account exists.
func (p *BuiltinAuthProvider) AdminGroupID(ctx context.Context) (string, error) {
	return p.admin.ID(ctx)
}

// GetGroup returns one workspace. Role is left empty: it belongs to a membership.
func (p *BuiltinAuthProvider) GetGroup(ctx context.Context, groupID string) (*BuiltinGroupInfo, error) {
	g := BuiltinGroupInfo{GroupID: groupID, Status: "active"}
	err := p.db.QueryRowContext(ctx,
		`SELECT group_name, created_at, updated_at FROM local_groups WHERE group_id = ? ORDER BY created_at ASC LIMIT 1`,
		groupID,
	).Scan(&g.GroupName, &g.CreatedAt, &g.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, newValidationErr(http.StatusNotFound, contracts.ErrorTypeNotFound, fmt.Sprintf("Space %s not found.", groupID))
	}
	if err != nil {
		return nil, err
	}
	return &g, nil
}

// RenameGroup gives a workspace a new name.
func (p *BuiltinAuthProvider) RenameGroup(ctx context.Context, groupID, name string) (*BuiltinGroupInfo, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 128 {
		return nil, &InvalidInputError{Message: "group name must be 1..128 characters"}
	}
	if _, err := p.GetGroup(ctx, groupID); err != nil {
		return nil, err
	}
	now, err := p.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	// The name is kept on every membership row.
	if _, err := p.db.ExecContext(ctx,
		`UPDATE local_groups SET group_name = ?, updated_at = ? WHERE group_id = ?`, name, now, groupID); err != nil {
		return nil, err
	}
	return p.GetGroup(ctx, groupID)
}

// DeleteGroup removes a workspace: its memberships go, and its API keys and edge
// dispatcher tokens stop working. It is refused for the admin workspace, and while the
// workspace still has something that runs or can be started: an agent that is not
// archived, a session, or an automation that is not archived. What is left (archived
// agents, environments, files, vaults, memory, usage) stays in the database, unreachable.
func (p *BuiltinAuthProvider) DeleteGroup(ctx context.Context, groupID string) error {
	if _, err := p.GetGroup(ctx, groupID); err != nil {
		return err
	}
	adminGroup, err := p.admin.ID(ctx)
	if err != nil {
		return err
	}
	if groupID == adminGroup {
		return newValidationErr(http.StatusConflict, contracts.ErrorTypeConflict, "The admin space cannot be deleted.")
	}
	var agents, sessions, automations int64
	if err := p.db.QueryRowContext(ctx,
		`SELECT (SELECT COUNT(*) FROM agent_heads WHERE group_id = ? AND archived_at IS NULL),
		        (SELECT COUNT(*) FROM session_metadata WHERE group_id = ? AND deleted_at IS NULL),
		        (SELECT COUNT(*) FROM deployments WHERE group_id = ? AND archived_at IS NULL)`,
		groupID, groupID, groupID,
	).Scan(&agents, &sessions, &automations); err != nil {
		return err
	}
	if agents+sessions+automations > 0 {
		return newValidationErr(http.StatusConflict, contracts.ErrorTypeConflict, fmt.Sprintf(
			"Space %s still has %d agents, %d sessions and %d automations. Archive the agents and automations and delete the sessions first.",
			groupID, agents, sessions, automations))
	}
	now, err := p.nowMs(ctx)
	if err != nil {
		return err
	}
	return withTx(ctx, p.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE local_api_keys SET revoked_at = ? WHERE group_id = ? AND revoked_at = 0`, now, groupID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE edge_dispatchers SET status = 'revoked', revoked_at = COALESCE(revoked_at, ?), updated_at = ? WHERE group_id = ?`,
			now, now, groupID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `DELETE FROM local_groups WHERE group_id = ?`, groupID)
		return err
	})
}

// changeGroupMember sets a member's role, or removes the member when role is "". Two
// memberships are kept whatever is asked: a workspace's last owner, without whom nobody
// would hold it, and the first account's place in the admin workspace, which is what
// makes that workspace the admin workspace.
func (p *BuiltinAuthProvider) changeGroupMember(ctx context.Context, groupID, userID, role string) (*BuiltinGroupMemberView, error) {
	now, err := p.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	var out *BuiltinGroupMemberView
	err = withTx(ctx, p.db, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`SELECT g.user_id, u.email, g.role, g.created_at FROM local_groups g
			 INNER JOIN local_users u ON g.user_id = u.user_id
			 WHERE g.group_id = ? AND g.status = 'active' FOR UPDATE`, groupID)
		if err != nil {
			return err
		}
		defer rows.Close()
		owners := 0
		for rows.Next() {
			m := BuiltinGroupMemberView{GroupID: groupID, Status: "active"}
			if err := rows.Scan(&m.UserID, &m.Email, &m.Role, &m.CreatedAt); err != nil {
				return err
			}
			if m.Role == "owner" {
				owners++
			}
			if m.UserID == userID {
				out = &m
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if out == nil {
			return newValidationErr(http.StatusNotFound, contracts.ErrorTypeNotFound, fmt.Sprintf("Space %s has no member %s.", groupID, userID))
		}
		if out.Role == "owner" && role != "owner" && owners == 1 {
			return newValidationErr(http.StatusConflict, contracts.ErrorTypeConflict, "A space keeps at least one owner. Make another member the owner first.")
		}
		if role != "" {
			out.Role = role
			_, err := tx.ExecContext(ctx,
				`UPDATE local_groups SET role = ?, updated_at = ? WHERE group_id = ? AND user_id = ?`, role, now, groupID, userID)
			return err
		}
		var firstGroup, firstUser string
		if err := tx.QueryRowContext(ctx,
			`SELECT group_id, user_id FROM local_groups ORDER BY created_at ASC, group_id ASC LIMIT 1`).Scan(&firstGroup, &firstUser); err != nil {
			return err
		}
		if firstGroup == groupID && firstUser == userID {
			return newValidationErr(http.StatusConflict, contracts.ErrorTypeConflict, "The first account cannot be removed from the admin space.")
		}
		_, err = tx.ExecContext(ctx, `DELETE FROM local_groups WHERE group_id = ? AND user_id = ?`, groupID, userID)
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// SetGroupMemberRole changes a member's role to owner, admin or member.
func (p *BuiltinAuthProvider) SetGroupMemberRole(ctx context.Context, groupID, userID, role string) (*BuiltinGroupMemberView, error) {
	role = strings.ToLower(strings.TrimSpace(role))
	if role != "owner" && role != "admin" && role != "member" {
		return nil, &InvalidInputError{Message: "role must be owner, admin or member"}
	}
	return p.changeGroupMember(ctx, groupID, userID, role)
}

// RemoveGroupMember takes a member out of a workspace. The account itself stays.
func (p *BuiltinAuthProvider) RemoveGroupMember(ctx context.Context, groupID, userID string) error {
	_, err := p.changeGroupMember(ctx, groupID, userID, "")
	return err
}

// WorkspaceSummary is what an administrator sees of a workspace without entering it:
// how much is in it and how much it has run, none of its content.
type WorkspaceSummary struct {
	GroupID      string `json:"group_id"`
	GroupName    string `json:"group_name"`
	CreatedAt    int64  `json:"created_at"`
	Agents       int64  `json:"agents"`
	Sessions     int64  `json:"sessions"`
	LastActiveAt int64  `json:"last_active_at"` // the newest event of any session; 0 when there is none
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
	ActiveMs     int64  `json:"active_ms"`
}

// ListWorkspaces returns every workspace of the installation, oldest first.
func (p *BuiltinAuthProvider) ListWorkspaces(ctx context.Context) ([]WorkspaceSummary, error) {
	now, err := p.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	// Active time is counted as the usage endpoint counts it: a segment still open runs until now.
	rows, err := p.db.QueryContext(ctx,
		`SELECT g.group_id, g.group_name, g.created_at,
		        (SELECT COUNT(*) FROM agent_heads a WHERE a.group_id = g.group_id AND a.archived_at IS NULL),
		        (SELECT COUNT(*) FROM session_metadata m WHERE m.group_id = g.group_id AND m.deleted_at IS NULL),
		        (SELECT COALESCE(MAX(s.last_created_at), 0) FROM session_metadata m
		           JOIN sessions s ON s.session_id = m.session_id WHERE m.group_id = g.group_id),
		        COALESCE(u.input_tokens, 0), COALESCE(u.output_tokens, 0), COALESCE(u.active_ms, 0)
		 FROM (SELECT group_id, MAX(group_name) AS group_name, MIN(created_at) AS created_at
		         FROM local_groups GROUP BY group_id) g
		 LEFT JOIN (SELECT group_id, SUM(input_tokens) AS input_tokens, SUM(output_tokens) AS output_tokens,
		                   SUM(CASE WHEN ended_at IS NOT NULL THEN active_ms ELSE GREATEST(0, ? - started_at) END) AS active_ms
		              FROM runtime_segments GROUP BY group_id) u ON u.group_id = g.group_id
		 ORDER BY g.created_at ASC, g.group_id ASC`,
		now,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []WorkspaceSummary{}
	for rows.Next() {
		var w WorkspaceSummary
		if err := rows.Scan(&w.GroupID, &w.GroupName, &w.CreatedAt, &w.Agents, &w.Sessions, &w.LastActiveAt,
			&w.InputTokens, &w.OutputTokens, &w.ActiveMs); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// ListGroupMembers lists active members of a workspace ordered by join time.
func (p *BuiltinAuthProvider) ListGroupMembers(ctx context.Context, groupID string) ([]BuiltinGroupMemberView, error) {
	groupID = normGroup(groupID)
	rows, err := p.db.QueryContext(ctx,
		`SELECT g.group_id, g.user_id, u.email, g.role, g.status, g.created_at
		 FROM local_groups g
		 INNER JOIN local_users u ON g.user_id = u.user_id
		 WHERE g.group_id = ? AND g.status = 'active' AND u.status = 'active'
		 ORDER BY g.created_at ASC`,
		groupID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	members := make([]BuiltinGroupMemberView, 0, 8)
	for rows.Next() {
		var m BuiltinGroupMemberView
		if scanErr := rows.Scan(&m.GroupID, &m.UserID, &m.Email, &m.Role, &m.Status, &m.CreatedAt); scanErr != nil {
			return nil, scanErr
		}
		members = append(members, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return members, nil
}

// AddGroupMember invites an existing active user by email into groupID with role admin or member.
func (p *BuiltinAuthProvider) AddGroupMember(ctx context.Context, groupID, email, role string) (*BuiltinGroupMemberView, error) {
	groupID = normGroup(groupID)
	email = strings.ToLower(strings.TrimSpace(email))
	role = strings.ToLower(strings.TrimSpace(role))
	if email == "" {
		return nil, &InvalidInputError{Message: "email is required"}
	}
	if role != "admin" && role != "member" {
		return nil, &InvalidInputError{Message: "role must be admin or member"}
	}

	var targetUserID, userStatus string
	err := p.db.QueryRowContext(ctx,
		`SELECT user_id, status FROM local_users WHERE email = ?`,
		email,
	).Scan(&targetUserID, &userStatus)
	if errors.Is(err, sql.ErrNoRows) || userStatus != "active" {
		return nil, newValidationErr(http.StatusNotFound, contracts.ErrorTypeNotFound, fmt.Sprintf("No active user with email %s.", email))
	}
	if err != nil {
		return nil, err
	}

	var groupName string
	err = p.db.QueryRowContext(ctx,
		`SELECT group_name FROM local_groups WHERE group_id = ? AND status = 'active' ORDER BY created_at ASC LIMIT 1`,
		groupID,
	).Scan(&groupName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, newValidationErr(http.StatusNotFound, contracts.ErrorTypeNotFound, fmt.Sprintf("Space %s not found.", groupID))
	}
	if err != nil {
		return nil, err
	}

	now, err := p.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := p.db.ExecContext(ctx,
		`INSERT INTO local_groups (group_id, user_id, group_name, role, status, created_at, updated_at)
		 VALUES (?, ?, ?, ?, 'active', ?, ?)`,
		groupID, targetUserID, groupName, role, now, now,
	); err != nil {
		var myErr *mysql.MySQLError
		if errors.As(err, &myErr) && myErr.Number == 1062 {
			return nil, newValidationErr(http.StatusConflict, contracts.ErrorTypeConflict, "user is already a member of this space")
		}
		return nil, err
	}
	return &BuiltinGroupMemberView{
		GroupID:   groupID,
		UserID:    targetUserID,
		Email:     email,
		Role:      role,
		Status:    "active",
		CreatedAt: now,
	}, nil
}

// ListAPIKeys lists API keys belonging to groupID (never returning plaintext or hashes).
func (p *BuiltinAuthProvider) ListAPIKeys(ctx context.Context, groupID string) ([]BuiltinAPIKeyView, error) {
	groupID = normGroup(groupID)
	rows, err := p.db.QueryContext(ctx,
		`SELECT key_id, group_id, created_by, name, key_prefix, expires_at, revoked_at, created_at
		 FROM local_api_keys
		 WHERE group_id = ?
		 ORDER BY created_at DESC
		 LIMIT 200`,
		groupID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	keys := make([]BuiltinAPIKeyView, 0, 8)
	for rows.Next() {
		var k BuiltinAPIKeyView
		if scanErr := rows.Scan(&k.KeyID, &k.GroupID, &k.CreatedBy, &k.Name, &k.KeyPrefix, &k.ExpiresAt, &k.RevokedAt, &k.CreatedAt); scanErr != nil {
			return nil, scanErr
		}
		keys = append(keys, k)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return keys, nil
}

func (p *BuiltinAuthProvider) RevokeAPIKey(ctx context.Context, groupID, keyID string) error {
	groupID = normGroup(groupID)
	now, err := p.nowMs(ctx)
	if err != nil {
		return err
	}
	res, err := p.db.ExecContext(ctx,
		`UPDATE local_api_keys SET revoked_at = ? WHERE key_id = ? AND group_id = ? AND revoked_at = 0`,
		now, keyID, groupID,
	)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return newValidationErr(http.StatusNotFound, contracts.ErrorTypeNotFound, fmt.Sprintf("No active API key %s.", keyID))
	}
	return nil
}

func (p *BuiltinAuthProvider) Verify(ctx context.Context, credential string, explicitGroupID string) (*contracts.AuthPrincipal, *contracts.ValidationError) {
	credential = strings.TrimSpace(credential)
	if credential == "" {
		return nil, authErr401("Missing authentication credential.")
	}
	now, err := p.nowMs(ctx)
	if err != nil {
		return nil, newValidationErr(http.StatusInternalServerError, contracts.ErrorTypeAPI, err.Error())
	}

	// Path 1: signed user session token ("sess....")
	if strings.HasPrefix(credential, "sess.") {
		claims, ok := p.parseSessionToken(credential, now)
		if !ok {
			return nil, authErr401("Invalid or expired session token.")
		}
		var status string
		var dbVer int
		err := p.db.QueryRowContext(ctx,
			`SELECT status, session_ver FROM local_users WHERE user_id = ?`,
			claims.UserID,
		).Scan(&status, &dbVer)
		if errors.Is(err, sql.ErrNoRows) || status != "active" || dbVer != claims.SessionVer {
			return nil, authErr401("Session token is no longer valid.")
		}
		if err != nil {
			return nil, newValidationErr(http.StatusInternalServerError, contracts.ErrorTypeAPI, err.Error())
		}
		adminGroup, err := p.admin.ID(ctx)
		if err != nil {
			return nil, newValidationErr(http.StatusInternalServerError, contracts.ErrorTypeAPI, err.Error())
		}
		memberOf := func(groupID string) (role string, err error) {
			err = p.db.QueryRowContext(ctx,
				`SELECT role FROM local_groups WHERE group_id = ? AND user_id = ? AND status = 'active'`,
				groupID, claims.UserID,
			).Scan(&role)
			return role, err
		}
		groupID := explicitGroupID
		var role string
		if groupID != "" {
			role, err = memberOf(groupID)
		} else {
			err = p.db.QueryRowContext(ctx,
				`SELECT group_id, role FROM local_groups WHERE user_id = ? AND status = 'active' ORDER BY created_at ASC LIMIT 1`,
				claims.UserID,
			).Scan(&groupID, &role)
		}
		// An account administers the installation while it is a member of the admin
		// workspace, also when it has switched into another workspace.
		admin := err == nil && groupID == adminGroup
		if !admin && adminGroup != "" {
			if _, mErr := memberOf(adminGroup); mErr == nil {
				admin = true
			} else if !errors.Is(mErr, sql.ErrNoRows) {
				return nil, newValidationErr(http.StatusInternalServerError, contracts.ErrorTypeAPI, mErr.Error())
			}
		}
		if errors.Is(err, sql.ErrNoRows) && admin {
			// An administrator may switch into any workspace that exists.
			role = "admin"
			var one int
			err = p.db.QueryRowContext(ctx, `SELECT 1 FROM local_groups WHERE group_id = ? LIMIT 1`, groupID).Scan(&one)
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil, authErr403("Caller does not belong to the requested group.")
		}
		if err != nil {
			return nil, newValidationErr(http.StatusInternalServerError, contracts.ErrorTypeAPI, err.Error())
		}
		return &contracts.AuthPrincipal{
			GroupID:   groupID,
			SubjectID: claims.UserID,
			TokenType: "session",
			Admin:     admin,
			Attributes: map[string]string{
				"role":  role,
				"email": claims.Email,
			},
		}, nil
	}

	// Path 2: SHA-256 API key lookup
	digest := sha256Hex(credential)
	var keyID, groupID, createdBy string
	var expiresAt, revokedAt int64
	err = p.db.QueryRowContext(ctx,
		`SELECT key_id, group_id, created_by, expires_at, revoked_at FROM local_api_keys WHERE key_sha256 = ?`,
		digest,
	).Scan(&keyID, &groupID, &createdBy, &expiresAt, &revokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, authErr401("Invalid API key.")
	}
	if err != nil {
		return nil, newValidationErr(http.StatusInternalServerError, contracts.ErrorTypeAPI, err.Error())
	}
	if revokedAt != 0 || (expiresAt > 0 && now >= expiresAt) {
		return nil, authErr401("API key is revoked or expired.")
	}
	if explicitGroupID != "" && explicitGroupID != groupID {
		return nil, authErr403("API key is not authorized for the requested group.")
	}
	subj := createdBy
	if subj == "" {
		subj = keyID
	}
	adminGroup, err := p.admin.ID(ctx)
	if err != nil {
		return nil, newValidationErr(http.StatusInternalServerError, contracts.ErrorTypeAPI, err.Error())
	}
	return &contracts.AuthPrincipal{
		GroupID:   groupID,
		SubjectID: subj,
		TokenID:   keyID,
		TokenType: "api_key",
		// A key of the admin workspace administers the installation; every other key is a user.
		Admin: groupID == adminGroup,
		Attributes: map[string]string{
			"role": "member",
		},
	}, nil
}

// StaticKeyAuthProvider verifies credentials against a configured static credential map.
type StaticKeyAuthProvider struct {
	keys map[string]contracts.AuthPrincipal
}

func NewStaticKeyAuthProvider(keys map[string]contracts.AuthPrincipal) *StaticKeyAuthProvider {
	cp := make(map[string]contracts.AuthPrincipal, len(keys))
	for k, v := range keys {
		cp[k] = v
	}
	return &StaticKeyAuthProvider{keys: cp}
}

func (p *StaticKeyAuthProvider) Name() string { return "static-key" }

func (p *StaticKeyAuthProvider) Verify(_ context.Context, credential string, _ string) (*contracts.AuthPrincipal, *contracts.ValidationError) {
	credential = strings.TrimSpace(credential)
	for k, principal := range p.keys {
		if subtle.ConstantTimeCompare([]byte(credential), []byte(k)) == 1 {
			out := principal
			out.GroupID = normGroup(out.GroupID)
			// A static key has no accounts or workspaces behind it; it keeps the full access it always had.
			out.Admin = true
			return &out, nil
		}
	}
	return nil, authErr401("Invalid static API key.")
}

// HTTPAuthProvider implements spec/plugins/http-extension-contracts.yaml /auth/verify
// with bounded LRU caching (respecting ttl_seconds) and singleflight deduplication.
type HTTPAuthProvider struct {
	endpoint   string
	client     *http.Client
	maxEntries int
	clock      func() int64

	mu    sync.Mutex
	lru   *list.List
	items map[string]*list.Element
	calls map[string]*authFlight
}

type httpAuthCacheEntry struct {
	cacheKey  string
	expiresAt int64
	principal *contracts.AuthPrincipal
	valErr    *contracts.ValidationError
}

type authFlight struct {
	done      chan struct{}
	principal *contracts.AuthPrincipal
	valErr    *contracts.ValidationError
}

func NewHTTPAuthProvider(endpoint string, client *http.Client, maxEntries int, clock func() int64) *HTTPAuthProvider {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	if maxEntries <= 0 {
		maxEntries = 4096
	}
	return &HTTPAuthProvider{
		endpoint:   strings.TrimRight(endpoint, "/"),
		client:     client,
		maxEntries: maxEntries,
		clock:      clock,
		lru:        list.New(),
		items:      make(map[string]*list.Element),
		calls:      make(map[string]*authFlight),
	}
}

func (p *HTTPAuthProvider) Name() string { return "http" }

func (p *HTTPAuthProvider) nowMs() int64 {
	if p.clock != nil {
		return p.clock()
	}
	return time.Now().UnixMilli()
}

func (p *HTTPAuthProvider) cacheGet(key string, now int64) (*contracts.AuthPrincipal, *contracts.ValidationError, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	el, ok := p.items[key]
	if !ok {
		return nil, nil, false
	}
	ent := el.Value.(*httpAuthCacheEntry)
	if now >= ent.expiresAt {
		p.lru.Remove(el)
		delete(p.items, key)
		return nil, nil, false
	}
	p.lru.MoveToFront(el)
	return ent.principal, ent.valErr, true
}

func (p *HTTPAuthProvider) cacheSet(key string, expiresAt int64, principal *contracts.AuthPrincipal, valErr *contracts.ValidationError) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if el, ok := p.items[key]; ok {
		ent := el.Value.(*httpAuthCacheEntry)
		ent.expiresAt = expiresAt
		ent.principal = principal
		ent.valErr = valErr
		p.lru.MoveToFront(el)
		return
	}
	el := p.lru.PushFront(&httpAuthCacheEntry{
		cacheKey:  key,
		expiresAt: expiresAt,
		principal: principal,
		valErr:    valErr,
	})
	p.items[key] = el
	for p.lru.Len() > p.maxEntries {
		back := p.lru.Back()
		if back == nil {
			break
		}
		p.lru.Remove(back)
		delete(p.items, back.Value.(*httpAuthCacheEntry).cacheKey)
	}
}

func (p *HTTPAuthProvider) Verify(ctx context.Context, credential string, explicitGroupID string) (*contracts.AuthPrincipal, *contracts.ValidationError) {
	credential = strings.TrimSpace(credential)
	if credential == "" {
		return nil, authErr401("Missing authentication credential.")
	}
	meta, hasMeta := HTTPAuthMetaFromContext(ctx)
	scheme := "api_key"
	if hasMeta && meta.Scheme != "" {
		scheme = meta.Scheme
	}
	cacheKey := scheme + "|" + sha256Hex(credential) + "|" + explicitGroupID
	now := p.nowMs()
	if pr, ve, hit := p.cacheGet(cacheKey, now); hit {
		return pr, ve
	}

	p.mu.Lock()
	if fl, inFlight := p.calls[cacheKey]; inFlight {
		p.mu.Unlock()
		select {
		case <-fl.done:
			return fl.principal, fl.valErr
		case <-ctx.Done():
			return nil, authErr401("Authentication canceled.")
		}
	}
	fl := &authFlight{done: make(chan struct{})}
	p.calls[cacheKey] = fl
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		delete(p.calls, cacheKey)
		close(fl.done)
		p.mu.Unlock()
	}()

	principal, valErr, ttlSec := p.callUpstream(ctx, credential, scheme, explicitGroupID, meta, hasMeta)
	fl.principal = principal
	fl.valErr = valErr
	if ttlSec > 0 {
		p.cacheSet(cacheKey, p.nowMs()+int64(ttlSec)*1000, principal, valErr)
	}
	return principal, valErr
}

func (p *HTTPAuthProvider) callUpstream(
	ctx context.Context,
	credential, scheme, explicitGroupID string,
	meta HTTPAuthRequestMeta,
	hasMeta bool,
) (*contracts.AuthPrincipal, *contracts.ValidationError, int) {
	method := "GET"
	path := "/"
	if hasMeta {
		if meta.Method != "" {
			method = meta.Method
		}
		if meta.Path != "" {
			path = meta.Path
		}
	}
	reqMap := map[string]any{
		"credential": map[string]string{
			"scheme": scheme,
			"value":  credential,
		},
		"request": map[string]string{
			"method":    method,
			"path":      path,
			"client_ip": meta.ClientIP,
		},
	}
	if explicitGroupID != "" && scheme != "api_key" {
		reqMap["group_id"] = explicitGroupID
	}
	if len(meta.Headers) > 0 {
		reqMap["headers"] = meta.Headers
	}
	bodyBytes, err := json.Marshal(reqMap)
	if err != nil {
		return nil, newValidationErr(http.StatusInternalServerError, contracts.ErrorTypeAPI, err.Error()), 0
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint+"/auth/verify", bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, newValidationErr(http.StatusInternalServerError, contracts.ErrorTypeAPI, err.Error()), 0
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, newValidationErr(http.StatusBadGateway, contracts.ErrorTypeAPI, fmt.Sprintf("auth upstream error: %v", err)), 0
	}
	defer resp.Body.Close()
	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, newValidationErr(http.StatusBadGateway, contracts.ErrorTypeAPI, err.Error()), 0
	}
	if resp.StatusCode != http.StatusOK {
		return nil, newValidationErr(http.StatusBadGateway, contracts.ErrorTypeAPI, fmt.Sprintf("auth upstream status %d", resp.StatusCode)), 0
	}

	var parsed struct {
		Allow     bool   `json:"allow"`
		GroupID   string `json:"group_id"`
		Principal *struct {
			ID   string `json:"id"`
			Type string `json:"type"`
		} `json:"principal"`
		Role       string            `json:"role"`
		TTLSeconds int               `json:"ttl_seconds"`
		Attributes map[string]string `json:"attributes"`
		Status     int               `json:"status"`
		Error      *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, newValidationErr(http.StatusBadGateway, contracts.ErrorTypeAPI, "invalid auth upstream response"), 0
	}
	if !parsed.Allow {
		status := parsed.Status
		if status != http.StatusUnauthorized && status != http.StatusForbidden {
			status = http.StatusUnauthorized
		}
		errType := contracts.ErrorTypeAuthentication
		errMsg := "Authentication failed."
		if parsed.Error != nil {
			if parsed.Error.Type != "" {
				errType = contracts.APIErrorType(parsed.Error.Type)
			}
			if parsed.Error.Message != "" {
				errMsg = parsed.Error.Message
			}
		}
		ttl := parsed.TTLSeconds
		if ttl <= 0 {
			ttl = 5
		}
		return nil, newValidationErr(status, errType, errMsg), ttl
	}
	if parsed.GroupID == "" || parsed.Principal == nil || parsed.Principal.ID == "" {
		return nil, newValidationErr(http.StatusBadGateway, contracts.ErrorTypeAPI, "incomplete allow response from auth upstream"), 0
	}
	if explicitGroupID != "" && explicitGroupID != parsed.GroupID {
		return nil, authErr403("Credential is not authorized for the requested group."), 5
	}
	attrs := make(map[string]string, len(parsed.Attributes)+2)
	for k, v := range parsed.Attributes {
		attrs[k] = v
	}
	if parsed.Role != "" {
		attrs["role"] = parsed.Role
	}
	return &contracts.AuthPrincipal{
		GroupID:   parsed.GroupID,
		SubjectID: parsed.Principal.ID,
		TokenType: scheme,
		// The upstream decides who gets in; whoever it allows keeps the full access they always had.
		Admin:      true,
		Attributes: attrs,
	}, nil, parsed.TTLSeconds
}
