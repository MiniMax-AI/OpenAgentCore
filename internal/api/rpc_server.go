package api

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
)

const (
	rpcMaxLongPollMs int64 = 25_000
	rpcDedupeTTL           = 10 * time.Minute
	rpcDedupeMaxEntries    = 100_000
)

var writeRPCMethods = map[string]bool{
	"log.createThread":          true,
	"log.writer.append":         true,
	"log.writer.appendContext":  true,
	"log.writer.requestTool":    true,
	"log.writer.putToolResult":  true,
	"log.postMessage":           true,
	"log.postInterrupt":         true,
	"log.postEvent":             true,
	"log.recordClientToolResult": true,
	"log.recordToolConfirmation": true,
	"log.putToolResult":         true,
	"log.closeLostSandboxCalls": true,
	"log.markSandboxDelivered":  true,
}

var workQueueWriteMethods = map[string]bool{
	"queue.ack":                  true,
	"queue.stop":                 true,
	"queue.fail":                 true,
	"queue.confirmDeleted":       true,
	"work.reportDegradedRebuild": true,
	"memory.syncFromSession":     true,
	"build.claim":                true,
	"build.report":               true,
}

var edgeAllowedRPCMethods = map[string]bool{
	"queue.poll":                 true,
	"queue.beat":                 true,
	"queue.ack":                  true,
	"queue.stop":                 true,
	"queue.fail":                 true,
	"queue.secrets":              true,
	"queue.inspect":              true,
	"queue.pendingDeletes":       true,
	"queue.confirmDeleted":       true,
	"work.reportDegradedRebuild": true,
	"memory.syncFromSession":     true,
	"build.claim":                true,
	"build.report":               true,
}

type rpcEdgePrincipalKey struct{}

func edgePrincipalFromContext(ctx context.Context) *store.EdgeDispatcherPrincipal {
	p, _ := ctx.Value(rpcEdgePrincipalKey{}).(*store.EdgeDispatcherPrincipal)
	return p
}

// RingFeed buffers recent Doorbell rings for long-polling via bell.rings.
type RingFeed struct {
	mu       sync.Mutex
	capacity int
	token    int64
	buffer   []ringEntry
	waiters  map[chan struct{}]struct{}
	closeSub func()
}

type ringEntry struct {
	token int64
	ring  contracts.Ring
}

func NewRingFeed(doorbell contracts.Doorbell, capacity int) *RingFeed {
	if capacity <= 0 {
		capacity = 4096
	}
	rf := &RingFeed{
		capacity: capacity,
		waiters:  make(map[chan struct{}]struct{}),
	}
	if doorbell != nil {
		ch, unsub, err := doorbell.Subscribe(context.Background())
		if err == nil {
			rf.closeSub = unsub
			go func() {
				for ring := range ch {
					rf.Push(ring)
				}
			}()
		}
	}
	return rf
}

func (rf *RingFeed) Close() {
	if rf.closeSub != nil {
		rf.closeSub()
	}
}

func (rf *RingFeed) Push(ring contracts.Ring) {
	rf.mu.Lock()
	rf.token++
	rf.buffer = append(rf.buffer, ringEntry{token: rf.token, ring: ring})
	if len(rf.buffer) > rf.capacity {
		rf.buffer = rf.buffer[len(rf.buffer)-rf.capacity:]
	}
	for ch := range rf.waiters {
		close(ch)
		delete(rf.waiters, ch)
	}
	rf.mu.Unlock()
}

type RingBatch struct {
	Rings []contracts.Ring `json:"rings"`
	Token int64            `json:"token"`
}

func (rf *RingFeed) Rings(ctx context.Context, after int64, waitMs int64) (RingBatch, error) {
	if waitMs < 0 {
		waitMs = 0
	}
	if waitMs > rpcMaxLongPollMs {
		waitMs = rpcMaxLongPollMs
	}
	deadline := time.Now().Add(time.Duration(waitMs) * time.Millisecond)

	for {
		rf.mu.Lock()
		if after > rf.token {
			after = 0
		}
		if len(rf.buffer) > 0 && after < rf.buffer[0].token-1 && rf.token > after {
			tok := rf.token
			rf.mu.Unlock()
			return RingBatch{
				Rings: []contracts.Ring{{SessionID: "", ThreadID: "", Seq: 0, Types: []string{}, WakeAt: nil, SandboxPending: 0}},
				Token: tok,
			}, nil
		}
		var fresh []contracts.Ring
		for _, ent := range rf.buffer {
			if ent.token > after {
				fresh = append(fresh, ent.ring)
			}
		}
		if len(fresh) > 0 || !time.Now().Before(deadline) {
			if fresh == nil {
				fresh = []contracts.Ring{}
			}
			tok := rf.token
			rf.mu.Unlock()
			return RingBatch{Rings: fresh, Token: tok}, nil
		}
		ch := make(chan struct{})
		rf.waiters[ch] = struct{}{}
		rf.mu.Unlock()

		rem := time.Until(deadline)
		if rem <= 0 {
			continue
		}
		timer := time.NewTimer(rem)
		select {
		case <-ctx.Done():
			timer.Stop()
			rf.mu.Lock()
			delete(rf.waiters, ch)
			rf.mu.Unlock()
			return RingBatch{}, ctx.Err()
		case <-ch:
			timer.Stop()
		case <-timer.C:
			rf.mu.Lock()
			delete(rf.waiters, ch)
			rf.mu.Unlock()
		}
	}
}

type dedupeEntry struct {
	at   time.Time
	done chan struct{}
	resp rpcWireResponse
}

type rpcDedupeCache struct {
	mu      sync.Mutex
	entries map[string]*dedupeEntry
	order   []string
}

func newRPCDedupeCache() *rpcDedupeCache {
	return &rpcDedupeCache{entries: make(map[string]*dedupeEntry)}
}

func (c *rpcDedupeCache) acquire(key string) (*dedupeEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if ent, ok := c.entries[key]; ok {
		if now.Sub(ent.at) <= rpcDedupeTTL {
			return ent, false
		}
		delete(c.entries, key)
	}
	for len(c.entries) >= rpcDedupeMaxEntries && len(c.order) > 0 {
		oldest := c.order[0]
		c.order = c.order[1:]
		if oe, ok := c.entries[oldest]; ok && now.Sub(oe.at) > rpcDedupeTTL {
			delete(c.entries, oldest)
		} else if ok {
			delete(c.entries, oldest)
		}
	}
	ent := &dedupeEntry{at: now, done: make(chan struct{})}
	c.entries[key] = ent
	c.order = append(c.order, key)
	return ent, true
}

// WorkTokenClaims aliases store.WorkTokenClaims for API callers.
type WorkTokenClaims = store.WorkTokenClaims

// SignWorkToken signs an HMAC work token scoped to (session_id, generation).
func SignWorkToken(secret []byte, sessionID string, generation int64, ttl time.Duration) (string, error) {
	return store.SignWorkToken(secret, sessionID, generation, ttl)
}

// VerifyWorkToken verifies an HMAC work token.
func VerifyWorkToken(secret []byte, token string) (*WorkTokenClaims, bool) {
	return store.VerifyWorkToken(secret, token)
}

type rpcWireRequest struct {
	JSONRPC   string            `json:"jsonrpc"`
	ID        json.RawMessage   `json:"id"`
	Method    string            `json:"method"`
	Params    []json.RawMessage `json:"params"`
	RequestID string            `json:"request_id,omitempty"`
}

type rpcWireResponse struct {
	JSONRPC string                  `json:"jsonrpc"`
	ID      json.RawMessage         `json:"id"`
	Result  any                     `json:"result,omitempty"`
	Error   *contracts.JSONRPCError `json:"error,omitempty"`
}

// RPCServer serves positional-array JSON-RPC 2.0 matching the split Driver/Worker protocol.
type RPCServer struct {
	DB          *sql.DB
	Events      *store.EventStore
	Log         *store.MySQLSessionLog
	Doorbell    contracts.Doorbell
	RingFeed    *RingFeed
	Previews    contracts.PreviewChannel
	Agents      contracts.AgentRegistry
	Skills      contracts.SkillRegistry
	RunQueue    *store.MySQLRunQueue
	WorkQueue       *store.MySQLWorkQueue
	WorkFailer      contracts.WorkFailer // serves queue.fail; nil leaves the verb unmounted
	EnvBuilds       *store.EnvironmentBuildStore // serves build.claim and build.report
	EdgeDispatchers *store.EdgeDispatcherStore
	Memory          *store.MemoryStore
	Telemetry       *telemetry.Telemetry
	WorkSecret      []byte
	InternalKey     string
	TestFacade      *TestFacade // nil in production

	dedupe *rpcDedupeCache
}

func NewRPCServer(
	db *sql.DB,
	events *store.EventStore,
	log *store.MySQLSessionLog,
	doorbell contracts.Doorbell,
	previews contracts.PreviewChannel,
	agents contracts.AgentRegistry,
	skills contracts.SkillRegistry,
	runQueue *store.MySQLRunQueue,
	workSecret []byte,
) *RPCServer {
	return &RPCServer{
		DB:         db,
		Events:     events,
		Log:        log,
		Doorbell:   doorbell,
		RingFeed:   NewRingFeed(doorbell, 4096),
		Previews:   previews,
		Agents:     agents,
		Skills:     skills,
		RunQueue:   runQueue,
		WorkSecret: workSecret,
		dedupe:     newRPCDedupeCache(),
	}
}

func extractRPCBearerToken(r *http.Request) string {
	got := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if got == "" {
		got = strings.TrimSpace(r.Header.Get("x-internal-key"))
	}
	return got
}

func (s *RPCServer) authenticateRPCRequest(r *http.Request) (bool, *store.EdgeDispatcherPrincipal, error) {
	got := extractRPCBearerToken(r)
	if s.InternalKey != "" && len(got) > 0 && subtle.ConstantTimeCompare([]byte(got), []byte(s.InternalKey)) == 1 {
		return true, nil, nil
	}
	if got != "" && s.EdgeDispatchers != nil {
		p, err := s.EdgeDispatchers.Authenticate(r.Context(), got)
		if err != nil {
			return false, nil, err
		}
		if p != nil {
			return false, p, nil
		}
	}
	if s.InternalKey == "" && got == "" && s.TestFacade != nil {
		return true, nil, nil
	}
	return false, nil, nil
}

func (s *RPCServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.Telemetry != nil {
		s.Telemetry.HTTPMiddleware(http.HandlerFunc(s.serveAuthenticatedHTTP)).ServeHTTP(w, r)
		return
	}
	s.serveAuthenticatedHTTP(w, r)
}

func (s *RPCServer) serveAuthenticatedHTTP(w http.ResponseWriter, r *http.Request) {
	isInternal, edge, authErr := s.authenticateRPCRequest(r)
	if authErr != nil {
		writeStoreError(w, authErr)
		return
	}
	if !isInternal && edge == nil {
		writeAPIError(w, http.StatusForbidden, contracts.NewAPIError(contracts.ErrorTypePermission, "forbidden"))
		return
	}
	if edge != nil {
		r = r.WithContext(context.WithValue(r.Context(), rpcEdgePrincipalKey{}, edge))
	}
	if host, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		r = r.WithContext(store.WithClusterPeer(r.Context(), host))
	}
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/work/") && strings.HasSuffix(r.URL.Path, "/state") {
		sid := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/work/"), "/state")
		sid = strings.TrimSpace(sid)
		if sid == "" || strings.Contains(sid, "/") {
			writeAPIError(w, http.StatusBadRequest, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "invalid session_id"))
			return
		}
		if s.WorkQueue == nil {
			writeAPIError(w, http.StatusNotImplemented, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "work queue not configured"))
			return
		}
		if edge != nil {
			if err := s.assertEdgeSessionScope(r.Context(), edge, sid); err != nil {
				writeStoreError(w, err)
				return
			}
		}
		st, err := s.WorkQueue.SessionSandboxState(r.Context(), sid)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, st)
		return
	}
	if r.Method != http.MethodPost {
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, err.Error()))
		return
	}

	var req rpcWireRequest
	if err := json.Unmarshal(body, &req); err != nil || req.JSONRPC != "2.0" || req.Method == "" || req.Params == nil {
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
	if len(req.ID) == 0 {
		req.ID = json.RawMessage("null")
	}

	isWrite := writeRPCMethods[req.Method] || workQueueWriteMethods[req.Method]
	if isWrite && req.RequestID != "" {
		scopePrefix := "internal"
		if edge != nil {
			scopePrefix = "edge:" + edge.DispatcherID
		}
		key := scopePrefix + "\x00" + req.Method + "\x00" + req.RequestID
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
		resp := s.execute(r.Context(), req)
		ent.resp = resp
		close(ent.done)
		writeJSON(w, http.StatusOK, resp)
		return
	}

	resp := s.execute(r.Context(), req)
	writeJSON(w, http.StatusOK, resp)
}

func (s *RPCServer) execute(ctx context.Context, req rpcWireRequest) rpcWireResponse {
	res, err := s.dispatch(ctx, req.Method, req.Params)
	if err != nil {
		return rpcWireResponse{JSONRPC: "2.0", ID: req.ID, Error: store.EncodeJSONRPCError(err)}
	}
	return rpcWireResponse{JSONRPC: "2.0", ID: req.ID, Result: res}
}

func decodeArg[T any](params []json.RawMessage, idx int, required bool) (T, error) {
	var zero T
	if idx >= len(params) || len(params[idx]) == 0 || string(params[idx]) == "null" {
		if required {
			return zero, fmt.Errorf("missing required RPC argument %d", idx)
		}
		return zero, nil
	}
	var out T
	if err := json.Unmarshal(params[idx], &out); err != nil {
		return zero, err
	}
	return out, nil
}

func rawArg(params []json.RawMessage, idx int) contracts.RawJSON {
	if idx >= len(params) || len(params[idx]) == 0 || string(params[idx]) == "null" {
		return nil
	}
	return contracts.RawJSON(params[idx])
}

func (s *RPCServer) defaultGroup(params []json.RawMessage) string {
	_ = params
	if s.TestFacade != nil {
		return s.TestFacade.CurrentGroup()
	}
	return "default"
}

func (s *RPCServer) noteThread(ref contracts.ThreadRef) {
	if s.TestFacade != nil && ref.SessionID != "" && ref.ThreadID != "" {
		s.TestFacade.RecordThread(ref)
	}
}

func (s *RPCServer) assertEdgeSessionScope(ctx context.Context, edge *store.EdgeDispatcherPrincipal, sessionOrWorkID string) error {
	if edge == nil {
		return nil
	}
	if s.WorkQueue == nil {
		return &store.PermissionError{Message: "work queue unavailable"}
	}
	gid, envType, err := s.WorkQueue.SessionEnvironmentScope(ctx, sessionOrWorkID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return &store.PermissionError{Message: "edge dispatcher forbidden for unknown or inaccessible session"}
		}
		return err
	}
	if gid != edge.GroupID || envType != "self_hosted" {
		return &store.PermissionError{Message: "edge dispatcher cannot access session outside its group or non-self_hosted environment"}
	}
	return nil
}

func (s *RPCServer) dispatch(ctx context.Context, method string, params []json.RawMessage) (any, error) {
	edge := edgePrincipalFromContext(ctx)
	if edge != nil && !edgeAllowedRPCMethods[method] {
		return nil, &store.PermissionError{Message: fmt.Sprintf("RPC method %q is forbidden for edge dispatchers", method)}
	}
	// Test-only facade methods (disabled in production builds where s.TestFacade == nil).
	if s.TestFacade != nil {
		if handled, res, err := s.TestFacade.Dispatch(ctx, s, method, params); handled {
			return res, err
		}
	}

	switch method {
	case "bell.rings":
		after, err := decodeArg[int64](params, 0, true)
		if err != nil {
			return nil, err
		}
		waitMs, _ := decodeArg[int64](params, 1, false)
		return s.RingFeed.Rings(ctx, after, waitMs)

	case "log.events.head":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		head, err := s.Log.Events().Head(ctx, ref)
		if err != nil || head == nil {
			return nil, err
		}
		return head, nil

	case "log.events.read", "log.read":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		q, _ := decodeArg[contracts.EventQuery](params, 1, false)
		return s.Log.Read(ctx, ref, q)

	case "log.events.readSeqs":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		seqs, err := decodeArg[[]int64](params, 1, true)
		if err != nil {
			return nil, err
		}
		return s.Log.Events().ReadSeqs(ctx, ref, seqs)

	case "log.events.byDedupe":
		sid, err := decodeArg[string](params, 0, true)
		if err != nil {
			return nil, err
		}
		dk, err := decodeArg[string](params, 1, true)
		if err != nil {
			return nil, err
		}
		return s.Log.Events().ByDedupe(ctx, sid, dk)

	case "log.events.threadIds":
		sid, err := decodeArg[string](params, 0, true)
		if err != nil {
			return nil, err
		}
		return s.Log.Events().ThreadIDs(ctx, sid)

	case "log.events.now":
		return s.Log.Events().Now(ctx)

	case "log.createThread":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		if err := s.Log.CreateThread(ctx, ref); err != nil {
			return nil, err
		}
		s.noteThread(ref)
		return nil, nil

	case "log.holds":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		own, err := decodeArg[contracts.Ownership](params, 1, true)
		if err != nil {
			return nil, err
		}
		return s.Log.Holds(ctx, ref, own)

	case "log.postMessage":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		s.noteThread(ref)
		return s.Log.PostMessage(ctx, ref, rawArg(params, 1))

	case "log.postInterrupt":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		s.noteThread(ref)
		return s.Log.PostInterrupt(ctx, ref)

	case "log.postEvent":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		ev, err := decodeArg[contracts.NewEvent](params, 1, true)
		if err != nil {
			return nil, err
		}
		s.noteThread(ref)
		return s.Log.PostEvent(ctx, ref, ev)

	case "log.unconsumedInputs":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		return s.Log.UnconsumedInputs(ctx, ref)

	case "log.recordClientToolResult":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		w, err := decodeArg[contracts.ClientToolResultWrite](params, 1, true)
		if err != nil {
			return nil, err
		}
		s.noteThread(ref)
		return s.Log.RecordClientToolResult(ctx, ref, w)

	case "log.recordToolConfirmation":
		// Support both 2-arg [ref, {toolUseId?, tool_use_id?, body?}] (0.2.0-beta.7 RPC shape)
		// and 3-arg [ref, toolUseId, body].
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		s.noteThread(ref)
		if len(params) >= 3 && len(params[2]) > 0 && string(params[2]) != "null" {
			tuID, err := decodeArg[string](params, 1, true)
			if err != nil {
				return nil, err
			}
			return nil, s.Log.RecordToolConfirmation(ctx, ref, tuID, rawArg(params, 2))
		}
		arg1, err := decodeArg[struct {
			ToolUseID      string            `json:"toolUseId"`
			ToolUseIDSnake string            `json:"tool_use_id"`
			Body           contracts.RawJSON `json:"body"`
			Result         string            `json:"result"`
			DenyMessage    string            `json:"deny_message"`
		}](params, 1, true)
		if err != nil {
			return nil, err
		}
		tuID := arg1.ToolUseID
		if tuID == "" {
			tuID = arg1.ToolUseIDSnake
		}
		body := arg1.Body
		if len(body) == 0 {
			body = rawArg(params, 1)
		}
		return nil, s.Log.RecordToolConfirmation(ctx, ref, tuID, body)

	case "log.putToolResult":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		tuID, err := decodeArg[string](params, 1, true)
		if err != nil {
			return nil, err
		}
		res := rawArg(params, 2)
		own, _ := decodeArg[*contracts.Ownership](params, 3, false)
		s.noteThread(ref)
		return s.Log.PutToolResult(ctx, ref, tuID, res, own)

	case "log.closeLostSandboxCalls":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		s.noteThread(ref)
		return s.Log.CloseLostSandboxCalls(ctx, ref)

	case "log.markSandboxDelivered":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		calls, err := decodeArg[[]contracts.SandboxDeliveryCall](params, 1, true)
		if err != nil {
			return nil, err
		}
		own, _ := decodeArg[*contracts.Ownership](params, 2, false)
		s.noteThread(ref)
		return s.Log.MarkSandboxDelivered(ctx, ref, calls, own)

	case "log.getToolResult":
		sid, err := decodeArg[string](params, 0, true)
		if err != nil {
			return nil, err
		}
		tuID, err := decodeArg[string](params, 1, true)
		if err != nil {
			return nil, err
		}
		return s.Log.GetToolResult(ctx, sid, tuID)

	case "log.toolUse":
		sid, err := decodeArg[string](params, 0, true)
		if err != nil {
			return nil, err
		}
		tuID, err := decodeArg[string](params, 1, true)
		if err != nil {
			return nil, err
		}
		return s.Log.ToolUse(ctx, sid, tuID)

	case "log.toolWait":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		tuID, err := decodeArg[string](params, 1, true)
		if err != nil {
			return nil, err
		}
		return s.Log.ToolWait(ctx, ref, tuID)

	case "log.pendingSandboxRequests":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		return s.Log.PendingSandboxRequests(ctx, ref)

	case "log.context":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		return s.Log.Context(ctx, ref)

	case "log.contextBefore":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		seq, err := decodeArg[int64](params, 1, true)
		if err != nil {
			return nil, err
		}
		return s.Log.ContextBefore(ctx, ref, seq)

	case "log.archives":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		return s.Log.Archives(ctx, ref)

	case "log.archiveRecords":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		arch, err := decodeArg[contracts.DerivedArchive](params, 1, true)
		if err != nil {
			return nil, err
		}
		return s.Log.ArchiveRecords(ctx, ref, arch)

	case "log.writer.append":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		own, err := decodeArg[contracts.Ownership](params, 1, true)
		if err != nil {
			return nil, err
		}
		evs, err := decodeArg[[]contracts.NewEvent](params, 2, true)
		if err != nil {
			return nil, err
		}
		opts, _ := decodeArg[contracts.AppendOptions](params, 3, false)
		s.noteThread(ref)
		return s.Log.Bind(ref, &own).Append(ctx, evs, opts)

	case "log.writer.appendContext":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		own, err := decodeArg[contracts.Ownership](params, 1, true)
		if err != nil {
			return nil, err
		}
		expRev, err := decodeArg[int64](params, 2, true)
		if err != nil {
			return nil, err
		}
		evs, err := decodeArg[[]contracts.NewEvent](params, 3, true)
		if err != nil {
			return nil, err
		}
		s.noteThread(ref)
		return s.Log.Bind(ref, &own).AppendContext(ctx, expRev, evs)

	case "log.writer.requestTool":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		own, err := decodeArg[contracts.Ownership](params, 1, true)
		if err != nil {
			return nil, err
		}
		ev, err := decodeArg[contracts.NewEvent](params, 2, true)
		if err != nil {
			return nil, err
		}
		s.noteThread(ref)
		return s.Log.Bind(ref, &own).RequestTool(ctx, ev)

	case "log.writer.putToolResult":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		own, err := decodeArg[contracts.Ownership](params, 1, true)
		if err != nil {
			return nil, err
		}
		tuID, err := decodeArg[string](params, 2, true)
		if err != nil {
			return nil, err
		}
		s.noteThread(ref)
		return s.Log.Bind(ref, &own).PutToolResult(ctx, tuID, rawArg(params, 3))

	case "agents.getAgent":
		ref, err := decodeArg[contracts.AgentRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		body, err := s.Agents.GetAgent(ctx, s.defaultGroup(params), ref)
		if err != nil || len(body) == 0 {
			return nil, err
		}
		return json.RawMessage(body), nil

	case "agents.getSessionAgent":
		sid, err := decodeArg[string](params, 0, true)
		if err != nil {
			return nil, err
		}
		body, err := s.Agents.GetSessionAgent(ctx, sid)
		if err != nil || len(body) == 0 {
			return nil, err
		}
		return json.RawMessage(body), nil

	case "skills.getSkills":
		refs, err := decodeArg[[]contracts.SkillRef](params, 0, true)
		if err != nil {
			return nil, err
		}
		return s.Skills.GetSkills(ctx, s.defaultGroup(params), refs)

	case "previews.append":
		sid, err := decodeArg[string](params, 0, true)
		if err != nil {
			return nil, err
		}
		previews, err := decodeArg[[]contracts.RawJSON](params, 1, true)
		if err != nil {
			return nil, err
		}
		return nil, s.Previews.Append(ctx, sid, previews)

	case "previews.read":
		sid, err := decodeArg[string](params, 0, true)
		if err != nil {
			return nil, err
		}
		opts, _ := decodeArg[contracts.PreviewReadOptions](params, 1, false)
		if opts.WaitMs > rpcMaxLongPollMs {
			opts.WaitMs = rpcMaxLongPollMs
		}
		return s.Previews.Read(ctx, sid, opts)

	case "queue.poll":
		if s.WorkQueue == nil {
			return nil, &rpcMethodNotFoundError{Method: method}
		}
		req, err := decodeArg[struct {
			Owner              string                   `json:"owner"`
			BlockMs            int64                    `json:"blockMs"`
			ReclaimOlderThanMs int64                    `json:"reclaimOlderThanMs"`
			HandoffWaitMs      int64                    `json:"handoffWaitMs"`
			Scope              *contracts.WorkPollScope `json:"scope,omitempty"`
		}](params, 0, true)
		if err != nil {
			return nil, err
		}
		return s.WorkQueue.PollScoped(ctx, req.Owner, req.BlockMs, req.ReclaimOlderThanMs, req.HandoffWaitMs, dispatcherScope(req.Scope, edge))

	case "queue.beat":
		if s.WorkQueue == nil {
			return nil, &rpcMethodNotFoundError{Method: method}
		}
		owner, err := decodeArg[string](params, 0, true)
		if err != nil {
			return nil, err
		}
		scope, _ := decodeArg[*contracts.WorkPollScope](params, 1, false)
		return nil, s.WorkQueue.Beat(ctx, owner, dispatcherScope(scope, edge))

	case "queue.ack":
		if s.WorkQueue == nil {
			return nil, &rpcMethodNotFoundError{Method: method}
		}
		workID, err := decodeArg[string](params, 0, true)
		if err != nil {
			return nil, err
		}
		owner, err := decodeArg[string](params, 1, true)
		if err != nil {
			return nil, err
		}
		if err := s.assertEdgeSessionScope(ctx, edge, workID); err != nil {
			return nil, err
		}
		return nil, s.WorkQueue.Ack(ctx, workID, owner)

	case "queue.stop":
		if s.WorkQueue == nil {
			return nil, &rpcMethodNotFoundError{Method: method}
		}
		workID, err := decodeArg[string](params, 0, true)
		if err != nil {
			return nil, err
		}
		tok, err := decodeArg[string](params, 1, true)
		if err != nil {
			return nil, err
		}
		if err := s.assertEdgeSessionScope(ctx, edge, workID); err != nil {
			return nil, err
		}
		return s.WorkQueue.Stop(ctx, workID, tok)

	case "queue.fail":
		if s.WorkFailer == nil {
			return nil, &rpcMethodNotFoundError{Method: method}
		}
		workID, err := decodeArg[string](params, 0, true)
		if err != nil {
			return nil, err
		}
		tok, err := decodeArg[string](params, 1, true)
		if err != nil {
			return nil, err
		}
		reason, err := decodeArg[string](params, 2, true)
		if err != nil {
			return nil, err
		}
		if err := s.assertEdgeSessionScope(ctx, edge, workID); err != nil {
			return nil, err
		}
		return nil, s.WorkFailer.Fail(ctx, workID, tok, reason)

	case "queue.secrets":
		if s.WorkQueue == nil {
			return nil, &rpcMethodNotFoundError{Method: method}
		}
		sid, err := decodeArg[string](params, 0, true)
		if err != nil {
			return nil, err
		}
		gen, err := decodeArg[int64](params, 1, true)
		if err != nil {
			return nil, err
		}
		if err := s.assertEdgeSessionScope(ctx, edge, sid); err != nil {
			return nil, err
		}
		return s.WorkQueue.SandboxSecrets(ctx, sid, gen)

	case "queue.inspect":
		if s.WorkQueue == nil {
			return nil, &rpcMethodNotFoundError{Method: method}
		}
		sids, err := decodeArg[[]string](params, 0, true)
		if err != nil {
			return nil, err
		}
		if len(sids) > store.MaxWorkInspectBatch {
			return nil, &store.InvalidInputError{Message: fmt.Sprintf("session_ids exceeds maximum batch size of %d", store.MaxWorkInspectBatch)}
		}
		if edge != nil {
			allowed := make([]string, 0, len(sids))
			for _, sid := range sids {
				gid, envType, sErr := s.WorkQueue.SessionEnvironmentScope(ctx, sid)
				if errors.Is(sErr, sql.ErrNoRows) {
					continue
				}
				if sErr != nil {
					return nil, sErr
				}
				if gid != edge.GroupID || envType != "self_hosted" {
					return nil, &store.PermissionError{Message: "edge dispatcher cannot inspect session outside its group or non-self_hosted environment"}
				}
				allowed = append(allowed, sid)
			}
			if len(allowed) == 0 {
				return []contracts.WorkInspection{}, nil
			}
			sids = allowed
		}
		return s.WorkQueue.Inspect(ctx, sids)

	case "queue.pendingDeletes":
		if s.WorkQueue == nil {
			return nil, &rpcMethodNotFoundError{Method: method}
		}
		lim, _ := decodeArg[int](params, 0, false)
		scope, _ := decodeArg[*contracts.WorkPollScope](params, 1, false)
		return s.WorkQueue.PendingDeletesScoped(ctx, lim, dispatcherScope(scope, edge))

	case "queue.confirmDeleted":
		if s.WorkQueue == nil {
			return nil, &rpcMethodNotFoundError{Method: method}
		}
		sid, err := decodeArg[string](params, 0, true)
		if err != nil {
			return nil, err
		}
		if err := s.assertEdgeSessionScope(ctx, edge, sid); err != nil {
			return nil, err
		}
		return nil, s.WorkQueue.ConfirmDeleted(ctx, sid)

	case "build.claim":
		if s.EnvBuilds == nil {
			return nil, &rpcMethodNotFoundError{Method: method}
		}
		owner, err := decodeArg[string](params, 0, true)
		if err != nil {
			return nil, err
		}
		scope, _ := decodeArg[*contracts.WorkPollScope](params, 1, false)
		job, err := s.EnvBuilds.ClaimBuild(ctx, owner, dispatcherScope(scope, edge))
		if err != nil || job == nil {
			return nil, err
		}
		return job, nil

	case "build.report":
		if s.EnvBuilds == nil {
			return nil, &rpcMethodNotFoundError{Method: method}
		}
		report, err := decodeArg[contracts.EnvironmentBuildReport](params, 0, true)
		if err != nil {
			return nil, err
		}
		if edge != nil {
			gid, envType, sErr := s.EnvBuilds.BuildEnvironmentScope(ctx, report.BuildID)
			if sErr != nil && !errors.Is(sErr, sql.ErrNoRows) {
				return nil, sErr
			}
			if sErr != nil || gid != edge.GroupID || envType != "self_hosted" {
				return nil, &store.PermissionError{Message: "edge dispatcher cannot report a build outside its group or of a non-self_hosted environment"}
			}
		}
		return s.EnvBuilds.ReportBuild(ctx, report)

	case "work.reportDegradedRebuild":
		if s.WorkQueue == nil {
			return nil, &rpcMethodNotFoundError{Method: method}
		}
		req, err := decodeArg[struct {
			SessionID  string `json:"session_id"`
			Generation int64  `json:"generation"`
			Detail     string `json:"detail"`
		}](params, 0, true)
		if err != nil {
			return nil, err
		}
		if err := s.assertEdgeSessionScope(ctx, edge, req.SessionID); err != nil {
			return nil, err
		}
		return nil, s.WorkQueue.ReportDegradedRebuild(ctx, req.SessionID, req.Generation, req.Detail)

	case "memory.syncFromSession":
		if s.Memory == nil {
			return nil, &rpcMethodNotFoundError{Method: method}
		}
		req, err := decodeArg[struct {
			GroupID       string            `json:"group_id"`
			SessionID     string            `json:"session_id"`
			StoreID       string            `json:"store_id"`
			Observed      map[string]string `json:"observed"`
			PreservePaths []string          `json:"preserve_paths"`
		}](params, 0, true)
		if err != nil {
			return nil, err
		}
		if edge != nil {
			if err := s.assertEdgeSessionScope(ctx, edge, req.SessionID); err != nil {
				return nil, err
			}
			if req.GroupID != "" && req.GroupID != edge.GroupID {
				return nil, &store.PermissionError{Message: "edge dispatcher group mismatch"}
			}
			if s.WorkQueue == nil {
				return nil, &store.PermissionError{Message: "work queue unavailable"}
			}
			writable, mErr := s.WorkQueue.SessionHasWritableMemoryStore(ctx, req.SessionID, req.StoreID)
			if mErr != nil {
				return nil, mErr
			}
			if !writable {
				return nil, &store.PermissionError{Message: "memory store is not mounted read_write on session"}
			}
			req.GroupID = edge.GroupID
		}
		var preserveArg []map[string]struct{}
		if len(req.PreservePaths) > 0 {
			pset := make(map[string]struct{}, len(req.PreservePaths))
			for _, p := range req.PreservePaths {
				pset[p] = struct{}{}
			}
			preserveArg = append(preserveArg, pset)
		}
		return nil, s.Memory.SyncFromSession(ctx, req.GroupID, req.SessionID, req.StoreID, req.Observed, preserveArg...)

	default:
		return nil, &rpcMethodNotFoundError{Method: method}
	}
}

type rpcMethodNotFoundError struct{ Method string }

func (e *rpcMethodNotFoundError) Error() string { return "No method " + e.Method + "." }
func (e *rpcMethodNotFoundError) JSONRPCError() *contracts.JSONRPCError {
	return &contracts.JSONRPCError{Code: contracts.JSONRPCMethodNotFound, Message: e.Error()}
}

// dispatcherScope is the scope a dispatcher's queue call runs with: what it sent, except
// that an edge dispatcher is always held to its own group's self-hosted environments.
func dispatcherScope(sent *contracts.WorkPollScope, edge *store.EdgeDispatcherPrincipal) contracts.WorkPollScope {
	var scope contracts.WorkPollScope
	if sent != nil {
		scope = *sent
	}
	if edge != nil {
		scope.GroupID, scope.EnvironmentType = edge.GroupID, "self_hosted"
	}
	return scope
}
