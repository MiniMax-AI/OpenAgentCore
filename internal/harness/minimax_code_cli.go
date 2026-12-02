package harness

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

const (
	MiniMaxCodeCLIHarnessID      = "minimax-code-cli"
	MiniMaxCodeCLIHarnessVersion = "0.8.1"
)

// MiniMaxCodeCLIOptions configures the zero-patch @minimax-ai/code CLI harness declaration.
type MiniMaxCodeCLIOptions struct {
	HarnessDir string
	NodeBinary string
	DriverPath string
	McodeBin   string
}

// DefaultMiniMaxCodeCLIDir walks upward from CWD to locate harnesses/minimax-code-cli.
func DefaultMiniMaxCodeCLIDir() (string, error) {
	if env := strings.TrimSpace(os.Getenv("OAC_MINIMAX_CODE_CLI_DIR")); env != "" {
		return filepath.Abs(env)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for dir := cwd; ; {
		cand := filepath.Join(dir, "harnesses", MiniMaxCodeCLIHarnessID)
		if info, err := os.Stat(filepath.Join(cand, "driver.mjs")); err == nil && !info.IsDir() {
			return cand, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", fmt.Errorf("harnesses/%s not found from %s", MiniMaxCodeCLIHarnessID, cwd)
}

// ResolveMcodeBinary locates the unmodified @minimax-ai/code `mcode` executable.
func ResolveMcodeBinary(explicit string) (string, error) {
	candidates := []string{
		strings.TrimSpace(explicit),
		strings.TrimSpace(os.Getenv("OAC_MCODE_BIN")),
	}
	for _, cand := range candidates {
		if cand == "" {
			continue
		}
		if p, err := exec.LookPath(cand); err == nil {
			return p, nil
		}
		if info, err := os.Stat(cand); err == nil && !info.IsDir() {
			return filepath.Abs(cand)
		}
	}
	if p, err := exec.LookPath("mcode"); err == nil {
		return p, nil
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		fnmCands := []string{filepath.Join(home, ".local", "share", "fnm", "aliases", "default", "bin", "mcode")}
		matches, _ := filepath.Glob(filepath.Join(home, ".local", "share", "fnm", "node-versions", "v*", "installation", "bin", "mcode"))
		fnmCands = append(fnmCands, matches...)
		for _, cand := range fnmCands {
			if info, err := os.Stat(cand); err == nil && !info.IsDir() {
				return filepath.Abs(cand)
			}
		}
	}
	return "", fmt.Errorf("mcode binary not found (set OAC_MCODE_BIN or install @minimax-ai/code)")
}

// MiniMaxCodeCLIDeclaration builds and validates the zero-patch @minimax-ai/code CLI harness declaration.
func MiniMaxCodeCLIDeclaration(opts MiniMaxCodeCLIOptions) (contracts.HarnessDeclaration, error) {
	harnessDir := strings.TrimSpace(opts.HarnessDir)
	if harnessDir == "" && strings.TrimSpace(opts.DriverPath) == "" {
		resolved, err := DefaultMiniMaxCodeCLIDir()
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
	driverSHA, err := FileSHA256(driverPath)
	if err != nil {
		return contracts.HarnessDeclaration{}, fmt.Errorf("minimax-code-cli driver missing at %s: %w", driverPath, err)
	}

	drvCmd := []string{nodeBin, driverPath}
	if strings.TrimSpace(opts.McodeBin) != "" {
		mcodePath, err := ResolveMcodeBinary(opts.McodeBin)
		if err != nil {
			return contracts.HarnessDeclaration{}, err
		}
		drvCmd = append(drvCmd, "--mcode-bin="+mcodePath)
	} else if mcodePath, err := ResolveMcodeBinary(""); err == nil {
		drvCmd = append(drvCmd, "--mcode-bin="+mcodePath)
	}

	decl := contracts.HarnessDeclaration{
		ID:                              MiniMaxCodeCLIHarnessID,
		Version:                         MiniMaxCodeCLIHarnessVersion,
		DriverCommand:                   drvCmd,
		WorkerArtifactPath:              driverPath,
		WorkerArtifactSHA256:            driverSHA,
		RuntimeRequirements:             []string{"node>=22", "@minimax-ai/code"},
		ResultErrorField:                "is_error",
		SupportedProtocols:              []contracts.ModelProtocol{contracts.ModelProtocolAnthropicMessages, contracts.ModelProtocolOpenAICompletions},
		SupportsResumeByCallID:          false,
		HarnessHandledCustomToolResults: false,
		SupportsThinking:                true,
		SupportsPTC:                     false,
	}
	if err := contracts.ValidateHarnessDeclaration(decl); err != nil {
		return contracts.HarnessDeclaration{}, err
	}
	return decl, nil
}
