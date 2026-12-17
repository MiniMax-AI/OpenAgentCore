package egress

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// TestARealCLIActsAsItsOwnBot runs the Feishu command-line tool the way a sandbox does:
// it holds a placeholder for its bot's short-lived token, its requests go through the
// proxy, and it trusts the proxy's CA. Two sandboxes stand for two bots. A personal profile
// and a user token are planted where the tool would find them. A stand-in for Feishu, reached
// in place of open.feishu.cn, records what it receives. Nothing leaves this machine.
//
//	OAC_LARK_CLI=<path to the lark-cli binary> go test ./internal/egress -run RealCLI -v
func TestARealCLIActsAsItsOwnBot(t *testing.T) {
	cli := os.Getenv("OAC_LARK_CLI")
	if cli == "" {
		t.Skip("set OAC_LARK_CLI to the lark-cli binary")
	}
	const personalToken = "u-a-personal-user-token"
	bots := []struct{ name, appID, token, botName string }{
		{"oac-sess_one-g1-a1", "cli_a0000000000000a1", "t-bot-one-token", "Bot one"},
		{"oac-sess_two-g1-a1", "cli_a0000000000000a2", "t-bot-two-token", "Bot two"},
	}

	var mu sync.Mutex
	var calls []string
	feishu := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		auth := r.Header.Get("Authorization")
		mu.Lock()
		calls = append(calls, r.Host+r.URL.Path+" "+auth)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		for _, b := range bots {
			if auth != "Bearer "+b.token {
				continue
			}
			switch {
			case r.URL.Path == "/open-apis/bot/v3/info":
				fmt.Fprintf(w, `{"code":0,"msg":"ok","bot":{"activate_status":2,"app_name":%q,"open_id":"ou_%s"}}`, b.botName, b.appID)
			case strings.HasSuffix(r.URL.Path, "/calendars/primary"):
				_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{"calendars":[{"calendar":{"calendar_id":"cal_bot","summary":"Bot","type":"primary","role":"owner"}}]}}`)
			case strings.Contains(r.URL.Path, "/calendar/"):
				_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{"items":[{"event_id":"ev_1","summary":"Weekly sync","start_time":{"timestamp":"1797490800"},"end_time":{"timestamp":"1797494400"}}],"has_more":false}}`)
			case strings.Contains(r.URL.Path, "/wiki/"):
				_, _ = io.WriteString(w, `{"code":0,"msg":"ok","data":{"items":[{"space_id":"sp_1","name":"Team handbook"}],"has_more":false}}`)
			default:
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"code":404,"msg":"not simulated"}`)
			}
			return
		}
		_, _ = io.WriteString(w, `{"code":99991663,"msg":"Invalid access token for authorization."}`)
	})
	// The stand-in answers TLS for whatever name it is asked for, signed by a CA of its own.
	simCA, err := newAuthority([]byte("the stand-in's own authority...."))
	if err != nil {
		t.Fatal(err)
	}
	sim := httptest.NewUnstartedServer(feishu)
	sim.TLS = &tls.Config{GetCertificate: func(h *tls.ClientHelloInfo) (*tls.Certificate, error) { return simCA.leaf(h.ServerName) }}
	sim.StartTLS()
	defer sim.Close()
	simRoots := x509.NewCertPool()
	simRoots.AddCert(simCA.cert)

	proxy, err := New(Options{
		Seed:    []byte("an installation secret for tests"),
		RootCAs: simRoots,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, sim.Listener.Addr().String())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	front := httptest.NewServer(proxy)
	defer front.Close()

	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.pem")
	// As in a sandbox, the bundle holds the roots the tool would trust anyway (here the
	// stand-in's) and the proxy's CA.
	bundle := append(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: simCA.cert.Raw}), proxy.CACertPEM()...)
	if err := os.WriteFile(caFile, bundle, 0o644); err != nil {
		t.Fatal(err)
	}
	home := filepath.Join(dir, "home")
	run := func(env []string, stdin string, args ...string) (string, error) {
		cmd := exec.Command(cli, args...)
		cmd.Env, cmd.Dir, cmd.Stdin = append([]string{"PATH=/usr/bin:/bin", "HOME=" + home, "LARKSUITE_CLI_NO_UPDATE_NOTIFIER=1", "LARKSUITE_CLI_NO_SKILLS_NOTIFIER=1"}, env...), dir, strings.NewReader(stdin)
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	// Someone planted a personal profile in the sandbox's home, as a person would make one.
	if out, err := run(nil, "a-personal-app-secret", "config", "init", "--app-id", "cli_a00000000000personal", "--app-secret-stdin", "--brand", "feishu"); err != nil {
		t.Fatalf("plant a personal profile: %v\n%s", err, out)
	}

	for _, b := range bots {
		proxy.Register(b.name, func(context.Context) ([]contracts.SandboxSecretSpec, error) {
			return []contracts.SandboxSecretSpec{{EnvVar: "LARKSUITE_CLI_TENANT_ACCESS_TOKEN", Value: b.token, Allow: []string{"open.feishu.cn"}, Bearer: true}}, nil
		})
		proxyURL := "http://" + b.name + ":" + proxy.Password(b.name) + "@" + front.Listener.Addr().String()
		// What a sandbox of this bot is given, and a user token someone planted beside it.
		env := []string{
			"HTTPS_PROXY=" + proxyURL, "https_proxy=" + proxyURL, "SSL_CERT_FILE=" + caFile,
			"LARKSUITE_CLI_APP_ID=" + b.appID, "LARKSUITE_CLI_BRAND=feishu", "LARKSUITE_CLI_STRICT_MODE=bot",
			"LARKSUITE_CLI_TENANT_ACCESS_TOKEN=" + proxy.Placeholder(b.name, "LARKSUITE_CLI_TENANT_ACCESS_TOKEN"),
			"LARKSUITE_CLI_USER_ACCESS_TOKEN=" + personalToken,
		}
		out, err := run(env, "", "api", "GET", "/open-apis/bot/v3/info")
		t.Logf("%s: the tool printed:\n%s", b.name, out)
		if err != nil || !strings.Contains(out, b.botName) {
			t.Fatalf("%s: a plain run did not act as its bot (err=%v)", b.name, err)
		}
		// The commands a schedule bot and a knowledge assistant use, as the bot.
		for _, args := range [][]string{{"calendar", "+agenda"}, {"wiki", "+space-list"}} {
			out, err := run(env, "", args...)
			t.Logf("%s: %v printed:\n%s", b.name, args, out)
			if err != nil || !strings.Contains(out, map[string]string{"calendar": "Weekly sync", "wiki": "Team handbook"}[args[0]]) {
				t.Fatalf("%s: %v did not run as the bot (err=%v)", b.name, args, err)
			}
		}
		out, err = run(env, "", "api", "GET", "/open-apis/authen/v1/user_info", "--as", "user")
		t.Logf("%s: with --as user the tool printed:\n%s", b.name, out)
		if err == nil {
			t.Fatalf("%s: a run as the user succeeded", b.name)
		}
		// An agent that turns strict mode off and asks for the user anyway: the tool may send
		// the planted user token, and the proxy refuses it before it goes anywhere.
		out, _ = run(env, "", "config", "strict-mode", "off", "--global")
		t.Logf("%s: turning strict mode off printed:\n%s", b.name, out)
		loose := append(env[:len(env):len(env)], "LARKSUITE_CLI_STRICT_MODE=off")
		out, err = run(loose, "", "api", "GET", "/open-apis/authen/v1/user_info", "--as", "user")
		t.Logf("%s: with strict mode off and --as user the tool printed:\n%s", b.name, out)
		if err == nil {
			t.Fatalf("%s: a run as the user succeeded with strict mode off", b.name)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	t.Logf("the stand-in was called: %v", calls)
	// Every request reached open.feishu.cn with a bot's token, the first bot's before the
	// second's, and none with the user's.
	bot := 0
	for _, c := range calls {
		if !strings.HasPrefix(c, "open.feishu.cn/open-apis/") || strings.Contains(c, personalToken) {
			t.Fatalf("the stand-in received %q", c)
		}
		if bot == 0 && strings.HasSuffix(c, " Bearer "+bots[1].token) {
			bot = 1
		}
		if !strings.HasSuffix(c, " Bearer "+bots[bot].token) {
			t.Fatalf("the stand-in received %q among\n%s", c, strings.Join(calls, "\n"))
		}
	}
	// Whatever the tool wrote holds no bot token.
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if raw, _ := os.ReadFile(path); strings.Contains(string(raw), "t-bot-") {
				t.Errorf("%s holds a bot token", path)
			}
		}
		return nil
	})
}
