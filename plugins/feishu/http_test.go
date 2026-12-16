package feishu

import (
	"bytes"
	"compress/gzip"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
)

// fakeRegistration is Feishu's app registration endpoint on its two hosts. A test sets what
// the next polls answer.
type fakeRegistration struct {
	feishu, lark *httptest.Server
	mu           sync.Mutex
	calls        []string // host:action, in order
	verification string   // what begin returns as the URL to scan
	poll         func(host string) (int, string)
}

func newFakeRegistration(t *testing.T) *fakeRegistration {
	f := &fakeRegistration{
		verification: "https://open.feishu.cn/page/launcher?user_code=ABCD-1234",
		poll:         func(string) (int, string) { return 400, `{"error":"authorization_pending"}` },
	}
	host := func(name string) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = r.ParseForm()
			f.mu.Lock()
			defer f.mu.Unlock()
			action := r.PostForm.Get("action")
			f.calls = append(f.calls, name+":"+action)
			if r.URL.Path != "/oauth/v1/app/registration" {
				t.Errorf("registration called at %s", r.URL.Path)
			}
			switch action {
			case "init":
				io.WriteString(w, `{"nonce":"n","supported_auth_methods":["client_secret"]}`)
			case "begin":
				if r.PostForm.Get("archetype") != "PersonalAgent" || r.PostForm.Get("auth_method") != "client_secret" || r.PostForm.Get("request_user_info") != "open_id tenant_brand" {
					t.Errorf("begin was sent %v", r.PostForm)
				}
				fmt.Fprintf(w, `{"device_code":"device-code-value","user_code":"ABCD-1234","verification_uri_complete":%q,"expires_in":3599,"interval":5}`, f.verification)
			case "poll":
				if r.PostForm.Get("device_code") != "device-code-value" {
					t.Errorf("poll was sent the device code %q", r.PostForm.Get("device_code"))
				}
				status, body := f.poll(name)
				w.WriteHeader(status)
				io.WriteString(w, body)
			}
		}))
		t.Cleanup(srv.Close)
		return srv
	}
	f.feishu, f.lark = host("feishu"), host("lark")
	return f
}

func (f *fakeRegistration) answer(poll func(host string) (int, string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.poll = poll
}

func (f *fakeRegistration) called() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// pollNow makes every pending registration due, instead of waiting out its interval.
func (w *world) pollNow() {
	w.t.Helper()
	if _, err := w.svc.db.Exec("UPDATE plugin_feishu_bots SET next_poll_at = 0 WHERE status = 'pending'"); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) botStatus(id string) map[string]any {
	w.t.Helper()
	code, out := w.call("GET", "/bots/"+id, testGroup, "")
	if code != 200 {
		w.t.Fatalf("get bot: %d %v", code, out)
	}
	return out
}

func errorMessage(out map[string]any) string {
	e, _ := out["error"].(map[string]any)
	msg, _ := e["message"].(string)
	return msg
}

func TestOnlyTheServerMayCallThePlugin(t *testing.T) {
	w := newWorld(t)
	id := w.addBot()
	for _, c := range []struct {
		name    string
		headers map[string]string
	}{
		{"no token", map[string]string{"X-OAC-Group-Id": testGroup}},
		{"wrong token", map[string]string{"X-OAC-Plugin-Token": "plugin-secreT", "X-OAC-Group-Id": testGroup}},
		{"no workspace", map[string]string{"X-OAC-Plugin-Token": testToken}},
	} {
		for _, req := range [][2]string{{"GET", "/bots"}, {"GET", "/bots/" + id}, {"POST", "/bots"}, {"PATCH", "/bots/" + id}, {"DELETE", "/bots/" + id}} {
			code, out := callAPI(t, w.api.URL, req[0], req[1], c.headers, `{}`)
			if code != 401 || out["type"] != "error" {
				t.Errorf("%s: %s %s answered %d %v", c.name, req[0], req[1], code, out)
			}
		}
	}
	if code, out := callAPI(t, w.api.URL, "GET", "/healthz", nil, ""); code != 200 || out["status"] != "ok" {
		t.Errorf("healthz without a token: %d %v", code, out)
	}
	if code, _ := w.call("GET", "/bots/"+id, testGroup, ""); code != 200 {
		t.Errorf("the bot is gone after refused calls: %d", code)
	}
}

func TestAnExistingAppBecomesAWorkingBot(t *testing.T) {
	w := newWorld(t)
	code, out := w.call("POST", "/bots", testGroup, `{"app_id":"`+testApp+`","app_secret":"wrong"}`)
	if code != 400 || !strings.Contains(errorMessage(out), "did not accept these credentials") {
		t.Fatalf("wrong secret: %d %v", code, out)
	}
	code, out = w.call("POST", "/bots", testGroup, `{"app_id":"`+testApp+`"}`)
	if code != 400 || !strings.Contains(errorMessage(out), "both app_id and app_secret") {
		t.Fatalf("app without secret: %d %v", code, out)
	}

	code, out = w.call("POST", "/bots", testGroup, `{"app_id":"`+testApp+`","app_secret":"app-secret-value"}`)
	if code != 200 {
		t.Fatalf("add: %d %v", code, out)
	}
	id := out["id"].(string)
	// Enabled, both kinds of chat on, named after the app, and connecting with no further step.
	if out["status"] != "active" || out["direct"] != true || out["groups"] != true || out["name"] != "Bot of "+testApp ||
		out["agent"] != "agent_1" || out["environment_id"] != "env_1" || out["brand"] != "feishu" || out["connection"] == nil {
		t.Errorf("new bot: %v", out)
	}
	waitFor(t, "the bot to be connected", func() bool {
		conn, _ := w.botStatus(id)["connection"].(map[string]any)
		return conn["state"] == "connected"
	})

	// The secret is in no answer, and not readable in the database.
	_, list := w.call("GET", "/bots", testGroup, "")
	raw, _ := json.Marshal([]any{out, list, w.botStatus(id)})
	var stored string
	if err := w.svc.db.QueryRow("SELECT secret FROM plugin_feishu_bots WHERE id = ?", id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "app-secret-value") || strings.Contains(stored, "app-secret-value") || stored == "" {
		t.Errorf("the app secret leaked: api %s, stored %q", raw, stored)
	}

	if code, out := w.call("POST", "/bots", "grp_b", `{"app_id":"`+testApp+`","app_secret":"app-secret-value"}`); code != 400 {
		t.Errorf("a workspace without agents added a bot: %d %v", code, out)
	}
	w.server.edit(func() {
		w.server.agents["grp_b"], w.server.envs["grp_b"] = []named{{ID: "agent_b", Name: "B"}}, []named{{ID: "env_b", Name: "only"}}
	})
	if code, out := w.call("POST", "/bots", "grp_b", `{"app_id":"`+testApp+`","app_secret":"app-secret-value"}`); code != 409 || !strings.Contains(errorMessage(out), "already added") {
		t.Errorf("the same app twice: %d %v", code, out)
	}
}

func TestBotsBelongToTheirWorkspace(t *testing.T) {
	w := newWorld(t)
	id := w.addBot()
	if _, out := w.call("GET", "/bots", "grp_b", ""); len(out["data"].([]any)) != 0 {
		t.Errorf("another workspace lists the bot: %v", out)
	}
	for _, req := range [][2]string{{"GET", ""}, {"PATCH", `{"direct":false}`}, {"DELETE", ""}} {
		if code, out := w.call(req[0], "/bots/"+id, "grp_b", req[1]); code != 404 || errorMessage(out) != fmt.Sprintf("No Feishu bot %q in this space.", id) {
			t.Errorf("%s from another workspace: %d %v", req[0], code, out)
		}
	}
	if _, out := w.call("GET", "/bots", testGroup, ""); len(out["data"].([]any)) != 1 || w.botStatus(id)["direct"] != true {
		t.Errorf("the bot was changed from another workspace: %v", out)
	}
}

func TestAgentAndEnvironmentAreChosenAndChecked(t *testing.T) {
	w := newWorld(t)
	add := func(group, fields string) (int, map[string]any) {
		code, out := w.call("POST", "/bots", group, `{"app_id":"`+testApp+`","app_secret":"app-secret-value"`+fields+`}`)
		if code == 200 {
			w.call("DELETE", "/bots/"+out["id"].(string), group, "")
		}
		return code, out
	}
	w.server.edit(func() {
		w.server.agents[testGroup] = []named{{ID: "agent_1", Name: "Assistant"}, {ID: "agent_2", Name: "Reviewer"}}
		w.server.envs[testGroup] = []named{{ID: "env_1", Name: "default"}, {ID: "env_2", Name: "gpu"}}
		w.server.agents["grp_b"], w.server.envs["grp_b"] = []named{{ID: "agent_b", Name: "B"}}, []named{{ID: "env_b", Name: "one"}, {ID: "env_c", Name: "two"}}
		w.server.envs["grp_c"] = []named{{ID: "env_d", Name: "x"}}
	})

	// The message serves the API and `oac feishu`: it names the thing, not a field or a flag.
	if code, out := add(testGroup, ""); code != 400 || errorMessage(out) != "This space has several agents; say which one: Assistant, Reviewer." {
		t.Errorf("several agents, none named: %d %v", code, out)
	}
	// No name is special: with several environments the caller says which one.
	if code, out := add(testGroup, `,"agent":"Reviewer"`); code != 400 || errorMessage(out) != "This space has several environments; say which one: default, gpu." {
		t.Errorf("several environments, one of them named default: %d %v", code, out)
	}
	if code, out := add(testGroup, `,"agent":"Reviewer","environment_id":"env_1"`); code != 200 || out["agent"] != "agent_2" || out["environment_id"] != "env_1" {
		t.Errorf("agent by name, environment by ID: %d %v", code, out)
	}
	if code, out := add(testGroup, `,"agent":"agent_1","environment_id":"gpu"`); code != 200 || out["agent"] != "agent_1" || out["environment_id"] != "env_2" {
		t.Errorf("agent by ID, environment by name: %d %v", code, out)
	}
	if code, out := add(testGroup, `,"agent":"Nobody","environment_id":"gpu"`); code != 400 || errorMessage(out) != `No agent "Nobody" in this space. It has: Assistant, Reviewer.` {
		t.Errorf("unknown agent: %d %v", code, out)
	}
	// An agent of another workspace is as unknown as one that does not exist.
	if code, _ := add(testGroup, `,"agent":"agent_b","environment_id":"gpu"`); code != 400 {
		t.Errorf("an agent of another workspace was accepted: %d", code)
	}
	if code, out := add("grp_b", ""); code != 400 || !strings.Contains(errorMessage(out), "one, two") {
		t.Errorf("several environments, none named: %d %v", code, out)
	}
	if code, out := add("grp_b", `,"environment_id":"env_c"`); code != 200 || out["agent"] != "agent_b" {
		t.Errorf("the only agent: %d %v", code, out)
	}

	// A space with no agent is told so; nothing is created for it.
	if code, out := add("grp_c", ""); code != 400 || errorMessage(out) != "This space has no agent. Create one first." || len(w.server.agents["grp_c"]) != 0 {
		t.Errorf("no agent: %d %v, agents %v", code, out, w.server.agents["grp_c"])
	}
	if code, out := add("grp_d", `,"agent":"agent_1"`); code != 400 {
		t.Errorf("no environment at all: %d %v", code, out)
	}
}

func TestPatchAndDelete(t *testing.T) {
	w := newWorld(t)
	id := w.addBot()
	w.server.edit(func() {
		w.server.agents[testGroup] = append(w.server.agents[testGroup], named{ID: "agent_2", Name: "Reviewer"})
	})

	code, out := w.call("PATCH", "/bots/"+id, testGroup, `{"agent":"Reviewer","direct":false,"groups":false}`)
	if code != 200 || out["agent"] != "agent_2" || out["direct"] != false || out["groups"] != false || out["status"] != "active" {
		t.Fatalf("patch: %d %v", code, out)
	}
	if code, out := w.call("PATCH", "/bots/"+id, testGroup, `{"agent":"Nobody"}`); code != 400 {
		t.Errorf("patch to an unknown agent: %d %v", code, out)
	}
	if code, out := w.call("PATCH", "/bots/"+id, testGroup, `{"agnet":"Reviewer"}`); code != 400 || !strings.Contains(errorMessage(out), "agnet") {
		t.Errorf("a misspelt field: %d %v", code, out)
	}

	code, out = w.call("PATCH", "/bots/"+id, testGroup, `{"enabled":false}`)
	if code != 200 || out["status"] != "disabled" || out["connection"] != nil {
		t.Fatalf("disable: %d %v", code, out)
	}
	waitFor(t, "the bot to disconnect", func() bool {
		w.feishu.mu.Lock()
		defer w.feishu.mu.Unlock()
		return w.feishu.handlers[testApp] == nil
	})
	code, out = w.call("PATCH", "/bots/"+id, testGroup, `{"enabled":true,"direct":true}`)
	if code != 200 || out["status"] != "active" || out["agent"] != "agent_2" {
		t.Fatalf("enable: %d %v", code, out)
	}
	w.say("om_1", "ou_a", "hello")
	waitFor(t, "the re-enabled bot to answer", func() bool { return len(w.server.posts(1)) == 1 })
	if w.server.sessionN(1).agent != "agent_2" {
		t.Errorf("the new conversation used agent %s", w.server.sessionN(1).agent)
	}

	code, out = w.call("DELETE", "/bots/"+id, testGroup, "")
	if code != 200 || out["deleted"] != true || !strings.Contains(out["message"].(string), "still exists in Feishu") {
		t.Fatalf("delete: %d %v", code, out)
	}
	if code, _ := w.call("GET", "/bots/"+id, testGroup, ""); code != 404 {
		t.Errorf("the deleted bot is still there: %d", code)
	}
	var left int
	_ = w.svc.db.QueryRow("SELECT (SELECT COUNT(*) FROM plugin_feishu_messages) + (SELECT COUNT(*) FROM plugin_feishu_conversations)").Scan(&left)
	if left != 0 {
		t.Errorf("%d rows of the deleted bot are left", left)
	}
	// The app can be added again.
	if code, out := w.call("POST", "/bots", testGroup, `{"app_id":"`+testApp+`","app_secret":"app-secret-value","agent":"Assistant"}`); code != 200 {
		t.Errorf("adding the app again: %d %v", code, out)
	}
}

func TestScanToCreate(t *testing.T) {
	w := newWorld(t)
	code, out := w.call("POST", "/bots", testGroup, `{"groups":false}`)
	if code != 200 || out["status"] != "pending" || out["interval"] != float64(5) || out["expires_at"] == nil || out["connection"] != nil {
		t.Fatalf("begin: %d %v", code, out)
	}
	id := out["id"].(string)
	if got := w.reg.called(); !slices.Equal(got, []string{"feishu:init", "feishu:begin"}) {
		t.Errorf("registration calls: %v", got)
	}
	if raw, _ := json.Marshal(out); strings.Contains(string(raw), "device-code-value") {
		t.Errorf("the device code is in the answer: %s", raw)
	}

	// The page behind the QR code is Feishu's, and pre-fills exactly the scopes this version uses.
	scan, err := url.Parse(out["verification_url"].(string))
	if err != nil || scan.Host != "open.feishu.cn" || scan.Query().Get("user_code") != "ABCD-1234" {
		t.Fatalf("verification URL: %v", out["verification_url"])
	}
	packed, _ := base64.RawURLEncoding.DecodeString(scan.Query().Get("addons"))
	zr, err := gzip.NewReader(bytes.NewReader(packed))
	if err != nil {
		t.Fatal(err)
	}
	var asked struct {
		Scopes struct {
			Tenant []string `json:"tenant"`
		} `json:"scopes"`
	}
	if err := json.NewDecoder(zr).Decode(&asked); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"im:message.group_msg", "im:message.p2p_msg:readonly", "im:message.group_at_msg:readonly", "im:message:send_as_bot", "im:message:update"} {
		if !slices.Contains(asked.Scopes.Tenant, scope) {
			t.Errorf("scope %s is not asked for", scope)
		}
	}
	for _, scope := range asked.Scopes.Tenant {
		if strings.HasPrefix(scope, "docx:") || strings.HasPrefix(scope, "base:") || strings.HasPrefix(scope, "calendar:") || strings.HasPrefix(scope, "task:") {
			t.Errorf("scope %s is asked for but not used", scope)
		}
	}

	// Changing the bot while it waits for the scan does not disturb the registration.
	if code, got := w.call("PATCH", "/bots/"+id, testGroup, `{"direct":false}`); code != 200 || got["status"] != "pending" || got["direct"] != false {
		t.Errorf("patch while pending: %d %v", code, got)
	}
	if code, _ := w.call("PATCH", "/bots/"+id, testGroup, `{"enabled":false}`); code != 409 {
		t.Errorf("switching off a bot that has no app yet: %d", code)
	}

	// Polling waits out its interval, and slows down when told to.
	w.reg.answer(func(string) (int, string) { return 400, `{"error":"slow_down"}` })
	w.pollNow()
	waitFor(t, "the slower interval", func() bool { return w.botStatus(id)["interval"] == float64(10) })
	settle()
	if polls := len(w.reg.called()) - 2; polls != 1 {
		t.Errorf("%d polls within one interval", polls)
	}

	// The person scans and confirms: the bot is there, enabled and connected, named after its app.
	w.reg.answer(func(string) (int, string) {
		return 200, `{"client_id":"` + testApp + `","client_secret":"app-secret-value"}`
	})
	w.pollNow()
	waitFor(t, "the bot to become active", func() bool { return w.botStatus(id)["status"] == "active" })
	got := w.botStatus(id)
	if got["app_id"] != testApp || got["name"] != "Bot of "+testApp || got["direct"] != false || got["groups"] != false || got["brand"] != "feishu" || got["verification_url"] != nil {
		t.Errorf("scanned bot: %v", got)
	}
	if raw, _ := json.Marshal(got); strings.Contains(string(raw), "app-secret-value") {
		t.Errorf("the app secret is in the answer: %s", raw)
	}
	if code, got := w.call("PATCH", "/bots/"+id, testGroup, `{"direct":true,"enabled":true}`); code != 200 || got["status"] != "active" {
		t.Errorf("patch: %d %v", code, got)
	}
	w.say("om_1", "ou_a", "hello")
	waitFor(t, "the scanned bot to answer", func() bool { return len(w.server.posts(1)) == 1 })
	before := len(w.reg.called())
	settle()
	if len(w.reg.called()) != before {
		t.Error("a finished registration is still polled")
	}
}

func TestRegistrationRefusedExpiredOrUnsafe(t *testing.T) {
	w := newWorld(t)
	begin := func() string {
		code, out := w.call("POST", "/bots", testGroup, `{}`)
		if code != 200 {
			t.Fatalf("begin: %d %v", code, out)
		}
		return out["id"].(string)
	}

	refused := begin()
	w.reg.answer(func(string) (int, string) { return 400, `{"error":"access_denied"}` })
	w.pollNow()
	waitFor(t, "the refusal", func() bool { return w.botStatus(refused)["status"] == "failed" })
	if got := w.botStatus(refused); got["error"] != "access_denied" {
		t.Errorf("refused: %v", got)
	}
	if code, out := w.call("PATCH", "/bots/"+refused, testGroup, `{"enabled":true}`); code != 409 {
		t.Errorf("enabling a bot without an app: %d %v", code, out)
	}

	w.reg.answer(func(string) (int, string) { return 400, `{"error":"authorization_pending"}` })
	expired := begin()
	if _, err := w.svc.db.Exec("UPDATE plugin_feishu_bots SET expires_at = 1, next_poll_at = 0 WHERE id = ?", expired); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the expiry", func() bool { return w.botStatus(expired)["status"] == "failed" })
	if got := w.botStatus(expired); got["error"] != "expired_token" {
		t.Errorf("expired: %v", got)
	}
	var secret *string
	_ = w.svc.db.QueryRow("SELECT secret FROM plugin_feishu_bots WHERE id = ?", expired).Scan(&secret)
	if secret != nil {
		t.Error("the device code of a finished registration is kept")
	}

	// Credentials that are not an app's end the registration instead of being stored.
	odd := begin()
	w.reg.answer(func(string) (int, string) { return 200, `{"client_id":"not-an-app","client_secret":"x"}` })
	w.pollNow()
	waitFor(t, "the odd credentials to be refused", func() bool { return w.botStatus(odd)["error"] == "registration_failed" })

	// Only Feishu's own pages are shown to a person as a QR code.
	for _, bad := range []string{"https://open.feishu.cn.evil.example/page", "http://open.feishu.cn/page", "https://user:pw@open.feishu.cn/page"} {
		w.reg.mu.Lock()
		w.reg.verification = bad
		w.reg.mu.Unlock()
		if code, out := w.call("POST", "/bots", testGroup, `{}`); code != 502 || !strings.Contains(errorMessage(out), "not one of its own pages") {
			t.Errorf("verification URL %s: %d %v", bad, code, out)
		}
	}
	// Feishu not answering is said as such, and leaves nothing behind.
	w.reg.feishu.Close()
	if code, out := w.call("POST", "/bots", testGroup, `{}`); code != 502 || !strings.Contains(errorMessage(out), "registration service is not answering") {
		t.Errorf("registration service down: %d %v", code, out)
	}
	if _, out := w.call("GET", "/bots", testGroup, ""); len(out["data"].([]any)) != 3 {
		t.Errorf("failed starts left bots behind: %v", out)
	}
}

func TestRegistrationMovesToLarkAndSurvivesARestart(t *testing.T) {
	w := newWorld(t)
	w.feishu.mu.Lock()
	w.feishu.apps[testApp] = "lark-secret"
	w.feishu.mu.Unlock()
	_, out := w.call("POST", "/bots", testGroup, `{}`)
	id := out["id"].(string)

	// Feishu's host says the tenant is on Lark; only Lark's host has the credentials.
	w.reg.answer(func(host string) (int, string) {
		if host == "feishu" {
			return 400, `{"error":"authorization_pending","user_info":{"tenant_brand":"lark"}}`
		}
		return 400, `{"error":"authorization_pending"}`
	})
	w.pollNow()
	waitFor(t, "the handoff to Lark", func() bool { return w.botStatus(id)["brand"] == "lark" })
	waitFor(t, "a poll on Lark's host", func() bool { return slices.Contains(w.reg.called(), "lark:poll") })
	if w.botStatus(id)["status"] != "pending" {
		t.Fatalf("after the handoff: %v", w.botStatus(id))
	}

	// The plugin restarts; nobody calls it. The pending registration is polled on, on Lark.
	w.start()
	w.reg.answer(func(host string) (int, string) {
		if host == "lark" {
			return 200, `{"client_id":"` + testApp + `","client_secret":"lark-secret"}`
		}
		return 400, `{"error":"authorization_pending","user_info":{"tenant_brand":"lark"}}`
	})
	w.pollNow()
	waitFor(t, "the registration to finish after the restart", func() bool { return w.botStatus(id)["status"] == "active" })
	if got := w.botStatus(id); got["brand"] != "lark" || got["app_id"] != testApp {
		t.Errorf("lark bot: %v", got)
	}
	// A Lark bot speaks English.
	w.say("om_1", "ou_a", "/help")
	waitFor(t, "the help card", func() bool { return strings.Contains(w.feishu.card(1), "Send a message to talk to the Agent") })
}
