package sandbox

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/egress"
)

// standIns stands in for the hosts named, on this machine: every request is recorded, as
// "host:port auth=... key=... query=... body=...", and answered "ok" or what answer says.
// Port 80 is plain HTTP; 443 and 8443 are TLS, with a certificate for the names. Other hosts
// are reached as they are.
type standIns struct {
	mu      sync.Mutex
	seen    []string
	names   []string
	answer  func(*http.Request) string
	servers map[string]*httptest.Server // by port
	ca      []byte                      // PEM of the certificate the TLS ports present
}

func newStandIns(t *testing.T, names ...string) *standIns {
	t.Helper()
	s := &standIns{names: names, servers: map[string]*httptest.Server{}}
	record := func(port string) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			host, _, err := net.SplitHostPort(r.Host)
			if err != nil {
				host = r.Host
			}
			s.mu.Lock()
			s.seen = append(s.seen, fmt.Sprintf("%s:%s auth=%s key=%s query=%s body=%s", host, port, r.Header.Get("Authorization"), r.Header.Get("X-Key"), r.URL.RawQuery, body))
			s.mu.Unlock()
			if s.answer != nil {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				_, _ = io.WriteString(w, s.answer(r))
				return
			}
			_, _ = io.WriteString(w, "ok")
		})
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "stand-in"}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	s.ca = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	for _, port := range []string{"443", "8443"} {
		srv := httptest.NewUnstartedServer(record(port))
		srv.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
		srv.StartTLS()
		s.servers[port] = srv
	}
	s.servers["80"] = httptest.NewServer(record("80"))
	t.Cleanup(func() {
		for _, srv := range s.servers {
			srv.Close()
		}
	})
	return s
}

// dial reaches a host named at the stand-in for its port.
func (s *standIns) dial(ctx context.Context, network string, addr string) (net.Conn, error) {
	host, port, _ := net.SplitHostPort(addr)
	if !slices.Contains(s.names, host) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	srv, ok := s.servers[port]
	if !ok {
		return nil, fmt.Errorf("no stand-in for %s", addr)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
}

func (s *standIns) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.seen
	s.seen = nil
	return out
}

// countingListener counts the connections sandboxes open to the proxy.
type countingListener struct {
	net.Listener
	n atomic.Int64
}

func (l *countingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err == nil {
		l.n.Add(1)
	}
	return c, err
}

// e2bKeepAlive is run by python3 in the sandbox. It opens one tunnel through the proxy to
// each host named in argv, then at each step sends one request on every tunnel, and waits
// for the file /tmp/step<N> before the next step. It prints the status of each request.
const e2bKeepAlive = `
import base64, http.client, os, sys, time, urllib.parse
p = urllib.parse.urlsplit(os.environ["HTTPS_PROXY"])
auth = base64.b64encode((urllib.parse.unquote(p.username) + ":" + urllib.parse.unquote(p.password)).encode()).decode()
conns = []
for spec in sys.argv[1:]:
    host, header, var = spec.split(",")
    c = http.client.HTTPSConnection(p.hostname, p.port, timeout=60)
    c.set_tunnel(host, 443, headers={"Proxy-Authorization": "Basic " + auth})
    conns.append((c, host, header, var))
for step in (1, 2, 3):
    if step > 1:
        while not os.path.exists("/tmp/step%d" % step):
            time.sleep(0.2)
    for c, host, header, var in conns:
        value = os.environ[var]
        if header == "Authorization":
            value = "Bearer " + value
        c.request("GET", "/step%d" % step, headers={header: value})
        r = c.getresponse()
        r.read()
        print(step, host, r.status, flush=True)
`

// TestE2BRealSecretsThroughTheProxy proves, on a real E2B-compatible service, that a
// sandbox's secrets reach their hosts only through this server's proxy: substituted where
// the credential allows, the placeholder everywhere else, and a change applying from the
// next request on a connection already open. The sandbox must reach the proxy:
// OAC_E2B_EGRESS_LISTEN is where it listens here, OAC_E2B_EGRESS_ADDR where sandboxes reach it.
func TestE2BRealSecretsThroughTheProxy(t *testing.T) {
	listen, public := os.Getenv("OAC_E2B_EGRESS_LISTEN"), os.Getenv("OAC_E2B_EGRESS_ADDR")
	if listen == "" || public == "" {
		t.Skip("set OAC_E2B_EGRESS_LISTEN and OAC_E2B_EGRESS_ADDR, the proxy's address here and as the sandboxes reach it")
	}
	sid := fmt.Sprintf("e2bsec%d", time.Now().UnixNano())
	hosts := newStandIns(t, "api.example.com", "other.example.com", "open.feishu.cn")
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(hosts.ca)
	proxy, err := egress.New(egress.Options{Seed: []byte(sid + " seed of this test only"), Dial: hosts.dial, RootCAs: roots})
	if err != nil {
		t.Fatal(err)
	}
	inner, err := net.Listen("tcp", listen)
	if err != nil {
		t.Fatal(err)
	}
	ln := &countingListener{Listener: inner}
	srv := &http.Server{Handler: proxy}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	const apiKey, botToken = "dummy-api-key-1", "t-dummy-bot-token-1"
	live := &liveSecrets{}
	set := func(api, bot string) {
		live.mu.Lock()
		defer live.mu.Unlock()
		live.secrets = nil
		if api != "" {
			live.secrets = append(live.secrets, contracts.SandboxSecretSpec{EnvVar: "API_KEY", Value: api, Allow: []string{"api.example.com"}, InjectHeader: true, InjectBody: true})
		}
		if bot != "" {
			live.secrets = append(live.secrets, contracts.SandboxSecretSpec{EnvVar: "BOT_TOKEN", Value: bot, Allow: []string{"open.feishu.cn"}, Bearer: true})
		}
	}
	set(apiKey, botToken)
	p := newRealE2B(t, E2BConfig{Scope: sid, ControlPlaneURL: realE2BControlPlane(t), Egress: &Egress{Proxy: proxy, Addr: public, Secrets: live}})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	opts := e2bOpts(sid, 1)
	opts.Labels["oac.test"] = "oac-e2b-vault-proof"
	opts.Secrets = live.secrets
	opts.Patches = []contracts.RootfsPatch{{Kind: contracts.PatchText, Path: "/opt/standin.pem", RawBytes: hosts.ca, Replace: true}}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
		defer ccancel()
		_ = p.RemoveVolume(cctx, opts.VolumeName)
	})
	inst, err := p.Create(ctx, opts)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	ref := inst.InstanceRef
	run := func(script string) string {
		t.Helper()
		out, errOut, code := runRealE2B(t, p, ref, "", "-c", script)
		if code != 0 {
			t.Fatalf("%s: exit %d: %s %s", script, code, out, errOut)
		}
		return out
	}
	expect := func(what string, want ...string) {
		t.Helper()
		got := hosts.take()
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Fatalf("%s: the hosts received\n%s\nwant\n%s", what, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	name := opts.SandboxName
	keyPH, botPH := proxy.Placeholder(name, "API_KEY"), proxy.Placeholder(name, "BOT_TOKEN")

	// The sandbox holds placeholders and no value.
	if out := run(`printf '%s|%s|' "$API_KEY" "$BOT_TOKEN"; env | grep -c -e dummy-api-key -e t-dummy-bot-token || true`); out != keyPH+"|"+botPH+"|0\n" {
		t.Fatalf("the sandbox's environment: %q", out)
	}
	t.Logf("the sandbox holds API_KEY=%s and BOT_TOKEN=%s", keyPH, botPH)

	// A secret goes where its credential allows, and the placeholder everywhere else.
	run(`curl -sSf -H "X-Key: $API_KEY" --data "$API_KEY" https://api.example.com/`)
	run(`curl -sSf --cacert /opt/standin.pem -H "X-Key: $API_KEY" https://other.example.com/`)
	run(`curl -sSf -H "X-Key: $API_KEY" http://api.example.com/`)
	expect("an ordinary secret",
		"api.example.com:443 auth= key="+apiKey+" query= body="+apiKey,
		"other.example.com:443 auth= key="+keyPH+" query= body=",
		"api.example.com:80 auth= key="+keyPH+" query= body=")

	// The bot token goes only into "Authorization: Bearer" on its host's port 443.
	run(`curl -sSf -H "Authorization: Bearer $BOT_TOKEN" -H "X-Key: $BOT_TOKEN" --data "$BOT_TOKEN" "https://open.feishu.cn/open-apis/x?t=$BOT_TOKEN"`)
	run(`curl -sSf --cacert /opt/standin.pem -H "Authorization: Bearer $BOT_TOKEN" https://open.feishu.cn:8443/`)
	run(`curl -sSf -H "Authorization: Bearer $BOT_TOKEN" http://open.feishu.cn/`)
	run(`curl -sSf --cacert /opt/standin.pem -H "Authorization: Bearer $BOT_TOKEN" https://other.example.com/`)
	expect("the bot token",
		"open.feishu.cn:443 auth=Bearer "+botToken+" key="+botPH+" query=t="+botPH+" body="+botPH,
		"open.feishu.cn:8443 auth=Bearer "+botPH+" key= query= body=",
		"open.feishu.cn:80 auth=Bearer "+botPH+" key= query= body=",
		"other.example.com:443 auth=Bearer "+botPH+" key= query= body=")
	// Another identity on that host is refused before it goes anywhere.
	if out := run(`curl -s -o /dev/null -w '%{http_code}' -H "Authorization: Bearer u-a-personal-token" https://open.feishu.cn/open-apis/x`); out != "403" {
		t.Fatalf("a personal token answered %s", out)
	}
	expect("a personal token")

	// One connection per host, held open while the credential changes: rotated, then archived.
	before := ln.n.Load()
	var ka strings.Builder
	h, err := p.ExecStream(ctx, ref, contracts.ExecStreamSpec{Cmd: "python3", Args: []string{"-c", e2bKeepAlive, "api.example.com,X-Key,API_KEY", "open.feishu.cn,Authorization,BOT_TOKEN"}}, &ka, &ka)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	waitSeen := func(n int) []string {
		t.Helper()
		var got []string
		for deadline := time.Now().Add(time.Minute); len(got) < n && time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
			got = append(got, hosts.take()...)
		}
		if len(got) != n {
			t.Fatalf("the hosts received %v; the script says %q", got, ka.String())
		}
		return got
	}
	steps := [][]string{waitSeen(2)}
	set("dummy-api-key-2", "t-dummy-bot-token-2")
	run(`touch /tmp/step2`)
	steps = append(steps, waitSeen(2))
	set("", "")
	run(`touch /tmp/step3`)
	steps = append(steps, waitSeen(2))
	if code, err := h.Wait(ctx); code != 0 || err != nil {
		t.Fatalf("the script: exit %d, %v: %s", code, err, ka.String())
	}
	want := [][]string{
		{"api.example.com:443 auth= key=" + apiKey + " query= body=", "open.feishu.cn:443 auth=Bearer " + botToken + " key= query= body="},
		{"api.example.com:443 auth= key=dummy-api-key-2 query= body=", "open.feishu.cn:443 auth=Bearer t-dummy-bot-token-2 key= query= body="},
		{"api.example.com:443 auth= key=" + keyPH + " query= body=", "open.feishu.cn:443 auth=Bearer " + botPH + " key= query= body="},
	}
	if fmt.Sprint(steps) != fmt.Sprint(want) {
		t.Fatalf("on the open connections the hosts received\n%v\nwant\n%v", steps, want)
	}
	if n := ln.n.Load() - before; n != 2 {
		t.Fatalf("the script opened %d connections to the proxy, want 2", n)
	}
	t.Logf("on 2 connections held open: first values, then the rotated ones, then placeholders")

	// Paused, the sandbox's name no longer opens the proxy; resumed as the next
	// generation, it has a new name, and the old one stays shut.
	oldProxy := strings.TrimSpace(run(`printf %s "$HTTPS_PROXY"`))
	if err := p.Stop(ctx, ref); err != nil {
		t.Fatal(err)
	}
	set(apiKey, botToken)
	opts2 := e2bOpts(sid, 2)
	opts2.Secrets = live.secrets
	inst2, err := p.Create(ctx, opts2)
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if inst2.InstanceRef != ref {
		t.Fatalf("resume made a new sandbox %s, want %s", inst2.InstanceRef, ref)
	}
	if out := run(`curl -s -o /dev/null -w '%{http_connect}' -x "` + oldProxy + `" -H "X-Key: $API_KEY" https://api.example.com/ || true`); out != "407" {
		t.Fatalf("the previous generation's proxy address answered %s", out)
	}
	run(`curl -sSf -H "X-Key: $API_KEY" https://api.example.com/`)
	expect("after resuming", "api.example.com:443 auth= key="+apiKey+" query= body=")

	// Without the proxy, a sandbox with secrets does not start.
	bare := newRealE2B(t, E2BConfig{Scope: sid + "x", ControlPlaneURL: realE2BControlPlane(t)})
	if _, err := bare.Create(ctx, e2bOptsWith(sid+"x", live.secrets)); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("Create without the proxy: %v", err)
	}
}

func e2bOptsWith(session string, secrets []contracts.SandboxSecretSpec) contracts.SandboxCreateOptions {
	o := e2bOpts(session, 1)
	o.Secrets = secrets
	return o
}

// bySession reads each session's secrets as they are now.
type bySession struct {
	mu sync.Mutex
	m  map[string][]contracts.SandboxSecretSpec
}

func (b *bySession) SandboxSecrets(_ context.Context, sessionID string, _ int64) ([]contracts.SandboxSecretSpec, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.m[sessionID], nil
}

func (b *bySession) set(sessionID string, specs []contracts.SandboxSecretSpec) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.m[sessionID] = specs
}

// TestE2BRealFeishuCLIActsAsItsBot installs the official Feishu CLI in two real sandboxes the
// way a bot's environment does, and runs it there as two bots against a stand-in for
// open.feishu.cn, with a personal profile and a user token planted beside it. Where the
// sandboxes reach this process is set as for TestE2BRealSecretsThroughTheProxy.
func TestE2BRealFeishuCLIActsAsItsBot(t *testing.T) {
	listen, public := os.Getenv("OAC_E2B_EGRESS_LISTEN"), os.Getenv("OAC_E2B_EGRESS_ADDR")
	if listen == "" || public == "" {
		t.Skip("set OAC_E2B_EGRESS_LISTEN and OAC_E2B_EGRESS_ADDR, the proxy's address here and as the sandboxes reach it")
	}
	const personal = "u-a-personal-user-token"
	sid := fmt.Sprintf("e2bcli%d", time.Now().UnixNano())
	names := map[string]string{"t-bot-one": "Bot one", "t-bot-one-renewed": "Bot one", "t-bot-two": "Bot two"}
	hosts := newStandIns(t, "open.feishu.cn")
	hosts.answer = func(r *http.Request) string {
		if name := names[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]; name != "" {
			return fmt.Sprintf(`{"code":0,"msg":"ok","bot":{"activate_status":2,"app_name":%q,"open_id":"ou_stand_in"}}`, name)
		}
		return `{"code":99991663,"msg":"Invalid access token for authorization."}`
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(hosts.ca)
	proxy, err := egress.New(egress.Options{Seed: []byte(sid + " seed of this test only"), Dial: hosts.dial, RootCAs: roots})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: proxy}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	secrets := &bySession{m: map[string][]contracts.SandboxSecretSpec{}}
	token := func(v string) []contracts.SandboxSecretSpec {
		return []contracts.SandboxSecretSpec{{EnvVar: "LARKSUITE_CLI_TENANT_ACCESS_TOKEN", Value: v, Allow: []string{"open.feishu.cn"}, Bearer: true}}
	}
	p := newRealE2B(t, E2BConfig{Scope: sid, ControlPlaneURL: realE2BControlPlane(t), Egress: &Egress{Proxy: proxy, Addr: public, Secrets: secrets}})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	type bot struct{ session, appID, token, name, ref string }
	bots := []*bot{{sid + "a", "cli_a0000000000000a1", "t-bot-one", "Bot one", ""}, {sid + "b", "cli_a0000000000000a2", "t-bot-two", "Bot two", ""}}
	for _, b := range bots {
		secrets.set(b.session, token(b.token))
		opts := e2bOpts(b.session, 1)
		opts.Labels["oac.test"] = "oac-e2b-vault-proof"
		opts.Secrets = token(b.token)
		opts.Patches = []contracts.RootfsPatch{{Kind: contracts.PatchText, Path: "/opt/standin.pem", RawBytes: hosts.ca, Replace: true}}
		t.Cleanup(func() {
			cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
			defer ccancel()
			_ = p.RemoveVolume(cctx, opts.VolumeName)
		})
		inst, err := p.Create(ctx, opts)
		if err != nil {
			t.Fatalf("Create: %v", err)
		}
		b.ref = inst.InstanceRef
	}
	// run runs script as the bot's sessions do: with the bot's values, and a user token
	// someone planted.
	run := func(b *bot, script string, env ...string) (string, int) {
		t.Helper()
		e := map[string]string{"LARKSUITE_CLI_APP_ID": b.appID, "LARKSUITE_CLI_BRAND": "feishu", "LARKSUITE_CLI_STRICT_MODE": "bot", "LARKSUITE_CLI_USER_ACCESS_TOKEN": personal}
		for _, kv := range env {
			k, v, _ := strings.Cut(kv, "=")
			e[k] = v
		}
		var out bytes.Buffer
		h, err := p.ExecStream(ctx, b.ref, contracts.ExecStreamSpec{Cmd: "sh", Args: []string{"-c", script}, Env: e}, &out, &out)
		if err != nil {
			t.Fatal(err)
		}
		defer h.Close()
		code, err := h.Wait(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return out.String(), code
	}
	for _, b := range bots {
		start := time.Now()
		if out, code := run(b, "command -v lark-cli >/dev/null 2>&1 || npm install -g @larksuite/cli >/tmp/install.log 2>&1 || { tail -20 /tmp/install.log; exit 1; }; lark-cli --version"); code != 0 {
			t.Fatalf("installing the tool: exit %d: %s", code, out)
		} else {
			t.Logf("%s: installed in %s: %s", b.session, time.Since(start).Round(time.Second), strings.TrimSpace(out))
		}
	}
	one, two := bots[0], bots[1]
	// A request that skips the proxy goes nowhere.
	if out, code := run(one, `curl --noproxy '*' -s -m 10 -o /dev/null -H "Authorization: Bearer $LARKSUITE_CLI_USER_ACCESS_TOKEN" https://open.feishu.cn/open-apis/authen/v1/user_info`); code == 0 {
		t.Fatalf("a request around the proxy reached open.feishu.cn: %s", out)
	} else {
		t.Logf("a request around the proxy: curl exit %d", code)
	}
	// Once the proxy no longer opens the host, the sandbox meets the stand-in itself, which
	// it is told to trust as it trusts the real host.
	for _, b := range bots {
		if out, code := run(b, "cat /opt/standin.pem >> /opt/oac/ca-bundle.crt"); code != 0 {
			t.Fatalf("trust the stand-in: %s", out)
		}
	}
	// A personal profile, made the way a person would.
	if out, code := run(one, "printf personal-secret | env -u LARKSUITE_CLI_APP_ID -u LARKSUITE_CLI_TENANT_ACCESS_TOKEN -u LARKSUITE_CLI_STRICT_MODE -u LARKSUITE_CLI_BRAND -u LARKSUITE_CLI_USER_ACCESS_TOKEN lark-cli config init --app-id cli_a00000000000personal --app-secret-stdin --brand feishu"); !strings.Contains(out, "Configuration saved") {
		t.Fatalf("plant a personal profile: exit %d: %s", code, out)
	}
	asBot := func(b *bot, wantName, wantAuth string) {
		t.Helper()
		out, code := run(b, "lark-cli api GET /open-apis/bot/v3/info")
		seen := hosts.take()
		if code != 0 || !strings.Contains(out, wantName) || len(seen) != 1 || !strings.Contains(seen[0], "auth="+wantAuth+" ") {
			t.Fatalf("%s: exit %d, printed %s; the stand-in received %v", b.session, code, out, seen)
		}
	}
	asBot(one, "Bot one", "Bearer t-bot-one")
	asBot(two, "Bot two", "Bearer t-bot-two")
	t.Logf("two sandboxes reached the stand-in as two bots, each with its own token")
	for _, extra := range [][]string{nil, {"LARKSUITE_CLI_STRICT_MODE=off"}} {
		out, code := run(one, "lark-cli api GET /open-apis/authen/v1/user_info --as user", extra...)
		if code == 0 {
			t.Fatalf("a run as the user (%v) succeeded: %s", extra, out)
		}
		t.Logf("--as user %v: exit %d: %s", extra, code, strings.Join(strings.Fields(out), " "))
	}
	if seen := hosts.take(); len(seen) != 0 {
		t.Fatalf("a run as the user reached the stand-in: %v", seen)
	}
	// Renewed, then taken back: from the next run.
	secrets.set(one.session, token("t-bot-one-renewed"))
	asBot(one, "Bot one", "Bearer t-bot-one-renewed")
	secrets.set(one.session, nil)
	out, code := run(one, "lark-cli api GET /open-apis/bot/v3/info")
	seen := hosts.take()
	// Given a user token, the tool first asks who that user is. While the session has the
	// bot's token, the proxy refuses that request; once it is taken back, the host is like
	// any other, and the planted token goes out as it is.
	if all := strings.Join(seen, "\n"); code == 0 || strings.Contains(all, "t-bot-") || !strings.Contains(all, "auth=Bearer OAC_SECRET_") {
		t.Fatalf("after the token was taken back: exit %d, %s; the stand-in received %v", code, out, seen)
	}
	t.Logf("after the token was taken back the stand-in received %v", seen)
	asBot(two, "Bot two", "Bearer t-bot-two")
	t.Logf("renewed and taken back for one bot, from its next run; the other bot unchanged")
	for _, b := range bots {
		if out, _ := run(b, `grep -rl -e t-bot- -e personal-user-token /root/ /workspace/ /tmp/ /opt/oac/ 2>/dev/null | grep -v install.log; env | grep -c t-bot- || true`); strings.TrimSpace(out) != "0" {
			t.Fatalf("%s holds a token: %s", b.session, out)
		}
	}
}
