package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func sseAnthropicChunks(items []map[string]any) string {
	var sb strings.Builder
	for _, item := range items {
		b, _ := json.Marshal(item["data"])
		fmt.Fprintf(&sb, "event: %s\ndata: %s\n\n", item["event"], b)
	}
	return sb.String()
}

func sseAnthropicText(text string) string {
	return sseAnthropicChunks([]map[string]any{
		{"event": "message_start", "data": map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_txt", "type": "message", "role": "assistant", "content": []any{}, "model": "claude-test", "stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 8, "output_tokens": 2}}}},
		{"event": "content_block_start", "data": map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": ""}}},
		{"event": "content_block_delta", "data": map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "text_delta", "text": text}}},
		{"event": "content_block_stop", "data": map[string]any{"type": "content_block_stop", "index": 0}},
		{"event": "message_delta", "data": map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 4}}},
		{"event": "message_stop", "data": map[string]any{"type": "message_stop"}},
	})
}

func sseAnthropicThinkingAndText(thinking, text string) string {
	return sseAnthropicChunks([]map[string]any{
		{"event": "message_start", "data": map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_think", "type": "message", "role": "assistant", "content": []any{}, "model": "claude-test", "stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 8, "output_tokens": 2}}}},
		{"event": "content_block_start", "data": map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "thinking", "thinking": ""}}},
		{"event": "content_block_delta", "data": map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "thinking_delta", "thinking": thinking}}},
		{"event": "content_block_delta", "data": map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "signature_delta", "signature": "sig_g2_1"}}},
		{"event": "content_block_stop", "data": map[string]any{"type": "content_block_stop", "index": 0}},
		{"event": "content_block_start", "data": map[string]any{"type": "content_block_start", "index": 1, "content_block": map[string]any{"type": "text", "text": ""}}},
		{"event": "content_block_delta", "data": map[string]any{"type": "content_block_delta", "index": 1, "delta": map[string]any{"type": "text_delta", "text": text}}},
		{"event": "content_block_stop", "data": map[string]any{"type": "content_block_stop", "index": 1}},
		{"event": "message_delta", "data": map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn", "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 9}}},
		{"event": "message_stop", "data": map[string]any{"type": "message_stop"}},
	})
}

func sseAnthropicToolUse(id, name string, input any) string {
	rawIn, _ := json.Marshal(input)
	return sseAnthropicChunks([]map[string]any{
		{"event": "message_start", "data": map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_tool", "type": "message", "role": "assistant", "content": []any{}, "model": "claude-test", "stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": 8, "output_tokens": 2}}}},
		{"event": "content_block_start", "data": map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "tool_use", "id": id, "name": name, "input": map[string]any{}}}},
		{"event": "content_block_delta", "data": map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(rawIn)}}},
		{"event": "content_block_stop", "data": map[string]any{"type": "content_block_stop", "index": 0}},
		{"event": "message_delta", "data": map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use", "stop_sequence": nil}, "usage": map[string]any{"output_tokens": 6}}},
		{"event": "message_stop", "data": map[string]any{"type": "message_stop"}},
	})
}

type scriptedAnthropicServer struct {
	srv                *httptest.Server
	mu                 sync.Mutex
	sawThinkingParam   atomic.Bool
	sawSkillCatalog    atomic.Bool
	steerTurnEntered   chan struct{}
	interruptEntered   chan struct{}
	preemptEntered     chan struct{}
	failThenRecover    atomic.Int32
	stopCh             chan struct{}
	credentials        map[string][]string // by model name: the credential headers of its last request
	requests           map[string]map[string]any // by model name: the body of its last request
}

func newScriptedAnthropicServer(t *testing.T) *scriptedAnthropicServer {
	t.Helper()
	s := &scriptedAnthropicServer{
		steerTurnEntered: make(chan struct{}, 4),
		interruptEntered: make(chan struct{}, 4),
		preemptEntered:   make(chan struct{}, 4),
		stopCh:           make(chan struct{}),
		credentials:      map[string][]string{},
		requests:         map[string]map[string]any{},
	}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodyStr := string(body)

		var reqMap map[string]any
		_ = json.Unmarshal(body, &reqMap)
		s.mu.Lock()
		s.credentials[fmt.Sprint(reqMap["model"])] = append(r.Header.Values("X-Api-Key"), r.Header.Values("Authorization")...)
		s.requests[fmt.Sprint(reqMap["model"])] = reqMap
		s.mu.Unlock()
		if reqMap["thinking"] != nil {
			s.sawThinkingParam.Store(true)
		}
		if strings.Contains(bodyStr, "g2-demo-skill") && strings.Contains(bodyStr, "Skill description for G2 verification") {
			s.sawSkillCatalog.Store(true)
		}

		// Inspect whether last message contains a tool_result.
		msgs, _ := reqMap["messages"].([]any)
		var lastUserText string
		var hasToolResult bool
		for _, m := range msgs {
			mm, _ := m.(map[string]any)
			if mm["role"] == "user" {
				if arr, ok := mm["content"].([]any); ok {
					for _, blk := range arr {
						bm, _ := blk.(map[string]any)
						switch bm["type"] {
						case "text":
							lastUserText += " " + fmt.Sprint(bm["text"])
						case "tool_result":
							hasToolResult = true
							lastUserText += " " + fmt.Sprint(bm["content"])
						}
					}
				} else if str, ok := mm["content"].(string); ok {
					lastUserText += " " + str
				}
			}
		}

		writeSSE := func(payload string) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, payload)
		}

		if strings.Contains(r.URL.Path, "chat/completions") {
			chunks := []string{
				`data: {"id":"cmpl_1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[{"index":0,"delta":{"role":"assistant","content":""},"finish_reason":null}]}`,
				`data: {"id":"cmpl_1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[{"index":0,"delta":{"content":"openai protocol ok"},"finish_reason":null}]}`,
				`data: {"id":"cmpl_1","object":"chat.completion.chunk","created":1,"model":"gpt-test","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}`,
				`data: [DONE]`,
			}
			writeSSE(strings.Join(chunks, "\n\n") + "\n\n")
			return
		}

		switch {
		case strings.Contains(bodyStr, "[g2:4xx-until-turn2]"):
			if !strings.Contains(bodyStr, "[g2:recover-now]") {
				s.failThenRecover.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"deterministic 400 model error"}}`)
				return
			}
			writeSSE(sseAnthropicText("recovered after retries_exhausted"))

		case strings.Contains(bodyStr, "[g2:5xx-exhaust]"):
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"api_error","message":"transient 500 upstream failure"}}`)
			return

		case strings.Contains(bodyStr, "[g2:slow-preempt]"):
			select {
			case s.preemptEntered <- struct{}{}:
			default:
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_slow\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-test\",\"stop_reason\":null,\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n")
				f.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-s.stopCh:
			case <-time.After(10 * time.Second):
			}

		case strings.Contains(bodyStr, "[g2:interrupt-slow]"):
			select {
			case s.interruptEntered <- struct{}{}:
			default:
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if f, ok := w.(http.Flusher); ok {
				_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_int\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"claude-test\",\"stop_reason\":null,\"usage\":{\"input_tokens\":1,\"output_tokens\":0}}}\n\n")
				f.Flush()
			}
			select {
			case <-r.Context().Done():
			case <-s.stopCh:
			case <-time.After(10 * time.Second):
			}

		case strings.Contains(bodyStr, "[g2:steer-part1]"):
			if strings.Contains(bodyStr, "[g2:steer-part2]") {
				writeSSE(sseAnthropicText("steered ack part1+part2"))
				return
			}
			select {
			case s.steerTurnEntered <- struct{}{}:
			default:
			}
			time.Sleep(250 * time.Millisecond)
			writeSSE(sseAnthropicText("steer part1 done"))

		case strings.Contains(bodyStr, "[g2:ask-sync]") && !hasToolResult:
			writeSSE(sseAnthropicToolUse("tu_ask_sync_1", "ask_user", map[string]any{
				"async": false,
				"steps": []map[string]any{{
					"id":       "env_step",
					"question": "Pick target?",
					"options": []map[string]any{
						{"id": "staging", "label": "Staging"},
						{"id": "prod", "label": "Prod"},
					},
				}},
			}))

		case strings.Contains(bodyStr, "[g2:ask-sync]") && hasToolResult:
			writeSSE(sseAnthropicText("sync ask resolved: " + strings.TrimSpace(lastUserText)))

		case strings.Contains(bodyStr, "[g2:ask-async]") && !strings.Contains(bodyStr, "ask_async_late_msg"):
			if !strings.Contains(bodyStr, "tu_ask_async_1") {
				writeSSE(sseAnthropicToolUse("tu_ask_async_1", "ask_user", map[string]any{
					"async": true,
					"steps": []map[string]any{{
						"id":       "mode_step",
						"question": "Continue async?",
						"options": []map[string]any{
							{"id": "yes", "label": "Yes"},
							{"id": "no", "label": "No"},
						},
					}},
				}))
				return
			}
			writeSSE(sseAnthropicText("async ack"))

		case strings.Contains(bodyStr, "[g2:ask-dismiss]") && !strings.Contains(bodyStr, "tu_ask_dismiss_1"):
			writeSSE(sseAnthropicToolUse("tu_ask_dismiss_1", "ask_user", map[string]any{
				"async": true,
				"steps": []map[string]any{{
					"id":       "d_step",
					"question": "Dismiss check?",
					"options": []map[string]any{
						{"id": "opt1", "label": "One"},
						{"id": "opt2", "label": "Two"},
					},
				}},
			}))

		case strings.Contains(bodyStr, "[g2:custom-tool]") && !hasToolResult:
			writeSSE(sseAnthropicToolUse("tu_cust_1", "lookup_weather", map[string]any{"city": "Hangzhou"}))

		case strings.Contains(bodyStr, "[g2:custom-tool]") && hasToolResult:
			writeSSE(sseAnthropicText("weather result: sunny"))

		case strings.Contains(bodyStr, "[g2:confirm-deny]") && !hasToolResult:
			writeSSE(sseAnthropicToolUse("tu_bash_deny_1", "bash", map[string]any{"command": "rm -rf /tmp/x"}))

		case strings.Contains(bodyStr, "[g2:confirm-deny]") && hasToolResult:
			writeSSE(sseAnthropicText("observed tool denial"))

		case strings.Contains(bodyStr, "[g2:turn2]"):
			writeSSE(sseAnthropicText("turn two complete"))

		case strings.Contains(bodyStr, "[g2:thinking]"):
			writeSSE(sseAnthropicThinkingAndText("deep reasoning chain", "final thinking answer"))

		default:
			writeSSE(sseAnthropicText("plain text ok"))
		}
	}))
	t.Cleanup(func() {
		close(s.stopCh)
		s.srv.Close()
	})
	return s
}

// behaviorMatrix is an installation of decl with a scripted model, a user and its key, an
// environment, and two agents on decl: agID has the built-in tools and the custom tool
// lookup_weather, and askConfirmAgID's built-in tools all ask first.
type behaviorMatrix struct {
	st                   *testStack
	llm                  *scriptedAnthropicServer
	ctx                  context.Context
	grp, key             string
	agID, askConfirmAgID string
	createAgent          func(name string, extra map[string]any) string
	createSession        func(agentID, title string) string
	waitTurnAfter        func(sid string, minSeq int64)
	headSeq              func(sid string) int64
	postMsg              func(sid, text string)
	events               func(sid string) []map[string]any
}

func newBehaviorMatrix(t *testing.T, decl contracts.HarnessDeclaration) *behaviorMatrix {
	st := newTestStack(t, nil, decl)
	llm := newScriptedAnthropicServer(t)
	ctx := context.Background()

	grp := "g2-group"
	u, _, err := st.builtin.CreateUser(ctx, "g2@test.local", "pass123456", grp)
	if err != nil {
		t.Fatal(err)
	}
	ak, err := st.builtin.CreateAPIKey(ctx, grp, u.UserID, "g2-key", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.models.Put(ctx, grp, store.ModelConfigInput{
		ModelAlias:    "builtin-mock",
		ProviderType:  "anthropic-messages",
		UpstreamModel: "claude-test",
		BaseURL:       llm.srv.URL,
		APIKey:        "sk-mock-g2",
		ThinkingLevel: "medium",
	}); err != nil {
		t.Fatal(err)
	}
	key := ak.PlainKey

	code, _, envResp, envRaw := httpJSON(t, "POST", st.srv.URL+"/cma/v1/environments?beta=true", key, nil, map[string]any{
		"name":   "g2-env",
		"config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "limited"}},
	})
	if code != 200 {
		t.Fatalf("create env %d: %s", code, envRaw)
	}
	envID := envResp["id"].(string)

	createAgent := func(name string, extra map[string]any) string {
		body := map[string]any{
			"name":    name,
			"harness": map[string]any{"id": decl.ID, "version": decl.Version},
			"model":   map[string]any{"id": "builtin-mock"},
			"tools": []map[string]any{
				{"type": "agent_toolset_20260401"},
				{
					"type":         "custom",
					"name":         "lookup_weather",
					"description":  "Lookup weather",
					"input_schema": map[string]any{"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
				},
			},
		}
		for k, v := range extra {
			if v == nil {
				delete(body, k)
				continue
			}
			body[k] = v
		}
		c, _, resp, raw := httpJSON(t, "POST", st.srv.URL+"/v1/agents", key, nil, body)
		if c != 200 {
			t.Fatalf("create agent %s failed %d: %s", name, c, raw)
		}
		return resp["id"].(string)
	}
	agID := createAgent("builtin-agent", nil)
	askConfirmAgID := createAgent("builtin-ask-agent", map[string]any{
		"tools": []map[string]any{{
			"type":           "agent_toolset_20260401",
			"default_config": map[string]any{"enabled": true, "permission_policy": map[string]any{"type": "always_ask"}},
		}},
	})

	createSession := func(agentID, title string) string {
		c, _, resp, raw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", key, nil, map[string]any{
			"agent": agentID, "environment_id": envID, "title": title,
		})
		if c != 200 {
			t.Fatalf("create session %s %d: %s", title, c, raw)
		}
		return resp["id"].(string)
	}
	waitTurnAfter := func(sid string, minSeq int64) {
		t.Helper()
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			h, err := st.es.Head(ctx, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})
			if err == nil && h != nil && h.LastSeq > minSeq && h.Status == contracts.ThreadStatusIdle {
				// Ensure latest event is not an unprocessed user.message waiting to be claimed.
				lim := 2
				evs, rErr := st.es.Read(ctx, contracts.ThreadRef{SessionID: sid, ThreadID: "main"}, contracts.EventQuery{AfterSeq: h.LastSeq - 1, Limit: &lim})
				if rErr == nil && len(evs) > 0 {
					last := evs[len(evs)-1]
					if last.Type == "session.status_idle" {
						return
					}
				}
			}
			time.Sleep(30 * time.Millisecond)
		}
		h, _ := st.es.Head(ctx, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})
		_, _, _, raw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sid+"/events?order=asc", key, nil, nil)
		t.Fatalf("timed out waiting for turn idle on %s (minSeq=%d head=%+v): %s", sid, minSeq, h, raw)
	}
	headSeq := func(sid string) int64 {
		h, err := st.es.Head(ctx, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})
		if err != nil || h == nil {
			return 0
		}
		return h.LastSeq
	}
	postMsg := func(sid, text string) {
		c, _, _, raw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sid+"/events", key, nil, map[string]any{
			"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": text}}}},
		})
		if c != 200 {
			t.Fatalf("post msg %d: %s", c, raw)
		}
	}
	events := func(sid string) []map[string]any {
		t.Helper()
		_, _, resp, raw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sid+"/events?order=asc&limit=500", key, nil, nil)
		data, ok := resp["data"].([]any)
		if !ok {
			t.Fatalf("list events of %s: %s", sid, raw)
		}
		out := make([]map[string]any, 0, len(data))
		for _, e := range data {
			out = append(out, e.(map[string]any))
		}
		return out
	}
	return &behaviorMatrix{
		st: st, llm: llm, ctx: ctx, grp: grp, key: key, agID: agID, askConfirmAgID: askConfirmAgID,
		createAgent: createAgent, createSession: createSession, waitTurnAfter: waitTurnAfter, headSeq: headSeq, postMsg: postMsg,
		events: events,
	}
}

func TestBuiltinHarnessFullBehaviorMatrix(t *testing.T) {
	decl, err := repoHarness(t, "builtin")
	if err != nil {
		t.Fatal(err)
	}
	m := newBehaviorMatrix(t, decl)
	st, llm, ctx, grp, key, agID := m.st, m.llm, m.ctx, m.grp, m.key, m.agID
	createAgent, createSession, waitTurnAfter, headSeq, postMsg := m.createAgent, m.createSession, m.waitTurnAfter, m.headSeq, m.postMsg

	// 1. Plain text + multi-turn + thinking dialect projection (/v1 vs /cma/v1).
	t.Run("PlainTextMultiTurnAndThinkingProjection", func(t *testing.T) {
		sid := createSession(agID, "plain-think")
		seq := headSeq(sid)
		postMsg(sid, "[g2:thinking]")
		waitTurnAfter(sid, seq)
		assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})

		if !llm.sawThinkingParam.Load() {
			t.Fatalf("expected thinking_level forwarded to mock Anthropic server")
		}
		_, _, _, v1Raw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sid+"/events?order=asc", key, nil, nil)
		_, _, _, cmaRaw := httpJSON(t, "GET", st.srv.URL+"/cma/v1/sessions/"+sid+"/events?beta=true&order=asc", key, nil, nil)
		if !strings.Contains(v1Raw, "agent.thinking") || !strings.Contains(v1Raw, "deep reasoning chain") {
			t.Fatalf("expected agent.thinking in /v1 events: %s", v1Raw)
		}
		if !strings.Contains(cmaRaw, "final thinking answer") {
			t.Fatalf("expected final answer in /cma/v1 events: %s", cmaRaw)
		}
		if strings.Contains(cmaRaw, "deep reasoning chain") {
			t.Fatalf("expected CMA dialect to strip thinking text vs /v1 MA dialect, got: %s", cmaRaw)
		}

		seq2 := headSeq(sid)
		postMsg(sid, "[g2:turn2]")
		waitTurnAfter(sid, seq2)
		_, _, _, ev2 := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sid+"/events?order=asc", key, nil, nil)
		if !strings.Contains(ev2, "turn two complete") {
			t.Fatalf("expected turn 2 reply, got: %s", ev2)
		}
		assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})
	})

	// An agent has the tools its definition lists. One that lists none is offered none, and
	// a call the model makes anyway is answered with an error instead of being run.
	t.Run("AgentWithoutToolsHasNone", func(t *testing.T) {
		if _, err := st.models.Put(ctx, grp, store.ModelConfigInput{
			ModelAlias: "toolless", ProviderType: "anthropic-messages", UpstreamModel: "toolless", BaseURL: llm.srv.URL,
		}); err != nil {
			t.Fatal(err)
		}
		sid := createSession(createAgent("toolless-agent", map[string]any{"model": map[string]any{"id": "toolless"}, "tools": nil}), "toolless")
		seq := headSeq(sid)
		postMsg(sid, "[g2:confirm-deny]")
		waitTurnAfter(sid, seq)
		llm.mu.Lock()
		offered := llm.requests["toolless"]["tools"]
		llm.mu.Unlock()
		if offered != nil {
			t.Errorf("the model was offered %v", offered)
		}
		_, _, _, raw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sid+"/events?order=asc", key, nil, nil)
		if !strings.Contains(raw, `This agent has no tool named \"bash\".`) || !strings.Contains(raw, "observed tool denial") || strings.Contains(raw, `"evaluated_permission":"allow"`) {
			t.Errorf("the call to bash was not refused: %s", raw)
		}
		assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})
	})

	// 4. Steering & user.interrupt & <100ms cancel preemption without harming co-tenant.
	t.Run("SteeringInterruptAndCancelPreemption", func(t *testing.T) {
		sidSteer := createSession(agID, "steer")
		postMsg(sidSteer, "[g2:steer-part1]")
		select {
		case <-llm.steerTurnEntered:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for steer turn1")
		}
		postMsg(sidSteer, "[g2:steer-part2]")
		waitSessionStatus(t, st, key, sidSteer, "idle")
		_, _, _, sEv := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sidSteer+"/events?order=asc", key, nil, nil)
		if !strings.Contains(sEv, "steered ack part1+part2") {
			t.Fatalf("expected mid-turn steering to deliver part2 in turn iteration, got: %s", sEv)
		}
		if idleCnt := strings.Count(sEv, `"session.status_idle"`); idleCnt != 1 {
			t.Fatalf("expected single session.status_idle proving mid-turn steering without extra turn, got %d: %s", idleCnt, sEv)
		}
		assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sidSteer, ThreadID: "main"})

		// user.interrupt mid-stream
		sidInt := createSession(agID, "interrupt")
		postMsg(sidInt, "[g2:interrupt-slow]")
		select {
		case <-llm.interruptEntered:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for slow interrupt turn")
		}
		iCode, _, _, iRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sidInt+"/events", key, nil, map[string]any{
			"events": []map[string]any{{"type": "user.interrupt"}},
		})
		if iCode != 200 {
			t.Fatalf("post user.interrupt %d: %s", iCode, iRaw)
		}
		waitSessionStatus(t, st, key, sidInt, "idle")
		assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sidInt, ThreadID: "main"})

		// Direct DriverProcess active-scope <100ms cancel preemption check while co-tenant keeps working.
		sidPreempt := createSession(agID, "preempt-direct")
		sidCoTenant := createSession(agID, "cotenant-direct")
		preemptRef := contracts.ThreadRef{SessionID: sidPreempt, ThreadID: "main"}
		claim, err := st.rq.ClaimThread(ctx, preemptRef, "g2-direct-test", 10_000)
		if err != nil || claim == nil {
			t.Fatalf("ClaimThread: claim=%v err=%v", claim, err)
		}
		if _, err := st.sl.PostMessage(ctx, preemptRef, contracts.RawJSON(`[{"type":"text","text":"[g2:slow-preempt]"}]`)); err != nil {
			t.Fatal(err)
		}
		dp, err := st.driverPool.Acquire(ctx, decl, sidPreempt, false)
		if err != nil {
			t.Fatal(err)
		}
		driveResCh := make(chan contracts.DriveResult, 1)
		driveErrCh := make(chan error, 1)
		scopeID := fmt.Sprintf("scope_active_%d", time.Now().UnixNano())
		binding := harness.ScopeBinding{
			ScopeID:   scopeID,
			GroupID:   grp,
			Ref:       preemptRef,
			Ownership: contracts.Ownership{Kind: contracts.OwnershipThread, Generation: claim.Epoch},
		}
		go func() {
			res, dErr := dp.Drive(ctx, binding, contracts.DriveParams{
				ScopeID:         scopeID,
				SessionID:       sidPreempt,
				ThreadID:        "main",
				HoldMs:          10_000,
				ResultTimeoutMs: 30_000,
				LLM: contracts.DriverLLMConfig{
					BaseURL: llm.srv.URL,
					APIKey:  "sk-mock-g2",
					Model:   "claude-test",
					API:     contracts.ModelProtocolAnthropicMessages,
				},
			})
			driveErrCh <- dErr
			driveResCh <- res
		}()
		select {
		case <-llm.preemptEntered:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for direct slow-preempt stream")
		}
		c1 := time.Now()
		if err := dp.Cancel(ctx, scopeID, "preempt_active"); err != nil {
			t.Fatalf("active dp.Cancel failed: %v", err)
		}
		if dt := time.Since(c1); dt > 100*time.Millisecond {
			t.Fatalf("active dp.Cancel took %v (>100ms)", dt)
		}
		dErr := <-driveErrCh
		dRes := <-driveResCh
		if dErr != nil || !dRes.Lost {
			t.Fatalf("expected active cancelled Drive to return Lost=true cleanly, got res=%+v err=%v", dRes, dErr)
		}
		// Delete preempted session before releasing lease so Runner does not re-claim slow-preempt.
		_, _, _, _ = httpJSON(t, "DELETE", st.srv.URL+"/v1/sessions/"+sidPreempt, key, nil, nil)
		_ = st.rq.Release(ctx, preemptRef, claim.Epoch, contracts.RunReleaseOptions{ResetAttempts: true})

		// Co-tenant running in the same shared DriverProcess must succeed unharmed.
		coSeq := headSeq(sidCoTenant)
		postMsg(sidCoTenant, "co-tenant hello")
		waitTurnAfter(sidCoTenant, coSeq)
		assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sidCoTenant, ThreadID: "main"})
	})

	// 5. Deterministic 4xx exhaustion + subsequent turn recovery.
	t.Run("Deterministic4xxRetriesExhaustedAndRecovery", func(t *testing.T) {
		sidErr := createSession(agID, "err-4xx")
		postMsg(sidErr, "[g2:4xx-until-turn2]")
		waitRetriesExhausted(t, st, key, sidErr)
		waitSessionStatus(t, st, key, sidErr, "idle")

		errSeq := headSeq(sidErr)
		postMsg(sidErr, "[g2:recover-now]")
		waitTurnAfter(sidErr, errSeq)
		_, _, _, evs := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sidErr+"/events?order=asc", key, nil, nil)
		if !strings.Contains(evs, "recovered after retries_exhausted") {
			t.Fatalf("expected recovery after retries_exhausted, got: %s", evs)
		}
		if calls := llm.failThenRecover.Load(); calls != 1 {
			t.Fatalf("expected deterministic 400 to fail fast without 3 retries, got %d LLM calls", calls)
		}

		// 500 errors retry up to Runner MaxAttempts (3) and settle as retries_exhausted with last_error.
		sid5xx := createSession(agID, "err-5xx")
		postMsg(sid5xx, "[g2:5xx-exhaust]")
		waitRetriesExhausted(t, st, key, sid5xx)
		waitSessionStatus(t, st, key, sid5xx, "idle")
		assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sidErr, ThreadID: "main"})
		assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sid5xx, ThreadID: "main"})
	})

	// 6. OpenAI-Completions protocol parity.
	t.Run("OpenAICompletionsProtocol", func(t *testing.T) {
		if _, err := st.models.Put(ctx, grp, store.ModelConfigInput{
			ModelAlias:    "builtin-openai",
			ProviderType:  "openai-completions",
			UpstreamModel: "gpt-test",
			BaseURL:       llm.srv.URL,
			APIKey:        "sk-openai-mock",
		}); err != nil {
			t.Fatal(err)
		}
		oaiAgID := createAgent("builtin-openai-agent", map[string]any{
			"model": map[string]any{"id": "builtin-openai"},
		})
		sidOAI := createSession(oaiAgID, "openai-protocol")
		oSeq := headSeq(sidOAI)
		postMsg(sidOAI, "hello openai completions")
		waitTurnAfter(sidOAI, oSeq)
		_, _, _, evRaw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sidOAI+"/events?order=asc", key, nil, nil)
		if !strings.Contains(evRaw, "openai protocol ok") {
			t.Fatalf("expected openai-completions turn completion, got: %s", evRaw)
		}
		assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sidOAI, ThreadID: "main"})
	})

	// A model saved without a key is called without a credential; one with a key sends it.
	t.Run("ModelWithoutKeySendsNoCredential", func(t *testing.T) {
		for model, protocol := range map[string]string{"local-messages": "anthropic-messages", "local-completions": "openai-completions"} {
			if _, err := st.models.Put(ctx, grp, store.ModelConfigInput{
				ModelAlias: model, ProviderType: protocol, UpstreamModel: model, BaseURL: llm.srv.URL,
			}); err != nil {
				t.Fatalf("a model config without a key: %v", err)
			}
			sid := createSession(createAgent(model+"-agent", map[string]any{"model": map[string]any{"id": model}}), model)
			seq := headSeq(sid)
			postMsg(sid, "hello "+model)
			waitTurnAfter(sid, seq)
			llm.mu.Lock()
			sent, called := llm.credentials[model]
			llm.mu.Unlock()
			if !called || len(sent) != 0 {
				t.Errorf("%s: called=%v, credential headers %q", model, called, sent)
			}
		}
		llm.mu.Lock()
		defer llm.mu.Unlock()
		if got := llm.credentials["claude-test"]; len(got) != 1 || got[0] != "sk-mock-g2" {
			t.Errorf("the model with a key sent %q", got)
		}
		if got := llm.credentials["gpt-test"]; len(got) != 1 || got[0] != "Bearer sk-openai-mock" {
			t.Errorf("the completions model with a key sent %q", got)
		}
	})

	// What a model config states about its model reaches the request: the output limit as
	// max_tokens, and no thinking for a model said not to think. A config that states
	// nothing is called as before.
	t.Run("ModelLimitsAndThinkingReachTheRequest", func(t *testing.T) {
		for model, tc := range map[string]struct {
			protocol, info string
			maxTokens      float64
			thinking       bool
		}{
			"plain-messages":      {"anthropic-messages", ``, 8192, true},
			"limited-messages":    {"anthropic-messages", `{"limit":{"context":262144,"output":4096},"reasoning":true}`, 4096, true},
			"unthinking-messages": {"anthropic-messages", `{"limit":{"context":262144},"reasoning":false}`, 8192, false},
			"plain-completions":   {"openai-completions", ``, 8192, false},
			"limited-completions": {"openai-completions", `{"limit":{"output":2048}}`, 2048, false},
		} {
			in := store.ModelConfigInput{ModelAlias: model, ProviderType: tc.protocol, UpstreamModel: model, BaseURL: llm.srv.URL}
			if tc.info != "" {
				in.Info = json.RawMessage(tc.info)
			}
			if _, err := st.models.Put(ctx, grp, in); err != nil {
				t.Fatalf("%s: %v", model, err)
			}
			sid := createSession(createAgent(model+"-agent", map[string]any{"model": map[string]any{"id": model}}), model)
			seq := headSeq(sid)
			postMsg(sid, "hello "+model)
			waitTurnAfter(sid, seq)
			llm.mu.Lock()
			req := llm.requests[model]
			llm.mu.Unlock()
			if req["max_tokens"] != tc.maxTokens || (req["thinking"] != nil) != tc.thinking {
				t.Errorf("%s: max_tokens %v, thinking %v", model, req["max_tokens"], req["thinking"])
			}
		}
	})

	// 7. Agent with registered skill triggers runner.skills.getSkills via host.skills.registry.
	t.Run("SkillsRegistryAndHostWiring", func(t *testing.T) {
		if err := st.skills.PutSkill(ctx, grp, contracts.SkillRecord{
			Name:        "g2-demo-skill",
			Version:     "1",
			Description: "Skill description for G2 verification",
			SkillMd:     "# G2 Demo Skill\nUse carefully.",
		}); err != nil {
			t.Fatalf("PutSkill: %v", err)
		}
		skillHead, err := st.agents.CreateOrUpdateAgent(ctx, grp, "", nil, func(agentID string, version int64) (contracts.RawJSON, error) {
			b, err := json.Marshal(map[string]any{
				"id":      agentID,
				"version": version,
				"name":    "builtin-skill-agent",
				"harness": map[string]any{"id": decl.ID, "version": decl.Version},
				"model":   map[string]any{"id": "builtin-mock"},
				"tools":   []map[string]any{{"type": "agent_toolset_20260401"}},
				"skills":  []map[string]any{{"name": "g2-demo-skill", "version": "1"}},
			})
			return contracts.RawJSON(b), err
		})
		if err != nil {
			t.Fatalf("CreateOrUpdateAgent skill agent: %v", err)
		}
		sidSkill := createSession(skillHead.AgentID, "skill-session")
		seq := headSeq(sidSkill)
		postMsg(sidSkill, "[g2:turn2]")
		waitTurnAfter(sidSkill, seq)
		if !llm.sawSkillCatalog.Load() {
			t.Fatalf("expected driver host.skills.registry to resolve g2-demo-skill into system prompt catalog")
		}
		assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sidSkill, ThreadID: "main"})
	})
}

// A custom tool's call waits for the caller's result, a built-in tool that asks waits for the
// user's confirmation, and ask_user waits for the user's answer, on every engine.
func TestBehaviorMatrixOnEachEngine(t *testing.T) {
	for _, row := range engineRows {
		t.Run(row.id, func(t *testing.T) {
			decl := row.harness(t)
			m := newBehaviorMatrix(t, decl)
			st, ctx, key, agID, askConfirmAgID := m.st, m.ctx, m.key, m.agID, m.askConfirmAgID
			createSession, waitTurnAfter, headSeq := m.createSession, m.waitTurnAfter, m.headSeq
			postMsg := m.postMsg

			t.Run("CustomToolAndToolConfirmationDeny", func(t *testing.T) {
				sidCustom := createSession(agID, "custom-tool")
				cSeq := headSeq(sidCustom)
				postMsg(sidCustom, "[g2:custom-tool]")
				waitTurnAfter(sidCustom, cSeq)
				cSeq2 := headSeq(sidCustom)
				cCode, _, _, cRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sidCustom+"/events", key, nil, map[string]any{
					"events": []map[string]any{{
						"type":               "user.custom_tool_result",
						"custom_tool_use_id": "tu_cust_1",
						"content":            []map[string]any{{"type": "text", "text": "sunny 24C"}},
					}},
				})
				if cCode != 200 {
					t.Fatalf("submit custom_tool_result failed %d: %s", cCode, cRaw)
				}
				waitTurnAfter(sidCustom, cSeq2)
				_, _, _, cEv := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sidCustom+"/events?order=asc", key, nil, nil)
				if !strings.Contains(cEv, "weather result: sunny") {
					t.Fatalf("expected custom tool continuation, got: %s", cEv)
				}
				// Duplicate custom_tool_result must propagate ToolCallClosedError with Ref and ToolUseID intact.
				dupIn, _ := json.Marshal(map[string]any{
					"type":               "user.custom_tool_result",
					"custom_tool_use_id": "tu_cust_1",
					"content":            []map[string]any{{"type": "text", "text": "duplicate"}},
				})
				_, dupErr := st.answerPool.SubmitCustomToolResult(ctx, decl, contracts.SubmitCustomToolResultParams{
					SessionID: sidCustom,
					ThreadID:  contracts.MainThreadID,
					Input:     contracts.RawJSON(dupIn),
				})
				var closedErr *store.ToolCallClosedError
				if !errors.As(dupErr, &closedErr) || closedErr.ToolUseID != "tu_cust_1" || closedErr.Ref.SessionID != sidCustom {
					t.Fatalf("expected ToolCallClosedError{SessionID:%s ToolUseID:tu_cust_1}, got err=%v (%+v)", sidCustom, dupErr, closedErr)
				}

				// Tool confirmation deny on always_ask sandbox agent
				sidConf := createSession(askConfirmAgID, "confirm-deny")
				confSeq := headSeq(sidConf)
				postMsg(sidConf, "[g2:confirm-deny]")
				waitTurnAfter(sidConf, confSeq)
				confSeq2 := headSeq(sidConf)
				dCode, _, _, dRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sidConf+"/events", key, nil, map[string]any{
					"events": []map[string]any{{
						"type":         "user.tool_confirmation",
						"tool_use_id":  "tu_bash_deny_1",
						"result":       "deny",
						"deny_message": "blocked by user policy",
					}},
				})
				if dCode != 200 {
					t.Fatalf("deny confirmation failed %d: %s", dCode, dRaw)
				}
				waitTurnAfter(sidConf, confSeq2)
				_, _, _, dEv := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sidConf+"/events?order=asc", key, nil, nil)
				if !strings.Contains(dEv, "observed tool denial") {
					t.Fatalf("expected LLM response after denial, got: %s", dEv)
				}
				assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sidCustom, ThreadID: "main"})
				assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sidConf, ThreadID: "main"})
			})

			answer := func(sid, toolUseID string, payload map[string]any) (int, string) {
				text, _ := json.Marshal(payload)
				code, _, _, raw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sid+"/events", key, nil, map[string]any{
					"events": []map[string]any{{
						"type":               "user.custom_tool_result",
						"custom_tool_use_id": toolUseID,
						"content":            []map[string]any{{"type": "text", "text": string(text)}},
					}},
				})
				return code, raw
			}
			pick := func(step, option string) map[string]any {
				return map[string]any{"answers": []map[string]any{{"stepId": step, "selectedOptionIds": []string{option}, "selectedOther": false}}}
			}

			// ask_user: a sync question waits on the user and its answer continues the turn; a bad
			// answer is a 400 and a second one a 409; an async question's answer, and one sent after
			// a newer message, arrive as messages; a dismissed one is dropped.
			t.Run("AskUserAnswerPoolMatrix", func(t *testing.T) {
				t.Run("SyncAnswerContinuesTheTurn", func(t *testing.T) {
					sid := createSession(agID, "ask-sync")
					seq := headSeq(sid)
					postMsg(sid, "[g2:ask-sync]")
					waitTurnAfter(sid, seq)
					assertAskShown(t, m.events(sid), "tu_ask_sync_1", "Pick target?")
					if code, raw := answer(sid, "tu_ask_sync_1", pick("unknown_step", "x")); code != 400 {
						t.Fatalf("expected 400 for invalid ask_user answer, got %d: %s", code, raw)
					}
					seq2 := headSeq(sid)
					if code, raw := answer(sid, "tu_ask_sync_1", pick("env_step", "staging")); code != 200 {
						t.Fatalf("expected 200 for valid ask_user answer, got %d: %s", code, raw)
					}
					if code, raw := answer(sid, "tu_ask_sync_1", pick("env_step", "staging")); code != 409 {
						t.Fatalf("expected 409 for duplicate ask_user answer, got %d: %s", code, raw)
					}
					waitTurnAfter(sid, seq2)
					if got := askReplies(m.events(sid)); len(got) != 1 || !strings.Contains(got[0], "Staging") {
						t.Fatalf("expected one reply carrying the answer, got %q", got)
					}
					assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})
				})

				t.Run("AsyncAnswerArrivesAsMessage", func(t *testing.T) {
					sid := createSession(agID, "ask-async")
					seq := headSeq(sid)
					postMsg(sid, "[g2:ask-async]")
					waitTurnAfter(sid, seq)
					if uses := askUses(m.events(sid), "tu_ask_async_1"); uses != 1 {
						t.Fatalf("expected the async question as one ask_user use, got %d", uses)
					}
					if code, raw := answer(sid, "tu_ask_async_1", pick("mode_step", "yes")); code != 200 {
						t.Fatalf("expected 200 for late async ask_user answer, got %d: %s", code, raw)
					}
					waitSessionStatus(t, st, key, sid, "idle")
					assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})
				})

				// A message sent instead of an answer closes the question unanswered and joins the
				// turn: the model call after the question has the message, and no turn of its own
				// follows for it. An answer sent after that arrives as a message.
				t.Run("MessageInsteadJoinsTheTurn", func(t *testing.T) {
					sid := createSession(agID, "ask-sync-late")
					seq := headSeq(sid)
					postMsg(sid, "[g2:ask-sync]")
					waitTurnAfter(sid, seq)
					assertAskShown(t, m.events(sid), "tu_ask_sync_1", "Pick target?")
					seq2 := headSeq(sid)
					postMsg(sid, "actually never mind that question")
					waitTurnAfter(sid, seq2)
					evs := m.events(sid)
					if got := askReplies(evs); len(got) != 1 || !strings.Contains(got[0], "actually never mind that question") {
						t.Fatalf("expected the message in the one reply after the question, got %q", got)
					}
					if !hasToolResult(evs, "tu_ask_sync_1") {
						t.Fatalf("expected the question closed with a result: %v", evs)
					}
					if code, raw := answer(sid, "tu_ask_sync_1", pick("env_step", "prod")); code != 200 {
						t.Fatalf("expected 200 converting late sync ask_user after new_message, got %d: %s", code, raw)
					}
					waitTurnAfter(sid, seq2+1)
					assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})
				})

				t.Run("LateDismissIsDropped", func(t *testing.T) {
					sid := createSession(agID, "ask-dismiss")
					seq := headSeq(sid)
					postMsg(sid, "[g2:ask-dismiss]")
					waitTurnAfter(sid, seq)
					if code, raw := answer(sid, "tu_ask_dismiss_1", map[string]any{"dismissed": true}); code != 200 {
						t.Fatalf("expected 200 for dismissed ask_user, got %d: %s", code, raw)
					}
					waitSessionStatus(t, st, key, sid, "idle")
					assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})
				})

				// A question stays open while its engine restarts, and an answer posted after is used.
				t.Run("OpenAcrossRestart", func(t *testing.T) {
					sid := createSession(agID, "ask-restart")
					seq := headSeq(sid)
					postMsg(sid, "[g2:ask-sync]")
					waitTurnAfter(sid, seq)
					// Kill the engine while the question waits, and give the runner time to drive the
					// session again on a new process before the answer comes.
					st.driverPool.CloseAll()
					time.Sleep(2 * time.Second)
					assertAskShown(t, m.events(sid), "tu_ask_sync_1", "Pick target?")
					if code, raw := answer(sid, "tu_ask_sync_1", pick("env_step", "prod")); code != 200 {
						t.Fatalf("expected 200 for the answer after the restart, got %d: %s", code, raw)
					}
					// The answer ends the turn, whichever run of the engine takes it; a run that
					// started on the restart may idle requires_action once more before it does.
					evs := m.events(sid)
					for deadline := time.Now().Add(15 * time.Second); stopReason(evs) != "end_turn" && time.Now().Before(deadline); evs = m.events(sid) {
						time.Sleep(50 * time.Millisecond)
					}
					if got := askReplies(evs); len(got) != 1 || !strings.Contains(got[0], "Prod") {
						t.Fatalf("expected one reply carrying the answer, got %q", got)
					}
					if uses := askUses(evs, "tu_ask_sync_1"); uses != 1 {
						t.Fatalf("expected the question asked once, got %d", uses)
					}
					assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})
				})
			})
		})
	}
}

// assertAskShown fails t unless the session shows the question as clients see builtin's ask_user:
// an agent.custom_tool_use named ask_user that carries it, and the session idle requires_action
// listing it.
func assertAskShown(t *testing.T, evs []map[string]any, id, question string) {
	t.Helper()
	if askUses(evs, id) != 1 {
		t.Fatalf("expected one ask_user use %s: %v", id, evs)
	}
	for _, e := range evs {
		if e["type"] == "agent.custom_tool_use" && e["id"] == id && !strings.Contains(fmt.Sprint(e["input"]), question) {
			t.Fatalf("the ask_user use does not carry %q: %v", question, e)
		}
	}
	if got, want := fmt.Sprint(lastIdle(evs)["stop_reason"]), fmt.Sprintf("map[event_ids:[%s] type:requires_action]", id); got != want {
		t.Fatalf("expected the session idle %s, got %s", want, got)
	}
}

// lastIdle gives the session's latest session.status_idle event.
func lastIdle(evs []map[string]any) map[string]any {
	var idle map[string]any
	for _, e := range evs {
		if e["type"] == "session.status_idle" {
			idle = e
		}
	}
	return idle
}

// stopReason gives the type of the latest idle's stop reason.
func stopReason(evs []map[string]any) string {
	reason, _ := lastIdle(evs)["stop_reason"].(map[string]any)
	typ, _ := reason["type"].(string)
	return typ
}

// askUses counts the session's ask_user uses with the tool use id.
func askUses(evs []map[string]any, id string) int {
	n := 0
	for _, e := range evs {
		if e["type"] == "agent.custom_tool_use" && e["id"] == id && e["name"] == "ask_user" {
			n++
		}
	}
	return n
}

// askReplies gives the texts of the scripted model's replies after a question.
func askReplies(evs []map[string]any) []string {
	var out []string
	for _, e := range evs {
		if text := fmt.Sprint(e["content"]); e["type"] == "agent.message" && strings.Contains(text, "sync ask resolved:") {
			out = append(out, text)
		}
	}
	return out
}

// hasToolResult says whether the call has an agent.tool_result.
func hasToolResult(evs []map[string]any, id string) bool {
	for _, e := range evs {
		if e["type"] == "agent.tool_result" && e["tool_use_id"] == id {
			return true
		}
	}
	return false
}

func TestRealModelSmoke(t *testing.T) {
	if os.Getenv("OAC_REAL_LLM_TEST") != "1" {
		t.Skip("set OAC_REAL_LLM_TEST=1 to run real-model verification")
	}
	baseURL := strings.TrimSpace(os.Getenv("MA_INFERENCE__BASE_URL"))
	if baseURL == "" {
		baseURL = strings.TrimSpace(os.Getenv("OAC_REAL_BASE_URL"))
	}
	apiKey := strings.TrimSpace(os.Getenv("MA_INFERENCE__API_KEY"))
	if apiKey == "" {
		apiKey = strings.TrimSpace(os.Getenv("OAC_REAL_API_KEY"))
	}
	modelID := strings.TrimSpace(os.Getenv("MA_INFERENCE__DEFAULT_MODEL"))
	if modelID == "" {
		modelID = strings.TrimSpace(os.Getenv("OAC_REAL_MODEL"))
	}
	if baseURL == "" || apiKey == "" || modelID == "" {
		t.Fatalf("missing MA_INFERENCE__BASE_URL / API_KEY / DEFAULT_MODEL in env")
	}

	decl, err := repoHarness(t, "builtin")
	if err != nil {
		t.Fatal(err)
	}
	st := newTestStack(t, []string{"NODE_USE_ENV_PROXY=1"}, decl)
	ctx := context.Background()

	const grp = "g2-real"
	u, _, err := st.builtin.CreateUser(ctx, "real@test.local", "pass123456", grp)
	if err != nil {
		t.Fatal(err)
	}
	ak, err := st.builtin.CreateAPIKey(ctx, grp, u.UserID, "real-key", 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.models.Put(ctx, grp, store.ModelConfigInput{
		ModelAlias:    modelID,
		ProviderType:  "anthropic-messages",
		UpstreamModel: modelID,
		BaseURL:       baseURL,
		APIKey:        apiKey,
		ThinkingLevel: "low",
	}); err != nil {
		t.Fatal(err)
	}
	key := ak.PlainKey

	c, _, envResp, envRaw := httpJSON(t, "POST", st.srv.URL+"/cma/v1/environments?beta=true", key, nil, map[string]any{
		"name":   "real-env",
		"config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "limited"}},
	})
	if c != 200 {
		t.Fatalf("create env %d: %s", c, envRaw)
	}
	c, _, agResp, agRaw := httpJSON(t, "POST", st.srv.URL+"/v1/agents", key, nil, map[string]any{
		"name":    "RealAgent",
		"harness": map[string]any{"id": decl.ID, "version": decl.Version},
		"model":   map[string]any{"id": modelID},
		"tools":   []map[string]any{{"type": "agent_toolset_20260401"}},
	})
	if c != 200 {
		t.Fatalf("create agent %d: %s", c, agRaw)
	}
	c, _, sResp, sRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", key, nil, map[string]any{
		"agent": agResp["id"], "environment_id": envResp["id"], "title": "real-smoke",
	})
	if c != 200 {
		t.Fatalf("create session %d: %s", c, sRaw)
	}
	sid := sResp["id"].(string)

	c, _, _, mRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+sid+"/events", key, nil, map[string]any{
		"events": []map[string]any{{
			"type":    "user.message",
			"content": []map[string]any{{"type": "text", "text": "Reply with the exact word OAC_G2_OK and nothing else."}},
		}},
	})
	if c != 200 {
		t.Fatalf("post real msg %d: %s", c, mRaw)
	}

	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) {
		_, _, m, _ := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sid, key, nil, nil)
		if m["status"] == "idle" {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	_, _, _, evRaw := httpJSON(t, "GET", st.srv.URL+"/v1/sessions/"+sid+"/events?order=asc", key, nil, nil)
	if !strings.Contains(evRaw, "OAC_G2_OK") {
		t.Fatalf("expected OAC_G2_OK in real-model output, got: %s", evRaw)
	}
	assertHeadMatchesRebuild(t, st, contracts.ThreadRef{SessionID: sid, ThreadID: "main"})
}
