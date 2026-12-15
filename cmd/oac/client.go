package main

// The client commands (login, run, send, events, ls, api) talk to a running server over its
// HTTP API. They share the binary with the install commands and nothing else.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"
)

// Tests replace these.
var (
	stdin       io.Reader = os.Stdin
	stdout      io.Writer = os.Stdout
	stderr      io.Writer = os.Stderr
	streamRetry           = time.Second
)

// The server pings an open stream every 15 s; one silent for this long is dead.
const streamSilence = 45 * time.Second

var synopsis = map[string]string{
	"login":  "[--key-stdin] <url>",
	"run":    "[--agent <name|id>] [--env <name|id>] [--title <t>] [--no-wait] [--timeout <dur>] [--json] <task | ->",
	"send":   "[--no-wait] [--timeout <dur>] [--json] <session> <message | ->",
	"events": "[-f] [--json] <session>",
	"ls":     "[--json] [sessions|agents|environments|models]",
	"api":    "<METHOD> <path> [-d <json> | -d @file | -d @-]",

	"feishu add": "[--agent <name|id>] [--env <name|id>] [--app-id <id> [--lark]] [--no-wait] [--json]",
	"feishu ls":  "[--json]",
	"feishu set": "<bot> [--agent <name|id>] [--env <name|id>] [--direct on|off] [--groups on|off] [--enabled on|off]",
	"feishu rm":  "<bot>",
}

func clientCommand(name string, args []string) error {
	err := map[string]func([]string) error{
		"login": login, "run": runTask, "send": sendMessage, "events": showEvents, "ls": list, "api": callAPI, "feishu": feishu,
	}[name](args)
	var he *httpError
	if name != "login" && errors.As(err, &he) && he.status == http.StatusUnauthorized {
		return fmt.Errorf("%w. Run `oac login <url>` again, or check OAC_API_KEY", err)
	}
	return err
}

func newFlags(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: oac %s %s\n", name, synopsis[name])
		fs.PrintDefaults()
	}
	return fs
}

// words parses flags wherever they stand and returns the other arguments, which must number
// between atLeast and atMost: people and agents put a flag after the task as often as before it.
// Everything after "--" is an argument.
func words(fs *flag.FlagSet, args []string, atLeast, atMost int) ([]string, error) {
	var out []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if n := len(args) - len(rest); len(rest) == 0 || (n > 0 && args[n-1] == "--") {
			out = append(out, rest...)
			break
		}
		out, args = append(out, rest[0]), rest[1:]
	}
	if len(out) < atLeast || len(out) > atMost {
		return nil, fmt.Errorf("usage: oac %s %s", fs.Name(), synopsis[fs.Name()])
	}
	return out, nil
}

// orStdin returns the text of a task or message, read from stdin when it is "-".
func orStdin(text string) (string, error) {
	if text == "-" {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return "", err
		}
		text = string(data)
	}
	if strings.TrimSpace(text) == "" {
		return "", errors.New("the message is empty")
	}
	return text, nil
}

// client is a server address and the API key to use there; it is also the config file.
type client struct {
	URL string `json:"url"`
	Key string `json:"api_key"`
	// cookie is the Console sign-in of `oac login`, sent in place of a key to create one.
	cookie string
}

func configPath() (string, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "oac", "config.json"), nil
}

// loadClient reads what `oac login` stored. OAC_URL and OAC_API_KEY win over the file, so a
// script or an agent that has them needs no login.
func loadClient() (*client, error) {
	c := &client{}
	if path, err := configPath(); err == nil {
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, c) != nil {
			return nil, fmt.Errorf("%s is damaged. Run `oac login <url>` again", path)
		}
	}
	if v := os.Getenv("OAC_URL"); v != "" {
		c.URL = v
	}
	if v := os.Getenv("OAC_API_KEY"); v != "" {
		c.Key = v
	}
	if c.URL == "" || c.Key == "" {
		return nil, errors.New("not logged in. Run `oac login <url>`, or set OAC_URL and OAC_API_KEY")
	}
	c.URL = strings.TrimRight(c.URL, "/")
	return c, nil
}

type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }

func (c *client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, body)
	if err != nil {
		return nil, err
	}
	if c.cookie != "" {
		req.Header.Set("Cookie", "oac_session="+c.cookie)
	} else if c.Key != "" {
		req.Header.Set("x-api-key", c.Key)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

// check turns an error response into the message the server gave.
func check(res *http.Response) error {
	if res.StatusCode < 400 {
		return nil
	}
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var e struct {
		Error struct{ Message string }
	}
	if json.Unmarshal(data, &e) != nil || e.Error.Message == "" {
		e.Error.Message = strings.TrimSpace(string(data))
	}
	return &httpError{res.StatusCode, fmt.Sprintf("%s (HTTP %d)", strings.TrimRight(e.Error.Message, "."), res.StatusCode)}
}

// call sends in as JSON, if there is one, and decodes the answer into out, if there is one.
func (c *client) call(method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		data, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach the server: %w", err)
	}
	defer res.Body.Close()
	if err := check(res); err != nil || out == nil {
		return err
	}
	return json.NewDecoder(res.Body).Decode(out)
}

func login(args []string) error {
	fs := newFlags("login")
	keyStdin := fs.Bool("key-stdin", false, "read an API key from stdin instead of asking for email and password")
	arg, err := words(fs, args, 1, 1)
	if err != nil {
		return err
	}
	// The Console address, /ma/ and all, is what people have at hand; the API is at its root.
	u, err := url.Parse(arg[0])
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("the address must look like http://localhost:8080, got %q", arg[0])
	}
	c := &client{URL: u.Scheme + "://" + u.Host}
	if *keyStdin {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return err
		}
		if c.Key = strings.TrimSpace(string(data)); c.Key == "" {
			return errors.New("no API key on stdin")
		}
	} else {
		if stty("-g") != nil {
			return errors.New("there is no terminal to ask for email and password. Pass an API key on stdin with --key-stdin, or set OAC_URL and OAC_API_KEY; the Console creates keys under Account & Keys")
		}
		email, password := askCredentials()
		var signedIn struct{ Token string }
		if err := c.call("POST", "/v1/console/auth/login", map[string]string{"email": email, "password": password}, &signedIn); err != nil {
			return err
		}
		host, _ := os.Hostname()
		var created struct {
			APIKey string `json:"api_key"`
		}
		if err := (&client{URL: c.URL, cookie: signedIn.Token}).call("POST", "/v1/console/api_keys", map[string]string{"name": "oac on " + host}, &created); err != nil {
			return err
		}
		c.Key = created.APIKey
	}
	// A wrong key or address fails here and not on first use.
	if err := c.call("GET", "/v1/agents?limit=1", nil, nil); err != nil {
		return fmt.Errorf("%s did not accept the key: %w", c.URL, err)
	}
	path, err := configPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(c, "", "  ")
	if err := writeFile(path, string(data)+"\n"); err != nil {
		return err
	}
	fmt.Fprintf(stderr, "Logged in to %s. The key is in %s\n", c.URL, path)
	return nil
}

// stty changes the terminal at stdin, and fails when stdin is not one: the standard
// library can neither tell nor turn the echo off.
func stty(arg string) error {
	cmd := exec.Command("stty", arg)
	cmd.Stdin = os.Stdin
	return cmd.Run()
}

func askCredentials() (email, password string) {
	in := bufio.NewReader(os.Stdin)
	fmt.Fprint(os.Stderr, "Email: ")
	email, _ = in.ReadString('\n')
	fmt.Fprint(os.Stderr, "Password: ")
	// Ctrl-C at the prompt must not leave the terminal without echo.
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt)
	go func() {
		<-interrupted
		_ = stty("echo")
		os.Exit(130)
	}()
	_ = stty("-echo")
	password, _ = in.ReadString('\n')
	_ = stty("echo")
	signal.Stop(interrupted)
	fmt.Fprintln(os.Stderr)
	return strings.TrimSpace(email), strings.TrimRight(password, "\r\n")
}

// event is a session event, reduced to what the commands print.
type event struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	ProcessedAt string `json:"processed_at"`
	Content     []struct {
		Text string `json:"text"`
	} `json:"content"`
	Name       string         `json:"name"`
	Input      map[string]any `json:"input"`
	IsError    bool           `json:"is_error"`
	Result     string         `json:"result"`
	StopReason *struct {
		Type     string   `json:"type"`
		EventIDs []string `json:"event_ids"`
	} `json:"stop_reason"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
	raw json.RawMessage
}

func (e *event) UnmarshalJSON(data []byte) error {
	type fields event
	e.raw = append(json.RawMessage(nil), data...)
	return json.Unmarshal(data, (*fields)(e))
}

func (e event) text() string {
	var b strings.Builder
	for _, block := range e.Content {
		b.WriteString(block.Text)
	}
	return b.String()
}

// short is the event on one line: the command of a tool call, the reason of a stop, the
// message of an error, the answer to a permission request, or the start of its text.
func (e event) short() string {
	s := e.text()
	switch {
	case e.Name != "":
		s, _ = e.Input["command"].(string)
		if s == "" {
			data, _ := json.Marshal(e.Input)
			s = string(data)
		}
		s = e.Name + ": " + s
	case e.StopReason != nil:
		s = e.StopReason.Type
	case e.Error != nil:
		s = e.Error.Message
	case e.IsError:
		s = "error: " + s
	case e.Result != "":
		s = e.Result
	}
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > 120 {
		return string(r[:120]) + "…"
	}
	return string(r)
}

// stream calls fn with each event of the session after afterSeq, in order, until fn returns
// false or ctx ends. When the connection drops it reconnects and asks for what follows the
// last event it delivered, so none is missed and none comes twice.
func (c *client) stream(ctx context.Context, session string, afterSeq int64, fn func(event) bool) error {
	last := ""
	connect := func() (done bool, err error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		req, err := c.newRequest(ctx, "GET", "/v1/sessions/"+url.PathEscape(session)+"/events/stream?after_seq="+strconv.FormatInt(afterSeq, 10), nil)
		if err != nil {
			return true, err
		}
		if last != "" {
			req.Header.Set("Last-Event-ID", last)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			return false, err
		}
		defer res.Body.Close()
		if err := check(res); err != nil {
			// A request the server refuses is refused again; one it could not serve may work later.
			return res.StatusCode < 500 && res.StatusCode != http.StatusTooManyRequests, err
		}
		silence := time.AfterFunc(streamSilence, cancel)
		defer silence.Stop()
		lines := bufio.NewScanner(res.Body)
		lines.Buffer(nil, 64<<20) // one event is one line, and a tool result can be long
		for lines.Scan() {
			silence.Reset(streamSilence)
			data, ok := strings.CutPrefix(lines.Text(), "data:")
			var ev event
			if !ok || json.Unmarshal([]byte(data), &ev) != nil || ev.ID == "" {
				continue // a ping, or a line that is not the event itself
			}
			last = ev.ID
			if !fn(ev) {
				return true, nil
			}
		}
		return false, lines.Err()
	}
	for wait := streamRetry; ; wait = min(2*wait, 15*streamRetry) {
		before := last
		done, err := connect()
		if done {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if last != before {
			wait = streamRetry
		}
		if err == nil {
			err = errors.New("closed by the server")
		}
		fmt.Fprintf(stderr, "the event stream dropped (%v); reconnecting\n", err)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// turn is what `run` and `send` report with --json.
type turn struct {
	SessionID  string `json:"session_id"`
	Status     string `json:"status"`
	StopReason string `json:"stop_reason"`
	Reply      string `json:"reply"`
	Error      string `json:"error,omitempty"`
}

type turnFlags struct {
	noWait, json *bool
	timeout      *time.Duration
}

func addTurnFlags(fs *flag.FlagSet) turnFlags {
	return turnFlags{
		noWait:  fs.Bool("no-wait", false, "return once the message is sent"),
		json:    fs.Bool("json", false, `print one object {"session_id","status","stop_reason","reply"} instead of the reply`),
		timeout: fs.Duration("timeout", 30*time.Minute, "stop waiting after this long; 0 waits without limit"),
	}
}

// finish waits for the turn that the event `own` started, or the session's first when own
// is empty, and prints its result. afterSeq is where to start reading.
func (f turnFlags) finish(c *client, session string, afterSeq int64, own string) error {
	t := &turn{SessionID: session, Status: "running"}
	var err error
	if !*f.noWait {
		ctx, cancel := context.Background(), context.CancelFunc(func() {})
		if *f.timeout > 0 {
			ctx, cancel = context.WithTimeout(ctx, *f.timeout)
		}
		defer cancel()
		if err = c.follow(ctx, t, afterSeq, own, !*f.json); errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("no end of the turn after %s; the session goes on without this command. `oac events -f %s` follows it", *f.timeout, session)
		}
	}
	if err != nil {
		t.Error = err.Error()
	}
	if *f.json {
		return errors.Join(json.NewEncoder(stdout).Encode(t), err)
	}
	return err
}

// follow reads the session until the turn ends: tool calls go to stderr, the agent's
// messages into t and, with live, to stdout as they come. A message sent to a running
// session joins that turn behind events already under way, so everything up to the
// message itself (own) is skipped. A turn that did not end normally is an error that says
// what to do.
func (c *client) follow(ctx context.Context, t *turn, afterSeq int64, own string, live bool) error {
	tools := map[string]event{}
	var replies, waitingOn []string
	failure := "the turn failed"
	err := c.stream(ctx, t.SessionID, afterSeq, func(ev event) bool {
		if own != "" {
			if ev.ID == own {
				own = ""
			}
			return true
		}
		switch ev.Type {
		case "agent.message":
			replies = append(replies, ev.text())
			if live {
				fmt.Fprintln(stdout, ev.text())
			}
		case "agent.tool_use", "agent.mcp_tool_use", "agent.custom_tool_use":
			tools[ev.ID] = ev
			fmt.Fprintln(stderr, ev.short())
		case "session.error":
			failure = ev.short()
		case "session.status_idle":
			t.Status, t.StopReason = "idle", "end_turn"
			if ev.StopReason != nil {
				t.StopReason, waitingOn = ev.StopReason.Type, ev.StopReason.EventIDs
			}
			return false
		}
		return true
	})
	t.Reply = strings.Join(replies, "\n")
	if err != nil {
		return err
	}
	switch t.StopReason {
	case "end_turn":
		// A session archived or deleted in mid-turn ends it with end_turn like any other;
		// only the session itself says what happened.
		var s struct{ Status string }
		var he *httpError
		if err := c.call("GET", "/v1/sessions/"+url.PathEscape(t.SessionID), nil, &s); s.Status == "terminated" || (errors.As(err, &he) && he.status == http.StatusNotFound) {
			t.Status = "terminated"
			return errors.New("the session was archived or deleted, which ends its turn. Start a new one with `oac run`")
		}
		return nil
	case "requires_action":
		return waiting(t.SessionID, waitingOn, tools)
	case "retries_exhausted":
		return fmt.Errorf("the session stopped on an error: %s. `oac events %s` shows what led to it", failure, t.SessionID)
	}
	return fmt.Errorf("the turn stopped early (%s). `oac send %s <message>` continues the session", t.StopReason, t.SessionID)
}

// waiting says which tool calls an idle session waits on and gives the command that
// answers them.
func waiting(session string, ids []string, tools map[string]event) error {
	var what, answers []string
	deny := ""
	for _, id := range ids {
		tool, seen := tools[id]
		switch {
		case !seen:
			what = append(what, "event "+id)
		case tool.Type == "agent.custom_tool_use":
			what = append(what, "the result of "+tool.short())
			answers = append(answers, fmt.Sprintf(`{"type":"user.custom_tool_result","custom_tool_use_id":%q,"content":[{"type":"text","text":"<result>"}]}`, id))
		default:
			what = append(what, "permission for "+tool.short())
			answers = append(answers, fmt.Sprintf(`{"type":"user.tool_confirmation","tool_use_id":%q,"result":"allow"}`, id))
			deny = ` ("deny" in place of "allow" refuses)`
		}
	}
	msg := "the session is waiting for " + strings.Join(what, ", and ")
	if len(answers) == 0 {
		return fmt.Errorf("%s. `oac events %s` shows them", msg, session)
	}
	return fmt.Errorf("%s. Answer with: oac api POST /v1/sessions/%s/events -d '{\"events\":[%s]}'%s, then `oac events -f %s` shows the rest",
		msg, session, strings.Join(answers, ","), deny, session)
}

func userMessage(text string) map[string]any {
	return map[string]any{"type": "user.message", "content": []map[string]string{{"type": "text", "text": text}}}
}

func runTask(args []string) error {
	fs := newFlags("run")
	agent := fs.String("agent", "", "agent name or id (default: the only agent)")
	env := fs.String("env", "", "environment name or id (default: the only environment)")
	title := fs.String("title", "", "title of the session")
	wait := addTurnFlags(fs)
	arg, err := words(fs, args, 1, 1)
	if err != nil {
		return err
	}
	task, err := orStdin(arg[0])
	if err != nil {
		return err
	}
	c, err := loadClient()
	if err != nil {
		return err
	}
	body := map[string]any{"initial_events": []any{userMessage(task)}}
	if body["agent"], err = c.pick("agent", "agent", *agent); err != nil {
		return err
	}
	if body["environment_id"], err = c.pick("environment", "env", *env); err != nil {
		return err
	}
	if *title != "" {
		body["title"] = *title
	}
	var session struct{ ID string }
	if err := c.call("POST", "/v1/sessions", body, &session); err != nil {
		return err
	}
	fmt.Fprintln(stderr, "session", session.ID)
	if *wait.noWait && !*wait.json {
		fmt.Fprintln(stdout, session.ID)
	}
	return wait.finish(c, session.ID, 0, "")
}

// pick returns the id of the agent or environment called want, by name or id, or of the
// only one there is when want is empty.
func (c *client) pick(kind, flagName, want string) (string, error) {
	var res struct {
		Data []struct {
			ID, Name   string
			ArchivedAt *string `json:"archived_at"`
		}
	}
	if err := c.call("GET", "/v1/"+kind+"s?limit=100", nil, &res); err != nil {
		return "", err
	}
	var ids, choices []string
	for _, x := range res.Data {
		if x.ArchivedAt != nil {
			continue
		}
		if want != "" && (x.ID == want || x.Name == want) {
			return x.ID, nil
		}
		ids, choices = append(ids, x.ID), append(choices, "\n  "+x.ID+"  "+x.Name)
	}
	switch {
	case len(ids) == 0:
		return "", fmt.Errorf("this workspace has no %s. Create one in the Console at %s/ma/ or with `oac api POST /v1/%ss`", kind, c.URL, kind)
	case want != "":
		return "", fmt.Errorf("no %s is called %q. Pass one of these to --%s:%s", kind, want, flagName, strings.Join(choices, ""))
	case len(ids) > 1:
		return "", fmt.Errorf("this workspace has %d %ss. Pass one of these to --%s, by name or id:%s", len(ids), kind, flagName, strings.Join(choices, ""))
	}
	return ids[0], nil
}

func sendMessage(args []string) error {
	fs := newFlags("send")
	wait := addTurnFlags(fs)
	arg, err := words(fs, args, 2, 2)
	if err != nil {
		return err
	}
	text, err := orStdin(arg[1])
	if err != nil {
		return err
	}
	c, err := loadClient()
	if err != nil {
		return err
	}
	var sent struct{ Data []event }
	if err := c.call("POST", "/v1/sessions/"+url.PathEscape(arg[0])+"/events", map[string]any{"events": []any{userMessage(text)}}, &sent); err != nil {
		return err
	}
	if len(sent.Data) == 0 {
		return errors.New("the server accepted the message but did not return it")
	}
	// The message is sevt_<n>, the nth entry of the session's log, and nothing before it
	// belongs to its turn. An id of another form reads the session from the start.
	n, _ := strconv.ParseInt(strings.TrimPrefix(sent.Data[0].ID, "sevt_"), 10, 64)
	return wait.finish(c, arg[0], max(n-1, 0), sent.Data[0].ID)
}

func showEvents(args []string) error {
	fs := newFlags("events")
	follow := fs.Bool("f", false, "keep following until interrupted")
	asJSON := fs.Bool("json", false, "print each event as one line of JSON, in full")
	arg, err := words(fs, args, 1, 1)
	if err != nil {
		return err
	}
	c, err := loadClient()
	if err != nil {
		return err
	}
	show := func(ev event) bool {
		if *asJSON {
			fmt.Fprintln(stdout, string(ev.raw))
			return true
		}
		at := "        " // a message the session has not taken up yet has no time
		if t, err := time.Parse(time.RFC3339, ev.ProcessedAt); err == nil {
			at = t.Local().Format("15:04:05")
		}
		fmt.Fprintln(stdout, strings.TrimRight(fmt.Sprintf("%s  %-24s %s", at, ev.Type, ev.short()), " "))
		return true
	}
	if *follow {
		return c.stream(context.Background(), arg[0], 0, show)
	}
	path := "/v1/sessions/" + url.PathEscape(arg[0]) + "/events?limit=1000"
	for page := ""; ; {
		var res struct {
			Data     []event
			NextPage *string `json:"next_page"`
		}
		if err := c.call("GET", path+page, nil, &res); err != nil {
			return err
		}
		for _, ev := range res.Data {
			show(ev)
		}
		if res.NextPage == nil {
			return nil
		}
		page = "&page=" + url.QueryEscape(*res.NextPage)
	}
}

func list(args []string) error {
	fs := newFlags("ls")
	asJSON := fs.Bool("json", false, "print the list as the API returns it")
	arg, err := words(fs, args, 0, 1)
	if err != nil {
		return err
	}
	kind := append(arg, "sessions")[0]
	// The server returns the newest first; 20 sessions is what fits a screen.
	path := map[string]string{"sessions": "/v1/sessions?limit=20", "agents": "/v1/agents?limit=100", "environments": "/v1/environments?limit=100", "models": "/v1/model_configs"}[kind]
	if path == "" {
		return fmt.Errorf("usage: oac ls %s", synopsis["ls"])
	}
	c, err := loadClient()
	if err != nil {
		return err
	}
	var res struct{ Data []map[string]any }
	if err := c.call("GET", path, nil, &res); err != nil {
		return err
	}
	if *asJSON {
		return json.NewEncoder(stdout).Encode(res.Data)
	}
	table := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(table, "ID\tNAME\tSTATUS\tUPDATED")
	for _, x := range res.Data {
		id, name, status := x["id"], x["name"], "active"
		switch {
		case kind == "sessions":
			name, status = x["title"], fmt.Sprint(x["status"])
		case kind == "models":
			id, name, status = x["model_alias"], x["upstream_model"], "enabled"
			if x["enabled"] == false {
				status = "disabled"
			}
		case x["archived_at"] != nil:
			status = "archived"
		}
		if name == nil {
			name = "-"
		}
		// The API gives a time as RFC 3339 text, and for models as milliseconds. The models a
		// workspace key lists carry no time: they are the administrator's.
		updated := "-"
		switch v := x["updated_at"].(type) {
		case string:
			ts, _ := time.Parse(time.RFC3339, v)
			updated = ts.Local().Format("2006-01-02 15:04")
		case float64:
			updated = time.UnixMilli(int64(v)).Local().Format("2006-01-02 15:04")
		}
		fmt.Fprintf(table, "%v\t%v\t%s\t%s\n", id, name, status, updated)
	}
	return table.Flush()
}

func callAPI(args []string) error {
	fs := newFlags("api")
	data := fs.String("d", "", "request body: JSON, @file, or @- for stdin")
	arg, err := words(fs, args, 2, 2)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(arg[1], "/") {
		return fmt.Errorf("the path must start with /, as in /v1/sessions; got %q", arg[1])
	}
	c, err := loadClient()
	if err != nil {
		return err
	}
	var body io.Reader
	switch {
	case *data == "@-":
		body = stdin
	case strings.HasPrefix(*data, "@"):
		file, err := os.Open((*data)[1:])
		if err != nil {
			return err
		}
		defer file.Close()
		body = file
	case *data != "":
		body = strings.NewReader(*data)
	}
	req, err := c.newRequest(context.Background(), strings.ToUpper(arg[0]), arg[1], body)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("cannot reach the server: %w", err)
	}
	defer res.Body.Close()
	if _, err := io.Copy(stdout, res.Body); err != nil {
		return err
	}
	if res.StatusCode >= 400 {
		return &httpError{res.StatusCode, fmt.Sprintf("HTTP %d", res.StatusCode)}
	}
	return nil
}
