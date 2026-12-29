package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSelfHostedScenarioA(t *testing.T) {
	raw := []byte(`
# Scenario A: Enterprise self-hosted minimal config
auth:
  use: builtin
limits:
  qps: 50
  max_running_sessions: 20
automations:
  enabled: true
  min_interval_seconds: 300
  max_per_group: 100
telemetry:
  metrics_exporter: prometheus
`)
	cfg, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse failed: %v", err)
	}
	if cfg.Auth.Use != "builtin" {
		t.Fatalf("auth.use = %q", cfg.Auth.Use)
	}
	if cfg.Limits.QPS != 50 || cfg.Limits.MaxRunningSessions != 20 {
		t.Fatalf("unexpected limits: %+v", cfg.Limits)
	}
	if cfg.Automations.Enabled == nil || !*cfg.Automations.Enabled || cfg.Automations.MinIntervalSeconds != 300 {
		t.Fatalf("unexpected automations: %+v", cfg.Automations)
	}
	if cfg.Telemetry.MetricsExporter != "prometheus" {
		t.Fatalf("unexpected telemetry: %+v", cfg.Telemetry)
	}
}

func TestParseHTTPExtensionsAndFlowCollections(t *testing.T) {
	raw := []byte(`
auth:
  use: http
  with: { url: "http://127.0.0.1:9001/auth/verify", timeout: 4s }
guards:
  - use: http
    name: billing-guard
    on: [session.create, session.send_input]
    cache_ttl: 15s
    fail_mode: closed
    with:
      url: "http://127.0.0.1:9002/guard"
      timeout: 3s
safety:
  provider: http
  fail_mode: closed
  with: { url: "http://127.0.0.1:9003/safety" }
usage:
  exporters:
    - use: http
      with: { url: "http://127.0.0.1:9004/usage" }
webhooks:
  allow_private_ips: true
telemetry:
  service_name: oac-custom
  metrics_exporter: prometheus
  otlp_traces_endpoint: http://127.0.0.1:4318/v1/traces
  trace_sample_ratio: 0.25
`)
	p := filepath.Join(t.TempDir(), "ma.yaml")
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadFile(p)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if WithString(cfg.Auth.With, "url") != "http://127.0.0.1:9001/auth/verify" {
		t.Fatalf("unexpected auth url: %+v", cfg.Auth)
	}
	if len(cfg.Guards) != 1 || len(cfg.Guards[0].On) != 2 || cfg.Guards[0].CacheTTL != "15s" || cfg.Guards[0].FailMode != "closed" {
		t.Fatalf("unexpected guards: %+v", cfg.Guards)
	}
	if cfg.Safety.Provider != "http" || cfg.Safety.FailMode != "closed" {
		t.Fatalf("unexpected safety: %+v", cfg.Safety)
	}
	if len(cfg.Usage.Exporters) != 1 || WithString(cfg.Usage.Exporters[0].With, "url") != "http://127.0.0.1:9004/usage" {
		t.Fatalf("unexpected exporters: %+v", cfg.Usage)
	}
	if !cfg.Webhooks.AllowPrivateIPs {
		t.Fatal("expected AllowPrivateIPs true")
	}
	if cfg.Telemetry.TraceSampleRatio == nil || *cfg.Telemetry.TraceSampleRatio != 0.25 {
		t.Fatalf("unexpected ratio: %+v", cfg.Telemetry)
	}
}

func TestParseRejectsUnknownFieldsAndInvalidUse(t *testing.T) {
	if _, err := Parse([]byte("unknown_section:\n  foo: bar\n")); err == nil {
		t.Fatal("expected error on unknown field")
	}
	if _, err := Parse([]byte("auth:\n  use: magic\n")); err == nil {
		t.Fatal("expected error on unknown auth.use")
	}
	if _, err := Parse([]byte("guards:\n  - use: http\n    with: {}\n")); err == nil {
		t.Fatal("expected error on guard missing url")
	}
}

func TestParseRejectsDuplicateYAMLKeys(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		line string
	}{
		{
			name: "block mapping",
			raw:  "limits:\n  qps: 1\n  qps: 100\n",
			line: `yaml line 3: duplicate key "qps"`,
		},
		{
			name: "flow mapping",
			raw:  "limits: { qps: 1, qps: 100 }\n",
			line: `yaml line 1: duplicate key "qps"`,
		},
		{
			name: "sequence item continuation",
			raw:  "guards:\n  - use: http\n    use: builtin\n    with:\n      url: https://guard.example/check\n",
			line: `yaml line 3: duplicate key "use"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(tc.raw))
			if err == nil || err.Error() != tc.line {
				t.Fatalf("Parse error = %v, want %q", err, tc.line)
			}
		})
	}

	if _, err := Parse([]byte("limits:\n  qps: 1\nauth:\n  use: builtin\n")); err != nil {
		t.Fatalf("different mapping scopes should remain valid: %v", err)
	}
}

func TestParseYAMLSecurityAndValidatorEdges(t *testing.T) {
	// Escaped trailing backslash in double quotes, aligned sequence under mapping key, and 20-digit integer string preservation
	cfg, err := Parse([]byte(`
auth:
  use: static-key
  with:
    key: 12345678901234567890
    subject_id: "path\\"
guards:
  - use: http
    name: g1
    on:
    - session.create
    - session.send_input
    with:
      url: https://guard.example/check
`))
	if err != nil {
		t.Fatalf("expected aligned sequence, 20-digit key, and escaped backslash to parse cleanly, got: %v", err)
	}
	if WithString(cfg.Auth.With, "key") != "12345678901234567890" {
		t.Fatalf("20-digit static key precision lost: %q", WithString(cfg.Auth.With, "key"))
	}
	if WithString(cfg.Auth.With, "subject_id") != `path\` {
		t.Fatalf("unexpected unquoted backslash scalar: %q", WithString(cfg.Auth.With, "subject_id"))
	}

	// Reject malformed / dangerous YAML & invalid validator configs
	badCases := []struct {
		name string
		raw  string
	}{
		{"unterminated_double_quote", "auth:\n  use: static-key\n  with:\n    key: \"abc\n"},
		{"unterminated_single_quote", "auth:\n  use: static-key\n  with:\n    key: 'abc\n"},
		{"excessive_nesting", strings.Repeat("a:\n  ", 40) + "b: 1\n"},
		{"trailing_json", `{"limits":{"qps":1}} {"extra":2}`},
		{"negative_flow_brace", "guards:\n  - use: http\n    on: []}\n    with:\n      url: https://x.example\n"},
		{"non_positive_timeout", "auth:\n  use: http\n  with:\n    url: https://auth.example\n    timeout: 0s\n"},
		{"negative_cache_ttl", "guards:\n  - use: http\n    cache_ttl: -5s\n    with:\n      url: https://g.example\n"},
		{"bad_guard_action", "guards:\n  - use: http\n    on: [session.unknown]\n    with:\n      url: https://g.example\n"},
		{"bad_metrics_exporter", "telemetry:\n  metrics_exporter: statsd\n"},
		{"multi_usage_exporter", "usage:\n  exporters:\n    - use: http\n      with:\n        url: https://u1.example\n    - use: http\n      with:\n        url: https://u2.example\n"},
		{"blank_static_key_map", "auth:\n  use: static-key\n  with:\n    keys:\n      \"   \": grp_a\n"},
		{"bad_endpoint_scheme", "auth:\n  use: http\n  with:\n    url: ftp://auth.example\n"},
		{"negative_automations", "automations:\n  min_interval_seconds: -1\n"},
	}
	for _, tc := range badCases {
		if _, err := Parse([]byte(tc.raw)); err == nil {
			t.Fatalf("case %s expected parse/validation error, got nil", tc.name)
		}
	}
}
