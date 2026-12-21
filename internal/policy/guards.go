package policy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

const (
	ActionSessionCreate    = "session.create"
	ActionSessionSendInput = "session.send_input"

	FailModeClosed = "closed"
	FailModeOpen   = "open"
)

// GuardCommand describes a control-plane mutation subject to admission guards.
type GuardCommand struct {
	GroupID    string            `json:"group_id"`
	Action     string            `json:"action"`
	Attributes map[string]string `json:"attributes,omitempty"`
}

// GuardDecision mirrors doc §Contract-4 1B admission response.
type GuardDecision struct {
	Allow      bool                      `json:"allow"`
	Status     int                       `json:"status,omitempty"`
	TTLSeconds int                       `json:"ttl_seconds,omitempty"`
	Error      *contracts.APIErrorDetail `json:"error,omitempty"`
}

// Guard is the single-method admission SPI invoked by the control-plane guard chain.
type Guard interface {
	Check(ctx context.Context, cmd GuardCommand) (*GuardDecision, error)
}

// GuardFunc adapts a plain function to Guard.
type GuardFunc func(ctx context.Context, cmd GuardCommand) (*GuardDecision, error)

func (f GuardFunc) Check(ctx context.Context, cmd GuardCommand) (*GuardDecision, error) {
	return f(ctx, cmd)
}

// GuardEntry binds a Guard implementation to action filters, host singleflight caching, and fail mode.
type GuardEntry struct {
	Name     string
	On       []string
	CacheTTL time.Duration
	FailMode string
	Guard    Guard
}

type flightCall struct {
	wg  sync.WaitGroup
	val any
	err error
}

type singleFlight struct {
	mu sync.Mutex
	m  map[string]*flightCall
}

func (g *singleFlight) Do(key string, fn func() (any, error)) (any, error) {
	g.mu.Lock()
	if g.m == nil {
		g.m = make(map[string]*flightCall)
	}
	if c, ok := g.m[key]; ok {
		g.mu.Unlock()
		c.wg.Wait()
		return c.val, c.err
	}
	c := &flightCall{}
	c.wg.Add(1)
	g.m[key] = c
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(g.m, key)
		g.mu.Unlock()
		c.wg.Done()
	}()
	c.val, c.err = fn()
	return c.val, c.err
}

type cachedDecision struct {
	decision  *GuardDecision
	expiresAt time.Time
}

// guardCacheKey identifies the complete command seen by a guard. Attributes
// can carry principal or request-scoped policy inputs, so two commands with
// the same group and action must not share a cached or in-flight decision.
func guardCacheKey(index int, cmd GuardCommand) string {
	payload := struct {
		Index      int               `json:"index"`
		GroupID    string            `json:"group_id"`
		Action     string            `json:"action"`
		Attributes map[string]string `json:"attributes"`
	}{
		Index: index, GroupID: cmd.GroupID, Action: cmd.Action, Attributes: cmd.Attributes,
	}
	encoded, _ := json.Marshal(payload)
	return string(encoded)
}

// GuardChain evaluates ordered admission guards with action filtering, singleflight TTL caching, and fail_mode.
type GuardChain struct {
	entries []GuardEntry
	sf      singleFlight
	mu      sync.RWMutex
	cache   map[string]cachedDecision
	clock   func() time.Time
}

// NewGuardChain constructs a GuardChain; an empty slice is valid and zero-overhead for self-hosting.
func NewGuardChain(entries []GuardEntry, clock ...func() time.Time) *GuardChain {
	clk := time.Now
	if len(clock) > 0 && clock[0] != nil {
		clk = clock[0]
	}
	cp := make([]GuardEntry, len(entries))
	copy(cp, entries)
	for i := range cp {
		if cp[i].FailMode == "" {
			cp[i].FailMode = FailModeClosed
		}
		if cp[i].Name == "" {
			cp[i].Name = fmt.Sprintf("guard_%d", i)
		}
	}
	return &GuardChain{
		entries: cp,
		cache:   make(map[string]cachedDecision),
		clock:   clk,
	}
}

// Check runs every guard whose `On` filter matches cmd.Action (empty `On` matches all actions).
func (c *GuardChain) Check(ctx context.Context, cmd GuardCommand) *PolicyError {
	if c == nil || len(c.entries) == 0 {
		return nil
	}
	now := c.clock()
	for idx, entry := range c.entries {
		if entry.Guard == nil {
			continue
		}
		if len(entry.On) > 0 && !slices.Contains(entry.On, cmd.Action) {
			continue
		}
		key := guardCacheKey(idx, cmd)
		var dec *GuardDecision
		var err error

		if entry.CacheTTL > 0 {
			c.mu.RLock()
			hit, ok := c.cache[key]
			c.mu.RUnlock()
			if ok && now.Before(hit.expiresAt) {
				dec = hit.decision
			}
		}

		if dec == nil {
			res, fErr := c.sf.Do(key, func() (any, error) {
				d, callErr := entry.Guard.Check(ctx, cmd)
				if callErr != nil {
					return nil, callErr
				}
				if d == nil {
					d = &GuardDecision{Allow: true}
				}
				if entry.CacheTTL > 0 && (d.Allow || d.TTLSeconds > 0) {
					ttl := entry.CacheTTL
					if d.TTLSeconds > 0 {
						rt := time.Duration(d.TTLSeconds) * time.Second
						if rt < ttl {
							ttl = rt
						}
					}
					if ttl > 0 {
						nowWrite := c.clock()
						c.mu.Lock()
						if len(c.cache) >= 256 {
							for k, v := range c.cache {
								if !nowWrite.Before(v.expiresAt) {
									delete(c.cache, k)
								}
							}
							for len(c.cache) >= 1024 {
								for k := range c.cache {
									delete(c.cache, k)
									break
								}
							}
						}
						c.cache[key] = cachedDecision{decision: d, expiresAt: nowWrite.Add(ttl)}
						c.mu.Unlock()
					}
				}
				return d, nil
			})
			err = fErr
			if err == nil && res != nil {
				dec = res.(*GuardDecision)
			}
		}

		if err != nil {
			if strings.EqualFold(entry.FailMode, FailModeOpen) {
				continue
			}
			return &PolicyError{
				Status: http.StatusServiceUnavailable,
				APIError: contracts.APIErrorEnvelope{
					Type: "error",
					Error: contracts.APIErrorDetail{
						Type:    contracts.ErrorTypeAPI,
						Code:    "guard_unavailable",
						Message: fmt.Sprintf("Admission guard %q unavailable.", entry.Name),
					},
				},
			}
		}
		if dec != nil && !dec.Allow {
			st := dec.Status
			if st < 400 || st > 599 {
				st = http.StatusPaymentRequired
			}
			body := contracts.APIErrorDetail{
				Type:    contracts.ErrorTypeInsufficientBalance,
				Code:    "insufficient_balance",
				Message: "Request blocked by admission guard.",
			}
			if dec.Error != nil {
				if dec.Error.Type != "" {
					body.Type = dec.Error.Type
				}
				if dec.Error.Code != "" {
					body.Code = dec.Error.Code
				}
				if dec.Error.Message != "" {
					body.Message = dec.Error.Message
				}
			}
			return &PolicyError{
				Status: st,
				APIError: contracts.APIErrorEnvelope{
					Type:  "error",
					Error: body,
				},
			}
		}
	}
	return nil
}

// HTTPGuard calls an external admission endpoint over http://, https://, or unix:// socket.
type HTTPGuard struct {
	targetURL string
	initErr   error
	client    *http.Client
}

// NewHTTPGuard constructs a built-in `use: http` guard.
// Supports `http://...`, `https://...`, or `unix:///path/to.sock|/request/path`.
func NewHTTPGuard(endpointURL string, timeout time.Duration) *HTTPGuard {
	target, client, err := configureHTTPOrUnixClient(endpointURL, timeout, "/check")
	return &HTTPGuard{
		targetURL: target,
		initErr:   err,
		client:    client,
	}
}

func (g *HTTPGuard) Check(ctx context.Context, cmd GuardCommand) (*GuardDecision, error) {
	if g == nil {
		return &GuardDecision{Allow: true}, nil
	}
	if g.initErr != nil {
		return nil, g.initErr
	}
	bodyBytes, err := json.Marshal(cmd)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.targetURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := g.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
	if err != nil {
		return nil, err
	}
	if (resp.StatusCode >= 300 && resp.StatusCode < 400) || resp.StatusCode >= 500 {
		return nil, fmt.Errorf("guard HTTP %d", resp.StatusCode)
	}
	var dec GuardDecision
	if err := json.Unmarshal(raw, &dec); err != nil {
		return nil, fmt.Errorf("decode guard response HTTP %d: %w", resp.StatusCode, err)
	}
	if resp.StatusCode >= 400 && dec.Status == 0 {
		dec.Status = resp.StatusCode
	}
	if resp.StatusCode >= 400 {
		dec.Allow = false
	}
	return &dec, nil
}

// IsBrakeOnlyBatch enforces the hardcoded brake exemption rule:
// returns true iff the POST /sessions/{id}/events body parses as a non-empty batch containing
// ONLY `user.interrupt` and/or `user.tool_confirmation` with `result == "deny"`.
// Brake-only batches and DELETE /sessions/{id} MUST unconditionally bypass limits and guards[].
func IsBrakeOnlyBatch(rawBody []byte) bool {
	var body struct {
		Events []json.RawMessage `json:"events"`
	}
	if err := json.Unmarshal(rawBody, &body); err != nil || len(body.Events) == 0 {
		return false
	}
	for _, rawEv := range body.Events {
		var ev struct {
			Type   string `json:"type"`
			Result string `json:"result"`
		}
		if err := json.Unmarshal(rawEv, &ev); err != nil {
			return false
		}
		switch ev.Type {
		case "user.interrupt":
			continue
		case "user.tool_confirmation":
			if ev.Result != "deny" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Engine bundles built-in limits and extensible guards[] with hardcoded brake exemption.
type Engine struct {
	Limits         *Limiter
	Guards         *GuardChain
	SafetyReviewer SafetyReviewer
}

// EnforceSessionCreate runs Checkpoint 1 (QPS -> running session cap -> guards[session.create]).
func (e *Engine) EnforceSessionCreate(ctx context.Context, groupID string, quota *QuotaOverride, attrs map[string]string) *PolicyError {
	if e == nil {
		return nil
	}
	if err := e.Limits.CheckQPS(groupID, quota); err != nil {
		return err
	}
	if err := e.Limits.CheckRunningSessions(ctx, groupID, quota); err != nil {
		return err
	}
	return e.Guards.Check(ctx, GuardCommand{
		GroupID:    groupID,
		Action:     ActionSessionCreate,
		Attributes: attrs,
	})
}

// EnforceSessionSendInput runs Checkpoint 2 unless the request is brake-only (user.interrupt / deny).
func (e *Engine) EnforceSessionSendInput(ctx context.Context, groupID string, rawEventsBody []byte, sessionAlreadyActive bool, quota *QuotaOverride, attrs map[string]string) *PolicyError {
	if e == nil || IsBrakeOnlyBatch(rawEventsBody) {
		return nil
	}
	if err := e.Limits.CheckQPS(groupID, quota); err != nil {
		return err
	}
	if !sessionAlreadyActive {
		if err := e.Limits.CheckRunningSessions(ctx, groupID, quota); err != nil {
			return err
		}
	}
	return e.Guards.Check(ctx, GuardCommand{
		GroupID:    groupID,
		Action:     ActionSessionSendInput,
		Attributes: attrs,
	})
}

// AcquireSSE enforces concurrent SSE limits per session.
func (e *Engine) AcquireSSE(sessionID string) (func(), *PolicyError) {
	if e == nil || e.Limits == nil {
		return func() {}, nil
	}
	return e.Limits.AcquireSSE(sessionID)
}

// CheckStorageUpload enforces per-file and per-group storage limits.
func (e *Engine) CheckStorageUpload(ctx context.Context, groupID string, incomingBytes int64) *PolicyError {
	if e == nil || e.Limits == nil {
		return nil
	}
	return e.Limits.CheckStorageUpload(ctx, groupID, incomingBytes)
}
