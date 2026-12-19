package harness

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// Manifest lists the harnesses an installation runs, in one JSON file. Every path in it
// is relative to the directory of an entry, and that directory to the manifest's.
type Manifest struct {
	Harnesses []ManifestEntry `json:"harnesses"`
	// Retired names harnesses the installation runs no more, in no version: the copies kept
	// of them are deleted at start, and the sessions bound to them stop.
	Retired []string `json:"retired,omitempty"`
}

// ManifestEntry is one harness build.
type ManifestEntry struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	// Default marks the version an agent that names the harness without a version gets.
	Default bool `json:"default,omitempty"`
	// Dir holds the build's files. DriverDigest covers every regular file under it.
	Dir    string `json:"dir"`
	Driver struct {
		// Runtime is "node" for a script run with the server's Node.js, or empty for a
		// program run as it is.
		Runtime string   `json:"runtime,omitempty"`
		Command []string `json:"command"`
	} `json:"driver"`
	// Worker is the program the dispatcher runs in a session's sandbox. A build without one
	// runs no sandbox.
	Worker          string   `json:"worker,omitempty"`
	Protocol        int      `json:"protocol"`
	Capabilities    []string `json:"capabilities"`
	ModelProtocols  []string `json:"model_protocols"`
	Thinking        bool     `json:"thinking,omitempty"`
	IdempotentTools []string `json:"idempotent_tools,omitempty"`
	DriverDigest    string   `json:"driver_digest"`
	WorkerSHA256    string   `json:"worker_sha256,omitempty"`
}

var (
	harnessNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	hexDigest          = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// ReadManifest parses a manifest file.
func ReadManifest(path string) (*Manifest, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	for _, id := range m.Retired {
		if slices.ContainsFunc(m.Harnesses, func(e ManifestEntry) bool { return e.ID == id }) {
			return nil, fmt.Errorf("%s: %s is both listed and retired", path, id)
		}
	}
	return &m, nil
}

// Seal writes into a manifest the digests of the files its entries name, as they are now.
func Seal(path string) error {
	m, err := ReadManifest(path)
	if err != nil {
		return err
	}
	base := filepath.Dir(path)
	for i := range m.Harnesses {
		e := &m.Harnesses[i]
		dir, worker, err := e.paths(base)
		if err != nil {
			return fmt.Errorf("%s@%s: %w", e.ID, e.Version, err)
		}
		if e.DriverDigest, err = DirDigest(dir); err != nil {
			return fmt.Errorf("%s@%s: %w", e.ID, e.Version, err)
		}
		if worker == "" {
			continue
		}
		if e.WorkerSHA256, err = FileSHA256(worker); err != nil {
			return fmt.Errorf("%s@%s: %w", e.ID, e.Version, err)
		}
	}
	out, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(out, '\n'), 0o644)
}

// paths gives the build's directory and its worker, if it has one, both checked to lie
// under base.
func (e *ManifestEntry) paths(base string) (dir, worker string, err error) {
	if !filepath.IsLocal(e.Dir) {
		return "", "", fmt.Errorf("dir %q is not a path inside the manifest's directory", e.Dir)
	}
	dir = filepath.Join(base, e.Dir)
	if e.Worker == "" {
		return dir, "", nil
	}
	if !filepath.IsLocal(e.Worker) {
		return "", "", fmt.Errorf("worker %q is not a path inside dir", e.Worker)
	}
	return dir, filepath.Join(dir, e.Worker), nil
}

// declaration checks an entry against its files and gives the build it describes.
func (e *ManifestEntry) declaration(base, nodeBin string, nodeErr error) (contracts.HarnessDeclaration, error) {
	var decl contracts.HarnessDeclaration
	// Both name a directory of the build store.
	for _, f := range [][2]string{{"id", e.ID}, {"version", e.Version}} {
		if !harnessNamePattern.MatchString(f[1]) {
			return decl, fmt.Errorf("%s %q must be 1 to 64 of a-z, 0-9, '.', '_' and '-', starting with a letter or digit", f[0], f[1])
		}
	}
	if e.Protocol != contracts.HarnessProtocolVersion {
		return decl, fmt.Errorf("it speaks driver protocol %d, and this server speaks %d", e.Protocol, contracts.HarnessProtocolVersion)
	}
	dir, worker, err := e.paths(base)
	if err != nil {
		return decl, err
	}
	if len(e.Driver.Command) == 0 || !filepath.IsLocal(e.Driver.Command[0]) {
		return decl, errors.New("driver.command must start with a path inside dir")
	}
	program := filepath.Join(dir, e.Driver.Command[0])
	command := append([]string{program}, e.Driver.Command[1:]...)
	switch e.Driver.Runtime {
	case "":
		if info, err := os.Stat(program); err != nil || info.IsDir() || info.Mode()&0o111 == 0 {
			return decl, fmt.Errorf("the driver %s is not an executable file", program)
		}
	case "node":
		if nodeErr != nil {
			return decl, nodeErr
		}
		if info, err := os.Stat(program); err != nil || info.IsDir() {
			return decl, fmt.Errorf("the driver %s is not a file", program)
		}
		command = append([]string{nodeBin}, command...)
	default:
		return decl, fmt.Errorf("driver.runtime %q is neither node nor empty", e.Driver.Runtime)
	}
	var protocols []contracts.ModelProtocol
	for _, p := range e.ModelProtocols {
		mp := contracts.ModelProtocol(p)
		if mp != contracts.ModelProtocolAnthropicMessages && mp != contracts.ModelProtocolOpenAICompletions {
			return decl, fmt.Errorf("model protocol %q is neither %s nor %s", p, contracts.ModelProtocolAnthropicMessages, contracts.ModelProtocolOpenAICompletions)
		}
		protocols = append(protocols, mp)
	}
	if !hexDigest.MatchString(e.DriverDigest) || (worker != "") != hexDigest.MatchString(e.WorkerSHA256) {
		return decl, errors.New("driver_digest, and worker_sha256 for a worker, must each be 64 lowercase hex digits; seal the manifest to write them")
	}
	if worker != "" {
		gotWorker, err := FileSHA256(worker)
		if err != nil {
			return decl, fmt.Errorf("worker: %w", err)
		}
		if gotWorker != e.WorkerSHA256 {
			return decl, fmt.Errorf("the worker %s has sha256 %s, and the manifest says %s", worker, gotWorker, e.WorkerSHA256)
		}
	}
	gotDriver, err := DirDigest(dir)
	if err != nil {
		return decl, fmt.Errorf("dir: %w", err)
	}
	if gotDriver != e.DriverDigest {
		return decl, fmt.Errorf("the files under %s have digest %s, and the manifest says %s", dir, gotDriver, e.DriverDigest)
	}
	idempotent := make(map[string]struct{}, len(e.IdempotentTools))
	for _, name := range e.IdempotentTools {
		idempotent[name] = struct{}{}
	}
	caps := slices.Clone(e.Capabilities)
	slices.Sort(caps)
	decl = contracts.HarnessDeclaration{
		ID:                              e.ID,
		Version:                         e.Version,
		DriverCommand:                   command,
		WorkerArtifactPath:              worker,
		WorkerArtifactSHA256:            e.WorkerSHA256,
		SupportedProtocols:              protocols,
		SupportsThinking:                e.Thinking,
		IdempotentSandboxTools:          idempotent,
		Protocol:                        e.Protocol,
		Capabilities:                    caps,
		DriverDir:                       dir,
		DriverDigest:                    e.DriverDigest,
		SupportsResumeByCallID:          slices.Contains(caps, contracts.CapResumeByCallID),
		HarnessHandledCustomToolResults: slices.Contains(caps, contracts.CapSubmitCustomToolResult),
	}
	if e.Driver.Runtime == "node" {
		decl.RuntimeRequirements = []string{"node>=22"}
	}
	return decl, contracts.ValidateHarnessDeclaration(decl)
}

// DirDigest is the digest of every regular file under dir: the SHA-256 of one line per
// file, "<sha256 of the file>  <path relative to dir>", in byte order of the paths. That
// is what sha256sum prints for the files. Links are not followed.
func DirDigest(dir string) (string, error) {
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	type line struct{ path, sum string }
	var lines []line
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		sum, err := FileSHA256(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		lines = append(lines, line{filepath.ToSlash(rel), sum})
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(lines) == 0 {
		return "", fmt.Errorf("%s holds no files", dir)
	}
	slices.SortFunc(lines, func(a, b line) int { return strings.Compare(a.path, b.path) })
	h := sha256.New()
	for _, l := range lines {
		fmt.Fprintf(h, "%s  %s\n", l.sum, l.path)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// FileSHA256 returns the lowercase 64-character hex SHA-256 digest of path.
func FileSHA256(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func checkNodeMajorAtLeast(bin string, minMajor int) error {
	out, err := exec.Command(bin, "-p", "process.versions.node").Output()
	if err != nil {
		return fmt.Errorf("probe node version at %s: %w", bin, err)
	}
	parts := strings.Split(strings.TrimSpace(string(out)), ".")
	maj, err := strconv.Atoi(parts[0])
	if err != nil || maj < minMajor {
		return fmt.Errorf("node at %s has version %q (< %d required)", bin, strings.TrimSpace(string(out)), minMajor)
	}
	return nil
}

// ResolveNodeBinary returns an explicit or discovered Node.js >=22 executable.
func ResolveNodeBinary(explicit string) (string, error) {
	if s := strings.TrimSpace(explicit); s != "" {
		if err := checkNodeMajorAtLeast(s, 22); err != nil {
			return "", err
		}
		return s, nil
	}
	if s := strings.TrimSpace(os.Getenv("OAC_NODE_BIN")); s != "" {
		if err := checkNodeMajorAtLeast(s, 22); err != nil {
			return "", err
		}
		return s, nil
	}
	if p, err := exec.LookPath("node"); err == nil {
		if err := checkNodeMajorAtLeast(p, 22); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("node >=22 binary not found (set OAC_NODE_BIN or -node-bin)")
}

// CompareVersions orders two versions: as semantic versions, a missing minor or patch
// number counting as 0; a version that is not one ranks below every one that is, and
// such versions rank by byte order.
func CompareVersions(a, b string) int {
	pa, okA := parseSemver(a)
	pb, okB := parseSemver(b)
	switch {
	case okA && !okB:
		return 1
	case !okA && okB:
		return -1
	case !okA && !okB:
		return strings.Compare(a, b)
	}
	for i := 0; i < 3; i++ {
		if pa.nums[i] != pb.nums[i] {
			if pa.nums[i] < pb.nums[i] {
				return -1
			}
			return 1
		}
	}
	// A pre-release ranks below the release; pre-releases compare field by field.
	switch {
	case len(pa.pre) == 0 && len(pb.pre) == 0:
		return 0
	case len(pa.pre) == 0:
		return 1
	case len(pb.pre) == 0:
		return -1
	}
	for i := 0; i < len(pa.pre) && i < len(pb.pre); i++ {
		x, y := pa.pre[i], pb.pre[i]
		nx, errX := strconv.ParseUint(x, 10, 64)
		ny, errY := strconv.ParseUint(y, 10, 64)
		switch {
		case errX == nil && errY == nil:
			if nx != ny {
				if nx < ny {
					return -1
				}
				return 1
			}
		case errX == nil:
			return -1
		case errY == nil:
			return 1
		default:
			if c := strings.Compare(x, y); c != 0 {
				return c
			}
		}
	}
	return len(pa.pre) - len(pb.pre)
}

type semver struct {
	nums [3]uint64
	pre  []string
}

var semverPattern = regexp.MustCompile(`^v?(0|[1-9][0-9]*)(?:\.(0|[1-9][0-9]*))?(?:\.(0|[1-9][0-9]*))?(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?(?:\+[0-9A-Za-z.-]+)?$`)

func parseSemver(v string) (semver, bool) {
	m := semverPattern.FindStringSubmatch(v)
	if m == nil {
		return semver{}, false
	}
	var s semver
	for i := 0; i < 3; i++ {
		if m[i+1] != "" {
			n, err := strconv.ParseUint(m[i+1], 10, 64)
			if err != nil {
				return semver{}, false
			}
			s.nums[i] = n
		}
	}
	if m[4] != "" {
		s.pre = strings.Split(m[4], ".")
	}
	return s, true
}
