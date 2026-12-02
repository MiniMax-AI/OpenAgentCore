package webhooks

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

const (
	defaultCMAMaxAttempts     = 3
	defaultUsageMaxAttempts   = 5
	defaultClaimLeaseMs       = 30_000
	defaultPollInterval       = 300 * time.Millisecond
	defaultConsecFailWindowMs = 24 * 60 * 60 * 1000
)

var errSSRFBlocked = contracts.ErrSSRFBlocked

// UsageExporter delivers a single usage.report outbox payload externally.
type UsageExporter interface {
	ExportUsage(ctx context.Context, payload store.UsageOutboxPayload) error
}

// UsageExporterFunc adapts a function to UsageExporter.
type UsageExporterFunc func(ctx context.Context, payload store.UsageOutboxPayload) error

func (f UsageExporterFunc) ExportUsage(ctx context.Context, payload store.UsageOutboxPayload) error {
	return f(ctx, payload)
}

// Config configures the background outbox Dispatcher.
type Config struct {
	WorkerID             string
	AllowPrivateIPs      bool
	AllowedCIDRs         []netip.Prefix
	UsageExporterURL     string
	UsageExporter        UsageExporter
	UsageExporterHeaders map[string]string
	HTTPTimeout          time.Duration
	PollInterval         time.Duration
	MaxConsecFailMs      int64
	CMAWorkers           int
	UsageWorkers         int
	Clock                func() int64
	Telemetry            *telemetry.Telemetry
}

// Dispatcher delivers outbox rows across topic-isolated worker pools (cma.webhook and usage.report).
type Dispatcher struct {
	outbox          *store.OutboxStore
	endpoints       *store.WebhookEndpointStore
	cfg             Config
	webhookClient   *http.Client
	usageClient     *http.Client
	notifyCh        chan int64
	wg              sync.WaitGroup
	stopOnce        sync.Once
	cancel          context.CancelFunc
	usageExporterFn UsageExporter
}

// SignStandardWebhook computes the Standard Webhooks v1 HMAC-SHA256 signature header value.
func SignStandardWebhook(webhookID string, timestampSec int64, body []byte, secretKey []byte) string {
	mac := hmac.New(sha256.New, secretKey)
	mac.Write([]byte(webhookID))
	mac.Write([]byte("."))
	mac.Write([]byte(strconv.FormatInt(timestampSec, 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

// NewSSRFSafeHTTPClient creates an HTTP client whose transport validates resolved IPs before dialing
// and refuses all HTTP redirects (returning http.ErrUseLastResponse on 3xx).
func NewSSRFSafeHTTPClient(allowPrivate bool, allowedCIDRs []netip.Prefix, timeout time.Duration) *http.Client {
	return contracts.NewSSRFSafeHTTPClient(allowPrivate, allowedCIDRs, timeout)
}

// NewDispatcher creates a Dispatcher wired to outbox and endpoints stores.
func NewDispatcher(outbox *store.OutboxStore, endpoints *store.WebhookEndpointStore, cfg Config) *Dispatcher {
	if cfg.WorkerID == "" {
		cfg.WorkerID = "whd_local"
	}
	if cfg.HTTPTimeout <= 0 {
		cfg.HTTPTimeout = 10 * time.Second
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.MaxConsecFailMs <= 0 {
		cfg.MaxConsecFailMs = defaultConsecFailWindowMs
	}
	if cfg.CMAWorkers <= 0 {
		cfg.CMAWorkers = 2
	}
	if cfg.UsageWorkers <= 0 {
		cfg.UsageWorkers = 1
	}
	d := &Dispatcher{
		outbox:        outbox,
		endpoints:     endpoints,
		cfg:           cfg,
		webhookClient: NewSSRFSafeHTTPClient(cfg.AllowPrivateIPs, cfg.AllowedCIDRs, cfg.HTTPTimeout),
		usageClient:   NewSSRFSafeHTTPClient(true, nil, cfg.HTTPTimeout),
		notifyCh:      make(chan int64, 1024),
	}
	if cfg.UsageExporter != nil {
		d.usageExporterFn = cfg.UsageExporter
	} else if strings.TrimSpace(cfg.UsageExporterURL) != "" {
		d.usageExporterFn = UsageExporterFunc(d.exportUsageHTTP)
	}
	if outbox != nil {
		if d.usageExporterFn != nil {
			outbox.SetUsageExportersEnabled(true)
		}
		outbox.SetNotifyCallback(func(ids []int64) { d.Notify(ids...) })
	}
	return d
}

// Notify queues outbox IDs for immediate asynchronous delivery.
func (d *Dispatcher) Notify(ids ...int64) {
	if d == nil {
		return
	}
	for _, id := range ids {
		if id <= 0 {
			continue
		}
		select {
		case d.notifyCh <- id:
		default:
		}
	}
}

func (d *Dispatcher) nowMs() int64 {
	if d.cfg.Clock != nil {
		return d.cfg.Clock()
	}
	return time.Now().UnixMilli()
}

func (d *Dispatcher) nowSec() int64 {
	if d.cfg.Clock != nil {
		return d.cfg.Clock() / 1000
	}
	return time.Now().Unix()
}

// Start launches the fast-path and topic-isolated SKIP LOCKED delivery workers.
func (d *Dispatcher) Start(ctx context.Context) {
	if d == nil || d.outbox == nil {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	d.cancel = cancel

	d.wg.Add(1)
	go d.runFastPath(runCtx)

	for i := 0; i < d.cfg.CMAWorkers; i++ {
		workerID := fmt.Sprintf("%s:cma:%d", d.cfg.WorkerID, i)
		d.wg.Add(1)
		go d.runTopicPoller(runCtx, contracts.OutboxTopicCMAWebhook, workerID, i == 0)
	}

	for i := 0; i < d.cfg.UsageWorkers; i++ {
		workerID := fmt.Sprintf("%s:usage:%d", d.cfg.WorkerID, i)
		d.wg.Add(1)
		go d.runTopicPoller(runCtx, contracts.OutboxTopicUsageReport, workerID, i == 0)
	}
}

// Close gracefully stops background workers and waits for in-flight deliveries.
func (d *Dispatcher) Close() {
	if d == nil {
		return
	}
	d.stopOnce.Do(func() {
		if d.cancel != nil {
			d.cancel()
		}
	})
	d.wg.Wait()
}

// DrainDueOnce synchronously processes due rows once (useful for deterministic unit tests).
func (d *Dispatcher) DrainDueOnce(ctx context.Context, topic string, limit int) int {
	if d == nil || d.outbox == nil {
		return 0
	}
	rows, err := d.outbox.ClaimDue(ctx, topic, d.cfg.WorkerID+":drain", limit, defaultClaimLeaseMs)
	if err != nil {
		return 0
	}
	for _, row := range rows {
		d.processRow(ctx, row)
	}
	d.recordBacklogGauge(ctx, topic)
	return len(rows)
}

func (d *Dispatcher) runFastPath(ctx context.Context) {
	defer d.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case firstID := <-d.notifyCh:
			ids := []int64{firstID}
		drainLoop:
			for len(ids) < 32 {
				select {
				case more := <-d.notifyCh:
					ids = append(ids, more)
				default:
					break drainLoop
				}
			}
			rows, err := d.outbox.ClaimByIDs(ctx, ids, d.cfg.WorkerID+":fast", defaultClaimLeaseMs)
			if err != nil {
				continue
			}
			topics := make(map[string]struct{}, 2)
			for _, r := range rows {
				topics[r.Topic] = struct{}{}
				d.processRow(ctx, r)
			}
			for topic := range topics {
				d.recordBacklogGauge(ctx, topic)
			}
		}
	}
}

func (d *Dispatcher) runTopicPoller(ctx context.Context, topic, workerID string, recordGauge bool) {
	defer d.wg.Done()
	ticker := time.NewTicker(d.cfg.PollInterval)
	defer ticker.Stop()
	for {
		if recordGauge {
			d.recordBacklogGauge(ctx, topic)
		}
		rows, err := d.outbox.ClaimDue(ctx, topic, workerID, 32, defaultClaimLeaseMs)
		if err == nil && len(rows) > 0 {
			for _, r := range rows {
				if ctx.Err() != nil {
					return
				}
				d.processRow(ctx, r)
			}
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (d *Dispatcher) processRow(ctx context.Context, row store.OutboxRow) {
	switch row.Topic {
	case contracts.OutboxTopicCMAWebhook:
		d.deliverCMAWebhook(ctx, row)
	case contracts.OutboxTopicUsageReport:
		d.deliverUsageReport(ctx, row)
	default:
		_, _ = d.outbox.RescheduleOrFinalize(ctx, row.ID, row.Topic, row.Attempts+1, d.nowMs()+60_000, 10)
	}
}

func backoffDelayMs(attempt int) int64 {
	if attempt <= 1 {
		return 1000
	}
	if attempt == 2 {
		return 4000
	}
	return 15_000
}

func (d *Dispatcher) deliverCMAWebhook(ctx context.Context, row store.OutboxRow) {
	var p store.CMAWebhookOutboxPayload
	if err := json.Unmarshal(row.PayloadJSON, &p); err != nil {
		_ = d.outbox.DeleteByID(ctx, row.ID)
		return
	}
	if d.endpoints == nil {
		_ = d.outbox.DeleteByID(ctx, row.ID)
		return
	}
	_, key, targetURL, epStatus, err := d.endpoints.OpenSecret(ctx, p.GroupID, p.EndpointID)
	if err != nil {
		var nf *store.ResourceNotFoundError
		if errors.As(err, &nf) {
			_ = d.outbox.DeleteByID(ctx, row.ID)
			return
		}
		_, _ = d.outbox.RescheduleOrFinalize(ctx, row.ID, row.Topic, row.Attempts+1, d.nowMs()+backoffDelayMs(row.Attempts+1), defaultCMAMaxAttempts)
		return
	}
	if epStatus != contracts.WebhookStatusEnabled {
		_ = d.outbox.DeleteByID(ctx, row.ID)
		return
	}

	tsSec := d.nowSec()
	sig := SignStandardWebhook(p.EventID, tsSec, p.EventJSON, key)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(p.EventJSON))
	if err != nil {
		_ = d.endpoints.Disable(ctx, p.GroupID, p.EndpointID, "ssrf_blocked")
		_ = d.outbox.DeleteByID(ctx, row.ID)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(contracts.HeaderWebhookID, p.EventID)
	req.Header.Set(contracts.HeaderWebhookTimestamp, strconv.FormatInt(tsSec, 10))
	req.Header.Set(contracts.HeaderWebhookSignature, sig)

	resp, err := d.webhookClient.Do(req)
	if err != nil {
		if errors.Is(err, errSSRFBlocked) {
			_ = d.endpoints.Disable(ctx, p.GroupID, p.EndpointID, "ssrf_blocked")
			_ = d.outbox.DeleteByID(ctx, row.ID)
			return
		}
		nextAttempt := row.Attempts + 1
		_, _ = d.endpoints.RecordDeliveryFailure(ctx, p.GroupID, p.EndpointID, d.nowMs(), d.cfg.MaxConsecFailMs)
		movedState, _ := d.outbox.RescheduleOrFinalize(ctx, row.ID, row.Topic, nextAttempt, d.nowMs()+backoffDelayMs(nextAttempt), defaultCMAMaxAttempts)
		if movedState == "dlq" && d.cfg.Telemetry != nil && d.cfg.Telemetry.Metrics != nil {
			d.cfg.Telemetry.Metrics.OutboxDLQTotal.Inc(row.Topic)
		}
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_ = d.endpoints.Disable(ctx, p.GroupID, p.EndpointID, "redirect_3xx")
		_ = d.outbox.DeleteByID(ctx, row.ID)
		return
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_ = d.endpoints.RecordDeliverySuccess(ctx, p.GroupID, p.EndpointID)
		_ = d.outbox.DeleteByID(ctx, row.ID)
		return
	}

	nextAttempt := row.Attempts + 1
	disabled, _ := d.endpoints.RecordDeliveryFailure(ctx, p.GroupID, p.EndpointID, d.nowMs(), d.cfg.MaxConsecFailMs)
	if disabled {
		_ = d.outbox.DeleteByID(ctx, row.ID)
		return
	}
	movedState, _ := d.outbox.RescheduleOrFinalize(ctx, row.ID, row.Topic, nextAttempt, d.nowMs()+backoffDelayMs(nextAttempt), defaultCMAMaxAttempts)
	if movedState == "dlq" && d.cfg.Telemetry != nil && d.cfg.Telemetry.Metrics != nil {
		d.cfg.Telemetry.Metrics.OutboxDLQTotal.Inc(row.Topic)
	}
}

func (d *Dispatcher) exportUsageHTTP(ctx context.Context, payload store.UsageOutboxPayload) error {
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.cfg.UsageExporterURL, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", payload.IdempotencyKey)
	for k, v := range d.cfg.UsageExporterHeaders {
		req.Header.Set(k, v)
	}
	resp, err := d.usageClient.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("usage exporter returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (d *Dispatcher) deliverUsageReport(ctx context.Context, row store.OutboxRow) {
	if d.usageExporterFn == nil {
		_, _ = d.outbox.RescheduleOrFinalize(ctx, row.ID, row.Topic, row.Attempts+1, d.nowMs()+backoffDelayMs(row.Attempts+1), defaultUsageMaxAttempts)
		return
	}
	var payload store.UsageOutboxPayload
	if err := json.Unmarshal(row.PayloadJSON, &payload); err != nil {
		_, _ = d.outbox.RescheduleOrFinalize(ctx, row.ID, row.Topic, defaultUsageMaxAttempts, 0, defaultUsageMaxAttempts)
		return
	}
	if err := d.usageExporterFn.ExportUsage(ctx, payload); err == nil {
		_ = d.outbox.DeleteByID(ctx, row.ID)
		return
	}
	nextAttempt := row.Attempts + 1
	movedState, _ := d.outbox.RescheduleOrFinalize(ctx, row.ID, row.Topic, nextAttempt, d.nowMs()+backoffDelayMs(nextAttempt), defaultUsageMaxAttempts)
	if movedState == "dlq" && d.cfg.Telemetry != nil && d.cfg.Telemetry.Metrics != nil {
		d.cfg.Telemetry.Metrics.OutboxDLQTotal.Inc(row.Topic)
	}
}


func (d *Dispatcher) recordBacklogGauge(ctx context.Context, topic string) {
	if d == nil || d.outbox == nil || d.cfg.Telemetry == nil || d.cfg.Telemetry.Metrics == nil {
		return
	}
	if cnt, err := d.outbox.CountPendingByTopic(ctx, topic); err == nil {
		d.cfg.Telemetry.Metrics.OutboxBacklogRows.Set(float64(cnt), topic)
	}
}
