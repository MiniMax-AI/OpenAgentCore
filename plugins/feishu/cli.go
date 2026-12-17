package feishu

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// With the switch on, the bot's Agent may use the Feishu command-line tool (lark-cli) as the
// bot. The plugin keeps a vault for the bot, which the Agent names, so that every session of
// the Agent gets it, whoever starts the session: the app's ID, and the app's short-lived
// tenant token as a secret that stays outside the sandbox and is put only into
// "Authorization: Bearer" of requests to the app's own API host. The App Secret stays here;
// the token is exchanged for it again before it runs out. The bot's environment installs the
// tool unless it already has one.

// cliToken is where the tool looks for a ready tenant token.
const cliToken = "LARKSUITE_CLI_TENANT_ACCESS_TOKEN"

// cliInstall is the environment step that provides the tool.
const cliInstall = "command -v lark-cli >/dev/null 2>&1 || npm install -g @larksuite/cli"

// cliValues are what the tool reads besides the token: the app, where it is, and strict
// mode, which keeps it to the bot's identity.
func cliValues(b *bot) map[string]string {
	return map[string]string{"LARKSUITE_CLI_APP_ID": b.AppID, "LARKSUITE_CLI_BRAND": b.Brand, "LARKSUITE_CLI_STRICT_MODE": "bot"}
}

// cliHost is the API host of the app's brand, the only host the token is sent to.
func cliHost(brand string) string {
	if brand == "lark" {
		return "open.larksuite.com"
	}
	return "open.feishu.cn"
}

// cliSync brings what the bot's Agent is given in line with the switch: given while the
// switch is on and the bot is active, and taken back otherwise. It is safe to repeat.
func (s *Service) cliSync(ctx context.Context, b *bot) error {
	s.cliMu.Lock()
	defer s.cliMu.Unlock()
	if !b.CLI || b.Status != botActive {
		return s.cliRevoke(ctx, b)
	}
	secret, err := s.open(b.ID, b.secret)
	if err != nil {
		return fmt.Errorf("the app secret cannot be read with this master key")
	}
	ops, _ := s.connect(b.AppID, secret, b.Brand)
	token, err := ops.TenantToken(ctx)
	if err != nil {
		return fmt.Errorf("Feishu gave no tenant token for the app: %w", err)
	}
	if b.CLIVaultID == "" {
		name := b.Name
		if name == "" {
			name = b.AppID
		}
		var v struct {
			ID string `json:"id"`
		}
		if err := s.oac.call(ctx, b.GroupID, "POST", "/v1/vaults", map[string]any{"display_name": name, "metadata": map[string]string{"feishu_bot": b.ID}}, &v); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, "UPDATE plugin_feishu_bots SET cli_vault_id = ? WHERE id = ?", v.ID, b.ID); err != nil {
			return err
		}
		b.CLIVaultID = v.ID
	}
	if err := s.cliCredentials(ctx, b, token); err != nil {
		return err
	}
	if err := s.nameVault(ctx, b.GroupID, b.AgentID, b.CLIVaultID, true); err != nil {
		return err
	}
	return s.cliEnvironment(ctx, b)
}

// cliCredentials writes the bot's values and token into its vault, where they differ.
func (s *Service) cliCredentials(ctx context.Context, b *bot, token string) error {
	base := "/v1/vaults/" + url.PathEscape(b.CLIVaultID) + "/credentials"
	var list struct {
		Data []struct {
			ID   string `json:"id"`
			Auth struct {
				Name  string `json:"secret_name"`
				Value string `json:"value"`
			} `json:"auth"`
		} `json:"data"`
	}
	if err := s.oac.call(ctx, b.GroupID, "GET", base, nil, &list); err != nil {
		return err
	}
	have := map[string]string{}  // name: credential ID
	value := map[string]string{} // name: plain value
	for _, c := range list.Data {
		have[c.Auth.Name], value[c.Auth.Name] = c.ID, c.Auth.Value
	}
	for name, want := range cliValues(b) {
		auth := map[string]any{"type": "environment_variable", "value": want}
		switch {
		case have[name] == "":
			auth["secret_name"] = name
			if err := s.oac.call(ctx, b.GroupID, "POST", base, map[string]any{"auth": auth}, nil); err != nil {
				return err
			}
		case value[name] != want:
			if err := s.oac.call(ctx, b.GroupID, "POST", base+"/"+url.PathEscape(have[name]), map[string]any{"auth": auth}, nil); err != nil {
				return err
			}
		}
	}
	s.mu.Lock()
	written := s.cliTokens[b.ID] == token && have[cliToken] != ""
	s.mu.Unlock()
	if written {
		return nil
	}
	auth := map[string]any{"type": "environment_variable", "secret_value": token}
	var err error
	if have[cliToken] == "" {
		auth["secret_name"] = cliToken
		auth["networking"] = map[string]any{"type": "limited", "allowed_hosts": []string{cliHost(b.Brand)}}
		auth["injection_location"] = map[string]any{"bearer": true}
		err = s.oac.call(ctx, b.GroupID, "POST", base, map[string]any{"auth": auth}, nil)
	} else {
		err = s.oac.call(ctx, b.GroupID, "POST", base+"/"+url.PathEscape(have[cliToken]), map[string]any{"auth": auth}, nil)
	}
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.cliTokens[b.ID] = token
	s.mu.Unlock()
	return nil
}

// nameVault adds the vault to the Agent's vaults, or takes it out.
func (s *Service) nameVault(ctx context.Context, group, agentID, vaultID string, named bool) error {
	path := "/v1/agents/" + url.PathEscape(agentID)
	var agent struct {
		Version  int64    `json:"version"`
		VaultIDs []string `json:"vault_ids"`
	}
	if err := s.oac.call(ctx, group, "GET", path, nil, &agent); err != nil {
		return err
	}
	if slices.Contains(agent.VaultIDs, vaultID) == named {
		return nil
	}
	ids := slices.DeleteFunc(slices.Clone(agent.VaultIDs), func(id string) bool { return id == vaultID })
	if named {
		ids = append(ids, vaultID)
	}
	if ids == nil {
		ids = []string{}
	}
	return s.oac.call(ctx, group, "POST", path, map[string]any{"version": agent.Version, "vault_ids": ids}, nil)
}

// cliEnvironment adds the step that installs the tool to the bot's environment, unless the
// environment already installs it.
func (s *Service) cliEnvironment(ctx context.Context, b *bot) error {
	path := "/v1/environments/" + url.PathEscape(b.EnvironmentID)
	var env struct {
		Config map[string]any `json:"config"`
	}
	if err := s.oac.call(ctx, b.GroupID, "GET", path, nil, &env); err != nil {
		return err
	}
	if env.Config == nil {
		env.Config = map[string]any{}
	}
	packages, _ := env.Config["packages"].(map[string]any)
	npm, _ := packages["npm"].([]any)
	for _, p := range npm {
		if name, _ := p.(string); name == "@larksuite/cli" || strings.HasPrefix(name, "@larksuite/cli@") {
			return nil
		}
	}
	steps, _ := env.Config["steps"].([]any)
	for _, st := range steps {
		if m, _ := st.(map[string]any); m != nil {
			if args, _ := m["args"].([]any); len(args) == 1 && args[0] == cliInstall {
				return nil
			}
		}
	}
	env.Config["steps"] = append(steps, map[string]any{"type": "RUN", "args": []string{cliInstall}})
	return s.oac.call(ctx, b.GroupID, "POST", path, map[string]any{"config": env.Config}, nil)
}

// cliRevoke takes the bot's vault from its Agent and archives it. Sessions that have it lose
// the token from their next request.
func (s *Service) cliRevoke(ctx context.Context, b *bot) error {
	if b.CLIVaultID == "" {
		return nil
	}
	// First out of the Agent: an Agent that names an archived vault cannot start sessions.
	if err := s.nameVault(ctx, b.GroupID, b.AgentID, b.CLIVaultID, false); err != nil && !gone(err) {
		return err
	}
	if err := s.oac.call(ctx, b.GroupID, "POST", "/v1/vaults/"+url.PathEscape(b.CLIVaultID)+"/archive", nil, nil); err != nil && !gone(err) {
		return err
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE plugin_feishu_bots SET cli_vault_id = '' WHERE id = ?", b.ID); err != nil {
		return err
	}
	b.CLIVaultID = ""
	s.mu.Lock()
	delete(s.cliTokens, b.ID)
	s.mu.Unlock()
	return nil
}

func gone(err error) bool {
	ae := refused(err)
	return ae != nil && ae.Status == http.StatusNotFound
}

// cliSweep keeps every bot's token fresh and finishes what an earlier change left undone.
func (s *Service) cliSweep() {
	bots, err := s.listBots(s.ctx, "cli = 1 OR cli_vault_id <> ''")
	if err != nil {
		return
	}
	for i := range bots {
		if err := s.cliSync(s.ctx, &bots[i]); err != nil && s.ctx.Err() == nil {
			log.Printf("feishu: bot %s: the Feishu CLI for its Agent: %v", bots[i].ID, err)
		}
	}
}

// cliTaken is the other bot of the space that already lets agentID use the tool, if any:
// the tool reads one app from the environment, so an Agent can act as one bot only.
func (s *Service) cliTaken(ctx context.Context, b *bot) (string, error) {
	others, err := s.listBots(ctx, "group_id = ? AND agent_id = ? AND cli = 1 AND id <> ?", b.GroupID, b.AgentID, b.ID)
	if err != nil || len(others) == 0 {
		return "", err
	}
	return others[0].ID, nil
}
