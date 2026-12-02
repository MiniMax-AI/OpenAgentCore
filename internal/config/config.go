package config

import (
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

// Config models OpenAgentCore's unified ma.yaml extension & policy declaration.
type Config struct {
	Auth        AuthConfig        `json:"auth,omitempty"`
	Limits      LimitsConfig      `json:"limits,omitempty"`
	Guards      []GuardConfig     `json:"guards,omitempty"`
	Safety      SafetyConfig      `json:"safety,omitempty"`
	Usage       UsageConfig       `json:"usage,omitempty"`
	Automations AutomationsConfig `json:"automations,omitempty"`
	Webhooks    WebhooksConfig    `json:"webhooks,omitempty"`
	Vaults      VaultsConfig      `json:"vaults,omitempty"`
	Telemetry   TelemetryConfig   `json:"telemetry,omitempty"`
}

type AuthConfig struct {
	Use  string         `json:"use,omitempty"`
	With map[string]any `json:"with,omitempty"`
}

type LimitsConfig struct {
	QPS                float64 `json:"qps,omitempty"`
	MaxRunningSessions int     `json:"max_running_sessions,omitempty"`
	MaxSSE             int     `json:"max_sse,omitempty"`
	MaxStorageBytes    int64   `json:"max_storage_bytes,omitempty"`
}

type GuardConfig struct {
	Use      string         `json:"use,omitempty"`
	Name     string         `json:"name,omitempty"`
	On       []string       `json:"on,omitempty"`
	CacheTTL string         `json:"cache_ttl,omitempty"`
	FailMode string         `json:"fail_mode,omitempty"`
	With     map[string]any `json:"with,omitempty"`
}

type SafetyConfig struct {
	Provider string         `json:"provider,omitempty"`
	FailMode string         `json:"fail_mode,omitempty"`
	With     map[string]any `json:"with,omitempty"`
}

type UsageConfig struct {
	Exporters []UsageExporterConfig `json:"exporters,omitempty"`
}

type UsageExporterConfig struct {
	Use  string         `json:"use,omitempty"`
	With map[string]any `json:"with,omitempty"`
}

type AutomationsConfig struct {
	Enabled            *bool `json:"enabled,omitempty"`
	MinIntervalSeconds int   `json:"min_interval_seconds,omitempty"`
	MaxPerGroup        int   `json:"max_per_group,omitempty"`
}

type WebhooksConfig struct {
	AllowPrivateIPs bool `json:"allow_private_ips,omitempty"`
}

type VaultsConfig struct {
	OAuthRedirectAllowlist      []string `json:"oauth_redirect_allowlist,omitempty"`
	OAuthAllowPrivateIPs        bool     `json:"oauth_allow_private_ips,omitempty"`
	OAuthRefreshIntervalSeconds int      `json:"oauth_refresh_interval_seconds,omitempty"`
}

type TelemetryConfig struct {
	ServiceName        string   `json:"service_name,omitempty"`
	MetricsExporter    string   `json:"metrics_exporter,omitempty"`
	OTLPTracesEndpoint string   `json:"otlp_traces_endpoint,omitempty"`
	TraceSampleRatio   *float64 `json:"trace_sample_ratio,omitempty"`
	TraceUIURL         string   `json:"trace_ui_url,omitempty"`
}

// Parse parses and validates a ma.yaml configuration payload.
func Parse(raw []byte) (*Config, error) {
	var cfg Config
	if err := unmarshalYAMLStrict(raw, &cfg); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// LoadFile reads, parses, and validates a ma.yaml file from disk.
func LoadFile(path string) (*Config, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("stat config %s: %w", path, err)
	}
	if st.Size() > maxYAMLBytes {
		return nil, fmt.Errorf("read config %s: file size %d exceeds %d bytes", path, st.Size(), maxYAMLBytes)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	cfg, err := Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	return cfg, nil
}

// WithString extracts an optional trimmed string value from a `with` map.
func WithString(m map[string]any, key string) string {
	if len(m) == 0 {
		return ""
	}
	v, ok := m[key]
	if !ok || v == nil {
		return ""
	}
	return strings.TrimSpace(fmt.Sprint(v))
}

func validateEndpointURL(raw string, allowUnix bool) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return err
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Host == "" {
			return fmt.Errorf("missing host in %q", raw)
		}
		return nil
	case "unix":
		if !allowUnix {
			return fmt.Errorf("unix:// scheme is not supported for %q", raw)
		}
		if u.Path == "" && u.Host == "" {
			return fmt.Errorf("missing unix socket path in %q", raw)
		}
		return nil
	default:
		return fmt.Errorf("unsupported URL scheme %q in %q", u.Scheme, raw)
	}
}

func (c *Config) Validate() error {
	authUse := strings.ToLower(strings.TrimSpace(c.Auth.Use))
	switch authUse {
	case "", "builtin":
	case "static-key":
		usable := 0
		if WithString(c.Auth.With, "key") != "" {
			usable++
		}
		if keysMap, ok := c.Auth.With["keys"].(map[string]any); ok {
			for k := range keysMap {
				if strings.TrimSpace(k) == "" {
					return fmt.Errorf("auth.with.keys cannot contain blank key names")
				}
				usable++
			}
		} else if _, hasKeys := c.Auth.With["keys"]; hasKeys && c.Auth.With["keys"] != nil {
			return fmt.Errorf("auth.with.keys must be a mapping")
		}
		if usable == 0 {
			return fmt.Errorf("auth.use=static-key requires non-empty with.key or with.keys")
		}
	case "http":
		u := WithString(c.Auth.With, "url")
		if u == "" {
			return fmt.Errorf("auth.use=http requires with.url")
		}
		if err := validateEndpointURL(u, false); err != nil {
			return fmt.Errorf("auth.with.url invalid: %w", err)
		}
		if to := WithString(c.Auth.With, "timeout"); to != "" {
			d, err := time.ParseDuration(to)
			if err != nil || d <= 0 {
				return fmt.Errorf("auth.with.timeout %q must be a positive duration", to)
			}
		}
	default:
		return fmt.Errorf("unsupported auth.use %q (want builtin|static-key|http)", c.Auth.Use)
	}

	if c.Limits.QPS < 0 || c.Limits.MaxRunningSessions < 0 || c.Limits.MaxSSE < 0 || c.Limits.MaxStorageBytes < 0 {
		return fmt.Errorf("limits values must be non-negative")
	}

	for i, g := range c.Guards {
		use := strings.ToLower(strings.TrimSpace(g.Use))
		if use != "http" {
			return fmt.Errorf("guards[%d].use %q unsupported (want http)", i, g.Use)
		}
		u := WithString(g.With, "url")
		if u == "" {
			return fmt.Errorf("guards[%d].with.url is required", i)
		}
		if err := validateEndpointURL(u, true); err != nil {
			return fmt.Errorf("guards[%d].with.url invalid: %w", i, err)
		}
		for _, act := range g.On {
			switch act {
			case "session.create", "session.send_input":
			default:
				return fmt.Errorf("guards[%d].on contains unsupported action %q (want session.create|session.send_input)", i, act)
			}
		}
		if g.CacheTTL != "" {
			d, err := time.ParseDuration(g.CacheTTL)
			if err != nil || d < 0 {
				return fmt.Errorf("guards[%d].cache_ttl %q must be a non-negative duration", i, g.CacheTTL)
			}
		}
		if to := WithString(g.With, "timeout"); to != "" {
			d, err := time.ParseDuration(to)
			if err != nil || d <= 0 {
				return fmt.Errorf("guards[%d].with.timeout %q must be a positive duration", i, to)
			}
		}
		fm := strings.ToLower(strings.TrimSpace(g.FailMode))
		if fm != "" && fm != "open" && fm != "closed" {
			return fmt.Errorf("guards[%d].fail_mode %q unsupported (want open|closed)", i, g.FailMode)
		}
	}

	sp := strings.ToLower(strings.TrimSpace(c.Safety.Provider))
	switch sp {
	case "", "noop":
	case "http":
		u := WithString(c.Safety.With, "url")
		if u == "" {
			return fmt.Errorf("safety.provider=http requires safety.with.url")
		}
		if err := validateEndpointURL(u, true); err != nil {
			return fmt.Errorf("safety.with.url invalid: %w", err)
		}
		if to := WithString(c.Safety.With, "timeout"); to != "" {
			d, err := time.ParseDuration(to)
			if err != nil || d <= 0 {
				return fmt.Errorf("safety.with.timeout %q must be a positive duration", to)
			}
		}
	default:
		return fmt.Errorf("unsupported safety.provider %q (want noop|http)", c.Safety.Provider)
	}
	sfm := strings.ToLower(strings.TrimSpace(c.Safety.FailMode))
	if sfm != "" && sfm != "open" && sfm != "closed" {
		return fmt.Errorf("unsupported safety.fail_mode %q (want open|closed)", c.Safety.FailMode)
	}

	if len(c.Usage.Exporters) > 1 {
		return fmt.Errorf("usage.exporters currently supports at most 1 exporter (got %d)", len(c.Usage.Exporters))
	}
	for i, ex := range c.Usage.Exporters {
		use := strings.ToLower(strings.TrimSpace(ex.Use))
		if use != "http" {
			return fmt.Errorf("usage.exporters[%d].use %q unsupported (want http)", i, ex.Use)
		}
		u := WithString(ex.With, "url")
		if u == "" {
			return fmt.Errorf("usage.exporters[%d].with.url is required", i)
		}
		if err := validateEndpointURL(u, false); err != nil {
			return fmt.Errorf("usage.exporters[%d].with.url invalid: %w", i, err)
		}
	}

	if c.Automations.MinIntervalSeconds < 0 || c.Automations.MaxPerGroup < 0 {
		return fmt.Errorf("automations min_interval_seconds and max_per_group must be non-negative")
	}

	me := strings.ToLower(strings.TrimSpace(c.Telemetry.MetricsExporter))
	switch me {
	case "", "none", "prometheus":
	default:
		return fmt.Errorf("unsupported telemetry.metrics_exporter %q (want none|prometheus)", c.Telemetry.MetricsExporter)
	}
	if ep := strings.TrimSpace(c.Telemetry.OTLPTracesEndpoint); ep != "" {
		if err := validateEndpointURL(ep, false); err != nil {
			return fmt.Errorf("telemetry.otlp_traces_endpoint invalid: %w", err)
		}
	}
	if c.Telemetry.TraceSampleRatio != nil {
		if *c.Telemetry.TraceSampleRatio < 0 || *c.Telemetry.TraceSampleRatio > 1 {
			return fmt.Errorf("telemetry.trace_sample_ratio must be in [0, 1]")
		}
	}
	for _, u := range c.Vaults.OAuthRedirectAllowlist {
		if err := validateEndpointURL(u, false); err != nil {
			return fmt.Errorf("vaults.oauth_redirect_allowlist invalid %q: %w", u, err)
		}
	}
	if c.Vaults.OAuthRefreshIntervalSeconds < 0 {
		return fmt.Errorf("vaults.oauth_refresh_interval_seconds must be non-negative")
	}
	return nil
}
