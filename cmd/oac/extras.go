package main

// The commands beside the table: any request (api), a Console page (open) and shell
// completion.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"sort"
	"strings"
)

const apiHelp = `Usage: oac api [METHOD] <path> [flags]

Send one request with the stored credential and print the answer. METHOD defaults to GET.
A path without a leading slash is under /v1: "oac api agents" is GET /v1/agents.

Flags:
  -q, --query <name=value>     Add a query parameter. Repeatable.
  -H, --header <Name: value>   Add a request header. Repeatable.
  -d, --data <json|@file|@->   The JSON body
  -f, --field <key=value>      Set one body field; key:=json for other than text, a.b for nesting. Repeatable.
  -o, --output <file>          Save the answer's body to a file
      --no-auth                Send no credential

Example:
  oac api POST model_configs -d @model.json

Connection flags: oac --help`

var httpMethods = []string{"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD"}

func apiCommand(argv []string) error {
	in, err := parseArgs("api", append(append([]flagSpec{
		{name: "query", short: "q", arg: "name=value", multi: true}, {name: "header", short: "H", arg: "Name: value", multi: true},
		{name: "output", short: "o", arg: "file"}, {name: "no-auth"},
	}, bodyFlags...), connFlags...), argv)
	if err != nil || in.help {
		return orHelp(err, in, apiHelp)
	}
	method, args := "GET", in.args
	if len(args) > 0 && slices.Contains(httpMethods, strings.ToUpper(args[0])) {
		method, args = strings.ToUpper(args[0]), args[1:]
	}
	if len(args) != 1 {
		return errors.New("usage: oac api [METHOD] <path>")
	}
	if strings.Contains(args[0], "://") {
		return errors.New("give a path, not an address: the server comes from the profile, --api-url or OAC_API_URL")
	}
	path, search, _ := strings.Cut(args[0], "?")
	if !strings.HasPrefix(path, "/") {
		path = "/v1/" + path
	}
	query, err := url.ParseQuery(search)
	if err != nil {
		return err
	}
	for _, entry := range in.all("query") {
		name, value, ok := strings.Cut(entry, "=")
		if !ok || name == "" {
			return fmt.Errorf("--query takes name=value, got %q", entry)
		}
		query.Add(name, value)
	}
	header := http.Header{}
	for _, entry := range in.all("header") {
		name, value, ok := strings.Cut(entry, ":")
		if !ok || strings.TrimSpace(name) == "" {
			return fmt.Errorf("--header takes 'Name: value', got %q", entry)
		}
		header.Set(strings.TrimSpace(name), strings.TrimSpace(value))
	}
	body, err := buildBody(in, nil)
	if err != nil {
		return err
	}
	var c *client
	if in.has("no-auth") {
		if c, err = resolve(in); err == nil && c.URL == "" {
			err = errors.New("no server. Pass --api-url <url>, or set OAC_API_URL")
		}
		if c != nil {
			c.Key, c.token = "", ""
		}
	} else {
		c, err = connect(in)
	}
	if err != nil {
		return err
	}
	if len(query) > 0 {
		path += "?" + query.Encode()
	}
	var reader io.Reader
	if body != nil {
		reader = strings.NewReader(string(body))
	}
	res, err := c.send(context.Background(), method, path, header, reader)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if err := check(res); err != nil {
		return err
	}
	kind := strings.ToLower(res.Header.Get("Content-Type"))
	switch {
	case in.has("output"):
		file, err := os.Create(in.get("output"))
		if err != nil {
			return err
		}
		n, err := io.Copy(file, res.Body)
		if err = errors.Join(err, file.Close()); err != nil {
			return err
		}
		fmt.Fprintf(stderr, "Saved %s (%d bytes)\n", in.get("output"), n)
	case strings.Contains(kind, "text/event-stream"):
		lines := bufio.NewScanner(res.Body)
		lines.Buffer(nil, 64<<20)
		for lines.Scan() {
			if data, ok := strings.CutPrefix(lines.Text(), "data:"); ok && strings.TrimSpace(data) != "" {
				fmt.Fprintln(stdout, strings.TrimSpace(data))
			}
		}
		return lines.Err()
	case kind != "" && !strings.Contains(kind, "json") && !strings.HasPrefix(kind, "text/"):
		return fmt.Errorf("the answer is %s, not text. Pass -o <file> to save it", kind)
	default:
		data, err := io.ReadAll(res.Body)
		if err != nil {
			return err
		}
		printRaw(data)
	}
	return nil
}

// consolePages are the Console's pages by the name `oac open` takes.
var consolePages = []string{"sessions", "agents", "environments", "templates", "skills", "files", "vaults", "memory-stores", "webhooks", "automations", "models", "usage"}

const openHelp = `Usage: oac open [page] [session_id] [flags]

Open the Console in the browser.

  oac open                             The Console
  oac open agents                      A list: %s
  oac open sessions sess_6625f6cacf12  One session

Flags:
  --print               Print the address and do not open it
  --console-url <url>   The Console, when it is not at the server's /ma (or OAC_CONSOLE_URL)
  --profile <name>      Profile to use
  --api-url <url>       Server address`

func openCommand(argv []string) error {
	in, err := parseArgs("open", append([]flagSpec{{name: "print"}, {name: "console-url", arg: "url"}}, connFlags...), argv)
	if err != nil || in.help {
		return orHelp(err, in, fmt.Sprintf(openHelp, strings.Join(consolePages, ", ")))
	}
	page := ""
	if len(in.args) > 0 {
		// The page of a resource goes by the resource's name too.
		page = "/" + strings.TrimSuffix(strings.ReplaceAll(in.args[0], "_", "-"), "-endpoints")
		if page == "/webhook" {
			page = "/webhooks"
		}
		switch {
		case !slices.Contains(consolePages, page[1:]):
			return fmt.Errorf("the Console has no page %q. Pages: %s", in.args[0], strings.Join(consolePages, ", "))
		case len(in.args) > 2 || (len(in.args) == 2 && page != "/sessions"):
			return fmt.Errorf("only a session has a page of its own: oac open sessions <session_id>")
		case len(in.args) == 2:
			page += "/" + url.PathEscape(in.args[1])
		}
	}
	base := firstOf(in.get("console-url"), os.Getenv("OAC_CONSOLE_URL"))
	if base == "" {
		c, err := resolve(in)
		if err != nil {
			return err
		}
		if cfg, _ := loadConfig(); cfg != nil && cfg.Profiles[c.profileName] != nil && cfg.Profiles[c.profileName].APIURL == c.URL {
			base = cfg.Profiles[c.profileName].ConsoleURL
		}
		if base == "" && c.URL == "" {
			return errors.New("no server. Run `oac login --api-url <url>`, or pass --api-url or --console-url")
		}
		base = firstOf(base, c.URL+"/ma")
	}
	address := strings.TrimRight(base, "/") + page
	fmt.Fprintln(stdout, address)
	if in.has("print") {
		return nil
	}
	opener := "xdg-open"
	if runtime.GOOS == "darwin" {
		opener = "open"
	}
	if err := exec.Command(opener, address).Start(); err != nil {
		fmt.Fprintln(stderr, "Could not start a browser: open the address above.")
	}
	return nil
}

const completionHelp = `Usage: oac completion <bash|zsh>

Print a shell completion script.

  eval "$(oac completion bash)"   Bash: add to ~/.bashrc
  eval "$(oac completion zsh)"    Zsh: add to ~/.zshrc`

// topCommands are the first words a person can type, besides the resources.
var topCommands = map[string][]string{
	"install": nil, "apply": nil, "status": nil, "logs": nil, "prune": nil, "uninstall": nil, "version": nil, "help": nil,
	"plugin": {"enable", "disable"}, "feishu": {"add", "ls", "set", "rm"},
	"login": {"--api-url", "--with-api-key", "--email", "--password-stdin", "--group-id", "--profile"}, "logout": {"--profile"},
	"profile": {"list", "use", "delete"}, "space": {"list", "use"},
	"api":        {"GET", "POST", "PUT", "PATCH", "DELETE", "--query", "--header", "--data", "--field", "--output", "--no-auth"},
	"open":       append([]string{"--print", "--console-url"}, consolePages...),
	"completion": {"bash", "zsh"},
	"sessions run": {"--agent", "--agent-version", "--environment", "--title", "--vault", "--file", "--memory-store",
		"--session", "--verbose", "--json"},
}

// completions maps what has been typed, command words only, to what may follow.
func completions() map[string][]string {
	next := map[string][]string{}
	add := func(key, word string) {
		if !slices.Contains(next[key], word) {
			next[key] = append(next[key], word)
		}
	}
	names := make([]string, 0, len(topCommands))
	for name := range topCommands {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		parts := strings.Fields(name)
		for i := range parts {
			add(strings.Join(parts[:i], " "), parts[i])
		}
		for _, w := range topCommands[name] {
			add(name, w)
		}
	}
	for i := range ops {
		parts := strings.Fields(ops[i].cmd)
		for j := range parts {
			add(strings.Join(parts[:j], " "), parts[j])
		}
		for _, f := range append(ops[i].flags(), flagSpec{name: "json"}) {
			add(ops[i].cmd, "--"+f.name)
		}
	}
	return next
}

func completionCommand(argv []string) error {
	in, err := parseArgs("completion", nil, argv)
	if err != nil || in.help {
		return orHelp(err, in, completionHelp)
	}
	if len(in.args) != 1 || (in.args[0] != "bash" && in.args[0] != "zsh") {
		return errors.New("usage: oac completion <bash|zsh>")
	}
	next := completions()
	keys := make([]string, 0, len(next))
	for key := range next {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	var b strings.Builder
	if in.args[0] == "zsh" {
		b.WriteString("autoload -U +X compinit && compinit\nautoload -U +X bashcompinit && bashcompinit\n")
	}
	// The words typed so far, flags left out, name a command; when they do not, the last
	// one is an argument and is dropped until they do.
	b.WriteString(`_oac() {
  local cur=${COMP_WORDS[COMP_CWORD]} key="" words="" i
  for ((i = 1; i < COMP_CWORD; i++)); do
    case ${COMP_WORDS[i]} in -*) ;; *) key="$key ${COMP_WORDS[i]}" ;; esac
  done
  key=${key# }
  while :; do
    case $key in
`)
	for _, key := range keys {
		fmt.Fprintf(&b, "      %q) words=%q ;;\n", key, strings.Join(next[key], " "))
	}
	b.WriteString(`      *" "*) key=${key% *}; continue ;;
    esac
    break
  done
  COMPREPLY=($(compgen -W "$words" -- "$cur"))
}
complete -o default -F _oac oac
`)
	fmt.Fprint(stdout, b.String())
	return nil
}
