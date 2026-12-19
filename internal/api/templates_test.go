package api_test

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// templateSpaces is an installation with an administrator and three spaces, each with a
// key: the one that builds something, and two that get it as a template.
type templateSpaces struct {
	*identityStack
	t      *testing.T
	maker  string
	second string
	third  string
}

func newTemplateSpaces(t *testing.T) *templateSpaces {
	// The environment of working is given more than a sandbox has by default.
	st := newIdentityStack(t, func(cp *api.ControlPlane) {
		cp.SandboxMaxResources = contracts.EnvironmentResources{CPUs: 2, MemoryMiB: 2048}
	})
	st.connectModel(t, "fast")
	ts := &templateSpaces{identityStack: st, t: t, maker: st.userKey}
	for name, key := range map[string]*string{"Team Green": &ts.second, "Team Red": &ts.third} {
		resp, body, raw := doReq(t, http.DefaultClient, "POST", st.url+"/v1/console/groups", "", "", st.admin, map[string]any{"name": name, "with_key": true})
		if resp.StatusCode != 200 {
			t.Fatalf("a space: %d %s", resp.StatusCode, raw)
		}
		*key = body["first_key"].(map[string]any)["api_key"].(string)
	}
	return ts
}

// call sends a request with a key and expects the status.
func (ts *templateSpaces) call(key, method, path string, body any, want int) (map[string]any, string) {
	ts.t.Helper()
	status, out, raw := jsonReq(ts.t, method, ts.url+path, key, body)
	if status != want {
		ts.t.Fatalf("%s %s: %d, want %d: %s", method, path, status, want, raw)
	}
	return out, raw
}

// refused expects the status and a message that holds the words.
func (ts *templateSpaces) refused(key, method, path string, body any, want int, words string) {
	ts.t.Helper()
	out, raw := ts.call(key, method, path, body, want)
	if failure, _ := out["error"].(map[string]any); failure == nil || !strings.Contains(failure["message"].(string), words) {
		ts.t.Errorf("%s %s: %s\nwant the message to hold %q", method, path, raw, words)
	}
}

func (ts *templateSpaces) list(key, path string) []map[string]any {
	ts.t.Helper()
	out, _ := ts.call(key, "GET", path, nil, 200)
	var items []map[string]any
	for _, item := range out["data"].([]any) {
		items = append(items, item.(map[string]any))
	}
	return items
}

// skill uploads a skill, or with an id a new version of one.
func (ts *templateSpaces) skill(key, id, display string, files map[string]string) string {
	ts.t.Helper()
	var parts []struct {
		Field    string
		Filename string
		Mime     string
		Content  []byte
	}
	for name, content := range files {
		parts = append(parts, struct {
			Field    string
			Filename string
			Mime     string
			Content  []byte
		}{"files[]", name, "", []byte(content)})
	}
	path, fields := "/v1/skills", map[string]string{"display_name": display}
	if id != "" {
		path, fields = "/v1/skills/"+id+"/versions", nil
	}
	resp, raw := multipartRequest(ts.t, ts.url+path, key, fields, parts)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode != 200 {
		ts.t.Fatalf("upload a skill: %d %s", resp.StatusCode, raw)
	}
	return out["id"].(string)
}

// skillFiles downloads a version of a skill and returns its files by path.
func (ts *templateSpaces) skillFiles(key, id, version string) map[string]string {
	ts.t.Helper()
	req, _ := http.NewRequest("GET", ts.url+"/v1/skills/"+id+"/versions/"+version+"/content", nil)
	req.Header.Set("x-api-key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		ts.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		ts.t.Fatalf("skill %s version %s: %d %v", id, version, resp.StatusCode, err)
	}
	files := map[string]string{}
	for _, f := range zr.File {
		rc, _ := f.Open()
		content, _ := io.ReadAll(rc)
		rc.Close()
		files[f.Name] = string(content)
	}
	return files
}

const (
	greetSkill = "---\nname: greet\ndescription: How to greet\n---\nSay hello <politely> & briefly.\n"
	notText    = "\x89PNG\x00\xff\xfe"
)

// working builds in the maker's space what a template is saved from: a skill, a vault
// with a secret, an environment with software, a setup script, resources and variables,
// and an agent that uses all of them.
func (ts *templateSpaces) working() (agent, env map[string]any, skillID, vaultID string) {
	ts.t.Helper()
	skillID = ts.skill(ts.maker, "", "Greeting", map[string]string{"greet/SKILL.md": greetSkill, "greet/scripts/hi.sh": "echo hi\n", "greet/logo.bin": notText})
	vault, _ := ts.call(ts.maker, "POST", "/v1/vaults", map[string]any{"display_name": "Reports"}, 200)
	vaultID = vault["id"].(string)
	ts.call(ts.maker, "POST", "/v1/vaults/"+vaultID+"/credentials", map[string]any{"auth": map[string]any{
		"type": "environment_variable", "secret_name": "REPORTS_TOKEN", "secret_value": "tok-VALUE-4f1c9a",
		"networking": map[string]any{"type": "limited", "allowed_hosts": []string{"api.example.com"}}}}, 200)
	env, _ = ts.call(ts.maker, "POST", "/v1/environments", map[string]any{
		"name": "reports", "description": "Python with the reports tool", "metadata": map[string]any{"team": "blue"},
		"config": map[string]any{"type": "cloud", "packages": map[string]any{"pip": []string{"requests"}, "apt": []string{"jq"}},
			"setup":      `printf %s "$REPORTS_TOKEN" | reports config init --app-id "$REPORTS_APP_ID" --token-stdin`,
			"resources":  map[string]any{"cpus": 2, "memory_mib": 1536},
			"env":        map[string]any{"REPORTS_REGION": "cn-north"},
			"networking": map[string]any{"type": "limited", "allowed_hosts": []string{"api.example.com"}, "allow_package_managers": true}},
	}, 200)
	agent, _ = ts.call(ts.maker, "POST", "/v1/agents", map[string]any{
		"name": "reports", "description": "Writes the weekly report", "model": "fast", "system": "You write <short> reports.",
		"tools":       []any{map[string]any{"type": "agent_toolset_20260401"}, map[string]any{"type": "mcp_toolset", "mcp_server_name": "docs"}},
		"mcp_servers": []any{map[string]any{"type": "url", "name": "docs", "url": "https://docs.example.com/mcp"}},
		"skills":      []any{map[string]any{"skill_id": skillID}},
		"vault_ids":   []string{vaultID},
		"credentials": []any{map[string]any{"name": "REPORTS_TOKEN", "secret": true, "allowed_hosts": []string{"api.example.com"}}, map[string]any{"name": "REPORTS_APP_ID"}},
		"metadata":    map[string]any{"owner": "blue"},
	}, 200)
	return agent, env, skillID, vaultID
}

// without returns a copy of an object less some keys, for comparing two things that
// differ in their ids and times only.
func without(obj map[string]any, keys ...string) map[string]any {
	out := map[string]any{}
	for k, v := range obj {
		out[k] = v
	}
	for _, k := range keys {
		delete(out, k)
	}
	return out
}

// A working agent with its environment and skill is saved as a template; the document
// goes to another space as a file, and using it there makes the same three things, with
// nothing of the first space in them.
func TestTemplateSaveExportImportUse(t *testing.T) {
	ts := newTemplateSpaces(t)
	agent, env, skillID, vaultID := ts.working()
	agentID, envID := agent["id"].(string), env["id"].(string)

	saved, raw := ts.call(ts.maker, "POST", "/v1/templates", map[string]any{
		"name": "Weekly reports", "description": "Writes the weekly report from the tickets", "icon": "R", "tags": []string{"reports", "weekly"},
		"examples": []string{"Write this week's report."}, "author": "Team Blue", "agent_id": agentID, "environment_id": envID,
	}, 200)
	templateID := saved["id"].(string)
	if saved["type"] != "template" || saved["version"] != float64(1) || saved["published"] != false || !strings.HasPrefix(templateID, "tmpl_") {
		t.Fatalf("a saved template: %s", raw)
	}
	// No id of the space, no vault, no value. The template's own id is the only one.
	for what, leak := range map[string]string{"the agent id": agentID, "the environment id": envID, "the skill id": skillID, "the vault id": vaultID,
		"a vault": "vault_ids", "the secret": "tok-VALUE-4f1c9a", "the space": ts.userWS, "a skill id": "skill_id", "a build": "envb_", "the harness version": `"version":"7"`} {
		if strings.Contains(raw, leak) {
			t.Errorf("the template holds %s (%s): %s", what, leak, raw)
		}
	}
	doc := saved["agent"].(map[string]any)
	if !reflect.DeepEqual(doc["credentials"], agent["credentials"]) || !reflect.DeepEqual(doc["skills"], []any{map[string]any{"name": "greet"}}) ||
		doc["harness"] != nil || !reflect.DeepEqual(doc["model"], map[string]any{"id": "fast"}) ||
		doc["system"] != "You write <short> reports." {
		t.Errorf("the agent of the template: %v", doc)
	}
	if got := saved["environment"].(map[string]any); !reflect.DeepEqual(got, map[string]any{"name": "reports", "description": "Python with the reports tool", "config": env["config"], "metadata": map[string]any{"team": "blue"}}) {
		t.Errorf("the environment of the template: %v", got)
	}
	skill := saved["skills"].([]any)[0].(map[string]any)
	files := map[string]any{}
	for _, f := range skill["files"].([]any) {
		files[f.(map[string]any)["path"].(string)] = without(f.(map[string]any), "path")
	}
	if skill["name"] != "greet" || skill["display_name"] != "Greeting" || !reflect.DeepEqual(files, map[string]any{
		"SKILL.md": map[string]any{"content": greetSkill}, "scripts/hi.sh": map[string]any{"content": "echo hi\n"}, "logo.bin": map[string]any{"content_base64": "iVBORwD//g=="}}) {
		t.Errorf("the skill of the template: %v", skill)
	}

	// The list shows the same without the files, and the stored document reads as typed.
	if listed := ts.list(ts.maker, "/v1/templates"); len(listed) != 1 || listed[0]["id"] != templateID || strings.Contains(strings.Join(mapKeys(listed[0]["skills"].([]any)[0].(map[string]any)), ","), "files") {
		t.Errorf("the list: %v", listed)
	}

	// Another space cannot see it. It gets the document as a file and imports it.
	ts.refused(ts.second, "GET", "/v1/templates/"+templateID, nil, 404, "not found")
	ts.refused(ts.second, "POST", "/v1/templates/"+templateID+"/use", nil, 404, "not found")
	if listed := ts.list(ts.second, "/v1/templates"); len(listed) != 0 {
		t.Errorf("another space lists it: %v", listed)
	}
	exported, _ := ts.call(ts.maker, "GET", "/v1/templates/"+templateID, nil, 200)
	imported, _ := ts.call(ts.second, "POST", "/v1/templates", exported, 200)
	importedID := imported["id"].(string)
	if importedID == templateID || !reflect.DeepEqual(without(imported, "id", "created_at", "updated_at"), without(exported, "id", "created_at", "updated_at")) {
		t.Fatalf("an imported template:\n%v\n%v", imported, exported)
	}

	used, raw := ts.call(ts.second, "POST", "/v1/templates/"+importedID+"/use", nil, 200)
	madeAgent, madeEnv := used["agent"].(map[string]any), used["environment"].(map[string]any)
	if !reflect.DeepEqual(used["template"], map[string]any{"id": importedID, "name": "Weekly reports", "version": float64(1)}) ||
		!reflect.DeepEqual(used["missing_credentials"], agent["credentials"]) ||
		used["build"].(map[string]any)["status"] != "waiting" || used["build"].(map[string]any)["id"] != madeEnv["latest_build_id"] {
		t.Fatalf("the answer of a use: %s", raw)
	}
	madeSkill := used["skills"].([]any)[0].(map[string]any)
	if madeSkill["action"] != "created" || madeSkill["name"] != "greet" || madeSkill["version"] != "1" {
		t.Errorf("the skill of a use: %v", madeSkill)
	}
	// What was made is what was saved, but for its ids, its vaults and where it came from.
	differs := []string{"id", "created_at", "updated_at", "vault_ids", "skills", "metadata"}
	if !reflect.DeepEqual(without(madeAgent, differs...), without(agent, differs...)) {
		t.Errorf("the agent made:\n%v\nthe agent saved:\n%v", madeAgent, agent)
	}
	if _, has := madeAgent["vault_ids"]; has || !reflect.DeepEqual(madeAgent["metadata"], map[string]any{"owner": "blue", "template_id": importedID, "template_version": "1"}) ||
		!reflect.DeepEqual(madeAgent["skills"], []any{map[string]any{"type": "custom", "skill_id": madeSkill["id"], "version": "1"}}) ||
		madeAgent["harness"] != nil {
		t.Errorf("the agent made: %v", madeAgent)
	}
	if !reflect.DeepEqual(without(madeEnv, "id", "created_at", "updated_at", "latest_build_id", "metadata"), without(env, "id", "created_at", "updated_at", "latest_build_id", "metadata")) ||
		!reflect.DeepEqual(madeEnv["metadata"], map[string]any{"team": "blue", "template_id": importedID, "template_version": "1"}) {
		t.Errorf("the environment made:\n%v\nthe environment saved:\n%v", madeEnv, env)
	}
	theirs, _ := ts.call(ts.second, "GET", "/v1/skills/"+madeSkill["id"].(string), nil, 200)
	ours, _ := ts.call(ts.maker, "GET", "/v1/skills/"+skillID, nil, 200)
	if !reflect.DeepEqual(without(theirs, "id", "created_at", "updated_at"), without(ours, "id", "created_at", "updated_at")) ||
		!reflect.DeepEqual(ts.skillFiles(ts.second, madeSkill["id"].(string), "1"), ts.skillFiles(ts.maker, skillID, "1")) {
		t.Errorf("the skill made: %v, saved: %v", theirs, ours)
	}
	// The build it started is the environment's, as when an environment is saved.
	if builds := ts.list(ts.second, "/v1/environments/"+madeEnv["id"].(string)+"/builds"); len(builds) != 1 || builds[0]["status"] != "waiting" {
		t.Errorf("the builds of the environment made: %v", builds)
	}
	// The agent can now be connected: the link asks for both credentials.
	link, _ := ts.call(ts.second, "POST", "/v1/agents/"+madeAgent["id"].(string)+"/connect", nil, 200)
	if !reflect.DeepEqual(link["credentials"], agent["credentials"]) {
		t.Errorf("the connect link of the agent made: %v", link)
	}

	// The same name again is refused, with the reason, and nothing is added.
	count := func() [4]int {
		return [4]int{len(ts.list(ts.second, "/v1/agents")), len(ts.list(ts.second, "/v1/environments")), len(ts.list(ts.second, "/v1/skills")),
			len(ts.list(ts.second, "/v1/skills/"+madeSkill["id"].(string)+"/versions"))}
	}
	before := count()
	ts.refused(ts.second, "POST", "/v1/templates/"+importedID+"/use", nil, 409, `An agent named "reports" is already in this space (`+madeAgent["id"].(string)+`). Pass another name.`)
	if after := count(); after != before {
		t.Errorf("a refused use added something: %v then %v", before, after)
	}
	// Under another name it is made again, and the skill, unchanged, is the one already there.
	again, _ := ts.call(ts.second, "POST", "/v1/templates/"+importedID+"/use", map[string]any{"name": "reports-2"}, 200)
	if again["agent"].(map[string]any)["name"] != "reports-2" || again["environment"].(map[string]any)["name"] != "reports-2" ||
		!reflect.DeepEqual(again["skills"], []any{map[string]any{"id": madeSkill["id"], "name": "greet", "version": "1", "action": "reused"}}) {
		t.Errorf("a use under another name: %v", again)
	}

	// The maker changes the skill and saves the template again from the agent: version 2.
	ts.skill(ts.maker, skillID, "", map[string]string{"greet/SKILL.md": greetSkill + "Then ask how they are.\n"})
	ts.call(ts.maker, "POST", "/v1/agents/"+agentID, map[string]any{"skills": []any{map[string]any{"skill_id": skillID}}}, 200)
	second, _ := ts.call(ts.maker, "POST", "/v1/templates/"+templateID, map[string]any{"agent_id": agentID, "description": "Now asks how you are"}, 200)
	if second["version"] != float64(2) || second["name"] != "Weekly reports" || second["description"] != "Now asks how you are" || second["environment"] == nil ||
		len(second["skills"].([]any)[0].(map[string]any)["files"].([]any)) != 1 {
		t.Fatalf("a second version: %v", second)
	}
	versions := ts.list(ts.maker, "/v1/templates/"+templateID+"/versions")
	first, _ := ts.call(ts.maker, "GET", "/v1/templates/"+templateID+"?version=1", nil, 200)
	if len(versions) != 2 || versions[0]["version"] != float64(2) || versions[1]["version"] != float64(1) || first["description"] != "Writes the weekly report from the tickets" ||
		len(first["skills"].([]any)[0].(map[string]any)["files"].([]any)) != 3 {
		t.Errorf("the versions: %v, the first: %v", versions, first)
	}
	// The other space takes the new document as a new version of its own template. What it
	// made from the first version stays as it was; a new use gets a new version of the skill.
	madeBefore, _ := ts.call(ts.second, "GET", "/v1/agents/"+madeAgent["id"].(string), nil, 200)
	ts.call(ts.second, "PATCH", "/v1/templates/"+importedID, second, 200)
	if madeAfter, _ := ts.call(ts.second, "GET", "/v1/agents/"+madeAgent["id"].(string), nil, 200); !reflect.DeepEqual(madeAfter, madeBefore) || madeAfter["version"] != float64(2) {
		// Version 2 of the agent is the vault the connect link gave it.
		t.Errorf("a later version of the template changed what the first made:\n%v\n%v", madeBefore, madeAfter)
	}
	third, _ := ts.call(ts.second, "POST", "/v1/templates/"+importedID+"/use", map[string]any{"name": "reports-3"}, 200)
	if !reflect.DeepEqual(third["skills"], []any{map[string]any{"id": madeSkill["id"], "name": "greet", "version": "2", "action": "new_version"}}) ||
		third["agent"].(map[string]any)["metadata"].(map[string]any)["template_version"] != "2" ||
		!reflect.DeepEqual(ts.skillFiles(ts.second, madeSkill["id"].(string), "2"), map[string]string{"greet/SKILL.md": greetSkill + "Then ask how they are.\n"}) {
		t.Errorf("a use of the second version: %v", third)
	}
	if pinned := again["agent"].(map[string]any)["skills"].([]any)[0].(map[string]any)["version"]; pinned != "1" {
		t.Errorf("the agent of the first version is pinned to skill version %v", pinned)
	}

	// Deleting a template leaves what it made.
	ts.call(ts.second, "DELETE", "/v1/templates/"+importedID, nil, 200)
	ts.refused(ts.second, "GET", "/v1/templates/"+importedID, nil, 404, "not found")
	ts.call(ts.second, "GET", "/v1/agents/"+madeAgent["id"].(string), nil, 200)
}

func mapKeys(m map[string]any) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}

// A published template is listed, read and used by every space, and changed by
// administrators only. Unpublished, it is its own space's again.
func TestTemplatePublish(t *testing.T) {
	ts := newTemplateSpaces(t)
	agent, env, _, _ := ts.working()
	saved, _ := ts.call(ts.maker, "POST", "/v1/templates", map[string]any{"name": "Weekly reports", "agent_id": agent["id"], "environment_id": env["id"]}, 200)
	id := saved["id"].(string)
	path := "/v1/templates/" + id
	admin := func(method, path, group string, body any, want int) map[string]any {
		t.Helper()
		resp, out, raw := doReq(t, http.DefaultClient, method, ts.url+path, "", group, ts.admin, body)
		if resp.StatusCode != want {
			t.Fatalf("the administrator: %s %s: %d, want %d: %s", method, path, resp.StatusCode, want, raw)
		}
		return out
	}

	// Its space cannot publish it; the administrator can, from inside that space.
	ts.refused(ts.maker, "POST", path+"/publish", nil, 403, "Only an administrator can publish a template")
	admin("GET", path, "", nil, 404)
	if out := admin("POST", path+"/publish", ts.userWS, nil, 200); out["published"] != true {
		t.Fatalf("published: %v", out)
	}

	// Every space lists it, marked, reads it and uses it.
	for who, key := range map[string]string{"its own space": ts.maker, "another space": ts.third} {
		if listed := ts.list(key, "/v1/templates"); len(listed) != 1 || listed[0]["id"] != id || listed[0]["published"] != true {
			t.Errorf("%s lists: %v", who, listed)
		}
	}
	if got, raw := ts.call(ts.third, "GET", path, nil, 200); got["name"] != "Weekly reports" || strings.Contains(raw, ts.userWS) {
		t.Errorf("another space reads it: %s", raw)
	}
	used, _ := ts.call(ts.third, "POST", path+"/use", nil, 200)
	if made, _ := ts.call(ts.third, "GET", "/v1/agents/"+used["agent"].(map[string]any)["id"].(string), nil, 200); made["name"] != "reports" || made["metadata"].(map[string]any)["template_id"] != id {
		t.Errorf("another space uses it: %v", made)
	}
	if len(ts.list(ts.maker, "/v1/agents")) != 1 || len(ts.list(ts.third, "/v1/skills")) != 1 {
		t.Error("a use by another space made something outside it, or not all of it inside")
	}

	// Nobody but an administrator changes, deletes or unpublishes it, its own space included.
	for _, key := range []string{ts.third, ts.maker} {
		ts.refused(key, "POST", path, map[string]any{"description": "mine now"}, 403, "Only an administrator can change or delete a published template")
		ts.refused(key, "DELETE", path, nil, 403, "Only an administrator can change or delete a published template")
		ts.refused(key, "POST", path+"/unpublish", nil, 403, "Only an administrator can unpublish a template")
	}
	if out := admin("POST", path, "", map[string]any{"description": "Reviewed"}, 200); out["version"] != float64(2) || out["description"] != "Reviewed" || out["published"] != true {
		t.Errorf("the administrator changes it: %v", out)
	}

	// Unpublished, it is gone for the others, and its space changes it again.
	if out := admin("POST", path+"/unpublish", "", nil, 200); out["published"] != false {
		t.Errorf("unpublished: %v", out)
	}
	ts.refused(ts.third, "GET", path, nil, 404, "not found")
	ts.refused(ts.third, "POST", path+"/use", map[string]any{"name": "again"}, 404, "not found")
	ts.refused(ts.third, "POST", path, map[string]any{"description": "mine now"}, 404, "not found")
	ts.refused(ts.third, "DELETE", path, nil, 404, "not found")
	admin("POST", path+"/publish", "", nil, 404)
	if listed := ts.list(ts.third, "/v1/templates"); len(listed) != 0 {
		t.Errorf("another space lists an unpublished template: %v", listed)
	}
	if out, _ := ts.call(ts.maker, "POST", path, map[string]any{"description": "Ours"}, 200); out["version"] != float64(3) || out["published"] != false {
		t.Errorf("its space changes it again: %v", out)
	}
	ts.refused(ts.maker, "GET", "/cma/v1/templates", nil, 404, "templates is only available on /v1")
}

// What a template may hold, and what using one asks for.
func TestTemplateRules(t *testing.T) {
	ts := newTemplateSpaces(t)
	plain := map[string]any{"name": "helper", "model": "fast"}
	save := func(body map[string]any, words string) {
		t.Helper()
		ts.refused(ts.maker, "POST", "/v1/templates", body, 400, words)
	}
	save(map[string]any{"name": "empty"}, "a template holds an agent, an environment, or both")
	save(map[string]any{"agent": plain}, "name is required")
	save(map[string]any{"name": "t", "agent": plain, "owner": "me"}, `a template has no field "owner"`)
	save(map[string]any{"name": "t", "agent": map[string]any{"name": "helper", "model": "fast", "id": "agent_1"}}, "agent.id belongs to one agent in one space")
	save(map[string]any{"name": "t", "agent": map[string]any{"name": "helper", "model": "fast", "vault_ids": []string{"vlt_1"}}}, "agent.vault_ids names vaults of one space")
	save(map[string]any{"name": "t", "agent": map[string]any{"name": "helper", "model": "fast", "skills": []any{map[string]any{"skill_id": "skill_1", "name": "greet"}}}}, "agent.skills[0].skill_id")
	save(map[string]any{"name": "t", "agent": map[string]any{"name": "helper", "model": "fast", "skills": []any{map[string]any{"name": "greet"}}}}, `the agent names the skill "greet", and skills does not hold it`)
	save(map[string]any{"name": "t", "agent": plain, "skills": []any{map[string]any{"name": "greet", "files": []any{map[string]any{"path": "SKILL.md", "content": greetSkill}}}}}, `skills holds "greet", which the agent does not name`)
	save(map[string]any{"name": "t", "agent": map[string]any{"name": "helper", "model": "fast", "skills": []any{map[string]any{"name": "hello"}}},
		"skills": []any{map[string]any{"name": "hello", "files": []any{map[string]any{"path": "SKILL.md", "content": greetSkill}}}}}, `skills[0] is called "hello", and its SKILL.md names it "greet"`)
	save(map[string]any{"name": "t", "agent": map[string]any{"name": "helper", "model": "fast", "credentials": []any{map[string]any{"name": "TOKEN", "secret": true}}}}, "the secret TOKEN needs allowed_hosts")
	save(map[string]any{"name": "t", "agent": map[string]any{"name": "helper"}}, "model must be an object")
	save(map[string]any{"name": "t", "environment": map[string]any{"name": "e", "id": "env_1"}}, `unknown field "id"`)
	save(map[string]any{"name": "t", "environment": map[string]any{"name": "e", "config": map[string]any{"packages": map[string]any{"pip": []string{"a b"}}}}}, "config.packages.pip[0]")
	save(map[string]any{"name": "t", "agent": plain, "agent_id": "agent_1"}, "agent_id saves the agent and its skills as they are now")
	// A token in the headers of an MCP server is a secret no declaration stands for.
	withHeaders := map[string]any{"name": "helper", "model": "fast", "mcp_servers": []any{map[string]any{"type": "url", "name": "docs", "url": "https://docs.example.com/mcp", "headers": map[string]any{"Authorization": "Bearer tok-1"}}}}
	save(map[string]any{"name": "t", "agent": withHeaders}, `the MCP server "docs" of the agent carries headers`)
	kept, _ := ts.call(ts.maker, "POST", "/v1/agents", withHeaders, 200)
	save(map[string]any{"name": "t", "agent_id": kept["id"]}, `the MCP server "docs" of the agent carries headers`)
	save(map[string]any{"name": "t", "agent": map[string]any{"name": "helper", "model": "fast", "mcp_servers": []any{map[string]any{"type": "url", "name": "docs", "url": "https://user:pw@docs.example.com/mcp"}}}}, "carries a user name or password")
	// An agent that hands work to other agents of its space is not one agent.
	helper, _ := ts.call(ts.maker, "POST", "/v1/agents", plain, 200)
	lead, _ := ts.call(ts.maker, "POST", "/v1/agents", map[string]any{"name": "lead", "model": "fast", "multiagent": map[string]any{"type": "coordinator", "agents": []any{helper["id"]}}}, 200)
	save(map[string]any{"name": "t", "agent_id": lead["id"]}, "the agent hands work to other agents of its space ("+helper["id"].(string)+")")
	if listed := ts.list(ts.maker, "/v1/templates"); len(listed) != 0 {
		t.Fatalf("a refused template was saved: %v", listed)
	}

	// A template of an agent alone, and one of an environment alone, make that alone.
	onlyAgent, _ := ts.call(ts.maker, "POST", "/v1/templates", map[string]any{"name": "Helper", "agent_id": helper["id"]}, 200)
	used, _ := ts.call(ts.second, "POST", "/v1/templates", onlyAgent, 200)
	used, _ = ts.call(ts.second, "POST", "/v1/templates/"+used["id"].(string)+"/use", nil, 200)
	if used["agent"] == nil || used["environment"] != nil || used["build"] != nil || len(used["skills"].([]any)) != 0 || len(used["missing_credentials"].([]any)) != 0 {
		t.Errorf("a template of an agent alone: %v", used)
	}
	onlyEnv, _ := ts.call(ts.second, "POST", "/v1/templates", map[string]any{"name": "Plain", "environment": map[string]any{"name": "plain"}}, 200)
	used, _ = ts.call(ts.second, "POST", "/v1/templates/"+onlyEnv["id"].(string)+"/use", map[string]any{"name": "bare"}, 200)
	if made := used["environment"].(map[string]any); used["agent"] != nil || used["build"] != nil || made["name"] != "bare" || !reflect.DeepEqual(made["networking"], map[string]any{"type": "unrestricted"}) {
		t.Errorf("a template of an environment alone: %v", used)
	}

	// A model that is not connected here: the use is refused and says which ones are, until
	// one is chosen. Nothing is made meanwhile.
	elsewhere, _ := ts.call(ts.third, "POST", "/v1/templates", map[string]any{"name": "From elsewhere", "agent": map[string]any{"name": "helper", "model": map[string]any{"id": "their-model", "speed": "fast"}},
		"environment": map[string]any{"name": "helper"}}, 200)
	use := "/v1/templates/" + elsewhere["id"].(string) + "/use"
	ts.connectModel(t, "second")
	ts.refused(ts.third, "POST", use, nil, 400, `the template's model "their-model" is not connected here. Choose one with "model": fast, second`)
	ts.refused(ts.third, "POST", use, map[string]any{"model": "nope"}, 400, `model "nope" is not connected, or is switched off`)
	ts.refused(ts.third, "POST", use, map[string]any{"mode": "second"}, 400, `using a template takes "name", "model" and "fallback_model"`)
	if len(ts.list(ts.third, "/v1/agents"))+len(ts.list(ts.third, "/v1/environments")) != 0 {
		t.Error("a use that was refused for its model made something")
	}
	used, _ = ts.call(ts.third, "POST", use, map[string]any{"model": "second"}, 200)
	if model := used["agent"].(map[string]any)["model"]; !reflect.DeepEqual(model, map[string]any{"id": "second"}) {
		t.Errorf("the model chosen: %v", model)
	}
}

// A template carries its agent's fallback model. Using it where that model is not connected
// leaves it out and says so; one named with the use takes its place.
func TestTemplateFallbackModel(t *testing.T) {
	ts := newTemplateSpaces(t)
	saved, _ := ts.call(ts.maker, "POST", "/v1/templates", map[string]any{"name": "Backed", "agent": map[string]any{"name": "helper", "model": "fast", "fallback_model": "backup"}}, 200)
	if fb := saved["agent"].(map[string]any)["fallback_model"]; !reflect.DeepEqual(fb, map[string]any{"id": "backup"}) {
		t.Fatalf("the template's fallback model: %v", fb)
	}
	use := "/v1/templates/" + saved["id"].(string) + "/use"

	used, _ := ts.call(ts.maker, "POST", use, map[string]any{"name": "one"}, 200)
	if agent := used["agent"].(map[string]any); agent["fallback_model"] != nil || used["dropped_fallback_model"] != "backup" {
		t.Errorf("a fallback model not connected here: %v", used)
	}
	ts.connectModel(t, "second")
	used, _ = ts.call(ts.maker, "POST", use, map[string]any{"name": "two", "fallback_model": "second"}, 200)
	if agent := used["agent"].(map[string]any); !reflect.DeepEqual(agent["fallback_model"], map[string]any{"id": "second"}) || used["dropped_fallback_model"] != nil {
		t.Errorf("a fallback model named with the use: %v", used)
	}
	ts.refused(ts.maker, "POST", use, map[string]any{"name": "three", "fallback_model": "fast"}, 400, `fallback_model "fast" is the agent's model`)
	ts.connectModel(t, "backup")
	used, _ = ts.call(ts.maker, "POST", use, map[string]any{"name": "four"}, 200)
	if agent := used["agent"].(map[string]any); !reflect.DeepEqual(agent["fallback_model"], map[string]any{"id": "backup"}) || used["dropped_fallback_model"] != nil {
		t.Errorf("a fallback model connected here: %v", used)
	}
	// The template's model chosen for the agent cannot also be its fallback.
	used, _ = ts.call(ts.maker, "POST", use, map[string]any{"name": "five", "model": "backup"}, 200)
	if agent := used["agent"].(map[string]any); agent["fallback_model"] != nil || used["dropped_fallback_model"] != "backup" {
		t.Errorf("the template's fallback model chosen as the model: %v", used)
	}
}
