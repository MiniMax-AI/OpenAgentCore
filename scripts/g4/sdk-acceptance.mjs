import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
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
  return json;
}

function textFromEvent(ev) {
  if (!ev || !Array.isArray(ev.content)) return "";
  return ev.content.map((b) => (b && b.type === "text" ? String(b.text ?? "") : "")).join("");
}

async function runTurn(client, sessionId, events, options = {}) {
  const timeoutMs = options.timeoutMs ?? 60_000;
  const stream = await client.beta.sessions.events.stream(sessionId);
  const seen = [];
  const timer = setTimeout(() => stream.controller.abort(), timeoutMs);
  try {
    await client.beta.sessions.events.send(sessionId, { events });
    let sawRunning = false;
    for await (const raw of stream) {
      seen.push(raw);
      if (options.until?.(raw, seen)) break;
      if (raw.type === "session.status_running") sawRunning = true;
      if (raw.type === "session.status_idle" && sawRunning) break;
    }
  } finally {
    clearTimeout(timer);
    stream.controller.abort();
  }
  assert.ok(
    seen.some((e) => e.type === "session.status_idle") || options.until,
    `turn timed out without session.status_idle (saw: ${seen.map((e) => e.type).join(", ")})`,
  );
  return seen;
}

export async function provisionClient(baseUrl, modelCfg) {
  const nonce = randomBytes(4).toString("hex");
  const signup = await httpJson(`${baseUrl}/console/signup`, {
    method: "POST",
    body: { email: `g4-${nonce}@example.test`, password: `pw-${nonce}-1234` },
  });
  const keyResp = await httpJson(`${baseUrl}/console/api_keys`, {
    method: "POST",
    headers: { authorization: `Bearer ${signup.token}` },
    body: { name: `g4-${nonce}` },
  });
  const apiKey = keyResp.api_key ?? keyResp.plain_key;
  assert.ok(apiKey, "expected api_key from /console/api_keys");

  await httpJson(`${baseUrl}/v1/model_configs`, {
    method: "POST",
    headers: { "x-api-key": apiKey },
    body: modelCfg,
  });

  const Anthropic = await loadAnthropic();
  const client = new Anthropic({
    apiKey,
    baseURL: `${baseUrl}/cma`,
    maxRetries: 1,
    timeout: 60_000,
  });
  return { client, apiKey, groupId: signup.user.group_id };
}

async function main() {
  const baseUrl = (process.env.OAC_BASE_URL ?? "http://127.0.0.1:18080").replace(/\/$/, "");
  const mode = process.env.MODE ?? "scripted";
  const nonce = randomBytes(4).toString("hex");
  const modelAlias = mode === "real" ? (process.env.MA_INFERENCE__DEFAULT_MODEL ?? "MiniMax-M2.5") : "scripted-sonnet";
  const modelCfg = mode === "real"
    ? {
        model_alias: modelAlias,
        provider_type: "anthropic-messages",
        upstream_model: modelAlias,
        base_url: process.env.MA_INFERENCE__BASE_URL,
        api_key: process.env.MA_INFERENCE__API_KEY,
        thinking_level: "low",
      }
    : {
        model_alias: modelAlias,
        provider_type: "anthropic-messages",
        upstream_model: modelAlias,
        base_url: process.env.SCRIPTED_LLM_URL,
        api_key: "sk-scripted",
      };

  const { client } = await provisionClient(baseUrl, modelCfg);
  const report = { mode, timings: {} };
  const timed = async (label, fn) => {
    const t0 = performance.now();
    const res = await fn();
    report.timings[label] = Math.round(performance.now() - t0);
    return res;
  };

  // 1. Agents CRUD (with official SDK string model & custom tool definition)
  const agent = await timed("agents.create", () =>
    client.beta.agents.create({
      name: `g4-agent-${nonce}`,
      model: modelAlias,
      system:
        "You are a terse verification assistant with bash access. Follow instructions literally, run bash once when requested, and report exact stdout.",
      tools: [
        { type: "agent_toolset_20260401" },
        ...(mode === "scripted"
          ? [
              {
                type: "custom",
                name: "lookup_metric",
                description: "Lookup a runtime metric value",
                input_schema: {
                  type: "object",
                  properties: { metric: { type: "string" } },
                  required: ["metric"],
                },
              },
            ]
          : []),
      ],
    }),
  );
  assert.ok(agent.id && agent.version === 1, "agent created v1");
  const fetchedAgent = await client.beta.agents.retrieve(agent.id);
  assert.equal(fetchedAgent.id, agent.id);
  const updatedAgent = await client.beta.agents.update(agent.id, {
    version: agent.version,
    description: `updated-${nonce}`,
  });
  assert.equal(updatedAgent.version, 2);
  let listedAgents = [];
  for await (const a of client.beta.agents.list({ limit: 50 })) {
    listedAgents.push(a.id);
  }
  assert.ok(listedAgents.includes(agent.id), "agent visible in beta.agents.list");

  // 2. Environments CRUD (limited networking verifies fail-closed network policy in MicroSandbox)
  const env = await timed("environments.create", () =>
    client.beta.environments.create({
      name: `g4-env-${nonce}`,
      config: { type: "cloud", networking: { type: "limited" } },
    }),
  );
  assert.ok(env.id, "environment created");
  const fetchedEnv = await client.beta.environments.retrieve(env.id);
  assert.equal(fetchedEnv.id, env.id);
  const envPage = await client.beta.environments.list({ limit: 50 });
  assert.ok(envPage.data.some((e) => e.id === env.id), "environment visible in beta.environments.list");

  // 3. Session create + retrieve
  const session = await timed("sessions.create", () =>
    client.beta.sessions.create({
      agent: agent.id,
      environment_id: env.id,
      title: `g4-${mode}-${nonce}`,
    }),
  );
  assert.equal(session.status, "idle");
  const sessRetrieved = await client.beta.sessions.retrieve(session.id);
  assert.equal(sessRetrieved.id, session.id);

  const marker = `G4_TOKEN_${nonce}`;
  // 4. Cold Turn 1: bash writes /workspace/g4_marker.txt
  const t1Events = await timed("turn1_cold_bash", () =>
    runTurn(
      client,
      session.id,
      [
        {
          type: "user.message",
          content: [
            {
              type: "text",
              text:
                mode === "scripted"
                  ? `Run this command with bash: \`echo ${marker} > /workspace/g4_marker.txt && uname -s && cat /workspace/g4_marker.txt\``
                  : `Use the bash tool once to run \`echo ${marker} > /workspace/g4_marker.txt && cat /workspace/g4_marker.txt\` and reply with the exact stdout token.`,
            },
          ],
        },
      ],
      { timeoutMs: 90_000 },
    ),
  );
  const t1ToolUseIdx = t1Events.findIndex((e) => e.type === "agent.tool_use" && e.name === "bash");
  const t1ToolResIdx = t1Events.findIndex((e, i) => i > t1ToolUseIdx && e.type === "agent.tool_result");
  const t1MsgIdx = t1Events.findIndex((e, i) => i > t1ToolResIdx && e.type === "agent.message");
  assert.ok(t1ToolUseIdx >= 0, `missing bash agent.tool_use in: ${JSON.stringify(t1Events)}`);
  assert.ok(t1ToolResIdx > t1ToolUseIdx, "missing agent.tool_result");
  assert.ok(t1MsgIdx > t1ToolResIdx, "missing agent.message after tool result");
  assert.match(textFromEvent(t1Events[t1ToolResIdx]), new RegExp(marker), "tool output missing marker");
  if (mode === "scripted") {
    assert.match(textFromEvent(t1Events[t1ToolResIdx]), /Linux/, "expected Linux guest uname -s");
  }

  // 5. Warm Turn 2: verify persistent /workspace survives across turns
  const t2Events = await timed("turn2_warm_bash", () =>
    runTurn(
      client,
      session.id,
      [
        {
          type: "user.message",
          content: [
            {
              type: "text",
              text:
                mode === "scripted"
                  ? "Run this command with bash: `cat /workspace/g4_marker.txt`"
                  : "Use the bash tool once to run `cat /workspace/g4_marker.txt` and reply with only the token you read.",
            },
          ],
        },
      ],
      { timeoutMs: 90_000 },
    ),
  );
  const t2Out = t2Events.map((e) => textFromEvent(e)).join(" ");
  assert.ok(t2Out.includes(marker), `warm turn 2 did not observe persisted workspace marker (${t2Out})`);

  if (mode === "scripted") {
    // 6. Events list + limit=2 pagination parity
    const fullList = [];
    for await (const ev of client.beta.sessions.events.list(session.id, { limit: 100 })) {
      fullList.push(ev);
    }
    const pagedList = [];
    let pages = 0;
    let page = await client.beta.sessions.events.list(session.id, { limit: 2 });
    for (;;) {
      pages += 1;
      pagedList.push(...page.data);
      if (!page.hasNextPage()) break;
      page = await page.getNextPage();
    }
    assert.ok(pages >= Math.ceil(fullList.length / 2), "expected multiple pages with limit=2");
    assert.deepEqual(
      pagedList.map((e) => e.id),
      fullList.map((e) => e.id),
      "paginated events mismatch full events.list",
    );

    // 7. Custom tool requires_action -> user.custom_tool_result
    const customTurn = await timed("turn3_custom_tool", () =>
      runTurn(client, session.id, [
        { type: "user.message", content: [{ type: "text", text: "[g4:custom]" }] },
      ]),
    );
    const customReq = customTurn.find((e) => e.type === "agent.custom_tool_use");
    assert.ok(customReq && customReq.id, "expected agent.custom_tool_use");
    assert.ok(
      customTurn.some(
        (e) =>
          e.type === "session.status_idle" &&
          e.stop_reason?.type === "requires_action" &&
          Array.isArray(e.stop_reason?.event_ids) &&
          e.stop_reason.event_ids.includes(customReq.id),
      ),
      "expected session.status_idle with stop_reason=requires_action referencing custom_tool_use id",
    );
    const customDone = await runTurn(client, session.id, [
      {
        type: "user.custom_tool_result",
        custom_tool_use_id: customReq.id,
        content: [{ type: "text", text: "p95=42ms" }],
      },
    ]);
    assert.ok(
      customDone.some((e) => textFromEvent(e).includes("p95=42ms")),
      "custom tool result continuation did not appear in agent.message",
    );

    // 8. Mid-turn user.interrupt aborts sleep 60 quickly
    let interruptedMs = 0;
    let interruptSendPromise = null;
    const intEvents = await timed("turn4_interrupt", () =>
      runTurn(
        client,
        session.id,
        [{ type: "user.message", content: [{ type: "text", text: "[g4:slow-bash]" }] }],
        {
          until(ev) {
            if (ev.type === "agent.tool_use" && !interruptedMs) {
              interruptedMs = performance.now();
              interruptSendPromise = client.beta.sessions.events.send(session.id, { events: [{ type: "user.interrupt" }] });
            }
            return interruptedMs > 0 && ev.type === "session.status_idle";
          },
        },
      ),
    );
    if (interruptSendPromise) await interruptSendPromise;
    assert.ok(interruptedMs > 0, "slow-bash never started before interrupt");
    assert.ok(
      intEvents.some((e) => e.type === "session.status_idle"),
      "turn4_interrupt must observe terminal session.status_idle",
    );
    const intLatency = Math.round(performance.now() - interruptedMs);
    report.timings.interrupt_to_idle_ms = intLatency;
    assert.ok(intLatency < 15_000, `interrupt took too long: ${intLatency} ms`);
    assert.ok(!intEvents.some((e) => (e.type === "agent.tool_result" || e.type === "agent.message") && textFromEvent(e).includes("interrupted-too-late")), "interrupted command should not complete");
  }

  // 9. Archive & delete session + archive agent
  const archived = await client.beta.sessions.archive(session.id);
  assert.ok(archived.archived_at, "expected archived_at set");
  await client.beta.sessions.delete(session.id);
  await client.beta.agents.archive(agent.id);

  console.log(JSON.stringify({ ok: true, ...report }, null, 2));
}

if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  await main();
}
