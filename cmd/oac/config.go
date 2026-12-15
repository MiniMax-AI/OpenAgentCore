package main

// The config file holds named profiles: a server and the credential to use there.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

const defaultProfile = "default"

// profile is one server and one credential for it: an API key, or the session of an
// account with the space it acts in.
type profile struct {
	APIURL       string `json:"api_url,omitempty"`
	ConsoleURL   string `json:"console_url,omitempty"`
	APIKey       string `json:"api_key,omitempty"`
	SessionToken string `json:"session_token,omitempty"`
	GroupID      string `json:"group_id,omitempty"`
	Email        string `json:"email,omitempty"`
}

type config struct {
	Current  string              `json:"current"`
	Profiles map[string]*profile `json:"profiles"`
}

func configPath() (string, error) {
	if dir := os.Getenv("OAC_CONFIG_DIR"); dir != "" {
		return filepath.Join(dir, "config.json"), nil
	}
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

func loadConfig() (*config, error) {
	cfg := &config{Current: defaultProfile, Profiles: map[string]*profile{}}
	path, err := configPath()
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return cfg, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("%s is not valid JSON. Fix it, or delete it and run `oac login` again", path)
	}
	if cfg.Current == "" {
		cfg.Current = defaultProfile
	}
	if cfg.Profiles == nil {
		cfg.Profiles = map[string]*profile{}
	}
	for name, p := range cfg.Profiles {
		if p == nil {
			delete(cfg.Profiles, name)
		}
	}
	return cfg, nil
}

// save writes the file for its owner only, and whole: a reader never sees half of it.
func (cfg *config) save() error {
	path, err := configPath()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(cfg, "", "  ")
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (cfg *config) names() []string {
	names := make([]string, 0, len(cfg.Profiles))
	for name := range cfg.Profiles {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func (p *profile) credential() string {
	switch {
	case p.APIKey != "":
		return "API key"
	case p.SessionToken != "":
		return "account"
	}
	return "-"
}

const profileHelp = `Usage: oac profile [list | use <name> | delete <name>] [--json]

The profiles in the config file: one server and one credential each.

  oac profile list            The profiles; * marks the current one
  oac profile use <name>      Make a profile the current one
  oac profile delete <name>   Forget a profile

"oac login --profile <name>" creates one. --profile or OAC_PROFILE picks one for a command.`

func profileCommand(argv []string) error {
	in, err := parseArgs("profile", []flagSpec{{name: "json"}}, argv)
	if err != nil || in.help {
		return orHelp(err, in, profileHelp)
	}
	action, rest := "list", in.args
	if len(rest) > 0 {
		action, rest = rest[0], rest[1:]
	}
	want := 1
	if action == "list" {
		want = 0
	}
	if (action != "list" && action != "use" && action != "delete") || len(rest) != want {
		return errors.New("usage: oac profile [list | use <name> | delete <name>]")
	}
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	if action == "list" {
		rows := []map[string]any{}
		for _, name := range cfg.names() {
			p := cfg.Profiles[name]
			mark := ""
			if name == cfg.Current {
				mark = "*"
			}
			rows = append(rows, map[string]any{"current": mark, "name": name, "api_url": p.APIURL, "email": p.Email, "credential": p.credential(), "group_id": p.GroupID})
		}
		if in.has("json") {
			for _, row := range rows {
				row["current"] = row["current"] == "*"
			}
			return prettyJSON(map[string]any{"current": cfg.Current, "data": rows})
		}
		if len(rows) == 0 {
			fmt.Fprintln(stderr, "No profiles. `oac login` creates one.")
			return nil
		}
		printTable([]string{"current", "name", "api_url", "email", "credential", "group_id"}, rows)
		return nil
	}
	name := rest[0]
	if cfg.Profiles[name] == nil {
		return fmt.Errorf("no profile %q. `oac profile list` shows them; `oac login --profile %s` creates it", name, name)
	}
	if action == "use" {
		cfg.Current = name
	} else {
		delete(cfg.Profiles, name)
		if cfg.Current == name {
			cfg.Current = append(cfg.names(), defaultProfile)[0]
		}
	}
	if err := cfg.save(); err != nil {
		return err
	}
	if action == "delete" {
		fmt.Fprintf(stdout, "Deleted profile %s.\n", name)
	}
	fmt.Fprintf(stdout, "Current profile: %s.\n", cfg.Current)
	return nil
}

const spaceHelp = `Usage: oac space [list | use <id-or-name>] [--json]

  oac space               The server, who is signed in, and the current space
  oac space list          The spaces this sign-in can act in
  oac space use <space>   Make a space the current one of the profile

An API key belongs to one space. An account signed in with "oac login --email" acts in the
spaces it is a member of, and an administrator's account in every space.`

// space is a space as /auth/me and /workspaces give it.
type space struct {
	ID   string `json:"group_id"`
	Name string `json:"group_name"`
	Role string `json:"role,omitempty"`
}

type whoami struct {
	CurrentGroupID string  `json:"current_group_id"`
	IsAdmin        bool    `json:"is_admin"`
	Groups         []space `json:"groups"`
	User           *struct {
		Email string `json:"email"`
	} `json:"user"`
}

func (c *client) whoami() (*whoami, error) {
	var me whoami
	return &me, c.call("GET", "/v1/console/auth/me", nil, &me)
}

// spaces lists where the sign-in can act: its memberships, and for an administrator's
// account every space, since it may switch into any.
func (c *client) spaces(me *whoami) ([]space, error) {
	if !me.IsAdmin || c.token == "" {
		return me.Groups, nil
	}
	var all struct{ Data []space }
	if err := c.call("GET", "/v1/console/workspaces", nil, &all); err != nil {
		return nil, err
	}
	for i, s := range all.Data {
		for _, own := range me.Groups {
			if own.ID == s.ID {
				all.Data[i].Role = own.Role
			}
		}
	}
	return all.Data, nil
}

func spaceCommand(argv []string) error {
	in, err := parseArgs("space", append([]flagSpec{{name: "json"}}, connFlags...), argv)
	if err != nil || in.help {
		return orHelp(err, in, spaceHelp)
	}
	action, rest := "show", in.args
	if len(rest) > 0 {
		action, rest = rest[0], rest[1:]
	}
	want := 0
	if action == "use" {
		want = 1
	}
	if (action != "show" && action != "list" && action != "use") || len(rest) != want {
		return errors.New("usage: oac space [list | use <id-or-name>]")
	}
	c, err := connect(in)
	if err != nil {
		return err
	}
	me, err := c.whoami()
	if err != nil {
		return err
	}
	spaces, err := c.spaces(me)
	if err != nil {
		return err
	}
	current := space{ID: me.CurrentGroupID}
	for _, s := range spaces {
		if s.ID == me.CurrentGroupID {
			current = s
		}
	}
	switch action {
	case "show":
		who := "API key"
		if me.User != nil {
			who = me.User.Email
		}
		if in.has("json") {
			return prettyJSON(map[string]any{"profile": c.profileName, "server": c.URL, "signed_in": who, "space": current})
		}
		fmt.Fprintf(stdout, "Profile:    %s\nServer:     %s\nSigned in:  %s\nSpace:      %s (%s)\n", c.profileName, c.URL, who, current.Name, current.ID)
	case "list":
		rows := make([]map[string]any, len(spaces))
		for i, s := range spaces {
			mark := ""
			if s.ID == me.CurrentGroupID {
				mark = "*"
			}
			rows[i] = map[string]any{"current": mark, "id": s.ID, "name": s.Name, "role": s.Role}
		}
		if in.has("json") {
			return prettyJSON(map[string]any{"current": me.CurrentGroupID, "data": spaces})
		}
		printTable([]string{"current", "id", "name", "role"}, rows)
	case "use":
		if c.token == "" {
			return errors.New("an API key belongs to one space and cannot switch. Sign in with an account: oac login --email <email>")
		}
		if !c.stored {
			return errors.New("there is no profile to keep the space in. Run `oac login` first, or pass --group-id with each command")
		}
		var match []space
		for _, s := range spaces {
			if s.ID == rest[0] || strings.EqualFold(s.Name, rest[0]) {
				match = append(match, s)
			}
		}
		if len(match) == 0 {
			return fmt.Errorf("no space is called %q. `oac space list` shows them", rest[0])
		}
		if len(match) > 1 {
			return fmt.Errorf("%d spaces are called %q. Pass the id of one; `oac space list` shows them", len(match), rest[0])
		}
		cfg, err := loadConfig()
		if err != nil {
			return err
		}
		cfg.Profiles[c.profileName].GroupID = match[0].ID
		if err := cfg.save(); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Space: %s (%s).\n", match[0].Name, match[0].ID)
	}
	return nil
}
