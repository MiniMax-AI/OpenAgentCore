import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createHmac, randomBytes } from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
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

function verifyStandardWebhookSignature(id, ts, rawBody, whsec) {
  const key = Buffer.from(whsec.replace(/^whsec_/, ""), "base64");
  const mac = createHmac("sha256", key);
  mac.update(`${id}.${ts}.${rawBody}`);
  return `v1,${mac.digest("base64")}`;
}

function startAuthenticatedGitServer(expectedTok) {
  const bareRoot = fs.mkdtempSync(path.join(os.tmpdir(), "oac-g65-git-"));
  const workSrc = path.join(bareRoot, "src");
  fs.mkdirSync(workSrc, { recursive: true });
  const gitEnv = {
    PATH: "/usr/local/bin:/usr/bin:/bin",
    GIT_AUTHOR_NAME: "OAC",
    GIT_AUTHOR_EMAIL: "oac@example.com",
    GIT_COMMITTER_NAME: "OAC",
    GIT_COMMITTER_EMAIL: "oac@example.com",
  };
  execFileSync("git", ["init", "-b", "main"], { cwd: workSrc, env: gitEnv });
  fs.writeFileSync(path.join(workSrc, "KVM_README.txt"), "cloned-into-kvm-ok\n", "utf8");
  execFileSync("git", ["add", "KVM_README.txt"], { cwd: workSrc, env: gitEnv });
  execFileSync("git", ["commit", "-m", "init"], { cwd: workSrc, env: gitEnv });
  const bareRepo = path.join(bareRoot, "demo-repo.git");
  execFileSync("git", ["clone", "--bare", workSrc, bareRepo], { cwd: bareRoot, env: gitEnv });
  execFileSync("git", ["update-server-info"], { cwd: bareRepo, env: gitEnv });

  const wantAuth = `Basic ${Buffer.from(`x-access-token:${expectedTok}`).toString("base64")}`;
  const server = http.createServer((req, res) => {
    if (req.headers.authorization !== wantAuth) {
      res.writeHead(401, { "www-authenticate": 'Basic realm="git"' });
      res.end("unauthorized");
      return;
    }
    const rel = decodeURIComponent((req.url || "/").split("?")[0]).replace(/^\/+/, "");
    const target = path.resolve(bareRoot, rel);
    if (!target.startsWith(bareRoot + path.sep) || !fs.existsSync(target) || fs.statSync(target).isDirectory()) {
      res.writeHead(404);
      res.end("not found");
      return;
    }
    res.writeHead(200);
    fs.createReadStream(target).pipe(res);
  });
  return { server, bareRoot };
}

function startScriptedLLM(repoToken) {
  let callSeq = 0;
  let observedTruncatedInline = false;
  let observedSavedPath = "";
  let llmError = null;

  const server = http.createServer(async (req, res) => {
   try {
    if (req.method !== "POST" || !req.url?.includes("/v1/messages")) {
      res.writeHead(404);
      res.end();
      return;
    }
    const chunks = [];
    for await (const ch of req) chunks.push(ch);
    const body = JSON.parse(Buffer.concat(chunks).toString("utf8"));
    callSeq += 1;

    const msgs = Array.isArray(body.messages) ? body.messages : [];
    const allUserBlocks = msgs.filter((m) => m.role === "user").flatMap((m) => blocksOf(m.content));
    const toolResults = allUserBlocks.filter((b) => b.type === "tool_result");

    let block;
    let stopReason = "tool_use";

    if (toolResults.length === 0) {
      // Turn 1: Emit >105k chars output so worker.mjs must externalize it to /workspace/.ma/tool-outputs/<id>.txt
      block = {
        type: "tool_use",
        id: `toolu_big_${callSeq}`,
        name: "bash",
        input: {
          command: `node -e "console.log('HEAD_MARKER_' + 'Z'.repeat(105000) + '_TAIL_MARKER')"`,
        },
      };
    } else if (toolResults.length === 1) {
      const trText = textOf(toolResults[0].content);
      assert.ok(trText.includes("HEAD_MARKER_") && trText.includes("TAIL_MARKER"), `missing head/tail in summary len=${trText.length}`);
      assert.ok(trText.includes("[output truncated:"), `expected truncation banner, got ${trText.slice(0, 300)}`);
      assert.ok(trText.length < 20000, `expected bounded inline summary <20k chars, got ${trText.length}`);
      const m = trText.match(/(\/workspace\/\.ma\/tool-outputs\/[^\s;\]]+\.txt)/);
      assert.ok(m, `expected tool-outputs file path in summary: ${trText.slice(4000, 4400)}`);
      observedTruncatedInline = true;
      observedSavedPath = m[1];

      // Turn 2: Inside live KVM sandbox verify git clone README, clean .git/config, and saved full output byte count!
      block = {
        type: "tool_use",
        id: `toolu_chk_${callSeq}`,
        name: "bash",
        input: {
          command: [
            `cat /workspace/demo-repo/KVM_README.txt`,
            `test -s /workspace/demo-repo/.git/config && ! grep -qF ${JSON.stringify(repoToken)} /workspace/demo-repo/.git/config && echo CLEAN_GIT_CONFIG`,
            `wc -c ${JSON.stringify(observedSavedPath)}`,
          ].join(" && "),
        },
      };
    } else {
      const checkOut = textOf(toolResults[toolResults.length - 1].content);
      assert.ok(checkOut.includes("cloned-into-kvm-ok"), `expected cloned file in KVM, got: ${checkOut}`);
      assert.ok(checkOut.includes("CLEAN_GIT_CONFIG"), `expected clean .git/config in KVM, got: ${checkOut}`);
      const wcMatch = checkOut.match(/(\d+)\s+\/workspace\/\.ma\/tool-outputs\//);
      assert.ok(wcMatch && Number(wcMatch[1]) >= 105000, `expected externalized file >=105000 bytes, got: ${checkOut}`);
      stopReason = "end_turn";
      block = {
        type: "text",
        text: `KVM_EXTENSIBILITY_OK saved=${observedSavedPath} bytes=${wcMatch[1]}`,
      };
    }

    const msgId = `msg_ext_${callSeq}`;
    const sseChunks = [
      `event: message_start\ndata: ${JSON.stringify({
        type: "message_start",
        message: { id: msgId, type: "message", role: "assistant", model: body.model || "mock-ext", content: [], stop_reason: null, stop_sequence: null, usage: { input_tokens: 30, output_tokens: 0 } },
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
        usage: { output_tokens: 20 },
      })}\n\n`,
      `event: message_stop\ndata: ${JSON.stringify({ type: "message_stop" })}\n\n`,
    ];
    res.writeHead(200, {
      "content-type": "text/event-stream; charset=utf-8",
      "cache-control": "no-cache",
      "connection": "close",
    });
    for (const ch of sseChunks) res.write(ch);
    res.end();
   } catch (err) {
    llmError = err;
    if (!res.headersSent) res.writeHead(500, { "content-type": "text/plain" });
    res.end(err?.stack || String(err));
   }
  });

  return {
    server,
    stats: () => ({ callSeq, observedTruncatedInline, observedSavedPath, llmError: llmError ? String(llmError) : null }),
  };
}

async function main() {
  const baseUrl = process.env.OAC_BASE_URL || "http://127.0.0.1:18097";
  const nonce = randomBytes(4).toString("hex");
  const email = `g65-ext-${nonce}@example.com`;
  const password = `Pass!${nonce}xyz`;
  const gitToken = `ghp_kvm_${nonce}_secret`;

  const gitHost = startAuthenticatedGitServer(gitToken);
  await new Promise((r) => gitHost.server.listen(0, "127.0.0.1", r));
  const gitPort = gitHost.server.address().port;
  const gitUrl = `http://127.0.0.1:${gitPort}/demo-repo.git`;

  const llm = startScriptedLLM(gitToken);
  await new Promise((r) => llm.server.listen(0, "127.0.0.1", r));
  const llmPort = llm.server.address().port;

  // Live webhook receiver collecting signed payloads
  const receivedWebhooks = [];
  const whServer = http.createServer(async (req, res) => {
    const chunks = [];
    for await (const ch of req) chunks.push(ch);
    const rawBody = Buffer.concat(chunks).toString("utf8");
    receivedWebhooks.push({
      id: req.headers["webhook-id"],
      ts: req.headers["webhook-timestamp"],
      sig: req.headers["webhook-signature"],
      rawBody,
      parsed: JSON.parse(rawBody),
    });
    res.writeHead(204);
    res.end();
  });
  await new Promise((r) => whServer.listen(0, "127.0.0.1", r));
  const whPort = whServer.address().port;

  try {
    // 1. Signup, mint API key, configure model
    const signup = await httpJson(`${baseUrl}/v1/console/signup`, {
      method: "POST",
      body: { email, password, name: `ext-ws-${nonce}` },
    });
    const cookieHeader = signup.headers.get("set-cookie")?.split(";")[0];
    assert.ok(cookieHeader, "expected session cookie");
    const apiKeyRes = await httpJson(`${baseUrl}/v1/console/api_keys`, {
      method: "POST",
      headers: { cookie: cookieHeader },
      body: { name: `ext-key-${nonce}` },
    });
    const apiKey = apiKeyRes.json.api_key;
    const authHdr = { "x-api-key": apiKey };

    await httpJson(`${baseUrl}/v1/model_configs`, {
      method: "POST",
      headers: authHdr,
      body: {
        model_alias: "mock-ext",
        provider_type: "anthropic-messages",
        upstream_model: "mock-ext",
        base_url: `http://127.0.0.1:${llmPort}`,
        api_key: "sk-mock",
      },
    });

    // 2. Register Webhook endpoint & save secret once
    const whEp = (await httpJson(`${baseUrl}/v1/webhook_endpoints`, {
      method: "POST",
      headers: authHdr,
      body: { url: `http://127.0.0.1:${whPort}/hook`, description: "kvm-accept" },
    })).json;
    assert.ok(whEp.secret?.startsWith("whsec_"), "expected whsec_ secret once on POST");
    const whEpGet = (await httpJson(`${baseUrl}/v1/webhook_endpoints/${whEp.id}`, { headers: authHdr })).json;
    assert.equal(whEpGet.secret, undefined, "GET webhook_endpoint must omit secret");

    // 3. Create Environment with declarative packages -> wait for build ready -> verify no rebuild on metadata patch
    const env = (await httpJson(`${baseUrl}/v1/environments`, {
      method: "POST",
      headers: authHdr,
      body: {
        name: `kvm-pkg-env-${nonce}`,
        config: {
          type: "cloud",
          packages: { apt: ["jq"], npm: ["tsx"] },
          networking: { type: "unrestricted", allow_package_managers: true },
        },
      },
    })).json;
    assert.ok(env.latest_build_id, "expected latest_build_id on env with packages");
    let buildReady = false;
    for (let i = 0; i < 40; i += 1) {
      const b = (await httpJson(`${baseUrl}/v1/environments/${env.id}/builds/${env.latest_build_id}/status`, { headers: authHdr })).json;
      if (b.status === "ready") { buildReady = true; break; }
      await new Promise((r) => setTimeout(r, 100));
    }
    assert.ok(buildReady, "environment build did not reach ready");
    const bLogs = (await httpJson(`${baseUrl}/v1/environments/${env.id}/builds/${env.latest_build_id}/logs`, { headers: authHdr })).json;
    assert.ok(bLogs.logs.includes("jq") && bLogs.logs.includes("tsx"), "expected package names in build logs");

    const envPatch = (await httpJson(`${baseUrl}/v1/environments/${env.id}`, {
      method: "PATCH",
      headers: authHdr,
      body: { description: "metadata edit only", metadata: { tier: "kvm" } },
    })).json;
    assert.equal(envPatch.latest_build_id, env.latest_build_id, "metadata-only PATCH must not trigger rebuild");

    // 4. Create Agent + Session with github_repository & run in live MicroSandbox KVM
    const agent = (await httpJson(`${baseUrl}/v1/agents`, {
      method: "POST",
      headers: authHdr,
      body: {
        name: `kvm-ext-agent-${nonce}`,
        model: { id: "mock-ext" },
        tools: [{ type: "agent_toolset_20260401" }],
      },
    })).json;

    const { default: Anthropic } = await loadSDK();
    const cmaClient = new Anthropic({
      apiKey,
      baseURL: `${baseUrl}/cma`,
      defaultHeaders: { "anthropic-beta": "managed-agents-2026-04-01" },
    });

    const session = (await httpJson(`${baseUrl}/v1/sessions`, {
      method: "POST",
      headers: authHdr,
      body: {
        agent: { id: agent.id, version: agent.version },
        environment_id: env.id,
        title: `kvm-ext-sess-${nonce}`,
        resources: [
          {
            type: "github_repository",
            url: gitUrl,
            mount_path: "/workspace/demo-repo",
            checkout: { type: "branch", name: "main" },
            authorization_token: gitToken,
          },
        ],
      },
    })).json;
    assert.ok(!JSON.stringify(session).includes(gitToken), "session JSON leaked git token");

    await cmaClient.beta.sessions.events.send(session.id, {
      events: [{ type: "user.message", content: [{ type: "text", text: "Run big output and inspect cloned git repo inside KVM." }] }],
    });

    // Wait for session.status_idle event (not initial session.status before dispatch)
    const deadline = Date.now() + 90_000;
    let evs = [];
    while (Date.now() < deadline) {
      evs = (await httpJson(`${baseUrl}/v1/sessions/${session.id}/events?limit=200`, { headers: authHdr })).json.data || [];
      if (evs.some((e) => e.type === "session.status_idle" || (e.type === "session.error" && e.error?.retry_status?.type !== "retrying"))) break;
      await new Promise((r) => setTimeout(r, 300));
    }
    const finalSess = (await httpJson(`${baseUrl}/v1/sessions/${session.id}`, { headers: authHdr })).json;
    assert.equal(finalSess?.status, "idle", `session did not reach idle: ${JSON.stringify(finalSess)} events=${JSON.stringify(evs)}`);
    const finalMsg = [...evs].reverse().find((e) => e.type === "agent.message");
    assert.ok(finalMsg && JSON.stringify(finalMsg).includes("KVM_EXTENSIBILITY_OK"), `expected final confirmation event, got finalMsg=${JSON.stringify(finalMsg)} llm=${JSON.stringify(llm.stats())} events=${JSON.stringify(evs)}`);
    const llmStats = llm.stats();
    assert.equal(llmStats.llmError, null, `mock LLM handler failed: ${llmStats.llmError}`);
    assert.equal(llmStats.observedTruncatedInline, true, "expected >100k output truncation");

    // 5. Verify signed Standard Webhooks delivered for build + session edges
    const whDeadline = Date.now() + 10_000;
    while (Date.now() < whDeadline) {
      const types = new Set(receivedWebhooks.map((w) => w.parsed.type));
      if (types.has("environment_build.ready") && types.has("session.status_run_started") && types.has("session.status_idled")) {
        break;
      }
      await new Promise((r) => setTimeout(r, 150));
    }
    const gotTypes = receivedWebhooks.map((w) => w.parsed.type);
    for (const reqType of ["environment_build.ready", "session.status_run_started", "session.status_idled"]) {
      assert.ok(gotTypes.includes(reqType), `missing webhook ${reqType}; got ${JSON.stringify(gotTypes)}`);
    }
    for (const w of receivedWebhooks) {
      const wantSig = verifyStandardWebhookSignature(w.id, w.ts, w.rawBody, whEp.secret);
      assert.equal(w.sig, wantSig, `invalid Standard Webhooks signature for ${w.id}`);
    }

    // 6. Real Chromium Playwright UI check on /ma/webhooks and /ma/environments
    const { chromium } = await loadPlaywright();
    const browser = await chromium.launch({
      executablePath: process.env.PLAYWRIGHT_CHROMIUM_EXECUTABLE_PATH,
      headless: true,
      args: ["--no-sandbox", "--disable-dev-shm-usage"],
    });
    try {
      const ctx = await browser.newContext({ viewport: { width: 1400, height: 900 } });
      const page = await ctx.newPage();
      const pageErrors = [];
      const consoleErrors = [];
      const httpErrors = [];
      page.on("pageerror", (err) => pageErrors.push(err.message));
      page.on("console", (msg) => {
        if (msg.type() === "error") consoleErrors.push(msg.text());
      });
      page.on("response", (res) => {
        if (res.status() >= 400) httpErrors.push(`${res.status()} ${res.url()}`);
      });

      await page.goto(`${baseUrl}/ma/`, { waitUntil: "networkidle" });
      await page.getByTestId("auth-email").fill(email);
      await page.getByTestId("auth-password").fill(password);
      await page.getByTestId("auth-submit").click();
      await page.waitForSelector('[data-testid="nav-webhooks"]', { timeout: 15000 });

      await page.getByTestId("nav-webhooks").click();
      await page.waitForSelector('[data-testid="webhooks-table"]', { timeout: 10000 });
      await page.getByTestId("btn-new-webhook").click();
      await page.getByTestId("webhook-url-input").fill(`http://127.0.0.1:${whPort}/ui-hook`);
      await page.getByTestId("webhook-desc-input").fill("ui-created");
      await page.getByTestId("webhook-submit").click();
      await page.waitForSelector('[data-testid="webhook-secret-reveal"]', { timeout: 10000 });
      const revealed = await page.getByTestId("webhook-secret-value").textContent();
      assert.ok(revealed?.startsWith("whsec_"), `expected whsec_ in UI, got ${revealed}`);

      await page.reload({ waitUntil: "networkidle" });
      await page.waitForSelector('[data-testid="webhooks-table"]', { timeout: 10000 });
      const whTableText = await page.getByTestId("webhooks-table").textContent();
      assert.ok(whTableText?.includes("ui-hook"), `expected persisted ui-hook after reload, got ${whTableText}`);
      assert.equal(await page.locator('[data-testid="webhook-secret-reveal"]').count(), 0, "one-time secret reveal must disappear after reload");

      await page.getByTestId("nav-environments").click();
      await page.waitForSelector('[data-testid="environments-table"]', { timeout: 10000 });
      await page.getByTestId(`btn-env-builds-${env.name}`).click();
      await page.waitForSelector('[data-testid="env-builds-table"]', { timeout: 10000 });
      await page.getByTestId(`btn-build-logs-${env.latest_build_id}`).click();
      await page.waitForSelector('[data-testid="env-build-logs-pre"]', { timeout: 10000 });
      const uiLogs = await page.getByTestId("env-build-logs-pre").textContent();
      assert.ok(uiLogs?.includes("jq"), `expected jq in UI build logs, got ${uiLogs}`);
      assert.equal(pageErrors.length, 0, `unexpected browser pageerrors: ${pageErrors.join("; ")}`);
      assert.equal(consoleErrors.length, 0, `unexpected browser console.error: ${consoleErrors.join("; ")}`);
      assert.equal(httpErrors.length, 0, `unexpected browser HTTP >=400 errors: ${httpErrors.join("; ")}`);
    } finally {
      await browser.close();
    }

    console.log("G6.5 LIVE KVM + PLAYWRIGHT ACCEPTANCE PASSED:", {
      webhooksReceived: gotTypes.length,
      types: gotTypes,
      savedOutputPath: llmStats.observedSavedPath,
    });
  } finally {
    whServer.closeAllConnections?.();
    whServer.close();
    llm.server.closeAllConnections?.();
    llm.server.close();
    gitHost.server.closeAllConnections?.();
    gitHost.server.close();
    fs.rmSync(gitHost.bareRoot, { recursive: true, force: true });
  }
}

main().catch((err) => {
  console.error("G6.5 ACCEPTANCE FAILED:", err);
  process.exit(1);
});
