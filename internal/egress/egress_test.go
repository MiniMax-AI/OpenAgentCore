package egress

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

const sandboxName = "oac-sess_1-g1-a1"

// seen is what an upstream host received.
type seen struct {
	Host, Auth, Key, Body string
	Length                int64
}

// world is a proxy with one registered sandbox and two upstream hosts: example.com, which
// the sandbox's secret allows, and other.test, which it does not.
type world struct {
	t       *testing.T
	proxy   *Proxy
	front   *httptest.Server
	allowed *httptest.Server
	other   *httptest.Server

	mu      sync.Mutex
	secrets []contracts.SandboxSecretSpec
	got     []seen
}

func newWorld(t *testing.T) *world {
	w := &world{t: t}
	record := http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.mu.Lock()
		w.got = append(w.got, seen{Host: r.Host, Auth: r.Header.Get("Authorization"), Key: r.Header.Get("X-Api-Key"), Body: string(body), Length: r.ContentLength})
		w.mu.Unlock()
		// The answer repeats the request, to show that answers are not rewritten.
		fmt.Fprintf(rw, "auth=%s body=%s", r.Header.Get("Authorization"), body)
	})
	w.allowed, w.other = httptest.NewTLSServer(record), httptest.NewTLSServer(record)
	t.Cleanup(w.allowed.Close)
	t.Cleanup(w.other.Close)
	roots := x509.NewCertPool()
	roots.AddCert(w.allowed.Certificate())
	roots.AddCert(w.other.Certificate())

	var err error
	w.proxy, err = New(Options{
		Seed:    []byte("an installation secret for tests"),
		RootCAs: roots,
		Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			target := map[string]string{"example.com:443": w.allowed.Listener.Addr().String(), "other.test:443": w.other.Listener.Addr().String(), "example.com:8443": w.other.Listener.Addr().String()}[addr]
			if target == "" {
				return nil, fmt.Errorf("no such host %s", addr)
			}
			return (&net.Dialer{}).DialContext(ctx, network, target)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	w.secrets = []contracts.SandboxSecretSpec{{EnvVar: "API_KEY", Value: "real-secret-value", Allow: []string{"example.com"}, InjectHeader: true, InjectBody: true}}
	w.proxy.Register(sandboxName, func(context.Context) ([]contracts.SandboxSecretSpec, error) {
		w.mu.Lock()
		defer w.mu.Unlock()
		return append([]contracts.SandboxSecretSpec(nil), w.secrets...), nil
	})
	w.front = httptest.NewServer(w.proxy)
	t.Cleanup(w.front.Close)
	return w
}

func (w *world) placeholder() string { return w.proxy.Placeholder(sandboxName, "API_KEY") }

// client is an HTTP client inside the sandbox: it goes through the proxy with the
// sandbox's password and trusts roots.
func (w *world) client(user, pass string, roots *x509.CertPool, serverName string) *http.Client {
	pu, _ := url.Parse(w.front.URL)
	if user != "" {
		pu.User = url.UserPassword(user, pass)
	}
	tr := &http.Transport{Proxy: http.ProxyURL(pu), TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: serverName}}
	w.t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr}
}

// sandbox is a client that trusts the proxy's CA and nothing else.
func (w *world) sandbox() *http.Client {
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(w.proxy.CACertPEM())
	return w.client(sandboxName, w.proxy.Password(sandboxName), roots, "")
}

func (w *world) last() seen {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.got) == 0 {
		w.t.Fatal("the host received nothing")
	}
	return w.got[len(w.got)-1]
}

func send(t *testing.T, c *http.Client, method, target string, header map[string]string, body string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, target, strings.NewReader(body))
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

func TestAllowedHostGetsTheSecretInHeaderAndBody(t *testing.T) {
	w := newWorld(t)
	ph := w.placeholder()
	body := `{"app_secret":"` + ph + `","note":"x"}`
	code, answer := send(t, w.sandbox(), "POST", "https://example.com/token", map[string]string{"Authorization": "Bearer " + ph, "X-Api-Key": ph}, body)
	if code != 200 {
		t.Fatalf("status %d: %s", code, answer)
	}
	got := w.last()
	want := `{"app_secret":"real-secret-value","note":"x"}`
	if got.Auth != "Bearer real-secret-value" || got.Key != "real-secret-value" || got.Body != want {
		t.Fatalf("the host received %+v", got)
	}
	if got.Length != int64(len(want)) {
		t.Fatalf("Content-Length %d, the body is %d bytes", got.Length, len(want))
	}
	// What the host answers comes back as it is, so a host that repeats a request shows
	// the sandbox the value: only hosts that are trusted with a secret belong on its list.
	if !strings.Contains(answer, "real-secret-value") {
		t.Fatalf("the answer was changed: %s", answer)
	}
}

func TestBasicCredentialsAreDecodedFirst(t *testing.T) {
	w := newWorld(t)
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte("cli_app:"+w.placeholder()))
	send(t, w.sandbox(), "GET", "https://example.com/", map[string]string{"Authorization": basic}, "")
	raw, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(w.last().Auth, "Basic "))
	if string(raw) != "cli_app:real-secret-value" {
		t.Fatalf("the host received the credentials %q", raw)
	}
}

func TestHeaderOnlyAndBodyOnly(t *testing.T) {
	w := newWorld(t)
	ph := w.placeholder()
	w.secrets[0].InjectBody = false
	send(t, w.sandbox(), "POST", "https://example.com/", map[string]string{"X-Api-Key": ph}, ph)
	if got := w.last(); got.Key != "real-secret-value" || got.Body != ph {
		t.Fatalf("header only: the host received %+v", got)
	}
	w.mu.Lock()
	w.secrets[0].InjectHeader, w.secrets[0].InjectBody = false, true
	w.mu.Unlock()
	send(t, w.sandbox(), "POST", "https://example.com/", map[string]string{"X-Api-Key": ph}, ph)
	if got := w.last(); got.Key != ph || got.Body != "real-secret-value" {
		t.Fatalf("body only: the host received %+v", got)
	}
}

func TestOtherHostsAreTunnelledUntouched(t *testing.T) {
	w := newWorld(t)
	ph := w.placeholder()
	// The client trusts only the real host's certificate: the request succeeds only if the
	// proxy did not open the connection.
	roots := x509.NewCertPool()
	roots.AddCert(w.other.Certificate())
	c := w.client(sandboxName, w.proxy.Password(sandboxName), roots, "example.com")
	code, _ := send(t, c, "POST", "https://other.test/", map[string]string{"X-Api-Key": ph}, ph)
	if code != 200 {
		t.Fatalf("status %d", code)
	}
	if got := w.last(); got.Key != ph || got.Body != ph {
		t.Fatalf("a host that is not allowed received %+v", got)
	}
}

func TestSecretOfAnotherHostStaysAPlaceholder(t *testing.T) {
	w := newWorld(t)
	w.secrets = append(w.secrets, contracts.SandboxSecretSpec{EnvVar: "OTHER_KEY", Value: "other-real-value", Allow: []string{"other.test"}, InjectHeader: true, InjectBody: true})
	otherPH := w.proxy.Placeholder(sandboxName, "OTHER_KEY")
	send(t, w.sandbox(), "POST", "https://example.com/", map[string]string{"X-Api-Key": otherPH}, otherPH+" "+w.placeholder())
	if got := w.last(); got.Key != otherPH || got.Body != otherPH+" real-secret-value" {
		t.Fatalf("example.com received %+v", got)
	}
}

func TestRotationAndRevocationApplyToTheNextRequest(t *testing.T) {
	w := newWorld(t)
	c, ph := w.sandbox(), w.placeholder()
	send(t, c, "GET", "https://example.com/", map[string]string{"X-Api-Key": ph}, "")
	if w.last().Key != "real-secret-value" {
		t.Fatalf("the host received %+v", w.last())
	}
	w.mu.Lock()
	w.secrets[0].Value = "rotated-value"
	w.mu.Unlock()
	send(t, c, "GET", "https://example.com/", map[string]string{"X-Api-Key": ph}, "")
	if w.last().Key != "rotated-value" {
		t.Fatalf("after rotation the host received %+v", w.last())
	}
	w.mu.Lock()
	w.secrets = nil
	w.mu.Unlock()
	send(t, c, "GET", "https://example.com/", map[string]string{"X-Api-Key": ph}, "")
	if w.last().Key != ph {
		t.Fatalf("after revocation the host received %+v", w.last())
	}
}

func TestTheRequestGoesToTheHostItWasOpenedFor(t *testing.T) {
	w := newWorld(t)
	req, _ := http.NewRequest("GET", "https://example.com/", nil)
	req.Host = "attacker.test"
	req.Header.Set("X-Api-Key", w.placeholder())
	resp, err := w.sandbox().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if got := w.last(); got.Host != "example.com" {
		t.Fatalf("the secret was sent with Host %q", got.Host)
	}
}

func TestOnlyRegisteredSandboxesMayUseTheProxy(t *testing.T) {
	w := newWorld(t)
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(w.proxy.CACertPEM())
	refused := func(what string, c *http.Client) {
		t.Helper()
		for _, target := range []string{"https://example.com/", "https://other.test/", "http://example.com/"} {
			resp, err := c.Get(target)
			if err == nil {
				resp.Body.Close()
				if resp.StatusCode != http.StatusProxyAuthRequired {
					t.Fatalf("%s: %s answered %d", what, target, resp.StatusCode)
				}
			} else if !strings.Contains(err.Error(), "Proxy Authentication Required") {
				t.Fatalf("%s: %s: %v", what, target, err)
			}
		}
	}
	refused("no credentials", w.client("", "", roots, ""))
	refused("a wrong password", w.client(sandboxName, "guess", roots, ""))
	refused("a sandbox that was never registered", w.client("oac-sess_2-g1-a1", w.proxy.Password("oac-sess_2-g1-a1"), roots, ""))

	w.proxy.Unregister(sandboxName)
	refused("a removed sandbox", w.sandbox())
	w.mu.Lock()
	n := len(w.got)
	w.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d requests reached a host", n)
	}
}

func TestWrongCredentialsAreRateLimited(t *testing.T) {
	w := newWorld(t)
	c := w.client(sandboxName, "guess", nil, "")
	last := 0
	for i := 0; i < 25; i++ {
		resp, err := c.Get("http://example.com/")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		last = resp.StatusCode
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("the 25th wrong password was answered %d", last)
	}
}

func TestPrivateAddressesAreRefused(t *testing.T) {
	p, err := New(Options{Seed: []byte("an installation secret for tests")})
	if err != nil {
		t.Fatal(err)
	}
	p.Register(sandboxName, func(context.Context) ([]contracts.SandboxSecretSpec, error) { return nil, nil })
	front := httptest.NewServer(p)
	defer front.Close()
	inside := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) { io.WriteString(rw, "internal") }))
	defer inside.Close()

	pu, _ := url.Parse(front.URL)
	pu.User = url.UserPassword(sandboxName, p.Password(sandboxName))
	tr := &http.Transport{Proxy: http.ProxyURL(pu)}
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr}
	resp, err := c.Get(inside.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway || strings.Contains(string(body), "internal") {
		t.Fatalf("a loopback address over http answered %d %s", resp.StatusCode, body)
	}
	// And over CONNECT.
	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	auth := base64.StdEncoding.EncodeToString([]byte(sandboxName + ":" + p.Password(sandboxName)))
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: Basic %s\r\n\r\n", inside.Listener.Addr(), inside.Listener.Addr(), auth)
	line := make([]byte, 64)
	n, _ := conn.Read(line)
	if !bytes.HasPrefix(line[:n], []byte("HTTP/1.1 502")) {
		t.Fatalf("CONNECT to a loopback address answered %q", line[:n])
	}
}

func TestTheAuthorityIsStableAndItsKeyStaysHere(t *testing.T) {
	a, _ := New(Options{Seed: []byte("an installation secret for tests")})
	b, _ := New(Options{Seed: []byte("an installation secret for tests")})
	other, _ := New(Options{Seed: []byte("another installation's secret..")})
	if !a.ca.key.Equal(b.ca.key) || a.ca.key.Equal(other.ca.key) {
		t.Fatal("the CA key must follow the installation secret")
	}
	if a.Password(sandboxName) != b.Password(sandboxName) || a.Placeholder(sandboxName, "K") != b.Placeholder(sandboxName, "K") {
		t.Fatal("passwords and placeholders must survive a restart")
	}
	// A sandbox started by a must trust what b signs after a restart.
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(a.CACertPEM())
	leaf, err := b.ca.leaf("example.com")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := leaf.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "example.com"}); err != nil {
		t.Fatalf("a certificate signed after a restart is not trusted: %v", err)
	}
	if pem := string(a.CACertPEM()); strings.Contains(pem, "PRIVATE") || strings.Count(pem, "BEGIN") != 1 {
		t.Fatalf("the certificate given to sandboxes holds more than a certificate:\n%s", pem)
	}
}

// bearerWorld is a world whose secret is a bearer token: it may only stand as
// `Authorization: Bearer <token>` in HTTPS requests to example.com on port 443. The other
// test host answers on example.com:8443.
func bearerWorld(t *testing.T) *world {
	w := newWorld(t)
	w.secrets = []contracts.SandboxSecretSpec{{EnvVar: "API_KEY", Value: "real-bot-token", Allow: []string{"example.com"}, Bearer: true}}
	return w
}

func TestABearerTokenGoesOnlyIntoTheAuthorizationHeaderOnPort443(t *testing.T) {
	w := bearerWorld(t)
	c, ph := w.sandbox(), w.placeholder()
	send(t, c, "POST", "https://example.com/open?x="+ph, map[string]string{"Authorization": "Bearer " + ph, "X-Api-Key": ph}, ph)
	got := w.last()
	if got.Auth != "Bearer real-bot-token" {
		t.Fatalf("the Authorization header reached the host as %q", got.Auth)
	}
	if got.Key != ph || got.Body != ph {
		t.Fatalf("the token was put somewhere else too: %+v", got)
	}
	// Anywhere but the Authorization header the placeholder stays as it is.
	send(t, c, "POST", "https://example.com/", map[string]string{"X-Api-Key": ph}, `{"token":"`+ph+`"}`)
	if got := w.last(); got.Key != ph || got.Body != `{"token":"`+ph+`"}` || got.Auth != "" {
		t.Fatalf("without the Authorization header the host received %+v", got)
	}
	// Another host, and the same host on another port, get the placeholder.
	roots := x509.NewCertPool()
	roots.AddCert(w.other.Certificate())
	other := w.client(sandboxName, w.proxy.Password(sandboxName), roots, "example.com")
	send(t, other, "GET", "https://other.test/", map[string]string{"Authorization": "Bearer " + ph}, "")
	if got := w.last(); got.Auth != "Bearer "+ph {
		t.Fatalf("another host received %+v", got)
	}
	send(t, other, "GET", "https://example.com:8443/", map[string]string{"Authorization": "Bearer " + ph}, "")
	if got := w.last(); got.Auth != "Bearer "+ph {
		t.Fatalf("port 8443 received %+v", got)
	}
}

// On the hosts of a bearer token the sandbox has that identity and no other: a request
// with any other Authorization is refused and goes nowhere.
func TestABearerHostRefusesAnyOtherAuthorization(t *testing.T) {
	w := bearerWorld(t)
	c, ph := w.sandbox(), w.placeholder()
	for _, auth := range []string{"Bearer u-a-personal-token", "Bearer " + ph + "x", "Basic dTpw", "bearer " + ph} {
		code, _ := send(t, c, "GET", "https://example.com/", map[string]string{"Authorization": auth}, ph)
		if code != http.StatusForbidden {
			t.Errorf("Authorization %q answered %d, want 403", auth, code)
		}
	}
	w.mu.Lock()
	n := len(w.got)
	w.mu.Unlock()
	if n != 0 {
		t.Fatalf("a refused request reached the host: %+v", w.got)
	}
	// Without an Authorization header a request goes on as it is.
	if code, _ := send(t, c, "GET", "https://example.com/", nil, ""); code != 200 {
		t.Fatalf("a request without Authorization answered %d", code)
	}
}
