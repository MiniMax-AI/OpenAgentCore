import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import fs from "node:fs";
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

function startMemoryScriptedLLM(nonce, rwMount, roMount, port = 18098) {
  const capturedSystems = [];
  const toolResults = [];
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

    const msgs = Array.isArray(body.messages) ? body.messages : [];
    const lastMsg = msgs.at(-1);
    const lastBlocks = blocksOf(lastMsg?.content);
    const lastToolRes = [...lastBlocks].reverse().find((b) => b?.type === "tool_result");
    let block;
    if (lastToolRes) {
      toolResults.push({ id: lastToolRes.tool_use_id, text: textOf(lastToolRes.content) });
      block = {
        type: "text",
        text: `MEMORY_KVM_OK: ${toolResults.map((r) => r.text.trim()).join(" || ")}`,
      };
    } else {
      const bashTool = (body.tools ?? []).find((t) => String(t.name).toLowerCase() === "bash")?.name ?? "bash";
      const cmd = [
        `cat ${rwMount}/seed.md`,
        `cat ${roMount}/policy.txt`,
        `(printf "mutated\\n" > ${roMount}/hack.txt 2>/dev/null || echo RO_UNMODIFIED)`,
        `printf "learned-%s\\n" "${nonce}" > ${rwMount}/learned.md`,
        `echo KVM_MEMORY_WRITE_DONE`,
      ].join(" && ");
      block = {
        type: "tool_use",
        id: `toolu_g6m_${callIdx}`,
        name: bashTool,
        input: { command: cmd, description: "read memory mounts and persist learned note inside KVM" },
      };
    }

    const msgId = `msg_g6m_${callIdx}`;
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
    server.listen(port, "127.0.0.1", () => resolve({ server, capturedSystems, toolResults }));
  });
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
  assert.ok(seen.some((e) => e.type === "session.status_idle"), `missing session.status_idle: ${seen.map((e) => e.type).join(",")}`);
  return seen;
}

async function runConsoleE2E(baseUrl, nonce) {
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
    await page.getByTestId("auth-email").fill(`g6-mem-ui-${nonce}@example.test`);
    await page.getByTestId("auth-password").fill(`pw-${nonce}-1234`);
    await page.getByTestId("auth-submit").click();
    await page.waitForURL(/\/ma\/sessions$/);

    // Seed an agent & environment for session attachment test
    await page.getByTestId("nav-environments").click();
    await page.getByTestId("btn-new-env").click();
    await page.getByTestId("env-name").fill(`mem-ui-env-${nonce}`);
    await page.getByTestId("env-submit").click();
    await page.getByTestId("environments-table").getByText(`mem-ui-env-${nonce}`).waitFor({ state: "visible" });

    await page.getByTestId("nav-agents").click();
    await page.getByTestId("btn-new-agent").click();
    await page.getByTestId("agent-name").fill(`mem-ui-agent-${nonce}`);
    await page.getByTestId("agent-submit").click();
    await page.getByTestId("agents-table").getByText(`mem-ui-agent-${nonce}`).waitFor({ state: "visible" });

    // Memory Stores UI flow
    await page.getByTestId("nav-memory").click();
    await page.waitForURL(/\/ma\/memory$/);

    await page.getByTestId("btn-create-memory-store").click();
    await page.getByTestId("memory-store-name-input").fill(`UI Memory ${nonce}`);
    await page.getByTestId("memory-store-desc-input").fill("UI E2E Store");
    await page.getByTestId("btn-save-memory-store").click();

    await page.getByText(`UI Memory ${nonce}`).first().waitFor({ state: "visible" });
    await page.getByTestId("memory-store-detail").waitFor({ state: "visible" });

    await page.getByTestId("btn-create-memory").click();
    await page.getByTestId("memory-path-input").fill("/facts/ui.md");
    await page.getByTestId("memory-content-input").fill("ui memory v1");
    await page.getByTestId("btn-save-memory").click();
    await page.getByText("/facts/ui.md").waitFor({ state: "visible" });

    // Edit memory
    await page.locator('[data-testid^="edit-memory-mem_"]').first().click();
    await page.getByTestId("memory-content-input").fill("ui memory v2");
    await page.getByTestId("btn-save-memory").click();
    await page.getByText("ui memory v2").waitFor({ state: "visible" });

    // Version history & redact
    await page.getByTestId("tab-memory-versions").click();
    await page.locator('[data-testid^="redact-version-memver_"]').first().click();
    await page.getByText("[redacted]").first().waitFor({ state: "visible" });

    // Attach memory store to a new session from SessionsPage modal
    await page.getByTestId("nav-sessions").click();
    await page.waitForURL(/\/ma\/sessions$/);
    await page.getByTestId("btn-new-session").click();
    await page.getByTestId("session-title").fill(`UI Mem Session ${nonce}`);
    await page.locator('[data-testid^="session-memory-store-memstore_"]').first().check();
    await page.locator('[data-testid^="session-memory-instr-memstore_"]').first().fill("UI attached instruction");
    await page.getByTestId("session-submit").click();
    await page.waitForURL(/\/ma\/sessions\/sess_/);
    await page.getByTestId("session-attachments").getByText("memory (read_write):").waitFor({ state: "visible" });

    assert.equal(pageErrors.length, 0, `pageErrors: ${pageErrors.join("; ")}`);
    assert.equal(consoleErrors.length, 0, `consoleErrors: ${consoleErrors.join("; ")}`);
    assert.equal(httpErrors.length, 0, `httpErrors: ${httpErrors.join("; ")}`);
    console.log("G6.2 Playwright Console Memory E2E PASSED");
  } finally {
    await browser.close();
  }
}

async function main() {
  const baseUrl = (process.env.OAC_BASE_URL ?? "http://127.0.0.1:18090").replace(/\/$/, "");
  const nonce = randomBytes(4).toString("hex");
  const rwName = `Live Sync Notes ${nonce}`;
  const rwSlug = `live-sync-notes-${nonce}`;
  const roName = `Readonly Ref ${nonce}`;
  const roSlug = `readonly-ref-${nonce}`;
  const rwMount = `/mnt/memory/${rwSlug}`;
  const roMount = `/mnt/memory/${roSlug}`;

  const llm = await startMemoryScriptedLLM(nonce, rwMount, roMount, 18098);
  const { default: Anthropic } = await loadSDK();

  try {
    const signup = await httpJson(`${baseUrl}/v1/console/signup`, {
      method: "POST",
      body: { email: `g6m-sdk-${nonce}@example.test`, password: `pw-${nonce}-1234`, name: `g6m-org-${nonce}` },
    });
    const sessionCookie = signup.headers.get("set-cookie")?.split(";")[0] ?? "";
    assert.ok(sessionCookie.includes("oac_session="));

    const keyCreated = await httpJson(`${baseUrl}/v1/console/api_keys`, {
      method: "POST",
      headers: { cookie: sessionCookie },
      body: { name: `g6m-sdk-${nonce}` },
    });
    const apiKey = keyCreated.json.api_key;
    assert.ok(apiKey?.startsWith("oac_"));

    const modelAlias = `g6m-model-${nonce}`;
    await httpJson(`${baseUrl}/v1/model_configs`, {
      method: "POST",
      headers: { "x-api-key": apiKey },
      body: {
        model_alias: modelAlias,
        provider_type: "anthropic-messages",
        upstream_model: "scripted-sonnet",
        base_url: "http://127.0.0.1:18098",
        api_key: "sk-scripted",
        thinking_level: "medium",
      },
    });

    const client = new Anthropic({ baseURL: baseUrl, apiKey });

    // 1. Official SDK memoryStores CRUD, conflict, precondition, depth=1 rollup, versions & redact
    const scratchStore = await client.beta.memoryStores.create({
      name: `Scratch Store ${nonce}`,
      description: "API contract checks",
      metadata: { stage: "alpha", drop_me: "1" },
    });
    assert.equal(scratchStore.type, "memory_store");
    const updStore = await client.beta.memoryStores.update(scratchStore.id, {
      metadata: { stage: "beta", drop_me: null },
    });
    assert.equal(updStore.metadata.stage, "beta");
    assert.equal("drop_me" in updStore.metadata, false);

    const mSetup = await client.beta.memoryStores.memories.create(scratchStore.id, {
      path: "/guides/setup.md",
      content: "step one",
    });
    assert.equal(mSetup.type, "memory");
    assert.equal(mSetup.content, null, "SDK default create view is 'basic' (content: null)");
    const mSetupFull = await client.beta.memoryStores.memories.retrieve(mSetup.id, {
      memory_store_id: scratchStore.id,
    });
    assert.equal(mSetupFull.content, "step one", "SDK default retrieve view is 'full'");

    // Prefix conflict -> 409 memory_path_conflict_error
    await assert.rejects(
      () => client.beta.memoryStores.memories.create(scratchStore.id, { path: "/guides", content: "conflict" }),
      (err) => err?.status === 409 && err?.error?.error?.type === "memory_path_conflict_error",
    );

    await client.beta.memoryStores.memories.create(scratchStore.id, {
      path: "/guides/deep/ops.md",
      content: "deep ops",
    });
    const depthPage = await client.beta.memoryStores.memories.list(scratchStore.id, {
      path_prefix: "/guides/",
      depth: 1,
      view: "basic",
    });
    assert.equal(depthPage.data.length, 2);
    assert.equal(depthPage.data[0].type, "memory_prefix");
    assert.equal(depthPage.data[0].path, "/guides/deep/");
    assert.equal(depthPage.data[1].type, "memory");
    assert.equal(depthPage.data[1].content, null);

    // Wrong SHA precondition -> 409 memory_precondition_failed_error
    await assert.rejects(
      () => client.beta.memoryStores.memories.update(mSetup.id, {
        memory_store_id: scratchStore.id,
        content: "step two",
        precondition: { type: "content_sha256", content_sha256: "0".repeat(64) },
      }),
      (err) => err?.status === 409 && err?.error?.error?.type === "memory_precondition_failed_error",
    );

    const mUpd = await client.beta.memoryStores.memories.update(mSetup.id, {
      memory_store_id: scratchStore.id,
      content: "step two",
      view: "full",
      precondition: { type: "content_sha256", content_sha256: mSetup.content_sha256 },
    });
    assert.equal(mUpd.content, "step two");

    const vers = await client.beta.memoryStores.memoryVersions.list(scratchStore.id, { memory_id: mSetup.id, view: "full" });
    assert.equal(vers.data.length, 2);
    const redacted = await client.beta.memoryStores.memoryVersions.redact(vers.data[0].id, { memory_store_id: scratchStore.id });
    assert.ok(redacted.redacted_at !== null && redacted.content === null && redacted.path === null);

    // 2. Live KVM MicroSandbox bidirectional memory sync
    const rwStore = await client.beta.memoryStores.create({ name: rwName, description: "RW KVM Store" });
    const roStore = await client.beta.memoryStores.create({ name: roName, description: "RO KVM Store" });
    await client.beta.memoryStores.memories.create(rwStore.id, { path: "/seed.md", content: `kvm-seed-${nonce}\n` });
    await client.beta.memoryStores.memories.create(roStore.id, { path: "/policy.txt", content: "immutable-policy\n" });

    const agent = await client.beta.agents.create({
      name: `g6m-agent-${nonce}`,
      model: modelAlias,
      system: "Use memory stores cleanly.",
      tools: [{ type: "agent_toolset_20260401", default_config: { enabled: true, permission_policy: { type: "always_allow" } } }],
    });
    const env = await client.beta.environments.create({
      name: `g6m-env-${nonce}`,
      config: { type: "cloud", networking: { type: "unrestricted" } },
    });
    const session = await client.beta.sessions.create({
      agent: agent.id,
      environment_id: env.id,
      title: `G6.2 KVM Memory ${nonce}`,
      resources: [
        { type: "memory_store", memory_store_id: rwStore.id, access: "read_write", instructions: "Save learned findings" },
        { type: "memory_store", memory_store_id: roStore.id, access: "read_only" },
      ],
    });
    assert.equal(session.resources.length, 2);

    const turnEvents = await runTurn(client, session.id, [
      { type: "user.message", content: [{ type: "text", text: "Read memory mounts and write learned note" }] },
    ]);
    const agentText = turnEvents.filter((e) => e.type === "agent.message").map((e) => textOf(e.content)).join("\n");
    assert.ok(agentText.includes(`kvm-seed-${nonce}`), `missing seed content in output: ${agentText}`);
    assert.ok(agentText.includes("immutable-policy"), `missing ro content in output: ${agentText}`);
    assert.ok(agentText.includes("KVM_MEMORY_WRITE_DONE"), `missing write confirmation: ${agentText}`);

    assert.ok(
      llm.capturedSystems.some((s) => s.includes(`${rwMount}/seed.md`) && s.includes("Save learned findings")),
      "expected <memory_stores> prompt suffix with seed.md path & instructions in system prompt",
    );

    const syncedList = await client.beta.memoryStores.memories.list(rwStore.id, { view: "full" });
    const learnedMem = syncedList.data.find((m) => m.type === "memory" && m.path === "/learned.md");
    assert.ok(learnedMem, `expected /learned.md synced to MySQL, got: ${JSON.stringify(syncedList.data)}`);
    assert.equal(learnedMem.content, `learned-${nonce}\n`);

    const learnedVers = await client.beta.memoryStores.memoryVersions.list(rwStore.id, {
      memory_id: learnedMem.id,
      session_id: session.id,
      view: "full",
    });
    assert.equal(learnedVers.data.length, 1);
    assert.equal(learnedVers.data[0].created_by.type, "session_actor");
    assert.equal(learnedVers.data[0].created_by.session_id, session.id);

    const roCheck = await client.beta.memoryStores.memories.list(roStore.id, { view: "full" });
    assert.equal(roCheck.data.length, 1);
    assert.equal(roCheck.data[0].path, "/policy.txt");

    console.log("G6.2 SDK + KVM Memory Bidirectional Sync PASSED:", {
      rwStore: rwStore.id,
      roStore: roStore.id,
      session: session.id,
      learnedMem: learnedMem.id,
    });

    // 3. Playwright Console UI E2E
    await runConsoleE2E(baseUrl, nonce);
  } finally {
    await new Promise((r) => llm.server.close(r));
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
