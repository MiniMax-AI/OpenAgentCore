package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// AgentCredentialNeed is one environment variable an agent says it needs from a vault: a
// secret with the hosts it may be sent to, or a plain value. An agent names what it needs
// and never holds a value, so its definition can be copied to another workspace.
type AgentCredentialNeed struct {
	Name         string   `json:"name"`
	Secret       bool     `json:"secret,omitempty"`
	AllowedHosts []string `json:"allowed_hosts,omitempty"`
}

// AgentCredentials reads an agent's vault_ids (the vaults every session of the agent gets)
// and credentials (what it needs from them), and says what is wrong with them.
func AgentCredentials(agent contracts.RawJSON) (vaultIDs []string, needs []AgentCredentialNeed, err error) {
	var body struct {
		VaultIDs    []string              `json:"vault_ids"`
		Credentials []AgentCredentialNeed `json:"credentials"`
	}
	if err := json.Unmarshal(agent, &body); err != nil {
		return nil, nil, &InvalidInputError{Message: "vault_ids must be a list of vault IDs, and credentials a list of {name, secret, allowed_hosts}"}
	}
	seen := map[string]bool{}
	for i, id := range body.VaultIDs {
		if id = strings.TrimSpace(id); id == "" || seen[id] {
			return nil, nil, &InvalidInputError{Message: fmt.Sprintf("vault_ids[%d] is empty or repeated", i)}
		}
		seen[id] = true
		vaultIDs = append(vaultIDs, id)
	}
	if len(body.Credentials) > 32 {
		return nil, nil, &InvalidInputError{Message: "credentials takes at most 32 entries"}
	}
	names := map[string]bool{}
	for i, need := range body.Credentials {
		name, err := validateEnvVarSecretName(need.Name)
		if err != nil {
			return nil, nil, &InvalidInputError{Message: fmt.Sprintf("credentials[%d].name: %s", i, strings.TrimPrefix(err.Error(), "environment_variable.secret_name "))}
		}
		if names[name] {
			return nil, nil, &InvalidInputError{Message: fmt.Sprintf("credentials names %q twice", name)}
		}
		names[name] = true
		switch {
		case !need.Secret && len(need.AllowedHosts) > 0:
			return nil, nil, &InvalidInputError{Message: fmt.Sprintf("credentials[%d]: allowed_hosts is for a secret; %s is a plain value", i, name)}
		case need.Secret:
			hosts := make([]any, len(need.AllowedHosts))
			for j, h := range need.AllowedHosts {
				hosts[j] = h
			}
			if len(hosts) == 0 {
				return nil, nil, &InvalidInputError{Message: fmt.Sprintf("credentials[%d]: the secret %s needs allowed_hosts, the hosts it may be sent to", i, name)}
			}
			if _, err := validateCredentialNetworking(map[string]any{"type": "limited", "allowed_hosts": hosts}); err != nil {
				return nil, nil, &InvalidInputError{Message: fmt.Sprintf("credentials[%d]: %s", i, err.Error())}
			}
		}
		needs = append(needs, need)
	}
	return vaultIDs, needs, nil
}

// MissingAgentCredentials returns the needs that no active credential of the vaults
// provides. A name the vaults hold as a plain value where the agent needs a secret, or the
// other way round, is an error: entering it again would not change which one is used.
func (s *VaultStore) MissingAgentCredentials(ctx context.Context, groupID string, vaultIDs []string, needs []AgentCredentialNeed) ([]AgentCredentialNeed, error) {
	if len(needs) == 0 {
		return nil, nil
	}
	have, err := s.ResolveEnvCredentialsTx(ctx, s.db, groupID, vaultIDs)
	if err != nil {
		return nil, err
	}
	held := map[string]EnvCredential{}
	for _, c := range have {
		held[c.EnvVar] = c
	}
	kind := map[bool]string{true: "a secret", false: "a plain value"}
	var missing []AgentCredentialNeed
	for _, need := range needs {
		c, ok := held[need.Name]
		switch {
		case !ok:
			missing = append(missing, need)
		case c.Secret != need.Secret:
			return nil, &InvalidInputError{Message: fmt.Sprintf(
				"the agent needs %s as %s, and vault %s holds it as %s (credential %s). Archive that credential, or change what the agent asks for.",
				need.Name, kind[need.Secret], c.VaultID, kind[c.Secret], c.CredentialID)}
		}
	}
	return missing, nil
}

// sessionVaults settles which vaults a new session gets and whether it may start with
// them: the agent's vaults first, then the session's own. It refuses when the agent needs
// a credential none of them has, and when they hold a secret that the installation's
// sandboxes cannot keep out of the sandbox.
func (s *SessionMetadataStore) sessionVaults(ctx context.Context, groupID string, agentRaw contracts.RawJSON, summary ParsedAgentSummary, own []string) ([]string, error) {
	agentVaults, needs, err := AgentCredentials(agentRaw)
	if err != nil {
		return nil, err
	}
	var vaultIDs []string
	seen := map[string]bool{}
	for _, id := range append(agentVaults, own...) {
		if id = strings.TrimSpace(id); id != "" && !seen[id] {
			seen[id] = true
			vaultIDs = append(vaultIDs, id)
		}
	}
	if s.vaults == nil || (len(vaultIDs) == 0 && len(needs) == 0) {
		return vaultIDs, nil
	}
	if err := s.vaults.VerifyActiveVaults(ctx, groupID, vaultIDs); err != nil {
		return nil, err
	}
	missing, err := s.vaults.MissingAgentCredentials(ctx, groupID, vaultIDs, needs)
	if err != nil {
		return nil, err
	}
	if len(missing) > 0 {
		names := make([]string, len(missing))
		for i, m := range missing {
			names[i] = m.Name
		}
		return nil, &InvalidInputError{Message: fmt.Sprintf(
			"agent %s needs credentials that its vaults do not have: %s. Run `oac agents connect %s` and open the link to enter them, or add them to one of the agent's vaults.",
			summary.Name, strings.Join(names, ", "), summary.ID)}
	}
	// With sandboxes of several kinds the session may land on one that can keep a secret;
	// the one that cannot still refuses when asked to start.
	if s.sandboxKinds == nil {
		return vaultIDs, nil
	}
	kinds := s.sandboxKinds(ctx)
	for _, kind := range kinds {
		if kind != "e2b" {
			return vaultIDs, nil
		}
	}
	if len(kinds) == 0 {
		return vaultIDs, nil
	}
	creds, err := s.vaults.ResolveEnvCredentialsTx(ctx, s.db, groupID, vaultIDs)
	if err != nil {
		return nil, err
	}
	for _, c := range creds {
		if c.Secret {
			return nil, &InvalidInputError{Message: fmt.Sprintf(
				"vault %s holds the secret %s (credential %s), and this installation's sandboxes are e2b: they run outside this server, so a secret could only be used by putting its real value into the sandbox. Start the session without that vault, or run sandboxes with docker or microsandbox.",
				c.VaultID, c.EnvVar, c.CredentialID)}
		}
	}
	return vaultIDs, nil
}
