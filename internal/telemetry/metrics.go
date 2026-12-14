package telemetry

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
)

var forbiddenLabelNames = map[string]bool{
	"group_id":      true,
	"session_id":    true,
	"sandbox_id":    true,
	"error_message": true,
	"tool_name":     true,
}

var defaultDurationBucketsMs = []float64{5, 10, 25, 50, 100, 250, 500, 1000, 2500, 5000, 15000, 30000, 60000}

type metricFamily interface {
	metricName() string
	writePrometheus(b *strings.Builder)
}

// CounterVec records monotonic counters partitioned by low-cardinality labels.
type CounterVec struct {
	name   string
	help   string
	labels []string
	mu     sync.Mutex
	values map[string]float64
}

func (c *CounterVec) metricName() string { return c.name }

func (c *CounterVec) Inc(lvals ...string) { c.Add(1, lvals...) }

func (c *CounterVec) Add(delta float64, lvals ...string) {
	if c == nil || delta < 0 || len(lvals) != len(c.labels) {
		return
	}
	key := encodeLabelKey(c.labels, lvals)
	c.mu.Lock()
	c.values[key] += delta
	c.mu.Unlock()
}

func (c *CounterVec) writePrometheus(b *strings.Builder) {
	c.mu.Lock()
	snap := make(map[string]float64, len(c.values))
	for k, v := range c.values {
		snap[k] = v
	}
	c.mu.Unlock()
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s counter\n", c.name, escapePromHelp(c.help), c.name)
	keys := make([]string, 0, len(snap))
	for k := range snap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(b, "%s%s %s\n", c.name, formatLabelSuffix(k), strconv.FormatFloat(snap[k], 'g', -1, 64))
	}
}

// GaugeVec tracks instantaneous gauge values.
type GaugeVec struct {
	name   string
	help   string
	labels []string
	mu     sync.Mutex
	values map[string]float64
}

func (g *GaugeVec) metricName() string { return g.name }

func (g *GaugeVec) Set(val float64, lvals ...string) {
	if g == nil || len(lvals) != len(g.labels) {
		return
	}
	key := encodeLabelKey(g.labels, lvals)
	g.mu.Lock()
	g.values[key] = val
	g.mu.Unlock()
}

func (g *GaugeVec) writePrometheus(b *strings.Builder) {
	g.mu.Lock()
	snap := make(map[string]float64, len(g.values))
	for k, v := range g.values {
		snap[k] = v
	}
	g.mu.Unlock()
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s gauge\n", g.name, escapePromHelp(g.help), g.name)
	keys := make([]string, 0, len(snap))
	for k := range snap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Fprintf(b, "%s%s %s\n", g.name, formatLabelSuffix(k), strconv.FormatFloat(snap[k], 'g', -1, 64))
	}
}

type histSeries struct {
	buckets []uint64
	count   uint64
	sum     float64
}

// HistogramVec tracks distributions across fixed millisecond buckets.
type HistogramVec struct {
	name    string
	help    string
	labels  []string
	bounds  []float64
	mu      sync.Mutex
	series  map[string]*histSeries
}

func (h *HistogramVec) metricName() string { return h.name }

func (h *HistogramVec) Observe(val float64, lvals ...string) {
	if h == nil || len(lvals) != len(h.labels) {
		return
	}
	key := encodeLabelKey(h.labels, lvals)
	h.mu.Lock()
	s, ok := h.series[key]
	if !ok {
		s = &histSeries{buckets: make([]uint64, len(h.bounds))}
		h.series[key] = s
	}
	for i, bound := range h.bounds {
		if val <= bound {
			s.buckets[i]++
		}
	}
	s.count++
	s.sum += val
	h.mu.Unlock()
}

func (h *HistogramVec) writePrometheus(b *strings.Builder) {
	h.mu.Lock()
	snap := make(map[string]histSeries, len(h.series))
	for k, s := range h.series {
		cp := histSeries{
			buckets: append([]uint64(nil), s.buckets...),
			count:   s.count,
			sum:     s.sum,
		}
		snap[k] = cp
	}
	h.mu.Unlock()
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s histogram\n", h.name, escapePromHelp(h.help), h.name)
	keys := make([]string, 0, len(snap))
	for k := range snap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		s := snap[k]
		for i, bound := range h.bounds {
			leStr := strconv.FormatFloat(bound, 'g', -1, 64)
			if k == "" {
				fmt.Fprintf(b, "%s_bucket{le=\"%s\"} %d\n", h.name, leStr, s.buckets[i])
			} else {
				fmt.Fprintf(b, "%s_bucket{%s,le=\"%s\"} %d\n", h.name, k, leStr, s.buckets[i])
			}
		}
		if k == "" {
			fmt.Fprintf(b, "%s_bucket{le=\"+Inf\"} %d\n", h.name, s.count)
			fmt.Fprintf(b, "%s_sum %s\n", h.name, strconv.FormatFloat(s.sum, 'g', -1, 64))
			fmt.Fprintf(b, "%s_count %d\n", h.name, s.count)
		} else {
			fmt.Fprintf(b, "%s_bucket{%s,le=\"+Inf\"} %d\n", h.name, k, s.count)
			fmt.Fprintf(b, "%s_sum{%s} %s\n", h.name, k, strconv.FormatFloat(s.sum, 'g', -1, 64))
			fmt.Fprintf(b, "%s_count{%s} %d\n", h.name, k, s.count)
		}
	}
}

func checkLabels(labels []string) error {
	for _, l := range labels {
		if forbiddenLabelNames[l] {
			return fmt.Errorf("high-cardinality metric label %q is forbidden", l)
		}
	}
	return nil
}

func encodeLabelKey(names, vals []string) string {
	if len(names) == 0 {
		return ""
	}
	parts := make([]string, len(names))
	for i := range names {
		parts[i] = fmt.Sprintf("%s=%q", names[i], vals[i])
	}
	return strings.Join(parts, ",")
}

func formatLabelSuffix(key string) string {
	if key == "" {
		return ""
	}
	return "{" + key + "}"
}

func escapePromHelp(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, "\n", `\n`)
}

// Registry holds Prometheus metric families with strict cardinality protection.
type Registry struct {
	mu       sync.RWMutex
	families map[string]metricFamily
}

func NewRegistry() *Registry {
	return &Registry{families: make(map[string]metricFamily)}
}

func (r *Registry) RegisterCounter(name, help string, labels ...string) (*CounterVec, error) {
	if err := checkLabels(labels); err != nil {
		return nil, err
	}
	c := &CounterVec{name: name, help: help, labels: labels, values: make(map[string]float64)}
	r.mu.Lock()
	r.families[name] = c
	r.mu.Unlock()
	return c, nil
}

func (r *Registry) RegisterGauge(name, help string, labels ...string) (*GaugeVec, error) {
	if err := checkLabels(labels); err != nil {
		return nil, err
	}
	g := &GaugeVec{name: name, help: help, labels: labels, values: make(map[string]float64)}
	r.mu.Lock()
	r.families[name] = g
	r.mu.Unlock()
	return g, nil
}

func (r *Registry) RegisterHistogram(name, help string, bounds []float64, labels ...string) (*HistogramVec, error) {
	if err := checkLabels(labels); err != nil {
		return nil, err
	}
	if len(bounds) == 0 {
		bounds = defaultDurationBucketsMs
	}
	h := &HistogramVec{name: name, help: help, labels: labels, bounds: bounds, series: make(map[string]*histSeries)}
	r.mu.Lock()
	r.families[name] = h
	r.mu.Unlock()
	return h, nil
}

func (r *Registry) Text() string {
	r.mu.RLock()
	names := make([]string, 0, len(r.families))
	for k := range r.families {
		names = append(names, k)
	}
	sort.Strings(names)
	fams := make([]metricFamily, 0, len(names))
	for _, n := range names {
		fams = append(fams, r.families[n])
	}
	r.mu.RUnlock()

	var b strings.Builder
	for _, f := range fams {
		f.writePrometheus(&b)
	}
	return b.String()
}

func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(r.Text()))
	})
}

var builtinToolBucketAllowlist = map[string]bool{
	"bash":       true,
	"read":       true,
	"write":      true,
	"edit":       true,
	"glob":       true,
	"grep":       true,
	"web_fetch":  true,
	"web_search": true,
	"memory":     true,
	"todo_write": true,
	"agent":      true,
	"skill":      true,
}

// NormalizeToolBucket prevents high-cardinality custom or MCP tool names in metric labels.
func NormalizeToolBucket(toolType, toolName string) string {
	switch toolType {
	case "agent.mcp_tool_use", "mcp":
		return "_mcp"
	case "agent.custom_tool_use", "custom":
		return "_custom"
	}
	if strings.HasPrefix(toolName, "mcp__") {
		return "_mcp"
	}
	if toolName == "" {
		return "unknown"
	}
	if builtinToolBucketAllowlist[toolName] {
		return toolName
	}
	return "_other"
}

// NormalizeModelLabel prevents unbounded tenant-controlled upstream_model strings in metric labels.
func NormalizeModelLabel(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if m == "" {
		return "default"
	}
	for _, prefix := range []string{"minimax", "claude", "gpt", "gemini", "o1", "o3", "o4", "deepseek", "qwen", "fake", "default"} {
		if m == prefix || strings.HasPrefix(m, prefix+"-") || strings.HasPrefix(m, prefix+"_") || strings.HasPrefix(m, prefix+".") {
			if len(m) <= 48 {
				return m
			}
			return prefix
		}
	}
	return "_custom"
}

// GoldenMetrics exposes all doc.md golden observability instruments.
type GoldenMetrics struct {
	HTTPRequestDurationMs *HistogramVec
	HTTPRequestTotal      *CounterVec
	TurnQueueDurationMs   *HistogramVec
	TurnWaitDurationMs    *HistogramVec
	ToolDurationMs        *HistogramVec
	ToolTotal             *CounterVec
	ModelDurationMs       *HistogramVec
	ModelRetryTotal       *CounterVec
	ToolRecoveryTotal     *CounterVec
	LeaseFenceConflict    *CounterVec
	TurnTakeoverTotal     *CounterVec
	OutboxBacklogRows     *GaugeVec
	OutboxDLQTotal        *CounterVec
	SandboxReadyMs        *HistogramVec
	OrphanReconciledTotal *CounterVec
	RebuildTotal          *CounterVec
}

func registerGoldenMetrics(r *Registry) *GoldenMetrics {
	mustC := func(name, help string, labels ...string) *CounterVec {
		c, err := r.RegisterCounter(name, help, labels...)
		if err != nil {
			panic(err)
		}
		return c
	}
	mustG := func(name, help string, labels ...string) *GaugeVec {
		g, err := r.RegisterGauge(name, help, labels...)
		if err != nil {
			panic(err)
		}
		return g
	}
	mustH := func(name, help string, labels ...string) *HistogramVec {
		h, err := r.RegisterHistogram(name, help, nil, labels...)
		if err != nil {
			panic(err)
		}
		return h
	}
	return &GoldenMetrics{
		HTTPRequestDurationMs: mustH("ma_server_http_request_duration_ms", "HTTP request latency in milliseconds.", "route", "status_code", "error_type"),
		HTTPRequestTotal:      mustC("ma_server_http_request_total", "Total HTTP requests processed.", "route", "status_code", "error_type"),
		TurnQueueDurationMs:   mustH("ma_server_turn_queue_duration_ms", "Time from wakeup to runner lease claim in milliseconds.", "wake_source"),
		TurnWaitDurationMs:    mustH("ma_server_turn_wait_duration_ms", "Turn wait/hold duration in milliseconds.", "reason"),
		ToolDurationMs:        mustH("ma_server_tool_duration_ms", "Tool call duration in milliseconds.", "location", "tool_bucket", "status"),
		ToolTotal:             mustC("ma_server_tool_total", "Total tool calls executed.", "location", "tool_bucket", "status"),
		ModelDurationMs:       mustH("ma_server_model_request_duration_ms", "Upstream model request latency in milliseconds.", "model", "error_type"),
		ModelRetryTotal:       mustC("ma_server_model_request_retry_total", "Total upstream model request retries.", "model", "error_type"),
		ToolRecoveryTotal:     mustC("ma_server_tool_recovery_total", "Crash/timeout tool recovery outcomes.", "outcome"),
		LeaseFenceConflict:    mustC("ma_server_lease_fence_conflict_total", "Lease or generation epoch fence conflicts.", "component"),
		TurnTakeoverTotal:     mustC("ma_server_turn_takeover_total", "Total turn takeovers across worker leases.", "component"),
		OutboxBacklogRows:     mustG("ma_server_outbox_backlog_rows", "Pending outbox rows by topic.", "topic"),
		OutboxDLQTotal:        mustC("ma_server_outbox_dlq_total", "Outbox messages moved to dead-letter status.", "topic"),
		SandboxReadyMs:        mustH("ma_dispatcher_sandbox_ready_duration_ms", "Sandbox readiness latency in milliseconds.", "provider", "mode"),
		OrphanReconciledTotal: mustC("ma_dispatcher_orphan_reconciled_total", "Orphan sandboxes reconciled by dispatcher."),
		RebuildTotal:          mustC("ma_dispatcher_rebuild_total", "Sandbox degraded rebuild events.", "level"),
	}
}
