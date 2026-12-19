package main

// What the templates commands do beyond calling their route.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
)

// withFlagFields adds to a JSON body the fields the command has flags for: the id of what
// a refs flag names, and the value of a set flag.
func withFlagFields(c *client, o *op, in *parsed, body []byte) ([]byte, error) {
	fields := map[string]any{}
	for _, ref := range o.refs {
		if in.has(ref) {
			id, err := c.idOf(ref, in.get(ref))
			if err != nil {
				return nil, err
			}
			fields[ref+"_id"] = id
		}
	}
	for _, name := range o.set {
		if in.has(flagName(name)) {
			fields[name] = in.get(flagName(name))
		}
	}
	if len(fields) == 0 {
		return body, nil
	}
	if body != nil {
		dec := json.NewDecoder(bytes.NewReader(body))
		dec.UseNumber()
		given := map[string]any{}
		if err := dec.Decode(&given); err != nil || given == nil {
			return nil, fmt.Errorf("--data must be a JSON object to take flags beside it")
		}
		for k, v := range fields {
			given[k] = v
		}
		fields = given
	}
	return json.Marshal(fields)
}

// serverFields are what the server says of a template; the rest is its document.
var serverFields = []string{"type", "id", "version", "published", "created_at", "updated_at"}

// saveDocument writes a template without the server's fields, so that the file holds
// nothing of the space it was exported from, keys in the order the server gave them.
func saveDocument(raw []byte, output string) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if _, err := dec.Token(); err != nil {
		return err
	}
	var doc bytes.Buffer
	doc.WriteByte('{')
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return err
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return err
		}
		name, _ := key.(string)
		if slices.Contains(serverFields, name) {
			continue
		}
		if doc.Len() > 1 {
			doc.WriteByte(',')
		}
		quoted, _ := json.Marshal(name)
		doc.Write(quoted)
		doc.WriteByte(':')
		doc.Write(value)
	}
	doc.WriteByte('}')
	var out bytes.Buffer
	if err := json.Indent(&out, doc.Bytes(), "", "  "); err != nil {
		return err
	}
	out.WriteByte('\n')
	if output == "" {
		_, err := stdout.Write(out.Bytes())
		return err
	}
	if err := os.WriteFile(output, out.Bytes(), 0o644); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Saved %s (%d bytes)\n", output, out.Len())
	return nil
}

var plainWord = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// whatNext prints what using a template made and the command to run next: the connect
// link while the agent lacks credentials, a session otherwise.
func whatNext(raw []byte) error {
	type made struct{ ID, Name string }
	var used struct {
		Template struct {
			Name    string
			Version int64
		}
		Agent       *made
		Environment *made
		Skills      []struct{ ID, Name, Version, Action string }
		Build       *struct{ ID, Status string }
		Missing     []struct{ Name string } `json:"missing_credentials"`
		// DroppedFallback is the template's fallback model, left out because it cannot be
		// used here.
		DroppedFallback string `json:"dropped_fallback_model"`
	}
	if err := json.Unmarshal(raw, &used); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "Made from %s, version %d:\n", used.Template.Name, used.Template.Version)
	for _, sk := range used.Skills {
		how := map[string]string{"created": "new", "new_version": "new version " + sk.Version, "reused": "already there, version " + sk.Version}[sk.Action]
		fmt.Fprintf(stdout, "  skill        %s  %s  (%s)\n", sk.Name, sk.ID, how)
	}
	// A name stands for the thing in a command unless a shell would split it.
	arg := func(m *made, placeholder string) string {
		switch {
		case m == nil:
			return placeholder
		case plainWord.MatchString(m.Name):
			return m.Name
		}
		return m.ID
	}
	if env := used.Environment; env != nil {
		fmt.Fprintf(stdout, "  environment  %s  %s", env.Name, env.ID)
		if b := used.Build; b != nil {
			fmt.Fprintf(stdout, "  (build %s is %s)", b.ID, b.Status)
		}
		fmt.Fprintln(stdout)
	}
	if agent := used.Agent; agent != nil {
		fmt.Fprintf(stdout, "  agent        %s  %s\n", agent.Name, agent.ID)
	}
	if used.DroppedFallback != "" {
		fmt.Fprintf(stdout, "  The template's fallback model %s cannot be used here, so the agent has none.\n", used.DroppedFallback)
	}
	if len(used.Missing) > 0 {
		names := make([]string, len(used.Missing))
		for i, m := range used.Missing {
			names[i] = m.Name
		}
		fmt.Fprintf(stdout, "\nThe agent needs %s. Enter them with:\n  oac agents connect %s\n", strings.Join(names, ", "), arg(used.Agent, "<agent>"))
		return nil
	}
	fmt.Fprintf(stdout, "\nStart a session with:\n  oac sessions run \"<message>\" --agent %s --environment %s\n", arg(used.Agent, "<agent>"), arg(used.Environment, "<environment>"))
	return nil
}
