package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/dispatcher"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// setupTestQueue is the queue with the worker RPC server's way of failing a start.
type setupTestQueue struct {
	*store.MySQLWorkQueue
	contracts.WorkFailer
}

// An environment's setup script, resources and variables, from the API to the sandbox:
// they start no build; the script runs once in each sandbox of a session before the first
// command, with the environment's variables and the vault's plain value, which wins over a
// variable of the same name; it runs again in the sandbox that replaces an idle one, and a
// change reaches the same session's next sandbox. A script that fails or does not end is
// what the waiting command is answered with. A name the sandbox sets is refused.
func TestEnvironmentSetupRunsInEachNewSandbox(t *testing.T) {
	ctx := context.Background()
	decl, err := harness.MiniMaxCodeDeclaration(harness.MiniMaxCodeOptions{})
	if err != nil {
		t.Fatalf("MiniMaxCodeDeclaration: %v", err)
	}
	st := newTestStack(t, nil)
	u, _, err := st.builtin.CreateUser(ctx, "setup@example.com", "pass1234", "grp_setup")
	if err != nil {
		t.Fatal(err)
	}
	k, err := st.builtin.CreateAPIKey(ctx, "grp_setup", u.UserID, "setup-key", 0)
	if err != nil {
		t.Fatal(err)
	}
	post := func(path string, body map[string]any) map[string]any {
		t.Helper()
		code, _, obj, raw := httpJSON(t, "POST", st.srv.URL+path, k.PlainKey, nil, body)
		if code != 200 {
			t.Fatalf("POST %s: %d %s", path, code, raw)
		}
		return obj
	}

	vaultID := post("/v1/vaults", map[string]any{"display_name": "Reports"})["id"].(string)
	post("/v1/vaults/"+vaultID+"/credentials", map[string]any{"auth": map[string]any{
		"type": "environment_variable", "secret_name": "REPORTS_APP_ID", "value": "app_41c8",
	}})
	post("/v1/vaults/"+vaultID+"/credentials", map[string]any{"auth": map[string]any{
		"type": "environment_variable", "secret_name": "REPORTS_TOKEN", "secret_value": "the-real-token",
		"networking": map[string]any{"type": "limited", "allowed_hosts": []string{"api.example.com"}},
	}})
	connectModel(t, st, "grp_setup", "claude-sonnet-4-6")
	agentID := post("/v1/agents", map[string]any{
		"name": "reports", "model": "claude-sonnet-4-6", "tools": []map[string]any{{"type": "agent_toolset_20260401"}},
	})["id"].(string)

	config := func(setup string) map[string]any {
		return map[string]any{"config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}, "setup": setup,
			"resources": map[string]any{"cpus": 2, "memory_mib": 1536},
			"env":       map[string]any{"REPORTS_REGION": "cn-north", "REPORTS_APP_ID": "from-the-environment"}}}
	}
	refused := config("")
	refused["name"] = "refused"
	refused["config"].(map[string]any)["env"] = map[string]any{"HOME": "/srv"}
	if code, _, _, raw := httpJSON(t, "POST", st.srv.URL+"/v1/environments", k.PlainKey, nil, refused); code != 400 || !strings.Contains(raw, "config.env.HOME is set by the sandbox itself") {
		t.Fatalf("an environment that sets HOME: %d %s", code, raw)
	}
	body := config(`echo "$REPORTS_APP_ID" >> "$HOME/.reports"`)
	body["name"] = "reports"
	env := post("/v1/environments", body)
	envID := env["id"].(string)
	noBuild := func(env map[string]any) {
		t.Helper()
		if env["latest_build_id"] != nil || env["active_build_id"] != nil {
			t.Fatalf("a setup script started a build: %v", env)
		}
	}
	noBuild(env)
	if got := env["config"].(map[string]any)["setup"]; got != `echo "$REPORTS_APP_ID" >> "$HOME/.reports"` {
		t.Fatalf("the environment's setup script reads %q", got)
	}
	sessID := post("/v1/sessions", map[string]any{"agent": agentID, "environment_id": envID, "vault_ids": []string{vaultID}})["id"].(string)

	old := sandbox.SetupTimeout
	sandbox.SetupTimeout = 2 * time.Second
	workSecret := []byte("setup-work-secret-0123456789abcd")
	wq := store.NewWorkQueue(st.db, st.es, st.sl, st.bell, store.WorkQueueOptions{
		WorkSecret: workSecret,
		Vaults:     st.vaults,
		HarnessResolver: func(id, ver string) (contracts.HarnessDeclaration, bool) {
			return contracts.HarnessDeclaration{ID: id, Version: ver, WorkerArtifactPath: decl.WorkerArtifactPath, WorkerArtifactSHA256: decl.WorkerArtifactSHA256}, true
		},
	})
	fp, err := sandbox.NewFakeSandboxProvider(sandbox.FakeSandboxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer fp.Close()
	workerRPC := api.NewWorkerRPCServer(st.db, st.es, st.sl, st.bell, wq, workSecret)
	workerHTTP := httptest.NewServer(workerRPC)
	defer workerHTTP.Close()
	disp := dispatcher.New(dispatcher.Config{
		WorkerRPCURL:       workerHTTP.URL,
		BlockMs:            200,
		HandoffWaitMs:      5000,
		ReclaimOlderThanMs: 5000,
		WorkerIdleMs:       400,
		WorkerWaitMs:       200,
		WorkerHeartbeatMs:  300,
		OnError:            func(e error) { t.Logf("dispatcher: %v", e) },
	}, setupTestQueue{wq, workerRPC}, fp, dispatcher.NewSandboxTable(st.db, nil))
	dispCtx, dispCancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() { defer close(stopped); _ = disp.Start(dispCtx) }()
	defer func() {
		dispCancel()
		<-stopped
		sandbox.SetupTimeout = old
	}()

	ref := contracts.ThreadRef{SessionID: sessID, ThreadID: contracts.MainThreadID}
	head := st.sl.Bind(ref, nil)
	calls := 0
	// run asks for one bash command in the session's sandbox and returns its result.
	run := func(command string) (text string, isError bool) {
		t.Helper()
		calls++
		id := fmt.Sprintf("tu_setup_%d", calls)
		use, _ := json.Marshal(map[string]any{
			"tool_use_id": id, "name": "bash", "tool_name": "bash", "input": map[string]string{"command": command},
			"evaluated_permission": "allow", "dispatch": map[string]string{"kind": "sandbox"},
		})
		if wrote, err := head.RequestTool(ctx, contracts.NewEvent{Type: "agent.tool_use", Body: use}); err != nil || !wrote {
			t.Fatalf("RequestTool: wrote=%v err=%v", wrote, err)
		}
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			tw, err := st.sl.ToolWait(ctx, ref, id)
			if err != nil || tw == nil || tw.Result == nil {
				continue
			}
			var res struct {
				Content []struct{ Text string } `json:"content"`
				IsError bool                    `json:"is_error"`
			}
			if err := json.Unmarshal(tw.Result.Result, &res); err != nil || len(res.Content) == 0 {
				t.Fatalf("tool result %s: %v", tw.Result.Result, err)
			}
			return res.Content[0].Text, res.IsError
		}
		t.Fatalf("no result for %q", command)
		return "", false
	}
	// replaced waits until the idle sandbox is gone, so that the next command gets a new one.
	replaced := func() {
		t.Helper()
		for deadline := time.Now().Add(20 * time.Second); disp.ActiveCount() > 0; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the idle sandbox was not stopped")
			}
		}
	}
	sandboxes := func() int { return len(fp.CreateHistory()) }

	// The fake sandbox keeps its home with the session's files, so the file counts the runs.
	if out, isErr := run(`cat "$HOME/.reports"`); isErr || out != "app_41c8\n" {
		t.Fatalf("the first command read %q (error=%v), want what the setup script wrote", out, isErr)
	}
	if out, _ := run(`wc -l < "$HOME/.reports"`); strings.TrimSpace(out) != "1" || sandboxes() != 1 {
		t.Fatalf("after a second command in the same sandbox the script had run %q times in %d sandboxes", out, sandboxes())
	}
	if out, _ := run(`echo "$REPORTS_REGION $REPORTS_APP_ID"`); out != "cn-north app_41c8\n" {
		t.Fatalf("a command read the variables as %q", out)
	}
	if made := fp.CreateHistory()[0]; made.MemoryMiB != 1536 || made.CPUs != 2 {
		t.Fatalf("the sandbox was made with %d MiB and %d CPUs", made.MemoryMiB, made.CPUs)
	}
	replaced()
	if out, _ := run(`wc -l < "$HOME/.reports"`); strings.TrimSpace(out) != "2" || sandboxes() != 2 {
		t.Fatalf("in the sandbox that replaced the first the script had run %q times in all, in %d sandboxes", out, sandboxes())
	}

	// A change needs no build and reaches the session's next sandbox.
	noBuild(post("/v1/environments/"+envID, config("echo \"signing in with $REPORTS_TOKEN\"\necho refused >&2\nexit 3")))
	replaced()
	out, isErr := run(`echo not reached`)
	if want := "The sandbox could not be started: the environment's setup script exited with status 3:\nsigning in with [REDACTED_SECRET:REPORTS_TOKEN]\nrefused"; !isErr || out != want {
		t.Fatalf("a failing setup script answered the command with %q (error=%v)\nwant %q", out, isErr, want)
	}

	noBuild(post("/v1/environments/"+envID, config("echo waiting for a browser; sleep 30")))
	replaced()
	out, isErr = run(`echo not reached`)
	if want := "The sandbox could not be started: the environment's setup script did not finish in 2s:\nwaiting for a browser"; !isErr || out != want {
		t.Fatalf("a setup script that does not end answered the command with %q (error=%v)\nwant %q", out, isErr, want)
	}

	code, _, builds, raw := httpJSON(t, "GET", st.srv.URL+"/v1/environments/"+envID+"/builds", k.PlainKey, nil, nil)
	if code != 200 || len(builds["data"].([]any)) != 0 {
		t.Fatalf("builds of an environment with only a setup script: %d %s", code, raw)
	}
}
