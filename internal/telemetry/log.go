package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sync"
	"time"
)

var secretScrubPattern = regexp.MustCompile(`(sk-[A-Za-z0-9_-]{8,}|whsec_[A-Za-z0-9+/=_-]{8,}|oac_[A-Za-z0-9_-]{8,}|ghp_[A-Za-z0-9_-]{8,}|wrk\.[A-Za-z0-9_-]+\.[0-9a-fA-F]{16,}|sess\.[A-Za-z0-9_-]+\.[0-9a-fA-F]{16,}|(?i:bearer)\s+[A-Za-z0-9._+/=-]{8,})`)

// ScrubSecrets redacts known token/secret shapes from log messages and fields.
func ScrubSecrets(s string) string {
	return secretScrubPattern.ReplaceAllString(s, "[REDACTED]")
}

// A model name can contain a token prefix inside a word, as in task-instruct.
// Keep the stricter substring match for logs.
var modelLabelSecret = regexp.MustCompile(`(^|[^a-zA-Z0-9])` + secretScrubPattern.String())

func ScrubModelLabel(s string) string {
	return modelLabelSecret.ReplaceAllString(s, "${1}[REDACTED]")
}

// Logger emits structured stderr JSON lines carrying trace_id when available.
type Logger struct {
	mu  sync.Mutex
	out io.Writer
}

func NewLogger(out io.Writer) *Logger {
	return &Logger{out: out}
}

func (l *Logger) Log(ctx context.Context, level, component, msg string, fields map[string]any) {
	if l == nil || l.out == nil {
		return
	}
	cleanFields := make(map[string]any, len(fields))
	for k, v := range fields {
		cleanFields[k] = ScrubSecrets(fmt.Sprint(v))
	}
	entry := map[string]any{
		"ts":        time.Now().UTC().Format(time.RFC3339Nano),
		"level":     level,
		"component": component,
		"trace_id":  TraceIDFromContext(ctx),
		"msg":       ScrubSecrets(msg),
		"fields":    cleanFields,
	}
	b, err := json.Marshal(entry)
	if err != nil {
		return
	}
	l.mu.Lock()
	_, _ = l.out.Write(append(b, '\n'))
	l.mu.Unlock()
}


type scrubbingWriter struct {
	mu  sync.Mutex
	out io.Writer
}

// NewScrubbingWriter wraps an io.Writer to scrub known secrets on every Write (e.g., stdlib log).
func NewScrubbingWriter(out io.Writer) io.Writer {
	return &scrubbingWriter{out: out}
}

func (w *scrubbingWriter) Write(p []byte) (int, error) {
	scrubbed := ScrubSecrets(string(p))
	w.mu.Lock()
	_, err := io.WriteString(w.out, scrubbed)
	w.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return len(p), nil
}
