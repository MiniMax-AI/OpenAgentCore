package integration_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

type modelGate struct {
	url                     string
	fail                    func(n int) int
	holdFirst, firstArrived chan struct{}

	mu     sync.Mutex
	bodies []string
}

func newModelGate(t *testing.T, scripted string, fail func(n int) int) *modelGate {
	t.Helper()
	target, err := url.Parse(scripted)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	proxy.FlushInterval = -1
	g := &modelGate{fail: fail}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		g.mu.Lock()
		g.bodies = append(g.bodies, string(body))
		n := len(g.bodies)
		g.mu.Unlock()
		if n == 1 && g.holdFirst != nil {
			close(g.firstArrived)
			<-g.holdFirst
		}
		if status := g.fail(n); status != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(status)
			fmt.Fprintf(w, `{"type":"error","error":{"type":"api_error","message":"the endpoint answered %d"}}`, status)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	g.url = srv.URL
	return g
}

func (g *modelGate) posts() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.bodies)
}

func (g *modelGate) sent() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.bodies...)
}

func failsWith(status int) func(int) int { return func(int) int { return status } }

func answers(int) int { return 0 }

func firstFail(k, status int) func(int) int {
	return func(n int) int {
		if n <= k {
			return status
		}
		return 0
	}
}

type fallbackWorld struct {
	in       *installation
	row      engineRow
	env      string
	scripted string
}

func newFallbackWorld(t *testing.T, row engineRow) *fallbackWorld {
	t.Helper()
	scripted := startScriptedModel(t)
	in := newInstallation(t)
	in.installRow(row)
	in.start(row.id)
	in.firstAccount()
	env := in.call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	return &fallbackWorld{in: in, row: row, env: env["id"].(string), scripted: scripted}
}

func (w *fallbackWorld) model(alias, upstream string, g *modelGate, extra map[string]any) {
	w.in.t.Helper()
	body := map[string]any{"model_alias": alias, "provider_type": "anthropic-messages", "upstream_model": upstream, "base_url": g.url, "api_key": "sk-" + alias}
	for k, v := range extra {
		body[k] = v
	}
	w.in.call("POST", "/v1/model_configs", body, 200)
}

func (w *fallbackWorld) agent(name, model, fallback string, extra map[string]any) string {
	w.in.t.Helper()
	body := map[string]any{"name": name, "description": name + " does the work it is given", "model": model, "harness": map[string]any{"id": w.row.id},
		"tools": []any{map[string]any{"type": "agent_toolset_20260401"}}}
	if fallback != "" {
		body["fallback_model"] = fallback
	}
	for k, v := range extra {
		body[k] = v
	}
	return w.in.call("POST", "/v1/agents", body, 200)["id"].(string)
}

func (w *fallbackWorld) useSubtest(t *testing.T) {
	parent := w.in.t
	w.in.t = t
	t.Cleanup(func() { w.in.t = parent })
}

func (w *fallbackWorld) session(agent, text string) string {
	w.in.t.Helper()
	return w.in.call("POST", "/v1/sessions", map[string]any{"agent": agent, "environment_id": w.env, "initial_events": []any{message(text)}}, 200)["id"].(string)
}

func (w *fallbackWorld) stopped(sid string, n int) string {
	w.in.t.Helper()
	for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		_, evs := w.in.events(sid)
		var stops []string
		failure := ""
		for _, e := range evs {
			switch e["type"] {
			case "session.error":
				failure, _ = e["error"].(map[string]any)["message"].(string)
			case "session.status_idle":
				stop := e["stop_reason"].(map[string]any)["type"].(string)
				if failure != "" {
					stop += ": " + failure
				}
				stops, failure = append(stops, stop), ""
			}
		}
		if len(stops) >= n {
			return stops[n-1]
		}
	}
	w.in.t.Fatalf("session %s did not stop %d times:\n%s\n%s", sid, n, mustEvents(w.in, sid), w.in.log)
	return ""
}

func (w *fallbackWorld) switches(sid string) []string {
	w.in.t.Helper()
	_, evs := w.in.events(sid)
	var out []string
	for _, e := range evs {
		if e["type"] != "session.model_switched" {
			continue
		}
		s := e["model"].(map[string]any)["id"].(string) + "->" + e["fallback_model"].(map[string]any)["id"].(string)
		if thread, _ := e["session_thread_id"].(string); thread != "" {
			s += " in a child"
		}
		out = append(out, s)
	}
	return out
}

func (w *fallbackWorld) answeredBy(sid string) []string {
	w.in.t.Helper()
	var out []string
	for _, s := range mcodeSpans(w.in.t, w.in, sid) {
		if s.Outcome == "success" {
			out = append(out, s.Model)
		}
	}
	return out
}

func (w *fallbackWorld) checkSwitchTrace(sid, from, to, reason, retries, status string, want int) {
	w.in.t.Helper()
	trace := w.in.call("GET", "/v1/sessions/"+sid+"/trace", nil, 200)
	n := 0
	for _, raw := range trace["spans"].([]any) {
		span := raw.(map[string]any)
		a, _ := span["attributes"].(map[string]any)
		if a["fallback_model"] == nil {
			continue
		}
		n++
		delay, err := strconv.ParseInt(fmt.Sprint(a["switch_delay_ms"]), 10, 64)
		if span["status"] != "error" || !strings.Contains(fmt.Sprint(span["output_preview"]), reason) ||
			a["model_alias"] != from || a["fallback_model"] != to || a["primary_retries"] != retries ||
			a["fallback_result"] != status || err != nil || delay < 0 {
			w.in.t.Errorf("unexpected switch details: %v", span)
		}
	}
	if n != want {
		w.in.t.Errorf("switch details on %d requests, want %d", n, want)
	}
}

func TestFallbackModelOnEachEngine(t *testing.T) {
	for _, row := range engineRows {
		t.Run(row.id, func(t *testing.T) {
			row.skipUnbuilt(t)
			w := newFallbackWorld(t, row)
			in := w.in

			t.Run("a primary that answers 500 every time is left within the window, each turn", func(t *testing.T) {
				w.useSubtest(t)
				primary, backup := newModelGate(t, w.scripted, failsWith(500)), newModelGate(t, w.scripted, answers)
				w.model("down", "down", primary, nil)
				w.model("up", "up", backup, nil)
				start := time.Now()
				sid := w.session(w.agent("a500", "down", "up", nil), "[remember:FB500]")
				in.waitFor(sid, "Noted FB500.")
				if took := time.Since(start); took > 20*time.Second {
					t.Errorf("the fallback answered after %v, past the 20s window", took)
				}
				if got := w.stopped(sid, 1); got != "end_turn" || primary.posts() != 2 {
					t.Errorf("stopped %q after %d requests to the primary, want end_turn after 2", got, primary.posts())
				}
				in.send(sid, message("[recall]"))
				in.waitFor(sid, "The codeword was FB500.")
				if got := w.stopped(sid, 2); got != "end_turn" || primary.posts() != 4 {
					t.Errorf("the next turn stopped %q after %d requests to the primary, want end_turn after 4: it starts on the primary", got, primary.posts())
				}
				if got, want := w.switches(sid), []string{"down->up", "down->up"}; !reflect.DeepEqual(got, want) {
					t.Errorf("switches %q, want %q", got, want)
				}
				if got, want := w.answeredBy(sid), []string{"up", "up"}; !reflect.DeepEqual(got, want) {
					t.Errorf("answered by %q, want %q", got, want)
				}
				w.checkSwitchTrace(sid, "down", "up", "500", "1", "ok", 2)
				got, err := modelRequests(in, sid)
				if want := "[down:1 error down:2 error up:1 success down:1 error down:2 error up:1 success]"; err != nil || fmt.Sprint(got) != want {
					t.Errorf("model requests %v, %v, want %s", got, err, want)
				}
			})

			t.Run("a primary that refuses the credentials is left at once", func(t *testing.T) {
				w.useSubtest(t)
				primary, backup := newModelGate(t, w.scripted, failsWith(401)), newModelGate(t, w.scripted, firstFail(1, 500))
				w.model("denied", "denied", primary, nil)
				w.model("up401", "up401", backup, nil)
				sid := w.session(w.agent("a401", "denied", "up401", nil), "[remember:FB401]")
				in.waitFor(sid, "Noted FB401.")
				if got := w.stopped(sid, 1); got != "end_turn" || primary.posts() != 1 {
					t.Errorf("stopped %q after %d requests to the primary, want end_turn after 1", got, primary.posts())
				}
				if got, want := w.switches(sid), []string{"denied->up401"}; !reflect.DeepEqual(got, want) {
					t.Errorf("switches %q, want %q", got, want)
				}
				w.checkSwitchTrace(sid, "denied", "up401", "401", "0", "ok", 1)
				if backup.posts() != 2 {
					t.Errorf("the fallback made %d attempts, want 2", backup.posts())
				}
			})

			t.Run("without a fallback the engine retries as before", func(t *testing.T) {
				w.useSubtest(t)
				flaky := newModelGate(t, w.scripted, firstFail(2, 500))
				w.model("flaky", "flaky", flaky, nil)
				sid := w.session(w.agent("alone", "flaky", "", nil), "[remember:FBNONE]")
				in.waitFor(sid, "Noted FBNONE.")
				if got := w.stopped(sid, 1); got != "end_turn" || flaky.posts() != 3 {
					t.Errorf("stopped %q after %d requests, want end_turn after 3", got, flaky.posts())
				}
				if got := w.switches(sid); len(got) != 0 {
					t.Errorf("switches %q", got)
				}
			})

			t.Run("when both models fail the turn ends with the fallback's error", func(t *testing.T) {
				w.useSubtest(t)
				primary, backup := newModelGate(t, w.scripted, failsWith(500)), newModelGate(t, w.scripted, failsWith(401))
				w.model("down2", "down2", primary, nil)
				w.model("denied2", "denied2", backup, nil)
				sid := w.session(w.agent("both", "down2", "denied2", nil), "[remember:FBBOTH]")
				if got := w.stopped(sid, 1); !strings.HasPrefix(got, "retries_exhausted: ") || !strings.Contains(got, "401") {
					t.Errorf("stopped %q, want retries_exhausted with the fallback's 401", got)
				}
				if primary.posts() != 2 || backup.posts() != 1 {
					t.Errorf("%d requests to the primary and %d to the fallback, want 2 and 1", primary.posts(), backup.posts())
				}
				if got, want := w.switches(sid), []string{"down2->denied2"}; !reflect.DeepEqual(got, want) {
					t.Errorf("switches %q, want %q", got, want)
				}
				w.checkSwitchTrace(sid, "down2", "denied2", "500", "1", "error", 1)
			})

			if row.subagents {
				t.Run("a sub-agent goes on with its own fallback model", func(t *testing.T) {
					w.useSubtest(t)
					lead, childDown, childUp := newModelGate(t, w.scripted, answers), newModelGate(t, w.scripted, failsWith(401)), newModelGate(t, w.scripted, answers)
					w.model("leadm", "leadm", lead, nil)
					w.model("childdown", "childdown", childDown, nil)
					w.model("childup", "childup", childUp, nil)
					helper := w.agent("helper", "childdown", "childup", nil)
					coordinator := w.agent("lead", "leadm", "", map[string]any{"multiagent": map[string]any{"type": "coordinator", "agents": []any{map[string]any{"type": "agent", "id": helper}}}})
					sid := w.session(coordinator, "[task:helper|fg|{remember:FBCHILD}]")
					in.waitFor(sid, "Noted FBCHILD.")
					if got, want := w.switches(sid), []string{"childdown->childup in a child"}; !reflect.DeepEqual(got, want) {
						t.Errorf("switches %q, want %q", got, want)
					}
					if childDown.posts() != 1 || childUp.posts() == 0 {
						t.Errorf("the child sent %d requests to its model and %d to its fallback", childDown.posts(), childUp.posts())
					}
					w.checkSwitchTrace(sid, "childdown", "childup", "401", "0", "ok", 1)
				})
			}

			t.Run("the same upstream model behind another endpoint is not sent the primary's signed thinking", func(t *testing.T) {
				w.useSubtest(t)
				primary := newSignedPrimary(t, "toolu_same1", "printf SAMEOK", func(rw http.ResponseWriter, _ string) { fail500(rw) })
				backup := newModelGate(t, w.scripted, answers)
				w.in.call("POST", "/v1/model_configs", map[string]any{"model_alias": "same-a", "provider_type": "anthropic-messages", "upstream_model": "same", "base_url": primary.URL, "api_key": "sk-a", "thinking_level": "low"}, 200)
				w.model("same-b", "same", backup, map[string]any{"thinking_level": "low"})
				sid := w.session(w.agent("same", "same-a", "same-b", nil), "run it")
				in.waitFor(sid, "TOOL_RESULT toolu_same1 error=false: SAMEOK")
				w.checkSwitchTrace(sid, "same-a", "same-b", "500", "1", "ok", 1)
				sent := backup.sent()
				if len(sent) == 0 {
					t.Fatal("the fallback was never asked")
				}
				thoughtAs := blockTypesHolding(sent[0], "PRIMARY-THOUGHT")
				if strings.Contains(sent[0], "PRIMARY-SIGNATURE") || !reflect.DeepEqual(thoughtAs, []string{"text"}) {
					t.Errorf("the fallback was sent the primary's thinking as %q:\n%s", thoughtAs, sent[0])
				}
			})

			t.Run("a history whose records name the provider of earlier versions goes on with the model's thinking intact", func(t *testing.T) {
				w.useSubtest(t)
				var mu sync.Mutex
				var second string
				primary := newSignedPrimary(t, "toolu_kept1", "printf KEPTOK", func(rw http.ResponseWriter, body string) {
					mu.Lock()
					second = body
					mu.Unlock()
					rw.Header().Set("Content-Type", "text/event-stream")
					fmt.Fprint(rw, sseAnthropicText("KEPT-DONE"))
				})
				backup := newModelGate(t, w.scripted, answers)
				w.in.call("POST", "/v1/model_configs", map[string]any{"model_alias": "kept-a", "provider_type": "anthropic-messages", "upstream_model": "kept", "base_url": primary.URL, "api_key": "sk-a", "thinking_level": "low"}, 200)
				w.model("kept-b", "kept", backup, map[string]any{"thinking_level": "low"})
				sid := w.session(w.agent("kept", "kept-a", "kept-b", nil), "run it")
				in.waitFor(sid, "KEPT-DONE")
				if got := w.recordProviders(sid); !reflect.DeepEqual(got, []string{"oac-model", "oac-model"}) {
					t.Errorf("the model's records name the providers %q, want the one of earlier versions", got)
				}
				mu.Lock()
				defer mu.Unlock()
				if got := blockTypesHolding(second, "PRIMARY-THOUGHT"); !reflect.DeepEqual(got, []string{"thinking"}) || !strings.Contains(second, "PRIMARY-SIGNATURE") || backup.posts() != 0 {
					t.Errorf("the model was sent its own thinking as %q, and the fallback %d requests:\n%s", got, backup.posts(), second)
				}
			})

			t.Run("a driver that dies during the fallback is driven again on the fallback", func(t *testing.T) {
				w.useSubtest(t)
				primary, backup := newModelGate(t, w.scripted, failsWith(401)), newModelGate(t, w.scripted, answers)
				backup.holdFirst, backup.firstArrived = make(chan struct{}), make(chan struct{})
				w.model("denied3", "denied3", primary, nil)
				w.model("up3", "up3", backup, nil)
				sid := w.session(w.agent("crash", "denied3", "up3", nil), "[remember:FBCRASH]")
				select {
				case <-backup.firstArrived:
				case <-time.After(30 * time.Second):
					t.Fatalf("the fallback was never asked:\n%s", in.log)
				}
				killDriver(in)
				close(backup.holdFirst)
				in.waitFor(sid, "Noted FBCRASH.")
				if got := w.stopped(sid, 1); got != "end_turn" || primary.posts() != 1 || backup.posts() < 2 {
					t.Errorf("stopped %q after %d requests to the primary and %d to the fallback, want end_turn after 1 and 2 or more", got, primary.posts(), backup.posts())
				}
				if got, want := w.switches(sid), []string{"denied3->up3"}; !reflect.DeepEqual(got, want) {
					t.Errorf("switches %q, want %q", got, want)
				}
				var aborted int
				for _, s := range in.call("GET", "/v1/sessions/"+sid+"/trace?limit=5000", nil, 200)["spans"].([]any) {
					sp := s.(map[string]any)
					if sp["kind"] != "llm" {
						continue
					}
					attrs, _ := sp["attributes"].(map[string]any)
					if sp["status"] == "running" {
						t.Errorf("a model request is still running after the turn: %v", sp)
					}
					if attrs["stop_reason"] == "aborted" {
						aborted++
					}
				}
				if aborted != 1 {
					t.Errorf("%d aborted model requests, want the one the dead driver sent", aborted)
				}
			})
		})
	}
}

func fail500(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	fmt.Fprint(w, `{"type":"error","error":{"type":"api_error","message":"the endpoint answered 500"}}`)
}

func newSignedPrimary(t *testing.T, callID, command string, then func(rw http.ResponseWriter, body string)) *httptest.Server {
	t.Helper()
	var mu sync.Mutex
	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.NotFound(rw, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		posts++
		n := posts
		mu.Unlock()
		if n > 1 {
			then(rw, string(body))
			return
		}
		input, _ := json.Marshal(map[string]string{"command": command})
		rw.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(rw, sseAnthropicChunks([]map[string]any{
			{"event": "message_start", "data": map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_p", "type": "message", "role": "assistant", "content": []any{}, "model": "p", "stop_reason": nil, "usage": map[string]any{"input_tokens": 8, "output_tokens": 2}}}},
			{"event": "content_block_start", "data": map[string]any{"type": "content_block_start", "index": 0, "content_block": map[string]any{"type": "thinking", "thinking": ""}}},
			{"event": "content_block_delta", "data": map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "thinking_delta", "thinking": "PRIMARY-THOUGHT"}}},
			{"event": "content_block_delta", "data": map[string]any{"type": "content_block_delta", "index": 0, "delta": map[string]any{"type": "signature_delta", "signature": "PRIMARY-SIGNATURE"}}},
			{"event": "content_block_stop", "data": map[string]any{"type": "content_block_stop", "index": 0}},
			{"event": "content_block_start", "data": map[string]any{"type": "content_block_start", "index": 1, "content_block": map[string]any{"type": "tool_use", "id": callID, "name": "bash", "input": map[string]any{}}}},
			{"event": "content_block_delta", "data": map[string]any{"type": "content_block_delta", "index": 1, "delta": map[string]any{"type": "input_json_delta", "partial_json": string(input)}}},
			{"event": "content_block_stop", "data": map[string]any{"type": "content_block_stop", "index": 1}},
			{"event": "message_delta", "data": map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": "tool_use"}, "usage": map[string]any{"output_tokens": 9}}},
			{"event": "message_stop", "data": map[string]any{"type": "message_stop"}},
		}))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func blockTypesHolding(request, text string) []string {
	var req struct {
		Messages []struct {
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal([]byte(request), &req)
	var types []string
	for _, m := range req.Messages {
		var blocks []map[string]any
		_ = json.Unmarshal(m.Content, &blocks)
		for _, b := range blocks {
			if raw, _ := json.Marshal(b); strings.Contains(string(raw), text) {
				types = append(types, fmt.Sprint(b["type"]))
			}
		}
	}
	return types
}

func (w *fallbackWorld) recordProviders(sid string) []string {
	w.in.t.Helper()
	db, err := store.OpenMySQL(context.Background(), w.in.dsn)
	if err != nil {
		w.in.t.Fatal(err)
	}
	defer db.Close()
	evs, err := store.NewEventStore(db, nil).Read(context.Background(), contracts.ThreadRef{SessionID: sid, ThreadID: "main"}, contracts.EventQuery{Types: []string{"agent.message"}})
	if err != nil {
		w.in.t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		var b struct {
			Record struct {
				Message struct {
					Role     string `json:"role"`
					Provider string `json:"provider"`
				} `json:"message"`
			} `json:"record"`
		}
		if json.Unmarshal(ev.Body, &b) == nil && b.Record.Message.Role == "assistant" {
			out = append(out, b.Record.Message.Provider)
		}
	}
	return out
}
