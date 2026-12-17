package api_test

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/dispatcher"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// A sandbox that can never start must end the turn: the open tool call gets the reason
// as an error result and the work item stops, in-process and over queue.fail alike.
func TestWorkFailAnswersOpenSandboxCallsAndStops(t *testing.T) {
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

	env, err := envs.Create(ctx, "g1", "limited-env", "", "cloud", nil, contracts.RawJSON(`{"type":"limited"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := agents.PutAgent(ctx, "g1", "ag_fail", 1, contracts.RawJSON(`{"id":"ag_fail","version":1,"name":"a1","harness":{"id":"minimax-code","version":"1"},"model":{"id":"default"}}`)); err != nil {
		t.Fatal(err)
	}

	workerSrv := api.NewWorkerRPCServer(db, es, sl, bell, wq, secret)
	rpcSrv := api.NewRPCServer(db, es, sl, bell, store.NewMemoryPreviewChannel(), agents, store.NewSkillRegistry(db, nil), store.NewRunQueue(db, es, bell, store.RunQueueOptions{}), secret)
	rpcSrv.WorkQueue = wq
	rpcSrv.WorkFailer = workerSrv
	rpcSrv.InternalKey = "internal-secret-xyz"
	ts := httptest.NewServer(rpcSrv)
	defer ts.Close()

	const reason = "The sandbox could not be started: no limited networking here"
	for name, failer := range map[string]contracts.WorkFailer{
		"in-process":     workerSrv,
		"queue.fail RPC": dispatcher.NewRemoteWorkQueue(ts.URL, "internal-secret-xyz", ts.Client()),
	} {
		t.Run(name, func(t *testing.T) {
			sess, err := sessions.CreateSession(ctx, store.CreateSessionInput{
				GroupID:       "g1",
				AgentRef:      contracts.AgentRef{ID: "ag_fail"},
				EnvironmentID: env.EnvID,
				ModelAlias:    "default",
			})
			if err != nil {
				t.Fatal(err)
			}
			sid := sess.SessionID
			requestTool := func(toolUseID string) {
				t.Helper()
				if _, err := sl.Bind(contracts.ThreadRef{SessionID: sid, ThreadID: contracts.MainThreadID}, nil).RequestTool(ctx, contracts.NewEvent{
					Type: "agent.tool_use",
					Body: contracts.RawJSON(`{"tool_use_id":"` + toolUseID + `","name":"bash","tool_name":"bash","input":{"command":"echo hi"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
				}); err != nil {
					t.Fatal(err)
				}
			}
			requestTool("tu_1_" + sid)
			item, err := wq.PollScoped(ctx, "disp-test", 100, 45_000, 30_000, contracts.WorkPollScope{GroupID: "g1"})
			if err != nil || item == nil || item.SessionID != sid {
				t.Fatalf("Poll: item=%+v err=%v", item, err)
			}

			if err := failer.Fail(ctx, item.WorkID, "not-a-work-token", reason); err == nil {
				t.Fatal("a wrong work token was accepted")
			}
			if res, err := sl.GetToolResult(ctx, sid, "tu_1_"+sid); err != nil || res != nil {
				t.Fatalf("a refused Fail still wrote a result: %+v err=%v", res, err)
			}

			// The second call must be harmless: same single result, no error.
			for i := 0; i < 2; i++ {
				if err := failer.Fail(ctx, item.WorkID, item.Secret, reason); err != nil {
					t.Fatalf("Fail #%d: %v", i+1, err)
				}
			}
			res, err := sl.GetToolResult(ctx, sid, "tu_1_"+sid)
			if err != nil || res == nil {
				t.Fatalf("no tool result after Fail: err=%v", err)
			}
			var got struct {
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
				IsError bool `json:"is_error"`
			}
			if err := json.Unmarshal(res.Result, &got); err != nil || !got.IsError || len(got.Content) != 1 || got.Content[0].Type != "text" || got.Content[0].Text != reason {
				t.Fatalf("tool result = %s, want an error result carrying the reason", res.Result)
			}
			if ins, err := wq.Inspect(ctx, []string{sid}); err != nil || len(ins) != 1 || ins[0].State != string(contracts.WorkStateStopped) {
				t.Fatalf("work after Fail = %+v err=%v, want stopped", ins, err)
			}
			if again, err := wq.PollScoped(ctx, "disp-test", 50, 45_000, 30_000, contracts.WorkPollScope{GroupID: "g1"}); err != nil || again != nil {
				t.Fatalf("failed work was handed out again: %+v err=%v", again, err)
			}

			// A later tool call starts a fresh work item under a new generation.
			requestTool("tu_2_" + sid)
			next, err := wq.PollScoped(ctx, "disp-test", 100, 45_000, 30_000, contracts.WorkPollScope{GroupID: "g1"})
			if err != nil || next == nil || next.SessionID != sid || next.Generation <= item.Generation {
				t.Fatalf("Poll after a new tool call: item=%+v err=%v (first generation %d)", next, err, item.Generation)
			}
			if err := failer.Fail(ctx, next.WorkID, next.Secret, reason); err != nil {
				t.Fatalf("Fail on the next work item: %v", err)
			}
		})
	}
}
