package telemetry

import (
	"bufio"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// NormalizeRoute maps arbitrary HTTP request paths onto a fixed set of route templates
// (collapsing unknown paths to "_unmatched") to strictly bound Prometheus label cardinality.
func NormalizeRoute(path string) string {
	clean := strings.TrimSpace(path)
	if clean == "" || clean == "/" {
		return "/"
	}
	if clean == "/rpc" {
		return "/rpc"
	}
	if clean == "/ma" || strings.HasPrefix(clean, "/ma/") {
		return "/ma/*"
	}
	if clean == "/healthz" || clean == "/readyz" || clean == "/metrics" {
		return clean
	}

	segs := strings.Split(strings.Trim(clean, "/"), "/")
	if len(segs) == 0 {
		return "/"
	}

	// Console routes (/console/* and /v1/console/*)
	if segs[0] == "console" || (len(segs) >= 2 && segs[0] == "v1" && segs[1] == "console") {
		base := "/console"
		rest := segs[1:]
		if segs[0] == "v1" {
			base = "/v1/console"
			rest = segs[2:]
		}
		switch {
		case len(rest) == 1:
			switch rest[0] {
			case "bootstrap", "signup", "sandbox", "workspaces", "groups", "api_keys":
				return base + "/" + rest[0]
			}
		case len(rest) == 2 && rest[0] == "auth":
			switch rest[1] {
			case "login", "logout", "me":
				return base + "/auth/" + rest[1]
			}
		case len(rest) == 2 && rest[0] == "api_keys":
			return base + "/api_keys/:id"
		case len(rest) == 2 && rest[0] == "groups":
			return base + "/groups/:id"
		case len(rest) == 3 && rest[0] == "groups" && rest[2] == "members":
			return base + "/groups/:id/members"
		case len(rest) == 4 && rest[0] == "groups" && rest[2] == "members":
			return base + "/groups/:id/members/:id"
		}
		return "_unmatched"
	}

	// Worker RPC & Work spec routes
	if len(segs) == 4 && segs[0] == "v1" && segs[1] == "work" {
		switch segs[3] {
		case "sandbox-spec", "state":
			return "/v1/work/:id/" + segs[3]
		}
	}
	if len(segs) == 3 && segs[0] == "v1" && segs[1] == "oauth" && segs[2] == "callback" {
		return "/v1/oauth/callback"
	}
	if len(segs) == 3 && segs[0] == "v1" && segs[1] == "connect" {
		return "/v1/connect/:token"
	}
	if len(segs) == 4 && segs[0] == "v1" && segs[1] == "hooks" {
		if segs[2] == "triggers" || segs[2] == "channels" {
			return "/v1/hooks/" + segs[2] + "/:id"
		}
	}
	if len(segs) >= 3 && segs[0] == "v1" && segs[1] == "worker" {
		if len(segs) == 5 && segs[2] == "sessions" {
			switch segs[4] {
			case "stream", "pending-tool-calls", "claims", "tool-results", "heartbeat":
				return "/v1/worker/sessions/:id/" + segs[4]
			}
		}
		return "_unmatched"
	}

	var prefix string
	var rest []string
	switch {
	case len(segs) >= 2 && segs[0] == "v1":
		prefix = "/v1"
		rest = segs[1:]
	case len(segs) >= 3 && segs[0] == "cma" && segs[1] == "v1":
		prefix = "/cma/v1"
		rest = segs[2:]
	default:
		return "_unmatched"
	}

	normSub := normalizeAPISubroute(rest)
	if normSub == "" {
		return "_unmatched"
	}
	return prefix + normSub
}

func normalizeAPISubroute(rest []string) string {
	n := len(rest)
	if n == 0 {
		return ""
	}
	switch rest[0] {
	case "agents":
		switch n {
		case 1:
			return "/agents"
		case 2:
			return "/agents/:id"
		case 3:
			if rest[2] == "versions" || rest[2] == "archive" || rest[2] == "connect" {
				return "/agents/:id/" + rest[2]
			}
		case 4:
			if rest[2] == "connect" {
				return "/agents/:id/connect/:id"
			}
		}
	case "skills":
		switch n {
		case 1:
			return "/skills"
		case 2:
			return "/skills/:id"
		case 3:
			if rest[2] == "archive" || rest[2] == "versions" {
				return "/skills/:id/" + rest[2]
			}
		case 4:
			if rest[2] == "versions" {
				return "/skills/:id/versions/:version"
			}
		case 5:
			if rest[2] == "versions" && rest[4] == "content" {
				return "/skills/:id/versions/:version/content"
			}
		}
	case "files":
		switch n {
		case 1:
			return "/files"
		case 2:
			return "/files/:id"
		case 3:
			if rest[2] == "content" {
				return "/files/:id/content"
			}
		}
	case "vaults":
		switch n {
		case 1:
			return "/vaults"
		case 2:
			return "/vaults/:id"
		case 3:
			if rest[2] == "archive" || rest[2] == "credentials" || rest[2] == "credentials:connect" || rest[2] == "audit" {
				return "/vaults/:id/" + rest[2]
			}
		case 4:
			if rest[2] == "credentials" {
				return "/vaults/:id/credentials/:id"
			}
			if rest[2] == "oauth" && rest[3] == "clients" {
				return "/vaults/:id/oauth/clients"
			}
		case 5:
			if rest[2] == "credentials" && rest[3] == "oauth" && rest[4] == "connect" {
				return "/vaults/:id/credentials/oauth/connect"
			}
			if rest[2] == "credentials" && (rest[4] == "archive" || rest[4] == "mcp_oauth_validate" || rest[4] == "refresh") {
				return "/vaults/:id/credentials/:id/" + rest[4]
			}
			if rest[2] == "oauth" && rest[3] == "clients" {
				return "/vaults/:id/oauth/clients/:id"
			}
		}
	case "memory_stores":
		if n == 1 {
			return "/memory_stores"
		}
		if n == 2 {
			return "/memory_stores/:id"
		}
		switch rest[2] {
		case "archive":
			if n == 3 {
				return "/memory_stores/:id/archive"
			}
		case "memories":
			if n == 3 {
				return "/memory_stores/:id/memories"
			}
			return "/memory_stores/:id/memories/:path"
		case "memory_versions":
			if n == 3 {
				return "/memory_stores/:id/memory_versions"
			}
			if n == 4 {
				return "/memory_stores/:id/memory_versions/:id"
			}
			if n == 5 && rest[4] == "redact" {
				return "/memory_stores/:id/memory_versions/:id/redact"
			}
		}
	case "environments":
		switch n {
		case 1:
			return "/environments"
		case 2:
			return "/environments/:id"
		case 3:
			if rest[2] == "archive" || rest[2] == "builds" {
				return "/environments/:id/" + rest[2]
			}
		case 4:
			if rest[2] == "builds" {
				return "/environments/:id/builds/:id"
			}
		case 5:
			if rest[2] == "builds" && (rest[4] == "status" || rest[4] == "logs") {
				return "/environments/:id/builds/:id/" + rest[4]
			}
		}
	case "sessions":
		switch n {
		case 1:
			return "/sessions"
		case 2:
			return "/sessions/:id"
		case 3:
			switch rest[2] {
			case "archive", "events", "stream", "resources", "answers", "outcomes", "threads", "trace":
				return "/sessions/:id/" + rest[2]
			}
		case 4:
			switch rest[2] {
			case "resources":
				return "/sessions/:id/resources/:id"
			case "threads":
				return "/sessions/:id/threads/:id"
			case "outcomes":
				return "/sessions/:id/outcomes/:id"
			case "events":
				if rest[3] == "stream" {
					return "/sessions/:id/events/stream"
				}
			}
		case 5:
			if rest[2] == "threads" && (rest[4] == "events" || rest[4] == "stream" || rest[4] == "outcomes" || rest[4] == "archive") {
				return "/sessions/:id/threads/:id/" + rest[4]
			}
		case 6:
			if rest[2] == "threads" && rest[4] == "events" && rest[5] == "stream" {
				return "/sessions/:id/threads/:id/events/stream"
			}
		}
	case "webhook_endpoints":
		switch n {
		case 1:
			return "/webhook_endpoints"
		case 2:
			return "/webhook_endpoints/:id"
		case 3:
			if rest[2] == "rotate_secret" {
				return "/webhook_endpoints/:id/rotate_secret"
			}
		}
	case "webhooks":
		if n == 1 {
			return "/webhooks"
		}
		if n == 2 {
			return "/webhooks/:id"
		}
	case "usage":
		if n == 2 && rest[1] == "segments" {
			return "/usage/segments"
		}
	case "edge_dispatchers":
		if n == 1 {
			return "/edge_dispatchers"
		}
		if n == 2 {
			return "/edge_dispatchers/:id"
		}
	case "automations":
		switch n {
		case 1:
			return "/automations"
		case 2:
			if rest[1] == "preview-schedule" {
				return "/automations/preview-schedule"
			}
			return "/automations/:id"
		case 3:
			switch rest[2] {
			case "pause", "resume", "archive", "run", "runs":
				return "/automations/:id/" + rest[2]
			}
		case 4:
			if rest[2] == "runs" {
				return "/automations/:id/runs/:id"
			}
		}
	case "channels":
		if n >= 2 && (rest[1] == "connections" || rest[1] == "bindings") {
			if n == 2 {
				return "/channels/" + rest[1]
			}
			if n == 3 {
				return "/channels/" + rest[1] + "/:id"
			}
		}
	case "models":
		if n == 1 {
			return "/models"
		}
		if n == 2 {
			return "/models/:id"
		}
	case "model_configs":
		if n == 1 {
			return "/model_configs"
		}
		if n == 2 {
			return "/model_configs/:alias"
		}
	}
	return ""
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Flush() {
	if f, ok := sr.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (sr *statusRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := sr.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("hijack unsupported")
	}
	return h.Hijack()
}

// HTTPMiddleware propagates W3C traceparent and records ma_server_http_request_* metrics.
func (t *Telemetry) HTTPMiddleware(next http.Handler) http.Handler {
	if t == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		if tp := r.Header.Get("traceparent"); tp != "" {
			if sc, ok := ParseTraceparent(tp); ok {
				ctx = ContextWithSpanContext(ctx, sc)
			}
		}
		route := NormalizeRoute(r.URL.Path)
		ctx, span := t.Tracer.StartSpan(ctx, "http."+r.Method+" "+route, "http.method", r.Method, "http.route", route)
		if tpOut := TraceparentFromContext(ctx); tpOut != "" {
			w.Header().Set("traceparent", tpOut)
			w.Header().Set("trace-id", span.SpanContext().TraceIDHex())
		}
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(rec, r.WithContext(ctx))
		span.SetAttr("http.status_code", strconv.Itoa(rec.status))
		span.End()

		if t.Metrics != nil {
			durMs := float64(time.Since(start).Microseconds()) / 1000.0
			errType := "none"
			if rec.status >= 500 {
				errType = "server_error"
			} else if rec.status >= 400 {
				errType = "client_error"
			}
			stCode := strconv.Itoa(rec.status)
			t.Metrics.HTTPRequestDurationMs.Observe(durMs, route, stCode, errType)
			t.Metrics.HTTPRequestTotal.Inc(route, stCode, errType)
		}
	})
}
