package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The templates commands take names where the API takes ids, send what their flags say,
// write an export without the server's fields, and say what to run after a use.
func TestTemplateCommands(t *testing.T) {
	const template = `{"type":"template","id":"tmpl_1","version":2,"published":false,"created_at":"2026-12-01T00:00:00.000Z","updated_at":"2026-12-02T00:00:00.000Z",` +
		`"name":"Weekly reports","agent":{"name":"reports","system":"Be <brief>.","model":{"id":"fast"}}}`
	used := `{"type":"template_use","template":{"id":"tmpl_1","name":"Weekly reports","version":2},"skills":[{"id":"skill_1","name":"greet","version":"2","action":"new_version"}],` +
		`"agent":{"id":"agent_9","name":"reports"},"environment":{"id":"env_9","name":"my reports"},"build":{"id":"envb_9","status":"waiting"},"missing_credentials":[{"name":"REPORTS_TOKEN","secret":true},{"name":"REPORTS_APP_ID"}]}`
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		requests = append(requests, strings.TrimSpace(r.Method+" "+r.URL.RequestURI()+" "+string(body)))
		switch r.Method + " " + r.URL.Path {
		case "GET /v1/agents":
			fmt.Fprint(w, `{"data":[{"id":"agent_1","name":"reports"}],"next_page":null}`)
		case "GET /v1/environments":
			fmt.Fprint(w, `{"data":[{"id":"env_1","name":"reports"}],"next_page":null}`)
		case "GET /v1/templates":
			fmt.Fprint(w, `{"data":[{"id":"tmpl_1","name":"Weekly reports","version":2,"published":true,"updated_at":"2026-12-02T00:00:00.000Z"}],"next_page":null}`)
		case "GET /v1/templates/tmpl_1", "POST /v1/templates", "POST /v1/templates/tmpl_1", "POST /v1/templates/tmpl_1/publish":
			fmt.Fprint(w, template)
		case "POST /v1/templates/tmpl_1/use":
			fmt.Fprint(w, used)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	t.Setenv("OAC_CONFIG_DIR", t.TempDir())
	t.Setenv("OAC_API_URL", srv.URL)
	t.Setenv("OAC_API_KEY", "key")
	sent := func(want ...string) {
		t.Helper()
		if strings.Join(requests, "\n") != strings.Join(want, "\n") {
			t.Errorf("requests:\n%s\nwant:\n%s", strings.Join(requests, "\n"), strings.Join(want, "\n"))
		}
		requests = nil
	}

	if out, _, err := output(t, "templates", "list"); err != nil || out != "ID      NAME            VERSION  PUBLISHED  UPDATED_AT\ntmpl_1  Weekly reports  2        true       2026-12-02T00:00:00.000Z\n" {
		t.Errorf("list: %v\n%s", err, out)
	}
	requests = nil

	// create reads the agent and the environment by name, or takes an id as it is.
	if _, _, err := output(t, "templates", "create", "-f", "name=Weekly reports", "--agent", "reports", "--environment", "env_1"); err != nil {
		t.Fatal(err)
	}
	sent("GET /v1/agents?limit=100", "GET /v1/environments?limit=100", `POST /v1/templates {"agent_id":"agent_1","environment_id":"env_1","name":"Weekly reports"}`)
	if _, _, err := output(t, "templates", "update", "Weekly reports", "--agent", "agent_7", "-d", `{"description":"New"}`); err != nil {
		t.Fatal(err)
	}
	sent("GET /v1/templates?limit=100", "GET /v1/agents?limit=100", `POST /v1/templates/tmpl_1 {"agent_id":"agent_7","description":"New"}`)

	// export writes the document alone, keys in the server's order; import sends a file as it is.
	file := filepath.Join(t.TempDir(), "reports.json")
	if out, _, err := output(t, "templates", "export", "Weekly reports", "-o", file); err != nil || !strings.HasPrefix(out, "Saved "+file) {
		t.Fatalf("export: %v %s", err, out)
	}
	const document = "{\n  \"name\": \"Weekly reports\",\n  \"agent\": {\n    \"name\": \"reports\",\n    \"system\": \"Be <brief>.\",\n    \"model\": {\n      \"id\": \"fast\"\n    }\n  }\n}\n"
	if saved, _ := os.ReadFile(file); string(saved) != document {
		t.Errorf("the exported file:\n%s", saved)
	}
	if out, _, err := output(t, "templates", "export", "tmpl_1", "--version", "1"); err != nil || out != document {
		t.Errorf("export to stdout: %v\n%s", err, out)
	}
	sent("GET /v1/templates?limit=100", "GET /v1/templates/tmpl_1", "GET /v1/templates?limit=100", "GET /v1/templates/tmpl_1?version=1")
	if out, _, err := output(t, "templates", "import", file); err != nil || !strings.Contains(out, `"id": "tmpl_1"`) {
		t.Errorf("import: %v %s", err, out)
	}
	sent("POST /v1/templates " + strings.TrimSpace(document))
	if _, _, err := output(t, "templates", "import"); err == nil || !strings.Contains(err.Error(), "missing the file. Usage: oac templates import <file|->") {
		t.Errorf("import without a file: %v", err)
	}

	// use says what was made and, while credentials are missing, how to enter them.
	out, _, err := output(t, "templates", "use", "Weekly reports", "--name", "my reports", "--model", "fast")
	if err != nil || out != "Made from Weekly reports, version 2:\n"+
		"  skill        greet  skill_1  (new version 2)\n"+
		"  environment  my reports  env_9  (build envb_9 is waiting)\n"+
		"  agent        reports  agent_9\n\n"+
		"The agent needs REPORTS_TOKEN, REPORTS_APP_ID. Enter them with:\n  oac agents connect reports\n" {
		t.Errorf("use: %v\n%s", err, out)
	}
	sent("GET /v1/templates?limit=100", `POST /v1/templates/tmpl_1/use {"model":"fast","name":"my reports"}`)
	// With nothing missing, the next thing is a session; a name a shell would split goes by id.
	used = strings.Replace(used, `[{"name":"REPORTS_TOKEN","secret":true},{"name":"REPORTS_APP_ID"}]`, `[]`, 1)
	if out, _, err := output(t, "templates", "use", "tmpl_1"); err != nil || !strings.HasSuffix(out, "\nStart a session with:\n  oac sessions run \"<message>\" --agent reports --environment env_9\n") {
		t.Errorf("use with nothing missing: %v\n%s", err, out)
	}
	sent("GET /v1/templates?limit=100", `POST /v1/templates/tmpl_1/use {}`)
	if out, _, err := output(t, "templates", "use", "tmpl_1", "--json"); err != nil || !strings.Contains(out, `"type": "template_use"`) {
		t.Errorf("use --json: %v\n%s", err, out)
	}
	if out, _, _ := output(t, "templates", "use", "--help"); !strings.Contains(out, "--name <value>") || !strings.Contains(out, "--model <value>") || !strings.Contains(out, "POST /v1/templates/{template_id}/use") {
		t.Errorf("use --help:\n%s", out)
	}
	requests = nil
	if _, _, err := output(t, "templates", "publish", "Weekly reports"); err != nil {
		t.Fatal(err)
	}
	sent("GET /v1/templates?limit=100", "POST /v1/templates/tmpl_1/publish")
}

// An agent's model and fallback model have flags of their own, and using a template says
// when the template's fallback model was left out.
func TestFallbackModelFlags(t *testing.T) {
	f := &fakeServer{answers: map[string]string{
		"POST /v1/agents":             `{"id":"agent_1"}`,
		"POST /v1/agents/agent_1":     `{"id":"agent_1"}`,
		"GET /v1/templates?limit=100": `{"data":[{"id":"tmpl_1","name":"Backed"}],"next_page":null}`,
		"POST /v1/templates/tmpl_1/use": `{"type":"template_use","template":{"id":"tmpl_1","name":"Backed","version":1},"skills":[],` +
			`"agent":{"id":"agent_9","name":"helper"},"missing_credentials":[],"dropped_fallback_model":"backup"}`,
	}}
	f.start(t)
	if _, _, err := output(t, "agents", "create", "-f", "name=helper", "--model", "fast", "--fallback-model", "backup"); err != nil {
		t.Fatal(err)
	}
	if got := f.bodies[len(f.bodies)-1]; got != `{"fallback_model":"backup","model":"fast","name":"helper"}` {
		t.Errorf("create sent %s", got)
	}
	if _, _, err := output(t, "agents", "update", "agent_1", "--fallback-model", "other"); err != nil {
		t.Fatal(err)
	}
	if got := f.bodies[len(f.bodies)-1]; got != `{"fallback_model":"other"}` {
		t.Errorf("update sent %s", got)
	}
	out, _, err := output(t, "templates", "use", "Backed", "--fallback-model", "second")
	if err != nil || !strings.Contains(out, "  agent        helper  agent_9\n  The template's fallback model backup cannot be used here, so the agent has none.\n") {
		t.Errorf("use: %v\n%s", err, out)
	}
	if got := f.bodies[len(f.bodies)-1]; got != `{"fallback_model":"second"}` {
		t.Errorf("use sent %s", got)
	}
}
