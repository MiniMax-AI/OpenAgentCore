package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// Keep makes the builds of sessions outlive the releases that ship them. dir holds a copy
// of every available build the manifest lists, at <id>/<version>/<driver_digest>, with its
// manifest entry beside it in <driver_digest>.json. Of the builds there that the manifest
// does not list, Keep adds the ones a session in bound is bound to, which only those
// sessions run, and deletes the others. It deletes the copies of a harness the manifest
// retires, whatever is bound to them.
func (r *Registry) Keep(dir string, bound []contracts.HarnessBinding, nodeBin string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	listed := map[string]bool{}
	for _, e := range r.entries {
		if e.src == nil {
			continue
		}
		listed[filepath.Join(e.src.ID, e.src.Version, e.src.DriverDigest)] = true
		if e.Failed != "" {
			continue
		}
		if err := keepCopy(dir, e); err != nil {
			r.problem(fmt.Sprintf("harness %s@%s is not kept in %s, so its sessions stop once the manifest no longer lists it: %v", e.Decl.ID, e.Decl.Version, dir, err))
		}
	}
	node := sync.OnceValues(func() (string, error) { return ResolveNodeBinary(nodeBin) })
	ids, _ := os.ReadDir(dir)
	for _, id := range ids {
		unlisted := len(r.versionsLocked(id.Name(), false)) == 0
		retired := slices.Contains(r.retired, id.Name())
		versions, _ := os.ReadDir(filepath.Join(dir, id.Name()))
		for _, v := range versions {
			at := filepath.Join(dir, id.Name(), v.Name())
			names, _ := os.ReadDir(at)
			keep := map[string]bool{}
			for _, n := range names {
				digest, ok := strings.CutSuffix(n.Name(), ".json")
				b := contracts.HarnessBinding{ID: id.Name(), Version: v.Name(), DriverDigest: digest}
				switch {
				case !ok, retired:
				case listed[filepath.Join(b.ID, b.Version, digest)]:
					keep[digest] = true
				case slices.ContainsFunc(bound, func(s contracts.HarnessBinding) bool {
					// A session from before bindings were stored has no digests. It runs its
					// version, or any kept one once the manifest no longer lists its harness.
					return s.ID == b.ID && (s.Version == b.Version && s.DriverDigest == digest ||
						s.DriverDigest == "" && (s.Version == b.Version || unlisted))
				}):
					keep[digest] = true
					r.entries = append(r.entries, r.kept(at, b, node))
				}
			}
			for _, n := range names {
				name, isEntry := strings.CutSuffix(n.Name(), ".json")
				if keep[name] {
					continue
				}
				if err := os.RemoveAll(filepath.Join(at, n.Name())); err != nil {
					log.Printf("the harness store: %v", err)
				} else if isEntry && retired {
					log.Printf("harness %s@%s (%.12s) is deleted from %s: the manifest retires %s", id.Name(), v.Name(), name, dir, id.Name())
				} else if isEntry {
					log.Printf("harness %s@%s (%.12s) is deleted from %s: the manifest does not list it, and no session that is not archived is bound to it", id.Name(), v.Name(), name, dir)
				}
			}
			_ = os.Remove(at) // when it is empty
		}
		_ = os.Remove(filepath.Join(dir, id.Name()))
	}
}

// kept gives the build stored at dir/<digest>, checked against its files.
func (r *Registry) kept(dir string, b contracts.HarnessBinding, node func() (string, error)) *Entry {
	m, err := ReadManifest(filepath.Join(dir, b.DriverDigest+".json"))
	if err == nil && (len(m.Harnesses) != 1 || m.Harnesses[0].ID != b.ID || m.Harnesses[0].Version != b.Version ||
		m.Harnesses[0].DriverDigest != b.DriverDigest || m.Harnesses[0].Dir != b.DriverDigest) {
		err = errors.New("its entry does not name the files beside it")
	}
	var decl contracts.HarnessDeclaration
	if err == nil {
		nodeBin, nodeErr := node()
		decl, err = m.Harnesses[0].declaration(dir, nodeBin, nodeErr)
	}
	if err != nil {
		r.problem(fmt.Sprintf("harness %s@%s (%.12s), kept for the sessions bound to it, is not available: %s", b.ID, b.Version, b.DriverDigest, err))
		return &Entry{Decl: contracts.HarnessDeclaration{ID: b.ID, Version: b.Version, DriverDigest: b.DriverDigest}, Failed: err.Error(), kept: true}
	}
	log.Printf("harness %s@%s (%.12s) is kept for the sessions bound to it", b.ID, b.Version, b.DriverDigest)
	return &Entry{Decl: decl, kept: true}
}

// keepCopy puts a copy of a listed build's files, and its entry, into the store.
func keepCopy(store string, e *Entry) error {
	m := *e.src
	m.Dir, m.Default = m.DriverDigest, false
	files := filepath.Join(store, m.ID, m.Version, m.DriverDigest)
	if got, err := DirDigest(files); err != nil || got != m.DriverDigest {
		partial := files + ".partial"
		if err := os.RemoveAll(partial); err != nil {
			return err
		}
		if err := copyFiles(e.Decl.DriverDir, partial); err != nil {
			return err
		}
		if got, err := DirDigest(partial); err != nil || got != m.DriverDigest {
			return fmt.Errorf("the copy does not have the digest of the build (%s, %v)", got, err)
		}
		if err := os.RemoveAll(files); err != nil {
			return err
		}
		if err := os.Rename(partial, files); err != nil {
			return err
		}
	}
	raw, err := json.MarshalIndent(Manifest{Harnesses: []ManifestEntry{m}}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(files+".json.partial", append(raw, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(files+".json.partial", files+".json")
}

// copyFiles copies the files DirDigest covers.
func copyFiles(from, to string) error {
	root, err := filepath.EvalSymlinks(from)
	if err != nil {
		return err
	}
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		dst := filepath.Join(to, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, data, info.Mode().Perm())
	})
}
