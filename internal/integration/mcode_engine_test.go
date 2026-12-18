package integration_test

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// mcodeCoreDir is the built core the driver loads. It is gitignored (the Dockerfile builds it from
// the locked tag), so a checkout without it skips these tests loudly rather than failing.
const mcodeCoreDir = "../../harnesses/mcode/core"

// mcodeDriverEngine installs the real mcode engine (driver + adapter + core + worker) into the
// installation and seals its manifest. The engine is not the default; an agent selects it.
func mcodeDriverEngine(in *installation) {
	in.t.Helper()
	if _, err := os.Stat(filepath.Join(mcodeCoreDir, "harness.mjs")); err != nil {
		in.t.Skip("the mcode core is not built (harnesses/mcode/core); CI builds it from the locked tag")
	}
	dir := filepath.Join(in.dir, "mcode")
	for _, item := range []string{"driver.mjs", "worker.mjs", "package.json", "adapter", "core"} {
		copyTree(in.t, filepath.Join("../../harnesses/mcode", item), filepath.Join(dir, item))
	}
	e := harness.ManifestEntry{
		ID: "mcode", Version: "1", Dir: "mcode", Worker: "worker.mjs",
		Protocol:        contracts.HarnessProtocolVersion,
		Capabilities:    []string{contracts.CapResumeByCallID, contracts.CapSandboxOps, contracts.CapSkills},
		ModelProtocols:  []string{"anthropic-messages", "openai-completions"},
		Thinking:        true,
		IdempotentTools: []string{"read", "grep", "glob"},
	}
	e.Driver.Runtime = "node"
	e.Driver.Command = []string{"driver.mjs"}
	in.manifest(true, e)
}

// mcodeAndBuiltinEngines installs both the mcode engine and the repository's builtin engine, so a
// parity run can compare agents that differ only in harness.id.
func mcodeAndBuiltinEngines(in *installation) {
	in.t.Helper()
	if _, err := os.Stat(filepath.Join(mcodeCoreDir, "harness.mjs")); err != nil {
		in.t.Skip("the mcode core is not built (harnesses/mcode/core); CI builds it from the locked tag")
	}
	mcodeDir := filepath.Join(in.dir, "mcode")
	for _, item := range []string{"driver.mjs", "worker.mjs", "package.json", "adapter", "core"} {
		copyTree(in.t, filepath.Join("../../harnesses/mcode", item), filepath.Join(mcodeDir, item))
	}
	builtinDir := filepath.Join(in.dir, "builtin")
	for _, item := range []string{"driver.mjs", "worker.mjs", "package.json", "runtime", "web-fetch.mjs", "dist"} {
		copyTree(in.t, filepath.Join("../../harnesses/builtin", item), filepath.Join(builtinDir, item))
	}
	builtin := harness.ManifestEntry{
		ID: "builtin", Version: "1", Dir: "builtin", Worker: "dist/worker.bundle.mjs", Default: true,
		Protocol:        contracts.HarnessProtocolVersion,
		Capabilities:    []string{contracts.CapCustomTools, contracts.CapMCP, contracts.CapResumeByCallID, contracts.CapSkills, contracts.CapSubagents, contracts.CapSubmitCustomToolResult},
		ModelProtocols:  []string{"anthropic-messages", "openai-completions"},
		Thinking:        true,
		IdempotentTools: []string{"read", "grep", "glob"},
	}
	builtin.Driver.Runtime = "node"
	builtin.Driver.Command = []string{"driver.mjs"}
	mcode := harness.ManifestEntry{
		ID: "mcode", Version: "1", Dir: "mcode", Worker: "worker.mjs",
		Protocol:        contracts.HarnessProtocolVersion,
		Capabilities:    []string{contracts.CapResumeByCallID, contracts.CapSandboxOps, contracts.CapSkills},
		ModelProtocols:  []string{"anthropic-messages", "openai-completions"},
		Thinking:        true,
		IdempotentTools: []string{"read", "grep", "glob"},
	}
	mcode.Driver.Runtime = "node"
	mcode.Driver.Command = []string{"driver.mjs"}
	in.manifest(true, builtin, mcode)
}

// mcodeAgentSession wires a scripted model, creates an mcode agent and a cloud session, and starts
// it with the first message.
func mcodeAgentSession(in *installation, modelURL, firstText string) string {
	in.t.Helper()
	in.firstAccount()
	in.call("POST", "/v1/model_configs", map[string]any{
		"model_alias": "scripted", "provider_type": "anthropic-messages", "upstream_model": "scripted",
		"base_url": modelURL, "api_key": "sk-mcode-test",
	}, 200)
	env := in.call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	agent := in.call("POST", "/v1/agents", map[string]any{
		"name": "coder", "model": "scripted", "harness": map[string]any{"id": "mcode"},
		"tools": []any{map[string]any{"type": "agent_toolset_20260401"}},
	}, 200)
	s := in.call("POST", "/v1/sessions", map[string]any{"agent": agent["id"], "environment_id": env["id"], "initial_events": []any{message(firstText)}}, 200)
	return s["id"].(string)
}

// mcodeAskSession wires an mcode agent whose tools all require confirmation (always_ask) and starts
// a session with the first message.
func mcodeAskSession(in *installation, modelURL, firstText string) string {
	in.t.Helper()
	in.firstAccount()
	in.call("POST", "/v1/model_configs", map[string]any{
		"model_alias": "scripted", "provider_type": "anthropic-messages", "upstream_model": "scripted",
		"base_url": modelURL, "api_key": "sk-mcode-test",
	}, 200)
	env := in.call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	agent := in.call("POST", "/v1/agents", map[string]any{
		"name": "asker", "model": "scripted", "harness": map[string]any{"id": "mcode"},
		"tools": []any{map[string]any{"type": "agent_toolset_20260401", "default_config": map[string]any{"permission_policy": map[string]any{"type": "always_ask"}}}},
	}, 200)
	s := in.call("POST", "/v1/sessions", map[string]any{"agent": agent["id"], "environment_id": env["id"], "initial_events": []any{message(firstText)}}, 200)
	return s["id"].(string)
}

// confirm answers the session's open (unresolved) tool call with allow or deny. It waits for a
// tool call that has neither a result nor a confirmation yet, so it never answers a stale call
// from an earlier turn.
func confirm(in *installation, sid, decision string) {
	in.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		_, evs := in.events(sid)
		resolved := map[string]bool{}
		for _, e := range evs {
			if e["type"] == "agent.tool_result" {
				if id, _ := e["tool_use_id"].(string); id != "" {
					resolved[id] = true
				}
			}
			if e["type"] == "user.tool_confirmation" {
				if id, _ := e["tool_use_id"].(string); id != "" {
					resolved[id] = true
				}
			}
		}
		var open string
		for _, e := range evs {
			if e["type"] == "agent.tool_use" {
				if id, _ := e["id"].(string); id != "" && !resolved[id] {
					open = id
				}
			}
		}
		if open != "" {
			in.send(sid, map[string]any{"type": "user.tool_confirmation", "tool_use_id": open, "result": decision})
			return
		}
	}
	in.t.Fatalf("no open tool call to confirm:\n%s", in.log)
}

// TestMcodeApprovals is the U8 approvals check: always_ask gives requires_action; allow resumes the
// same call and runs it; deny runs nothing.
func TestMcodeApprovals(t *testing.T) {
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")

	// allow: the call runs after the confirmation and its output comes back (the "error=false: "
	// echo appears only once the tool actually ran, not in the input text).
	sid := mcodeAskSession(in, modelURL, "[bash:printf APPROVEDMARK]")
	confirm(in, sid, "allow")
	in.waitFor(sid, "error=false: APPROVEDMARK")

	// deny: the command never runs, so its successful-run echo never appears.
	before := strings.Count(mustEvents(in, sid), `"type":"session.status_idle"`)
	in.send(sid, message("[bash:printf DENIEDMARK]"))
	confirm(in, sid, "deny")
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if strings.Count(mustEvents(in, sid), `"type":"session.status_idle"`) > before {
			break
		}
	}
	if raw := mustEvents(in, sid); strings.Contains(raw, "error=false: DENIEDMARK") {
		t.Fatalf("the denied command ran:\n%s", raw)
	}
}

// TestMcodeInterrupt is the U8 interrupt check: an interrupt during a long command kills it and
// leaves the thread idle interrupted, with one result for the call.
func TestMcodeInterrupt(t *testing.T) {
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	sid := mcodeAgentSession(in, modelURL, "[bash:sleep 28463]")

	// Wait until the command is running in the sandbox.
	running := false
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		out, _ := exec.Command("pgrep", "-f", "sleep 28463").Output()
		if strings.TrimSpace(string(out)) != "" {
			running = true
			break
		}
	}
	if !running {
		t.Fatalf("the command never started:\n%s", in.log)
	}

	in.send(sid, map[string]any{"type": "user.interrupt"})
	in.waitFor(sid, `"interrupted"`)

	// The sleep process is killed.
	for deadline := time.Now().Add(10 * time.Second); ; {
		out, _ := exec.Command("pgrep", "-f", "sleep 28463").Output()
		if strings.TrimSpace(string(out)) == "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the interrupted command was not killed")
		}
		time.Sleep(100 * time.Millisecond)
	}

	// Exactly one tool result for the call, and it is the interruption.
	_, evs := in.events(sid)
	results := 0
	for _, e := range evs {
		if e["type"] == "agent.tool_result" {
			results++
		}
	}
	if results != 1 {
		t.Fatalf("want one tool result after interrupt, got %d", results)
	}
}

// killDriver SIGKILLs the installation's mcode driver process(es) so the next turn runs in a fresh
// process that must recover from OAC events alone.
func killDriver(in *installation) {
	in.t.Helper()
	driver := filepath.Join(in.dir, "mcode", "driver.mjs")
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		out, _ := exec.Command("pgrep", "-f", driver).Output()
		if strings.TrimSpace(string(out)) == "" {
			continue
		}
		_ = exec.Command("pkill", "-9", "-f", driver).Run()
		// Wait until the process is actually gone.
		for g := time.Now().Add(3 * time.Second); time.Now().Before(g); time.Sleep(50 * time.Millisecond) {
			out, _ := exec.Command("pgrep", "-f", driver).Output()
			if strings.TrimSpace(string(out)) == "" {
				return
			}
		}
		return
	}
	in.t.Fatal("no mcode driver process was running to kill")
}

// TestMcodeRecallAcrossDriverRestart is the U6 check: two turns recall a code word, the driver is
// SIGKILLed between them, and the second turn still recalls it from OAC events alone.
func TestMcodeRecallAcrossDriverRestart(t *testing.T) {
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	sid := mcodeAgentSession(in, modelURL, "[remember:BANANA-77]")

	in.waitFor(sid, "Noted BANANA-77")
	killDriver(in)

	in.send(sid, message("[recall]"))
	raw := in.waitFor(sid, "The codeword was BANANA-77")
	if strings.Contains(raw, "NO_CONTEXT") {
		t.Fatalf("the second turn did not recall from OAC events:\n%s", raw)
	}
}

// usageSpan is one span.model_request_end: its request id (<callId>:<attempt>), outcome and tokens.
type usageSpan struct {
	ModelRequestID string           `json:"model_request_id"`
	Outcome        string           `json:"outcome"`
	Model          string           `json:"model"`
	Scope          string           `json:"scope"`
	ModelUsage     store.TokenUsage `json:"model_usage"`
}

// countCompactions returns how many agent.thread_context_compacted events a session has.
func countCompactions(in *installation, sid string) int {
	_, evs := in.events(sid)
	n := 0
	for _, e := range evs {
		if e["type"] == "agent.thread_context_compacted" {
			n++
		}
	}
	return n
}

// waitForCompactions waits until the session has at least n compaction events.
func waitForCompactions(t *testing.T, in *installation, sid string, n int) {
	t.Helper()
	for deadline := time.Now().Add(40 * time.Second); time.Now().Before(deadline); time.Sleep(150 * time.Millisecond) {
		if countCompactions(in, sid) >= n {
			return
		}
	}
	t.Fatalf("session %s never reached %d compactions (have %d):\n%s", sid, n, countCompactions(in, sid), in.log)
}

// TestMcodeCompaction is the U3 check: the core's own compaction archives the active history to OAC
// and switches it to the summary in one write; the turn completes; the checkpoint request is
// metered under scope compaction; and a driver that restarts reads the archive lineage back from
// OAC and compacts again on top of it (the core's lineage check passes, so each archive's records
// hash to their declared revision).
func TestMcodeCompaction(t *testing.T) {
	// An explicit small trigger so a scripted model compacts without a near-window context. Set
	// before the server starts so the driver it spawns inherits it.
	os.Setenv("MCODE_COMPACTION_TRIGGER_TOKENS", "8000")
	defer os.Unsetenv("MCODE_COMPACTION_TRIGGER_TOKENS")
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	sid := mcodeAgentSession(in, modelURL, "[big:50000]")
	in.waitFor(sid, `"end_turn"`)

	// A small turn now pushes the context over the trigger: compaction fires, the summary replaces
	// the big reply, and the turn still completes.
	runTurn(in, sid, "[remember:COMPACTONE]")
	waitForCompactions(t, in, sid, 1)
	if raw := mustEvents(in, sid); !strings.Contains(raw, "Noted COMPACTONE") {
		t.Fatalf("the turn did not complete after compaction:\n%s", raw)
	}
	// The checkpoint request is metered under scope compaction.
	compactionSpans := 0
	for _, s := range mcodeSpans(t, in, sid) {
		if s.Scope == "compaction" {
			compactionSpans++
		}
	}
	if compactionSpans == 0 {
		t.Fatalf("no span.model_request_end with scope compaction; the checkpoint was not metered")
	}

	// A fresh driver process must read the archive lineage from OAC alone and compact again on top.
	killDriver(in)
	runTurn(in, sid, "[big:50000]")
	runTurn(in, sid, "[remember:COMPACTTWO]")
	waitForCompactions(t, in, sid, 2)
	if raw := mustEvents(in, sid); !strings.Contains(raw, "Noted COMPACTTWO") {
		t.Fatalf("the second turn did not complete after the restarted driver compacted:\n%s", raw)
	}
}

// mcodeSpans reads every span.model_request_end a session wrote, in order. The spans are filtered
// from the public /events view (they feed the trace view), so the test reads them from the store.
func mcodeSpans(t *testing.T, in *installation, sid string) []usageSpan {
	t.Helper()
	db, err := store.OpenMySQL(context.Background(), in.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.QueryContext(context.Background(),
		`SELECT body FROM events WHERE session_id = ? AND type = 'span.model_request_end' ORDER BY seq`, sid)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []usageSpan
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			t.Fatal(err)
		}
		var s usageSpan
		if err := json.Unmarshal([]byte(body), &s); err != nil {
			t.Fatalf("span body %q: %v", body, err)
		}
		out = append(out, s)
	}
	return out
}

// sessionUsage returns the session's folded token usage from GET /v1/sessions/{id}.
func sessionUsage(in *installation, sid string) store.TokenUsage {
	in.t.Helper()
	raw := in.call("GET", "/v1/sessions/"+sid, nil, 200)
	u, _ := raw["usage"].(map[string]any)
	n := func(k string) int64 {
		if v, ok := u[k].(float64); ok {
			return int64(v)
		}
		return 0
	}
	return store.TokenUsage{
		InputTokens:              n("input_tokens"),
		OutputTokens:             n("output_tokens"),
		CacheReadInputTokens:     n("cache_read_input_tokens"),
		CacheCreationInputTokens: n("cache_creation_input_tokens"),
	}
}

// TestMcodeUsage is the U2 check: one span.model_request_end per model request, carrying the
// request's tokens; a 529-then-success call writes two spans under one callId; and the session's
// folded usage equals the spans' token sum.
func TestMcodeUsage(t *testing.T) {
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	sid := mcodeAgentSession(in, modelURL, "[remember:USAGEMARK]")
	in.waitFor(sid, "Noted USAGEMARK")

	// One request, one span, carrying the model's reported tokens.
	spans := mcodeSpans(t, in, sid)
	if len(spans) != 1 {
		t.Fatalf("want one span after the first turn, got %d: %+v", len(spans), spans)
	}
	want := store.TokenUsage{InputTokens: 100, OutputTokens: 11, CacheReadInputTokens: 7, CacheCreationInputTokens: 3}
	if spans[0].ModelUsage != want {
		t.Fatalf("span tokens = %+v, want %+v", spans[0].ModelUsage, want)
	}
	if spans[0].Outcome != "success" {
		t.Fatalf("span outcome = %q, want success", spans[0].Outcome)
	}
	// Session usage equals the one span's tokens.
	if got := sessionUsage(in, sid); got != want {
		t.Fatalf("session usage = %+v, want %+v", got, want)
	}

	// A 529-then-success turn: one logical call, two physical requests, two spans under one callId.
	runTurn(in, sid, "[flaky] hi there")
	spans = mcodeSpans(t, in, sid)
	byCall := map[string][]usageSpan{}
	for _, s := range spans {
		call := s.ModelRequestID
		if i := strings.LastIndex(call, ":"); i >= 0 {
			call = call[:i]
		}
		byCall[call] = append(byCall[call], s)
	}
	var flaky []usageSpan
	for _, group := range byCall {
		if len(group) == 2 {
			flaky = group
		}
	}
	if flaky == nil {
		t.Fatalf("want one call with two spans (529 then success), got groups %+v", byCall)
	}
	outcomes := map[string]int{}
	for _, s := range flaky {
		outcomes[s.Outcome]++
	}
	if outcomes["success"] != 1 || flaky[0].ModelRequestID[:len(flaky[0].ModelRequestID)-2] != flaky[1].ModelRequestID[:len(flaky[1].ModelRequestID)-2] {
		t.Fatalf("flaky call spans not one-success-under-one-callId: %+v", flaky)
	}
	// The error attempt added no tokens; the success attempt added one request's worth.
	want2 := store.TokenUsage{InputTokens: 200, OutputTokens: 22, CacheReadInputTokens: 14, CacheCreationInputTokens: 6}
	if got := sessionUsage(in, sid); got != want2 {
		t.Fatalf("session usage after flaky = %+v, want %+v", got, want2)
	}
}

// TestMcodeCompactionCrash is part of the U4 check: a driver that dies at a compaction boundary
// recovers from OAC events alone. K1 (the checkpoint span) and K2 (before the commit batch) leave
// the context unchanged, so the restart re-compacts; K4 (after the committed batch) continues from
// the compacted tail. Each point fires once (a sentinel), then the respawned driver finishes the
// turn. The summary-tail and custom-tail continuation decisions are proven by the
// continuationSpec node tests, which are deterministic where a scripted mid-crash is not.
func TestMcodeCompactionCrash(t *testing.T) {
	os.Setenv("MCODE_COMPACTION_TRIGGER_TOKENS", "8000")
	defer os.Unsetenv("MCODE_COMPACTION_TRIGGER_TOKENS")
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	in.firstAccount()
	in.call("POST", "/v1/model_configs", map[string]any{
		"model_alias": "scripted", "provider_type": "anthropic-messages", "upstream_model": "scripted",
		"base_url": modelURL, "api_key": "sk-mcode-test",
	}, 200)
	env := in.call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	agent := in.call("POST", "/v1/agents", map[string]any{"name": "kc", "model": "scripted", "harness": map[string]any{"id": "mcode"}, "tools": []any{map[string]any{"type": "agent_toolset_20260401"}}}, 200)

	// K1/K2: before the commit, so the restart re-compacts. K4: after the commit, so the restart
	// continues from the compacted tail.
	for _, point := range []string{"K1", "K2", "K4"} {
		t.Run(point, func(t *testing.T) {
			sentinel := filepath.Join(t.TempDir(), "crash-"+point)
			os.Setenv("OAC_MCODE_CRASH_AT", point)
			os.Setenv("OAC_MCODE_CRASH_SENTINEL", sentinel)
			defer os.Unsetenv("OAC_MCODE_CRASH_AT")
			defer os.Unsetenv("OAC_MCODE_CRASH_SENTINEL")
			in.start("mcode")
			mark := point + "MARK"
			// Inflate the context, then a small turn trips compaction, where the crash lands. A
			// SIGKILLed driver recovers through the server's lease takeover, which is slower than a
			// clean turn, so wait generously for the recovered answer.
			s := in.call("POST", "/v1/sessions", map[string]any{"agent": agent["id"], "environment_id": env["id"],
				"initial_events": []any{message("[big:50000]")}}, 200)["id"].(string)
			in.waitFor(s, `"end_turn"`)
			in.send(s, message("[remember:"+mark+"]"))
			recovered := false
			for deadline := time.Now().Add(120 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
				if strings.Contains(mustEvents(in, s), "Noted "+mark) {
					recovered = true
					break
				}
			}
			if !recovered {
				t.Fatalf("%s: the turn never recovered its answer:\n%s", point, in.log)
			}
			if _, err := os.Stat(sentinel); err != nil {
				t.Fatalf("%s never fired; the boundary was not reached", point)
			}
			if n := countCompactions(in, s); n < 1 {
				t.Fatalf("%s: no compaction committed after recovery", point)
			}
		})
	}
}

// imageMessage builds a user.message event with a text marker and one base64 image block.
func imageMessage(text, mediaType, b64 string) map[string]any {
	return map[string]any{"type": "user.message", "content": []any{
		map[string]any{"type": "text", "text": text},
		map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": mediaType, "data": b64}},
	}}
}

// mcodeImageAgentSession wires a model whose info lists image input (or not) and starts a session.
func mcodeImageAgentSession(in *installation, modelURL string, imageInput bool, first map[string]any) string {
	in.t.Helper()
	in.firstAccount()
	info := map[string]any{}
	if imageInput {
		info["modalities"] = map[string]any{"input": []any{"text", "image"}}
	} else {
		info["modalities"] = map[string]any{"input": []any{"text"}}
	}
	in.call("POST", "/v1/model_configs", map[string]any{
		"model_alias": "scripted", "provider_type": "anthropic-messages", "upstream_model": "scripted",
		"base_url": modelURL, "api_key": "sk-mcode-test", "info": info,
	}, 200)
	env := in.call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	agent := in.call("POST", "/v1/agents", map[string]any{"name": "imager", "model": "scripted", "harness": map[string]any{"id": "mcode"}, "tools": []any{map[string]any{"type": "agent_toolset_20260401"}}}, 200)
	return in.call("POST", "/v1/sessions", map[string]any{"agent": agent["id"], "environment_id": env["id"], "initial_events": []any{first}}, 200)["id"].(string)
}

// TestMcodeImages is the U7 check: an image on a user message reaches an image model as an image
// block (all four formats) and a text-only model as none, the image turn issues no sandbox
// operation, the file the core's reminder names holds the posted bytes in the sandbox, and the
// listed user.message is what the client posted.
func TestMcodeImages(t *testing.T) {
	raw, err := os.ReadFile("testdata/mcode-images.json")
	if err != nil {
		t.Fatal(err)
	}
	var imgs map[string]string
	if err := json.Unmarshal(raw, &imgs); err != nil {
		t.Fatal(err)
	}
	opLog := filepath.Join(t.TempDir(), "ops.jsonl")
	t.Setenv("MCODE_OP_LOG", opLog)
	modelURL := startScriptedModel(t)

	// An image model: each format reaches the model as exactly one image block.
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	first := imageMessage("[img] first", "image/png", imgs["png"])
	sid := mcodeImageAgentSession(in, modelURL, true, first)
	in.waitFor(sid, "IMAGES=1")
	for _, f := range []struct{ mt, key string }{{"image/jpeg", "jpeg"}, {"image/gif", "gif"}, {"image/webp", "webp"}} {
		in.send(sid, imageMessage("[img] more", f.mt, imgs[f.key]))
		in.waitFor(sid, "IMAGES=1")
	}

	// A text-only model: the core omits the image, so the model sees none.
	in2 := newInstallation(t)
	mcodeDriverEngine(in2)
	in2.start("mcode")
	textOnly := imageMessage("[img] text only", "image/png", imgs["png"])
	sid2 := mcodeImageAgentSession(in2, modelURL, false, textOnly)
	in2.waitFor(sid2, "IMAGES=0")

	// No image turn issued a sandbox operation: the image reaches the sandbox as a file of the
	// session. The op log is created only on the first operation, so an absent or empty file
	// means none ran.
	if raw, err := os.ReadFile(opLog); err == nil && len(strings.TrimSpace(string(raw))) != 0 {
		t.Fatalf("an image turn issued a sandbox operation:\n%s", raw)
	}

	// The reminder told the model the file at its path is the original: it is, in the sandbox, and
	// the listed user.message is what the client posted, not the core's record.
	for _, c := range []struct {
		in     *installation
		sid    string
		posted map[string]any
	}{{in, sid, first}, {in2, sid2, textOnly}} {
		sandboxHolds(t, c.in, c.sid, namedPaths(c.in, c.sid)[0], imgs["png"])
		listedAsPosted(t, c.in, c.sid, "sevt_1", c.posted)
	}

	// A steered image, posted while a command runs, joins the turn; its file reaches the sandbox
	// that is already running.
	before := len(namedPaths(in, sid))
	in.send(sid, message("[bash:sleep 3; printf STEERIMG]"))
	waitUntilRunning(t, "STEERIMG")
	steered := imageMessage("[img] steered", "image/jpeg", imgs["jpeg"])
	in.send(sid, steered)
	var paths []string
	for deadline := time.Now().Add(30 * time.Second); len(paths) <= before && time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		paths = namedPaths(in, sid)
	}
	if len(paths) <= before {
		t.Fatalf("the steered image was never answered:\n%s", mustEvents(in, sid))
	}
	if strings.Contains(mustEvents(in, sid), "error=false: STEERIMG") {
		t.Fatalf("the image did not join the running turn; the command's result was answered first:\n%s", mustEvents(in, sid))
	}
	path := paths[len(paths)-1]
	sandboxHolds(t, in, sid, path, imgs["jpeg"])
	listedAsPosted(t, in, sid, strings.Split(strings.TrimPrefix(path, "/mnt/session/uploads/"), "/")[0], steered)
}

// namedPaths is every attachment path the [img] replies of a session name, in order.
func namedPaths(in *installation, sid string) []string {
	var out []string
	for _, m := range regexp.MustCompile(`PATHS=([^\s",]+)`).FindAllStringSubmatch(mustEvents(in, sid), -1) {
		out = append(out, m[1])
	}
	return out
}

// sandboxHolds runs sha256sum on the file at path in the session's sandbox (the fake sandbox keeps
// its root in $OAC_FAKE_ROOTFS) and waits for the digest of the posted bytes.
func sandboxHolds(t *testing.T, in *installation, sid, path, b64 string) {
	t.Helper()
	sum := sha256.Sum256(mustDecodeB64(t, b64))
	in.send(sid, message(`[bash:sha256sum "$OAC_FAKE_ROOTFS`+path+`"]`))
	in.waitFor(sid, hex.EncodeToString(sum[:]))
}

// listedAsPosted checks that the session lists the user.message id with the content posted.
func listedAsPosted(t *testing.T, in *installation, sid, id string, posted map[string]any) {
	t.Helper()
	want, _ := json.Marshal(posted["content"])
	_, evs := in.events(sid)
	for _, e := range evs {
		if e["type"] == "user.message" && e["id"] == id {
			if got, _ := json.Marshal(e["content"]); string(got) != string(canonicalJSON(t, want)) {
				t.Errorf("user.message %s is listed as\n%s\nwant what was posted\n%s", id, got, want)
			}
			return
		}
	}
	t.Errorf("no user.message %s is listed", id)
}

func mustDecodeB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// canonicalJSON re-marshals JSON so object keys are sorted, as the server lists them.
func canonicalJSON(t *testing.T, raw []byte) []byte {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(v)
	return out
}

// waitUntilRunning waits until a command matching the marker is running in the fake sandbox.
func waitUntilRunning(t *testing.T, marker string) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		out, _ := exec.Command("pgrep", "-f", marker).Output()
		if strings.TrimSpace(string(out)) != "" {
			return
		}
	}
	t.Fatalf("the command %q never started", marker)
}

// TestMcodeSteering is the U8 check: every message that arrives while a turn runs joins it, drained
// once each at a boundary, and a sandbox notice rides along without starting a turn of its own.
func TestMcodeSteering(t *testing.T) {
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	// A short bash hold gives a window to post during the turn; it completes so the turn reaches
	// the boundary that drains the posted messages.
	sid := mcodeAgentSession(in, modelURL, "[bash:sleep 4; printf STEERHELD]")
	waitUntilRunning(t, "sleep 4")
	// Three messages posted at once while the plugin would post them.
	in.send(sid, message("[remember:STEER1]"), message("[remember:STEER2]"), message("[remember:STEER3]"))
	for _, mark := range []string{"STEER1", "STEER2", "STEER3"} {
		in.waitFor(sid, "Noted "+mark)
	}
	// Each message was consumed exactly once: one input record plus the three steered.
	_, evs := in.events(sid)
	userMsgs := 0
	for _, e := range evs {
		if e["type"] == "user.message" {
			userMsgs++
		}
	}
	if userMsgs != 4 {
		t.Fatalf("want 4 user.message records (1 input + 3 steered), got %d:\n%s", userMsgs, mustEvents(in, sid))
	}
	// A sandbox notice (system.message), which a client cannot post, does not start a turn of its
	// own and rides along as steering. That is covered by the startsTurn and drainSteering node
	// tests, since a direct store write races the running server's cached head seq.
}

// TestMcodeSteeringCrash is the U8 S4 check: a driver that dies after draining a steering message,
// before its record, loses nothing — the input stays unconsumed and the next drive answers it.
func TestMcodeSteeringCrash(t *testing.T) {
	sentinel := filepath.Join(t.TempDir(), "crash-S4")
	os.Setenv("OAC_MCODE_CRASH_AT", "S4")
	os.Setenv("OAC_MCODE_CRASH_SENTINEL", sentinel)
	defer os.Unsetenv("OAC_MCODE_CRASH_AT")
	defer os.Unsetenv("OAC_MCODE_CRASH_SENTINEL")
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	sid := mcodeAgentSession(in, modelURL, "[bash:sleep 4; printf HELD]")
	waitUntilRunning(t, "sleep 4")
	in.send(sid, message("[remember:S4MARK]"))
	recovered := false
	for deadline := time.Now().Add(120 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		if strings.Contains(mustEvents(in, sid), "Noted S4MARK") {
			recovered = true
			break
		}
	}
	if !recovered {
		t.Fatalf("the steered message was lost across the S4 crash:\n%s", in.log)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatal("S4 never fired; the drain boundary was not reached")
	}
	// The message was answered exactly once.
	_, evs := in.events(sid)
	noted := 0
	for _, e := range evs {
		if e["type"] == "agent.message" {
			for _, b := range e["content"].([]any) {
				if txt, _ := b.(map[string]any)["text"].(string); strings.Contains(txt, "Noted S4MARK") {
					noted++
				}
			}
		}
	}
	if noted != 1 {
		t.Fatalf("the steered message was answered %d times, want once", noted)
	}
}

// TestMcodeApprovalSuperseded is a U8 check: a user message that arrives while a tool
// call waits for approval denies the call, and the message is answered in the same turn.
func TestMcodeApprovalSuperseded(t *testing.T) {
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	sid := mcodeAskSession(in, modelURL, "[bash:printf SHOULDNOTRUN]")
	in.waitFor(sid, `"requires_action"`)
	// A new user message supersedes the waiting ask.
	in.send(sid, message("[remember:SUPERSEDE]"))
	in.waitFor(sid, "Noted SUPERSEDE")
	if raw := mustEvents(in, sid); strings.Contains(raw, "error=false: SHOULDNOTRUN") {
		t.Fatalf("the superseded command ran:\n%s", raw)
	}
}

// TestMcodeDisclosureBlocked is a U9 check on OAC: the core offers tool_search
// and mcp_invoke (it always does), and the adapter refuses any call to them so none runs ungated.
func TestMcodeDisclosureBlocked(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "model.jsonl")
	modelURL, _ := startScriptedModelLogged(t, logPath)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	sid := mcodeAgentSession(in, modelURL, "[toolsearch]")
	// The turn completes: the blocked tool_search result goes back and the model answers.
	in.waitFor(sid, `"end_turn"`)

	// The core offered both disclosure tools, and every other offered tool is one the adapter gates,
	// or ask_user, which the core builds over the adapter's question port.
	reqs := readModelLog(t, logPath)
	offered := map[string]bool{}
	for _, r := range reqs {
		for _, name := range r.Tools {
			offered[name] = true
		}
	}
	if !offered["tool_search"] || !offered["mcp_invoke"] {
		t.Fatalf("the core did not offer tool_search/mcp_invoke: %v", offered)
	}
	for name := range offered {
		if name != "tool_search" && name != "mcp_invoke" && !map[string]bool{"read": true, "write": true, "edit": true, "bash": true, "grep": true, "glob": true, "skill": true, "web_fetch": true, "ask_user": true}[name] {
			t.Fatalf("an offered tool %q is neither gated nor a blocked disclosure tool", name)
		}
	}

	// The tool_search call was refused: its result is an error carrying the refusal, and no
	// agent.tool_use for it ever reached the sandbox (its result is the block, not a search).
	_, evs := in.events(sid)
	blocked := false
	for _, e := range evs {
		if e["type"] == "agent.tool_result" {
			for _, b := range e["content"].([]any) {
				if txt, _ := b.(map[string]any)["text"].(string); strings.Contains(txt, "tool_search is not available") {
					blocked = true
				}
			}
		}
	}
	if !blocked {
		t.Fatalf("the tool_search call was not refused:\n%s", mustEvents(in, sid))
	}
}

// TestMcodeSkills is the U9 check: an agent's skills reach the model as an <available_skills>
// catalog in the system prompt, the skill tool returns the SKILL.md body with its mount Location,
// and the skill call records a req: with no dispatch (it never reaches the sandbox).
func TestMcodeSkills(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "model.jsonl")
	modelURL, _ := startScriptedModelLogged(t, logPath)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	in.firstAccount()
	// A skill with a SKILL.md body and a second file.
	sk := uploadMultipartHelper(t, in.url+"/v1/skills", in.adminKey, []struct{ Field, Filename, Content string }{
		{"files[]", "report-writer/SKILL.md", "---\nname: report-writer\ndescription: writes a tidy report\n---\nSKILLBODYMARK: outline, then fill each section."},
		{"files[]", "report-writer/template.md", "TEMPLATEMARK"},
	})
	skillID := sk["id"].(string)
	in.call("POST", "/v1/model_configs", map[string]any{
		"model_alias": "scripted", "provider_type": "anthropic-messages", "upstream_model": "scripted",
		"base_url": modelURL, "api_key": "sk-mcode-test",
	}, 200)
	env := in.call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	agent := in.call("POST", "/v1/agents", map[string]any{
		"name": "writer", "model": "scripted", "harness": map[string]any{"id": "mcode"},
		"tools":  []any{map[string]any{"type": "agent_toolset_20260401"}},
		"skills": []any{map[string]any{"type": "custom", "skill_id": skillID}},
	}, 200)
	sid := in.call("POST", "/v1/sessions", map[string]any{"agent": agent["id"], "environment_id": env["id"], "initial_events": []any{message("[skill:report-writer]")}}, 200)["id"].(string)

	// The skill tool returned the SKILL.md body and the skill's mount Location.
	raw := in.waitFor(sid, "SKILLBODYMARK")
	if !strings.Contains(raw, "Location: /mnt/session/skills/report-writer") {
		t.Fatalf("the skill result did not name the mount location:\n%s", raw)
	}

	// The first request carried the <available_skills> catalog naming the skill.
	sawCatalog := false
	for _, r := range readModelLog(t, logPath) {
		if r.AvailableSkills && strings.Contains(r.SystemHead, "report-writer") {
			sawCatalog = true
		}
	}
	if !sawCatalog {
		t.Fatalf("no request carried the <available_skills> catalog for report-writer")
	}

	// The skill tool was offered to the model.
	offered := false
	for _, r := range readModelLog(t, logPath) {
		for _, name := range r.Tools {
			if name == "skill" {
				offered = true
			}
		}
	}
	if !offered {
		t.Fatal("the skill tool was not offered to the model")
	}

	// The skill's req: (agent.tool_use) carries no dispatch (it never reaches the sandbox).
	db, err := store.OpenMySQL(context.Background(), in.dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.QueryContext(context.Background(),
		`SELECT body FROM events WHERE session_id = ? AND type = 'agent.tool_use' ORDER BY seq`, sid)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	sawSkillReq := false
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			t.Fatal(err)
		}
		var b struct {
			Name     string          `json:"name"`
			Dispatch json.RawMessage `json:"dispatch"`
		}
		_ = json.Unmarshal([]byte(body), &b)
		if b.Name == "skill" {
			sawSkillReq = true
			if len(b.Dispatch) > 0 && string(b.Dispatch) != "null" {
				t.Fatalf("the skill req: carried a dispatch: %s", body)
			}
		}
	}
	if !sawSkillReq {
		t.Fatal("no skill req: (agent.tool_use) was recorded")
	}
}

// TestMcodeParityDryRun is the U12 check: the parity tool runs end to end on a local server with
// the scripted model. It exports a source session's turns with oac, then replays a crafted task set
// (text, a skill, a web_fetch, an image, a mid-tool message and a /stop) on builtin and mcode and
// writes the comparison report. The operator runs it against the trial install after the release.
func TestMcodeParityDryRun(t *testing.T) {
	t.Setenv("OAC_ALLOW_LOOPBACK_WEB_FETCH", "1")
	t.Setenv("MCODE_COMPACTION_TRIGGER_TOKENS", "8000") // so the past-window task compacts
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("PARITYFETCH")) }))
	defer target.Close()
	logPath := filepath.Join(t.TempDir(), "model.jsonl")
	modelURL, _ := startScriptedModelLogged(t, logPath)
	in := newInstallation(t)
	mcodeAndBuiltinEngines(in)
	in.start("builtin")
	in.firstAccount()
	in.call("POST", "/v1/model_configs", map[string]any{
		"model_alias": "default", "provider_type": "anthropic-messages", "upstream_model": "scripted",
		"base_url": modelURL, "api_key": "sk-mcode-test",
	}, 200)
	sk := uploadMultipartHelper(t, in.url+"/v1/skills", in.adminKey, []struct{ Field, Filename, Content string }{
		{"files[]", "parity-skill/SKILL.md", "---\nname: parity-skill\ndescription: a parity skill\n---\nPARITYSKILLBODY"},
	})
	skillID := sk["id"].(string)

	// Build the oac CLI so the export mode has it on PATH, with its config off ~/.config/oac.
	oacBin := filepath.Join(t.TempDir(), "oac")
	if out, err := exec.Command("go", "build", "-o", oacBin, "../../cmd/oac").CombinedOutput(); err != nil {
		t.Fatalf("build oac: %v\n%s", err, out)
	}
	toolEnv := append(os.Environ(),
		"PATH="+filepath.Dir(oacBin)+string(os.PathListSeparator)+os.Getenv("PATH"),
		"OAC_API_URL="+in.url, "OAC_API_KEY="+in.adminKey, "OAC_CONFIG_DIR="+t.TempDir())

	// export: a source session's turns become a task.
	srcEnv := in.call("POST", "/v1/environments", map[string]any{"name": "src", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	srcAgent := in.call("POST", "/v1/agents", map[string]any{"name": "src", "model": "default", "harness": map[string]any{"id": "mcode"}, "tools": []any{map[string]any{"type": "agent_toolset_20260401"}}}, 200)
	src := in.call("POST", "/v1/sessions", map[string]any{"agent": srcAgent["id"], "environment_id": srcEnv["id"], "initial_events": []any{message("[remember:PARITYSRC]")}}, 200)["id"].(string)
	in.waitFor(src, "Noted PARITYSRC")
	tasksFile := filepath.Join(t.TempDir(), "tasks.json")
	runParity(t, toolEnv, "export", "--session", src, "--out", tasksFile)
	var exported []map[string]any
	readJSONFile(t, tasksFile, &exported)
	if len(exported) != 1 || len(exported[0]["messages"].([]any)) == 0 {
		t.Fatalf("export produced no turns: %+v", exported)
	}

	// replay: a crafted task set covering the parity dimensions (a skill, a web_fetch, a tool the
	// adapter refuses, a mid-run message, a /stop, and a task forced past the window).
	tasks := []map[string]any{
		{"label": "text", "model": "default", "messages": []any{"[remember:PX]"}},
		{"label": "skill", "model": "default", "skills": []any{map[string]any{"type": "custom", "skill_id": skillID}}, "messages": []any{"[skill:parity-skill]"}},
		{"label": "web_fetch", "model": "default", "messages": []any{"[fetch:" + target.URL + "/]"}},
		{"label": "toolsearch", "model": "default", "messages": []any{"[toolsearch]"}},
		{"label": "mid-tool", "model": "default", "scripted": "mid_tool", "messages": []any{"[bash:sleep 3; printf HELD]", "[remember:MIDMSG]"}},
		{"label": "stop", "model": "default", "scripted": "stop_bash", "messages": []any{"[bash:sleep 28573; printf X]"}},
		{"label": "past-window", "model": "default", "messages": []any{"[big:50000]", "[remember:PW]"}},
	}
	replayTasks := filepath.Join(t.TempDir(), "replay.json")
	writeJSONFile(t, replayTasks, tasks)
	report := filepath.Join(t.TempDir(), "report.md")
	runParity(t, toolEnv, "replay", "--tasks", replayTasks, "--out", report, "--model-log", logPath)

	md, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("report: %v", err)
	}
	reportText := string(md)
	t.Logf("parity report:\n%s", reportText)
	// Value-bearing assertions, so the dry run proves the tool measured the real facts.
	for _, want := range []string{
		"parity report", "## Result: no unexpected differences",
		"web_fetch_requests match (builtin=1 mcode=1)", // the fetch ran and was counted once on both
		"skill body reached the model (tool result): true",
		"mcode compactions: 1",                     // the past-window task compacted on mcode
		"mcode tool_search/mcp_invoke calls refused: 1", // the model reached for tool_search; mcode refused it
		"final stop reason matches (builtin=interrupted mcode=interrupted)", // the /stop task
	} {
		if !strings.Contains(reportText, want) {
			t.Fatalf("report missing %q:\n%s", want, reportText)
		}
	}
}

func runParity(t *testing.T, env []string, args ...string) {
	t.Helper()
	cmd := exec.Command("node", append([]string{"../../scripts/mcode-parity.mjs"}, args...)...)
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("parity %v: %v\n%s", args, err, out)
	}
}

func readJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, v); err != nil {
		t.Fatalf("unmarshal %s: %v", path, err)
	}
}

func writeJSONFile(t *testing.T, path string, v any) {
	t.Helper()
	raw, _ := json.MarshalIndent(v, "", "  ")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
}

// TestMcodeWebFetch is the U10 check: web_fetch is offered only when the toolset enables it and the
// networking allows it, it honours allowed_domains and the ask permission, and an allowed or
// confirmed fetch is metered exactly once.
func TestMcodeWebFetch(t *testing.T) {
	t.Setenv("OAC_ALLOW_LOOPBACK_WEB_FETCH", "1")
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("FETCHEDBODY"))
	}))
	defer target.Close()
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	in.firstAccount()
	in.call("POST", "/v1/model_configs", map[string]any{
		"model_alias": "scripted", "provider_type": "anthropic-messages", "upstream_model": "scripted",
		"base_url": modelURL, "api_key": "sk-mcode-test",
	}, 200)
	unrestricted := in.call("POST", "/v1/environments", map[string]any{"name": "u", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)["id"]
	limitedNoHosts := in.call("POST", "/v1/environments", map[string]any{"name": "l", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "limited"}}}, 200)["id"]

	mkAgent := func(name string, toolset map[string]any) string {
		return in.call("POST", "/v1/agents", map[string]any{"name": name, "model": "scripted", "harness": map[string]any{"id": "mcode"}, "tools": []any{toolset}}, 200)["id"].(string)
	}
	session := func(agent, env string, text string) string {
		return in.call("POST", "/v1/sessions", map[string]any{"agent": agent, "environment_id": env, "initial_events": []any{message(text)}}, 200)["id"].(string)
	}
	webFetchRequests := func(sid string) int64 {
		raw := in.call("GET", "/v1/sessions/"+sid, nil, 200)
		u, _ := raw["usage"].(map[string]any)
		if v, ok := u["web_fetch_requests"].(float64); ok {
			return int64(v)
		}
		return 0
	}
	fetchURL := target.URL + "/"

	// 1. Enabled + unrestricted: the fetch runs and is counted once.
	enabled := mkAgent("wf-on", map[string]any{"type": "agent_toolset_20260401"})
	s1 := session(enabled, unrestricted.(string), "[fetch:"+fetchURL+"]")
	in.waitFor(s1, "FETCHEDBODY")
	if n := webFetchRequests(s1); n != 1 {
		t.Fatalf("an allowed fetch counted %d times, want 1", n)
	}

	// 2. Toolset disabled: web_fetch is not offered.
	off := mkAgent("wf-off", map[string]any{"type": "agent_toolset_20260401", "configs": []any{map[string]any{"name": "web_fetch", "enabled": false}}})
	in.waitFor(session(off, unrestricted.(string), "[fetch:"+fetchURL+"]"), "NO_WEB_FETCH")

	// 3. Limited networking with no allowed hosts: not offered.
	in.waitFor(session(enabled, limitedNoHosts.(string), "[fetch:"+fetchURL+"]"), "NO_WEB_FETCH")

	// 4. allowed_domains that excludes the target: the fetch is refused (an error result).
	restricted := mkAgent("wf-dom", map[string]any{"type": "agent_toolset_20260401", "configs": []any{map[string]any{"name": "web_fetch", "allowed_domains": []any{"example.com"}}}})
	s4 := session(restricted, unrestricted.(string), "[fetch:"+fetchURL+"]")
	raw4 := in.waitFor(s4, "TOOL_RESULT")
	if strings.Contains(raw4, "FETCHEDBODY") || !strings.Contains(raw4, "error=true") {
		t.Fatalf("a fetch outside allowed_domains was not refused:\n%s", raw4)
	}

	// 5. always_ask: the fetch waits, then a confirmation runs it, counted once.
	asker := mkAgent("wf-ask", map[string]any{"type": "agent_toolset_20260401", "default_config": map[string]any{"permission_policy": map[string]any{"type": "always_ask"}}})
	s5 := session(asker, unrestricted.(string), "[fetch:"+fetchURL+"]")
	in.waitFor(s5, `"requires_action"`)
	confirm(in, s5, "allow")
	in.waitFor(s5, "FETCHEDBODY")
	if n := webFetchRequests(s5); n != 1 {
		t.Fatalf("an asked-then-allowed fetch counted %d times, want 1", n)
	}
}

// TestMcodeNoStepCap is the U11 check (porting #1033): a turn runs until the model answers, however
// many tool calls it makes on the way. The engine runs under UNBOUNDED_HARNESS_LIMITS.
func TestMcodeNoStepCap(t *testing.T) {
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	sid := mcodeAgentSession(in, modelURL, "[longturn:80]")
	raw := ""
	for deadline := time.Now().Add(120 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
		raw = mustEvents(in, sid)
		if strings.Contains(raw, "LONG_TURN_DONE:80") {
			break
		}
	}
	if !strings.Contains(raw, "LONG_TURN_DONE:80") {
		t.Fatalf("the 80-step turn did not run to the answer:\n%s", in.log)
	}
	// The turn made 80 tool calls and then answered, in one turn that ended end_turn.
	_, evs := in.events(sid)
	bashCalls := 0
	for _, e := range evs {
		if e["type"] == "agent.tool_use" && e["name"] == "bash" {
			bashCalls++
		}
	}
	if bashCalls != 80 {
		t.Fatalf("want 80 bash calls in the one turn, got %d", bashCalls)
	}
	idx := strings.LastIndex(raw, "LONG_TURN_DONE:80")
	if !strings.Contains(raw[idx:], `"end_turn"`) {
		t.Fatalf("the long turn did not end end_turn:\n%s", raw[idx:])
	}
}

// TestMcodePreviews is the U6 check: the live preview frames for a streamed message carry the same
// event ids as the committed agent.thinking and agent.message events, and the first delta arrives
// before the message ends (the safety port holds nothing back).
func TestMcodePreviews(t *testing.T) {
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	sid := mcodeAgentSession(in, modelURL, "warmup")
	in.waitFor(sid, `"end_turn"`)

	// Open the SSE stream before sending, so no preview frame is missed.
	sseCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(sseCtx, "GET",
		in.url+"/v1/sessions/"+sid+"/events/stream?event_deltas[]=agent.message&event_deltas[]=agent.thinking", nil)
	req.Header.Set("x-api-key", in.adminKey)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE connect: %v", err)
	}
	defer resp.Body.Close()
	in.send(sid, message("[think]"))

	var thinkStartID, msgStartID, thinkFinalID, msgFinalID string
	deltaBeforeMessage, sawMessageFinal := false, false
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		var f map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &f) != nil {
			continue
		}
		switch f["type"] {
		case "event_start":
			ev, _ := f["event"].(map[string]any)
			id, _ := ev["id"].(string)
			switch ev["type"] {
			case "agent.thinking":
				thinkStartID = id
			case "agent.message":
				msgStartID = id
			}
		case "event_delta":
			if !sawMessageFinal {
				deltaBeforeMessage = true
			}
		case "agent.thinking":
			thinkFinalID, _ = f["id"].(string)
		case "agent.message":
			msgFinalID, _ = f["id"].(string)
			sawMessageFinal = true
		case "session.status_idle":
			goto done
		}
	}
done:
	if thinkStartID == "" || thinkStartID != thinkFinalID {
		t.Fatalf("thinking preview id %q != committed id %q", thinkStartID, thinkFinalID)
	}
	if msgStartID == "" || msgStartID != msgFinalID {
		t.Fatalf("message preview id %q != committed id %q", msgStartID, msgFinalID)
	}
	if !deltaBeforeMessage {
		t.Fatal("no preview delta arrived before the message ended; the stream was held")
	}
}

// TestMcodeThinking is the U5 check: a configured thinking level and the model config's extra
// header reach the model request; the committed thinking shows as agent.thinking; a max_tokens stop
// idles end_turn (not a failed turn); and a thinking level the core does not know does not fail the
// drive (it is sent as medium carrying the configured word).
func TestMcodeThinking(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "model.jsonl")
	modelURL, _ := startScriptedModelLogged(t, logPath)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	in.firstAccount()
	in.call("POST", "/v1/model_configs", map[string]any{
		"model_alias": "scripted", "provider_type": "anthropic-messages", "upstream_model": "scripted",
		"base_url": modelURL, "api_key": "sk-mcode-test", "thinking_level": "high",
		"headers": map[string]any{"X-Thinking-Probe": "present"},
	}, 200)
	env := in.call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	agent := in.call("POST", "/v1/agents", map[string]any{"name": "thinker", "model": "scripted", "harness": map[string]any{"id": "mcode"}, "tools": []any{map[string]any{"type": "agent_toolset_20260401"}}}, 200)
	sid := in.call("POST", "/v1/sessions", map[string]any{"agent": agent["id"], "environment_id": env["id"], "initial_events": []any{message("[think]")}}, 200)["id"].(string)
	in.waitFor(sid, "Thought it through")

	// The request carried a thinking parameter and the model config's extra header.
	reqs := readModelLog(t, logPath)
	sawThinking := false
	for _, r := range reqs {
		if len(r.Thinking) > 0 && string(r.Thinking) != "null" && r.ThinkingHeader != nil && *r.ThinkingHeader == "present" {
			sawThinking = true
		}
	}
	if !sawThinking {
		t.Fatalf("no request carried both a thinking parameter and the extra header: %+v", reqs)
	}
	// The committed thinking is projected as agent.thinking.
	if raw := mustEvents(in, sid); !strings.Contains(raw, `"type":"agent.thinking"`) {
		t.Fatalf("no agent.thinking event:\n%s", raw)
	}

	// A max_tokens stop idles end_turn, as builtin does: the turn completes and no idle carries a
	// max_tokens stop reason (which the Feishu card would draw as failed).
	raw := runTurn(in, sid, "[maxtokens]")
	if !strings.Contains(raw, "Reached the output limit") {
		t.Fatalf("the max_tokens turn did not complete:\n%s", raw)
	}
	if strings.Contains(raw, `"stop_reason":{"type":"max_tokens"}`) {
		t.Fatalf("a max_tokens stop surfaced as its own idle (drawn as failed):\n%s", raw)
	}

	// A thinking level the core does not know does not fail the drive.
	in.call("POST", "/v1/model_configs", map[string]any{
		"model_alias": "oddlevel", "provider_type": "anthropic-messages", "upstream_model": "scripted",
		"base_url": modelURL, "api_key": "sk-mcode-test", "thinking_level": "turbo",
	}, 200)
	odd := in.call("POST", "/v1/agents", map[string]any{"name": "odd", "model": "oddlevel", "harness": map[string]any{"id": "mcode"}, "tools": []any{map[string]any{"type": "agent_toolset_20260401"}}}, 200)
	oddSid := in.call("POST", "/v1/sessions", map[string]any{"agent": odd["id"], "environment_id": env["id"], "initial_events": []any{message("[think]")}}, 200)["id"].(string)
	oddRaw := in.waitFor(oddSid, "Thought it through")
	if strings.Contains(oddRaw, `"type":"session.error"`) {
		t.Fatalf("an unknown thinking level failed the drive:\n%s", oddRaw)
	}

	// On an OpenAI-protocol model, an unknown level reaches the request as that exact word (through
	// thinkingLevelMap), and the system-prompt role stays `system`, as builtin's.
	oaiLog := filepath.Join(t.TempDir(), "oai.jsonl")
	oaiURL, _ := startScriptedModelLogged(t, oaiLog)
	in.call("POST", "/v1/model_configs", map[string]any{
		"model_alias": "oai", "provider_type": "openai-completions", "upstream_model": "scripted",
		"base_url": oaiURL, "api_key": "sk-mcode-oai", "thinking_level": "turbo",
	}, 200)
	oaiAgent := in.call("POST", "/v1/agents", map[string]any{"name": "oai-think", "model": "oai", "harness": map[string]any{"id": "mcode"}, "tools": []any{map[string]any{"type": "agent_toolset_20260401"}}}, 200)
	oaiSid := in.call("POST", "/v1/sessions", map[string]any{"agent": oaiAgent["id"], "environment_id": env["id"], "initial_events": []any{message("[think]")}}, 200)["id"].(string)
	in.waitFor(oaiSid, "Thought it through")
	okWord, okRole := false, false
	for _, r := range readModelLog(t, oaiLog) {
		if string(r.Thinking) == `"turbo"` {
			okWord = true
		}
		if r.SystemRole == "system" {
			okRole = true
		}
	}
	if !okWord {
		t.Fatal("the configured effort word did not reach the OpenAI request")
	}
	if !okRole {
		t.Fatal("the OpenAI system-prompt role was not kept as system")
	}
}

// runTurn sends one message and waits for the turn to settle (a new status_idle), then returns the
// session's events. Waiting on idle (not a substring) avoids matching the marker in the input text.
func runTurn(in *installation, sid, text string) string {
	in.t.Helper()
	before := strings.Count(mustEvents(in, sid), `"type":"session.status_idle"`)
	in.send(sid, message(text))
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		raw := mustEvents(in, sid)
		if strings.Count(raw, `"type":"session.status_idle"`) > before {
			return raw
		}
	}
	in.t.Fatalf("turn %q never settled:\n%s", text, in.log)
	return ""
}

func mustEvents(in *installation, sid string) string {
	raw, _ := in.events(sid)
	return raw
}

// TestMcodeToolsRunInSandbox is the U7 check: the six core tools read and write the fake sandbox's
// root (not the host), req:<id> precedes a call's first operation, and read issues one operation.
func TestMcodeToolsRunInSandbox(t *testing.T) {
	opLog := filepath.Join(t.TempDir(), "ops.jsonl")
	t.Setenv("MCODE_OP_LOG", opLog)
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	sid := mcodeAgentSession(in, modelURL, "[write:/workspace/mcode-u7.txt|SANDBOXMARK]")
	in.waitFor(sid, "TOOL_RESULT")

	// read sees what write wrote, so both ran against the sandbox. The read result (not the write
	// input) is what shows the marker, so assert on the read tool's result text.
	if raw := runTurn(in, sid, "[read:/workspace/mcode-u7.txt]"); !strings.Contains(raw, "error=false: ") || !strings.Contains(raw, "SANDBOXMARK") {
		t.Fatalf("read did not see the written file:\n%s", raw)
	}
	// bash runs in the sandbox's root, not the host's working directory.
	if raw := runTurn(in, sid, "[bash:printf 'ran-in '; pwd]"); !strings.Contains(raw, "oac-fake-sbx") {
		t.Fatalf("bash did not run in the fake sandbox root:\n%s", raw)
	}
	// grep and glob find the file in the sandbox.
	if raw := runTurn(in, sid, "[grep:SANDBOXMARK]"); !strings.Contains(raw, "mcode-u7.txt") {
		t.Fatalf("grep did not find the file in the sandbox:\n%s", raw)
	}
	if raw := runTurn(in, sid, "[glob:*.txt]"); !strings.Contains(raw, "mcode-u7.txt") {
		t.Fatalf("glob did not find the file in the sandbox:\n%s", raw)
	}
	// edit changes the file; a later read sees the new content.
	runTurn(in, sid, "[edit:/workspace/mcode-u7.txt|SANDBOXMARK|EDITEDMARK]")
	if raw := runTurn(in, sid, "[read:/workspace/mcode-u7.txt]"); !strings.Contains(raw, "EDITEDMARK") {
		t.Fatalf("read did not see the edited file:\n%s", raw)
	}

	// The host's literal /workspace path never received the file; it lives only in the sandbox.
	if _, err := os.Stat("/workspace/mcode-u7.txt"); err == nil {
		t.Fatal("the tools wrote to the host's /workspace, not the sandbox")
	}

	// Every tool call recorded a req: (agent.tool_use) event, and its operations ran under that
	// same call id (the gate writes req: before the first operation). The six tool names all appear.
	_, evs := in.events(sid)
	readCalls := map[string]bool{}
	names := map[string]bool{}
	for _, e := range evs {
		if e["type"] != "agent.tool_use" {
			continue
		}
		name, _ := e["name"].(string)
		names[name] = true
		id, _ := e["id"].(string)
		if name == "read" && id != "" {
			readCalls[id] = true
		}
	}
	for _, want := range []string{"write", "read", "bash", "grep", "glob", "edit"} {
		if !names[want] {
			t.Fatalf("no req: event for tool %q:\n%s", want, mustJSON(evs))
		}
	}
	if len(readCalls) == 0 {
		t.Fatal("no read call was recorded")
	}

	// A read call's operations all carry its call id (so req: preceded them), and read issues
	// exactly one operation (readFileChunk, not stat+readFile).
	ops := readOpLog(t, opLog)
	for id := range readCalls {
		var kinds []string
		for _, op := range ops {
			if op.ToolUseID == id {
				kinds = append(kinds, op.Kind)
			}
		}
		if len(kinds) != 1 || kinds[0] != "readFileChunk" {
			t.Fatalf("read call %s issued %v, want one readFileChunk", id, kinds)
		}
	}
}

type loggedOp struct {
	ToolUseID string `json:"tool_use_id"`
	Seq       int    `json:"seq"`
	Kind      string `json:"kind"`
}

func readOpLog(t *testing.T, path string) []loggedOp {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("op log: %v", err)
	}
	var out []loggedOp
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var op loggedOp
		if err := json.Unmarshal([]byte(line), &op); err != nil {
			t.Fatalf("op log line %q: %v", line, err)
		}
		out = append(out, op)
	}
	return out
}

func mustJSON(v any) string {
	b, _ := json.MarshalIndent(v, "", "  ")
	return string(b)
}

// TestMcodeOpenAICompletions checks the core runs against an OpenAI Chat Completions model through
// its model access. The scripted model answers /chat/completions; recall across a turn proves the
// protocol works end to end. Only once this passes does the shipped manifest declare the protocol.
func TestMcodeOpenAICompletions(t *testing.T) {
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	in.start("mcode")
	in.firstAccount()
	in.call("POST", "/v1/model_configs", map[string]any{
		"model_alias": "gpt", "provider_type": "openai-completions", "upstream_model": "scripted",
		"base_url": modelURL, "api_key": "sk-mcode-openai",
	}, 200)
	env := in.call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	agent := in.call("POST", "/v1/agents", map[string]any{
		"name": "oai", "model": "gpt", "harness": map[string]any{"id": "mcode"},
		"tools": []any{map[string]any{"type": "agent_toolset_20260401"}},
	}, 200)
	s := in.call("POST", "/v1/sessions", map[string]any{"agent": agent["id"], "environment_id": env["id"], "initial_events": []any{message("[remember:OAIMARK-55]")}}, 200)
	sid := s["id"].(string)
	in.waitFor(sid, "Noted OAIMARK-55")
	in.send(sid, message("[recall]"))
	raw := in.waitFor(sid, "The codeword was OAIMARK-55")
	if strings.Contains(raw, "NO_CONTEXT") {
		t.Fatalf("recall failed over the completions protocol:\n%s", raw)
	}
}

// TestMcodeCrashMatrix is the U9 check: for each driver-crash boundary, the command a bash call
// runs appends exactly one line (it runs once despite the crash and recovery), and the model's
// result equals the sandbox's.
func TestMcodeCrashMatrix(t *testing.T) {
	modelURL := startScriptedModel(t)
	in := newInstallation(t)
	mcodeDriverEngine(in)
	// Set up the account, model and agent once (sign-up is once per installation), then restart the
	// server per crash point with that point's fault-injection environment.
	in.start("mcode")
	in.firstAccount()
	in.call("POST", "/v1/model_configs", map[string]any{
		"model_alias": "scripted", "provider_type": "anthropic-messages", "upstream_model": "scripted",
		"base_url": modelURL, "api_key": "sk-mcode-test",
	}, 200)
	env := in.call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	agent := in.call("POST", "/v1/agents", map[string]any{"name": "crasher", "model": "scripted", "harness": map[string]any{"id": "mcode"}, "tools": []any{map[string]any{"type": "agent_toolset_20260401"}}}, 200)

	for _, point := range []string{"C4", "C6", "C7", "C8", "C9", "C10", "C11"} {
		t.Run(point, func(t *testing.T) {
			sentinel := filepath.Join(t.TempDir(), "crash-"+point)
			os.Setenv("OAC_MCODE_CRASH_AT", point)
			os.Setenv("OAC_MCODE_CRASH_SENTINEL", sentinel)
			defer os.Unsetenv("OAC_MCODE_CRASH_AT")
			defer os.Unsetenv("OAC_MCODE_CRASH_SENTINEL")
			in.start("mcode")
			// A fresh file per run, cwd-relative so it lands in the sandbox workspace. The command
			// appends one line, waits (so C7 lands mid-run), and prints the file, so the model's
			// result equals the file's content. Recovery must leave exactly one line.
			marker := "crash-" + strings.ToLower(point) + ".txt"
			s := in.call("POST", "/v1/sessions", map[string]any{"agent": agent["id"], "environment_id": env["id"],
				"initial_events": []any{message("[bash:printf 'CRASHLINE\\n' >> " + marker + "; sleep 2; cat " + marker + "]")}}, 200)
			sid := s["id"].(string)
			raw := ""
			for deadline := time.Now().Add(60 * time.Second); time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
				raw, _ = in.events(sid)
				if strings.Contains(raw, "CRASHLINE") && (strings.Contains(raw, `"end_turn"`) || strings.Contains(raw, "unknown_outcome")) {
					break
				}
			}
			n := bashResultLineCount(t, in, sid, "CRASHLINE")
			if n != 1 {
				t.Fatalf("%s: the command ran %d times, want once:\n%s", point, n, raw)
			}
			// U2/U3: a crash during or after a usage-span write never counts a model request
			// twice. The span's key is <callId>:<attempt>, so a re-run (a new logical call with
			// its own callId) adds its own span and a retried write of the same attempt is deduped;
			// either way no two spans share an id.
			seen := map[string]bool{}
			for _, sp := range mcodeSpans(t, in, sid) {
				if seen[sp.ModelRequestID] {
					t.Fatalf("%s: span %s written twice; a request was counted more than once", point, sp.ModelRequestID)
				}
				seen[sp.ModelRequestID] = true
			}
		})
	}
}

// bashResultLineCount reads the bash call's tool result and counts the marker occurrences in it,
// which equals the number of times the command appended to its file.
func bashResultLineCount(t *testing.T, in *installation, sid, marker string) int {
	t.Helper()
	_, evs := in.events(sid)
	count := -1
	for _, e := range evs {
		if e["type"] != "agent.tool_result" {
			continue
		}
		content, _ := e["content"].([]any)
		for _, b := range content {
			text, _ := b.(map[string]any)["text"].(string)
			if strings.Contains(text, marker) {
				count = strings.Count(text, marker)
			}
		}
	}
	if count < 0 {
		t.Fatalf("no bash tool result with %q found", marker)
	}
	return count
}

// TestMcodeToolLatency measures, not asserts: it prints the end-to-end latency of a read, a grep
// and a bash call (req: event to tool_result event) through the real core, in single-process and
// split-process installations, for the report.
func TestMcodeToolLatency(t *testing.T) {
	if testing.Short() {
		t.Skip("measurement only")
	}
	modelURL := startScriptedModel(t)

	measure := func(mode string, in *installation, agentID, envID string) {
		seed := in.call("POST", "/v1/sessions", map[string]any{"agent": agentID, "environment_id": envID,
			"initial_events": []any{message("[write:/workspace/lat.txt|LATMARK]")}}, 200)
		sid := seed["id"].(string)
		in.waitFor(sid, "TOOL_RESULT")
		for _, step := range []struct{ text, name string }{
			{"[read:/workspace/lat.txt]", "read"},
			{"[grep:LATMARK]", "grep"},
			{"[bash:echo lat-ok]", "bash"},
		} {
			runTurn(in, sid, step.text)
			if ms, ok := toolLatencyMs(in, sid, step.name); ok {
				t.Logf("MCODE_TOOL_LATENCY mode=%s tool=%s ms=%d", mode, step.name, ms)
			}
		}
	}

	single := newInstallation(t)
	mcodeDriverEngine(single)
	single.start("mcode")
	single.firstAccount()
	single.call("POST", "/v1/model_configs", map[string]any{"model_alias": "scripted", "provider_type": "anthropic-messages", "upstream_model": "scripted", "base_url": modelURL, "api_key": "k"}, 200)
	env := single.call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	agent := single.call("POST", "/v1/agents", map[string]any{"name": "lat", "model": "scripted", "harness": map[string]any{"id": "mcode"}, "tools": []any{map[string]any{"type": "agent_toolset_20260401"}}}, 200)
	measure("single", single, agent["id"].(string), env["id"].(string))

	s := newSplitInstallationWith(t, mcodeDriverEngine)
	sp := s.as()
	sp.firstAccount()
	sp.call("POST", "/v1/model_configs", map[string]any{"model_alias": "scripted", "provider_type": "anthropic-messages", "upstream_model": "scripted", "base_url": modelURL, "api_key": "k"}, 200)
	spEnv := sp.call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}}, 200)
	spAgent := sp.call("POST", "/v1/agents", map[string]any{"name": "lat", "model": "scripted", "harness": map[string]any{"id": "mcode"}, "tools": []any{map[string]any{"type": "agent_toolset_20260401"}}}, 200)
	measure("split", sp, spAgent["id"].(string), spEnv["id"].(string))
}

// toolLatencyMs returns the ms between the last req: (agent.tool_use) of the given tool and its
// result (agent.tool_result), both by processed_at.
func toolLatencyMs(in *installation, sid, toolName string) (int64, bool) {
	_, evs := in.events(sid)
	var useAt time.Time
	var useID string
	for _, e := range evs {
		if e["type"] == "agent.tool_use" && e["name"] == toolName {
			if ts, ok := e["processed_at"].(string); ok {
				if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
					useAt, useID = parsed, e["id"].(string)
				}
			}
		}
	}
	if useID == "" {
		return 0, false
	}
	for _, e := range evs {
		if e["type"] == "agent.tool_result" && e["tool_use_id"] == useID {
			if ts, ok := e["processed_at"].(string); ok {
				if parsed, err := time.Parse(time.RFC3339Nano, ts); err == nil {
					return parsed.Sub(useAt).Milliseconds(), true
				}
			}
		}
	}
	return 0, false
}

// startScriptedModel runs the scripted model server and returns its base URL.
func startScriptedModel(t *testing.T) string {
	url, _ := startScriptedModelLogged(t, "")
	return url
}

// modelRequest is one logged request to the scripted model: its thinking parameter (null when
// none), the extra header the model config carried, and the tools it was offered.
type modelRequest struct {
	Thinking        json.RawMessage `json:"thinking"`
	ThinkingHeader  *string         `json:"thinkingHeader"`
	Tools           []string        `json:"tools"`
	AvailableSkills bool            `json:"availableSkills"`
	SystemHead      string          `json:"systemHead"`
	SystemRole      string          `json:"systemRole"`
}

// readModelLog parses the scripted model's request log (one JSON object per line).
func readModelLog(t *testing.T, path string) []modelRequest {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("model log: %v", err)
	}
	var out []modelRequest
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var r modelRequest
		if json.Unmarshal([]byte(line), &r) == nil {
			out = append(out, r)
		}
	}
	return out
}

// startScriptedModelLogged runs the scripted model, optionally writing its request log to logPath,
// and returns its base URL and the log path.
func startScriptedModelLogged(t *testing.T, logPath string) (string, string) {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node is not on PATH: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	args := []string{"testdata/mcode-scripted-model.mjs", "0"}
	if logPath != "" {
		args = append(args, logPath)
	}
	cmd := exec.CommandContext(ctx, node, args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
	})
	reader := bufio.NewReader(stdout)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		line, err := reader.ReadString('\n')
		if strings.HasPrefix(line, "SCRIPTED_MODEL_READY ") {
			go io.Copy(io.Discard, reader)
			return strings.TrimSpace(strings.TrimPrefix(line, "SCRIPTED_MODEL_READY ")), logPath
		}
		if err != nil {
			break
		}
	}
	t.Fatal("the scripted model did not become ready")
	return "", ""
}

// copyTree copies a file or directory tree.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	info, err := os.Stat(src)
	if err != nil {
		t.Fatalf("copy %s: %v", src, err)
	}
	if !info.IsDir() {
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, raw, info.Mode()); err != nil {
			t.Fatal(err)
		}
		return
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, ent := range entries {
		copyTree(t, filepath.Join(src, ent.Name()), filepath.Join(dst, ent.Name()))
	}
}
