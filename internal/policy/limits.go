package policy

import (
	"context"
	"fmt"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// QuotaOverride optionally overrides default QPS or running-session caps per request/principal.
type QuotaOverride struct {
	QPS                *float64 `json:"qps,omitempty"`
	MaxRunningSessions *int     `json:"max_running_sessions,omitempty"`
}

// LimitsConfig configures built-in control-plane rate, concurrency, SSE, and storage caps.
type LimitsConfig struct {
	DefaultQPS              float64
	DefaultBurst            int
	MaxRunningSessions      int
	MaxConcurrentSSE        int
	MaxStorageBytesPerGroup int64
	MaxFileBytes            int64
	RunningSessionCounter   func(ctx context.Context, groupID string) (int, error)
	GroupStorageBytesFunc   func(ctx context.Context, groupID string) (int64, error)
	Clock                   func() time.Time
}

// PolicyError carries a CMA-compatible HTTP error response returned directly by policy enforcement.
type PolicyError struct {
	Status            int
	RetryAfterSeconds int
	APIError          contracts.APIErrorEnvelope
}

func (e *PolicyError) Error() string {
	return fmt.Sprintf("HTTP %d (%s/%s): %s", e.Status, e.APIError.Error.Type, e.APIError.Error.Code, e.APIError.Error.Message)
}

type tokenBucket struct {
	tokens   float64
	lastTime time.Time
	rate     float64
	burst    float64
}

// Limiter enforces built-in QPS token buckets, running session concurrency, SSE streams, and storage quotas.
type Limiter struct {
	cfg       LimitsConfig
	mu        sync.Mutex
	buckets   map[string]*tokenBucket
	sseActive map[string]int
}

// NewLimiter constructs a Limiter with the supplied configuration.
func NewLimiter(cfg LimitsConfig) *Limiter {
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	return &Limiter{
		cfg:       cfg,
		buckets:   make(map[string]*tokenBucket),
		sseActive: make(map[string]int),
	}
}

// CheckQPS checks and consumes 1 token from the group's token bucket.
func (l *Limiter) CheckQPS(groupID string, quota *QuotaOverride) *PolicyError {
	if l == nil {
		return nil
	}
	qps := l.cfg.DefaultQPS
	if quota != nil && quota.QPS != nil && *quota.QPS >= 0 {
		qps = *quota.QPS
	}
	if qps <= 0 {
		return nil
	}
	burst := float64(l.cfg.DefaultBurst)
	if burst <= 0 || (quota != nil && quota.QPS != nil) {
		burst = math.Max(1, math.Ceil(qps))
	}

	now := l.cfg.Clock()
	l.mu.Lock()
	defer l.mu.Unlock()

	if len(l.buckets) > 4096 {
		for k, b := range l.buckets {
			if now.Sub(b.lastTime) > 10*time.Minute {
				delete(l.buckets, k)
			}
		}
	}

	b, ok := l.buckets[groupID]
	if !ok {
		b = &tokenBucket{tokens: burst, lastTime: now, rate: qps, burst: burst}
		l.buckets[groupID] = b
	} else {
		elapsed := now.Sub(b.lastTime).Seconds()
		if elapsed > 0 {
			b.tokens = math.Min(burst, b.tokens+elapsed*qps)
			b.lastTime = now
		}
		b.rate = qps
		b.burst = burst
	}
	if b.tokens >= 1.0 {
		b.tokens -= 1.0
		return nil
	}
	waitSec := int(math.Ceil((1.0 - b.tokens) / qps))
	if waitSec < 1 {
		waitSec = 1
	}
	return &PolicyError{
		Status:            http.StatusTooManyRequests,
		RetryAfterSeconds: waitSec,
		APIError: contracts.APIErrorEnvelope{
			Type: "error",
			Error: contracts.APIErrorDetail{
				Type:    contracts.ErrorTypeRateLimit,
				Code:    "rate_limit_exceeded",
				Message: fmt.Sprintf("Request rate limit exceeded for workspace %s.", groupID),
			},
		},
	}
}

// CheckRunningSessions checks the authoritative active running-session count against the workspace cap.
func (l *Limiter) CheckRunningSessions(ctx context.Context, groupID string, quota *QuotaOverride) *PolicyError {
	if l == nil || l.cfg.RunningSessionCounter == nil {
		return nil
	}
	limit := l.cfg.MaxRunningSessions
	if quota != nil && quota.MaxRunningSessions != nil {
		limit = *quota.MaxRunningSessions
	}
	if limit <= 0 {
		return nil
	}
	cur, err := l.cfg.RunningSessionCounter(ctx, groupID)
	if err != nil {
		return &PolicyError{
			Status: http.StatusServiceUnavailable,
			APIError: contracts.APIErrorEnvelope{
				Type: "error",
				Error: contracts.APIErrorDetail{
					Type:    contracts.ErrorTypeAPI,
					Code:    "quota_check_unavailable",
					Message: "Failed to verify concurrent running session quota.",
				},
			},
		}
	}
	if cur >= limit {
		return &PolicyError{
			Status:            http.StatusTooManyRequests,
			RetryAfterSeconds: 5,
			APIError: contracts.APIErrorEnvelope{
				Type: "error",
				Error: contracts.APIErrorDetail{
					Type:    contracts.ErrorTypeRateLimit,
					Code:    "max_running_sessions_exceeded",
					Message: fmt.Sprintf("Workspace %s reached maximum concurrent running sessions limit (%d).", groupID, limit),
				},
			},
		}
	}
	return nil
}

// AcquireSSE tracks active SSE subscriptions per session and enforces MaxConcurrentSSE.
func (l *Limiter) AcquireSSE(sessionID string) (func(), *PolicyError) {
	if l == nil || l.cfg.MaxConcurrentSSE <= 0 {
		return func() {}, nil
	}
	l.mu.Lock()
	cur := l.sseActive[sessionID]
	if cur >= l.cfg.MaxConcurrentSSE {
		l.mu.Unlock()
		return nil, &PolicyError{
			Status:            http.StatusTooManyRequests,
			RetryAfterSeconds: 2,
			APIError: contracts.APIErrorEnvelope{
				Type: "error",
				Error: contracts.APIErrorDetail{
					Type:    contracts.ErrorTypeRateLimit,
					Code:    "max_sse_connections_exceeded",
					Message: fmt.Sprintf("Session %s reached maximum concurrent SSE streams (%d).", sessionID, l.cfg.MaxConcurrentSSE),
				},
			},
		}
	}
	l.sseActive[sessionID] = cur + 1
	l.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			l.mu.Lock()
			if v := l.sseActive[sessionID]; v <= 1 {
				delete(l.sseActive, sessionID)
			} else {
				l.sseActive[sessionID] = v - 1
			}
			l.mu.Unlock()
		})
	}, nil
}

// CheckStorageUpload validates per-file size (413) and total workspace storage quota (429).
func (l *Limiter) CheckStorageUpload(ctx context.Context, groupID string, incomingBytes int64) *PolicyError {
	if l == nil {
		return nil
	}
	if l.cfg.MaxFileBytes > 0 && incomingBytes > l.cfg.MaxFileBytes {
		return &PolicyError{
			Status: http.StatusRequestEntityTooLarge,
			APIError: contracts.APIErrorEnvelope{
				Type: "error",
				Error: contracts.APIErrorDetail{
					Type:    contracts.ErrorTypeInvalidRequest,
					Code:    "file_too_large",
					Message: fmt.Sprintf("Uploaded file size (%d bytes) exceeds limit (%d bytes).", incomingBytes, l.cfg.MaxFileBytes),
				},
			},
		}
	}
	if l.cfg.MaxStorageBytesPerGroup > 0 && l.cfg.GroupStorageBytesFunc != nil {
		used, err := l.cfg.GroupStorageBytesFunc(ctx, groupID)
		if err != nil {
			return &PolicyError{
				Status: http.StatusServiceUnavailable,
				APIError: contracts.APIErrorEnvelope{
					Type: "error",
					Error: contracts.APIErrorDetail{
						Type:    contracts.ErrorTypeAPI,
						Code:    "storage_quota_unavailable",
						Message: "Failed to verify workspace storage quota.",
					},
				},
			}
		}
		if used+incomingBytes > l.cfg.MaxStorageBytesPerGroup {
			return &PolicyError{
				Status:            http.StatusTooManyRequests,
				RetryAfterSeconds: 10,
				APIError: contracts.APIErrorEnvelope{
					Type: "error",
					Error: contracts.APIErrorDetail{
						Type:    contracts.ErrorTypeRateLimit,
						Code:    "storage_quota_exceeded",
						Message: fmt.Sprintf("Workspace %s storage quota (%d bytes) exceeded.", groupID, l.cfg.MaxStorageBytesPerGroup),
					},
				},
			}
		}
	}
	return nil
}
