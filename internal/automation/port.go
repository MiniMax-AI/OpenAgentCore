package automation

import (
	"context"
	"fmt"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// InvokeError preserves HTTP admission/execution failure details so the automation
// dispatcher can apply unified failure classification (retry vs 3x 402 pause vs 4xx pause).
type InvokeError struct {
	StatusCode int
	Code       string
	Message    string
	Retryable  bool
}

func (e *InvokeError) Error() string {
	return fmt.Sprintf("session invoker error (%d %s): %s", e.StatusCode, e.Code, e.Message)
}

// SessionStatusSnapshot summarizes a session's current execution state for overlap & reply checks.
type SessionStatusSnapshot struct {
	SessionID   string
	Status      string // "running" | "idle" | "rescheduling" | "terminated"
	StopReason  string
	SettledSeq  int64
}

// ReplySummary holds extracted outbound summary content when a session settles.
type ReplySummary struct {
	Text           string
	RequiresAction bool
	ConsoleURL     string
	LastSeq        int64
}

// SessionInvokerPort is Automation's narrow dependency boundary to Session creation/input.
// Implementations must enforce full tenant policy (Limits + Guards) using the caller's stored identity.
type SessionInvokerPort interface {
	CreateSession(ctx context.Context, principal contracts.AuthPrincipal, idempotencyKey string, paramsJSON contracts.RawJSON) (sessionID string, err error)
	SendUserMessage(ctx context.Context, principal contracts.AuthPrincipal, sessionID, idempotencyKey string, msgJSON contracts.RawJSON) (eventID string, err error)
	GetSessionStatus(ctx context.Context, groupID, sessionID string) (*SessionStatusSnapshot, error)
	ReadSessionReplySummary(ctx context.Context, groupID, sessionID string, afterSeq int64) (*ReplySummary, error)
}
