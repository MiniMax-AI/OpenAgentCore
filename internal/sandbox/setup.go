package sandbox

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// An environment's setup script runs in every new sandbox of the environment once the
// session's credentials are in place and before the worker starts: it is where a tool is
// signed in. It is no part of a build, which has no credentials.

// SetupTimeout bounds one run of a setup script. A sandbox tool call waits two minutes for
// its result, and the sandbox is created within those too. Tests shorten it.
var SetupTimeout = time.Minute

// setupDoneMark records, in a sandbox, the script that ran there. Only a provider that
// resumes a sandbox with its files writes it; elsewhere a new sandbox has new files.
var setupDoneMark = "/opt/oac/setup-done"

// Setup is a setup script with what the agent's commands in that sandbox run with.
type Setup struct {
	Script string
	Cwd    string
	Env    map[string]string
	// SecretNames are the variables that hold a placeholder in the sandbox.
	SecretNames []string
}

// SetupError is a script that ran and failed, or did not finish. A new sandbox would end
// the same way.
type SetupError struct {
	Reason string // "exited with status 3"
	Output string // the end of what the script printed
}

func (e *SetupError) Error() string {
	msg := "the environment's setup script " + e.Reason
	if e.Output != "" {
		msg += ":\n" + e.Output
	}
	return msg
}

// setupOutput keeps the end of what a script prints, as plain text. A provider may deliver
// stdout and stderr from two goroutines.
type setupOutput struct {
	mu  sync.Mutex
	log envScriptLog
}

func (o *setupOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.log.Write(p)
}

func (o *setupOutput) tail() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if rest := envLogLine(o.log.buf.String()); rest != "" {
		o.log.buf.Reset()
		o.log.take(rest)
	}
	return o.log.fail("").Message
}

// RunSetup runs s in a sandbox as the sandbox's own user, which is the user the worker and
// so the agent's commands run as. What the script prints goes nowhere unless it fails.
func RunSetup(ctx context.Context, p contracts.SandboxProvider, instanceRef string, s Setup) error {
	script := s.Script
	if ProviderCapabilities(p).PauseResume {
		sum := sha256.Sum256([]byte(s.Script))
		digest := hex.EncodeToString(sum[:])
		script = fmt.Sprintf("[ \"$(cat %[1]s 2>/dev/null)\" = %[2]s ] && exit 0\n/bin/sh -c %[3]s || exit $?\nmkdir -p %[4]s && printf %%s %[2]s > %[1]s\n",
			setupDoneMark, digest, shellQuote(s.Script), path.Dir(setupDoneMark))
	}

	runCtx, cancel := context.WithTimeout(ctx, SetupTimeout)
	defer cancel()
	out := &setupOutput{log: envScriptLog{envStepLog: newEnvStepLog(nil), w: io.Discard}}
	code := -1
	h, err := p.ExecStream(runCtx, instanceRef, contracts.ExecStreamSpec{Cmd: "sh", Args: []string{"-c", script}, Cwd: s.Cwd, Env: s.Env}, out, out)
	if err == nil {
		defer h.Close()
		if code, err = h.Wait(runCtx); err != nil {
			killCtx, killCancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = h.Kill(killCtx)
			killCancel()
		}
	}
	failed := &SetupError{}
	switch {
	case err != nil && ctx.Err() == nil && errors.Is(runCtx.Err(), context.DeadlineExceeded):
		failed.Reason = fmt.Sprintf("did not finish in %s", SetupTimeout)
	case err != nil:
		return fmt.Errorf("run the environment's setup script: %w", err)
	case code != 0:
		failed.Reason = fmt.Sprintf("exited with status %d", code)
	default:
		return nil
	}
	failed.Output = redactPlaceholders(ctx, p, instanceRef, s.SecretNames, out.tail())
	return failed
}

// redactPlaceholders replaces, in text, what the sandbox holds in place of each secret
// with what a session's events show for it. The sandbox itself is asked what it holds, as
// its worker does; text that cannot be checked is dropped.
func redactPlaceholders(ctx context.Context, p contracts.SandboxProvider, instanceRef string, names []string, text string) string {
	if text == "" || len(names) == 0 {
		return text
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var held bytes.Buffer
	h, err := p.ExecStream(ctx, instanceRef, contracts.ExecStreamSpec{
		Cmd: "sh", Args: append([]string{"-c", `for n in "$@"; do printenv "$n" || echo; done`, "sh"}, names...),
	}, &held, io.Discard)
	if err != nil {
		return ""
	}
	defer h.Close()
	if code, err := h.Wait(ctx); err != nil || code != 0 {
		return ""
	}
	lines := strings.Split(strings.TrimSuffix(held.String(), "\n"), "\n")
	if len(lines) != len(names) {
		return ""
	}
	// The longest first, so that a placeholder that begins with another is replaced whole.
	order := make([]int, len(names))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return len(lines[order[a]]) > len(lines[order[b]]) })
	var pairs []string
	for _, i := range order {
		if lines[i] != "" {
			pairs = append(pairs, lines[i], "[REDACTED_SECRET:"+names[i]+"]")
		}
	}
	return strings.NewReplacer(pairs...).Replace(text)
}
