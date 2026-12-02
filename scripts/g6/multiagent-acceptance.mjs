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
    err.bodyJson = json;
    throw err;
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

function startMultiagentScriptedLLM(nonce, workerAgentName, port = 0) {
  let callSeq = 0;
  let graderCalls = 0;
  let sawChildPrompt = false;

  const server = http.createServer(async (req, res) => {
    if (req.method !== "POST" || !req.url?.includes("/v1/messages")) {
      res.writeHead(404);
      res.end();
      return;
    }
    const chunks = [];
    for await (const ch of req) chunks.push(ch);
    const body = JSON.parse(Buffer.concat(chunks).toString("utf8"));
    callSeq += 1;
    const callIdx = callSeq;

    const systemText = typeof body.system === "string"
      ? body.system
      : Array.isArray(body.system) ? body.system.map((s) => s?.text ?? "").join("\n") : "";
    const msgs = Array.isArray(body.messages) ? body.messages : [];
    const allUserBlocks = msgs.filter((m) => m.role === "user").flatMap((m) => blocksOf(m.content));
    const toolResultBlock = [...allUserBlocks].reverse().find((b) => b.type === "tool_result");
    const lastNonReminderUser = [...msgs].reverse().find((m) => {
      if (m.role !== "user") return false;
      const txt = textOf(m.content);
      return txt && !txt.trim().startsWith("<system-reminder>");
    });
    const stepText = textOf(lastNonReminderUser?.content);
    const toolNames = (body.tools ?? []).map((t) => t.name);
    const hasTaskTool = toolNames.includes("task");

    let block;
    let inTok = 20;
    let outTok = 15;

    if (systemText.includes("Outcome Grader")) {
      graderCalls += 1;
      if (graderCalls === 1) {
        block = {
          type: "text",
          text: "- Deliverable missing revision marker.\nVERDICT: FAIL",
        };
      } else {
        block = {
          type: "text",
          text: `Verified outcome ${nonce} revision marker is present.\nVERDICT: PASS`,
        };
      }
    } else if (systemText.includes(`WORKER_${nonce}`)) {
      // Child subagent thread executing in shared MicroSandbox KVM.
      sawChildPrompt = true;
      if (toolResultBlock) {
        const outTxt = textOf(toolResultBlock.content);
        block = { type: "text", text: `CHILD_DONE_${nonce}: ${outTxt.trim()}` };
      } else {
        block = {
          type: "tool_use",
          id: `toolu_child_${callIdx}`,
          name: "bash",
          input: { command: `printf 'SUBAGENT_FILE_${nonce}\n' > /workspace/subagent_${nonce}.txt && cat /workspace/subagent_${nonce}.txt` },
        };
      }
    } else if (msgs.some((m) => m.role === "user" && (textOf(m.content).includes("<outcome_description>") || textOf(m.content).includes("<feedback>")))) {
      const allMsgText = msgs.map((m) => textOf(m.content)).join("\n");
      if (allMsgText.includes("<feedback>") || allMsgText.includes("revision marker")) {
        block = { type: "text", text: `OUTCOME_REVISED_${nonce}_FINAL` };
      } else {
        block = { type: "text", text: `OUTCOME_DRAFT_${nonce}_V1` };
      }
    } else if (hasTaskTool && msgs.some((m) => m.role === "user" && textOf(m.content).includes("STEP_SUBAGENT"))) {
      if (toolResultBlock?.tool_use_id?.startsWith("toolu_coord_")) {
        const resTxt = textOf(toolResultBlock.content);
        block = { type: "text", text: `COORDINATOR_COMPLETE_${nonce}: ${resTxt}` };
      } else {
        block = {
          type: "tool_use",
          id: `toolu_coord_${callIdx}`,
          name: "task",
          input: {
            agent_name: workerAgentName,
            description: "Write subagent workspace artifact",
            prompt: `Create /workspace/subagent_${nonce}.txt inside KVM`,
          },
        };
      }

    } else if (stepText.includes("STEP_BUDGET_RUN1")) {
      inTok = 40;
      outTok = 30;
      block = { type: "text", text: `BUDGET_TURN1_${nonce}` };
    } else if (stepText.includes("STEP_BUDGET_AFTER_RAISE")) {
      block = { type: "text", text: `BUDGET_AFTER_RAISE_OK_${nonce}` };
    } else {
      block = { type: "text", text: `OK_${nonce}` };
    }

    const msgId = `msg_g64_${callIdx}`;
    const chunksOut = [
      `event: message_start\ndata: ${JSON.stringify({
        type: "message_start",
        message: { id: msgId, type: "message", role: "assistant", model: body.model ?? "scripted", content: [], stop_reason: null, stop_sequence: null, usage: { input_tokens: inTok, output_tokens: 0 } },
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
        usage: { output_tokens: outTok },
      })}\n\n`,
      `event: message_stop\ndata: ${JSON.stringify({ type: "message_stop" })}\n\n`,
    ];

    res.writeHead(200, {
      "content-type": "text/event-stream; charset=utf-8",
      "cache-control": "no-cache",
      "connection": "close",
    });
    for (const chunk of chunksOut) res.write(chunk);
    res.end();
  });

  return new Promise((resolve) => {
    server.listen(port, "127.0.0.1", () => {
      resolve({
        server,
        port: server.address().port,
        getStats: () => ({ callSeq, graderCalls, sawChildPrompt }),
      });
    });
  });
}

async function sendEventsAndWaitTurn(client, baseUrl, apiKey, sessionId, events, timeoutMs = 90_000) {
  const { json: before } = await httpJson(`${baseUrl}/v1/sessions/${sessionId}/events?limit=500`, {
    headers: { "x-api-key": apiKey },
  });
  const prevIdleCount = (before.data ?? []).filter((e) => e.type === "session.status_idle").length;
  await client.beta.sessions.events.send(sessionId, { events });
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const { json: after } = await httpJson(`${baseUrl}/v1/sessions/${sessionId}/events?limit=500`, {
      headers: { "x-api-key": apiKey },
    });
    const list = after.data ?? [];
    if (list.filter((e) => e.type === "session.status_idle").length > prevIdleCount) {
      return list;
    }
    await new Promise((r) => setTimeout(r, 200));
  }
  const { json: finalEv } = await httpJson(`${baseUrl}/v1/sessions/${sessionId}/events?limit=500`, {
    headers: { "x-api-key": apiKey },
  });
  throw new Error(`Timed out waiting for new session.status_idle (prevIdleCount=${prevIdleCount}): ${JSON.stringify((finalEv.data ?? []).slice(-10))}`);
}

async function runSignedInSessionTabCheck(baseUrl, email, password, coordSessionId, childThreadId) {
  const { chromium } = await loadPlaywright();
  const browser = await chromium.launch({
    executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH,
    headless: true,
    args: ["--no-sandbox", "--disable-dev-shm-usage"],
  });
  const consoleErrors = [];
  const pageErrors = [];
  const httpErrors = [];
  try {
    const ctx = await browser.newContext();
    const page = await ctx.newPage();
    page.on("pageerror", (e) => pageErrors.push(e.message));
    page.on("console", (msg) => { if (msg.type() === "error") consoleErrors.push(msg.text()); });
    page.on("response", (res) => { if (res.status() >= 500) httpErrors.push(`${res.status()} ${res.url()}`); });
    await page.goto(`${baseUrl}/ma/`, { waitUntil: "networkidle" });
    await page.getByTestId("auth-email").fill(email);
    await page.getByTestId("auth-password").fill(password);
    await page.getByTestId("auth-submit").click();
    await page.getByTestId("nav-usage").waitFor({ state: "visible" });

    // Visit Usage page for this workspace (has active runtime segments!)
    await page.getByTestId("nav-usage").click();
    await page.getByTestId("usage-segments-table").waitFor({ state: "visible" });
    await page.locator("tbody tr[data-testid^='segment-row-']").first().waitFor({ state: "visible", timeout: 15_000 });
    const rowCount = await page.locator("tbody tr[data-testid^='segment-row-']").count();
    assert.ok(rowCount >= 1, `expected >=1 segment row in Usage UI, got ${rowCount}`);

    // Open coordinator session and verify Threads, Outcomes, Budget tabs (SSE stays open so wait for domcontentloaded)
    await page.goto(`${baseUrl}/ma/sessions/${coordSessionId}`, { waitUntil: "domcontentloaded" });
    await page.getByTestId("tab-btn-threads").waitFor({ state: "visible", timeout: 15_000 });
    await page.getByTestId("tab-btn-threads").click();
    await page.getByTestId(`thread-row-main`).waitFor({ state: "visible", timeout: 15_000 });
    await page.getByTestId(`thread-row-${childThreadId}`).waitFor({ state: "visible", timeout: 15_000 });
    assert.equal(await page.locator("tr[data-testid^='thread-row-ograd_']").count(), 0, "ograd_* row leaked into Threads UI");
    await page.getByTestId(`btn-inspect-thread-${childThreadId}`).click();
    await page.getByTestId("thread-events-viewer").waitFor({ state: "visible", timeout: 15_000 });
    await page.getByTestId("thread-events-viewer").locator("pre").filter({ hasText: /user\.|agent\./ }).waitFor({ state: "visible", timeout: 15_000 });
    await page.getByTestId("tab-btn-outcomes").click();
    await page.getByTestId("tab-outcomes").getByText("satisfied").waitFor({ state: "visible" });
    await page.getByTestId("tab-btn-budget").click();
    await page.getByTestId("session-budget-json").waitFor({ state: "visible" });
    assert.equal(pageErrors.length, 0, `pageErrors: ${pageErrors.join("; ")}`);
    assert.equal(consoleErrors.length, 0, `consoleErrors: ${consoleErrors.join("; ")}`);
    assert.equal(httpErrors.length, 0, `httpErrors: ${httpErrors.join("; ")}`);
    console.log("G6.4 Playwright Console Multiagent + Outcomes + Budget + Usage UI PASSED");
  } finally {
    await browser.close();
  }
}

async function main() {
  const baseUrl = (process.env.OAC_BASE_URL ?? "http://127.0.0.1:18094").replace(/\/$/, "");
  const nonce = randomBytes(4).toString("hex");
  const workerName = `g64-worker-${nonce}`;
  const llm = await startMultiagentScriptedLLM(nonce, workerName, 0);
  const { default: Anthropic, toFile } = await loadSDK();

  const email = `g64-sdk-${nonce}@example.test`;
  const password = `pw-${nonce}-1234`;

  try {
    const signup = await httpJson(`${baseUrl}/v1/console/signup`, {
      method: "POST",
      body: { email, password, name: `g64-org-${nonce}` },
    });
    const sessionCookie = signup.headers.get("set-cookie")?.split(";")[0] ?? "";
    const keyCreated = await httpJson(`${baseUrl}/v1/console/api_keys`, {
      method: "POST",
      headers: { cookie: sessionCookie },
      body: { name: `g64-sdk-${nonce}` },
    });
    const apiKey = keyCreated.json.api_key;
    const modelAlias = `g64-model-${nonce}`;

    await httpJson(`${baseUrl}/v1/model_configs`, {
      method: "POST",
      headers: { "x-api-key": apiKey },
      body: {
        model_alias: modelAlias,
        provider_type: "anthropic-messages",
        upstream_model: "scripted-sonnet",
        base_url: `http://127.0.0.1:${llm.port}`,
        api_key: "sk-scripted",
      },
    });

    const client = new Anthropic({ baseURL: baseUrl, apiKey });

    // Create worker + coordinator agents + cloud/microsandbox environment
    const workerAgent = await client.beta.agents.create({
      name: workerName,
      model: modelAlias,
      system: `You are WORKER_${nonce}. Always run bash tool to inspect/create /workspace/subagent_${nonce}.txt.`,
      tools: [{ type: "agent_toolset_20260401", default_config: { enabled: true, permission_policy: { type: "always_allow" } } }],
    });

    const coordAgent = await client.beta.agents.create({
      name: `g64-coord-${nonce}`,
      model: modelAlias,
      system: "You are a coordinator. Delegate to worker via task when asked STEP_SUBAGENT.",
      tools: [{ type: "agent_toolset_20260401", default_config: { enabled: true, permission_policy: { type: "always_allow" } } }],
      multiagent: { type: "coordinator", agents: [workerAgent.id] },
    });

    const env = await client.beta.environments.create({
      name: `g64-env-${nonce}`,
      config: { type: "cloud", networking: { type: "limited", allowed_hosts: [] } },
    });

    // Test 1: Multiagent Subagent Thread execution inside shared MicroSandbox KVM
    const coordSession = await client.beta.sessions.create({
      agent: coordAgent.id,
      environment_id: env.id,
      title: `G6.4 Multiagent ${nonce}`,
    });

    await sendEventsAndWaitTurn(client, baseUrl, apiKey, coordSession.id, [
      { type: "user.message", content: [{ type: "text", text: "STEP_SUBAGENT: delegate to worker" }] },
    ], 90_000);

    const threadsRes = await httpJson(`${baseUrl}/v1/sessions/${coordSession.id}/threads`, {
      headers: { "x-api-key": apiKey },
    });
    const threads = threadsRes.json.data;
    assert.ok(threads.length >= 2, `expected >= 2 threads (main + sthr_*), got ${JSON.stringify(threads)}`);
    const childThread = threads.find((t) => t.id !== "main");
    assert.ok(childThread && childThread.id.startsWith("sthr_"), `expected sthr_ child thread, got ${JSON.stringify(threads)}`);
    assert.ok(!threads.some((t) => t.id.startsWith("ograd_")), "ograd_* must never leak into /threads list");
    assert.equal(llm.getStats().sawChildPrompt, true, "expected child subagent prompt to run on scripted LLM");

    const { json: childEvRes } = await httpJson(`${baseUrl}/v1/sessions/${coordSession.id}/threads/${childThread.id}/events`, {
      headers: { "x-api-key": apiKey },
    });
    assert.ok(childEvRes.data.some((e) => JSON.stringify(e).includes(`SUBAGENT_FILE_${nonce}`)), "expected KVM bash output inside child thread events");

    // Archive idle child thread
    const { json: archivedChild } = await httpJson(`${baseUrl}/v1/sessions/${coordSession.id}/threads/${childThread.id}/archive`, {
      method: "POST",
      headers: { "x-api-key": apiKey },
    });
    assert.equal(archivedChild.status, "terminated");
    assert.ok(archivedChild.archived_at);

    // Test 2: Outcome evaluation with file rubric + hidden ograd_* FAIL -> PASS revision loop
    const rubricFile = await client.beta.files.upload({
      file: await toFile(Buffer.from(`Must produce OUTCOME_REVISED_${nonce}_FINAL`), "rubric.txt", { type: "text/plain" }),
    });
    await sendEventsAndWaitTurn(client, baseUrl, apiKey, coordSession.id, [{
      type: "user.define_outcome",
      description: `Produce verified deliverable ${nonce}`,
      rubric: { type: "file", file_id: rubricFile.id },
      max_iterations: 4,
    }], 90_000);

    const { json: outRes } = await httpJson(`${baseUrl}/v1/sessions/${coordSession.id}/outcomes`, {
      headers: { "x-api-key": apiKey },
    });
    assert.equal(outRes.data.length, 1);
    const oe = outRes.data[0];
    assert.equal(oe.result, "satisfied", `expected outcome satisfied, got ${JSON.stringify(oe)}`);
    assert.equal(oe.iteration, 1, `expected 1 revision (FAIL iter 0 -> PASS iter 1), got ${JSON.stringify(oe)}`);
    assert.ok(llm.getStats().graderCalls >= 2, `expected >=2 grader LLM calls, got ${llm.getStats().graderCalls}`);

    // Verify ograd_* is completely hidden on /threads endpoints
    const threadsAfterOutcome = await httpJson(`${baseUrl}/v1/sessions/${coordSession.id}/threads`, {
      headers: { "x-api-key": apiKey },
    });
    assert.ok(!threadsAfterOutcome.json.data.some((t) => t.id.startsWith("ograd_")), "ograd_* must remain hidden after outcome grading");
    await assert.rejects(
      () => httpJson(`${baseUrl}/v1/sessions/${coordSession.id}/threads/ograd_${oe.outcome_id}_0`, { headers: { "x-api-key": apiKey } }),
      (e) => e.status === 404,
      "direct /threads/ograd_* must 404",
    );

    // Test 3: Session budget gate (max_tokens exceeded -> blocked -> budget_not_raised -> raised -> unblocked) + Helper session
    const budgetSess = await client.beta.sessions.create({
      agent: workerAgent.id,
      environment_id: env.id,
      budget: { type: "limit", max_tokens: 10 },
      title: `G6.4 Budget ${nonce}`,
    });
    await sendEventsAndWaitTurn(client, baseUrl, apiKey, budgetSess.id, [
      { type: "user.message", content: [{ type: "text", text: "STEP_BUDGET_RUN1" }] },
    ], 60_000);

    // Subsequent user.message must be rejected (exceeded 10 tokens)
    await assert.rejects(
      () => httpJson(`${baseUrl}/v1/sessions/${budgetSess.id}/events`, {
        method: "POST",
        headers: { "x-api-key": apiKey },
        body: { events: [{ type: "user.message", content: [{ type: "text", text: "should block" }] }] },
      }),
      (e) => e.status === 400 && /budget/i.test(e.bodyText),
      "expected 400 budget rejection after exceeding max_tokens",
    );
    // Reject lowering/equal budget
    await assert.rejects(
      () => httpJson(`${baseUrl}/v1/sessions/${budgetSess.id}`, {
        method: "POST",
        headers: { "x-api-key": apiKey },
        body: { budget: { type: "limit", max_tokens: 20 } },
      }),
      (e) => e.status === 400 && /budget_not_raised/.test(e.bodyText),
      "expected budget_not_raised when setting budget below consumed usage",
    );
    // Raise budget and verify turn runs cleanly
    await httpJson(`${baseUrl}/v1/sessions/${budgetSess.id}`, {
      method: "POST",
      headers: { "x-api-key": apiKey },
      body: { budget: { type: "limit", max_tokens: 50000 } },
    });
    await sendEventsAndWaitTurn(client, baseUrl, apiKey, budgetSess.id, [
      { type: "user.message", content: [{ type: "text", text: "STEP_BUDGET_AFTER_RAISE" }] },
    ], 60_000);

    // Helper session with parent_session_id
    const helperSess = await httpJson(`${baseUrl}/v1/sessions`, {
      method: "POST",
      headers: { "x-api-key": apiKey },
      body: {
        agent: workerAgent.id,
        environment_id: env.id,
        parent_session_id: coordSession.id,
        title: `G6.4 Helper ${nonce}`,
      },
    });
    assert.equal(helperSess.json.parent_session_id, coordSession.id);
    const { json: helperList } = await httpJson(`${baseUrl}/v1/sessions?parent_session_id=${coordSession.id}`, {
      headers: { "x-api-key": apiKey },
    });
    assert.equal(helperList.data.length, 1);

    // Usage segments check
    const { json: segs } = await httpJson(`${baseUrl}/v1/usage/segments?session_id=${coordSession.id}`, {
      headers: { "x-api-key": apiKey },
    });
    assert.ok(segs.data.length >= 1, `expected >=1 runtime segment for ${coordSession.id}`);
    assert.ok(segs.total_active_ms > 0, `expected positive total_active_ms, got ${segs.total_active_ms}`);

    await runSignedInSessionTabCheck(baseUrl, email, password, coordSession.id, childThread.id);

    console.log("G6.4 Multiagent + Outcomes + Budgets + Usage KVM Acceptance PASSED");
  } finally {
    llm.server.closeAllConnections?.();
    await new Promise((r) => llm.server.close(r));
  }
}

main().catch((err) => {
  console.error("G6.4 Multiagent Acceptance FAILED:", err);
  process.exit(1);
});
