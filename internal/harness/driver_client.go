package harness

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
)

// ErrCoTenantProcessKilled is returned to innocent co-tenant scopes when a shared
// DriverProcess is killed because a peer poison-pill timed out on cancel or died.
var ErrCoTenantProcessKilled = errors.New("shared harness driver process terminated due to peer failure")

// ErrDriverProcessExited is returned when the underlying harness DriverProcess exits or
// is terminated by the liveness watchdog while a drive turn is running.
var ErrDriverProcessExited = errors.New("harness driver process exited")

const (
	defaultCancelTimeout = 2 * time.Second
	defaultPingInterval  = 15 * time.Second
	defaultDeadAfter     = 60 * time.Second
)

// HostCallbacks supplies the store/registry/preview bindings invoked by reverse JSON-RPC
// calls from Driver or AnswerPool child processes.
type HostCallbacks struct {
	Log                     contracts.SessionLog
	Agents                  contracts.AgentConfigs
	Skills                  contracts.SkillRegistry
	Previews                contracts.PreviewChannel
	GroupOf                 func(ctx context.Context, sessionID string) (string, error)
	SessionSystemSuffix     func(ctx context.Context, sessionID string) string
	ResolveMCPHeaders       func(ctx context.Context, sessionID, serverURL string) (map[string]string, error)
	SessionNetworking       func(ctx context.Context, sessionID string) (contracts.RawJSON, error)
	ReadFileText            func(ctx context.Context, groupID, fileID string) (string, error)
	FindOrAttachSessionFile func(ctx context.Context, groupID, sessionID, mountPath, mimeType string, data []byte) (any, error)
	VerifyMainLease         func(ctx context.Context, ref contracts.ThreadRef, ownership contracts.Ownership) (bool, error)
	ReviewSafetyEvents      func(ctx context.Context, groupID, sessionID string, events []contracts.NewEvent) ([]contracts.NewEvent, error)
	SafetyActive            func() bool
	// SandboxOps serves runner.sandbox.op and runner.sandbox.cancelOp for a build that declares
	// the sandbox_ops.v1 capability; Doorbell wakes a runner.sandbox.op wait.
	SandboxOps SandboxOpStore
	Doorbell   contracts.Doorbell
}

// ScopeBinding ties a drive scope_id to its fenced session/thread/group ownership.
type scopeRefusalTracker struct {
	mu      sync.Mutex
	threads map[string]bool
}

type ScopeBinding struct {
	ScopeID     string
	GroupID     string
	Ref         contracts.ThreadRef
	Ownership   contracts.Ownership
	Traceparent string
	// Capabilities are the build's declared capabilities, so the host can gate the methods a
	// capability guards (such as runner.sandbox.* for sandbox_ops.v1) to the builds that declare it.
	Capabilities []string
	refusal      *scopeRefusalTracker

	model, thinkingLevel string
}

// SandboxOpStore is the runner's half of the sandbox_ops.v1 channel: enqueue or re-attach to an
// operation, poll it, and cancel it. It is a subset of *store.MySQLSessionLog.
type SandboxOpStore interface {
	AcquireSandboxOp(ctx context.Context, ref contracts.ThreadRef, ownership *contracts.Ownership, req store.SandboxOpRequest) (store.SandboxOpAcquire, error)
	ReadSandboxOp(ctx context.Context, opID string) (*store.SandboxOp, error)
	CancelSandboxOp(ctx context.Context, ref contracts.ThreadRef, ownership *contracts.Ownership, toolUseID string, seq int) error
}

func (s *ScopeBinding) markThreadRefused(threadID string) {
	if s == nil || s.refusal == nil {
		return
	}
	s.refusal.mu.Lock()
	defer s.refusal.mu.Unlock()
	if s.refusal.threads == nil {
		s.refusal.threads = make(map[string]bool)
	}
	s.refusal.threads[threadID] = true
}

func (s *ScopeBinding) hasThreadRefused(threadID string) bool {
	if s == nil || s.refusal == nil {
		return false
	}
	s.refusal.mu.Lock()
	defer s.refusal.mu.Unlock()
	return s.refusal.threads[threadID]
}

func (s *ScopeBinding) consumeThreadRefused(threadID string) bool {
	if s == nil || s.refusal == nil {
		return false
	}
	s.refusal.mu.Lock()
	defer s.refusal.mu.Unlock()
	if s.refusal.threads == nil || !s.refusal.threads[threadID] {
		return false
	}
	delete(s.refusal.threads, threadID)
	return true
}

type jsonRPCWireError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *jsonRPCWireError) Error() string {
	return e.Message
}

func (e *jsonRPCWireError) IsOwnershipLost() bool {
	if e == nil || len(e.Data) == 0 {
		return false
	}
	var d struct {
		Name string `json:"name"`
	}
	return json.Unmarshal(e.Data, &d) == nil && d.Name == "OwnershipLostError"
}

// stdioPeer is a thread-safe bidirectional line-delimited JSON-RPC 2.0 transport over stdio.
type stdioPeer struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	writeMu sync.Mutex

	nextID         atomic.Int64
	lastActivityNs atomic.Int64
	mu             sync.Mutex
	pend           map[string]chan rpcReply
	closed         chan struct{}
	closeE         error

	handler func(ctx context.Context, method string, params contracts.RawJSON) (any, error)
}

type rpcReply struct {
	result contracts.RawJSON
	err    *jsonRPCWireError
}

// HandshakeError says why a driver's answer to ping does not match its manifest entry.
type HandshakeError struct{ Reason string }

func (e *HandshakeError) Error() string { return e.Reason }

// checkPing compares a driver's answer to ping with its build's declaration: the driver
// must speak the build's protocol and confirm every capability the build declares. What
// it offers beyond that is not used.
func checkPing(decl contracts.HarnessDeclaration, res contracts.PingResult) error {
	if res.Protocol == 0 {
		return &HandshakeError{Reason: "the driver's answer to ping does not say which protocol it speaks"}
	}
	if res.Protocol != decl.Protocol {
		return &HandshakeError{Reason: fmt.Sprintf("the driver speaks protocol %d, and the manifest says %d", res.Protocol, decl.Protocol)}
	}
	var unconfirmed []string
	for _, c := range decl.Capabilities {
		if !slices.Contains(res.Capabilities, c) {
			unconfirmed = append(unconfirmed, c)
		}
	}
	if len(unconfirmed) > 0 {
		return &HandshakeError{Reason: fmt.Sprintf("the driver does not confirm %s, which the manifest declares", strings.Join(unconfirmed, ", "))}
	}
	return nil
}

// startPeer starts a build's driver and checks its handshake. A build whose files changed
// or whose driver does not match its declaration is made unavailable.
func (r *Registry) startPeer(ctx context.Context, decl contracts.HarnessDeclaration, env []string, handler func(context.Context, string, contracts.RawJSON) (any, error)) (*stdioPeer, error) {
	if decl.DriverDir != "" {
		if got, err := DirDigest(decl.DriverDir); err != nil || got != decl.DriverDigest {
			reason := fmt.Sprintf("the files under %s have changed since the server started", decl.DriverDir)
			if err != nil {
				reason = err.Error()
			}
			r.Disable(decl, reason)
			return nil, &HandshakeError{Reason: reason}
		}
	}
	peer, res, err := spawnStdioPeer(ctx, decl.DriverCommand, env, handler)
	if err != nil {
		return nil, err
	}
	if err := checkPing(decl, res); err != nil {
		_ = peer.Kill()
		r.Disable(decl, err.Error())
		return nil, err
	}
	return peer, nil
}

// Probe starts the driver of every available build once, checks its handshake, and stops
// it. A build that fails is made unavailable with the reason.
func (r *Registry) Probe(ctx context.Context, env []string) {
	for _, decl := range r.Available() {
		peer, err := r.startPeer(ctx, decl, env, func(context.Context, string, contracts.RawJSON) (any, error) {
			return nil, &store.OwnershipLostError{Detail: "a probe serves no callbacks"}
		})
		if err != nil {
			r.Disable(decl, err.Error())
			continue
		}
		_ = peer.Kill()
	}
}

func spawnStdioPeer(ctx context.Context, argv []string, env []string, handler func(context.Context, string, contracts.RawJSON) (any, error)) (*stdioPeer, contracts.PingResult, error) {
	var res contracts.PingResult
	if len(argv) == 0 || argv[0] == "" {
		return nil, res, fmt.Errorf("empty stdio driver command")
	}
	cmd := exec.Command(argv[0], argv[1:]...)
	if len(env) > 0 {
		cmd.Env = env
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, res, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, res, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, res, err
	}
	if err := cmd.Start(); err != nil {
		return nil, res, err
	}

	p := &stdioPeer{
		cmd:     cmd,
		stdin:   stdin,
		pend:    make(map[string]chan rpcReply),
		closed:  make(chan struct{}),
		handler: handler,
	}
	p.lastActivityNs.Store(time.Now().UnixNano())

	go io.Copy(io.Discard, stderr)
	go p.readLoop(stdout)

	// The handshake: the driver says which protocol it speaks and what it can do.
	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := p.Call(pingCtx, "ping", contracts.PingParams{Protocol: contracts.HarnessProtocolVersion}, &res); err != nil {
		_ = p.Kill()
		return nil, res, fmt.Errorf("harness driver ping failed: %w", err)
	}
	return p, res, nil
}

func (p *stdioPeer) readLoop(r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var frame struct {
			JSONRPC string            `json:"jsonrpc"`
			ID      json.RawMessage   `json:"id,omitempty"`
			Method  string            `json:"method,omitempty"`
			Params  json.RawMessage   `json:"params,omitempty"`
			Result  json.RawMessage   `json:"result,omitempty"`
			Error   *jsonRPCWireError `json:"error,omitempty"`
		}
		if err := json.Unmarshal(line, &frame); err != nil {
			continue
		}
		p.lastActivityNs.Store(time.Now().UnixNano())
		if frame.Method != "" {
			go p.serveIncoming(frame.ID, frame.Method, contracts.RawJSON(frame.Params))
			continue
		}
		if len(frame.ID) > 0 {
			idKey := string(frame.ID)
			p.mu.Lock()
			ch := p.pend[idKey]
			delete(p.pend, idKey)
			p.mu.Unlock()
			if ch != nil {
				ch <- rpcReply{result: contracts.RawJSON(frame.Result), err: frame.Error}
			}
		}
	}
	err := sc.Err()
	waitErr := p.cmd.Wait()
	if err == nil {
		if waitErr != nil {
			err = waitErr
		} else {
			err = io.EOF
		}
	}
	p.failAll(err)
}

func (p *stdioPeer) failAll(err error) {
	p.mu.Lock()
	select {
	case <-p.closed:
		p.mu.Unlock()
		return
	default:
		p.closeE = err
		close(p.closed)
	}
	pend := p.pend
	p.pend = make(map[string]chan rpcReply)
	p.mu.Unlock()

	for _, ch := range pend {
		ch <- rpcReply{err: &jsonRPCWireError{Code: -32099, Message: fmt.Sprintf("driver process exited: %v", err)}}
	}
}

func (p *stdioPeer) serveIncoming(rawID json.RawMessage, method string, params contracts.RawJSON) {
	if len(rawID) == 0 || string(rawID) == "null" {
		if p.handler != nil {
			_, _ = p.handler(context.Background(), method, params)
		}
		return
	}
	var resp struct {
		JSONRPC string                  `json:"jsonrpc"`
		ID      json.RawMessage         `json:"id"`
		Result  any                     `json:"result,omitempty"`
		Error   *contracts.JSONRPCError `json:"error,omitempty"`
	}
	resp.JSONRPC = "2.0"
	resp.ID = rawID
	if p.handler == nil {
		resp.Error = &contracts.JSONRPCError{Code: contracts.JSONRPCMethodNotFound, Message: "no handler registered"}
	} else {
		res, err := p.handler(context.Background(), method, params)
		if err != nil {
			resp.Error = store.EncodeJSONRPCError(err)
		} else {
			if res == nil {
				res = map[string]any{}
			}
			resp.Result = res
		}
	}
	_ = p.sendFrame(resp)
}

func (p *stdioPeer) sendFrame(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, err = p.stdin.Write(b)
	return err
}

func (p *stdioPeer) Call(ctx context.Context, method string, params any, out any) error {
	idNum := p.nextID.Add(1)
	idStr := fmt.Sprintf("\"go_%d\"", idNum)
	ch := make(chan rpcReply, 1)

	p.mu.Lock()
	select {
	case <-p.closed:
		err := p.closeE
		p.mu.Unlock()
		return fmt.Errorf("driver process closed: %w", err)
	default:
		p.pend[idStr] = ch
	}
	p.mu.Unlock()

	req := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Method  string          `json:"method"`
		Params  any             `json:"params,omitempty"`
	}{
		JSONRPC: "2.0",
		ID:      json.RawMessage(idStr),
		Method:  method,
		Params:  params,
	}
	if err := p.sendFrame(req); err != nil {
		p.mu.Lock()
		delete(p.pend, idStr)
		p.mu.Unlock()
		return err
	}

	select {
	case rep := <-ch:
		if rep.err != nil {
			return decodeHarnessRPCError(rep.err)
		}
		if out != nil && len(rep.result) > 0 && string(rep.result) != "null" {
			return json.Unmarshal(rep.result, out)
		}
		return nil
	case <-ctx.Done():
		p.mu.Lock()
		delete(p.pend, idStr)
		p.mu.Unlock()
		return ctx.Err()
	}
}

func (p *stdioPeer) IsClosed() bool {
	select {
	case <-p.closed:
		return true
	default:
		return false
	}
}

func (p *stdioPeer) Kill() error {
	_ = p.stdin.Close()
	if p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	return nil
}

// DriverProcess wraps one running harness driver child process multiplexing scopes.
type DriverProcess struct {
	decl      contracts.HarnessDeclaration
	callbacks HostCallbacks
	peer      *stdioPeer
	ringCh    chan contracts.Ring

	mu         sync.Mutex
	scopes     map[string]*scopeEntry
	culpritID  string
	killedPeer bool
}

type scopeEntry struct {
	binding   ScopeBinding
	doneCh    chan struct{}
	cancelErr error
}

func (p *DriverPool) spawn(ctx context.Context, decl contracts.HarnessDeclaration) (*DriverProcess, error) {
	dp := &DriverProcess{
		decl:      decl,
		callbacks: p.callbacks,
		ringCh:    make(chan contracts.Ring, 256),
		scopes:    make(map[string]*scopeEntry),
	}
	peer, err := p.registry.startPeer(ctx, decl, p.env, dp.handleCallback)
	if err != nil {
		return nil, err
	}
	pingInterval, deadAfter := p.pingInterval, p.deadAfter
	dp.peer = peer
	go dp.watchExit()
	go dp.ringLoop()
	if pingInterval > 0 && deadAfter > 0 {
		go dp.livenessLoop(pingInterval, deadAfter)
	}
	return dp, nil
}

func (d *DriverProcess) watchExit() {
	<-d.peer.closed
	d.mu.Lock()
	d.killedPeer = true
	d.mu.Unlock()
}

func (d *DriverProcess) livenessLoop(pingInterval, deadAfter time.Duration) {
	ticker := time.NewTicker(pingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-d.peer.closed:
			return
		case <-ticker.C:
			last := time.Unix(0, d.peer.lastActivityNs.Load())
			if time.Since(last) > deadAfter {
				d.mu.Lock()
				d.killedPeer = true
				d.mu.Unlock()
				_ = d.peer.Kill()
				return
			}
			pingTimeout := pingInterval
			if half := deadAfter / 2; half > 0 && half < pingTimeout {
				pingTimeout = half
			}
			pCtx, cancel := context.WithTimeout(context.Background(), pingTimeout)
			_ = d.peer.Call(pCtx, "ping", contracts.PingParams{Protocol: contracts.HarnessProtocolVersion}, nil)
			cancel()
			lastAfter := time.Unix(0, d.peer.lastActivityNs.Load())
			if time.Since(lastAfter) > deadAfter {
				d.mu.Lock()
				d.killedPeer = true
				d.mu.Unlock()
				_ = d.peer.Kill()
				return
			}
		}
	}
}

func (d *DriverProcess) IsAlive() bool {
	return !d.peer.IsClosed()
}

func (d *DriverProcess) Close() error {
	return d.peer.Kill()
}

// Drive executes one fenced drive turn on the child DriverProcess.
// If a co-tenant scope killed the shared process (e.g. hang on cancel), innocent scopes receive ErrCoTenantProcessKilled.
func (d *DriverProcess) Drive(ctx context.Context, binding ScopeBinding, params contracts.DriveParams) (contracts.DriveResult, error) {
	binding.model = telemetry.ScrubSecrets(params.LLM.Model)
	binding.thinkingLevel = telemetry.ScrubSecrets(cmp.Or(params.LLM.ThinkingLevel, "off"))
	ent := &scopeEntry{binding: binding, doneCh: make(chan struct{})}
	d.mu.Lock()
	if d.peer.IsClosed() {
		d.mu.Unlock()
		return contracts.DriveResult{}, ErrCoTenantProcessKilled
	}
	d.scopes[binding.ScopeID] = ent
	d.mu.Unlock()

	defer func() {
		d.mu.Lock()
		delete(d.scopes, binding.ScopeID)
		close(ent.doneCh)
		d.mu.Unlock()
	}()

	var res contracts.DriveResult
	err := d.peer.Call(ctx, "drive", params, &res)
	if err != nil {
		d.mu.Lock()
		culprit := d.culpritID
		killed := d.killedPeer
		cErr := ent.cancelErr
		d.mu.Unlock()
		if cErr != nil {
			return contracts.DriveResult{}, cErr
		}
		if killed && culprit != "" && culprit != binding.ScopeID {
			return contracts.DriveResult{}, ErrCoTenantProcessKilled
		}
		if d.peer.IsClosed() {
			return contracts.DriveResult{}, fmt.Errorf("%w: %v", ErrDriverProcessExited, err)
		}
		return contracts.DriveResult{}, err
	}
	return res, nil
}

// Cancel notifies the DriverProcess to preempt scopeID immediately; if cancel hangs >2s,
// kills the child process and marks only scopeID as the culprit so co-tenant scopes recover cleanly.
func (d *DriverProcess) Cancel(ctx context.Context, scopeID, reason string) error {
	cCtx, cancel := context.WithTimeout(ctx, defaultCancelTimeout)
	defer cancel()
	err := d.peer.Call(cCtx, "cancel", contracts.CancelParams{ScopeID: scopeID, Reason: reason}, nil)
	if err != nil {
		d.mu.Lock()
		if d.culpritID == "" {
			d.culpritID = scopeID
		}
		if ent, ok := d.scopes[scopeID]; ok && ent.cancelErr == nil {
			ent.cancelErr = fmt.Errorf("harness cancel failed for %s: %w", scopeID, err)
		}
		d.killedPeer = true
		d.mu.Unlock()
		_ = d.peer.Kill()
		return err
	}
	return nil
}

func (d *DriverProcess) ringLoop() {
	for {
		select {
		case <-d.peer.closed:
			return
		case ring := <-d.ringCh:
			d.mu.Lock()
			var targets []string
			for id, s := range d.scopes {
				if ring.SessionID == "" || s.binding.Ref.SessionID == ring.SessionID {
					targets = append(targets, id)
				}
			}
			d.mu.Unlock()
			for _, scopeID := range targets {
				rCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				_ = d.peer.Call(rCtx, "ring", contracts.RingParams{ScopeID: scopeID, Ring: ring}, nil)
				cancel()
			}
		}
	}
}

func (d *DriverProcess) Ring(_ context.Context, ring contracts.Ring) error {
	d.mu.Lock()
	hasTarget := !d.peer.IsClosed()
	if hasTarget {
		hasTarget = false
		for _, s := range d.scopes {
			if ring.SessionID == "" || s.binding.Ref.SessionID == ring.SessionID {
				hasTarget = true
				break
			}
		}
	}
	d.mu.Unlock()
	if !hasTarget {
		return nil
	}
	select {
	case d.ringCh <- ring:
	default:
		select {
		case <-d.ringCh:
		default:
		}
		select {
		case d.ringCh <- contracts.Ring{}:
		default:
		}
	}
	return nil
}

func (d *DriverProcess) ActiveScopeCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.scopes)
}

func (d *DriverProcess) scopeFor(scopeID string) (ScopeBinding, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	ent, ok := d.scopes[scopeID]
	if !ok {
		return ScopeBinding{}, false
	}
	if ent.binding.refusal == nil {
		ent.binding.refusal = &scopeRefusalTracker{}
	}
	return ent.binding, true
}

func (d *DriverProcess) handleCallback(ctx context.Context, method string, rawParams contracts.RawJSON) (any, error) {
	if !strings.HasPrefix(method, "runner.") {
		return nil, &store.OwnershipLostError{Detail: "driver process may only invoke runner.* methods"}
	}
	var base struct {
		ScopeID string `json:"scope_id"`
	}
	_ = json.Unmarshal(rawParams, &base)
	var scopePtr *ScopeBinding
	if base.ScopeID != "" {
		if sb, ok := d.scopeFor(base.ScopeID); ok {
			scopePtr = &sb
		}
	}
	if scopePtr == nil {
		return nil, &store.OwnershipLostError{Detail: "invalid or inactive scope_id"}
	}
	if scopePtr.Traceparent != "" {
		if sc, ok := telemetry.ParseTraceparent(scopePtr.Traceparent); ok {
			ctx = telemetry.ContextWithSpanContext(ctx, sc)
		}
	}
	return dispatchHostCallback(ctx, d.callbacks, scopePtr, method, rawParams)
}

// DriverPool manages shared and quarantined DriverProcesses per harness declaration.
type DriverPool struct {
	registry     *Registry
	callbacks    HostCallbacks
	env          []string
	pingInterval time.Duration
	deadAfter    time.Duration

	mu          sync.Mutex
	shared      map[string]*DriverProcess
	quarantined map[string]*DriverProcess // keyed by sessionID when isolated
}

func NewDriverPool(registry *Registry, callbacks HostCallbacks, env []string) *DriverPool {
	return &DriverPool{
		registry:     registry,
		callbacks:    callbacks,
		env:          env,
		pingInterval: defaultPingInterval,
		deadAfter:    defaultDeadAfter,
		shared:       make(map[string]*DriverProcess),
		quarantined:  make(map[string]*DriverProcess),
	}
}

// SetLiveness overrides the periodic ping interval and inactivity kill threshold for spawned drivers.
func (p *DriverPool) SetLiveness(pingInterval, deadAfter time.Duration) {
	p.mu.Lock()
	p.pingInterval = pingInterval
	p.deadAfter = deadAfter
	p.mu.Unlock()
}

func (p *DriverPool) Acquire(ctx context.Context, decl contracts.HarnessDeclaration, sessionID string, isolate bool) (*DriverProcess, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if isolate {
		if dp, ok := p.quarantined[sessionID]; ok && dp.IsAlive() {
			return dp, nil
		}
		dp, err := p.spawn(ctx, decl)
		if err != nil {
			return nil, err
		}
		p.quarantined[sessionID] = dp
		return dp, nil
	}
	k := buildKey(decl)
	if dp, ok := p.shared[k]; ok && dp.IsAlive() {
		return dp, nil
	}
	dp, err := p.spawn(ctx, decl)
	if err != nil {
		return nil, err
	}
	p.shared[k] = dp
	return dp, nil
}

// Warmup starts the shared driver of every available build, so that the first turn does
// not wait for it and a driver that does not start or does not match its declaration is
// found at once. Such a build is made unavailable with the reason.
func (p *DriverPool) Warmup(ctx context.Context) {
	for _, decl := range p.registry.Available() {
		if _, err := p.Acquire(ctx, decl, "", false); err != nil {
			p.registry.Disable(decl, err.Error())
		}
	}
}

func (p *DriverPool) BroadcastRing(ctx context.Context, ring contracts.Ring) {
	p.mu.Lock()
	procs := make([]*DriverProcess, 0, len(p.shared)+len(p.quarantined))
	for _, dp := range p.shared {
		if dp.IsAlive() {
			procs = append(procs, dp)
		}
	}
	for _, dp := range p.quarantined {
		if dp.IsAlive() {
			procs = append(procs, dp)
		}
	}
	p.mu.Unlock()
	for _, dp := range procs {
		_ = dp.Ring(ctx, ring)
	}
}

func (p *DriverPool) ReleaseQuarantine(sessionID string) {
	p.mu.Lock()
	dp, ok := p.quarantined[sessionID]
	if ok {
		delete(p.quarantined, sessionID)
	}
	p.mu.Unlock()
	if ok && dp != nil && dp.ActiveScopeCount() == 0 {
		_ = dp.Close()
	}
}

func (p *DriverPool) CloseAll() {
	p.mu.Lock()
	procs := make([]*DriverProcess, 0, len(p.shared)+len(p.quarantined))
	for k, dp := range p.shared {
		procs = append(procs, dp)
		delete(p.shared, k)
	}
	for k, dp := range p.quarantined {
		procs = append(procs, dp)
		delete(p.quarantined, k)
	}
	p.mu.Unlock()
	for _, dp := range procs {
		_ = dp.Close()
	}
}

// AnswerPool manages a stateless harness helper process handling SubmitCustomToolResult.
type AnswerPool struct {
	registry  *Registry
	callbacks HostCallbacks
	env       []string

	mu              sync.Mutex
	peers           map[string]*stdioPeer
	allowedSessions map[string]int
}

func NewAnswerPool(registry *Registry, callbacks HostCallbacks, env []string) *AnswerPool {
	return &AnswerPool{
		registry:        registry,
		callbacks:       callbacks,
		env:             env,
		peers:           make(map[string]*stdioPeer),
		allowedSessions: make(map[string]int),
	}
}

func (a *AnswerPool) getPeer(ctx context.Context, decl contracts.HarnessDeclaration) (*stdioPeer, error) {
	k := buildKey(decl)
	a.mu.Lock()
	peer := a.peers[k]
	a.mu.Unlock()
	if peer != nil && !peer.IsClosed() {
		return peer, nil
	}

	newPeer, err := a.registry.startPeer(ctx, decl, a.env, func(cbCtx context.Context, method string, params contracts.RawJSON) (any, error) {
		var probe struct {
			SessionID string              `json:"sessionId"`
			Ref       contracts.ThreadRef `json:"ref"`
		}
		_ = json.Unmarshal(params, &probe)
		if probe.SessionID != "" && probe.Ref.SessionID != "" && probe.SessionID != probe.Ref.SessionID {
			return nil, &store.OwnershipLostError{Detail: "conflicting session identifiers on answer callback"}
		}
		var sid string
		switch method {
		case "answer.log.toolUse", "answer.log.getToolResult":
			sid = probe.SessionID
		case "answer.log.context", "answer.log.recordClientToolResult":
			sid = probe.Ref.SessionID
		default:
			return nil, &store.OwnershipLostError{Detail: fmt.Sprintf("answer pool method %q forbidden", method)}
		}
		a.mu.Lock()
		allowed := sid != "" && a.allowedSessions[sid] > 0
		a.mu.Unlock()
		if !allowed {
			return nil, &store.OwnershipLostError{Ref: contracts.ThreadRef{SessionID: sid}, Detail: "answer callback session out of scope"}
		}
		return dispatchHostCallback(cbCtx, a.callbacks, nil, method, params)
	})
	if err != nil {
		return nil, err
	}

	a.mu.Lock()
	if cur := a.peers[k]; cur != nil && !cur.IsClosed() {
		a.mu.Unlock()
		_ = newPeer.Kill()
		return cur, nil
	}
	a.peers[k] = newPeer
	a.mu.Unlock()
	return newPeer, nil
}

func (a *AnswerPool) SubmitCustomToolResult(ctx context.Context, decl contracts.HarnessDeclaration, params contracts.SubmitCustomToolResultParams) (contracts.SubmitCustomToolResultOutcome, error) {
	if params.SessionID == "" {
		return contracts.SubmitCustomToolResultOutcome{}, &store.InvalidInputError{Message: "session_id is required"}
	}
	if params.ThreadID == "" {
		params.ThreadID = contracts.MainThreadID
	}
	peer, err := a.getPeer(ctx, decl)
	if err != nil {
		return contracts.SubmitCustomToolResultOutcome{}, err
	}
	a.mu.Lock()
	a.allowedSessions[params.SessionID]++
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.allowedSessions[params.SessionID]--
		if a.allowedSessions[params.SessionID] <= 0 {
			delete(a.allowedSessions, params.SessionID)
		}
		a.mu.Unlock()
	}()
	var out contracts.SubmitCustomToolResultOutcome
	if err := peer.Call(ctx, "submitCustomToolResult", params, &out); err != nil {
		return contracts.SubmitCustomToolResultOutcome{}, err
	}
	return out, nil
}

func (a *AnswerPool) Close() {
	a.mu.Lock()
	peers := make([]*stdioPeer, 0, len(a.peers))
	for k, p := range a.peers {
		peers = append(peers, p)
		delete(a.peers, k)
	}
	a.mu.Unlock()
	for _, p := range peers {
		_ = p.Kill()
	}
}

func dispatchHostCallback(ctx context.Context, cb HostCallbacks, scope *ScopeBinding, method string, rawParams contracts.RawJSON) (any, error) {
	requireRunnerScope := func() error {
		if scope == nil {
			return &store.OwnershipLostError{Detail: "unbound runner scope"}
		}
		return nil
	}
	requireScopeSession := func(sid string) error {
		if err := requireRunnerScope(); err != nil {
			return err
		}
		if sid == "" || scope.Ref.SessionID != sid {
			return &store.OwnershipLostError{Ref: contracts.ThreadRef{SessionID: sid}, Detail: "session mismatch on runner scope"}
		}
		return nil
	}
	resolveGroup := func(sessionID string) string {
		if scope != nil && scope.GroupID != "" && (sessionID == "" || sessionID == scope.Ref.SessionID) {
			return scope.GroupID
		}
		if cb.GroupOf != nil && sessionID != "" {
			if g, err := cb.GroupOf(ctx, sessionID); err == nil && g != "" {
				return g
			}
		}
		return "default"
	}
	verifyScopeLease := func() error {
		if scope == nil {
			return &store.OwnershipLostError{Detail: "missing scope"}
		}
		var held bool
		var err error
		if cb.VerifyMainLease != nil && scope.Ref.ThreadID == contracts.MainThreadID {
			held, err = cb.VerifyMainLease(ctx, scope.Ref, scope.Ownership)
		} else {
			held, err = cb.Log.Holds(ctx, scope.Ref, scope.Ownership)
		}
		if err != nil {
			return err
		}
		if !held {
			return &store.OwnershipLostError{Ref: scope.Ref, Detail: "lease lost for runner scope"}
		}
		return nil
	}
	type fencedLog interface {
		CreateThreadFenced(ctx context.Context, scopeRef contracts.ThreadRef, ownership contracts.Ownership, targetRef contracts.ThreadRef) error
		PostEventFenced(ctx context.Context, scopeRef contracts.ThreadRef, ownership contracts.Ownership, targetRef contracts.ThreadRef, event contracts.NewEvent) (*contracts.StoredEvent, error)
	}
	boundWriter := func(ref contracts.ThreadRef) (contracts.BoundSessionWriter, error) {
		if err := requireScopeSession(ref.SessionID); err != nil {
			return nil, err
		}
		if contracts.IsGraderThreadID(ref.ThreadID) {
			if scope.Ref.ThreadID != contracts.MainThreadID {
				return nil, &store.OwnershipLostError{Ref: ref, Detail: "only main thread may drive grader thread"}
			}
			return cb.Log.Bind(ref, &scope.Ownership), nil
		}
		if ref.ThreadID != scope.Ref.ThreadID {
			return nil, &store.OwnershipLostError{Ref: ref, Detail: "cross-thread writer forbidden"}
		}
		return cb.Log.Bind(ref, &scope.Ownership), nil
	}

	switch method {
	case "runner.log.createThread":
		var p struct {
			Ref       contracts.ThreadRef `json:"ref"`
			SessionID string              `json:"sessionId"`
			ThreadID  string              `json:"threadId"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		ref := p.Ref
		if ref.SessionID == "" {
			ref.SessionID = p.SessionID
		}
		if ref.ThreadID == "" {
			ref.ThreadID = p.ThreadID
		}
		if err := requireScopeSession(ref.SessionID); err != nil {
			return nil, err
		}
		if scope.Ref.ThreadID != contracts.MainThreadID {
			return nil, &store.OwnershipLostError{Ref: ref, Detail: "only main thread may create child or grader threads"}
		}
		if ref.ThreadID == "" || ref.ThreadID == contracts.MainThreadID || strings.TrimSpace(ref.ThreadID) != ref.ThreadID {
			return nil, &store.InvalidInputError{Message: "createThread requires a non-main threadId"}
		}
		if fl, ok := cb.Log.(fencedLog); ok {
			if err := fl.CreateThreadFenced(ctx, scope.Ref, scope.Ownership, ref); err != nil {
				return nil, err
			}
			return map[string]any{"ok": true}, nil
		}
		if err := verifyScopeLease(); err != nil {
			return nil, err
		}
		if err := cb.Log.CreateThread(ctx, ref); err != nil {
			return nil, err
		}
		return map[string]any{"ok": true}, nil

	case "runner.log.startThread":
		var p struct {
			ThreadID string              `json:"threadId"`
			Created  contracts.RawJSON   `json:"created"`
			Input    contracts.NewEvent  `json:"input"`
			Request  *contracts.NewEvent `json:"request"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireRunnerScope(); err != nil {
			return nil, err
		}
		if scope.Ref.ThreadID != contracts.MainThreadID {
			return nil, &store.OwnershipLostError{Ref: scope.Ref, Detail: "only main thread may start child threads"}
		}
		starter, ok := cb.Log.(interface {
			StartChildThreadFenced(ctx context.Context, scopeRef contracts.ThreadRef, ownership contracts.Ownership, childID string, created contracts.RawJSON, input contracts.NewEvent, request *contracts.NewEvent) (bool, error)
		})
		if !ok {
			return nil, &store.InvalidInputError{Message: "child threads are unavailable"}
		}
		if p.Request != nil && p.Request.DedupeKey != contracts.DedupeToolUse(p.Request.ToolUseID) {
			return nil, &store.InvalidInputError{Message: "a request must carry its req: key"}
		}
		scope.recordModel(p.Request)
		started, err := starter.StartChildThreadFenced(ctx, scope.Ref, scope.Ownership, p.ThreadID, p.Created, p.Input, p.Request)
		if err != nil {
			return nil, err
		}
		return map[string]any{"started": started, "threadId": p.ThreadID}, nil

	case "runner.log.childCompletions":
		if err := requireRunnerScope(); err != nil {
			return nil, err
		}
		return store.ChildCompletions(ctx, cb.Log.Events(), scope.Ref)

	case "runner.log.postEvent":
		var p struct {
			Ref   contracts.ThreadRef `json:"ref"`
			Event contracts.NewEvent  `json:"event"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.Ref.SessionID); err != nil {
			return nil, err
		}
		if p.Ref.ThreadID != scope.Ref.ThreadID && scope.Ref.ThreadID != contracts.MainThreadID {
			return nil, &store.OwnershipLostError{Ref: p.Ref, Detail: "child thread cannot post events to another thread"}
		}
		if fl, ok := cb.Log.(fencedLog); ok {
			return fl.PostEventFenced(ctx, scope.Ref, scope.Ownership, p.Ref, p.Event)
		}
		if err := verifyScopeLease(); err != nil {
			return nil, err
		}
		return cb.Log.PostEvent(ctx, p.Ref, p.Event)

	case "runner.files.readText":
		if err := requireRunnerScope(); err != nil {
			return nil, err
		}
		var p struct {
			FileID string `json:"fileId"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if cb.ReadFileText == nil {
			return nil, &store.InvalidInputError{Message: "file reader is unavailable"}
		}
		return cb.ReadFileText(ctx, resolveGroup(scope.Ref.SessionID), strings.TrimSpace(p.FileID))

	case "runner.files.attach":
		if err := verifyScopeLease(); err != nil {
			return nil, err
		}
		var p struct {
			MountPath string `json:"mountPath"`
			MimeType  string `json:"mimeType"`
			Data      []byte `json:"data"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if cb.FindOrAttachSessionFile == nil {
			return nil, &store.InvalidInputError{Message: "session files are unavailable"}
		}
		return cb.FindOrAttachSessionFile(ctx, resolveGroup(scope.Ref.SessionID), scope.Ref.SessionID, p.MountPath, p.MimeType, p.Data)

	case "runner.log.holds":
		var p struct {
			Ref       contracts.ThreadRef `json:"ref"`
			Ownership contracts.Ownership `json:"ownership"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.Ref.SessionID); err != nil {
			return nil, err
		}
		return cb.Log.Holds(ctx, p.Ref, p.Ownership)

	case "runner.log.read", "runner.log.events.read":
		var p struct {
			Ref  contracts.ThreadRef  `json:"ref"`
			Opts contracts.EventQuery `json:"opts"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.Ref.SessionID); err != nil {
			return nil, err
		}
		return cb.Log.Read(ctx, p.Ref, p.Opts)

	case "runner.log.context":
		var p struct {
			Ref contracts.ThreadRef `json:"ref"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.Ref.SessionID); err != nil {
			return nil, err
		}
		return cb.Log.Context(ctx, p.Ref)

	case "runner.log.contextBefore":
		var p struct {
			Ref contracts.ThreadRef `json:"ref"`
			Seq int64               `json:"seq"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.Ref.SessionID); err != nil {
			return nil, err
		}
		return cb.Log.ContextBefore(ctx, p.Ref, p.Seq)

	case "runner.log.archives":
		var p struct {
			Ref contracts.ThreadRef `json:"ref"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.Ref.SessionID); err != nil {
			return nil, err
		}
		return cb.Log.Archives(ctx, p.Ref)

	case "runner.log.archiveRecords":
		var p struct {
			Ref     contracts.ThreadRef      `json:"ref"`
			Archive contracts.DerivedArchive `json:"archive"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.Ref.SessionID); err != nil {
			return nil, err
		}
		return cb.Log.ArchiveRecords(ctx, p.Ref, p.Archive)

	case "runner.log.unconsumedInputs":
		var p struct {
			Ref contracts.ThreadRef `json:"ref"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.Ref.SessionID); err != nil {
			return nil, err
		}
		return cb.Log.UnconsumedInputs(ctx, p.Ref)

	case "runner.log.pendingSandboxRequests":
		var p struct {
			Ref contracts.ThreadRef `json:"ref"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.Ref.SessionID); err != nil {
			return nil, err
		}
		return cb.Log.PendingSandboxRequests(ctx, p.Ref)

	case "runner.log.toolWait":
		var p struct {
			Ref       contracts.ThreadRef `json:"ref"`
			ToolUseID string              `json:"toolUseId"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.Ref.SessionID); err != nil {
			return nil, err
		}
		return cb.Log.ToolWait(ctx, p.Ref, p.ToolUseID)

	case "runner.log.toolUse", "answer.log.toolUse":
		var p struct {
			SessionID string `json:"sessionId"`
			ToolUseID string `json:"toolUseId"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if strings.HasPrefix(method, "runner.") {
			if err := requireScopeSession(p.SessionID); err != nil {
				return nil, err
			}
		} else if scope != nil {
			return nil, &store.OwnershipLostError{Detail: "answer.* forbidden on runner scope"}
		}
		return cb.Log.ToolUse(ctx, p.SessionID, p.ToolUseID)

	case "answer.log.context":
		if scope != nil {
			return nil, &store.OwnershipLostError{Detail: "answer.* forbidden on runner scope"}
		}
		var p struct {
			Ref contracts.ThreadRef `json:"ref"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		return cb.Log.Context(ctx, p.Ref)

	case "runner.log.getToolResult", "answer.log.getToolResult":
		var p struct {
			SessionID string `json:"sessionId"`
			ToolUseID string `json:"toolUseId"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if strings.HasPrefix(method, "runner.") {
			if err := requireScopeSession(p.SessionID); err != nil {
				return nil, err
			}
		} else if scope != nil {
			return nil, &store.OwnershipLostError{Detail: "answer.* forbidden on runner scope"}
		}
		return cb.Log.GetToolResult(ctx, p.SessionID, p.ToolUseID)

	case "answer.log.recordClientToolResult":
		if scope != nil {
			return nil, &store.OwnershipLostError{Detail: "answer.* forbidden on runner scope"}
		}
		var p struct {
			Ref   contracts.ThreadRef             `json:"ref"`
			Write contracts.ClientToolResultWrite `json:"write"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		return cb.Log.RecordClientToolResult(ctx, p.Ref, p.Write)

	case "runner.log.events.head":
		var p struct {
			Ref contracts.ThreadRef `json:"ref"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.Ref.SessionID); err != nil {
			return nil, err
		}
		return cb.Log.Events().Head(ctx, p.Ref)

	case "runner.log.events.readSeqs":
		var p struct {
			Ref  contracts.ThreadRef `json:"ref"`
			Seqs []int64             `json:"seqs"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.Ref.SessionID); err != nil {
			return nil, err
		}
		return cb.Log.Events().ReadSeqs(ctx, p.Ref, p.Seqs)

	case "runner.log.events.byDedupe":
		var p struct {
			SessionID string `json:"sessionId"`
			Key       string `json:"key"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.SessionID); err != nil {
			return nil, err
		}
		return cb.Log.Events().ByDedupe(ctx, p.SessionID, p.Key)

	case "runner.log.events.threadIds":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.SessionID); err != nil {
			return nil, err
		}
		return cb.Log.Events().ThreadIDs(ctx, p.SessionID)

	case "runner.log.events.now":
		if err := requireRunnerScope(); err != nil {
			return nil, err
		}
		return cb.Log.Events().Now(ctx)

	case "runner.writer.append":
		var p struct {
			Ref    contracts.ThreadRef     `json:"ref"`
			Events []contracts.NewEvent    `json:"events"`
			Opts   contracts.AppendOptions `json:"opts"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		w, err := boundWriter(p.Ref)
		if err != nil {
			return nil, err
		}
		evs := p.Events
		sawFinalRecall := false
		if cb.ReviewSafetyEvents != nil && scope != nil {
			evs, err = cb.ReviewSafetyEvents(ctx, scope.GroupID, p.Ref.SessionID, evs)
			if err != nil {
				return nil, err
			}
			evs, sawFinalRecall = enrichRetractTurnContextEvents(ctx, cb.Log, p.Ref, evs)
		}
		rewroteIdle := false
		if scope != nil {
			evs, rewroteIdle = rewriteRefusalStopReason(evs, sawFinalRecall || scope.hasThreadRefused(p.Ref.ThreadID))
		}
		for i := range evs {
			scope.recordModel(&evs[i])
		}
		res, wErr := w.Append(ctx, evs, p.Opts)
		if wErr == nil && scope != nil {
			if rewroteIdle {
				_ = scope.consumeThreadRefused(p.Ref.ThreadID)
			} else if sawFinalRecall {
				scope.markThreadRefused(p.Ref.ThreadID)
			}
		}
		return res, wErr

	case "runner.writer.appendContext":
		var p struct {
			Ref              contracts.ThreadRef  `json:"ref"`
			ExpectedRevision int64                `json:"expectedRevision"`
			Events           []contracts.NewEvent `json:"events"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		w, err := boundWriter(p.Ref)
		if err != nil {
			return nil, err
		}
		evs := p.Events
		sawFinalRecall := false
		if cb.ReviewSafetyEvents != nil && scope != nil {
			evs, err = cb.ReviewSafetyEvents(ctx, scope.GroupID, p.Ref.SessionID, evs)
			if err != nil {
				return nil, err
			}
			evs, sawFinalRecall = enrichRetractTurnContextEvents(ctx, cb.Log, p.Ref, evs)
		}
		for i := range evs {
			scope.recordModel(&evs[i])
		}
		res, wErr := w.AppendContext(ctx, p.ExpectedRevision, evs)
		if wErr == nil && scope != nil && sawFinalRecall {
			scope.markThreadRefused(p.Ref.ThreadID)
		}
		return res, wErr

	case "runner.writer.requestTool":
		var p struct {
			Ref   contracts.ThreadRef `json:"ref"`
			Event contracts.NewEvent  `json:"event"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		w, err := boundWriter(p.Ref)
		if err != nil {
			return nil, err
		}
		ev := p.Event
		if cb.ReviewSafetyEvents != nil && scope != nil {
			reviewed, rErr := cb.ReviewSafetyEvents(ctx, scope.GroupID, p.Ref.SessionID, []contracts.NewEvent{ev})
			if rErr != nil {
				return nil, rErr
			}
			if len(reviewed) == 1 {
				ev = reviewed[0]
			}
		}
		scope.recordModel(&ev)
		return w.RequestTool(ctx, ev)

	case "runner.writer.putToolResult":
		var p struct {
			Ref       contracts.ThreadRef `json:"ref"`
			ToolUseID string              `json:"toolUseId"`
			Result    contracts.RawJSON   `json:"result"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		w, err := boundWriter(p.Ref)
		if err != nil {
			return nil, err
		}
		return w.PutToolResult(ctx, p.ToolUseID, p.Result)

	case "runner.agents.getSessionAgent":
		var p struct {
			SessionID string `json:"sessionId"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.SessionID); err != nil {
			return nil, err
		}
		raw, err := cb.Agents.GetSessionAgent(ctx, p.SessionID)
		if err != nil || len(raw) == 0 {
			return nil, err
		}
		return appendSessionSystemSuffix(ctx, cb, p.SessionID, raw), nil

	case "runner.agents.getThreadAgent":
		var p struct {
			Ref contracts.ThreadRef `json:"ref"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.Ref.SessionID); err != nil {
			return nil, err
		}
		raw, err := store.ThreadAgent(ctx, cb.Log.Events(), p.Ref)
		if err != nil {
			return nil, err
		}
		if len(raw) == 0 {
			if raw, err = cb.Agents.GetSessionAgent(ctx, p.Ref.SessionID); err != nil || len(raw) == 0 {
				return nil, err
			}
		}
		return appendSessionSystemSuffix(ctx, cb, p.Ref.SessionID, raw), nil

	case "runner.agents.getAgent":
		if err := requireRunnerScope(); err != nil {
			return nil, err
		}
		var p struct {
			Ref contracts.AgentRef `json:"ref"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		raw, err := cb.Agents.GetAgent(ctx, resolveGroup(scope.Ref.SessionID), p.Ref)
		if err != nil || len(raw) == 0 {
			return nil, err
		}
		return json.RawMessage(raw), nil

	case "runner.skills.getSkills":
		if err := requireRunnerScope(); err != nil {
			return nil, err
		}
		var p struct {
			Refs []contracts.SkillRef `json:"refs"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		return cb.Skills.GetSkills(ctx, resolveGroup(scope.Ref.SessionID), p.Refs)

	case "runner.credentials.resolveMCP":
		if err := requireRunnerScope(); err != nil {
			return nil, err
		}
		var p struct {
			URL string `json:"url"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if cb.ResolveMCPHeaders == nil || strings.TrimSpace(p.URL) == "" {
			return map[string]any{"headers": nil}, nil
		}
		hdrs, err := cb.ResolveMCPHeaders(ctx, scope.Ref.SessionID, p.URL)
		if err != nil {
			return nil, err
		}
		return map[string]any{"headers": hdrs}, nil

	case "runner.session.getNetworking":
		if err := requireRunnerScope(); err != nil {
			return nil, err
		}
		if cb.SessionNetworking == nil {
			return contracts.RawJSON(`{"type":"unrestricted","allow_mcp_servers":true}`), nil
		}
		netJSON, err := cb.SessionNetworking(ctx, scope.Ref.SessionID)
		if err != nil {
			return nil, err
		}
		if len(netJSON) == 0 {
			return contracts.RawJSON(`{"type":"limited","allow_mcp_servers":false}`), nil
		}
		return json.RawMessage(netJSON), nil

	case "runner.previews.append":
		var p struct {
			SessionID string              `json:"sessionId"`
			Previews  []contracts.RawJSON `json:"previews"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeSession(p.SessionID); err != nil {
			return nil, err
		}
		if cb.Previews == nil {
			return map[string]any{}, nil
		}
		// Suppress unreviewed raw preview fragments when SafetyReviewer is active (zero-flash guarantee).
		safetyOn := cb.ReviewSafetyEvents != nil
		if cb.SafetyActive != nil {
			safetyOn = cb.SafetyActive()
		}
		if safetyOn {
			return map[string]any{}, nil
		}
		return map[string]any{}, cb.Previews.Append(ctx, p.SessionID, p.Previews)

	case "runner.sandbox.op":
		if err := requireSandboxOps(scope, cb); err != nil {
			return nil, err
		}
		var p struct {
			Ref    contracts.ThreadRef            `json:"ref"`
			Op     contracts.SandboxOpRequestWire `json:"op"`
			WaitMs int64                          `json:"wait_ms"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeThread(scope, p.Ref); err != nil {
			return nil, err
		}
		acq, err := cb.SandboxOps.AcquireSandboxOp(ctx, p.Ref, &scope.Ownership, store.SandboxOpRequest{
			ToolUseID: p.Op.ToolUseID, Seq: p.Op.Seq, Kind: p.Op.Kind, Args: p.Op.Args,
		})
		if err != nil {
			if errors.Is(err, store.ErrNoSandbox) {
				return contracts.SandboxOpReply{State: "no_sandbox"}, nil
			}
			var tcc *store.ToolCallClosedError
			if errors.As(err, &tcc) {
				return contracts.SandboxOpReply{State: "closed"}, nil
			}
			return nil, err
		}
		switch acq.State {
		case "done":
			return sandboxReplyFromResult(acq.Result), nil
		case "closed":
			return contracts.SandboxOpReply{State: "closed"}, nil
		}
		return waitSandboxOp(ctx, cb, p.Ref.SessionID, acq.OpID, p.WaitMs)

	case "runner.sandbox.cancelOp":
		if err := requireSandboxOps(scope, cb); err != nil {
			return nil, err
		}
		var p struct {
			Ref       contracts.ThreadRef `json:"ref"`
			ToolUseID string              `json:"tool_use_id"`
			Seq       int                 `json:"seq"`
		}
		if err := json.Unmarshal(rawParams, &p); err != nil {
			return nil, err
		}
		if err := requireScopeThread(scope, p.Ref); err != nil {
			return nil, err
		}
		if err := cb.SandboxOps.CancelSandboxOp(ctx, p.Ref, &scope.Ownership, p.ToolUseID, p.Seq); err != nil {
			return nil, err
		}
		return "ok", nil

	default:
		return nil, fmt.Errorf("unknown harness callback method %q", method)
	}
}

// A resumed drive may switch models and make a tool call without any text.
// Record the settings on inputs and outputs, outside the conversation record.
func (s *ScopeBinding) recordModel(ev *contracts.NewEvent) {
	if ev == nil || s.model == "" {
		return
	}
	message := ev.Affects == "context" && (ev.Type == "user.message" || ev.Type == "agent.message")
	if !message && !store.IsToolUseType(ev.Type) {
		return
	}
	body, err := store.ParseOrderedObject(ev.Body)
	if err != nil || (message && body.Fields["record"] == nil) {
		return
	}
	model, _ := json.Marshal(s.model)
	level, _ := json.Marshal(s.thinkingLevel)
	body.Set("model", model)
	body.Set("thinking_level", level)
	if raw, err := body.MarshalRaw(); err == nil {
		ev.Body = raw
	}
}

// requireSandboxOps refuses a sandbox callback unless the build declares the sandbox_ops.v1
// capability and the host wired the store. The handshake already keeps a driver from offering a
// capability its entry does not list, so this is the runner half of the same gate.
func requireSandboxOps(scope *ScopeBinding, cb HostCallbacks) error {
	if scope == nil {
		return &store.OwnershipLostError{Detail: "unbound runner scope"}
	}
	if !slices.Contains(scope.Capabilities, contracts.CapSandboxOps) {
		return &store.InvalidInputError{Message: "sandbox operations need the " + contracts.CapSandboxOps + " capability"}
	}
	if cb.SandboxOps == nil {
		return &store.InvalidInputError{Message: "sandbox operations are not configured"}
	}
	return nil
}

func requireScopeThread(scope *ScopeBinding, ref contracts.ThreadRef) error {
	if scope == nil || ref.SessionID != scope.Ref.SessionID || ref.ThreadID != scope.Ref.ThreadID {
		return &store.OwnershipLostError{Ref: ref, Detail: "sandbox operation is not for this scope's thread"}
	}
	return nil
}

// sandboxReplyFromResult turns a stored op result ({"result":X} or {"error":{code,message}}) into
// the channel's done reply.
func sandboxReplyFromResult(result contracts.RawJSON) contracts.SandboxOpReply {
	var env struct {
		Result contracts.RawJSON         `json:"result"`
		Error  *contracts.SandboxOpError `json:"error"`
	}
	_ = json.Unmarshal(result, &env)
	if env.Error != nil {
		return contracts.SandboxOpReply{State: "done", Error: env.Error}
	}
	return contracts.SandboxOpReply{State: "done", Result: env.Result}
}

// waitSandboxOp waits up to waitMs for one operation to finish or its call to close, waking on the
// session doorbell and otherwise polling every 50 ms. It returns pending when the wait runs out, so
// the driver asks again with the same key.
func waitSandboxOp(ctx context.Context, cb HostCallbacks, sessionID, opID string, waitMs int64) (contracts.SandboxOpReply, error) {
	if waitMs < 0 {
		waitMs = 0
	}
	if waitMs > 20_000 {
		waitMs = 20_000
	}
	deadline := time.Now().Add(time.Duration(waitMs) * time.Millisecond)
	var bell <-chan contracts.Ring
	var unsub func()
	if cb.Doorbell != nil {
		if c, u, err := cb.Doorbell.Subscribe(ctx); err == nil {
			bell = c
			unsub = u
			defer unsub()
		}
	}
	for {
		op, err := cb.SandboxOps.ReadSandboxOp(ctx, opID)
		if err != nil {
			return contracts.SandboxOpReply{}, err
		}
		if op == nil {
			// The row is gone: the call closed (res: dropped its transport).
			return contracts.SandboxOpReply{State: "closed"}, nil
		}
		if op.State == "done" {
			return sandboxReplyFromResult(op.Result), nil
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return contracts.SandboxOpReply{State: "pending"}, nil
		}
		step := 50 * time.Millisecond
		if rem < step {
			step = rem
		}
		timer := time.NewTimer(step)
		select {
		case <-ctx.Done():
			timer.Stop()
			return contracts.SandboxOpReply{State: "pending"}, nil
		case ring, ok := <-bell:
			timer.Stop()
			if ok && ring.SessionID != "" && ring.SessionID != sessionID {
				continue
			}
		case <-timer.C:
		}
	}
}

func decodeHarnessRPCError(e *jsonRPCWireError) error {
	var payload struct {
		Name   string `json:"name"`
		Fields struct {
			Ref       contracts.ThreadRef `json:"ref"`
			ToolUseID string              `json:"toolUseId"`
		} `json:"fields"`
	}
	_ = json.Unmarshal(e.Data, &payload)
	closedErr := func() *store.ToolCallClosedError {
		id := payload.Fields.ToolUseID
		if id == "" {
			id = e.Message
		}
		return &store.ToolCallClosedError{Ref: payload.Fields.Ref, ToolUseID: id}
	}
	switch payload.Name {
	case "OwnershipLostError":
		return &store.OwnershipLostError{Ref: payload.Fields.Ref, Detail: e.Message}
	case "ToolCallClosedError":
		return closedErr()
	case "InvalidInputError":
		return &store.InvalidInputError{Message: e.Message}
	}
	if e.Code == contracts.JSONRPCCodeToolCallClosed {
		return closedErr()
	}
	if e.Code == contracts.JSONRPCInvalidParams {
		return &store.InvalidInputError{Message: e.Message}
	}
	return e
}

func appendSessionSystemSuffix(ctx context.Context, cb HostCallbacks, sessionID string, raw contracts.RawJSON) json.RawMessage {
	if cb.SessionSystemSuffix == nil || len(raw) == 0 {
		return json.RawMessage(raw)
	}
	suffix := cb.SessionSystemSuffix(ctx, sessionID)
	if suffix == "" {
		return json.RawMessage(raw)
	}
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return json.RawMessage(raw)
	}
	curSys, _ := obj["system"].(string)
	obj["system"] = curSys + suffix
	updated, err := json.Marshal(obj)
	if err != nil {
		return json.RawMessage(raw)
	}
	return json.RawMessage(updated)
}

func enrichRetractTurnContextEvents(ctx context.Context, log contracts.SessionLog, ref contracts.ThreadRef, evs []contracts.NewEvent) ([]contracts.NewEvent, bool) {
	sawFinalRecall := false
	cumDelSet := make(map[string]struct{})
	var cachedHead *contracts.ContextHead
	headLoaded := false
	for i := range evs {
		if evs[i].Type != "agent.thread_context_replaced" {
			continue
		}
		evs[i].Affects = "base"
		var body struct {
			Operation struct {
				Kind   string `json:"kind"`
				Reason struct {
					Kind string `json:"kind"`
				} `json:"reason"`
			} `json:"operation"`
			DeletedMessageIDs []string          `json:"deleted_message_ids"`
			Context           []json.RawMessage `json:"context"`
		}
		if json.Unmarshal(evs[i].Body, &body) != nil || body.Operation.Kind != "retract-turn" {
			continue
		}
		if body.Operation.Reason.Kind == "output-final-recall" {
			sawFinalRecall = true
		}
		// Accumulate deleted IDs across all retract-turn events so far in this batch
		// so a second retract-turn never resurrects an unsafe message retracted earlier in the same batch.
		for _, id := range body.DeletedMessageIDs {
			cumDelSet[id] = struct{}{}
		}
		var merged []json.RawMessage
		if log != nil {
			if !headLoaded {
				headLoaded = true
				if ch, err := log.Context(ctx, ref); err == nil {
					cachedHead = ch
				}
			}
			if cachedHead != nil {
				for _, rec := range cachedHead.Records {
					var rm struct {
						MessageID string `json:"message_id"`
					}
					_ = json.Unmarshal(rec.Record, &rm)
					if rm.MessageID != "" {
						if _, removed := cumDelSet[rm.MessageID]; removed {
							continue
						}
					}
					var refBytes []byte
					if rec.Seq > 0 && rm.MessageID != "" {
						refBytes, _ = json.Marshal(map[string]any{"seq": rec.Seq, "message_id": rm.MessageID})
					} else {
						refBytes, _ = json.Marshal(map[string]any{"record": json.RawMessage(rec.Record)})
					}
					merged = append(merged, refBytes)
				}
			}
		}
		// Preserve uncommitted context records emitted earlier in the same batch before retract-turn resets base.
		for j := 0; j < i; j++ {
			if evs[j].Affects != "context" {
				continue
			}
			var prior struct {
				Record json.RawMessage `json:"record"`
				MsgID  string          `json:"msg_id"`
				ID     string          `json:"id"`
			}
			if json.Unmarshal(evs[j].Body, &prior) != nil || len(prior.Record) == 0 {
				continue
			}
			var rm struct {
				MessageID string `json:"message_id"`
			}
			_ = json.Unmarshal(prior.Record, &rm)
			isDeleted := false
			for _, candidateID := range []string{rm.MessageID, prior.MsgID, prior.ID} {
				if candidateID != "" {
					if _, removed := cumDelSet[candidateID]; removed {
						isDeleted = true
						break
					}
				}
			}
			if isDeleted {
				continue
			}
			if entryBytes, mErr := json.Marshal(map[string]any{"record": prior.Record}); mErr == nil {
				merged = append(merged, entryBytes)
			}
		}
		merged = append(merged, body.Context...)
		if merged == nil {
			merged = []json.RawMessage{}
		}
		updatedBody, _ := json.Marshal(map[string]any{
			"operation":           body.Operation,
			"deleted_message_ids": body.DeletedMessageIDs,
			"context":             merged,
		})
		evs[i].Body = contracts.RawJSON(updatedBody)
	}
	return evs, sawFinalRecall
}

func rewriteRefusalStopReason(evs []contracts.NewEvent, refusalPending bool) ([]contracts.NewEvent, bool) {
	if !refusalPending {
		return evs, false
	}
	for i := range evs {
		if evs[i].Type != "session.status_idle" && evs[i].Type != "session.status_idled" {
			continue
		}
		var body map[string]any
		_ = json.Unmarshal(evs[i].Body, &body)
		if body == nil {
			body = map[string]any{}
		}
		// Skip in-place updates (e.g., requires_action wait) so only turn closure receives stop_reason=refusal.
		if ip, _ := body["in_place"].(bool); ip {
			continue
		}
		body["stop_reason"] = map[string]any{"type": "refusal"}
		if b, err := json.Marshal(body); err == nil {
			evs[i].Body = contracts.RawJSON(b)
		}
		return evs, true
	}
	return evs, false
}
