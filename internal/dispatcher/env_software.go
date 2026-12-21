package dispatcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
)

// An environment's software reaches a sandbox in one of two ways, by what the provider can
// do. A provider that builds images (Docker) installs it once, in a build, and every sandbox
// starts from the image. MicroSandbox keeps no image: a build installs the software in a
// sandbox of its own to prove that it installs, and each new session sandbox installs it
// again before its worker starts. E2B does both: a build makes a template, which a new
// sandbox starts from, and a sandbox without it, one made before the build or moved from
// another installation, installs the software before its worker starts. A provider that
// can do none of this runs commands on the host, and nothing is installed there.

const (
	// envInstallTimeout bounds one build, and one installation at a sandbox start.
	envInstallTimeout = 30 * time.Minute
	// buildSandboxLabel marks the sandbox a build installs in.
	buildSandboxLabel = "oac.build_sandbox"
)

var (
	// buildReportEvery is how often a running build sends what it has logged.
	buildReportEvery = time.Second
	// claimKeepEvery is well inside the time after which the queue gives a start away.
	claimKeepEvery = 10 * time.Second
	// claimKeepFraction keeps the ack interval a fraction of the reclaim window, so a few
	// acks land before the queue would reclaim a start.
	claimKeepFraction int64 = 3
	// claimKeepFloor is the shortest ack interval, so a tiny reclaim window does not make
	// the dispatcher ack in a tight loop.
	claimKeepFloor = 200 * time.Millisecond
)

// sandboxSoftware is what a session's sandbox needs for its environment.
type sandboxSoftware struct {
	image  string            // what the sandbox starts from
	plan   []sandbox.EnvStep // installed in the sandbox before the worker starts, when script is set
	script string
	env    map[string]string // for the worker, when no image carries it
}

// sandboxSize is what a sandbox of an environment is given. Zero is the provider's default.
func sandboxSize(r *contracts.EnvironmentResources) (memoryMiB uint32, cpus uint8) {
	if r == nil {
		return 0, 0
	}
	return uint32(r.MemoryMiB), uint8(r.CPUs)
}

func isBuildError(err error) bool {
	var be *sandbox.EnvBuildError
	return errors.As(err, &be)
}

// installImage is the image a sandbox that installs at start is created from.
func (d *Dispatcher) installImage(spec contracts.EnvironmentBuildSpec) (string, error) {
	if spec.FromImage == "" {
		return d.cfg.ImageRef, nil
	}
	if !sandbox.ProviderCapabilities(d.provider).ImageRef {
		return "", &sandbox.EnvBuildError{Step: "base", Message: fmt.Sprintf(
			"A %s sandbox does not start from an image named by the environment. Remove the base image from this environment.",
			sandbox.ProviderName(d.provider))}
	}
	return spec.FromImage, nil
}

// software works out how the session's sandbox gets its environment. With an image
// builder this is where a host that does not have the image, because it is another host
// or the image was pruned, builds it again.
func (d *Dispatcher) software(ctx context.Context, work *contracts.WorkItem) (sandboxSoftware, error) {
	sw := sandboxSoftware{image: d.cfg.ImageRef}
	spec := work.Spec.EnvironmentBuildSpec
	if spec == nil {
		return sw, nil
	}
	req := sandbox.EnvImageRequest{EnvironmentID: work.Spec.EnvironmentID, BaseImage: d.cfg.ImageRef, Spec: *spec}
	installs := sandbox.ProviderCapabilities(d.provider).InstallAtStart
	if b, ok := d.provider.(sandbox.EnvironmentImageBuilder); ok && !installs {
		img, err := b.BuildEnvironmentImage(ctx, req, d.logWriter())
		if err != nil {
			return sw, err
		}
		sw.image = img.Ref
		return sw, nil
	}
	if !installs {
		return sw, nil
	}
	image, err := d.installImage(*spec)
	if err != nil {
		return sw, err
	}
	sw.image = image
	sw.plan = sandbox.EnvPlan(*spec)
	sw.script = sandbox.EnvScript(sw.plan, sandbox.EnvDigest(image, sw.plan))
	sw.env = sandbox.EnvVars(sw.plan)
	// What a build kept has the software, which the script then finds there.
	if f, ok := d.provider.(sandbox.EnvironmentImageFinder); ok {
		ref, err := f.FindEnvironmentImage(ctx, req)
		if err != nil {
			d.reportErr(fmt.Errorf("session %s: look for the build of environment %s: %w", work.SessionID, work.Spec.EnvironmentID, err))
		}
		if ref != "" {
			sw.image = ref
		}
	}
	return sw, nil
}

func (d *Dispatcher) logWriter() io.Writer {
	if d.cfg.WorkerStderr != nil {
		return d.cfg.WorkerStderr
	}
	return io.Discard
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// install runs the plan's script inside a sandbox, as root, and writes its output to log.
// The sandbox's own user may be an unprivileged one, and installing needs the rights a
// Dockerfile RUN has.
func (d *Dispatcher) install(ctx context.Context, instanceRef string, plan []sandbox.EnvStep, script string, log io.Writer) error {
	if log == nil {
		log = io.Discard
	}
	return sandbox.RunEnvScript(plan, script, log, func(script string, out io.Writer) (int, error) {
		// A provider may deliver stdout and stderr from two goroutines.
		out = &lockedWriter{w: out}
		h, err := d.provider.ExecStream(ctx, instanceRef, contracts.ExecStreamSpec{
			Cmd: "sh", Args: []string{"-c", script}, Cwd: "/", User: "root",
		}, out, out)
		if err != nil {
			return 0, err
		}
		defer h.Close()
		return h.Wait(ctx)
	})
}

// keepClaim tells the queue, until the returned function is called, that this dispatcher
// is still starting the sandbox.
func (d *Dispatcher) keepClaim(ctx context.Context, work *contracts.WorkItem, cancelSlot context.CancelCauseFunc) (stop func(), err error) {
	// A renewal can hang longer than the claim. Stop before another dispatcher
	// may take over, even if no response has arrived. A short outage can recover
	// on the next tick. Count only time guaranteed since the request was sent.
	window := time.Duration(min(d.cfg.HandoffWaitMs, d.cfg.ReclaimOlderThanMs, contracts.DefaultWorkLeaseMs)) * time.Millisecond
	every := min(claimKeepEvery, max(claimKeepFloor, window/time.Duration(claimKeepFraction)))
	// The poll, a previous local worker and registration may have used up the
	// original lease. Establish ownership before touching a reusable instance.
	since := time.Now()
	if _, shared := d.provider.(sandbox.SharedInstanceProvider); shared {
		first, cancel := context.WithTimeout(ctx, every)
		err := d.wq.Ack(first, work.WorkID, d.cfg.Owner)
		if err == nil {
			err = first.Err()
		}
		cancel()
		if err != nil {
			return nil, err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	expire := func() { cancelSlot(contracts.ErrOwnershipLost) }
	expiry := time.AfterFunc(window-time.Since(since), expire)
	go func() {
		defer close(done)
		defer func() {
			if !expiry.Stop() {
				expire() // The timer fired but its callback may not have run yet.
			}
		}()
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				sent := time.Now()
				err := d.wq.Ack(ctx, work.WorkID, d.cfg.Owner)
				if errors.Is(err, contracts.ErrOwnershipLost) {
					cancelSlot(err)
					return
				}
				if ctx.Err() != nil {
					return
				}
				if err != nil {
					d.reportErr(fmt.Errorf("keep work claim (%s): %w", work.WorkID, err))
					continue
				}
				if !expiry.Stop() {
					return
				}
				expiry.Reset(window - time.Since(sent))
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}, nil
}

// startFailed is a sandbox that did not start. When starting again cannot help (final),
// or has not helped, the session is given the reason instead of being left running: a
// missing image or a stopped Docker daemon would otherwise look like an agent that never
// answers.
func (d *Dispatcher) startFailed(work *contracts.WorkItem, err error, final bool) {
	d.mu.Lock()
	d.createFailures[work.SessionID]++
	giveUp := final || d.createFailures[work.SessionID] >= maxCreateAttempts
	if giveUp {
		delete(d.createFailures, work.SessionID)
	}
	d.mu.Unlock()
	if !giveUp {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	wf, ok := d.wq.(contracts.WorkFailer)
	if !ok {
		_, _ = d.wq.Stop(ctx, work.WorkID, work.Secret)
		return
	}
	if fErr := wf.Fail(ctx, work.WorkID, work.Secret, "The sandbox could not be started: "+err.Error()); fErr != nil {
		d.reportErr(fmt.Errorf("fail work (%s): %w", work.WorkID, fErr))
	}
}

// runBuilds takes environment builds from the queue, one at a time, until ctx ends.
func (d *Dispatcher) runBuilds(ctx context.Context) {
	bq, ok := d.wq.(contracts.EnvironmentBuildQueue)
	if !ok {
		return
	}
	t := time.NewTicker(d.cfg.BuildPollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		for ctx.Err() == nil {
			job, err := bq.ClaimBuild(ctx, d.cfg.Owner, d.cfg.PollScope)
			if err != nil {
				if ctx.Err() == nil {
					d.reportErr(fmt.Errorf("claim environment build: %w", err))
				}
				break
			}
			if job == nil {
				break
			}
			d.runBuild(ctx, bq, job)
		}
	}
}

// buildLog collects what a build writes until the next report takes it.
type buildLog struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (l *buildLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *buildLog) take() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := l.buf.String()
	l.buf.Reset()
	return s
}

// putBack returns text a report could not deliver, ahead of what was written since.
func (l *buildLog) putBack(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rest := l.buf.String()
	l.buf.Reset()
	l.buf.WriteString(s + rest)
}

// runBuild runs one build and reports it: the log as it grows, which also keeps the claim,
// and the outcome. A dispatcher that is shutting down reports no outcome; the build is
// started again by whoever claims it next.
func (d *Dispatcher) runBuild(ctx context.Context, bq contracts.EnvironmentBuildQueue, job *contracts.EnvironmentBuildJob) {
	buildCtx, cancel := context.WithTimeout(ctx, envInstallTimeout)
	defer cancel()
	log := &buildLog{}
	report := contracts.EnvironmentBuildReport{BuildID: job.BuildID, Owner: d.cfg.Owner, Provider: sandbox.ProviderName(d.provider)}

	lost := make(chan struct{})
	reporterDone := make(chan struct{})
	go func() {
		defer close(reporterDone)
		t := time.NewTicker(buildReportEvery)
		defer t.Stop()
		for {
			select {
			case <-buildCtx.Done():
				return
			case <-t.C:
			}
			r := report
			r.Log = log.take()
			held, err := bq.ReportBuild(buildCtx, r)
			if err != nil {
				log.putBack(r.Log)
				if buildCtx.Err() == nil {
					d.reportErr(fmt.Errorf("report environment build %s: %w", job.BuildID, err))
				}
				continue
			}
			if !held {
				close(lost)
				cancel()
				return
			}
		}
	}()

	found := sandbox.NewEnvFound(sandbox.EnvPlan(job.Spec))
	ref, err := d.buildEnvironment(buildCtx, job, io.MultiWriter(log, found))
	timedOut := errors.Is(buildCtx.Err(), context.DeadlineExceeded)
	cancel()
	<-reporterDone
	select {
	case <-lost:
		return
	default:
	}
	if ctx.Err() != nil {
		return
	}

	report.Done, report.ProviderRef = true, ref
	var be *sandbox.EnvBuildError
	switch {
	case err == nil:
		report.Installed = found.Installed()
	case timedOut:
		report.Error = fmt.Sprintf("The build did not finish in %s.", envInstallTimeout)
	case errors.As(err, &be):
		report.FailedStep, report.Error = be.Step, be.Message
	default:
		report.Error = err.Error()
	}
	if report.Error != "" {
		fmt.Fprintf(log, "\nThe build failed: %s\n", strings.TrimSpace(report.FailedStep+" "+report.Error))
	}
	report.Log = log.take()
	endCtx, endCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer endCancel()
	if _, rErr := bq.ReportBuild(endCtx, report); rErr != nil {
		d.reportErr(fmt.Errorf("report the end of environment build %s: %w", job.BuildID, rErr))
	}
}

// buildEnvironment does what the provider can for one build and returns what it made.
func (d *Dispatcher) buildEnvironment(ctx context.Context, job *contracts.EnvironmentBuildJob, log io.Writer) (contracts.RawJSON, error) {
	name := sandbox.ProviderName(d.provider)
	if b, ok := d.provider.(sandbox.EnvironmentImageBuilder); ok {
		img, err := b.BuildEnvironmentImage(ctx, sandbox.EnvImageRequest{
			EnvironmentID: job.EnvironmentID,
			BuildID:       job.BuildID,
			BaseImage:     d.cfg.ImageRef,
			Spec:          job.Spec,
		}, log)
		if err != nil {
			return nil, err
		}
		return json.Marshal(img)
	}
	if !sandbox.ProviderCapabilities(d.provider).InstallAtStart {
		fmt.Fprintf(log, "The %s sandbox provider runs commands on this host, so nothing is installed.\n", name)
		return nil, nil
	}
	image, err := d.installImage(job.Spec)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(log, "%s keeps no image of an environment. This build installs the software in a sandbox of its own to prove that it installs; every new sandbox then installs it again.\n", name)
	if job.ResourcesRefused != "" {
		return nil, errors.New(job.ResourcesRefused)
	}

	vol := "vol-" + job.BuildID
	cleanup := func(instanceRef string) {
		cCtx, cCancel := context.WithTimeout(context.Background(), time.Minute)
		defer cCancel()
		if instanceRef != "" {
			_ = d.provider.Stop(cCtx, instanceRef)
			_ = d.provider.Remove(cCtx, instanceRef)
		}
		if err := d.provider.RemoveVolume(cCtx, vol); err != nil {
			d.reportErr(fmt.Errorf("remove the volume of environment build %s: %w", job.BuildID, err))
		}
	}
	if ve, ok := d.provider.(sandbox.VolumeEnsurer); ok {
		if err := ve.EnsureVolume(ctx, vol, d.cfg.VolumeQuotaMiB); err != nil {
			return nil, fmt.Errorf("start a sandbox for the build: %w", err)
		}
	}
	opts := contracts.SandboxCreateOptions{
		SandboxName:       "oac-" + job.BuildID,
		SessionID:         job.BuildID,
		Generation:        1,
		Attempt:           1,
		ImageRef:          image,
		VolumeName:        vol,
		NetworkingJSON:    job.NetworkingJSON,
		WorkerPort:        d.cfg.WorkerPort,
		OutboundProxyAddr: d.cfg.OutboundProxyAddr,
		Labels:            map[string]string{buildSandboxLabel: job.BuildID},
	}
	// It installs as every new sandbox of the environment then does, with what they are given.
	opts.MemoryMiB, opts.CPUs = sandboxSize(job.Resources)
	inst, err := d.provider.Create(ctx, opts)
	if err != nil {
		cleanup(opts.SandboxName)
		return nil, fmt.Errorf("start a sandbox for the build: %w", err)
	}
	defer cleanup(inst.InstanceRef)
	plan := sandbox.EnvPlan(job.Spec)
	if err := d.install(ctx, inst.InstanceRef, plan, sandbox.EnvScript(plan, "")+sandbox.EnvAboutScript+"\n", log); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]string{"base_image": image, "digest": sandbox.EnvDigest(image, plan)})
}
