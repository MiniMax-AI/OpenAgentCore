package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/config"
	"github.com/MiniMax-AI/OpenAgentCore/internal/policy"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
)

func TestBuildAuthProviderDisablesBuiltinWhenNonBuiltin(t *testing.T) {
	builtin := &store.BuiltinAuthProvider{}

	active, cpBuiltin, err := buildAuthProvider(nil, builtin)
	if err != nil || active != builtin || cpBuiltin != builtin {
		t.Fatalf("nil config should preserve builtin auth: active=%v cpBuiltin=%v err=%v", active, cpBuiltin, err)
	}

	cfgStatic, err := config.Parse([]byte(`
auth:
  use: static-key
  with:
    key: sk-test-123
    group_id: grp_sk
`))
	if err != nil {
		t.Fatalf("parse static-key: %v", err)
	}
	active, cpBuiltin, err = buildAuthProvider(cfgStatic, builtin)
	if err != nil {
		t.Fatalf("buildAuthProvider static-key: %v", err)
	}
	if cpBuiltin != nil {
		t.Fatalf("expected cpBuiltin to be nil when auth.use=static-key")
	}
	pr, vErr := active.Verify(context.Background(), "sk-test-123", "")
	if vErr != nil || pr == nil || pr.GroupID != "grp_sk" {
		t.Fatalf("static-key verify failed: pr=%+v err=%+v", pr, vErr)
	}
}

func TestEnvOverridesTakePrecedenceOverYAML(t *testing.T) {
	cfg, err := config.Parse([]byte(`
limits:
  qps: 42
  max_running_sessions: 9
  max_sse: 12
  max_storage_bytes: 2048
webhooks:
  allow_private_ips: true
safety:
  provider: http
  fail_mode: closed
  with:
    url: http://127.0.0.1:9999
usage:
  exporters:
    - use: http
      with:
        url: https://usage.yaml.example/v1
        headers:
          Authorization: Bearer yaml-secret
telemetry:
  service_name: yaml-svc
  metrics_exporter: prometheus
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}

	// Explicit OAC_LIMIT_QPS=0 must override ma.yaml qps=42
	t.Setenv("OAC_LIMIT_QPS", "0")
	qps, maxRun, maxSSE, maxBytes, err := resolveLimitsConfig(cfg)
	if err != nil {
		t.Fatalf("resolveLimitsConfig: %v", err)
	}
	if qps != 0 || maxRun != 9 || maxSSE != 12 || maxBytes != 2048 {
		t.Fatalf("unexpected limits resolution: qps=%v run=%d sse=%d bytes=%d", qps, maxRun, maxSSE, maxBytes)
	}

	t.Setenv("OAC_LIMIT_QPS", "not-a-number")
	if _, _, _, _, err := resolveLimitsConfig(cfg); err == nil {
		t.Fatalf("expected error on invalid OAC_LIMIT_QPS")
	}

	// Explicit OAC_WEBHOOK_ALLOW_PRIVATE_IPS=false must override ma.yaml allow_private_ips=true
	t.Setenv("OAC_WEBHOOK_ALLOW_PRIVATE_IPS", "false")
	wc, err := resolveWebhooksConfig(cfg, telemetry.New(telemetry.Config{ServiceName: "t"}))
	if err != nil {
		t.Fatalf("resolveWebhooksConfig: %v", err)
	}
	if wc.AllowPrivateIPs {
		t.Fatalf("expected OAC_WEBHOOK_ALLOW_PRIVATE_IPS=false to override ma.yaml")
	}
	if wc.UsageExporterURL != "https://usage.yaml.example/v1" || wc.UsageExporterHeaders["Authorization"] != "Bearer yaml-secret" {
		t.Fatalf("unexpected usage exporter config: %+v", wc)
	}

	// Safety env fail_mode must override ma.yaml safety.fail_mode even when OAC_SAFETY_REVIEWER_URL is unset
	t.Setenv("OAC_SAFETY_REVIEWER_FAIL_MODE", "open")
	sr, err := buildSafetyReviewer(cfg)
	if err != nil || sr == nil {
		t.Fatalf("buildSafetyReviewer: sr=%v err=%v", sr, err)
	}
	if sr == (*policy.HTTPSafetyReviewer)(nil) {
		t.Fatalf("expected non-nil safety reviewer")
	}

	// Env OTEL_SERVICE_NAME overrides ma.yaml telemetry.service_name, while unset OTEL_METRICS_EXPORTER reads ma.yaml
	t.Setenv("OTEL_SERVICE_NAME", "env-svc")
	t.Setenv("OTEL_METRICS_EXPORTER", "")
	tc := applyTelemetryConfig(cfg, telemetry.ConfigFromEnv("default-svc"))
	if tc.ServiceName != "env-svc" || !tc.MetricsEnabled {
		t.Fatalf("unexpected telemetry merge: %+v", tc)
	}
}

func TestResolveVaultOAuthConfigAndLoadFile(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "ma.yaml")
	yamlBody := `
vaults:
  oauth_allow_private_ips: false
  oauth_redirect_allowlist:
    - https://console.example.com/v1/oauth/callback
  oauth_refresh_interval_seconds: 120
`
	if err := os.WriteFile(cfgPath, []byte(yamlBody), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFile(cfgPath)
	if err != nil {
		t.Fatalf("config.LoadFile: %v", err)
	}
	oc, err := resolveVaultOAuthConfig(cfg)
	if err != nil {
		t.Fatalf("resolveVaultOAuthConfig: %v", err)
	}
	if oc.AllowPrivateIPs || len(oc.RedirectAllowlist) != 1 ||
		oc.RedirectAllowlist[0] != "https://console.example.com/v1/oauth/callback" || oc.RefreshInterval.Seconds() != 120 {
		t.Fatalf("unexpected oauth config: %+v", oc)
	}

	t.Setenv("OAC_OAUTH_ALLOW_PRIVATE_IPS", "true")
	oc2, err := resolveVaultOAuthConfig(cfg)
	if err != nil || !oc2.AllowPrivateIPs {
		t.Fatalf("expected OAC_OAUTH_ALLOW_PRIVATE_IPS=true override, got %+v err=%v", oc2, err)
	}

	t.Setenv("OAC_OAUTH_ALLOW_PRIVATE_IPS", "not-a-bool")
	if _, err := resolveVaultOAuthConfig(cfg); err == nil {
		t.Fatalf("expected error on invalid OAC_OAUTH_ALLOW_PRIVATE_IPS")
	}
}
