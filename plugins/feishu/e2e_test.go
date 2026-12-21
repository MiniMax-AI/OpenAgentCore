package feishu

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/testmysql"
)

// TestAgainstARealServer runs the plugin against a real oac-server: the server is built from
// this tree and started with -plugin, a scripted model and the fake sandbox; only Feishu is
// faked.
//
//	OAC_FEISHU_E2E=1 go test ./plugins/feishu -run RealServer -v
//
// It listens on five ports from OAC_FEISHU_E2E_PORT (default 18500).
func TestAgainstARealServer(t *testing.T) {
	if os.Getenv("OAC_FEISHU_E2E") == "" {
		t.Skip("set OAC_FEISHU_E2E=1 to run against a real oac-server")
	}
	root, _ := filepath.Abs("../..")
	if _, err := os.Stat(filepath.Join(root, "harnesses", "mcode", "core", "harness.mjs")); err != nil {
		t.Fatalf("build the mcode core first: %v", err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	port := 18500
	if v := os.Getenv("OAC_FEISHU_E2E_PORT"); v != "" {
		port, _ = strconv.Atoi(v)
	}
	addr := func(i int) string { return fmt.Sprintf("127.0.0.1:%d", port+i) }
	dsn := testmysql.New(t, "oac_feishu_e2e_")

	run := func(name string, env []string, bin string, args ...string) {
		cmd := exec.Command(bin, args...)
		cmd.Dir, cmd.Env = root, append(os.Environ(), env...)
		logFile, _ := os.Create(filepath.Join(t.TempDir(), name+".log"))
		cmd.Stdout, cmd.Stderr = logFile, logFile
		if err := cmd.Start(); err != nil {
			t.Fatalf("start %s: %v", name, err)
		}
		t.Cleanup(func() {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			if t.Failed() {
				out, _ := os.ReadFile(logFile.Name())
				t.Logf("%s log:\n%s", name, out[max(0, len(out)-4000):])
			}
		})
	}
	serverBin := filepath.Join(t.TempDir(), "oac-server")
	build := exec.Command("go", "build", "-o", serverBin, "./cmd/oac-server")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build oac-server: %v\n%s", err, out)
	}
	// The manifest of this tree, sealed beside links to its engines.
	manifest := filepath.Join(t.TempDir(), "harnesses.json")
	listed, err := os.ReadFile(filepath.Join(root, "harnesses", "harnesses.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, listed, 0o644); err != nil {
		t.Fatal(err)
	}
	engines, err := os.ReadDir(filepath.Join(root, "harnesses"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range engines {
		if e.IsDir() {
			if err := os.Symlink(filepath.Join(root, "harnesses", e.Name()), filepath.Join(filepath.Dir(manifest), e.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
	if out, err := exec.Command(serverBin, "-seal-harness-manifest", manifest).CombinedOutput(); err != nil {
		t.Fatalf("seal the manifest: %v\n%s", err, out)
	}
	run("model", []string{"HOST=127.0.0.1", "PORT=" + strconv.Itoa(port+3)}, node, "scripts/scripted-llm.mjs")
	run("server", []string{"OAC_PLUGIN_TOKEN=" + testToken, "OAC_MASTER_KEY=e2e-master", "OAC_TOKEN_SECRET=e2e-token", "OAC_WORK_SECRET=e2e-work", "OAC_INTERNAL_RPC_KEY=e2e-rpc"},
		serverBin, "-role=all", "-sandbox-provider=fake", "-addr="+addr(0), "-rpc-addr="+addr(1), "-worker-addr="+addr(2), "-worker-public-url=http://"+addr(2)+"/rpc",
		"-dsn", dsn, "-harness-manifest", manifest, "-default-harness", "mcode", "-node-bin", node, "-plugin", "feishu=http://"+addr(4))
	base := "http://" + addr(0)
	waitFor(t, "the server to start", func() bool {
		resp, err := http.Get(base + "/healthz")
		if err == nil {
			resp.Body.Close()
		}
		return err == nil
	})

	// An account, a model, an environment and an agent, as a newcomer would make them.
	_, signup := callAPI(t, base, "POST", "/v1/console/signup", map[string]string{"Content-Type": "application/json"}, `{"email":"e2e@example.com","password":"password123"}`)
	cookie := map[string]string{"Content-Type": "application/json", "Cookie": "oac_session=" + fmt.Sprint(signup["token"])}
	_, key := callAPI(t, base, "POST", "/v1/console/api_keys", cookie, `{"name":"e2e"}`)
	auth := map[string]string{"Content-Type": "application/json", "X-Api-Key": fmt.Sprint(key["api_key"])}
	api := func(method, path, body string) (int, map[string]any) {
		t.Helper()
		return callAPI(t, base, method, path, auth, body)
	}
	must := func(method, path, body string) map[string]any {
		t.Helper()
		code, out := api(method, path, body)
		if code != 200 {
			t.Fatalf("%s %s: %d %v", method, path, code, out)
		}
		return out
	}
	must("POST", "/v1/model_configs", `{"model_alias":"scripted","provider_type":"anthropic-messages","upstream_model":"scripted","base_url":"http://`+addr(3)+`","api_key":"none","info":{"modalities":{"input":["text","image"]}}}`)
	environment := must("POST", "/v1/environments", `{"name":"sandbox","config":{"type":"cloud","networking":{"type":"unrestricted"}}}`)["id"]

	// The plugin, with Feishu faked behind its two interfaces and its registration endpoint.
	feishu, reg := newFakeFeishu(), newFakeRegistration(t)
	feishu.apps[testApp] = "app-secret-value"
	var svc *Service
	var listener *http.Server
	startPlugin := func() {
		db, err := store.OpenMySQL(context.Background(), dsn)
		if err != nil {
			t.Fatal(err)
		}
		svc, err = New(Config{DB: db, ServerURL: base, PluginToken: testToken, MasterKey: []byte(strings.Repeat("k", 32)), Connect: feishu.connect})
		if err != nil {
			t.Fatal(err)
		}
		svc.cardEvery, svc.pollEvery = 300*time.Millisecond, 100*time.Millisecond
		svc.reg = registrar{feishu: reg.feishu.URL, lark: reg.lark.URL}
		if err := svc.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", addr(4))
		if err != nil {
			t.Fatal(err)
		}
		listener = &http.Server{Handler: svc.Handler()}
		go listener.Serve(ln)
	}
	stopPlugin := func() {
		_ = listener.Close()
		svc.Close()
		_ = svc.db.Close()
	}
	startPlugin()
	t.Cleanup(func() { stopPlugin() })

	// The bot API through the server, with a real API key and without.
	if code, out := callAPI(t, base, "GET", "/v1/plugins/feishu/bots", nil, ""); code != 401 {
		t.Fatalf("the bot API without a key: %d %v", code, out)
	}
	if code, out := callAPI(t, "http://"+addr(4), "GET", "/bots", auth, ""); code != 401 {
		t.Fatalf("the plugin called directly with an API key: %d %v", code, out)
	}
	// A space without an agent is told to create one; the plugin creates none for it.
	if code, out := api("POST", "/v1/plugins/feishu/bots", `{}`); code != 400 || errorMessage(out) != "This space has no agent. Create one first." {
		t.Fatalf("a bot for a space without an agent: %d %v", code, out)
	}
	if agents := must("GET", "/v1/agents", "")["data"].([]any); len(agents) != 0 {
		t.Fatalf("the plugin created an agent: %v", agents)
	}
	// The agent names its vault, so a session the bot starts gets it: the bot names none.
	vault := fmt.Sprint(must("POST", "/v1/vaults", `{"display_name":"Helper"}`)["id"])
	must("POST", "/v1/vaults/"+vault+"/credentials", `{"auth":{"type":"environment_variable","secret_name":"REGION","value":"cn-north"}}`)
	must("POST", "/v1/vaults/"+vault+"/credentials", `{"auth":{"type":"environment_variable","secret_name":"TOKEN","secret_value":"real-token-value","networking":{"type":"unrestricted"}}}`)
	agent := must("POST", "/v1/agents", `{"name":"Helper","model":{"id":"scripted"},"tools":[{"type":"agent_toolset_20260401"}],"vault_ids":["`+vault+`"]}`)["id"]
	// Scan-to-create: the space's only agent and only environment.
	pending := must("POST", "/v1/plugins/feishu/bots", `{}`)
	bot := fmt.Sprint(pending["id"])
	t.Logf("POST /v1/plugins/feishu/bots -> status=%v interval=%v verification_url=%.60s...", pending["status"], pending["interval"], pending["verification_url"])
	if pending["agent"] != agent || pending["environment_id"] != environment {
		t.Fatalf("the bot's agent and environment: %v", pending)
	}
	reg.answer(func(string) (int, string) {
		return 200, `{"client_id":"` + testApp + `","client_secret":"app-secret-value"}`
	})
	if _, err := svc.db.Exec("UPDATE plugin_feishu_bots SET next_poll_at = 0"); err != nil {
		t.Fatal(err)
	}
	var state map[string]any
	waitFor(t, "the scanned bot to connect", func() bool {
		state = must("GET", "/v1/plugins/feishu/bots/"+bot, "")
		conn, _ := state["connection"].(map[string]any)
		return state["status"] == "active" && conn["state"] == "connected"
	})
	raw, _ := json.Marshal(state)
	t.Logf("GET /v1/plugins/feishu/bots/%s -> %s", bot, raw)
	if list := must("GET", "/v1/plugins/feishu/bots", "")["data"].([]any); len(list) != 1 || strings.Contains(string(raw), "app-secret-value") {
		t.Fatalf("bot list: %v", list)
	}

	sessions := func() []any {
		t.Helper()
		return must("GET", "/v1/sessions", "")["data"].([]any)
	}
	say := func(id, text string) { feishu.deliver(t, testApp, privateText(id, "ou_a", text)) }
	answered := func(card int, want string) {
		t.Helper()
		for deadline := time.Now().Add(60 * time.Second); !strings.Contains(feishu.card(card), want); time.Sleep(100 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("card %d never said %q: %s", card, want, feishu.card(card))
			}
		}
		t.Logf("card %d: %s", card, feishu.card(card))
	}

	// A private message makes a session and ends as one card with the scripted reply.
	say("om_1", "Run `echo feishu-$((6*7)) $REGION $TOKEN` and tell me what it printed.")
	answered(1, "The command printed: feishu-42 cn-north [REDACTED_SECRET:TOKEN]")
	if card := feishu.card(1); !strings.Contains(card, "已完成") || !strings.Contains(card, "处理过程 · 1 步") || strings.Contains(card, "echo feishu-") || !strings.Contains(card, "总耗时") || !strings.Contains(card, "沙箱启动") || !strings.Contains(card, "TPS ") || strings.Contains(card, "TPS —") || strings.Contains(card, "TPS ≈") {
		t.Errorf("final card: %s", card)
	}
	list := sessions()
	if len(list) != 1 {
		t.Fatalf("%d sessions after one message", len(list))
	}
	first := list[0].(map[string]any)
	t.Logf("session %v: title=%q metadata=%v status=%v", first["id"], first["title"], first["metadata"], first["status"])
	if meta, _ := first["metadata"].(map[string]any); meta["source"] != "feishu" {
		t.Errorf("session metadata: %v", first["metadata"])
	}

	// A second message goes on in the same session.
	say("om_2", "Run `echo again-$((5+5))`")
	answered(2, "The command printed: again-10")
	if c := feishu.card(2); !strings.Contains(c, "沙箱复用") {
		t.Errorf("second turn: %s", c)
	}
	if n := len(sessions()); n != 1 {
		t.Fatalf("%d sessions after the second message", n)
	}
	events := must("GET", "/v1/sessions/"+fmt.Sprint(first["id"])+"/events?types=user.message&limit=10", "")["data"].([]any)
	if len(events) != 2 {
		t.Errorf("%d user messages in the session", len(events))
	}

	// /clear, and the next message starts a new session.
	say("om_3", "/clear")
	answered(3, "已清空上下文")
	say("om_4", "Run `echo fresh-$((1+1))`")
	answered(4, "The command printed: fresh-2")
	if n := len(sessions()); n != 2 {
		t.Fatalf("%d sessions after /clear and a message", n)
	}

	// The plugin is restarted in the middle of a turn; the same card still gets the result.
	say("om_5", "Run `sleep 4 && echo late-$((20+3))`")
	answered(5, "处理中 · 正在运行 · 1 步")
	if c := feishu.card(5); !strings.Contains(c, " · 已用 ") || !strings.Contains(c, "TPS ") || strings.Contains(c, "TPS —") {
		t.Errorf("progress: %s", c)
	}
	stopPlugin()
	t.Log("plugin stopped in the middle of the turn")
	startPlugin()
	answered(5, "The command printed: late-23")
	if cards := len(feishu.sent()); cards != 5 {
		t.Errorf("%d cards for five messages", cards)
	}
	if card := feishu.card(5); strings.Count(card, "运行命令") != 1 || strings.Contains(card, "sleep 4") || !strings.Contains(card, "处理过程 · 1 步") {
		t.Errorf("card after the restart: %s", card)
	}

	// A message sent while a turn runs joins it: the Agent takes it in at its next step, and
	// the turn's answer is on one card, the later message's.
	say("om_6", "Run `sleep 3 && echo slow-$((3+3))`")
	answered(6, "处理中 · 正在运行 · 1 步")
	say("om_7", "Run `echo joined-$((4+4))`")
	answered(6, "已并入下一条")
	answered(7, "The command printed: joined-8")
	if card := feishu.card(6); !strings.Contains(card, "运行命令") || strings.Contains(card, "sleep 3") || strings.Contains(card, "The command printed") {
		t.Errorf("the card of the message that was joined: %s", card)
	}
	if card := feishu.card(7); !strings.Contains(card, "处理过程 · 1 步") || strings.Contains(card, "sleep 3") {
		t.Errorf("the card of the message that joined: %s", card)
	}
	if n, m := feishu.showing("The command printed: joined-8"), feishu.showing("The command printed: slow-6"); n != 1 || m != 0 {
		t.Errorf("the answer is on %d cards, an answer to the first message alone on %d", n, m)
	}

	// /stop interrupts the running turn.
	say("om_8", "[g4:slow-bash]")
	answered(8, "处理中 · 正在运行 · 1 步")
	say("om_9", "/stop")
	answered(9, "已停止。")
	answered(8, "已按要求停止")

	// The session is archived on the server: the conversation goes on in a new one.
	current := fmt.Sprint(sessions()[0].(map[string]any)["id"])
	must("POST", "/v1/sessions/"+current+"/archive", "")
	say("om_10", "Run `echo moved-$((7+7))`")
	answered(10, "The command printed: moved-14")
	if n := len(must("GET", "/v1/sessions?include_archived=true", "")["data"].([]any)); n != 3 {
		t.Errorf("%d sessions after the archived one was replaced", n)
	}

	// An image and a file, sent to a session whose sandbox is already running: the model is
	// shown the image, and a command of the Agent's reads both from the sandbox. The fake
	// sandbox keeps a sandbox's root in a directory and names it in OAC_FAKE_ROOTFS.
	current = fmt.Sprint(sessions()[0].(map[string]any)["id"])
	feishu.has("om_image", "img_1", "image", shownPNG)
	feishu.deliver(t, testApp, private("om_image", "image", `{"image_key":"img_1"}`))
	answered(11, fmt.Sprintf("I was shown image/png of %d bytes.", len(shownPNG)))
	feishu.has("om_file", "file_1", "file", []byte("the report says forty-two\n"))
	feishu.deliver(t, testApp, private("om_file", "file", `{"file_key":"file_1","file_name":"Q3 report.txt"}`))
	answered(12, "The command printed: This message was sent to you in a Feishu private chat (message om_file")
	say("om_read", "Run `cd \"$OAC_FAKE_ROOTFS/mnt/session/uploads\" && cat om_file/Q3_report.txt && wc -c < om_image/image-1.png | tr -d ' '`")
	answered(13, "the report says forty-two")
	if card := feishu.card(13); !strings.Contains(card, fmt.Sprintf("\\n%d", len(shownPNG))) {
		t.Errorf("the image in the sandbox is not the image sent: %s", card)
	}
	if n := len(feishu.sent()); n != 13 {
		t.Errorf("%d cards after an image and a file that were passed on", n)
	}
	mounted := map[string]bool{}
	for _, res := range must("GET", "/v1/sessions/"+current+"/resources", "")["data"].([]any) {
		mounted[fmt.Sprint(res.(map[string]any)["mount_path"])] = true
	}
	if len(mounted) != 2 || !mounted["/mnt/session/uploads/om_image/image-1.png"] || !mounted["/mnt/session/uploads/om_file/Q3_report.txt"] {
		t.Errorf("the session's files: %v", mounted)
	}
	latest := must("GET", "/v1/sessions/"+current+"/events?types=user.message&order=desc&limit=3", "")["data"].([]any)
	raw, _ = json.Marshal(latest[2].(map[string]any)["content"])
	if !strings.Contains(string(raw), `"media_type":"image/png"`) || !strings.Contains(string(raw), "/mnt/session/uploads/om_image/image-1.png, also attached here as an image") {
		t.Errorf("the image's user message: %.600s", raw)
	}

	// The new Agent takes over after /clear. Its legacy always_ask policy must
	// not cause a confirmation card on M Code.
	asker := must("POST", "/v1/agents", `{"name":"Asker","model":{"id":"scripted"},"system":"x","tools":[{"type":"agent_toolset_20260401","default_config":{"permission_policy":{"type":"always_ask"}}}]}`)
	if got := must("PATCH", "/v1/plugins/feishu/bots/"+bot, `{"agent":"Asker"}`); got["agent"] != asker["id"] {
		t.Fatalf("patch: %v", got)
	}
	say("om_11", "Run `echo same-$((8+8))`")
	answered(14, "The command printed: same-16")
	if id := sessions()[0].(map[string]any)["id"]; id != current {
		t.Fatalf("the bot replaced its session before /clear: %v", id)
	}
	say("om_12", "/clear")
	answered(15, "已清空上下文")
	say("om_13", "Run `echo asked-$((9+9))`")
	answered(16, "The command printed: asked-18")
	if id := sessions()[0].(map[string]any)["agent"].(map[string]any)["id"]; id != asker["id"] {
		t.Fatalf("wrong agent after /clear: %v", id)
	}
	if card := feishu.card(16); !strings.Contains(card, "已完成") || strings.Contains(card, "需要先确认") || !strings.Contains(card, "运行命令") || strings.Contains(card, "echo asked-") {
		t.Errorf("bypass card: %s", card)
	}

	// The Feishu CLI: the bot's Agent gets a vault with the app and its tenant token, which
	// moves with the bot to another Agent, is renewed, and is taken back.
	cliVault := func(agentID string) string {
		t.Helper()
		ids, _ := must("GET", "/v1/agents/"+agentID, "")["vault_ids"].([]any)
		for _, id := range ids {
			if id != vault {
				return fmt.Sprint(id)
			}
		}
		return ""
	}
	if got := must("PATCH", "/v1/plugins/feishu/bots/"+bot, `{"cli":true}`); got["cli"] != true {
		t.Fatalf("switching the CLI on: %v", got)
	}
	onAsker := cliVault(fmt.Sprint(asker["id"]))
	if onAsker == "" {
		t.Fatal("the bot's Agent was not given the CLI's vault")
	}
	must("PATCH", "/v1/plugins/feishu/bots/"+bot, `{"agent":"Helper"}`)
	if cliVault(fmt.Sprint(asker["id"])) != "" || cliVault(fmt.Sprint(agent)) != onAsker {
		t.Fatalf("the vault did not move with the bot: Asker %q, Helper %q", cliVault(fmt.Sprint(asker["id"])), cliVault(fmt.Sprint(agent)))
	}
	credentials := func(vaultID string) map[string]map[string]any {
		out := map[string]map[string]any{}
		for _, c := range must("GET", "/v1/vaults/"+vaultID+"/credentials", "")["data"].([]any) {
			c := c.(map[string]any)
			a := c["auth"].(map[string]any)
			a["updated_at"] = c["updated_at"]
			out[fmt.Sprint(a["secret_name"])] = a
		}
		return out
	}
	creds := credentials(onAsker)
	raw, _ = json.Marshal(creds)
	t.Logf("the CLI's vault: %s", raw)
	tok := creds["LARKSUITE_CLI_TENANT_ACCESS_TOKEN"]
	if creds["LARKSUITE_CLI_APP_ID"]["value"] != testApp || creds["LARKSUITE_CLI_STRICT_MODE"]["value"] != "bot" || creds["LARKSUITE_CLI_BRAND"]["value"] != "feishu" ||
		fmt.Sprint(tok["injection_location"]) != "map[bearer:true body:false header:false]" || fmt.Sprint(tok["networking"]) != "map[allowed_hosts:[open.feishu.cn] type:limited]" ||
		strings.Contains(string(raw), "t-"+testApp) {
		t.Fatalf("the CLI's vault holds %s", raw)
	}
	steps := fmt.Sprint(must("GET", "/v1/environments/"+fmt.Sprint(environment), "")["config"])
	if strings.Count(steps, "npm install -g @larksuite/cli") != 1 {
		t.Fatalf("the environment does not install the tool once: %s", steps)
	}
	// A session started from Feishu, and one started through the API, both get it.
	say("om_cli_1", "/clear")
	answered(17, "已清空上下文")
	say("om_cli_2", "Run `echo $LARKSUITE_CLI_APP_ID $LARKSUITE_CLI_STRICT_MODE $LARKSUITE_CLI_TENANT_ACCESS_TOKEN`")
	answered(18, "The command printed: "+testApp+" bot [REDACTED_SECRET:LARKSUITE_CLI_TENANT_ACCESS_TOKEN]")
	plain := must("POST", "/v1/sessions", `{"agent":"`+fmt.Sprint(agent)+`","environment_id":"`+fmt.Sprint(environment)+`"}`)
	if fmt.Sprint(plain["vault_ids"]) != fmt.Sprintf("[%s %s]", vault, onAsker) {
		t.Fatalf("a session started through the API has the vaults %v", plain["vault_ids"])
	}
	// A renewed token is written once; an unchanged one is not written again.
	feishu.mu.Lock()
	feishu.tokens[testApp] = "t-renewed"
	feishu.mu.Unlock()
	svc.cliSweep()
	renewed := credentials(onAsker)["LARKSUITE_CLI_TENANT_ACCESS_TOKEN"]["updated_at"]
	svc.cliSweep()
	if renewed == tok["updated_at"] || credentials(onAsker)["LARKSUITE_CLI_TENANT_ACCESS_TOKEN"]["updated_at"] != renewed {
		t.Fatalf("the token was written at %v, %v and %v", tok["updated_at"], renewed, credentials(onAsker)["LARKSUITE_CLI_TENANT_ACCESS_TOKEN"]["updated_at"])
	}
	// One Agent acts as one bot.
	feishu.apps["cli_0123456789abcdee"] = "second-secret"
	if code, out := api("POST", "/v1/plugins/feishu/bots", `{"app_id":"cli_0123456789abcdee","app_secret":"second-secret","agent":"Helper","cli":true}`); code != 409 {
		t.Fatalf("a second CLI bot for one Agent: %d %v", code, out)
	}
	second := must("POST", "/v1/plugins/feishu/bots", `{"app_id":"cli_0123456789abcdee","app_secret":"second-secret","agent":"Asker","cli":true}`)
	onSecond := cliVault(fmt.Sprint(asker["id"]))
	if onSecond == "" || onSecond == onAsker || credentials(onSecond)["LARKSUITE_CLI_APP_ID"]["value"] != "cli_0123456789abcdee" {
		t.Fatalf("the second bot's vault: %q", onSecond)
	}
	// Switched off, the vault leaves the Agent and is archived; a new session has no tool.
	must("PATCH", "/v1/plugins/feishu/bots/"+bot, `{"cli":false}`)
	if cliVault(fmt.Sprint(agent)) != "" || must("GET", "/v1/vaults/"+onAsker, "")["archived_at"] == nil {
		t.Fatal("the CLI's vault was not taken back")
	}
	say("om_cli_3", "/clear")
	answered(19, "已清空上下文")
	say("om_cli_4", "Run `echo app=$LARKSUITE_CLI_APP_ID`")
	answered(20, "The command printed: app=")
	// A bot deleted with its CLI on takes it back too.
	must("DELETE", "/v1/plugins/feishu/bots/"+fmt.Sprint(second["id"]), "")
	if cliVault(fmt.Sprint(asker["id"])) != "" || must("GET", "/v1/vaults/"+onSecond, "")["archived_at"] == nil {
		t.Fatal("deleting the bot did not take its CLI back")
	}

	deleted := must("DELETE", "/v1/plugins/feishu/bots/"+bot, "")
	t.Logf("DELETE /v1/plugins/feishu/bots/%s -> %v", bot, deleted["message"])
	if code, _ := api("GET", "/v1/plugins/feishu/bots/"+bot, ""); code != 404 {
		t.Errorf("the deleted bot is still there: %d", code)
	}
}

// shownPNG is a whole 12x12 PNG. An engine may decode an image and leave out one it cannot
// decode, or one too small for the model, before it shows it to a model.
var shownPNG, _ = base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAwAAAAMCAIAAADZF8uwAAAAF0lEQVR4nGOsNjrBQAgwEVQxqmgAFAEAml8BjQmi/nsAAAAASUVORK5CYII=")
