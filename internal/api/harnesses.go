package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// checkAgentHarness checks the harness an agent names. One the caller states must be
// installed; null removes it, and the agent then runs with the installation's default.
// When the agent names a harness that is installed, the harness must have what the agent
// needs. An agent keeps a harness it named before even when that is gone now: a session
// of it is refused when it is created.
func (cp *ControlPlane) checkAgentHarness(ctx context.Context, groupID string, obj *store.OrderedObject, stated bool) error {
	raw, has := obj.Fields["harness"]
	if has && (len(raw) == 0 || string(raw) == "null") {
		obj.Delete("harness")
		has = false
	}
	if !has || cp.Harnesses == nil {
		return nil
	}
	var h map[string]any
	if err := json.Unmarshal(raw, &h); err != nil || h == nil {
		return &store.InvalidInputError{Message: "harness must be a JSON object"}
	}
	id, ok := h["id"].(string)
	if !ok || strings.TrimSpace(id) == "" {
		return &store.InvalidInputError{Message: "harness.id must be a non-empty string"}
	}
	ref := contracts.HarnessRef{ID: strings.TrimSpace(id)}
	if v, there := h["version"]; there && v != nil {
		ver, ok := v.(string)
		if !ok || strings.TrimSpace(ver) == "" {
			return &store.InvalidInputError{Message: "harness.version must be a non-empty string"}
		}
		ref.Version = strings.TrimSpace(ver)
	}
	build, err := cp.Harnesses.Resolve(&ref)
	if err != nil {
		if stated {
			return &store.InvalidInputError{Message: err.Error()}
		}
		return nil
	}
	if stated {
		b, _ := json.Marshal(ref)
		obj.Set("harness", b)
	}
	agent, err := obj.MarshalRaw()
	if err != nil {
		return err
	}
	needs, err := cp.Agents.HarnessNeeds(ctx, groupID, agent)
	if err != nil {
		return err
	}
	var name string
	_ = json.Unmarshal(obj.Fields["name"], &name)
	return store.HarnessLacks(build, name, needs)
}

// harnessView is one installed harness build.
type harnessView struct {
	Type           string                    `json:"type"`
	ID             string                    `json:"id"`
	Version        string                    `json:"version"`
	Default        bool                      `json:"default"` // the version an agent naming only the id runs with
	Status         string                    `json:"status"`
	Reason         string                    `json:"reason,omitempty"`
	Protocol       int                       `json:"protocol"`
	Capabilities   []string                  `json:"capabilities"`
	ModelProtocols []contracts.ModelProtocol `json:"model_protocols"`
	Thinking       bool                      `json:"thinking"`
}

// handleHarnesses serves GET /v1/harnesses: the installed harness builds and the
// installation's default harness. Anyone sees what is available; an administrator also
// sees what is not, and why.
func (cp *ControlPlane) handleHarnesses(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, rest []string) {
	if cp.Harnesses == nil || dialect == contracts.DialectCMA || len(rest) != 0 {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "harnesses is only available on /v1"))
		return
	}
	p, _ := PrincipalFromContext(r.Context())
	admin := p != nil && p.Admin
	entries, problems := cp.Harnesses.Entries()
	data := []harnessView{}
	for _, e := range entries {
		if e.Failed != "" && !admin {
			continue
		}
		v := harnessView{
			Type: "harness", ID: e.Decl.ID, Version: e.Decl.Version, Default: cp.Harnesses.DefaultVersionOf(e.Decl.ID) == e.Decl.Version,
			Status: "available", Protocol: e.Decl.Protocol, Capabilities: e.Decl.Capabilities, ModelProtocols: e.Decl.SupportedProtocols, Thinking: e.Decl.SupportsThinking,
		}
		if v.Capabilities == nil {
			v.Capabilities = []string{}
		}
		if v.ModelProtocols == nil {
			v.ModelProtocols = []contracts.ModelProtocol{}
		}
		if e.Failed != "" {
			v.Status, v.Reason = "failed", e.Failed
		}
		data = append(data, v)
	}
	slices.SortFunc(data, func(a, b harnessView) int {
		if c := strings.Compare(a.ID, b.ID); c != 0 {
			return c
		}
		return harness.CompareVersions(b.Version, a.Version)
	})
	out := map[string]any{"data": data, "default_harness": nil}
	if id, ver := cp.Harnesses.Default(); id != "" {
		def := map[string]any{"id": id, "version": nil, "status": "available"}
		if ver != "" {
			def["version"] = ver
		}
		if _, err := cp.Harnesses.Resolve(nil); err != nil {
			def["status"] = "unavailable"
			if admin {
				def["reason"] = err.Error()
			}
		}
		out["default_harness"] = def
	}
	if admin {
		if problems == nil {
			problems = []string{}
		}
		out["problems"] = problems
	}
	writeJSON(w, http.StatusOK, out)
}
