// Package harness implements the registry of installed harness builds, the bidirectional
// stdio JSON-RPC 2.0 DriverProcess host client, and the stateless AnswerPool.
package harness

import (
	"fmt"
	"log"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// Entry is one harness build the installation lists, with why it cannot run when it
// cannot.
type Entry struct {
	Decl contracts.HarnessDeclaration
	// Default is set on the version an agent gets when it names the harness without one.
	Default bool
	// Failed is why the build is not available; empty when it is.
	Failed string
	// src is the manifest entry the build was loaded from.
	src *ManifestEntry
	// kept is set on a build that the manifest does not list and that is kept for the
	// sessions bound to it. Nothing else runs it.
	kept bool
}

// Registry holds the harness builds of an installation, keyed by (id, version), and the
// installation's default harness.
type Registry struct {
	mu       sync.RWMutex
	entries  []*Entry
	problems []string
	defID    string
	defVer   string
}

func NewRegistry() *Registry {
	return &Registry{}
}

func keyOf(id, version string) string {
	return id + "@" + version
}

// buildKey names one build: the same id and version may name a listed build and a kept one.
func buildKey(decl contracts.HarnessDeclaration) string {
	return keyOf(decl.ID, decl.Version) + "@" + decl.DriverDigest
}

// Load reads a manifest and checks each entry against its files. An entry that fails is
// kept with the reason, and the reason is logged; a manifest that cannot be read leaves
// the registry empty with the reason.
func Load(path, nodeBin string) *Registry {
	r := NewRegistry()
	if strings.TrimSpace(path) == "" {
		r.problem("no harness manifest is set (-harness-manifest or OAC_HARNESS_MANIFEST), so no session can run")
		return r
	}
	m, err := ReadManifest(path)
	if err != nil {
		r.problem(fmt.Sprintf("the harness manifest %v", err))
		return r
	}
	var node string
	var nodeErr error
	for _, e := range m.Harnesses {
		if e.Driver.Runtime == "node" {
			node, nodeErr = ResolveNodeBinary(nodeBin)
			break
		}
	}
	base := filepath.Dir(path)
	count := map[string]int{}
	defaults := map[string]int{}
	for _, e := range m.Harnesses {
		count[keyOf(e.ID, e.Version)]++
		if e.Default {
			defaults[e.ID]++
		}
	}
	for i := range m.Harnesses {
		e := &m.Harnesses[i]
		decl, err := e.declaration(base, node, nodeErr)
		if err == nil && count[keyOf(e.ID, e.Version)] > 1 {
			err = fmt.Errorf("%s@%s is listed more than once", e.ID, e.Version)
		}
		if err == nil && e.Default && defaults[e.ID] > 1 {
			err = fmt.Errorf("more than one version of %s is marked default", e.ID)
		}
		ent := &Entry{Decl: decl, Default: e.Default, src: e}
		ent.Decl.ID, ent.Decl.Version = e.ID, e.Version
		if err != nil {
			ent.Failed = err.Error()
			log.Printf("harness %s@%s is not available: %s", e.ID, e.Version, ent.Failed)
		} else {
			caps := strings.Join(decl.Capabilities, ", ")
			if caps == "" {
				caps = "none"
			}
			log.Printf("harness %s@%s is installed; capabilities: %s", e.ID, e.Version, caps)
		}
		r.entries = append(r.entries, ent)
	}
	return r
}

func (r *Registry) problem(msg string) {
	log.Print(msg)
	r.problems = append(r.problems, msg)
}

// Register adds a build that is available, as a test or a caller that checked it does.
func (r *Registry) Register(decl contracts.HarnessDeclaration) error {
	if err := contracts.ValidateHarnessDeclaration(decl); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.find(decl.ID, decl.Version) != nil {
		return fmt.Errorf("%s@%s is registered already", decl.ID, decl.Version)
	}
	r.entries = append(r.entries, &Entry{Decl: decl})
	return nil
}

// SetDefault sets the installation's default harness from "id" or "id@version". The
// harness need not be available: a session that would use it is refused with the reason.
func (r *Registry) SetDefault(setting string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.defID, r.defVer, _ = strings.Cut(strings.TrimSpace(setting), "@")
	if r.defID == "" {
		return
	}
	if _, err := r.resolveLocked(r.defID, r.defVer); err != nil {
		log.Print("the default harness: " + err.Error())
	}
}

// Default gives the default harness as it is set.
func (r *Registry) Default() (id, version string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.defID, r.defVer
}

// Disable makes a build unavailable from now on.
func (r *Registry) Disable(decl contracts.HarnessDeclaration, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if e := r.bound(decl.Binding()); e != nil && e.Failed == "" {
		e.Failed = reason
		log.Printf("harness %s@%s is not available: %s", decl.ID, decl.Version, reason)
	}
}

// find gives the build the manifest lists for an id and a version.
func (r *Registry) find(id, version string) *Entry {
	for _, e := range r.entries {
		if e.Decl.ID == id && e.Decl.Version == version && !e.kept {
			return e
		}
	}
	return nil
}

// bound gives the build with a binding's digest, else the build of its id and version,
// listed before kept.
func (r *Registry) bound(b contracts.HarnessBinding) *Entry {
	var first *Entry
	for _, e := range r.entries {
		if e.Decl.ID != b.ID || e.Decl.Version != b.Version {
			continue
		}
		if b.DriverDigest != "" && e.Decl.DriverDigest == b.DriverDigest {
			return e
		}
		if first == nil || first.kept && !e.kept {
			first = e
		}
	}
	return first
}

// Resolve gives the build an agent's harness names: the default harness when it names
// none, and the harness's default version when it names no version. It never gives
// another build than that: one that is not available is an error with the reason.
func (r *Registry) Resolve(ref *contracts.HarnessRef) (contracts.HarnessDeclaration, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if ref == nil || strings.TrimSpace(ref.ID) == "" {
		if r.defID == "" {
			return contracts.HarnessDeclaration{}, fmt.Errorf("the agent names no harness, and the installation sets no default one. %s", r.installedLocked())
		}
		decl, err := r.resolveLocked(r.defID, r.defVer)
		if err != nil {
			return decl, fmt.Errorf("the agent names no harness, and the default harness: %w", err)
		}
		return decl, nil
	}
	return r.resolveLocked(strings.TrimSpace(ref.ID), strings.TrimSpace(ref.Version))
}

func (r *Registry) resolveLocked(id, version string) (contracts.HarnessDeclaration, error) {
	versions := r.versionsLocked(id, false)
	if len(versions) == 0 {
		return contracts.HarnessDeclaration{}, fmt.Errorf("the harness %q is not installed. %s", id, r.installedLocked())
	}
	var pick *Entry
	if version == "" {
		pick = defaultVersion(versions)
	} else if pick = r.find(id, version); pick == nil {
		return contracts.HarnessDeclaration{}, fmt.Errorf("the harness %s has no version %q. %s", id, version, r.installedLocked())
	}
	if pick.Failed != "" {
		return contracts.HarnessDeclaration{}, fmt.Errorf("the harness %s@%s is not available: %s", id, pick.Decl.Version, pick.Failed)
	}
	return pick.Decl, nil
}

// versionsLocked gives the builds the manifest lists for an id, or with kept the ones the
// installation kept for their sessions.
func (r *Registry) versionsLocked(id string, kept bool) []*Entry {
	var versions []*Entry
	for _, e := range r.entries {
		if e.Decl.ID == id && e.kept == kept {
			versions = append(versions, e)
		}
	}
	return versions
}

// defaultVersion is the version the manifest marks default, else the highest.
func defaultVersion(versions []*Entry) *Entry {
	for _, e := range versions {
		if e.Default {
			return e
		}
	}
	return slices.MaxFunc(versions, func(a, b *Entry) int { return CompareVersions(a.Decl.Version, b.Decl.Version) })
}

// installedLocked says which builds are available.
func (r *Registry) installedLocked() string {
	var names []string
	for _, e := range r.entries {
		if e.Failed == "" && !e.kept {
			names = append(names, keyOf(e.Decl.ID, e.Decl.Version))
		}
	}
	if len(names) == 0 {
		return "No harness is installed."
	}
	slices.Sort(names)
	return "Installed: " + strings.Join(names, ", ") + "."
}

// Bound gives the build a session is bound to, and only that build: an error says why it
// cannot run. A session from before bindings were stored, which has no digests, always
// ran what was installed at each turn: it gets its version when that is installed, else
// the default version of its harness, else, when the manifest no longer lists its
// harness, the highest version of it the installation kept.
func (r *Registry) Bound(b contracts.HarnessBinding) (contracts.HarnessDeclaration, error) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	name := keyOf(b.ID, b.Version)
	e := r.bound(b)
	if e == nil && b.DriverDigest == "" {
		versions := r.versionsLocked(b.ID, false)
		if len(versions) == 0 {
			versions = r.versionsLocked(b.ID, true)
		}
		if len(versions) > 0 {
			e = defaultVersion(versions)
			name = keyOf(b.ID, e.Decl.Version)
		}
	}
	switch {
	case e == nil:
		return contracts.HarnessDeclaration{}, &NotInstalledError{Build: name}
	case e.Failed != "":
		return contracts.HarnessDeclaration{}, fmt.Errorf("the harness %s this session runs with is not available: %s", name, e.Failed)
	case b.DriverDigest != "" && (b.DriverDigest != e.Decl.DriverDigest || b.WorkerSHA256 != e.Decl.WorkerArtifactSHA256):
		return contracts.HarnessDeclaration{}, fmt.Errorf("the harness %s this session runs with has changed since the session started (driver %.12s, worker %.12s; installed driver %.12s, worker %.12s)",
			name, b.DriverDigest, b.WorkerSHA256, e.Decl.DriverDigest, e.Decl.WorkerArtifactSHA256)
	}
	return e.Decl, nil
}

// NotInstalledError is why a session cannot run: the build it is bound to is not installed
// any more, and no other build runs it. A new session runs with what is installed.
type NotInstalledError struct {
	Build string // id@version
}

func (e *NotInstalledError) Error() string {
	return fmt.Sprintf("the harness %s this session runs with is no longer installed. Start a new session to continue.", e.Build)
}

// Available gives the builds that can run, kept ones too.
func (r *Registry) Available() []contracts.HarnessDeclaration {
	r.mu.RLock()
	defer r.mu.RUnlock()
	var out []contracts.HarnessDeclaration
	for _, e := range r.entries {
		if e.Failed == "" {
			out = append(out, e.Decl)
		}
	}
	return out
}

// Entries gives every listed build, available or not, and the problems: why the manifest
// could not be read, or a kept build cannot run.
func (r *Registry) Entries() ([]Entry, []string) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]Entry, 0, len(r.entries))
	for _, e := range r.entries {
		if !e.kept {
			out = append(out, *e)
		}
	}
	return out, slices.Clone(r.problems)
}

// DefaultVersionOf gives the version an agent that names the harness without one gets.
func (r *Registry) DefaultVersionOf(id string) string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	versions := r.versionsLocked(id, false)
	if len(versions) == 0 {
		return ""
	}
	return defaultVersion(versions).Decl.Version
}
