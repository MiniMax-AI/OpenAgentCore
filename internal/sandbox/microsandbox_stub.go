//go:build !microsandbox

package sandbox

import (
	"context"
	"errors"
	"io"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

var errMicroSandboxNotEnabled = errors.New("microsandbox provider requires building with -tags microsandbox and CGO_ENABLED=1")

// MicroSandboxConfig configures the L0 MicroSandboxProvider when compiled with -tags microsandbox.
type MicroSandboxConfig struct {
	MSBHome                 string
	RuntimeDir              string // bin/msb and lib/libkrunfw.so* to link into MSBHome
	MSBPath                 string
	LibkrunfwPath           string
	DefaultImage            string
	DefaultMemoryMiB        uint32
	DefaultCPUs             uint8
	DefaultVolumeQuotaMiB   uint32
	DNSNameservers          []string
	DisableRebindProtection bool
	OutboundProxyAddr       string
	WorkerArtifacts         map[string]string // sha256 -> host file path
}

// MicroSandboxProvider stub type when built without -tags microsandbox.
type MicroSandboxProvider struct{}

var _ contracts.SandboxProvider = (*MicroSandboxProvider)(nil)

// NewMicroSandboxProvider returns a clear build-tag error when built without -tags microsandbox.
func NewMicroSandboxProvider(_ MicroSandboxConfig) (*MicroSandboxProvider, error) {
	return nil, errMicroSandboxNotEnabled
}

func (m *MicroSandboxProvider) Name() string { return "microsandbox" }

func (m *MicroSandboxProvider) Create(context.Context, contracts.SandboxCreateOptions) (*contracts.SandboxInstance, error) {
	return nil, errMicroSandboxNotEnabled
}

func (m *MicroSandboxProvider) ExecStream(context.Context, string, contracts.ExecStreamSpec, io.Writer, io.Writer) (contracts.ExecHandle, error) {
	return nil, errMicroSandboxNotEnabled
}

func (m *MicroSandboxProvider) Stop(context.Context, string) error {
	return errMicroSandboxNotEnabled
}

func (m *MicroSandboxProvider) Remove(context.Context, string) error {
	return errMicroSandboxNotEnabled
}

func (m *MicroSandboxProvider) RemoveVolume(context.Context, string) error {
	return errMicroSandboxNotEnabled
}

func (m *MicroSandboxProvider) Inspect(context.Context, string) (*contracts.SandboxInstance, error) {
	return nil, errMicroSandboxNotEnabled
}
