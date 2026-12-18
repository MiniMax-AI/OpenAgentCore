package integration_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/dispatcher"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func TestRuntimeSkillCompanionMountsVaultSecretsAndMCPConfig(t *testing.T) {
	for _, row := range engineRows {
		t.Run(row.id, func(t *testing.T) { runtimeMountsVaultSecretsAndMCPConfig(t, row) })
	}
}

// The agents with MCP servers run on row's engine.
func runtimeMountsVaultSecretsAndMCPConfig(t *testing.T, row engineRow) {
	ctx := context.Background()
	st := newTestStack(t, nil, row.harness(t))

	u, _, err := st.builtin.CreateUser(ctx, "rt-int@example.com", "pass1234", "grp_rt_int")
	if err != nil {
		t.Fatal(err)
	}
	k, err := st.builtin.CreateAPIKey(ctx, "grp_rt_int", u.UserID, "rt-key", 0)
	if err != nil {
		t.Fatal(err)
	}
	apiKey := k.PlainKey

	// 1. Upload multi-file skill with executable script companion file.
	var skBuf bytes.Buffer
	mw := multipart.NewWriter(&skBuf)
	addPart := func(rel string, body string) {
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", `form-data; name="files[]"; filename="`+rel+`"`)
		h.Set("Content-Type", "application/octet-stream")
		p, _ := mw.CreatePart(h)
		_, _ = p.Write([]byte(body))
	}
	addPart("check-suite/SKILL.md", "---\nname: check-suite\ndescription: companion files check\n---\nRun ./scripts/check.sh\n")
	addPart("check-suite/scripts/check.sh", "#!/bin/sh\necho COMPANION_OK\n")
	_ = mw.Close()

	req, _ := http.NewRequest("POST", st.srv.URL+"/v1/skills", &skBuf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("x-api-key", apiKey)
	skResp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer skResp.Body.Close()
	if skResp.StatusCode != 200 {
		b, _ := io.ReadAll(skResp.Body)
		t.Fatalf("upload multi-file skill failed: %d %s", skResp.StatusCode, b)
	}

	// 2. Create Vault with environment_variable AND static_bearer credentials.
	code, _, vObj, vRaw := httpJSON(t, "POST", st.srv.URL+"/v1/vaults", apiKey, nil, map[string]any{
		"display_name": "Runtime Secrets",
	})
	if code != 200 {
		t.Fatalf("create vault: %d %s", code, vRaw)
	}
	vaultID := vObj["id"].(string)

	envSecret := "super-real-env-secret-xyz987"
	code, _, _, cRaw := httpJSON(t, "POST", st.srv.URL+"/v1/vaults/"+vaultID+"/credentials", apiKey, nil, map[string]any{
		"auth": map[string]any{
			"type":         "environment_variable",
			"secret_name":  "RT_UPSTREAM_KEY",
			"secret_value": envSecret,
			"networking":   map[string]any{"type": "limited", "allowed_hosts": []string{"api.example.com"}},
		},
	})
	if code != 200 {
		t.Fatalf("create env cred: %d %s", code, cRaw)
	}
	mcpSecret := "mcp-bearer-secret-654"
	code, _, _, mRaw := httpJSON(t, "POST", st.srv.URL+"/v1/vaults/"+vaultID+"/credentials", apiKey, nil, map[string]any{
		"auth": map[string]any{
			"type":           "static_bearer",
			"token":          mcpSecret,
			"mcp_server_url": "https://mcp.example.com/rpc",
		},
	})
	if code != 200 {
		t.Fatalf("create mcp cred: %d %s", code, mRaw)
	}

	// 3. Agent with custom skill, remote mcp_servers + mcp_toolset, and enabled web_fetch passes validation!
	connectModel(t, st, "grp_rt_int", "claude-sonnet-4-6")
	code, _, agObj, agRaw := httpJSON(t, "POST", st.srv.URL+"/v1/agents", apiKey, nil, map[string]any{
		"name":   "rt-agent",
		"model":  "claude-sonnet-4-6",
		"system": "Use skills, MCP, and web_fetch.",
		"skills": []map[string]any{{"type": "custom", "skill_id": "check-suite"}},
		"mcp_servers": []map[string]any{
			{"type": "url", "name": "srv1", "url": "https://mcp.example.com/rpc"},
		},
		"tools": []map[string]any{
			{
				"type":           "agent_toolset_20260401",
				"default_config": map[string]any{"enabled": true},
				"configs": []map[string]any{
					{"name": "web_fetch", "enabled": true, "allowed_domains": []string{"example.com"}},
				},
			},
			{"type": "mcp_toolset", "mcp_server_name": "srv1"},
		},
		"harness": map[string]any{"id": row.id},
	})
	if code != 200 {
		t.Fatalf("create agent with mcp+web_fetch: %d %s", code, agRaw)
	}
	agentID := agObj["id"].(string)

	// Invalid mcp_toolset reference rejected with 400.
	badCode, _, _, _ := httpJSON(t, "POST", st.srv.URL+"/v1/agents", apiKey, nil, map[string]any{
		"name":  "bad-mcp-agent",
		"model": "claude-sonnet-4-6",
		"tools": []map[string]any{{"type": "mcp_toolset", "mcp_server_name": "undeclared"}},
	})
	if badCode != 400 {
		t.Fatalf("expected 400 for undeclared mcp_toolset server, got %d", badCode)
	}

	// A permission policy that is not one of the two is refused when an agent is created
	// and when it is updated, for a toolset and for one tool of it.
	for _, policy := range []string{"auto", "never", ""} {
		for _, config := range []map[string]any{
			{"default_config": map[string]any{"permission_policy": map[string]any{"type": policy}}},
			{"configs": []map[string]any{{"name": "bash", "permission_policy": map[string]any{"type": policy}}}},
		} {
			config["type"] = "agent_toolset_20260401"
			for _, path := range []string{"/v1/agents", "/v1/agents/" + agentID} {
				code, _, _, raw := httpJSON(t, "POST", st.srv.URL+path, apiKey, nil, map[string]any{
					"name": "policy-agent", "model": "claude-sonnet-4-6", "tools": []map[string]any{config},
				})
				if code != 400 || !strings.Contains(string(raw), "permission_policy.type must be one of always_allow, always_ask") {
					t.Fatalf("permission policy %q on %s: %d %s", policy, path, code, raw)
				}
			}
		}
	}

	code, _, envObj, envRaw := httpJSON(t, "POST", st.srv.URL+"/v1/environments", apiKey, nil, map[string]any{
		"name": "rt-env",
		"config": map[string]any{
			"type": "cloud",
			"networking": map[string]any{
				"type":              "unrestricted",
				"allow_mcp_servers": true,
			},
		},
	})
	if code != 200 {
		t.Fatalf("create env allow_mcp_servers=true: %d %s", code, envRaw)
	}
	envID := envObj["id"].(string)

	code, _, sessObj, sessRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", apiKey, nil, map[string]any{
		"agent":          agentID,
		"environment_id": envID,
		"vault_ids":      []string{vaultID},
	})
	if code != 200 {
		t.Fatalf("create session: %d %s", code, sessRaw)
	}
	sessID := sessObj["id"].(string)

	// The sandbox worker below is this test's own script, which only the test harness runs, so its
	// session is of an agent with the skill that names no harness.
	code, _, wAgObj, wAgRaw := httpJSON(t, "POST", st.srv.URL+"/v1/agents", apiKey, nil, map[string]any{
		"name":   "rt-worker-agent",
		"model":  "claude-sonnet-4-6",
		"skills": []map[string]any{{"type": "custom", "skill_id": "check-suite"}},
	})
	if code != 200 {
		t.Fatalf("create worker agent: %d %s", code, wAgRaw)
	}
	code, _, wSessObj, wSessRaw := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", apiKey, nil, map[string]any{
		"agent":          wAgObj["id"],
		"environment_id": envID,
		"vault_ids":      []string{vaultID},
	})
	if code != 200 {
		t.Fatalf("create worker session: %d %s", code, wSessRaw)
	}
	workerSessID := wSessObj["id"].(string)

	// 4. Verify Worker running on FakeSandboxProvider sees /mnt/session/skills/check-suite/scripts/check.sh (0o555)
	// AND placeholder env var (NEVER plaintext envSecret!).
	workerPath := filepath.Join(t.TempDir(), "rt-worker.mjs")
	workerScript := `import fs from "fs";
import path from "path";

const args = process.argv.slice(2);
const getArg = (f) => { const i = args.indexOf(f); return i >= 0 ? args[i + 1] : ""; };
const rpcUrl = getArg("--url");
const secret = fs.readFileSync(0, "utf8").trim();
const root = process.env.OAC_FAKE_ROOTFS || "";
const guest = (p) => (root ? path.join(root, p.replace(/^\/+/, "")) : p);

async function rpc(method, params) {
  const r = await fetch(rpcUrl, {
    method: "POST",
    headers: { "Content-Type": "application/json", "Authorization": "Bearer " + secret },
    body: JSON.stringify({ jsonrpc: "2.0", id: "1", method, params }),
  });
  return r.json();
}

const scriptPath = guest("/mnt/session/skills/check-suite/scripts/check.sh");
const content = fs.readFileSync(scriptPath, "utf8");
const st = fs.statSync(scriptPath);
const envVal = process.env.RT_UPSTREAM_KEY || "";
if (!content.includes("COMPANION_OK")) throw new Error("missing script content");
if ((st.mode & 0o111) === 0) throw new Error("expected executable bit on check.sh, mode=" + st.mode.toString(8));
if (!envVal.startsWith("OAC_SECRET_PLACEHOLDER_")) throw new Error("expected placeholder env var, got " + envVal);

const readRes = await rpc("sandbox.read", [{ waitMs: 5000 }]);
const callId = readRes?.result?.pending?.[0]?.tool_use_id || "tu_rt_1";
await rpc("sandbox.submitResult", [callId, { type: "tool_result", tool_use_id: callId, content: [{ type: "text", text: "ENV=" + envVal }], is_error: false }]);
`
	if err := os.WriteFile(workerPath, []byte(workerScript), 0o755); err != nil {
		t.Fatal(err)
	}
	wSum := sha256.Sum256([]byte(workerScript))
	workSecret := []byte("g6-rt-work-secret-0123456789abcd")
	wq := store.NewWorkQueue(st.db, st.es, st.sl, st.bell, store.WorkQueueOptions{
		WorkSecret: workSecret,
		Vaults:     st.vaults,
		Skills:     st.skills,
		HarnessResolver: func(b contracts.HarnessBinding) (contracts.HarnessDeclaration, error) {
			return contracts.HarnessDeclaration{
				ID:                   b.ID,
				Version:              b.Version,
				WorkerArtifactPath:   workerPath,
				WorkerArtifactSHA256: hex.EncodeToString(wSum[:]),
			}, nil
		},
	})
	fp, err := sandbox.NewFakeSandboxProvider(sandbox.FakeSandboxOptions{WorkerPath: workerPath})
	if err != nil {
		t.Fatal(err)
	}
	defer fp.Close()

	workerRPCSrv := api.NewWorkerRPCServer(st.db, st.es, st.sl, st.bell, wq, workSecret)
	workerHTTP := httptest.NewServer(workerRPCSrv)
	defer workerHTTP.Close()

	disp := dispatcher.New(dispatcher.Config{
		WorkerRPCURL:       workerHTTP.URL,
		HandoffWaitMs:      5000,
		ReclaimOlderThanMs: 5000,
		OnError:            func(e error) { t.Logf("disp err: %v", e) },
	}, wq, fp, dispatcher.NewSandboxTable(st.db, nil))

	dispCtx, dispCancel := context.WithCancel(ctx)
	defer dispCancel()
	go func() { _ = disp.Start(dispCtx) }()

	head := st.sl.Bind(contracts.ThreadRef{SessionID: workerSessID, ThreadID: contracts.MainThreadID}, nil)
	if wrote, err := head.RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use",
		Body: contracts.RawJSON(`{"tool_use_id":"tu_rt_1","name":"bash","tool_name":"bash","input":{"command":"check"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
	}); err != nil || !wrote {
		t.Fatalf("RequestTool: wrote=%v err=%v", wrote, err)
	}

	deadline := time.Now().Add(8 * time.Second)
	var toolOut string
	for time.Now().Before(deadline) {
		tw, err := st.sl.ToolWait(ctx, contracts.ThreadRef{SessionID: workerSessID, ThreadID: contracts.MainThreadID}, "tu_rt_1")
		if err == nil && tw != nil && tw.Result != nil {
			toolOut = string(tw.Result.Result)
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(toolOut, "OAC_SECRET_PLACEHOLDER_RT_UPSTREAM_KEY") || strings.Contains(toolOut, envSecret) {
		t.Fatalf("unexpected tool result (must use placeholder and never leak plaintext): %q", toolOut)
	}
	hist := fp.CreateHistory()
	if len(hist) == 0 || len(hist[0].Secrets) != 1 || !slices.Contains(hist[0].Secrets[0].Allow, "api.example.com") {
		t.Fatalf("expected SecretSpec in SandboxCreateOptions, got %+v", hist)
	}

	// 5. Verify ResolveMCPHeaders resolves matching origin & returns secret safely.
	hdrs, err := st.vaults.ResolveMCPHeaders(ctx, "grp_rt_int", []string{vaultID}, "https://mcp.example.com/rpc")
	if err != nil || hdrs["Authorization"] != "Bearer "+mcpSecret {
		t.Fatalf("ResolveMCPHeaders mismatch: %+v err=%v", hdrs, err)
	}

	// 6. Verify allow_mcp_servers=false environment blocks MCP session creation & sse server agent creates cleanly.
	_, _, sseAgent, _ := httpJSON(t, "POST", st.srv.URL+"/v1/agents", apiKey, nil, map[string]any{
		"name":  "rt-sse-agent",
		"model": "claude-sonnet-4-6",
		"mcp_servers": []map[string]any{
			{"type": "sse", "name": "s-sse", "url": "https://mcp.example.com/sse"},
		},
		"tools": []map[string]any{
			{"type": "mcp_toolset", "mcp_server_name": "s-sse"},
		},
		"harness": map[string]any{"id": row.id},
	})
	sseAgentID := sseAgent["id"].(string)
	_, _, limEnv, _ := httpJSON(t, "POST", st.srv.URL+"/v1/environments", apiKey, nil, map[string]any{
		"name": "rt-env-nomcp",
		"config": map[string]any{
			"type": "cloud",
			"networking": map[string]any{
				"type":              "limited",
				"allowed_hosts":     []string{"api.example.com"},
				"allow_mcp_servers": false,
			},
		},
	})
	badSessCode, _, _, _ := httpJSON(t, "POST", st.srv.URL+"/v1/sessions", apiKey, nil, map[string]any{
		"agent":          sseAgentID,
		"environment_id": limEnv["id"].(string),
	})
	if badSessCode != 400 {
		t.Fatalf("expected 400 when creating MCP session against allow_mcp_servers=false env, got %d", badSessCode)
	}
	if okAllowed, _ := st.sessions.IsMCPAllowedForSession(ctx, sessID); !okAllowed {
		t.Fatalf("expected IsMCPAllowedForSession true for allow_mcp_servers=true session")
	}
}
