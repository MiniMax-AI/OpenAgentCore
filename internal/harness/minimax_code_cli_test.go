package harness

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

type cliMockSessionLog struct {
	contracts.SessionLog
	mu         sync.Mutex
	unconsumed []contracts.StoredEvent
	events     []contracts.StoredEvent
	nextSeq    int64
}

func (m *cliMockSessionLog) UnconsumedInputs(_ context.Context, _ contracts.ThreadRef) ([]contracts.StoredEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.unconsumed) == 0 {
		return []contracts.StoredEvent{}, nil
	}
	out := make([]contracts.StoredEvent, len(m.unconsumed))
	copy(out, m.unconsumed)
	return out, nil
}

func (m *cliMockSessionLog) Read(_ context.Context, _ contracts.ThreadRef, q contracts.EventQuery) ([]contracts.StoredEvent, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]contracts.StoredEvent, 0, len(m.events))
	if q.Order == "desc" {
		for i := len(m.events) - 1; i >= 0; i-- {
			out = append(out, m.events[i])
		}
		return out, nil
	}
	out = append(out, m.events...)
	return out, nil
}

func (m *cliMockSessionLog) Bind(_ contracts.ThreadRef, _ *contracts.Ownership) contracts.BoundSessionWriter {
	return &cliMockWriter{log: m}
}

type cliMockWriter struct {
	contracts.BoundSessionWriter
	log *cliMockSessionLog
}

func (w *cliMockWriter) Append(_ context.Context, events []contracts.NewEvent, _ contracts.AppendOptions) ([]contracts.StoredEvent, error) {
	w.log.mu.Lock()
	defer w.log.mu.Unlock()
	out := make([]contracts.StoredEvent, 0, len(events))
	for _, ne := range events {
		w.log.nextSeq++
		var b struct {
			InputEventID string `json:"input_event_id"`
		}
		_ = json.Unmarshal(ne.Body, &b)
		if b.InputEventID != "" {
			kept := make([]contracts.StoredEvent, 0, len(w.log.unconsumed))
			for _, u := range w.log.unconsumed {
				if "sevt_"+itoaSimple(u.Seq) != b.InputEventID {
					kept = append(kept, u)
				}
			}
			w.log.unconsumed = kept
		}
		ev := contracts.StoredEvent{
			SessionID: "sess_cli_1",
			ThreadID:  "main",
			Seq:       w.log.nextSeq,
			EventID:   "sevt_" + itoaSimple(w.log.nextSeq),
			Type:      ne.Type,
			Body:      ne.Body,
			CreatedAt: time.Now().UnixMilli(),
		}
		w.log.events = append(w.log.events, ev)
		out = append(out, ev)
	}
	return out, nil
}

func itoaSimple(v int64) string {
	if v == 0 {
		return "0"
	}
	buf := [20]byte{}
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	return string(buf[i:])
}

type cliMockAgents struct {
	contracts.AgentConfigs
	tools string // the agent's tools; the toolset when empty
}

func (a *cliMockAgents) GetSessionAgent(_ context.Context, _ string) (contracts.RawJSON, error) {
	tools := a.tools
	if tools == "" {
		tools = `[{"type":"agent_toolset_20260401"}]`
	}
	return contracts.RawJSON(`{"id":"ag_cli","system":"You are a concise test assistant.","tools":` + tools + `}`), nil
}

type cliMockPreviews struct {
	contracts.PreviewChannel
	mu      sync.Mutex
	batches [][]contracts.RawJSON
}

func (p *cliMockPreviews) Append(_ context.Context, _ string, previews []contracts.RawJSON) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.batches = append(p.batches, previews)
	return nil
}

func TestMiniMaxCodeCLIDeclarationAndDriveStreamJSON(t *testing.T) {
	tmpDir := t.TempDir()
	argsLog := filepath.Join(tmpDir, "mcode_args.log")
	stdinLog := filepath.Join(tmpDir, "mcode_stdin.log")
	configLog := filepath.Join(tmpDir, "mcode_config.log")
	mockMcode := filepath.Join(tmpDir, "mcode")
	script := `#!/usr/bin/env node
const fs = require("fs");
fs.appendFileSync(process.env.TEST_ARGS_LOG, process.argv.slice(2).join(" ") + "\n");
// The config file is gone once the turn ends, so keep what it said, and any key in the environment.
const configFlag = process.argv.find((a) => a.startsWith("--config=")) || "";
fs.appendFileSync(process.env.TEST_CONFIG_LOG, (configFlag ? fs.readFileSync(configFlag.slice(9), "utf8") : "no --config") + "\n");
fs.appendFileSync(process.env.TEST_CONFIG_LOG, "env keys: " + [process.env.ANTHROPIC_API_KEY, process.env.OPENAI_API_KEY, process.env.OPENAI_BASE_URL].join(",") + "\n");
let stdin = "";
process.stdin.on("data", (d) => { stdin += d; });
process.stdin.on("end", () => {
  fs.appendFileSync(process.env.TEST_STDIN_LOG, stdin);
  let parsedIn;
  try {
    parsedIn = JSON.parse(stdin);
  } catch (e) {
    process.stderr.write("--input-format json requires valid JSON\n");
    process.exit(2);
  }
  if (!parsedIn || typeof parsedIn.prompt !== "string") {
    process.stderr.write("--input-format json accepts a JSON string or an object with string prompt\n");
    process.exit(2);
  }
  const hasSession = process.argv.some((a) => a === "--session=cli_sess_1");
  const modelFlag = process.argv.find((a) => a.startsWith("--model=")) || "";
  if (modelFlag && !modelFlag.slice(8).includes("/")) {
    process.stderr.write("--model must use provider/model\n");
    process.exit(2);
  }
  if (process.env.TEST_SLEEP_CANCEL === "1") {
    process.stdout.write(JSON.stringify({ schemaVersion: 1, sequence: 1, type: "exec.started", sessionId: "cli_sess_slow" }) + "\n");
    setTimeout(() => process.exit(0), 10000);
    return;
  }
  const reply = hasSession ? "resumed ok" : "hello from mcode";
  process.stdout.write(JSON.stringify({ schemaVersion: 1, sequence: 1, type: "exec.started", sessionId: "cli_sess_1" }) + "\n");
  process.stdout.write(JSON.stringify({ schemaVersion: 1, sequence: 2, type: hasSession ? "session.resumed" : "session.started", sessionId: "cli_sess_1" }) + "\n");
  process.stdout.write(JSON.stringify({ schemaVersion: 1, sequence: 3, type: "turn.started", sessionId: "cli_sess_1" }) + "\n");
  process.stdout.write(JSON.stringify({ schemaVersion: 1, sequence: 4, type: "item.started", sessionId: "cli_sess_1", item: { id: "r1", type: "reasoning", contentDelta: "plan..." } }) + "\n");
  process.stdout.write(JSON.stringify({ schemaVersion: 1, sequence: 5, type: "item.completed", sessionId: "cli_sess_1", item: { id: "r1", type: "reasoning", content: "plan..." } }) + "\n");
  process.stdout.write(JSON.stringify({ schemaVersion: 1, sequence: 6, type: "item.started", sessionId: "cli_sess_1", item: { id: "m1", type: "agent_message", contentDelta: reply } }) + "\n");
  process.stdout.write(JSON.stringify({ schemaVersion: 1, sequence: 7, type: "item.completed", sessionId: "cli_sess_1", item: { id: "m1", type: "agent_message", content: reply } }) + "\n");
  process.stdout.write(JSON.stringify({ schemaVersion: 1, sequence: 8, type: "turn.completed", sessionId: "cli_sess_1", model: modelFlag ? modelFlag.slice(8) : "anthropic/MiniMax-Text-01", usage: { inputTokens: 10, outputTokens: 5, reasoningTokens: 3, cacheReadTokens: 4, cacheWriteTokens: 2, totalTokens: 15 }, usageSource: "completed_responses", usageIncomplete: false }) + "\n");
  process.stdout.write(JSON.stringify({ schemaVersion: 1, sequence: 9, type: "exec.completed", sessionId: "cli_sess_1", result: { status: "succeeded", finalText: reply } }) + "\n");
});
`
	if err := os.WriteFile(mockMcode, []byte(script), 0o755); err != nil {
		t.Fatalf("write mock mcode: %v", err)
	}

	resolvedBin, err := ResolveMcodeBinary(mockMcode)
	if err != nil || resolvedBin == "" {
		t.Fatalf("ResolveMcodeBinary: %v", err)
	}

	// Intentionally use opts.McodeBin WITHOUT OAC_MCODE_BIN in env, and strip node from PATH to verify process.execPath PATH prepending.
	decl, err := MiniMaxCodeCLIDeclaration(MiniMaxCodeCLIOptions{McodeBin: mockMcode})
	if err != nil {
		t.Fatalf("MiniMaxCodeCLIDeclaration: %v", err)
	}
	if decl.ID != MiniMaxCodeCLIHarnessID || decl.SupportsResumeByCallID {
		t.Fatalf("unexpected decl: %+v", decl)
	}

	logMock := &cliMockSessionLog{
		unconsumed: []contracts.StoredEvent{{
			SessionID: "sess_cli_1",
			ThreadID:  "main",
			Seq:       1,
			EventID:   "sevt_1",
			Type:      "user.message",
			Body:      contracts.RawJSON(`{"content":[{"type":"text","text":"turn 1 hi"}]}`),
		}},
		nextSeq: 1,
	}
	previewsMock := &cliMockPreviews{}
	env := []string{
		"PATH=/bin:/usr/bin",
		"TMPDIR=" + tmpDir,
		"HOME=" + tmpDir,
		"TEST_ARGS_LOG=" + argsLog,
		"TEST_STDIN_LOG=" + stdinLog,
		"TEST_CONFIG_LOG=" + configLog,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	dp, err := SpawnDriverProcess(ctx, decl, HostCallbacks{
		Log:      logMock,
		Agents:   &cliMockAgents{},
		Previews: previewsMock,
	}, env)
	if err != nil {
		t.Fatalf("SpawnDriverProcess: %v", err)
	}
	defer dp.Close()

	ref := contracts.ThreadRef{SessionID: "sess_cli_1", ThreadID: "main"}
	own := contracts.Ownership{Kind: contracts.OwnershipThread, Generation: 1}

	// Turn 1
	res1, err := dp.Drive(ctx, ScopeBinding{ScopeID: "sc_1", Ref: ref, Ownership: own}, contracts.DriveParams{
		ScopeID:   "sc_1",
		SessionID: "sess_cli_1",
		ThreadID:  "main",
		LLM:       contracts.DriverLLMConfig{Model: "MiniMax-Text-01", API: contracts.ModelProtocolAnthropicMessages, BaseURL: "http://127.0.0.1:9999", APIKey: "sk-test"},
	})
	if err != nil || !res1.Closed || res1.Error != "" {
		t.Fatalf("turn 1 Drive: res=%+v err=%v", res1, err)
	}

	// Turn 2 should pass --session=cli_sess_1 automatically
	logMock.mu.Lock()
	logMock.nextSeq++
	logMock.unconsumed = []contracts.StoredEvent{{
		SessionID: "sess_cli_1",
		ThreadID:  "main",
		Seq:       logMock.nextSeq,
		EventID:   "sevt_" + itoaSimple(logMock.nextSeq),
		Type:      "user.message",
		Body:      contracts.RawJSON(`{"content":[{"type":"text","text":"turn 2 resume"}]}`),
	}}
	logMock.mu.Unlock()

	res2, err := dp.Drive(ctx, ScopeBinding{ScopeID: "sc_2", Ref: ref, Ownership: own}, contracts.DriveParams{
		ScopeID:   "sc_2",
		SessionID: "sess_cli_1",
		ThreadID:  "main",
		LLM:       contracts.DriverLLMConfig{Model: "MiniMax-Text-01", API: contracts.ModelProtocolOpenAICompletions, BaseURL: "https://llm.example.com/", APIKey: "sk-other"},
	})
	if err != nil || !res2.Closed || res2.Error != "" {
		t.Fatalf("turn 2 Drive: res=%+v err=%v", res2, err)
	}

	argsBytes, _ := os.ReadFile(argsLog)
	argsTxt := string(argsBytes)
	if !strings.Contains(argsTxt, "exec --output-format=stream-json --input=- --input-format=json") {
		t.Fatalf("unexpected mcode args: %q", argsTxt)
	}
	if !strings.Contains(argsTxt, "--model=custom_provider:oac/MiniMax-Text-01") {
		t.Fatalf("expected the model of the turn's own provider, got: %q", argsTxt)
	}
	// Each turn's address, key and protocol reach the CLI in the provider it is started
	// with, and nowhere else: a key in the environment would go to the CLI's own endpoint.
	configBytes, _ := os.ReadFile(configLog)
	configTxt := string(configBytes)
	for _, want := range []string{
		`{"custom_provider":{"oac":{"api":"anthropic-messages","options":{"baseURL":"http://127.0.0.1:9999","apiKey":"sk-test"},"models":{"MiniMax-Text-01":{}}}}}`,
		`{"custom_provider":{"oac":{"api":"openai-completions","options":{"baseURL":"https://llm.example.com/v1","apiKey":"sk-other"},"models":{"MiniMax-Text-01":{}}}}}`,
	} {
		if !strings.Contains(configTxt, want) {
			t.Fatalf("the CLI's config lacks %s, got: %s", want, configTxt)
		}
	}
	if strings.Count(configTxt, "env keys: ,,\n") != 2 {
		t.Fatalf("the model config leaked into the CLI's environment: %s", configTxt)
	}
	if !strings.Contains(argsTxt, "--session=cli_sess_1") {
		t.Fatalf("expected turn 2 to pass --session=cli_sess_1, got: %q", argsTxt)
	}
	stdinBytes, _ := os.ReadFile(stdinLog)
	if !strings.Contains(string(stdinBytes), `"prompt":"turn 1 hi"`) || !strings.Contains(string(stdinBytes), `"prompt":"turn 2 resume"`) {
		t.Fatalf("unexpected stdin log: %q", string(stdinBytes))
	}

	// Verify EventLog writes (user.message, span.model_request_end, agent.message, session.status_idle, no errors)
	logMock.mu.Lock()
	evCopy := make([]contracts.StoredEvent, len(logMock.events))
	copy(evCopy, logMock.events)
	logMock.mu.Unlock()
	sawAgentMsg := false
	sawSpanEnd := false
	for _, ev := range evCopy {
		if ev.Type == "session.error" {
			t.Fatalf("unexpected session.error in EventLog: %s", string(ev.Body))
		}
		if ev.Type == "span.model_request_end" {
			sawSpanEnd = true
			// The turn's usage, in the counts the server sums; reasoning tokens are not added.
			if !strings.Contains(string(ev.Body), `"model_usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":4,"cache_creation_input_tokens":2}`) || !strings.Contains(string(ev.Body), `"model":"MiniMax-Text-01"`) {
				t.Fatalf("expected the model and model_usage in span.model_request_end, got: %s", string(ev.Body))
			}
		}
		if ev.Type == "agent.message" && strings.Contains(string(ev.Body), "resumed ok") {
			sawAgentMsg = true
			if !strings.Contains(string(ev.Body), `"cli_session_id":"cli_sess_1"`) {
				t.Fatalf("expected cli_session_id stored on agent.message: %s", string(ev.Body))
			}
		}
	}
	if !sawAgentMsg || !sawSpanEnd {
		t.Fatalf("missing expected EventLog entries: sawAgentMsg=%v sawSpanEnd=%v", sawAgentMsg, sawSpanEnd)
	}

	// Verify PreviewChannel text_start uses index: 0 after thinking
	previewsMock.mu.Lock()
	var pvAll strings.Builder
	for _, b := range previewsMock.batches {
		for _, item := range b {
			pvAll.Write(item)
			pvAll.WriteByte('\n')
		}
	}
	previewsMock.mu.Unlock()
	if !strings.Contains(pvAll.String(), `"type":"text_start"`) || !strings.Contains(pvAll.String(), `"index":0`) {
		t.Fatalf("expected text_start with index:0, got: %s", pvAll.String())
	}

	// Verify temp dirs cleaned up after Drive
	matches, _ := filepath.Glob(filepath.Join(tmpDir, "oac-mcode-cli-*"))
	if len(matches) != 0 {
		t.Fatalf("expected temp prompt dirs cleaned up, found: %v", matches)
	}

	// Cancel kills running child mcode process
	slowEnv := append(env, "TEST_SLEEP_CANCEL=1")
	dpSlow, err := SpawnDriverProcess(ctx, decl, HostCallbacks{
		Log: &cliMockSessionLog{
			unconsumed: []contracts.StoredEvent{{
				SessionID: "sess_cli_2",
				ThreadID:  "main",
				Seq:       1,
				EventID:   "sevt_1",
				Type:      "user.message",
				Body:      contracts.RawJSON(`{"content":[{"type":"text","text":"cancel me"}]}`),
			}},
			nextSeq: 1,
		},
		Agents:   &cliMockAgents{},
		Previews: previewsMock,
	}, slowEnv)
	if err != nil {
		t.Fatalf("SpawnDriverProcess slow: %v", err)
	}
	defer dpSlow.Close()

	driveErrCh := make(chan contracts.DriveResult, 1)
	go func() {
		r, _ := dpSlow.Drive(ctx, ScopeBinding{
			ScopeID:   "sc_cancel",
			Ref:       contracts.ThreadRef{SessionID: "sess_cli_2", ThreadID: "main"},
			Ownership: contracts.Ownership{Kind: contracts.OwnershipThread, Generation: 1},
		}, contracts.DriveParams{ScopeID: "sc_cancel", SessionID: "sess_cli_2", ThreadID: "main",
			LLM: contracts.DriverLLMConfig{Model: "MiniMax-Text-01", API: contracts.ModelProtocolAnthropicMessages, BaseURL: "http://127.0.0.1:9999"}})
		driveErrCh <- r
	}()
	time.Sleep(150 * time.Millisecond)
	if err := dpSlow.Cancel(ctx, "sc_cancel", "test_cancel"); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	select {
	case r := <-driveErrCh:
		if !r.Lost {
			t.Fatalf("expected cancelled drive to return Lost=true, got %+v", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for cancelled cli drive to exit")
	}
}

// A turn that comes without a model address is refused before the CLI starts: the CLI
// would send it, with whatever key it has, to the endpoint of its own profile. So is the
// turn of an agent that lists no toolset: the CLI would run it with its own tools.
func TestMiniMaxCodeCLIRefusesWhatItCannotHonour(t *testing.T) {
	tmpDir := t.TempDir()
	ran := filepath.Join(tmpDir, "ran")
	mockMcode := filepath.Join(tmpDir, "mcode")
	if err := os.WriteFile(mockMcode, []byte("#!/bin/sh\ntouch \"$TEST_RAN\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	decl, err := MiniMaxCodeCLIDeclaration(MiniMaxCodeCLIOptions{McodeBin: mockMcode})
	if err != nil {
		t.Fatal(err)
	}
	whole := contracts.DriverLLMConfig{Model: "MiniMax-Text-01", API: contracts.ModelProtocolAnthropicMessages, BaseURL: "http://127.0.0.1:9999", APIKey: "sk-test"}
	for _, tc := range []struct {
		llm         contracts.DriverLLMConfig
		tools, want string
	}{
		{contracts.DriverLLMConfig{Model: "MiniMax-Text-01", API: contracts.ModelProtocolAnthropicMessages, APIKey: "sk-test"}, "", "needs a model config with an address and a model name"},
		{contracts.DriverLLMConfig{API: contracts.ModelProtocolAnthropicMessages, BaseURL: "http://127.0.0.1:9999", APIKey: "sk-test"}, "", "needs a model config with an address and a model name"},
		{whole, `[]`, "cannot run an agent without the toolset"},
		{whole, `[{"type":"custom","name":"lookup","description":"","input_schema":{}}]`, "cannot run an agent without the toolset"},
	} {
		llm := tc.llm
		logMock := &cliMockSessionLog{
			unconsumed: []contracts.StoredEvent{{SessionID: "sess_cli_3", ThreadID: "main", Seq: 1, EventID: "sevt_1", Type: "user.message", Body: contracts.RawJSON(`{"content":[{"type":"text","text":"hi"}]}`)}},
			nextSeq:    1,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		dp, err := SpawnDriverProcess(ctx, decl, HostCallbacks{Log: logMock, Agents: &cliMockAgents{tools: tc.tools}, Previews: &cliMockPreviews{}},
			[]string{"PATH=/bin:/usr/bin", "TMPDIR=" + tmpDir, "HOME=" + tmpDir, "TEST_RAN=" + ran})
		if err != nil {
			t.Fatalf("SpawnDriverProcess: %v", err)
		}
		res, err := dp.Drive(ctx, ScopeBinding{ScopeID: "sc_3", Ref: contracts.ThreadRef{SessionID: "sess_cli_3", ThreadID: "main"}, Ownership: contracts.Ownership{Kind: contracts.OwnershipThread, Generation: 1}},
			contracts.DriveParams{ScopeID: "sc_3", SessionID: "sess_cli_3", ThreadID: "main", LLM: llm})
		dp.Close()
		cancel()
		if err != nil || !res.Closed {
			t.Fatalf("Drive with %+v: res=%+v err=%v", llm, res, err)
		}
		var types, refusal string
		for _, ev := range logMock.events {
			types += ev.Type + " "
			if ev.Type == "session.error" {
				refusal = string(ev.Body)
			}
		}
		if !strings.Contains(refusal, tc.want) || !strings.HasSuffix(types, "session.error session.status_idle ") {
			t.Errorf("a turn with %+v and tools %s: want it refused, got %s%s", llm, tc.tools, types, refusal)
		}
		if _, err := os.Stat(ran); err == nil {
			t.Fatalf("the CLI was started for a turn with %+v and tools %s", llm, tc.tools)
		}
	}
}

func TestMiniMaxCodeCLIRequiresCompletedExecution(t *testing.T) {
	nodeBin, err := ResolveNodeBinary("")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, frames string
		wantError    bool
	}{
		{"empty output", "", true},
		{"partial message", `{"schemaVersion":1,"type":"item.updated","sessionId":"cli_partial","item":{"type":"agent_message","contentDelta":"unfinished"}}` + "\n", true},
		{"missing result status", `{"schemaVersion":1,"type":"exec.completed","sessionId":"cli_partial","result":{}}` + "\n", true},
		{"completed", `{"schemaVersion":1,"type":"exec.completed","sessionId":"cli_done","result":{"status":"succeeded","finalText":"finished"}}` + "\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			t.Setenv("OAC_MCODE_BIN", nodeBin)
			t.Setenv("OAC_MCODE_CWD", tmpDir)
			frames, err := json.Marshal(tc.frames)
			if err != nil {
				t.Fatal(err)
			}
			// Node runs the file named "exec" passed by the driver. This exercises the
			// real child-process and JSON-RPC paths without a model or a shell script.
			script := "process.stdin.resume(); process.stdin.on('end', () => process.stdout.write(" + string(frames) + "));\n"
			if err := os.WriteFile(filepath.Join(tmpDir, "exec"), []byte(script), 0o600); err != nil {
				t.Fatal(err)
			}
			decl, err := MiniMaxCodeCLIDeclaration(MiniMaxCodeCLIOptions{McodeBin: nodeBin})
			if err != nil {
				t.Fatal(err)
			}
			logMock := &cliMockSessionLog{
				unconsumed: []contracts.StoredEvent{{SessionID: "sess_cli_incomplete", ThreadID: "main", Seq: 1, EventID: "sevt_1", Type: "user.message", Body: contracts.RawJSON(`{"content":[{"type":"text","text":"finish the job"}]}`)}},
				nextSeq:    1,
			}
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			dp, err := SpawnDriverProcess(ctx, decl, HostCallbacks{Log: logMock, Agents: &cliMockAgents{}, Previews: &cliMockPreviews{}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer dp.Close()
			result, err := dp.Drive(ctx, ScopeBinding{ScopeID: "sc_incomplete", Ref: contracts.ThreadRef{SessionID: "sess_cli_incomplete", ThreadID: "main"}, Ownership: contracts.Ownership{Kind: contracts.OwnershipThread, Generation: 1}},
				contracts.DriveParams{ScopeID: "sc_incomplete", SessionID: "sess_cli_incomplete", ThreadID: "main", LLM: contracts.DriverLLMConfig{Model: "test-model", API: contracts.ModelProtocolAnthropicMessages, BaseURL: "http://127.0.0.1:9999", APIKey: "test-key"}})
			if err != nil || !result.Closed {
				t.Fatalf("Drive: result=%+v err=%v", result, err)
			}
			var gotError, gotMessage bool
			var stopReason string
			for _, event := range logMock.events {
				switch event.Type {
				case "session.error":
					gotError = true
					if !strings.Contains(string(event.Body), "exec.completed") {
						t.Errorf("missing completion diagnostic: %s", event.Body)
					}
				case "agent.message":
					gotMessage = true
				case "session.status_idle":
					var body struct {
						StopReason struct {
							Type string `json:"type"`
						} `json:"stop_reason"`
					}
					if err := json.Unmarshal(event.Body, &body); err != nil {
						t.Fatal(err)
					}
					stopReason = body.StopReason.Type
				}
			}
			if gotError != tc.wantError {
				t.Errorf("session.error=%v, want %v", gotError, tc.wantError)
			}
			if tc.wantError {
				if stopReason != "retries_exhausted" || gotMessage {
					t.Errorf("incomplete execution was published as successful: stop_reason=%q agent.message=%v", stopReason, gotMessage)
				}
			} else if stopReason != "end_turn" || !gotMessage {
				t.Errorf("completed execution: stop_reason=%q agent.message=%v", stopReason, gotMessage)
			}
		})
	}
}
