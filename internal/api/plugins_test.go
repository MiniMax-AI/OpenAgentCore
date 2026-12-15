package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

func TestPluginActsForTheWorkspaceItNames(t *testing.T) {
	cp := &ControlPlane{PluginToken: "secret"}
	// What comes after pluginAuth: the ordinary authentication, which here knows no one.
	next := AuthMiddleware(nil, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := PrincipalFromContext(r.Context())
		if p.Admin {
			t.Error("a plugin administers the installation")
		}
		io.WriteString(w, "api:"+p.GroupID+":"+r.Header.Get(pluginTokenHeader))
	}))
	for _, c := range []struct{ token, group, want string }{
		{"secret", "grp_a", "api:grp_a:"},
		{"wrong", "grp_a", "401"},
		{"secret", "", "401"},
		// Without the token the group header is worth nothing.
		{"", "grp_a", "401"},
	} {
		r := httptest.NewRequest("GET", "/v1/agents", nil)
		if c.token != "" {
			r.Header.Set(pluginTokenHeader, c.token)
		}
		r.Header.Set(pluginGroupHeader, c.group)
		w := httptest.NewRecorder()
		cp.pluginAuth(next).ServeHTTP(w, r)
		got := w.Body.String()
		if w.Code == http.StatusUnauthorized {
			got = "401"
		}
		if got != c.want {
			t.Errorf("token %q group %q: got %q, want %q", c.token, c.group, got, c.want)
		}
	}

	// A server with no plugin token set lets nobody in this way.
	r := httptest.NewRequest("GET", "/v1/agents", nil)
	r.Header.Set(pluginTokenHeader, "anything")
	r.Header.Set(pluginGroupHeader, "grp_a")
	w := httptest.NewRecorder()
	(&ControlPlane{}).pluginAuth(next).ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("no plugin token configured: got %d %q", w.Code, w.Body.String())
	}
}

func TestPluginRequestIsForwardedWithTheCallersWorkspace(t *testing.T) {
	var got *http.Request
	plugin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(r.Context())
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"ok":true}`)
	}))
	defer plugin.Close()
	target, _ := url.Parse(plugin.URL)
	cp := &ControlPlane{PluginToken: "secret", Plugins: map[string]*url.URL{"feishu": target}}
	call := func(p *contracts.AuthPrincipal, method, path string, rest ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader("{}"))
		r.Header.Set("X-Api-Key", "oac_callers_key")
		r.Header.Set("Cookie", "oac_session=abc")
		w := httptest.NewRecorder()
		cp.handlePlugins(w, r.WithContext(WithPrincipal(r.Context(), p)), rest)
		return w
	}
	user := &contracts.AuthPrincipal{GroupID: "grp_a", SubjectID: "user_1"}

	w := call(user, "POST", "/v1/plugins/feishu/bots/b1?x=1", "feishu", "bots", "b1")
	if w.Code != http.StatusCreated || w.Body.String() != `{"ok":true}` {
		t.Fatalf("forwarded call: %d %q", w.Code, w.Body.String())
	}
	if got.URL.Path != "/bots/b1" || got.URL.RawQuery != "x=1" || got.Method != "POST" {
		t.Errorf("plugin saw %s %s?%s", got.Method, got.URL.Path, got.URL.RawQuery)
	}
	if got.Header.Get(pluginTokenHeader) != "secret" || got.Header.Get(pluginGroupHeader) != "grp_a" || got.Header.Get(pluginUserHeader) != "user_1" {
		t.Errorf("plugin headers: %v", got.Header)
	}
	if got.Header.Get("X-Api-Key") != "" || got.Header.Get("Cookie") != "" {
		t.Errorf("the caller's credentials reached the plugin: %v", got.Header)
	}

	if w := call(user, "GET", "/v1/plugins"); !strings.Contains(w.Body.String(), `"name":"feishu"`) {
		t.Errorf("list: %q", w.Body.String())
	}
	if w := call(user, "GET", "/v1/plugins/slack/x", "slack", "x"); w.Code != http.StatusNotFound {
		t.Errorf("unknown plugin: %d", w.Code)
	}
	// A plugin does not reach plugins through the server.
	if w := call(&contracts.AuthPrincipal{GroupID: "grp_a", TokenType: pluginTokenType}, "GET", "/v1/plugins/feishu/x", "feishu", "x"); w.Code != http.StatusNotFound {
		t.Errorf("plugin calling a plugin: %d", w.Code)
	}

	plugin.Close()
	if w := call(user, "GET", "/v1/plugins/feishu/x", "feishu", "x"); w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), "not answering") {
		t.Errorf("plugin down: %d %q", w.Code, w.Body.String())
	}
}

func TestParsePlugins(t *testing.T) {
	got, err := ParsePlugins([]string{"feishu=http://feishu:8090"})
	if err != nil || got["feishu"].Host != "feishu:8090" {
		t.Fatalf("got %v, %v", got, err)
	}
	for _, bad := range []string{"feishu", "=http://x", "a/b=http://x", "feishu=feishu:8090", "feishu=ftp://x"} {
		if _, err := ParsePlugins([]string{bad}); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}
