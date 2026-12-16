package main

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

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
		if o.body == "file" || o.body == "files" {
			extra = 1
		}
		if err != nil || len(in.args) != len(o.params())+extra {
			t.Errorf("%s: the example %q does not fit the command: %v %v", o.cmd, o.sample(), in.args, err)
		}
		if o.body == "json" {
			if _, err := buildBody(in); err != nil && !strings.Contains(err.Error(), "no such file") {
				t.Errorf("%s: the example's body: %v", o.cmd, err)
			}
		}
		for _, p := range o.params() {
			if sampleIDs[p] == "" {
				t.Errorf("%s: no sample for <%s>", o.cmd, p)
			}
		}
	}
	if got := resources(); !slices.Equal(got, []string{"agents", "environments", "sessions", "skills", "files", "vaults", "memory-stores", "models", "model-configs", "model-catalog", "usage", "webhook-endpoints", "automations", "console"}) {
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
	if !strings.Contains(out, "-d, --data <json|@file|@->") || !strings.Contains(out, "--idempotency-key <value>") || !strings.Contains(out, "oac agents create -f name=helper -f model=fast") || strings.Contains(out, "--json") {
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
