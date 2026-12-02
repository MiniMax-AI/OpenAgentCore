package mcodedriver_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      any             `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type storedEvent struct {
	SessionID string          `json:"sessionId"`
	ThreadID  string          `json:"threadId"`
	Seq       int64           `json:"seq"`
	Type      string          `json:"type"`
	DedupeKey string          `json:"dedupeKey,omitempty"`
	Body      json.RawMessage `json:"body"`
	CreatedAt int64           `json:"createdAt"`
}

type memStore struct {
	mu           sync.Mutex
	agents       map[string]json.RawMessage
	sessionAgent map[string]json.RawMessage
	events       map[string][]storedEvent
	writesAfter  atomic.Bool
	trackAfter   atomic.Bool
	onWrite      func(method string)
	onRequest    func(ev storedEvent)
	onToolWait   func(ref map[string]any, toolUseID string)
	previewsSeen atomic.Int32
}

func newMemStore() *memStore {
	return &memStore{
		agents:       make(map[string]json.RawMessage),
		sessionAgent: make(map[string]json.RawMessage),
		events:       make(map[string][]storedEvent),
	}
}

func (s *memStore) addAgent(sessionID string, agent json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessionAgent[sessionID] = agent
}

func (s *memStore) appendRaw(sessionID, threadID, evType, dedupeKey string, body json.RawMessage) storedEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := sessionID + ":" + threadID
	if dedupeKey != "" {
		for _, e := range s.events[key] {
			if e.DedupeKey == dedupeKey {
				return e
			}
		}
	}
	seq := int64(len(s.events[key]) + 1)
	ev := storedEvent{
		SessionID: sessionID,
		ThreadID:  threadID,
		Seq:       seq,
		Type:      evType,
		DedupeKey: dedupeKey,
		Body:      body,
		CreatedAt: time.Now().UnixMilli(),
	}
	s.events[key] = append(s.events[key], ev)
	return ev
}

func (s *memStore) snapshot(sessionID, threadID string) []storedEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events[sessionID+":"+threadID])
}

func (s *memStore) head(sessionID, threadID string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	evs := s.events[sessionID+":"+threadID]
	lastSeq := int64(len(evs))
	var lastCreated int64
	var contextSeq, baseSeq, settledSeq int64
	status := "idle"
	sandboxPending := 0
	for _, e := range evs {
		lastCreated = e.CreatedAt
		var b map[string]any
		_ = json.Unmarshal(e.Body, &b)
		if b["affects"] == "context" || e.Type == "agent.message" {
			contextSeq = e.Seq
		}
		switch e.Type {
		case "session.status_running":
			status = "running"
		case "session.status_idle":
			status = "idle"
			settledSeq = e.Seq
		case "session.status_yielded":
			status = "yielded" 
		case "agent.tool_use":
			if _, ok := b["dispatch"]; ok {
				sandboxPending++
			}
		case "user.tool_result":
			if sandboxPending > 0 {
				sandboxPending--
			}
		}
	}
	return map[string]any{
		"sessionId":      sessionID,
		"threadId":       threadID,
		"lastSeq":        lastSeq,
		"lastCreatedAt":  lastCreated,
		"contextSeq":     contextSeq,
		"baseSeq":        baseSeq,
		"settledSeq":     settledSeq,
		"status":         status,
		"wakeAt":         nil,
		"sandboxPending": sandboxPending,
	}
}

func (s *memStore) handleRPC(method string, rawParams json.RawMessage) (any, *rpcError) {
	if s.trackAfter.Load() && strings.HasPrefix(method, "runner.writer.") {
		s.writesAfter.Store(true)
	}
	if s.onWrite != nil && strings.HasPrefix(method, "runner.writer.") {
		s.onWrite(method)
	}

	var p map[string]any
	_ = json.Unmarshal(rawParams, &p)

	switch method {
	case "runner.agents.getSessionAgent":
		sid, _ := p["sessionId"].(string)
		s.mu.Lock()
		ag := s.sessionAgent[sid]
		s.mu.Unlock()
		return json.RawMessage(ag), nil
	case "runner.skills.getSkills":
		return []any{}, nil
	case "runner.previews.append":
		sid, _ := p["sessionId"].(string)
		previews, ok := p["previews"].([]any)
		if sid == "" || !ok || len(previews) == 0 {
			return nil, &rpcError{Code: -32602, Message: "previews.append requires sessionId and non-empty previews array"}
		}
		s.previewsSeen.Add(1)
		return nil, nil
	case "runner.log.events.head", "runner.log.events.lastSeq":
		ref := p["ref"].(map[string]any)
		sid, _ := ref["sessionId"].(string)
		tid, _ := ref["threadId"].(string)
		if method == "runner.log.events.lastSeq" {
			h := s.head(sid, tid)
			return h["lastSeq"], nil
		}
		return s.head(sid, tid), nil
	case "runner.log.events.threadIds":
		return []string{"main"}, nil
	case "runner.log.events.byDedupe", "runner.log.toolUse":
		sid, _ := p["sessionId"].(string)
		key, _ := p["key"].(string)
		tuid, _ := p["toolUseId"].(string)
		s.mu.Lock()
		defer s.mu.Unlock()
		for _, e := range s.events[sid+":main"] {
			if method == "runner.log.events.byDedupe" && e.DedupeKey == key {
				return e, nil
			}
			if method == "runner.log.toolUse" && e.DedupeKey == "req:"+tuid {
				return e, nil
			}
		}
		return nil, nil
	case "runner.log.read":
		ref := p["ref"].(map[string]any)
		sid, _ := ref["sessionId"].(string)
		tid, _ := ref["threadId"].(string)
		opts, _ := p["opts"].(map[string]any)
		evs := s.snapshot(sid, tid)
		var out []storedEvent
		var after, before int64
		if opts != nil {
			if a, ok := opts["afterSeq"].(float64); ok {
				after = int64(a)
			} else if a, ok := opts["after"].(float64); ok {
				after = int64(a)
			}
			if b, ok := opts["beforeSeq"].(float64); ok {
				before = int64(b)
			}
		}
		var typeSet map[string]bool
		if opts != nil {
			if ts, ok := opts["types"].([]any); ok && len(ts) > 0 {
				typeSet = make(map[string]bool)
				for _, t := range ts {
					if str, ok := t.(string); ok {
						typeSet[str] = true
					}
				}
			}
		}
		for _, e := range evs {
			if e.Seq <= after || (before > 0 && e.Seq >= before) {
				continue
			}
			if typeSet != nil && !typeSet[e.Type] {
				continue
			}
			out = append(out, e)
		}
		if opts != nil && opts["order"] == "desc" {
			slices.Reverse(out)
		}
		if opts != nil {
			if lim, ok := opts["limit"].(float64); ok && int(lim) < len(out) {
				out = out[:int(lim)]
			}
		}
		if out == nil {
			out = []storedEvent{}
		}
		return out, nil
	case "runner.log.events.readSeqs":
		ref := p["ref"].(map[string]any)
		sid, _ := ref["sessionId"].(string)
		tid, _ := ref["threadId"].(string)
		seqsAny, _ := p["seqs"].([]any)
		want := make(map[int64]bool)
		for _, v := range seqsAny {
			if f, ok := v.(float64); ok {
				want[int64(f)] = true
			}
		}
		var out []storedEvent
		for _, e := range s.snapshot(sid, tid) {
			if want[e.Seq] {
				out = append(out, e)
			}
		}
		if out == nil {
			out = []storedEvent{}
		}
		return out, nil
	case "runner.log.context":
		ref := p["ref"].(map[string]any)
		sid, _ := ref["sessionId"].(string)
		tid, _ := ref["threadId"].(string)
		recs := []map[string]any{}
		for _, e := range s.snapshot(sid, tid) {
			var bodyMap map[string]any
			_ = json.Unmarshal(e.Body, &bodyMap)
			if rec, ok := bodyMap["record"]; ok && rec != nil {
				recs = append(recs, map[string]any{"seq": e.Seq, "record": rec})
			}
		}
		return map[string]any{"revision": int64(len(recs)), "records": recs}, nil
	case "runner.log.unconsumedInputs":
		ref := p["ref"].(map[string]any)
		sid, _ := ref["sessionId"].(string)
		tid, _ := ref["threadId"].(string)
		evs := s.snapshot(sid, tid)
		used := make(map[string]bool)
		for _, e := range evs {
			if strings.HasPrefix(e.DedupeKey, "use:") {
				used[e.DedupeKey] = true
			}
		}
		var out []storedEvent
		for _, e := range evs {
			if (e.Type == "user.message" || e.Type == "system.message" || e.Type == "user.custom_tool_result") && e.DedupeKey == "" {
				// Use seq-derived id or event_id; in our test user.message carries body
				if !used[fmt.Sprintf("use:%s:sevt_%d", tid, e.Seq)] {
					out = append(out, e)
				}
			}
		}
		if out == nil {
			out = []storedEvent{}
		}
		return out, nil
	case "runner.log.events.now":
		return time.Now().UnixMilli(), nil
	case "runner.log.holds":
		return true, nil
	case "runner.log.contextBefore":
		return []any{}, nil
	case "runner.log.archives":
		return []any{}, nil
	case "runner.log.archiveRecords":
		return []any{}, nil
	case "runner.log.pendingSandboxRequests":
		ref := p["ref"].(map[string]any)
		sid, _ := ref["sessionId"].(string)
		tid, _ := ref["threadId"].(string)
		evs := s.snapshot(sid, tid)
		done := make(map[string]bool)
		for _, e := range evs {
			if strings.HasPrefix(e.DedupeKey, "res:") {
				done[strings.TrimPrefix(e.DedupeKey, "res:")] = true
			}
		}
		out := []map[string]any{}
		for _, e := range evs {
			if e.Type == "agent.tool_use" && strings.HasPrefix(e.DedupeKey, "req:") {
				tuid := strings.TrimPrefix(e.DedupeKey, "req:")
				if !done[tuid] {
					var b map[string]any
					_ = json.Unmarshal(e.Body, &b)
					name, _ := b["name"].(string)
					out = append(out, map[string]any{
						"toolUseId":   tuid,
						"name":        name,
						"sandbox":     true,
						"timeoutMs":   120000,
						"remainingMs": 120000,
						"released":    true,
					})
				}
			}
		}
		return out, nil
	case "runner.log.toolWait":
		ref, _ := p["ref"].(map[string]any)
		sid, _ := ref["sessionId"].(string)
		tid, _ := ref["threadId"].(string)
		if tid == "" {
			tid = "main"
		}
		tuid, _ := p["toolUseId"].(string)
		if s.onToolWait != nil {
			s.onToolWait(ref, tuid)
		}
		evs := s.snapshot(sid, tid)
		var useName string
		var foundUse bool
		var resBody json.RawMessage
		for _, e := range evs {
			if e.DedupeKey == "req:"+tuid {
				var b map[string]any
				_ = json.Unmarshal(e.Body, &b)
				useName, _ = b["name"].(string)
				foundUse = true
			}
			if e.DedupeKey == "res:"+tuid {
				var b map[string]any
				_ = json.Unmarshal(e.Body, &b)
				if rawRes, ok := b["result"]; ok {
					resBody, _ = json.Marshal(rawRes)
				}
			}
		}
		if !foundUse {
			return nil, nil
		}
		waitObj := map[string]any{
			"toolUseId":   tuid,
			"name":        useName,
			"sandbox":     true,
			"timeoutMs":   120000,
			"remainingMs": 120000,
			"released":    true,
		}
		if len(resBody) > 0 {
			waitObj["result"] = map[string]any{"result": json.RawMessage(resBody)}
		}
		return waitObj, nil
	case "runner.log.getToolResult", "answer.log.getToolResult":
		sid, _ := p["sessionId"].(string)
		tuid, _ := p["toolUseId"].(string)
		for _, e := range s.snapshot(sid, "main") {
			if e.DedupeKey == "res:"+tuid {
				var b map[string]any
				_ = json.Unmarshal(e.Body, &b)
				if rawRes, ok := b["result"]; ok {
					return map[string]any{"result": rawRes}, nil
				}
				if claim, ok := b["claim"].(map[string]any); ok {
					if rawRes, ok := claim["result"]; ok {
						return map[string]any{"result": rawRes}, nil
					}
				}
			}
		}
		return nil, nil
	case "runner.writer.append", "runner.writer.appendContext":
		ref := p["ref"].(map[string]any)
		sid, _ := ref["sessionId"].(string)
		tid, _ := ref["threadId"].(string)
		if method == "runner.writer.append" {
			if opts, ok := p["opts"].(map[string]any); ok {
				if expF, ok := opts["expectedSeq"].(float64); ok {
					var lastOwn int64
					for _, e := range s.snapshot(sid, tid) {
						switch e.Type {
						case "session.thread_event", "span.outcome_evaluation_ongoing", "session.sandbox_delivered":
						default:
							lastOwn = e.Seq
						}
					}
					if lastOwn != int64(expF) {
						return nil, &rpcError{Code: -32001, Message: "SeqConflictError", Data: json.RawMessage(`{"name":"SeqConflictError"}`)}
					}
				}
			}
		}
		evsAny, _ := p["events"].([]any)
		res := make([]storedEvent, 0, len(evsAny))
		for _, item := range evsAny {
			m := item.(map[string]any)
			t, _ := m["type"].(string)
			dk, _ := m["dedupeKey"].(string)
			bBytes, _ := json.Marshal(m["body"])
			ev := s.appendRaw(sid, tid, t, dk, bBytes)
			if method == "runner.writer.appendContext" {
				// context revision advances in appendRaw via seq
			}
			res = append(res, ev)
		}
		return res, nil
	case "runner.writer.requestTool":
		ref := p["ref"].(map[string]any)
		sid, _ := ref["sessionId"].(string)
		tid, _ := ref["threadId"].(string)
		m := p["event"].(map[string]any)
		t, _ := m["type"].(string)
		dk, _ := m["dedupeKey"].(string)
		if dk == "" {
			if b, ok := m["body"].(map[string]any); ok {
				if id, ok := b["tool_use_id"].(string); ok {
					dk = "req:" + id
				}
			}
		}
		bBytes, _ := json.Marshal(m["body"])
		ev := s.appendRaw(sid, tid, t, dk, bBytes)
		if s.onRequest != nil {
			s.onRequest(ev)
		}
		return true, nil
	case "answer.log.toolUse":
		sid, _ := p["sessionId"].(string)
		tuid, _ := p["toolUseId"].(string)
		for _, e := range s.snapshot(sid, "main") {
			if e.DedupeKey == "req:"+tuid || e.Type == "agent.custom_tool_use" || e.Type == "agent.tool_use" {
				var b map[string]any
				_ = json.Unmarshal(e.Body, &b)
				if b["tool_use_id"] == tuid {
					return e, nil
				}
			}
		}
		return nil, nil
	case "answer.log.context":
		ref := p["ref"].(map[string]any)
		sid, _ := ref["sessionId"].(string)
		tid, _ := ref["threadId"].(string)
		recs := []map[string]any{}
		for _, e := range s.snapshot(sid, tid) {
			var b map[string]any
			_ = json.Unmarshal(e.Body, &b)
			if rec, ok := b["record"]; ok && rec != nil {
				recs = append(recs, map[string]any{"seq": e.Seq, "record": rec})
			}
		}
		return map[string]any{"revision": int64(len(recs)), "records": recs}, nil
	case "answer.log.recordClientToolResult":
		ref := p["ref"].(map[string]any)
		sid, _ := ref["sessionId"].(string)
		tid, _ := ref["threadId"].(string)
		w := p["write"].(map[string]any)
		tuid, _ := w["toolUseId"].(string)
		otherwise, _ := w["otherwise"].(string)
		_, hasClaim := w["claim"]
		s.mu.Lock()
		evs := s.events[sid+":"+tid]
		var existingRes, existingCst *storedEvent
		for i := range evs {
			if evs[i].DedupeKey == "res:"+tuid {
				existingRes = &evs[i]
			}
			if evs[i].DedupeKey == fmt.Sprintf("cst:%s:%s", tid, tuid) {
				existingCst = &evs[i]
			}
		}
		s.mu.Unlock()
		if existingCst != nil || (existingRes != nil && (hasClaim || existingRes.Type == "user.custom_tool_result")) {
			return nil, &rpcError{Code: -32009, Message: "tool call already closed", Data: json.RawMessage(`{"name":"ToolCallClosedError"}`)}
		}
		delivery := otherwise
		dk := fmt.Sprintf("cst:%s:%s", tid, tuid)
		if hasClaim {
			delivery = "tool_result"
			dk = "res:" + tuid
		}
		bodyMap := map[string]any{
			"custom_tool_use_id": tuid,
			"delivery":           delivery,
		}
		if hasClaim {
			bodyMap["claim"] = w["claim"]
		}
		if b, ok := w["body"].(map[string]any); ok {
			for k, v := range b {
				bodyMap[k] = v
			}
		}
		bBytes, _ := json.Marshal(bodyMap)
		s.appendRaw(sid, tid, "user.custom_tool_result", dk, bBytes)
		return map[string]any{"delivery": delivery}, nil
	default:
		return nil, &rpcError{Code: -32601, Message: "unknown callback: " + method}
	}
}

type driverClient struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	mu      sync.Mutex
	nextID  int64
	pending map[int64]chan rpcRequest
	store   *memStore
	done    chan error
}

func startDriver(t *testing.T, store *memStore) *driverClient {
	t.Helper()
	var cmd *exec.Cmd
	if custom := os.Getenv("OAC_NODE_BIN"); custom != "" {
		cmd = exec.Command(custom, "driver.mjs")
	} else if path, err := exec.LookPath("node"); err == nil {
		cmd = exec.Command(path, "driver.mjs")
	} else if home, err := os.UserHomeDir(); err == nil {
		fnmBin := filepath.Join(home, ".local", "share", "fnm", "fnm")
		if _, err := os.Stat(fnmBin); err == nil {
			cmd = exec.Command(fnmBin, "exec", "--using=24", "node", "driver.mjs")
		}
	}
	if cmd == nil {
		cmd = exec.Command("node", "driver.mjs")
	}
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(wd) != "mcode-driver" {
		cmd.Dir = filepath.Join(wd, "probes", "mcode-driver")
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start driver.mjs: %v", err)
	}
	dc := &driverClient{
		cmd:     cmd,
		stdin:   stdin,
		pending: make(map[int64]chan rpcRequest),
		store:   store,
		done:    make(chan error, 1),
	}
	go dc.readLoop(stdout)
	go func() { dc.done <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = stdin.Close()
		select {
		case <-dc.done:
		case <-time.After(2 * time.Second):
			_ = cmd.Process.Kill()
		}
	})
	return dc
}

func (dc *driverClient) readLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var msg rpcRequest
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		if msg.Method != "" {
			go func(req rpcRequest) {
				res, rpcErr := dc.store.handleRPC(req.Method, req.Params)
				resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
				if rpcErr != nil {
					resp["error"] = rpcErr
				} else {
					resp["result"] = res
				}
				dc.writeJSON(resp)
			}(msg)
			continue
		}
		var numID int64
		if f, ok := msg.ID.(float64); ok {
			numID = int64(f)
		}
		dc.mu.Lock()
		ch := dc.pending[numID]
		delete(dc.pending, numID)
		dc.mu.Unlock()
		if ch != nil {
			ch <- msg
		}
	}
}

func (dc *driverClient) writeJSON(v any) {
	b, _ := json.Marshal(v)
	dc.mu.Lock()
	defer dc.mu.Unlock()
	_, _ = dc.stdin.Write(append(b, '\n'))
}

func (dc *driverClient) call(ctx context.Context, method string, params any) (json.RawMessage, *rpcError, error) {
	dc.mu.Lock()
	dc.nextID++
	id := dc.nextID
	ch := make(chan rpcRequest, 1)
	dc.pending[id] = ch
	dc.mu.Unlock()

	dc.writeJSON(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	select {
	case resp := <-ch:
		return resp.Result, resp.Error, nil
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	}
}

func sseText(text string) string {
	return sseChunks([]map[string]any{
		{"event": "message_start", "data": map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_1", "type": "message", "role": "assistant", "content": []any{}, "model": "claude-test", "stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 5, "output_tokens": 1}}}},
		{"event": "content_block_start", "data": map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}},
		{"event": "content_block_delta", "data": map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": text}}},
		{"event": "content_block_stop", "data": map[string]any{"type": "content_block_stop", "index": 0}},
		{"event": "message_delta", "data": map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 3}}},
		{"event": "message_stop", "data": map[string]any{"type": "message_stop"}},
	})
}

func sseTool(id, name string, input any) string {
	rawIn, _ := json.Marshal(input)
	return sseChunks([]map[string]any{
		{"event": "message_start", "data": map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_tool", "type": "message", "role": "assistant", "content": []any{}, "model": "claude-test", "stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 5, "output_tokens": 1}}}},
		{"event": "content_block_start", "data": map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use", "id": id, "name": name, "input": map[string]any{}}}},
		{"event": "content_block_delta", "data": map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(rawIn)}}},
		{"event": "content_block_stop", "data": map[string]any{"type": "content_block_stop", "index": 0}},
		{"event": "message_delta", "data": map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use", "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 5}}},
		{"event": "message_stop", "data": map[string]any{"type": "message_stop"}},
	})
}

func sseChunks(items []map[string]any) string {
	var sb strings.Builder
	for _, item := range items {
		b, _ := json.Marshal(item["data"])
		fmt.Fprintf(&sb, "event: %s\ndata: %s\n\n", item["event"], b)
	}
	return sb.String()
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func TestMiniMaxCodeDriverProbe(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	store := newMemStore()
	toolWaitEntered := make(chan string, 4)
	llmArrived := make(chan struct{}, 4)
	llmClientAborted := make(chan struct{}, 4)
	var toolHoldLLMCalls atomic.Int32
	var sawCustomHeader atomic.Bool

	store.onToolWait = func(_ map[string]any, toolUseID string) {
		select {
		case toolWaitEntered <- toolUseID:
		default:
		}
	}

	var mode atomic.Value
	mode.Store("plain")

	llmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-OAC-Probe-Header") == "ok" {
			sawCustomHeader.Store(true)
		}
		m := mode.Load().(string)
		w.Header().Set("content-type", "text/event-stream; charset=utf-8")
		switch m {
		case "plain":
			_, _ = w.Write([]byte(sseText("driver-plain-ok")))
		case "tool_hold":
			toolHoldLLMCalls.Add(1)
			_, _ = w.Write([]byte(sseTool("toolu_hold_1", "bash", map[string]any{"command": "sleep 30"})))
		case "slow_llm":
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				_, _ = w.Write([]byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_slow\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-test\",\"stop_reason\":null,\"stop_sequence\":null,\"usage\":{\"input_tokens\":5,\"output_tokens\":0}}}\n\n"))
				f.Flush()
			}
			select {
			case llmArrived <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
				select {
				case llmClientAborted <- struct{}{}:
				default:
				}
			case <-time.After(10 * time.Second):
			}
		}
	}))
	defer llmSrv.Close()

	dc := startDriver(t, store)

	// Ping check
	pingRes, rpcErr, err := dc.call(ctx, "ping", map[string]any{})
	if err != nil || rpcErr != nil {
		t.Fatalf("ping failed: err=%v rpcErr=%v", err, rpcErr)
	}
	if !strings.Contains(string(pingRes), `"ok":true`) {
		t.Fatalf("unexpected ping: %s", pingRes)
	}

	// Default agent snapshot (matches AgentRecord in beta.7)
	agentJSON := json.RawMessage(`{"type":"inline","name":"probe-agent","model":"claude-test","system":"Be concise.","tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":true,"permission_policy":{"type":"always_allow"}}}]}`)

	// 1. Plain-text turn
	sid1 := "sesn_c1"
	store.addAgent(sid1, agentJSON)
	store.appendRaw(sid1, "main", "user.message", "", json.RawMessage(`{"content":[{"type":"text","text":"hello"}]}`))
	res1, rpcErr, err := dc.call(ctx, "drive", map[string]any{
		"scope_id":          "drv_1",
		"session_id":        sid1,
		"thread_id":         "main",
		"hold_ms":           5000,
		"result_timeout_ms": 120000,
		"llm":               map[string]any{"base_url": llmSrv.URL, "api_key": "sk-test", "model": "claude-test", "thinking_level": "medium", "headers": map[string]string{"X-OAC-Probe-Header": "ok"}},
	})
	if err != nil || rpcErr != nil {
		t.Fatalf("plain drive failed: err=%v rpcErr=%+v", err, rpcErr)
	}
	var out1 map[string]any
	_ = json.Unmarshal(res1, &out1)
	if out1["closed"] != true {
		t.Fatalf("expected closed=true, got %s", res1)
	}
	if store.previewsSeen.Load() == 0 {
		t.Fatal("expected runner.previews.append with sessionId and previews array")
	}
	if !sawCustomHeader.Load() {
		t.Fatal("expected llm.headers to be forwarded on outbound LLM HTTP request")
	}

	// 2. 4-step cancel preemption during 30s toolHold + concurrent ping + shared process survival
	sid2 := "sesn_c2"
	store.addAgent(sid2, agentJSON)
	store.appendRaw(sid2, "main", "user.message", "", json.RawMessage(`{"content":[{"type":"text","text":"hold bash"}]}`))
	mode.Store("tool_hold")

	type driveOut struct {
		res json.RawMessage
		err *rpcError
		e   error
	}
	ch2 := make(chan driveOut, 1)
	go func() {
		r, re, e := dc.call(ctx, "drive", map[string]any{
			"scope_id":          "drv_2",
			"session_id":        sid2,
			"hold_ms":           30000,
			"result_timeout_ms": 120000,
			"llm":               map[string]any{"base_url": llmSrv.URL, "api_key": "sk-test", "model": "claude-test"},
		})
		ch2 <- driveOut{r, re, e}
	}()

	select {
	case <-toolWaitEntered:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for executeRemote toolWait RPC")
	}
	time.Sleep(25 * time.Millisecond) // allow executeRemote to park in toolHold bell.wait
	if n := toolHoldLLMCalls.Load(); n != 1 {
		t.Fatalf("expected toolHold to pause after 1 LLM call, got %d LLM calls", n)
	}
	for _, ev := range store.snapshot(sid2, "main") {
		if ev.Type == "agent.tool_result" || ev.Type == "user.tool_result" {
			t.Fatalf("unexpected tool result before cancel: %+v", ev)
		}
	}

	// Concurrent ping must not block behind in-flight drive
	pingStart := time.Now()
	_, rpcErr, err = dc.call(ctx, "ping", map[string]any{})
	if err != nil || rpcErr != nil {
		t.Fatalf("concurrent ping failed: err=%v rpcErr=%v", err, rpcErr)
	}
	concurrentPingMs := time.Since(pingStart).Milliseconds()

	store.writesAfter.Store(false)
	store.trackAfter.Store(true)
	cStart := time.Now()
	_, rpcErr, err = dc.call(ctx, "cancel", map[string]any{"scope_id": "drv_2", "reason": "shutdown"})
	if err != nil || rpcErr != nil {
		t.Fatalf("cancel toolHold failed: err=%v rpcErr=%+v", err, rpcErr)
	}
	d2 := <-ch2
	cancelToolHoldMs := time.Since(cStart).Milliseconds()
	store.trackAfter.Store(false)
	if d2.e != nil || d2.err != nil {
		t.Fatalf("toolHold drive returned error on cancel: err=%v rpcErr=%+v", d2.e, d2.err)
	}
	var out2 map[string]any
	_ = json.Unmarshal(d2.res, &out2)
	if out2["lost"] != true {
		t.Fatalf("expected {lost:true} on cancel, got %s", d2.res)
	}
	if store.writesAfter.Load() {
		t.Fatal("observed runner.writer.* call after cancel on toolHold")
	}
	t.Logf("cancelToolHoldMs=%dms (threshold <100ms under -race)", cancelToolHoldMs)
	if cancelToolHoldMs >= 100 {
		t.Fatalf("expected <100ms cancel preemption on toolHold, got %dms", cancelToolHoldMs)
	}

	// 3. 4-step cancel preemption during slow llm.fetch stream
	sid3 := "sesn_c3"
	store.addAgent(sid3, agentJSON)
	store.appendRaw(sid3, "main", "user.message", "", json.RawMessage(`{"content":[{"type":"text","text":"slow llm"}]}`))
	mode.Store("slow_llm")

	ch3 := make(chan driveOut, 1)
	go func() {
		r, re, e := dc.call(ctx, "drive", map[string]any{
			"scope_id":          "drv_3",
			"session_id":        sid3,
			"hold_ms":           30000,
			"result_timeout_ms": 120000,
			"llm":               map[string]any{"base_url": llmSrv.URL, "api_key": "sk-test", "model": "claude-test"},
		})
		ch3 <- driveOut{r, re, e}
	}()

	select {
	case <-llmArrived:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for slow_llm request")
	}

	store.writesAfter.Store(false)
	store.trackAfter.Store(true)
	c3Start := time.Now()
	_, rpcErr, err = dc.call(ctx, "cancel", map[string]any{"scope_id": "drv_3", "reason": "lease_lost"})
	if err != nil || rpcErr != nil {
		t.Fatalf("cancel slow_llm failed: err=%v rpcErr=%+v", err, rpcErr)
	}
	d3 := <-ch3
	cancelLLMMs := time.Since(c3Start).Milliseconds()
	store.trackAfter.Store(false)
	if d3.e != nil || d3.err != nil {
		t.Fatalf("slow_llm drive returned error on cancel: err=%v rpcErr=%+v", d3.e, d3.err)
	}
	var out3 map[string]any
	_ = json.Unmarshal(d3.res, &out3)
	if out3["lost"] != true {
		t.Fatalf("expected {lost:true} on slow_llm cancel, got %s", d3.res)
	}
	if store.writesAfter.Load() {
		t.Fatal("observed runner.writer.* call after cancel on slow_llm")
	}
	t.Logf("cancelLLMMs=%dms (threshold <100ms under -race)", cancelLLMMs)
	if cancelLLMMs >= 100 {
		t.Fatalf("expected <100ms cancel preemption on slow_llm, got %dms", cancelLLMMs)
	}
	select {
	case <-llmClientAborted:
	case <-time.After(time.Second):
		t.Fatal("server did not observe aborted HTTP request on llm cancel")
	}

	// 4. Same shared Driver process survives both cancellations and finishes a clean turn
	sid4 := "sesn_c4"
	store.addAgent(sid4, agentJSON)
	store.appendRaw(sid4, "main", "user.message", "", json.RawMessage(`{"content":[{"type":"text","text":"after cancels"}]}`))
	mode.Store("plain")
	res4, rpcErr, err := dc.call(ctx, "drive", map[string]any{
		"scope_id":          "drv_4",
		"session_id":        sid4,
		"hold_ms":           5000,
		"result_timeout_ms": 120000,
		"llm":               map[string]any{"base_url": llmSrv.URL, "api_key": "sk-test", "model": "claude-test"},
	})
	if err != nil || rpcErr != nil {
		t.Fatalf("post-cancel plain drive failed: err=%v rpcErr=%+v", err, rpcErr)
	}
	var out4 map[string]any
	_ = json.Unmarshal(res4, &out4)
	if out4["closed"] != true {
		t.Fatalf("expected post-cancel closed=true, got %s", res4)
	}

	// 4b. Historical settled user.interrupt before startedSeq must not abort new turn (verifies afterSeq filtering).
	sid4b := "sesn_c4b"
	store.addAgent(sid4b, agentJSON)
	store.appendRaw(sid4b, "main", "user.interrupt", "", json.RawMessage(`{}`))
	store.appendRaw(sid4b, "main", "session.status_idle", "", json.RawMessage(`{"stop_reason":{"type":"end_turn"}}`))
	store.appendRaw(sid4b, "main", "user.message", "", json.RawMessage(`{"content":[{"type":"text","text":"new turn after old interrupt"}]}`))
	res4b, rpcErr, err := dc.call(ctx, "drive", map[string]any{
		"scope_id":          "drv_4b",
		"session_id":        sid4b,
		"hold_ms":           5000,
		"result_timeout_ms": 120000,
		"llm":               map[string]any{"base_url": llmSrv.URL, "api_key": "sk-test", "model": "claude-test"},
	})
	if err != nil || rpcErr != nil {
		t.Fatalf("afterSeq turn failed: err=%v rpcErr=%+v", err, rpcErr)
	}
	var out4b map[string]any
	_ = json.Unmarshal(res4b, &out4b)
	if out4b["closed"] != true {
		t.Fatalf("expected turn after historical interrupt to close cleanly, got %s", res4b)
	}

	// 5. Stateless harness.submitCustomToolResult (sync ask_user 200 / 400 / 409 + late dismissed)
	sid5 := "sesn_c5"
	store.appendRaw(sid5, "main", "agent.custom_tool_use", "req:toolu_ask_drv", json.RawMessage(`{"tool_use_id":"toolu_ask_drv","name":"ask_user","executor":"client","input":{"steps":[{"id":"q1","question":"Pick","options":[{"id":"a","label":"A"},{"id":"b","label":"B"}]}]}}`))
	_, rpcErr, err = dc.call(ctx, "harness.submitCustomToolResult", map[string]any{
		"session_id": sid5,
		"thread_id":  "main",
		"input": map[string]any{
			"type":               "user.custom_tool_result",
			"custom_tool_use_id": "toolu_ask_drv",
			"content":            []map[string]any{{"type": "text", "text": `{"answers":[{"stepId":"wrong","selectedOptionIds":["a"],"selectedOther":false}]}`}},
		},
	})
	if err != nil || rpcErr == nil || !strings.Contains(string(rpcErr.Data), "InvalidInputError") {
		t.Fatalf("expected InvalidInputError, got err=%v rpcErr=%+v", err, rpcErr)
	}

	ansRes, rpcErr, err := dc.call(ctx, "harness.submitCustomToolResult", map[string]any{
		"session_id": sid5,
		"thread_id":  "main",
		"input": map[string]any{
			"type":               "user.custom_tool_result",
			"custom_tool_use_id": "toolu_ask_drv",
			"content":            []map[string]any{{"type": "text", "text": `{"answers":[{"stepId":"q1","selectedOptionIds":["a"],"selectedOther":false}]}`}},
		},
	})
	if err != nil || rpcErr != nil || !strings.Contains(string(ansRes), `"delivery":"tool_result"`) {
		t.Fatalf("expected delivery=tool_result, got res=%s err=%v rpcErr=%+v", ansRes, err, rpcErr)
	}

	_, rpcErr, err = dc.call(ctx, "harness.submitCustomToolResult", map[string]any{
		"session_id": sid5,
		"thread_id":  "main",
		"input": map[string]any{
			"type":               "user.custom_tool_result",
			"custom_tool_use_id": "toolu_ask_drv",
			"content":            []map[string]any{{"type": "text", "text": "dup"}},
		},
	})
	if err != nil || rpcErr == nil || !strings.Contains(string(rpcErr.Data), "ToolCallClosedError") {
		t.Fatalf("expected ToolCallClosedError, got err=%v rpcErr=%+v", err, rpcErr)
	}

	// Late dismissed ask_user (superseded by new_message -> delivery: dropped)
	store.appendRaw(sid5, "main", "agent.custom_tool_use", "req:toolu_ask_late", json.RawMessage(`{"tool_use_id":"toolu_ask_late","name":"ask_user","executor":"client","input":{"steps":[{"id":"q2","question":"Pick 2","options":[{"id":"x","label":"X"},{"id":"y","label":"Y"}]}]}}`))
	store.appendRaw(sid5, "main", "user.tool_result", "res:toolu_ask_late", json.RawMessage(`{"tool_use_id":"toolu_ask_late","result":{"type":"new_message"}}`))
	lateRes, rpcErr, err := dc.call(ctx, "harness.submitCustomToolResult", map[string]any{
		"session_id": sid5,
		"thread_id":  "main",
		"input": map[string]any{
			"type":               "user.custom_tool_result",
			"custom_tool_use_id": "toolu_ask_late",
			"content":            []map[string]any{{"type": "text", "text": `{"dismissed":true}`}},
		},
	})
	if err != nil || rpcErr != nil || !strings.Contains(string(lateRes), `"delivery":"dropped"`) {
		t.Fatalf("expected delivery=dropped, got res=%s err=%v rpcErr=%+v", lateRes, err, rpcErr)
	}

	report := map[string]any{
		"recorded_at":         time.Now().UTC().Format(time.RFC3339),
		"plain_closed":        out1["closed"],
		"concurrent_ping_ms":  concurrentPingMs,
		"cancel_tool_hold_ms": cancelToolHoldMs,
		"cancel_slow_llm_ms":  cancelLLMMs,
		"post_cancel_closed":  out4["closed"],
		"driver_cancel_tool_ms": out2["driver_cancel_ms"],
		"driver_cancel_llm_ms":  out3["driver_cancel_ms"],
		"submit_custom_tool": map[string]any{
			"valid_delivery": "tool_result",
			"invalid_error":  "InvalidInputError",
			"dup_error":      "ToolCallClosedError",
			"late_dismissed": "dropped",
		},
	}
	b, _ := json.MarshalIndent(report, "", "  ")
	reportPath := "report.json"
	if wd, _ := os.Getwd(); filepath.Base(wd) != "mcode-driver" {
		reportPath = filepath.Join(wd, "probes", "mcode-driver", "report.json")
	}
	if err := os.WriteFile(reportPath, append(b, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	// Verify expectedSeq CAS rejects stale writes (matching PASSIVE_EVENT_TYPES exclusion).
	seqZero := int64(0)
	_, casErr := store.handleRPC("runner.writer.append", mustJSON(map[string]any{
		"ref":    map[string]any{"sessionId": sid1, "threadId": "main"},
		"events": []map[string]any{{"type": "user.interrupt", "body": map[string]any{}}},
		"opts":   map[string]any{"expectedSeq": seqZero},
	}))
	if casErr == nil || !strings.Contains(string(casErr.Data), "SeqConflictError") {
		t.Fatalf("expected SeqConflictError for stale expectedSeq=0, got rpcErr=%+v", casErr)
	}

	t.Logf("PROBE_C_OK: cancelToolHold=%dms cancelSlowLLM=%dms concurrentPing=%dms", cancelToolHoldMs, cancelLLMMs, concurrentPingMs)
}
