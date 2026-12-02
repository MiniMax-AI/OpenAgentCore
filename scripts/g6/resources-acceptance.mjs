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

function startCapturingScriptedLLM(skillSlug, port = 18099) {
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
      const skillTool = (body.tools ?? []).find((t) => /skill/i.test(String(t?.name ?? "")));
      if (toolResults.length === 1 && skillTool) {
        const keyName = Object.keys(skillTool.input_schema?.properties ?? {})[0] || "skill";
        block = {
          type: "tool_use",
          id: `toolu_g6_${callIdx}`,
          name: skillTool.name,
          input: { [keyName]: skillSlug },
        };
      } else {
        block = {
          type: "text",
          text: `SKILL_AND_MOUNT_OK: ${toolResults.map((r) => r.text.trim()).join(" || ")}`,
        };
      }
    } else {
      const bashTool = (body.tools ?? []).find((t) => String(t.name).toLowerCase() === "bash")?.name ?? "bash";
      block = {
        type: "tool_use",
        id: `toolu_g6_${callIdx}`,
        name: bashTool,
        input: { command: "cat /mnt/session/uploads/sub/brief.txt", description: "read mounted file inside KVM" },
      };
    }

    const msgId = `msg_g6_${callIdx}`;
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

async function main() {
  const baseUrl = (process.env.OAC_BASE_URL ?? "http://127.0.0.1:18090").replace(/\/$/, "");
  const nonce = randomBytes(4).toString("hex");
  const skillSlug = `deploy-check-${nonce}`;
  const llm = await startCapturingScriptedLLM(skillSlug, 18099);
  const llmUrl = "http://127.0.0.1:18099";

  const { default: Anthropic, toFile } = await loadSDK();
  const email = `g6-sdk-${nonce}@example.test`;
  const password = `pw-${nonce}-1234`;

  try {
    const signup = await httpJson(`${baseUrl}/v1/console/signup`, {
      method: "POST",
      body: { email, password, name: `g6-org-${nonce}` },
    });
    const sessionCookie = signup.headers.get("set-cookie")?.split(";")[0] ?? "";
    assert.ok(sessionCookie.includes("oac_session="), "expected oac_session cookie");

    const keyCreated = await httpJson(`${baseUrl}/v1/console/api_keys`, {
      method: "POST",
      headers: { cookie: sessionCookie },
      body: { name: `g6-sdk-${nonce}` },
    });
    const apiKey = keyCreated.json.api_key;
    assert.ok(apiKey?.startsWith("oac_"));

    const modelAlias = `g6-model-${nonce}`;
    await httpJson(`${baseUrl}/v1/model_configs`, {
      method: "POST",
      headers: { "x-api-key": apiKey },
      body: {
        model_alias: modelAlias,
        provider_type: "anthropic-messages",
        upstream_model: "scripted-sonnet",
        base_url: llmUrl,
        api_key: "sk-scripted",
        thinking_level: "medium",
      },
    });

    const client = new Anthropic({ baseURL: baseUrl, apiKey });

    // 1. Beta Files
    const filePayload = `mounted-file-payload-${nonce}\nline-two\n`;
    const uploaded = await client.beta.files.upload({
      file: await toFile(Buffer.from(filePayload, "utf8"), "brief.txt", { type: "text/plain" }),
    });
    assert.equal(uploaded.type, "file");
    assert.equal(uploaded.filename, "brief.txt");

    const meta = await client.beta.files.retrieveMetadata(uploaded.id);
    assert.equal(meta.id, uploaded.id);

    const filePage = await client.beta.files.list({ ids: [uploaded.id, "file_nonexistent"] });
    assert.equal(filePage.data.length, 1);

    const dlResp = await client.beta.files.download(uploaded.id);
    assert.equal(await dlResp.text(), filePayload);

    const extraFile = await client.beta.files.upload({
      file: await toFile(Buffer.from("extra", "utf8"), "extra.txt", { type: "text/plain" }),
    });
    const delFile = await client.beta.files.delete(extraFile.id);
    assert.equal(delFile.type, "file_deleted");

    // 2. Beta Skills & Versions (v1 -> v2, zip download, delete v1)
    const skillV1Md = `---\nname: ${skillSlug}\ndescription: Verify G6 skill delivery end-to-end\n---\nFollow deploy checks step by step.`;
    const createdSkill = await client.beta.skills.create({
      display_name: `Deploy Check ${nonce}`,
      files: [
        await toFile(Buffer.from(skillV1Md, "utf8"), `${skillSlug}/SKILL.md`, { type: "text/markdown" }),
        await toFile(Buffer.from("#!/bin/sh\necho ok\n", "utf8"), `${skillSlug}/scripts/helper.sh`, { type: "text/x-sh" }),
      ],
    });
    assert.equal(createdSkill.type, "skill");
    assert.equal(createdSkill.source.type, "custom");

    const skillV2 = await client.beta.skills.versions.create(createdSkill.id, {
      files: [
        await toFile(Buffer.from(`---\nname: ${skillSlug}\ndescription: V2 custom skill for G6\n---\nRun strict V2 checks.`, "utf8"), `${skillSlug}/SKILL.md`, { type: "text/markdown" }),
      ],
    });
    assert.equal(skillV2.id, "2");

    const zipResp = await client.beta.skills.versions.download("1", { skill_id: createdSkill.id });
    const zipBuf = Buffer.from(await zipResp.arrayBuffer());
    assert.equal(zipBuf[0], 0x50);
    assert.equal(zipBuf[1], 0x4b);
    assert.ok(zipBuf.includes(Buffer.from(`${skillSlug}/scripts/helper.sh`)));

    const delVer = await client.beta.skills.versions.delete("1", { skill_id: createdSkill.id });
    assert.equal(delVer.type, "skill_version_deleted");

    // 3. Beta Vaults & Credentials + update client_secret rotation + archive/delete disposable
    const vault = await client.beta.vaults.create({
      display_name: `G6 Vault ${nonce}`,
      metadata: { env: "test", drop_key: "bye" },
    });
    const updVault = await client.beta.vaults.update(vault.id, {
      metadata: { env: "prod", drop_key: null },
    });
    assert.equal(updVault.metadata.env, "prod");
    assert.equal("drop_key" in updVault.metadata, false);

    const envSecret = `super-secret-${nonce}`;
    const envCred = await client.beta.vaults.credentials.create(vault.id, {
      display_name: "UpstreamAPI",
      auth: {
        type: "environment_variable",
        secret_name: "G6_SECRET_TOKEN",
        secret_value: envSecret,
        networking: { type: "limited", allowed_hosts: ["api.example.com"] },
      },
    });
    assert.ok(!JSON.stringify(envCred).includes(envSecret), "secret_value must NEVER be returned");

    const oauthCred = await client.beta.vaults.credentials.create(vault.id, {
      auth: {
        type: "mcp_oauth",
        mcp_server_url: "https://mcp.example.com/sse",
        access_token: `acc-${nonce}`,
        refresh: {
          client_id: "cid-1",
          refresh_token: `rt-${nonce}`,
          token_endpoint: "https://auth.example.com/token",
          token_endpoint_auth: { type: "client_secret_basic", client_secret: `cs-old-${nonce}` },
        },
      },
    });
    const rotOauth = await client.beta.vaults.credentials.update(oauthCred.id, {
      vault_id: vault.id,
      auth: {
        type: "mcp_oauth",
        refresh: {
          token_endpoint_auth: { type: "client_secret_basic", client_secret: `cs-new-${nonce}` },
        },
      },
    });
    assert.ok(!JSON.stringify(rotOauth).includes(`cs-new-${nonce}`), "rotated client_secret must not be returned");
    const oauthVal = await client.beta.vaults.credentials.mcpOAuthValidate(oauthCred.id, { vault_id: vault.id });
    assert.equal(oauthVal.type, "vault_credential_validation");

    // 4. Agent with custom skill + Session with mounted file & vault + Live KVM turn invoking bash AND SkillRead
    const agent = await client.beta.agents.create({
      name: `g6-agent-${nonce}`,
      model: modelAlias,
      system: "Read mounted files and skills when asked.",
      tools: [{ type: "agent_toolset_20260401", default_config: { enabled: true, permission_policy: { type: "always_allow" } } }],
      skills: [{ type: "custom", skill_id: createdSkill.id }],
    });
    assert.equal(agent.skills[0].version, "2");

    const env = await client.beta.environments.create({
      name: `g6-env-${nonce}`,
      config: { type: "cloud", networking: { type: "unrestricted" } },
    });

    const addedDynFile = await client.beta.files.upload({
      file: await toFile(Buffer.from(`dyn-added-${nonce}`, "utf8"), "dyn.txt", { type: "text/plain" }),
    });

    const session = await client.beta.sessions.create({
      agent: agent.id,
      environment_id: env.id,
      title: `G6 Live Session ${nonce}`,
      resources: [{ type: "file", file_id: uploaded.id, mount_path: "/mnt/session/uploads/sub/brief.txt" }],
      vault_ids: [vault.id],
    });
    assert.equal(session.resources.length, 1);
    assert.deepEqual(session.vault_ids, [vault.id]);

    const addedRes = await client.beta.sessions.resources.add(session.id, { type: "file", file_id: addedDynFile.id });
    assert.equal(addedRes.mount_path, `/mnt/session/uploads/${addedDynFile.id}`);
    const resList = await client.beta.sessions.resources.list(session.id, { limit: 1 });
    assert.equal(resList.data.length, 1);
    const delRes = await client.beta.sessions.resources.delete(addedRes.id, { session_id: session.id });
    assert.equal(delRes.type, "session_resource_deleted");

    // Live KVM turn: must mount brief.txt AND deliver V2 custom skill via runner.skills.getSkills!
    const turnEvents = await runTurn(client, session.id, [
      { type: "user.message", content: [{ type: "text", text: "Read mounted brief and load custom skill" }] },
    ]);
    const agentTexts = turnEvents.filter((e) => e.type === "agent.message").map((e) => textOf(e.content)).join("\n");
    assert.ok(agentTexts.includes(`mounted-file-payload-${nonce}`), `missing mounted file output: ${agentTexts}`);
    assert.ok(agentTexts.includes("Run strict V2 checks."), `missing live SkillRead output: ${agentTexts}`);
    assert.ok(
      llm.capturedSystems.some((s) => s.includes(skillSlug) && s.includes("V2 custom skill for G6")),
      `expected custom skill catalog injected in system prompt`,
    );

    if (process.env.G6_REPORT_JSON) {
      fs.writeFileSync(process.env.G6_REPORT_JSON, JSON.stringify({
        skill_id: createdSkill.id,
        file_id: uploaded.id,
        vault_id: vault.id,
        agent_id: agent.id,
        session_id: session.id,
        mounted_file_verified: true,
        live_skill_read_verified: true,
      }, null, 2));
    }
    console.log("G6 SDK + KVM Live MicroSandbox Acceptance PASSED:", {
      skill_id: createdSkill.id,
      file_id: uploaded.id,
      vault_id: vault.id,
      session_id: session.id,
    });
  } finally {
    await new Promise((r) => llm.server.close(r));
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
