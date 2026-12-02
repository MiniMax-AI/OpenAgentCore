// Package harness implements the static HarnessRegistry, bidirectional stdio JSON-RPC 2.0
// DriverProcess host client, and stateless AnswerPool for multi-harness isolation.
package harness

import (
	"fmt"
	"strings"
	"sync"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// Registry holds validated immutable HarnessDeclarations keyed by (id, version).
type Registry struct {
	mu        sync.RWMutex
	primaryID string
	byKey     map[string]contracts.HarnessDeclaration
	defaults  map[string]contracts.HarnessDeclaration
}

func NewRegistry(decls ...contracts.HarnessDeclaration) (*Registry, error) {
	r := &Registry{
		byKey:    make(map[string]contracts.HarnessDeclaration),
		defaults: make(map[string]contracts.HarnessDeclaration),
	}
	for _, d := range decls {
		if err := r.Register(d); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func keyOf(id, version string) string {
	return id + "@" + version
}

func (r *Registry) Register(decl contracts.HarnessDeclaration) error {
	if err := contracts.ValidateHarnessDeclaration(decl); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.primaryID == "" {
		r.primaryID = decl.ID
	}
	k := keyOf(decl.ID, decl.Version)
	r.byKey[k] = decl
	r.defaults[decl.ID] = decl
	return nil
}

func (r *Registry) Get(id, version string) (contracts.HarnessDeclaration, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	targetID := strings.TrimSpace(id)
	if targetID == "" || targetID == "default" {
		if _, hasDefault := r.defaults["default"]; hasDefault {
			targetID = "default"
		} else {
			targetID = r.primaryID
		}
	}
	if targetID == "" {
		return contracts.HarnessDeclaration{}, false
	}
	ver := strings.TrimSpace(version)
	if ver == "" {
		d, ok := r.defaults[targetID]
		return d, ok
	}
	d, ok := r.byKey[keyOf(targetID, ver)]
	return d, ok
}

func (r *Registry) MustGet(id, version string) (contracts.HarnessDeclaration, error) {
	d, ok := r.Get(id, version)
	if !ok {
		return contracts.HarnessDeclaration{}, fmt.Errorf("unknown harness declaration %q version %q", id, version)
	}
	return d, nil
}

// List returns a snapshot of all registered harness declarations.
func (r *Registry) List() []contracts.HarnessDeclaration {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]contracts.HarnessDeclaration, 0, len(r.byKey))
	for _, d := range r.byKey {
		out = append(out, d)
	}
	return out
}
