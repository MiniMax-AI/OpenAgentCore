package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// feishuPlugin answers as the server does for the plugin: the bot is pending for the first
// reads, then becomes what `then` says.
func feishuPlugin(t *testing.T, then map[string]any) (got *map[string]any) {
	got = &map[string]any{}
	reads := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pending := map[string]any{"id": "fbot_1", "status": "pending", "verification_url": "https://open.feishu.cn/page/launcher?user_code=ABCD", "interval": 5, "expires_at": "2026-12-15T11:09:00Z"}
		switch r.Method + " " + r.URL.Path {
		case "POST /v1/plugins/feishu/bots":
			json.NewDecoder(r.Body).Decode(got)
			json.NewEncoder(w).Encode(pending)
		case "GET /v1/plugins/feishu/bots/fbot_1":
			if reads++; reads < 3 {
				json.NewEncoder(w).Encode(pending)
				return
			}
			json.NewEncoder(w).Encode(then)
		case "GET /v1/plugins/feishu/bots":
			json.NewEncoder(w).Encode(map[string]any{"data": []any{then, pending}})
		case "PATCH /v1/plugins/feishu/bots/fbot_1":
			json.NewDecoder(r.Body).Decode(got)
			json.NewEncoder(w).Encode(then)
		default:
			w.WriteHeader(404)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": `Plugin "feishu" is not enabled on this installation.`}})
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OAC_CONFIG_DIR", t.TempDir())
	t.Setenv("OAC_API_URL", srv.URL)
	t.Setenv("OAC_API_KEY", "good")
	old := feishuWait
	feishuWait = time.Millisecond
	t.Cleanup(func() { feishuWait = old })
	return got
}

func feishuRun(t *testing.T, args ...string) (out, progress string, err error) {
	var o, e bytes.Buffer
	oldOut, oldErr := stdout, stderr
	stdout, stderr = &o, &e
	defer func() { stdout, stderr = oldOut, oldErr }()
	err = run(append([]string{"feishu"}, args...))
	return o.String(), e.String(), err
}

func TestFeishuAddWaitsForTheScan(t *testing.T) {
	connected := map[string]any{"id": "fbot_1", "status": "active", "name": "Helper", "agent": "agent_1", "direct": true, "groups": true, "connection": map[string]any{"state": "connected"}}
	sent := feishuPlugin(t, connected)
	out, progress, err := feishuRun(t, "add", "--agent", "Assistant")
	if err != nil {
		t.Fatal(err)
	}
	if (*sent)["agent"] != "Assistant" || len(*sent) != 1 {
		t.Errorf("sent %v", *sent)
	}
	if !strings.Contains(progress, "https://open.feishu.cn/page/launcher?user_code=ABCD") || strings.Contains(out, "open.feishu.cn") {
		t.Errorf("the link belongs on stderr while waiting:\nstdout %q\nstderr %q", out, progress)
	}
	if !strings.Contains(out, `Bot "Helper" is connected (fbot_1)`) {
		t.Errorf("stdout %q", out)
	}

	// For an agent: the link at once, on stdout, and no waiting.
	out, _, err = feishuRun(t, "add", "--no-wait")
	if err != nil || out != "https://open.feishu.cn/page/launcher?user_code=ABCD\n" {
		t.Errorf("--no-wait: %q, %v", out, err)
	}

	out, _, err = feishuRun(t, "ls")
	if err != nil || !strings.Contains(out, "connected") || !strings.Contains(out, "waiting for the scan") || !strings.Contains(out, "private, groups") {
		t.Errorf("ls: %v\n%s", err, out)
	}

	if _, _, err = feishuRun(t, "set", "fbot_1", "--groups", "off", "--agent", "Other", "--cli", "on"); err != nil {
		t.Fatal(err)
	}
	if (*sent)["groups"] != false || (*sent)["agent"] != "Other" || (*sent)["cli"] != true || len(*sent) != 3 {
		t.Errorf("set sent %v", *sent)
	}
	if _, _, err = feishuRun(t, "add", "--cli", "--no-wait"); err != nil || (*sent)["cli"] != true {
		t.Errorf("add --cli sent %v, %v", *sent, err)
	}
	if _, _, err = feishuRun(t, "add", "--notify", "--no-wait"); err != nil || (*sent)["notify"] != true {
		t.Errorf("add --notify sent %v, %v", *sent, err)
	}
	if _, _, err = feishuRun(t, "add", "--notify=false", "--no-wait"); err != nil || (*sent)["notify"] != false {
		t.Errorf("add --notify=false sent %v, %v", *sent, err)
	}
	if _, _, err = feishuRun(t, "set", "fbot_1", "--notify", "off"); err != nil || (*sent)["notify"] != false {
		t.Errorf("set --notify off sent %v, %v", *sent, err)
	}
	if _, _, err = feishuRun(t, "set", "fbot_1"); err == nil || !strings.Contains(err.Error(), "nothing to change") {
		t.Errorf("set with no change: %v", err)
	}
}

func TestFeishuAddSaysWhyNoBotWasCreated(t *testing.T) {
	feishuPlugin(t, map[string]any{"id": "fbot_1", "status": "failed", "error": "expired_token"})
	if _, _, err := feishuRun(t, "add"); err == nil || !strings.Contains(err.Error(), "the code expired") {
		t.Errorf("expired: %v", err)
	}
	feishuPlugin(t, map[string]any{"id": "fbot_1", "status": "active", "name": "Helper", "connection": map[string]any{"state": "error", "error": "app has no bot"}})
	if _, _, err := feishuRun(t, "add"); err == nil || !strings.Contains(err.Error(), "not connected to Feishu yet: app has no bot") {
		t.Errorf("created but not connected: %v", err)
	}
}

func TestQRBlocks(t *testing.T) {
	text := qrBlocks("https://open.feishu.cn/page/launcher?user_code=ABCD")
	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	if len(lines) < 12 {
		t.Fatalf("%d lines", len(lines))
	}
	width := len([]rune(lines[0]))
	for _, l := range lines {
		// Black on white is set on every line, so a dark terminal still shows a code that scans.
		if !strings.HasPrefix(l, "\x1b[30;107m") || !strings.HasSuffix(l, "\x1b[0m") || len([]rune(l)) != width {
			t.Fatalf("line %q", l)
		}
	}
}

func TestFeishuPluginInstall(t *testing.T) {
	env, err := newEnv("example/core:1", "127.0.0.1", "8080", "")
	if err != nil {
		t.Fatal(err)
	}
	if text, _ := renderCompose(env); strings.Contains(text, "feishu") || strings.Contains(text, "PLUGIN") {
		t.Errorf("an install without the plugin mentions it:\n%s", text)
	}
	env.set("OAC_PLUGINS", "feishu")
	text, err := renderCompose(env)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`OAC_PLUGIN_URLS: "feishu=http://feishu:8090"`, `command: ["oac-feishu", "-listen=:8090", "-server-url=http://server:8080"]`, `OAC_PLUGIN_TOKEN: "${OAC_PLUGIN_TOKEN}"`} {
		if !strings.Contains(text, want) {
			t.Errorf("compose file lacks %q:\n%s", want, text)
		}
	}
	// The plugin is not published on the host, and is not on the sandboxes' network.
	plugin := text[strings.Index(text, "\n  feishu:"):]
	if strings.Contains(plugin, "ports:") || strings.Contains(plugin, "sandbox") {
		t.Errorf("the plugin is reachable from outside the install:\n%s", plugin)
	}
}
