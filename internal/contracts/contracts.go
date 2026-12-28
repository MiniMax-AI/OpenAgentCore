// Package contracts freezes the HTTP/SSE, storage, locking, queue,
// harness stdio Driver, sandbox Worker, and SandboxProvider boundaries for
// OpenAgentCore.
package contracts

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// SchemaSQL is the canonical MySQL 8.0 DDL schema.
//
//go:embed schema.sql
var SchemaSQL string

// RawJSON stores exact wire/payload bytes without re-marshaling so prompt
// cache prefixes and history byte parity remain intact.
type RawJSON = json.RawMessage

// MarshalPreservingRaw validates that b is syntactically valid JSON and returns
// a trimmed copy without altering object key ordering or whitespace inside values.
func MarshalPreservingRaw(b []byte) (RawJSON, error) {
	trimmed := strings.TrimSpace(string(b))
	if trimmed == "" || !json.Valid([]byte(trimmed)) {
		return nil, errors.New("invalid JSON payload")
	}
	return RawJSON([]byte(trimmed)), nil
}

// -----------------------------------------------------------------------------
// Northbound API dialects, HTTP method routing, and error envelopes
// -----------------------------------------------------------------------------

type Dialect string

const (
	DialectCMA Dialect = "cma/v1"
	DialectMA  Dialect = "v1"
)

// MainThreadID is the canonical thread identifier for a session's root thread.
const MainThreadID = "main"

// Timing and lease defaults (milliseconds).
const (
	DefaultHoldMs                   int64 = 30_000
	DefaultWorkLeaseMs              int64 = 60_000
	DefaultMaxRunAttempts           int   = 3
	DefaultGracefulShutdownBudgetMs int64 = 25_000
)

type APIErrorType string

const (
	ErrorTypeInvalidRequest      APIErrorType = "invalid_request_error"
	ErrorTypeAuthentication      APIErrorType = "authentication_error"
	ErrorTypePermission          APIErrorType = "permission_error"
	ErrorTypeNotFound            APIErrorType = "not_found_error"
	ErrorTypeRateLimit           APIErrorType = "rate_limit_error"
	ErrorTypeConflict            APIErrorType = "conflict_error"
	ErrorTypeAPI                 APIErrorType = "api_error"
	ErrorTypeInsufficientBalance APIErrorType = "insufficient_balance_error"
)

// APIErrorDetail mirrors the Anthropic / CMA JSON error body.
type APIErrorDetail struct {
	Type                APIErrorType `json:"type"`
	Code                string       `json:"code,omitempty"`
	Message             string       `json:"message"`
	ConflictingMemoryID string       `json:"conflicting_memory_id,omitempty"`
	ConflictingPath     string       `json:"conflicting_path,omitempty"`
}

// APIErrorEnvelope wraps an APIErrorDetail in the wire error envelope. RequestID repeats
// the request-id response header, so an error pasted without its headers can still be traced.
type APIErrorEnvelope struct {
	Type      string         `json:"type"`
	RequestID string         `json:"request_id,omitempty"`
	Error     APIErrorDetail `json:"error"`
}

// NewAPIError builds a standard APIErrorEnvelope with HTTP status mapping.
func NewAPIError(errType APIErrorType, msg string) APIErrorEnvelope {
	return APIErrorEnvelope{
		Type:  "error",
		Error: APIErrorDetail{Type: errType, Message: msg},
	}
}

// ValidateResourceUpdateMethod enforces CMA vs MA HTTP verb rules on resource
// updates (/agents/{id}, /environments/{id}, /sessions/{id}):
//   - /cma/v1: POST only (405 Method Not Allowed otherwise)
//   - /v1: POST, PATCH, and PUT
func ValidateResourceUpdateMethod(dialect Dialect, method string) (int, *APIErrorEnvelope) {
	m := strings.ToUpper(method)
	switch dialect {
	case DialectCMA:
		if m == http.MethodPost {
			return http.StatusOK, nil
		}
		e := NewAPIError(ErrorTypeInvalidRequest, fmt.Sprintf("method %s not allowed on /cma/v1 updates; use POST", m))
		return http.StatusMethodNotAllowed, &e
	case DialectMA:
		if m == http.MethodPost || m == http.MethodPatch || m == http.MethodPut {
			return http.StatusOK, nil
		}
		e := NewAPIError(ErrorTypeInvalidRequest, fmt.Sprintf("method %s not allowed on /v1 updates; use POST, PATCH, or PUT", m))
		return http.StatusMethodNotAllowed, &e
	default:
		e := NewAPIError(ErrorTypeNotFound, "unknown API dialect")
		return http.StatusNotFound, &e
	}
}

var graderThreadIDRegexp = regexp.MustCompile(`^ograd_(.+)_([0-9]+)$`)

// IsGraderThreadID reports whether threadID identifies an internal hidden outcome-evaluation thread.
func IsGraderThreadID(threadID string) bool {
	return graderThreadIDRegexp.MatchString(threadID)
}

// ToolCallClosedErrorType records the error.type returned with HTTP 409 when a
// custom tool or confirmation is answered after closure.
const ToolCallClosedErrorType = ErrorTypeInvalidRequest

// Request validators reject unsupported fields with 400 invalid_request_error
// at the northbound API layer rather than dropping them silently.

type ValidationError struct {
	Status  int
	Payload APIErrorEnvelope
}

func (e *ValidationError) Error() string {
	return fmt.Sprintf("HTTP %d (%s): %s", e.Status, e.Payload.Error.Type, e.Payload.Error.Message)
}

func err400(msg string) *ValidationError {
	return &ValidationError{
		Status:  http.StatusBadRequest,
		Payload: NewAPIError(ErrorTypeInvalidRequest, msg),
	}
}

func err404(msg string) *ValidationError {
	return &ValidationError{
		Status:  http.StatusNotFound,
		Payload: NewAPIError(ErrorTypeNotFound, msg),
	}
}

// permissionPolicy applies only to harnesses that support tool approvals.
type permissionPolicy struct {
	Type string `json:"type"`
}

func (p *permissionPolicy) check(at string) error {
	if p != nil && p.Type != "always_allow" && p.Type != "always_ask" {
		return err400(at + ".permission_policy.type must be one of always_allow, always_ask")
	}
	return nil
}

type agentToolSpec struct {
	Type          string `json:"type"`
	MCPServerName string `json:"mcp_server_name"`
	DefaultConfig *struct {
		Enabled          *bool             `json:"enabled"`
		PermissionPolicy *permissionPolicy `json:"permission_policy"`
	} `json:"default_config"`
	Configs []struct {
		Name             string            `json:"name"`
		Enabled          *bool             `json:"enabled"`
		AllowedDomains   []string          `json:"allowed_domains"`
		PermissionPolicy *permissionPolicy `json:"permission_policy"`
	} `json:"configs"`
}

type createAgentCheck struct {
	Name       string          `json:"name"`
	Model      json.RawMessage `json:"model"`
	Skills     []any           `json:"skills"`
	MCPServers []any           `json:"mcp_servers"`
	Plugins    []any           `json:"plugins"`
	Tools      []agentToolSpec `json:"tools"`
	Multiagent json.RawMessage `json:"multiagent"`
	PTC        *bool           `json:"ptc"`
	PTCEnabled *bool           `json:"ptc_enabled"`
	Harness    *HarnessRef     `json:"harness"`
	Fallback   json.RawMessage `json:"fallback_model"`
}

// ValidateCreateAgentRequest strictly rejects unsupported Agent fields.
func ValidateCreateAgentRequest(dialect Dialect, raw []byte) error {
	return validateAgentRequest(dialect, raw, true)
}

// ValidateUpdateAgentRequest validates partial Agent updates on /agents/{id}.
func ValidateUpdateAgentRequest(dialect Dialect, raw []byte) error {
	return validateAgentRequest(dialect, raw, false)
}

func validateAgentRequest(dialect Dialect, raw []byte, requireName bool) error {
	if !json.Valid(raw) {
		return err400("request body must be valid JSON")
	}
	var req createAgentCheck
	if err := json.Unmarshal(raw, &req); err != nil {
		return err400("invalid agent request body")
	}
	if requireName && strings.TrimSpace(req.Name) == "" {
		return err400("agent name is required")
	}
	if len(req.Skills) > 0 {
		seenSkills := make(map[string]struct{}, len(req.Skills))
		for i, rawSk := range req.Skills {
			m, ok := rawSk.(map[string]any)
			if !ok || m == nil {
				return err400(fmt.Sprintf("skills[%d] must be an object", i))
			}
			skID, _ := m["skill_id"].(string)
			skName, _ := m["name"].(string)
			skType, hasType := m["type"].(string)
			if strings.TrimSpace(skID) == "" && strings.TrimSpace(skName) == "" {
				return err400(fmt.Sprintf("skills[%d] requires skill_id or name", i))
			}
			if hasType && skType != "" && skType != "custom" && skType != "anthropic" {
				return err400(fmt.Sprintf("skills[%d].type %q is not supported", i, skType))
			}
			if vRaw, hasVer := m["version"]; hasVer && vRaw != nil {
				vStr, ok := vRaw.(string)
				if !ok || strings.TrimSpace(vStr) == "" {
					return err400(fmt.Sprintf("skills[%d].version must be a non-empty string", i))
				}
			}
			key := strings.TrimSpace(skID)
			if key == "" {
				key = strings.TrimSpace(skName)
			}
			if _, dup := seenSkills[key]; dup {
				return err400(fmt.Sprintf("duplicate skill %q in agent skills", key))
			}
			seenSkills[key] = struct{}{}
		}
	}
	mcpNames := make(map[string]struct{}, len(req.MCPServers))
	for i, rawSrv := range req.MCPServers {
		m, ok := rawSrv.(map[string]any)
		if !ok || m == nil {
			return err400(fmt.Sprintf("mcp_servers[%d] must be an object", i))
		}
		srvType, _ := m["type"].(string)
		if srvType != "url" && srvType != "sse" {
			return err400(fmt.Sprintf("mcp_servers[%d].type %q is not supported (expected 'url' or 'sse')", i, srvType))
		}
		srvNameRaw, _ := m["name"].(string)
		srvName := strings.TrimSpace(srvNameRaw)
		if srvName != srvNameRaw {
			return err400(fmt.Sprintf("mcp_servers[%d].name must not have leading or trailing whitespace", i))
		}
		if srvName == "" || len(srvName) > 255 {
			return err400(fmt.Sprintf("mcp_servers[%d].name must be 1..255 characters", i))
		}
		if _, dup := mcpNames[srvName]; dup {
			return err400(fmt.Sprintf("duplicate mcp_servers name %q", srvName))
		}
		mcpNames[srvName] = struct{}{}
		srvURLRaw, _ := m["url"].(string)
		srvURL := strings.TrimSpace(srvURLRaw)
		if srvURL != srvURLRaw {
			return err400(fmt.Sprintf("mcp_servers[%d].url must not have leading or trailing whitespace", i))
		}
		u, uErr := url.Parse(srvURL)
		if uErr != nil || u == nil || (u.Scheme != "http" && u.Scheme != "https") || strings.TrimSpace(u.Host) == "" {
			return err400(fmt.Sprintf("mcp_servers[%d].url must be a valid http:// or https:// URL", i))
		}
	}
	if len(req.Plugins) > 0 {
		return err400("plugins are not supported")
	}
	for i, t := range req.Tools {
		switch t.Type {
		case "mcp_toolset":
			srvName := strings.TrimSpace(t.MCPServerName)
			if srvName != t.MCPServerName {
				return err400(fmt.Sprintf("tools[%d].mcp_server_name must not have leading or trailing whitespace", i))
			}
			if srvName == "" {
				return err400(fmt.Sprintf("tools[%d].mcp_server_name is required for mcp_toolset", i))
			}
			if requireName && len(mcpNames) > 0 {
				if _, found := mcpNames[srvName]; !found {
					return err400(fmt.Sprintf("tools[%d].mcp_server_name %q does not match any declared mcp_servers entry", i, srvName))
				}
			} else if requireName && len(mcpNames) == 0 {
				return err400(fmt.Sprintf("tools[%d].mcp_server_name %q requires a matching entry in mcp_servers", i, srvName))
			}
		case "multiagent_20261001":
		}
		if t.DefaultConfig != nil {
			if err := t.DefaultConfig.PermissionPolicy.check(fmt.Sprintf("tools[%d].default_config", i)); err != nil {
				return err
			}
		}
		for j, cfg := range t.Configs {
			if err := cfg.PermissionPolicy.check(fmt.Sprintf("tools[%d].configs[%d]", i, j)); err != nil {
				return err
			}
			for _, d := range cfg.AllowedDomains {
				if strings.TrimSpace(d) == "" {
					return err400(fmt.Sprintf("tool %s allowed_domains entries must be non-empty", cfg.Name))
				}
			}
		}
	}
	if trimmed := strings.TrimSpace(string(req.Multiagent)); trimmed != "" && trimmed != "null" {
		var ma map[string]any
		if json.Unmarshal([]byte(trimmed), &ma) != nil || ma == nil {
			return err400("multiagent must be a JSON object")
		}
		mType, _ := ma["type"].(string)
		switch mType {
		case "coordinator", "multiagent_20261001":
		default:
			return err400("multiagent.type must be 'coordinator' or 'multiagent_20261001'")
		}
	}
	if (req.PTC != nil && *req.PTC) || (req.PTCEnabled != nil && *req.PTCEnabled) {
		return err400("programmatic tool calling (ptc) is not supported")
	}
	if dialect == DialectCMA && req.Harness != nil {
		return err400("harness selection is only accepted on /v1 endpoints")
	}
	if dialect == DialectCMA && req.Fallback != nil {
		return err400("fallback_model is only accepted on /v1 endpoints")
	}
	return nil
}

// EnvironmentPackagesSpec defines declarative packages installed during environment builds.
type EnvironmentPackagesSpec struct {
	Apt   []string `json:"apt,omitempty"`
	Cargo []string `json:"cargo,omitempty"`
	Gem   []string `json:"gem,omitempty"`
	Go    []string `json:"go,omitempty"`
	Npm   []string `json:"npm,omitempty"`
	Pip   []string `json:"pip,omitempty"`
}

// EnvironmentBuildStepSpec is one step run after the packages are installed: RUN a shell
// command, set an ENV variable for later steps and for the sandbox, or change the WORKDIR
// later steps run in.
type EnvironmentBuildStepSpec struct {
	Type string   `json:"type"`
	Args []string `json:"args,omitempty"`
}

// EnvironmentBuildSpec is the software of an environment: the image it starts from, the
// packages installed on it and the steps run after them. Force rebuilds what is cached.
type EnvironmentBuildSpec struct {
	FromImage string                     `json:"from_image,omitempty"`
	Packages  *EnvironmentPackagesSpec   `json:"packages,omitempty"`
	Steps     []EnvironmentBuildStepSpec `json:"steps,omitempty"`
	Force     bool                       `json:"force,omitempty"`
}

// HasSoftware reports whether there is anything to build.
func (s EnvironmentBuildSpec) HasSoftware() bool {
	p := s.Packages
	return strings.TrimSpace(s.FromImage) != "" || len(s.Steps) > 0 ||
		(p != nil && len(p.Apt)+len(p.Cargo)+len(p.Gem)+len(p.Go)+len(p.Npm)+len(p.Pip) > 0)
}

// EnvironmentBuildSpecFromConfig reads the software out of an environment's config.
func EnvironmentBuildSpecFromConfig(config RawJSON) EnvironmentBuildSpec {
	var spec EnvironmentBuildSpec
	if len(config) > 0 {
		_ = json.Unmarshal(config, &spec)
	}
	spec.FromImage = strings.TrimSpace(spec.FromImage)
	spec.Force = false
	if p := spec.Packages; p != nil && len(p.Apt)+len(p.Cargo)+len(p.Gem)+len(p.Go)+len(p.Npm)+len(p.Pip) == 0 {
		spec.Packages = nil
	}
	return spec
}

// SameSoftware reports whether two specs install the same thing.
func (s EnvironmentBuildSpec) SameSoftware(o EnvironmentBuildSpec) bool {
	s.Force, o.Force = false, false
	a, _ := json.Marshal(s)
	b, _ := json.Marshal(o)
	return bytes.Equal(a, b)
}

// EnvironmentSetupMaxBytes bounds an environment's setup script, which is passed to the
// sandbox's shell as one argument.
const EnvironmentSetupMaxBytes = 16 << 10

// EnvironmentResources is the CPUs and the memory every sandbox of an environment is
// given. A field left out keeps what the sandbox kind gives by default.
type EnvironmentResources struct {
	CPUs      int `json:"cpus,omitempty"`
	MemoryMiB int `json:"memory_mib,omitempty"`
}

// The size of a Docker or MicroSandbox sandbox whose environment sets no resources. It is
// also the most an installation gives a sandbox until its operator sets more, so that no
// environment is given more than a sandbox had before.
const (
	SandboxDefaultCPUs      = 1
	SandboxDefaultMemoryMiB = 1024
)

// DefaultSandboxStartMs is how long one sandbox start may run before the dispatcher gives
// it up and retries. A cold start on the e2b provider can take tens of seconds, so this is
// well above the old 30s, yet under the roughly two-minute wait for the first tool result.
const DefaultSandboxStartMs int64 = 60_000

// SandboxMostResources is the most an installation gives a sandbox: what its operator set,
// and the default size for what it did not.
func SandboxMostResources(set EnvironmentResources) EnvironmentResources {
	return EnvironmentResources{CPUs: cmp.Or(set.CPUs, SandboxDefaultCPUs), MemoryMiB: cmp.Or(set.MemoryMiB, SandboxDefaultMemoryMiB)}
}

// ResourcesBeyond says which of an environment's resources is more than the most the
// installation gives a sandbox, or "" when none is.
func ResourcesBeyond(r *EnvironmentResources, set EnvironmentResources) string {
	most := SandboxMostResources(set)
	switch {
	case r == nil:
		return ""
	case r.CPUs > most.CPUs:
		return fmt.Sprintf("config.resources.cpus is %d, more than the %d this installation gives a sandbox", r.CPUs, most.CPUs)
	case r.MemoryMiB > most.MemoryMiB:
		return fmt.Sprintf("config.resources.memory_mib is %d, more than the %d this installation gives a sandbox", r.MemoryMiB, most.MemoryMiB)
	}
	return ""
}

// EnvironmentEnvMaxBytes bounds an environment's variables, names and values together:
// every command in its sandboxes carries them.
const EnvironmentEnvMaxBytes = 32 << 10

// EnvironmentRuntime is what an environment's config says of its sandboxes besides the
// software: the script every new sandbox runs, the resources it is given and the
// variables of its commands. None of it is part of a build, so a change to it changes no
// build and applies to the next new sandbox.
type EnvironmentRuntime struct {
	Setup     string
	Resources *EnvironmentResources
	Env       map[string]string
}

// EnvironmentRuntimeFromConfig reads an environment's runtime out of its config.
func EnvironmentRuntimeFromConfig(config RawJSON) EnvironmentRuntime {
	var c struct {
		Setup     string                `json:"setup"`
		Resources *EnvironmentResources `json:"resources"`
		Env       map[string]string     `json:"env"`
	}
	if len(config) > 0 {
		_ = json.Unmarshal(config, &c)
	}
	rt := EnvironmentRuntime{Env: c.Env}
	if strings.TrimSpace(c.Setup) != "" {
		rt.Setup = c.Setup
	}
	if r := c.Resources; r != nil && (r.CPUs > 0 || r.MemoryMiB > 0) {
		rt.Resources = r
	}
	if len(rt.Env) == 0 {
		rt.Env = nil
	}
	return rt
}

// sandboxVariables are the variables a sandbox sets for itself, or that its worker, a
// Node.js program, depends on: the home and workspace of the agent's commands, the proxy
// and certificate authority of a sandbox with vault secrets, and the worker's own.
var sandboxVariables = map[string]bool{
	"PATH": true, "HOME": true, "WORKSPACE": true, "TMPDIR": true,
	"LD_PRELOAD": true, "LD_LIBRARY_PATH": true, "NODE_OPTIONS": true, "MSB_HOME": true,
	"HTTP_PROXY": true, "HTTPS_PROXY": true, "NO_PROXY": true, "NODE_USE_ENV_PROXY": true,
	"NODE_EXTRA_CA_CERTS": true, "SSL_CERT_FILE": true, "REQUESTS_CA_BUNDLE": true, "CURL_CA_BUNDLE": true, "GIT_SSL_CAINFO": true,
	"OAC_SECRET_ENV_NAMES": true, "OAC_TRACEPARENT": true, "OAC_EXEC_ID": true, "OAC_FAKE_ROOTFS": true, "OAC_MEMORY_MOUNT": true, "OAC_MEMORY_STORE": true, "OAC_MEMORY_APPLY": true,
}

// SandboxSetsVariable reports whether a sandbox sets the variable name itself, in any case.
func SandboxSetsVariable(name string) bool {
	return sandboxVariables[strings.ToUpper(name)]
}

// EnvironmentBuildJob is a build a dispatcher has taken to run.
type EnvironmentBuildJob struct {
	BuildID        string               `json:"buildId"`
	EnvironmentID  string               `json:"environmentId"`
	GroupID        string               `json:"groupId"`
	Spec           EnvironmentBuildSpec `json:"spec"`
	NetworkingJSON RawJSON              `json:"networkingJson,omitempty"`
	// Resources is what the environment's sandboxes are given, and so a sandbox a build
	// installs in. ResourcesRefused, when set, is why the build must not run: the
	// environment asks for more than the installation now gives a sandbox.
	Resources        *EnvironmentResources `json:"resources,omitempty"`
	ResourcesRefused string                `json:"resourcesRefused,omitempty"`
}

// EnvironmentBuildReport is what a dispatcher says about a build it runs: more of the log,
// and, once Done, how it ended. An empty FailedStep and Error mean it succeeded.
type EnvironmentBuildReport struct {
	BuildID     string  `json:"buildId"`
	Owner       string  `json:"owner"`
	Log         string  `json:"log,omitempty"`
	Done        bool    `json:"done,omitempty"`
	Provider    string  `json:"provider,omitempty"`
	ProviderRef RawJSON `json:"providerRef,omitempty"`
	FailedStep  string  `json:"failedStep,omitempty"`
	Error       string  `json:"error,omitempty"`
	// Installed is what a build that succeeded found once it had installed the software.
	Installed *EnvironmentInstalled `json:"installed,omitempty"`
}

// EnvironmentInstalled is what a build found in the sandbox once it had installed the
// software: the operating system, and the version of each listed package that has a name
// to look up.
type EnvironmentInstalled struct {
	OS       string                        `json:"os,omitempty"`
	Packages []EnvironmentInstalledPackage `json:"packages,omitempty"`
}

// EnvironmentInstalledPackage is one package a build found: its manager (apt, pip, npm,
// gem, cargo, go), its name and the version that manager reports.
type EnvironmentInstalledPackage struct {
	Manager string `json:"manager"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

// EnvironmentBuildQueue is an optional extension of WorkQueue: how environment builds reach
// the dispatcher that runs the sandboxes, which is where the result has to be. ClaimBuild
// gives the oldest build nobody is running, or nil. ReportBuild appends to its log and keeps
// the claim; it answers false once the build is no longer this owner's, and the dispatcher
// then stops building.
type EnvironmentBuildQueue interface {
	ClaimBuild(ctx context.Context, owner string, scope WorkPollScope) (*EnvironmentBuildJob, error)
	ReportBuild(ctx context.Context, report EnvironmentBuildReport) (bool, error)
}

type envConfigCheck struct {
	Type       string                     `json:"type"`
	EdgePool   string                     `json:"edge_pool"`
	Labels     map[string]string          `json:"labels"`
	Packages   *EnvironmentPackagesSpec   `json:"packages"`
	FromImage  string                     `json:"from_image"`
	Steps      []EnvironmentBuildStepSpec `json:"steps"`
	Setup      string                     `json:"setup"`
	Resources  json.RawMessage            `json:"resources"`
	Env        json.RawMessage            `json:"env"`
	Networking *struct {
		Type                 string   `json:"type"`
		AllowedHosts         []string `json:"allowed_hosts"`
		AllowMCPServers      *bool    `json:"allow_mcp_servers"`
		AllowPackageManagers *bool    `json:"allow_package_managers"`
	} `json:"networking"`
}

type createEnvironmentCheck struct {
	Name   string          `json:"name"`
	Config *envConfigCheck `json:"config"`
}

func validatePackageList(mgr string, pkgs []string) error {
	if len(pkgs) > 64 {
		return err400(fmt.Sprintf("config.packages.%s exceeds max 64 entries", mgr))
	}
	for i, pkg := range pkgs {
		p := strings.TrimSpace(pkg)
		if p == "" || p != pkg || len(p) > 128 {
			return err400(fmt.Sprintf("config.packages.%s[%d] must be a non-empty string <= 128 chars without leading/trailing whitespace", mgr, i))
		}
		if strings.HasPrefix(p, "-") {
			return err400(fmt.Sprintf("config.packages.%s[%d] must not start with '-'", mgr, i))
		}
		if strings.ContainsAny(p, " \t\r\n;&|`$()<>\\'\"\x00") {
			return err400(fmt.Sprintf("config.packages.%s[%d] contains invalid characters", mgr, i))
		}
	}
	return nil
}

// ValidateEnvironmentPackages checks package lists for all supported package managers.
func ValidateEnvironmentPackages(p *EnvironmentPackagesSpec) error {
	if p == nil {
		return nil
	}
	for mgr, list := range map[string][]string{
		"apt":   p.Apt,
		"cargo": p.Cargo,
		"gem":   p.Gem,
		"go":    p.Go,
		"npm":   p.Npm,
		"pip":   p.Pip,
	} {
		if err := validatePackageList(mgr, list); err != nil {
			return err
		}
	}
	return nil
}

var (
	envImageRefPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]{0,254}$`)
	envVarNamePattern  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	envWorkdirPattern  = regexp.MustCompile(`^/[A-Za-z0-9._/-]{0,255}$`)
)

// ParseEnvironmentEnvStep reads an ENV step, written as KEY=VALUE or as KEY followed by the
// value.
func ParseEnvironmentEnvStep(args []string) (key, value string, ok bool) {
	key, value, ok = strings.Cut(strings.Join(args, " "), "=")
	if !ok && len(args) >= 2 {
		key, value, ok = args[0], strings.Join(args[1:], " "), true
	}
	key = strings.TrimSpace(key)
	return key, value, ok && envVarNamePattern.MatchString(key)
}

// ValidateEnvironmentBuildSpec checks the software of an environment.
func ValidateEnvironmentBuildSpec(spec *EnvironmentBuildSpec) error {
	if spec == nil {
		return nil
	}
	if img := strings.TrimSpace(spec.FromImage); img != "" && !envImageRefPattern.MatchString(img) {
		return err400("config.from_image must be an image reference such as python:3.12-slim")
	}
	if err := ValidateEnvironmentPackages(spec.Packages); err != nil {
		return err
	}
	if len(spec.Steps) > 64 {
		return err400("build steps exceed max 64 entries")
	}
	for i, st := range spec.Steps {
		if len(st.Args) == 0 {
			return err400(fmt.Sprintf("steps[%d].args must be non-empty", i))
		}
		joined := strings.Join(st.Args, " ")
		if strings.ContainsRune(joined, 0) {
			return err400(fmt.Sprintf("steps[%d].args contains a NUL character", i))
		}
		switch strings.ToUpper(strings.TrimSpace(st.Type)) {
		case "RUN":
			if strings.TrimSpace(joined) == "" {
				return err400(fmt.Sprintf("steps[%d] RUN needs a command", i))
			}
		case "ENV":
			if _, value, ok := ParseEnvironmentEnvStep(st.Args); !ok || strings.ContainsAny(value, "\r\n") {
				return err400(fmt.Sprintf("steps[%d] ENV must be NAME=value on one line", i))
			}
		case "WORKDIR":
			if len(st.Args) != 1 || !envWorkdirPattern.MatchString(st.Args[0]) {
				return err400(fmt.Sprintf("steps[%d] WORKDIR must be one absolute path of letters, digits, '.', '_', '-' and '/'", i))
			}
		default:
			return err400(fmt.Sprintf("steps[%d].type %q must be RUN, ENV or WORKDIR", i, st.Type))
		}
	}
	return nil
}

// ValidateEnvironmentBuildRequest reads the body of POST /environments/{id}/builds. The
// build is of the environment's saved config, so an empty body is the usual one; force is
// the only thing a body can say.
func ValidateEnvironmentBuildRequest(raw []byte) (force bool, err error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return false, nil
	}
	var req struct {
		Force bool `json:"force"`
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		return false, err400("a build is of the environment's saved config: the body is empty or {\"force\": true}")
	}
	return req.Force, nil
}

// ValidateCreateEnvironmentRequest validates Environment creation requests.
func ValidateCreateEnvironmentRequest(raw []byte) error {
	return validateEnvironmentRequest(raw, true)
}

// ValidateUpdateEnvironmentRequest validates partial Environment updates on /environments/{id}.
func ValidateUpdateEnvironmentRequest(raw []byte) error {
	return validateEnvironmentRequest(raw, false)
}

func validateEnvironmentRequest(raw []byte, requireName bool) error {
	if !json.Valid(raw) {
		return err400("request body must be valid JSON")
	}
	var req createEnvironmentCheck
	if err := json.Unmarshal(raw, &req); err != nil {
		return err400("invalid environment request body")
	}
	if requireName && strings.TrimSpace(req.Name) == "" {
		return err400("environment name is required")
	}
	if req.Config == nil {
		return nil
	}
	if req.Config.Type != "" && req.Config.Type != "cloud" && req.Config.Type != "self_hosted" {
		return err400(fmt.Sprintf("environment config.type %q is not supported", req.Config.Type))
	}
	if len(req.Config.EdgePool) > 128 {
		return err400("config.edge_pool must be <= 128 characters")
	}
	if err := ValidateEnvironmentBuildSpec(&EnvironmentBuildSpec{
		FromImage: req.Config.FromImage,
		Packages:  req.Config.Packages,
		Steps:     req.Config.Steps,
	}); err != nil {
		return err
	}
	if len(req.Config.Setup) > EnvironmentSetupMaxBytes || strings.ContainsRune(req.Config.Setup, 0) {
		return err400(fmt.Sprintf("config.setup must be a shell script of at most %d bytes without NUL characters", EnvironmentSetupMaxBytes))
	}
	if err := validateEnvironmentResources(req.Config.Resources); err != nil {
		return err
	}
	if err := validateEnvironmentEnv(req.Config.Env); err != nil {
		return err
	}
	if nw := req.Config.Networking; nw != nil {
		if nw.Type != "" && nw.Type != "unrestricted" && nw.Type != "limited" {
			return err400(fmt.Sprintf("unsupported networking type %q", nw.Type))
		}
	}
	return nil
}

// wholeNumber reads a JSON number that has no fraction; a number in quotes is text.
func wholeNumber(raw json.RawMessage) (int64, bool) {
	var n json.Number
	if bytes.HasPrefix(raw, []byte(`"`)) || json.Unmarshal(raw, &n) != nil {
		return 0, false
	}
	i, err := n.Int64()
	return i, err == nil
}

func validateEnvironmentResources(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return err400("config.resources must be an object with cpus and memory_mib")
	}
	for _, name := range slices.Sorted(maps.Keys(fields)) {
		n, ok := wholeNumber(fields[name])
		switch name {
		case "cpus":
			// The most a sandbox kind takes: MicroSandbox counts CPUs in one byte.
			if !ok || n < 1 || n > math.MaxUint8 {
				return err400(fmt.Sprintf("config.resources.cpus must be a whole number of CPUs from 1 to %d", math.MaxUint8))
			}
		case "memory_mib":
			if !ok || n < 1 || n > math.MaxUint32 {
				return err400("config.resources.memory_mib must be a whole number of MiB, at least 1")
			}
		default:
			return err400(fmt.Sprintf("config.resources.%s is not a resource; there are cpus and memory_mib", name))
		}
	}
	return nil
}

func validateEnvironmentEnv(raw json.RawMessage) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var vars map[string]json.RawMessage
	if json.Unmarshal(raw, &vars) != nil {
		return err400("config.env must be an object of variable names and their values")
	}
	size := 0
	for _, name := range slices.Sorted(maps.Keys(vars)) {
		var value string
		if json.Unmarshal(vars[name], &value) != nil {
			return err400(fmt.Sprintf("config.env.%s must be a string", name))
		}
		if !envVarNamePattern.MatchString(name) {
			return err400(fmt.Sprintf("config.env: %q is not a variable name: letters, digits and _, not starting with a digit, at most 128", name))
		}
		if SandboxSetsVariable(name) || strings.HasPrefix(strings.ToUpper(name), "OAC_") {
			return err400(fmt.Sprintf("config.env.%s is set by the sandbox itself; choose another name", name))
		}
		if strings.ContainsRune(value, 0) {
			return err400(fmt.Sprintf("config.env.%s contains a NUL character", name))
		}
		size += len(name) + len(value)
	}
	if size > EnvironmentEnvMaxBytes {
		return err400(fmt.Sprintf("config.env holds more than %d bytes of names and values", EnvironmentEnvMaxBytes))
	}
	return nil
}

type createSessionCheck struct {
	Resources       []any           `json:"resources"`
	VaultIDs        []string        `json:"vault_ids"`
	Budget          json.RawMessage `json:"budget"`
	ParentSessionID string          `json:"parent_session_id"`
}

// SessionFileUploadPrefix is the fixed sandbox root prefix for mounted session files.
// Kept outside /workspace so persistent volume mounts never shadow file resources.
const SessionFileUploadPrefix = "/mnt/session/uploads/"

const (
	SessionMemoryMountPrefix = "/mnt/memory/"
	MemoryPathMaxBytes       = 1024
	MemoryContentMaxBytes    = 102400
	MemoryMaxPathSegments    = 20
)

// SlugifyMemoryStoreName derives the mount-path slug under /mnt/memory/ per Managed Agents rules:
// lowercased, each run of characters other than ASCII letters and digits becomes '-'.
func SlugifyMemoryStoreName(name string) string {
	var b strings.Builder
	prevDash := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		isAlnum := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
		if isAlnum {
			b.WriteByte(c)
			prevDash = false
		} else if b.Len() > 0 && !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "memory"
	}
	return out
}

// ValidateMemoryPath validates a memory document path: starts with '/', 1..20 non-empty
// segments, no '.' or '..', no control characters or U+2028/U+2029, <= 1024 bytes UTF-8.
func ValidateMemoryPath(raw string) (string, error) {
	if raw == "" || !utf8.ValidString(raw) {
		return "", err400("memory path must be non-empty valid UTF-8")
	}
	if len(raw) > MemoryPathMaxBytes {
		return "", err400(fmt.Sprintf("memory path exceeds %d bytes", MemoryPathMaxBytes))
	}
	if !norm.NFC.IsNormalString(raw) {
		return "", err400("memory path must be Unicode NFC normalized")
	}
	if !strings.HasPrefix(raw, "/") || strings.HasSuffix(raw, "/") {
		return "", err400("memory path must start with '/' and not end with '/'")
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || r == '\u2028' || r == '\u2029' || (unicode.Is(unicode.Cf, r)) {
			return "", err400("memory path contains disallowed control or format characters")
		}
	}
	trimmed := strings.TrimPrefix(raw, "/")
	segs := strings.Split(trimmed, "/")
	if len(segs) == 0 || len(segs) > MemoryMaxPathSegments {
		return "", err400(fmt.Sprintf("memory path must have 1..%d segments", MemoryMaxPathSegments))
	}
	for _, s := range segs {
		if s == "" || s == "." || s == ".." {
			return "", err400("memory path must not contain empty, '.', or '..' segments")
		}
	}
	return raw, nil
}

// SessionWorkspaceRepoPrefix is the sandbox mount root for github_repository resources.
const SessionWorkspaceRepoPrefix = "/workspace/"

// ValidateWorkspaceMountPath validates a caller-supplied workspace mount_path under /workspace/.
// Empty rawPath returns "", nil so callers may compute a default path.
func ValidateWorkspaceMountPath(rawPath string) (string, error) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", nil
	}
	if strings.ContainsRune(p, 0) || strings.Contains(p, "\\") {
		return "", err400("mount_path contains invalid characters")
	}
	if !strings.HasPrefix(p, "/") {
		return "", err400("mount_path must be an absolute path under /workspace/")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." || seg == "." {
			return "", err400("mount_path must not contain dot segments")
		}
	}
	cleaned := path.Clean(p)
	if !strings.HasPrefix(cleaned, SessionWorkspaceRepoPrefix) || len(cleaned) <= len(SessionWorkspaceRepoPrefix) {
		return "", err400("mount_path must reside under /workspace/")
	}
	if cleaned == "/workspace/outputs" || strings.HasPrefix(cleaned, "/workspace/outputs/") || cleaned == "/workspace/.ma" || strings.HasPrefix(cleaned, "/workspace/.ma/") {
		return "", err400("mount_path cannot use reserved /workspace/outputs or /workspace/.ma directories")
	}
	return cleaned, nil
}

// DeriveGitHubRepoMountPath resolves a safe workspace mount path for a github_repository URL.
func DeriveGitHubRepoMountPath(repoURL, rawMountPath string) (string, error) {
	if mp, err := ValidateWorkspaceMountPath(rawMountPath); err != nil {
		return "", err
	} else if mp != "" {
		return mp, nil
	}
	u, err := url.Parse(strings.TrimSpace(repoURL))
	name := "repo"
	if err == nil && u != nil {
		base := path.Base(strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git"))
		var b strings.Builder
		for i := 0; i < len(base); i++ {
			ch := base[i]
			if (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' || ch == '.' {
				b.WriteByte(ch)
			} else {
				b.WriteByte('-')
			}
		}
		cleaned := strings.Trim(b.String(), "-.")
		if cleaned != "" && cleaned != "." && cleaned != ".." && cleaned != "outputs" {
			name = cleaned
		}
	}
	return SessionWorkspaceRepoPrefix + name, nil
}

// ValidateGitHubRepositoryResource validates a single github_repository resource object.
// Returns normalized mount_path on success.
func ValidateGitHubRepositoryResource(idx int, m map[string]any, seenPaths map[string]struct{}) (string, error) {
	rawURL, _ := m["url"].(string)
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" || len(rawURL) > 1024 || strings.HasPrefix(rawURL, "-") {
		return "", err400(fmt.Sprintf("resources[%d].url must be a valid http(s) URL <= 1024 chars", idx))
	}
	if strings.ContainsAny(rawURL, " \t\r\n\x00") {
		return "", err400(fmt.Sprintf("resources[%d].url contains invalid whitespace or control characters", idx))
	}
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || strings.TrimSpace(u.Host) == "" {
		return "", err400(fmt.Sprintf("resources[%d].url must be a valid http or https repository URL", idx))
	}
	if u.User != nil {
		return "", err400(fmt.Sprintf("resources[%d].url must not contain embedded credentials; use authorization_token or vault", idx))
	}
	var mpRaw string
	if v, hasMP := m["mount_path"]; hasMP && v != nil {
		s, ok := v.(string)
		if !ok {
			return "", err400(fmt.Sprintf("resources[%d].mount_path must be a string", idx))
		}
		mpRaw = s
	}
	mountPath, verr := DeriveGitHubRepoMountPath(rawURL, mpRaw)
	if verr != nil {
		return "", verr
	}
	for prev := range seenPaths {
		if mountPath == prev || strings.HasPrefix(mountPath, prev+"/") || strings.HasPrefix(prev, mountPath+"/") {
			return "", err400(fmt.Sprintf("conflicting session resource mount_path %q vs %q", mountPath, prev))
		}
	}
	if tokRaw, hasTok := m["authorization_token"]; hasTok && tokRaw != nil {
		tok, ok := tokRaw.(string)
		if !ok || len(tok) > 4096 || strings.ContainsAny(tok, "\r\n\x00") {
			return "", err400(fmt.Sprintf("resources[%d].authorization_token must be a string <= 4096 chars without control characters", idx))
		}
	}
	if coRaw, hasCO := m["checkout"]; hasCO && coRaw != nil {
		co, ok := coRaw.(map[string]any)
		if !ok || co == nil {
			return "", err400(fmt.Sprintf("resources[%d].checkout must be an object", idx))
		}
		coType, _ := co["type"].(string)
		switch coType {
		case "branch":
			name, _ := co["name"].(string)
			name = strings.TrimSpace(name)
			if name == "" || len(name) > 256 || strings.HasPrefix(name, "-") || strings.Contains(name, "..") || strings.ContainsAny(name, " \t\r\n\x00~^:?*[\\") {
				return "", err400(fmt.Sprintf("resources[%d].checkout.name is invalid branch ref", idx))
			}
		case "commit":
			sha, _ := co["sha"].(string)
			sha = strings.TrimSpace(sha)
			if len(sha) < 7 || len(sha) > 64 {
				return "", err400(fmt.Sprintf("resources[%d].checkout.sha must be a 7-64 char hex commit SHA", idx))
			}
			for _, r := range sha {
				if !((r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F')) {
					return "", err400(fmt.Sprintf("resources[%d].checkout.sha must be hex", idx))
				}
			}
		default:
			return "", err400(fmt.Sprintf("resources[%d].checkout.type %q must be 'branch' or 'commit'", idx, coType))
		}
	}
	if seenPaths != nil {
		seenPaths[mountPath] = struct{}{}
	}
	return mountPath, nil
}

// ValidateSessionFileMountPath validates a caller-supplied file mount_path.
// An empty string returns "" with nil error so the caller can assign a default.
func ValidateSessionFileMountPath(rawPath string) (string, error) {
	p := strings.TrimSpace(rawPath)
	if p == "" {
		return "", nil
	}
	if strings.ContainsRune(p, 0) || strings.Contains(p, "\\") {
		return "", err400("mount_path contains invalid characters")
	}
	if !strings.HasPrefix(p, "/") {
		return "", err400("mount_path must be an absolute path under /mnt/session/uploads/")
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." || seg == "." {
			return "", err400("mount_path must not contain dot segments")
		}
	}
	cleaned := path.Clean(p)
	if !strings.HasPrefix(cleaned, SessionFileUploadPrefix) || len(cleaned) <= len(SessionFileUploadPrefix) {
		return "", err400("mount_path must reside under /mnt/session/uploads/")
	}
	return cleaned, nil
}

// ValidateCreateSessionRequest validates session creation including file resources
// and vault_ids while still rejecting unsupported budgets and helper parent links.
func ValidateCreateSessionRequest(raw []byte) error {
	return validateSessionRequest(raw, true)
}

// ValidateUpdateSessionRequest validates partial Session updates on /sessions/{id}.
func ValidateUpdateSessionRequest(raw []byte) error {
	return validateSessionRequest(raw, false)
}

func validateSessionRequest(raw []byte, isCreate bool) error {
	if !json.Valid(raw) {
		return err400("request body must be valid JSON")
	}
	var req createSessionCheck
	if err := json.Unmarshal(raw, &req); err != nil {
		return err400("invalid session request body")
	}
	if !isCreate {
		if len(req.Resources) > 0 {
			return err400("session resources cannot be modified via session update; use /sessions/{id}/resources")
		}
		if len(req.VaultIDs) > 0 {
			return err400("session vault_ids cannot be modified after creation")
		}
	} else {
		seenPaths := make(map[string]struct{}, len(req.Resources))
		seenMemStores := make(map[string]struct{}, len(req.Resources))
		for i, rawRes := range req.Resources {
			m, ok := rawRes.(map[string]any)
			if !ok || m == nil {
				return err400(fmt.Sprintf("resources[%d] must be an object", i))
			}
			rType, _ := m["type"].(string)
			switch rType {
			case "memory_store":
				msID, _ := m["memory_store_id"].(string)
				msID = strings.TrimSpace(msID)
				if msID == "" {
					return err400(fmt.Sprintf("resources[%d].memory_store_id is required", i))
				}
				if _, dup := seenMemStores[msID]; dup {
					return err400(fmt.Sprintf("duplicate memory_store_id %q in session resources", msID))
				}
				seenMemStores[msID] = struct{}{}
				if accRaw, hasAcc := m["access"]; hasAcc && accRaw != nil {
					acc, ok := accRaw.(string)
					if !ok || (acc != "read_write" && acc != "read_only") {
						return err400(fmt.Sprintf("resources[%d].access must be 'read_write' or 'read_only'", i))
					}
				}
				if instRaw, hasInst := m["instructions"]; hasInst && instRaw != nil {
					inst, ok := instRaw.(string)
					if !ok || len(inst) > 4096 {
						return err400(fmt.Sprintf("resources[%d].instructions must be a string <= 4096 chars", i))
					}
				}
			case "file":
				fileID, _ := m["file_id"].(string)
				if strings.TrimSpace(fileID) == "" {
					return err400(fmt.Sprintf("resources[%d].file_id is required", i))
				}
				mountPath := ""
				if mpRaw, hasMP := m["mount_path"]; hasMP && mpRaw != nil {
					mpStr, ok := mpRaw.(string)
					if !ok {
						return err400(fmt.Sprintf("resources[%d].mount_path must be a string", i))
					}
					cleaned, verr := ValidateSessionFileMountPath(mpStr)
					if verr != nil {
						return verr
					}
					mountPath = cleaned
				}
				if mountPath == "" {
					mountPath = SessionFileUploadPrefix + strings.TrimSpace(fileID)
				}
				for prev := range seenPaths {
					if mountPath == prev || strings.HasPrefix(mountPath, prev+"/") || strings.HasPrefix(prev, mountPath+"/") {
						return err400(fmt.Sprintf("conflicting session file mount_path %q vs %q", mountPath, prev))
					}
				}
				seenPaths[mountPath] = struct{}{}
			case "github_repository":
				if _, err := ValidateGitHubRepositoryResource(i, m, seenPaths); err != nil {
					return err
				}
			default:
				return err400(fmt.Sprintf("session resource type %q is not supported", rType))
			}
		}
		seenVaults := make(map[string]struct{}, len(req.VaultIDs))
		for i, vid := range req.VaultIDs {
			v := strings.TrimSpace(vid)
			if v == "" {
				return err400(fmt.Sprintf("vault_ids[%d] must be non-empty", i))
			}
			if _, dup := seenVaults[v]; dup {
				return err400(fmt.Sprintf("duplicate vault_id %q", v))
			}
			seenVaults[v] = struct{}{}
		}
	}
	if trimmed := strings.TrimSpace(string(req.Budget)); trimmed != "" && trimmed != "null" {
		if err := ValidateSessionBudgetJSON(req.Budget); err != nil {
			return err
		}
	}
	if psid := req.ParentSessionID; psid != "" {
		if strings.TrimSpace(psid) != psid || len(psid) > 64 || strings.ContainsAny(psid, " \t\r\n") {
			return err400("parent_session_id must be <= 64 non-whitespace characters")
		}
	}
	return nil
}

// SessionBudgetSpec defines an enforced session resource/cost budget.
type SessionBudgetSpec struct {
	Type        string `json:"type"`
	MaxListCost *struct {
		Amount   any    `json:"amount"`
		Currency string `json:"currency"`
	} `json:"max_list_cost,omitempty"`
	MaxActiveSeconds *float64 `json:"max_active_seconds,omitempty"`
	MaxTokens        *int64   `json:"max_tokens,omitempty"`
}

func parsePositiveMonetaryAmount(v any) (float64, error) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || n <= 0 {
			return 0, err400("budget.max_list_cost.amount must be positive")
		}
		return n, nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(n), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
			return 0, err400("budget.max_list_cost.amount must be a positive numeric string")
		}
		return f, nil
	default:
		return 0, err400("budget.max_list_cost.amount must be a positive number or numeric string")
	}
}

// ValidateSessionBudgetJSON validates a session budget limit object.
func ValidateSessionBudgetJSON(raw json.RawMessage) error {
	var b map[string]any
	if err := json.Unmarshal(raw, &b); err != nil || b == nil {
		return err400("budget must be a JSON object or null")
	}
	bType, _ := b["type"].(string)
	if bType != "limit" {
		return err400("budget.type must be 'limit'")
	}
	hasLimit := false
	if mlcRaw, ok := b["max_list_cost"]; ok && mlcRaw != nil {
		mlc, ok := mlcRaw.(map[string]any)
		if !ok || mlc == nil {
			return err400("budget.max_list_cost must be an object")
		}
		curr, _ := mlc["currency"].(string)
		if strings.ToUpper(strings.TrimSpace(curr)) != "USD" {
			return err400("budget.max_list_cost.currency must be 'USD'")
		}
		if _, aerr := parsePositiveMonetaryAmount(mlc["amount"]); aerr != nil {
			return aerr
		}
		hasLimit = true
	}
	if masRaw, ok := b["max_active_seconds"]; ok && masRaw != nil {
		mas, ok := masRaw.(float64)
		if !ok || math.IsNaN(mas) || math.IsInf(mas, 0) || mas <= 0 {
			return err400("budget.max_active_seconds must be positive")
		}
		hasLimit = true
	}
	if mtRaw, ok := b["max_tokens"]; ok && mtRaw != nil {
		mt, ok := mtRaw.(float64)
		if !ok || math.IsNaN(mt) || math.IsInf(mt, 0) || mt <= 0 || math.Floor(mt) != mt || mt > 9007199254740991 {
			return err400("budget.max_tokens must be a positive integer within int64 range")
		}
		hasLimit = true
	}
	if !hasLimit {
		return err400("budget must specify at least one positive limit (max_list_cost, max_active_seconds, or max_tokens)")
	}
	return nil
}

type sendEventsCheck struct {
	Events []map[string]any `json:"events"`
}

// ValidateSessionMutableState checks session archival/deletion rules before
// accepting POST /sessions/{id}/events (deleted -> 404, archived -> 400).
func ValidateSessionMutableState(archivedAt, deletedAt *int64) error {
	if deletedAt != nil {
		return err404("session not found")
	}
	if archivedAt != nil {
		return err400("cannot send events to an archived session")
	}
	return nil
}

// ValidateSendEventsRequest rejects unsupported client event types.
func ValidateSendEventsRequest(raw []byte) error {
	if !json.Valid(raw) {
		return err400("request body must be valid JSON")
	}
	var req sendEventsCheck
	if err := json.Unmarshal(raw, &req); err != nil {
		return err400("invalid send events request body")
	}
	if len(req.Events) == 0 {
		return err400("events must be a non-empty array")
	}
	for i, ev := range req.Events {
		if ev == nil {
			return err400(fmt.Sprintf("events[%d] must be an object", i))
		}
		evType, _ := ev["type"].(string)
		switch evType {
		case "user.message", "user.interrupt", "user.tool_confirmation", "user.custom_tool_result":
		case "user.define_outcome":
			if desc, _ := ev["description"].(string); strings.TrimSpace(desc) == "" {
				return err400(fmt.Sprintf("events[%d].description is required for user.define_outcome", i))
			}
			rub, ok := ev["rubric"].(map[string]any)
			if !ok || rub == nil {
				return err400(fmt.Sprintf("events[%d].rubric is required for user.define_outcome", i))
			}
			rType, _ := rub["type"].(string)
			switch rType {
			case "text":
				if txt, _ := rub["content"].(string); strings.TrimSpace(txt) == "" {
					return err400(fmt.Sprintf("events[%d].rubric.content is required", i))
				}
			case "file":
				if fid, _ := rub["file_id"].(string); strings.TrimSpace(fid) == "" {
					return err400(fmt.Sprintf("events[%d].rubric.file_id is required", i))
				}
			default:
				return err400(fmt.Sprintf("events[%d].rubric.type must be 'text' or 'file'", i))
			}
			if miRaw, hasMI := ev["max_iterations"]; hasMI && miRaw != nil {
				mi, ok := miRaw.(float64)
				if !ok || math.Floor(mi) != mi || mi < 1 || mi > 20 {
					return err400(fmt.Sprintf("events[%d].max_iterations must be an integer between 1 and 20", i))
				}
			}
		default:
			return err400(fmt.Sprintf("unsupported client event type %q", evType))
		}
	}
	return nil
}

// -----------------------------------------------------------------------------
// Dedupe keys (0.2.0-beta.7 compatible layout)
// -----------------------------------------------------------------------------

func DedupeToolUse(toolUseID string) string          { return "req:" + toolUseID }
func DedupeToolResult(toolUseID string) string       { return "res:" + toolUseID }
func DedupeSandboxDelivered(toolUseID string) string { return "dlv:" + toolUseID }
func DedupeConfirmation(threadID, toolUseID string) string {
	return "cfm:" + threadID + ":" + toolUseID
}
func DedupeCustomToolResult(threadID, toolUseID string) string {
	return "cst:" + threadID + ":" + toolUseID
}
func DedupeInputUse(threadID, inputEventID string) string {
	return "use:" + threadID + ":" + inputEventID
}
func DedupeThreadCreated(threadID string) string      { return "thr:" + threadID }
func DedupeThreadArchived(threadID string) string     { return "tarc:" + threadID }
func DedupeThreadMessage(toolUseID string) string     { return "tmsg:" + toolUseID }
func DedupeThreadMessageSent(toolUseID string) string { return "tsnt:" + toolUseID }

func DedupeModelSwitched(threadID string, epoch int64) string {
	return "mswitch:" + threadID + ":" + strconv.FormatInt(epoch, 10)
}

// DedupeThreadDone keys a parent thread's record of one completion of a child thread: the
// child's turn that closeEventID (sevt_<seq> on the child) closed.
func DedupeThreadDone(childThreadID, closeEventID string) string {
	return "tdone:" + childThreadID + ":" + closeEventID
}

// MaxChildThreads is how many child threads one session may have.
const MaxChildThreads = 25

// -----------------------------------------------------------------------------
// Global database transaction lock order & ownership
// -----------------------------------------------------------------------------

type LockTableRank int

const (
	LockRankSessionMetadata LockTableRank = 1
	LockRankSessions        LockTableRank = 2
	LockRankRunLeases       LockTableRank = 3
	LockRankWork            LockTableRank = 4
)

// CompareThreadLockOrder orders rows within the `sessions` table so that all
// child threads precede 'main' in ascending lexicographical order. Keeping this
// order matches SQL `ORDER BY (CASE WHEN thread_id = 'main' THEN 1 ELSE 0 END ASC, thread_id ASC)`
// and prevents AB/BA deadlocks regardless of thread ID prefixes.
func CompareThreadLockOrder(a, b string) int {
	aMain := a == MainThreadID
	bMain := b == MainThreadID
	if aMain != bMain {
		if aMain {
			return 1
		}
		return -1
	}
	return strings.Compare(a, b)
}

// SortThreadsForLock sorts a slice of thread IDs in canonical lock acquisition order.
func SortThreadsForLock(threads []string) []string {
	out := slices.Clone(threads)
	slices.SortFunc(out, CompareThreadLockOrder)
	return out
}

type OwnershipKind string

const (
	OwnershipThread OwnershipKind = "thread"
	OwnershipWork   OwnershipKind = "work"
)

type Ownership struct {
	Kind       OwnershipKind `json:"kind"`
	Generation int64         `json:"generation"`
}

type ThreadRef struct {
	SessionID string `json:"sessionId"`
	ThreadID  string `json:"threadId"`
}

type ThreadStatus string

const (
	ThreadStatusIdle    ThreadStatus = "idle"
	ThreadStatusRunning ThreadStatus = "running"
	ThreadStatusYielded ThreadStatus = "yielded"
)

type ThreadHead struct {
	SessionID      string       `json:"sessionId"`
	ThreadID       string       `json:"threadId"`
	LastSeq        int64        `json:"lastSeq"`
	LastCreatedAt  int64        `json:"lastCreatedAt"`
	ContextSeq     int64        `json:"contextSeq"`
	BaseSeq        int64        `json:"baseSeq"`
	SettledSeq     int64        `json:"settledSeq"`
	Status         ThreadStatus `json:"status"`
	ExternalStatus string       `json:"externalStatus,omitempty"`
	WakeAt         *int64       `json:"wakeAt"`
	SandboxPending int          `json:"sandboxPending"`
	ArchivedAt     *int64       `json:"archivedAt,omitempty"`
	DeletedAt      *int64       `json:"deletedAt,omitempty"`
}

// IsIdleAndSettled returns true iff a thread has no running turn, no scheduled
// wakeup, and zero pending tool calls or unconsumed inputs.
func IsIdleAndSettled(head ThreadHead, unconsumedInputs, pendingToolCalls int) bool {
	return head.Status == ThreadStatusIdle &&
		head.WakeAt == nil &&
		unconsumedInputs == 0 &&
		pendingToolCalls == 0
}

// -----------------------------------------------------------------------------
// EventLog, RunQueue, WorkQueue, Doorbell, PreviewChannel & AuthProvider
// -----------------------------------------------------------------------------

type StoredEvent struct {
	SessionID string  `json:"sessionId"`
	ThreadID  string  `json:"threadId"`
	Seq       int64   `json:"seq"`
	EventID   string  `json:"id,omitempty"`
	Type      string  `json:"type"`
	DedupeKey string  `json:"dedupeKey,omitempty"`
	Body      RawJSON `json:"body"`
	CreatedAt int64   `json:"createdAt"`
}

type NewEvent struct {
	Type      string  `json:"type"`
	DedupeKey string  `json:"dedupeKey,omitempty"`
	Affects   string  `json:"affects,omitempty"` // "", "context", "base"
	ToolUseID string  `json:"toolUseId,omitempty"`
	TraceCtx  string  `json:"trace_ctx,omitempty"`
	Body      RawJSON `json:"body"`
}

type EventQuery struct {
	AfterSeq  int64    `json:"afterSeq,omitempty"`
	BeforeSeq int64    `json:"beforeSeq,omitempty"`
	Types     []string `json:"types,omitempty"`
	Order     string   `json:"order,omitempty"` // "asc" | "desc"
	Limit     *int     `json:"limit,omitempty"`
}

type ContextHead struct {
	Revision int64           `json:"revision"`
	Records  []LocatedRecord `json:"records"`
}

type LocatedRecord struct {
	Seq    int64   `json:"seq"`
	Record RawJSON `json:"record"`
}

type AppendOptions struct {
	ExpectedSeq      *int64 `json:"expectedSeq,omitempty"`
	ExpectedRevision *int64 `json:"expectedRevision,omitempty"`
}

type StoredToolResult struct {
	Result RawJSON `json:"result"`
}

type ToolWait struct {
	ToolUseID       string            `json:"toolUseId"`
	Name            string            `json:"name"`
	Sandbox         bool              `json:"sandbox"`
	Executor        string            `json:"executor,omitempty"` // "loop" | "client"
	ParentToolUseID string            `json:"parentToolUseId,omitempty"`
	TimeoutMs       int64             `json:"timeoutMs"`
	RemainingMs     int64             `json:"remainingMs"`
	Released        bool              `json:"released"`
	Denied          bool              `json:"denied,omitempty"`
	Result          *StoredToolResult `json:"result,omitempty"`
}

type SandboxDeliveryCall struct {
	ToolUseID string `json:"tool_use_id"`
	ThreadID  string `json:"thread_id"`
	Name      string `json:"name"`
}

type DerivedArchive struct {
	Seq          int64     `json:"seq"`
	Generation   int64     `json:"generation"`
	CompactionID string    `json:"compaction_id"`
	Revision     string    `json:"revision"` // semanticHistoryRevision(records), e.g. "sha256:<hex>"
	Context      []RawJSON `json:"context,omitempty"`
}

type SettleThreadTerminalOptions struct {
	WriteInterrupt bool    `json:"writeInterrupt"`
	StopReason     RawJSON `json:"stopReason"`
	Error          RawJSON `json:"error,omitempty"`
}

type ClientToolResultWrite struct {
	ToolUseID string  `json:"toolUseId"`
	Body      RawJSON `json:"body"`
	Claim     RawJSON `json:"claim,omitempty"`
	Otherwise string  `json:"otherwise"` // "message" | "dropped"
}

type RecordedClientToolResult struct {
	Delivery string `json:"delivery"` // "tool_result" | "message" | "dropped"
}

type EventReader interface {
	Head(ctx context.Context, ref ThreadRef) (*ThreadHead, error)
	Read(ctx context.Context, ref ThreadRef, q EventQuery) ([]StoredEvent, error)
	ReadSeqs(ctx context.Context, ref ThreadRef, seqs []int64) ([]StoredEvent, error)
	ByDedupe(ctx context.Context, sessionID, dedupeKey string) (*StoredEvent, error)
	ThreadIDs(ctx context.Context, sessionID string) ([]string, error)
	Now(ctx context.Context) (int64, error)
}

type SessionLog interface {
	Events() EventReader
	CreateThread(ctx context.Context, ref ThreadRef) error
	Read(ctx context.Context, ref ThreadRef, q EventQuery) ([]StoredEvent, error)
	Bind(ref ThreadRef, ownership *Ownership) BoundSessionWriter
	Holds(ctx context.Context, ref ThreadRef, ownership Ownership) (bool, error)
	PostMessage(ctx context.Context, ref ThreadRef, content RawJSON) (*StoredEvent, error)
	PostInterrupt(ctx context.Context, ref ThreadRef) (*StoredEvent, error)
	PostEvent(ctx context.Context, ref ThreadRef, event NewEvent) (*StoredEvent, error)
	UnconsumedInputs(ctx context.Context, ref ThreadRef) ([]StoredEvent, error)
	RecordClientToolResult(ctx context.Context, ref ThreadRef, w ClientToolResultWrite) (*RecordedClientToolResult, error)
	RecordToolConfirmation(ctx context.Context, ref ThreadRef, toolUseID string, body RawJSON) error
	PutToolResult(ctx context.Context, ref ThreadRef, toolUseID string, result RawJSON, ownership *Ownership) (bool, error)
	CloseLostSandboxCalls(ctx context.Context, ref ThreadRef) ([]string, error)
	MarkSandboxDelivered(ctx context.Context, ref ThreadRef, calls []SandboxDeliveryCall, ownership *Ownership) ([]string, error)
	GetToolResult(ctx context.Context, sessionID, toolUseID string) (*StoredToolResult, error)
	ToolUse(ctx context.Context, sessionID, toolUseID string) (*StoredEvent, error)
	ToolWait(ctx context.Context, ref ThreadRef, toolUseID string) (*ToolWait, error)
	PendingSandboxRequests(ctx context.Context, ref ThreadRef) ([]ToolWait, error)
	Context(ctx context.Context, ref ThreadRef) (*ContextHead, error)
	ContextBefore(ctx context.Context, ref ThreadRef, seq int64) ([]LocatedRecord, error)
	Archives(ctx context.Context, ref ThreadRef) ([]DerivedArchive, error)
	ArchiveRecords(ctx context.Context, ref ThreadRef, archive DerivedArchive) ([]LocatedRecord, error)
	SettleThreadTerminal(ctx context.Context, ref ThreadRef, ownership *Ownership, opts SettleThreadTerminalOptions) (*StoredEvent, error)
}

type BoundSessionWriter interface {
	Ref() ThreadRef
	Ownership() *Ownership
	Append(ctx context.Context, batch []NewEvent, opts AppendOptions) ([]StoredEvent, error)
	AppendContext(ctx context.Context, expectedRevision int64, batch []NewEvent) ([]StoredEvent, error)
	RequestTool(ctx context.Context, event NewEvent) (bool, error)
	PutToolResult(ctx context.Context, toolUseID string, result RawJSON) (bool, error)
}

type Ring struct {
	SessionID      string   `json:"sessionId"`
	ThreadID       string   `json:"threadId"`
	Seq            int64    `json:"seq"`
	Types          []string `json:"types"`
	WakeAt         *int64   `json:"wakeAt"`
	SandboxPending int      `json:"sandboxPending"`
}

type Doorbell interface {
	Notify(ctx context.Context, ring Ring) error
	Subscribe(ctx context.Context) (<-chan Ring, func(), error)
}

type PreviewEntry struct {
	ID      string  `json:"id"`
	Preview RawJSON `json:"preview"`
}

type PreviewReadOptions struct {
	After  string `json:"after,omitempty"`
	WaitMs int64  `json:"waitMs,omitempty"`
}

type PreviewRead struct {
	Entries []PreviewEntry `json:"entries"`
	Cursor  string         `json:"cursor"`
}

type PreviewChannel interface {
	Append(ctx context.Context, sessionID string, previews []RawJSON) error
	Read(ctx context.Context, sessionID string, opts PreviewReadOptions) (*PreviewRead, error)
}

type RunClaim struct {
	SessionID   string `json:"sessionId"`
	ThreadID    string `json:"threadId"`
	Epoch       int64  `json:"epoch"`
	Attempts    int    `json:"attempts"`
	LastError   string `json:"lastError,omitempty"`
	LeaseUntil  int64  `json:"leaseUntil"`
	QueueWaitMs int64  `json:"queueWaitMs,omitempty"`
	ModelAlias  string `json:"modelAlias,omitempty"`
}

type RunReleaseOptions struct {
	ResetAttempts   bool
	RestoreAttempts bool
	LastError       string
	// Stop ends the turn with LastError at once instead of retrying it.
	Stop      bool
	ErrorType string
}

// SessionErrorHarnessNotInstalled is the type of the session.error of a turn that cannot run
// because the build its session is bound to is no longer installed.
const SessionErrorHarnessNotInstalled = "harness_not_installed_error"

const SessionErrorUntyped = "server_error"

type RunQueue interface {
	Claim(ctx context.Context, owner string, leaseMs int64, maxAttempts int) (*RunClaim, error)
	Renew(ctx context.Context, ref ThreadRef, epoch int64, owner string, leaseMs int64) (bool, error)
	Release(ctx context.Context, ref ThreadRef, epoch int64, opts RunReleaseOptions) error
}

type WorkState string

const (
	WorkStateQueued   WorkState = "queued"
	WorkStateStarting WorkState = "starting"
	WorkStateActive   WorkState = "active"
	WorkStateStopped  WorkState = "stopped"
)

type SandboxFileMount struct {
	FileID    string `json:"fileId"`
	MountPath string `json:"mountPath"`
	HostPath  string `json:"hostPath"`
	Filename  string `json:"filename,omitempty"`
	Mode      uint32 `json:"mode,omitempty"`
}

type SandboxSpec struct {
	SessionID              string `json:"sessionId"`
	GroupID                string `json:"groupId"`
	Generation             int64  `json:"generation"`
	EnvironmentID          string `json:"environmentId"`
	EnvironmentBuildID     string `json:"environmentBuildId"`
	EnvironmentBuildStatus string `json:"environmentBuildStatus,omitempty"`
	// EnvironmentBuildSpec is the software of a ready build; EnvironmentBuildReason says why
	// a failed one failed.
	EnvironmentBuildSpec   *EnvironmentBuildSpec `json:"environmentBuildSpec,omitempty"`
	EnvironmentBuildReason string                `json:"environmentBuildReason,omitempty"`
	NetworkingJSON         RawJSON               `json:"networkingJson,omitempty"`
	Traceparent            string                `json:"traceparent,omitempty"`
	HarnessID              string                `json:"harnessId"`
	HarnessVersion         string                `json:"harnessVersion"`
	// WorkerEntrypoint is the worker of the session's harness build and WorkerArtifactSHA
	// its digest as the session is bound to it. HarnessRefused, when set, is why the
	// worker must not start: the build is no longer installed as it was.
	WorkerEntrypoint  string                `json:"workerEntrypoint"`
	WorkerArtifactSHA string                `json:"workerArtifactSha256"`
	HarnessRefused    string                `json:"harnessRefused,omitempty"`
	FileMounts        []SandboxFileMount    `json:"fileMounts,omitempty"`
	MemoryMounts      []SandboxMemoryMount  `json:"memoryMounts,omitempty"`
	SkillMounts       []SandboxSkillMount   `json:"skillMounts,omitempty"`
	GitRepos          []SandboxGitRepoMount `json:"gitRepos,omitempty"`
	Secrets           []SandboxSecretSpec   `json:"secrets,omitempty"`
	// Env holds the environment's variables and the vaults' plain values, which win over
	// the environment's: ordinary environment variables of the sandbox. A name a vault
	// secret holds is not among them.
	Env map[string]string `json:"env,omitempty"`
	// Setup is the environment's setup script, and Resources what each of its sandboxes is
	// given, as they are saved now. ResourcesRefused, when set, is why the sandbox must not
	// start: the environment asks for more than the installation now gives a sandbox.
	Setup            string                `json:"setup,omitempty"`
	Resources        *EnvironmentResources `json:"resources,omitempty"`
	ResourcesRefused string                `json:"resourcesRefused,omitempty"`
}

// SandboxSecretReader gives the secrets of a running work item as they are now, so that a
// provider that substitutes them on the network path follows a rotation or a revocation.
type SandboxSecretReader interface {
	SandboxSecrets(ctx context.Context, sessionID string, generation int64) ([]SandboxSecretSpec, error)
}

// SandboxGitRepoMount carries a github_repository checkout specification into the sandbox.
// Token must NEVER be logged or persisted in sandboxes table.
type SandboxGitRepoMount struct {
	ResourceID string `json:"resourceId"`
	URL        string `json:"url"`
	MountPath  string `json:"mountPath"`
	Branch     string `json:"branch,omitempty"`
	CommitSHA  string `json:"commitSha,omitempty"`
	Token      string `json:"token,omitempty"`
}

// SandboxSecretSpec carries a resolved Vault environment_variable secret to SandboxProvider.Create.
// Must NEVER be persisted in sandboxes table or emitted into logs/events.
type SandboxSecretSpec struct {
	EnvVar       string   `json:"envVar"`
	Value        string   `json:"value"`
	Allow        []string `json:"allow,omitempty"`
	InjectHeader bool     `json:"injectHeader,omitempty"`
	InjectBody   bool     `json:"injectBody,omitempty"`
	// Bearer: the secret is put only where an HTTPS request to one of its hosts on port 443
	// says "Authorization: Bearer <placeholder>", and those hosts refuse any other
	// Authorization. InjectHeader and InjectBody do not apply.
	Bearer bool `json:"bearer,omitempty"`
}

type SandboxSkillFile struct {
	RelPath    string `json:"relPath"`
	Content    []byte `json:"content"`
	Executable bool   `json:"executable,omitempty"`
}

type SandboxSkillMount struct {
	SkillID   string             `json:"skillId"`
	Slug      string             `json:"slug"`
	MountPath string             `json:"mountPath"`
	Files     []SandboxSkillFile `json:"files,omitempty"`
}

type SandboxMemoryFile struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	SHA256  string `json:"sha256"`
}

// MemorySync is what a sandbox holds of a memory store that a session has mounted read-write.
type MemorySync struct {
	GroupID   string `json:"group_id"`
	SessionID string `json:"session_id"`
	StoreID   string `json:"store_id"`
	// Base is the content, path to SHA-256, that the sandbox and the store last agreed on, as
	// recorded in the sandbox when the store's versions had reached Seq.
	Base map[string]string `json:"base"`
	Seq  int64             `json:"seq"`
	// Files is what the sandbox has now, path to content.
	Files map[string]string `json:"files"`
	// Unread names what is there but cannot be a memory: too large, not text, or a symlink.
	Unread []string `json:"unread,omitempty"`
}

// MemorySyncResult is what a sync leaves for the sandbox to do.
type MemorySyncResult struct {
	// Base is what the two agree on before Changes are carried out, at version Seq.
	Base    map[string]string `json:"base"`
	Seq     int64             `json:"seq"`
	Changes []MemoryChange    `json:"changes,omitempty"`
	// Conflicts counts the files that both sides changed, where the store's version stood, and
	// Skipped the sandbox's files that the store cannot hold.
	Conflicts int `json:"conflicts,omitempty"`
	Skipped   int `json:"skipped,omitempty"`
	// More says that the store has changes left for another sync to bring.
	More bool `json:"more,omitempty"`
}

// MemoryChange is a file to write in the sandbox, or to delete when SHA256 is empty. Was is the
// SHA-256 of the file it replaces, empty for none.
type MemoryChange struct {
	Path    string `json:"path"`
	Was     string `json:"was"`
	SHA256  string `json:"sha256"`
	Content string `json:"content,omitempty"`
}

type SandboxMemoryMount struct {
	MemoryStoreID string              `json:"memoryStoreId"`
	MountPath     string              `json:"mountPath"`
	Access        string              `json:"access"` // "read_write" | "read_only"
	Seq           int64               `json:"seq"`    // the store's last version when Files were read
	Files         []SandboxMemoryFile `json:"files,omitempty"`
}

type WorkItem struct {
	WorkID     string      `json:"id"`
	SessionID  string      `json:"sessionId"`
	Generation int64       `json:"generation"`
	Secret     string      `json:"secret"`
	Spec       SandboxSpec `json:"spec"`
	// PreviousHome is where the session's sandbox last ran ("" on its first sandbox). A
	// dispatcher with another home starts the session with an empty workspace.
	PreviousHome string `json:"previousHome,omitempty"`
}

type WorkInspection struct {
	// Idle means no live thread needs the sandbox and no output is pending.
	Idle       bool   `json:"idle,omitempty"`
	Home       string `json:"home,omitempty"`
	SessionID  string `json:"sessionId"`
	Deleted    bool   `json:"deleted"`
	Archived   bool   `json:"archived"`
	Generation int64  `json:"generation"`
	State      string `json:"state"`
}

type PendingVolumeDelete struct {
	SessionID   string `json:"sessionId"`
	SandboxID   string `json:"sandboxId,omitempty"`
	VolumeRef   string `json:"volumeRef"`
	InstanceRef string `json:"instanceRef,omitempty"`
}

// WorkPollScope is what a dispatcher says about itself when it asks for work: which sessions
// it may take (Mode B/C cloud vs Mode D tenant edge isolation), and which sandboxes it runs.
type WorkPollScope struct {
	GroupID         string `json:"groupId,omitempty"`
	EnvironmentType string `json:"environmentType,omitempty"` // "", "cloud", "self_hosted"
	// Provider names the dispatcher's sandbox provider, for the cluster view and the Console.
	Provider string `json:"provider,omitempty"`
	// Home identifies where this dispatcher keeps session files (one Docker daemon, one
	// directory, one hosted account). A session goes back to the home that has its files
	// for as long as a dispatcher of that home is alive.
	Home string `json:"home,omitempty"`
	// IdleMs is the dispatcher's idle limit for workers using sandbox.ops.
	IdleMs int64 `json:"idleMs,omitempty"`
}

// RebuildWorkspaceLost is the rebuild detail a dispatcher reports when it starts a sandbox
// for a session whose files live in another home.
const RebuildWorkspaceLost = "workspace_lost"

// DispatcherBeater lets a dispatcher with no free slot, which therefore is not polling,
// say that it is still alive.
type DispatcherBeater interface {
	Beat(ctx context.Context, owner string, scope WorkPollScope) error
}

// ScopedWorkQueue is an optional extension of WorkQueue supporting group/environment-type filtering.
type ScopedWorkQueue interface {
	WorkQueue
	PollScoped(ctx context.Context, owner string, blockMs, reclaimOlderThanMs, handoffWaitMs int64, scope WorkPollScope) (*WorkItem, error)
}

// ValidateCreateEdgeDispatcherRequest validates POST /v1/edge_dispatchers payloads.
func ValidateCreateEdgeDispatcherRequest(raw []byte) error {
	if !json.Valid(raw) {
		return err400("request body must be valid JSON")
	}
	var req struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		return err400("invalid edge_dispatcher request body")
	}
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 128 {
		return err400("edge_dispatcher name must be 1..128 characters")
	}
	if len(req.Labels) > 32 {
		return err400("edge_dispatcher labels cannot exceed 32 entries")
	}
	return nil
}

// ErrOwnershipLost marks a fenced lease in both local and remote queues.
var ErrOwnershipLost = errors.New("execution lease lost")

type WorkQueue interface {
	Poll(ctx context.Context, owner string, blockMs, reclaimOlderThanMs, handoffWaitMs int64) (*WorkItem, error)
	Ack(ctx context.Context, workID, owner string) error
	Heartbeat(ctx context.Context, workID, token string, leaseMs int64) (extended bool, state WorkState, err error)
	Stop(ctx context.Context, workID, token string) (bool, error)
	Sweep(ctx context.Context, nowMs int64) ([]string, error)
	Inspect(ctx context.Context, sessionIDs []string) ([]WorkInspection, error)
	PendingDeletes(ctx context.Context, limit int) ([]PendingVolumeDelete, error)
	ConfirmDeleted(ctx context.Context, sessionID string) error
}

// WorkFailer is an optional extension of WorkQueue for work whose sandbox can never be
// created: Fail answers the session's open sandbox tool calls with reason as an error
// and stops the work item, so the turn ends instead of being polled again forever.
type WorkFailer interface {
	Fail(ctx context.Context, workID, token, reason string) error
}

// -----------------------------------------------------------------------------
// Pluggable Control-Plane AuthProvider
// -----------------------------------------------------------------------------

type AuthPrincipal struct {
	GroupID   string `json:"groupId"`
	SubjectID string `json:"subjectId"`
	TokenID   string `json:"tokenId,omitempty"`
	TokenType string `json:"tokenType,omitempty"`
	// Admin is set by the auth provider: the caller administers the installation (its
	// cluster, models and workspaces), not only the workspace in GroupID.
	Admin      bool              `json:"admin,omitempty"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

type AuthProvider interface {
	Name() string // "builtin" | "static-key" | "http" | custom
	Verify(ctx context.Context, credential string, explicitGroupID string) (*AuthPrincipal, *ValidationError)
}

type AgentRef struct {
	ID      string `json:"id"`
	Version *int64 `json:"version,omitempty"`
}

type SkillRef struct {
	SkillID string `json:"skill_id,omitempty"`
	Name    string `json:"name"`
	Version string `json:"version,omitempty"`
}

type SkillRecord struct {
	Name        string `json:"name"`
	Version     string `json:"version"`
	Description string `json:"description"`
	SkillMd     string `json:"skillMd"`
	// MountPath is where the dispatcher mounts this skill's files, "/mnt/session/skills/<slug>".
	MountPath string `json:"mount_path,omitempty"`
}

type AgentConfigs interface {
	GetAgent(ctx context.Context, groupID string, ref AgentRef) (RawJSON, error)
	GetSessionAgent(ctx context.Context, sessionID string) (RawJSON, error)
}

type AgentRegistry interface {
	AgentConfigs
	PutAgent(ctx context.Context, groupID, agentID string, version int64, snapshot RawJSON) error
	BindSessionAgent(ctx context.Context, groupID, sessionID string, ref AgentRef) (RawJSON, error)
}

type SkillRegistry interface {
	PutSkill(ctx context.Context, groupID string, record SkillRecord) error
	GetSkills(ctx context.Context, groupID string, refs []SkillRef) ([]SkillRecord, error)
}

// -----------------------------------------------------------------------------
// Multi-Harness Process Boundaries (Sole Intentional Design Divergence)
// -----------------------------------------------------------------------------

type ModelProtocol string

const (
	ModelProtocolAnthropicMessages ModelProtocol = "anthropic-messages"
	ModelProtocolOpenAICompletions ModelProtocol = "openai-completions"
)

type HarnessRef struct {
	ID      string `json:"id"`
	Version string `json:"version,omitempty"`
}

// HarnessProtocolVersion is the version of the driver protocol this server speaks. A
// driver states the one it speaks in its answer to ping; one that speaks another is not
// run.
const HarnessProtocolVersion = 1

// The capabilities a harness can have: what the platform decides with. Each name carries
// the version of its meaning.
const (
	// CapBypassPermissions: the driver runs enabled tools without asking for approval.
	CapBypassPermissions = "bypass_permissions.v1"
	// CapSubagents: the driver runs the threads of an agent's multiagent block.
	CapSubagents = "subagents.v1"
	// CapMCP: the driver gives the agent the tools of its mcp_toolset entries.
	CapMCP = "mcp.v1"
	// CapCustomTools: the driver offers the agent's custom tools to the model.
	CapCustomTools = "custom_tools.v1"
	// CapSkills: the driver tells the model of the agent's skills.
	CapSkills = "skills.v1"
	// CapResumeByCallID: the driver resumes a turn at the tool call it waited on. Without
	// it the runner settles what a turn left open before driving the next one.
	CapResumeByCallID = "resume_by_call_id.v1"
	// CapSubmitCustomToolResult: the driver takes a user.custom_tool_result through
	// submitCustomToolResult. Without it the server records the result itself.
	CapSubmitCustomToolResult = "submit_custom_tool_result.v1"
	// CapSandboxOps: the driver builds its tools from fine-grained file and process operations
	// and runs them in the session's sandbox over the sandbox_ops.v1 channel. The runner serves
	// runner.sandbox.op and runner.sandbox.cancelOp to its drives, and the worker RPC serves
	// sandbox.ops and sandbox.opResult to its workers. No agent needs it.
	CapSandboxOps = "sandbox_ops.v1"
)

// HarnessCapabilities lists every capability the platform knows.
var HarnessCapabilities = []string{CapBypassPermissions, CapCustomTools, CapMCP, CapResumeByCallID, CapSandboxOps, CapSkills, CapSubagents, CapSubmitCustomToolResult}

// The two sandbox paths every worker is given. They were passed as literals to each worker by
// the dispatcher; a driver that builds its tools from operations reads them from DriveParams.Sandbox.
const (
	SandboxWorkspace = "/workspace"
	SandboxHome      = "/root"
)

// PingParams is what the host sends with ping; PingResult is a driver's answer.
type PingParams struct {
	Protocol int `json:"protocol"`
}

type PingResult struct {
	Protocol     int      `json:"protocol"`
	Capabilities []string `json:"capabilities"`
}

// HarnessBinding is the harness build a session runs with for its whole life. A session
// created before bindings were stored has no digests; its first turn stores them. A build
// without a sandbox worker has no worker digest.
type HarnessBinding struct {
	ID           string
	Version      string
	DriverDigest string
	WorkerSHA256 string
}

// HarnessDeclaration describes one installed harness build: its driver and worker
// artifacts, what it supports, and the tools that are safe to repeat.
type HarnessDeclaration struct {
	ID                              string
	Version                         string
	DriverCommand                   []string
	WorkerArtifactPath              string
	WorkerArtifactSHA256            string
	RuntimeRequirements             []string
	ResultErrorField                string
	SupportedProtocols              []ModelProtocol
	SupportsResumeByCallID          bool
	HarnessHandledCustomToolResults bool
	SupportsThinking                bool
	SupportsPTC                     bool
	IdempotentSandboxTools          map[string]struct{}
	// Protocol is the driver protocol version the build speaks; Capabilities what it
	// declares. DriverDir holds the driver's files, which DriverDigest covers.
	Protocol     int
	Capabilities []string
	DriverDir    string
	DriverDigest string
}

// Binding is the binding of a session to this build.
func (d HarnessDeclaration) Binding() HarnessBinding {
	return HarnessBinding{ID: d.ID, Version: d.Version, DriverDigest: d.DriverDigest, WorkerSHA256: d.WorkerArtifactSHA256}
}

// Has reports whether the build declares a capability.
func (d HarnessDeclaration) Has(capability string) bool {
	return slices.Contains(d.Capabilities, capability)
}

// Missing gives the capabilities of needs the build does not declare.
func (d HarnessDeclaration) Missing(needs []string) []string {
	var out []string
	for _, c := range needs {
		if !d.Has(c) {
			out = append(out, c)
		}
	}
	return out
}

// ValidateHarnessDeclaration enforces structural invariants (including forbidding
// SupportsPTC when SupportsResumeByCallID is false).
func ValidateHarnessDeclaration(decl HarnessDeclaration) error {
	if strings.TrimSpace(decl.ID) == "" || strings.TrimSpace(decl.Version) == "" {
		return errors.New("harness id and version are required")
	}
	if len(decl.DriverCommand) == 0 || strings.TrimSpace(decl.DriverCommand[0]) == "" {
		return errors.New("harness driver command is required")
	}
	if (decl.WorkerArtifactPath != "" || decl.WorkerArtifactSHA256 != "") && len(decl.WorkerArtifactSHA256) != 64 {
		return errors.New("a harness worker artifact needs its 64-char sha256")
	}
	if !decl.SupportsResumeByCallID && decl.SupportsPTC {
		return errors.New("harness cannot enable SupportsPTC when SupportsResumeByCallID is false")
	}
	if len(decl.SupportedProtocols) == 0 {
		return errors.New("harness must declare at least one supported model protocol")
	}
	for _, c := range decl.Capabilities {
		if !slices.Contains(HarnessCapabilities, c) {
			return fmt.Errorf("unknown capability %q (known: %s)", c, strings.Join(HarnessCapabilities, ", "))
		}
	}
	return nil
}

// AgentNeeds gives the capabilities an agent's definition needs a harness to have: a
// multiagent block or tool needs sub-agents, an mcp_toolset MCP, a custom tool custom
// tools, and skills skills. An agent with none of these runs on any harness.
func AgentNeeds(agent RawJSON) []string {
	var a struct {
		Multiagent json.RawMessage `json:"multiagent"`
		Tools      []struct {
			Type string `json:"type"`
		} `json:"tools"`
		Skills []json.RawMessage `json:"skills"`
	}
	if json.Unmarshal(agent, &a) != nil {
		return nil
	}
	var needs []string
	add := func(c string) {
		if !slices.Contains(needs, c) {
			needs = append(needs, c)
		}
	}
	if m := strings.TrimSpace(string(a.Multiagent)); m != "" && m != "null" {
		add(CapSubagents)
	}
	for _, t := range a.Tools {
		switch t.Type {
		case "multiagent_20261001":
			add(CapSubagents)
		case "mcp_toolset":
			add(CapMCP)
		case "custom":
			add(CapCustomTools)
		}
	}
	if len(a.Skills) > 0 {
		add(CapSkills)
	}
	slices.Sort(needs)
	return needs
}

// IsToolIdempotent reports whether a sandbox tool call is idempotent, preferring
// an explicit dispatch flag and falling back to the harness declaration.
func (d HarnessDeclaration) IsToolIdempotent(toolName string, dispatchIdempotent *bool) bool {
	if dispatchIdempotent != nil {
		return *dispatchIdempotent
	}
	_, ok := d.IdempotentSandboxTools[toolName]
	return ok
}

// -----------------------------------------------------------------------------
// Runner <-> Harness Stdio JSON-RPC 2.0 Driver & Answer Helper Contracts
// -----------------------------------------------------------------------------

const (
	JSONRPCCodeOwnershipLost  = -32000
	JSONRPCCodeToolCallClosed = -32009
	JSONRPCInvalidParams      = -32602
	JSONRPCMethodNotFound     = -32601
)

type JSONRPCRequest struct {
	JSONRPC string  `json:"jsonrpc"`
	ID      any     `json:"id,omitempty"`
	Method  string  `json:"method"`
	Params  RawJSON `json:"params,omitempty"`
}

type JSONRPCError struct {
	Code    int     `json:"code"`
	Message string  `json:"message"`
	Data    RawJSON `json:"data,omitempty"`
}

type JSONRPCResponse struct {
	JSONRPC string        `json:"jsonrpc"`
	ID      any           `json:"id"`
	Result  RawJSON       `json:"result,omitempty"`
	Error   *JSONRPCError `json:"error,omitempty"`
}

type OwnershipLostErrorData struct {
	Name string `json:"name"` // "OwnershipLostError"
}

type DriverLLMConfig struct {
	// ModelAlias names the model config.
	ModelAlias    string            `json:"model_alias,omitempty"`
	BaseURL       string            `json:"base_url"`
	APIKey        string            `json:"api_key"`
	Model         string            `json:"model"`
	API           ModelProtocol     `json:"api"`
	ThinkingLevel string            `json:"thinking_level,omitempty"`
	Headers       map[string]string `json:"headers,omitempty"`
	ContextWindow int               `json:"context_window,omitempty"`
	MaxTokens     int               `json:"max_tokens,omitempty"`
	Reasoning     *bool             `json:"reasoning,omitempty"`
	// InputModalities are the model's input modalities (from Info.Modalities.Input), e.g.
	// ["text","image"]; absent when the model info does not state them.
	InputModalities []string `json:"input_modalities,omitempty"`
}

type DriveParams struct {
	ScopeID         string          `json:"scope_id"`
	SessionID       string          `json:"session_id"`
	ThreadID        string          `json:"thread_id"`
	HoldMs          int64           `json:"hold_ms"`
	ResultTimeoutMs int64           `json:"result_timeout_ms"`
	Traceparent     string          `json:"traceparent,omitempty"`
	LLM             DriverLLMConfig `json:"llm"`
	// Sandbox gives a driver that runs its tools in the sandbox the two paths the worker uses.
	// A driver that does not read it is unaffected.
	Sandbox *DriveSandbox `json:"sandbox,omitempty"`
	// ModelFallback says the runner drives the turn again on another model when this one
	// fails, so the driver may end the drive with ModelFailed at the model's first failure
	// instead of retrying it.
	ModelFallback bool `json:"model_fallback,omitempty"`
	// OnFallbackModel says LLM is the agent's fallback model: the turn's model failed.
	OnFallbackModel bool `json:"on_fallback_model,omitempty"`
}

// DriveSandbox carries the workspace and home paths of the session's sandbox to the driver.
type DriveSandbox struct {
	Workspace string `json:"workspace"`
	Home      string `json:"home"`
}

// SandboxOpRequestWire is one operation the driver sends over runner.sandbox.op.
type SandboxOpRequestWire struct {
	ToolUseID string  `json:"tool_use_id"`
	Seq       int     `json:"seq"`
	Kind      string  `json:"kind"`
	Args      RawJSON `json:"args"`
}

// SandboxOpReply is what runner.sandbox.op returns. state is one of done, pending, closed or
// no_sandbox. On done, exactly one of result or error is set.
type SandboxOpReply struct {
	State  string          `json:"state"`
	Result RawJSON         `json:"result,omitempty"`
	Error  *SandboxOpError `json:"error,omitempty"`
}

// SandboxOpError is a node-style error code and message from an operation.
type SandboxOpError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type DriveResult struct {
	Closed         bool   `json:"closed"`
	Yielded        bool   `json:"yielded"`
	WaitingSandbox bool   `json:"waitingSandbox"`
	Lost           bool   `json:"lost,omitempty"`
	WakeAt         *int64 `json:"wakeAt"`
	RetryAfterMs   *int64 `json:"retryAfterMs,omitempty"`
	Error          string `json:"error,omitempty"`
	// Stop ends the turn with Error at once instead of driving it again: the driver knows
	// another try would fail the same way.
	Stop bool `json:"stop,omitempty"`
	// ModelFailed says the drive ended with Error because its model failed: its endpoint
	// was down or timed out, or refused the request for a rate limit, a quota, the
	// credentials, or a model it does not have.
	ModelFailed bool `json:"model_failed,omitempty"`
}

const EventModelSwitched = "session.model_switched"

type CancelParams struct {
	ScopeID string `json:"scope_id"`
	Reason  string `json:"reason"`
}

type RingParams struct {
	ScopeID string `json:"scope_id,omitempty"`
	Ring    Ring   `json:"ring"`
}

type SubmitCustomToolResultParams struct {
	ScopeID   string  `json:"scope_id,omitempty"`
	SessionID string  `json:"session_id"`
	ThreadID  string  `json:"thread_id"`
	Input     RawJSON `json:"input"`
}

type SubmitCustomToolResultOutcome struct {
	Delivery string `json:"delivery"` // "tool_result" | "message" | "dropped"; stripped from HTTP JSON
}

// SANDBOX_METHODS enumerates the fixed HTTP JSON-RPC 2.0 surface between an
// in-sandbox Worker process and the Go Worker RPC listener.
var SANDBOX_METHODS = []string{
	"sandbox.read",
	"sandbox.submitResult",
	"work.heartbeat",
	"work.stop",
	"resources.resolve",
	"resources.read",
}

// -----------------------------------------------------------------------------
// SandboxProvider Interface
// -----------------------------------------------------------------------------

type MountPatchKind string

const (
	PatchMkdir    MountPatchKind = "mkdir"
	PatchSymlink  MountPatchKind = "symlink"
	PatchText     MountPatchKind = "text"
	PatchCopyFile MountPatchKind = "copy_file"
)

type RootfsPatch struct {
	Kind     MountPatchKind `json:"kind"`
	Path     string         `json:"path,omitempty"`
	Src      string         `json:"src,omitempty"`
	Target   string         `json:"target,omitempty"`
	Link     string         `json:"link,omitempty"`
	Content  string         `json:"content,omitempty"`
	RawBytes []byte         `json:"raw_bytes,omitempty"`
	Mode     uint32         `json:"mode,omitempty"`
	Replace  bool           `json:"replace,omitempty"`
	// NewOnly leaves a resumed sandbox what it has.
	NewOnly bool `json:"newOnly,omitempty"`
}

type SandboxCreateOptions struct {
	SandboxName       string              `json:"sandboxName"`
	SessionID         string              `json:"sessionId"`
	Generation        int64               `json:"generation"`
	Attempt           int                 `json:"attempt"`
	ImageRef          string              `json:"imageRef"`
	VolumeName        string              `json:"volumeName"`
	MemoryMiB         uint32              `json:"memoryMiB"`
	CPUs              uint8               `json:"cpus"`
	NetworkingJSON    RawJSON             `json:"networkingJson,omitempty"`
	WorkerPort        int                 `json:"workerPort"`
	OutboundProxyAddr string              `json:"outboundProxyAddr,omitempty"`
	Patches           []RootfsPatch       `json:"patches,omitempty"`
	Secrets           []SandboxSecretSpec `json:"secrets,omitempty"`
	Labels            map[string]string   `json:"labels,omitempty"`
}

type SandboxInstance struct {
	InstanceRef string `json:"instanceRef"`
	VolumeRef   string `json:"volumeRef"`
	State       string `json:"state"`
	// StartKind is how this start reached a usable sandbox, for the turn's timing: a new
	// sandbox was created, or a running or paused one was reused. The provider sets it; it
	// is engine-neutral. Empty is read as SandboxStartNew.
	StartKind string `json:"startKind,omitempty"`
	// WorkspaceRestored marks a cold start from an archive, without the old processes.
	WorkspaceRestored bool `json:"workspaceRestored,omitempty"`
}

// How a sandbox start reached a usable sandbox, reported on SandboxInstance.StartKind and
// recorded on the ma.sandbox.create span so a turn's first start, reuse and retries are
// told apart. A provider that never reuses a sandbox reports SandboxStartNew.
const (
	SandboxStartNew            = "new"
	SandboxStartResumedRunning = "resumed_running"
	SandboxStartResumedPaused  = "resumed_paused"
)

type ExecStreamSpec struct {
	Cmd  string            `json:"cmd"`
	Args []string          `json:"args,omitempty"`
	Cwd  string            `json:"cwd,omitempty"`
	Env  map[string]string `json:"env,omitempty"`
	// User runs the command as this user in place of the one the sandbox runs as. An
	// environment's software is installed as root, as a Dockerfile RUN would.
	User      string `json:"user,omitempty"`
	StdinData []byte `json:"-"` // never logged; delivered exclusively via stdin pipe and closed
}

type ExecHandle interface {
	Wait(ctx context.Context) (int, error)
	Kill(ctx context.Context) error
	Close() error
}

type SandboxProvider interface {
	Create(ctx context.Context, opts SandboxCreateOptions) (*SandboxInstance, error)
	ExecStream(ctx context.Context, instanceRef string, spec ExecStreamSpec, stdout, stderr io.Writer) (ExecHandle, error)
	Stop(ctx context.Context, instanceRef string) error
	Remove(ctx context.Context, instanceRef string) error
	RemoveVolume(ctx context.Context, volumeRef string) error
	Inspect(ctx context.Context, instanceRef string) (*SandboxInstance, error)
}

// Webhook constants and contract validators.
const (
	WebhookStatusEnabled  = "enabled"
	WebhookStatusDisabled = "disabled"

	OutboxTopicCMAWebhook  = "cma.webhook"
	OutboxTopicUsageReport = "usage.report"

	HeaderWebhookID        = "webhook-id"
	HeaderWebhookTimestamp = "webhook-timestamp"
	HeaderWebhookSignature = "webhook-signature"
)

// SupportedWebhookEventTypes lists all control-plane outbound CMA webhook event types.
var SupportedWebhookEventTypes = []string{
	"session.status_run_started",
	"session.status_idled",
	"session.budget_reached",
	"agent.created",
	"agent.updated",
	"agent.archived",
	"environment.created",
	"environment.updated",
	"environment.archived",
	"environment_build.ready",
	"environment_build.error",
	"skill.created",
	"skill.updated",
	"skill.archived",
	"skill.deleted",
	"file.created",
	"file.deleted",
	"vault.created",
	"vault.updated",
	"vault.archived",
	"vault.deleted",
	"memory_store.created",
	"memory_store.updated",
	"memory_store.archived",
	"memory_store.deleted",
}

// IsSupportedWebhookEventType checks whether eventType is a known outbound webhook event type.
func IsSupportedWebhookEventType(eventType string) bool {
	return slices.Contains(SupportedWebhookEventTypes, eventType)
}

// ValidateWebhookURL validates a webhook target URL syntactically (SSRF IP blocking occurs at delivery time).
func ValidateWebhookURL(rawURL string) (string, error) {
	uStr := strings.TrimSpace(rawURL)
	if uStr == "" || len(uStr) > 1024 {
		return "", err400("webhook url must be non-empty and <= 1024 characters")
	}
	if strings.ContainsAny(uStr, " \t\r\n\x00") {
		return "", err400("webhook url contains invalid whitespace or control characters")
	}
	u, err := url.Parse(uStr)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || strings.TrimSpace(u.Host) == "" {
		return "", err400("webhook url must be a valid http or https URL")
	}
	return uStr, nil
}

// ValidateWebhookEventTypes validates subscribed event_types arrays (empty means all supported events).
func ValidateWebhookEventTypes(types []string) error {
	if len(types) > len(SupportedWebhookEventTypes) {
		return err400("event_types exceeds maximum supported event count")
	}
	seen := make(map[string]struct{}, len(types))
	for i, et := range types {
		if !IsSupportedWebhookEventType(et) {
			return err400(fmt.Sprintf("event_types[%d] %q is not supported", i, et))
		}
		if _, dup := seen[et]; dup {
			return err400(fmt.Sprintf("duplicate event_type %q", et))
		}
		seen[et] = struct{}{}
	}
	return nil
}

// CreateWebhookEndpointCheck validates POST /webhook_endpoints payloads.
type CreateWebhookEndpointCheck struct {
	URL         string   `json:"url"`
	Description string   `json:"description"`
	EventTypes  []string `json:"event_types"`
	Status      string   `json:"status"`
}

// ValidateCreateWebhookEndpointRequest validates POST /webhook_endpoints payloads.
func ValidateCreateWebhookEndpointRequest(raw []byte) (*CreateWebhookEndpointCheck, error) {
	if !json.Valid(raw) {
		return nil, err400("request body must be valid JSON")
	}
	var req CreateWebhookEndpointCheck
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err400("invalid webhook endpoint request body")
	}
	cleanedURL, err := ValidateWebhookURL(req.URL)
	if err != nil {
		return nil, err
	}
	req.URL = cleanedURL
	if len(req.Description) > 512 {
		return nil, err400("description must be <= 512 characters")
	}
	if err := ValidateWebhookEventTypes(req.EventTypes); err != nil {
		return nil, err
	}
	if req.Status != "" && req.Status != WebhookStatusEnabled && req.Status != WebhookStatusDisabled {
		return nil, err400(fmt.Sprintf("status %q must be 'enabled' or 'disabled'", req.Status))
	}
	return &req, nil
}

// UpdateWebhookEndpointCheck validates PATCH /webhook_endpoints/{id} payloads.
type UpdateWebhookEndpointCheck struct {
	URL         *string  `json:"url"`
	Description *string  `json:"description"`
	EventTypes  []string `json:"event_types"`
	HasEvents   bool     `json:"-"`
	Status      *string  `json:"status"`
}

// ValidateUpdateWebhookEndpointRequest validates PATCH /webhook_endpoints/{id} payloads.
func ValidateUpdateWebhookEndpointRequest(raw []byte) (*UpdateWebhookEndpointCheck, error) {
	if !json.Valid(raw) {
		return nil, err400("request body must be valid JSON")
	}
	var rawMap map[string]json.RawMessage
	if err := json.Unmarshal(raw, &rawMap); err != nil || rawMap == nil {
		return nil, err400("invalid webhook endpoint update body")
	}
	var req UpdateWebhookEndpointCheck
	if err := json.Unmarshal(raw, &req); err != nil {
		return nil, err400("invalid webhook endpoint update body")
	}
	if req.URL != nil {
		cleaned, err := ValidateWebhookURL(*req.URL)
		if err != nil {
			return nil, err
		}
		req.URL = &cleaned
	}
	if req.Description != nil && len(*req.Description) > 512 {
		return nil, err400("description must be <= 512 characters")
	}
	if _, ok := rawMap["event_types"]; ok {
		req.HasEvents = true
		if err := ValidateWebhookEventTypes(req.EventTypes); err != nil {
			return nil, err
		}
	}
	if req.Status != nil && *req.Status != WebhookStatusEnabled && *req.Status != WebhookStatusDisabled {
		return nil, err400(fmt.Sprintf("status %q must be 'enabled' or 'disabled'", *req.Status))
	}
	return &req, nil
}

// HostMatchesAllowList checks if host matches any pattern ("*", exact host, or "*.suffix").
func HostMatchesAllowList(host string, patterns []string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return false
	}
	for _, raw := range patterns {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p == "" {
			continue
		}
		if p == "*" || p == h {
			return true
		}
		if strings.HasPrefix(p, "*.") && len(p) > 2 {
			suffix := p[1:] // ".example.com"
			if strings.HasSuffix(h, suffix) && len(h) > len(suffix) {
				return true
			}
		}
	}
	return false
}
