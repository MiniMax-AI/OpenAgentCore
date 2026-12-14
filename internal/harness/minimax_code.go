package harness

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

const (
	MiniMaxCodeHarnessID      = "minimax-code"
	MiniMaxCodeHarnessVersion = "0.2.0-beta.7"
)

// MiniMaxCodeOptions locates the host Node runtime, stdio driver entrypoint, and
// bundled sandbox worker artifact for the minimax-code harness.
type MiniMaxCodeOptions struct {
	HarnessDir           string
	NodeBinary           string
	DriverPath           string
	WorkerBundlePath     string
	ExpectedWorkerSHA256 string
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
	home, err := os.UserHomeDir()
	if err == nil {
		for _, ver := range []string{"v24", "v22"} {
			matches, _ := filepath.Glob(filepath.Join(home, ".local/share/fnm/node-versions", ver+"*", "installation/bin/node"))
			if len(matches) > 0 {
				cand := matches[len(matches)-1]
				if checkNodeMajorAtLeast(cand, 22) == nil {
					return cand, nil
				}
			}
		}
	}
	return "", fmt.Errorf("node >=22 binary not found (set OAC_NODE_BIN or NodeBinary)")
}

// DefaultMiniMaxCodeDir resolves harnesses/minimax-code from explicit dir, OAC_MINIMAX_CODE_DIR,
// or walking up from the current working directory.
func DefaultMiniMaxCodeDir() (string, error) {
	if env := strings.TrimSpace(os.Getenv("OAC_MINIMAX_CODE_DIR")); env != "" {
		return filepath.Abs(env)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for dir := cwd; ; {
		cand := filepath.Join(dir, "harnesses", MiniMaxCodeHarnessID)
		if info, statErr := os.Stat(filepath.Join(cand, "driver.mjs")); statErr == nil && !info.IsDir() {
			return cand, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", fmt.Errorf("harnesses/%s directory not found from %s", MiniMaxCodeHarnessID, cwd)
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

// MiniMaxCodeDeclaration builds and validates the contracts.HarnessDeclaration
// for the Node-based minimax-code harness driver and standalone worker bundle.
func MiniMaxCodeDeclaration(opts MiniMaxCodeOptions) (contracts.HarnessDeclaration, error) {
	harnessDir := strings.TrimSpace(opts.HarnessDir)
	if harnessDir == "" && (opts.DriverPath == "" || opts.WorkerBundlePath == "") {
		resolved, err := DefaultMiniMaxCodeDir()
		if err != nil {
			return contracts.HarnessDeclaration{}, err
		}
		harnessDir = resolved
	}

	nodeBin, err := ResolveNodeBinary(opts.NodeBinary)
	if err != nil {
		return contracts.HarnessDeclaration{}, err
	}

	driverPath := strings.TrimSpace(opts.DriverPath)
	if driverPath == "" {
		driverPath = filepath.Join(harnessDir, "driver.mjs")
	}
	if info, err := os.Stat(driverPath); err != nil || info.IsDir() {
		return contracts.HarnessDeclaration{}, fmt.Errorf("minimax-code driver not found at %s", driverPath)
	}

	workerPath := strings.TrimSpace(opts.WorkerBundlePath)
	if workerPath == "" {
		workerPath = filepath.Join(harnessDir, "dist", "worker.bundle.mjs")
	}
	shaHex, err := FileSHA256(workerPath)
	if err != nil {
		return contracts.HarnessDeclaration{}, fmt.Errorf("minimax-code worker bundle missing at %s (run node build.mjs): %w", workerPath, err)
	}
	if exp := strings.TrimSpace(opts.ExpectedWorkerSHA256); exp != "" && !strings.EqualFold(shaHex, exp) {
		return contracts.HarnessDeclaration{}, fmt.Errorf("minimax-code worker bundle sha256 mismatch: got %s want %s", shaHex, exp)
	}

	decl := contracts.HarnessDeclaration{
		ID:                              MiniMaxCodeHarnessID,
		Version:                         MiniMaxCodeHarnessVersion,
		DriverCommand:                   []string{nodeBin, driverPath},
		WorkerArtifactPath:              workerPath,
		WorkerArtifactSHA256:            shaHex,
		RuntimeRequirements:             []string{"node>=22"},
		ResultErrorField:                "is_error",
		SupportedProtocols:              []contracts.ModelProtocol{contracts.ModelProtocolAnthropicMessages, contracts.ModelProtocolOpenAICompletions},
		SupportsResumeByCallID:          true,
		HarnessHandledCustomToolResults: true,
		SupportsThinking:                true,
		SupportsPTC:                     false,
		IdempotentSandboxTools: map[string]struct{}{
			"read": {},
			"grep": {},
			"glob": {},
		},
	}
	if err := contracts.ValidateHarnessDeclaration(decl); err != nil {
		return contracts.HarnessDeclaration{}, err
	}
	return decl, nil
}
