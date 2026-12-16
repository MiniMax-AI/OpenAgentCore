package api

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// A connect link is how an agent gets the credentials it needs: someone with access to the
// agent makes the link, and whoever has the values opens it and enters them. See
// store.AgentConnect for what the link may do.

func presentAgentConnect(c *store.AgentConnect, nowMs int64) map[string]any {
	out := map[string]any{
		"type":       "agent_connect",
		"id":         c.ID,
		"agent_id":   c.AgentID,
		"vault_id":   c.VaultID,
		"status":     c.Status(nowMs),
		"expires_at": isoMs(c.ExpiresAt),
		"used_at":    isoPtr(c.UsedAt),
	}
	if c.Token != "" {
		// The page is the Console's, so the caller puts its own address in front.
		out["token"], out["path"] = c.Token, "/ma/connect/"+c.Token
	}
	return out
}

// missingCredentials reads what the agent needs and its vaults do not have. vaultID is a
// vault to count besides the agent's own.
func (cp *ControlPlane) missingCredentials(ctx context.Context, groupID, agentID, vaultID string) (*store.AgentHeadRecord, []string, []store.AgentCredentialNeed, []store.AgentCredentialNeed, error) {
	head, err := cp.Agents.GetAgentHead(ctx, groupID, agentID, nil)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	vaultIDs, needs, err := store.AgentCredentials(head.Body)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	all := vaultIDs
	if vaultID != "" {
		all = append(append([]string(nil), vaultIDs...), vaultID)
	}
	missing, err := cp.Vaults.MissingAgentCredentials(ctx, groupID, all, needs)
	return head, vaultIDs, needs, missing, err
}

func (cp *ControlPlane) createAgentConnect(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, groupID, agentID string) {
	if err := checkQueryParams(r, dialect); err != nil {
		writeStoreError(w, err)
		return
	}
	if cp.Vaults == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "vaults store is not configured"))
		return
	}
	ctx := r.Context()
	head, vaultIDs, needs, missing, err := cp.missingCredentials(ctx, groupID, agentID, "")
	switch {
	case err != nil:
		writeStoreError(w, err)
		return
	case head.ArchivedAt != nil:
		writeStoreError(w, &store.InvalidInputError{Message: "agent " + agentID + " is archived"})
		return
	case len(needs) == 0:
		writeStoreError(w, &store.InvalidInputError{Message: "agent " + head.Name + ` names no credentials. Say what it needs first, for example "credentials": [{"name": "API_KEY", "secret": true, "allowed_hosts": ["api.example.com"]}]`})
		return
	case len(missing) == 0:
		writeStoreError(w, &store.InvalidInputError{Message: "agent " + head.Name + " has every credential it needs; to change one, update it in the agent's vault"})
		return
	}
	// The values go into the agent's first vault. An agent without one gets one now, by
	// this signed-in caller, so that the link itself never changes the agent.
	vaultID := ""
	if len(vaultIDs) > 0 {
		vaultID = vaultIDs[0]
	} else {
		meta, _ := json.Marshal(map[string]string{"agent_id": agentID})
		vault, err := cp.Vaults.CreateVault(ctx, groupID, head.Name, meta)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		vaultID = vault.VaultID
		if _, err := cp.Agents.CreateOrUpdateAgent(ctx, groupID, agentID, nil, func(id string, version int64) (contracts.RawJSON, error) {
			cur, err := cp.Agents.GetAgentHead(ctx, groupID, id, nil)
			if err != nil {
				return nil, err
			}
			obj, err := store.ParseOrderedObject(cur.Body)
			if err != nil {
				return nil, err
			}
			ids, _ := json.Marshal([]string{vaultID})
			ver, _ := json.Marshal(version)
			obj.Set("vault_ids", ids)
			obj.Set("version", ver)
			return obj.MarshalRaw()
		}); err != nil {
			writeStoreError(w, err)
			return
		}
	}
	link, err := cp.Vaults.CreateAgentConnect(ctx, groupID, agentID, vaultID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	out := presentAgentConnect(link, 0)
	out["credentials"] = missing
	writeJSON(w, http.StatusOK, out)
}

func (cp *ControlPlane) getAgentConnect(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, groupID, agentID, connectID string) {
	if err := checkQueryParams(r, dialect); err != nil {
		writeStoreError(w, err)
		return
	}
	if cp.Vaults == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "vaults store is not configured"))
		return
	}
	link, now, err := cp.Vaults.GetAgentConnect(r.Context(), groupID, agentID, connectID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, presentAgentConnect(link, now))
}

// connectGuesses counts wrong link tokens by address: a token cannot be guessed, and this
// keeps anyone from trying at speed.
type connectGuesses struct {
	mu    sync.Mutex
	wrong map[string]*guessCount
}

type guessCount struct {
	n     int
	until time.Time
}

const maxConnectGuesses = 10

func (g *connectGuesses) blocked(addr string, count bool) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.wrong == nil {
		g.wrong = map[string]*guessCount{}
	}
	now := time.Now()
	c := g.wrong[addr]
	if c != nil && now.After(c.until) {
		delete(g.wrong, addr)
		c = nil
	}
	if count {
		if len(g.wrong) > 4096 {
			g.wrong = map[string]*guessCount{}
		}
		if c == nil {
			c = &guessCount{until: now.Add(time.Minute)}
			g.wrong[addr] = c
		}
		c.n++
		return false
	}
	return c != nil && c.n >= maxConnectGuesses
}

// handleConnectLink serves /v1/connect/{token} to whoever holds the link: GET says which
// values the agent still needs, POST stores them and ends the link. Neither needs a
// sign-in and neither returns a value.
func (cp *ControlPlane) handleConnectLink(w http.ResponseWriter, r *http.Request) {
	token := strings.TrimPrefix(r.URL.Path, "/v1/connect/")
	if cp.Vaults == nil || cp.Agents == nil || token == "" || strings.Contains(token, "/") || (r.Method != http.MethodGet && r.Method != http.MethodPost) {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "route not found"))
		return
	}
	// The link is a secret in the URL: keep it out of caches and referrers.
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	addr, _, _ := net.SplitHostPort(r.RemoteAddr)
	if cp.linkGuesses.blocked(addr, false) {
		writeAPIError(w, http.StatusTooManyRequests, contracts.NewAPIError(contracts.ErrorTypeRateLimit, "too many wrong links from this address; wait a minute"))
		return
	}
	ctx := r.Context()
	link, err := cp.Vaults.OpenAgentConnect(ctx, token)
	if err != nil {
		cp.linkGuesses.blocked(addr, true)
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "This link has been used or has expired. Ask for a new one."))
		return
	}
	head, _, _, missing, err := cp.missingCredentials(ctx, link.GroupID, link.AgentID, link.VaultID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]any{
			"type":        "agent_connect",
			"agent_name":  head.Name,
			"credentials": append([]store.AgentCredentialNeed{}, missing...),
			"expires_at":  isoMs(link.ExpiresAt),
		})
		return
	}
	raw, err := readBodyLimited(r)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	var req struct {
		Values map[string]string `json:"values"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		writeStoreError(w, &store.InvalidInputError{Message: `the body must be {"values": {name: value}}`})
		return
	}
	// Exactly the values the agent still needs: none left out, none besides.
	values := make([]store.ConnectValue, 0, len(missing))
	var absent []string
	for _, need := range missing {
		v, ok := req.Values[need.Name]
		if !ok || v == "" {
			absent = append(absent, need.Name)
		}
		delete(req.Values, need.Name)
		values = append(values, store.ConnectValue{Need: need, Value: v})
	}
	if len(absent) > 0 {
		writeStoreError(w, &store.InvalidInputError{Message: "a value is needed for " + strings.Join(absent, ", ")})
		return
	}
	if len(req.Values) > 0 {
		extra := make([]string, 0, len(req.Values))
		for name := range req.Values {
			extra = append(extra, name)
		}
		sort.Strings(extra)
		writeStoreError(w, &store.InvalidInputError{Message: "this link does not take " + strings.Join(extra, ", ")})
		return
	}
	if err := cp.Vaults.UseAgentConnect(ctx, link, values); err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"type": "agent_connect", "status": "used"})
}
