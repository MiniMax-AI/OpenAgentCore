package egress

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

func TestUpstreamAddress(t *testing.T) {
	for _, addr := range []string{"proxy.example.com:3128", "127.0.0.1:8080", "[::1]:8000"} {
		if got, err := UpstreamAddress("http://" + addr + "/"); err != nil || got != addr {
			t.Errorf("%s: got %q, %v", addr, got, err)
		}
	}
	for _, value := range []string{
		"proxy:3128", "https://proxy:3128", "http://user:password@proxy:3128", "http://proxy",
		"http://proxy:0", "http://proxy:65536", "http://:3128", "http://proxy:3128/path",
		"http://proxy:3128?query", "http://proxy:3128#fragment", "http://proxy:3128\nOTHER=1",
	} {
		_, err := New(Options{Seed: []byte("an installation secret for tests"), UpstreamProxy: value})
		if err == nil || !strings.Contains(err.Error(), "OAC_EGRESS_UPSTREAM_PROXY") || strings.Contains(err.Error(), value) {
			t.Errorf("invalid setting accepted or echoed: %v", err)
		}
	}
}

func TestUpstreamConnect(t *testing.T) {
	// Only the upstream knows where to send these names. The TLS test server
	// has a certificate for example.com, not wrong.test.
	echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Error("sandbox proxy password reached the origin")
		}
		fmt.Fprint(w, r.Header.Get("X-Api-Key"))
	})
	origin := httptest.NewTLSServer(echo)
	defer origin.Close()
	plain := httptest.NewServer(echo)
	defer plain.Close()
	targets := map[string]string{
		"example.com:443": origin.Listener.Addr().String(),
		"other.test:8443": origin.Listener.Addr().String(),
		"wrong.test:443":  origin.Listener.Addr().String(),
		"plain.test:80":   plain.Listener.Addr().String(),
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addr := targets[r.Host]
		if addr == "" || r.Method != "CONNECT" || r.RequestURI != r.Host {
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.RequestURI)
			w.WriteHeader(403)
			return
		}
		for k := range r.Header {
			if k != "User-Agent" {
				t.Errorf("unexpected header on CONNECT: %s", k)
			}
		}
		dst, err := net.Dial("tcp", addr)
		if err != nil {
			t.Error(err)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			dst.Close()
			t.Error(err)
			return
		}
		defer conn.Close()
		io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
		tunnel(&bufferedConn{conn, rw.Reader}, dst)
	}))
	defer up.Close()
	roots := x509.NewCertPool()
	roots.AddCert(origin.Certificate())
	// The local answer passes the address check, but cannot reach the server.
	// Sending it instead of the original name would fail the test.
	proxy := upstreamProxy{addr: up.Listener.Addr().String(), lookup: func(context.Context, string) ([]net.IPAddr, error) {
		return []net.IPAddr{{IP: net.ParseIP("192.0.2.1")}}, nil
	}}
	p, err := New(Options{Seed: []byte("an installation secret for tests"), Dial: proxy.dial, RootCAs: roots})
	if err != nil {
		t.Fatal(err)
	}
	defer p.transport.CloseIdleConnections()
	p.Register(sandboxName, func(context.Context) ([]contracts.SandboxSecretSpec, error) {
		return []contracts.SandboxSecretSpec{{EnvVar: "API_KEY", Value: "test-value", Allow: []string{"example.com", "wrong.test"}, InjectHeader: true}}, nil
	})
	w := &world{t: t, proxy: p, front: httptest.NewServer(p)}
	defer w.front.Close()
	header := map[string]string{"X-Api-Key": w.placeholder()}
	inside := w.sandbox()
	raw := w.client(sandboxName, p.Password(sandboxName), roots, "example.com")
	for _, tc := range []struct {
		client    *http.Client
		url, want string
	}{
		{raw, "https://other.test:8443/", w.placeholder()},
		{inside, "https://example.com/", "test-value"},
		{inside, "http://plain.test/", w.placeholder()},
	} {
		if code, body := send(t, tc.client, "GET", tc.url, header, ""); code != 200 || body != tc.want {
			t.Errorf("%s: status %d, body %q", tc.url, code, body)
		}
	}
	if code, body := send(t, inside, "GET", "https://wrong.test/", header, ""); code != 502 || !strings.Contains(body, "certificate") {
		t.Errorf("a mismatched certificate answered %d %s", code, body)
	}
}

func TestLocalDNSBlocksRestrictedNamesBeforeConnect(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("a blocked name reached the upstream")
		w.WriteHeader(403)
	}))
	defer up.Close()
	for _, restricted := range []string{"127.0.0.1", "10.0.0.1", "169.254.169.254", "100.64.0.1", "::1", "fc00::1", "::ffff:192.168.0.1", ""} {
		proxy := upstreamProxy{addr: up.Listener.Addr().String(), lookup: func(context.Context, string) ([]net.IPAddr, error) {
			if restricted == "" {
				return nil, errors.New("unavailable")
			}
			return []net.IPAddr{{IP: net.ParseIP("192.0.2.1")}, {IP: net.ParseIP(restricted)}}, nil
		}}
		if conn, err := proxy.dial(t.Context(), "tcp", "mixed.example.com:443"); err == nil {
			conn.Close()
			t.Errorf("accepted DNS answer %q", restricted)
		} else if !strings.Contains(err.Error(), "not a public address") && !strings.Contains(err.Error(), "local DNS check") {
			t.Errorf("unexpected error for %q: %v", restricted, err)
		}
	}
}

func TestUpstreamRefusalDoesNotDialDirect(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("reached origin directly")
	}))
	defer origin.Close()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream detail", http.StatusProxyAuthRequired)
	}))
	defer up.Close()
	for _, private := range []bool{false, true} {
		p, err := New(Options{Seed: []byte("an installation secret for tests"), AllowPrivate: private, UpstreamProxy: up.URL})
		if err != nil {
			t.Fatal(err)
		}
		for _, dst := range []string{
			origin.Listener.Addr().String(), "10.0.0.1:80", "169.254.169.254:80", "[::1]:443",
			"[::ffff:127.0.0.1]:443", "LOCALHOST.:443", "a.localhost:80", "127.1:80", "0x7f000001:80",
		} {
			want := "not a public address"
			if private {
				want = "upstream proxy refused CONNECT (HTTP 407)"
			}
			if conn, err := p.dial(t.Context(), "tcp", dst); err == nil {
				conn.Close()
				t.Errorf("connected to %s", dst)
			} else if !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "upstream detail") {
				t.Errorf("%s: got %v, want %q", dst, err, want)
			}
		}
	}
}

func TestUpstreamHandshake(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host == "192.0.2.2:443" {
			cancel()
			<-r.Context().Done()
			return
		}
		c, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		io.WriteString(c, "HTTP/1.1 100 Continue\r\n\r\nHTTP/1.1 200 OK\r\n\r\nfirst bytes")
		io.Copy(io.Discard, c)
		io.WriteString(c, " and last")
	}))
	defer up.Close()
	p, err := New(Options{Seed: []byte("an installation secret for tests"), UpstreamProxy: up.URL})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := p.dial(t.Context(), "tcp", "192.0.2.1:443")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(conn); err != nil || string(got) != "first bytes and last" {
		t.Errorf("tunnel lost buffered bytes: %q, %v", got, err)
	}
	if _, err := p.dial(ctx, "tcp", "192.0.2.2:443"); !errors.Is(err, context.Canceled) {
		t.Errorf("stalled handshake: %v", err)
	}
}
