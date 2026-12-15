// Package api implements the northbound AuthShell, dual-dialect (/cma/v1 & /v1)
// REST/SSE ControlPlane, Console IAM endpoints, /internal/rpc JSON-RPC 2.0 server,
// and test-only conformance testFacade.
package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
)

type principalContextKey struct{}

func WithPrincipal(ctx context.Context, p *contracts.AuthPrincipal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, p)
}

func PrincipalFromContext(ctx context.Context) (*contracts.AuthPrincipal, bool) {
	p, ok := ctx.Value(principalContextKey{}).(*contracts.AuthPrincipal)
	return p, ok && p != nil
}

func writeAPIError(w http.ResponseWriter, status int, env contracts.APIErrorEnvelope) {
	env.RequestID = w.Header().Get("request-id")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(env)
}

func writeStoreError(w http.ResponseWriter, err error) {
	status, env := store.ToAPIError(err)
	writeAPIError(w, status, env)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// withResponseIDs names every response. request-id identifies the request and is repeated
// as request_id in an error body. trace-id is the trace the request ran in: the caller's
// when it sent a traceparent, a new one otherwise. The tracing middleware replaces it with
// the id of the span it starts, which is the same unless tracing started the trace.
func withResponseIDs(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var id [28]byte
		_, _ = rand.Read(id[:])
		w.Header().Set("request-id", "req_"+hex.EncodeToString(id[:12]))
		traceID := hex.EncodeToString(id[12:])
		if sc, ok := telemetry.ParseTraceparent(r.Header.Get("traceparent")); ok {
			traceID = sc.TraceIDHex()
		}
		w.Header().Set("trace-id", traceID)
		next.ServeHTTP(w, r)
	})
}

// requireAdmin answers for every administrator-only route. It lets an administrator
// through and tells anyone else whom to ask; what completes "Only an administrator can".
func requireAdmin(w http.ResponseWriter, p *contracts.AuthPrincipal, what string) bool {
	if p != nil && p.Admin {
		return true
	}
	writeAPIError(w, http.StatusForbidden, contracts.NewAPIError(contracts.ErrorTypePermission,
		"Only an administrator can "+what+". Ask the administrator of this installation."))
	return false
}

// idempotencyWait is how long a duplicate waits for the first request with its
// Idempotency-Key to finish before it is told to retry.
const idempotencyWait = 10 * time.Second

// AuthMiddleware sanitizes forged identity headers, resolves credentials via AuthProvider,
// and optionally enforces 24h Idempotency-Key deduplication on writes.
func AuthMiddleware(provider contracts.AuthProvider, idem *store.IdempotencyStore, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Strip forged identity headers on ingress.
		for k := range r.Header {
			lk := strings.ToLower(k)
			if strings.HasPrefix(lk, "x-verified-") || strings.HasPrefix(lk, "x-ma-verified-") {
				delete(r.Header, k)
			}
		}

		var credential, scheme string
		if apiKey := strings.TrimSpace(r.Header.Get("x-api-key")); apiKey != "" {
			credential = apiKey
			scheme = "api_key"
		} else if auth := strings.TrimSpace(r.Header.Get("Authorization")); len(auth) > 7 && strings.EqualFold(auth[:7], "Bearer ") {
			credential = strings.TrimSpace(auth[7:])
			if strings.HasPrefix(credential, "oac_") {
				scheme = "api_key"
			} else {
				scheme = "bearer"
			}
		} else if ck, err := r.Cookie("oac_session"); err == nil && strings.TrimSpace(ck.Value) != "" {
			credential = strings.TrimSpace(ck.Value)
			scheme = "cookie"
			// The Console keeps an API key in this cookie when someone signs in with one.
			if strings.HasPrefix(credential, "oac_") {
				scheme = "api_key"
			}
		}

		explicitGroupID := strings.TrimSpace(r.Header.Get("X-Group-Id"))
		if scheme == "api_key" || (provider != nil && provider.Name() == "static-key") {
			// Per spec/plugins/http-extension-contracts.yaml: api_key is bound to a single group; strip x-group-id.
			r.Header.Del("X-Group-Id")
			explicitGroupID = ""
		}

		sanitizedHeaders := make(map[string][]string, len(r.Header))
		for k, vals := range r.Header {
			cp := make([]string, len(vals))
			copy(cp, vals)
			sanitizedHeaders[strings.ToLower(k)] = cp
		}
		clientIP, _, _ := net.SplitHostPort(r.RemoteAddr)
		if clientIP == "" {
			clientIP = r.RemoteAddr
		}
		authCtx := store.WithHTTPAuthMeta(r.Context(), store.HTTPAuthRequestMeta{
			Scheme:   scheme,
			Method:   r.Method,
			Path:     r.URL.Path,
			ClientIP: clientIP,
			Headers:  sanitizedHeaders,
		})

		// A plugin was already let in as the workspace it names (plugins.go); everyone else
		// shows a credential.
		principal, _ := PrincipalFromContext(r.Context())
		if principal == nil {
			if provider == nil {
				writeAPIError(w, http.StatusUnauthorized, contracts.NewAPIError(contracts.ErrorTypeAuthentication, "Unauthorized"))
				return
			}
			verified, valErr := provider.Verify(authCtx, credential, explicitGroupID)
			if valErr != nil {
				writeAPIError(w, valErr.Status, valErr.Payload)
				return
			}
			if verified == nil {
				writeAPIError(w, http.StatusUnauthorized, contracts.NewAPIError(contracts.ErrorTypeAuthentication, "Unauthorized"))
				return
			}
			principal = verified
		}
		r = r.WithContext(WithPrincipal(r.Context(), principal))

		idemKey := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
		isWrite := r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch || r.Method == http.MethodDelete
		if idem == nil || idemKey == "" || !isWrite {
			next.ServeHTTP(w, r)
			return
		}

		maxBuf := int64(16 << 20)
		if strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "multipart/form-data") {
			maxBuf = store.MaxFileUploadBytes + (2 << 20)
		}
		bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, maxBuf+1))
		if err == nil && int64(len(bodyBytes)) > maxBuf {
			writeAPIError(w, http.StatusRequestEntityTooLarge, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "request body exceeds maximum allowed size"))
			return
		}
		if err != nil {
			writeAPIError(w, http.StatusBadRequest, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "failed reading request body"))
			return
		}
		_ = r.Body.Close()
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))

		sum := sha256.Sum256(bodyBytes)
		reqSHA := hex.EncodeToString(sum[:])

		beginRes, err := idem.BeginWait(r.Context(), principal.GroupID, r.Method, r.URL.Path, idemKey, reqSHA, idempotencyWait)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		if beginRes.Replayed {
			ct := beginRes.ContentType
			if ct == "" {
				ct = "application/json; charset=utf-8"
			}
			w.Header().Set("Content-Type", ct)
			w.Header().Set("idempotent-replayed", "true")
			w.WriteHeader(beginRes.StatusCode)
			_, _ = w.Write(beginRes.Body)
			return
		}

		rec := &idempotencyRecorder{ResponseWriter: w, status: http.StatusOK}
		panicked := true
		defer func() {
			if panicked {
				_ = idem.AbortClaimed(context.Background(), principal.GroupID, r.Method, r.URL.Path, idemKey, beginRes.ClaimToken)
			}
		}()

		next.ServeHTTP(rec, r)
		panicked = false

		// An answer that says "not now" is not the request's answer: a server error, no
		// balance, or over the rate limit. The same key may try again.
		if rec.status >= http.StatusInternalServerError || rec.status == http.StatusPaymentRequired || rec.status == http.StatusTooManyRequests {
			_ = idem.AbortClaimed(context.Background(), principal.GroupID, r.Method, r.URL.Path, idemKey, beginRes.ClaimToken)
			return
		}
		_ = idem.CompleteClaimed(context.Background(), principal.GroupID, r.Method, r.URL.Path, idemKey, beginRes.ClaimToken, rec.status, rec.Header().Get("Content-Type"), rec.buf.Bytes())
	})
}

type idempotencyRecorder struct {
	http.ResponseWriter
	status int
	buf    bytes.Buffer
}

func (r *idempotencyRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

func (r *idempotencyRecorder) Write(p []byte) (int, error) {
	r.buf.Write(p)
	return r.ResponseWriter.Write(p)
}
