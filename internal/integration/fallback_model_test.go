package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// fallbackStack is the test harness behind a server with two models, "primary" and "backup",
// whose upstream names are the same words, and an agent on primary with backup as its
// fallback model.
type fallbackStack struct {
	t      *testing.T
	st     *testStack
	drives string
	key    string
	env    string
	agent  string
}

func newFallbackStack(t *testing.T) *fallbackStack {
	t.Helper()
	drives := filepath.Join(t.TempDir(), "drives")
	st := newTestStack(t, []string{"FAKE_HARNESS_DRIVE_LOG=" + drives})
	key, env, agent := seedGroupAndEnvAgent(t, st, "grp_fallback", "fallback@example.com", "primary", "")
	if _, err := st.models.Put(context.Background(), "grp_fallback", store.ModelConfigInput{
		ModelAlias: "backup", ProviderType: "anthropic-messages", UpstreamModel: "backup", BaseURL: "http://127.0.0.1:2", APIKey: "sk-backup",
	}); err != nil {
		t.Fatal(err)
	}
	fs := &fallbackStack{t: t, st: st, drives: drives, key: key, env: env, agent: agent}
	fs.call("POST", "/v1/agents/"+agent, map[string]any{"fallback_model": "backup"})
	return fs
}

func (fs *fallbackStack) call(method, path string, body any) map[string]any {
	fs.t.Helper()
	code, _, out, raw := httpJSON(fs.t, method, fs.st.srv.URL+path, fs.key, nil, body)
	if code != 200 {
		fs.t.Fatalf("%s %s: %d %s", method, path, code, raw)
	}
	return out
}

// session starts a session of the agent with a first message.
func (fs *fallbackStack) session(agent, text string) string {
	fs.t.Helper()
	_ = os.Remove(fs.drives)
	s := fs.call("POST", "/v1/sessions", map[string]any{"agent": agent, "environment_id": fs.env})
	fs.say(s["id"].(string), text)
	return s["id"].(string)
}

func (fs *fallbackStack) say(sid, text string) {
	fs.t.Helper()
	fs.call("POST", "/v1/sessions/"+sid+"/events", map[string]any{
		"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": text}}}},
	})
}

// stopped waits for the session's nth stop and the lease's release, and gives its reason.
func (fs *fallbackStack) stopped(sid string, n int) string {
	fs.t.Helper()
	ref := contracts.ThreadRef{SessionID: sid, ThreadID: "main"}
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(30 * time.Millisecond) {
		evs, err := fs.st.es.Read(context.Background(), ref, contracts.EventQuery{Types: []string{"session.status_idle"}})
		if err != nil {
			fs.t.Fatal(err)
		}
		if len(evs) >= n && leaseReleased(fs.st.db, sid) {
			var b struct {
				StopReason struct{ Type string } `json:"stop_reason"`
				Error      struct{ Message string }
			}
			_ = json.Unmarshal(evs[n-1].Body, &b)
			return b.StopReason.Type + " " + b.Error.Message
		}
	}
	fs.t.Fatalf("session %s did not stop %d times", sid, n)
	return ""
}

// driven lists each drive as "c<claim> <attempt> <model> <model_fallback>", oldest first,
// the claims numbered from 1 in the order they came.
func (fs *fallbackStack) driven() []string {
	fs.t.Helper()
	raw, _ := os.ReadFile(fs.drives)
	var out []string
	claims := map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		f := strings.Fields(line)
		parts := strings.Split(f[0], "_")
		epoch, attempt := parts[len(parts)-2], parts[len(parts)-1]
		if _, seen := claims[epoch]; !seen {
			claims[epoch] = len(claims) + 1
		}
		out = append(out, fmt.Sprintf("c%d %s %s %s", claims[epoch], attempt, strings.TrimPrefix(f[1], "model="), strings.TrimPrefix(f[2], "model_fallback=")))
	}
	return out
}

// switches gives the session's model switches as /v1 shows them.
func (fs *fallbackStack) switches(prefix, sid string) []map[string]any {
	fs.t.Helper()
	var out []map[string]any
	for _, e := range fs.call("GET", prefix+"/sessions/"+sid+"/events?limit=100", nil)["data"].([]any) {
		if ev := e.(map[string]any); ev["type"] == "session.model_switched" {
			out = append(out, ev)
		}
	}
	return out
}

// answeredBy gives the upstream model of each model request the session's thread counted.
func (fs *fallbackStack) answeredBy(sid string) []string {
	fs.t.Helper()
	evs, err := fs.st.es.Read(context.Background(), contracts.ThreadRef{SessionID: sid, ThreadID: "main"}, contracts.EventQuery{Types: []string{"span.model_request_end"}})
	if err != nil {
		fs.t.Fatal(err)
	}
	var out []string
	for _, ev := range evs {
		var b struct{ Model string }
		_ = json.Unmarshal(ev.Body, &b)
		out = append(out, b.Model)
	}
	return out
}

// A drive that reports its model failed is driven again, in the same claim, on the agent's
// fallback model, after a session.model_switched that /v1 shows and /cma/v1 does not. The next
// turn starts on the model again.
func TestModelFailureGoesOnWithTheFallbackModel(t *testing.T) {
	fs := newFallbackStack(t)
	sid := fs.session(fs.agent, "[directive:model_fails:primary] hello")
	if got := fs.stopped(sid, 1); got != "end_turn " {
		t.Fatalf("the turn stopped with %q", got)
	}
	if got, want := fs.driven(), []string{"c1 0 primary true", "c1 fb backup false"}; !reflect.DeepEqual(got, want) {
		t.Errorf("drives %q, want %q", got, want)
	}
	if got := fs.answeredBy(sid); !reflect.DeepEqual(got, []string{"backup"}) {
		t.Errorf("answered by %q, want the fallback model", got)
	}
	sw := fs.switches("/v1", sid)
	if len(sw) != 1 || !reflect.DeepEqual(sw[0]["model"], map[string]any{"id": "primary"}) || !reflect.DeepEqual(sw[0]["fallback_model"], map[string]any{"id": "backup"}) ||
		!reflect.DeepEqual(sw[0]["error"], map[string]any{"message": "the model primary is down"}) {
		t.Errorf("/v1 model switches: %v", sw)
	}
	if sw := fs.switches("/cma/v1", sid); len(sw) != 0 {
		t.Errorf("/cma/v1 shows a model switch: %v", sw)
	}

	_ = os.Remove(fs.drives)
	fs.say(sid, "[directive:model_fails:none] again")
	if got := fs.stopped(sid, 2); got != "end_turn " {
		t.Fatalf("the next turn stopped with %q", got)
	}
	if got, want := fs.driven(), []string{"c1 0 primary true"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the next turn's drives %q, want %q", got, want)
	}
	if got := fs.answeredBy(sid); !reflect.DeepEqual(got, []string{"backup", "primary"}) {
		t.Errorf("answered by %q", got)
	}
}

// When the fallback model fails too, the turn ends with its error.
func TestBothModelsFail(t *testing.T) {
	fs := newFallbackStack(t)
	sid := fs.session(fs.agent, "[directive:model_fails:primary] [directive:model_fails:backup] hello")
	if got := fs.stopped(sid, 1); got != "retries_exhausted the model backup is down" {
		t.Fatalf("the turn stopped with %q", got)
	}
	if got, want := fs.driven(), []string{"c1 0 primary true", "c1 fb backup false"}; !reflect.DeepEqual(got, want) {
		t.Errorf("drives %q, want %q", got, want)
	}
	if sw := fs.switches("/v1", sid); len(sw) != 1 {
		t.Errorf("model switches: %v", sw)
	}
}

// A turn that switched stays on the fallback model in a later claim of the same turn.
func TestTheRestOfTheTurnStaysOnTheFallbackModel(t *testing.T) {
	fs := newFallbackStack(t)
	sid := fs.session(fs.agent, "[directive:model_fails:primary] [directive:yield_once] hello")
	if got := fs.stopped(sid, 1); got != "end_turn " {
		t.Fatalf("the turn stopped with %q", got)
	}
	if got, want := fs.driven(), []string{"c1 0 primary true", "c1 fb backup false", "c2 0 backup false"}; !reflect.DeepEqual(got, want) {
		t.Errorf("drives %q, want %q", got, want)
	}
	if got := fs.answeredBy(sid); !reflect.DeepEqual(got, []string{"backup"}) {
		t.Errorf("answered by %q, want the fallback model", got)
	}
}

// Without a fallback model, a model failure ends the turn as before, and the driver is told
// it has no fallback.
func TestModelFailureWithoutAFallbackModel(t *testing.T) {
	fs := newFallbackStack(t)
	alone := fs.call("POST", "/v1/agents", map[string]any{"name": "alone", "model": "primary"})
	sid := fs.session(alone["id"].(string), "[directive:model_fails:primary] hello")
	if got := fs.stopped(sid, 1); got != "retries_exhausted the model primary is down" {
		t.Fatalf("the turn stopped with %q", got)
	}
	if got, want := fs.driven(), []string{"c1 0 primary false"}; !reflect.DeepEqual(got, want) {
		t.Errorf("drives %q, want %q", got, want)
	}
	if sw := fs.switches("/v1", sid); len(sw) != 0 {
		t.Errorf("model switches: %v", sw)
	}
}
