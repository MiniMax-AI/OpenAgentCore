import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { randomBytes } from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";

async function httpJson(url, opts = {}) {
  const res = await fetch(url, {
    method: opts.method ?? "GET",
    headers: {
      "content-type": "application/json",
      "connection": "close",
      ...(opts.headers ?? {}),
    },
    ...(opts.body ? { body: JSON.stringify(opts.body) } : {}),
  });
  const text = await res.text();
  let json = null;
  try { json = JSON.parse(text); } catch {}
  if (!res.ok) {
    const err = new Error(`HTTP ${res.status} ${url}: ${text}`);
    err.status = res.status;
    err.bodyText = text;
    throw err;
  }
  return { json, headers: res.headers, text };
}

async function waitHealth(url, label, timeoutMs = 20000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    try {
      const res = await fetch(url);
      if (res.ok) return;
    } catch {}
    await new Promise((r) => setTimeout(r, 200));
  }
  throw new Error(`${label} health endpoint ${url} did not become ready in ${timeoutMs}ms`);
}

function spawnProc(bin, args, env, logPath) {
  const fd = fs.openSync(logPath, "w");
  const child = spawn(bin, args, {
    env: { ...process.env, ...env },
    stdio: ["ignore", fd, fd],
  });
  return { child, logPath, closeLog: () => { try { fs.closeSync(fd); } catch {} } };
}

async function stopProc(p) {
  if (!p || !p.child || p.child.exitCode !== null) return;
  p.child.kill("SIGTERM");
  await new Promise((resolve) => {
    const t = setTimeout(() => {
      try { p.child.kill("SIGKILL"); } catch {}
      resolve();
    }, 8000);
    p.child.once("exit", () => { clearTimeout(t); resolve(); });
  });
  p.closeLog();
}

function makeSSEToolTurn(toolId, command, finalText, toolResults) {
  let block;
  let stopReason = "tool_use";
  if (toolResults.length === 0) {
    block = { type: "tool_use", id: toolId, name: "bash", input: { command } };
  } else {
    stopReason = "end_turn";
    const out = toolResults.map((tr) => String(tr.content ?? "")).join(" ");
    block = { type: "text", text: `${finalText}: ${out.trim()}` };
  }
  const msgId = `msg_${toolId}_${toolResults.length}`;
  return [
    `event: message_start\ndata: ${JSON.stringify({
      type: "message_start",
      message: { id: msgId, type: "message", role: "assistant", model: "mock-modes", content: [], stop_reason: null, stop_sequence: null, usage: { input_tokens: 10, output_tokens: 0 } },
    })}\n\n`,
    `event: content_block_start\ndata: ${JSON.stringify({
      type: "content_block_start",
      index: 0,
      content_block: block.type === "tool_use"
        ? { type: "tool_use", id: block.id, name: block.name, input: {} }
        : { type: "text", text: "" },
    })}\n\n`,
    block.type === "tool_use"
      ? `event: content_block_delta\ndata: ${JSON.stringify({ type: "content_block_delta", index: 0, delta: { type: "input_json_delta", partial_json: JSON.stringify(block.input) } })}\n\n`
      : `event: content_block_delta\ndata: ${JSON.stringify({ type: "content_block_delta", index: 0, delta: { type: "text_delta", text: block.text } })}\n\n`,
    `event: content_block_stop\ndata: ${JSON.stringify({ type: "content_block_stop", index: 0 })}\n\n`,
    `event: message_delta\ndata: ${JSON.stringify({
      type: "message_delta",
      delta: { stop_reason: stopReason, stop_sequence: null },
      usage: { output_tokens: 15 },
    })}\n\n`,
    `event: message_stop\ndata: ${JSON.stringify({ type: "message_stop" })}\n\n`,
  ];
}

async function main() {
  const installDir = process.env.INSTALL_DIR;
  const mysqlDsn = process.env.OAC_MYSQL_DSN;
  assert.ok(installDir && mysqlDsn, "INSTALL_DIR and OAC_MYSQL_DSN required");

  const runTmp = fs.mkdtempSync(path.join(os.tmpdir(), "oac-g66-modes-"));
  const internalKey = "internal-modes-" + randomBytes(8).toString("hex");
  const masterKey = "master-" + randomBytes(16).toString("hex");
  const tokenSecret = "token-" + randomBytes(16).toString("hex");
  const workSecret = "work-" + randomBytes(16).toString("hex");

  const otlpBatches = [];
  const otlpSrv = http.createServer((req, res) => {
    const chunks = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => {
      const raw = Buffer.concat(chunks).toString("utf8");
      try { otlpBatches.push(JSON.parse(raw)); } catch {}
      res.writeHead(200, { "content-type": "application/json" });
      res.end("{}");
    });
  });
  await new Promise((r) => otlpSrv.listen(0, "127.0.0.1", r));
  const otlpPort = otlpSrv.address().port;

  let turnMode = "mode-c";
  const llmSrv = http.createServer((req, res) => {
    const chunks = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => {
      const body = JSON.parse(Buffer.concat(chunks).toString("utf8"));
      const toolResults = [];
      for (const m of body.messages || []) {
        if (m.role !== "user" || !Array.isArray(m.content)) continue;
        for (const blk of m.content) {
          if (blk?.type === "tool_result") toolResults.push(blk);
        }
      }
      const sse = turnMode === "mode-d"
        ? makeSSEToolTurn("tu_kvm_mode_d", "echo KVM_MODE_D_EDGE_OK && uname -s", "MODE_D_KVM_PASS", toolResults)
        : makeSSEToolTurn("tu_kvm_mode_c", "echo KVM_MODE_C_3TIER_OK && uname -s", "MODE_C_KVM_PASS", toolResults);
      res.writeHead(200, { "content-type": "text/event-stream; charset=utf-8", "connection": "close" });
      for (const c of sse) res.write(c);
      res.end();
    });
  });
  await new Promise((r) => llmSrv.listen(0, "127.0.0.1", r));
  const llmPort = llmSrv.address().port;

  const otelBaseEnv = {
    OTEL_METRICS_EXPORTER: "prometheus",
    OTEL_TRACES_SAMPLER_ARG: "1.0",
    OTEL_EXPORTER_OTLP_TRACES_ENDPOINT: `http://127.0.0.1:${otlpPort}/v1/traces`,
  };
  const sharedSecretsEnv = {
    OAC_MYSQL_DSN: mysqlDsn,
    OAC_INTERNAL_RPC_KEY: internalKey,
    OAC_MASTER_KEY: masterKey,
    OAC_TOKEN_SECRET: tokenSecret,
    OAC_WORK_SECRET: workSecret,
    OAC_MINIMAX_CODE_DIR: path.join(installDir, "harnesses", "minimax-code"),
  };

  const cpPort = 18110;
  const rpcPort = 18111;
  const workerPort = 18112;
  const runnerMetricsPort = 18113;
  const dispMetricsPort = 18114;
  const edgeMetricsPort = 18115;

  const oacServerBin = path.join(installDir, "bin", "oac-server");
  const oacDispBin = path.join(installDir, "bin", "oac-dispatcher");

  let cpProc, runnerProc, dispProc, edgeProc;
  try {
    // 1. Start Mode C 3-tier processes
    cpProc = spawnProc(oacServerBin, [
      "-role=control-plane",
      `-addr=127.0.0.1:${cpPort}`,
      `-rpc-addr=127.0.0.1:${rpcPort}`,
      `-worker-addr=:${workerPort}`,
      "-sandbox-provider=none",
    ], { ...sharedSecretsEnv, ...otelBaseEnv, OTEL_SERVICE_NAME: "oac-control-plane" }, path.join(runTmp, "cp.log"));

    await waitHealth(`http://127.0.0.1:${cpPort}/readyz`, "control-plane");

    runnerProc = spawnProc(oacServerBin, [
      "-role=runner",
      "-runner-owner-id=kvm-runner-1",
      `-metrics-addr=127.0.0.1:${runnerMetricsPort}`,
    ], { ...sharedSecretsEnv, ...otelBaseEnv, OTEL_SERVICE_NAME: "oac-runner" }, path.join(runTmp, "runner.log"));

    await waitHealth(`http://127.0.0.1:${runnerMetricsPort}/readyz`, "runner");

    dispProc = spawnProc(oacDispBin, [
      `-rpc-url=http://127.0.0.1:${rpcPort}`,
      `-internal-key=${internalKey}`,
      `-worker-public-url=http://HOST_GATEWAY:${workerPort}/rpc`,
      `-worker-port=${workerPort}`,
      `-sandbox-provider=microsandbox`,
      `-msb-home=${path.join(installDir, "msb-home")}`,
      `-state-file=${path.join(runTmp, "mode-c-sandboxes.json")}`,
      `-metrics-addr=127.0.0.1:${dispMetricsPort}`,
      `-harness-dir=${path.join(installDir, "harnesses", "minimax-code")}`,
      `-poll-scope-env-type=cloud`,
    ], { ...otelBaseEnv, OTEL_SERVICE_NAME: "oac-dispatcher" }, path.join(runTmp, "disp.log"));

    await waitHealth(`http://127.0.0.1:${dispMetricsPort}/readyz`, "dispatcher");

    const baseUrl = `http://127.0.0.1:${cpPort}`;
    const nonce = randomBytes(4).toString("hex");
    const signupA = await httpJson(`${baseUrl}/v1/console/signup`, {
      method: "POST",
      body: { email: `modes-a-${nonce}@example.com`, password: "Password123!", name: `ws-a-${nonce}` },
    });
    const cookieA = signupA.headers.get("set-cookie").split(";")[0];
    const keyA = (await httpJson(`${baseUrl}/v1/console/api_keys`, {
      method: "POST",
      headers: { cookie: cookieA },
      body: { name: "key-a" },
    })).json.api_key;
    const hdrA = { "x-api-key": keyA };

    await httpJson(`${baseUrl}/v1/model_configs`, {
      method: "POST",
      headers: hdrA,
      body: {
        model_alias: "mock-modes",
        provider_type: "anthropic-messages",
        upstream_model: "mock-modes",
        base_url: `http://127.0.0.1:${llmPort}`,
        api_key: "sk-modes",
      },
    });
    const envCloud = (await httpJson(`${baseUrl}/v1/environments`, {
      method: "POST",
      headers: hdrA,
      body: { name: `cloud-${nonce}`, config: { type: "cloud" } },
    })).json;
    const agentA = (await httpJson(`${baseUrl}/v1/agents`, {
      method: "POST",
      headers: hdrA,
      body: {
        name: `agent-a-${nonce}`,
        model: { id: "mock-modes" },
        tools: [{ type: "agent_toolset_20260401" }],
      },
    })).json;

    // Execute Mode C turn inside KVM with incoming traceparent
    const traceId = "abcdef0123456789abcdef0123456789";
    const sessC = (await httpJson(`${baseUrl}/v1/sessions`, {
      method: "POST",
      headers: hdrA,
      body: { agent: agentA.id, environment_id: envCloud.id },
    })).json;
    const postEvC = await httpJson(`${baseUrl}/v1/sessions/${sessC.id}/events`, {
      method: "POST",
      headers: { ...hdrA, traceparent: `00-${traceId}-1122334455667788-01` },
      body: { events: [{ type: "user.message", content: [{ type: "text", text: "verify mode c kvm" }] }] },
    });
    assert.ok((postEvC.headers.get("traceparent") || "").includes(traceId), "expected echoed traceparent");

    let modeCDone = false;
    for (let i = 0; i < 120; i += 1) {
      const evs = (await httpJson(`${baseUrl}/v1/sessions/${sessC.id}/events`, { headers: hdrA })).text;
      if (evs.includes("MODE_C_KVM_PASS") && evs.includes("KVM_MODE_C_3TIER_OK")) {
        modeCDone = true;
        break;
      }
      await new Promise((r) => setTimeout(r, 500));
    }
    assert.ok(modeCDone, "Mode C 3-tier KVM turn did not complete");
    assert.ok(fs.existsSync(path.join(runTmp, "mode-c-sandboxes.json")), "expected FileSandboxTable JSON on disk");

    // Verify Prometheus /metrics on CP, Runner, and Dispatcher
    for (const [label, mUrl, mustHave] of [
      ["cp", `http://127.0.0.1:${cpPort}/metrics`, "ma_server_http_request_total"],
      ["runner", `http://127.0.0.1:${runnerMetricsPort}/metrics`, "ma_server_turn_queue_duration_ms"],
      ["dispatcher", `http://127.0.0.1:${dispMetricsPort}/metrics`, "ma_dispatcher_sandbox_ready_duration_ms"],
    ]) {
      const mRes = await fetch(mUrl);
      assert.equal(mRes.status, 200, `${label} /metrics expected 200`);
      const mText = await mRes.text();
      assert.ok(mText.includes(mustHave), `${label} /metrics missing ${mustHave}`);
      for (const bad of ["group_id=", "session_id=", "sandbox_id=", "error_message=", "tool_name="]) {
        assert.ok(!mText.includes(bad), `${label} /metrics leaked forbidden label ${bad}`);
      }
    }

    // 2. Verify Mode D (self_hosted + oac_edge_* token + tenant isolation + revocation) inside live KVM
    turnMode = "mode-d";
    const envSelfA = (await httpJson(`${baseUrl}/v1/environments`, {
      method: "POST",
      headers: hdrA,
      body: { name: `vpc-a-${nonce}`, config: { type: "self_hosted" } },
    })).json;
    const edgeRec = (await httpJson(`${baseUrl}/v1/edge_dispatchers`, {
      method: "POST",
      headers: hdrA,
      body: { name: `edge-vpc-${nonce}` },
    })).json;
    assert.ok(edgeRec.token?.startsWith("oac_edge_"), "expected oac_edge_ token");

    // Cross-tenant setup (Tenant B)
    const signupB = await httpJson(`${baseUrl}/v1/console/signup`, {
      method: "POST",
      body: { email: `modes-b-${nonce}@example.com`, password: "Password123!", name: `ws-b-${nonce}` },
    });
    const cookieB = signupB.headers.get("set-cookie").split(";")[0];
    const keyB = (await httpJson(`${baseUrl}/v1/console/api_keys`, {
      method: "POST",
      headers: { cookie: cookieB },
      body: { name: "key-b" },
    })).json.api_key;
    const hdrB = { "x-api-key": keyB };
    const envSelfB = (await httpJson(`${baseUrl}/v1/environments`, {
      method: "POST",
      headers: hdrB,
      body: { name: `vpc-b-${nonce}`, config: { type: "self_hosted" } },
    })).json;
    await httpJson(`${baseUrl}/v1/model_configs`, {
      method: "POST",
      headers: hdrB,
      body: {
        model_alias: "mock-modes",
        provider_type: "anthropic-messages",
        upstream_model: "mock-modes",
        base_url: `http://127.0.0.1:${llmPort}`,
        api_key: "sk-modes-b",
      },
    });
    const agentB = (await httpJson(`${baseUrl}/v1/agents`, {
      method: "POST",
      headers: hdrB,
      body: { name: `agent-b-${nonce}`, model: { id: "mock-modes" }, tools: [{ type: "agent_toolset_20260401" }] },
    })).json;
    const sessSelfB = (await httpJson(`${baseUrl}/v1/sessions`, {
      method: "POST",
      headers: hdrB,
      body: { agent: agentB.id, environment_id: envSelfB.id },
    })).json;
    const sessSelfA = (await httpJson(`${baseUrl}/v1/sessions`, {
      method: "POST",
      headers: hdrA,
      body: { agent: agentA.id, environment_id: envSelfA.id },
    })).json;

    // Edge token isolation checks on sandbox-spec
    const edgeHdr = { Authorization: `Bearer ${edgeRec.token}` };
    const okSpec = await fetch(`${baseUrl}/v1/work/${sessSelfA.id}/sandbox-spec`, { headers: edgeHdr });
    assert.equal(okSpec.status, 200, "edge token must read own self_hosted sandbox-spec");
    const deniedCloud = await fetch(`${baseUrl}/v1/work/${sessC.id}/sandbox-spec`, { headers: edgeHdr });
    assert.equal(deniedCloud.status, 403, "edge token must be denied cloud session sandbox-spec");
    const deniedTenantB = await fetch(`${baseUrl}/v1/work/${sessSelfB.id}/sandbox-spec`, { headers: edgeHdr });
    assert.equal(deniedTenantB.status, 403, "edge token must be denied other tenant sandbox-spec");

    edgeProc = spawnProc(oacDispBin, [
      `-rpc-url=http://127.0.0.1:${rpcPort}`,
      `-internal-key=${edgeRec.token}`,
      `-worker-public-url=http://HOST_GATEWAY:${workerPort}/rpc`,
      `-worker-port=${workerPort}`,
      `-sandbox-provider=microsandbox`,
      `-msb-home=${path.join(installDir, "msb-home")}`,
      `-state-file=${path.join(runTmp, "mode-d-edge-sandboxes.json")}`,
      `-metrics-addr=127.0.0.1:${edgeMetricsPort}`,
      `-harness-dir=${path.join(installDir, "harnesses", "minimax-code")}`,
    ], { ...otelBaseEnv, OTEL_SERVICE_NAME: "oac-edge-dispatcher" }, path.join(runTmp, "edge.log"));

    await waitHealth(`http://127.0.0.1:${edgeMetricsPort}/readyz`, "edge-dispatcher");

    await httpJson(`${baseUrl}/v1/sessions/${sessSelfA.id}/events`, {
      method: "POST",
      headers: hdrA,
      body: { events: [{ type: "user.message", content: [{ type: "text", text: "verify mode d kvm" }] }] },
    });

    let modeDDone = false;
    for (let i = 0; i < 120; i += 1) {
      const evs = (await httpJson(`${baseUrl}/v1/sessions/${sessSelfA.id}/events`, { headers: hdrA })).text;
      if (evs.includes("MODE_D_KVM_PASS") && evs.includes("KVM_MODE_D_EDGE_OK")) {
        modeDDone = true;
        break;
      }
      await new Promise((r) => setTimeout(r, 500));
    }
    assert.ok(modeDDone, "Mode D edge dispatcher KVM turn did not complete");

    // Revoke edge token and confirm immediate denial
    await httpJson(`${baseUrl}/v1/edge_dispatchers/${edgeRec.id}`, { method: "DELETE", headers: hdrA });
    const postRevoke = await fetch(`${baseUrl}/v1/work/${sessSelfA.id}/sandbox-spec`, { headers: edgeHdr });
    assert.equal(postRevoke.status, 401, "revoked edge token must receive 401");

    // Shut down processes gracefully so OTLP spans flush cleanly
    await stopProc(edgeProc);
    await stopProc(dispProc);
    await stopProc(runnerProc);
    await stopProc(cpProc);

    const otlpText = JSON.stringify(otlpBatches);
    assert.ok(otlpText.includes(traceId), `expected OTLP collector to receive traceId ${traceId}`);
    for (const svc of ["oac-control-plane", "oac-runner", "oac-dispatcher", "oac-edge-dispatcher"]) {
      assert.ok(otlpText.includes(svc), `expected OTLP spans from service ${svc}`);
    }

    console.log("G6.6 Modes C/D & OTel KVM Acceptance PASSED");
  } catch (err) {
    console.error("ACCEPTANCE FAILED:", err);
    for (const [name, p] of [["cp", cpProc], ["runner", runnerProc], ["disp", dispProc], ["edge", edgeProc]]) {
      if (p && fs.existsSync(p.logPath)) {
        console.error(`=== ${name}.log ===\n` + fs.readFileSync(p.logPath, "utf8").slice(-4000));
      }
    }
    throw err;
  } finally {
    await stopProc(edgeProc);
    await stopProc(dispProc);
    await stopProc(runnerProc);
    await stopProc(cpProc);
    otlpSrv.close();
    llmSrv.close();
    fs.rmSync(runTmp, { recursive: true, force: true });
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
