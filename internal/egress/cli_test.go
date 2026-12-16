package egress

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// TestARealCLIGetsItsTokenThroughTheProxy runs the Feishu command-line tool the way a
// sandbox would: its app secret is a placeholder, its requests go through the proxy, and
// it trusts the proxy's CA. A stand-in for Feishu, reached in place of open.feishu.cn,
// gives a token only for the real secret. Nothing leaves this machine.
//
//	OAC_LARK_CLI=<path to the lark-cli binary> go test ./internal/egress -run RealCLI -v
func TestARealCLIGetsItsTokenThroughTheProxy(t *testing.T) {
	cli := os.Getenv("OAC_LARK_CLI")
	if cli == "" {
		t.Skip("set OAC_LARK_CLI to the lark-cli binary")
	}
	const appID, realSecret, token = "cli_a0000000000000ff", "the-real-app-secret-0123456789", "t-issued-by-the-stand-in"

	var mu sync.Mutex
	var calls []string
	var secretSeen string
	feishu := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, r.Method+" "+r.Host+r.URL.Path+" "+r.Header.Get("Content-Type")+" DPoP="+fmt.Sprint(r.Header.Get("DPoP") != ""))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			var req struct {
				AppID     string `json:"app_id"`
				AppSecret string `json:"app_secret"`
			}
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			secretSeen = req.AppSecret
			mu.Unlock()
			if req.AppID != appID || req.AppSecret != realSecret {
				io.WriteString(w, `{"code":10014,"msg":"app secret invalid"}`)
				return
			}
			fmt.Fprintf(w, `{"code":0,"msg":"ok","tenant_access_token":%q,"expire":7200}`, token)
		case "/oauth/v3/token":
			form, _ := url.ParseQuery(string(body))
			mu.Lock()
			secretSeen = form.Get("client_secret")
			mu.Unlock()
			if form.Get("client_id") != appID || form.Get("client_secret") != realSecret {
				w.WriteHeader(http.StatusBadRequest)
				io.WriteString(w, `{"code":20002,"error":"invalid_client","error_description":"The client secret is invalid."}`)
				return
			}
			fmt.Fprintf(w, `{"code":0,"access_token":%q,"expires_in":7200,"token_type":"Bearer"}`, token)
		case "/open-apis/bot/v3/info":
			if r.Header.Get("Authorization") != "Bearer "+token {
				io.WriteString(w, `{"code":99991663,"msg":"Invalid access token for authorization."}`)
				return
			}
			io.WriteString(w, `{"code":0,"msg":"ok","bot":{"activate_status":2,"app_name":"Stand-in bot","open_id":"ou_stand_in"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"code":404,"msg":"not simulated"}`)
		}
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
	const name = "oac-sess_cli-g1-a1"
	proxy.Register(name, func(context.Context) ([]contracts.SandboxSecretSpec, error) {
		return []contracts.SandboxSecretSpec{{EnvVar: "FEISHU_APP_SECRET", Value: realSecret, Allow: []string{"accounts.feishu.cn"}, InjectHeader: true, InjectBody: true}}, nil
	})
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
	placeholder := proxy.Placeholder(name, "FEISHU_APP_SECRET")
	proxyURL := "http://" + name + ":" + proxy.Password(name) + "@" + front.Listener.Addr().String()
	// Nothing of this machine's own environment or profile reaches the tool.
	env := []string{
		"PATH=/usr/bin:/bin",
		"HOME=" + filepath.Join(dir, "home"),
		"LARKSUITE_CLI_CONFIG_DIR=" + filepath.Join(dir, "config"),
		"LARKSUITE_CLI_DATA_DIR=" + filepath.Join(dir, "data"),
		"LARKSUITE_CLI_LOG_DIR=" + filepath.Join(dir, "logs"),
		"LARKSUITE_CLI_NO_UPDATE_NOTIFIER=1",
		"LARKSUITE_CLI_NO_SKILLS_NOTIFIER=1",
		"HTTPS_PROXY=" + proxyURL,
		"https_proxy=" + proxyURL,
		"SSL_CERT_FILE=" + caFile,
	}
	run := func(stdin string, args ...string) ([]byte, error) {
		cmd := exec.Command(cli, args...)
		cmd.Env, cmd.Dir, cmd.Stdin = env, dir, strings.NewReader(stdin)
		return cmd.CombinedOutput()
	}
	// The tool is told its app the way a sandbox would do it: the secret it stores is the
	// placeholder from the environment.
	if out, err := run(placeholder, "config", "init", "--app-id", appID, "--app-secret-stdin", "--brand", "feishu"); err != nil {
		t.Fatalf("config init: %v\n%s", err, out)
	} else {
		t.Logf("config init printed:\n%s", out)
	}
	out, runErr := run("", "api", "GET", "/open-apis/bot/v3/info")
	// The tool's own variable names would not do for the vault: with them in the
	// environment it expects a ready token there and asks for none, whatever it has stored.
	env = append(env, "LARKSUITE_CLI_APP_ID="+appID, "LARKSUITE_CLI_APP_SECRET="+placeholder)
	if blocked, err := run("", "api", "GET", "/open-apis/bot/v3/info"); err == nil || !strings.Contains(string(blocked), "token_missing") {
		t.Errorf("with its own variable names in the environment the tool printed (err=%v):\n%s", err, blocked)
	}
	mu.Lock()
	defer mu.Unlock()
	t.Logf("the tool printed:\n%s", out)
	t.Logf("the stand-in was called: %v", calls)
	if runErr != nil {
		t.Fatalf("the tool failed: %v", runErr)
	}
	if secretSeen != realSecret {
		t.Fatalf("the token endpoint received the secret %q", secretSeen)
	}
	if !strings.Contains(string(out), "Stand-in bot") {
		t.Fatal("the tool did not get the bot's information with the token")
	}
	if strings.Contains(string(out), realSecret) {
		t.Fatal("the tool printed the real secret")
	}
	// Whatever the tool wrote to its directories holds the placeholder at most.
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			t.Logf("the tool's directories hold %s", strings.TrimPrefix(path, dir))
			if raw, _ := os.ReadFile(path); strings.Contains(string(raw), realSecret) {
				t.Errorf("%s holds the real secret", path)
			}
		}
		return nil
	})
}
