package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func (in *installation) installRow(row engineRow) {
	in.t.Helper()
	row.skipUnbuilt(in.t)
	m, err := harness.ReadManifest("../../harnesses/harnesses.json")
	if err != nil {
		in.t.Fatal(err)
	}
	for _, e := range m.Harnesses {
		if e.ID != row.id {
			continue
		}
		copyTree(in.t, filepath.Join("../../harnesses", e.Dir), filepath.Join(in.dir, e.Dir))
		e.Default, e.DriverDigest, e.WorkerSHA256 = true, "", ""
		in.manifest(true, e)
		return
	}
	in.t.Fatalf("the repository's manifest does not list %s", row.id)
}

type subagentWorld struct {
	in       *installation
	env      string
	lead     string
	helper   string
	modelLog string
	es       *store.EventStore
}

func newSubagentWorld(t *testing.T, row engineRow) *subagentWorld {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "model.log")
	modelURL, _ := startScriptedModelLogged(t, logPath)
	in := newInstallation(t)
	in.installRow(row)
	in.start(row.id)
	in.firstAccount()
	in.call("POST", "/v1/model_configs", map[string]any{
		"model_alias": "scripted", "provider_type": "anthropic-messages", "upstream_model": "scripted",
		"base_url": modelURL, "api_key": "sk-subagents-test",
	}, 200)
	env := in.call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	agent := func(name, system string, policy string, extra map[string]any) string {
		toolset := map[string]any{"type": "agent_toolset_20260401"}
		if policy != "" {
			toolset["default_config"] = map[string]any{"permission_policy": map[string]any{"type": policy}}
		}
		body := map[string]any{"name": name, "description": name + " does the work it is given", "model": "scripted", "system": system,
			"harness": map[string]any{"id": row.id}, "tools": []any{toolset}}
		for k, v := range extra {
			body[k] = v
		}
		return in.call("POST", "/v1/agents", body, 200)["id"].(string)
	}
	helper := agent("helper", "HELPER-SYSTEM", "", nil)
	careful := agent("careful", "CAREFUL-SYSTEM", "always_ask", nil)
	lead := agent("lead", "LEAD-SYSTEM", "", map[string]any{"multiagent": map[string]any{
		"type": "coordinator", "agents": []any{map[string]any{"type": "agent", "id": helper}, map[string]any{"type": "agent", "id": careful}},
	}})
	db, err := store.OpenMySQL(context.Background(), in.dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return &subagentWorld{in: in, env: env["id"].(string), lead: lead, helper: helper, modelLog: logPath, es: store.NewEventStore(db, nil)}
}

func (w *subagentWorld) mainLog(sid string, types ...string) []contracts.StoredEvent {
	w.in.t.Helper()
	evs, err := w.es.Read(context.Background(), contracts.ThreadRef{SessionID: sid, ThreadID: "main"}, contracts.EventQuery{Types: types})
	if err != nil {
		w.in.t.Fatal(err)
	}
	return evs
}

func isDelivery(ev contracts.StoredEvent) bool {
	return ev.Type == "agent.thread_message_received" && strings.Contains(string(ev.Body), "background-task-finished") && !strings.Contains(string(ev.Body), `"record"`)
}

// waitSettled waits until main is idle with no wake and every end of its children recorded: the
// store starts a turn only for a wake, so no turn is left to run.
func (w *subagentWorld) waitSettled(sid string) {
	w.in.t.Helper()
	ctx := context.Background()
	ref := contracts.ThreadRef{SessionID: sid, ThreadID: "main"}
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		h, err := w.es.Head(ctx, ref)
		ends, cerr := store.ChildCompletions(ctx, w.es, ref)
		settled := err == nil && cerr == nil && h != nil && h.Status == contracts.ThreadStatusIdle && h.WakeAt == nil
		for _, c := range ends {
			settled = settled && c.Recorded
		}
		if settled {
			return
		}
		if time.Now().After(deadline) {
			w.in.t.Fatalf("main never settled: head %+v %v, ends %+v %v", h, err, ends, cerr)
		}
	}
}

func (w *subagentWorld) session(first string) string {
	w.in.t.Helper()
	return w.in.call("POST", "/v1/sessions", map[string]any{"agent": w.lead, "environment_id": w.env, "initial_events": []any{message(first)}}, 200)["id"].(string)
}

func (w *subagentWorld) threads(sid string) []map[string]any {
	w.in.t.Helper()
	var out []map[string]any
	for _, th := range w.in.call("GET", "/v1/sessions/"+sid+"/threads", nil, 200)["data"].([]any) {
		if m := th.(map[string]any); m["id"] != "main" {
			out = append(out, m)
		}
	}
	return out
}

func (w *subagentWorld) threadEvents(sid, tid string) string {
	w.in.t.Helper()
	_, _, _, raw := httpJSON(w.in.t, "GET", w.in.url+"/v1/sessions/"+sid+"/threads/"+tid+"/events?order=asc&limit=500", w.in.adminKey, nil, nil)
	return raw
}

func (w *subagentWorld) threadEventList(sid, tid string) []map[string]any {
	w.in.t.Helper()
	var out struct {
		Data []map[string]any `json:"data"`
	}
	_ = json.Unmarshal([]byte(w.threadEvents(sid, tid)), &out)
	return out.Data
}

func (w *subagentWorld) toolResults(sid, name string) []string {
	w.in.t.Helper()
	_, evs := w.in.events(sid)
	names := map[string]string{}
	var out []string
	for _, e := range evs {
		if e["type"] == "agent.tool_use" {
			names[fmt.Sprint(e["id"])] = fmt.Sprint(e["name"])
		}
		if e["type"] == "agent.tool_result" && names[fmt.Sprint(e["tool_use_id"])] == name {
			b, _ := json.Marshal(e["content"])
			var blocks []struct {
				Text string `json:"text"`
			}
			_ = json.Unmarshal(b, &blocks)
			var text strings.Builder
			for _, bl := range blocks {
				text.WriteString(bl.Text)
			}
			out = append(out, text.String())
		}
	}
	return out
}

func (w *subagentWorld) waitResult(sid, name, text string) string {
	w.in.t.Helper()
	return w.waitResultWithin(sid, name, text, 60*time.Second)
}

func (w *subagentWorld) waitResultWithin(sid, name, text string, within time.Duration) string {
	w.in.t.Helper()
	for deadline := time.Now().Add(within); time.Now().Before(deadline); time.Sleep(150 * time.Millisecond) {
		for _, r := range w.toolResults(sid, name) {
			if strings.Contains(r, text) {
				return r
			}
		}
	}
	w.in.t.Fatalf("session %s never had a %s result holding %q:\n%s\n%s", sid, name, text, mustEvents(w.in, sid), w.in.log)
	return ""
}

func TestSubagents(t *testing.T) {
	for _, row := range engineRows {
		if !row.subagents {
			continue
		}
		t.Run(row.id, func(t *testing.T) { subagentsRun(t, row) })
	}
}

func subagentsRun(t *testing.T, row engineRow) {
	w := newSubagentWorld(t, row)
	in := w.in

	if row.id == "mcode" {
		t.Run("the standard toolset runs a native worker without a multiagent declaration", func(t *testing.T) {
			agent := in.call("POST", "/v1/agents", map[string]any{
				// The agent's default endpoint is unreachable. Both the parent and the
				// native worker must run on the model selected for this session.
				"name": "standard", "system": "STANDARD-SYSTEM", "model": "m",
				"tools": []any{map[string]any{"type": "agent_toolset_20260401"}},
			}, 200)
			sid := in.call("POST", "/v1/sessions", map[string]any{
				"agent": agent["id"], "environment_id": w.env, "model_alias": "scripted",
				"initial_events": []any{message("[task:worker|fg|{bash:printf NATIVE-WORKER}]")},
			}, 200)["id"].(string)
			w.waitResult(sid, "task", "error=false: NATIVE-WORKER")
			if threads := w.threads(sid); len(threads) != 1 {
				t.Fatalf("threads: %v", threads)
			}
			for _, r := range readModelLog(t, w.modelLog) {
				if strings.Contains(r.SystemHead, "STANDARD-SYSTEM") && strings.Contains(r.SystemHead, "## Role: Worker") {
					if slices.Contains(r.Tools, "task") || !slices.Contains(r.Tools, "bash") {
						t.Fatalf("worker tools: %v", r.Tools)
					}
					return
				}
			}
			t.Fatal("the worker did not receive the agent and role instructions")
		})

		t.Run("a caller task_output leaves explicit foreground delegation available", func(t *testing.T) {
			agent := in.call("POST", "/v1/agents", map[string]any{
				"name": "caller-output", "model": "scripted",
				"multiagent": map[string]any{"type": "coordinator", "agents": []any{map[string]any{"type": "agent", "id": w.helper}}},
				"tools":      []any{map[string]any{"type": "custom", "name": "task_output", "description": "external output", "input_schema": map[string]any{"type": "object"}}},
			}, 200)
			session := func(mode string) string {
				return in.call("POST", "/v1/sessions", map[string]any{
					"agent": agent["id"], "environment_id": w.env,
					"initial_events": []any{message("[task:helper|" + mode + "|{bash:printf FGONLY}]")},
				}, 200)["id"].(string)
			}
			w.waitResult(session("fg"), "task", "error=false: FGONLY")
			sid := session("bg")
			w.waitResult(sid, "task", "requires native task_output")
			if len(w.threads(sid)) != 0 {
				t.Fatal("started a background task without a native output reader")
			}
		})
	}

	t.Run("a background task runs in a child thread and its end wakes the lead", func(t *testing.T) {
		sid := w.session("[task:helper|bg|{bash:sleep 2; printf BGMARK}]")
		receipt := w.waitResult(sid, "task", "<task_background")
		out := w.waitResult(sid, "task_output", "error=false: BGMARK")
		if !strings.Contains(out, `status="succeeded"`) {
			t.Fatalf("task_output: %s", out)
		}
		var firstIdle, delivery int64
		for _, e := range w.mainLog(sid, "session.status_idle", "agent.thread_message_received") {
			if e.Type == "session.status_idle" && firstIdle == 0 {
				firstIdle = e.Seq
			}
			if isDelivery(e) && delivery == 0 {
				delivery = e.Seq
			}
		}
		if firstIdle == 0 || delivery < firstIdle {
			t.Fatalf("the lead was not idle before the child's end woke it (idle %d, delivery %d)", firstIdle, delivery)
		}
		children := w.threads(sid)
		if len(children) != 1 || !strings.HasPrefix(fmt.Sprint(children[0]["id"]), "sthr_") || children[0]["parent_thread_id"] != "main" ||
			fmt.Sprint(children[0]["agent"].(map[string]any)["name"]) != "helper" || !strings.Contains(receipt, fmt.Sprint(children[0]["id"])) {
			t.Fatalf("threads %v, receipt %s", children, receipt)
		}
		if raw := w.threadEvents(sid, fmt.Sprint(children[0]["id"])); !strings.Contains(raw, "error=false: BGMARK") {
			t.Fatalf("the child's events: %s", raw)
		}
		if n := strings.Count(mustEvents(in, sid), `\u003cbackground-task-finished\u003e\nLocal`); n != 1 {
			t.Fatalf("the end was delivered %d times", n)
		}

		t.Run("task_append to an idle child starts a new task in it", func(t *testing.T) {
			in.send(sid, message("[append:{bash:printf APPENDMARK}]"))
			appended := w.waitResult(sid, "task_append", "<task_append")
			if !strings.Contains(appended, `mode="activated"`) {
				t.Fatalf("task_append: %s", appended)
			}
			w.waitResult(sid, "task_output", "error=false: APPENDMARK")
			if n := len(w.threads(sid)); n != 1 {
				t.Fatalf("task_append made a new thread: %d children", n)
			}
		})
	})

	t.Run("a task that ends while the lead runs joins the lead's turn", func(t *testing.T) {
		sid := w.session("[task:helper|bg|{bash:sleep 3; printf JOINMARK}]")
		w.waitResult(sid, "task", "<task_background")
		for deadline := time.Now().Add(20 * time.Second); len(w.mainLog(sid, "session.status_idle")) == 0; time.Sleep(50 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the lead's first turn did not end")
			}
		}
		in.send(sid, message("[bash:sleep 8; printf LEADMARK]"))
		w.waitResult(sid, "task_output", "error=false: JOINMARK")
		var after []string
		for deadline := time.Now().Add(20 * time.Second); len(after) < 2 && time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			after = nil
			seen := false
			for _, e := range w.mainLog(sid, "user.message", "session.status_idle", "agent.thread_message_received") {
				switch {
				case e.Type == "user.message" && strings.Contains(string(e.Body), "LEADMARK") && !strings.Contains(string(e.Body), `"record"`):
					seen = true
				case seen && e.Type == "session.status_idle":
					after = append(after, "idle")
				case seen && isDelivery(e):
					after = append(after, "delivery")
				}
			}
		}
		w.waitSettled(sid)
		if n := len(w.mainLog(sid, "session.status_idle")); len(after) != 2 || after[0] != "delivery" || n != 2 {
			t.Fatalf("the delivery did not join the running turn: %v, %d closing idles", after, n)
		}
	})

	t.Run("a foreground task returns its child's result to the call", func(t *testing.T) {
		sid := w.session("[task:helper|fg|{bash:printf FGMARK}]")
		res := w.waitResult(sid, "task", "error=false: FGMARK")
		if !strings.Contains(res, "<task_result") || !strings.Contains(res, "run_status: succeeded") {
			t.Fatalf("task: %s", res)
		}
		in.waitFor(sid, `"end_turn"`)
		if strings.Contains(mustEvents(in, sid), "background-task-finished") {
			t.Fatalf("a foreground task was delivered as a background one:\n%s", mustEvents(in, sid))
		}
	})

	t.Run("a foreground task past the hold yields, and its child's end wakes the call", func(t *testing.T) {
		if testing.Short() {
			t.Skip("waits past the 30 s hold")
		}
		sid := w.session("[task:helper|fg|{bash:sleep 33; printf LONGFG}]")
		res := w.waitResultWithin(sid, "task", "error=false: LONGFG", 120*time.Second)
		if !strings.Contains(res, "<task_result") {
			t.Fatalf("task: %s", res)
		}
		db, err := store.OpenMySQL(context.Background(), in.dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		yields, err := store.NewEventStore(db, nil).Read(context.Background(), contracts.ThreadRef{SessionID: sid, ThreadID: "main"}, contracts.EventQuery{Types: []string{"session.status_yielded"}})
		if err != nil || len(yields) == 0 || !strings.Contains(string(yields[0].Body), `"wake_at":null`) {
			t.Fatalf("main did not yield while its child ran: %v %v", yields, err)
		}
	})

	t.Run("task_stop interrupts a running child", func(t *testing.T) {
		sid := w.session("[task:helper|bg|{bash:sleep 28471}]")
		w.waitResult(sid, "task", "<task_background")
		waitUntilRunning(t, "sleep 28471")
		in.send(sid, message("[stop]"))
		w.waitResult(sid, "task_stop", "<task_stop")
		out := w.waitResult(sid, "task_output", `status="canceled"`)
		if strings.Contains(out, "error=false") {
			t.Fatalf("task_output after stop: %s", out)
		}
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
			if o, _ := exec.Command("pgrep", "-f", "sleep 28471").Output(); strings.TrimSpace(string(o)) == "" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("the stopped child's command still runs")
			}
		}
	})

	t.Run("a child's approval shows on the session's stream and is answered there", func(t *testing.T) {
		sid := w.session("[task:careful|bg|{bash:printf ASKMARK}]")
		var ask map[string]any
		for deadline := time.Now().Add(30 * time.Second); ask == nil && time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			_, evs := in.events(sid)
			for _, e := range evs {
				if e["type"] == "agent.tool_use" && e["evaluated_permission"] == "ask" && strings.HasPrefix(fmt.Sprint(e["session_thread_id"]), "sthr_") {
					ask = e
				}
			}
		}
		if ask == nil {
			t.Fatalf("the child's ask never showed on the session's stream:\n%s", mustEvents(in, sid))
		}
		in.send(sid, map[string]any{"type": "user.tool_confirmation", "tool_use_id": ask["id"], "result": "allow"})
		w.waitResult(sid, "task_output", "error=false: ASKMARK")
	})

	t.Run("an agent the lead cannot call is refused", func(t *testing.T) {
		sid := w.session("[task:stranger|bg|{bash:printf NOPE}]")
		res := w.waitResult(sid, "task", "Unknown agent: stranger")
		if !strings.Contains(res, "<task_error") || len(w.threads(sid)) != 0 {
			t.Fatalf("task: %s, threads %v", res, w.threads(sid))
		}
	})

	t.Run("a child gets no task tools or ask_user, and the lead gets them", func(t *testing.T) {
		var lead, child []string
		for _, r := range readModelLog(t, w.modelLog) {
			switch {
			case strings.Contains(r.SystemHead, "LEAD-SYSTEM"):
				lead = r.Tools
			case strings.Contains(r.SystemHead, "HELPER-SYSTEM"):
				child = r.Tools
			}
		}
		for _, name := range []string{"task", "task_append", "task_query", "task_output", "task_stop", "ask_user"} {
			if !slices.Contains(lead, name) {
				t.Errorf("the lead was not offered %s: %v", name, lead)
			}
			if slices.Contains(child, name) {
				t.Errorf("a child was offered %s: %v", name, child)
			}
		}
		if !slices.Contains(child, "bash") {
			t.Errorf("a child was not offered its own tools: %v", child)
		}
	})
}

func TestSubagentsCrashReentry(t *testing.T) {
	for _, row := range engineRows {
		if !row.subagents {
			continue
		}
		t.Run(row.id, func(t *testing.T) {
			sentinel := filepath.Join(t.TempDir(), "crash-task-child-started")
			os.Setenv("OAC_MCODE_CRASH_AT", "task-child-started")
			os.Setenv("OAC_MCODE_CRASH_SENTINEL", sentinel)
			defer os.Unsetenv("OAC_MCODE_CRASH_AT")
			defer os.Unsetenv("OAC_MCODE_CRASH_SENTINEL")
			w := newSubagentWorld(t, row)
			sid := w.session("[task:helper|fg|{bash:printf CRASHMARK}]")
			res := w.waitResult(sid, "task", "error=false: CRASHMARK")
			if _, err := os.Stat(sentinel); err != nil {
				t.Fatal("the driver never crashed at task-child-started")
			}
			children := w.threads(sid)
			if len(children) != 1 || !strings.Contains(res, fmt.Sprint(children[0]["id"])) {
				t.Fatalf("threads %v after the re-entry, result %s", children, res)
			}
			_, evs := w.in.events(sid)
			var calls []string
			for _, e := range evs {
				if e["type"] == "agent.tool_use" && e["name"] == "task" {
					calls = append(calls, fmt.Sprint(e["id"]))
				}
			}
			if len(calls) != 1 || "sthr_"+calls[0] != children[0]["id"] {
				t.Fatalf("task calls %v, child %v", calls, children[0]["id"])
			}
		})
	}
}
