package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeServer is a server reduced to what the client calls. Its one session streams events,
// each a line of JSON, the way the real one does: after after_seq or the Last-Event-ID,
// then silence until the client leaves.
type fakeServer struct {
	agents, environments []string
	events               []string
	hangUpAfter          int    // the first connection ends after this many events
	sessionStatus        string // what GET of the session says
	posted               string // id given to a posted message

	mu      sync.Mutex
	created map[string]any
	resumes []string // Last-Event-ID of each stream request
}

func (f *fakeServer) start(t *testing.T) {
	list := func(names []string, prefix string) map[string]any {
		data := []map[string]any{}
		for _, n := range names {
			data = append(data, map[string]any{"id": prefix + n, "name": n, "archived_at": nil})
		}
		return map[string]any{"data": append(data, map[string]any{"id": prefix + "old", "name": "old", "archived_at": "2026-01-01T00:00:00Z"})}
	}
	reply := func(w http.ResponseWriter, status int, v any) {
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(v)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("x-api-key") != "good" {
			reply(w, 401, map[string]any{"error": map[string]any{"message": "Invalid API key."}})
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/agents":
			reply(w, 200, list(f.agents, "agent_"))
		case "GET /v1/environments":
			reply(w, 200, list(f.environments, "env_"))
		case "GET /v1/model_configs": // as a workspace key sees them
			reply(w, 200, map[string]any{"data": []any{map[string]any{"model_alias": "default", "provider_type": "anthropic-messages", "upstream_model": "MiniMax-M2.7"}}})
		case "GET /v1/cluster":
			reply(w, 403, map[string]any{"error": map[string]any{"message": "Only an administrator can see the cluster. Ask the administrator of this installation."}})
		case "POST /v1/sessions":
			json.NewDecoder(r.Body).Decode(&f.created)
			reply(w, 200, map[string]any{"id": "sess_1"})
		case "GET /v1/sessions/sess_1":
			reply(w, 200, map[string]any{"id": "sess_1", "status": f.sessionStatus})
		case "POST /v1/sessions/sess_1/events":
			reply(w, 200, map[string]any{"data": []any{map[string]any{"id": f.posted}}})
		case "GET /v1/sessions/sess_1/events/stream":
			from := 0
			if last := r.Header.Get("Last-Event-ID"); last != "" {
				from = 1 + slices.IndexFunc(f.events, func(e string) bool { return strings.Contains(e, `"id":"`+last+`"`) })
			}
			first := len(f.resumes) == 0
			f.resumes = append(f.resumes, r.Header.Get("Last-Event-ID"))
			fmt.Fprint(w, "event: ping\ndata: {}\n\n")
			for i, e := range f.events[from:] {
				if first && f.hangUpAfter > 0 && i == f.hangUpAfter {
					return
				}
				fmt.Fprintf(w, "id: x\nevent: y\ndata: %s\n\n", e)
			}
			w.(http.Flusher).Flush()
			f.mu.Unlock()
			<-r.Context().Done()
			f.mu.Lock()
		default:
			reply(w, 404, map[string]any{"error": map[string]any{"message": "Unknown resource."}})
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("OAC_URL", srv.URL)
	t.Setenv("OAC_API_KEY", "good")
}

// output runs a client command and returns what it wrote to stdout and stderr.
func output(t *testing.T, args ...string) (out, errOut string, err error) {
	var o, e bytes.Buffer
	stdout, stderr, streamRetry = &o, &e, time.Millisecond
	t.Cleanup(func() { stdout, stderr = os.Stdout, os.Stderr })
	err = run(args)
	return o.String(), e.String(), err
}

const (
	evUser    = `{"id":"sevt_1","type":"user.message","content":[{"type":"text","text":"do it"}]}`
	evRunning = `{"id":"sevt_3","type":"session.status_running"}`
	evTool    = `{"id":"toolu_1","type":"agent.tool_use","name":"bash","input":{"command":"echo hi"},"evaluated_permission":"allow"}`
	evResult  = `{"id":"sevt_10","type":"agent.tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"hi\n"}]}`
	evFirst   = `{"id":"msg_a:message","type":"agent.message","content":[{"type":"text","text":"Running it."}]}`
	evLast    = `{"id":"msg_b:message","type":"agent.message","content":[{"type":"text","text":"It printed hi."}]}`
	evEnd     = `{"id":"sevt_14","type":"session.status_idle","stop_reason":{"type":"end_turn"}}`
)

func TestEnvironmentWinsOverTheConfigFile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("OAC_URL", "")
	t.Setenv("OAC_API_KEY", "")
	if _, err := loadClient(); err == nil || !strings.Contains(err.Error(), "oac login <url>") || !strings.Contains(err.Error(), "OAC_API_KEY") {
		t.Fatalf("without a login the error must name both ways in: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "oac"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "oac", "config.json"), []byte(`{"url":"http://file:1/","api_key":"from-file"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := loadClient(); err != nil || c.URL != "http://file:1" || c.Key != "from-file" {
		t.Fatalf("file only: %+v %v", c, err)
	}
	t.Setenv("OAC_API_KEY", "from-env")
	if c, _ := loadClient(); c.URL != "http://file:1" || c.Key != "from-env" {
		t.Errorf("the key alone can come from the environment: %+v", c)
	}
	t.Setenv("OAC_URL", "http://env:2")
	if c, _ := loadClient(); c.URL != "http://env:2" || c.Key != "from-env" {
		t.Errorf("environment over file: %+v", c)
	}
}

func TestLoginStoresOnlyAKeyTheServerAccepts(t *testing.T) {
	f := &fakeServer{}
	f.start(t)
	url := os.Getenv("OAC_URL")
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "oac", "config.json")
	t.Cleanup(func() { stdin = os.Stdin })

	stdin = strings.NewReader("bad\n")
	if _, _, err := output(t, "login", url, "--key-stdin"); err == nil || !strings.Contains(err.Error(), "did not accept the key") {
		t.Fatalf("a rejected key: %v", err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Fatal("a rejected key was stored")
	}

	// Tests have no terminal, like a script or an agent.
	if _, _, err := output(t, "login", url); err == nil || !strings.Contains(err.Error(), "--key-stdin") {
		t.Fatalf("without a terminal: %v", err)
	}

	// The address people have at hand is the Console's.
	stdin = strings.NewReader("good\n")
	if _, _, err := output(t, "login", "--key-stdin", url+"/ma/"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("config file: %v %v", info, err)
	}
	t.Setenv("OAC_URL", "")
	t.Setenv("OAC_API_KEY", "")
	if c, err := loadClient(); err != nil || c.URL != url || c.Key != "good" {
		t.Errorf("stored login: %+v %v", c, err)
	}
}

func TestRunUsesTheOnlyAgentAndEnvironment(t *testing.T) {
	f := &fakeServer{agents: []string{"Assistant"}, environments: []string{"default"}, events: []string{evUser, evRunning, evTool, evResult, evFirst, evLast, evEnd}}
	f.start(t)
	out, errOut, err := output(t, "run", "do it", "--title", "T")
	if err != nil {
		t.Fatal(err)
	}
	// stdout is the agent's messages and nothing else; the rest is on stderr.
	if out != "Running it.\nIt printed hi.\n" {
		t.Errorf("stdout = %q", out)
	}
	if errOut != "session sess_1\nbash: echo hi\n" {
		t.Errorf("stderr = %q", errOut)
	}
	want := `{"agent":"agent_Assistant","environment_id":"env_default","initial_events":[{"content":[{"text":"do it","type":"text"}],"type":"user.message"}],"title":"T"}`
	if got, _ := json.Marshal(f.created); string(got) != want {
		t.Errorf("session request = %s", got)
	}
}

func TestRunRefusesToGuessAmongSeveral(t *testing.T) {
	f := &fakeServer{agents: []string{"Assistant", "Reviewer"}, environments: []string{"default"}, events: []string{evEnd}}
	f.start(t)
	_, _, err := output(t, "run", "do it")
	if err == nil || !strings.Contains(err.Error(), "--agent") || !strings.Contains(err.Error(), "agent_Reviewer  Reviewer") || strings.Contains(err.Error(), "old") {
		t.Fatalf("the error must list the agents that are not archived: %v", err)
	}
	if f.created != nil {
		t.Error("a session was created anyway")
	}
	if _, _, err := output(t, "run", "--agent", "Nobody", "do it"); err == nil || !strings.Contains(err.Error(), `no agent is called "Nobody"`) {
		t.Errorf("an unknown name: %v", err)
	}
	if _, _, err := output(t, "run", "--agent", "Reviewer", "--no-wait", "do it"); err != nil || f.created["agent"] != "agent_Reviewer" {
		t.Errorf("by name: %v %v", f.created, err)
	}
	f.environments = nil
	if _, _, err := output(t, "run", "--agent", "agent_Reviewer", "do it"); err == nil || !strings.Contains(err.Error(), "no environment") {
		t.Errorf("no environment: %v", err)
	}
}

func TestJSONIsOneObject(t *testing.T) {
	f := &fakeServer{agents: []string{"a"}, environments: []string{"e"}, events: []string{evUser, evTool, evFirst, evLast, evEnd}}
	f.start(t)
	out, _, err := output(t, "run", "--json", "do it")
	if want := `{"session_id":"sess_1","status":"idle","stop_reason":"end_turn","reply":"Running it.\nIt printed hi."}` + "\n"; err != nil || out != want {
		t.Errorf("out = %q err = %v", out, err)
	}
	out, _, err = output(t, "run", "--json", "--no-wait", "do it")
	if want := `{"session_id":"sess_1","status":"running","stop_reason":"","reply":""}` + "\n"; err != nil || out != want {
		t.Errorf("no-wait: out = %q err = %v", out, err)
	}
	if out, _, _ = output(t, "run", "--no-wait", "do it"); out != "sess_1\n" {
		t.Errorf("no-wait prints the session id: %q", out)
	}
}

func TestATurnThatDoesNotEndNormallyIsAnError(t *testing.T) {
	ask := `{"id":"toolu_2","type":"agent.tool_use","name":"bash","input":{"command":"rm -rf build"},"evaluated_permission":"ask"}`
	custom := `{"id":"toolu_3","type":"agent.custom_tool_use","name":"lookup","input":{"metric":"p99"}}`
	for name, c := range map[string]struct {
		events []string
		status string
		want   []string
	}{
		"model error": {
			events: []string{evUser, `{"id":"sevt_9_error","type":"session.error","error":{"message":"fetch failed"}}`, `{"id":"sevt_9","type":"session.status_idle","stop_reason":{"type":"retries_exhausted"}}`},
			want:   []string{"fetch failed", "oac events sess_1"},
		},
		"permission": {
			events: []string{evUser, ask, `{"id":"sevt_8","type":"session.status_idle","stop_reason":{"type":"requires_action","event_ids":["toolu_2"]}}`},
			want:   []string{"waiting for permission for bash: rm -rf build", `oac api POST /v1/sessions/sess_1/events -d '{"events":[{"type":"user.tool_confirmation","tool_use_id":"toolu_2","result":"allow"}]}'`},
		},
		"custom tool": {
			events: []string{evUser, custom, `{"id":"sevt_8","type":"session.status_idle","stop_reason":{"type":"requires_action","event_ids":["toolu_3"]}}`},
			want:   []string{`waiting for the result of lookup: {"metric":"p99"}`, `"custom_tool_use_id":"toolu_3"`},
		},
		"interrupted": {
			events: []string{evUser, `{"id":"sevt_12","type":"session.status_idle","stop_reason":{"type":"interrupted"}}`},
			want:   []string{"interrupted", "oac send sess_1"},
		},
		// An archived session ends its turn with end_turn; only its status tells.
		"archived": {
			events: []string{evUser, evEnd},
			status: "terminated",
			want:   []string{"archived or deleted"},
		},
	} {
		f := &fakeServer{agents: []string{"a"}, environments: []string{"e"}, events: c.events, sessionStatus: c.status}
		f.start(t)
		out, _, err := output(t, "run", "do it")
		if err == nil || out != "" {
			t.Errorf("%s: out = %q err = %v", name, out, err)
			continue
		}
		for _, w := range c.want {
			if !strings.Contains(err.Error(), w) {
				t.Errorf("%s: the error lacks %q: %v", name, w, err)
			}
		}
		if strings.Contains(err.Error(), "\n") {
			t.Errorf("%s: the reason is more than one line: %v", name, err)
		}
	}
}

func TestTimeoutSaysTheSessionGoesOn(t *testing.T) {
	f := &fakeServer{agents: []string{"a"}, environments: []string{"e"}, events: []string{evUser, evFirst}}
	f.start(t)
	out, _, err := output(t, "run", "--json", "--timeout", "50ms", "do it")
	if err == nil || !strings.Contains(err.Error(), "oac events -f sess_1") {
		t.Fatalf("err = %v", err)
	}
	var got turn
	if json.Unmarshal([]byte(out), &got) != nil || got.Status != "running" || got.Reply != "Running it." || got.Error == "" {
		t.Errorf("out = %q", out)
	}
}

func TestADroppedStreamResumesWithoutGapOrRepeat(t *testing.T) {
	f := &fakeServer{agents: []string{"a"}, environments: []string{"e"}, hangUpAfter: 5, events: []string{evUser, evRunning, evTool, evResult, evFirst, evLast, evEnd}}
	f.start(t)
	out, errOut, err := output(t, "run", "do it")
	if err != nil {
		t.Fatal(err)
	}
	if out != "Running it.\nIt printed hi.\n" || strings.Count(errOut, "bash: echo hi") != 1 {
		t.Errorf("stdout = %q stderr = %q", out, errOut)
	}
	// The second request names the last event the first one delivered.
	if len(f.resumes) != 2 || f.resumes[0] != "" || f.resumes[1] != "msg_a:message" {
		t.Errorf("stream requests resumed from %q", f.resumes)
	}
	if !strings.Contains(errOut, "reconnecting") {
		t.Errorf("the reconnect is not shown: %q", errOut)
	}
}

func TestSendFollowsItsOwnTurn(t *testing.T) {
	// The message joined a running turn: it comes after a tool result and a reply of that turn.
	earlier := `{"id":"msg_0:message","type":"agent.message","content":[{"type":"text","text":"Earlier reply."}]}`
	mine := `{"id":"sevt_9","type":"user.message","content":[{"type":"text","text":"and then?"}]}`
	f := &fakeServer{posted: "sevt_9", events: []string{evResult, earlier, mine, evLast, evEnd}}
	f.start(t)
	out, errOut, err := output(t, "send", "sess_1", "and then?")
	if err != nil || out != "It printed hi.\n" || errOut != "" {
		t.Errorf("out = %q stderr = %q err = %v", out, errOut, err)
	}
	if _, _, err := output(t, "send", "sess_1"); err == nil || !strings.Contains(err.Error(), "usage: oac send") {
		t.Errorf("a missing message: %v", err)
	}
}

func TestAPIPrintsTheBodyAndFailsOnAnHTTPError(t *testing.T) {
	f := &fakeServer{agents: []string{"a"}}
	f.start(t)
	out, _, err := output(t, "api", "get", "/v1/agents")
	if err != nil || !strings.Contains(out, `"id":"agent_a"`) {
		t.Errorf("out = %q err = %v", out, err)
	}
	out, _, err = output(t, "api", "GET", "/v1/nothing")
	if err == nil || err.Error() != "HTTP 404" || !strings.Contains(out, "Unknown resource.") {
		t.Errorf("out = %q err = %v", out, err)
	}
	t.Setenv("OAC_API_KEY", "bad")
	if _, _, err = output(t, "api", "GET", "/v1/agents"); err == nil || !strings.Contains(err.Error(), "oac login <url>") {
		t.Errorf("a rejected key must say what to do: %v", err)
	}
	t.Setenv("OAC_API_KEY", "good")
	stdin = io.NopCloser(strings.NewReader(`{"agent":"x"}`))
	t.Cleanup(func() { stdin = os.Stdin })
	if _, _, err = output(t, "api", "POST", "/v1/sessions", "-d", "@-"); err != nil || f.created["agent"] != "x" {
		t.Errorf("body from stdin: %v %v", f.created, err)
	}
}

func TestAWorkspaceKeyListsModelsAndIsToldWhomToAsk(t *testing.T) {
	(&fakeServer{}).start(t)
	out, _, err := output(t, "ls", "models")
	if err != nil || strings.Join(strings.Fields(strings.Split(out, "\n")[1]), " ") != "default MiniMax-M2.7 enabled -" {
		t.Errorf("out = %q err = %v", out, err)
	}
	// What an administrator-only route answers reaches the terminal as the server wrote it.
	out, _, err = output(t, "api", "GET", "/v1/cluster")
	if err == nil || err.Error() != "HTTP 403" || !strings.Contains(out, "Ask the administrator of this installation.") {
		t.Errorf("out = %q err = %v", out, err)
	}
}
