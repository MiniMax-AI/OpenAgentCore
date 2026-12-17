package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseArgs(t *testing.T) {
	specs := []flagSpec{{name: "limit", arg: "n"}, {name: "field", short: "f", arg: "k=v", multi: true}, {name: "all"}}
	in, err := parseArgs("x", specs, []string{"one", "--limit=5", "-f", "a=1", "two", "--all", "--field", "b=2", "-", "--", "--three", "-f"})
	if err != nil || !slices.Equal(in.args, []string{"one", "two", "-", "--three", "-f"}) || in.get("limit") != "5" || !slices.Equal(in.all("field"), []string{"a=1", "b=2"}) || !in.has("all") || in.help {
		t.Errorf("%+v %v", in, err)
	}
	if in, _ := parseArgs("x", specs, []string{"a", "-h"}); !in.help {
		t.Error("-h is not help")
	}
	for args, want := range map[string]string{
		"--nope":              "unknown flag --nope. `oac x --help` lists the flags",
		"-x":                  "unknown flag -x",
		"--limit":             "--limit needs a value",
		"--all=yes":           "--all takes no value",
		"--limit 1 --limit 2": "--limit is given twice",
	} {
		if _, err := parseArgs("x", specs, strings.Fields(args)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", args, err)
		}
	}
}

func TestBuildBody(t *testing.T) {
	file := filepath.Join(t.TempDir(), "body.json")
	os.WriteFile(file, []byte(`{"name":"from-file","big":12345678901234567890}`), 0o644)
	for _, c := range []struct {
		name, data, stdin string
		fields            []string
		want              string
	}{
		{name: "nothing"},
		{name: "data as written", data: `{"b":1, "a":[2]}`, want: `{"b":1, "a":[2]}`},
		{name: "a file", data: "@" + file, want: `{"name":"from-file","big":12345678901234567890}`},
		{name: "stdin", data: "@-", stdin: `{"n":1}`, want: `{"n":1}`},
		{name: "text fields", fields: []string{"name=helper", "note=a=b", "empty="}, want: `{"empty":"","name":"helper","note":"a=b"}`},
		{name: "typed fields", fields: []string{"n:=3", "on:=true", "none:=null", `list:=["a"]`, `text:="q"`, "plain=3"}, want: `{"list":["a"],"n":3,"none":null,"on":true,"plain":"3","text":"q"}`},
		{name: "nesting", fields: []string{"a.b.c=1", "a.b.d:=2", "a.e=3"}, want: `{"a":{"b":{"c":"1","d":2},"e":"3"}}`},
		{name: "fields over data", data: "@" + file, fields: []string{"name=changed", "model.id=fast"}, want: `{"big":12345678901234567890,"model":{"id":"fast"},"name":"changed"}`},
		{name: "a field replaces what is not an object", data: `{"a":1}`, fields: []string{"a.b=2"}, want: `{"a":{"b":"2"}}`},
	} {
		stdin = strings.NewReader(c.stdin)
		in := &parsed{values: map[string][]string{"field": c.fields}}
		if c.data != "" {
			in.values["data"] = []string{c.data}
		}
		if got, err := buildBody(in, nil); err != nil || string(got) != c.want {
			t.Errorf("%s: %s %v", c.name, got, err)
		}
	}
	stdin = os.Stdin
	for _, c := range []struct {
		data   string
		fields []string
		want   string
	}{
		{data: `{"a":`, want: "--data is not valid JSON"},
		{data: "@/no/such/file", want: "no such file"},
		{data: `[1]`, fields: []string{"a=1"}, want: "--field needs --data to be a JSON object"},
		{fields: []string{"novalue"}, want: "key=value or key:=json"},
		{fields: []string{"=x"}, want: "key=value or key:=json"},
		{fields: []string{"n:=three"}, want: "--field n:= needs a JSON value; for plain text write n=three"},
		{fields: []string{"a..b=1"}, want: "is not a key"},
	} {
		in := &parsed{values: map[string][]string{"field": c.fields}}
		if c.data != "" {
			in.values["data"] = []string{c.data}
		}
		if _, err := buildBody(in, nil); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %v: %v", c.data, c.fields, err)
		}
	}
}

func TestListsPrintAsTables(t *testing.T) {
	long := strings.Repeat("x", 70)
	f := &fakeServer{answers: map[string]string{
		"GET /v1/skills": `{"data":[
			{"id":"skill_1","display_name":"One","title":"not shown","status":"ready","version":2,"created_at":"2026-01-02T03:04:05Z","nested":{"a":1}},
			{"id":"skill_2","display_name":"` + long + `","status":null,"created_at":"2026-01-03T03:04:05Z"}],"next_page":"p2"}`,
		"GET /v1/vaults":                  `{"data":[],"next_page":null}`,
		"GET /v1/console/api_keys":        `{"data":[{"key_id":"key_1","name":"ci","key_prefix":"oac_12","created_at":1797360822003,"expires_at":0}]}`,
		"GET /v1/agents/agent_1":          `{"id":"agent_1","name":"a","model":{"id":"fast"}}`,
		"GET /v1/sessions/s/outcomes":     `{"data":[{"outcome":"no id here"}]}`,
		"GET /v1/files?limit=2&scope_id=": `{"data":[{"id":"file_1","filename":"a.txt"}],"next_page":null}`,
	}}
	f.start(t)
	out, errOut, err := output(t, "skills", "list")
	want := "ID       DISPLAY_NAME                                                  STATUS  VERSION  CREATED_AT\n" +
		"skill_1  One                                                           ready   2        2026-01-02T03:04:05Z\n" +
		"skill_2  " + strings.Repeat("x", 59) + "…  -       -        2026-01-03T03:04:05Z\n"
	if err != nil || out != want || errOut != "More results: add --all, or --json to see the cursor.\n" {
		t.Errorf("a table:\n%s\nwant:\n%s\nstderr %q err %v", out, want, errOut, err)
	}
	// --json is the server's answer, keys in its order.
	out, errOut, _ = output(t, "skills", "list", "--json")
	if !strings.Contains(out, "\"data\": [\n    {\n      \"id\": \"skill_1\",\n      \"display_name\": \"One\",") || !strings.Contains(out, `"next_page": "p2"`) || errOut != "" {
		t.Errorf("--json:\n%s%s", out, errOut)
	}
	if out, errOut, _ := output(t, "vaults", "list"); out != "" || errOut != "No results.\n" {
		t.Errorf("an empty list: %q %q", out, errOut)
	}
	// Columns named by the command, and a time the API gives in milliseconds.
	t.Setenv("OAC_API_KEY", "")
	saveProfile(t, &profile{APIURL: f.url, SessionToken: "sess.token-1"})
	if out, _, err := output(t, "console", "api-keys", "list"); err != nil || out != "KEY_ID  NAME  KEY_PREFIX  CREATED_AT            EXPIRES_AT  REVOKED_AT\nkey_1   ci    oac_12      2026-12-15T18:53:42Z  -           -\n" {
		t.Errorf("named columns: %q %v", out, err)
	}
	t.Setenv("OAC_API_KEY", "good-key-1")
	// What is not a list, or a list of things without an id, prints as JSON.
	if out, _, _ := output(t, "agents", "retrieve", "agent_1"); out != "{\n  \"id\": \"agent_1\",\n  \"name\": \"a\",\n  \"model\": {\n    \"id\": \"fast\"\n  }\n}\n" {
		t.Errorf("an object: %q", out)
	}
	if out, _, _ := output(t, "sessions", "outcomes", "list", "s"); !strings.Contains(out, `"outcome": "no id here"`) {
		t.Errorf("a list without ids: %q", out)
	}
	// Query flags, and an argument in the path.
	if out, _, err := output(t, "files", "list", "--limit", "2", "--scope-id="); err != nil || !strings.HasPrefix(out, "ID      FILENAME\nfile_1  a.txt") {
		t.Errorf("query flags: %q %v", out, err)
	}
}

func saveProfile(t *testing.T, p *profile) {
	t.Helper()
	if err := (&config{Current: defaultProfile, Profiles: map[string]*profile{defaultProfile: p}}).save(); err != nil {
		t.Fatal(err)
	}
}

func TestAllFollowsEveryPage(t *testing.T) {
	f := &fakeServer{answers: map[string]string{
		"GET /v1/skills?limit=1":         `{"data":[{"id":"skill_1"}],"next_page":"c1"}`,
		"GET /v1/skills?limit=1&page=c1": `{"data":[{"id":"skill_2"}],"next_page":"c2"}`,
		"GET /v1/skills?limit=1&page=c2": `{"data":[{"id":"skill_3"}],"next_page":null}`,
		"GET /v1/models":                 `{"data":[{"id":"a"}],"has_more":true,"last_id":"a"}`,
		"GET /v1/models?after_id=a":      `{"data":[{"id":"b"}],"has_more":false,"last_id":"b"}`,
	}}
	f.start(t)
	if out, errOut, err := output(t, "skills", "list", "--limit", "1", "--all"); err != nil || out != "ID\nskill_1\nskill_2\nskill_3\n" || errOut != "" {
		t.Errorf("--all: %q %q %v", out, errOut, err)
	}
	if out, _, _ := output(t, "models", "list", "--all", "--json"); strings.Join(strings.Fields(out), "") != `{"data":[{"id":"a"},{"id":"b"}]}` {
		t.Errorf("--all by id: %q", out)
	}
	// A list the server gives as one page has no --all to offer.
	if _, _, err := output(t, "agents", "list", "--all"); err == nil || !strings.Contains(err.Error(), "unknown flag --all") {
		t.Errorf("agents list --all: %v", err)
	}
}

func TestWritesSendTheBodyAndTheIdempotencyKey(t *testing.T) {
	f := &fakeServer{answers: map[string]string{
		"POST /v1/agents":                  `{"id":"agent_1"}`,
		"POST /v1/agents/agent_1/archive":  `{"id":"agent_1","archived_at":"2026-01-01T00:00:00Z"}`,
		"PATCH /v1/webhook_endpoints/w%2F": `{"id":"w/"}`,
		"DELETE /v1/memory_stores/m/memories/x?expected_content_sha256=abc": `{"id":"x"}`,
	}}
	f.start(t)
	if out, _, err := output(t, "agents", "create", "-f", "name=helper", "-f", "model.id=fast", "--idempotency-key", "k-1"); err != nil || !strings.Contains(out, `"id": "agent_1"`) {
		t.Fatalf("create: %q %v", out, err)
	}
	last := len(f.requests) - 1
	if f.bodies[last] != `{"model":{"id":"fast"},"name":"helper"}` || f.headers[last].Get("Idempotency-Key") != "k-1" || f.headers[last].Get("Content-Type") != "application/json" || !strings.HasPrefix(f.headers[last].Get("User-Agent"), "oac/") {
		t.Errorf("sent %q with %v", f.bodies[last], f.headers[last])
	}
	// A write without --data or --field sends {} so that the server names the missing field;
	// an action sends no body at all.
	output(t, "agents", "create")
	if f.bodies[len(f.bodies)-1] != "{}" {
		t.Errorf("an empty create sent %q", f.bodies[len(f.bodies)-1])
	}
	output(t, "agents", "archive", "agent_1")
	if f.bodies[len(f.bodies)-1] != "" {
		t.Errorf("archive sent %q", f.bodies[len(f.bodies)-1])
	}
	if _, _, err := output(t, "webhook-endpoints", "update", "w/", "-f", "status=disabled"); err != nil {
		t.Errorf("an id with a slash: %v", err)
	}
	if _, _, err := output(t, "memory-stores", "memories", "delete", "m", "x", "--expected-content-sha256", "abc"); err != nil {
		t.Errorf("a query flag on a write: %v", err)
	}
}

func TestErrorsSayWhereAndNeverShowTheCredential(t *testing.T) {
	f := &fakeServer{answers: map[string]string{"GET /v1/vaults": `{"data":[{"id":"vlt_1","display_name":"holds good-key-1 by accident"}]}`}}
	f.start(t)
	if _, _, err := output(t, "agents", "retrieve", "missing"); err == nil || err.Error() != "route not found (HTTP 404 not_found_error on GET /v1/agents/missing)" {
		t.Errorf("an API error: %v", err)
	}
	if out, _, _ := output(t, "vaults", "list"); strings.Contains(out, "good-key-1") || !strings.Contains(out, "holds [REDACTED] by accident") {
		t.Errorf("the key was printed: %q", out)
	}
	t.Setenv("OAC_API_KEY", "bad-key-999")
	if _, _, err := output(t, "agents", "list"); err == nil || !strings.Contains(err.Error(), "Invalid API key (HTTP 401 authentication_error on GET /v1/agents). Run `oac login` again, or check OAC_API_KEY") {
		t.Errorf("a rejected key: %v", err)
	}
	// Commands that hand out access need an account; a key is told so before any request.
	before := len(f.requests)
	if _, _, err := output(t, "console", "api-keys", "create", "-f", "name=ci"); err == nil || !strings.Contains(err.Error(), "needs an account") || !strings.Contains(err.Error(), "oac login --email") || len(f.requests) != before {
		t.Errorf("a key creating keys: %v", err)
	}
	t.Setenv("OAC_API_URL", "http://127.0.0.1:1")
	if _, _, err := output(t, "agents", "list"); err == nil || !strings.Contains(err.Error(), "cannot reach http://127.0.0.1:1") {
		t.Errorf("no server: %v", err)
	}
}

func TestUploadsAndDownloads(t *testing.T) {
	f := &fakeServer{answers: map[string]string{
		"POST /v1/files":                            `{"id":"file_1","filename":"a.txt"}`,
		"POST /v1/skills":                           `{"id":"skill_1"}`,
		"GET /v1/files/file_1/content":              "the bytes",
		"GET /v1/skills/skill_1/versions/2/content": "zip bytes",
	}}
	f.start(t)
	dir := t.TempDir()
	t.Chdir(dir)
	os.MkdirAll("pack/sub", 0o755)
	os.MkdirAll("pack/.git", 0o755)
	for _, name := range []string{"a.txt", "b.txt", "pack/SKILL.md", "pack/sub/run.sh", "pack/.git/config", "pack/.DS_Store"} {
		os.WriteFile(name, []byte(name), 0o644)
	}
	// One request per file, and the answers as one list.
	out, _, err := output(t, "files", "upload", "a.txt", "b.txt", "--form", "expires_in_seconds=3600")
	if err != nil || out != "ID      FILENAME\nfile_1  a.txt\nfile_1  a.txt\n" || !slices.Equal(f.uploads["file"], []string{"b.txt"}) || !slices.Equal(f.uploads["expires_in_seconds"], []string{"3600"}) {
		t.Errorf("files upload: %q %v %v", out, f.uploads, err)
	}
	if _, _, err := output(t, "files", "upload", "pack"); err == nil || !strings.Contains(err.Error(), "is a directory") {
		t.Errorf("a directory as a file: %v", err)
	}
	// A package is one request with every file under the directory, named from it down.
	if out, _, err := output(t, "skills", "create", "./pack", "--form", "display_name=Pack"); err != nil || !strings.Contains(out, "skill_1") {
		t.Errorf("skills create: %q %v", out, err)
	}
	if got := slices.Sorted(slices.Values(f.uploads["files"])); !slices.Equal(got, []string{"pack/SKILL.md", "pack/sub/run.sh"}) || !slices.Equal(f.uploads["display_name"], []string{"Pack"}) {
		t.Errorf("uploaded %v", f.uploads)
	}
	// A download takes a name and never replaces a file that is there.
	if out, _, err := output(t, "files", "download", "file_1"); err != nil || out != "Saved file_1 (9 bytes)\n" {
		t.Errorf("download: %q %v", out, err)
	}
	if _, _, err := output(t, "files", "download", "file_1"); err == nil || !strings.Contains(err.Error(), "already there") {
		t.Errorf("a second download: %v", err)
	}
	if out, _, err := output(t, "skills", "versions", "download", "skill_1", "2", "-o", "a.txt", "--json"); err != nil || !strings.Contains(out, `"bytes": 9`) {
		t.Errorf("download -o: %q %v", out, err)
	}
	if data, _ := os.ReadFile("a.txt"); string(data) != "zip bytes" {
		t.Errorf("a.txt holds %q", data)
	}
}

func TestStreamCommandPrintsEachEventAsALine(t *testing.T) {
	// A piece of a message still being written has no id of its own.
	piece := `{"type":"event_delta","event_id":"msg_b:message","delta":{"type":"content_delta","index":0,"content":{"type":"text","text":"It"}}}`
	f := &fakeServer{events: []string{evUser, piece, evEnd, piece}, streamEnds: true}
	f.start(t)
	// A stream has no end of its own; this one ends when the session is gone.
	out, _, err := output(t, "sessions", "events", "stream", "sess_1", "--after-seq", "0", "--event-deltas", "agent.message")
	if out != evUser+"\n"+piece+"\n"+evEnd+"\n"+piece+"\n" || err == nil || !strings.Contains(err.Error(), "session not found") {
		t.Errorf("out = %q err = %v", out, err)
	}
	if f.requests[0] != "GET /v1/sessions/sess_1/events/stream?after_seq=0&event_deltas=agent.message" || f.headers[1].Get("Last-Event-ID") != "sevt_14" {
		t.Errorf("requests %v", f.requests)
	}
}

func TestAPI(t *testing.T) {
	f := &fakeServer{answers: map[string]string{
		"GET /v1/agents?limit=1&order=asc": `{"data":[]}`,
		"POST /v1/model_configs":           `{"model_alias":"fast"}`,
		"GET /healthz":                     `{"status":"ok"}`,
	}}
	f.start(t)
	if out, _, err := output(t, "api", "agents?limit=1", "-q", "order=asc", "-H", "X-Trace: on"); err != nil || out != "{\n  \"data\": []\n}\n" || f.headers[len(f.headers)-1].Get("X-Trace") != "on" {
		t.Errorf("GET by default, under /v1: %q %v", out, err)
	}
	if _, _, err := output(t, "api", "post", "model_configs", "-f", "model_alias=fast", "-d", `{"upstream_model":"m"}`); err != nil || f.bodies[len(f.bodies)-1] != `{"model_alias":"fast","upstream_model":"m"}` {
		t.Errorf("POST with a body: %q %v", f.bodies[len(f.bodies)-1], err)
	}
	if out, _, err := output(t, "api", "/healthz", "--no-auth"); err != nil || !strings.Contains(out, `"status": "ok"`) || f.headers[len(f.headers)-1].Get("x-api-key") != "" {
		t.Errorf("--no-auth: %q %v", out, err)
	}
	file := filepath.Join(t.TempDir(), "out.json")
	if out, errOut, err := output(t, "api", "GET", "/healthz", "-o", file); err != nil || out != "" || !strings.Contains(errOut, "(15 bytes)") {
		t.Errorf("-o: %q %q %v", out, errOut, err)
	}
	if data, _ := os.ReadFile(file); string(data) != `{"status":"ok"}` {
		t.Errorf("the file holds %q", data)
	}
	for args, want := range map[string]string{
		"api nothing":                      "route not found (HTTP 404 not_found_error on GET /v1/nothing)",
		"api":                              "usage: oac api [METHOD] <path>",
		"api GET a b":                      "usage: oac api [METHOD] <path>",
		"api https://example.com/v1/x":     "give a path, not an address",
		"api agents -q novalue":            "--query takes name=value",
		"api agents -H novalue":            "--header takes 'Name: value'",
		"api agents -d {":                  "--data is not valid JSON",
		"api agents --api-url ftp://x":     "must look like http://localhost:8080",
		"api agents --profile nope":        "no profile",
		"api POST agents -f name=x --form": "unknown flag --form",
	} {
		if _, _, err := output(t, strings.Fields(args)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("oac %s: %v", args, err)
		}
	}
}

func TestOpen(t *testing.T) {
	t.Setenv("OAC_CONFIG_DIR", t.TempDir())
	t.Setenv("OAC_API_KEY", "")
	t.Setenv("OAC_CONSOLE_URL", "")
	t.Setenv("OAC_API_URL", "http://oac.example:8080")
	for args, want := range map[string]string{
		"open --print":                                 "http://oac.example:8080/ma\n",
		"open agents --print":                          "http://oac.example:8080/ma/agents\n",
		"open memory_stores --print":                   "http://oac.example:8080/ma/memory-stores\n",
		"open webhook-endpoints --print":               "http://oac.example:8080/ma/webhooks\n",
		"open sessions sess_1 --print":                 "http://oac.example:8080/ma/sessions/sess_1\n",
		"open usage --print --console-url http://c/x/": "http://c/x/usage\n",
	} {
		if out, _, err := output(t, strings.Fields(args)...); err != nil || out != want {
			t.Errorf("oac %s: %q %v", args, out, err)
		}
	}
	saveProfile(t, &profile{APIURL: "http://oac.example:8080", ConsoleURL: "https://console.example/ma", APIKey: "k"})
	if out, _, _ := output(t, "open", "skills", "--print"); out != "https://console.example/ma/skills\n" {
		t.Errorf("the profile's console: %q", out)
	}
	for args, want := range map[string]string{
		"open cluster --print":        "the Console has no page",
		"open agents agent_1 --print": "only a session has a page of its own",
	} {
		if _, _, err := output(t, strings.Fields(args)...); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("oac %s: %v", args, err)
		}
	}
}

// The script completes commands at every depth and the flags of a command, in a real bash.
func TestCompletion(t *testing.T) {
	out, _, err := output(t, "completion", "bash")
	if err != nil || !strings.Contains(out, "complete -o default -F _oac oac") {
		t.Fatalf("%v\n%s", err, out)
	}
	if zsh, _, _ := output(t, "completion", "zsh"); !strings.HasPrefix(zsh, "autoload -U +X compinit") || !strings.HasSuffix(zsh, out) {
		t.Error("the zsh script is not the bash one behind bashcompinit")
	}
	if _, _, err := output(t, "completion", "fish"); err == nil {
		t.Error("fish was accepted")
	}
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	script := filepath.Join(t.TempDir(), "oac.bash")
	os.WriteFile(script, []byte(out), 0o644)
	for line, want := range map[string]string{
		"oac sess":                               "sessions",
		"oac sessions ev":                        "events",
		"oac sessions events ":                   "list send stream",
		"oac agents retrieve agent_1 --ver":      "--version",
		"oac sessions run hello --agent a --env": "--environment",
		"oac prof":                               "profile",
		"oac profile ":                           "list use delete",
		"oac memory-stores memories list m --l":  "--limit",
	} {
		words, _ := json.Marshal(strings.Split(line, " "))
		probe := `source "$1"; COMP_WORDS=(` + strings.NewReplacer("[", "", "]", "", ",", " ").Replace(string(words)) + `); COMP_CWORD=$((${#COMP_WORDS[@]}-1)); _oac; echo "${COMPREPLY[*]}"`
		got, err := exec.Command(bash, "-c", probe, "bash", script).CombinedOutput()
		if err != nil || strings.TrimSpace(string(got)) != want {
			t.Errorf("%q completes to %q, want %q (%v)", line, strings.TrimSpace(string(got)), want, err)
		}
	}
}

// An update replaces a nested object whole on the server. A --field that reaches into
// one is applied to the object as it is saved, so setting config.setup keeps the packages;
// an object stated whole, by --field or --data, is sent as stated and nothing is read.
func TestUpdateFieldInsideAnObjectKeepsTheRest(t *testing.T) {
	f := &fakeServer{answers: map[string]string{
		"GET /v1/environments/env_1":  `{"id":"env_1","name":"python","config":{"type":"cloud","packages":{"pip":["requests"],"apt":["jq"]},"setup":"old","big":12345678901234567890,"env":{"REGION":"cn"}},"metadata":{"team":"blue"}}`,
		"POST /v1/environments/env_1": `{"id":"env_1"}`,
		"GET /v1/agents/agent_1":      `{"id":"agent_1","version":3,"model":{"id":"fast","speed":"standard"},"metadata":{"team":"blue"},"system":"Be brief."}`,
		"POST /v1/agents/agent_1":     `{"id":"agent_1"}`,
	}}
	f.start(t)
	t.Setenv("OAC_CONFIG_DIR", t.TempDir())
	t.Setenv("OAC_API_URL", f.url)
	t.Setenv("OAC_API_KEY", "good-key-1")
	for _, c := range []struct {
		args     string
		requests []string
		body     string
	}{
		{"environments update env_1 -f config.setup=new", []string{"GET /v1/environments/env_1", "POST /v1/environments/env_1"},
			`{"config":{"big":12345678901234567890,"env":{"REGION":"cn"},"packages":{"apt":["jq"],"pip":["requests"]},"setup":"new","type":"cloud"}}`},
		{`environments update env_1 -f config.packages.pip:=["httpx"] -f metadata.owner=me -f description=Python`, []string{"GET /v1/environments/env_1", "POST /v1/environments/env_1"},
			`{"config":{"big":12345678901234567890,"env":{"REGION":"cn"},"packages":{"apt":["jq"],"pip":["httpx"]},"setup":"old","type":"cloud"},"description":"Python","metadata":{"owner":"me","team":"blue"}}`},
		{`environments update env_1 -f config.env.APP_MODE=prod -f config.resources.memory_mib:=2048`, []string{"GET /v1/environments/env_1", "POST /v1/environments/env_1"},
			`{"config":{"big":12345678901234567890,"env":{"APP_MODE":"prod","REGION":"cn"},"packages":{"apt":["jq"],"pip":["requests"]},"resources":{"memory_mib":2048},"setup":"old","type":"cloud"}}`},
		{`environments update env_1 -f config:={"type":"cloud"} -f config.setup=only`, []string{"POST /v1/environments/env_1"}, `{"config":{"setup":"only","type":"cloud"}}`},
		{`environments update env_1 -d {"config":{"type":"cloud"}} -f config.setup=only`, []string{"POST /v1/environments/env_1"}, `{"config":{"setup":"only","type":"cloud"}}`},
		{"environments update env_1 -f description=Python", []string{"POST /v1/environments/env_1"}, `{"description":"Python"}`},
		{"environments update env_1 -f networking.type=limited", []string{"GET /v1/environments/env_1", "POST /v1/environments/env_1"}, `{"networking":{"type":"limited"}}`},
		{"agents update agent_1 -f model.speed=fast -f metadata.owner=me", []string{"GET /v1/agents/agent_1", "POST /v1/agents/agent_1"},
			`{"metadata":{"owner":"me","team":"blue"},"model":{"id":"fast","speed":"fast"}}`},
	} {
		f.requests, f.bodies = nil, nil
		if _, _, err := output(t, strings.Fields(c.args)...); err != nil {
			t.Errorf("oac %s: %v", c.args, err)
			continue
		}
		if !slices.Equal(f.requests, c.requests) || f.bodies[len(f.bodies)-1] != c.body {
			t.Errorf("oac %s:\nrequests %v, want %v\nbody %s\nwant %s", c.args, f.requests, c.requests, f.bodies[len(f.bodies)-1], c.body)
		}
	}
}
