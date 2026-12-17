package api_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// The sandbox_ops.v1 channel over the worker RPC: the runner enqueues operations of a released
// call, the worker claims them (dlv: is written once), reports a result, and later sees the call
// closed. The channel is refused to a build that does not declare the capability.
func TestWorkerSandboxOpsRoundTrip(t *testing.T) {
	ctx := context.Background()
	db := openConsoleTestDB(t)
	es := store.NewEventStore(db, nil)
	bell := store.NewLocalDoorbell()
	sl := store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell})
	agents := store.NewAgentRegistry(db, nil)
	envs := store.NewEnvironmentStore(db, nil)
	sessions := store.NewSessionMetadataStore(db, es, agents, envs, bell, nil)
	sessions.SetHarnessResolver(anyHarness)
	secret := []byte("0123456789abcdef0123456789abcdef")
	wq := store.NewWorkQueue(db, es, sl, bell, store.WorkQueueOptions{WorkSecret: secret})
	workerSrv := api.NewWorkerRPCServer(db, es, sl, bell, wq, secret)
	allowOps := true
	workerSrv.SandboxOpsFor = func(context.Context, string) (bool, error) { return allowOps, nil }
	worker := httptest.NewServer(workerSrv)
	defer worker.Close()

	env, err := envs.Create(ctx, "g1", "env", "", "cloud", nil, contracts.RawJSON(`{"type":"unrestricted"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := agents.PutAgent(ctx, "g1", "ag_ops", 1, contracts.RawJSON(`{"id":"ag_ops","version":1,"name":"a1","harness":{"id":"builtin","version":"1"},"model":{"id":"default"}}`)); err != nil {
		t.Fatal(err)
	}
	sess, err := sessions.CreateSession(ctx, store.CreateSessionInput{GroupID: "g1", AgentRef: contracts.AgentRef{ID: "ag_ops"}, EnvironmentID: env.EnvID, ModelAlias: "default"})
	if err != nil {
		t.Fatal(err)
	}
	sid := sess.SessionID
	ref := contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID}

	// Seed a run lease so the runner (here, the store calls) can enqueue; request a released call.
	now, _ := es.Now(ctx)
	if _, err := db.ExecContext(ctx, `UPDATE run_leases SET epoch = 1, owner = 'r', lease_until = ? WHERE session_id = ? AND thread_id = 'main'`, now+60_000, sid); err != nil {
		t.Fatal(err)
	}
	if _, err := sl.Bind(ref, nil).RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use",
		Body: contracts.RawJSON(`{"tool_use_id":"call_x","name":"bash","tool_name":"bash","input":{"command":"make test"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox_ops","idempotent":false,"result_timeout_ms":120000}}`),
	}); err != nil {
		t.Fatal(err)
	}
	item, err := wq.PollScoped(ctx, "disp-test", 100, 45_000, 30_000, contracts.WorkPollScope{GroupID: "g1"})
	if err != nil || item == nil {
		t.Fatalf("Poll: item=%+v err=%v", item, err)
	}

	runOwn := &contracts.Ownership{Kind: contracts.OwnershipThread, Generation: 1}
	op0, err := sl.EnqueueSandboxOp(ctx, ref, runOwn, store.SandboxOpRequest{ToolUseID: "call_x", Seq: 0, Kind: "exec", Args: contracts.RawJSON(`{"command":"make test"}`)})
	if err != nil {
		t.Fatalf("enqueue op0: %v", err)
	}

	call := func(method string, params any) (json.RawMessage, string, int) {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": []any{params}})
		req, _ := http.NewRequest("POST", worker.URL, bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+item.Secret)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var out struct {
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		if out.Error != nil {
			return nil, out.Error.Message, out.Error.Code
		}
		return out.Result, "", 0
	}

	// The worker claims the queued op; dlv: is written for the call.
	raw, msg, _ := call("sandbox.ops", map[string]any{"wait_ms": 0, "journal_calls": []string{}})
	if msg != "" {
		t.Fatalf("sandbox.ops: %s", msg)
	}
	var claimed struct {
		Current bool `json:"current"`
		Ops     []struct {
			OpID      string `json:"op_id"`
			ToolUseID string `json:"tool_use_id"`
			Kind      string `json:"kind"`
			Journal   bool   `json:"journal"`
		} `json:"ops"`
	}
	if err := json.Unmarshal(raw, &claimed); err != nil {
		t.Fatalf("decode ops: %v (%s)", err, raw)
	}
	if !claimed.Current || len(claimed.Ops) != 1 || claimed.Ops[0].OpID != op0 || !claimed.Ops[0].Journal {
		t.Fatalf("claim: %s", raw)
	}
	if dlv, err := sl.Events().ByDedupe(ctx, sid, contracts.DedupeSandboxDelivered("call_x")); err != nil || dlv == nil {
		t.Fatalf("dlv not written on claim: %v", err)
	}

	// The worker reports the operation's result.
	outcome, msg, _ := call("sandbox.opResult", map[string]any{"op_id": op0, "result": map[string]any{"exitCode": 0, "stdout": "ok"}})
	if msg != "" || string(outcome) != `"accepted"` {
		t.Fatalf("opResult: outcome=%s msg=%s", outcome, msg)
	}
	op, err := sl.ReadSandboxOp(ctx, op0)
	if err != nil || op == nil || op.State != "done" {
		t.Fatalf("op not done after result: %+v err=%v", op, err)
	}

	// The call closes; a poll naming it as journaled hears that it is closed.
	if _, err := sl.Bind(ref, runOwn).PutToolResult(ctx, "call_x", contracts.RawJSON(`{"content":[{"type":"text","text":"done"}],"is_error":false}`)); err != nil {
		t.Fatalf("close call: %v", err)
	}
	raw, msg, _ = call("sandbox.ops", map[string]any{"wait_ms": 0, "journal_calls": []string{"call_x"}})
	if msg != "" {
		t.Fatalf("sandbox.ops after close: %s", msg)
	}
	var afterClose struct {
		ClosedCalls []string `json:"closed_calls"`
	}
	_ = json.Unmarshal(raw, &afterClose)
	if len(afterClose.ClosedCalls) != 1 || afterClose.ClosedCalls[0] != "call_x" {
		t.Fatalf("closed_calls should name call_x: %s", raw)
	}

	// A build without the capability is refused the channel.
	allowOps = false
	_, msg, code := call("sandbox.ops", map[string]any{"wait_ms": 0})
	if msg == "" || code != contracts.JSONRPCMethodNotFound {
		t.Fatalf("channel should be refused without the capability: msg=%s code=%d", msg, code)
	}
}
