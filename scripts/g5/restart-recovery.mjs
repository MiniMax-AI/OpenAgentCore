import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { promisify } from "node:util";
const execFileAsync = promisify(execFile);
import { randomBytes } from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { pathToFileURL } from "node:url";

async function loadAnthropic() {
  const sdkPath = process.env.ANTHROPIC_SDK_PATH;
  if (sdkPath) {
    const entry = sdkPath.endsWith(".mjs") || sdkPath.endsWith(".js")
      ? sdkPath
      : path.join(sdkPath, "index.mjs");
    return (await import(pathToFileURL(entry).href)).default;
  }
  return (await import("@anthropic-ai/sdk")).default;
}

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
    throw new Error(`HTTP ${res.status} ${url}: ${text}`);
  }
  return { json, headers: res.headers };
}

function textFromEvent(ev) {
  if (!ev || !Array.isArray(ev.content)) return "";
  return ev.content.map((b) => (b && b.type === "text" ? String(b.text ?? "") : "")).join("");
}

async function runTurn(client, sessionId, events, timeoutMs = 60_000) {
  const stream = await client.beta.sessions.events.stream(sessionId);
  const seen = [];
  const timer = setTimeout(() => stream.controller.abort(), timeoutMs);
  try {
    await client.beta.sessions.events.send(sessionId, { events });
    let sawRunning = false;
    for await (const raw of stream) {
      seen.push(raw);
      if (raw.type === "session.status_running") sawRunning = true;
      if (raw.type === "session.status_idle" && sawRunning) break;
    }
  } finally {
    clearTimeout(timer);
    stream.controller.abort();
  }
  assert.ok(
    seen.some((e) => e.type === "session.status_idle"),
    `turn timed out without session.status_idle (saw: ${seen.map((e) => e.type).join(", ")})`,
  );
  return seen;
}

async function main() {
  const baseUrl = (process.env.OAC_BASE_URL ?? "http://127.0.0.1:18090").replace(/\/$/, "");
  const llmUrl = process.env.SCRIPTED_LLM_URL;
  const ctlBin = process.env.OAC_CTL_BIN;
  const pidFile = process.env.OAC_PID_FILE;
  assert.ok(llmUrl, "SCRIPTED_LLM_URL is required");
  assert.ok(ctlBin, "OAC_CTL_BIN is required");
  assert.ok(pidFile, "OAC_PID_FILE is required");

  const nonce = randomBytes(4).toString("hex");
  const marker = `PERSIST_OK_${nonce}`;

  // Phase A: Before server restart.
  const signup = await httpJson(`${baseUrl}/v1/console/signup`, {
    method: "POST",
    body: { email: `g5-restart-${nonce}@example.test`, password: `pw-${nonce}-1234` },
  });
  const setCookie = signup.headers.get("set-cookie") ?? "";
  const cookiePair = setCookie.split(";")[0];
  assert.ok(cookiePair.startsWith("oac_session="), `expected oac_session cookie, got ${setCookie}`);

  const keyResp = await httpJson(`${baseUrl}/v1/console/api_keys`, {
    method: "POST",
    headers: { cookie: cookiePair },
    body: { name: `g5-restart-${nonce}` },
  });
  const apiKey = keyResp.json.api_key;
  assert.ok(apiKey?.startsWith("oac_"), "expected oac_ API key");

  await httpJson(`${baseUrl}/v1/model_configs`, {
    method: "POST",
    headers: { "x-api-key": apiKey },
    body: {
      model_alias: "default",
      provider_type: "anthropic-messages",
      upstream_model: "scripted-sonnet",
      base_url: llmUrl,
      api_key: "sk-scripted-restart",
      thinking_level: "low",
    },
  });

  const Anthropic = await loadAnthropic();
  const client = new Anthropic({
    apiKey,
    baseURL: `${baseUrl}/cma`,
    maxRetries: 2,
    timeout: 60_000,
  });

  const env = await client.beta.environments.create({
    name: `g5-restart-env-${nonce}`,
    config: { type: "cloud", networking: { type: "unrestricted" } },
  });
  const agent = await client.beta.agents.create({
    name: `g5-restart-agent-${nonce}`,
    model: "default",
    system: "Execute shell commands accurately.",
    tools: [{ type: "agent_toolset_20260401", default_config: { enabled: true, permission_policy: { type: "always_allow" } } }],
  });
  const session = await client.beta.sessions.create({
    agent: { id: agent.id, version: agent.version },
    environment_id: env.id,
    title: "G5 Restart Recovery",
  });

  const t1Start = performance.now();
  const ev1 = await runTurn(client, session.id, [
    {
      type: "user.message",
      content: [{
        type: "text",
        text: `[g4:bash:echo "${marker}" > /workspace/restart_marker.txt && cat /workspace/restart_marker.txt]`,
      }],
    },
  ]);
  const t1Ms = Math.round(performance.now() - t1Start);
  const t1ToolOk = ev1.some((e) => e.type === "agent.tool_result" && !e.is_error && textFromEvent(e).includes(marker));
  const t1MsgOk = ev1.some((e) => e.type === "agent.message" && textFromEvent(e).includes(marker));
  assert.ok(t1ToolOk && t1MsgOk, `Turn 1 expected tool_result+agent.message with ${marker}`);

  // Phase B: Restart oac-server via oac-ctl and ensure PID changed + /healthz healthy.
  const oldPid = fs.readFileSync(pidFile, "utf8").trim();
  assert.ok(oldPid, "expected old PID before restart");

  const tRestartStart = performance.now();
  console.error("[g5-restart] restarting oac-server...");
  const resCtl = await execFileAsync(ctlBin, ["restart"]);
  if (resCtl.stdout) process.stdout.write(resCtl.stdout);
  if (resCtl.stderr) process.stderr.write(resCtl.stderr);
  const restartMs = Math.round(performance.now() - tRestartStart);

  const newPid = fs.readFileSync(pidFile, "utf8").trim();
  console.error(`[g5-restart] restarted old=${oldPid} new=${newPid}, checking healthz...`);
  assert.ok(newPid && newPid !== oldPid, `expected new PID after restart (old=${oldPid}, new=${newPid})`);
  const health = await httpJson(`${baseUrl}/healthz`);
  assert.equal(health.json.status, "ok");

  // Phase C: Verify persisted session cookie, encrypted model_config key, history, and workspace survival.
  const meAfter = await httpJson(`${baseUrl}/v1/console/me`, {
    headers: { cookie: cookiePair },
  });
  assert.equal(meAfter.json.user.email, `g5-restart-${nonce}@example.test`);

  const modelsAfter = await httpJson(`${baseUrl}/v1/model_configs`, {
    headers: { "x-api-key": apiKey },
  });
  assert.ok(modelsAfter.json.data.some((m) => m.model_alias === "default" && m.has_api_key));

  const listed = await client.beta.sessions.events.list(session.id);
  assert.ok(listed.data.length >= 3, `expected Turn 1 history after restart, got ${listed.data.length}`);

  const t2Start = performance.now();
  const ev2 = await runTurn(client, session.id, [
    {
      type: "user.message",
      content: [{ type: "text", text: "[g4:bash:cat /workspace/restart_marker.txt]" }],
    },
  ]);
  const t2Ms = Math.round(performance.now() - t2Start);
  const t2Out = ev2.map(textFromEvent).join("\n");
  assert.ok(t2Out.includes(marker), `Turn 2 after restart expected ${marker}, got: ${t2Out}`);
  assert.ok(t2Ms < 15_000, `expected fast post-restart Turn 2 (<15s), took ${t2Ms}ms`);

  const summary = {
    ok: true,
    session_id: session.id,
    old_pid: oldPid,
    new_pid: newPid,
    turn1_cold_ms: t1Ms,
    restart_ms: restartMs,
    turn2_recovered_ms: t2Ms,
    marker,
  };
  if (process.env.G5_RESTART_REPORT_JSON) {
    fs.writeFileSync(process.env.G5_RESTART_REPORT_JSON, JSON.stringify(summary, null, 2));
  }
  console.log(JSON.stringify(summary, null, 2));
}

main().catch((err) => {
  console.error("[g5-restart] FAILED:", err, err?.stack, err?.cause);
  process.exit(1);
});
