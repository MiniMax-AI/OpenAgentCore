package main

// What every resource command shares: reading arguments, building the request body,
// running one operation of the table in ops.go, and printing the answer.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// flagSpec is one flag of a command. A flag without arg is a switch.
type flagSpec struct {
	name  string
	short string
	arg   string
	multi bool
	help  string
}

func (f flagSpec) usage() string {
	s := "--" + f.name
	if f.short != "" {
		s = "-" + f.short + ", " + s
	}
	if f.arg != "" {
		s += " <" + f.arg + ">"
	}
	return s
}

// parsed is a command line taken apart: flag values by name, and the other arguments.
type parsed struct {
	values map[string][]string
	args   []string
	help   bool
}

func (p *parsed) all(name string) []string {
	if p == nil {
		return nil
	}
	return p.values[name]
}

func (p *parsed) get(name string) string {
	if v := p.all(name); len(v) > 0 {
		return v[len(v)-1]
	}
	return ""
}

func (p *parsed) has(name string) bool { return len(p.all(name)) > 0 }

// parseArgs reads flags wherever they stand: --name value, --name=value, -n value.
// Everything after "--" is an argument, and so is a lone "-".
func parseArgs(cmd string, specs []flagSpec, argv []string) (*parsed, error) {
	in := &parsed{values: map[string][]string{}}
	fail := func(format string, a ...any) (*parsed, error) {
		return in, fmt.Errorf(format+". `oac %s --help` lists the flags", append(a, cmd)...)
	}
	for i := 0; i < len(argv); i++ {
		arg := argv[i]
		switch {
		case arg == "--":
			in.args = append(in.args, argv[i+1:]...)
			return in, nil
		case arg == "-h" || arg == "--help":
			in.help = true
			continue
		case arg == "-" || !strings.HasPrefix(arg, "-"):
			in.args = append(in.args, arg)
			continue
		}
		name, value, inline := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		at := slices.IndexFunc(specs, func(f flagSpec) bool {
			if strings.HasPrefix(arg, "--") {
				return f.name == name
			}
			return f.short == name
		})
		if at < 0 {
			return fail("unknown flag %s", strings.SplitN(arg, "=", 2)[0])
		}
		spec := specs[at]
		switch {
		case spec.arg == "" && inline:
			return fail("--%s takes no value", spec.name)
		case spec.arg == "":
			value = "true"
		case !inline && i+1 >= len(argv):
			return fail("--%s needs a value", spec.name)
		case !inline:
			i++
			value = argv[i]
		}
		if !spec.multi && in.has(spec.name) {
			return fail("--%s is given twice", spec.name)
		}
		in.values[spec.name] = append(in.values[spec.name], value)
	}
	return in, nil
}

// orHelp ends a command that failed to parse or was asked for its help.
func orHelp(err error, in *parsed, help string) error {
	if err == nil && in.help {
		fmt.Fprintln(stdout, help)
	}
	return err
}

// readJSONArg reads a JSON value given in place, in @file, or on stdin as @-.
func readJSONArg(raw string) ([]byte, error) {
	data, source := []byte(raw), "--data"
	switch {
	case raw == "@-":
		source = "stdin"
		var err error
		if data, err = io.ReadAll(stdin); err != nil {
			return nil, err
		}
	case strings.HasPrefix(raw, "@"):
		source = raw[1:]
		var err error
		if data, err = os.ReadFile(source); err != nil {
			return nil, err
		}
	}
	if !json.Valid(data) {
		return nil, fmt.Errorf("%s is not valid JSON", source)
	}
	return data, nil
}

// setField applies one --field to the body: key=value sets a string, key:=json any JSON
// value, and a dotted key reaches into nested objects, making them as needed.
func setField(body map[string]any, assignment string) error {
	eq := strings.Index(assignment, "=")
	if eq <= 0 || assignment == ":=" {
		return fmt.Errorf("--field takes key=value or key:=json, got %q", assignment)
	}
	key, text := assignment[:eq], assignment[eq+1:]
	var value any = text
	if strings.HasSuffix(key, ":") {
		key = key[:len(key)-1]
		dec := json.NewDecoder(strings.NewReader(text))
		dec.UseNumber()
		if err := dec.Decode(&value); err != nil || dec.More() {
			return fmt.Errorf("--field %s:= needs a JSON value; for plain text write %s=%s", key, key, text)
		}
	}
	parts := strings.Split(key, ".")
	if slices.Contains(parts, "") {
		return fmt.Errorf("--field: %q is not a key", key)
	}
	for _, part := range parts[:len(parts)-1] {
		next, ok := body[part].(map[string]any)
		if !ok {
			next = map[string]any{}
			body[part] = next
		}
		body = next
	}
	body[parts[len(parts)-1]] = value
	return nil
}

// buildBody makes the JSON body from --data and --field; nil when neither is given.
// --data alone is sent as written. saved, when the command has one, is the thing as it
// is now: a field that reaches into an object the body does not state starts from the
// saved object, because the server replaces such an object whole.
func buildBody(in *parsed, saved func() (map[string]any, error)) ([]byte, error) {
	var base []byte
	if in.has("data") {
		var err error
		if base, err = readJSONArg(in.get("data")); err != nil {
			return nil, err
		}
	}
	fields := in.all("field")
	if len(fields) == 0 {
		return base, nil
	}
	body := map[string]any{}
	if base != nil {
		dec := json.NewDecoder(bytes.NewReader(base))
		dec.UseNumber()
		if err := dec.Decode(&body); err != nil || body == nil {
			return nil, errors.New("--field needs --data to be a JSON object")
		}
	}
	var now map[string]any
	for _, f := range fields {
		top, _, nested := strings.Cut(f[:max(strings.Index(f, "="), 0)], ".")
		if _, stated := body[top]; nested && !stated && saved != nil {
			if now == nil {
				var err error
				if now, err = saved(); err != nil {
					return nil, err
				}
			}
			if object, ok := now[top].(map[string]any); ok {
				body[top] = object
			}
		}
		if err := setField(body, f); err != nil {
			return nil, err
		}
	}
	return json.Marshal(body)
}

var bodyFlags = []flagSpec{
	{name: "data", short: "d", arg: "json|@file|@-", help: "The JSON body"},
	{name: "field", short: "f", arg: "key=value", multi: true, help: "Set one body field; key:=json for other than text, a.b for nesting. Repeatable."},
}

func prettyJSON(v any) error {
	enc := json.NewEncoder(stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// printRaw prints the server's JSON indented, keys in the order the server gave them.
func printRaw(raw []byte) {
	var buf bytes.Buffer
	if json.Indent(&buf, bytes.TrimSpace(raw), "", "  ") != nil {
		buf.Reset()
		buf.Write(bytes.TrimSpace(raw))
	}
	if buf.Len() > 0 {
		fmt.Fprintln(stdout, buf.String())
	}
}

const maxCell = 60

// cell is a value as a table shows it. A time the API gives in milliseconds reads like
// the ones it gives as text.
func cell(key string, v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "-", true
	case string:
		if r := []rune(x); len(r) > maxCell {
			return string(r[:maxCell-1]) + "…", true
		} else if x == "" {
			return "-", true
		}
		return x, true
	case bool:
		return fmt.Sprint(x), true
	case json.Number:
		if ms, err := x.Int64(); err == nil && strings.HasSuffix(key, "_at") {
			if ms == 0 {
				return "-", true
			}
			return time.UnixMilli(ms).UTC().Format(time.RFC3339), true
		}
		return x.String(), true
	}
	return "", false
}

func printTable(columns []string, rows []map[string]any) {
	lines := make([][]string, 0, len(rows)+1)
	head := make([]string, len(columns))
	for i, c := range columns {
		if head[i] = strings.ToUpper(c); c == "current" {
			head[i] = ""
		}
	}
	lines = append(lines, head)
	for _, row := range rows {
		line := make([]string, len(columns))
		for i, c := range columns {
			if s, ok := cell(c, row[c]); ok {
				line[i] = s
			} else {
				line[i] = "-"
			}
			if c == "current" && line[i] == "-" {
				line[i] = ""
			}
		}
		lines = append(lines, line)
	}
	widths := make([]int, len(columns))
	for _, line := range lines {
		for i, s := range line {
			widths[i] = max(widths[i], len([]rune(s)))
		}
	}
	for _, line := range lines {
		var b strings.Builder
		for i, s := range line {
			b.WriteString(s)
			if i < len(line)-1 {
				b.WriteString(strings.Repeat(" ", widths[i]-len([]rune(s))+2))
			}
		}
		fmt.Fprintln(stdout, strings.TrimRight(b.String(), " "))
	}
}

var (
	nameKeys  = []string{"name", "display_name", "title", "filename", "email", "url"}
	stateKeys = []string{"status", "state", "role"}
)

// defaultColumns picks what a list shows: the id, the first name-like and the first
// state-like field that any item has, then version and times.
func defaultColumns(items []map[string]any) []string {
	present := func(key string) bool {
		return slices.ContainsFunc(items, func(item map[string]any) bool {
			v, there := item[key]
			_, scalar := cell(key, v)
			return there && scalar
		})
	}
	var cols []string
	add := func(keys ...string) {
		if at := slices.IndexFunc(keys, present); at >= 0 {
			cols = append(cols, keys[at])
		}
	}
	add("id")
	add(nameKeys...)
	add(stateKeys...)
	add("version")
	add("created_at")
	add("updated_at")
	return cols
}

type page struct {
	Data     []json.RawMessage `json:"data"`
	NextPage *string           `json:"next_page"`
	HasMore  bool              `json:"has_more"`
	LastID   string            `json:"last_id"`
}

// printAnswer prints a list as a table and anything else as JSON; asJSON prints JSON
// always. canPage says the command has --all to offer when there is more.
func printAnswer(raw []byte, asJSON bool, columns []string, canPage bool) {
	var p page
	var items []map[string]any
	isList := !asJSON && json.Unmarshal(raw, &p) == nil && p.Data != nil
	for _, item := range p.Data {
		var row map[string]any
		dec := json.NewDecoder(bytes.NewReader(item))
		dec.UseNumber()
		if dec.Decode(&row) != nil || row == nil {
			isList = false
			break
		}
		items = append(items, row)
	}
	if isList && len(columns) == 0 {
		columns = defaultColumns(items)
		isList = len(items) == 0 || slices.Contains(columns, "id")
	}
	switch {
	case !isList:
		printRaw(raw)
	case len(items) == 0:
		fmt.Fprintln(stderr, "No results.")
	default:
		printTable(columns, items)
		if canPage && (p.NextPage != nil || p.HasMore) {
			fmt.Fprintln(stderr, "More results: add --all, or --json to see the cursor.")
		}
	}
}

var pathParam = regexp.MustCompile(`\{([a-z_]+)\}`)

// flagName is the flag of a query parameter: created_at[gte] is --created-at-gte.
func flagName(param string) string {
	return strings.NewReplacer("_", "-", "[", "-", "]", "").Replace(strings.TrimRight(param, "?*"))
}

var paramHelp = map[string]string{
	"limit":            "Page size",
	"page":             "Cursor of the page to read: next_page of the one before",
	"include_archived": "Also list archived ones",
	"after_seq":        "Only events after this sequence number",
	"version":          "A version in place of the latest",
	"types":            "Only events of this type. Repeatable.",
	"order":            "asc or desc",
	"start":            "RFC 3339 time or milliseconds",
	"end":              "RFC 3339 time or milliseconds",
	"view":             "basic or full",
	"event_deltas":     "Also send this type piece by piece as it is written: agent.message or agent.thinking. Repeatable.",
}

func (o *op) params() []string {
	var names []string
	for _, m := range pathParam.FindAllStringSubmatch(o.path, -1) {
		names = append(names, m[1])
	}
	return names
}

func (o *op) write() bool { return o.method != "GET" }

func (o *op) pages() string {
	for _, cursor := range []string{"page", "after_id"} {
		if slices.Contains(o.query, cursor) {
			return cursor
		}
	}
	return ""
}

func (o *op) flags() []flagSpec {
	var specs []flagSpec
	for _, q := range o.query {
		spec := flagSpec{name: flagName(q), arg: "value", multi: strings.HasSuffix(q, "*"), help: paramHelp[strings.TrimRight(q, "?*")]}
		if strings.HasSuffix(q, "?") {
			spec.arg = ""
		}
		specs = append(specs, spec)
	}
	for _, ref := range o.refs {
		specs = append(specs, flagSpec{name: ref, arg: "name|id", help: "Read it from this " + ref + " of the space, as it is now"})
	}
	for _, field := range o.set {
		specs = append(specs, flagSpec{name: flagName(field), arg: "value", help: "The same as -f " + field + "=<value>"})
	}
	switch o.body {
	case "json":
		specs = append(specs, bodyFlags...)
	case "file", "files":
		specs = append(specs, flagSpec{name: "form", arg: "name=value", multi: true, help: "Another form field. Repeatable."})
	}
	if o.pages() != "" {
		specs = append(specs, flagSpec{name: "all", help: "Read every page"})
	}
	if o.kind == "bytes" {
		specs = append(specs, flagSpec{name: "output", short: "o", arg: "file", help: "Where to save it (default: its own name, here)"})
	}
	if o.kind == "document" {
		specs = append(specs, flagSpec{name: "output", short: "o", arg: "file", help: "Where to save it (default: printed)"})
	}
	if o.follow {
		if o.write() {
			specs = append(specs, flagSpec{name: "force", help: "Build everything again, reusing nothing of earlier builds"})
		}
		specs = append(specs, flagSpec{name: "follow", help: "Print the log as it grows, until the build ends; exit status 1 if it failed"})
	}
	if o.link {
		specs = append(specs, flagSpec{name: "no-wait", help: "Print the link and return"})
	}
	if o.write() {
		specs = append(specs, flagSpec{name: "idempotency-key", arg: "value", help: "Sent again with the same key, the request is not done twice"})
	}
	return specs
}

func flagLines(specs []flagSpec) string {
	width := 0
	for _, f := range specs {
		width = max(width, len(f.usage()))
	}
	var b strings.Builder
	for _, f := range specs {
		fmt.Fprintf(&b, "  %s\n", strings.TrimRight(fmt.Sprintf("%-*s  %s", width, f.usage(), f.help), " "))
	}
	return b.String()
}

func (o *op) usage() string {
	s := "oac " + o.cmd
	for _, p := range o.params() {
		s += " <" + p + ">"
	}
	switch o.body {
	case "file", "files":
		s += " <path>..."
	case "document":
		s += " <file|->"
	}
	return s
}

func (o *op) help() string {
	var b strings.Builder
	fmt.Fprintf(&b, "Usage: %s [flags]\n\n%s\n%s /v1%s\n", o.usage(), o.about, o.method, o.path)
	specs := o.flags()
	if o.kind == "" && o.method == "GET" && (strings.HasSuffix(o.cmd, " list") || o.columns != "") {
		specs = append(specs, flagSpec{name: "json", help: "Print JSON, not a table"})
	}
	if len(specs) > 0 {
		fmt.Fprintf(&b, "\nFlags:\n%s", flagLines(specs))
	}
	fmt.Fprintf(&b, "\nExample:\n  %s\n\nConnection flags: oac --help", o.sample())
	return b.String()
}

// sampleIDs are what ids look like, for the example in a command's help.
var sampleIDs = map[string]string{
	"agent_id": "agent_7c1f04be92aa", "environment_id": "env_52d1c0a9e3b7", "session_id": "sess_6625f6cacf12",
	"build_id": "envb_0b9e6a41d2f3", "resource_id": "sesrsc_41c8e7a0b6d2", "thread_id": "main", "outcome_id": "outc_3e7a9c10f5b2",
	"skill_id": "skill_9a4e1b7c03d5", "version": "1", "file_id": "file_c2b7e9140a6f", "vault_id": "vlt_18f3a6c9d0e2",
	"credential_id": "vcrd_5d0b3e8a71c4", "client_id": "vocr_7e2a9b4c1d06", "memory_store_id": "memstore_a91c3f5e7b20",
	"memory_id": "mem_4f6b0d2a8c1e", "memory_version_id": "memver_8c2e4a6b0d1f", "model_id": "fast", "model_config_id": "fast",
	"webhook_endpoint_id": "whk_3b5d7f9a1c2e", "automation_id": "auto_6d8f0a2c4e1b", "run_id": "run_0a2c4e6b8d1f",
	"group_id": "grp_2e4a6c8b0d1f", "user_id": "usr_9b1d3f5a7c2e", "api_key_id": "key_5a7c9e1b3d2f",
	"connect_id": "acon_4c6e8a0b2d1f", "template_id": "tmpl_2b6d0f4a8c1e",
}

func (o *op) sample() string {
	s := "oac " + o.cmd
	for _, p := range o.params() {
		s += " " + firstOf(sampleIDs[p], "<"+p+">")
	}
	if o.example != "" {
		s += " " + o.example
	}
	return s
}

// runOp runs one operation of the table with the arguments after its name.
func runOp(o *op, argv []string) error {
	in, err := parseArgs(o.cmd, append(append(o.flags(), flagSpec{name: "json"}), connFlags...), argv)
	if err != nil || in.help {
		return orHelp(err, in, o.help())
	}
	params := o.params()
	uploads := o.body == "file" || o.body == "files"
	document := ""
	if o.body == "document" && len(in.args) == len(params)+1 {
		document, in.args = in.args[len(params)], in.args[:len(params)]
	}
	switch {
	case len(in.args) < len(params):
		return fmt.Errorf("missing <%s>. Usage: %s", params[len(in.args)], o.usage())
	case len(in.args) > len(params) && !uploads:
		return fmt.Errorf("unexpected argument %q. Usage: %s", in.args[len(params)], o.usage())
	case uploads && len(in.args) == len(params):
		return fmt.Errorf("nothing to upload. Usage: %s", o.usage())
	case o.body == "document" && document == "":
		return fmt.Errorf("missing the file. Usage: %s", o.usage())
	}
	query := url.Values{}
	for _, q := range o.query {
		for _, v := range in.all(flagName(q)) {
			query.Add(strings.TrimRight(q, "?*"), v)
		}
	}
	header := http.Header{}
	if key := in.get("idempotency-key"); key != "" {
		header.Set("Idempotency-Key", key)
	}
	c, err := connect(in)
	if err != nil {
		return err
	}
	if o.account && c.token == "" {
		return fmt.Errorf("`oac %s` needs an account, and this is an API key. Sign in with: oac login --email <email>", o.cmd)
	}
	if o.named != "" {
		if in.args[0], err = c.idOf(o.named, in.args[0]); err != nil {
			return err
		}
	}
	path := "/v1" + o.path
	for i, p := range params {
		path = strings.Replace(path, "{"+p+"}", url.PathEscape(in.args[i]), 1)
	}
	target := func() string {
		if len(query) == 0 {
			return path
		}
		return path + "?" + query.Encode()
	}
	asJSON := in.has("json")
	switch {
	case o.kind == "sse":
		return c.stream(context.Background(), target(), func(ev event) bool {
			fmt.Fprintln(stdout, string(ev.raw))
			return true
		})
	case o.kind == "bytes":
		res, err := c.send(context.Background(), o.method, target(), header, nil)
		if err != nil {
			return err
		}
		defer res.Body.Close()
		if err := check(res); err != nil {
			return err
		}
		return save(res, in.get("output"), strings.Join(in.args, "-"), asJSON)
	case uploads:
		answers, err := upload(c, o, target(), header, in.all("form"), in.args[len(params):])
		if err != nil {
			return err
		}
		if len(answers) == 1 {
			printRaw(answers[0])
			return nil
		}
		raw, _ := json.Marshal(map[string]any{"data": answers})
		printAnswer(raw, asJSON, nil, false)
		return nil
	}
	var body []byte
	switch o.body {
	case "json":
		var saved func() (map[string]any, error)
		if o.merge {
			saved = func() (now map[string]any, err error) {
				raw, err := c.fetch("GET", path, nil, nil)
				if err != nil {
					return nil, err
				}
				dec := json.NewDecoder(bytes.NewReader(raw))
				dec.UseNumber()
				return now, dec.Decode(&now)
			}
		}
		if body, err = buildBody(in, saved); err != nil {
			return err
		}
		if body, err = withFlagFields(c, o, in, body); err != nil {
			return err
		}
		if body == nil {
			body = []byte("{}") // so that the server says which field is missing
		}
	case "document":
		if body, err = readJSONArg("@" + document); err != nil {
			return err
		}
	}
	if o.follow && in.has("force") {
		body = []byte(`{"force":true}`)
	}
	raw, err := c.fetch(o.method, target(), header, body)
	if err != nil {
		return err
	}
	if o.follow && in.has("follow") {
		return followBuild(c, raw)
	}
	if o.link && !asJSON {
		return followLink(c, raw, !in.has("no-wait"))
	}
	if o.next && !asJSON {
		return whatNext(raw)
	}
	if o.kind == "document" {
		return saveDocument(raw, in.get("output"))
	}
	if cursor := o.pages(); cursor != "" && in.has("all") {
		all := []json.RawMessage{}
		for range 1000 {
			var p page
			if err := json.Unmarshal(raw, &p); err != nil {
				return err
			}
			all = append(all, p.Data...)
			next := ""
			if cursor == "page" && p.NextPage != nil {
				next = *p.NextPage
			} else if cursor == "after_id" && p.HasMore {
				next = p.LastID
			}
			if next == "" || len(p.Data) == 0 {
				break
			}
			query.Set(cursor, next)
			if raw, err = c.fetch(o.method, target(), header, nil); err != nil {
				return err
			}
		}
		raw, _ = json.Marshal(map[string]any{"data": all})
	}
	var columns []string
	if o.columns != "" {
		columns = strings.Split(o.columns, ",")
	}
	printAnswer(raw, asJSON, columns, o.pages() != "" && !in.has("all"))
	return nil
}

// buildPoll is how often a followed build is asked for more of its log.
var buildPoll = time.Second

// followBuild prints the log of the build in raw as it grows and returns when the build
// has ended, with an error if it failed.
func followBuild(c *client, raw []byte) error {
	for printed := 0; ; time.Sleep(buildPoll) {
		var b struct {
			ID            string `json:"id"`
			EnvironmentID string `json:"environment_id"`
			Status        string `json:"status"`
			Logs          string `json:"logs"`
			Reason        struct {
				Step    string `json:"step"`
				Message string `json:"message"`
			} `json:"status_reason"`
		}
		if err := json.Unmarshal(raw, &b); err != nil {
			return err
		}
		if len(b.Logs) > printed {
			fmt.Fprint(stdout, b.Logs[printed:])
			printed = len(b.Logs)
		}
		switch b.Status {
		case "ready":
			fmt.Fprintf(stdout, "Build %s is ready.\n", b.ID)
			return nil
		case "error":
			return fmt.Errorf("build %s failed at %s: %s", b.ID, b.Reason.Step, b.Reason.Message)
		}
		var err error
		if raw, err = c.fetch("GET", "/v1/environments/"+url.PathEscape(b.EnvironmentID)+"/builds/"+url.PathEscape(b.ID)+"/logs", nil, nil); err != nil {
			return err
		}
	}
}

// linkPoll is how often a connect link is asked whether it has been used.
var linkPoll = 2 * time.Second

// followLink prints the address of the connect link in raw, which is on the server this
// command talks to, and with wait returns when the link has been used.
func followLink(c *client, raw []byte, wait bool) error {
	var link struct {
		ID          string `json:"id"`
		AgentID     string `json:"agent_id"`
		Path        string `json:"path"`
		Status      string `json:"status"`
		ExpiresAt   string `json:"expires_at"`
		Credentials []struct {
			Name string `json:"name"`
		} `json:"credentials"`
	}
	if err := json.Unmarshal(raw, &link); err != nil {
		return err
	}
	names := make([]string, len(link.Credentials))
	for i, cred := range link.Credentials {
		names[i] = cred.Name
	}
	until := link.ExpiresAt
	if at, err := time.Parse(time.RFC3339, link.ExpiresAt); err == nil {
		until = at.Local().Format("15:04")
	}
	fmt.Fprintf(stdout, "Open this link and enter %s. It works once, until %s:\n\n  %s\n\n", strings.Join(names, ", "), until, strings.TrimRight(c.URL, "/")+link.Path)
	if !wait {
		return nil
	}
	fmt.Fprintln(stdout, "Waiting for it to be used. Ctrl-C stops waiting; the link keeps working.")
	status := "/v1/agents/" + url.PathEscape(link.AgentID) + "/connect/" + url.PathEscape(link.ID)
	for link.Status == "pending" {
		time.Sleep(linkPoll)
		answer, err := c.fetch("GET", status, nil, nil)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(answer, &link); err != nil {
			return err
		}
	}
	if link.Status != "used" {
		return fmt.Errorf("the link expired unused. Make a new one: oac agents connect %s", link.AgentID)
	}
	fmt.Fprintln(stdout, "Connected: the agent's sessions now get these credentials.")
	return nil
}

// fetch makes a request and returns the body of a successful answer.
func (c *client) fetch(method, target string, header http.Header, body []byte) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	res, err := c.send(nil, method, target, header, reader)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if err := check(res); err != nil {
		return nil, err
	}
	return io.ReadAll(res.Body)
}

// save writes a download to a file: the one named, or the name the server gives it in the
// current directory, which is never overwritten.
func save(res *http.Response, output, fallback string, asJSON bool) error {
	name, flags := output, os.O_WRONLY|os.O_CREATE|os.O_TRUNC
	if info, err := os.Stat(output); output == "" || (err == nil && info.IsDir()) {
		_, params, _ := mime.ParseMediaType(res.Header.Get("Content-Disposition"))
		base := filepath.Base(params["filename"])
		if params["filename"] == "" || base == "." || base == string(filepath.Separator) {
			base = fallback
			if strings.Contains(res.Header.Get("Content-Type"), "zip") {
				base += ".zip"
			}
		}
		name, flags = filepath.Join(output, base), os.O_WRONLY|os.O_CREATE|os.O_EXCL
	}
	file, err := os.OpenFile(name, flags, 0o644)
	if errors.Is(err, os.ErrExist) {
		return fmt.Errorf("%s is already there. Name another file with -o", name)
	}
	if err != nil {
		return err
	}
	n, err := io.Copy(file, res.Body)
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if asJSON {
		return prettyJSON(map[string]any{"file": name, "bytes": n})
	}
	fmt.Fprintf(stdout, "Saved %s (%d bytes)\n", name, n)
	return nil
}

type uploadFile struct{ name, path string }

// uploadFiles lists what a path stands for: itself, or every file under a directory, named
// from the directory down.
func uploadFiles(path string, dirs bool) ([]uploadFile, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return []uploadFile{{filepath.Base(path), path}}, nil
	}
	if !dirs {
		return nil, fmt.Errorf("%s is a directory, and this upload takes files", path)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	var files []uploadFile
	err = filepath.WalkDir(abs, func(p string, d os.DirEntry, err error) error {
		switch name := d.Name(); {
		case err != nil:
			return err
		case name == ".git" || name == "node_modules":
			return filepath.SkipDir
		case d.Type().IsRegular() && name != ".DS_Store":
			rel, _ := filepath.Rel(filepath.Dir(abs), p)
			files = append(files, uploadFile{filepath.ToSlash(rel), p})
		}
		return nil
	})
	return files, err
}

// upload sends files as multipart/form-data and returns the answers: one request for all
// of them when the operation takes a package ("files"), one request each when it takes a
// file ("file").
func upload(c *client, o *op, target string, header http.Header, fields, paths []string) ([]json.RawMessage, error) {
	var files []uploadFile
	for _, p := range paths {
		found, err := uploadFiles(p, o.body == "files")
		if err != nil {
			return nil, err
		}
		files = append(files, found...)
	}
	batches := [][]uploadFile{files}
	if o.body == "file" {
		batches = nil
		for _, f := range files {
			batches = append(batches, []uploadFile{f})
		}
	}
	var answers []json.RawMessage
	for _, batch := range batches {
		var buf bytes.Buffer
		form := multipart.NewWriter(&buf)
		for _, entry := range fields {
			name, value, ok := strings.Cut(entry, "=")
			if !ok || name == "" {
				return nil, fmt.Errorf("--form takes name=value, got %q", entry)
			}
			_ = form.WriteField(name, value)
		}
		for _, f := range batch {
			part, err := form.CreateFormFile(o.body, f.name)
			if err != nil {
				return nil, err
			}
			data, err := os.ReadFile(f.path)
			if err != nil {
				return nil, err
			}
			_, _ = part.Write(data)
		}
		_ = form.Close()
		h := header.Clone()
		h.Set("Content-Type", form.FormDataContentType())
		res, err := c.send(context.Background(), o.method, target, h, &buf)
		if err != nil {
			return nil, err
		}
		err = check(res)
		raw, readErr := io.ReadAll(res.Body)
		res.Body.Close()
		if err = errors.Join(err, readErr); err != nil {
			return nil, err
		}
		answers = append(answers, raw)
	}
	return answers, nil
}

// resourceCommand finds the operation the words name and runs it; words that name several
// get the list of them.
func resourceCommand(first string, rest []string) error {
	words := []string{strings.ReplaceAll(first, "_", "-")}
	for _, w := range rest {
		if strings.HasPrefix(w, "-") {
			break
		}
		words = append(words, strings.ReplaceAll(w, "_", "-"))
	}
	for n := len(words); n > 0; n-- {
		name := strings.Join(words[:n], " ")
		if name == "sessions run" {
			return sessionsRun(rest[n-1:])
		}
		if at := slices.IndexFunc(ops, func(o op) bool { return o.cmd == name }); at >= 0 {
			return runOp(&ops[at], rest[n-1:])
		}
		if list := commandList(name); list != "" {
			if n == len(words) {
				// Asked for by name, with or without --help, it is the answer; otherwise the
				// words after it name nothing.
				fmt.Fprint(stdout, list)
				return nil
			}
			return fmt.Errorf("unknown command %q. %s", strings.Join(words, " "), strings.TrimSpace(list))
		}
	}
	return fmt.Errorf("unknown command %q. `oac --help` lists the commands", first)
}

// commandList is the help of a resource, or of a group under one: its commands.
func commandList(prefix string) string {
	type line struct{ name, about string }
	var lines []line
	for _, o := range ops {
		if rest, ok := strings.CutPrefix(o.cmd, prefix+" "); ok {
			lines = append(lines, line{rest, o.about})
		}
	}
	if len(lines) == 0 {
		return ""
	}
	if prefix == "sessions" {
		lines = append([]line{{"run", "Start or continue a session and print what happens"}}, lines...)
	}
	width := 0
	for _, l := range lines {
		width = max(width, len(l.name))
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Usage: oac %s <command> [arguments] [flags]\n\n", prefix)
	for _, l := range lines {
		fmt.Fprintf(&b, "  %-*s  %s\n", width, l.name, l.about)
	}
	fmt.Fprintf(&b, "\n`oac %s <command> --help` shows a command's arguments and flags.\n", prefix)
	return b.String()
}

// resources are the first words of the table, in its order.
func resources() []string {
	var names []string
	for _, o := range ops {
		if r, _, _ := strings.Cut(o.cmd, " "); !slices.Contains(names, r) {
			names = append(names, r)
		}
	}
	return names
}
