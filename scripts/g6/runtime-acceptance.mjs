import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import http from "node:http";
import path from "node:path";
import { pathToFileURL } from "node:url";

async function loadSDK() {
  const sdkPath = process.env.ANTHROPIC_SDK_PATH;
  if (sdkPath) {
    const entry = sdkPath.endsWith(".mjs") || sdkPath.endsWith(".js")
      ? sdkPath
      : path.join(sdkPath, "index.mjs");
    return await import(pathToFileURL(entry).href);
  }
  return await import("@anthropic-ai/sdk");
}

async function loadPlaywright() {
  const modPath = process.env.PLAYWRIGHT_MODULE || "/pw-node/node_modules/playwright";
  const resolved = modPath.endsWith(".mjs") || modPath.endsWith(".js")
    ? modPath
    : path.join(modPath, "index.mjs");
  return await import(pathToFileURL(resolved).href);
}

async function loadWebFetchHelpers() {
  const wfPath = "/work/harnesses/minimax-code/web-fetch.mjs";
  return await import(pathToFileURL(wfPath).href);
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

function blocksOf(content) {
  if (typeof content === "string") return [{ type: "text", text: content }];
  return Array.isArray(content) ? content : [];
}

function textOf(content) {
  return blocksOf(content).map((b) => (b?.type === "text" ? String(b.text ?? "") : "")).join("");
}

function startMockMCPServer(nonce, expectedBearer, port = 0) {
  const authHeadersSeen = [];
  const calledTools = [];
  const sessionId = `mcp-rt-${nonce}`;

  const server = http.createServer(async (req, res) => {
    const auth = req.headers.authorization || "";
    authHeadersSeen.push(auth);
    if (auth !== `Bearer ${expectedBearer}`) {
      res.writeHead(401, { "content-type": "application/json" });
      res.end(JSON.stringify({ error: "unauthorized" }));
      return;
    }
    if (req.method === "DELETE") {
      res.writeHead(204);
      res.end();
      return;
    }
    if (req.method !== "POST") {
      res.writeHead(405);
      res.end();
      return;
    }
    const chunks = [];
    for await (const ch of req) chunks.push(ch);
    const msg = JSON.parse(Buffer.concat(chunks).toString("utf8"));

    if (msg.id === undefined || msg.id === null) {
      res.writeHead(202, { "mcp-session-id": sessionId });
      res.end();
      return;
    }

    let result;
    switch (msg.method) {
      case "initialize":
        result = {
          protocolVersion: "2024-11-05",
          capabilities: { tools: {} },
          serverInfo: { name: "g63-mock-mcp", version: "1.0.0" },
        };
        break;
      case "tools/list":
        result = {
          tools: [
            {
              name: "lookup_ticket",
              description: "Look up ticket status by ID",
              inputSchema: {
                type: "object",
                properties: { ticket_id: { type: "string" } },
                required: ["ticket_id"],
              },
              annotations: { readOnlyHint: true },
            },
          ],
        };
        break;
      case "tools/call":
        calledTools.push(msg.params);
        result = {
          content: [{ type: "text", text: `TICKET_VERIFIED_${nonce}:${msg.params?.arguments?.ticket_id ?? ""}` }],
        };
        break;
      default:
        res.writeHead(200, { "content-type": "application/json", "mcp-session-id": sessionId });
        res.end(JSON.stringify({ jsonrpc: "2.0", id: msg.id, error: { code: -32601, message: `unknown method ${msg.method}` } }));
        return;
    }
    res.writeHead(200, { "content-type": "application/json", "mcp-session-id": sessionId });
    res.end(JSON.stringify({ jsonrpc: "2.0", id: msg.id, result }));
  });

  return new Promise((resolve) => {
    server.listen(port, "127.0.0.1", () => resolve({ server, authHeadersSeen, calledTools, url: `http://127.0.0.1:${server.address().port}/mcp` }));
  });
}

function startWebFetchTarget(nonce, port = 0) {
  const hits = [];
  const server = http.createServer((req, res) => {
    hits.push({ method: req.method, url: req.url });
    res.writeHead(200, { "content-type": "text/plain; charset=utf-8" });
    res.end(`WEB_FETCH_BODY_${nonce}`);
  });
  return new Promise((resolve) => {
    server.listen(port, "127.0.0.1", () => resolve({ server, hits, url: `http://127.0.0.1:${server.address().port}/doc` }));
  });
}

function startRuntimeScriptedLLM(nonce, skillSlug, fetchUrl, port = 0) {
  const capturedSystems = [];
  const capturedToolNames = [];
  let callIdx = 0;

  const server = http.createServer(async (req, res) => {
    if (req.method === "GET") {
      res.writeHead(200, { "content-type": "application/json" });
      res.end(JSON.stringify({ ok: true }));
      return;
    }
    const chunks = [];
    for await (const ch of req) chunks.push(ch);
    const body = JSON.parse(Buffer.concat(chunks).toString("utf8"));
    callIdx += 1;

    const sysText = Array.isArray(body.system)
      ? body.system.map((s) => s?.text ?? JSON.stringify(s)).join("\n")
      : String(body.system ?? "");
    capturedSystems.push(sysText);
    const toolNames = (body.tools ?? []).map((t) => t.name);
    capturedToolNames.push(toolNames);

    const msgs = Array.isArray(body.messages) ? body.messages : [];
    let stepIdx = -1;
    let stepText = "";
    for (let i = msgs.length - 1; i >= 0; i -= 1) {
      if (msgs[i].role === "user") {
        const t = textOf(msgs[i].content);
        if (/STEP_(MCP|SANDBOX|WEBFETCH)/.test(t)) {
          stepIdx = i;
          stepText = t;
          break;
        }
      }
    }
    const lastToolRes = stepIdx >= 0
      ? msgs.slice(stepIdx).flatMap((m) => blocksOf(m.content)).filter((b) => b?.type === "tool_result").at(-1)
      : undefined;

    let block;
    if (lastToolRes) {
      block = {
        type: "text",
        text: `TURN_RESULT:${textOf(lastToolRes.content)}`,
      };
    } else if (stepText.includes("STEP_MCP")) {
      const mcpTool = toolNames.find((n) => n.endsWith("lookup_ticket")) ?? "lookup_ticket";
      block = {
        type: "tool_use",
        id: `toolu_g63_${callIdx}`,
        name: mcpTool,
        input: { ticket_id: `TKT-${nonce}` },
      };
    } else if (stepText.includes("STEP_SANDBOX")) {
      const bashTool = toolNames.find((n) => String(n).toLowerCase() === "bash") ?? "bash";
      const cmd = [
        `printf 'SEC_LEN=%s\\n' "\${#G63_SECRET_KEY}"`,
        `printf 'SEC_VAL=%s\\n' "\${G63_SECRET_KEY:-}"`,
        `/mnt/session/skills/${skillSlug}/scripts/verify.sh`,
        `printf 'MODES=%s,%s,%s\\n' "$(stat -c '%a' /mnt/session/skills/${skillSlug})" "$(stat -c '%a' /mnt/session/skills/${skillSlug}/SKILL.md)" "$(stat -c '%a' /mnt/session/skills/${skillSlug}/scripts/verify.sh)"`,
        `(su -s /bin/sh nobody -c "touch /mnt/session/skills/${skillSlug}/ro_fail.txt" 2>/dev/null || echo SKILL_RO_OK)`,
      ].join(" && ");
      block = {
        type: "tool_use",
        id: `toolu_g63_${callIdx}`,
        name: bashTool,
        input: { command: cmd, description: "inspect injected secret placeholder and run companion skill script" },
      };
    } else if (stepText.includes("STEP_WEBFETCH")) {
      const wfTool = toolNames.find((n) => n === "web_fetch") ?? "web_fetch";
      block = {
        type: "tool_use",
        id: `toolu_g63_${callIdx}`,
        name: wfTool,
        input: { url: fetchUrl },
      };
    } else {
      block = { type: "text", text: `UNKNOWN_STEP msgs=${JSON.stringify(msgs)} tools=${JSON.stringify(toolNames)}` };
    }

    const msgId = `msg_g63_${callIdx}`;
    const chunksOut = [
      `event: message_start\ndata: ${JSON.stringify({
        type: "message_start",
        message: { id: msgId, type: "message", role: "assistant", model: body.model ?? "scripted", content: [], stop_reason: null, stop_sequence: null, usage: { input_tokens: 10, output_tokens: 0 } },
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
        delta: { stop_reason: block.type === "tool_use" ? "tool_use" : "end_turn", stop_sequence: null },
        usage: { output_tokens: 16 },
      })}\n\n`,
      `event: message_stop\ndata: ${JSON.stringify({ type: "message_stop" })}\n\n`,
    ];
    res.writeHead(200, { "content-type": "text/event-stream", "cache-control": "no-cache" });
    res.end(chunksOut.join(""));
  });

  return new Promise((resolve) => {
    server.listen(port, "127.0.0.1", () => resolve({ server, capturedSystems, capturedToolNames, port: server.address().port }));
  });
}

async function runTurn(client, sessionId, text, timeoutMs = 60_000) {
  const stream = await client.beta.sessions.events.stream(sessionId);
  const seen = [];
  const timer = setTimeout(() => stream.controller.abort(), timeoutMs);
  try {
    await client.beta.sessions.events.send(sessionId, {
      events: [{ type: "user.message", content: [{ type: "text", text }] }],
    });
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
  assert.ok(seen.some((e) => e.type === "session.status_idle"), `missing session.status_idle: ${seen.map((e) => e.type).join(",")}`);
  return seen;
}

async function runSSRFChecks() {
  const prevWF = process.env.OAC_ALLOW_LOOPBACK_WEB_FETCH;
  const prevMCP = process.env.OAC_ALLOW_LOOPBACK_MCP;
  delete process.env.OAC_ALLOW_LOOPBACK_WEB_FETCH;
  delete process.env.OAC_ALLOW_LOOPBACK_MCP;
  try {
    const { isBlockedIP, assertFetchUrlAllowed, safeMcpFetch } = await loadWebFetchHelpers();
    for (const blockedIP of [
      "127.0.0.1",
      "10.0.0.1",
      "169.254.169.254",
      "172.16.0.1",
      "192.168.1.10",
      "::1",
      "::",
      "0:0:0:0:0:0:0:1",
      "::ffff:127.0.0.1",
      "::ffff:7f00:1",
      "0:0:0:0:0:ffff:7f00:1",
      "::ffff:169.254.169.254",
      "fe80::1",
      "fc00::1",
      "fd12:3456::1",
      "198.18.0.1",
      "64:ff9b::7f00:1",
      "64:ff9b:1::1",
      "2002:7f00:1::1",
      "2001:0000::1",
      "fec0::1",
      "ff02::1",
    ]) {
      assert.equal(isBlockedIP(blockedIP), true, `expected IP ${blockedIP} to be blocked`);
    }
    assert.equal(isBlockedIP("93.184.216.34"), false);
    assert.equal(isBlockedIP("2606:4700:4700::1111"), false);

    for (const badUrl of [
      "http://127.0.0.1:18097/doc",
      "http://localhost:18097/doc",
      "http://[::1]:18097/doc",
      "http://[::ffff:7f00:1]/",
      "http://169.254.169.254/latest/meta-data/",
      "file:///etc/passwd",
    ]) {
      await assert.rejects(() => assertFetchUrlAllowed(badUrl), /blocked/i, `expected ${badUrl} to be blocked`);
    }
    await assert.rejects(() => safeMcpFetch("http://127.0.0.1:18096/mcp", { method: "POST" }), /blocked/i);
    console.log("G6.3 SSRF Unit Checks PASSED");
  } finally {
    if (prevWF !== undefined) process.env.OAC_ALLOW_LOOPBACK_WEB_FETCH = prevWF;
    if (prevMCP !== undefined) process.env.OAC_ALLOW_LOOPBACK_MCP = prevMCP;
  }
}

async function runConsoleUICheck(baseUrl, nonce) {
  const { chromium } = await loadPlaywright();
  const executablePath = process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH || undefined;
  const browser = await chromium.launch({
    ...(executablePath ? { executablePath } : {}),
    headless: true,
    args: ["--no-sandbox", "--disable-dev-shm-usage"],
  });
  const pageErrors = [];
  const consoleErrors = [];
  const httpErrors = [];

  try {
    const context = await browser.newContext({ viewport: { width: 1366, height: 900 } });
    const page = await context.newPage();
    page.on("pageerror", (err) => pageErrors.push(err.message));
    page.on("requestfailed", (req) => {
      const txt = req.failure()?.errorText || "";
      if (!txt.includes("ERR_ABORTED")) httpErrors.push(`requestfailed ${req.url()} (${txt})`);
    });
    page.on("console", (msg) => {
      if (msg.type() === "error") consoleErrors.push(msg.text());
    });
    page.on("response", (res) => {
      if (res.status() >= 400) httpErrors.push(`${res.status()} ${res.url()}`);
    });

    await page.goto(`${baseUrl}/`, { waitUntil: "networkidle" });
    await page.waitForURL(/\/ma\/login$/);
    await page.getByTestId("tab-signup").click();
    await page.getByTestId("auth-email").fill(`g6-rt-ui-${nonce}@example.test`);
    await page.getByTestId("auth-password").fill(`pw-${nonce}-1234`);
    await page.getByTestId("auth-submit").click();
    await page.waitForURL(/\/ma\/sessions$/);

    await page.getByTestId("nav-agents").click();
    await page.getByTestId("btn-new-agent").click();
    const agName = `rt-ui-agent-${nonce}`;
    await page.getByTestId("agent-name").fill(agName);
    await page.getByTestId("agent-web-fetch").check();
    await page.getByTestId("agent-add-mcp").click();
    await page.getByTestId("agent-mcp-name-0").fill("ui-mcp");
    await page.getByTestId("agent-mcp-url-0").fill("https://mcp.example.com/mcp");
    await page.getByTestId("agent-mcp-policy-0").selectOption("always_allow");
    await page.getByTestId("agent-submit").click();

    const row = page.getByTestId(`agent-row-${agName}`);
    await row.waitFor({ state: "visible" });
    await row.getByText("1 MCP").waitFor({ state: "visible" });

    // Reopen Edit, confirm hydrated values, submit Edit (v2) and verify preserved
    await page.getByTestId(`btn-edit-agent-${agName}`).click();
    assert.equal(await page.getByTestId("agent-web-fetch").isChecked(), true);
    assert.equal(await page.getByTestId("agent-mcp-name-0").inputValue(), "ui-mcp");
    assert.equal(await page.getByTestId("agent-mcp-url-0").inputValue(), "https://mcp.example.com/mcp");
    assert.equal(await page.getByTestId("agent-mcp-policy-0").inputValue(), "always_allow");
    await page.getByTestId("agent-submit").click();
    await page.getByTestId(`agent-version-${agName}`).filter({ hasText: "v2" }).waitFor({ state: "visible" });
    await row.getByText("1 MCP").waitFor({ state: "visible" });

    // Configure limited environment with allow_mcp_servers toggle
    await page.getByTestId("nav-environments").click();
    await page.getByTestId("btn-new-env").click();
    const uiEnv = `rt-ui-env-${nonce}`;
    await page.getByTestId("env-name").fill(uiEnv);
    await page.getByTestId("env-net-type").selectOption("limited");
    assert.equal(await page.getByTestId("env-allow-mcp").isChecked(), false);
    await page.getByTestId("env-allow-mcp").check();
    await page.getByTestId("env-allowed-hosts").fill("api.example.com");
    await page.getByTestId("env-submit").click();
    await page.getByTestId("environments-table").getByText(uiEnv).waitFor({ state: "visible" });

    assert.equal(pageErrors.length, 0, `pageErrors: ${pageErrors.join("; ")}`);
    assert.equal(consoleErrors.length, 0, `consoleErrors: ${consoleErrors.join("; ")}`);
    assert.equal(httpErrors.length, 0, `httpErrors: ${httpErrors.join("; ")}`);
    console.log("G6.3 Playwright Console Agents MCP/WebTools UI PASSED");
  } finally {
    await browser.close();
  }
}

async function main() {
  await runSSRFChecks();

  const baseUrl = (process.env.OAC_BASE_URL ?? "http://127.0.0.1:18090").replace(/\/$/, "");
  const nonce = randomBytes(4).toString("hex");
  const mcpSecret = `mcp-bearer-secret-${nonce}`;
  const envSecret = `super-secret-value-${nonce}`;
  const skillSlug = `companion-skill-${nonce}`;

  const mcpSrv = await startMockMCPServer(nonce, mcpSecret, 0);
  const fetchSrv = await startWebFetchTarget(nonce, 0);
  const llm = await startRuntimeScriptedLLM(nonce, skillSlug, fetchSrv.url, 0);
  const { default: Anthropic, toFile } = await loadSDK();

  try {
    const signup = await httpJson(`${baseUrl}/v1/console/signup`, {
      method: "POST",
      body: { email: `g6rt-sdk-${nonce}@example.test`, password: `pw-${nonce}-1234`, name: `g6rt-org-${nonce}` },
    });
    const sessionCookie = signup.headers.get("set-cookie")?.split(";")[0] ?? "";
    assert.ok(sessionCookie.includes("oac_session="));

    const keyCreated = await httpJson(`${baseUrl}/v1/console/api_keys`, {
      method: "POST",
      headers: { cookie: sessionCookie },
      body: { name: `g6rt-sdk-${nonce}` },
    });
    const apiKey = keyCreated.json.api_key;
    assert.ok(apiKey?.startsWith("oac_"));

    const modelAlias = `g6rt-model-${nonce}`;
    await httpJson(`${baseUrl}/v1/model_configs`, {
      method: "POST",
      headers: { "x-api-key": apiKey },
      body: {
        model_alias: modelAlias,
        provider_type: "anthropic-messages",
        upstream_model: "scripted-sonnet",
        base_url: `http://127.0.0.1:${llm.port}`,
        api_key: "sk-scripted",
        thinking_level: "medium",
      },
    });

    const client = new Anthropic({ baseURL: baseUrl, apiKey });

    // Multi-file Custom Skill (SKILL.md + executable scripts/verify.sh)
    const skillMd = `---\nname: ${skillSlug}\ndescription: Runtime companion skill test\n---\nRun scripts/verify.sh when needed.`;
    const verifySh = `#!/bin/sh\necho COMPANION_SKILL_OK_${nonce}\n`;
    const createdSkill = await client.beta.skills.create({
      display_name: `Companion Skill ${nonce}`,
      files: [
        await toFile(Buffer.from(skillMd, "utf8"), `${skillSlug}/SKILL.md`, { type: "text/markdown" }),
        await toFile(Buffer.from(verifySh, "utf8"), `${skillSlug}/scripts/verify.sh`, { type: "text/x-sh" }),
      ],
    });
    assert.equal(createdSkill.type, "skill");

    // Vault with static_bearer MCP credential + environment_variable secret
    const vault = await client.beta.vaults.create({ display_name: `G63 Runtime Vault ${nonce}` });
    await client.beta.vaults.credentials.create(vault.id, {
      display_name: "MockMCPBearer",
      auth: {
        type: "static_bearer",
        token: mcpSecret,
        mcp_server_url: mcpSrv.url,
      },
    });
    await client.beta.vaults.credentials.create(vault.id, {
      display_name: "EnvKey",
      auth: {
        type: "environment_variable",
        secret_name: "G63_SECRET_KEY",
        secret_value: envSecret,
        networking: { type: "unrestricted" },
      },
    });

    // Agent with mcp_servers + mcp_toolset + web_fetch enabled + multi-file skill
    const agent = await client.beta.agents.create({
      name: `g6rt-agent-${nonce}`,
      model: modelAlias,
      system: "Runtime acceptance agent.",
      mcp_servers: [
        { type: "url", name: "tickets", url: mcpSrv.url },
      ],
      tools: [
        {
          type: "agent_toolset_20260401",
          default_config: { enabled: true, permission_policy: { type: "always_allow" } },
          configs: [{ name: "web_fetch", enabled: true }],
        },
        {
          type: "mcp_toolset",
          mcp_server_name: "tickets",
          default_config: { enabled: true, permission_policy: { type: "always_allow" } },
        },
      ],
      skills: [{ type: "custom", skill_id: createdSkill.id }],
    });

    const env = await client.beta.environments.create({
      name: `g6rt-env-${nonce}`,
      config: { type: "cloud", networking: { type: "unrestricted", allow_mcp_servers: true } },
    });

    const noMcpEnv = await client.beta.environments.create({
      name: `g6rt-nomcp-env-${nonce}`,
      config: { type: "cloud", networking: { type: "limited", allowed_hosts: ["api.example.com"], allow_mcp_servers: false } },
    });
    await assert.rejects(
      () => client.beta.sessions.create({ agent: agent.id, environment_id: noMcpEnv.id }),
      (err) => err?.status === 400,
      "expected 400 when creating MCP session against allow_mcp_servers=false environment",
    );

    const session = await client.beta.sessions.create({
      agent: agent.id,
      environment_id: env.id,
      vault_ids: [vault.id],
      title: `G6.3 KVM Runtime ${nonce}`,
    });

    // Turn 1: Remote MCP tool call authenticated via Vault static_bearer
    const mcpEvents = await runTurn(client, session.id, "STEP_MCP: look up ticket");
    const mcpReply = mcpEvents.filter((e) => e.type === "agent.message").map((e) => textOf(e.content)).join("\n");
    assert.ok(mcpReply.includes(`TICKET_VERIFIED_${nonce}:TKT-${nonce}`), `missing MCP tool output in reply: ${mcpReply}`);
    assert.ok(mcpSrv.authHeadersSeen.includes(`Bearer ${mcpSecret}`), "MCP server did not receive exact Vault Bearer token");
    assert.equal(mcpSrv.calledTools.length, 1);

    // Turn 2: Sandbox bash checks Vault env secret isolation + Companion Skill /mnt/session/skills/<slug>
    const sbxEvents = await runTurn(client, session.id, "STEP_SANDBOX: inspect env & run companion skill");
    const sbxReply = sbxEvents.filter((e) => e.type === "agent.message").map((e) => textOf(e.content)).join("\n");
    assert.ok(sbxReply.includes(`COMPANION_SKILL_OK_${nonce}`), `missing companion skill output: ${sbxReply}`);
    assert.ok(sbxReply.includes("MODES=555,444,555"), `unexpected skill mount file modes: ${sbxReply}`);
    assert.ok(sbxReply.includes("SKILL_RO_OK"), `companion skill mount was not read-only: ${sbxReply}`);
    const lenMatch = sbxReply.match(/SEC_LEN=(\d+)/);
    assert.ok(lenMatch && Number(lenMatch[1]) > 0, `expected non-empty placeholder for G63_SECRET_KEY, got: ${sbxReply}`);
    assert.ok(sbxReply.includes("SEC_VAL=[REDACTED_SECRET:G63_SECRET_KEY]"), `expected worker RPC scrubbing of G63_SECRET_KEY placeholder, got: ${sbxReply}`);
    assert.ok(!sbxReply.includes(envSecret), "plaintext env secret leaked into sandbox output!");

    assert.ok(
      llm.capturedSystems.some((s) => s.includes("<mounted_skills>") && s.includes(`/mnt/session/skills/${skillSlug}`) && s.includes("scripts/verify.sh")),
      "expected <mounted_skills> prompt injection with companion scripts/verify.sh",
    );

    // Turn 3: Runner-side web_fetch
    const wfEvents = await runTurn(client, session.id, "STEP_WEBFETCH: fetch local doc");
    const wfReply = wfEvents.filter((e) => e.type === "agent.message").map((e) => textOf(e.content)).join("\n");
    assert.ok(wfReply.includes(`WEB_FETCH_BODY_${nonce}`), `missing web_fetch output: ${wfReply}`);
    assert.ok(fetchSrv.hits.length >= 1, "expected web_fetch HTTP target to be hit");

    // Leak verification across events & agent API
    const allEvents = await httpJson(`${baseUrl}/v1/sessions/${session.id}/events?limit=200`, { headers: { "x-api-key": apiKey } });
    const eventsBlob = JSON.stringify(allEvents.json);
    assert.ok(!eventsBlob.includes(mcpSecret), "plaintext MCP bearer token leaked into events!");
    assert.ok(!eventsBlob.includes(envSecret), "plaintext env secret leaked into events!");
    const agentBlob = JSON.stringify(await httpJson(`${baseUrl}/v1/agents/${agent.id}`, { headers: { "x-api-key": apiKey } }));
    assert.ok(!agentBlob.includes(mcpSecret) && !agentBlob.includes(envSecret), "secret leaked into agent record!");

    await runConsoleUICheck(baseUrl, nonce);
    console.log("G6.3 Runtime KVM + SDK + UI Acceptance PASSED");
  } finally {
    await new Promise((r) => llm.server.close(r));
    await new Promise((r) => mcpSrv.server.close(r));
    await new Promise((r) => fetchSrv.server.close(r));
  }
}

main().catch((err) => {
  console.error("G6.3 Runtime Acceptance FAILED:", err);
  process.exit(1);
});
