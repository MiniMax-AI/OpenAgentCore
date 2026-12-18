package main

// The client commands talk to a running server over its HTTP API. They share the binary
// with the install commands and nothing else. This file is the connection: which server,
// which credential, one request, the event stream, and signing in and out.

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
	"strconv"
	"strings"
	"sync"
	"time"
)

// Tests replace these.
var (
	stdin       io.Reader = os.Stdin
	stdout      io.Writer = os.Stdout
	stderr      io.Writer = os.Stderr
	streamRetry           = time.Second
	// interactive reports whether there is a person to ask: a terminal at both ends.
	interactive = func() bool {
		info, err := os.Stderr.Stat()
		return err == nil && info.Mode()&os.ModeCharDevice != 0 && stty("-g") == nil
	}
)

// The server pings an open stream every 15 s; one silent for this long is dead.
const streamSilence = 45 * time.Second

var synopsis = map[string]string{
	"feishu add": "[--agent <name|id>] [--env <name|id>] [--app-id <id> [--lark]] [--cli] [--notify] [--no-wait] [--json]",
	"feishu ls":  "[--json]",
	"feishu set": "<bot> [--agent <name|id>] [--env <name|id>] [--direct on|off] [--groups on|off] [--enabled on|off] [--cli on|off] [--notify on|off]",
	"feishu rm":  "<bot>",
}

// secrets are the credentials in use. Nothing the commands print may contain one.
var secrets []string

func keepSecret(s string) {
	if len(s) >= 8 {
		secrets = append(secrets, s)
	}
}

// redactor is where the commands write. A turn's output and the notice of an interrupt
// come from two goroutines, so one write finishes before the next starts.
type redactor struct{ w io.Writer }

var writing sync.Mutex

func (r redactor) Write(p []byte) (int, error) {
	writing.Lock()
	defer writing.Unlock()
	out := p
	for _, s := range secrets {
		out = bytes.ReplaceAll(out, []byte(s), []byte("[REDACTED]"))
	}
	if _, err := r.w.Write(out); err != nil {
		return 0, err
	}
	return len(p), nil
}

// clientCommand runs a command that talks to a server.
func clientCommand(name string, args []string) error {
	run := map[string]func([]string) error{
		"login": login, "logout": logout, "profile": profileCommand, "space": spaceCommand,
		"api": apiCommand, "open": openCommand, "completion": completionCommand, "feishu": feishu,
	}[name]
	if run == nil {
		run = func(args []string) error { return resourceCommand(name, args) }
	}
	if name != "feishu" { // which looks at stderr itself to draw a QR code
		defer func(o, e io.Writer) { stdout, stderr, secrets = o, e, nil }(stdout, stderr)
		stdout, stderr = redactor{stdout}, redactor{stderr}
	}
	err := run(args)
	var he *httpError
	if name != "login" && errors.As(err, &he) && he.status == http.StatusUnauthorized {
		return fmt.Errorf("%w. Run `oac login` again, or check OAC_API_KEY", err)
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

// client is a server and the credential to use there: an API key, or an account's session
// token with the space it acts in.
type client struct {
	URL   string
	Key   string
	token string
	group string
	// profileName is the profile the command runs under; stored says its credential is in use.
	profileName string
	stored      bool
}

var connFlags = []flagSpec{
	{name: "profile", arg: "name"},
	{name: "api-url", arg: "url"},
	{name: "api-key", arg: "key"},
	{name: "group-id", arg: "id"},
}

const connHelp = `Connection:
  --profile <name>   Profile to use (or OAC_PROFILE; default: the current one)
  --api-url <url>    Server address (or OAC_API_URL)
  --api-key <key>    API key of a space (or OAC_API_KEY)
  --group-id <id>    Space to act in, for an account (or OAC_GROUP_ID)`

// serverURL reduces an address to scheme and host. The Console address, /ma/ and all, is
// what people have at hand; the API is at its root.
func serverURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", fmt.Errorf("the address must look like http://localhost:8080, got %q", raw)
	}
	return u.Scheme + "://" + u.Host, nil
}

func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

// resolve finds the server and the credential: a flag wins over the environment, which
// wins over the profile. A profile's credential goes only to the profile's own server.
func resolve(in *parsed) (*client, error) {
	cfg, err := loadConfig()
	if err != nil {
		return nil, err
	}
	named := firstOf(in.get("profile"), os.Getenv("OAC_PROFILE"))
	c := &client{profileName: firstOf(named, cfg.Current)}
	prof := cfg.Profiles[c.profileName]
	if prof == nil {
		if named != "" {
			return nil, fmt.Errorf("no profile %q. `oac login --profile %s` creates it", named, named)
		}
		prof = &profile{}
	}
	c.URL = prof.APIURL
	if explicit := firstOf(in.get("api-url"), os.Getenv("OAC_API_URL")); explicit != "" {
		if c.URL, err = serverURL(explicit); err != nil {
			return nil, err
		}
	}
	own := prof.APIURL != "" && c.URL == prof.APIURL
	switch key := firstOf(in.get("api-key"), os.Getenv("OAC_API_KEY")); {
	case key != "":
		c.Key = key
	case own:
		c.Key, c.token, c.stored = prof.APIKey, prof.SessionToken, true
	}
	c.group = firstOf(in.get("group-id"), os.Getenv("OAC_GROUP_ID"))
	if c.group == "" && own {
		c.group = prof.GroupID
	}
	keepSecret(c.Key)
	keepSecret(c.token)
	return c, nil
}

// connect is resolve for a command that needs both a server and a credential.
func connect(in *parsed) (*client, error) {
	c, err := resolve(in)
	switch {
	case err != nil:
		return nil, err
	case c.URL == "":
		return nil, errors.New("no server. Run `oac login --api-url <url>`, or set OAC_API_URL and OAC_API_KEY")
	case c.Key == "" && c.token == "":
		return nil, fmt.Errorf("not signed in to %s. Run `oac login`, or set OAC_API_KEY", c.URL)
	}
	return c, nil
}

func loadClient() (*client, error) { return connect(nil) }

type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }

// send makes one request. path starts with /; a nil ctx gives the request 30 seconds.
func (c *client) send(ctx context.Context, method, path string, header http.Header, body io.Reader) (*http.Response, error) {
	hc := http.DefaultClient
	if ctx == nil {
		ctx, hc = context.Background(), &http.Client{Timeout: 30 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.URL+path, body)
	if err != nil {
		return nil, err
	}
	for name, values := range header {
		req.Header[name] = values
	}
	req.Header.Set("User-Agent", "oac/"+version)
	switch {
	case c.Key != "":
		req.Header.Set("x-api-key", c.Key)
	case c.token != "":
		req.Header.Set("Cookie", "oac_session="+c.token)
		if c.group != "" {
			req.Header.Set("X-Group-Id", c.group)
		}
	}
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("cannot reach %s: %w", c.URL, err)
	}
	return res, nil
}

// check turns an error response into the message the server gave and where it came from.
func check(res *http.Response) error {
	if res.StatusCode < 400 {
		return nil
	}
	data, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	var e struct {
		Error struct{ Type, Message string }
	}
	if json.Unmarshal(data, &e) != nil || e.Error.Message == "" {
		e.Error.Message = strings.TrimSpace(string(data))
	}
	where := fmt.Sprintf("HTTP %d", res.StatusCode)
	if e.Error.Type != "" {
		where += " " + e.Error.Type
	}
	if res.Request != nil {
		where += fmt.Sprintf(" on %s %s", res.Request.Method, res.Request.URL.Path)
	}
	return &httpError{res.StatusCode, fmt.Sprintf("%s (%s)", strings.TrimRight(e.Error.Message, "."), where)}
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
	res, err := c.send(nil, method, path, nil, body)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if err := check(res); err != nil || out == nil {
		return err
	}
	return json.NewDecoder(res.Body).Decode(out)
}

// idOf returns the id of the agent, environment, vault or template that ref is the id or
// the name of. A ref that is neither among those listed is left for the server to judge as
// an id.
func (c *client) idOf(kind, ref string) (string, error) {
	var named []string
	query := url.Values{"limit": {"100"}}
	for {
		var res struct {
			Data []struct {
				ID, Name    string
				DisplayName string `json:"display_name"`
			}
			NextPage *string `json:"next_page"`
		}
		if err := c.call("GET", "/v1/"+kind+"s?"+query.Encode(), nil, &res); err != nil {
			return "", err
		}
		for _, x := range res.Data {
			if x.ID == ref {
				return ref, nil
			}
			if firstOf(x.Name, x.DisplayName) == ref {
				named = append(named, x.ID)
			}
		}
		if res.NextPage == nil {
			// Agents and environments come as one page of at most 100, with no cursor for more.
			if (kind == "agent" || kind == "environment") && len(named) > 0 && len(res.Data) == 100 {
				return "", fmt.Errorf("%q may not be the only %s of that name: this space has 100 or more, and only 100 can be listed. Pass the id", ref, kind)
			}
			break
		}
		query.Set("page", *res.NextPage)
	}
	switch len(named) {
	case 0:
		return ref, nil
	case 1:
		return named[0], nil
	}
	return "", fmt.Errorf("%d %ss are called %q. Pass the id of one: %s", len(named), kind, ref, strings.Join(named, ", "))
}

const loginHelp = `Usage: oac login [flags]

Sign in to a server and keep the credential in a profile, a file only you can read.

  oac login --api-url http://localhost:8080 --with-api-key           A space's API key: asked for, or read from stdin
  oac login --api-url http://localhost:8080 --email you@example.com  An account: asks for the password

An account's sign-in lasts seven days and ends when the account signs out anywhere.

Flags:
  --api-url <url>      Server address (default: the profile's, or OAC_API_URL)
  --with-api-key       Store an API key
  --email <email>      Sign in with an account
  --password-stdin     Read the password from stdin instead of asking
  --group-id <id>      The space to start in, for an account (default: the one used before, or its first)
  --profile <name>     Profile to write (default: the current one)`

func login(argv []string) error {
	in, err := parseArgs("login", []flagSpec{
		{name: "api-url", arg: "url"}, {name: "with-api-key"}, {name: "email", arg: "email"},
		{name: "password-stdin"}, {name: "group-id", arg: "id"}, {name: "profile", arg: "name"},
	}, argv)
	if err != nil || in.help {
		return orHelp(err, in, loginHelp)
	}
	if len(in.args) > 0 {
		return fmt.Errorf("unexpected argument %q. The server goes in --api-url", in.args[0])
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	name := firstOf(in.get("profile"), os.Getenv("OAC_PROFILE"), cfg.Current)
	old := cfg.Profiles[name]
	if old == nil {
		old = &profile{}
	}
	raw := firstOf(in.get("api-url"), os.Getenv("OAC_API_URL"), old.APIURL)
	if raw == "" {
		return errors.New("which server? Pass --api-url <url>")
	}
	c := &client{profileName: name}
	if c.URL, err = serverURL(raw); err != nil {
		return err
	}
	next := &profile{APIURL: c.URL}
	if c.URL == old.APIURL {
		next.ConsoleURL = old.ConsoleURL
	}
	switch {
	case in.has("with-api-key") == (in.get("email") != ""):
		return errors.New("pass --with-api-key to store a space's API key, or --email <email> to sign in with an account")
	case in.has("with-api-key"):
		if c.Key, err = readSecret("API key: ", !interactive()); err != nil {
			return err
		}
		keepSecret(c.Key)
		// A wrong key or address fails here and not on first use.
		if err := c.call("GET", "/v1/agents?limit=1", nil, nil); err != nil {
			return fmt.Errorf("%s did not accept the key: %w", c.URL, err)
		}
		next.APIKey = c.Key
	default:
		password, err := readSecret("Password: ", in.has("password-stdin"))
		if err != nil {
			return err
		}
		keepSecret(password)
		var signedIn struct{ Token string }
		if err := c.call("POST", "/v1/console/auth/login", map[string]string{"email": in.get("email"), "password": password}, &signedIn); err != nil {
			return err
		}
		c.token = signedIn.Token
		keepSecret(c.token)
		next.SessionToken, next.Email = c.token, in.get("email")
		// Stay in the space the profile was in when the account still has it.
		c.group = in.get("group-id")
		if c.group == "" && c.URL == old.APIURL {
			c.group = old.GroupID
		}
	}
	// Who the server takes the credential for. Without built-in accounts it has no such route.
	me, err := c.whoami()
	var he *httpError
	if errors.As(err, &he) && he.status == http.StatusForbidden && c.token != "" && in.get("group-id") == "" {
		c.group = "" // the remembered space is gone: start in the account's first
		me, err = c.whoami()
	}
	if err != nil && (c.token != "" || !errors.As(err, &he) || he.status != http.StatusNotFound) {
		return err
	}
	if me != nil {
		next.GroupID = me.CurrentGroupID
	}
	// Stored before anything is said: whoever reads the first line may stop reading there.
	cfg.Profiles[name], cfg.Current = next, name
	if err := cfg.save(); err != nil {
		return err
	}
	if next.APIKey != "" {
		fmt.Fprintf(stdout, "Signed in to %s with an API key (profile %s).\n", c.URL, name)
	} else {
		fmt.Fprintf(stdout, "Signed in to %s as %s (profile %s).\n", c.URL, next.Email, name)
	}
	if me != nil {
		for _, s := range me.Groups {
			if s.ID == me.CurrentGroupID {
				fmt.Fprintf(stdout, "Space: %s (%s).\n", s.Name, s.ID)
			}
		}
		if c.token != "" && (len(me.Groups) > 1 || me.IsAdmin) {
			fmt.Fprintln(stdout, "`oac space list` shows the other spaces, `oac space use <space>` switches.")
		}
	}
	return nil
}

const logoutHelp = `Usage: oac logout [--profile <name>]

Forget the profile's credential. An account is also signed out on the server, which ends
its sign-in everywhere, the Console included. An API key stays valid.`

func logout(argv []string) error {
	in, err := parseArgs("logout", []flagSpec{{name: "profile", arg: "name"}}, argv)
	if err != nil || in.help {
		return orHelp(err, in, logoutHelp)
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	name := firstOf(in.get("profile"), os.Getenv("OAC_PROFILE"), cfg.Current)
	prof := cfg.Profiles[name]
	if prof == nil || (prof.APIKey == "" && prof.SessionToken == "") {
		fmt.Fprintf(stdout, "Profile %s holds no credential.\n", name)
		return nil
	}
	if prof.SessionToken != "" {
		keepSecret(prof.SessionToken)
		// The token is forgotten either way; a server that cannot be reached keeps it until it expires.
		if err := (&client{URL: prof.APIURL, token: prof.SessionToken}).call("POST", "/v1/console/auth/logout", nil, nil); err != nil {
			fmt.Fprintf(stderr, "The server did not end the sign-in: %v\n", err)
		}
	}
	cfg.Profiles[name] = &profile{APIURL: prof.APIURL, ConsoleURL: prof.ConsoleURL}
	if err := cfg.save(); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Signed out (profile %s).\n", name)
	return nil
}

// stty changes the terminal at stdin, and fails when stdin is not one: the standard
// library can neither tell nor turn the echo off.
func stty(arg string) error {
	cmd := exec.Command("stty", arg)
	cmd.Stdin = os.Stdin
	return cmd.Run()
}

// readSecret reads a key or a password: all of stdin when piped, otherwise one line typed
// without echo.
func readSecret(prompt string, piped bool) (string, error) {
	what := strings.ToLower(strings.TrimSuffix(prompt, ": "))
	if piped {
		data, err := io.ReadAll(stdin)
		if s := strings.TrimSpace(string(data)); err != nil || s != "" {
			return s, err
		}
		return "", fmt.Errorf("no %s on stdin", what)
	}
	if !interactive() {
		return "", fmt.Errorf("there is no terminal to ask for the %s. Pipe it with --%s-stdin", what, what)
	}
	fmt.Fprint(os.Stderr, prompt)
	// Ctrl-C at the prompt must not leave the terminal without echo.
	interrupted := make(chan os.Signal, 1)
	signal.Notify(interrupted, os.Interrupt)
	go func() {
		if _, ok := <-interrupted; ok {
			_ = stty("echo")
			os.Exit(130)
		}
	}()
	_ = stty("-echo")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	_ = stty("echo")
	signal.Stop(interrupted)
	close(interrupted)
	fmt.Fprintln(os.Stderr)
	if line = strings.TrimRight(line, "\r\n"); line == "" {
		return "", fmt.Errorf("no %s given", what)
	}
	return line, nil
}

// event is a session event: the fields the commands read, and the whole of it as sent.
type event struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
	Name            string `json:"name"`
	Input           any    `json:"input"`
	MCPServerName   string `json:"mcp_server_name"`
	ToolUseID       string `json:"tool_use_id"`
	MCPToolUseID    string `json:"mcp_tool_use_id"`
	CustomToolUseID string `json:"custom_tool_use_id"`
	ThreadID        string `json:"session_thread_id"`
	AgentName       string `json:"agent_name"`
	Thinking        string `json:"thinking"`
	IsError         bool   `json:"is_error"`
	StopReason      *struct {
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
	var parts []string
	for _, block := range e.Content {
		if block.Text != "" {
			parts = append(parts, block.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// stream calls fn with each event of the stream at path, in order, until fn returns false
// or ctx ends. When the connection drops it reconnects and asks for what follows the last
// event it delivered, so none is missed and none comes twice.
func (c *client) stream(ctx context.Context, path string, fn func(event) bool) error {
	last := ""
	connect := func() (done bool, err error) {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		header := http.Header{"Accept": {"text/event-stream"}}
		if last != "" {
			header.Set("Last-Event-ID", last)
		}
		res, err := c.send(ctx, "GET", path, header, nil)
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
			if !ok || json.Unmarshal([]byte(data), &ev) != nil || ev.Type == "" {
				continue // a ping, or a line that is not the event itself
			}
			if ev.ID != "" { // a piece of an event still being written has none
				last = ev.ID
			}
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

// sessionStream is the path of a session's event stream from the event after seq.
func sessionStream(session string, afterSeq int64) string {
	return "/v1/sessions/" + url.PathEscape(session) + "/events/stream?after_seq=" + strconv.FormatInt(afterSeq, 10)
}
