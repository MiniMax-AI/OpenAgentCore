package integration_test

import (
	"bufio"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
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
		Protocol:       contracts.HarnessProtocolVersion,
		Capabilities:   []string{contracts.CapResumeByCallID, contracts.CapSandboxOps},
		ModelProtocols: []string{"anthropic-messages"},
	}
	e.Driver.Runtime = "node"
	e.Driver.Command = []string{"driver.mjs"}
	in.manifest(true, e)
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

// startScriptedModel runs the scripted model server and returns its base URL.
func startScriptedModel(t *testing.T) string {
	t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skipf("node is not on PATH: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, node, "testdata/mcode-scripted-model.mjs", "0")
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
			return strings.TrimSpace(strings.TrimPrefix(line, "SCRIPTED_MODEL_READY "))
		}
		if err != nil {
			break
		}
	}
	t.Fatal("the scripted model did not become ready")
	return ""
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
