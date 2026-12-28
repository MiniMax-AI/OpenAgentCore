package dispatcher

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
)

func TestFileSandboxTablePersistenceAndUniqueness(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "state", "sandboxes.json")
	now := int64(1000)
	ft, err := NewFileSandboxTable(path, func() int64 { return now })
	if err != nil {
		t.Fatalf("NewFileSandboxTable: %v", err)
	}

	r1, err := ft.UpsertCreating(ctx, "grp_1", "sess_1", 1, "microsandbox", "vol-sess_1", "envb_1")
	if err != nil {
		t.Fatalf("UpsertCreating g1: %v", err)
	}
	if r1.Attempt != 1 || r1.State != "creating" {
		t.Fatalf("unexpected initial row: %+v", r1)
	}
	now = 1100
	r1Retry, err := ft.UpsertCreating(ctx, "grp_1", "sess_1", 1, "microsandbox", "vol-sess_1", "envb_1")
	if err != nil {
		t.Fatalf("UpsertCreating retry: %v", err)
	}
	if r1Retry.SandboxID != r1.SandboxID || r1Retry.Attempt != 2 {
		t.Fatalf("expected atomic attempt increment preserving sandbox_id: %+v vs %+v", r1Retry, r1)
	}
	if err := ft.MarkRunning(ctx, r1.SandboxID, "msb_1"); err != nil {
		t.Fatalf("MarkRunning: %v", err)
	}

	r2, err := ft.UpsertCreating(ctx, "grp_1", "sess_1", 2, "microsandbox", "vol-sess_1", "envb_1")
	if err != nil {
		t.Fatalf("UpsertCreating g2: %v", err)
	}
	if err := ft.MarkState(ctx, r1.SandboxID, "stopped", "generation_superseded"); err != nil {
		t.Fatalf("MarkState: %v", err)
	}

	// Reload from disk and verify durable state + HasPriorGeneration + ListNonDeleted
	reloaded, err := NewFileSandboxTable(path, func() int64 { return now })
	if err != nil {
		t.Fatalf("reload FileSandboxTable: %v", err)
	}
	hasPrior, err := reloaded.HasPriorGeneration(ctx, "sess_1", 2)
	if err != nil || !hasPrior {
		t.Fatalf("expected HasPriorGeneration=true, got %v err=%v", hasPrior, err)
	}
	rows, err := reloaded.ListNonDeleted(ctx)
	if err != nil || len(rows) != 2 {
		t.Fatalf("expected 2 non-deleted rows, got %d err=%v", len(rows), err)
	}
	if err := reloaded.MarkVolumeDeleted(ctx, "sess_1"); err != nil {
		t.Fatalf("MarkVolumeDeleted: %v", err)
	}
	afterDel, _ := reloaded.ListNonDeleted(ctx)
	if len(afterDel) != 0 {
		t.Fatalf("expected 0 non-deleted rows after MarkVolumeDeleted, got %+v", afterDel)
	}
	if r2.SandboxID == "" {
		t.Fatal("empty sandbox ID")
	}
}

func TestRemoteWorkQueueTraceparentAndRPC(t *testing.T) {
	var mu sync.Mutex
	var seenMethods []string
	var seenTraceparents []string
	var seenAuths []string
	var seenScope contracts.WorkPollScope

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req remoteRPCRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Fatalf("decode req: %v", err)
		}
		mu.Lock()
		seenMethods = append(seenMethods, req.Method)
		seenTraceparents = append(seenTraceparents, r.Header.Get("traceparent"))
		seenAuths = append(seenAuths, r.Header.Get("Authorization"))
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "queue.poll":
			var p struct {
				Scope contracts.WorkPollScope `json:"scope"`
			}
			b, _ := json.Marshal(req.Params[0])
			_ = json.Unmarshal(b, &p)
			mu.Lock()
			seenScope = p.Scope
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result": contracts.WorkItem{
					WorkID:     "work_sess_1:1",
					SessionID:  "sess_1",
					Generation: 1,
					Secret:     "sec_1",
				},
			})
		case "memory.sync":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": contracts.MemorySyncResult{Changes: []contracts.MemoryChange{{Path: "/old.md"}}}})
		case "queue.ack", "work.reportDegradedRebuild", "queue.confirmDeleted":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": nil})
		case "queue.stop":
			_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": true})
		case "queue.inspect":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []contracts.WorkInspection{{SessionID: "sess_1", Generation: 1, State: "active"}},
			})
		case "queue.pendingDeletes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"result":  []contracts.PendingVolumeDelete{{SessionID: "sess_old"}},
			})
		default:
			t.Fatalf("unexpected method: %s", req.Method)
		}
	}))
	defer srv.Close()

	rwq := NewRemoteWorkQueue(srv.URL, "edge_tok_123", srv.Client())
	tel := telemetry.New(telemetry.Config{ServiceName: "test", TraceSampleRatio: 1.0})
	ctx, sp := tel.Tracer.StartSpan(context.Background(), "dispatcher.test")
	defer sp.End()

	item, err := rwq.PollScoped(ctx, "disp-1", 100, 5000, 1000, contracts.WorkPollScope{
		GroupID:         "grp_edge",
		EnvironmentType: "self_hosted",
	})
	if err != nil || item == nil || item.SessionID != "sess_1" {
		t.Fatalf("PollScoped failed: item=%+v err=%v", item, err)
	}
	if err := rwq.Ack(ctx, item.WorkID, "disp-1"); err != nil {
		t.Fatalf("Ack: %v", err)
	}
	stopped, err := rwq.Stop(ctx, item.WorkID, item.Secret)
	if err != nil || !stopped {
		t.Fatalf("Stop: stopped=%v err=%v", stopped, err)
	}
	ins, err := rwq.Inspect(ctx, []string{"sess_1"})
	if err != nil || len(ins) != 1 || ins[0].SessionID != "sess_1" {
		t.Fatalf("Inspect: ins=%+v err=%v", ins, err)
	}
	dels, err := rwq.PendingDeletesScoped(ctx, 10, contracts.WorkPollScope{GroupID: "grp_edge", EnvironmentType: "self_hosted"})
	if err != nil || len(dels) != 1 {
		t.Fatalf("PendingDeletesScoped: dels=%+v err=%v", dels, err)
	}
	if err := rwq.ConfirmDeleted(ctx, "sess_old"); err != nil {
		t.Fatalf("ConfirmDeleted: %v", err)
	}
	if err := rwq.ReportDegradedRebuild(ctx, "sess_1", 2, "rebuilt"); err != nil {
		t.Fatalf("ReportDegradedRebuild: %v", err)
	}
	if res, err := rwq.SyncFromSession(ctx, contracts.MemorySync{GroupID: "grp_edge", SessionID: "sess_1", StoreID: "ms_1"}); err != nil || len(res.Changes) != 1 {
		t.Fatalf("SyncFromSession: res=%+v err=%v", res, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if seenScope.GroupID != "grp_edge" || seenScope.EnvironmentType != "self_hosted" {
		t.Fatalf("unexpected scope forwarded: %+v", seenScope)
	}
	for i, tp := range seenTraceparents {
		if tp == "" {
			t.Fatalf("missing traceparent on call %d (%s)", i, seenMethods[i])
		}
		if seenAuths[i] != "Bearer edge_tok_123" {
			t.Fatalf("unexpected auth header on call %d: %q", i, seenAuths[i])
		}
	}
}

func TestRemoteAckDistinguishesOwnershipLoss(t *testing.T) {
	for _, cause := range []error{&store.OwnershipLostError{}, errors.New("temporary failure")} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_ = json.NewEncoder(w).Encode(remoteRPCResponse{Error: store.EncodeJSONRPCError(cause)})
		}))
		err := NewRemoteWorkQueue(srv.URL, "", nil).Ack(t.Context(), "work_1_sess_x", "owner")
		srv.Close()
		if err == nil || errors.Is(err, contracts.ErrOwnershipLost) != errors.Is(cause, contracts.ErrOwnershipLost) {
			t.Fatalf("Ack(%v) returned %v", cause, err)
		}
	}
}
