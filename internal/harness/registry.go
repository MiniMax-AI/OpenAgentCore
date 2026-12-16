// Package harness implements the static HarnessRegistry, bidirectional stdio JSON-RPC 2.0
// DriverProcess host client, and stateless AnswerPool for multi-harness isolation.
package harness

import (
	"fmt"
	"strings"
	"sync"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// DefaultHarness is how an agent that names no harness is recorded. It is not the id of
// any harness.
const DefaultHarness = "default"

// Registry holds the harnesses a server can run agents with, keyed by (id, version). One
// of them is the default: the harness of an agent that names none.
type Registry struct {
	mu        sync.RWMutex
	defaultID string
	byKey     map[string]contracts.HarnessDeclaration
	latest    map[string]contracts.HarnessDeclaration
}

// NewRegistry takes the default harness, and the others an agent can name.
func NewRegistry(def contracts.HarnessDeclaration, others ...contracts.HarnessDeclaration) (*Registry, error) {
	r := &Registry{
		defaultID: def.ID,
		byKey:     make(map[string]contracts.HarnessDeclaration),
		latest:    make(map[string]contracts.HarnessDeclaration),
	}
	for _, d := range append([]contracts.HarnessDeclaration{def}, others...) {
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
	if decl.ID == DefaultHarness {
		return fmt.Errorf("a harness cannot have the id %q: it stands for the server's default harness", DefaultHarness)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.byKey[keyOf(decl.ID, decl.Version)] = decl
	r.latest[decl.ID] = decl
	return nil
}

// Get gives the harness with that id, and the default harness for an agent that names
// none. Without a version it is the one registered last under the id.
func (r *Registry) Get(id, version string) (contracts.HarnessDeclaration, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	targetID := strings.TrimSpace(id)
	if targetID == "" || targetID == DefaultHarness {
		targetID = r.defaultID
	}
	ver := strings.TrimSpace(version)
	if ver == "" {
		d, ok := r.latest[targetID]
		return d, ok
	}
	d, ok := r.byKey[keyOf(targetID, ver)]
	return d, ok
}

// Default gives the default harness.
func (r *Registry) Default() contracts.HarnessDeclaration {
	d, _ := r.Get(DefaultHarness, "")
	return d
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
