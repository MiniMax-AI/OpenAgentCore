package sandbox

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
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
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/egress"
)

const (
	defaultDockerImage     = "node:22-bookworm-slim"
	defaultDockerSocket    = "/var/run/docker.sock"
	defaultDockerMemoryMiB = 1024
	defaultDockerCPUs      = 1
	dockerPidsLimit        = 4096
	dockerStopTimeoutSec   = 2
	dockerManagedLabel     = "oac.managed"
	dockerVolumeLabel      = "oac.volume"
	dockerScopeLabel       = "oac.scope"
	dockerExecMarkerEnv    = "OAC_EXEC_ID"
)

// dockerExitWait is how long an exec whose stream has ended may take to report its exit.
var dockerExitWait = 15 * time.Second

// dockerKillScript kills every process that inherited the exec marker. The Engine
// has no exec-kill API and exec inspect reports a host PID, which is useless inside
// the container's PID namespace, so processes are found by their environment.
// tr comes first because busybox grep stops reading environ at the first NUL.
const dockerKillScript = `m="` + dockerExecMarkerEnv + `=$1"
while :; do
  hit=0
  for p in /proc/[0-9]*; do
    if tr '\0' '\n' 2>/dev/null <"$p/environ" | grep -qxF "$m" && kill -9 "${p#/proc/}" 2>/dev/null; then hit=1; fi
  done
  [ "$hit" = 1 ] || break
done`

// DockerConfig configures DockerProvider (one container per sandbox + a named volume).
type DockerConfig struct {
	Socket       string // unix socket path; empty falls back to DOCKER_HOST, then /var/run/docker.sock
	DefaultImage string
	Network      string // empty means Docker's default bridge
	Runtime      string // e.g. runsc for gVisor; empty means the daemon default
	// Scope names the deployment these sandboxes belong to. The daemon is shared by the
	// whole host, and reconciliation removes sandboxes it does not recognise, so two
	// deployments on one host must not see each other's.
	Scope string
	// Egress keeps vault secrets out of the containers: a sandbox with secrets holds
	// placeholders and sends its requests through this proxy, which it reaches at
	// EgressAddr (host:port). NoProxy lists the hosts such a sandbox still reaches
	// directly, the worker RPC's among them. Without Egress, a sandbox with secrets is
	// refused.
	Egress     *egress.Proxy
	EgressAddr string
	NoProxy    []string
	// Secrets reads a session's secrets as they are now, so that a rotated or revoked
	// secret applies to the sandbox's next request. Without it a sandbox keeps the secrets
	// it was created with.
	Secrets contracts.SandboxSecretReader
	// Dial replaces the unix-socket dialer so tests can point at an httptest server.
	Dial func(ctx context.Context) (net.Conn, error)
}

// DockerProvider implements contracts.SandboxProvider on the Docker Engine HTTP API
// for hosts without KVM. Isolation is whatever the container runtime gives.
type DockerProvider struct {
	cfg  DockerConfig
	dial func(ctx context.Context) (net.Conn, error)
	http *http.Client
}

var (
	_ contracts.SandboxProvider = (*DockerProvider)(nil)
	_ CapabilityProvider        = (*DockerProvider)(nil)
	_ ProviderNamer             = (*DockerProvider)(nil)
	_ VolumeEnsurer             = (*DockerProvider)(nil)
	_ SandboxLister             = (*DockerProvider)(nil)
)

func NewDockerProvider(cfg DockerConfig) (*DockerProvider, error) {
	if cfg.DefaultImage == "" {
		cfg.DefaultImage = defaultDockerImage
	}
	if cfg.Scope == "" {
		cfg.Scope = "default"
	}
	dial := cfg.Dial
	if dial == nil {
		socket := cfg.Socket
		if socket == "" {
			socket = strings.TrimSpace(os.Getenv("DOCKER_HOST"))
		}
		if socket == "" {
			socket = defaultDockerSocket
		}
		socket = strings.TrimPrefix(socket, "unix://")
		if strings.Contains(socket, "://") {
			return nil, fmt.Errorf("the docker provider needs a unix socket, got %q", socket)
		}
		dial = func(ctx context.Context) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		}
	}
	p := &DockerProvider{
		cfg:  cfg,
		dial: dial,
		http: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dial(ctx) },
		}},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := p.call(ctx, http.MethodGet, "/_ping", nil, nil); err != nil {
		return nil, fmt.Errorf("reach docker daemon: %w", err)
	}
	if cfg.Egress != nil {
		cfg.Egress.SetLookup(p.lookupSandbox)
	}
	return p, nil
}

func (p *DockerProvider) Name() string { return "docker" }

func (p *DockerProvider) Capabilities() Capabilities {
	return Capabilities{PersistentVolume: true}
}

type dockerError struct {
	Status  int
	Message string
}

func (e *dockerError) Error() string {
	return fmt.Sprintf("docker API %d: %s", e.Status, e.Message)
}

func dockerStatus(err error) int {
	var de *dockerError
	if errors.As(err, &de) {
		return de.Status
	}
	return 0
}

func readDockerError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	msg := strings.TrimSpace(string(raw))
	var doc struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &doc) == nil && doc.Message != "" {
		msg = doc.Message
	}
	if msg == "" {
		msg = http.StatusText(resp.StatusCode)
	}
	return &dockerError{Status: resp.StatusCode, Message: msg}
}

// send issues one Engine API request; body is nil, an io.Reader carrying a tar
// stream, or a value to JSON-encode. Statuses >= 400 come back as *dockerError.
func (p *DockerProvider) send(ctx context.Context, method, apiPath string, body any) (*http.Response, error) {
	var rd io.Reader
	contentType := "application/json"
	switch b := body.(type) {
	case nil:
	case io.Reader:
		rd, contentType = b, "application/x-tar"
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://docker"+apiPath, rd)
	if err != nil {
		return nil, err
	}
	if rd != nil {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := p.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		defer resp.Body.Close()
		return nil, readDockerError(resp)
	}
	return resp, nil
}

func (p *DockerProvider) call(ctx context.Context, method, apiPath string, body, out any) error {
	resp, err := p.send(ctx, method, apiPath, body)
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

// EnsureVolume ignores quotaMiB: Docker's local volume driver has no portable quota.
// Home names the Docker daemon and scope that hold this provider's volumes. The daemon's ID
// survives restarts and differs between machines, and it changes if its data is wiped.
func (p *DockerProvider) Home(ctx context.Context) (string, error) {
	var info struct{ ID string }
	if err := p.call(ctx, http.MethodGet, "/info", nil, &info); err != nil {
		return "", err
	}
	if info.ID == "" {
		return "", errors.New("the Docker daemon reported no ID")
	}
	return "docker:" + info.ID + ":" + p.cfg.Scope, nil
}

func (p *DockerProvider) EnsureVolume(ctx context.Context, volumeRef string, _ uint32) error {
	return p.call(ctx, http.MethodPost, "/volumes/create", map[string]any{
		"Name":   sanitizeSandboxName(volumeRef),
		"Labels": map[string]string{dockerManagedLabel: "true", dockerScopeLabel: p.cfg.Scope},
	}, nil)
}

type dockerMount struct {
	Type   string
	Source string
	Target string
}

type dockerHostConfig struct {
	Init        bool
	Mounts      []dockerMount
	Memory      int64
	NanoCpus    int64
	PidsLimit   int64
	SecurityOpt []string
	ExtraHosts  []string
	Runtime     string `json:",omitempty"`
	NetworkMode string `json:",omitempty"`
}

type dockerCreateBody struct {
	Image      string
	Entrypoint []string
	Env        []string `json:",omitempty"`
	User       string
	WorkingDir string
	Labels     map[string]string
	HostConfig dockerHostConfig
}

const (
	// dockerCAPath is the proxy's certificate inside a sandbox with secrets.
	dockerCAPath = "/opt/oac/egress-ca.pem"
	// dockerCABundle links to the image's bundle of trusted roots, wherever that is, so
	// the variables can be set before the image has been looked at.
	dockerCABundle = "/opt/oac/ca-bundle.crt"
	// dockerCABundleFallback is created when the image has no bundle.
	dockerCABundleFallback = "/etc/ssl/certs/ca-certificates.crt"
)

// dockerCABundles are where images keep their trusted roots, in the order tried; the same
// list, and the same variables below, as the microsandbox runtime uses for its own CA.
var dockerCABundles = []string{dockerCABundleFallback, "/etc/pki/tls/certs/ca-bundle.crt", "/etc/ssl/cert.pem"}

// secretEnv is the environment of a sandbox with secrets: a placeholder for each secret,
// the proxy for outbound requests, and the files that make its tools trust the proxy.
func (p *DockerProvider) secretEnv(name string, secrets []contracts.SandboxSecretSpec) []string {
	proxyURL := (&url.URL{Scheme: "http", User: url.UserPassword(name, p.cfg.Egress.Password(name)), Host: p.cfg.EgressAddr}).String()
	noProxy := strings.Join(append([]string{"localhost", "127.0.0.1", "::1"}, p.cfg.NoProxy...), ",")
	env := []string{
		"HTTP_PROXY=" + proxyURL, "HTTPS_PROXY=" + proxyURL, "http_proxy=" + proxyURL, "https_proxy=" + proxyURL,
		"NO_PROXY=" + noProxy, "no_proxy=" + noProxy,
		// Node reads the proxy variables only when told to, and adds to its own roots.
		"NODE_USE_ENV_PROXY=1", "NODE_EXTRA_CA_CERTS=" + dockerCAPath,
		"SSL_CERT_FILE=" + dockerCABundle, "REQUESTS_CA_BUNDLE=" + dockerCABundle, "CURL_CA_BUNDLE=" + dockerCABundle, "GIT_SSL_CAINFO=" + dockerCABundle,
	}
	for _, sec := range secrets {
		if envVar := strings.TrimSpace(sec.EnvVar); envVar != "" {
			env = append(env, envVar+"="+p.cfg.Egress.Placeholder(name, envVar))
		}
	}
	return env
}

// readFile reads a regular file of a container that need not be running, following links
// as an image's certificate bundle may be one. It returns where the file is; nil content
// means there is none.
func (p *DockerProvider) readFile(ctx context.Context, name, guest string) ([]byte, string, error) {
	for range 8 {
		resp, err := p.send(ctx, http.MethodGet, "/containers/"+name+"/archive?path="+url.QueryEscape(guest), nil)
		if dockerStatus(err) == http.StatusNotFound {
			return nil, "", nil
		}
		if err != nil {
			return nil, "", err
		}
		tr := tar.NewReader(resp.Body)
		hdr, err := tr.Next()
		if err == nil && hdr.Typeflag == tar.TypeReg {
			content, err := io.ReadAll(io.LimitReader(tr, 16<<20))
			resp.Body.Close()
			return content, guest, err
		}
		resp.Body.Close()
		if err != nil || hdr.Typeflag != tar.TypeSymlink {
			return nil, "", nil
		}
		if path.IsAbs(hdr.Linkname) {
			guest = path.Clean(hdr.Linkname)
		} else {
			guest = path.Join(path.Dir(guest), hdr.Linkname)
		}
	}
	return nil, "", nil
}

// trustPatches puts the proxy's certificate where the image's tools look for trusted
// roots: appended to the image's bundle, and in the directories a later
// update-ca-certificates or update-ca-trust reads.
func (p *DockerProvider) trustPatches(ctx context.Context, name string) ([]contracts.RootfsPatch, error) {
	ca := p.cfg.Egress.CACertPEM()
	bundle, roots := dockerCABundleFallback, []byte(nil)
	for _, candidate := range dockerCABundles {
		found, at, err := p.readFile(ctx, name, candidate)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", candidate, err)
		}
		if found != nil {
			bundle, roots = at, found
			break
		}
	}
	if !bytes.Contains(roots, ca) {
		if len(roots) > 0 && roots[len(roots)-1] != '\n' {
			roots = append(roots, '\n')
		}
		roots = append(roots, ca...)
	}
	patches := []contracts.RootfsPatch{
		{Kind: contracts.PatchText, Path: dockerCAPath, RawBytes: ca, Replace: true},
		{Kind: contracts.PatchText, Path: bundle, RawBytes: roots, Replace: true},
		{Kind: contracts.PatchSymlink, Target: bundle, Link: dockerCABundle, Replace: true},
		{Kind: contracts.PatchText, Path: "/usr/local/share/ca-certificates/oac-egress-ca.crt", RawBytes: ca, Replace: true},
	}
	if err := p.call(ctx, http.MethodHead, "/containers/"+name+"/archive?path="+url.QueryEscape("/etc/pki/ca-trust/source/anchors"), nil, nil); err == nil {
		patches = append(patches, contracts.RootfsPatch{Kind: contracts.PatchText, Path: "/etc/pki/ca-trust/source/anchors/oac-egress-ca.crt", RawBytes: ca, Replace: true})
	}
	return patches, nil
}

func (p *DockerProvider) Create(ctx context.Context, opts contracts.SandboxCreateOptions) (*contracts.SandboxInstance, error) {
	pol, err := ParseNetworkPolicy(opts.NetworkingJSON)
	if err != nil {
		return nil, err
	}
	if pol.Type != NetworkModeUnrestricted {
		return nil, unsupportedError("the docker provider cannot enforce a limited network policy; use an unrestricted environment or the microsandbox provider")
	}
	if opts.OutboundProxyAddr != "" {
		return nil, unsupportedError("the docker provider cannot route sandbox traffic through an outbound proxy; use the microsandbox provider")
	}
	// Secret values stay with the egress proxy, which substitutes them on the network
	// path. Without it a container would have to hold the real value, so refuse instead.
	withSecrets := len(opts.Secrets) > 0
	if withSecrets && (p.cfg.Egress == nil || p.cfg.EgressAddr == "") {
		return nil, unsupportedError("the docker provider cannot keep vault secrets out of the sandbox without its egress proxy; start it with -egress-addr")
	}

	volName := opts.VolumeName
	if volName == "" {
		volName = "vol-" + opts.SessionID
	}
	volName = sanitizeSandboxName(volName)
	if err := p.EnsureVolume(ctx, volName, 0); err != nil {
		return nil, fmt.Errorf("ensure volume %s: %w", volName, err)
	}

	name := sanitizeSandboxName(opts.SandboxName)
	if opts.SandboxName == "" {
		name = sanitizeSandboxName(fmt.Sprintf("oac-%s-g%d-a%d", opts.SessionID, opts.Generation, opts.Attempt))
	}
	image := opts.ImageRef
	if image == "" {
		image = p.cfg.DefaultImage
	}
	mem := opts.MemoryMiB
	if mem == 0 {
		mem = defaultDockerMemoryMiB
	}
	cpus := opts.CPUs
	if cpus == 0 {
		cpus = defaultDockerCPUs
	}

	labels := maps.Clone(opts.Labels)
	if labels == nil {
		labels = make(map[string]string, 4)
	}
	labels[dockerManagedLabel] = "true"
	labels[dockerScopeLabel] = p.cfg.Scope
	labels["oac.session_id"] = opts.SessionID
	labels["oac.generation"] = strconv.FormatInt(opts.Generation, 10)
	labels[dockerVolumeLabel] = volName

	body := dockerCreateBody{
		Image: image,
		// Entrypoint rather than Cmd so an image entrypoint cannot replace the keep-alive process.
		Entrypoint: []string{"sleep", "infinity"},
		// The agent installs packages and owns /root, whatever user the image defaults to.
		User:       "root",
		WorkingDir: "/workspace",
		Labels:     labels,
		HostConfig: dockerHostConfig{
			Init:        true,
			Mounts:      []dockerMount{{Type: "volume", Source: volName, Target: "/workspace"}},
			Memory:      int64(mem) << 20,
			NanoCpus:    int64(cpus) * 1_000_000_000,
			PidsLimit:   dockerPidsLimit,
			SecurityOpt: []string{"no-new-privileges"},
			ExtraHosts:  []string{"host.docker.internal:host-gateway"},
			Runtime:     p.cfg.Runtime,
			NetworkMode: p.cfg.Network,
		},
	}
	if withSecrets {
		body.Env = p.secretEnv(name, opts.Secrets)
	}
	createPath := "/containers/create?name=" + url.QueryEscape(name)
	err = p.call(ctx, http.MethodPost, createPath, body, nil)
	if dockerStatus(err) == http.StatusNotFound {
		if pErr := p.pullImage(ctx, image); pErr != nil {
			return nil, fmt.Errorf("pull image %s: %w", image, pErr)
		}
		err = p.call(ctx, http.MethodPost, createPath, body, nil)
	}
	patched := false
	if dockerStatus(err) == http.StatusConflict {
		// The name is taken, so this is a retry of the same generation/attempt: reuse
		// the container. One that never started is from a Create that died half-way
		// and still needs its patches.
		existing, iErr := p.Inspect(ctx, name)
		if iErr != nil {
			return nil, fmt.Errorf("inspect existing container %s: %w", name, iErr)
		}
		patched, err = existing.State != "created", nil
	}
	if err != nil {
		return nil, fmt.Errorf("create container %s: %w", name, err)
	}

	// Patches go in before start: the Engine writes them from the host side, which
	// also works for runtimes (gVisor) that do not see later host-side rootfs writes.
	if !patched {
		if withSecrets {
			var trust []contracts.RootfsPatch
			if trust, err = p.trustPatches(ctx, name); err == nil {
				opts.Patches = append(append([]contracts.RootfsPatch(nil), opts.Patches...), trust...)
			}
		}
		if err == nil {
			err = p.uploadRootfs(ctx, name, opts)
		}
	}
	if err == nil && withSecrets {
		// Before the first process starts.
		source := p.secretSource(opts.SessionID, opts.Generation)
		if source == nil {
			static := opts.Secrets
			source = func(context.Context) ([]contracts.SandboxSecretSpec, error) { return static, nil }
		}
		p.cfg.Egress.Register(name, source)
	}
	if err == nil {
		err = p.call(ctx, http.MethodPost, "/containers/"+name+"/start", nil, nil)
	}
	if err != nil {
		if !patched {
			// A half-initialised container must not be reused by a later retry.
			rmCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = p.Remove(rmCtx, name)
			cancel()
		}
		p.forget(name)
		return nil, fmt.Errorf("initialise container %s: %w", name, err)
	}
	return &contracts.SandboxInstance{InstanceRef: name, VolumeRef: volName, State: "running"}, nil
}

func (p *DockerProvider) pullImage(ctx context.Context, image string) error {
	q := url.Values{"fromImage": {image}}
	// Without a tag or digest the Engine would pull every tag of the repository.
	if !strings.Contains(image, "@") && !strings.Contains(image[strings.LastIndex(image, "/")+1:], ":") {
		q.Set("tag", "latest")
	}
	resp, err := p.send(ctx, http.MethodPost, "/images/create?"+q.Encode(), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// The pull only finishes once the progress stream ends, and failures arrive inside it.
	dec := json.NewDecoder(resp.Body)
	for {
		var msg struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&msg); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		if msg.Error != "" {
			return errors.New(msg.Error)
		}
	}
}

type dockerTarEntry struct {
	hdr  tar.Header
	data []byte
	src  string // host file streamed at upload time
}

// uploadRootfs applies the same rootfs layout microsandbox builds from patches
// (plus the persistent /workspace dirs it creates after boot) as one tar upload.
func (p *DockerProvider) uploadRootfs(ctx context.Context, name string, opts contracts.SandboxCreateOptions) error {
	patches := append([]contracts.RootfsPatch{
		{Kind: contracts.PatchMkdir, Path: "/mnt/session"},
		{Kind: contracts.PatchMkdir, Path: "/opt/oac"},
		{Kind: contracts.PatchSymlink, Target: "/workspace/.home", Link: "/root", Replace: true},
		{Kind: contracts.PatchSymlink, Target: "/workspace/.ma/events/" + opts.SessionID, Link: "/mnt/session/events", Replace: true},
		{Kind: contracts.PatchMkdir, Path: "/workspace/.home"},
		{Kind: contracts.PatchMkdir, Path: "/workspace/.tmp"},
		{Kind: contracts.PatchMkdir, Path: "/workspace/.ma/events/" + opts.SessionID},
		{Kind: contracts.PatchMkdir, Path: "/workspace/.ma/exec-log/" + opts.SessionID},
	}, opts.Patches...)

	made := make(map[string]bool)
	exists := func(guest string) (bool, error) {
		if made[path.Dir(guest)] {
			return false, nil
		}
		err := p.call(ctx, http.MethodHead, "/containers/"+name+"/archive?path="+url.QueryEscape(guest), nil, nil)
		if dockerStatus(err) == http.StatusNotFound {
			return false, nil
		}
		return err == nil, err
	}

	now := time.Now()
	entries := make([]dockerTarEntry, 0, len(patches))
	for _, pt := range patches {
		guest := pt.Path
		if pt.Kind == contracts.PatchSymlink {
			guest = pt.Link
		}
		guest = path.Clean("/" + guest)
		if guest == "/" {
			return fmt.Errorf("%s patch has no path", pt.Kind)
		}
		e := dockerTarEntry{hdr: tar.Header{Name: guest[1:], Mode: int64(pt.Mode), ModTime: now}}
		if e.hdr.Mode == 0 {
			e.hdr.Mode = 0o644
		}
		switch pt.Kind {
		case contracts.PatchMkdir:
			// A dir entry for an existing directory would reset its mode and owner
			// (think /tmp), so only directories that are really missing are sent.
			if made[guest] {
				continue
			}
			found, err := exists(guest)
			if err != nil {
				return fmt.Errorf("stat %s: %w", guest, err)
			}
			if found {
				continue
			}
			made[guest] = true
			e.hdr.Typeflag = tar.TypeDir
			if pt.Mode == 0 {
				e.hdr.Mode = 0o755
			}
		case contracts.PatchSymlink:
			e.hdr.Typeflag, e.hdr.Linkname, e.hdr.Mode = tar.TypeSymlink, pt.Target, 0o777
		case contracts.PatchText:
			e.data = []byte(pt.Content)
			if len(pt.RawBytes) > 0 {
				e.data = pt.RawBytes
			}
			e.hdr.Typeflag, e.hdr.Size = tar.TypeReg, int64(len(e.data))
		case contracts.PatchCopyFile:
			st, err := os.Stat(pt.Src)
			if err != nil {
				return fmt.Errorf("copy_file patch %s: %w", guest, err)
			}
			e.src = pt.Src
			e.hdr.Typeflag, e.hdr.Size = tar.TypeReg, st.Size()
		default:
			return fmt.Errorf("the docker provider does not support patch kind %q", pt.Kind)
		}
		if pt.Kind != contracts.PatchMkdir && !pt.Replace {
			found, err := exists(guest)
			if err != nil {
				return fmt.Errorf("stat %s: %w", guest, err)
			}
			if found {
				return fmt.Errorf("%s patch: %s already exists and replace is not set", pt.Kind, guest)
			}
		}
		entries = append(entries, e)
	}

	pr, pw := io.Pipe()
	defer pr.Close()
	go func() { pw.CloseWithError(writeDockerTar(pw, entries)) }()
	if err := p.call(ctx, http.MethodPut, "/containers/"+name+"/archive?path=/", pr, nil); err != nil {
		return fmt.Errorf("upload rootfs patches: %w", err)
	}
	return nil
}

func writeDockerTar(w io.Writer, entries []dockerTarEntry) error {
	tw := tar.NewWriter(w)
	for i := range entries {
		e := &entries[i]
		if err := tw.WriteHeader(&e.hdr); err != nil {
			return err
		}
		if e.src == "" {
			if _, err := tw.Write(e.data); err != nil {
				return err
			}
			continue
		}
		f, err := os.Open(e.src)
		if err != nil {
			return err
		}
		_, err = io.Copy(tw, f)
		_ = f.Close()
		if err != nil {
			return fmt.Errorf("copy %s: %w", e.src, err)
		}
	}
	return tw.Close()
}

type dockerExecHandle struct {
	p         *DockerProvider
	container string
	marker    string
	conn      net.Conn
	closeOnce sync.Once
	done      chan struct{}
	exitCode  int
	err       error
}

func (h *dockerExecHandle) Wait(ctx context.Context) (int, error) {
	select {
	case <-h.done:
		return h.exitCode, h.err
	case <-ctx.Done():
		return -1, ctx.Err()
	}
}

func (h *dockerExecHandle) closeConn() {
	h.closeOnce.Do(func() { _ = h.conn.Close() })
}

func (h *dockerExecHandle) Kill(ctx context.Context) error {
	select {
	case <-h.done:
		// Without a recorded exit the stream ended first and the process may still run.
		if h.err == nil {
			return nil
		}
	default:
	}
	var created struct{ Id string }
	err := h.p.call(ctx, http.MethodPost, "/containers/"+h.container+"/exec", map[string]any{
		"Cmd": []string{"sh", "-c", dockerKillScript, "sh", h.marker},
	}, &created)
	if err == nil {
		err = h.p.call(ctx, http.MethodPost, "/exec/"+created.Id+"/start", map[string]any{"Detach": true}, nil)
	}
	if err == nil {
		select {
		case <-h.done:
			return nil
		case <-time.After(2 * time.Second):
		case <-ctx.Done():
		}
	}
	// Dropping the stream makes Wait return even when the kill could not run
	// (container already stopped) or something else still holds the output open.
	h.closeConn()
	if st := dockerStatus(err); st == http.StatusNotFound || st == http.StatusConflict {
		return nil
	}
	return err
}

func (h *dockerExecHandle) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = h.Kill(ctx)
	cancel()
	h.closeConn()
	return nil
}

// demuxDockerStream splits Docker's multiplexed stream (8-byte header: stream
// type, 3 zero bytes, big-endian length) into stdout/stderr until it ends.
func demuxDockerStream(r io.Reader, stdout, stderr io.Writer) {
	if stdout == nil {
		stdout = io.Discard
	}
	if stderr == nil {
		stderr = io.Discard
	}
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return
		}
		if hdr[0] > 2 || hdr[1]|hdr[2]|hdr[3] != 0 {
			// Not a frame: the Engine reports a failed exec start (e.g. command
			// not found) as plain text on the already-hijacked stream.
			_, _ = stderr.Write(hdr[:])
			_, _ = io.Copy(stderr, r)
			return
		}
		w := stdout
		if hdr[0] == 2 {
			w = stderr
		}
		if _, err := io.CopyN(w, r, int64(binary.BigEndian.Uint32(hdr[4:]))); err != nil {
			return
		}
	}
}

func (h *dockerExecHandle) pump(execID string, br *bufio.Reader, stdout, stderr io.Writer) {
	defer close(h.done)
	defer h.closeConn()
	demuxDockerStream(br, stdout, stderr)

	// The stream can end before the Engine records the exit, and on a busy host that gap
	// has been seen to exceed a second. Giving up early reports a finished command as failed.
	ctx, cancel := context.WithTimeout(context.Background(), dockerExitWait)
	defer cancel()
	for {
		var info struct {
			Running  bool
			ExitCode *int
		}
		err := h.p.call(ctx, http.MethodGet, "/exec/"+execID+"/json", nil, &info)
		if err == nil && !info.Running && info.ExitCode != nil {
			h.exitCode = *info.ExitCode
			return
		}
		if err != nil && ctx.Err() == nil {
			h.exitCode, h.err = -1, fmt.Errorf("inspect exec: %w", err)
			return
		}
		select {
		case <-ctx.Done():
			h.exitCode, h.err = -1, errors.New("exec stream ended before the process exited")
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// hijack starts an attached exec and returns the raw connection once the Engine
// has switched protocols; ctx only bounds the handshake.
func (p *DockerProvider) hijack(ctx context.Context, apiPath string) (net.Conn, *bufio.Reader, error) {
	conn, err := p.dial(ctx)
	if err != nil {
		return nil, nil, err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	req, err := http.NewRequest(http.MethodPost, "http://docker"+apiPath, strings.NewReader(`{"Detach":false,"Tty":false}`))
	if err == nil {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Connection", "Upgrade")
		req.Header.Set("Upgrade", "tcp")
		err = req.Write(conn)
	}
	br := bufio.NewReader(conn)
	var resp *http.Response
	if err == nil {
		resp, err = http.ReadResponse(br, req)
	}
	if err == nil && resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		err = readDockerError(resp)
	}
	if !stop() && err == nil {
		err = ctx.Err()
	}
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	return conn, br, nil
}

func (p *DockerProvider) ExecStream(ctx context.Context, instanceRef string, spec contracts.ExecStreamSpec, stdout, stderr io.Writer) (contracts.ExecHandle, error) {
	name := sanitizeSandboxName(instanceRef)
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	marker := hex.EncodeToString(rnd[:])
	env := []string{dockerExecMarkerEnv + "=" + marker}
	for k, v := range spec.Env {
		env = append(env, k+"="+v)
	}
	var created struct{ Id string }
	err := p.call(ctx, http.MethodPost, "/containers/"+name+"/exec", map[string]any{
		"AttachStdin":  len(spec.StdinData) > 0,
		"AttachStdout": true,
		"AttachStderr": true,
		"Cmd":          append([]string{spec.Cmd}, spec.Args...),
		"Env":          env,
		"WorkingDir":   spec.Cwd,
		"User":         spec.User,
	}, &created)
	if st := dockerStatus(err); st == http.StatusNotFound || st == http.StatusConflict {
		// 409 is a container that exists but is not running, which microsandbox also reports as gone.
		return nil, fmt.Errorf("%w: %v", ErrSandboxNotFound, err)
	}
	if err != nil {
		return nil, err
	}
	conn, br, err := p.hijack(ctx, "/exec/"+created.Id+"/start")
	if err != nil {
		return nil, fmt.Errorf("start exec: %w", err)
	}
	h := &dockerExecHandle{p: p, container: name, marker: marker, conn: conn, done: make(chan struct{})}
	// Reading starts before stdin is written so a chatty process cannot deadlock the write.
	go h.pump(created.Id, br, stdout, stderr)

	if len(spec.StdinData) > 0 {
		stop := context.AfterFunc(ctx, h.closeConn)
		_, err := conn.Write(spec.StdinData)
		if err == nil {
			// Half-close is how the Engine learns stdin hit EOF while output keeps flowing.
			if cw, ok := conn.(interface{ CloseWrite() error }); ok {
				err = cw.CloseWrite()
			} else {
				err = errors.New("connection cannot half-close stdin")
			}
		}
		if !stop() && err == nil {
			err = ctx.Err()
		}
		if err != nil {
			_ = h.Close()
			return nil, fmt.Errorf("write exec stdin: %w", err)
		}
	}
	return h, nil
}

// secretSource reads a session's secrets through cfg.Secrets, asking at most every two
// seconds: a sandbox opens many connections at once.
func (p *DockerProvider) secretSource(sessionID string, generation int64) egress.Source {
	if p.cfg.Secrets == nil {
		return nil
	}
	var (
		mu   sync.Mutex
		at   time.Time
		last []contracts.SandboxSecretSpec
	)
	return func(ctx context.Context) ([]contracts.SandboxSecretSpec, error) {
		mu.Lock()
		defer mu.Unlock()
		if !at.IsZero() && time.Since(at) < 2*time.Second {
			return last, nil
		}
		secrets, err := p.cfg.Secrets.SandboxSecrets(ctx, sessionID, generation)
		if err != nil {
			return nil, err
		}
		at, last = time.Now(), secrets
		return secrets, nil
	}
}

// lookupSandbox finds a running sandbox of this deployment that the proxy does not know,
// which is one created before this process started.
func (p *DockerProvider) lookupSandbox(ctx context.Context, name string) (egress.Source, bool) {
	var info struct {
		State  struct{ Running bool }
		Config struct{ Labels map[string]string }
	}
	if sanitizeSandboxName(name) != name || p.call(ctx, http.MethodGet, "/containers/"+name+"/json", nil, &info) != nil {
		return nil, false
	}
	labels := info.Config.Labels
	gen, err := strconv.ParseInt(labels["oac.generation"], 10, 64)
	if !info.State.Running || labels[dockerManagedLabel] != "true" || labels[dockerScopeLabel] != p.cfg.Scope || labels["oac.session_id"] == "" || err != nil {
		return nil, false
	}
	source := p.secretSource(labels["oac.session_id"], gen)
	return source, source != nil
}

// forget ends a sandbox's use of the egress proxy.
func (p *DockerProvider) forget(name string) {
	if p.cfg.Egress != nil {
		p.cfg.Egress.Unregister(name)
	}
}

func (p *DockerProvider) Stop(ctx context.Context, instanceRef string) error {
	name := sanitizeSandboxName(instanceRef)
	p.forget(name)
	err := p.call(ctx, http.MethodPost, "/containers/"+name+"/stop?t="+strconv.Itoa(dockerStopTimeoutSec), nil, nil)
	if dockerStatus(err) == http.StatusNotFound {
		return nil
	}
	return err
}

func (p *DockerProvider) Remove(ctx context.Context, instanceRef string) error {
	p.forget(sanitizeSandboxName(instanceRef))
	// v=true also drops anonymous volumes an image may declare; the named /workspace volume stays.
	err := p.call(ctx, http.MethodDelete, "/containers/"+sanitizeSandboxName(instanceRef)+"?force=true&v=true", nil, nil)
	if dockerStatus(err) == http.StatusNotFound {
		return nil
	}
	return err
}

func (p *DockerProvider) RemoveVolume(ctx context.Context, volumeRef string) error {
	err := p.call(ctx, http.MethodDelete, "/volumes/"+sanitizeSandboxName(volumeRef), nil, nil)
	switch dockerStatus(err) {
	case http.StatusNotFound:
		return nil
	case http.StatusConflict:
		return fmt.Errorf("%w: %v", ErrVolumeInUse, err)
	}
	return err
}

// dockerState maps Docker container states onto the vocabulary microsandbox reports.
func dockerState(s string) string {
	switch s {
	case "exited":
		return "stopped"
	case "dead":
		return "crashed"
	case "restarting":
		return "starting"
	case "removing":
		return "draining"
	}
	return s
}

func (p *DockerProvider) Inspect(ctx context.Context, instanceRef string) (*contracts.SandboxInstance, error) {
	var info struct {
		Name   string
		State  struct{ Status string }
		Config struct {
			Labels map[string]string
		}
	}
	err := p.call(ctx, http.MethodGet, "/containers/"+sanitizeSandboxName(instanceRef)+"/json", nil, &info)
	if dockerStatus(err) == http.StatusNotFound {
		return nil, ErrSandboxNotFound
	}
	if err != nil {
		return nil, err
	}
	return &contracts.SandboxInstance{
		InstanceRef: strings.TrimPrefix(info.Name, "/"),
		VolumeRef:   info.Config.Labels[dockerVolumeLabel],
		State:       dockerState(info.State.Status),
	}, nil
}

func (p *DockerProvider) List(ctx context.Context) ([]ListedSandbox, error) {
	var items []struct {
		Names  []string
		State  string
		Labels map[string]string
	}
	filters, _ := json.Marshal(map[string][]string{"label": {dockerManagedLabel + "=true", dockerScopeLabel + "=" + p.cfg.Scope}})
	q := url.Values{"all": {"true"}, "filters": {string(filters)}}
	if err := p.call(ctx, http.MethodGet, "/containers/json?"+q.Encode(), nil, &items); err != nil {
		return nil, err
	}
	out := make([]ListedSandbox, 0, len(items))
	for _, it := range items {
		if len(it.Names) == 0 {
			continue
		}
		out = append(out, ListedSandbox{
			InstanceRef: strings.TrimPrefix(it.Names[0], "/"),
			VolumeRef:   it.Labels[dockerVolumeLabel],
			State:       dockerState(it.State),
			Labels:      it.Labels,
		})
	}
	return out, nil
}
