package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeServer is a server reduced to what the client calls. Its one session streams events,
// each a line of JSON, the way the real one does: after after_seq or the Last-Event-ID,
// then silence until the client leaves.
type fakeServer struct {
	url         string
	events      []string
	later       map[string][]string // what the session adds once an event of this type is posted
	hangUpAfter int                 // the first connection ends after this many events
	streamEnds  bool                // a connection ends after what there is, and the next finds no session
	status      string              // what GET of the session says
	posted      string              // id given to a posted message
	answers     map[string]string   // "METHOD /path?query" to the JSON it answers

	mu       sync.Mutex
	more     *sync.Cond
	requests []string            // "METHOD /path?query" of each request
	headers  []http.Header       // and its headers
	bodies   []string            // and its body
	sent     []map[string]any    // events posted to the session
	created  map[string]any      // the session created
	resumes  []string            // Last-Event-ID of each stream request
	uploads  map[string][]string // form field to the file names uploaded in it
}

func (f *fakeServer) start(t *testing.T) {
	reply := func(w http.ResponseWriter, status int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(v)
	}
	f.more = sync.NewCond(&f.mu)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		what := r.Method + " " + r.URL.RequestURI()
		var body []byte
		if strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/") {
			r.ParseMultipartForm(1 << 20)
			f.uploads = map[string][]string{}
			for field, files := range r.MultipartForm.File {
				for _, fh := range files {
					// The name as sent, directories and all; fh.Filename keeps the last part only.
					_, params, _ := mime.ParseMediaType(fh.Header.Get("Content-Disposition"))
					f.uploads[field] = append(f.uploads[field], params["filename"])
				}
			}
			for field, values := range r.MultipartForm.Value {
				f.uploads[field] = values
			}
		} else {
			body, _ = io.ReadAll(r.Body)
		}
		f.requests, f.headers, f.bodies = append(f.requests, what), append(f.headers, r.Header.Clone()), append(f.bodies, string(body))
		cookie, _ := r.Cookie("oac_session")
		if r.URL.Path == "/v1/console/auth/login" {
			var in map[string]string
			json.Unmarshal(body, &in)
			if in["password"] != "secret-pass" {
				reply(w, 401, map[string]any{"error": map[string]any{"type": "authentication_error", "message": "Invalid email or password."}})
				return
			}
			reply(w, 200, map[string]any{"token": "sess.token-1"})
			return
		}
		if r.Header.Get("x-api-key") != "good-key-1" && (cookie == nil || cookie.Value != "sess.token-1") && r.URL.Path != "/healthz" {
			reply(w, 401, map[string]any{"error": map[string]any{"type": "authentication_error", "message": "Invalid API key."}})
			return
		}
		if answer, ok := f.answers[what]; ok {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, answer)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/agents", "GET /v1/environments", "GET /v1/vaults":
			reply(w, 200, map[string]any{"data": []any{}, "next_page": nil})
		case "GET /v1/console/auth/me":
			group := firstOf(r.Header.Get("X-Group-Id"), "grp_1")
			if group != "grp_1" && group != "grp_2" {
				reply(w, 403, map[string]any{"error": map[string]any{"type": "permission_error", "message": "Caller does not belong to the requested group."}})
				return
			}
			me := map[string]any{"current_group_id": group, "groups": []any{
				map[string]any{"group_id": "grp_1", "group_name": "Home", "role": "owner"},
				map[string]any{"group_id": "grp_2", "group_name": "Data team", "role": "member"},
			}}
			if cookie != nil {
				me["user"] = map[string]any{"email": "you@example.com"}
			} else {
				me["groups"] = me["groups"].([]any)[:1]
			}
			reply(w, 200, me)
		case "POST /v1/console/auth/logout":
			w.WriteHeader(204)
		case "POST /v1/sessions":
			json.Unmarshal(body, &f.created)
			reply(w, 200, map[string]any{"id": "sess_1"})
		case "GET /v1/sessions/sess_1":
			reply(w, 200, map[string]any{"id": "sess_1", "status": f.status})
		case "POST /v1/sessions/sess_1/events":
			var in struct{ Events []map[string]any }
			json.Unmarshal(body, &in)
			f.sent = append(f.sent, in.Events...)
			for _, ev := range in.Events {
				kind, _ := ev["type"].(string)
				f.events = append(f.events, f.later[kind]...)
				delete(f.later, kind)
			}
			f.more.Broadcast()
			reply(w, 200, map[string]any{"data": []any{map[string]any{"id": f.posted}}})
		case "GET /v1/sessions/sess_1/events/stream":
			at := 0
			if last := r.Header.Get("Last-Event-ID"); last != "" {
				at = 1 + slices.IndexFunc(f.events, func(e string) bool { return strings.Contains(e, `"id":"`+last+`"`) })
			}
			first := len(f.resumes) == 0
			f.resumes = append(f.resumes, r.Header.Get("Last-Event-ID"))
			if f.streamEnds && !first {
				reply(w, 404, map[string]any{"error": map[string]any{"type": "not_found_error", "message": "session not found"}})
				return
			}
			gone := r.Context().Done()
			go func() { // wake the wait below when the client leaves
				<-gone
				f.mu.Lock()
				f.more.Broadcast()
				f.mu.Unlock()
			}()
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "event: ping\ndata: {}\n\n")
			for sent := 0; r.Context().Err() == nil; {
				for ; at < len(f.events); at, sent = at+1, sent+1 {
					if first && f.hangUpAfter > 0 && sent == f.hangUpAfter {
						return
					}
					fmt.Fprintf(w, "id: x\nevent: y\ndata: %s\n\n", f.events[at])
				}
				w.(http.Flusher).Flush()
				if f.streamEnds {
					return
				}
				f.more.Wait()
			}
		default:
			reply(w, 404, map[string]any{"error": map[string]any{"type": "not_found_error", "message": "route not found"}})
		}
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	t.Setenv("OAC_CONFIG_DIR", t.TempDir())
	t.Setenv("OAC_API_URL", srv.URL)
	t.Setenv("OAC_API_KEY", "good-key-1")
	for _, name := range []string{"OAC_PROFILE", "OAC_GROUP_ID", "OAC_CONSOLE_URL"} {
		t.Setenv(name, "")
	}
}

// output runs a command and returns what it wrote to stdout and stderr. Nobody is at the
// terminal unless the test says so.
func output(t *testing.T, args ...string) (out, errOut string, err error) {
	var o, e bytes.Buffer
	oldIn, oldTTY := stdin, interactive
	stdout, stderr, streamRetry = &o, &e, time.Millisecond
	if stdin == os.Stdin {
		stdin = strings.NewReader("")
	}
	if t.Name() != ttyTest {
		interactive = func() bool { return false }
	}
	defer func() { stdout, stderr, stdin, interactive = os.Stdout, os.Stderr, oldIn, oldTTY }()
	err = run(args)
	return o.String(), e.String(), err
}

// ttyTest names the test that runs as if a person sat at a terminal.
var ttyTest string

func atTerminal(t *testing.T, typed string) {
	ttyTest, stdin, interactive = t.Name(), strings.NewReader(typed), func() bool { return true }
	t.Cleanup(func() { ttyTest, stdin = "", os.Stdin })
}

const (
	evUser    = `{"id":"sevt_1","type":"user.message","content":[{"type":"text","text":"do it"}]}`
	evRunning = `{"id":"sevt_3","type":"session.status_running"}`
	evTool    = `{"id":"toolu_1","type":"agent.tool_use","name":"bash","input":{"command":"echo hi && ls"},"evaluated_permission":"allow"}`
	evResult  = `{"id":"sevt_10","type":"agent.tool_result","tool_use_id":"toolu_1","content":[{"type":"text","text":"hi\n"}]}`
	evFirst   = `{"id":"msg_a:message","type":"agent.message","content":[{"type":"text","text":"Running it."}]}`
	evLast    = `{"id":"msg_b:message","type":"agent.message","content":[{"type":"text","text":"It printed hi."}]}`
	evEnd     = `{"id":"sevt_14","type":"session.status_idle","stop_reason":{"type":"end_turn"}}`
	evAsk     = `{"id":"toolu_2","type":"agent.tool_use","name":"bash","input":{"command":"rm -rf build"},"evaluated_permission":"ask"}`
	evWaiting = `{"id":"sevt_8","type":"session.status_idle","stop_reason":{"type":"requires_action","event_ids":["toolu_2"]}}`
)

func TestFlagWinsOverEnvironmentWinsOverProfile(t *testing.T) {
	t.Setenv("OAC_CONFIG_DIR", t.TempDir())
	for _, name := range []string{"OAC_API_URL", "OAC_API_KEY", "OAC_PROFILE", "OAC_GROUP_ID"} {
		t.Setenv(name, "")
	}
	if _, err := connect(nil); err == nil || !strings.Contains(err.Error(), "oac login --api-url <url>") {
		t.Errorf("with nothing set: %v", err)
	}
	cfg := &config{Current: "work", Profiles: map[string]*profile{
		"work": {APIURL: "http://file:1", APIKey: "from-file"},
		"acct": {APIURL: "http://acct:3", SessionToken: "sess.x", GroupID: "grp_file"},
	}}
	if err := cfg.save(); err != nil {
		t.Fatal(err)
	}
	path, _ := configPath()
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("the config file: %v %v", info.Mode(), err)
	}
	flags := func(pairs ...string) *parsed {
		in := &parsed{values: map[string][]string{}}
		for i := 0; i < len(pairs); i += 2 {
			in.values[pairs[i]] = []string{pairs[i+1]}
		}
		return in
	}
	if c, err := connect(nil); err != nil || c.URL != "http://file:1" || c.Key != "from-file" || !c.stored {
		t.Errorf("the current profile: %+v %v", c, err)
	}
	t.Setenv("OAC_API_KEY", "from-env")
	if c, _ := connect(nil); c.URL != "http://file:1" || c.Key != "from-env" {
		t.Errorf("OAC_API_KEY: %+v", c)
	}
	if c, _ := connect(flags("api-key", "from-flag")); c.Key != "from-flag" {
		t.Errorf("--api-key: %+v", c)
	}
	t.Setenv("OAC_API_KEY", "")
	t.Setenv("OAC_PROFILE", "acct")
	if c, _ := connect(nil); c.URL != "http://acct:3" || c.token != "sess.x" || c.group != "grp_file" {
		t.Errorf("OAC_PROFILE: %+v", c)
	}
	if c, _ := connect(flags("profile", "work", "group-id", "grp_flag")); c.Key != "from-file" || c.group != "grp_flag" {
		t.Errorf("--profile and --group-id: %+v", c)
	}
	if _, err := connect(flags("profile", "none")); err == nil || !strings.Contains(err.Error(), "oac login --profile none") {
		t.Errorf("a profile that is not there: %v", err)
	}
	// A profile's credential goes to the profile's own server and no other.
	t.Setenv("OAC_API_URL", "http://elsewhere:2/ma/")
	if c, err := connect(nil); err == nil || c != nil || !strings.Contains(err.Error(), "not signed in to http://elsewhere:2") {
		t.Errorf("another server got %+v %v", c, err)
	}
}

func TestLoginWithAKey(t *testing.T) {
	f := &fakeServer{}
	f.start(t)
	t.Setenv("OAC_API_KEY", "")
	path, _ := configPath()

	stdin = strings.NewReader("bad-key-123\n")
	if _, _, err := output(t, "login", "--with-api-key"); err == nil || !strings.Contains(err.Error(), "did not accept the key") || strings.Contains(err.Error(), "oac login` again") {
		t.Errorf("a wrong key: %v", err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("a rejected key was stored")
	}
	stdin = strings.NewReader("good-key-1\n")
	out, _, err := output(t, "login", "--api-url", f.url+"/ma/", "--with-api-key", "--profile", "ci")
	if err != nil || !strings.Contains(out, "with an API key (profile ci)") || !strings.Contains(out, "Space: Home (grp_1)") || strings.Contains(out, "good-key-1") {
		t.Fatalf("out = %q err = %v", out, err)
	}
	stdin = os.Stdin
	t.Setenv("OAC_API_URL", "")
	if c, err := connect(nil); err != nil || c.URL != f.url || c.Key != "good-key-1" || c.profileName != "ci" {
		t.Errorf("after login: %+v %v", c, err)
	}
	for _, args := range [][]string{{"login"}, {"login", "--with-api-key", "--email", "a@b.c"}, {"login", f.url}} {
		if _, _, err := output(t, args...); err == nil {
			t.Errorf("%v was accepted", args)
		}
	}
	if out, _, err := output(t, "space", "use", "Home"); err == nil || !strings.Contains(err.Error(), "oac login --email") {
		t.Errorf("a key switched space: %q %v", out, err)
	}
	if out, _, _ := output(t, "logout"); !strings.Contains(out, "Signed out (profile ci)") || slices.Contains(f.requests, "POST /v1/console/auth/logout") {
		t.Errorf("logout of a key: %q %v", out, f.requests)
	}
	if _, err := connect(nil); err == nil || !strings.Contains(err.Error(), "not signed in") {
		t.Errorf("after logout: %v", err)
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// What login prints is already true: a reader that leaves at the first line, as head
// does, still finds the profile stored.
func TestLoginStoresTheProfileBeforeItSaysSo(t *testing.T) {
	f := &fakeServer{}
	f.start(t)
	t.Setenv("OAC_API_KEY", "")
	path, _ := configPath()
	said := ""
	for _, c := range []struct{ profile, flags, typed string }{
		{"key", "--with-api-key", "good-key-1\n"},
		{"account", "--email you@example.com --password-stdin", "secret-pass\n"},
	} {
		stdin = strings.NewReader(c.typed)
		stdout = writerFunc(func(p []byte) (int, error) {
			if cfg, _ := loadConfig(); cfg == nil || cfg.Profiles[c.profile] == nil {
				t.Errorf("profile %s: printed %q with nothing stored in %s", c.profile, p, path)
			}
			said += string(p)
			return len(p), nil
		})
		err := run(append([]string{"login", "--profile", c.profile}, strings.Fields(c.flags)...))
		stdin, stdout = os.Stdin, os.Stdout
		if err != nil {
			t.Fatalf("profile %s: %v", c.profile, err)
		}
	}
	if strings.Count(said, "Signed in to ") != 2 {
		t.Errorf("said %q", said)
	}
}

func TestLoginWithAnAccountAndSpaces(t *testing.T) {
	f := &fakeServer{answers: map[string]string{}}
	f.start(t)
	t.Setenv("OAC_API_KEY", "")
	stdin = strings.NewReader("wrong\n")
	if _, _, err := output(t, "login", "--email", "you@example.com", "--password-stdin"); err == nil || !strings.Contains(err.Error(), "Invalid email or password") {
		t.Errorf("a wrong password: %v", err)
	}
	stdin = strings.NewReader("secret-pass\n")
	out, _, err := output(t, "login", "--email", "you@example.com", "--password-stdin")
	stdin = os.Stdin
	if err != nil || !strings.Contains(out, "as you@example.com (profile default)") || !strings.Contains(out, "Space: Home (grp_1)") || !strings.Contains(out, "oac space use") {
		t.Fatalf("out = %q err = %v", out, err)
	}
	if strings.Contains(out, "sess.token-1") || strings.Contains(out, "secret-pass") {
		t.Errorf("the login printed a secret: %q", out)
	}
	t.Setenv("OAC_API_URL", "")
	if out, _, err := output(t, "space", "list"); err != nil || !strings.Contains(out, "*  grp_1  Home") || !strings.Contains(out, "grp_2  Data team  member") {
		t.Errorf("space list: %q %v", out, err)
	}
	if out, _, err := output(t, "space", "use", "data TEAM"); err != nil || out != "Space: Data team (grp_2).\n" {
		t.Errorf("space use: %q %v", out, err)
	}
	// From here every request names the space.
	if out, _, err := output(t, "space"); err != nil || !strings.Contains(out, "Signed in:  you@example.com") || !strings.Contains(out, "Space:      Data team (grp_2)") {
		t.Errorf("space: %q %v", out, err)
	}
	last := f.headers[len(f.headers)-1]
	if last.Get("X-Group-Id") != "grp_2" || last.Get("Cookie") != "oac_session=sess.token-1" || last.Get("x-api-key") != "" {
		t.Errorf("the request carried %v", last)
	}
	if _, _, err := output(t, "space", "use", "nowhere"); err == nil || !strings.Contains(err.Error(), "no space is called") {
		t.Errorf("an unknown space: %v", err)
	}
	// A new login keeps the space the profile was in.
	stdin = strings.NewReader("secret-pass\n")
	if out, _, err := output(t, "login", "--email", "you@example.com", "--password-stdin"); err != nil || !strings.Contains(out, "Space: Data team (grp_2)") {
		t.Errorf("login again: %q %v", out, err)
	}
	stdin = os.Stdin
	if out, _, _ := output(t, "logout"); !strings.Contains(out, "Signed out") || !slices.Contains(f.requests, "POST /v1/console/auth/logout") {
		t.Errorf("logout: %q %v", out, f.requests)
	}
	if out, _, _ := output(t, "logout"); !strings.Contains(out, "holds no credential") {
		t.Errorf("a second logout: %q", out)
	}
}

func TestProfiles(t *testing.T) {
	t.Setenv("OAC_CONFIG_DIR", t.TempDir())
	t.Setenv("OAC_PROFILE", "")
	if _, errOut, err := output(t, "profile"); err != nil || !strings.Contains(errOut, "oac login") {
		t.Errorf("no profiles: %q %v", errOut, err)
	}
	cfg := &config{Current: "a", Profiles: map[string]*profile{
		"a": {APIURL: "http://a:1", APIKey: "key-aaaaaaaa"},
		"b": {APIURL: "http://b:2", SessionToken: "sess.bbbbbbbb", Email: "b@example.com", GroupID: "grp_b"},
	}}
	if err := cfg.save(); err != nil {
		t.Fatal(err)
	}
	out, _, err := output(t, "profile", "list")
	want := "   NAME  API_URL     EMAIL          CREDENTIAL  GROUP_ID\n" +
		"*  a     http://a:1  -              API key     -\n" +
		"   b     http://b:2  b@example.com  account     grp_b\n"
	if err != nil || out != want {
		t.Errorf("profile list:\n%s\nwant:\n%s%v", out, want, err)
	}
	if out, _, _ := output(t, "profile", "list", "--json"); strings.Contains(out, "key-aaaaaaaa") || strings.Contains(out, "sess.bbbbbbbb") || !strings.Contains(out, `"current": "a"`) {
		t.Errorf("profile list --json: %s", out)
	}
	if out, _, err := output(t, "profile", "use", "b"); err != nil || out != "Current profile: b.\n" {
		t.Errorf("profile use: %q %v", out, err)
	}
	if c, _ := connect(nil); c == nil || c.URL != "http://b:2" {
		t.Errorf("after use: %+v", c)
	}
	if _, _, err := output(t, "profile", "use", "c"); err == nil || !strings.Contains(err.Error(), "oac login --profile c") {
		t.Errorf("use of a profile that is not there: %v", err)
	}
	if out, _, err := output(t, "profile", "delete", "b"); err != nil || out != "Deleted profile b.\nCurrent profile: a.\n" {
		t.Errorf("profile delete: %q %v", out, err)
	}
	if cfg, _ := loadConfig(); len(cfg.Profiles) != 1 || cfg.Current != "a" {
		t.Errorf("after delete: %+v", cfg)
	}
	path, _ := configPath()
	os.WriteFile(path, []byte("{broken"), 0o600)
	if _, _, err := output(t, "agents", "list"); err == nil || !strings.Contains(err.Error(), "not valid JSON") {
		t.Errorf("a damaged file: %v", err)
	}
}

func TestSessionsRunStreamsTheTurn(t *testing.T) {
	f := &fakeServer{posted: "sevt_1", events: []string{evUser, evRunning, evTool, evResult, evFirst, evLast, evEnd}}
	f.start(t)
	out, errOut, err := output(t, "sessions", "run", "do", "it", "--agent", "agent_1", "--environment", "env_1", "--title", "T", "--vault", "vlt_1", "--vault", "vlt_2", "--memory-store", "memstore_1:read_only", "--agent-version", "3")
	if err != nil {
		t.Fatal(err)
	}
	if out != "Running it.\nIt printed hi.\n" {
		t.Errorf("stdout = %q", out)
	}
	if errOut != "Session sess_1 (continue with `oac sessions run --session sess_1`)\n  [tool] bash\n" {
		t.Errorf("stderr = %q", errOut)
	}
	created, _ := json.Marshal(f.created)
	if string(created) != `{"agent":{"id":"agent_1","type":"agent","version":3},"environment_id":"env_1","resources":[{"access":"read_only","memory_store_id":"memstore_1","type":"memory_store"}],"title":"T","vault_ids":["vlt_1","vlt_2"]}` {
		t.Errorf("created %s", created)
	}
	if text := f.sent[0]["content"].([]any)[0].(map[string]any)["text"]; text != "do it" {
		t.Errorf("sent %v", f.sent)
	}

	// --verbose adds the arguments and the result; --json prints the events themselves.
	_, errOut, _ = output(t, "sessions", "run", "--session", "sess_1", "--verbose", "again")
	if !strings.Contains(errOut, `  [tool] bash {"command":"echo hi && ls"}`) || !strings.Contains(errOut, "  [tool result: bash] hi\n") || strings.Contains(errOut, "Session sess_1") {
		t.Errorf("verbose stderr = %q", errOut)
	}
	out, errOut, _ = output(t, "sessions", "run", "--session", "sess_1", "--json", "again")
	if lines := strings.Split(strings.TrimSpace(out), "\n"); len(lines) != 6 || lines[0] != evRunning || lines[5] != evEnd || errOut != "" {
		t.Errorf("json stdout = %q stderr = %q", out, errOut)
	}

	for _, c := range []struct{ args, want string }{
		{"sessions run hello", "--agent and --environment"},
		{"sessions run hello --agent agent_1", "--agent and --environment"},
		{"sessions run hello --session sess_1 --agent agent_1", "--agent belongs to a new one"},
		{"sessions run --session sess_1", "no message"},
		{"sessions run hello --agent a --environment e --agent-version x", "--agent-version"},
		{"sessions run hello --agent a --environment e --file /no/such/file", "no such file"},
	} {
		if _, _, err := output(t, strings.Fields(c.args)...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.args, err)
		}
	}
}

func TestSessionsRunTakesANameOrAnID(t *testing.T) {
	full := make([]string, 100)
	for i := range full {
		full[i] = fmt.Sprintf(`{"id":"env_%d","name":"env %d"}`, i, i)
	}
	f := &fakeServer{posted: "sevt_1", events: []string{evUser, evLast, evEnd}, answers: map[string]string{
		"GET /v1/agents?limit=100":         `{"data":[{"id":"agent_1","name":"helper"},{"id":"agent_2","name":"twin"},{"id":"agent_3","name":"twin"},{"id":"agent_4","name":"agent_1"}],"next_page":null}`,
		"GET /v1/environments?limit=100":   `{"data":[{"id":"env_1","name":"helper"}],"next_page":null}`,
		"GET /v1/vaults?limit=100":         `{"data":[{"id":"vlt_1","display_name":"Team secrets"}],"next_page":"p2"}`,
		"GET /v1/vaults?limit=100&page=p2": `{"data":[{"id":"vlt_2","display_name":"Mine"}],"next_page":null}`,
	}}
	f.start(t)
	created := func(args ...string) string {
		t.Helper()
		f.created = nil
		if _, _, err := output(t, append([]string{"sessions", "run", "hi"}, args...)...); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		raw, _ := json.Marshal(f.created)
		return string(raw)
	}
	if got := created("--agent", "helper", "--environment", "helper", "--vault", "Mine", "--vault", "vlt_1"); got != `{"agent":"agent_1","environment_id":"env_1","vault_ids":["vlt_2","vlt_1"]}` {
		t.Errorf("by name: %s", got)
	}
	// An id is taken before a name, and one the list does not show is left to the server.
	if got := created("--agent", "agent_1", "--environment", "env_archived"); got != `{"agent":"agent_1","environment_id":"env_archived"}` {
		t.Errorf("by id: %s", got)
	}
	_, _, err := output(t, "sessions", "run", "hi", "--agent", "twin", "--environment", "helper")
	if err == nil || !strings.Contains(err.Error(), `2 agents are called "twin"`) || !strings.Contains(err.Error(), "agent_2") || !strings.Contains(err.Error(), "agent_3") {
		t.Errorf("a name two agents have: %v", err)
	}
	// A full page may not be every environment, so a name in it may not be the only one.
	f.answers["GET /v1/environments?limit=100"] = `{"data":[` + strings.Join(full, ",") + `],"next_page":null}`
	if _, _, err := output(t, "sessions", "run", "hi", "--agent", "helper", "--environment", "env 7"); err == nil || !strings.Contains(err.Error(), "only 100 can be listed") {
		t.Errorf("a name among 100 environments: %v", err)
	}
	if got := created("--agent", "helper", "--environment", "env_7"); got != `{"agent":"agent_1","environment_id":"env_7"}` {
		t.Errorf("an id among 100 environments: %s", got)
	}
}

func TestSessionsRunReadsTheMessageFromStdinAndUploadsFiles(t *testing.T) {
	f := &fakeServer{posted: "sevt_1", events: []string{evUser, evLast, evEnd}, answers: map[string]string{
		"POST /v1/files": `{"id":"file_new","filename":"report.txt"}`,
	}}
	f.start(t)
	local := filepath.Join(t.TempDir(), "report.txt")
	os.WriteFile(local, []byte("numbers"), 0o644)
	stdin = strings.NewReader("from a pipe\n")
	defer func() { stdin = os.Stdin }()
	out, errOut, err := output(t, "sessions", "run", "--agent", "a", "--environment", "e", "--file", local+":/mnt/session/uploads/r.txt", "--file", "file_old")
	if err != nil || out != "It printed hi.\n" || !strings.Contains(errOut, "Uploaded report.txt (file_new)") {
		t.Fatalf("out = %q stderr = %q err = %v", out, errOut, err)
	}
	if text := f.sent[0]["content"].([]any)[0].(map[string]any)["text"]; text != "from a pipe" {
		t.Errorf("sent %v", f.sent)
	}
	resources, _ := json.Marshal(f.created["resources"])
	if string(resources) != `[{"file_id":"file_new","mount_path":"/mnt/session/uploads/r.txt","type":"file"},{"file_id":"file_old","type":"file"}]` || !slices.Equal(f.uploads["file"], []string{"report.txt"}) {
		t.Errorf("resources %s, uploaded %v", resources, f.uploads)
	}
}

func TestATurnThatDoesNotEndNormallyIsAnError(t *testing.T) {
	custom := `{"id":"toolu_3","type":"agent.custom_tool_use","name":"lookup","input":{"metric":"p99"}}`
	for name, c := range map[string]struct {
		events []string
		status string
		want   []string
	}{
		"model error": {
			events: []string{evUser, `{"id":"sevt_9_error","type":"session.error","error":{"message":"fetch failed"}}`, `{"id":"sevt_9","type":"session.status_idle","stop_reason":{"type":"retries_exhausted"}}`},
			want:   []string{"fetch failed", "oac sessions events list sess_1"},
		},
		"permission": {
			events: []string{evUser, evAsk, evWaiting},
			want:   []string{"waiting for permission for bash: rm -rf build", `oac sessions events send sess_1 -d '{"events":[{"type":"user.tool_confirmation","tool_use_id":"toolu_2","result":"allow"}]}'`, "oac sessions events stream sess_1"},
		},
		"custom tool": {
			events: []string{evUser, custom, `{"id":"sevt_8","type":"session.status_idle","stop_reason":{"type":"requires_action","event_ids":["toolu_3"]}}`},
			want:   []string{`waiting for the result of lookup: {"metric":"p99"}`, `"custom_tool_use_id":"toolu_3"`},
		},
		"interrupted by someone else": {
			events: []string{evUser, `{"id":"sevt_12","type":"session.status_idle","stop_reason":{"type":"interrupted"}}`},
			want:   []string{"interrupted", "oac sessions run --session sess_1"},
		},
		// An archived session ends its turn with end_turn; only its status tells.
		"archived": {
			events: []string{evUser, evEnd},
			status: "terminated",
			want:   []string{"was archived", "oac sessions run --agent"},
		},
	} {
		f := &fakeServer{posted: "sevt_1", events: c.events, status: c.status}
		f.start(t)
		out, _, err := output(t, "sessions", "run", "--session", "sess_1", "do it")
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

func TestADroppedStreamResumesWithoutGapOrRepeat(t *testing.T) {
	f := &fakeServer{posted: "sevt_1", hangUpAfter: 5, events: []string{evUser, evRunning, evTool, evResult, evFirst, evLast, evEnd}}
	f.start(t)
	out, errOut, err := output(t, "sessions", "run", "--session", "sess_1", "do it")
	if err != nil {
		t.Fatal(err)
	}
	if out != "Running it.\nIt printed hi.\n" || strings.Count(errOut, "[tool] bash") != 1 {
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

func TestAMessageToARunningSessionFollowsItsOwnTurn(t *testing.T) {
	// The message joined a running turn: it comes after a tool result and a reply of that turn.
	earlier := `{"id":"msg_0:message","type":"agent.message","content":[{"type":"text","text":"Earlier reply."}]}`
	mine := `{"id":"sevt_9","type":"user.message","content":[{"type":"text","text":"and then?"}]}`
	f := &fakeServer{posted: "sevt_9", events: []string{evResult, earlier, mine, evLast, evEnd}}
	f.start(t)
	out, errOut, err := output(t, "sessions", "run", "--session", "sess_1", "and then?")
	if err != nil || out != "It printed hi.\n" || errOut != "" {
		t.Errorf("out = %q stderr = %q err = %v", out, errOut, err)
	}
	if len(f.requests) != 3 || !strings.HasSuffix(f.requests[1], "/events/stream?after_seq=8") {
		t.Errorf("requests %v", f.requests)
	}
}

func TestAToolCallIsConfirmedAtTheTerminal(t *testing.T) {
	denied := `{"id":"sevt_11","type":"agent.tool_result","tool_use_id":"toolu_2","is_error":true,"content":[{"type":"text","text":"denied"}]}`
	f := &fakeServer{posted: "sevt_1", events: []string{evUser, evAsk, evWaiting},
		later: map[string][]string{"user.tool_confirmation": {denied, evLast, evEnd}}}
	f.start(t)
	atTerminal(t, "perhaps\nn too risky\n")
	out, errOut, err := output(t, "sessions", "run", "--session", "sess_1", "clean up")
	if err != nil || out != "It printed hi.\n" {
		t.Fatalf("out = %q stderr = %q err = %v", out, errOut, err)
	}
	for _, want := range []string{"  [confirm] bash (toolu_2)\n    $ rm -rf build\n", "Allow this tool call? [y/N]: ", "Enter y to allow, or n and a reason to deny: "} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr lacks %q: %q", want, errOut)
		}
	}
	answer, _ := json.Marshal(f.sent[1])
	if string(answer) != `{"deny_message":"too risky","result":"deny","tool_use_id":"toolu_2","type":"user.tool_confirmation"}` {
		t.Errorf("answered %s", answer)
	}
}

func TestACustomToolIsAnsweredAtTheTerminal(t *testing.T) {
	custom := `{"id":"toolu_3","type":"agent.custom_tool_use","name":"lookup","input":{"metric":"p99"},"session_thread_id":"thr_2"}`
	waiting := `{"id":"sevt_8","type":"session.status_idle","stop_reason":{"type":"requires_action","event_ids":["toolu_3"]}}`
	f := &fakeServer{posted: "sevt_1", events: []string{evUser, custom, waiting},
		later: map[string][]string{"user.custom_tool_result": {evLast, evEnd}}}
	f.start(t)
	atTerminal(t, "42 ms\n")
	_, errOut, err := output(t, "sessions", "run", "--session", "sess_1", "how slow?")
	answer, _ := json.Marshal(f.sent[len(f.sent)-1])
	if err != nil || !strings.Contains(errOut, `  [custom tool] lookup (toolu_3)`+"\n"+`    input: {"metric":"p99"}`) ||
		string(answer) != `{"content":[{"text":"42 ms","type":"text"}],"custom_tool_use_id":"toolu_3","session_thread_id":"thr_2","type":"user.custom_tool_result"}` {
		t.Errorf("stderr = %q answered %s err = %v", errOut, answer, err)
	}
}

func TestChatKeepsAskingUntilTheInputEnds(t *testing.T) {
	f := &fakeServer{posted: "sevt_1", events: []string{evUser, evLast, evEnd}}
	f.start(t)
	atTerminal(t, "first\n\n/exit\nnever sent\n")
	out, errOut, err := output(t, "sessions", "run", "--agent", "a", "--environment", "e")
	if err != nil || out != "It printed hi.\n" || strings.Count(errOut, "> ") != 3 || len(f.sent) != 1 {
		t.Errorf("out = %q stderr = %q sent = %v err = %v", out, errOut, f.sent, err)
	}
}

func TestCtrlCInterruptsTheTurnAndASecondOneLeaves(t *testing.T) {
	interrupted := `{"id":"sevt_20","type":"session.status_idle","stop_reason":{"type":"interrupted"}}`
	f := &fakeServer{posted: "sevt_1", events: []string{evUser, evRunning, evTool},
		later: map[string][]string{"user.interrupt": {interrupted}}}
	f.start(t)
	press := func() {
		for !strings.Contains(strings.Join(f.requestsSoFar(), " "), "/events/stream") {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		syscall.Kill(os.Getpid(), syscall.SIGINT)
	}
	go press()
	_, errOut, err := output(t, "sessions", "run", "--session", "sess_1", "sleep")
	var exit exitError
	if !errors.As(err, &exit) || exit != 130 || !strings.Contains(errOut, "Interrupting the turn") || !strings.Contains(errOut, "oac sessions run --session sess_1` continues") {
		t.Fatalf("stderr = %q err = %v", errOut, err)
	}
	if kind := f.sent[len(f.sent)-1]["type"]; kind != "user.interrupt" {
		t.Errorf("sent %v", f.sent)
	}

	// A session that does not stop: the second Ctrl-C leaves without waiting for it.
	f = &fakeServer{posted: "sevt_1", events: []string{evUser, evRunning, evTool}}
	f.start(t)
	go func() {
		press()
		for len(f.sentSoFar()) < 2 {
			time.Sleep(time.Millisecond)
		}
		syscall.Kill(os.Getpid(), syscall.SIGINT)
	}()
	if _, _, err := output(t, "sessions", "run", "--session", "sess_1", "sleep"); !errors.As(err, &exit) || exit != 130 {
		t.Errorf("err = %v", err)
	}
}

func (f *fakeServer) requestsSoFar() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func (f *fakeServer) sentSoFar() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}
