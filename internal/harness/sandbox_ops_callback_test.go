package harness

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

type fakeSandboxOps struct {
	acquire func(ctx context.Context, ref contracts.ThreadRef, own *contracts.Ownership, req store.SandboxOpRequest) (store.SandboxOpAcquire, error)
	read    func(ctx context.Context, opID string) (*store.SandboxOp, error)
	cancel  func(ctx context.Context, ref contracts.ThreadRef, own *contracts.Ownership, toolUseID string, seq int) error
}

func (f *fakeSandboxOps) AcquireSandboxOp(ctx context.Context, ref contracts.ThreadRef, own *contracts.Ownership, req store.SandboxOpRequest) (store.SandboxOpAcquire, error) {
	return f.acquire(ctx, ref, own, req)
}
func (f *fakeSandboxOps) ReadSandboxOp(ctx context.Context, opID string) (*store.SandboxOp, error) {
	return f.read(ctx, opID)
}
func (f *fakeSandboxOps) CancelSandboxOp(ctx context.Context, ref contracts.ThreadRef, own *contracts.Ownership, toolUseID string, seq int) error {
	return f.cancel(ctx, ref, own, toolUseID, seq)
}

func opScope(caps ...string) *ScopeBinding {
	return &ScopeBinding{
		ScopeID:      "sc_1",
		Ref:          contracts.ThreadRef{SessionID: "sess_1", ThreadID: contracts.MainThreadID},
		Ownership:    contracts.Ownership{Kind: contracts.OwnershipThread, Generation: 1},
		Capabilities: caps,
	}
}

func opParams(t *testing.T, toolUseID string, seq int) contracts.RawJSON {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"scope_id": "sc_1",
		"ref":      contracts.ThreadRef{SessionID: "sess_1", ThreadID: contracts.MainThreadID},
		"op":       map[string]any{"tool_use_id": toolUseID, "seq": seq, "kind": "exec", "args": map[string]any{"command": "make test"}},
		"wait_ms":  0,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func callOp(t *testing.T, cb HostCallbacks, scope *ScopeBinding, params contracts.RawJSON) (contracts.SandboxOpReply, error) {
	t.Helper()
	res, err := dispatchHostCallback(context.Background(), cb, scope, "runner.sandbox.op", params)
	if err != nil {
		return contracts.SandboxOpReply{}, err
	}
	reply, ok := res.(contracts.SandboxOpReply)
	if !ok {
		t.Fatalf("want SandboxOpReply, got %T", res)
	}
	return reply, nil
}

func TestRunnerSandboxOpRefusedWithoutCapability(t *testing.T) {
	cb := HostCallbacks{SandboxOps: &fakeSandboxOps{}}
	_, err := dispatchHostCallback(context.Background(), cb, opScope(), "runner.sandbox.op", opParams(t, "call_1", 0))
	if err == nil {
		t.Fatal("a build without sandbox_ops.v1 must be refused")
	}
	if _, ok := err.(*store.InvalidInputError); !ok {
		t.Fatalf("want InvalidInputError, got %T: %v", err, err)
	}
}

func TestRunnerSandboxOpMapsAcquireOutcomes(t *testing.T) {
	scope := opScope(contracts.CapSandboxOps)

	// no_sandbox
	cb := HostCallbacks{SandboxOps: &fakeSandboxOps{acquire: func(context.Context, contracts.ThreadRef, *contracts.Ownership, store.SandboxOpRequest) (store.SandboxOpAcquire, error) {
		return store.SandboxOpAcquire{}, store.ErrNoSandbox
	}}}
	if r, _ := callOp(t, cb, scope, opParams(t, "", 0)); r.State != "no_sandbox" {
		t.Fatalf("want no_sandbox, got %+v", r)
	}

	// closed
	cb = HostCallbacks{SandboxOps: &fakeSandboxOps{acquire: func(context.Context, contracts.ThreadRef, *contracts.Ownership, store.SandboxOpRequest) (store.SandboxOpAcquire, error) {
		return store.SandboxOpAcquire{}, &store.ToolCallClosedError{ToolUseID: "call_1"}
	}}}
	if r, _ := callOp(t, cb, scope, opParams(t, "call_1", 0)); r.State != "closed" {
		t.Fatalf("want closed, got %+v", r)
	}

	// done with a result
	cb = HostCallbacks{SandboxOps: &fakeSandboxOps{acquire: func(context.Context, contracts.ThreadRef, *contracts.Ownership, store.SandboxOpRequest) (store.SandboxOpAcquire, error) {
		return store.SandboxOpAcquire{State: "done", Result: contracts.RawJSON(`{"result":{"exitCode":0}}`)}, nil
	}}}
	r, _ := callOp(t, cb, scope, opParams(t, "call_1", 0))
	if r.State != "done" || r.Error != nil || string(r.Result) != `{"exitCode":0}` {
		t.Fatalf("want done with result, got %+v", r)
	}

	// done with an error
	cb = HostCallbacks{SandboxOps: &fakeSandboxOps{acquire: func(context.Context, contracts.ThreadRef, *contracts.Ownership, store.SandboxOpRequest) (store.SandboxOpAcquire, error) {
		return store.SandboxOpAcquire{State: "done", Result: contracts.RawJSON(`{"error":{"code":"ENOENT","message":"no file"}}`)}, nil
	}}}
	r, _ = callOp(t, cb, scope, opParams(t, "call_1", 0))
	if r.State != "done" || r.Error == nil || r.Error.Code != "ENOENT" {
		t.Fatalf("want done with ENOENT error, got %+v", r)
	}
}

func TestRunnerSandboxOpWaitsThenReturnsDone(t *testing.T) {
	scope := opScope(contracts.CapSandboxOps)
	bell := store.NewLocalDoorbell()
	reads := 0
	fake := &fakeSandboxOps{
		acquire: func(context.Context, contracts.ThreadRef, *contracts.Ownership, store.SandboxOpRequest) (store.SandboxOpAcquire, error) {
			return store.SandboxOpAcquire{State: "pending", OpID: "sop_a"}, nil
		},
		read: func(context.Context, string) (*store.SandboxOp, error) {
			reads++
			if reads < 2 {
				return &store.SandboxOp{OpID: "sop_a", State: "delivered"}, nil
			}
			return &store.SandboxOp{OpID: "sop_a", State: "done", Result: contracts.RawJSON(`{"result":{"ok":true}}`)}, nil
		},
	}
	cb := HostCallbacks{SandboxOps: fake, Doorbell: bell}
	b, _ := json.Marshal(map[string]any{
		"scope_id": "sc_1",
		"ref":      scope.Ref,
		"op":       map[string]any{"tool_use_id": "call_1", "seq": 0, "kind": "exec", "args": map[string]any{}},
		"wait_ms":  2000,
	})
	r, err := callOp(t, cb, scope, b)
	if err != nil {
		t.Fatalf("wait: %v", err)
	}
	if r.State != "done" || string(r.Result) != `{"ok":true}` {
		t.Fatalf("want done after the poll flips, got %+v", r)
	}
}

func TestRunnerSandboxOpClosedWhenRowGone(t *testing.T) {
	scope := opScope(contracts.CapSandboxOps)
	fake := &fakeSandboxOps{
		acquire: func(context.Context, contracts.ThreadRef, *contracts.Ownership, store.SandboxOpRequest) (store.SandboxOpAcquire, error) {
			return store.SandboxOpAcquire{State: "pending", OpID: "sop_a"}, nil
		},
		read: func(context.Context, string) (*store.SandboxOp, error) { return nil, nil },
	}
	cb := HostCallbacks{SandboxOps: fake}
	r, _ := callOp(t, cb, scope, opParams(t, "call_1", 0))
	if r.State != "closed" {
		t.Fatalf("a vanished row (call closed) should read as closed, got %+v", r)
	}
}

func TestRunnerSandboxOpRejectsOtherThread(t *testing.T) {
	scope := opScope(contracts.CapSandboxOps)
	cb := HostCallbacks{SandboxOps: &fakeSandboxOps{}}
	b, _ := json.Marshal(map[string]any{
		"scope_id": "sc_1",
		"ref":      contracts.ThreadRef{SessionID: "sess_1", ThreadID: "child-9"},
		"op":       map[string]any{"tool_use_id": "call_1", "seq": 0, "kind": "exec", "args": map[string]any{}},
	})
	if _, err := dispatchHostCallback(context.Background(), cb, scope, "runner.sandbox.op", b); err == nil {
		t.Fatal("an op for another thread must be refused")
	} else if _, ok := err.(*store.OwnershipLostError); !ok {
		t.Fatalf("want OwnershipLostError, got %T: %v", err, err)
	}
}

func TestRunnerSandboxCancelOp(t *testing.T) {
	scope := opScope(contracts.CapSandboxOps)
	var gotID string
	var gotSeq int
	cb := HostCallbacks{SandboxOps: &fakeSandboxOps{cancel: func(_ context.Context, _ contracts.ThreadRef, _ *contracts.Ownership, id string, seq int) error {
		gotID, gotSeq = id, seq
		return nil
	}}}
	b, _ := json.Marshal(map[string]any{
		"scope_id":    "sc_1",
		"ref":         scope.Ref,
		"tool_use_id": "call_1",
		"seq":         3,
	})
	res, err := dispatchHostCallback(context.Background(), cb, scope, "runner.sandbox.cancelOp", b)
	if err != nil || res != "ok" {
		t.Fatalf("cancelOp: res=%v err=%v", res, err)
	}
	if gotID != "call_1" || gotSeq != 3 {
		t.Fatalf("cancel passed through wrong key: %s/%d", gotID, gotSeq)
	}
}

// runner.files.attach puts a file of the scope's own session at a path, while the drive holds the
// lease, and passes the bytes as they came.
func TestRunnerFilesAttachUsesTheScopeSession(t *testing.T) {
	type call struct {
		group, session, path, mime string
		data                       []byte
	}
	var got []call
	held := true
	cb := HostCallbacks{
		VerifyMainLease: func(context.Context, contracts.ThreadRef, contracts.Ownership) (bool, error) { return held, nil },
		AttachSessionFile: func(_ context.Context, groupID, sessionID, mountPath, mimeType string, data []byte) (any, error) {
			got = append(got, call{groupID, sessionID, mountPath, mimeType, data})
			return map[string]any{"mount_path": mountPath}, nil
		},
	}
	scope := opScope()
	scope.GroupID = "grp_1"
	params := contracts.RawJSON(`{"scope_id":"sc_1","mountPath":"/mnt/session/uploads/sevt_1/image-1.png","mimeType":"image/png","data":"QUJD"}`)
	if _, err := dispatchHostCallback(context.Background(), cb, scope, "runner.files.attach", params); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].group != "grp_1" || got[0].session != "sess_1" || got[0].path != "/mnt/session/uploads/sevt_1/image-1.png" || got[0].mime != "image/png" || string(got[0].data) != "ABC" {
		t.Fatalf("attached %+v", got)
	}
	held = false
	if _, err := dispatchHostCallback(context.Background(), cb, scope, "runner.files.attach", params); err == nil {
		t.Fatal("a drive that lost its lease attached a file")
	}
}
