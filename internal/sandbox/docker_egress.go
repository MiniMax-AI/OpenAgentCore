package sandbox

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/egress"
)

// EgressConfig says where the proxy that keeps vault secrets out of Docker sandboxes
// listens and how the sandboxes reach it.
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
	Seed         []byte
	Secrets      contracts.SandboxSecretReader
	AllowPrivate bool
}

// ServeEgress starts the proxy and fills in the fields of cfg that make the provider use
// it. The returned function stops the listener.
func ServeEgress(cfg *DockerConfig, ec EgressConfig) (func(), error) {
	_, port, err := net.SplitHostPort(ec.Listen)
	if err != nil {
		return nil, fmt.Errorf("egress address %q: %w", ec.Listen, err)
	}
	worker, err := url.Parse(ec.WorkerURL)
	if err != nil || worker.Hostname() == "" {
		return nil, fmt.Errorf("the worker RPC URL %q has no host", ec.WorkerURL)
	}
	public := ec.PublicAddr
	if public == "" {
		public = net.JoinHostPort(worker.Hostname(), port)
	}
	proxy, err := egress.New(egress.Options{Seed: ec.Seed, AllowPrivate: ec.AllowPrivate})
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", ec.Listen)
	if err != nil {
		return nil, err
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
	cfg.Egress, cfg.EgressAddr, cfg.NoProxy, cfg.Secrets = proxy, public, direct, ec.Secrets
	return func() { _ = srv.Close() }, nil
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
