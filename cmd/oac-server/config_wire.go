package main

import (
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/automation"
	"github.com/MiniMax-AI/OpenAgentCore/internal/config"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/policy"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
	"github.com/MiniMax-AI/OpenAgentCore/internal/webhooks"
)

func applyTelemetryConfig(cfg *config.Config, tc telemetry.Config) telemetry.Config {
	if cfg == nil {
		return tc
	}
	if strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME")) == "" {
		if svc := strings.TrimSpace(cfg.Telemetry.ServiceName); svc != "" {
			tc.ServiceName = svc
		}
	}
	if strings.TrimSpace(os.Getenv("OTEL_METRICS_EXPORTER")) == "" {
		if exp := strings.TrimSpace(cfg.Telemetry.MetricsExporter); exp != "" {
			tc.MetricsEnabled = strings.EqualFold(exp, "prometheus")
		}
	}
	if strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")) == "" &&
		strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT")) == "" {
		if ep := strings.TrimSpace(cfg.Telemetry.OTLPTracesEndpoint); ep != "" {
			tc.OTLPEndpoint = ep
		}
	}
	if strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER_ARG")) == "" && cfg.Telemetry.TraceSampleRatio != nil {
		tc.TraceSampleRatio = *cfg.Telemetry.TraceSampleRatio
	}
	return tc
}

// buildAuthProvider returns the active AuthProvider plus the BuiltinAuthProvider to expose
// on ControlPlane (/v1/console/signup, /auth/login). When auth.use is non-builtin ("static-key" or "http"),
// cpBuiltin is nil so builtin console signup/login routes remain disabled.
func buildAuthProvider(cfg *config.Config, builtin *store.BuiltinAuthProvider) (contracts.AuthProvider, *store.BuiltinAuthProvider, error) {
	if cfg == nil {
		return builtin, builtin, nil
	}
	switch strings.ToLower(strings.TrimSpace(cfg.Auth.Use)) {
	case "", "builtin":
		return builtin, builtin, nil
	case "static-key":
		keys := make(map[string]contracts.AuthPrincipal)
		if single := config.WithString(cfg.Auth.With, "key"); single != "" {
			gid := config.WithString(cfg.Auth.With, "group_id")
			if gid == "" {
				gid = "default"
			}
			sid := config.WithString(cfg.Auth.With, "subject_id")
			if sid == "" {
				sid = "static-key"
			}
			keys[single] = contracts.AuthPrincipal{
				GroupID:   gid,
				SubjectID: sid,
				TokenType: "static-key",
			}
		}
		if rawKeys, ok := cfg.Auth.With["keys"].(map[string]any); ok {
			for k, v := range rawKeys {
				key := strings.TrimSpace(k)
				if key == "" {
					return nil, nil, fmt.Errorf("auth.with.keys cannot contain blank key")
				}
				gid := "default"
				sid := "static-key"
				switch m := v.(type) {
				case map[string]any:
					if g := config.WithString(m, "group_id"); g != "" {
						gid = g
					}
					if s := config.WithString(m, "subject_id"); s != "" {
						sid = s
					}
				case string:
					if strings.TrimSpace(m) != "" {
						gid = strings.TrimSpace(m)
					}
				}
				keys[key] = contracts.AuthPrincipal{
					GroupID:   gid,
					SubjectID: sid,
					TokenType: "static-key",
				}
			}
		}
		if len(keys) == 0 {
			return nil, nil, fmt.Errorf("auth.use=static-key produced zero usable keys")
		}
		return store.NewStaticKeyAuthProvider(keys), nil, nil
	case "http":
		endpoint := config.WithString(cfg.Auth.With, "url")
		to := 3 * time.Second
		if ts := config.WithString(cfg.Auth.With, "timeout"); ts != "" {
			if d, err := time.ParseDuration(ts); err == nil && d > 0 {
				to = d
			}
		}
		return store.NewHTTPAuthProvider(endpoint, &http.Client{Timeout: to}, 1024, nil), nil, nil
	default:
		return nil, nil, fmt.Errorf("unsupported auth.use %q", cfg.Auth.Use)
	}
}

func buildSafetyReviewer(cfg *config.Config) (policy.SafetyReviewer, error) {
	safetyURL := strings.TrimSpace(os.Getenv("OAC_SAFETY_REVIEWER_URL"))
	to := 3 * time.Second
	sfMode := policy.FailModeOpen

	if safetyURL == "" {
		if cfg == nil || !strings.EqualFold(strings.TrimSpace(cfg.Safety.Provider), "http") {
			return nil, nil
		}
		safetyURL = config.WithString(cfg.Safety.With, "url")
		if safetyURL == "" {
			return nil, nil
		}
		if strings.EqualFold(strings.TrimSpace(cfg.Safety.FailMode), "closed") {
			sfMode = policy.FailModeClosed
		}
		if ts := config.WithString(cfg.Safety.With, "timeout"); ts != "" {
			if d, err := time.ParseDuration(ts); err == nil && d > 0 {
				to = d
			}
		}
	}

	if envMode, ok := os.LookupEnv("OAC_SAFETY_REVIEWER_FAIL_MODE"); ok && strings.TrimSpace(envMode) != "" {
		switch strings.ToLower(strings.TrimSpace(envMode)) {
		case "open":
			sfMode = policy.FailModeOpen
		case "closed":
			sfMode = policy.FailModeClosed
		default:
			return nil, fmt.Errorf("invalid OAC_SAFETY_REVIEWER_FAIL_MODE %q (want open|closed)", envMode)
		}
	}
	return policy.NewHTTPSafetyReviewer(safetyURL, to, sfMode), nil
}

func buildGuardEntries(cfg *config.Config) []policy.GuardEntry {
	if guardURL := strings.TrimSpace(os.Getenv("OAC_GUARD_HTTP_URL")); guardURL != "" {
		return []policy.GuardEntry{{
			Name:     "http_guard",
			On:       []string{policy.ActionSessionCreate, policy.ActionSessionSendInput},
			CacheTTL: 15 * time.Second,
			FailMode: policy.FailModeClosed,
			Guard:    policy.NewHTTPGuard(guardURL, 3*time.Second),
		}}
	}
	if cfg == nil {
		return nil
	}
	var out []policy.GuardEntry
	for i, g := range cfg.Guards {
		if !strings.EqualFold(strings.TrimSpace(g.Use), "http") {
			continue
		}
		u := config.WithString(g.With, "url")
		if u == "" {
			continue
		}
		name := strings.TrimSpace(g.Name)
		if name == "" {
			name = fmt.Sprintf("guard_%d", i)
		}
		on := append([]string(nil), g.On...)
		if len(on) == 0 {
			on = []string{policy.ActionSessionCreate, policy.ActionSessionSendInput}
		}
		cacheTTL := 15 * time.Second
		if strings.TrimSpace(g.CacheTTL) != "" {
			if d, err := time.ParseDuration(strings.TrimSpace(g.CacheTTL)); err == nil && d >= 0 {
				cacheTTL = d
			}
		}
		failMode := policy.FailModeClosed
		if strings.EqualFold(strings.TrimSpace(g.FailMode), "open") {
			failMode = policy.FailModeOpen
		}
		to := 3 * time.Second
		if ts := config.WithString(g.With, "timeout"); ts != "" {
			if d, err := time.ParseDuration(ts); err == nil && d > 0 {
				to = d
			}
		}
		out = append(out, policy.GuardEntry{
			Name:     name,
			On:       on,
			CacheTTL: cacheTTL,
			FailMode: failMode,
			Guard:    policy.NewHTTPGuard(u, to),
		})
	}
	return out
}

func resolveLimitsConfig(cfg *config.Config) (qps float64, maxRun, maxSSE int, maxBytes int64, err error) {
	if cfg != nil {
		qps = cfg.Limits.QPS
		maxRun = cfg.Limits.MaxRunningSessions
		maxSSE = cfg.Limits.MaxSSE
		maxBytes = cfg.Limits.MaxStorageBytes
	}
	if raw, ok := os.LookupEnv("OAC_LIMIT_QPS"); ok && strings.TrimSpace(raw) != "" {
		v, pErr := strconv.ParseFloat(strings.TrimSpace(raw), 64)
		if pErr != nil || v < 0 {
			return 0, 0, 0, 0, fmt.Errorf("invalid OAC_LIMIT_QPS %q", raw)
		}
		qps = v
	}
	if raw, ok := os.LookupEnv("OAC_LIMIT_MAX_RUNNING_SESSIONS"); ok && strings.TrimSpace(raw) != "" {
		v, pErr := strconv.Atoi(strings.TrimSpace(raw))
		if pErr != nil || v < 0 {
			return 0, 0, 0, 0, fmt.Errorf("invalid OAC_LIMIT_MAX_RUNNING_SESSIONS %q", raw)
		}
		maxRun = v
	}
	if raw, ok := os.LookupEnv("OAC_LIMIT_MAX_SSE"); ok && strings.TrimSpace(raw) != "" {
		v, pErr := strconv.Atoi(strings.TrimSpace(raw))
		if pErr != nil || v < 0 {
			return 0, 0, 0, 0, fmt.Errorf("invalid OAC_LIMIT_MAX_SSE %q", raw)
		}
		maxSSE = v
	}
	if raw, ok := os.LookupEnv("OAC_LIMIT_MAX_STORAGE_BYTES"); ok && strings.TrimSpace(raw) != "" {
		v, pErr := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
		if pErr != nil || v < 0 {
			return 0, 0, 0, 0, fmt.Errorf("invalid OAC_LIMIT_MAX_STORAGE_BYTES %q", raw)
		}
		maxBytes = v
	}
	return qps, maxRun, maxSSE, maxBytes, nil
}

func resolveWebhooksConfig(cfg *config.Config, tel *telemetry.Telemetry) (webhooks.Config, error) {
	wc := webhooks.Config{
		Telemetry: tel,
	}
	if cfg != nil {
		wc.AllowPrivateIPs = cfg.Webhooks.AllowPrivateIPs
	}
	if raw, ok := os.LookupEnv("OAC_WEBHOOK_ALLOW_PRIVATE_IPS"); ok && strings.TrimSpace(raw) != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return webhooks.Config{}, fmt.Errorf("invalid OAC_WEBHOOK_ALLOW_PRIVATE_IPS %q: %w", raw, err)
		}
		wc.AllowPrivateIPs = b
	}
	if raw, ok := os.LookupEnv("OAC_USAGE_EXPORTER_URL"); ok && strings.TrimSpace(raw) != "" {
		wc.UsageExporterURL = strings.TrimSpace(raw)
	} else if cfg != nil && len(cfg.Usage.Exporters) > 0 {
		wc.UsageExporterURL = config.WithString(cfg.Usage.Exporters[0].With, "url")
		if hdrs, ok := cfg.Usage.Exporters[0].With["headers"].(map[string]any); ok && len(hdrs) > 0 {
			m := make(map[string]string, len(hdrs))
			for k, v := range hdrs {
				if ks := strings.TrimSpace(k); ks != "" && v != nil {
					m[ks] = strings.TrimSpace(fmt.Sprint(v))
				}
			}
			if len(m) > 0 {
				wc.UsageExporterHeaders = m
			}
		}
	}
	return wc, nil
}

func resolveAutomationsConfig(cfg *config.Config, allowPrivateIPs bool) (enabled bool, aCfg automation.Config) {
	enabled = true
	aCfg = automation.Config{
		MinIntervalSeconds: automation.DefaultMinIntervalSeconds,
		MaxPerGroup:        automation.DefaultMaxPerGroup,
		MaxLatenessSeconds: automation.DefaultMaxLatenessSeconds,
		AllowPrivateIPs:    allowPrivateIPs,
	}
	if cfg == nil {
		return enabled, aCfg
	}
	if cfg.Automations.Enabled != nil {
		enabled = *cfg.Automations.Enabled
	}
	if cfg.Automations.MinIntervalSeconds > 0 {
		aCfg.MinIntervalSeconds = cfg.Automations.MinIntervalSeconds
	}
	if cfg.Automations.MaxPerGroup > 0 {
		aCfg.MaxPerGroup = cfg.Automations.MaxPerGroup
	}
	return enabled, aCfg
}

func resolveVaultOAuthConfig(cfg *config.Config) (store.OAuthConfig, error) {
	out := store.OAuthConfig{}
	if cfg != nil {
		out.AllowPrivateIPs = cfg.Vaults.OAuthAllowPrivateIPs
		out.RedirectAllowlist = append([]string(nil), cfg.Vaults.OAuthRedirectAllowlist...)
		if cfg.Vaults.OAuthRefreshIntervalSeconds > 0 {
			out.RefreshInterval = time.Duration(cfg.Vaults.OAuthRefreshIntervalSeconds) * time.Second
		}
	}
	if raw, ok := os.LookupEnv("OAC_OAUTH_ALLOW_PRIVATE_IPS"); ok && strings.TrimSpace(raw) != "" {
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			return store.OAuthConfig{}, fmt.Errorf("invalid OAC_OAUTH_ALLOW_PRIVATE_IPS %q: %w", raw, err)
		}
		out.AllowPrivateIPs = b
	}
	return out, nil
}
