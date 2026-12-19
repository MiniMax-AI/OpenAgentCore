package feishu

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// Handler serves the plugin's API. The server forwards /v1/plugins/feishu/<rest> here as
// /<rest> once it has authenticated the caller, and says who that was in the headers.
func (s *Service) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("POST /bots", s.authed(s.createBot))
	mux.HandleFunc("GET /bots", s.authed(func(r *http.Request, group string) (any, error) {
		list, err := s.listBots(r.Context(), "group_id = ?", group)
		out := make([]botView, len(list))
		for i := range list {
			out[i] = s.present(&list[i])
		}
		return map[string]any{"data": out}, err
	}))
	mux.HandleFunc("GET /bots/{id}", s.authed(func(r *http.Request, group string) (any, error) {
		b, err := s.ownBot(r, group)
		if err != nil {
			return nil, err
		}
		return s.present(b), nil
	}))
	mux.HandleFunc("PATCH /bots/{id}", s.authed(s.updateBot))
	mux.HandleFunc("DELETE /bots/{id}", s.authed(func(r *http.Request, group string) (any, error) {
		b, err := s.ownBot(r, group)
		if err != nil {
			return nil, err
		}
		s.stopBot(b.ID)
		b.CLI = false
		if err := s.cliSync(r.Context(), b); err != nil {
			return nil, fmt.Errorf("the bot's Agent still has its Feishu CLI, so the bot is kept: %w", err)
		}
		if err := s.deleteBot(r.Context(), b.ID); err != nil {
			return nil, err
		}
		return map[string]any{"id": b.ID, "deleted": true, "message": "The bot is disconnected and forgotten here. Its app still exists in Feishu; delete it in the Feishu developer console if it is no longer needed."}, nil
	}))
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, &apiError{Status: http.StatusNotFound, Message: "The Feishu plugin has no such endpoint. It serves /bots and /bots/{id}."})
	})
	return mux
}

// authed lets in only the server: the caller must hold the plugin token and name a workspace.
// Everything a handler does is scoped to that workspace.
func (s *Service) authed(handle func(r *http.Request, group string) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		group := strings.TrimSpace(r.Header.Get("X-OAC-Group-Id"))
		if group == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-OAC-Plugin-Token")), []byte(s.token)) != 1 {
			writeError(w, &apiError{Status: http.StatusUnauthorized, Message: "Unauthorized. Call the Feishu plugin through the OAC server at /v1/plugins/feishu/."})
			return
		}
		out, err := handle(r, group)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, out)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeError answers in the server's error envelope. An error that is not a refusal of
// ours is something that did not answer: the database, the server or Feishu.
func writeError(w http.ResponseWriter, err error) {
	var ae *apiError
	if !errors.As(err, &ae) {
		ae = &apiError{Status: http.StatusBadGateway, Message: err.Error()}
	}
	kind := contracts.ErrorTypeAPI
	switch ae.Status {
	case http.StatusBadRequest:
		kind = contracts.ErrorTypeInvalidRequest
	case http.StatusUnauthorized:
		kind = contracts.ErrorTypeAuthentication
	case http.StatusNotFound:
		kind = contracts.ErrorTypeNotFound
	case http.StatusConflict:
		kind = contracts.ErrorTypeConflict
	}
	writeJSON(w, ae.Status, contracts.NewAPIError(kind, ae.Message))
}

func invalid(format string, args ...any) error {
	return &apiError{Status: http.StatusBadRequest, Message: fmt.Sprintf(format, args...)}
}

// botView is a bot as the API shows it. The app secret is never part of it.
type botView struct {
	ID              string      `json:"id"`
	Status          string      `json:"status"`
	Error           string      `json:"error,omitempty"`
	Name            string      `json:"name,omitempty"`
	AppID           string      `json:"app_id,omitempty"`
	Brand           string      `json:"brand"`
	Agent           string      `json:"agent"`
	EnvironmentID   string      `json:"environment_id"`
	Direct          bool        `json:"direct"`
	Groups          bool        `json:"groups"`
	CLI             bool        `json:"cli"`
	Notify          bool        `json:"notify"`
	Connection      *connection `json:"connection,omitempty"`
	VerificationURL string      `json:"verification_url,omitempty"`
	ExpiresAt       string      `json:"expires_at,omitempty"`
	Interval        int         `json:"interval,omitempty"`
	CreatedAt       string      `json:"created_at"`
}

type connection struct {
	State string `json:"state"` // connected | connecting | error
	Error string `json:"error,omitempty"`
}

func iso(ms int64) string { return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z") }

func (s *Service) present(b *bot) botView {
	v := botView{ID: b.ID, Status: b.Status, Error: b.Error, Name: b.Name, AppID: b.AppID, Brand: b.Brand, Agent: b.AgentID,
		EnvironmentID: b.EnvironmentID, Direct: b.Direct, Groups: b.Groups, CLI: b.CLI, Notify: b.Notify, CreatedAt: iso(b.CreatedAt)}
	if b.Status == botPending {
		v.VerificationURL, v.ExpiresAt, v.Interval = b.VerificationURL, iso(b.ExpiresAt), b.Interval
	}
	if rt := s.runtime(b.ID); rt != nil {
		rt.mu.Lock()
		v.Connection = &connection{State: rt.state, Error: rt.lastErr}
		rt.mu.Unlock()
	} else if b.Status == botActive {
		// startBot could not open the secret.
		v.Connection = &connection{State: "error", Error: "The app secret cannot be read: it was stored under a different OAC_MASTER_KEY. Delete the bot and add it again."}
	}
	return v
}

// ownBot is the bot the path names, if it belongs to the caller's workspace.
func (s *Service) ownBot(r *http.Request, group string) (*bot, error) {
	b, err := s.getBot(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	if b == nil || b.GroupID != group {
		return nil, &apiError{Status: http.StatusNotFound, Message: fmt.Sprintf("No Feishu bot %q in this space.", r.PathValue("id"))}
	}
	return b, nil
}

type botRequest struct {
	Agent         *string `json:"agent"`
	EnvironmentID *string `json:"environment_id"`
	Direct        *bool   `json:"direct"`
	Groups        *bool   `json:"groups"`
	Enabled       *bool   `json:"enabled"`
	CLI           *bool   `json:"cli"`
	Notify        *bool   `json:"notify"`
	AppID         string  `json:"app_id"`
	AppSecret     string  `json:"app_secret"`
	Brand         string  `json:"brand"`
}

func readRequest(r *http.Request) (botRequest, error) {
	var req botRequest
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		return req, invalid("The request body could not be read.")
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return req, nil
	}
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return req, invalid("The request body is not valid: %v. Fields: agent, environment_id, direct, groups, enabled, cli, notify, app_id, app_secret, brand.", err)
	}
	return req, nil
}

// createBot starts scan-to-create, or adds an existing app when its credentials are given.
// Either way the new bot is enabled for private and group chat and connects at once.
func (s *Service) createBot(r *http.Request, group string) (any, error) {
	ctx := r.Context()
	req, err := readRequest(r)
	if err != nil {
		return nil, err
	}
	if req.Enabled != nil {
		return nil, invalid("A new bot is enabled. To switch it off, PATCH it with enabled=false afterwards.")
	}
	b := &bot{ID: newBotID(), GroupID: group, Status: botPending, Brand: "feishu", Direct: true, Groups: true}
	if req.Direct != nil {
		b.Direct = *req.Direct
	}
	if req.Groups != nil {
		b.Groups = *req.Groups
	}
	b.CLI = req.CLI != nil && *req.CLI
	b.Notify = s.notifyNewBots
	if req.Notify != nil {
		b.Notify = *req.Notify
	}
	// Both are checked in the caller's workspace before anyone is asked to scan.
	if b.AgentID, err = s.resolveAgent(ctx, group, req.Agent); err != nil {
		return nil, err
	}
	if err := s.checkCLI(ctx, b); err != nil {
		return nil, err
	}
	if b.EnvironmentID, err = s.resolveEnvironment(ctx, group, req.EnvironmentID); err != nil {
		return nil, err
	}

	if req.AppID == "" && req.AppSecret == "" {
		if req.Brand != "" {
			return nil, invalid("brand is only for adding an existing app. Scanning finds out by itself whether the tenant is on Feishu or Lark.")
		}
		if err := s.beginRegistration(ctx, b); err != nil {
			return nil, err
		}
		if err := s.insertBot(ctx, b); err != nil {
			return nil, err
		}
		return s.present(b), nil
	}

	b.AppID, b.Status = strings.TrimSpace(req.AppID), botActive
	secret := strings.TrimSpace(req.AppSecret)
	switch {
	case b.AppID == "" || secret == "":
		return nil, invalid("Give both app_id and app_secret to add an existing app, or neither to create one by scanning a QR code.")
	case !appIDPattern.MatchString(b.AppID):
		return nil, invalid("%q does not look like a Feishu App ID (cli_ followed by 16 characters).", b.AppID)
	case req.Brand == "lark":
		b.Brand = "lark"
	case req.Brand != "" && req.Brand != "feishu":
		return nil, invalid("brand must be feishu or lark.")
	}
	ops, _ := s.connect(b.AppID, secret, b.Brand)
	if b.Name, b.OpenID, err = ops.BotInfo(ctx); err != nil {
		return nil, invalid("Feishu did not accept these credentials. Check the App ID and App Secret, that the app has the bot capability, and whether the app is on Feishu or on Lark.")
	}
	if b.secret, err = s.seal(b.ID, secret); err != nil {
		return nil, err
	}
	if err := s.insertBot(ctx, b); isDuplicate(err) {
		return nil, &apiError{Status: http.StatusConflict, Message: fmt.Sprintf("The app %s is already added as a bot on this installation.", b.AppID)}
	} else if err != nil {
		return nil, err
	}
	s.startBot(b)
	if err := s.cliSync(ctx, b); err != nil {
		return nil, fmt.Errorf("the bot is added, but its Agent cannot use the Feishu CLI yet (it is tried again every few minutes): %w", err)
	}
	return s.present(b), nil
}

// checkCLI refuses a second bot whose CLI an Agent would get.
func (s *Service) checkCLI(ctx context.Context, b *bot) error {
	if !b.CLI {
		return nil
	}
	other, err := s.cliTaken(ctx, b)
	if err != nil || other == "" {
		return err
	}
	return &apiError{Status: http.StatusConflict, Message: fmt.Sprintf("Bot %s already lets this Agent use the Feishu CLI, and an Agent acts as one bot. Switch it off there first, or give this bot another Agent.", other)}
}

func (s *Service) updateBot(r *http.Request, group string) (any, error) {
	ctx := r.Context()
	b, err := s.ownBot(r, group)
	if err != nil {
		return nil, err
	}
	req, err := readRequest(r)
	if err != nil {
		return nil, err
	}
	if req.AppID != "" || req.AppSecret != "" || req.Brand != "" {
		return nil, invalid("A bot's app cannot be changed. Delete the bot and add the other app.")
	}
	oldAgent := b.AgentID
	if req.Agent != nil {
		if b.AgentID, err = s.resolveAgent(ctx, group, req.Agent); err != nil {
			return nil, err
		}
	}
	if req.CLI != nil {
		b.CLI = *req.CLI
	}
	if err := s.checkCLI(ctx, b); err != nil {
		return nil, err
	}
	// The CLI goes with the bot to its new Agent.
	if b.AgentID != oldAgent && b.CLIVaultID != "" {
		s.cliMu.Lock()
		err := s.nameVault(ctx, group, oldAgent, b.CLIVaultID, false)
		s.cliMu.Unlock()
		if err != nil && !gone(err) {
			return nil, err
		}
	}
	if req.EnvironmentID != nil {
		if b.EnvironmentID, err = s.resolveEnvironment(ctx, group, req.EnvironmentID); err != nil {
			return nil, err
		}
	}
	if req.Direct != nil {
		b.Direct = *req.Direct
	}
	if req.Groups != nil {
		b.Groups = *req.Groups
	}
	if req.Notify != nil {
		b.Notify = *req.Notify
	}
	// The session of a conversation keeps the Agent it was created with: a new Agent or
	// environment is used from the next new conversation on.
	if _, err := s.db.ExecContext(ctx, "UPDATE plugin_feishu_bots SET agent_id = ?, environment_id = ?, direct_chat = ?, group_chat = ?, cli = ?, notify = ? WHERE id = ?",
		b.AgentID, b.EnvironmentID, b.Direct, b.Groups, b.CLI, b.Notify, b.ID); err != nil {
		return nil, err
	}
	if req.Enabled != nil {
		want, was := botDisabled, botActive
		if *req.Enabled {
			want, was = botActive, botDisabled
		}
		// The status changes only from the one this switch starts from: a registration
		// that finishes at this moment is not undone by it.
		res, err := s.db.ExecContext(ctx, "UPDATE plugin_feishu_bots SET status = ? WHERE id = ? AND status = ?", want, b.ID, was)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n == 1 {
			b.Status = want
			if want == botActive {
				s.startBot(b)
				s.sweep()
			} else {
				s.stopBot(b.ID)
			}
		} else if b.Status != want {
			return nil, &apiError{Status: http.StatusConflict, Message: "This bot has no app yet, so it cannot be switched on or off. Finish scanning, or delete it and start again."}
		}
	}
	if b.Status != botPending {
		if err := s.cliSync(ctx, b); err != nil {
			return nil, fmt.Errorf("the bot is updated, but the Feishu CLI of its Agent is not (it is tried again every few minutes): %w", err)
		}
	}
	return s.present(b), nil
}

// resolveAgent turns the caller's choice (an ID, a name, or nothing) into an Agent ID of the
// space. With nothing given the space's only Agent is used.
func (s *Service) resolveAgent(ctx context.Context, group string, ref *string) (string, error) {
	agents, err := s.oac.list(ctx, group, "agents")
	if err != nil {
		return "", err
	}
	if ref != nil {
		return pickNamed("agent", agents, strings.TrimSpace(*ref))
	}
	switch len(agents) {
	case 1:
		return agents[0].ID, nil
	case 0:
		return "", invalid("This space has no agent. Create one first.")
	}
	return "", invalid("This space has several agents; say which one: %s.", names(agents))
}

// resolveEnvironment does the same for the environment.
func (s *Service) resolveEnvironment(ctx context.Context, group string, ref *string) (string, error) {
	envs, err := s.oac.list(ctx, group, "environments")
	if err != nil {
		return "", err
	}
	if ref != nil {
		return pickNamed("environment", envs, strings.TrimSpace(*ref))
	}
	switch len(envs) {
	case 1:
		return envs[0].ID, nil
	case 0:
		return "", invalid("This space has no environment. Create one first.")
	}
	return "", invalid("This space has several environments; say which one: %s.", names(envs))
}

// pickNamed finds ref among list as an ID first, then as a name.
func pickNamed(kind string, list []named, ref string) (string, error) {
	var byName []string
	for _, n := range list {
		if n.ID == ref {
			return n.ID, nil
		}
		if n.Name == ref {
			byName = append(byName, n.ID)
		}
	}
	switch len(byName) {
	case 1:
		return byName[0], nil
	case 0:
		return "", invalid("No %s %q in this space. It has: %s.", kind, ref, names(list))
	}
	return "", invalid("Several %ss are named %q; use the ID of the one you mean: %s.", kind, ref, strings.Join(byName, ", "))
}

func names(list []named) string {
	if len(list) == 0 {
		return "none"
	}
	out := make([]string, len(list))
	for i, n := range list {
		out[i] = n.Name
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}
