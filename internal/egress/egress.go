// Package egress is the proxy a container sandbox sends its outbound requests through, so
// that a vault secret never has to be inside the sandbox. The sandbox holds a placeholder;
// the proxy puts the real value into HTTPS requests to the hosts the credential allows and
// passes everything else through untouched.
package egress

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// Source returns the secrets of one sandbox's session as they are now. The proxy asks for
// every connection and every intercepted request, so a rotated or revoked secret applies
// to the next request.
type Source func(ctx context.Context) ([]contracts.SandboxSecretSpec, error)

// maxBody is the largest request body searched for placeholders. A larger body is sent
// as it is.
const maxBody = 8 << 20

// Options configures a Proxy.
type Options struct {
	// Seed is an installation secret. The certificate authority, the sandboxes' proxy
	// passwords and their placeholders are derived from it, so they survive a restart.
	Seed []byte
	// AllowPrivate lets sandboxes reach loopback and private addresses through the proxy,
	// for a secret whose host is inside the installation's own network. The proxy usually
	// runs where the control plane's own services are reachable, so it is off unless the
	// operator asks for it.
	AllowPrivate bool
	// UpstreamProxy is an optional trusted HTTP proxy. It resolves the destination
	// and must enforce the address policy on the actual connection.
	UpstreamProxy string
	// Lookup is asked for a sandbox that has the right password but was never registered
	// here, which is one that outlived a restart of this process. It returns false for a
	// sandbox that no longer exists.
	Lookup func(ctx context.Context, name string) (Source, bool)
	// Dial and RootCAs replace how the proxy reaches and verifies upstream hosts, for tests.
	Dial    func(ctx context.Context, network, addr string) (net.Conn, error)
	RootCAs *x509.CertPool
}

// Proxy is an HTTP proxy that only registered sandboxes may use.
type Proxy struct {
	ca        *authority
	key       []byte
	dial      func(ctx context.Context, network, addr string) (net.Conn, error)
	lookup    func(ctx context.Context, name string) (Source, bool)
	transport *http.Transport
	plain     *httputil.ReverseProxy

	mu        sync.RWMutex
	sandboxes map[string]Source
	wrong     map[string]*wrongCount
}

type wrongCount struct {
	n     int
	until time.Time
}

// New builds a proxy. It listens nowhere: serve it with an http.Server.
func New(opts Options) (*Proxy, error) {
	if len(opts.Seed) < 16 {
		return nil, errors.New("the egress proxy needs an installation secret of at least 16 bytes")
	}
	ca, err := newAuthority(opts.Seed)
	if err != nil {
		return nil, err
	}
	dial := opts.Dial
	if opts.UpstreamProxy != "" {
		addr, err := UpstreamAddress(opts.UpstreamProxy)
		if err != nil {
			return nil, err
		}
		dial = upstreamProxy{addr: addr, allowPrivate: opts.AllowPrivate, lookup: net.DefaultResolver.LookupIPAddr}.dial
	} else if dial == nil {
		d := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
		if !opts.AllowPrivate {
			// Checked on the address actually connected to, so a name cannot resolve to a
			// public address for the check and a private one for the connection.
			d.Control = func(_, address string, _ syscall.RawConn) error {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					return err
				}
				if ip := net.ParseIP(host); ip == nil || !contracts.IsSSRFHostIPAllowed(ip, false, nil) {
					return fmt.Errorf("%s is not a public address", host)
				}
				return nil
			}
		}
		dial = d.DialContext
	}
	p := &Proxy{
		ca:        ca,
		key:       derive(opts.Seed, "oac sandbox egress key"),
		dial:      dial,
		lookup:    opts.Lookup,
		sandboxes: map[string]Source{},
		wrong:     map[string]*wrongCount{},
	}
	p.transport = &http.Transport{
		DialContext:           dial,
		TLSClientConfig:       &tls.Config{RootCAs: opts.RootCAs, MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:     true,
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	p.plain = &httputil.ReverseProxy{
		Rewrite:       func(pr *httputil.ProxyRequest) { pr.Out.Header.Del("Proxy-Authorization") },
		Transport:     p.transport,
		FlushInterval: -1,
		ErrorHandler:  upstreamError,
	}
	return p, nil
}

func derive(seed []byte, label string) []byte {
	m := hmac.New(sha256.New, seed)
	m.Write([]byte(label))
	return m.Sum(nil)
}

func (p *Proxy) mac(parts ...string) string {
	m := hmac.New(sha256.New, p.key)
	m.Write([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(m.Sum(nil))
}

// CACertPEM is the certificate a sandbox must trust for intercepted hosts. The key never
// leaves this process.
func (p *Proxy) CACertPEM() []byte { return p.ca.pem }

// Password is the proxy password of the sandbox called name.
func (p *Proxy) Password(name string) string { return p.mac("password", name)[:40] }

// Placeholder is what the sandbox called name holds in place of the secret envVar. It has
// only letters, digits and underscores, so URL and JSON encoding leave it as it is.
func (p *Proxy) Placeholder(name, envVar string) string {
	return "OAC_SECRET_" + p.mac("placeholder", name, envVar)[:24]
}

// SetLookup sets Options.Lookup after the proxy was built.
func (p *Proxy) SetLookup(lookup func(ctx context.Context, name string) (Source, bool)) {
	p.lookup = lookup
}

// Register lets the sandbox called name use the proxy with the secrets src returns.
func (p *Proxy) Register(name string, src Source) {
	p.mu.Lock()
	p.sandboxes[name] = src
	p.mu.Unlock()
}

// Unregister ends the sandbox's use of the proxy.
func (p *Proxy) Unregister(name string) {
	p.mu.Lock()
	delete(p.sandboxes, name)
	p.mu.Unlock()
}

// authenticate finds the sandbox a request comes from. Wrong credentials from one address
// are answered only so many times a minute.
func (p *Proxy) authenticate(w http.ResponseWriter, r *http.Request) (string, Source, bool) {
	from, _, _ := net.SplitHostPort(r.RemoteAddr)
	now := time.Now()
	p.mu.Lock()
	wc := p.wrong[from]
	if wc != nil && now.After(wc.until) {
		delete(p.wrong, from)
		wc = nil
	}
	blocked := wc != nil && wc.n >= 20
	p.mu.Unlock()
	if blocked {
		http.Error(w, "too many wrong proxy credentials; wait a minute", http.StatusTooManyRequests)
		return "", nil, false
	}

	header := r.Header.Get("Proxy-Authorization")
	name, pass, given := "", "", false
	if scheme, rest, ok := strings.Cut(header, " "); ok && strings.EqualFold(scheme, "Basic") {
		if raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(rest)); err == nil {
			name, pass, given = cutPair(string(raw))
		}
	}
	p.mu.RLock()
	src := p.sandboxes[name]
	p.mu.RUnlock()
	if given && subtle.ConstantTimeCompare([]byte(pass), []byte(p.Password(name))) == 1 {
		if src == nil && p.lookup != nil {
			if found, ok := p.lookup(r.Context(), name); ok {
				p.Register(name, found)
				src = found
			}
		}
		if src != nil {
			return name, src, true
		}
	}
	if header != "" {
		p.mu.Lock()
		if len(p.wrong) > 4096 {
			p.wrong = map[string]*wrongCount{}
		}
		if wc = p.wrong[from]; wc == nil {
			wc = &wrongCount{until: now.Add(time.Minute)}
			p.wrong[from] = wc
		}
		wc.n++
		p.mu.Unlock()
	}
	w.Header().Set("Proxy-Authenticate", `Basic realm="sandbox"`)
	http.Error(w, "this proxy serves running sandboxes only", http.StatusProxyAuthRequired)
	return "", nil, false
}

func cutPair(s string) (string, string, bool) {
	name, pass, ok := strings.Cut(s, ":")
	return name, pass, ok
}

func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	name, src, ok := p.authenticate(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodConnect {
		p.connect(w, r, name, src)
		return
	}
	// Plain HTTP is forwarded as it is: a secret is never put into an unencrypted request.
	if !r.URL.IsAbs() || r.URL.Scheme != "http" || r.URL.Host == "" {
		http.Error(w, "this is a proxy: send an absolute http:// URL or CONNECT", http.StatusBadRequest)
		return
	}
	p.plain.ServeHTTP(w, r)
}

func upstreamError(w http.ResponseWriter, _ *http.Request, err error) {
	http.Error(w, "the sandbox proxy could not reach the host: "+err.Error(), http.StatusBadGateway)
}

func (p *Proxy) connect(w http.ResponseWriter, r *http.Request, name string, src Source) {
	host, port, err := net.SplitHostPort(r.Host)
	if err != nil || host == "" {
		http.Error(w, "CONNECT needs host:port", http.StatusBadRequest)
		return
	}
	secrets, err := src(r.Context())
	if err != nil {
		http.Error(w, "the session's secrets could not be read: "+err.Error(), http.StatusBadGateway)
		return
	}
	intercept := false
	for i := range secrets {
		if applies(&secrets[i], host, port) {
			intercept = true
			break
		}
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "CONNECT is not possible on this connection", http.StatusInternalServerError)
		return
	}
	var upstream net.Conn
	if !intercept {
		if upstream, err = p.dial(r.Context(), "tcp", r.Host); err != nil {
			upstreamError(w, r, err)
			return
		}
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		if upstream != nil {
			upstream.Close()
		}
		return
	}
	defer conn.Close()
	if _, err := rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil || rw.Flush() != nil {
		if upstream != nil {
			upstream.Close()
		}
		return
	}
	client := &bufferedConn{Conn: conn, r: rw.Reader}
	if intercept {
		// Only a TLS connection is opened; anything else on an allowed host is passed on.
		first, err := client.r.Peek(1)
		if err != nil {
			return
		}
		if first[0] == 0x16 {
			p.serveIntercepted(client, name, host, port, src)
			return
		}
		if upstream, err = p.dial(context.Background(), "tcp", r.Host); err != nil {
			return
		}
	}
	tunnel(client, upstream)
}

// bufferedConn reads through the buffer that may already hold the connection's first bytes.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(b []byte) (int, error) { return c.r.Read(b) }

// Preserve the TCP half-close when a proxy buffered the first tunnel bytes.
func (c *bufferedConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// tunnel copies bytes both ways until one side is done, then gives the other a moment.
func tunnel(client *bufferedConn, upstream net.Conn) {
	defer upstream.Close()
	done := make(chan struct{}, 2)
	pipe := func(dst net.Conn, src io.Reader) {
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		done <- struct{}{}
	}
	go pipe(upstream, client)
	go pipe(client.Conn, upstream)
	<-done
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	}
}

// serveIntercepted answers the sandbox's TLS connection with a certificate for host and
// forwards each request on it to the real host, with the allowed secrets put in.
func (p *Proxy) serveIntercepted(client *bufferedConn, name, host, port string, src Source) {
	authority := host
	if port != "443" {
		authority = net.JoinHostPort(host, port)
	}
	tlsConn := tls.Server(client, &tls.Config{
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return p.ca.leaf(host) },
		NextProtos:     []string{"http/1.1"},
		MinVersion:     tls.VersionTLS12,
	})
	forward := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = "https", authority
			// The request goes to the host the connection was opened for, whatever its Host
			// header says: a secret must not reach another site behind the same address.
			pr.Out.Host = authority
		},
		Transport:     p.transport,
		FlushInterval: -1,
		ErrorHandler:  upstreamError,
	}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secrets, err := src(r.Context())
		if err != nil {
			http.Error(w, "the session's secrets could not be read: "+err.Error(), http.StatusBadGateway)
			return
		}
		if refused := substituteBearer(r, host, port, secrets, func(envVar string) string { return p.Placeholder(name, envVar) }); refused != "" {
			http.Error(w, "this host takes no Authorization from this sandbox but its "+refused, http.StatusForbidden)
			return
		}
		if err := substitute(r, host, port, secrets, func(envVar string) string { return p.Placeholder(name, envVar) }); err != nil {
			http.Error(w, "the request body could not be read: "+err.Error(), http.StatusBadRequest)
			return
		}
		forward.ServeHTTP(w, r)
	})
	ln := &oneConn{conn: tlsConn, done: make(chan struct{})}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       2 * time.Minute,
		ErrorLog:          quietLog,
		ConnState: func(_ net.Conn, st http.ConnState) {
			if st == http.StateClosed || st == http.StateHijacked {
				ln.close()
			}
		},
	}
	_ = srv.Serve(ln)
}

// oneConn is a listener that hands out one connection and ends when it is done.
type oneConn struct {
	conn net.Conn
	once sync.Once
	end  sync.Once
	done chan struct{}
}

func (l *oneConn) Accept() (net.Conn, error) {
	var c net.Conn
	l.once.Do(func() { c = l.conn })
	if c != nil {
		return c, nil
	}
	<-l.done
	return nil, net.ErrClosed
}
func (l *oneConn) close()         { l.end.Do(func() { close(l.done) }) }
func (l *oneConn) Close() error   { l.close(); return nil }
func (l *oneConn) Addr() net.Addr { return l.conn.LocalAddr() }

// allows reports whether a credential's allowed hosts include host: a name, "*.suffix" for
// its subdomains, or "*" for every host.
func allows(allowed []string, host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, a := range allowed {
		a = strings.ToLower(strings.TrimSpace(a))
		switch {
		case a == "*", a == host:
			return true
		case strings.HasPrefix(a, "*.") && strings.HasSuffix(host, a[1:]):
			return true
		}
	}
	return false
}

// applies reports whether a secret may be put into requests to host:port. A bearer token
// is for HTTPS on the standard port only.
func applies(s *contracts.SandboxSecretSpec, host, port string) bool {
	return s.Value != "" && s.EnvVar != "" && allows(s.Allow, host) && (!s.Bearer || port == "443")
}

// substituteBearer puts a bearer token into the Authorization header that names its
// placeholder. On a bearer token's host any other Authorization is refused: the name of
// the token is returned, and r must not be sent.
func substituteBearer(r *http.Request, host, port string, secrets []contracts.SandboxSecretSpec, placeholder func(envVar string) string) string {
	auth, given := r.Header["Authorization"]
	refused := ""
	for i := range secrets {
		s := &secrets[i]
		if !s.Bearer || !applies(s, host, port) {
			continue
		}
		if !given {
			return ""
		}
		if len(auth) == 1 && auth[0] == "Bearer "+placeholder(s.EnvVar) {
			r.Header.Set("Authorization", "Bearer "+s.Value)
			return ""
		}
		refused = s.EnvVar
	}
	return refused
}

// substitute replaces placeholders in r with the secrets that apply to host:port, in the
// headers and the body as each credential says. A placeholder of a secret that does not
// apply stays as it is.
func substitute(r *http.Request, host, port string, secrets []contracts.SandboxSecretSpec, placeholder func(envVar string) string) error {
	var inHeader, inBody []string // placeholder, value, ...
	for i := range secrets {
		s := &secrets[i]
		if s.Bearer || !applies(s, host, port) {
			continue
		}
		if s.InjectHeader {
			inHeader = append(inHeader, placeholder(s.EnvVar), s.Value)
		}
		if s.InjectBody {
			inBody = append(inBody, placeholder(s.EnvVar), s.Value)
		}
	}
	if len(inHeader) > 0 {
		rep := strings.NewReplacer(inHeader...)
		for key, values := range r.Header {
			for i, v := range values {
				values[i] = rep.Replace(v)
				// Basic credentials carry the placeholder encoded, so they are decoded first.
				if scheme, rest, ok := strings.Cut(v, " "); ok && key == "Authorization" && strings.EqualFold(scheme, "Basic") {
					if raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(rest)); err == nil {
						if out := rep.Replace(string(raw)); out != string(raw) {
							values[i] = scheme + " " + base64.StdEncoding.EncodeToString([]byte(out))
						}
					}
				}
			}
		}
	}
	if len(inBody) == 0 || r.Body == nil || r.Body == http.NoBody {
		return nil
	}
	body := r.Body
	buf, err := io.ReadAll(io.LimitReader(body, maxBody+1))
	if err != nil {
		return err
	}
	if len(buf) > maxBody {
		r.Body = struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(buf), body), body}
		return nil
	}
	_ = body.Close()
	out := []byte(strings.NewReplacer(inBody...).Replace(string(buf)))
	r.Body = io.NopCloser(bytes.NewReader(out))
	r.ContentLength = int64(len(out))
	r.TransferEncoding = nil
	r.Header.Del("Content-Length")
	return nil
}
