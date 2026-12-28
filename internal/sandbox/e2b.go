package sandbox

import (
	"archive/tar"
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

const (
	defaultE2BDomain  = "e2b.app"
	defaultE2BTimeout = 10 * time.Minute
	e2bEnvdPort       = "49983"
	e2bAllTraffic     = "0.0.0.0/0"
	e2bPatchTar       = "/tmp/oac-patches.tar"
	// e2bExecTag marks the processes this provider starts, so a later Create can
	// tell them from whatever the template itself runs.
	e2bExecTag    = "oac-exec"
	e2bStdinChunk = 1 << 20
	e2bSigKill    = "SIGNAL_SIGKILL"
	// e2bPingSeconds is how often the daemon is asked to send an empty event on an
	// exec stream, so an exec that prints nothing is not taken for a dead connection
	// by anything on the way.
	e2bPingSeconds = 50
)

// e2bStreamIdle is how long an exec stream may stay silent, pings included, before
// the connection counts as lost. Without it a connection that died unnoticed would
// leave Wait blocked for good.
var e2bStreamIdle = 5 * time.Minute

// E2BConfig configures E2BProvider (one E2B sandbox per session volume).
type E2BConfig struct {
	APIKey string
	// AccessToken is sent as a bearer token beside the key, as E2B's own tools do, for a
	// service that asks for one.
	AccessToken string
	// Template is the E2B template ID or name a sandbox starts from when
	// SandboxCreateOptions.ImageRef names none: on E2B the template is the image. It needs
	// sh, tar and the Node.js the worker runs on. Empty means one of the deployment's own,
	// made of Image.
	// MemoryMiB and CPUs are asked of E2B for a new sandbox, which gives them only within
	// what the template allows: a template of a fixed size takes only its own.
	Template string
	// Image is a public container image. The service makes the deployment's own template of
	// it once, before the first sandbox starts.
	Image  string
	Domain string // E2B deployment; empty means e2b.app
	APIURL string // empty means https://api.<Domain>
	// SandboxURL replaces https://49983-<sandbox>.<domain> as the address of the daemon
	// inside a sandbox, for deployments that route by header and for tests.
	SandboxURL string
	// Scope names the deployment these sandboxes belong to. The E2B account may be
	// shared, and RemoveVolume kills what it finds, so two deployments on one account
	// must not see each other's.
	Scope string
	// Timeout is how long a sandbox runs with no exec in progress before E2B pauses it.
	// A running exec keeps renewing it. Empty means 10 minutes.
	Timeout time.Duration
	// PausedRetention makes E2B delete a sandbox that has stayed paused this long, files
	// included. Zero keeps it until RemoveVolume.
	PausedRetention time.Duration
	// ArchiveDir, when set, is durable storage shared by all dispatchers of this
	// home. It must remain available for restore even if new archives are disabled.
	ArchiveDir string
	// ControlPlaneURL is the worker RPC URL as this process reaches it. The sandbox needs no
	// route to it: a worker started with E2BWorkerURL has its calls carried there over the
	// provider's own connection to the sandbox. Empty runs no relay, for callers that
	// start no worker.
	ControlPlaneURL string
	// Egress keeps vault secrets out of the sandboxes: one with secrets holds placeholders
	// and sends its requests through this server's proxy. Without it, a sandbox with
	// secrets is refused.
	Egress     *Egress
	HTTPClient *http.Client
}

// E2BProvider implements contracts.SandboxProvider on E2B's HTTP APIs. A session's
// files live in the sandbox itself, so the sandbox is never removed while the session
// exists: Stop pauses it and the next Create for the same volume resumes it.
type E2BProvider struct {
	cfg  E2BConfig
	home string
	http *http.Client
	// keepAlive is how often a running exec renews the sandbox timeout.
	keepAlive time.Duration
	// A busy startup probe also governs the dispatcher's first reconciliation.
	startupBackoff *e2bError
	// own is the ID of the template made of cfg.Image, once it is ready. Who holds ownTurn
	// makes it.
	own     atomic.Value
	ownTurn chan struct{}
	// envd remembers the daemon credentials Create got, by sandbox ID.
	envd sync.Map
	// relays holds the exec that carries worker calls, by sandbox ID.
	relays sync.Map
	// proxied holds, by sandbox ID, the e2bProxied of a sandbox whose generation has secrets.
	proxied sync.Map
}

// e2bProxied is a sandbox's use of the egress proxy: the name it is known by there, which
// names its session's generation, and what every command it runs is given.
type e2bProxied struct {
	name string
	env  map[string]string
}

var (
	_ contracts.SandboxProvider = (*E2BProvider)(nil)
	_ CapabilityProvider        = (*E2BProvider)(nil)
	_ ProviderNamer             = (*E2BProvider)(nil)
	_ SandboxLister             = (*E2BProvider)(nil)
)

func NewE2BProvider(cfg E2BConfig) (*E2BProvider, error) {
	if cfg.APIKey == "" {
		return nil, errors.New("the e2b provider needs an API key (E2B_API_KEY)")
	}
	if cfg.Domain == "" {
		cfg.Domain = defaultE2BDomain
	}
	// A service named by its API URL is told apart by it; E2B's own keep the home they had.
	home := "e2b:" + cfg.Domain
	if cfg.APIURL == "" {
		cfg.APIURL = "https://api." + cfg.Domain
	} else {
		home = "e2b:" + strings.TrimRight(cfg.APIURL, "/")
	}
	cfg.APIURL = strings.TrimRight(cfg.APIURL, "/")
	cfg.SandboxURL = strings.TrimRight(cfg.SandboxURL, "/")
	if cfg.Scope == "" {
		cfg.Scope = "default"
	}
	if cfg.Timeout < time.Second {
		cfg.Timeout = defaultE2BTimeout
	}
	if cfg.ArchiveDir != "" && cfg.PausedRetention != 0 {
		return nil, errors.New("E2B automatic deletion bypasses verification of the /workspace archive")
	}
	if cfg.PausedRetention != 0 && cfg.PausedRetention < time.Hour {
		return nil, errors.New("E2B keeps a paused sandbox for at least one hour; set a longer retention or none")
	}
	p := &E2BProvider{cfg: cfg, home: home + ":" + cfg.Scope, http: cfg.HTTPClient, keepAlive: cfg.Timeout / 3, ownTurn: make(chan struct{}, 1)}
	if p.http == nil {
		p.http = &http.Client{}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := p.find(ctx, []string{"running"}, nil); err != nil {
		// A dispatcher can recover from a 429 or 503 with Retry-After while the
		// server keeps handling sessions. One-shot operations still fail here.
		var busy *e2bError
		if cfg.ControlPlaneURL == "" || !errors.As(err, &busy) || busy.retryAt.IsZero() {
			return nil, fmt.Errorf("reach E2B API: %w", err)
		}
		p.startupBackoff = busy
	}
	if cfg.ControlPlaneURL != "" && cfg.Template == "" && p.startupBackoff == nil {
		// Make the template now, so that the first session does not wait for it. If this
		// fails, that session tries again and reports why.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
			defer cancel()
			_, _ = p.defaultTemplate(ctx)
		}()
	}
	return p, nil
}

func (p *E2BProvider) Name() string { return "e2b" }

// Home is the E2B deployment and scope: every dispatcher that uses them can resume the
// same sandboxes, so a session is not tied to one dispatcher.
func (p *E2BProvider) Home(context.Context) (string, error) {
	return p.home, nil
}

// PauseResume is true because a resumed sandbox still has its processes and memory.
func (p *E2BProvider) Capabilities() Capabilities {
	return Capabilities{PersistentVolume: true, PauseResume: true, InstallAtStart: true}
}

type e2bError struct {
	Status  int
	Code    string
	Message string
	retryAt time.Time
}

func (e *e2bError) RetryAfter() time.Duration { return max(0, time.Until(e.retryAt)) }

// Resolve both forms when headers arrive. Cleanup before a retry counts toward the delay.
func e2bRetryTime(header string) time.Time {
	raw := strings.TrimSpace(header)
	if raw == "" {
		return time.Time{}
	}
	now := time.Now()
	if strings.Trim(raw, "0123456789") == "" {
		// ParseUint saturates at 32 bits. Even that is well past the start budget.
		seconds, _ := strconv.ParseUint(raw, 10, 32)
		return now.Add(time.Duration(seconds) * time.Second)
	}
	at, _ := http.ParseTime(raw)
	if !at.After(now) {
		return time.Time{}
	}
	return at
}

func (e *e2bError) Error() string {
	return fmt.Sprintf("e2b %d: %s", e.Status, e.Message)
}

func e2bStatus(err error) int {
	var ee *e2bError
	if errors.As(err, &ee) {
		return ee.Status
	}
	return 0
}

// do sends one request to the API or to a sandbox's daemon. Statuses >= 400 come back
// as *e2bError; both services answer them with a JSON object holding a message.
func (p *E2BProvider) do(req *http.Request) (*http.Response, error) {
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 400 {
		return resp, nil
	}
	defer resp.Body.Close()
	e := &e2bError{Status: resp.StatusCode}
	if e.Status == http.StatusServiceUnavailable || e.Status == http.StatusTooManyRequests {
		e.retryAt = e2bRetryTime(resp.Header.Get("Retry-After"))
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var doc struct {
		Message   string          `json:"message"`
		ErrorCode string          `json:"error_code"`
		Code      json.RawMessage `json:"code"`
	}
	e.Message = strings.TrimSpace(string(raw))
	if json.Unmarshal(raw, &doc) == nil {
		e.Message, e.Code = cmp.Or(doc.Message, e.Message), doc.ErrorCode
		if e.Code == "" {
			e.Code = strings.Trim(string(doc.Code), `"`)
		}
	}
	if e.Message == "" {
		e.Message = http.StatusText(resp.StatusCode)
	}
	return nil, e
}

// api decodes and closes the response. Callers can check its status and paging cursor.
func (p *E2BProvider) api(ctx context.Context, method, apiPath string, body, out any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.cfg.APIURL+apiPath, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-API-Key", p.cfg.APIKey)
	if p.cfg.AccessToken != "" {
		req.Header.Set("Authorization", "Bearer "+p.cfg.AccessToken)
	}
	if rd != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if out != nil {
		return resp, json.NewDecoder(resp.Body).Decode(out)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp, nil
}

// e2bSandbox is what the API returns for a started or resumed sandbox.
type e2bSandbox struct {
	ID     string `json:"sandboxID"`
	Token  string `json:"envdAccessToken"`
	Domain string `json:"domain"`
}

type e2bListed struct {
	ID       string            `json:"sandboxID"`
	State    string            `json:"state"`
	EndAt    string            `json:"endAt"`
	Metadata map[string]string `json:"metadata"`
}

type e2bNetwork struct {
	AllowOut []string `json:"allowOut,omitempty"`
	DenyOut  []string `json:"denyOut,omitempty"`
}

type e2bCreateBody struct {
	TemplateID             string            `json:"templateID"`
	Timeout                int               `json:"timeout"`
	CPUCount               int               `json:"cpuCount,omitempty"`
	MemoryMB               int               `json:"memoryMB,omitempty"`
	AutoPause              bool              `json:"autoPause"`
	PausedRetentionSeconds int64             `json:"pausedRetentionSeconds,omitempty"`
	Metadata               map[string]string `json:"metadata"`
	Network                *e2bNetwork       `json:"network,omitempty"`
}

type e2bTimeoutBody struct {
	Timeout int `json:"timeout"`
}

func (p *E2BProvider) timeoutBody() e2bTimeoutBody {
	return e2bTimeoutBody{Timeout: int(p.cfg.Timeout.Seconds())}
}

// find lists this deployment's sandboxes in the given states, narrowed by more metadata.
// Each state is asked for on its own: E2B takes several as one comma-separated value and
// other services as repeated values, and one value reads the same to both.
func (p *E2BProvider) find(ctx context.Context, states []string, match map[string]string) ([]e2bListed, error) {
	if busy := p.startupBackoff; busy != nil && busy.RetryAfter() > 0 {
		return nil, busy
	}
	// The API takes the filter as one query value that is itself a query string.
	filter := url.Values{dockerManagedLabel: {"true"}, dockerScopeLabel: {p.cfg.Scope}}
	for k, v := range match {
		filter.Set(k, v)
	}
	var all []e2bListed
	seen := map[string]bool{}
	for _, state := range states {
		q := url.Values{"metadata": {filter.Encode()}, "state": {state}, "limit": {"100"}}
		for {
			var page []e2bListed
			resp, err := p.api(ctx, http.MethodGet, "/v2/sandboxes?"+q.Encode(), nil, &page)
			if err != nil {
				return nil, err
			}
			// The account may be shared and callers kill what this returns, so the filter is
			// not left to the server alone. A sandbox that changed state between two pages
			// or two states is listed once.
			for _, sb := range page {
				if (match[dockerVolumeLabel] == "" || sb.Metadata[dockerVolumeLabel] == match[dockerVolumeLabel]) &&
					sb.Metadata[dockerManagedLabel] == "true" && sb.Metadata[dockerScopeLabel] == p.cfg.Scope && !seen[sb.ID] {
					seen[sb.ID] = true
					all = append(all, sb)
				}
			}
			next := resp.Header.Get("X-Next-Token")
			if next == "" {
				break
			}
			q.Set("nextToken", next)
		}
	}
	return all, nil
}

// e2bAnyState is every state a sandbox of this deployment can be found in.
var e2bAnyState = []string{"running", "paused"}

func (p *E2BProvider) network(opts contracts.SandboxCreateOptions) (e2bNetwork, error) {
	pol, err := ParseNetworkPolicy(opts.NetworkingJSON)
	if err != nil {
		return e2bNetwork{}, err
	}
	if pol.Type == NetworkModeUnrestricted {
		// Said in so many words: a service may keep the previous rules when given none.
		return e2bNetwork{AllowOut: []string{e2bAllTraffic}}, nil
	}
	// A host name is matched on ports 80 and 443 only, by HTTP Host and TLS SNI.
	return e2bNetwork{
		AllowOut: append([]string{}, pol.AllowedHosts...),
		DenyOut:  []string{e2bAllTraffic},
	}, nil
}

func (p *E2BProvider) Create(ctx context.Context, opts contracts.SandboxCreateOptions) (*contracts.SandboxInstance, error) {
	network, err := p.network(opts)
	if err != nil {
		return nil, err
	}
	if opts.OutboundProxyAddr != "" {
		return nil, unsupportedError("the e2b provider cannot route sandbox traffic through an outbound proxy; use the microsandbox provider")
	}
	// Secret values stay with this server's egress proxy, which puts them into the
	// sandbox's requests. A sandbox that cannot use it would have to hold the real value,
	// so it is refused instead.
	if len(opts.Secrets) > 0 {
		if p.cfg.Egress == nil {
			return nil, unsupportedError("the e2b provider keeps vault secrets out of the sandbox through this server's egress proxy, which it was not given: set OAC_EGRESS_PUBLIC_ADDR (-egress-public-addr) to the host:port at which the sandboxes reach this server's egress proxy")
		}
		if len(network.DenyOut) > 0 {
			return nil, unsupportedError("the e2b provider cannot give vault secrets to a sandbox with limited networking: its requests go through the egress proxy, which reaches any host")
		}
		// A bearer token is an identity, which the proxy keeps the sandbox to on the token's
		// hosts. So that no request goes around the proxy, the proxy is all it reaches.
		if slices.ContainsFunc(opts.Secrets, func(s contracts.SandboxSecretSpec) bool { return s.Bearer }) {
			host, _, err := net.SplitHostPort(p.cfg.Egress.Addr)
			if err != nil {
				return nil, fmt.Errorf("egress address %q: %w", p.cfg.Egress.Addr, err)
			}
			// The service matches a host name only on ports 80 and 443.
			switch ip := net.ParseIP(host); {
			case ip == nil:
				return nil, unsupportedError("a sandbox with a bearer token reaches the egress proxy alone, which the service allows by address: set OAC_EGRESS_PUBLIC_ADDR (-egress-public-addr) to an IP address and port, not " + p.cfg.Egress.Addr)
			case ip.To4() != nil:
				host += "/32"
			default:
				host += "/128"
			}
			network = e2bNetwork{AllowOut: []string{host}, DenyOut: []string{e2bAllTraffic}}
		}
		ca := p.cfg.Egress.Proxy.CACertPEM()
		opts.Patches = append(append([]contracts.RootfsPatch(nil), opts.Patches...),
			contracts.RootfsPatch{Kind: contracts.PatchText, Path: dockerCAPath, RawBytes: ca, Replace: true},
			contracts.RootfsPatch{Kind: contracts.PatchText, Path: "/usr/local/share/ca-certificates/oac-egress-ca.crt", RawBytes: ca, Replace: true})
	}

	volName := opts.VolumeName
	if volName == "" {
		volName = "vol-" + opts.SessionID
	}
	volName = sanitizeSandboxName(volName)
	archive, err := p.lockWorkspace(ctx, volName)
	if err != nil {
		return nil, err
	}
	defer archive.close()
	source, err := archive.source(opts.SessionID)
	if err != nil {
		return nil, err
	}
	existing, err := p.find(ctx, e2bAnyState, map[string]string{dockerVolumeLabel: volName})
	if err != nil {
		return nil, fmt.Errorf("look up sandbox for %s: %w", volName, err)
	}

	var sb e2bSandbox
	fresh := len(existing) == 0
	if !fresh {
		// Restore only into a new sandbox or a known retry of this restore.
		// A volume name alone cannot establish which session owns its files.
		prior := existing[0]
		if len(existing) != 1 || prior.Metadata["oac.session_id"] != opts.SessionID ||
			(source != "" && prior.ID != source && prior.Metadata["oac.restore_from"] != source) {
			return nil, fmt.Errorf("cannot identify the sandbox for volume %s", volName)
		}
		sb, err = p.connect(ctx, prior.ID)
		if err == nil && sb.ID != prior.ID {
			return nil, errors.New("sandbox changed during resume")
		}
		// The list can name a sandbox that was killed a moment ago.
		fresh = e2bStatus(err) == http.StatusNotFound
	}
	if fresh {
		// E2B fixes metadata at creation, so the generation recorded here goes stale
		// once a later generation resumes the sandbox. List leaves it out.
		meta := maps.Clone(opts.Labels)
		if meta == nil {
			meta = make(map[string]string, 5)
		}
		meta[dockerManagedLabel] = "true"
		meta[dockerScopeLabel] = p.cfg.Scope
		meta["oac.session_id"] = opts.SessionID
		meta["oac.generation"] = strconv.FormatInt(opts.Generation, 10)
		meta[dockerVolumeLabel] = volName
		if source != "" {
			meta["oac.restore_from"] = source
		}
		template := opts.ImageRef
		if template == "" {
			if template, err = p.defaultTemplate(ctx); err != nil {
				return nil, err
			}
		}
		body := e2bCreateBody{
			TemplateID: template,
			Timeout:    p.timeoutBody().Timeout,
			// Without this a sandbox that times out is killed, or thrown back to its
			// last pause, and the session's files with it.
			AutoPause:              true,
			PausedRetentionSeconds: int64(p.cfg.PausedRetention.Seconds()),
			Metadata:               meta,
			// A sandbox that is resumed keeps the size it was created with.
			CPUCount: int(opts.CPUs),
			MemoryMB: int(opts.MemoryMiB),
		}
		if len(network.DenyOut) > 0 {
			body.Network = &network
		}
		// A create cancelled mid-POST may still make a sandbox on the service. It carries
		// this volume's label, so the next Create for the session finds and resumes it, and
		// RemoveVolume kills it on delete; nothing extra is needed here.
		_, err = p.api(ctx, http.MethodPost, "/sandboxes", body, &sb)
		if e2bStatus(err) == http.StatusNotFound {
			p.own.CompareAndSwap(template, "") // deleted there: the next sandbox looks again
		}
	}
	if err != nil {
		return nil, fmt.Errorf("start sandbox for %s: %w", volName, err)
	}
	p.envd.Store(sb.ID, sb)

	p.forgetProxied(sb.ID)
	if !fresh {
		err = p.reclaim(ctx, sb, network)
	}
	restored := source != "" && source != sb.ID
	if err == nil && restored {
		err = p.restoreWorkspace(ctx, sb.ID, archive)
	}
	if err == nil {
		if !fresh {
			opts.Patches = slices.DeleteFunc(slices.Clone(opts.Patches), func(pt contracts.RootfsPatch) bool { return pt.NewOnly })
		}
		err = p.applyPatches(ctx, sb, opts, fresh && !restored)
	}
	if err == nil && len(opts.Secrets) > 0 {
		err = p.useProxy(ctx, sb, opts)
	}
	if err == nil && p.cfg.ControlPlaneURL != "" {
		err = p.startRelay(ctx, sb)
	}
	initialized := err == nil
	if initialized && archive != nil {
		if err = ctx.Err(); err == nil {
			err = archive.remove()
		}
	}
	// Cleanup may outlive one attempt, but never the claim that owns it.
	owner := ctx
	if start, ok := ctx.Value(startRetries{}).(*startRetries); ok {
		owner = start.owner
	}
	if err != nil && owner.Err() == nil {
		cctx, cancel := context.WithTimeout(owner, 15*time.Second)
		defer cancel()
		if fresh && !initialized {
			// Only discard a half-initialised sandbox. After removing the archive,
			// a directory sync error can leave the guest as the only copy.
			_ = p.kill(cctx, sb.ID)
		} else {
			_ = p.Stop(cctx, sb.ID)
		}
	}
	if cause := context.Cause(owner); cause != nil {
		p.Detach(sb.ID)
		return nil, cause
	}
	if err != nil {
		return nil, fmt.Errorf("initialise sandbox %s: %w", sb.ID, err)
	}
	startKind := contracts.SandboxStartNew
	if !fresh {
		startKind = contracts.SandboxStartResumedRunning
		if existing[0].State == "paused" {
			startKind = contracts.SandboxStartResumedPaused
		}
	}
	return &contracts.SandboxInstance{InstanceRef: sb.ID, VolumeRef: volName, State: "running", StartKind: startKind, WorkspaceRestored: restored}, nil
}

// e2bTrustScript adds the proxy's certificate, the file named by its first argument, to
// the sandbox's bundle of trusted roots, which /opt/oac/ca-bundle.crt then names. A
// program that reads its own bundle still trusts the hosts the proxy opens.
const e2bTrustScript = `set -eu
for b in /etc/ssl/certs/ca-certificates.crt /etc/pki/tls/certs/ca-bundle.crt /etc/ssl/cert.pem; do
  [ -e "$b" ] || continue
  b=$(readlink -f "$b")
  grep -qxF "$(sed -n 2p "$1")" "$b" || { printf '\n'; cat "$1"; } >> "$b"
  ln -sfn "$b" /opt/oac/ca-bundle.crt
  exit 0
done
mkdir -p /etc/ssl/certs && cp "$1" /etc/ssl/certs/ca-certificates.crt
ln -sfn /etc/ssl/certs/ca-certificates.crt /opt/oac/ca-bundle.crt
`

// useProxy makes the sandbox trust the egress proxy, and lets this generation of the
// session use it: every command it runs from here gets the placeholders and the proxy.
func (p *E2BProvider) useProxy(ctx context.Context, sb e2bSandbox, opts contracts.SandboxCreateOptions) error {
	var out bytes.Buffer
	h, err := p.exec(ctx, sb, contracts.ExecStreamSpec{Cmd: "sh", Args: []string{"-c", e2bTrustScript, "sh", dockerCAPath}, Cwd: "/"}, &out, &out)
	if err != nil {
		return fmt.Errorf("trust the egress proxy: %w", err)
	}
	defer h.Close()
	if code, err := h.Wait(ctx); err != nil || code != 0 {
		return fmt.Errorf("trust the egress proxy: exit %d, %v: %s", code, err, strings.TrimSpace(out.String()))
	}
	env := map[string]string{}
	for _, kv := range p.cfg.Egress.env(opts.SandboxName, opts.Secrets) {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	p.cfg.Egress.register(opts.SandboxName, opts.SessionID, opts.Generation)
	p.proxied.Store(sb.ID, e2bProxied{name: opts.SandboxName, env: env})
	return nil
}

// forgetProxied ends the sandbox's use of the egress proxy.
func (p *E2BProvider) forgetProxied(id string) {
	if v, ok := p.proxied.LoadAndDelete(id); ok {
		p.cfg.Egress.Proxy.Unregister(v.(e2bProxied).name)
	}
}

// connect resumes a paused sandbox, or extends the timeout of a running one.
func (p *E2BProvider) connect(ctx context.Context, id string) (e2bSandbox, error) {
	var sb e2bSandbox
	apiPath := "/sandboxes/" + id + "/connect"
	retries, _ := ctx.Value(startRetries{}).(*startRetries)
	if retries == nil || retries.diskResumeID != id {
		_, err := p.api(ctx, http.MethodPost, apiPath, p.timeoutBody(), &sb)
		var ee *e2bError
		if !errors.As(err, &ee) || ee.Code != "sandbox_snapshot_guest_agent_unresponsive" {
			return sb, err
		}
		// The cooldown can outlast this attempt. The next one must resume the
		// same sandbox from disk, even if it has to look it up again.
		if retries != nil {
			retries.diskResumeID = id
		}
		latest, ok := ctx.Deadline()
		if !ok {
			latest = time.Now().Add(time.Duration(contracts.DefaultSandboxStartMs) * time.Millisecond)
		}
		if !WaitForRetry(ctx, err, latest) {
			return sb, err
		}
	}
	// A disk boot loses the hung processes and keeps the files.
	_, err := p.api(ctx, http.MethodPost, apiPath, map[string]any{"timeout": p.timeoutBody().Timeout, "memory": false}, &sb)
	return sb, err
}

// reclaim readies a sandbox an earlier Create left behind for this one.
func (p *E2BProvider) reclaim(ctx context.Context, sb e2bSandbox, network e2bNetwork) error {
	// The environment may have changed since the sandbox was created.
	if _, err := p.api(ctx, http.MethodPut, "/sandboxes/"+sb.ID+"/network", network, nil); err != nil {
		return fmt.Errorf("set network policy: %w", err)
	}
	// A worker of an earlier generation can still be running here, or have been
	// frozen with the sandbox and now be running again.
	var list struct {
		Processes []struct {
			Pid uint32 `json:"pid"`
			Tag string `json:"tag"`
		} `json:"processes"`
	}
	if err := p.rpc(ctx, sb, "List", struct{}{}, &list); err != nil {
		return fmt.Errorf("list leftover processes: %w", err)
	}
	for _, proc := range list.Processes {
		if proc.Tag == e2bExecTag {
			_ = p.rpc(ctx, sb, "SendSignal", e2bSignalBody{Process: e2bSelector{Pid: proc.Pid}, Signal: e2bSigKill}, nil)
		}
	}
	return nil
}

func e2bShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// e2bPatchPlan turns patches into a shell script plus the regular files it extracts
// from the tar named by its first argument. Directories and symlinks are made by the
// script, because extracting them would reset the mode of directories that exist.
func e2bPatchPlan(patches []contracts.RootfsPatch, fresh bool) (string, []dockerTarEntry, error) {
	var files []dockerTarEntry
	var sh, place strings.Builder
	sh.WriteString("set -eu\ntrap 'rm -rf \"$1\" \"$1.d\"' EXIT\n")
	now := time.Now()
	for _, pt := range patches {
		guest := pt.Path
		if pt.Kind == contracts.PatchSymlink {
			guest = pt.Link
		}
		guest = path.Clean("/" + guest)
		if guest == "/" {
			return "", nil, fmt.Errorf("%s patch has no path", pt.Kind)
		}
		q := e2bShellQuote(guest)
		mode := pt.Mode
		if mode == 0 {
			mode = 0o644
		}
		// On a resumed sandbox the path exists because an earlier Create wrote it.
		if fresh && !pt.Replace && pt.Kind != contracts.PatchMkdir {
			fmt.Fprintf(&sh, "if [ -e %[1]s ] || [ -L %[1]s ]; then echo %[2]s >&2; exit 1; fi\n", q,
				e2bShellQuote(fmt.Sprintf("%s patch: %s already exists and replace is not set", pt.Kind, guest)))
		}
		e := dockerTarEntry{}
		switch pt.Kind {
		case contracts.PatchMkdir:
			if pt.Mode == 0 {
				mode = 0o755
			}
			if pt.Replace && !fresh {
				fmt.Fprintf(&sh, "rm -rf %s\n", q)
			}
			fmt.Fprintf(&sh, "[ -d %[1]s ] || mkdir -p -m %[2]o %[1]s\n", q, mode)
			continue
		case contracts.PatchSymlink:
			fmt.Fprintf(&sh, "mkdir -p %s && rm -rf %s && ln -s %s %s\n", e2bShellQuote(path.Dir(guest)), q, e2bShellQuote(pt.Target), q)
			continue
		case contracts.PatchText:
			e.data = []byte(pt.Content)
			if len(pt.RawBytes) > 0 {
				e.data = pt.RawBytes
			}
			e.hdr.Size = int64(len(e.data))
		case contracts.PatchCopyFile:
			st, err := os.Stat(pt.Src)
			if err != nil {
				return "", nil, fmt.Errorf("copy_file patch %s: %w", guest, err)
			}
			e.src, e.hdr.Size = pt.Src, st.Size()
		default:
			return "", nil, fmt.Errorf("the e2b provider does not support patch kind %q", pt.Kind)
		}
		e.hdr.Typeflag, e.hdr.Name, e.hdr.Mode, e.hdr.ModTime = tar.TypeReg, guest[1:], int64(mode), now
		files = append(files, e)
		fmt.Fprintf(&place, "mkdir -p %s && mv -f \"$1.d\"%s %s\n", e2bShellQuote(path.Dir(guest)), q, q)
	}
	if len(files) > 0 {
		// Unpacked beside the archive and then moved into place: a path may lead through
		// a symlink (/root is one), which tar refuses to write through.
		sh.WriteString("rm -rf \"$1.d\" && mkdir \"$1.d\" && tar -xf \"$1\" -C \"$1.d\"\n")
		sh.WriteString(place.String())
	}
	return sh.String(), files, nil
}

// applyPatches builds the same rootfs layout the docker provider uploads.
func (p *E2BProvider) applyPatches(ctx context.Context, sb e2bSandbox, opts contracts.SandboxCreateOptions, fresh bool) error {
	patches := opts.Patches
	if p.cfg.ControlPlaneURL != "" {
		patches = append([]contracts.RootfsPatch{{Kind: contracts.PatchText, Path: e2bRelayPath, Content: e2bRelayJS, Replace: true}}, patches...)
	}
	script, files, err := e2bPatchPlan(append([]contracts.RootfsPatch{
		{Kind: contracts.PatchMkdir, Path: "/mnt/session"},
		{Kind: contracts.PatchMkdir, Path: "/opt/oac"},
		{Kind: contracts.PatchSymlink, Target: "/workspace/.home", Link: "/root", Replace: true},
		{Kind: contracts.PatchSymlink, Target: "/workspace/.ma/events/" + opts.SessionID, Link: "/mnt/session/events", Replace: true},
		{Kind: contracts.PatchMkdir, Path: "/workspace/.home"},
		{Kind: contracts.PatchMkdir, Path: "/workspace/.tmp"},
		{Kind: contracts.PatchMkdir, Path: "/workspace/.ma/events/" + opts.SessionID},
		{Kind: contracts.PatchMkdir, Path: "/workspace/.ma/exec-log/" + opts.SessionID},
	}, patches...), fresh)
	if err != nil {
		return err
	}
	if len(files) > 0 {
		pr, pw := io.Pipe()
		defer pr.Close()
		go func() { pw.CloseWithError(writeDockerTar(pw, files)) }()
		q := url.Values{"path": {e2bPatchTar}, "username": {"root"}}
		resp, err := p.envdDo(ctx, sb, "/files?"+q.Encode(), "application/octet-stream", pr)
		if err != nil {
			return fmt.Errorf("upload rootfs patches: %w", err)
		}
		_ = resp.Body.Close()
	}

	var out bytes.Buffer
	h, err := p.exec(ctx, sb, contracts.ExecStreamSpec{Cmd: "sh", Args: []string{"-c", script, "sh", e2bPatchTar}, Cwd: "/"}, &out, &out)
	if err != nil {
		return fmt.Errorf("apply rootfs patches: %w", err)
	}
	defer h.Close()
	code, err := h.Wait(ctx)
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, strings.TrimSpace(out.String()))
	}
	if err != nil {
		return fmt.Errorf("apply rootfs patches: %w", err)
	}
	return nil
}

// envdDo sends one request to the daemon inside a sandbox, as root.
func (p *E2BProvider) envdDo(ctx context.Context, sb e2bSandbox, urlPath, contentType string, body io.Reader) (*http.Response, error) {
	base := p.cfg.SandboxURL
	if base == "" {
		domain := sb.Domain
		if domain == "" {
			domain = p.cfg.Domain
		}
		base = "https://" + e2bEnvdPort + "-" + sb.ID + "." + domain
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+urlPath, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Connect-Protocol-Version", "1")
	req.Header.Set("X-Access-Token", sb.Token)
	req.Header.Set("E2b-Sandbox-Id", sb.ID)
	req.Header.Set("E2b-Sandbox-Port", e2bEnvdPort)
	// The agent installs packages and owns /root, whatever user the template defaults to.
	req.SetBasicAuth("root", "")
	req.Header.Set("Keepalive-Ping-Interval", strconv.Itoa(e2bPingSeconds))
	resp, err := p.do(req)
	if st := e2bStatus(err); st == http.StatusBadGateway {
		// The proxy in front of the sandbox answers 502 when it is paused or gone.
		return nil, fmt.Errorf("%w: %v", ErrSandboxNotFound, err)
	}
	return resp, err
}

// rpc calls one unary method of the daemon's process service; out may be nil.
func (p *E2BProvider) rpc(ctx context.Context, sb e2bSandbox, method string, in, out any) error {
	raw, err := json.Marshal(in)
	if err != nil {
		return err
	}
	resp, err := p.envdDo(ctx, sb, "/process.Process/"+method, "application/json", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return nil
}

type e2bSelector struct {
	Pid uint32 `json:"pid"`
}

type e2bProcessRef struct {
	Process e2bSelector `json:"process"`
}

type e2bSignalBody struct {
	Process e2bSelector `json:"process"`
	Signal  string      `json:"signal"`
}

type e2bProcessConfig struct {
	Cmd  string            `json:"cmd"`
	Args []string          `json:"args,omitempty"`
	Envs map[string]string `json:"envs,omitempty"`
	Cwd  string            `json:"cwd,omitempty"`
}

type e2bStartBody struct {
	Process e2bProcessConfig `json:"process"`
	Stdin   bool             `json:"stdin"`
	Tag     string           `json:"tag"`
}

type e2bInputBody struct {
	Process e2bSelector `json:"process"`
	Input   struct {
		Stdin []byte `json:"stdin"`
	} `json:"input"`
}

// e2bStreamMsg is one message of the Start stream. Error is only set on the
// closing message, when the call failed.
type e2bStreamMsg struct {
	Event struct {
		Start *struct {
			Pid uint32 `json:"pid"`
		} `json:"start"`
		Data *struct {
			Stdout []byte `json:"stdout"`
			Stderr []byte `json:"stderr"`
		} `json:"data"`
		End *struct {
			ExitCode int  `json:"exitCode"`
			Exited   bool `json:"exited"`
		} `json:"end"`
	} `json:"event"`
	Error *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// e2bEnvelope frames one message of a Connect stream: a flag byte, the big-endian
// length, then the JSON.
func e2bEnvelope(flags byte, msg any) []byte {
	raw, _ := json.Marshal(msg)
	buf := make([]byte, 5, 5+len(raw))
	buf[0] = flags
	binary.BigEndian.PutUint32(buf[1:], uint32(len(raw)))
	return append(buf, raw...)
}

// readE2BStream returns the next message, or io.EOF once the stream closed cleanly.
func readE2BStream(r io.Reader) (e2bStreamMsg, error) {
	var msg e2bStreamMsg
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return msg, err
	}
	raw := make([]byte, binary.BigEndian.Uint32(hdr[1:]))
	if _, err := io.ReadFull(r, raw); err != nil {
		return msg, err
	}
	if err := json.Unmarshal(raw, &msg); err != nil {
		return msg, fmt.Errorf("decode exec event: %w", err)
	}
	// Flag 2 marks the closing message of the stream.
	if hdr[0]&2 != 0 {
		if msg.Error != nil {
			return msg, fmt.Errorf("envd %s: %s", msg.Error.Code, msg.Error.Message)
		}
		return msg, io.EOF
	}
	return msg, nil
}

type e2bExecHandle struct {
	p        *E2BProvider
	sb       e2bSandbox
	pid      uint32
	cancel   context.CancelFunc // ends the output stream
	killed   atomic.Bool
	done     chan struct{}
	exitCode int
	err      error
}

func (h *e2bExecHandle) Wait(ctx context.Context) (int, error) {
	select {
	case <-h.done:
		return h.exitCode, h.err
	case <-ctx.Done():
		return -1, ctx.Err()
	}
}

func (h *e2bExecHandle) Kill(ctx context.Context) error {
	select {
	case <-h.done:
		// Without a recorded exit the stream ended first and the process may still run.
		if h.err == nil {
			return nil
		}
	default:
	}
	h.killed.Store(true)
	err := h.p.rpc(ctx, h.sb, "SendSignal", e2bSignalBody{Process: e2bSelector{Pid: h.pid}, Signal: e2bSigKill}, nil)
	if err == nil {
		select {
		case <-h.done:
			return nil
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
		}
	}
	// Dropping the stream makes Wait return even when the signal could not be sent
	// (sandbox already paused) or the exit never arrives.
	h.cancel()
	if errors.Is(err, ErrSandboxNotFound) || e2bStatus(err) == http.StatusNotFound {
		return nil
	}
	return err
}

func (h *e2bExecHandle) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = h.Kill(ctx)
	cancel()
	h.cancel()
	return nil
}

func (h *e2bExecHandle) pump(body io.ReadCloser, br *bufio.Reader, stdout, stderr io.Writer) {
	defer close(h.done)
	defer body.Close()
	idle := time.AfterFunc(e2bStreamIdle, h.cancel)
	defer idle.Stop()
	for {
		msg, err := readE2BStream(br)
		if err != nil {
			h.exitCode, h.err = -1, fmt.Errorf("exec stream ended before the process exited: %w", err)
			return
		}
		idle.Reset(e2bStreamIdle)
		if d := msg.Event.Data; d != nil {
			if len(d.Stdout) > 0 {
				_, _ = stdout.Write(d.Stdout)
			}
			if len(d.Stderr) > 0 {
				_, _ = stderr.Write(d.Stderr)
			}
		}
		if end := msg.Event.End; end != nil {
			h.exitCode = end.ExitCode
			// The daemon reports -1 for a process a signal ended; docker reports 137.
			if !end.Exited && h.killed.Load() {
				h.exitCode = 137
			}
			return
		}
	}
}

// renew keeps the sandbox running while the exec does: E2B pauses a sandbox when its
// timeout passes, whatever is running inside.
func (h *e2bExecHandle) renew() {
	t := time.NewTicker(h.p.keepAlive)
	defer t.Stop()
	for {
		select {
		case <-h.done:
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(context.Background(), h.p.keepAlive)
			_, _ = h.p.api(ctx, http.MethodPost, "/sandboxes/"+h.sb.ID+"/timeout", h.p.timeoutBody(), nil)
			cancel()
		}
	}
}

func (p *E2BProvider) ExecStream(ctx context.Context, instanceRef string, spec contracts.ExecStreamSpec, stdout, stderr io.Writer) (contracts.ExecHandle, error) {
	var sb e2bSandbox
	if v, ok := p.envd.Load(instanceRef); ok {
		sb = v.(e2bSandbox)
	} else {
		// Another process created it; a paused sandbox is reported as gone, as docker
		// does for a stopped container.
		var info struct {
			e2bSandbox
			State string `json:"state"`
		}
		_, err := p.api(ctx, http.MethodGet, "/sandboxes/"+url.PathEscape(instanceRef), nil, &info)
		if st := e2bStatus(err); st == http.StatusNotFound || st == http.StatusBadRequest || (err == nil && info.State != "running") {
			return nil, fmt.Errorf("%w: %s", ErrSandboxNotFound, instanceRef)
		}
		if err != nil {
			return nil, err
		}
		sb = info.e2bSandbox
	}
	if spec.Cwd == "" {
		spec.Cwd = "/workspace"
	}
	// What the proxy needs wins over what the command asks for.
	if v, ok := p.proxied.Load(instanceRef); ok {
		env := maps.Clone(spec.Env)
		if env == nil {
			env = map[string]string{}
		}
		maps.Copy(env, v.(e2bProxied).env)
		spec.Env = env
	}
	return p.exec(ctx, sb, spec, stdout, stderr)
}

// exec starts a process and returns once it runs and has its stdin; ctx only bounds that.
func (p *E2BProvider) exec(ctx context.Context, sb e2bSandbox, spec contracts.ExecStreamSpec, stdout, stderr io.Writer) (*e2bExecHandle, error) {
	return p.start(ctx, sb, spec, stdout, stderr, false)
}

// start runs a process. A service is one the provider keeps talking to: its stdin stays
// open, and it does not count as work that keeps the sandbox from pausing.
func (p *E2BProvider) start(ctx context.Context, sb e2bSandbox, spec contracts.ExecStreamSpec, stdout, stderr io.Writer, service bool) (*e2bExecHandle, error) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	start := e2bStartBody{
		Process: e2bProcessConfig{Cmd: spec.Cmd, Args: spec.Args, Envs: spec.Env, Cwd: spec.Cwd},
		// Without stdin the process reads /dev/null, which is the closed stdin callers expect.
		Stdin: len(spec.StdinData) > 0 || service,
		Tag:   e2bExecTag,
	}
	// The daemon does not stop a process whose stream is dropped, and sets no time
	// limit unless the request asks for one, so the stream can outlive ctx.
	streamCtx, cancel := context.WithCancel(context.Background())
	stop := context.AfterFunc(ctx, cancel)
	resp, err := p.envdDo(streamCtx, sb, "/process.Process/Start", "application/connect+json", bytes.NewReader(e2bEnvelope(0, start)))
	var br *bufio.Reader
	var first e2bStreamMsg
	if err == nil {
		br = bufio.NewReader(resp.Body)
		first, err = readE2BStream(br)
		if err == nil && first.Event.Start == nil {
			err = errors.New("the first exec event is not a start event")
		}
	}
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		cancel()
		if resp != nil {
			_ = resp.Body.Close()
		}
		return nil, fmt.Errorf("start exec: %w", err)
	}
	h := &e2bExecHandle{p: p, sb: sb, pid: first.Event.Start.Pid, cancel: cancel, done: make(chan struct{})}
	// Reading starts before stdin is written so a chatty process cannot deadlock the write.
	go h.pump(resp.Body, br, stdout, stderr)
	if service {
		return h, nil
	}
	go h.renew()

	in := e2bInputBody{Process: e2bSelector{Pid: h.pid}}
	for data := spec.StdinData; len(data) > 0 && err == nil; {
		n := min(len(data), e2bStdinChunk)
		in.Input.Stdin, data = data[:n], data[n:]
		err = p.rpc(ctx, sb, "SendInput", in, nil)
	}
	if err == nil && start.Stdin {
		err = p.rpc(ctx, sb, "CloseStdin", e2bProcessRef{Process: in.Process}, nil)
	}
	// The daemon answers this way once the process has exited or closed its stdin.
	// That is not a failed exec: Wait reports how the process ended.
	var ee *e2bError
	if errors.As(err, &ee) && (ee.Code == "not_found" || ee.Code == "failed_precondition") {
		err = nil
	}
	if err != nil {
		_ = h.Close()
		return nil, fmt.Errorf("write exec stdin: %w", err)
	}
	return h, nil
}

// Detach drops this dispatcher's local state without stopping the new owner's sandbox.
func (p *E2BProvider) Detach(id string) {
	if h, ok := p.relays.LoadAndDelete(id); ok {
		h.(*e2bExecHandle).cancel()
	}
	p.forgetProxied(id)
	p.envd.Delete(id)
}

// Stop pauses the sandbox, which is what keeps /workspace for the next Create.
func (p *E2BProvider) Stop(ctx context.Context, instanceRef string) error {
	p.stopRelay(instanceRef)
	p.forgetProxied(instanceRef)
	_, err := p.api(ctx, http.MethodPost, "/sandboxes/"+url.PathEscape(instanceRef)+"/pause", nil, nil)
	switch e2bStatus(err) {
	// 409 is a sandbox that is already paused. 400 is a ref that is no sandbox ID.
	case http.StatusConflict, http.StatusNotFound, http.StatusBadRequest:
		return nil
	}
	return err
}

// Remove does nothing. The dispatcher removes the instance after every run and when
// reconciling, and here the instance is also the volume: killing it would delete the
// session's files. RemoveVolume is what ends the sandbox.
func (p *E2BProvider) Remove(context.Context, string) error { return nil }

func (p *E2BProvider) kill(ctx context.Context, id string) error {
	p.stopRelay(id)
	p.forgetProxied(id)
	p.envd.Delete(id)
	_, err := p.api(ctx, http.MethodDelete, "/sandboxes/"+url.PathEscape(id), nil, nil)
	if e2bStatus(err) == http.StatusNotFound {
		return nil
	}
	return err
}

// Purge kills every sandbox of this scope, paused ones and their files included, and
// reports how many there were. It deletes the templates of the scope's environments too.
func (p *E2BProvider) Purge(ctx context.Context) (int, error) {
	found, err := p.find(ctx, e2bAnyState, nil)
	if err != nil {
		return 0, err
	}
	for _, sb := range found {
		if err := p.kill(ctx, sb.ID); err != nil {
			return 0, fmt.Errorf("kill sandbox %s: %w", sb.ID, err)
		}
	}
	var templates []struct {
		TemplateID string   `json:"templateID"`
		Names      []string `json:"names"`
	}
	if _, err := p.api(ctx, http.MethodGet, "/templates", nil, &templates); err != nil {
		return 0, fmt.Errorf("list templates: %w", err)
	}
	// A name may come with the team's namespace in front.
	ours := func(name string) bool {
		return strings.HasPrefix(name[strings.LastIndexByte(name, '/')+1:], p.envTemplatePrefix())
	}
	for _, t := range templates {
		if slices.ContainsFunc(t.Names, ours) {
			if err := p.deleteTemplate(ctx, t.TemplateID); err != nil {
				return 0, fmt.Errorf("delete template %s: %w", t.TemplateID, err)
			}
		}
	}
	return len(found), nil
}

// Count is how many sandboxes this scope has, paused ones included.
func (p *E2BProvider) Count(ctx context.Context) (int, error) {
	found, err := p.find(ctx, e2bAnyState, nil)
	return len(found), err
}

func (p *E2BProvider) RemoveVolume(ctx context.Context, volumeRef string) error {
	sessionID := strings.TrimPrefix(volumeRef, "vol-")
	volumeRef = sanitizeSandboxName(volumeRef)
	archive, err := p.lockWorkspace(ctx, volumeRef)
	if err != nil {
		return err
	}
	defer archive.close()
	if _, err := archive.source(sessionID); err != nil {
		return err
	}
	found, err := p.find(ctx, e2bAnyState, map[string]string{dockerVolumeLabel: volumeRef})
	if err != nil {
		return err
	}
	for _, sb := range found {
		if archive != nil && sb.Metadata["oac.session_id"] != sessionID {
			return fmt.Errorf("cannot identify the sandbox for volume %s", volumeRef)
		}
	}
	for _, sb := range found {
		if err := p.kill(ctx, sb.ID); err != nil {
			return fmt.Errorf("kill sandbox %s: %w", sb.ID, err)
		}
	}
	if archive != nil {
		return archive.remove()
	}
	return nil
}

// e2bState maps E2B sandbox states onto the vocabulary the other providers report.
func e2bState(s string) string {
	if s == "paused" {
		return "stopped"
	}
	return s
}

func (p *E2BProvider) Inspect(ctx context.Context, instanceRef string) (*contracts.SandboxInstance, error) {
	var info e2bListed
	_, err := p.api(ctx, http.MethodGet, "/sandboxes/"+url.PathEscape(instanceRef), nil, &info)
	if st := e2bStatus(err); st == http.StatusNotFound || st == http.StatusBadRequest {
		return nil, ErrSandboxNotFound
	}
	if err != nil {
		return nil, err
	}
	return &contracts.SandboxInstance{InstanceRef: info.ID, VolumeRef: info.Metadata[dockerVolumeLabel], State: e2bState(info.State)}, nil
}

// List reports running sandboxes for orphan cleanup.
func (p *E2BProvider) List(ctx context.Context) ([]ListedSandbox, error) {
	return p.listState(ctx, "running")
}

// ListPaused includes sandboxes paused before workspace archiving was enabled.
func (p *E2BProvider) ListPaused(ctx context.Context) ([]ListedSandbox, error) {
	return p.listState(ctx, "paused")
}

func (p *E2BProvider) listState(ctx context.Context, state string) ([]ListedSandbox, error) {
	found, err := p.find(ctx, []string{state}, nil)
	if err != nil {
		return nil, err
	}
	out := make([]ListedSandbox, 0, len(found))
	for _, sb := range found {
		// These were true when the sandbox was created. A stale generation would make
		// reconciliation stop a sandbox that a newer generation is using.
		delete(sb.Metadata, "oac.generation")
		delete(sb.Metadata, "oac.attempt")
		out = append(out, ListedSandbox{
			InstanceRef: sb.ID,
			VolumeRef:   sb.Metadata[dockerVolumeLabel],
			State:       sb.State,
			Labels:      sb.Metadata,
			leaseEnd:    sb.EndAt,
		})
	}
	return out, nil
}
