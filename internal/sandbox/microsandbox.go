//go:build microsandbox

package sandbox

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/superradcompany/microsandbox/sdk/go"
)

const (
	defaultMSBImage          = "node:22-bookworm-slim"
	defaultMSBMemoryMiB      = 1024
	defaultMSBCPUs           = 1
	defaultMSBVolumeQuotaMiB = 2048
	patchCopyThresholdBytes  = 64 * 1024
)

// MicroSandboxConfig configures the L0 MicroSandboxProvider (KVM-isolated VM + persistent named volume).
type MicroSandboxConfig struct {
	MSBHome                 string
	RuntimeDir              string // bin/msb and lib/libkrunfw.so* to link into MSBHome
	MSBPath                 string
	LibkrunfwPath           string
	DefaultImage            string
	DefaultMemoryMiB        uint32
	DefaultCPUs             uint8
	DefaultVolumeQuotaMiB   uint32
	DNSNameservers          []string
	DisableRebindProtection bool
	OutboundProxyAddr       string
	WorkerArtifacts         map[string]string // sha256 -> host file path
}

type msbVMRecord struct {
	sb         *microsandbox.Sandbox
	name       string
	volumeRef  string
	sessionID  string
	labels     map[string]string
	handlesMu  sync.Mutex
	handles    []*msbExecHandle
}

// MicroSandboxProvider implements L0 contracts.SandboxProvider on top of microsandbox/sdk/go.
type MicroSandboxProvider struct {
	cfg       MicroSandboxConfig
	mu        sync.Mutex
	vms       map[string]*msbVMRecord // instanceRef (name) -> live VM record
	artifacts map[string]string       // lowercase sha256 -> host file path
}

var (
	_ contracts.SandboxProvider = (*MicroSandboxProvider)(nil)
	_ CapabilityProvider        = (*MicroSandboxProvider)(nil)
	_ ProviderNamer             = (*MicroSandboxProvider)(nil)
	_ VolumeEnsurer             = (*MicroSandboxProvider)(nil)
	_ SandboxLister             = (*MicroSandboxProvider)(nil)
)

func NewMicroSandboxProvider(cfg MicroSandboxConfig) (*MicroSandboxProvider, error) {
	if cfg.DefaultImage == "" {
		cfg.DefaultImage = defaultMSBImage
	}
	if cfg.DefaultMemoryMiB == 0 {
		cfg.DefaultMemoryMiB = defaultMSBMemoryMiB
	}
	if cfg.DefaultCPUs == 0 {
		cfg.DefaultCPUs = defaultMSBCPUs
	}
	if cfg.DefaultVolumeQuotaMiB == 0 {
		cfg.DefaultVolumeQuotaMiB = defaultMSBVolumeQuotaMiB
	}
	if cfg.RuntimeDir != "" && cfg.MSBHome != "" {
		if err := linkMSBRuntime(cfg.MSBHome, cfg.RuntimeDir); err != nil {
			return nil, fmt.Errorf("prepare microsandbox home: %w", err)
		}
	}
	rtCfg := microsandbox.RuntimeConfig{
		Home:          cfg.MSBHome,
		MSBPath:       cfg.MSBPath,
		LibkrunfwPath: cfg.LibkrunfwPath,
	}
	if rtCfg.Home == "" {
		rtCfg.Home = os.Getenv("MSB_HOME")
	} else {
		_ = os.Setenv("MSB_HOME", rtCfg.Home)
	}
	if _, err := microsandbox.ResolveRuntime(rtCfg); err != nil {
		if rtCfg.Home != "" && rtCfg.MSBPath == "" {
			rtCfg.MSBPath = rtCfg.Home + "/bin/msb"
			if _, err2 := microsandbox.ResolveRuntime(rtCfg); err2 != nil {
				return nil, fmt.Errorf("resolve microsandbox runtime: %w", err)
			}
		} else {
			return nil, fmt.Errorf("resolve microsandbox runtime: %w", err)
		}
	}

	arts := make(map[string]string, len(cfg.WorkerArtifacts))
	for k, v := range cfg.WorkerArtifacts {
		arts[strings.ToLower(strings.TrimSpace(k))] = v
	}
	return &MicroSandboxProvider{
		cfg:       cfg,
		vms:       make(map[string]*msbVMRecord),
		artifacts: arts,
	}, nil
}

// linkMSBRuntime makes home, a directory that keeps volumes and images across upgrades,
// use the runtime files of the running release: home/bin/msb and home/lib/libkrunfw.so*
// become links into runtimeDir. msb loads the library through LD_LIBRARY_PATH.
func linkMSBRuntime(home, runtimeDir string) error {
	for _, sub := range []string{"bin", "lib"} {
		entries, err := os.ReadDir(filepath.Join(runtimeDir, sub))
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Join(home, sub), 0o755); err != nil {
			return err
		}
		for _, e := range entries {
			link := filepath.Join(home, sub, e.Name())
			if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
				return err
			}
			if err := os.Symlink(filepath.Join(runtimeDir, sub, e.Name()), link); err != nil {
				return err
			}
		}
	}
	lib := filepath.Join(home, "lib")
	if cur := os.Getenv("LD_LIBRARY_PATH"); cur != "" {
		lib += ":" + cur
	}
	return os.Setenv("LD_LIBRARY_PATH", lib)
}

func (m *MicroSandboxProvider) Name() string { return "microsandbox" }

// Home names the directory that holds the volumes. The name is a random ID kept in that
// directory, so it follows the data: a wiped or replaced directory is a new home.
func (m *MicroSandboxProvider) Home(context.Context) (string, error) {
	home := m.cfg.MSBHome
	if home == "" {
		home = os.Getenv("MSB_HOME")
	}
	if home == "" {
		return "", errors.New("the microsandbox home directory is not set")
	}
	file := filepath.Join(home, "oac-home-id")
	if b, err := os.ReadFile(file); err == nil && len(strings.TrimSpace(string(b))) > 0 {
		return "microsandbox:" + strings.TrimSpace(string(b)), nil
	}
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	id := hex.EncodeToString(raw[:])
	if err := os.WriteFile(file, []byte(id+"\n"), 0o644); err != nil {
		return "", err
	}
	return "microsandbox:" + id, nil
}

func (m *MicroSandboxProvider) Capabilities() Capabilities {
	return Capabilities{PersistentVolume: true, InstallAtStart: true, ImageRef: true}
}

// RegisterWorkerArtifact maps a 64-char SHA-256 digest to a host bundle file so Create
// can stage it zero-copy via Patch.CopyFile.
func (m *MicroSandboxProvider) RegisterWorkerArtifact(sha256Hex, hostPath string) {
	m.mu.Lock()
	m.artifacts[strings.ToLower(strings.TrimSpace(sha256Hex))] = hostPath
	m.mu.Unlock()
}

func isAlreadyExistsError(err error) bool {
	var mErr *microsandbox.Error
	if errors.As(err, &mErr) && (mErr.Kind == microsandbox.ErrVolumeAlreadyExists || mErr.Kind == microsandbox.ErrSandboxAlreadyExists) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "already exists")
}

func isNotFoundError(err error) bool {
	var mErr *microsandbox.Error
	if errors.As(err, &mErr) && (mErr.Kind == microsandbox.ErrSandboxNotFound || mErr.Kind == microsandbox.ErrVolumeNotFound) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "no such")
}

func (m *MicroSandboxProvider) EnsureVolume(ctx context.Context, volumeRef string, quotaMiB uint32) error {
	volName := sanitizeSandboxName(volumeRef)
	if quotaMiB == 0 {
		quotaMiB = m.cfg.DefaultVolumeQuotaMiB
	}
	_, err := microsandbox.CreateVolume(ctx, volName, microsandbox.WithVolumeQuota(quotaMiB))
	if err != nil && !isAlreadyExistsError(err) {
		return err
	}
	return nil
}

func (m *MicroSandboxProvider) buildNetworkConfig(opts contracts.SandboxCreateOptions) (*microsandbox.NetworkConfig, error) {
	pol, err := ParseNetworkPolicy(opts.NetworkingJSON)
	if err != nil {
		return nil, err
	}

	rules := []microsandbox.PolicyRule{
		microsandbox.Rule.AllowDNS(),
	}
	if opts.WorkerPort > 0 {
		rules = append(rules, microsandbox.PolicyRule{
			Action:      microsandbox.PolicyActionAllow,
			Direction:   microsandbox.PolicyDirectionEgress,
			Destination: "host",
			Protocol:    microsandbox.PolicyProtocolTCP,
			Port:        strconv.Itoa(opts.WorkerPort),
		})
	}
	// Fail-closed local/host/private/metadata isolation before any internet allows.
	for _, dst := range []string{"loopback", "link-local", "metadata", "private", "host"} {
		rules = append(rules, microsandbox.PolicyRule{
			Action:    microsandbox.PolicyActionDeny,
			Direction: microsandbox.PolicyDirectionEgress,
			Destination: dst,
		})
	}

	switch pol.Type {
	case NetworkModeUnrestricted:
		rules = append(rules, microsandbox.PolicyRule{
			Action:      microsandbox.PolicyActionAllow,
			Direction:   microsandbox.PolicyDirectionEgress,
			Destination: "public",
		})
	case NetworkModeLimited:
		for _, h := range pol.AllowedHosts {
			dst := h
			if strings.HasPrefix(h, "*.") {
				dst = "subdomain=" + strings.TrimPrefix(h, "*.")
			}
			rules = append(rules, microsandbox.PolicyRule{
				Action:      microsandbox.PolicyActionAllow,
				Direction:   microsandbox.PolicyDirectionEgress,
				Destination: dst,
				Protocols:   []microsandbox.PolicyProtocol{microsandbox.PolicyProtocolTCP},
				Ports:       []string{"80", "443"},
			})
		}
	}

	netCfg := &microsandbox.NetworkConfig{
		DefaultIngress: microsandbox.PolicyActionDeny,
		DefaultEgress:  microsandbox.PolicyActionDeny,
		Rules:          rules,
		// In strict mode the runtime refuses HTTPS to an allowed host unless it decrypts
		// the connection to check it, and decrypting is only set up for sandboxes that
		// carry secrets. Without it, an allowed host is matched by the address its name
		// resolved to and the server name in the TLS handshake, which is what lets
		// HTTPS to allowed_hosts work at all.
		DisableStrict: len(opts.Secrets) == 0,
	}
	if len(m.cfg.DNSNameservers) > 0 || m.cfg.DisableRebindProtection {
		dns := &microsandbox.DNSConfig{
			Nameservers: append([]string(nil), m.cfg.DNSNameservers...),
		}
		if m.cfg.DisableRebindProtection {
			rp := false
			dns.RebindProtection = &rp
		}
		netCfg.DNS = dns
	}
	return netCfg, nil
}

func (m *MicroSandboxProvider) Create(ctx context.Context, opts contracts.SandboxCreateOptions) (*contracts.SandboxInstance, error) {
	volName := opts.VolumeName
	if volName == "" {
		volName = "vol-" + opts.SessionID
	}
	msbVolName := sanitizeSandboxName(volName)
	if err := m.EnsureVolume(ctx, msbVolName, 0); err != nil {
		return nil, fmt.Errorf("ensure volume %s: %w", msbVolName, err)
	}

	vmName := sanitizeSandboxName(opts.SandboxName)
	if opts.SandboxName == "" {
		vmName = sanitizeSandboxName(fmt.Sprintf("oac-%s-g%d-a%d", opts.SessionID, opts.Generation, opts.Attempt))
	}

	image := opts.ImageRef
	if image == "" {
		image = m.cfg.DefaultImage
	}
	mem := opts.MemoryMiB
	if mem == 0 {
		mem = m.cfg.DefaultMemoryMiB
	}
	cpus := opts.CPUs
	if cpus == 0 {
		cpus = m.cfg.DefaultCPUs
	}

	netCfg, err := m.buildNetworkConfig(opts)
	if err != nil {
		return nil, err
	}

	var tmpFiles []string
	cleanupTmp := func() {
		for _, p := range tmpFiles {
			_ = os.Remove(p)
		}
	}
	defer cleanupTmp()

	dirMode := uint32(0o755)
	fileMode := uint32(0o644)
	msbPatches := []microsandbox.PatchConfig{
		microsandbox.Patch.Mkdir("/mnt/session", microsandbox.PatchOptions{Mode: &dirMode}),
		microsandbox.Patch.Mkdir("/opt/oac", microsandbox.PatchOptions{Mode: &dirMode}),
		microsandbox.Patch.Symlink("/workspace/.home", "/root", microsandbox.PatchOptions{Replace: true}),
		microsandbox.Patch.Symlink("/workspace/.ma/events/"+opts.SessionID, "/mnt/session/events", microsandbox.PatchOptions{Replace: true}),
	}

	workerStaged := false
	for _, p := range opts.Patches {
		switch p.Kind {
		case contracts.PatchMkdir:
			mode := p.Mode
			if mode == 0 {
				mode = 0o755
			}
			msbPatches = append(msbPatches, microsandbox.Patch.Mkdir(p.Path, microsandbox.PatchOptions{Mode: &mode}))
		case contracts.PatchSymlink:
			msbPatches = append(msbPatches, microsandbox.Patch.Symlink(p.Target, p.Link, microsandbox.PatchOptions{Replace: p.Replace}))
		case contracts.PatchText:
			mode := p.Mode
			if mode == 0 {
				mode = fileMode
			}
			if p.Path == "/opt/oac/worker.mjs" {
				workerStaged = true
			}
			if len(p.RawBytes) > 0 || len(p.Content) > patchCopyThresholdBytes {
				f, err := os.CreateTemp("", "oac-patch-*")
				if err != nil {
					return nil, err
				}
				tmpPath := f.Name()
				tmpFiles = append(tmpFiles, tmpPath)
				data := []byte(p.Content)
				if len(p.RawBytes) > 0 {
					data = p.RawBytes
				}
				if _, wErr := f.Write(data); wErr != nil {
					_ = f.Close()
					return nil, wErr
				}
				if cErr := f.Close(); cErr != nil {
					return nil, cErr
				}
				msbPatches = append(msbPatches, microsandbox.Patch.CopyFile(tmpPath, p.Path, microsandbox.PatchOptions{Mode: &mode, Replace: p.Replace}))
			} else {
				msbPatches = append(msbPatches, microsandbox.Patch.Text(p.Path, p.Content, microsandbox.PatchOptions{Mode: &mode, Replace: p.Replace}))
			}
		case contracts.PatchCopyFile:
			mode := p.Mode
			if mode == 0 {
				mode = fileMode
			}
			msbPatches = append(msbPatches, microsandbox.Patch.CopyFile(p.Src, p.Path, microsandbox.PatchOptions{Mode: &mode, Replace: p.Replace}))
		}
	}

	if !workerStaged && opts.Labels != nil {
		if shaHex := strings.ToLower(strings.TrimSpace(opts.Labels["oac.worker_artifact_sha256"])); shaHex != "" {
			m.mu.Lock()
			hostPath := m.artifacts[shaHex]
			m.mu.Unlock()
			if hostPath != "" {
				data, err := os.ReadFile(hostPath)
				if err != nil {
					return nil, fmt.Errorf("read worker artifact %s: %w", hostPath, err)
				}
				sum := sha256.Sum256(data)
				if hex.EncodeToString(sum[:]) != shaHex {
					return nil, fmt.Errorf("worker artifact %s sha256 mismatch", hostPath)
				}
				msbPatches = append(msbPatches, microsandbox.Patch.CopyFile(hostPath, "/opt/oac/worker.mjs", microsandbox.PatchOptions{Mode: &fileMode, Replace: true}))
			}
		}
	}

	labels := make(map[string]string, len(opts.Labels)+4)
	for k, v := range opts.Labels {
		if strings.HasPrefix(k, "sandbox.") || strings.HasPrefix(k, "microsandbox.") || strings.HasPrefix(k, "service.") {
			continue
		}
		labels[k] = v
	}
	labels["oac.session_id"] = opts.SessionID
	labels["oac.generation"] = strconv.FormatInt(opts.Generation, 10)
	labels["oac.attempt"] = strconv.Itoa(opts.Attempt)
	labels["oac.volume_ref"] = msbVolName

	sbOpts := []microsandbox.SandboxOption{
		microsandbox.WithImage(image),
		microsandbox.WithMemory(mem),
		microsandbox.WithCPUs(cpus),
		microsandbox.WithMounts(map[string]microsandbox.MountConfig{
			"/workspace": microsandbox.Mount.Named(msbVolName, microsandbox.MountOptions{}),
		}),
		microsandbox.WithPatches(msbPatches...),
		microsandbox.WithNetwork(netCfg),
		microsandbox.WithLabels(labels),
		microsandbox.WithReplace(),
	}
	proxyAddr := opts.OutboundProxyAddr
	if proxyAddr == "" {
		proxyAddr = m.cfg.OutboundProxyAddr
	}
	if proxyAddr != "" {
		sbOpts = append(sbOpts, microsandbox.WithProxy(microsandbox.HTTPConnectProxy(proxyAddr)))
	}
	if len(opts.Secrets) > 0 {
		entries := make([]microsandbox.SecretEntry, 0, len(opts.Secrets))
		for _, sec := range opts.Secrets {
			if strings.TrimSpace(sec.EnvVar) == "" || sec.Value == "" {
				continue
			}
			inhH := sec.InjectHeader
			entries = append(entries, microsandbox.Secret.Env(sec.EnvVar, sec.Value, microsandbox.SecretEnvOptions{
				Allow: sec.Allow,
				Substitution: microsandbox.SecretSubstitution{
					Headers: &inhH,
					Body:    sec.InjectBody,
				},
			}))
		}
		if len(entries) > 0 {
			sbOpts = append(sbOpts, microsandbox.WithInterceptTLS(), microsandbox.WithSecrets(entries...))
		}
	}

	sb, err := microsandbox.CreateSandbox(ctx, vmName, sbOpts...)
	if err != nil {
		return nil, fmt.Errorf("microsandbox.CreateSandbox(%s): %w", vmName, err)
	}

	// Ensure persistent workspace directories exist on the attached volume without shell interpolation.
	initOut, err := sb.Exec(ctx, "mkdir", []string{
		"-p",
		"/workspace/.home",
		"/workspace/.tmp",
		"/workspace/.ma/events/" + opts.SessionID,
		"/workspace/.ma/exec-log/" + opts.SessionID,
	})
	if err != nil || initOut.ExitCode() != 0 {
		_ = sb.Stop(context.Background())
		_ = sb.Close()
		_ = microsandbox.RemoveSandbox(context.Background(), vmName)
		stderr := ""
		if initOut != nil {
			stderr = initOut.Stderr()
		}
		return nil, fmt.Errorf("init persistent volume dirs: err=%v stderr=%s", err, stderr)
	}

	m.mu.Lock()
	m.vms[vmName] = &msbVMRecord{
		sb:        sb,
		name:      vmName,
		volumeRef: msbVolName,
		sessionID: opts.SessionID,
		labels:    labels,
	}
	m.mu.Unlock()

	return &contracts.SandboxInstance{
		InstanceRef: vmName,
		VolumeRef:   msbVolName,
		State:       "running",
	}, nil
}

type msbExecHandle struct {
	h         *microsandbox.ExecHandle
	doneCh    chan struct{}
	closeOnce sync.Once
	closeErr  error
	mu        sync.Mutex
	exitCode  int
	err       error
}

func (w *msbExecHandle) Wait(ctx context.Context) (int, error) {
	select {
	case <-w.doneCh:
		w.mu.Lock()
		code, err := w.exitCode, w.err
		w.mu.Unlock()
		return code, err
	case <-ctx.Done():
		return -1, ctx.Err()
	}
}

func (w *msbExecHandle) closeHandle() error {
	w.closeOnce.Do(func() {
		w.closeErr = w.h.Close()
	})
	return w.closeErr
}

func (w *msbExecHandle) Kill(ctx context.Context) error {
	select {
	case <-w.doneCh:
		return nil
	default:
	}
	err := w.h.Kill(ctx)
	select {
	case <-w.doneCh:
	case <-time.After(2 * time.Second):
	}
	return err
}

func (w *msbExecHandle) Close() error {
	select {
	case <-w.doneCh:
	default:
		_ = w.Kill(context.Background())
	}
	select {
	case <-w.doneCh:
		return w.closeHandle()
	default:
		// Recv is still active after the Kill wait timeout; the Recv goroutine defers closeHandle().
		return nil
	}
}

func (m *MicroSandboxProvider) ExecStream(ctx context.Context, instanceRef string, spec contracts.ExecStreamSpec, stdout, stderr io.Writer) (contracts.ExecHandle, error) {
	msbName := sanitizeSandboxName(instanceRef)
	m.mu.Lock()
	rec, ok := m.vms[msbName]
	if !ok {
		rec, ok = m.vms[instanceRef]
	}
	m.mu.Unlock()
	if !ok {
		return nil, ErrSandboxNotFound
	}

	var execOpts []microsandbox.ExecOption
	if spec.Cwd != "" {
		execOpts = append(execOpts, microsandbox.WithExecCwd(spec.Cwd))
	}
	if len(spec.Env) > 0 {
		execOpts = append(execOpts, microsandbox.WithExecEnv(spec.Env))
	}
	if len(spec.StdinData) > 0 {
		execOpts = append(execOpts, microsandbox.WithExecStdinPipe())
	}
	// Without this a command runs as the image's own user, which need not be root.
	if spec.User != "" {
		execOpts = append(execOpts, microsandbox.WithExecUser(spec.User))
	}

	h, err := rec.sb.ExecStream(ctx, spec.Cmd, spec.Args, execOpts...)
	if err != nil {
		return nil, err
	}
	if len(spec.StdinData) > 0 {
		sink := h.TakeStdin()
		if sink == nil {
			_ = h.Kill(context.Background())
			_ = h.Close()
			return nil, fmt.Errorf("microsandbox TakeStdin returned nil")
		}
		if _, err := sink.Write(spec.StdinData); err != nil {
			_ = sink.Close()
			_ = h.Kill(context.Background())
			_ = h.Close()
			return nil, err
		}
		if err := sink.Close(); err != nil {
			_ = h.Kill(context.Background())
			_ = h.Close()
			return nil, err
		}
	}

	wrap := &msbExecHandle{
		h:      h,
		doneCh: make(chan struct{}),
	}
	rec.handlesMu.Lock()
	rec.handles = append(rec.handles, wrap)
	rec.handlesMu.Unlock()

	go func() {
		defer func() {
			rec.handlesMu.Lock()
			for i, item := range rec.handles {
				if item == wrap {
					rec.handles[i] = rec.handles[len(rec.handles)-1]
					rec.handles[len(rec.handles)-1] = nil
					rec.handles = rec.handles[:len(rec.handles)-1]
					break
				}
			}
			rec.handlesMu.Unlock()
			_ = wrap.closeHandle()
			close(wrap.doneCh)
		}()
		exitCode := -1
		var finalErr error
		for {
			ev, rErr := h.Recv(context.Background())
			if rErr != nil {
				finalErr = rErr
				break
			}
			switch ev.Kind {
			case microsandbox.ExecEventStdout:
				if stdout != nil && len(ev.Data) > 0 {
					_, _ = stdout.Write(ev.Data)
				}
			case microsandbox.ExecEventStderr:
				if stderr != nil && len(ev.Data) > 0 {
					_, _ = stderr.Write(ev.Data)
				}
			case microsandbox.ExecEventExited:
				exitCode = ev.ExitCode
			case microsandbox.ExecEventFailed:
				if ev.Failure != nil {
					finalErr = fmt.Errorf("exec failed: %v", ev.Failure)
				} else {
					finalErr = errors.New("exec failed")
				}
			case microsandbox.ExecEventDone:
				goto done
			}
		}
	done:
		wrap.mu.Lock()
		wrap.exitCode = exitCode
		wrap.err = finalErr
		wrap.mu.Unlock()
	}()
	return wrap, nil
}

func (m *MicroSandboxProvider) Stop(ctx context.Context, instanceRef string) error {
	msbName := sanitizeSandboxName(instanceRef)
	m.mu.Lock()
	rec, ok := m.vms[msbName]
	if !ok {
		rec, ok = m.vms[instanceRef]
	}
	m.mu.Unlock()
	if ok {
		rec.handlesMu.Lock()
		handles := append([]*msbExecHandle(nil), rec.handles...)
		rec.handles = nil
		rec.handlesMu.Unlock()
		for _, h := range handles {
			_ = h.Kill(ctx)
			_ = h.Close()
		}
		err := rec.sb.Stop(ctx)
		m.mu.Lock()
		if m.vms[msbName] == rec {
			delete(m.vms, msbName)
		}
		if m.vms[instanceRef] == rec {
			delete(m.vms, instanceRef)
		}
		m.mu.Unlock()
		_ = rec.sb.Close()
		if err != nil && !isNotFoundError(err) {
			return err
		}
		return nil
	}

	sh, err := microsandbox.GetSandbox(ctx, msbName)
	if err != nil {
		if isNotFoundError(err) {
			return nil
		}
		return err
	}
	if err := sh.Stop(ctx); err != nil && !isNotFoundError(err) {
		return err
	}
	return nil
}

func (m *MicroSandboxProvider) Remove(ctx context.Context, instanceRef string) error {
	msbName := sanitizeSandboxName(instanceRef)
	_ = m.Stop(ctx, msbName)
	m.mu.Lock()
	delete(m.vms, msbName)
	delete(m.vms, instanceRef)
	m.mu.Unlock()
	err := microsandbox.RemoveSandbox(ctx, msbName)
	if err != nil && !isNotFoundError(err) {
		return err
	}
	return nil
}

func (m *MicroSandboxProvider) RemoveVolume(ctx context.Context, volumeRef string) error {
	volName := sanitizeSandboxName(volumeRef)
	err := microsandbox.RemoveVolume(ctx, volName)
	if err == nil || isNotFoundError(err) {
		return nil
	}
	var mErr *microsandbox.Error
	if errors.As(err, &mErr) && (mErr.Kind == microsandbox.ErrSandboxStillRunning || mErr.Kind == microsandbox.ErrInvalidConfig) {
		return fmt.Errorf("%w: %v", ErrVolumeInUse, err)
	}
	if strings.Contains(strings.ToLower(err.Error()), "in use") || strings.Contains(strings.ToLower(err.Error()), "attached") {
		return fmt.Errorf("%w: %v", ErrVolumeInUse, err)
	}
	return err
}

func (m *MicroSandboxProvider) Inspect(ctx context.Context, instanceRef string) (*contracts.SandboxInstance, error) {
	msbName := sanitizeSandboxName(instanceRef)
	sh, err := microsandbox.GetSandbox(ctx, msbName)
	if err != nil {
		if isNotFoundError(err) {
			return nil, ErrSandboxNotFound
		}
		return nil, err
	}
	volRef := ""
	if cfg, cfgErr := sh.Config(ctx); cfgErr == nil && cfg != nil {
		volRef = cfg.Spec.Labels["oac.volume_ref"]
	}
	return &contracts.SandboxInstance{
		InstanceRef: sh.Name(),
		VolumeRef:   volRef,
		State:       msbState(ctx, sh),
	}, nil
}

// msbState is the sandbox's status as the runtime reports it now, or "" when it cannot say.
func msbState(ctx context.Context, sh *microsandbox.Sandbox) string {
	status, err := sh.Status(ctx)
	if err != nil {
		return ""
	}
	return strings.ToLower(string(status))
}

func (m *MicroSandboxProvider) List(ctx context.Context) ([]ListedSandbox, error) {
	var out []ListedSandbox
	cursor := ""
	for {
		var page *microsandbox.SandboxPage
		var err error
		if cursor == "" {
			page, err = microsandbox.ListSandboxes(ctx)
		} else {
			page, err = microsandbox.ListSandboxesWith(ctx, microsandbox.WithListCursor(cursor))
		}
		if err != nil {
			return nil, err
		}
		for _, sh := range page.Sandboxes {
			var labels map[string]string
			if cfg, cfgErr := sh.Config(ctx); cfgErr == nil && cfg != nil {
				labels = maps.Clone(cfg.Spec.Labels)
			}
			sid := ""
			volRef := ""
			if labels != nil {
				sid = labels["oac.session_id"]
				volRef = labels["oac.volume_ref"]
			}
			if sid == "" && !strings.HasPrefix(sh.Name(), "oac-") {
				continue
			}
			out = append(out, ListedSandbox{
				InstanceRef: sh.Name(),
				VolumeRef:   volRef,
				State:       msbState(ctx, sh),
				Labels:      labels,
			})
		}
		if page.NextCursor == nil || *page.NextCursor == "" || len(page.Sandboxes) == 0 {
			break
		}
		cursor = *page.NextCursor
	}
	return out, nil
}
