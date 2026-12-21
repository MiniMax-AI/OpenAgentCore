package dispatcher

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
)

// RemoteWorkQueue talks exclusively to Control Plane's JSON-RPC endpoint so decoupled Dispatchers
// (Modes B/C/D) operate with zero direct MySQL credentials or network path.
type RemoteWorkQueue struct {
	RPCURL     string
	AuthToken  string
	HTTPClient *http.Client
}

func NewRemoteWorkQueue(rpcURL, authToken string, client *http.Client) *RemoteWorkQueue {
	if client == nil {
		client = &http.Client{Timeout: 45 * time.Second}
	}
	return &RemoteWorkQueue{
		RPCURL:     strings.TrimSpace(rpcURL),
		AuthToken:  strings.TrimSpace(authToken),
		HTTPClient: client,
	}
}

type remoteRPCRequest struct {
	JSONRPC   string `json:"jsonrpc"`
	ID        int64  `json:"id"`
	Method    string `json:"method"`
	Params    []any  `json:"params"`
	RequestID string `json:"request_id,omitempty"`
}

type remoteRPCResponse struct {
	JSONRPC string                  `json:"jsonrpc"`
	ID      json.RawMessage         `json:"id"`
	Result  json.RawMessage         `json:"result,omitempty"`
	Error   *contracts.JSONRPCError `json:"error,omitempty"`
}

func newRPCRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "rq_" + hex.EncodeToString(b[:])
}

func (q *RemoteWorkQueue) callRPC(ctx context.Context, method string, requestID string, params ...any) (json.RawMessage, error) {
	if q.RPCURL == "" {
		return nil, fmt.Errorf("remote work queue rpc URL is empty")
	}
	if params == nil {
		params = []any{}
	}
	bodyBytes, err := json.Marshal(remoteRPCRequest{
		JSONRPC:   "2.0",
		ID:        1,
		Method:    method,
		Params:    params,
		RequestID: requestID,
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, q.RPCURL, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if q.AuthToken != "" {
		req.Header.Set("Authorization", "Bearer "+q.AuthToken)
	}
	if tp := telemetry.TraceparentFromContext(ctx); tp != "" {
		req.Header.Set("traceparent", tp)
	}
	resp, err := q.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("rpc %s HTTP %d: %s", method, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var rpcResp remoteRPCResponse
	if err := json.Unmarshal(raw, &rpcResp); err != nil {
		return nil, fmt.Errorf("decode rpc %s response: %w", method, err)
	}
	if rpcResp.Error != nil {
		// Other store errors share this code. Only the named error fences a lease.
		var data contracts.OwnershipLostErrorData
		if rpcResp.Error.Code == contracts.JSONRPCCodeOwnershipLost && json.Unmarshal(rpcResp.Error.Data, &data) == nil && data.Name == "OwnershipLostError" {
			return nil, fmt.Errorf("rpc %s: %w: %s", method, contracts.ErrOwnershipLost, rpcResp.Error.Message)
		}
		return nil, fmt.Errorf("rpc %s error (%d): %s", method, rpcResp.Error.Code, rpcResp.Error.Message)
	}
	return rpcResp.Result, nil
}

func (q *RemoteWorkQueue) Poll(ctx context.Context, owner string, blockMs, reclaimOlderThanMs, handoffWaitMs int64) (*contracts.WorkItem, error) {
	return q.pollInternal(ctx, owner, blockMs, reclaimOlderThanMs, handoffWaitMs, nil)
}

func (q *RemoteWorkQueue) PollScoped(ctx context.Context, owner string, blockMs, reclaimOlderThanMs, handoffWaitMs int64, scope contracts.WorkPollScope) (*contracts.WorkItem, error) {
	return q.pollInternal(ctx, owner, blockMs, reclaimOlderThanMs, handoffWaitMs, &scope)
}

func (q *RemoteWorkQueue) pollInternal(ctx context.Context, owner string, blockMs, reclaimOlderThanMs, handoffWaitMs int64, scope *contracts.WorkPollScope) (*contracts.WorkItem, error) {
	payload := map[string]any{
		"owner":              owner,
		"blockMs":            blockMs,
		"reclaimOlderThanMs": reclaimOlderThanMs,
		"handoffWaitMs":      handoffWaitMs,
	}
	if scope != nil {
		payload["scope"] = scope
	}
	raw, err := q.callRPC(ctx, "queue.poll", "", payload)
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, nil
	}
	var item contracts.WorkItem
	if err := json.Unmarshal(raw, &item); err != nil {
		return nil, err
	}
	return &item, nil
}

func (q *RemoteWorkQueue) Beat(ctx context.Context, owner string, scope contracts.WorkPollScope) error {
	_, err := q.callRPC(ctx, "queue.beat", "", owner, scope)
	return err
}

func (q *RemoteWorkQueue) Ack(ctx context.Context, workID, owner string) error {
	_, err := q.callRPC(ctx, "queue.ack", newRPCRequestID(), workID, owner)
	return err
}

func (q *RemoteWorkQueue) Heartbeat(ctx context.Context, workID, token string, leaseMs int64) (bool, contracts.WorkState, error) {
	return false, "", errors.New("RemoteWorkQueue does not expose worker lease Heartbeat")
}

func (q *RemoteWorkQueue) Stop(ctx context.Context, workID, token string) (bool, error) {
	raw, err := q.callRPC(ctx, "queue.stop", newRPCRequestID(), workID, token)
	if err != nil {
		return false, err
	}
	var stopped bool
	if len(raw) > 0 && string(raw) != "null" {
		_ = json.Unmarshal(raw, &stopped)
	}
	return stopped, nil
}

// Fail satisfies contracts.WorkFailer over HTTP JSON-RPC.
func (q *RemoteWorkQueue) Fail(ctx context.Context, workID, token, reason string) error {
	_, err := q.callRPC(ctx, "queue.fail", newRPCRequestID(), workID, token, reason)
	return err
}

// SandboxSecrets implements contracts.SandboxSecretReader.
func (q *RemoteWorkQueue) SandboxSecrets(ctx context.Context, sessionID string, generation int64) ([]contracts.SandboxSecretSpec, error) {
	raw, err := q.callRPC(ctx, "queue.secrets", "", sessionID, generation)
	if err != nil {
		return nil, err
	}
	var out []contracts.SandboxSecretSpec
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (q *RemoteWorkQueue) Sweep(ctx context.Context, nowMs int64) ([]string, error) {
	return nil, errors.New("RemoteWorkQueue does not expose Sweep")
}

func (q *RemoteWorkQueue) Inspect(ctx context.Context, sessionIDs []string) ([]contracts.WorkInspection, error) {
	if len(sessionIDs) == 0 {
		return nil, nil
	}
	raw, err := q.callRPC(ctx, "queue.inspect", "", sessionIDs)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var out []contracts.WorkInspection
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (q *RemoteWorkQueue) PendingDeletes(ctx context.Context, limit int) ([]contracts.PendingVolumeDelete, error) {
	raw, err := q.callRPC(ctx, "queue.pendingDeletes", "", limit)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var out []contracts.PendingVolumeDelete
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (q *RemoteWorkQueue) PendingDeletesScoped(ctx context.Context, limit int, scope contracts.WorkPollScope) ([]contracts.PendingVolumeDelete, error) {
	raw, err := q.callRPC(ctx, "queue.pendingDeletes", "", limit, scope)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var out []contracts.PendingVolumeDelete
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (q *RemoteWorkQueue) ConfirmDeleted(ctx context.Context, sessionID string) error {
	_, err := q.callRPC(ctx, "queue.confirmDeleted", newRPCRequestID(), sessionID)
	return err
}

// ClaimBuild and ReportBuild satisfy contracts.EnvironmentBuildQueue over HTTP JSON-RPC.
func (q *RemoteWorkQueue) ClaimBuild(ctx context.Context, owner string, scope contracts.WorkPollScope) (*contracts.EnvironmentBuildJob, error) {
	raw, err := q.callRPC(ctx, "build.claim", newRPCRequestID(), owner, scope)
	if err != nil {
		return nil, err
	}
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var job contracts.EnvironmentBuildJob
	if err := json.Unmarshal(raw, &job); err != nil {
		return nil, err
	}
	return &job, nil
}

func (q *RemoteWorkQueue) ReportBuild(ctx context.Context, report contracts.EnvironmentBuildReport) (bool, error) {
	raw, err := q.callRPC(ctx, "build.report", newRPCRequestID(), report)
	if err != nil {
		return false, err
	}
	var held bool
	if err := json.Unmarshal(raw, &held); err != nil {
		return false, err
	}
	return held, nil
}

// ReportDegradedRebuild satisfies dispatcher.RebuildReporter over HTTP JSON-RPC.
func (q *RemoteWorkQueue) ReportDegradedRebuild(ctx context.Context, sessionID string, generation int64, detail string) error {
	_, err := q.callRPC(ctx, "work.reportDegradedRebuild", newRPCRequestID(), map[string]any{
		"session_id": sessionID,
		"generation": generation,
		"detail":     detail,
	})
	return err
}

// SyncFromSession satisfies dispatcher.MemorySyncer over HTTP JSON-RPC.
func (q *RemoteWorkQueue) SyncFromSession(ctx context.Context, groupID, sessionID, storeID string, observed map[string]string, preservePaths ...map[string]struct{}) error {
	var preserve []string
	if len(preservePaths) > 0 && len(preservePaths[0]) > 0 {
		preserve = make([]string, 0, len(preservePaths[0]))
		for p := range preservePaths[0] {
			preserve = append(preserve, p)
		}
	}
	_, err := q.callRPC(ctx, "memory.syncFromSession", newRPCRequestID(), map[string]any{
		"group_id":       groupID,
		"session_id":     sessionID,
		"store_id":       storeID,
		"observed":       observed,
		"preserve_paths": preserve,
	})
	return err
}

var (
	_ contracts.ScopedWorkQueue       = (*RemoteWorkQueue)(nil)
	_ contracts.EnvironmentBuildQueue = (*RemoteWorkQueue)(nil)
)
