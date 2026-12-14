package telemetry

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

type traceCtxKey struct{}

// SpanContext models W3C traceparent (00-<32hex>-<16hex>-<2hex>).
type SpanContext struct {
	TraceID [16]byte
	SpanID  [8]byte
	Sampled bool
	Valid   bool
}

func (sc SpanContext) TraceIDHex() string {
	if !sc.Valid {
		return ""
	}
	return hex.EncodeToString(sc.TraceID[:])
}

func (sc SpanContext) SpanIDHex() string {
	if !sc.Valid {
		return ""
	}
	return hex.EncodeToString(sc.SpanID[:])
}

func (sc SpanContext) Traceparent() string {
	if !sc.Valid {
		return ""
	}
	flags := "00"
	if sc.Sampled {
		flags = "01"
	}
	return fmt.Sprintf("00-%s-%s-%s", sc.TraceIDHex(), sc.SpanIDHex(), flags)
}

// ParseTraceparent parses a W3C traceparent header value strictly.
func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return len(s) > 0
}

func ParseTraceparent(raw string) (SpanContext, bool) {
	parts := strings.Split(strings.TrimSpace(raw), "-")
	if len(parts) != 4 || parts[0] != "00" || len(parts[1]) != 32 || len(parts[2]) != 16 || len(parts[3]) != 2 {
		return SpanContext{}, false
	}
	if !isLowerHex(parts[1]) || !isLowerHex(parts[2]) || !isLowerHex(parts[3]) {
		return SpanContext{}, false
	}
	tidBytes, err := hex.DecodeString(parts[1])
	if err != nil || len(tidBytes) != 16 || isAllZero(tidBytes) {
		return SpanContext{}, false
	}
	sidBytes, err := hex.DecodeString(parts[2])
	if err != nil || len(sidBytes) != 8 || isAllZero(sidBytes) {
		return SpanContext{}, false
	}
	flagBytes, err := hex.DecodeString(parts[3])
	if err != nil || len(flagBytes) != 1 {
		return SpanContext{}, false
	}
	var sc SpanContext
	copy(sc.TraceID[:], tidBytes)
	copy(sc.SpanID[:], sidBytes)
	sc.Sampled = (flagBytes[0] & 0x01) == 1
	sc.Valid = true
	return sc, true
}

func isAllZero(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}
	return true
}

func newRandomID(dst []byte) {
	_, _ = rand.Read(dst)
	if isAllZero(dst) {
		dst[len(dst)-1] = 1
	}
}

// ContextWithSpanContext stores a parsed or created SpanContext onto ctx.
func ContextWithSpanContext(ctx context.Context, sc SpanContext) context.Context {
	return context.WithValue(ctx, traceCtxKey{}, sc)
}

// SpanContextFromContext extracts SpanContext if present.
func SpanContextFromContext(ctx context.Context) (SpanContext, bool) {
	if ctx == nil {
		return SpanContext{}, false
	}
	sc, ok := ctx.Value(traceCtxKey{}).(SpanContext)
	return sc, ok && sc.Valid
}

// TraceIDFromContext returns trace_id hex or "-" when absent.
func TraceIDFromContext(ctx context.Context) string {
	if sc, ok := SpanContextFromContext(ctx); ok {
		return sc.TraceIDHex()
	}
	return "-"
}

// TraceparentFromContext returns a valid W3C traceparent or "".
func TraceparentFromContext(ctx context.Context) string {
	if sc, ok := SpanContextFromContext(ctx); ok {
		return sc.Traceparent()
	}
	return ""
}

// ExportedSpan represents a completed in-process trace span (used by OTLP export and the built-in trace API).
type ExportedSpan struct {
	TraceID      string            `json:"trace_id"`
	SpanID       string            `json:"span_id"`
	ParentSpanID string            `json:"parent_span_id,omitempty"`
	ServiceName  string            `json:"service_name"`
	Name         string            `json:"name"`
	StartNs      int64             `json:"start_ns"`
	EndNs        int64             `json:"end_ns"`
	Attributes   map[string]string `json:"attributes,omitempty"`
}

// Span represents an active in-process span.
type Span struct {
	sc       SpanContext
	parentID string
	name     string
	startNs  int64
	attrs    map[string]string
	tracer   *Tracer
	once     sync.Once
}

func (s *Span) SpanContext() SpanContext { return s.sc }

func (s *Span) SetAttr(k, v string) {
	if s == nil || (!s.sc.Sampled && s.tracer == nil) {
		return
	}
	if s.attrs == nil {
		s.attrs = make(map[string]string)
	}
	s.attrs[k] = v
}

func (s *Span) End() {
	if s == nil || s.tracer == nil {
		return
	}
	s.once.Do(func() {
		sp := ExportedSpan{
			TraceID:      s.sc.TraceIDHex(),
			SpanID:       s.sc.SpanIDHex(),
			ParentSpanID: s.parentID,
			ServiceName:  s.tracer.serviceName,
			Name:         s.name,
			StartNs:      s.startNs,
			EndNs:        time.Now().UnixNano(),
			Attributes:   s.attrs,
		}
		s.tracer.recordLocal(sp)
		if !s.sc.Sampled || s.tracer.endpoint == "" {
			return
		}
		s.tracer.record(sp)
	})
}

// Tracer creates W3C spans and exports sampled spans to an optional OTLP/HTTP JSON endpoint.
type Tracer struct {
	serviceName string
	endpoint    string
	sampleRatio float64
	client      *http.Client

	mu         sync.Mutex
	buf        []ExportedSpan
	localBuf   []ExportedSpan
	localHead  int
	localFull  bool
	closed     bool
	flushCh chan struct{}
	doneCh  chan struct{}
}

// TracerConfig configures the optional OTLP tracer. Disabled when OTLPEndpoint is empty.
type TracerConfig struct {
	ServiceName  string
	OTLPEndpoint string
	SampleRatio  float64 // 0..1; defaults to 0.1 when endpoint set unless <= 0 uses explicit or default
}

func NewTracer(cfg TracerConfig) *Tracer {
	svc := strings.TrimSpace(cfg.ServiceName)
	if svc == "" {
		svc = "oac-server"
	}
	ep := strings.TrimRight(strings.TrimSpace(cfg.OTLPEndpoint), "/")
	ratio := cfg.SampleRatio
	if ratio <= 0 && ep != "" {
		ratio = 0.1
	}
	if ratio > 1 {
		ratio = 1
	}
	t := &Tracer{
		serviceName: svc,
		endpoint:    ep,
		sampleRatio: ratio,
		client:      &http.Client{Timeout: 5 * time.Second},
		flushCh:     make(chan struct{}, 1),
		doneCh:      make(chan struct{}),
	}
	if ep != "" {
		go t.exportLoop()
	} else {
		close(t.doneCh)
	}
	return t
}

func shouldSampleTraceID(traceID [16]byte, ratio float64) bool {
	if ratio >= 1 {
		return true
	}
	if ratio <= 0 {
		return false
	}
	v := binary.BigEndian.Uint64(traceID[8:16])
	threshold := uint64(ratio * float64(^uint64(0)))
	return v <= threshold
}

// StartSpan creates a root or child span. Zero outbound OTLP traffic occurs if endpoint is empty.
func (t *Tracer) StartSpan(ctx context.Context, name string, attrs ...string) (context.Context, *Span) {
	parent, hasParent := SpanContextFromContext(ctx)
	var child SpanContext
	child.Valid = true
	newRandomID(child.SpanID[:])
	parentHex := ""
	if hasParent {
		child.TraceID = parent.TraceID
		child.Sampled = parent.Sampled
		parentHex = parent.SpanIDHex()
	} else {
		newRandomID(child.TraceID[:])
		if t != nil && t.endpoint != "" {
			child.Sampled = shouldSampleTraceID(child.TraceID, t.sampleRatio)
		}
	}
	attrMap := map[string]string(nil)
	if (child.Sampled || t != nil) && len(attrs) >= 2 {
		attrMap = make(map[string]string, len(attrs)/2)
		for i := 0; i+1 < len(attrs); i += 2 {
			attrMap[attrs[i]] = attrs[i+1]
		}
	}
	sp := &Span{
		sc:       child,
		parentID: parentHex,
		name:     name,
		startNs:  time.Now().UnixNano(),
		attrs:    attrMap,
		tracer:   t,
	}
	return ContextWithSpanContext(ctx, child), sp
}

const maxLocalSpanRing = 2048

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func (t *Tracer) recordLocal(sp ExportedSpan) {
	if t == nil {
		return
	}
	copied := sp
	copied.Attributes = cloneStringMap(sp.Attributes)
	t.mu.Lock()
	if len(t.localBuf) < maxLocalSpanRing {
		t.localBuf = append(t.localBuf, copied)
		if len(t.localBuf) == maxLocalSpanRing {
			t.localHead = 0
		}
	} else {
		t.localBuf[t.localHead] = copied
		t.localHead = (t.localHead + 1) % maxLocalSpanRing
		t.localFull = true
	}
	t.mu.Unlock()
}

// RecordSpan records a completed child span with explicit nanosecond timestamps under ctx's trace context.
func (t *Tracer) RecordSpan(ctx context.Context, name string, startNs, endNs int64, attrs ...string) {
	if t == nil {
		return
	}
	parent, hasParent := SpanContextFromContext(ctx)
	var traceID [16]byte
	var parentHex string
	sampled := false
	if hasParent {
		traceID = parent.TraceID
		sampled = parent.Sampled
		parentHex = parent.SpanIDHex()
	} else {
		newRandomID(traceID[:])
		if t.endpoint != "" {
			sampled = shouldSampleTraceID(traceID, t.sampleRatio)
		}
	}
	var spanID [8]byte
	newRandomID(spanID[:])
	var attrMap map[string]string
	if len(attrs) >= 2 {
		attrMap = make(map[string]string, len(attrs)/2)
		for i := 0; i+1 < len(attrs); i += 2 {
			attrMap[attrs[i]] = attrs[i+1]
		}
	}
	if endNs < startNs {
		endNs = startNs
	}
	sp := ExportedSpan{
		TraceID:      hex.EncodeToString(traceID[:]),
		SpanID:       hex.EncodeToString(spanID[:]),
		ParentSpanID: parentHex,
		ServiceName:  t.serviceName,
		Name:         name,
		StartNs:      startNs,
		EndNs:        endNs,
		Attributes:   attrMap,
	}
	t.recordLocal(sp)
	if sampled && t.endpoint != "" {
		t.record(sp)
	}
}

// RecentSpansForSession returns copies of recently recorded spans matching sessionID or any traceID in traceIDs.
func (t *Tracer) RecentSpansForSession(sessionID string, traceIDs []string) []ExportedSpan {
	if t == nil || sessionID == "" {
		return nil
	}
	idSet := make(map[string]struct{}, len(traceIDs))
	for _, id := range traceIDs {
		if id != "" {
			idSet[id] = struct{}{}
		}
	}
	t.mu.Lock()
	var out []ExportedSpan
	n := len(t.localBuf)
	start := 0
	if t.localFull && n > 0 {
		start = t.localHead
	}
	for i := 0; i < n; i++ {
		sp := t.localBuf[(start+i)%n]
		spSess := sp.Attributes["ma.session_id"]
		matched := spSess == sessionID
		// Only match untagged spans by trace_id; never pull spans explicitly tagged for another session.
		if !matched && spSess == "" && len(idSet) > 0 {
			_, matched = idSet[sp.TraceID]
		}
		if matched {
			c := sp
			c.Attributes = cloneStringMap(sp.Attributes)
			out = append(out, c)
		}
	}
	t.mu.Unlock()
	return out
}

func (t *Tracer) record(sp ExportedSpan) {
	t.mu.Lock()
	if t.closed {
		t.mu.Unlock()
		return
	}
	if len(t.buf) < 4096 {
		t.buf = append(t.buf, sp)
	}
	needFlush := len(t.buf) >= 32
	t.mu.Unlock()
	if needFlush {
		select {
		case t.flushCh <- struct{}{}:
		default:
		}
	}
}

func (t *Tracer) drainAndExport(ctx context.Context) {
	t.mu.Lock()
	if len(t.buf) == 0 {
		t.mu.Unlock()
		return
	}
	batch := t.buf
	t.buf = nil
	t.mu.Unlock()

	spansJSON := make([]map[string]any, 0, len(batch))
	for _, s := range batch {
		attrs := make([]map[string]any, 0, len(s.Attributes))
		for k, v := range s.Attributes {
			attrs = append(attrs, map[string]any{
				"key":   k,
				"value": map[string]any{"stringValue": v},
			})
		}
		item := map[string]any{
			"traceId":           s.TraceID,
			"spanId":            s.SpanID,
			"name":              s.Name,
			"startTimeUnixNano": strconv.FormatInt(s.StartNs, 10),
			"endTimeUnixNano":   strconv.FormatInt(s.EndNs, 10),
			"attributes":        attrs,
		}
		if s.ParentSpanID != "" {
			item["parentSpanId"] = s.ParentSpanID
		}
		spansJSON = append(spansJSON, item)
	}
	payload := map[string]any{
		"resourceSpans": []any{
			map[string]any{
				"resource": map[string]any{
					"attributes": []any{
						map[string]any{"key": "service.name", "value": map[string]any{"stringValue": t.serviceName}},
					},
				},
				"scopeSpans": []any{
					map[string]any{
						"scope": map[string]any{"name": "openagentcore"},
						"spans": spansJSON,
					},
				},
			},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	target := t.endpoint
	if !strings.HasSuffix(target, "/v1/traces") {
		target += "/v1/traces"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.client.Do(req)
	if err == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
}

func (t *Tracer) exportLoop() {
	defer close(t.doneCh)
	tk := time.NewTicker(500 * time.Millisecond)
	defer tk.Stop()
	for {
		t.mu.Lock()
		closed := t.closed
		t.mu.Unlock()
		if closed {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			t.drainAndExport(ctx)
			cancel()
			return
		}
		select {
		case <-t.flushCh:
		case <-tk.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		t.drainAndExport(ctx)
		cancel()
	}
}

func (t *Tracer) Shutdown(ctx context.Context) error {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	already := t.closed
	t.closed = true
	t.mu.Unlock()
	if already {
		return nil
	}
	select {
	case t.flushCh <- struct{}{}:
	default:
	}
	select {
	case <-t.doneCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Config carries Telemetry initialization settings typically sourced from OTEL_* env vars.
type Config struct {
	ServiceName      string
	MetricsEnabled   bool
	OTLPEndpoint     string
	TraceSampleRatio float64
}

// ConfigFromEnv populates Config from standard OTEL_* environment variables.
func ConfigFromEnv(defaultServiceName string) Config {
	svc := strings.TrimSpace(os.Getenv("OTEL_SERVICE_NAME"))
	if svc == "" {
		svc = defaultServiceName
	}
	exporter := strings.ToLower(strings.TrimSpace(os.Getenv("OTEL_METRICS_EXPORTER")))
	metricsEnabled := exporter == "prometheus"
	endpoint := strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"))
	if endpoint == "" {
		endpoint = strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	}
	ratio := 0.1
	if raw := strings.TrimSpace(os.Getenv("OTEL_TRACES_SAMPLER_ARG")); raw != "" {
		if parsed, err := strconv.ParseFloat(raw, 64); err == nil {
			ratio = parsed
		}
	}
	return Config{
		ServiceName:      svc,
		MetricsEnabled:   metricsEnabled,
		OTLPEndpoint:     endpoint,
		TraceSampleRatio: ratio,
	}
}

// Telemetry bundles Registry, GoldenMetrics, Tracer, and Logger.
type Telemetry struct {
	MetricsEnabled bool
	Registry       *Registry
	Metrics        *GoldenMetrics
	Tracer         *Tracer
	Logger         *Logger
}

func New(cfg Config) *Telemetry {
	reg := NewRegistry()
	gm := registerGoldenMetrics(reg)
	return &Telemetry{
		MetricsEnabled: cfg.MetricsEnabled,
		Registry:       reg,
		Metrics:        gm,
		Tracer: NewTracer(TracerConfig{
			ServiceName:  cfg.ServiceName,
			OTLPEndpoint: cfg.OTLPEndpoint,
			SampleRatio:  cfg.TraceSampleRatio,
		}),
		Logger: NewLogger(os.Stderr),
	}
}

func (t *Telemetry) Shutdown(ctx context.Context) error {
	if t == nil || t.Tracer == nil {
		return nil
	}
	return t.Tracer.Shutdown(ctx)
}
