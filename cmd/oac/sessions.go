package main

// `oac sessions run`: start or continue a session and show the turn as it happens.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
)

const sessionsRunHelp = `Usage: oac sessions run [message] [flags]

Start a session with an agent, or continue one, and print what happens until the turn ends.
Without a message it reads one from stdin, or in a terminal keeps asking until Ctrl-D.

  oac sessions run "Summarise the repo" --agent helper --environment python
  oac sessions run "And the tests?" --session sess_6625f6cacf12 --verbose

The agent's messages go to stdout; the session id and one line per tool call to stderr.
A tool call that waits for permission is asked about in a terminal. Elsewhere the command
exits 1 and says how to answer. Ctrl-C interrupts the turn; a second one leaves.

Flags:
  --agent <name|id>                Agent of the new session
  --agent-version <n>              A version of the agent (default: the latest)
  --environment <name|id>          Environment of the new session
  --title <text>                   Title of the new session
  --vault <name|id>                Vault the new session may use. Repeatable.
  --file <path|file_id>[:<mount>]  Mount a file, uploading a local one first. Repeatable.
  --memory-store <id>[:<access>]   Mount a memory store, read_write or read_only. Repeatable.
  --session <id>                   Continue this session
  --verbose                        Also print thinking, tool arguments and results, and sub-agents
  --json                           Print every event as one line of JSON

Connection flags: oac --help`

// exitError ends the command with a status and nothing more to say.
type exitError int

func (e exitError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }

// lineReader hands out the lines of stdin one at a time, so that waiting for one can be
// given up when Ctrl-C comes first.
type lineReader struct{ lines chan string }

func newLineReader() *lineReader {
	r := &lineReader{lines: make(chan string)}
	go func() {
		defer close(r.lines)
		in := bufio.NewReader(stdin)
		for {
			line, err := in.ReadString('\n')
			if line != "" || err == nil {
				r.lines <- strings.TrimRight(line, "\r\n")
			}
			if err != nil {
				return
			}
		}
	}()
	return r
}

// ask prints the prompt and waits for a line. ok is false at the end of stdin or when
// stop fires first.
func (r *lineReader) ask(prompt string, stop <-chan struct{}) (line string, ok bool) {
	fmt.Fprint(stderr, prompt)
	select {
	case line, ok = <-r.lines:
	case <-stop:
	}
	if !ok {
		fmt.Fprintln(stderr)
	}
	return line, ok
}

type sessionRun struct {
	c        *client
	session  string
	verbose  bool
	json     bool
	ask      bool // there is a person to ask
	lines    *lineReader
	signals  chan os.Signal
	tools    map[string]event
	answered map[string]bool
}

func sessionsRun(argv []string) error {
	in, err := parseArgs("sessions run", append([]flagSpec{
		{name: "agent", arg: "name|id"}, {name: "agent-version", arg: "n"}, {name: "environment", arg: "name|id"},
		{name: "title", arg: "text"}, {name: "vault", arg: "name|id", multi: true}, {name: "file", arg: "spec", multi: true},
		{name: "memory-store", arg: "spec", multi: true}, {name: "session", arg: "id"}, {name: "verbose"}, {name: "json"},
	}, connFlags...), argv)
	if err != nil || in.help {
		return orHelp(err, in, sessionsRunHelp)
	}
	c, err := connect(in)
	if err != nil {
		return err
	}
	r := &sessionRun{
		c: c, session: in.get("session"), verbose: in.has("verbose"), json: in.has("json"),
		tools: map[string]event{}, answered: map[string]bool{}, signals: make(chan os.Signal, 2),
	}
	r.ask = interactive() && !r.json
	// One turn when there is a message, as an argument or piped in; a chat at a terminal.
	message := strings.TrimSpace(strings.Join(in.args, " "))
	chat := message == "" && interactive()
	if message == "" && !chat {
		data, err := io.ReadAll(stdin)
		if err != nil {
			return err
		}
		if message = strings.TrimSpace(string(data)); message == "" {
			return errors.New("no message. Pass one, or pipe it on stdin")
		}
	}
	if r.session != "" {
		for _, name := range []string{"agent", "agent-version", "environment", "title", "vault", "file", "memory-store"} {
			if in.has(name) {
				return fmt.Errorf("--session continues a session, and --%s belongs to a new one. Drop one of them", name)
			}
		}
	} else if r.session, err = createSession(c, in, r.json); err != nil {
		return err
	}
	signal.Notify(r.signals, os.Interrupt)
	defer signal.Stop(r.signals)
	if !chat {
		err := r.turn(message)
		if errors.Is(err, errInterrupted) {
			fmt.Fprintf(stderr, "Interrupted. `oac sessions run --session %s` continues the session.\n", r.session)
			return exitError(130)
		}
		return err
	}
	r.lines = newLineReader()
	for {
		fmt.Fprint(stderr, "> ")
		var line string
		ok := false
		select {
		case line, ok = <-r.lines.lines:
		case <-r.signals: // between turns Ctrl-C leaves; during one, turn takes the signals
			fmt.Fprintln(stderr)
			return exitError(130)
		}
		if !ok {
			fmt.Fprintln(stderr)
			return nil
		}
		if message = strings.TrimSpace(line); message == "/exit" || message == "/quit" {
			return nil
		}
		if message == "" {
			continue
		}
		var exit exitError
		var ended *sessionEnded
		switch err := r.turn(message); {
		case errors.As(err, &exit), errors.As(err, &ended):
			return err
		case err != nil && !errors.Is(err, errInterrupted):
			fmt.Fprintln(stderr, "oac:", err)
		}
	}
}

var fileID = regexp.MustCompile(`^file_[A-Za-z0-9_-]+$`)

// createSession makes the session the flags describe and returns its id.
func createSession(c *client, in *parsed, quiet bool) (string, error) {
	agent, env := in.get("agent"), in.get("environment")
	if agent == "" || env == "" {
		return "", errors.New("a new session needs --agent and --environment, each a name or an id; `oac agents list` and `oac environments list` show them. --session <id> continues one")
	}
	var err error
	if agent, err = c.idOf("agent", agent); err != nil {
		return "", err
	}
	if env, err = c.idOf("environment", env); err != nil {
		return "", err
	}
	body := map[string]any{"agent": agent, "environment_id": env}
	if v := in.get("agent-version"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			return "", errors.New("--agent-version takes a version number, 1 or more")
		}
		body["agent"] = map[string]any{"type": "agent", "id": agent, "version": n}
	}
	if title := in.get("title"); title != "" {
		body["title"] = title
	}
	if vaults := in.all("vault"); len(vaults) > 0 {
		for i, v := range vaults {
			if vaults[i], err = c.idOf("vault", v); err != nil {
				return "", err
			}
		}
		body["vault_ids"] = vaults
	}
	var resources []map[string]any
	for _, spec := range in.all("file") {
		// A mount path follows the last ":/"; what stands before is a file here, or the id of one there.
		source, mount := spec, ""
		if _, err := os.Stat(spec); err != nil {
			if at := strings.LastIndex(spec, ":/"); at > 0 {
				source, mount = spec[:at], spec[at+1:]
			}
		}
		res := map[string]any{"type": "file", "file_id": source}
		if _, err := os.Stat(source); err == nil {
			var uploaded struct{ ID, Filename string }
			if err := uploadOne(c, source, &uploaded); err != nil {
				return "", err
			}
			if !quiet {
				fmt.Fprintf(stderr, "Uploaded %s (%s)\n", uploaded.Filename, uploaded.ID)
			}
			res["file_id"] = uploaded.ID
		} else if !fileID.MatchString(source) {
			return "", fmt.Errorf("--file %s: there is no such file here, and it is not a file id", source)
		}
		if mount != "" {
			res["mount_path"] = mount
		}
		resources = append(resources, res)
	}
	for _, spec := range in.all("memory-store") {
		id, access, _ := strings.Cut(spec, ":")
		res := map[string]any{"type": "memory_store", "memory_store_id": id}
		if access != "" {
			res["access"] = access
		}
		resources = append(resources, res)
	}
	if len(resources) > 0 {
		body["resources"] = resources
	}
	var session struct{ ID string }
	if err := c.call("POST", "/v1/sessions", body, &session); err != nil {
		return "", err
	}
	fmt.Fprintf(stderr, "Session %s (continue with `oac sessions run --session %s`)\n", session.ID, session.ID)
	return session.ID, nil
}

// uploadOne uploads a local file and decodes the answer into out.
func uploadOne(c *client, path string, out any) error {
	answers, err := upload(c, &op{method: "POST", body: "file"}, "/v1/files", http.Header{}, nil, []string{path})
	if err != nil {
		return err
	}
	return json.Unmarshal(answers[0], out)
}

// errInterrupted says the turn ended because this command's user pressed Ctrl-C.
var errInterrupted = errors.New("interrupted")

// sessionEnded says the session is over: no further turn can follow.
type sessionEnded struct{ how string }

func (e *sessionEnded) Error() string {
	return "the session was " + e.how + ", which ends its turn. Start a new one with `oac sessions run --agent <agent> --environment <environment>`"
}

// seqOf is where the event stands in the session's log: sevt_<n> is its nth entry. An id
// of another form gives 0, which reads the log from the start.
func seqOf(id string) int64 {
	n, _ := strconv.ParseInt(strings.TrimPrefix(id, "sevt_"), 10, 64)
	return n
}

// turn sends the message and follows the session until the turn it starts has ended.
func (r *sessionRun) turn(message string) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	events := "/v1/sessions/" + url.PathEscape(r.session) + "/events"
	send := func(evs ...any) (string, error) {
		var sent struct{ Data []event }
		if err := r.c.call("POST", events, map[string]any{"events": evs}, &sent); err != nil {
			return "", err
		}
		if len(sent.Data) == 0 {
			return "", errors.New("the server accepted the events but did not return them")
		}
		return sent.Data[0].ID, nil
	}

	// The first Ctrl-C asks the agent to stop and lets the turn end; the second leaves.
	var interrupted atomic.Bool
	stopAsking, done := make(chan struct{}), make(chan struct{})
	defer close(done)
	go func() {
		for {
			select {
			case <-done:
				return
			case <-r.signals:
			}
			if interrupted.Swap(true) {
				cancel()
				return
			}
			fmt.Fprintln(stderr, "Interrupting the turn. Ctrl-C again leaves.")
			close(stopAsking)
			go func() {
				if _, err := send(map[string]any{"type": "user.interrupt"}); err != nil && ctx.Err() == nil {
					fmt.Fprintln(stderr, "The interrupt was not sent:", err)
				}
			}()
		}
	}()

	// A message sent to a running session joins that turn behind events already under way,
	// so everything up to the message itself is skipped.
	from, err := send(userMessage(message))
	if err != nil {
		return err
	}
	failure := ""
	for {
		var idle *event
		skipping := true
		err := r.c.stream(ctx, sessionStream(r.session, max(seqOf(from)-1, 0)), func(ev event) bool {
			if skipping {
				skipping = ev.ID != from
				return true
			}
			r.show(ev)
			switch ev.Type {
			case "agent.tool_use", "agent.mcp_tool_use", "agent.custom_tool_use":
				r.tools[ev.ID] = ev
			case "agent.tool_result", "user.tool_confirmation":
				r.answered[ev.ToolUseID] = true
			case "agent.mcp_tool_result":
				r.answered[ev.MCPToolUseID] = true
			case "user.custom_tool_result":
				r.answered[ev.CustomToolUseID] = true
			case "session.error":
				if failure = "the turn failed"; ev.Error != nil {
					failure = ev.Error.Message
				}
			case "session.status_idle", "session.status_terminated", "session.deleted":
				idle = &ev
				return false
			}
			return true
		})
		if ctx.Err() != nil {
			return exitError(130)
		}
		if err != nil {
			return err
		}
		reason := "end_turn"
		if idle.StopReason != nil {
			reason = idle.StopReason.Type
		}
		switch {
		case idle.Type == "session.deleted":
			return &sessionEnded{"deleted"}
		case idle.Type == "session.status_terminated":
			return &sessionEnded{"archived"}
		case reason == "requires_action":
			var waiting []event
			for _, id := range idle.StopReason.EventIDs {
				if tool, seen := r.tools[id]; seen && !r.answered[id] {
					waiting = append(waiting, tool)
				}
			}
			if interrupted.Load() {
				from = idle.ID // the interrupt closes the calls; what follows says so
				continue
			}
			if !r.ask || len(waiting) == 0 {
				return r.waiting(idle.StopReason.EventIDs)
			}
			answers, ok := r.answer(waiting, stopAsking)
			if interrupted.Load() {
				from = idle.ID
				continue
			}
			if !ok {
				return r.waiting(idle.StopReason.EventIDs)
			}
			if _, err := send(answers...); err != nil {
				return err
			}
			for _, tool := range waiting {
				r.answered[tool.ID] = true
			}
			from = idle.ID
			continue
		case reason == "retries_exhausted":
			return fmt.Errorf("the session stopped on an error: %s. `oac sessions events list %s` shows what led to it", firstOf(failure, "the turn failed"), r.session)
		case reason == "interrupted" && interrupted.Load():
			return errInterrupted
		case reason != "end_turn":
			return fmt.Errorf("the turn stopped early (%s). `oac sessions run --session %s` continues the session", reason, r.session)
		}
		// A session archived or deleted in mid-turn ends it with end_turn like any other;
		// only the session itself says what happened.
		var s struct{ Status string }
		var he *httpError
		switch err := r.c.call("GET", "/v1/sessions/"+url.PathEscape(r.session), nil, &s); {
		case errors.As(err, &he) && he.status == http.StatusNotFound:
			return &sessionEnded{"deleted"}
		case s.Status == "terminated":
			return &sessionEnded{"archived"}
		}
		return nil
	}
}

func userMessage(text string) map[string]any {
	return map[string]any{"type": "user.message", "content": []map[string]string{{"type": "text", "text": text}}}
}

// brief is a value on one line of at most n characters.
func brief(v any, n int) string {
	s, isText := v.(string)
	if !isText {
		var b strings.Builder
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(false)
		_ = enc.Encode(v)
		s = b.String()
	}
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > n {
		return string(r[:n-1]) + "…"
	}
	return string(r)
}

func toolName(ev event) string {
	if ev.MCPServerName != "" {
		return ev.MCPServerName + "/" + ev.Name
	}
	return ev.Name
}

func hasInput(ev event) bool {
	m, isMap := ev.Input.(map[string]any)
	return ev.Input != nil && (!isMap || len(m) > 0)
}

// show prints an event: the agent's words to stdout, the rest to stderr.
func (r *sessionRun) show(ev event) {
	if r.json {
		fmt.Fprintln(stdout, string(ev.raw))
		return
	}
	switch ev.Type {
	case "agent.message":
		if text := ev.text(); text != "" {
			fmt.Fprintln(stdout, text)
		}
		return
	case "agent.tool_use", "agent.mcp_tool_use", "agent.custom_tool_use":
		line := "  [tool] " + toolName(ev)
		if r.verbose && hasInput(ev) {
			line += " " + brief(ev.Input, 240)
		}
		fmt.Fprintln(stderr, line)
		return
	case "session.error":
		if ev.Error != nil {
			fmt.Fprintln(stderr, "Session error:", ev.Error.Message)
		}
		return
	}
	if !r.verbose {
		return
	}
	switch {
	case ev.Type == "agent.thinking":
		if text := strings.TrimSpace(firstOf(ev.Thinking, ev.text())); text != "" {
			fmt.Fprintln(stderr, "  [thinking] "+strings.ReplaceAll(text, "\n", "\n    "))
		}
	case ev.Type == "agent.tool_result", ev.Type == "agent.mcp_tool_result", ev.Type == "user.custom_tool_result":
		line := "  [tool result"
		if tool, seen := r.tools[firstOf(ev.ToolUseID, ev.MCPToolUseID, ev.CustomToolUseID)]; seen {
			line += ": " + toolName(tool)
		}
		if line += "]"; ev.IsError {
			line += " (error)"
		}
		fmt.Fprintln(stderr, strings.TrimRight(line+" "+brief(ev.text(), 240), " "))
	case ev.Type == "session.thread_created":
		fmt.Fprintln(stderr, "  [subagent] started "+firstOf(ev.AgentName, ev.ThreadID))
	case strings.HasPrefix(ev.Type, "session.thread_status_"):
		fmt.Fprintf(stderr, "  [subagent] %s: %s\n", firstOf(ev.AgentName, ev.ThreadID), strings.TrimPrefix(ev.Type, "session.thread_status_"))
	case strings.HasPrefix(ev.Type, "agent.thread_message_"):
		fmt.Fprintf(stderr, "  [subagent %s] %s\n", strings.TrimPrefix(ev.Type, "agent.thread_message_"), brief(ev.text(), 240))
	}
}

// answer asks about each waiting tool call and returns the events that answer them. ok is
// false when stdin ended or stop fired before every call had its answer.
func (r *sessionRun) answer(waiting []event, stop <-chan struct{}) (answers []any, ok bool) {
	if r.lines == nil {
		r.lines = newLineReader()
	}
	for _, tool := range waiting {
		kind := "confirm"
		if tool.Type == "agent.custom_tool_use" {
			kind = "custom tool"
		}
		fmt.Fprintf(stderr, "  [%s] %s (%s)\n", kind, toolName(tool), tool.ID)
		if m, _ := tool.Input.(map[string]any); m["command"] != nil {
			fmt.Fprintf(stderr, "    $ %v\n", m["command"])
		} else if hasInput(tool) {
			fmt.Fprintln(stderr, "    input: "+brief(tool.Input, 400))
		}
		answer := map[string]any{}
		if tool.ThreadID != "" {
			answer["session_thread_id"] = tool.ThreadID
		}
		if kind == "custom tool" {
			line, ok := r.lines.ask("Tool result (or /deny [reason]): ", stop)
			if !ok {
				return nil, false
			}
			answer["type"], answer["custom_tool_use_id"] = "user.custom_tool_result", tool.ID
			if rest, denied := strings.CutPrefix(strings.TrimSpace(line), "/deny"); denied {
				line, answer["is_error"] = firstOf(strings.TrimSpace(rest), "Refused by the user."), true
			}
			answer["content"] = []map[string]string{{"type": "text", "text": line}}
			answers = append(answers, answer)
			continue
		}
		answer["type"], answer["tool_use_id"] = "user.tool_confirmation", tool.ID
		for prompt := "Allow this tool call? [y/N]: "; answer["result"] == nil; prompt = "Enter y to allow, or n and a reason to deny: " {
			line, ok := r.lines.ask(prompt, stop)
			if !ok {
				return nil, false
			}
			word, reason, _ := strings.Cut(strings.TrimSpace(line), " ")
			switch strings.ToLower(word) {
			case "y", "yes", "allow":
				answer["result"] = "allow"
			case "", "n", "no", "deny":
				if answer["result"] = "deny"; strings.TrimSpace(reason) != "" {
					answer["deny_message"] = strings.TrimSpace(reason)
				}
			}
		}
		answers = append(answers, answer)
	}
	return answers, true
}

// waiting says which tool calls an idle session waits on and gives the command that
// answers them.
func (r *sessionRun) waiting(ids []string) error {
	var what, answers []string
	deny := ""
	for _, id := range ids {
		tool, seen := r.tools[id]
		label := toolName(tool)
		if m, _ := tool.Input.(map[string]any); m["command"] != nil {
			label += ": " + brief(m["command"], 120)
		} else if hasInput(tool) {
			label += ": " + brief(tool.Input, 120)
		}
		switch {
		case !seen:
			what = append(what, "event "+id)
		case tool.Type == "agent.custom_tool_use":
			what = append(what, "the result of "+label)
			answers = append(answers, fmt.Sprintf(`{"type":"user.custom_tool_result","custom_tool_use_id":%q,"content":[{"type":"text","text":"<result>"}]}`, id))
		default:
			what = append(what, "permission for "+label)
			answers = append(answers, fmt.Sprintf(`{"type":"user.tool_confirmation","tool_use_id":%q,"result":"allow"}`, id))
			deny = ` ("deny" in place of "allow" refuses)`
		}
	}
	msg := "the session is waiting for " + strings.Join(what, ", and ")
	if len(answers) == 0 {
		return fmt.Errorf("%s. `oac sessions events list %s` shows them", msg, r.session)
	}
	return fmt.Errorf("%s. Answer with: oac sessions events send %s -d '{\"events\":[%s]}'%s, then `oac sessions events stream %s` follows the rest",
		msg, r.session, strings.Join(answers, ","), deny, r.session)
}
