package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/egress"
)

const imageRoots = "-----BEGIN CERTIFICATE-----\nthe image's own roots\n-----END CERTIFICATE-----\n"

// secretEngine is a fakeEngine whose containers have files to read and a state to inspect.
type secretEngine struct {
	fakeEngine
	files   map[string]string // guest path -> content, or "-> target" for a link, served by GET archive
	running map[string]map[string]string
}

func (e *secretEngine) handler() http.Handler {
	base := e.fakeEngine.handler()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/archive"):
			content, ok := e.files[r.URL.Query().Get("path")]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"no such file"}`))
				return
			}
			tw := tar.NewWriter(w)
			if target, isLink := strings.CutPrefix(content, "-> "); isLink {
				_ = tw.WriteHeader(&tar.Header{Name: "f", Typeflag: tar.TypeSymlink, Linkname: target, Mode: 0o777})
			} else {
				_ = tw.WriteHeader(&tar.Header{Name: "f", Typeflag: tar.TypeReg, Size: int64(len(content)), Mode: 0o644})
				_, _ = tw.Write([]byte(content))
			}
			_ = tw.Close()
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/json"):
			name := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/containers/"), "/json")
			labels, ok := e.running[name]
			if !ok {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"message":"no such container"}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"Name": "/" + name, "State": map[string]any{"Status": "running", "Running": true}, "Config": map[string]any{"Labels": labels}})
		default:
			base.ServeHTTP(w, r)
		}
	})
}

// liveSecrets is the control plane's side: the session's secrets as they are now.
type liveSecrets struct {
	mu      sync.Mutex
	asked   []string
	secrets []contracts.SandboxSecretSpec
}

func (l *liveSecrets) SandboxSecrets(_ context.Context, sessionID string, generation int64) ([]contracts.SandboxSecretSpec, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked = append(l.asked, sessionID)
	return l.secrets, nil
}

// viaProxy makes a plain request through the proxy as the sandbox called name would and
// returns the status: 407 means the proxy does not serve that sandbox.
func viaProxy(t *testing.T, proxy *egress.Proxy, name, target string) int {
	t.Helper()
	front := httptest.NewServer(proxy)
	defer front.Close()
	pu, _ := url.Parse(front.URL)
	pu.User = url.UserPassword(name, proxy.Password(name))
	tr := &http.Transport{Proxy: http.ProxyURL(pu)}
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr}).Get(target)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func TestDockerSandboxWithSecretsHoldsPlaceholdersAndUsesTheProxy(t *testing.T) {
	const secret = "s3cret-value-that-must-stay-out"
	proxy, err := egress.New(egress.Options{Seed: []byte("an installation secret for tests"), AllowPrivate: true})
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer upstream.Close()

	for _, tc := range []struct {
		name   string
		files  map[string]string
		bundle string
		roots  string
	}{
		{"an image with roots", map[string]string{"/etc/ssl/certs/ca-certificates.crt": imageRoots}, "/etc/ssl/certs/ca-certificates.crt", imageRoots},
		// Red Hat's bundle is a link: the file it points to gets the certificate.
		{"a Red Hat image", map[string]string{
			"/etc/pki/tls/certs/ca-bundle.crt":                  "-> ../../ca-trust/extracted/pem/tls-ca-bundle.pem",
			"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem": imageRoots,
		}, "/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem", imageRoots},
		{"an image without roots", nil, "/etc/ssl/certs/ca-certificates.crt", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &secretEngine{files: tc.files}
			live := &liveSecrets{secrets: []contracts.SandboxSecretSpec{{EnvVar: "API_KEY", Value: secret, Allow: []string{"api.example.com"}, InjectHeader: true}}}
			p := newTestDocker(t, DockerConfig{Egress: &Egress{Proxy: proxy, Addr: "server:8083", NoProxy: []string{"server"}, Secrets: live}}, eng.handler())
			inst, err := p.Create(context.Background(), contracts.SandboxCreateOptions{
				SandboxName: "oac-sess_1-g1-a1", SessionID: "sess_1", Generation: 1, NetworkingJSON: unrestrictedNet, Secrets: live.secrets,
			})
			if err != nil {
				t.Fatalf("Create: %v", err)
			}
			name := inst.InstanceRef

			eng.mu.Lock()
			env := eng.created[0].Env
			contents := eng.contents
			links := eng.uploaded
			eng.mu.Unlock()
			proxyURL := "http://" + name + ":" + proxy.Password(name) + "@server:8083"
			for _, want := range []string{
				"HTTPS_PROXY=" + proxyURL, "https_proxy=" + proxyURL, "HTTP_PROXY=" + proxyURL,
				"NODE_EXTRA_CA_CERTS=/opt/oac/egress-ca.pem", "NODE_USE_ENV_PROXY=1",
				"SSL_CERT_FILE=/opt/oac/ca-bundle.crt", "REQUESTS_CA_BUNDLE=/opt/oac/ca-bundle.crt", "CURL_CA_BUNDLE=/opt/oac/ca-bundle.crt", "GIT_SSL_CAINFO=/opt/oac/ca-bundle.crt",
				"API_KEY=" + proxy.Placeholder(name, "API_KEY"),
			} {
				if !slices.Contains(env, want) {
					t.Errorf("the container's environment lacks %s:\n%s", want, strings.Join(env, "\n"))
				}
			}
			// The worker's own connection to the server does not go through the proxy.
			if i := slices.IndexFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "NO_PROXY=") }); i < 0 || !slices.Contains(strings.Split(env[i][len("NO_PROXY="):], ","), "server") {
				t.Errorf("NO_PROXY does not cover the server: %v", env)
			}

			ca := string(proxy.CACertPEM())
			if contents["opt/oac/egress-ca.pem"] != ca || contents["usr/local/share/ca-certificates/oac-egress-ca.crt"] != ca {
				t.Error("the proxy's certificate was not written into the container")
			}
			if got := contents[tc.bundle[1:]]; got != tc.roots+ca {
				t.Errorf("%s = %q, want the image's roots and the proxy's certificate", tc.bundle, got)
			}
			if h := links["opt/oac/ca-bundle.crt"]; h.Typeflag != tar.TypeSymlink || h.Linkname != tc.bundle {
				t.Errorf("/opt/oac/ca-bundle.crt = %+v, want a link to %s", h, tc.bundle)
			}
			// Neither the secret nor the CA's key is anywhere in what the container was given.
			given := strings.Join(env, "\n")
			for _, c := range contents {
				given += "\n" + c
			}
			if strings.Contains(given, secret) || strings.Contains(given, "PRIVATE KEY") {
				t.Fatal("the container was given a secret value or a private key")
			}

			if code := viaProxy(t, proxy, name, upstream.URL); code != http.StatusOK {
				t.Fatalf("the sandbox's request through the proxy answered %d", code)
			}
			if err := p.Remove(context.Background(), name); err != nil {
				t.Fatal(err)
			}
			if code := viaProxy(t, proxy, name, upstream.URL); code != http.StatusProxyAuthRequired {
				t.Fatalf("a removed sandbox's request answered %d", code)
			}
		})
	}
}

func TestDockerSandboxKeepsItsSecretsAcrossARestart(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer upstream.Close()
	labels := map[string]string{"oac.managed": "true", "oac.scope": "default", "oac.session_id": "sess_1", "oac.generation": "3"}
	eng := &secretEngine{running: map[string]map[string]string{
		"oac-sess-1-g3-a1": labels,
		"someone-elses":    {"oac.managed": "true", "oac.scope": "another-install", "oac.session_id": "sess_9", "oac.generation": "1"},
	}}
	// A new process: the same installation secret, nothing registered.
	proxy, err := egress.New(egress.Options{Seed: []byte("an installation secret for tests"), AllowPrivate: true})
	if err != nil {
		t.Fatal(err)
	}
	live := &liveSecrets{}
	newTestDocker(t, DockerConfig{Egress: &Egress{Proxy: proxy, Addr: "server:8083", Secrets: live}}, eng.handler())

	if code := viaProxy(t, proxy, "oac-sess-1-g3-a1", upstream.URL); code != http.StatusOK {
		t.Fatalf("a sandbox from before the restart answered %d", code)
	}
	for _, gone := range []string{"oac-sess-2-g1-a1", "someone-elses"} {
		if code := viaProxy(t, proxy, gone, upstream.URL); code != http.StatusProxyAuthRequired {
			t.Fatalf("%s is not a running sandbox of this deployment, yet its request answered %d", gone, code)
		}
	}
}

func TestDockerUploadsNothingForASandboxWithoutSecrets(t *testing.T) {
	proxy, _ := egress.New(egress.Options{Seed: []byte("an installation secret for tests")})
	eng := &secretEngine{}
	p := newTestDocker(t, DockerConfig{Egress: &Egress{Proxy: proxy, Addr: "server:8083"}}, eng.handler())
	if _, err := p.Create(context.Background(), contracts.SandboxCreateOptions{SandboxName: "oac-s-g1-a1", SessionID: "s", NetworkingJSON: unrestrictedNet}); err != nil {
		t.Fatal(err)
	}
	eng.mu.Lock()
	defer eng.mu.Unlock()
	if len(eng.created[0].Env) != 0 || bytes.Contains([]byte(strings.Join(mapKeys(eng.contents), " ")), []byte("egress")) {
		t.Fatalf("a sandbox without secrets was given the proxy: env=%v files=%v", eng.created[0].Env, mapKeys(eng.contents))
	}
}

func mapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// A sandbox reaches private addresses without the proxy while the proxy refuses them, and
// through it once it may connect to them, so that a secret for an internal host is put in.
func TestPrivateHostsBypassTheProxyOnlyWhileItRefusesThem(t *testing.T) {
	for _, allowPrivate := range []bool{false, true} {
		cfg, stop, err := ServeEgress(EgressConfig{Listen: "127.0.0.1:0", WorkerURL: "http://server:8082/rpc", Seed: []byte("0123456789abcdef"), AllowPrivate: allowPrivate})
		if err != nil {
			t.Fatal(err)
		}
		stop()
		if !slices.Contains(cfg.NoProxy, "server") {
			t.Errorf("allowPrivate=%v: the worker RPC host is not reached directly: %v", allowPrivate, cfg.NoProxy)
		}
		if got := slices.Contains(cfg.NoProxy, "10.0.0.0/8") && slices.Contains(cfg.NoProxy, "host.docker.internal"); got == allowPrivate {
			t.Errorf("allowPrivate=%v: NO_PROXY is %v", allowPrivate, cfg.NoProxy)
		}
	}
}

// throughProxy is a client that sends its HTTPS requests through the proxy as the sandbox
// called name, on one connection that every request reuses, trusting the proxy's CA.
func throughProxy(t *testing.T, proxy *egress.Proxy, name string) (*http.Client, *int) {
	t.Helper()
	front := httptest.NewServer(proxy)
	t.Cleanup(front.Close)
	pu, _ := url.Parse(front.URL)
	pu.User = url.UserPassword(name, proxy.Password(name))
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(proxy.CACertPEM())
	tr := &http.Transport{Proxy: http.ProxyURL(pu), TLSClientConfig: &tls.Config{RootCAs: roots}, MaxConnsPerHost: 1}
	t.Cleanup(tr.CloseIdleConnections)
	dials := new(int)
	tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		*dials++
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	return &http.Client{Transport: tr}, dials
}

// echoUpstream is a host on the internet that answers with the X-Key header it received.
func echoUpstream(t *testing.T) (*egress.Proxy, func(), *x509.CertPool) {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, r.Header.Get("X-Key"))
	}))
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	proxy, err := egress.New(egress.Options{
		Seed: []byte("an installation secret for tests"), RootCAs: roots,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, srv.Listener.Addr().String())
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return proxy, srv.Close, roots
}

// A changed or archived credential applies from the next request, also on a connection
// the sandbox opened before the change.
func TestASecretChangeAppliesToTheNextRequestOnAnOpenConnection(t *testing.T) {
	proxy, stop, _ := echoUpstream(t)
	defer stop()
	live := &liveSecrets{secrets: []contracts.SandboxSecretSpec{{EnvVar: "API_KEY", Value: "first-value", Allow: []string{"example.com"}, InjectHeader: true}}}
	eng := &secretEngine{}
	p := newTestDocker(t, DockerConfig{Egress: &Egress{Proxy: proxy, Addr: "server:8083", Secrets: live}}, eng.handler())
	inst, err := p.Create(context.Background(), contracts.SandboxCreateOptions{
		SandboxName: "oac-sess_1-g1-a1", SessionID: "sess_1", Generation: 1, NetworkingJSON: unrestrictedNet, Secrets: live.secrets,
	})
	if err != nil {
		t.Fatal(err)
	}
	placeholder := proxy.Placeholder(inst.InstanceRef, "API_KEY")
	client, dials := throughProxy(t, proxy, inst.InstanceRef)
	send := func() string {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, "https://example.com/", nil)
		req.Header.Set("X-Key", placeholder)
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		got, _ := io.ReadAll(resp.Body)
		return string(got)
	}
	set := func(s []contracts.SandboxSecretSpec) {
		live.mu.Lock()
		live.secrets = s
		live.mu.Unlock()
	}

	if got := send(); got != "first-value" {
		t.Fatalf("before the change the host received %q", got)
	}
	set([]contracts.SandboxSecretSpec{{EnvVar: "API_KEY", Value: "second-value", Allow: []string{"example.com"}, InjectHeader: true}})
	if got := send(); got != "second-value" {
		t.Fatalf("after a rotation the host received %q, want the new value", got)
	}
	set(nil)
	if got := send(); got != placeholder {
		t.Fatalf("after an archive the host received %q, want the placeholder", got)
	}
	if *dials != 1 {
		t.Fatalf("the requests used %d connections, want one", *dials)
	}
}
