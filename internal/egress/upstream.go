package egress

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// UpstreamAddress validates the setting both before oac writes it and at proxy
// startup. Never echo a rejected URL, which could contain a password.
func UpstreamAddress(raw string) (string, error) {
	addr, ok := strings.CutPrefix(strings.TrimSuffix(raw, "/"), "http://")
	if !ok || connectHost(addr) == "" {
		return "", errors.New("OAC_EGRESS_UPSTREAM_PROXY must be http://host:port without credentials, path or query")
	}
	return addr, nil
}

var dnsName = regexp.MustCompile(`^[a-zA-Z0-9_-]+(\.[a-zA-Z0-9_-]+)*\.?$`)

// A proxy may interpret a shortened, integer, octal or hex host as IPv4.
var numericHost = regexp.MustCompile(`^(0x[0-9a-f]+|[0-9]+)(\.(0x[0-9a-f]+|[0-9]+)){0,3}$`)

// Only an unambiguous host:port may appear on the CONNECT request line.
func connectHost(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	n, perr := strconv.ParseUint(port, 10, 16)
	if err != nil || perr != nil || n == 0 || net.JoinHostPort(host, port) != addr {
		return ""
	}
	if net.ParseIP(host) == nil && !dnsName.MatchString(host) {
		return ""
	}
	return host
}

type upstreamProxy struct {
	addr         string
	allowPrivate bool
	lookup       func(context.Context, string) ([]net.IPAddr, error)
}

// Check all local answers before disclosing a name to the upstream. Never
// substitute one for the name: the upstream resolves it on its own network
// and must independently check the address it connects to.
func (p upstreamProxy) checkTarget(ctx context.Context, target string) error {
	host := connectHost(target)
	if host == "" {
		return errors.New("invalid upstream CONNECT target")
	}
	if p.allowPrivate {
		return nil
	}
	name := strings.ToLower(strings.TrimSuffix(host, "."))
	blocked := errors.New("upstream CONNECT target is not a public address")
	if ip := net.ParseIP(name); ip != nil {
		if !contracts.IsSSRFHostIPAllowed(ip, false, nil) {
			return blocked
		}
		return nil
	}
	if name == "localhost" || strings.HasSuffix(name, ".localhost") || numericHost.MatchString(name) {
		return blocked
	}
	addrs, err := p.lookup(ctx, host)
	if err != nil || len(addrs) == 0 {
		return errors.New("upstream CONNECT target failed the local DNS check")
	}
	for _, a := range addrs {
		if !contracts.IsSSRFHostIPAllowed(a.IP, false, nil) {
			return blocked
		}
	}
	return nil
}

// dial is shared by raw tunnels and the transport that verifies TLS before
// sending any secrets. Only the configured proxy is dialed locally.
func (p upstreamProxy) dial(ctx context.Context, _, target string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := p.checkTarget(ctx, target); err != nil {
		return nil, err
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", p.addr)
	if err != nil {
		return nil, errors.New("cannot connect to the upstream proxy")
	}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	// Build a fresh request. No sandbox headers (especially Proxy-Authorization)
	// or vault values belong on the hop to the upstream proxy.
	req := &http.Request{Method: http.MethodConnect, URL: &url.URL{Host: target}}
	if err := req.Write(conn); err != nil {
		conn.Close()
		return nil, errors.New("could not send CONNECT to the upstream proxy")
	}
	headers := &io.LimitedReader{R: conn, N: 64 << 10}
	br := bufio.NewReader(headers)
	for {
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			conn.Close()
			if ctx.Err() != nil {
				return nil, fmt.Errorf("upstream proxy CONNECT: %w", ctx.Err())
			}
			return nil, errors.New("invalid or incomplete upstream proxy CONNECT response")
		}
		if resp.StatusCode >= 100 && resp.StatusCode < 200 && resp.StatusCode != 101 {
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			conn.Close()
			return nil, fmt.Errorf("upstream proxy refused CONNECT (HTTP %d)", resp.StatusCode)
		}
		// A successful CONNECT switches to tunnel bytes immediately after
		// the headers. Preserve any that arrived with them.
		if br.Buffered() != 0 {
			headers.N = math.MaxInt64
			return &bufferedConn{Conn: conn, r: br}, nil
		}
		return conn, nil
	}
}
