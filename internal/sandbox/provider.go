// Package sandbox implements the SandboxProvider SPI (FakeSandboxProvider, DockerProvider and
// L0 MicroSandboxProvider), environment networking policy parsing, and optional
// lifecycle extensions (VolumeEnsurer, SandboxLister) aligned with Managed Agents.
package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

var (
	// ErrVolumeInUse indicates RemoveVolume was attempted while a VM still mounts it.
	ErrVolumeInUse = errors.New("sandbox volume is still in use by an active instance")
	// ErrSandboxNotFound indicates the target sandbox instance does not exist.
	ErrSandboxNotFound = errors.New("sandbox instance not found")
	// ErrUnsupported indicates the provider can never run the sandbox as specified,
	// so retrying Create cannot help.
	ErrUnsupported = errors.New("sandbox not supported by this provider")
)

type startRetries struct {
	owner        context.Context
	diskResumeID string
}

// WithStartRetries scopes provider decisions to the sequential Create attempts of one start.
func WithStartRetries(ctx context.Context) context.Context {
	return context.WithValue(ctx, startRetries{}, &startRetries{owner: ctx})
}

// WaitForRetry waits out a provider's Retry-After within the caller's budget.
// False means the caller should return the original error without retrying.
func WaitForRetry(ctx context.Context, err error, latest time.Time) bool {
	if ctx.Err() != nil || time.Now().After(latest) || errors.Is(err, ErrUnsupported) {
		return false
	}
	var hint interface{ RetryAfter() time.Duration }
	if !errors.As(err, &hint) {
		return true
	}
	delay := hint.RetryAfter()
	if delay <= 0 {
		return true
	}
	if delay > time.Until(latest) {
		return false
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(delay):
		return ctx.Err() == nil && !time.Now().After(latest)
	}
}

// unsupportedError reads as its own message and unwraps to ErrUnsupported.
type unsupportedError string

func (e unsupportedError) Error() string { return string(e) }
func (e unsupportedError) Unwrap() error { return ErrUnsupported }

// Capabilities advertises which SPI tier a SandboxProvider supports (L0 / L1 / L2).
type Capabilities struct {
	PersistentVolume bool `json:"persistent_volume"`
	PauseResume      bool `json:"pause_resume"`
	SnapshotRestore  bool `json:"snapshot_restore"`
	WarmPool         bool `json:"warm_pool"`
	// InstallAtStart: the provider keeps no image of an environment's software, so it is
	// installed inside each new sandbox before the worker starts. A provider that says
	// neither this nor implements EnvironmentImageBuilder installs nothing.
	InstallAtStart bool `json:"install_at_start"`
	// ImageRef: a sandbox starts from the image named when it is created, so an
	// environment can choose its own.
	ImageRef bool `json:"image_ref"`
}

// SharedInstanceProvider assigns its own instance reference and can hand the same
// instance to a new generation. A dispatcher that lost its claim can only detach.
type SharedInstanceProvider interface {
	Detach(instanceRef string)
}

// ListedSandbox represents a provider-side VM instance discovered by Reconciler.
type ListedSandbox struct {
	InstanceRef string            `json:"instance_ref"`
	VolumeRef   string            `json:"volume_ref"`
	State       string            `json:"state"`
	Labels      map[string]string `json:"labels,omitempty"`
	leaseEnd    string // E2B lease observed in the listing, used to detect a later wake
}

// CapabilityProvider may be implemented by SandboxProviders to report L0/L1/L2 support.
type CapabilityProvider interface {
	Capabilities() Capabilities
}

// ProviderNamer reports the stable provider identifier stored in sandboxes.provider.
type ProviderNamer interface {
	Name() string
}

// HomeProvider reports where a provider keeps session files: a stable name for one Docker
// daemon, one directory, one hosted account. Two dispatchers with the same home can each
// continue the other's sessions; a session moved to another home starts with empty files.
type HomeProvider interface {
	Home(ctx context.Context) (string, error)
}

// VolumeEnsurer creates or validates persistent named volumes prior to VM creation.
type VolumeEnsurer interface {
	EnsureVolume(ctx context.Context, volumeRef string, quotaMiB uint32) error
}

// SandboxLister enumerates provider-owned sandboxes for Reconciler orphan recovery.
type SandboxLister interface {
	List(ctx context.Context) ([]ListedSandbox, error)
}

// NetworkPolicyMode mirrors Managed Agents environment networking types.
type NetworkPolicyMode string

const (
	NetworkModeLimited      NetworkPolicyMode = "limited"
	NetworkModeUnrestricted NetworkPolicyMode = "unrestricted"
)

// ParsedNetworkPolicy is the normalized firewall/egress policy decoded from NetworkingJSON.
type ParsedNetworkPolicy struct {
	Type                 NetworkPolicyMode `json:"type"`
	AllowedHosts         []string          `json:"allowed_hosts,omitempty"`
	AllowMCPServers      bool              `json:"allow_mcp_servers,omitempty"`
	AllowPackageManagers bool              `json:"allow_package_managers,omitempty"`
}

var defaultPackageManagerHosts = []string{
	"registry.npmjs.org",
	"pypi.org",
	"files.pythonhosted.org",
	"deb.debian.org",
	"security.debian.org",
}

// ParseNetworkPolicy parses environment networking_json with fail-closed "limited" default.
func ParseNetworkPolicy(raw contracts.RawJSON) (ParsedNetworkPolicy, error) {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return ParsedNetworkPolicy{Type: NetworkModeLimited}, nil
	}
	var doc struct {
		Type                 string   `json:"type"`
		AllowedHosts         []string `json:"allowed_hosts"`
		AllowMCPServers      bool     `json:"allow_mcp_servers"`
		AllowPackageManagers bool     `json:"allow_package_managers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return ParsedNetworkPolicy{}, fmt.Errorf("invalid networking JSON: %w", err)
	}
	mode := NetworkPolicyMode(strings.TrimSpace(doc.Type))
	if mode == "" {
		mode = NetworkModeLimited
	}
	if mode != NetworkModeLimited && mode != NetworkModeUnrestricted {
		return ParsedNetworkPolicy{}, fmt.Errorf("unsupported networking type %q", doc.Type)
	}
	seen := make(map[string]struct{})
	var hosts []string
	addHost := func(h string) {
		h = strings.TrimSpace(strings.ToLower(h))
		if h == "" {
			return
		}
		if _, ok := seen[h]; ok {
			return
		}
		seen[h] = struct{}{}
		hosts = append(hosts, h)
	}
	for _, h := range doc.AllowedHosts {
		addHost(h)
	}
	if mode == NetworkModeLimited && doc.AllowPackageManagers {
		for _, h := range defaultPackageManagerHosts {
			addHost(h)
		}
	}
	return ParsedNetworkPolicy{
		Type:                 mode,
		AllowedHosts:         hosts,
		AllowMCPServers:      doc.AllowMCPServers,
		AllowPackageManagers: doc.AllowPackageManagers,
	}, nil
}

// ProviderCapabilities returns provider capabilities, defaulting to L0 persistent-volume only.
func ProviderCapabilities(p contracts.SandboxProvider) Capabilities {
	if cp, ok := p.(CapabilityProvider); ok {
		return cp.Capabilities()
	}
	return Capabilities{PersistentVolume: true}
}

// ProviderName returns provider name or "unknown".
func ProviderName(p contracts.SandboxProvider) string {
	if np, ok := p.(ProviderNamer); ok {
		return np.Name()
	}
	return "sandbox"
}

// sanitizeSandboxName reduces a ref to the lowercase [a-z0-9-] names providers accept.
func sanitizeSandboxName(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
			b.WriteRune(r)
		case r >= 'A' && r <= 'Z':
			b.WriteRune(r + ('a' - 'A'))
		case r == '_':
			b.WriteByte('-')
		}
		if b.Len() >= 120 {
			break
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		out = "oac-sbx"
	}
	return out
}
