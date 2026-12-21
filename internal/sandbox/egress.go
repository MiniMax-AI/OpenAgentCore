package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/egress"
)

// Egress is the proxy that keeps vault secrets out of sandboxes, as the sandboxes use it.
// A sandbox with secrets holds placeholders and sends its requests through the proxy,
// which puts the real values in on the way out.
type Egress struct {
	Proxy *egress.Proxy
	// Addr is host:port at which sandboxes reach the proxy. NoProxy lists what they still
	// reach directly, the worker RPC's host among them.
	Addr    string
	NoProxy []string
	// Secrets reads a session's secrets as they are now, at every request.
	Secrets contracts.SandboxSecretReader
}

// EgressConfig says where the proxy listens and how the sandboxes reach it.
type EgressConfig struct {
	// Listen is the address to listen on. Like the worker RPC, it is for the sandboxes
	// only and must not be reachable from anywhere else.
	Listen string
	// PublicAddr is host:port as the sandboxes reach Listen. Empty means the host of
	// WorkerURL with Listen's port.
	PublicAddr string
	// WorkerURL is the worker RPC URL the sandboxes are given; its host is reached directly.
	WorkerURL string
	// Seed is an installation secret (see egress.Options).
	Seed          []byte
	Secrets       contracts.SandboxSecretReader
	AllowPrivate  bool
	UpstreamProxy string
}

// ServeEgress starts the proxy. The returned function stops the listener.
func ServeEgress(ec EgressConfig) (*Egress, func(), error) {
	_, port, err := net.SplitHostPort(ec.Listen)
	if err != nil {
		return nil, nil, fmt.Errorf("egress address %q: %w", ec.Listen, err)
	}
	worker, err := url.Parse(ec.WorkerURL)
	if err != nil || worker.Hostname() == "" {
		return nil, nil, fmt.Errorf("the worker RPC URL %q has no host", ec.WorkerURL)
	}
	public := ec.PublicAddr
	if public == "" {
		public = net.JoinHostPort(worker.Hostname(), port)
	}
	proxy, err := egress.New(egress.Options{
		Seed: ec.Seed, AllowPrivate: ec.AllowPrivate, UpstreamProxy: ec.UpstreamProxy,
	})
	if err != nil {
		return nil, nil, err
	}
	ln, err := net.Listen("tcp", ec.Listen)
	if err != nil {
		return nil, nil, err
	}
	srv := &http.Server{Handler: proxy, ReadHeaderTimeout: 30 * time.Second}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			_ = ln.Close()
		}
	}()
	// What a sandbox reaches without the proxy: the worker RPC and, while the proxy
	// connects to public addresses only, the private ones.
	direct := []string{worker.Hostname()}
	if !ec.AllowPrivate {
		direct = append(direct, "host.docker.internal", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16")
	}
	return &Egress{Proxy: proxy, Addr: public, NoProxy: direct, Secrets: ec.Secrets}, func() { _ = srv.Close() }, nil
}

// env is the environment of a sandbox called name with secrets: a placeholder for each
// secret, the proxy for outbound requests, and the files that make its tools trust the proxy.
func (e *Egress) env(name string, secrets []contracts.SandboxSecretSpec) []string {
	proxyURL := (&url.URL{Scheme: "http", User: url.UserPassword(name, e.Proxy.Password(name)), Host: e.Addr}).String()
	noProxy := strings.Join(append([]string{"localhost", "127.0.0.1", "::1"}, e.NoProxy...), ",")
	env := []string{
		"HTTP_PROXY=" + proxyURL, "HTTPS_PROXY=" + proxyURL, "http_proxy=" + proxyURL, "https_proxy=" + proxyURL,
		"NO_PROXY=" + noProxy, "no_proxy=" + noProxy,
		// Node reads the proxy variables only when told to, and adds to its own roots.
		"NODE_USE_ENV_PROXY=1", "NODE_EXTRA_CA_CERTS=" + dockerCAPath,
		"SSL_CERT_FILE=" + dockerCABundle, "REQUESTS_CA_BUNDLE=" + dockerCABundle, "CURL_CA_BUNDLE=" + dockerCABundle, "GIT_SSL_CAINFO=" + dockerCABundle,
	}
	for _, sec := range secrets {
		if envVar := strings.TrimSpace(sec.EnvVar); envVar != "" {
			env = append(env, envVar+"="+e.Proxy.Placeholder(name, envVar))
		}
	}
	return env
}

// register lets the sandbox called name use the proxy for the secrets of its session's
// work item of generation, read at every request.
func (e *Egress) register(name, sessionID string, generation int64) {
	e.Proxy.Register(name, secretsNow(e.Secrets, sessionID, generation))
}

// secretsNow reads a session's secrets at every request, so that a changed or archived
// credential applies from the next request, on connections already open too.
func secretsNow(reader contracts.SandboxSecretReader, sessionID string, generation int64) egress.Source {
	return func(ctx context.Context) ([]contracts.SandboxSecretSpec, error) {
		if reader == nil {
			return nil, errors.New("this dispatcher cannot read the session's secrets")
		}
		return reader.SandboxSecrets(ctx, sessionID, generation)
	}
}
