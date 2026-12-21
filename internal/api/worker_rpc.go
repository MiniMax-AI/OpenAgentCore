package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

const defaultSandboxReadLimit = 500
const maxSandboxReadLimit = 2000

// How much of a file one resources.read returns.
const sessionFilePiece = 4 << 20

// SandboxOpenToolUse mirrors the SessionLog OpenToolUse record.
type SandboxOpenToolUse struct {
	ToolUseID       string            `json:"tool_use_id"`
	ThreadID        string            `json:"thread_id"`
	Name            string            `json:"name"`
	Input           contracts.RawJSON `json:"input"`
	ParentToolUseID string            `json:"parent_tool_use_id,omitempty"`
	PTCRemainingMs  *int64            `json:"ptc_remaining_ms,omitempty"`
}

// SandboxReadEvent mirrors the SessionLog SandboxEvent record.
type SandboxReadEvent struct {
	ThreadID string         `json:"thread_id"`
	Event    map[string]any `json:"event"`
}

// SandboxReadResult mirrors the SessionLog SandboxReadResult record.
type SandboxReadResult struct {
	Events      []SandboxReadEvent   `json:"events"`
	Cursors     map[string]string    `json:"cursors"`
	More        bool                 `json:"more"`
	Open        []SandboxOpenToolUse `json:"open"`
	Current     bool                 `json:"current"`
	Traceparent string               `json:"traceparent,omitempty"`
}

var workerWriteMethods = map[string]bool{
	"sandbox.submitResult": true,
	"sandbox.opResult":     true,
	"work.stop":            true,
}

// WorkerRPCServer serves ONLY SANDBOX_METHODS on its dedicated network listener,
// strictly isolated from Control-Plane Internal RPC and Public HTTP APIs.
type WorkerRPCServer struct {
	DB         *sql.DB
	Events     *store.EventStore
	Log        *store.MySQLSessionLog
	Doorbell   contracts.Doorbell
	WorkQueue  *store.MySQLWorkQueue
	WorkSecret []byte
	LeaseMs    int64
	PollWait     time.Duration
	Telemetry    *telemetry.Telemetry
	OnToolResult func(ctx context.Context, sessionID string) error
	// SandboxOpsFor reports whether the session's build serves the sandbox_ops.v1 channel. When
	// it is nil or returns false, sandbox.ops and sandbox.opResult are not served to that worker.
	SandboxOpsFor func(ctx context.Context, sessionID string) (bool, error)

	dedupe *rpcDedupeCache
}

func NewWorkerRPCServer(
	db *sql.DB,
	events *store.EventStore,
	log *store.MySQLSessionLog,
	doorbell contracts.Doorbell,
	workQueue *store.MySQLWorkQueue,
	workSecret []byte,
) *WorkerRPCServer {
	return &WorkerRPCServer{
		DB:         db,
		Events:     events,
		Log:        log,
		Doorbell:   doorbell,
		WorkQueue:  workQueue,
		WorkSecret: append([]byte(nil), workSecret...),
		LeaseMs:    contracts.DefaultWorkLeaseMs,
		PollWait:   200 * time.Millisecond,
		dedupe:     newRPCDedupeCache(),
	}
}

func (s *WorkerRPCServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
		return
	}

	rawTok := ""
	if auth := r.Header.Get("Authorization"); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
		rawTok = strings.TrimSpace(auth[7:])
	}
	claims, ok := store.VerifyWorkToken(s.WorkSecret, rawTok)
	if !ok {
		writeAPIError(w, http.StatusForbidden, contracts.NewAPIError(contracts.ErrorTypePermission, "invalid work token"))
		return
	}

	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, err.Error()))
		return
	}

	var req rpcWireRequest
	if err := json.Unmarshal(body, &req); err != nil || req.JSONRPC != "2.0" || req.Method == "" {
		id := req.ID
		if len(id) == 0 {
			id = json.RawMessage("null")
		}
		writeJSON(w, http.StatusOK, rpcWireResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error:   &contracts.JSONRPCError{Code: -32600, Message: "Invalid JSON-RPC request."},
		})
		return
	}
	if req.Params == nil {
		req.Params = []json.RawMessage{}
	}
	if len(req.ID) == 0 {
		req.ID = json.RawMessage("null")
	}

	scope := fmt.Sprintf("work:%s:%d", claims.SessionID, claims.Generation)
	if workerWriteMethods[req.Method] && req.RequestID != "" {
		key := scope + "\x00" + req.Method + "\x00" + req.RequestID
		ent, owner := s.dedupe.acquire(key)
		if !owner {
			select {
			case <-ent.done:
				rep := ent.resp
				rep.ID = req.ID
				writeJSON(w, http.StatusOK, rep)
				return
			case <-r.Context().Done():
				return
			}
		}
		reqCtx := r.Context()
		if tp := strings.TrimSpace(r.Header.Get("traceparent")); tp != "" {
			if sc, ok := telemetry.ParseTraceparent(tp); ok {
				reqCtx = telemetry.ContextWithSpanContext(reqCtx, sc)
			}
		}
		resp := s.execute(reqCtx, req, claims, rawTok)
		ent.resp = resp
		close(ent.done)
		writeJSON(w, http.StatusOK, resp)
		return
	}

	reqCtx := r.Context()
	if tp := strings.TrimSpace(r.Header.Get("traceparent")); tp != "" {
		if sc, ok := telemetry.ParseTraceparent(tp); ok {
			reqCtx = telemetry.ContextWithSpanContext(reqCtx, sc)
		}
	}
	resp := s.execute(reqCtx, req, claims, rawTok)
	writeJSON(w, http.StatusOK, resp)
}

func (s *WorkerRPCServer) execute(ctx context.Context, req rpcWireRequest, claims *store.WorkTokenClaims, rawTok string) rpcWireResponse {
	if s.Telemetry != nil && s.Telemetry.Tracer != nil {
		var wSpan *telemetry.Span
		ctx, wSpan = s.Telemetry.Tracer.StartSpan(ctx, "worker.rpc."+req.Method, "ma.session_id", claims.SessionID, "ma.work_generation", strconv.FormatInt(claims.Generation, 10))
		defer wSpan.End()
	}
	res, err := s.dispatch(ctx, req.Method, req.Params, claims, rawTok)
	if err != nil {
		var ownErr *store.OwnershipLostError
		if errors.As(err, &ownErr) && s.Telemetry != nil && s.Telemetry.Metrics != nil {
			s.Telemetry.Metrics.LeaseFenceConflict.Inc("worker")
		}
		return rpcWireResponse{JSONRPC: "2.0", ID: req.ID, Error: store.EncodeJSONRPCError(err)}
	}
	return rpcWireResponse{JSONRPC: "2.0", ID: req.ID, Result: res}
}

func (s *WorkerRPCServer) verifyWorkCurrent(ctx context.Context, claims *store.WorkTokenClaims) (bool, error) {
	ref := contracts.ThreadRef{SessionID: claims.SessionID, ThreadID: contracts.MainThreadID}
	return s.Log.Holds(ctx, ref, contracts.Ownership{
		Kind:       contracts.OwnershipWork,
		Generation: claims.Generation,
	})
}

func (s *WorkerRPCServer) dispatch(ctx context.Context, method string, params []json.RawMessage, claims *store.WorkTokenClaims, rawTok string) (any, error) {
	ref := contracts.ThreadRef{SessionID: claims.SessionID, ThreadID: contracts.MainThreadID}
	own := &contracts.Ownership{Kind: contracts.OwnershipWork, Generation: claims.Generation}
	workID := store.WorkID(claims.SessionID, claims.Generation)

	switch method {
	case "work.heartbeat":
		leaseMs := s.LeaseMs
		if leaseMs <= 0 {
			leaseMs = contracts.DefaultWorkLeaseMs
		}
		if s.WorkQueue != nil {
			ext, state, err := s.WorkQueue.Heartbeat(ctx, workID, rawTok, leaseMs)
			if err != nil {
				return nil, err
			}
			nowMs, nErr := s.Events.Now(ctx)
			if nErr != nil {
				nowMs = time.Now().UnixMilli()
			}
			return map[string]any{
				"type":           "work_heartbeat",
				"state":          string(state),
				"lease_extended": ext,
				"ttl_seconds":    leaseMs / 1000,
				"last_heartbeat": time.UnixMilli(nowMs).UTC().Format(time.RFC3339Nano),
			}, nil
		}
		return nil, &store.OwnershipLostError{Ref: ref, Detail: "work queue not configured"}

	case "work.stop":
		if s.WorkQueue != nil {
			if s.OnToolResult != nil {
				if sErr := s.OnToolResult(ctx, claims.SessionID); sErr != nil {
					return nil, sErr
				}
			}
			stopped, err := s.WorkQueue.Stop(ctx, workID, rawTok)
			if err != nil {
				return nil, err
			}
			return map[string]any{"stopped": stopped}, nil
		}
		return nil, &store.OwnershipLostError{Ref: ref, Detail: "work queue not configured"}

	// A sandbox is given the session's files when it is created. A file attached after that
	// is fetched by the worker: resources.resolve lists the files, resources.read returns
	// one piece of one of them.
	case "resources.resolve", "resources.read":
		cur, err := s.verifyWorkCurrent(ctx, claims)
		if err != nil {
			return nil, err
		}
		if !cur {
			return nil, &store.OwnershipLostError{Ref: ref, Detail: "work generation lost or lease expired"}
		}
		files, err := store.SessionFiles(ctx, s.DB, claims.SessionID)
		if err != nil {
			return nil, err
		}
		if method == "resources.resolve" {
			return append([]store.SessionFile{}, files...), nil
		}
		fileID, _ := decodeArg[string](params, 0, false)
		offset, _ := decodeArg[int64](params, 1, false)
		for _, f := range files {
			if f.FileID != fileID || offset < 0 {
				continue
			}
			blob, err := os.Open(f.StoragePath)
			if err != nil {
				return nil, err
			}
			defer blob.Close()
			piece := make([]byte, sessionFilePiece)
			n, err := blob.ReadAt(piece, offset)
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, err
			}
			return map[string]any{"data": base64.StdEncoding.EncodeToString(piece[:n])}, nil
		}
		return nil, &store.InvalidInputError{Message: fmt.Sprintf("File %s is not attached to this session.", fileID)}

	case "sandbox.submitResult":
		var toolUseID string
		var result contracts.RawJSON
		if len(params) >= 2 {
			id, err := decodeArg[string](params, 0, true)
			if err != nil {
				return nil, &store.InvalidInputError{Message: "sandbox.submitResult requires tool_use_id"}
			}
			toolUseID = id
			result = rawArg(params, 1)
		} else {
			req, err := decodeArg[struct {
				ToolUseID string            `json:"tool_use_id"`
				Result    contracts.RawJSON `json:"result"`
			}](params, 0, true)
			if err != nil {
				return nil, &store.InvalidInputError{Message: err.Error()}
			}
			toolUseID = req.ToolUseID
			result = req.Result
		}
		if strings.TrimSpace(toolUseID) == "" {
			return nil, &store.InvalidInputError{Message: "sandbox.submitResult requires non-empty tool_use_id"}
		}
		trimmedRes := bytes.TrimSpace(result)
		if len(trimmedRes) == 0 || trimmedRes[0] != '{' || !json.Valid(trimmedRes) {
			return nil, &store.InvalidInputError{Message: "sandbox.submitResult requires JSON object result"}
		}
		use, err := s.Log.ToolUse(ctx, claims.SessionID, toolUseID)
		if err != nil {
			return nil, err
		}
		if use == nil || use.Type != "agent.tool_use" {
			return nil, &store.InvalidInputError{Message: fmt.Sprintf("No sandbox call %s in this session.", toolUseID)}
		}
		var useBody struct {
			Dispatch contracts.RawJSON `json:"dispatch"`
		}
		if err := json.Unmarshal(use.Body, &useBody); err != nil || len(bytes.TrimSpace(useBody.Dispatch)) == 0 || string(bytes.TrimSpace(useBody.Dispatch)) == "null" {
			return nil, &store.InvalidInputError{Message: fmt.Sprintf("Tool call %s is not a sandbox call.", toolUseID)}
		}
		targetRef := contracts.ThreadRef{SessionID: claims.SessionID, ThreadID: use.ThreadID}
		tw, err := s.Log.ToolWait(ctx, targetRef, toolUseID)
		if err != nil {
			return nil, err
		}
		if tw == nil || !tw.Sandbox || tw.Denied || !tw.Released {
			return nil, &store.InvalidInputError{Message: fmt.Sprintf("Tool call %s is not released for sandbox execution.", toolUseID)}
		}
		if s.OnToolResult != nil {
			if sErr := s.OnToolResult(ctx, targetRef.SessionID); sErr != nil {
				return nil, sErr
			}
		}
		accepted, err := s.Log.PutToolResult(ctx, targetRef, toolUseID, result, own)
		if err != nil {
			return nil, err
		}
		if accepted && s.Telemetry != nil && s.Telemetry.Metrics != nil {
			var uInfo struct {
				Name     string `json:"name"`
				ToolName string `json:"tool_name"`
			}
			_ = json.Unmarshal(use.Body, &uInfo)
			tName := strings.TrimSpace(uInfo.Name)
			if tName == "" {
				tName = strings.TrimSpace(uInfo.ToolName)
			}
			bucket := telemetry.NormalizeToolBucket("agent.tool_use", tName)
			var rInfo struct {
				IsError bool `json:"is_error"`
			}
			_ = json.Unmarshal(trimmedRes, &rInfo)
			status := "ok"
			if rInfo.IsError {
				status = "error"
			}
			var durMs float64
			if use.CreatedAt > 0 {
				nowMs, nErr := s.Events.Now(ctx)
				if nErr != nil {
					nowMs = time.Now().UnixMilli()
				}
				if nowMs > use.CreatedAt {
					durMs = float64(nowMs - use.CreatedAt)
				}
			}
			s.Telemetry.Metrics.ToolDurationMs.Observe(durMs, "sandbox", bucket, status)
			s.Telemetry.Metrics.ToolTotal.Inc("sandbox", bucket, status)
			if claims.Generation > 1 {
				if deliv, dErr := s.Events.ByDedupe(ctx, targetRef.SessionID, contracts.DedupeSandboxDelivered(toolUseID)); dErr == nil && deliv != nil {
					var delivBody struct {
						Generation int64 `json:"generation"`
					}
					if json.Unmarshal(deliv.Body, &delivBody) == nil && delivBody.Generation > 0 && delivBody.Generation < claims.Generation {
						s.Telemetry.Metrics.ToolRecoveryTotal.Inc("recovered")
					}
				}
			}
		}
		if accepted {
			return "accepted", nil
		}
		return "closed", nil

	case "sandbox.read":
		opts, _ := decodeArg[struct {
			Cursors map[string]string `json:"cursors"`
			WaitMs  int64             `json:"waitMs"`
			Known   []string          `json:"known"`
			Limit   int               `json:"limit"`
		}](params, 0, false)
		waitMs := opts.WaitMs
		if waitMs < 0 {
			waitMs = 0
		}
		if waitMs > rpcMaxLongPollMs {
			waitMs = rpcMaxLongPollMs
		}
		limit := opts.Limit
		if limit <= 0 {
			limit = defaultSandboxReadLimit
		}
		if limit > maxSandboxReadLimit {
			limit = maxSandboxReadLimit
		}
		knownSet := make(map[string]struct{}, len(opts.Known))
		for _, id := range opts.Known {
			knownSet[id] = struct{}{}
		}

		readOnce := func() (SandboxReadResult, []contracts.SandboxDeliveryCall, error) {
			cursors := make(map[string]string, len(opts.Cursors))
			for k, v := range opts.Cursors {
				cursors[k] = v
			}
			threads, err := s.Log.Events().ThreadIDs(ctx, claims.SessionID)
			if err != nil {
				return SandboxReadResult{}, nil, err
			}
			ordered := make([]string, 0, len(threads))
			hasMain := false
			for _, tid := range threads {
				if tid == contracts.MainThreadID {
					hasMain = true
					break
				}
			}
			if hasMain {
				ordered = append(ordered, contracts.MainThreadID)
			}
			for _, tid := range threads {
				if tid != contracts.MainThreadID {
					ordered = append(ordered, tid)
				}
			}

			events := []SandboxReadEvent{}
			more := false
			for _, tid := range ordered {
				left := limit - len(events)
				if left <= 0 {
					more = true
					break
				}
				after := cursors[tid]
				if after == "" {
					after = "c0_0"
				}
				tail, err := store.ReadTail(ctx, s.Log, contracts.ThreadRef{SessionID: claims.SessionID, ThreadID: tid}, store.ReadTailOptions{
					After:   after,
					Limit:   left,
					Dialect: contracts.DialectMA,
				})
				if err != nil {
					return SandboxReadResult{}, nil, err
				}
				for _, ev := range tail.Data {
					events = append(events, SandboxReadEvent{ThreadID: tid, Event: ev})
				}
				cursors[tid] = tail.Cursor
				if len(tail.Data) >= left {
					more = true
				}
			}

			open, deliveryCalls, err := s.collectOpenSandboxTools(ctx, claims.SessionID, ordered)
			if err != nil {
				return SandboxReadResult{}, nil, err
			}
			current, err := s.verifyWorkCurrent(ctx, claims)
			if err != nil {
				return SandboxReadResult{}, nil, err
			}
			latestTP := ""
			evStore := s.Events
			if evStore == nil && s.Log != nil {
				evStore, _ = s.Log.Events().(*store.EventStore)
			}
			if evStore != nil {
				if tp, tpErr := evStore.LatestTraceparentForThread(ctx, contracts.ThreadRef{SessionID: claims.SessionID, ThreadID: contracts.MainThreadID}); tpErr == nil {
					latestTP = tp
				}
			}
			return SandboxReadResult{
				Events:      events,
				Cursors:     cursors,
				More:        more,
				Open:        open,
				Current:     current,
				Traceparent: latestTP,
			}, deliveryCalls, nil
		}

		var bellCh <-chan contracts.Ring
		var unsub func()
		if waitMs > 0 && s.Doorbell != nil {
			if c, u, err := s.Doorbell.Subscribe(ctx); err == nil {
				bellCh = c
				unsub = u
				defer unsub()
			}
		}

		deadline := time.Now().Add(time.Duration(waitMs) * time.Millisecond)
		for {
			res, deliveryCalls, err := readOnce()
			if err != nil {
				return nil, err
			}
			changed := len(res.Events) > 0 || res.More || !res.Current || openDiffers(res.Open, knownSet)
			if changed || waitMs == 0 || !time.Now().Before(deadline) {
				if !res.Current {
					res.Open = []SandboxOpenToolUse{}
					return res, nil
				}
				if len(deliveryCalls) > 0 {
					closedIDs, err := s.Log.MarkSandboxDelivered(ctx, ref, deliveryCalls, own)
					if err != nil {
						var ownErr *store.OwnershipLostError
						if errors.As(err, &ownErr) {
							return nil, err
						}
						return nil, err
					}
					if len(closedIDs) > 0 {
						if s.Telemetry != nil && s.Telemetry.Metrics != nil {
							s.Telemetry.Metrics.ToolRecoveryTotal.Add(float64(len(closedIDs)), "unknown_outcome")
						}
						closedMap := make(map[string]struct{}, len(closedIDs))
						for _, cid := range closedIDs {
							closedMap[cid] = struct{}{}
						}
						kept := make([]SandboxOpenToolUse, 0, len(res.Open))
						for _, o := range res.Open {
							if _, dropped := closedMap[o.ToolUseID]; !dropped {
								kept = append(kept, o)
							}
						}
						res.Open = kept
					}
				}
				return res, nil
			}

			rem := time.Until(deadline)
			step := s.PollWait
			if step <= 0 {
				step = 200 * time.Millisecond
			}
			if rem < step {
				step = rem
			}
			timer := time.NewTimer(step)
			select {
			case <-ctx.Done():
				timer.Stop()
				res.Open = []SandboxOpenToolUse{}
				return res, nil
			case ring, ok := <-bellCh:
				timer.Stop()
				if ok && ring.SessionID != "" && ring.SessionID != claims.SessionID {
					continue
				}
			case <-timer.C:
			}
		}

	case "sandbox.ops":
		if ok, err := s.sandboxOpsAllowed(ctx, claims.SessionID); err != nil {
			return nil, err
		} else if !ok {
			return nil, &rpcMethodNotFoundError{Method: method}
		}
		opts, _ := decodeArg[struct {
			WaitMs       int64    `json:"wait_ms"`
			JournalCalls []string `json:"journal_calls"`
		}](params, 0, false)
		waitMs := opts.WaitMs
		if waitMs < 0 {
			waitMs = 0
		}
		if waitMs > rpcMaxLongPollMs {
			waitMs = rpcMaxLongPollMs
		}
		return s.serveSandboxOps(ctx, claims, own, waitMs, opts.JournalCalls)

	case "sandbox.opResult":
		if ok, err := s.sandboxOpsAllowed(ctx, claims.SessionID); err != nil {
			return nil, err
		} else if !ok {
			return nil, &rpcMethodNotFoundError{Method: method}
		}
		in, err := decodeArg[struct {
			OpID   string                    `json:"op_id"`
			Result contracts.RawJSON         `json:"result"`
			Error  *contracts.SandboxOpError `json:"error"`
		}](params, 0, true)
		if err != nil {
			return nil, &store.InvalidInputError{Message: err.Error()}
		}
		if strings.TrimSpace(in.OpID) == "" {
			return nil, &store.InvalidInputError{Message: "sandbox.opResult requires op_id"}
		}
		var stored contracts.RawJSON
		if in.Error != nil {
			stored, _ = json.Marshal(struct {
				Error *contracts.SandboxOpError `json:"error"`
			}{Error: in.Error})
		} else {
			result := in.Result
			if len(bytes.TrimSpace(result)) == 0 {
				result = contracts.RawJSON("null")
			}
			stored, _ = json.Marshal(struct {
				Result contracts.RawJSON `json:"result"`
			}{Result: result})
		}
		outcome, err := s.Log.PutSandboxOpResult(ctx, own, in.OpID, stored)
		if err != nil {
			return nil, err
		}
		return outcome, nil

	default:
		return nil, &rpcMethodNotFoundError{Method: method}
	}
}

func (s *WorkerRPCServer) sandboxOpsAllowed(ctx context.Context, sessionID string) (bool, error) {
	if s.SandboxOpsFor == nil {
		return false, nil
	}
	return s.SandboxOpsFor(ctx, sessionID)
}

// serveSandboxOps is the long poll of the sandbox_ops.v1 channel. It delivers the session's queued
// operations (writing dlv:<id> once per call), names the delivered operations whose cancel flag is
// set, and names the journaled calls that have since closed, waking on the doorbell and otherwise
// polling (50 ms while the session has operations, PollWait when it has none). It returns
// current:false when the generation is no longer current, so the worker exits.
func (s *WorkerRPCServer) serveSandboxOps(ctx context.Context, claims *store.WorkTokenClaims, own *contracts.Ownership, waitMs int64, journalCalls []string) (any, error) {
	var bellCh <-chan contracts.Ring
	if waitMs > 0 && s.Doorbell != nil {
		if c, u, err := s.Doorbell.Subscribe(ctx); err == nil {
			bellCh = c
			defer u()
		}
	}
	deadline := time.Now().Add(time.Duration(waitMs) * time.Millisecond)
	checkIdle := claims.IdleMs > 0 && len(journalCalls) == 0 && s.WorkQueue != nil
	for {
		cur, err := s.verifyWorkCurrent(ctx, claims)
		if err != nil {
			return nil, err
		}
		if !cur {
			return map[string]any{"current": false}, nil
		}
		peek, err := s.Log.PeekSandboxOps(ctx, claims.SessionID, claims.Generation)
		if err != nil {
			return nil, err
		}
		// Retire at an empty poll boundary. Pinned workers already understand
		// current=false. Never cut off a delivered operation or its result.
		if checkIdle && !peek.Any {
			checkIdle = false
			remaining, err := s.WorkQueue.StopIfIdle(ctx, claims, s.OnToolResult)
			if err != nil {
				return nil, err
			}
			if remaining == 0 {
				return map[string]any{"current": false}, nil
			}
			if remaining < waitMs {
				deadline = deadline.Add(time.Duration(remaining-waitMs) * time.Millisecond)
			}
		}
		var claimed []store.SandboxOp
		if peek.Queued > 0 {
			claimed, err = s.Log.ClaimSandboxOps(ctx, claims.SessionID, own)
			if err != nil {
				return nil, err
			}
		}
		closed, err := s.closedJournalCalls(ctx, claims.SessionID, journalCalls)
		if err != nil {
			return nil, err
		}
		if len(claimed) > 0 || len(peek.Cancels) > 0 || len(closed) > 0 || waitMs == 0 || !time.Now().Before(deadline) {
			ops := make([]map[string]any, 0, len(claimed))
			for _, op := range claimed {
				args := op.Args
				if len(args) == 0 {
					args = contracts.RawJSON("{}")
				}
				ops = append(ops, map[string]any{
					"op_id": op.OpID, "tool_use_id": op.ToolUseID, "thread_id": op.ThreadID,
					"seq": op.Seq, "kind": op.Kind, "args": args, "journal": op.Journal,
				})
			}
			return map[string]any{
				"current": true, "ops": ops, "cancel": peek.Cancels, "closed_calls": closed,
			}, nil
		}
		rem := time.Until(deadline)
		step := s.PollWait
		if step <= 0 {
			step = 200 * time.Millisecond
		}
		if peek.Any || len(journalCalls) > 0 {
			step = 50 * time.Millisecond
		}
		if rem < step {
			step = rem
		}
		timer := time.NewTimer(step)
		select {
		case <-ctx.Done():
			timer.Stop()
			return map[string]any{"current": true, "ops": []any{}, "cancel": []any{}, "closed_calls": []any{}}, nil
		case ring, ok := <-bellCh:
			timer.Stop()
			if ok && ring.SessionID != "" && ring.SessionID != claims.SessionID {
				continue
			}
		case <-timer.C:
		}
	}
}

func (s *WorkerRPCServer) closedJournalCalls(ctx context.Context, sessionID string, journalCalls []string) ([]string, error) {
	if len(journalCalls) == 0 {
		return []string{}, nil
	}
	closed := make([]string, 0, len(journalCalls))
	for _, id := range journalCalls {
		res, err := s.Log.GetToolResult(ctx, sessionID, id)
		if err != nil {
			return nil, err
		}
		if res != nil {
			closed = append(closed, id)
		}
	}
	return closed, nil
}

// Fail implements contracts.WorkFailer for a work item whose sandbox can never be created.
// It does what the item's worker would: answer every open sandbox tool call, here with
// reason as an error result, then stop the item. A repeat call, or one for an item that
// is no longer current, does nothing.
func (s *WorkerRPCServer) Fail(ctx context.Context, workID, token, reason string) error {
	claims, ok := store.VerifyWorkToken(s.WorkSecret, token)
	if !ok || store.WorkID(claims.SessionID, claims.Generation) != workID {
		return &store.PermissionError{Message: "invalid work token"}
	}
	if cur, err := s.verifyWorkCurrent(ctx, claims); err != nil || !cur {
		return err
	}
	threads, err := s.Log.Events().ThreadIDs(ctx, claims.SessionID)
	if err != nil {
		return err
	}
	open, _, err := s.collectOpenSandboxTools(ctx, claims.SessionID, threads)
	if err != nil {
		return err
	}
	result, err := json.Marshal(map[string]any{
		"content":  []map[string]string{{"type": "text", "text": reason}},
		"is_error": true,
	})
	if err != nil {
		return err
	}
	for _, o := range open {
		id, _ := json.Marshal(o.ToolUseID)
		if _, err := s.dispatch(ctx, "sandbox.submitResult", []json.RawMessage{id, result}, claims, token); err != nil {
			return err
		}
	}
	_, err = s.dispatch(ctx, "work.stop", nil, claims, token)
	return err
}

func (s *WorkerRPCServer) collectOpenSandboxTools(ctx context.Context, sessionID string, orderedThreads []string) ([]SandboxOpenToolUse, []contracts.SandboxDeliveryCall, error) {
	type timedOpen struct {
		at   int64
		item SandboxOpenToolUse
		call contracts.SandboxDeliveryCall
	}
	var collected []timedOpen


	for _, tid := range orderedThreads {
		tref := contracts.ThreadRef{SessionID: sessionID, ThreadID: tid}
		head, err := s.Log.Events().Head(ctx, tref)
		if err != nil {
			return nil, nil, err
		}
		if head == nil || head.SandboxPending == 0 {
			continue
		}
		waits, err := s.Log.PendingSandboxRequests(ctx, tref)
		if err != nil {
			return nil, nil, err
		}
		for _, w := range waits {
			if !w.Released {
				continue
			}
			use, err := s.Log.ToolUse(ctx, sessionID, w.ToolUseID)
			if err != nil {
				return nil, nil, err
			}
			if use == nil {
				continue
			}
			var body struct {
				ToolUseID       string            `json:"tool_use_id"`
				Name            string            `json:"name"`
				ToolName        string            `json:"tool_name"`
				Input           contracts.RawJSON `json:"input"`
				ParentToolUseID string            `json:"parent_tool_use_id"`
				EvalPerm        string            `json:"evaluated_permission"`
			}
			if err := json.Unmarshal(use.Body, &body); err != nil {
				continue
			}
			name := body.Name
			if name == "" {
				name = body.ToolName
			}
			if name == "" {
				name = w.Name
			}
			input := body.Input
			if len(bytes.TrimSpace(input)) == 0 {
				input = contracts.RawJSON(`{}`)
			}
			at := use.CreatedAt
			if body.EvalPerm == "ask" {
				if conf, err := s.Events.ByDedupe(ctx, sessionID, contracts.DedupeConfirmation(tid, w.ToolUseID)); err == nil && conf != nil && conf.CreatedAt > at {
					at = conf.CreatedAt
				}
			}
			collected = append(collected, timedOpen{
				at: at,
				item: SandboxOpenToolUse{
					ToolUseID:       w.ToolUseID,
					ThreadID:        tid,
					Name:            name,
					Input:           input,
					ParentToolUseID: body.ParentToolUseID,
					PTCRemainingMs: func() *int64 {
						if body.ParentToolUseID == "" && w.ParentToolUseID == "" {
							return nil
						}
						v := w.RemainingMs
						return &v
					}(),
				},
				call: contracts.SandboxDeliveryCall{
					ToolUseID: w.ToolUseID,
					ThreadID:  tid,
					Name:      name,
				},
			})
		}
	}

	sort.SliceStable(collected, func(i, j int) bool {
		return collected[i].at < collected[j].at
	})
	open := make([]SandboxOpenToolUse, 0, len(collected))
	calls := make([]contracts.SandboxDeliveryCall, 0, len(collected))
	for _, entry := range collected {
		open = append(open, entry.item)
		calls = append(calls, entry.call)
	}
	return open, calls, nil
}

func openDiffers(open []SandboxOpenToolUse, known map[string]struct{}) bool {
	if len(open) != len(known) {
		return true
	}
	for _, o := range open {
		if _, ok := known[o.ToolUseID]; !ok {
			return true
		}
	}
	return false
}
