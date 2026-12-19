package sandbox

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

type fakeVM struct {
	instanceRef string
	volumeRef   string
	sessionID   string
	state       string
	labels      map[string]string
	opts        contracts.SandboxCreateOptions
	rootDir     string
	workerFile  string
	policy      ParsedNetworkPolicy
	handles     []*localExecHandle
}

// FakeSandboxOptions configures FakeSandboxProvider for fast deterministic testing.
type FakeSandboxOptions struct {
	BaseDir    string
	Home       string // overrides the reported home
	NodeBinary string
	WorkerPath string // fallback host path for /opt/oac/worker.mjs if not staged via Patches
	StartKind  string

	BeforeCreate       func(ctx context.Context, opts contracts.SandboxCreateOptions) error
	BeforeExecStream   func(ctx context.Context, instanceRef string, spec contracts.ExecStreamSpec) error
	BeforeRemoveVolume func(ctx context.Context, volumeRef string) error
	CustomExecStream   func(ctx context.Context, vmState ListedSandbox, spec contracts.ExecStreamSpec, stdout, stderr io.Writer) (contracts.ExecHandle, error)
}

// FakeSandboxProvider implements an in-memory/local-FS L0 SandboxProvider supporting
// real Node worker subprocesses, persistent volumes, ExecLog directories, and fault injection.
type FakeSandboxProvider struct {
	mu       sync.Mutex
	baseDir  string
	ownsBase bool
	opts     FakeSandboxOptions
	volumes  map[string]string  // volumeRef -> host path
	vms      map[string]*fakeVM // instanceRef -> fakeVM
	byName   map[string]string  // sandboxName -> instanceRef
	history  []contracts.SandboxCreateOptions
}

var (
	_ contracts.SandboxProvider = (*FakeSandboxProvider)(nil)
	_ CapabilityProvider        = (*FakeSandboxProvider)(nil)
	_ ProviderNamer             = (*FakeSandboxProvider)(nil)
	_ VolumeEnsurer             = (*FakeSandboxProvider)(nil)
	_ SandboxLister             = (*FakeSandboxProvider)(nil)
)

func NewFakeSandboxProvider(opts FakeSandboxOptions) (*FakeSandboxProvider, error) {
	base := opts.BaseDir
	owns := false
	if base == "" {
		var err error
		base, err = os.MkdirTemp("", "oac-fake-sbx-*")
		if err != nil {
			return nil, err
		}
		owns = true
	}
	if err := os.MkdirAll(filepath.Join(base, "volumes"), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(base, "instances"), 0o755); err != nil {
		return nil, err
	}
	return &FakeSandboxProvider{
		baseDir:  base,
		ownsBase: owns,
		opts:     opts,
		volumes:  make(map[string]string),
		vms:      make(map[string]*fakeVM),
		byName:   make(map[string]string),
	}, nil
}

func chmodTreeWritable(root string) {
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o755)
		} else {
			_ = os.Chmod(p, 0o644)
		}
		return nil
	})
}

func (f *FakeSandboxProvider) Close() error {
	if f.ownsBase && f.baseDir != "" {
		chmodTreeWritable(f.baseDir)
		return os.RemoveAll(f.baseDir)
	}
	return nil
}

func (f *FakeSandboxProvider) Name() string { return "fake" }

// Home is the directory that holds the volumes, unless a test names another.
func (f *FakeSandboxProvider) Home(context.Context) (string, error) {
	if f.opts.Home != "" {
		return f.opts.Home, nil
	}
	return "fake:" + f.baseDir, nil
}

func (f *FakeSandboxProvider) Capabilities() Capabilities {
	return Capabilities{PersistentVolume: true}
}

func (f *FakeSandboxProvider) VolumePath(volumeRef string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p, ok := f.volumes[volumeRef]; ok {
		return p
	}
	return filepath.Join(f.baseDir, "volumes", sanitizePathSegment(volumeRef))
}

func (f *FakeSandboxProvider) CreateHistory() []contracts.SandboxCreateOptions {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]contracts.SandboxCreateOptions, len(f.history))
	copy(out, f.history)
	return out
}

// SeedOrphan adds a fake orphan VM record for Reconciler recovery tests.
func (f *FakeSandboxProvider) SeedOrphan(instanceRef, volumeRef, sessionID, state string, labels map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	volDir := filepath.Join(f.baseDir, "volumes", sanitizePathSegment(volumeRef))
	if err := os.MkdirAll(volDir, 0o755); err != nil {
		return err
	}
	f.volumes[volumeRef] = volDir
	instDir := filepath.Join(f.baseDir, "instances", sanitizePathSegment(instanceRef))
	if err := os.MkdirAll(instDir, 0o755); err != nil {
		return err
	}
	cpLabels := maps.Clone(labels)
	if cpLabels == nil {
		cpLabels = map[string]string{}
	}
	if sessionID != "" {
		cpLabels["oac.session_id"] = sessionID
	}
	f.vms[instanceRef] = &fakeVM{
		instanceRef: instanceRef,
		volumeRef:   volumeRef,
		sessionID:   sessionID,
		state:       state,
		labels:      cpLabels,
		rootDir:     instDir,
	}
	return nil
}

func (f *FakeSandboxProvider) EnsureVolume(_ context.Context, volumeRef string, _ uint32) error {
	if strings.TrimSpace(volumeRef) == "" {
		return fmt.Errorf("volumeRef is required")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	p := filepath.Join(f.baseDir, "volumes", sanitizePathSegment(volumeRef))
	if err := os.MkdirAll(p, 0o755); err != nil {
		return err
	}
	f.volumes[volumeRef] = p
	return nil
}

func (f *FakeSandboxProvider) Create(ctx context.Context, opts contracts.SandboxCreateOptions) (*contracts.SandboxInstance, error) {
	if f.opts.BeforeCreate != nil {
		if err := f.opts.BeforeCreate(ctx, opts); err != nil {
			return nil, err
		}
	}
	pol, err := ParseNetworkPolicy(opts.NetworkingJSON)
	if err != nil {
		return nil, err
	}
	volRef := opts.VolumeName
	if volRef == "" {
		volRef = "vol-" + opts.SessionID
	}
	if err := f.EnsureVolume(ctx, volRef, 0); err != nil {
		return nil, err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.history = append(f.history, opts)

	if existingRef, ok := f.byName[opts.SandboxName]; ok && opts.SandboxName != "" {
		if vm, exists := f.vms[existingRef]; exists {
			return &contracts.SandboxInstance{
				InstanceRef: vm.instanceRef,
				VolumeRef:   vm.volumeRef,
				State:       vm.state,
				StartKind:   f.opts.StartKind,
			}, nil
		}
	}

	instRef := opts.SandboxName
	if instRef == "" {
		instRef = fmt.Sprintf("fake-%s-g%d-a%d", opts.SessionID, opts.Generation, opts.Attempt)
	}
	volDir := f.volumes[volRef]
	instDir := filepath.Join(f.baseDir, "instances", sanitizePathSegment(instRef))
	chmodTreeWritable(instDir)
	_ = os.RemoveAll(instDir)
	if err := os.MkdirAll(filepath.Join(instDir, "tmp"), 0o755); err != nil {
		return nil, err
	}
	for _, sub := range []string{".home", ".tmp", ".ma/events/" + opts.SessionID, ".ma/exec-log/" + opts.SessionID} {
		if err := os.MkdirAll(filepath.Join(volDir, sub), 0o755); err != nil {
			return nil, err
		}
	}

	type deferredDirMode struct {
		path string
		mode os.FileMode
	}
	var deferredDirs []deferredDirMode
	workerFile := f.opts.WorkerPath
	for _, patch := range opts.Patches {
		cleanGuest := strings.TrimPrefix(filepath.ToSlash(patch.Path), "/")
		if cleanGuest == "" || slices.Contains(strings.Split(cleanGuest, "/"), "..") {
			continue
		}
		dst := filepath.Join(instDir, filepath.FromSlash(cleanGuest))
		switch patch.Kind {
		case contracts.PatchMkdir:
			mode := os.FileMode(patch.Mode)
			if mode == 0 {
				mode = 0o755
			}
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return nil, err
			}
			if mode != 0o755 {
				deferredDirs = append(deferredDirs, deferredDirMode{path: dst, mode: mode})
			}
		case contracts.PatchText:
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return nil, err
			}
			mode := os.FileMode(patch.Mode)
			if mode == 0 {
				mode = 0o644
			}
			data := []byte(patch.Content)
			if len(patch.RawBytes) > 0 {
				data = patch.RawBytes
			}
			if err := os.WriteFile(dst, data, mode); err != nil {
				return nil, err
			}
			if patch.Path == "/opt/oac/worker.mjs" {
				workerFile = dst
			}
		case contracts.PatchCopyFile:
			if patch.Src == "" {
				continue
			}
			data, rerr := os.ReadFile(patch.Src)
			if rerr != nil {
				return nil, fmt.Errorf("fake copy_file read %s: %w", patch.Src, rerr)
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
				return nil, err
			}
			mode := os.FileMode(patch.Mode)
			if mode == 0 {
				mode = 0o644
			}
			if err := os.WriteFile(dst, data, mode); err != nil {
				return nil, err
			}
		}
	}

	sort.Slice(deferredDirs, func(i, j int) bool {
		return len(deferredDirs[i].path) > len(deferredDirs[j].path)
	})
	for _, dd := range deferredDirs {
		if err := os.Chmod(dd.path, dd.mode); err != nil {
			return nil, err
		}
	}

	labels := maps.Clone(opts.Labels)
	if labels == nil {
		labels = make(map[string]string)
	}
	labels["oac.session_id"] = opts.SessionID
	labels["oac.generation"] = fmt.Sprintf("%d", opts.Generation)
	labels["oac.attempt"] = fmt.Sprintf("%d", opts.Attempt)
	labels["oac.volume_ref"] = volRef

	vm := &fakeVM{
		instanceRef: instRef,
		volumeRef:   volRef,
		sessionID:   opts.SessionID,
		state:       "running",
		labels:      labels,
		opts:        opts,
		rootDir:     instDir,
		workerFile:  workerFile,
		policy:      pol,
	}
	f.vms[instRef] = vm
	if opts.SandboxName != "" {
		f.byName[opts.SandboxName] = instRef
	}
	return &contracts.SandboxInstance{
		InstanceRef: vm.instanceRef,
		VolumeRef:   vm.volumeRef,
		State:       vm.state,
		StartKind:   f.opts.StartKind,
	}, nil
}

func (f *FakeSandboxProvider) ExecStream(ctx context.Context, instanceRef string, spec contracts.ExecStreamSpec, stdout, stderr io.Writer) (contracts.ExecHandle, error) {
	if f.opts.BeforeExecStream != nil {
		if err := f.opts.BeforeExecStream(ctx, instanceRef, spec); err != nil {
			return nil, err
		}
	}

	f.mu.Lock()
	vm, ok := f.vms[instanceRef]
	if !ok || vm.state == "stopped" {
		f.mu.Unlock()
		return nil, ErrSandboxNotFound
	}
	snap := ListedSandbox{
		InstanceRef: vm.instanceRef,
		VolumeRef:   vm.volumeRef,
		State:       vm.state,
		Labels:      maps.Clone(vm.labels),
	}
	volDir := f.volumes[vm.volumeRef]
	sessID := vm.sessionID
	workerFile := vm.workerFile
	instDir := vm.rootDir
	f.mu.Unlock()

	if f.opts.CustomExecStream != nil {
		return f.opts.CustomExecStream(ctx, snap, spec, stdout, stderr)
	}

	cmdName := spec.Cmd
	if cmdName == "node" && f.opts.NodeBinary != "" {
		cmdName = f.opts.NodeBinary
	} else if cmdName == "node" {
		if resolved, err := resolveHostNode(); err == nil {
			cmdName = resolved
		}
	}

	args := make([]string, len(spec.Args))
	copy(args, spec.Args)
	eventsDir := filepath.Join(volDir, ".ma", "events", sessID)
	homeDir := filepath.Join(volDir, ".home")
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "/opt/oac/worker.mjs":
			if workerFile != "" {
				args[i] = workerFile
			}
		case "/workspace":
			args[i] = volDir
		case "/root":
			args[i] = homeDir
		case "/mnt/session/events":
			args[i] = eventsDir
		}
	}

	cmd := exec.Command(cmdName, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if spec.Cwd == "/workspace" || spec.Cwd == "" {
		cmd.Dir = volDir
	} else {
		cmd.Dir = spec.Cwd
	}

	env := make([]string, 0, len(os.Environ())+len(spec.Env)+4)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "PATH=") && filepath.IsAbs(cmdName) {
			env = append(env, "PATH="+filepath.Dir(cmdName)+string(os.PathListSeparator)+strings.TrimPrefix(kv, "PATH="))
			continue
		}
		env = append(env, kv)
	}
	for _, sec := range vm.opts.Secrets {
		if strings.TrimSpace(sec.EnvVar) != "" {
			env = append(env, sec.EnvVar+"=OAC_SECRET_PLACEHOLDER_"+sec.EnvVar)
		}
	}
	env = append(env, "HOME="+homeDir, "TMPDIR="+filepath.Join(instDir, "tmp"), "OAC_FAKE_ROOTFS="+instDir)
	for k, v := range spec.Env {
		// The sandbox's own directories are this session's on the host, as in args.
		switch v {
		case "/workspace":
			v = volDir
		case "/root":
			v = homeDir
		}
		env = append(env, k+"="+v)
	}
	cmd.Env = env

	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if stdout != nil {
		cmd.Stdout = stdout
	} else {
		cmd.Stdout = io.Discard
	}
	if stderr != nil {
		cmd.Stderr = stderr
	} else {
		cmd.Stderr = io.Discard
	}

	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		return nil, err
	}
	if len(spec.StdinData) > 0 {
		if _, err := stdinPipe.Write(spec.StdinData); err != nil {
			_ = stdinPipe.Close()
			if cmd.Process != nil {
				_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			}
			_ = cmd.Wait()
			return nil, err
		}
	}
	_ = stdinPipe.Close()

	h := &localExecHandle{
		cmd:  cmd,
		done: make(chan struct{}),
	}
	f.mu.Lock()
	if curVM, ok := f.vms[instanceRef]; ok {
		curVM.handles = append(curVM.handles, h)
	}
	f.mu.Unlock()

	go func() {
		h.waitErr = cmd.Wait()
		if cmd.ProcessState != nil {
			h.exitCode = cmd.ProcessState.ExitCode()
			// As with the other providers, the status a command exits with is no error.
			if cmd.ProcessState.Exited() {
				h.waitErr = nil
			}
		}
		close(h.done)
	}()
	return h, nil
}

type localExecHandle struct {
	cmd      *exec.Cmd
	done     chan struct{}
	waitErr  error
	exitCode int
}

func (h *localExecHandle) Wait(ctx context.Context) (int, error) {
	select {
	case <-h.done:
		return h.exitCode, h.waitErr
	case <-ctx.Done():
		return -1, ctx.Err()
	}
}

func (h *localExecHandle) Kill(_ context.Context) error {
	if h.cmd.Process != nil {
		// Kill full process group (-pgid) so child tool commands are cleaned up too.
		_ = syscall.Kill(-h.cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-h.done:
			return nil
		case <-time.After(150 * time.Millisecond):
			_ = syscall.Kill(-h.cmd.Process.Pid, syscall.SIGKILL)
		}
	}
	<-h.done
	return nil
}

func (h *localExecHandle) Close() error {
	return nil
}

func (f *FakeSandboxProvider) Stop(ctx context.Context, instanceRef string) error {
	f.mu.Lock()
	var handles []*localExecHandle
	if vm, ok := f.vms[instanceRef]; ok {
		vm.state = "stopped"
		handles = append(handles, vm.handles...)
		vm.handles = nil
	}
	f.mu.Unlock()
	for _, h := range handles {
		_ = h.Kill(ctx)
	}
	return nil
}

func (f *FakeSandboxProvider) Remove(ctx context.Context, instanceRef string) error {
	_ = f.Stop(ctx, instanceRef)
	f.mu.Lock()
	defer f.mu.Unlock()
	if vm, ok := f.vms[instanceRef]; ok {
		chmodTreeWritable(vm.rootDir)
		_ = os.RemoveAll(vm.rootDir)
		delete(f.byName, vm.opts.SandboxName)
		delete(f.vms, instanceRef)
	}
	return nil
}

func (f *FakeSandboxProvider) RemoveVolume(ctx context.Context, volumeRef string) error {
	if f.opts.BeforeRemoveVolume != nil {
		if err := f.opts.BeforeRemoveVolume(ctx, volumeRef); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, vm := range f.vms {
		if vm.volumeRef == volumeRef {
			return fmt.Errorf("%w: %s still held by %s", ErrVolumeInUse, volumeRef, vm.instanceRef)
		}
	}
	if p, ok := f.volumes[volumeRef]; ok {
		_ = os.RemoveAll(p)
		delete(f.volumes, volumeRef)
	} else {
		_ = os.RemoveAll(filepath.Join(f.baseDir, "volumes", sanitizePathSegment(volumeRef)))
	}
	return nil
}

func (f *FakeSandboxProvider) Inspect(_ context.Context, instanceRef string) (*contracts.SandboxInstance, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	vm, ok := f.vms[instanceRef]
	if !ok {
		return nil, ErrSandboxNotFound
	}
	return &contracts.SandboxInstance{
		InstanceRef: vm.instanceRef,
		VolumeRef:   vm.volumeRef,
		State:       vm.state,
	}, nil
}

func (f *FakeSandboxProvider) List(_ context.Context) ([]ListedSandbox, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]ListedSandbox, 0, len(f.vms))
	for _, vm := range f.vms {
		out = append(out, ListedSandbox{
			InstanceRef: vm.instanceRef,
			VolumeRef:   vm.volumeRef,
			State:       vm.state,
			Labels:      maps.Clone(vm.labels),
		})
	}
	return out, nil
}

func sanitizePathSegment(s string) string {
	r := strings.NewReplacer("/", "_", "\\", "_", "..", "_", " ", "_")
	out := r.Replace(s)
	if out == "" {
		return "empty"
	}
	return out
}

func resolveHostNode() (string, error) {
	if env := strings.TrimSpace(os.Getenv("OAC_NODE_BIN")); env != "" {
		return env, nil
	}
	if p, err := exec.LookPath("node"); err == nil {
		return p, nil
	}
	return "", errors.New("node binary not found")
}
