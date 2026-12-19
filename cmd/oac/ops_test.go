package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// A build is started without a body and can be followed: its log is printed once, piece
// by piece as it grows, and the command ends when the build does, as an error if it failed.
func TestBuildCommandsFollowTheLogToTheEnd(t *testing.T) {
	const logs = "/v1/environments/env_1/builds/envb_1/logs"
	answer := func(status, log, reason string) string {
		return fmt.Sprintf(`{"id":"envb_1","environment_id":"env_1","status":%q,"logs":%q%s}`, status, log, reason)
	}
	var steps, requests, bodies []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests, bodies = append(requests, r.Method+" "+r.URL.Path), append(bodies, string(body))
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/environments/env_1/builds":
			w.WriteHeader(202)
			fmt.Fprint(w, `{"id":"envb_1","environment_id":"env_1","status":"waiting","build_spec":{}}`)
		case "POST /v1/environments/env_1/builds/envb_0/activate":
			fmt.Fprint(w, `{"id":"env_1","active_build_id":"envb_0"}`)
		case "GET " + logs:
			fmt.Fprint(w, steps[0])
			if len(steps) > 1 {
				steps = steps[1:]
			}
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	t.Setenv("OAC_CONFIG_DIR", t.TempDir())
	t.Setenv("OAC_API_URL", srv.URL)
	t.Setenv("OAC_API_KEY", "key")
	buildPoll = time.Millisecond
	defer func() { buildPoll = time.Second }()

	steps = []string{answer("waiting", "", ""), answer("building", "==> [1/2] check the image\n", ""), answer("building", "==> [1/2] check the image\nNode.js 22.1.0\n==> [2/2] npm", ""),
		answer("ready", "==> [1/2] check the image\nNode.js 22.1.0\n==> [2/2] npm install -g semver\n", "")}
	out, _, err := output(t, "environments", "builds", "create", "env_1", "--follow")
	if err != nil || out != "==> [1/2] check the image\nNode.js 22.1.0\n==> [2/2] npm install -g semver\nBuild envb_1 is ready.\n" {
		t.Fatalf("follow to ready: err=%v out=%q", err, out)
	}
	if requests[0] != "POST /v1/environments/env_1/builds" || bodies[0] != "" || len(requests) != 5 {
		t.Fatalf("requests = %v, first body %q", requests, bodies[0])
	}

	// A failed build is an error, so the exit status is 1, and names the step and the reason.
	requests, bodies = nil, nil
	steps = []string{answer("building", "==> [1/2] npm install -g nope\n", ""),
		answer("error", "==> [1/2] npm install -g nope\nnpm error 404\n", `,"status_reason":{"step":"packages.npm","message":"npm error 404"}`)}
	out, _, err = output(t, "environments", "builds", "create", "env_1", "--force", "--follow")
	if err == nil || err.Error() != "build envb_1 failed at packages.npm: npm error 404" || out != "==> [1/2] npm install -g nope\nnpm error 404\n" {
		t.Fatalf("follow to error: err=%v out=%q", err, out)
	}
	if bodies[0] != `{"force":true}` {
		t.Fatalf("--force sent %q", bodies[0])
	}

	// The log of a build that someone else started is followed the same way.
	steps = []string{answer("building", "a\n", ""), answer("ready", "a\nb\n", "")}
	if out, _, err = output(t, "environments", "builds", "logs", "env_1", "envb_1", "--follow"); err != nil || out != "a\nb\nBuild envb_1 is ready.\n" {
		t.Fatalf("logs --follow: err=%v out=%q", err, out)
	}
	// Without --follow both answer once, with what the server said.
	requests = nil
	if out, _, err = output(t, "environments", "builds", "create", "env_1"); err != nil || !strings.Contains(out, `"status": "waiting"`) || len(requests) != 1 {
		t.Fatalf("create without --follow: err=%v out=%q requests=%v", err, out, requests)
	}
	if out, _, err = output(t, "environments", "builds", "activate", "env_1", "envb_0"); err != nil || !strings.Contains(out, `"active_build_id": "envb_0"`) {
		t.Fatalf("activate: err=%v out=%q", err, out)
	}
}

// Every route the server serves has a command, or a line in notExposed that says why not;
// every command calls a route the server serves. A route added to the server fails here
// until one of the two is written.
func TestEveryRouteHasACommand(t *testing.T) {
	commands := map[string]string{}
	for _, o := range ops {
		commands[o.method+" "+o.path] = o.cmd
	}
	served, reasons := map[string]bool{}, map[int]bool{}
	for _, rt := range api.Routes() {
		served[rt.Method+" "+rt.Path] = true
		why := slices.IndexFunc(notExposed, func(n struct{ method, path, why string }) bool {
			return (n.method == "*" || n.method == rt.Method) && (rt.Path == n.path || strings.HasPrefix(rt.Path, n.path+"/"))
		})
		reasons[why] = true
		switch cmd := commands[rt.Method+" "+rt.Path]; {
		case cmd == "" && why < 0:
			t.Errorf("%s /v1%s has no command: add it to ops, or to notExposed with the reason", rt.Method, rt.Path)
		case cmd != "" && why >= 0:
			t.Errorf("%s /v1%s has the command %q and is in notExposed as well", rt.Method, rt.Path, cmd)
		}
	}
	for _, o := range ops {
		if !served[o.method+" "+o.path] {
			t.Errorf("oac %s calls %s /v1%s, which the server does not serve", o.cmd, o.method, o.path)
		}
	}
	for i, n := range notExposed {
		if !reasons[i] {
			t.Errorf("notExposed lists %s %s, which the server does not serve", n.method, n.path)
		}
		if n.why == "" {
			t.Errorf("notExposed lists %s %s without a reason", n.method, n.path)
		}
	}
}

// A column of the usage table is a field the server gives a segment: one it never gives
// would stay empty in every row.
func TestUsageColumnsAreFieldsOfASegment(t *testing.T) {
	raw, _ := json.Marshal(store.RuntimeSegment{})
	var segment map[string]any
	json.Unmarshal(raw, &segment)
	at := slices.IndexFunc(ops, func(o op) bool { return o.cmd == "usage segments list" })
	for _, column := range strings.Split(ops[at].columns, ",") {
		if _, given := segment[column]; !given {
			t.Errorf("usage segments list has a column %q, and a segment has no such field", column)
		}
	}
}

// The table is well formed: one command per name, a help line each, and an example that
// the command itself accepts.
func TestCommandTable(t *testing.T) {
	word := regexp.MustCompile(`^[a-z]+(-[a-z]+)*$`)
	seen := map[string]bool{}
	for i := range ops {
		o := &ops[i]
		if seen[o.cmd] {
			t.Errorf("%s is in the table twice", o.cmd)
		}
		seen[o.cmd] = true
		words := strings.Fields(o.cmd)
		if len(words) < 2 || !slices.ContainsFunc(words, word.MatchString) || o.about == "" || strings.HasSuffix(o.about, ".") {
			t.Errorf("%s: needs a resource, an action and a help line without a full stop", o.cmd)
		}
		if (o.body != "") != (o.example != "") && o.query == nil {
			t.Errorf("%s: a command with a body shows its fields in the example, and only such a command needs one", o.cmd)
		}
		if o.body != "" && o.method == "GET" {
			t.Errorf("%s: a GET with a body", o.cmd)
		}
		// The example is a line the command parses: its flags exist and its arguments fit.
		in, err := parseArgs(o.cmd, append(append(o.flags(), flagSpec{name: "json"}), connFlags...), shellWords(strings.TrimPrefix(o.sample(), "oac "+o.cmd)))
		extra := 0
		if o.body == "file" || o.body == "files" || o.body == "document" {
			extra = 1
		}
		if err != nil || len(in.args) != len(o.params())+extra {
			t.Errorf("%s: the example %q does not fit the command: %v %v", o.cmd, o.sample(), in.args, err)
		}
		if o.body == "json" {
			if _, err := buildBody(in, nil); err != nil && !strings.Contains(err.Error(), "no such file") {
				t.Errorf("%s: the example's body: %v", o.cmd, err)
			}
		}
		for _, p := range o.params() {
			if sampleIDs[p] == "" {
				t.Errorf("%s: no sample for <%s>", o.cmd, p)
			}
		}
	}
	if got := resources(); !slices.Equal(got, []string{"agents", "environments", "sessions", "skills", "files", "vaults", "memory-stores", "models", "harnesses", "model-configs", "model-catalog", "templates", "usage", "webhook-endpoints", "automations", "console"}) {
		t.Errorf("resources: %v", got)
	}
}

// shellWords splits an example the way a shell would: on spaces, outside single or double quotes.
func shellWords(s string) []string {
	var words []string
	var cur strings.Builder
	quote, open := rune(0), false
	for _, r := range s {
		switch {
		case quote != 0 && r == quote:
			quote = 0
		case quote == 0 && (r == '\'' || r == '"'):
			quote, open = r, true
		case quote == 0 && r == ' ':
			if open || cur.Len() > 0 {
				words = append(words, cur.String())
			}
			cur.Reset()
			open = false
		default:
			cur.WriteRune(r)
		}
	}
	if open || cur.Len() > 0 {
		words = append(words, cur.String())
	}
	return words
}

func TestHelpAtEveryLevel(t *testing.T) {
	out, _, err := output(t, "--help")
	for _, want := range append(resources(), "sessions run [message]", "login", "profile", "space", "api [METHOD] <path>", "completion", "install", "--api-url <url>") {
		if !strings.Contains(out, want) {
			t.Errorf("oac --help lacks %q", want)
		}
	}
	if err != nil {
		t.Error(err)
	}
	out, _, _ = output(t, "sessions", "--help")
	if !strings.Contains(out, "  run ") || !strings.Contains(out, "  events send ") || !strings.Contains(out, "`oac sessions <command> --help`") {
		t.Errorf("oac sessions --help:\n%s", out)
	}
	if again, _, _ := output(t, "help", "sessions"); again != out {
		t.Errorf("oac help sessions:\n%s", again)
	}
	if nested, _, _ := output(t, "sessions", "events"); !strings.Contains(nested, "  stream  ") || strings.Contains(nested, "retrieve") {
		t.Errorf("oac sessions events:\n%s", nested)
	}
	out, _, _ = output(t, "memory_stores", "memories", "list", "--help")
	want := "Usage: oac memory-stores memories list <memory_store_id> [flags]\n\n" +
		"List the memories under a path\nGET /v1/memory_stores/{memory_store_id}/memories\n\nFlags:\n" +
		"  --limit <value>        Page size\n" +
		"  --page <value>         Cursor of the page to read: next_page of the one before\n" +
		"  --view <value>         basic or full\n" +
		"  --path-prefix <value>\n" +
		"  --depth <value>\n" +
		"  --all                  Read every page\n" +
		"  --json                 Print JSON, not a table\n\n" +
		"Example:\n  oac memory-stores memories list memstore_a91c3f5e7b20\n\nConnection flags: oac --help\n"
	if out != want {
		t.Errorf("help of a command:\n%s\nwant:\n%s", out, want)
	}
	out, _, _ = output(t, "agents", "create", "-h")
	if !strings.Contains(out, "-d, --data <json|@file|@->") || !strings.Contains(out, "--idempotency-key <value>") || !strings.Contains(out, "oac agents create -f name=helper --model fast --fallback-model backup") || strings.Contains(out, "--json") {
		t.Errorf("help of a write:\n%s", out)
	}
	for _, c := range []struct{ args, want string }{
		{"nothing", "`oac --help` lists the commands"},
		{"run hello", "`oac --help` lists the commands"},
		{"agents remove", "Usage: oac agents <command>"},
		{"agents retrieve", "missing <agent_id>. Usage: oac agents retrieve <agent_id>"},
		{"agents retrieve a b", `unexpected argument "b"`},
		{"agents list --page x", "unknown flag --page. `oac agents list --help` lists the flags"},
		{"files upload", "nothing to upload"},
	} {
		if _, _, err := output(t, strings.Fields(c.args)...); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("oac %s: %v", c.args, err)
		}
	}
}
