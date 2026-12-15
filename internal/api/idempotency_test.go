package api_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// A duplicate that arrives while the first request is still running waits for it and gets
// its answer; it is told to retry only when the first does not finish in time.
func TestIdempotencyDuplicateWaitsForTheFirst(t *testing.T) {
	ctx := context.Background()
	idem := store.NewIdempotencyStore(openConsoleTestDB(t), nil)
	begin := func(key string, wait time.Duration) (*store.IdempotencyBeginResult, error) {
		return idem.BeginWait(ctx, "grp_wait", "POST", "/v1/agents", key, "sha-1", wait)
	}

	first, err := begin("k1", 0)
	if err != nil || !first.Acquired {
		t.Fatalf("the first request claims the key: %+v %v", first, err)
	}
	type answer struct {
		res *store.IdempotencyBeginResult
		err error
	}
	waiting := make(chan answer, 1)
	go func() {
		res, err := begin("k1", 5*time.Second)
		waiting <- answer{res, err}
	}()
	select {
	case a := <-waiting:
		t.Fatalf("the duplicate did not wait: %+v %v", a.res, a.err)
	case <-time.After(300 * time.Millisecond):
	}
	if err := idem.CompleteClaimed(ctx, "grp_wait", "POST", "/v1/agents", "k1", first.ClaimToken, 200, "application/json", []byte(`{"id":"agent_1"}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case a := <-waiting:
		if a.err != nil || !a.res.Replayed || a.res.StatusCode != 200 || string(a.res.Body) != `{"id":"agent_1"}` {
			t.Errorf("the duplicate after the first finished: %+v %v", a.res, a.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the duplicate never got the first request's answer")
	}

	// The first never finishes: the duplicate gives up after its wait with 409.
	if _, err := begin("k2", 0); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	_, err = begin("k2", 400*time.Millisecond)
	status, env := store.ToAPIError(err)
	if err == nil || status != http.StatusConflict || env.Error.Type != contracts.ErrorTypeConflict {
		t.Errorf("a duplicate of a request that does not finish: want 409 conflict_error, got %d %+v", status, env.Error)
	}
	if waited := time.Since(started); waited < 400*time.Millisecond || waited > 3*time.Second {
		t.Errorf("the duplicate waited %s, want about 400ms", waited)
	}

	// Another request under a key that is taken is refused at once, running or finished.
	for _, key := range []string{"k1", "k2"} {
		_, err := idem.BeginWait(ctx, "grp_wait", "POST", "/v1/agents", key, "sha-2", 5*time.Second)
		if status, env := store.ToAPIError(err); err == nil || status != http.StatusBadRequest || env.Error.Type != contracts.ErrorTypeInvalidRequest {
			t.Errorf("key %s with a different request: want 400 invalid_request_error, got %d %+v", key, status, env.Error)
		}
	}
}

// An answer that says "not now" is not kept: the same key runs the request again.
func TestIdempotencyDoesNotKeepRefusals(t *testing.T) {
	idem := store.NewIdempotencyStore(openConsoleTestDB(t), nil)
	auth := store.NewStaticKeyAuthProvider(map[string]contracts.AuthPrincipal{"k": {GroupID: "grp_refuse", SubjectID: "s"}})

	for _, refusal := range []int{http.StatusTooManyRequests, http.StatusPaymentRequired, http.StatusServiceUnavailable} {
		var calls atomic.Int32
		srv := httptest.NewServer(api.AuthMiddleware(auth, idem, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if calls.Add(1) == 1 {
				w.WriteHeader(refusal)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		})))
		send := func() *http.Response {
			req, _ := http.NewRequest("POST", srv.URL+"/v1/things", strings.NewReader(`{}`))
			req.Header.Set("x-api-key", "k")
			req.Header.Set("Idempotency-Key", "retry-"+strconv.Itoa(refusal))
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			return resp
		}
		if resp := send(); resp.StatusCode != refusal {
			t.Fatalf("%d: the first answer: %d", refusal, resp.StatusCode)
		}
		if resp := send(); resp.StatusCode != 200 || resp.Header.Get("idempotent-replayed") != "" || calls.Load() != 2 {
			t.Errorf("%d: the retry with the same key: %d, replayed %q, handler ran %d times", refusal, resp.StatusCode, resp.Header.Get("idempotent-replayed"), calls.Load())
		}
		if resp := send(); resp.StatusCode != 200 || resp.Header.Get("idempotent-replayed") != "true" || calls.Load() != 2 {
			t.Errorf("%d: once answered, the key replays: %d, replayed %q, handler ran %d times", refusal, resp.StatusCode, resp.Header.Get("idempotent-replayed"), calls.Load())
		}
		srv.Close()
	}
}
