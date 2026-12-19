package integration_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// usageEndpoint is a model endpoint that answers every request with one line of text and
// the same usage on both protocols: 20 input tokens sent new, 100 read from a cache, 30
// output tokens of which 12 were reasoning. The Messages protocol also counts 7 tokens
// written to the cache; Chat Completions has no such count.
func usageEndpoint(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		switch r.URL.Path {
		case "/v1/messages":
			fmt.Fprint(w, sseAnthropicChunks([]map[string]any{
				{"event": "message_start", "data": map[string]any{"type": "message_start", "message": map[string]any{"model": "m", "usage": map[string]any{"input_tokens": 20, "cache_creation_input_tokens": 7, "cache_read_input_tokens": 100, "output_tokens": 1}}}},
				{"event": "content_block_start", "data": map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "text", "text": "done"}}},
				{"event": "content_block_stop", "data": map[string]any{"type": "content_block_stop", "index": 0}},
				{"event": "message_delta", "data": map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "end_turn"}, "usage": map[string]any{"output_tokens": 30}}},
				{"event": "message_stop", "data": map[string]any{"type": "message_stop"}},
			}))
		case "/v1/chat/completions":
			fmt.Fprint(w, `data: {"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"done"},"finish_reason":"stop"}]}`+"\n\n"+
				`data: {"model":"m","choices":[],"usage":{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150,"prompt_tokens_details":{"cached_tokens":100},"completion_tokens_details":{"reasoning_tokens":12}}}`+"\n\n"+
				"data: [DONE]\n\n")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// What the model's endpoint says a request used is what the session reports, what its
// budget is held to, what its cost is priced from and what its usage segment carries.
func TestModelUsageReachesSessionBudgetCostAndSegments(t *testing.T) {
	for _, row := range engineRows {
		t.Run(row.id, func(t *testing.T) { modelUsageReachesSessionBudgetCostAndSegments(t, row.harness(t)) })
	}
}

func modelUsageReachesSessionBudgetCostAndSegments(t *testing.T, decl contracts.HarnessDeclaration) {
	st := newTestStack(t, nil, decl)
	ctx := context.Background()
	const grp = "usage-group"
	u, _, err := st.builtin.CreateUser(ctx, "usage@test.local", "pass123456", grp)
	if err != nil {
		t.Fatal(err)
	}
	ak, err := st.builtin.CreateAPIKey(ctx, grp, u.UserID, "usage-key", 0)
	if err != nil {
		t.Fatal(err)
	}
	key, endpoint := ak.PlainKey, usageEndpoint(t)
	call := func(method, path string, body any) map[string]any {
		t.Helper()
		code, _, resp, raw := httpJSON(t, method, st.srv.URL+path, key, nil, body)
		if code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return resp
	}
	env := call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud"}})["id"]
	say := func(session, text string) (int, string) {
		code, _, _, raw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions/"+session+"/events", key, nil, map[string]any{
			"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": text}}}},
		})
		return code, raw
	}
	// Waits for the session's nth stop and gives its reason.
	stopped := func(session string, n int) string {
		t.Helper()
		var raw string
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(30 * time.Millisecond) {
			evs, err := st.es.Read(ctx, contracts.ThreadRef{SessionID: session, ThreadID: "main"}, contracts.EventQuery{Types: []string{"session.status_idle"}})
			if err != nil {
				t.Fatal(err)
			}
			if len(evs) >= n {
				// The lease is released after the stop is written.
				if h, _ := st.es.Head(ctx, contracts.ThreadRef{SessionID: session, ThreadID: "main"}); h != nil && h.Status == contracts.ThreadStatusIdle {
					return string(evs[n-1].Body)
				}
			}
			raw = fmt.Sprint(len(evs))
		}
		t.Fatalf("session %s stopped %s times, want %d", session, raw, n)
		return ""
	}

	// The price per million tokens: cache reads cost a tenth of input, cache writes more.
	const price = `{"cost":{"input":3,"output":15,"cache_read":0.3,"cache_write":3.75}}`
	for _, tc := range []struct {
		protocol   string
		cacheWrite float64
		cost       [2]string // after one request and after two
	}{
		{"anthropic-messages", 7, [2]string{"0.000566", "0.001133"}},
		{"openai-completions", 0, [2]string{"0.000540", "0.001080"}},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			// A completions base URL ends in /v1, a messages one does not (docs/contracts.md).
			base := endpoint
			if tc.protocol == "openai-completions" {
				base += "/v1"
			}
			if _, err := st.models.Put(ctx, grp, store.ModelConfigInput{
				ModelAlias: tc.protocol, ProviderType: tc.protocol, UpstreamModel: "m", BaseURL: base, APIKey: "none", Info: []byte(price),
			}); err != nil {
				t.Fatal(err)
			}
			agent := call("POST", "/v1/agents", map[string]any{"name": tc.protocol, "model": tc.protocol, "harness": map[string]any{"id": decl.ID}})["id"]
			session := call("POST", "/v1/sessions", map[string]any{"agent": agent, "environment_id": env})["id"].(string)

			for turn := 1; turn <= 2; turn++ {
				if code, raw := say(session, "hello"); code != http.StatusOK {
					t.Fatalf("message %d: %d %s", turn, code, raw)
				}
				if reason := stopped(session, turn); !strings.Contains(reason, `"end_turn"`) {
					t.Fatalf("turn %d stopped with %s", turn, reason)
				}
				n := float64(turn)
				want := map[string]any{
					"input_tokens": 20 * n, "output_tokens": 30 * n, "cache_read_input_tokens": 100 * n, "cache_creation_input_tokens": tc.cacheWrite * n,
				}
				usage := call("GET", "/v1/sessions/"+session, nil)["usage"].(map[string]any)
				thread := call("GET", "/v1/sessions/"+session+"/threads/main", nil)["usage"].(map[string]any)
				for name, tokens := range want {
					if usage[name] != tokens || thread[name] != tokens {
						t.Errorf("after %d requests %s is %v on the session and %v on its thread, want %v", turn, name, usage[name], thread[name], tokens)
					}
				}
				if cost, _ := usage["list_cost"].(map[string]any); cost["amount"] != tc.cost[turn-1] || cost["currency"] != "USD" {
					t.Errorf("after %d requests list_cost is %v, want %s USD", turn, usage["list_cost"], tc.cost[turn-1])
				}
			}

			// Both turns ran in one stretch of the session, or in two: their segments carry
			// the same tokens between them.
			segments := call("GET", "/v1/usage/segments?session_id="+session, nil)["data"].([]any)
			sum := map[string]float64{}
			for _, s := range segments {
				for _, name := range []string{"input_tokens", "output_tokens", "cache_read_tokens", "cache_creation_tokens"} {
					sum[name] += s.(map[string]any)[name].(float64)
				}
			}
			if len(segments) == 0 || sum["input_tokens"] != 40 || sum["output_tokens"] != 60 || sum["cache_read_tokens"] != 200 || sum["cache_creation_tokens"] != 2*tc.cacheWrite {
				t.Errorf("usage segments carry %v", sum)
			}

			// A request uses 150 tokens on this protocol, 157 on the other. The first leaves
			// the session under its limit of 200; the second takes it over, and it is stopped.
			limited := call("POST", "/v1/sessions", map[string]any{"agent": agent, "environment_id": env, "budget": map[string]any{"type": "limit", "max_tokens": 200}})["id"].(string)
			if code, raw := say(limited, "one"); code != http.StatusOK {
				t.Fatalf("first message: %d %s", code, raw)
			}
			if reason := stopped(limited, 1); !strings.Contains(reason, `"end_turn"`) {
				t.Fatalf("under the limit, stopped with %s", reason)
			}
			if code, raw := say(limited, "two"); code != http.StatusOK {
				t.Fatalf("second message: %d %s", code, raw)
			}
			if reason := stopped(limited, 3); !strings.Contains(reason, `"budget_reached"`) {
				t.Fatalf("over the limit, stopped with %s", reason)
			}
			if code, raw := say(limited, "three"); code != http.StatusBadRequest || !strings.Contains(raw, "budget") {
				t.Fatalf("a message to a session over its limit: %d %s", code, raw)
			}
		})
	}
}
