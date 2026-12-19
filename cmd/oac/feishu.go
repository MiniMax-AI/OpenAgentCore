package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"rsc.io/qr"
)

// The feishu commands manage the bots of the Feishu plugin, which has no page in the Console.
// They go through the server like every client command, at /v1/plugins/feishu/.

const feishuAPI = "/v1/plugins/feishu/bots"

// feishuBot is a bot, or a registration someone still has to confirm by scanning.
type feishuBot struct {
	ID              string `json:"id"`
	Status          string `json:"status"`
	Error           string `json:"error"`
	Name            string `json:"name"`
	AppID           string `json:"app_id"`
	Agent           string `json:"agent"`
	EnvironmentID   string `json:"environment_id"`
	Direct          bool   `json:"direct"`
	Groups          bool   `json:"groups"`
	CLI             bool   `json:"cli"`
	Notify          bool   `json:"notify"`
	VerificationURL string `json:"verification_url"`
	ExpiresAt       string `json:"expires_at"`
	Interval        int    `json:"interval"`
	Connection      struct {
		State string `json:"state"`
		Error string `json:"error"`
	} `json:"connection"`
}

func feishu(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: oac feishu add | ls | set <bot> | rm <bot>")
	}
	run := map[string]func([]string) error{"add": feishuAdd, "ls": feishuList, "set": feishuSet, "rm": feishuRemove}[args[0]]
	if run == nil {
		return fmt.Errorf("unknown command %q. usage: oac feishu add | ls | set <bot> | rm <bot>", "feishu "+args[0])
	}
	return run(args[1:])
}

// feishuWait is how often a registration is looked at when the plugin names no interval;
// tests shorten it.
var feishuWait = 3 * time.Second

func feishuAdd(args []string) error {
	fs := newFlags("feishu add")
	agent := fs.String("agent", "", "the agent the bot talks for, by name or id (default: the space's only agent)")
	env := fs.String("env", "", "the environment its sessions run in, by name or id (default: the space's only environment)")
	appID := fs.String("app-id", "", "use an existing Feishu app instead of creating one by scanning; its secret is read from stdin")
	lark := fs.Bool("lark", false, "with --app-id: the app is on Lark, not Feishu")
	cli := fs.Bool("cli", false, "let the agent use the Feishu CLI (lark-cli) as this bot")
	notify := fs.Bool("notify", false, "mention the requester in the topic after a group reply")
	noWait := fs.Bool("no-wait", false, "print the link to open and return, without waiting for the scan")
	asJSON := fs.Bool("json", false, "print the bot as JSON")
	if _, err := words(fs, args, 0, 0); err != nil {
		return err
	}
	c, err := loadClient()
	if err != nil {
		return err
	}
	body := map[string]any{}
	if *agent != "" {
		body["agent"] = *agent
	}
	if *env != "" {
		body["environment_id"] = *env
	}
	if *cli {
		body["cli"] = true
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "notify" {
			body["notify"] = *notify
		}
	})
	if *appID != "" {
		secret, err := io.ReadAll(stdin)
		if err != nil || strings.TrimSpace(string(secret)) == "" {
			return errors.New("--app-id needs the app secret on stdin")
		}
		body["app_id"], body["app_secret"] = *appID, strings.TrimSpace(string(secret))
		if *lark {
			body["brand"] = "lark"
		}
	}
	var bot feishuBot
	if err := c.call("POST", feishuAPI, body, &bot); err != nil {
		return err
	}
	if bot.Status == "pending" {
		fmt.Fprintln(stderr, "Scan this with Feishu, or open the link, and confirm. That creates the bot.")
		if f, ok := stderr.(*os.File); ok {
			if st, err := f.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
				fmt.Fprint(stderr, qrBlocks(bot.VerificationURL))
			}
		}
		if *noWait {
			fmt.Fprintf(stderr, "bot %s\n", bot.ID)
			if *asJSON {
				return printJSON(bot)
			}
			fmt.Fprintln(stdout, bot.VerificationURL)
			return nil
		}
		fmt.Fprintln(stderr, bot.VerificationURL)
		fmt.Fprintln(stderr, "Waiting for the scan...")
	}
	// Past the scan, the bot still has to connect to Feishu; a failure to do so is shown, not waited out.
	for connecting := 0; bot.Status == "pending" || (bot.Status == "active" && bot.Connection.State != "connected" && connecting < 10); {
		if bot.Status == "active" {
			connecting++
		}
		wait := feishuWait
		if bot.Interval > 0 && bot.Status == "pending" && feishuWait >= time.Second {
			wait = time.Duration(bot.Interval) * time.Second
		}
		time.Sleep(wait)
		if err := c.call("GET", feishuAPI+"/"+bot.ID, nil, &bot); err != nil {
			return err
		}
	}
	if *asJSON {
		if err := printJSON(bot); err != nil {
			return err
		}
	}
	switch {
	case bot.Status != "active":
		reason := map[string]string{
			"expired_token": "the code expired before it was confirmed",
			"access_denied": "the request was refused in Feishu",
		}[bot.Error]
		if reason == "" {
			reason = "Feishu did not create the app (" + bot.Error + ")"
		}
		return fmt.Errorf("no bot was created: %s. Run `oac feishu add` again", reason)
	case bot.Connection.State != "connected":
		return fmt.Errorf("bot %q (%s) was created but is not connected to Feishu yet: %s. `oac feishu ls` shows whether it gets there", bot.Name, bot.ID, bot.Connection.Error)
	}
	if !*asJSON {
		fmt.Fprintf(stdout, "Bot %q is connected (%s). Message it in Feishu, or add it to a group and mention it.\n", bot.Name, bot.ID)
	}
	return nil
}

func printJSON(v any) error {
	return json.NewEncoder(stdout).Encode(v)
}

func feishuList(args []string) error {
	fs := newFlags("feishu ls")
	asJSON := fs.Bool("json", false, "print the bots as JSON")
	if _, err := words(fs, args, 0, 0); err != nil {
		return err
	}
	c, err := loadClient()
	if err != nil {
		return err
	}
	var out struct {
		Data []feishuBot `json:"data"`
	}
	if err := c.call("GET", feishuAPI, nil, &out); err != nil {
		return err
	}
	if *asJSON {
		return printJSON(out.Data)
	}
	tw := tabwriter.NewWriter(stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tSTATUS\tAGENT\tCHATS\tCLI\tNOTIFY")
	for _, b := range out.Data {
		status := b.Status
		switch {
		case b.Status == "active" && b.Connection.State != "connected":
			status = b.Connection.State
			if b.Connection.Error != "" {
				status += ": " + b.Connection.Error
			}
		case b.Status == "active":
			status = "connected"
		case b.Status == "pending":
			status = "waiting for the scan"
		case b.Error != "":
			status += ": " + b.Error
		}
		var chats []string
		if b.Direct {
			chats = append(chats, "private")
		}
		if b.Groups {
			chats = append(chats, "groups")
		}
		name := b.Name
		if name == "" {
			name = "-"
		}
		cli := "off"
		if b.CLI {
			cli = "on"
		}
		notify := "off"
		if b.Notify {
			notify = "on"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", b.ID, name, status, b.Agent, strings.Join(chats, ", "), cli, notify)
	}
	return tw.Flush()
}

func feishuSet(args []string) error {
	fs := newFlags("feishu set")
	body := map[string]any{}
	text := func(name, field, usage string) {
		fs.Func(name, usage, func(v string) error { body[field] = v; return nil })
	}
	onOff := func(name, usage string) {
		fs.Func(name, usage+" (on or off)", func(v string) error {
			if v != "on" && v != "off" {
				return errors.New("want on or off")
			}
			body[name] = v == "on"
			return nil
		})
	}
	text("agent", "agent", "the agent the bot talks for, by name or id; conversations already going keep theirs")
	text("env", "environment_id", "the environment new sessions run in, by name or id")
	onOff("direct", "answer private chats")
	onOff("groups", "answer in groups where it is mentioned")
	onOff("enabled", "connected to Feishu at all")
	onOff("cli", "let the agent use the Feishu CLI (lark-cli) as this bot")
	onOff("notify", "mention the requester in the topic after a group reply")
	arg, err := words(fs, args, 1, 1)
	if err != nil {
		return err
	}
	if len(body) == 0 {
		return errors.New("nothing to change. usage: oac feishu set " + synopsis["feishu set"])
	}
	c, err := loadClient()
	if err != nil {
		return err
	}
	var bot feishuBot
	if err := c.call("PATCH", feishuAPI+"/"+arg[0], body, &bot); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Bot %q (%s) is updated.\n", bot.Name, bot.ID)
	return nil
}

func feishuRemove(args []string) error {
	fs := newFlags("feishu rm")
	arg, err := words(fs, args, 1, 1)
	if err != nil {
		return err
	}
	c, err := loadClient()
	if err != nil {
		return err
	}
	var out struct {
		Message string `json:"message"`
	}
	if err := c.call("DELETE", feishuAPI+"/"+arg[0], nil, &out); err != nil {
		return err
	}
	fmt.Fprintln(stdout, out.Message)
	return nil
}

// qrBlocks draws text as a QR code for a terminal, two modules to a character cell, in black
// on white whatever the terminal's own colours are: a code in inverted colours does not scan.
func qrBlocks(text string) string {
	code, err := qr.Encode(text, qr.L)
	if err != nil {
		return ""
	}
	const quiet = 2
	black := func(x, y int) bool {
		return x >= 0 && y >= 0 && x < code.Size && y < code.Size && code.Black(x, y)
	}
	var b strings.Builder
	for y := -quiet; y < code.Size+quiet; y += 2 {
		b.WriteString("\x1b[30;107m")
		for x := -quiet; x < code.Size+quiet; x++ {
			switch top, bottom := black(x, y), black(x, y+1); {
			case top && bottom:
				b.WriteString("█")
			case top:
				b.WriteString("▀")
			case bottom:
				b.WriteString("▄")
			default:
				b.WriteString(" ")
			}
		}
		b.WriteString("\x1b[0m\n")
	}
	return b.String()
}
