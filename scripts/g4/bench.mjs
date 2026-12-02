import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import path from "node:path";
import { pathToFileURL } from "node:url";

async function loadAnthropic() {
  const sdkPath = process.env.ANTHROPIC_SDK_PATH;
  if (sdkPath) {
    const entry = sdkPath.endsWith(".mjs") || sdkPath.endsWith(".js") ? sdkPath : path.join(sdkPath, "index.mjs");
    return (await import(pathToFileURL(entry).href)).default;
  }
  return (await import("@anthropic-ai/sdk")).default;
}

async function httpJson(url, opts = {}) {
  const res = await fetch(url, {
    method: opts.method ?? "GET",
    headers: { "content-type": "application/json", ...(opts.headers ?? {}) },
    ...(opts.body ? { body: JSON.stringify(opts.body) } : {}),
  });
  const txt = await res.text();
  if (!res.ok) throw new Error(`HTTP ${res.status} ${url}: ${txt}`);
  return JSON.parse(txt);
}

function percentileRaw(values, p) {
  if (!values.length) return 0;
  const sorted = [...values].sort((a, b) => a - b);
  const idx = Math.min(sorted.length - 1, Math.max(0, Math.ceil((p / 100) * sorted.length) - 1));
  return sorted[idx];
}

function percentile(values, p) {
  return Math.round(percentileRaw(values, p));
}

function summarize(values) {
  const raw50 = percentileRaw(values, 50);
  const raw95 = percentileRaw(values, 95);
  return {
    n: values.length,
    min: Math.round(Math.min(...values)),
    p50: Math.round(raw50),
    p95: Math.round(raw95),
    p50_raw: Number(raw50.toFixed(3)),
    p95_raw: Number(raw95.toFixed(3)),
    max: Math.round(Math.max(...values)),
  };
}

async function makeClient(target, scriptedLlmUrl) {
  const Anthropic = await loadAnthropic();
  if (target.type === "mma") {
    return new Anthropic({
      apiKey: target.apiKey,
      baseURL: `${target.baseUrl}/cma`,
      maxRetries: 1,
      timeout: 120_000,
    });
  }
  const nonce = randomBytes(4).toString("hex");
  const signup = await httpJson(`${target.baseUrl}/console/signup`, {
    method: "POST",
    body: { email: `bench-${nonce}@example.test`, password: `pw-${nonce}-1234` },
  });
  const keyResp = await httpJson(`${target.baseUrl}/console/api_keys`, {
    method: "POST",
    headers: { authorization: `Bearer ${signup.token}` },
    body: { name: `bench-${nonce}` },
  });
  const apiKey = keyResp.api_key;
  await httpJson(`${target.baseUrl}/v1/model_configs`, {
    method: "POST",
    headers: { "x-api-key": apiKey },
    body: {
      model_alias: "scripted-sonnet",
      provider_type: "anthropic-messages",
      upstream_model: "scripted-sonnet",
      base_url: scriptedLlmUrl,
      api_key: "sk-scripted",
    },
  });
  return new Anthropic({
    apiKey,
    baseURL: `${target.baseUrl}/cma`,
    maxRetries: 1,
    timeout: 120_000,
  });
}

async function runTurn(client, sessionId, text, timeoutMs = 60_000) {
  const t0 = performance.now();
  const stream = await client.beta.sessions.events.stream(sessionId);
  const timer = setTimeout(() => stream.controller.abort(), timeoutMs);
  const seenTypes = [];
  let idleSeen = false;
  try {
    await client.beta.sessions.events.send(sessionId, {
      events: [{ type: "user.message", content: [{ type: "text", text }] }],
    });
    let running = false;
    try {
      for await (const ev of stream) {
        seenTypes.push(`${ev.type}(${ev.id ?? ""})`);
        if (ev.type === "session.error") {
          throw new Error(`turn emitted session.error on sid=${sessionId} text=${text}: ${JSON.stringify(ev)}`);
        }
        if (ev.type === "session.status_running") running = true;
        if (ev.type === "session.status_idle" && ev.stop_reason?.type === "retries_exhausted") {
          throw new Error(`turn settled with retries_exhausted on sid=${sessionId} text=${text}: ${JSON.stringify(ev)}`);
        }
        if (ev.type === "session.status_idle" && running) {
          idleSeen = true;
          break;
        }
      }
    } catch (err) {
      if (err?.name !== "AbortError") throw err;
    }
  } finally {
    clearTimeout(timer);
    stream.controller.abort();
  }
  if (!idleSeen) {
    const s = await client.beta.sessions.retrieve(sessionId).catch(() => null);
    const tail = await client.beta.sessions.events.list(sessionId, { limit: 10, order: "desc" }).catch(() => null);
    console.error(`[bench stall] sid=${sessionId} text=${text} streamed=${seenTypes.join(",")} sessionStatus=${s?.status} tail=${JSON.stringify(tail?.data?.map((e) => ({ id: e.id, type: e.type, stop_reason: e.stop_reason, error: e.error })))}`);
    assert.ok(idleSeen, `session ${sessionId} did not settle to idle`);
  }
  return performance.now() - t0;
}

async function benchTarget(name, target, scriptedLlmUrl, opts = {}) {
  const client = await makeClient(target, scriptedLlmUrl);
  const agent = await client.beta.agents.create({
    name: `bench-agent-${name}`,
    model: "scripted-sonnet",
    system: "Run bash command.",
    tools: [{ type: "agent_toolset_20260401" }],
  });
  const env = await client.beta.environments.create({
    name: `bench-env-${name}`,
    config: { type: "cloud", networking: { type: "limited" } },
  });

  // 0. Symmetric compact unmeasured JIT/cache warmup session for both OAC Go and MMA
  const warmSess = await client.beta.sessions.create({
    agent: agent.id,
    environment_id: env.id,
    title: `bench-warmup-${name}`,
  });
  try {
    await runTurn(client, warmSess.id, "[g4:bench-bash:echo warmup_jit]");
    for (let i = 0; i < 5; i += 1) {
      await runTurn(client, warmSess.id, `[g4:bench-bash:echo warmup_b_${i}]`);
    }
    for (let i = 0; i < 5; i += 1) {
      await runTurn(client, warmSess.id, `[g4:bench-plain:w_${i}]`);
    }
  } finally {
    await client.beta.sessions.delete(warmSess.id).catch(() => {});
  }

  // 1a. Single Session warm plain: 20 plain turns on a clean session before multi-VM teardown sweeps
  const singleColdSamples = [];
  const singleWarmBash = [];
  const singleWarmPlain = [];
  const plainSess = await client.beta.sessions.create({
    agent: agent.id,
    environment_id: env.id,
    title: `bench-single-plain-${name}`,
  });
  try {
    for (let i = 0; i < 20; i += 1) {
      singleWarmPlain.push(await runTurn(client, plainSess.id, `[g4:bench-plain:${i}]`));
    }
  } finally {
    await client.beta.sessions.delete(plainSess.id).catch(() => {});
  }

  // 1b. Single Session cold + warm bash: 5 fresh cold bash sessions (P50) + 10 warm bash on the 5th warm session
  for (let c = 0; c < 5; c += 1) {
    const singleSess = await client.beta.sessions.create({
      agent: agent.id,
      environment_id: env.id,
      title: `bench-single-${name}-${c}`,
    });
    try {
      singleColdSamples.push(await runTurn(client, singleSess.id, `[g4:bench-bash:echo cold_single_${c}]`));
      if (c === 4) {
        for (let i = 0; i < 10; i += 1) {
          singleWarmBash.push(await runTurn(client, singleSess.id, `[g4:bench-bash:echo warm_${i}]`));
        }
      }
    } finally {
      await client.beta.sessions.delete(singleSess.id).catch(() => {});
    }
  }
  const singleColdSummary = summarize(singleColdSamples);
  console.error(`[bench:${name}] single done coldP50=${singleColdSummary.p50}ms (samples=${singleColdSamples.map((x) => Math.round(x)).join(",")}) warmBashP50=${percentile(singleWarmBash, 50)}ms warmPlainP50=${percentile(singleWarmPlain, 50)}ms`);

  // 2. 10 Concurrent Sessions: each 1 cold bash + 5 warm bash
  const concSessions = await Promise.all(
    Array.from({ length: 10 }, (_, idx) =>
      client.beta.sessions.create({
        agent: agent.id,
        environment_id: env.id,
        title: `bench-conc-${name}-${idx}`,
      }),
    ),
  );
  const concCold = [];
  const concWarm = [];
  try {
    await Promise.all(
      concSessions.map(async (s, idx) => {
        concCold.push(await runTurn(client, s.id, `[g4:bench-bash:echo cold_c_${idx}]`));
        for (let r = 0; r < 5; r += 1) {
          concWarm.push(await runTurn(client, s.id, `[g4:bench-bash:echo warm_c_${idx}_${r}]`));
        }
      }),
    );
  } finally {
    await Promise.all(concSessions.map((s) => client.beta.sessions.delete(s.id).catch(() => {})));
  }
  console.error(`[bench:${name}] conc10 done coldP50=${percentile(concCold, 50)}ms coldP95=${percentile(concCold, 95)}ms warmP50=${percentile(concWarm, 50)}ms warmP95=${percentile(concWarm, 95)}ms`);

  // 3. 200-Turn Long Session (OAC Go only or when requested)
  let longSession = null;
  if (opts.runLong200) {
    const longSess = await client.beta.sessions.create({
      agent: agent.id,
      environment_id: env.id,
      title: `bench-200-${name}`,
    });
    const turns = [];
    const plainTurns = [];
    // Warm up VM once outside turns 1..200 so both ends measure steady-state turns.
    try {
      await runTurn(client, longSess.id, "[g4:bench-bash:echo warmup_long]");
      for (let t = 0; t < 200; t += 1) {
        const isBash = t % 10 === 0;
        const msg = isBash ? `[g4:bench-bash:echo long_${t}]` : `[g4:bench-plain:${t}]`;
        const ms = await runTurn(client, longSess.id, msg);
        turns.push(ms);
        if (!isBash) plainTurns.push(ms);
        if ((t + 1) % 25 === 0) {
          console.error(`[bench:${name}] long200 progress ${t + 1}/200 last=${Math.round(ms)}ms first10P95=${percentile(turns.slice(0, 10), 95)}ms recent10P95=${percentile(turns.slice(-10), 95)}ms`);
        }
        // Small gap strictly outside runTurn() timing so unpatched baseline servers avoid the rapid post-idle race.
        await new Promise((r) => setTimeout(r, 30));
      }
    } finally {
      await client.beta.sessions.delete(longSess.id).catch(() => {});
    }
    const first10 = turns.slice(0, 10);
    const last10 = turns.slice(190, 200);
    const first9Plain = plainTurns.slice(0, 9);
    const last9Plain = plainTurns.slice(-9);
    longSession = {
      all_200: summarize(turns),
      first_10: summarize(first10),
      last_10: summarize(last10),
      first_9_plain: summarize(first9Plain),
      last_9_plain: summarize(last9Plain),
      ratio_last10_p95_vs_first10_p95: Number((percentile(last10, 95) / Math.max(1, percentile(first10, 95))).toFixed(3)),
      ratio_last9_plain_p95_vs_first9_plain_p95: Number((percentile(last9Plain, 95) / Math.max(1, percentile(first9Plain, 95))).toFixed(3)),
    };
  }

  await client.beta.agents.archive(agent.id).catch(() => {});
  return {
    single_session: {
      cold_bash_ms: singleColdSummary.p50,
      cold_bash_raw_ms: singleColdSummary.p50_raw,
      cold_bash: singleColdSummary,
      warm_bash: summarize(singleWarmBash),
      warm_plain: summarize(singleWarmPlain),
    },
    concurrent_10: {
      cold_bash: summarize(concCold),
      warm_bash: summarize(concWarm),
    },
    ...(longSession ? { long_200_turns: longSession } : {}),
  };
}

async function main() {
  const mode = process.env.BENCH_TARGET; // "oac" | "mma" | "compare"
  const scriptedLlmUrl = process.env.SCRIPTED_LLM_URL;
  if (mode === "oac") {
    const res = await benchTarget(
      "oac",
      { type: "oac", baseUrl: process.env.OAC_BASE_URL },
      scriptedLlmUrl,
      { runLong200: true },
    );
    console.log(JSON.stringify(res));
    return;
  }
  if (mode === "mma") {
    const res = await benchTarget(
      "mma",
      { type: "mma", baseUrl: process.env.MMA_BASE_URL, apiKey: process.env.MMA_API_KEY },
      scriptedLlmUrl,
      { runLong200: true },
    );
    console.log(JSON.stringify(res));
    return;
  }
  if (mode === "compare") {
    const fs = await import("node:fs");
    const oac = JSON.parse(fs.readFileSync(process.env.OAC_BENCH_JSON, "utf8"));
    const mma = JSON.parse(fs.readFileSync(process.env.MMA_BENCH_JSON, "utf8"));
    const checks = [
      {
        name: "single.cold_bash_ms",
        oac: oac.single_session.cold_bash_raw_ms ?? oac.single_session.cold_bash_ms,
        mma: mma.single_session.cold_bash_raw_ms ?? mma.single_session.cold_bash_ms,
        limit: 1.10,
      },
      {
        name: "single.warm_bash.p50",
        oac: oac.single_session.warm_bash.p50_raw ?? oac.single_session.warm_bash.p50,
        mma: mma.single_session.warm_bash.p50_raw ?? mma.single_session.warm_bash.p50,
        limit: 1.10,
      },
      {
        name: "single.warm_bash.p95",
        oac: oac.single_session.warm_bash.p95_raw ?? oac.single_session.warm_bash.p95,
        mma: mma.single_session.warm_bash.p95_raw ?? mma.single_session.warm_bash.p95,
        limit: 1.10,
      },
      {
        name: "single.warm_plain.p50",
        oac: oac.single_session.warm_plain.p50_raw ?? oac.single_session.warm_plain.p50,
        mma: mma.single_session.warm_plain.p50_raw ?? mma.single_session.warm_plain.p50,
        limit: 1.10,
      },
      {
        name: "single.warm_plain.p95",
        oac: oac.single_session.warm_plain.p95_raw ?? oac.single_session.warm_plain.p95,
        mma: mma.single_session.warm_plain.p95_raw ?? mma.single_session.warm_plain.p95,
        limit: 1.10,
      },
      {
        name: "conc10.cold_bash.p50",
        oac: oac.concurrent_10.cold_bash.p50_raw ?? oac.concurrent_10.cold_bash.p50,
        mma: mma.concurrent_10.cold_bash.p50_raw ?? mma.concurrent_10.cold_bash.p50,
        limit: 1.10,
      },
      {
        name: "conc10.cold_bash.p95",
        oac: oac.concurrent_10.cold_bash.p95_raw ?? oac.concurrent_10.cold_bash.p95,
        mma: mma.concurrent_10.cold_bash.p95_raw ?? mma.concurrent_10.cold_bash.p95,
        limit: 1.10,
      },
      {
        name: "conc10.warm_bash.p50",
        oac: oac.concurrent_10.warm_bash.p50_raw ?? oac.concurrent_10.warm_bash.p50,
        mma: mma.concurrent_10.warm_bash.p50_raw ?? mma.concurrent_10.warm_bash.p50,
        limit: 1.10,
      },
      {
        name: "conc10.warm_bash.p95",
        oac: oac.concurrent_10.warm_bash.p95_raw ?? oac.concurrent_10.warm_bash.p95,
        mma: mma.concurrent_10.warm_bash.p95_raw ?? mma.concurrent_10.warm_bash.p95,
        limit: 1.10,
      },
      {
        name: "long200.all_200.p50",
        oac: oac.long_200_turns.all_200.p50_raw ?? oac.long_200_turns.all_200.p50,
        mma: mma.long_200_turns.all_200.p50_raw ?? mma.long_200_turns.all_200.p50,
        limit: 1.10,
      },
      {
        name: "long200.all_200.p95",
        oac: oac.long_200_turns.all_200.p95_raw ?? oac.long_200_turns.all_200.p95,
        mma: mma.long_200_turns.all_200.p95_raw ?? mma.long_200_turns.all_200.p95,
        limit: 1.10,
      },
      {
        name: "long200.degradation_ratio",
        oac: oac.long_200_turns.ratio_last10_p95_vs_first10_p95,
        mma: mma.long_200_turns.ratio_last10_p95_vs_first10_p95,
        limit: 1.10,
        isRatio: true,
      },
    ];
    let failed = 0;
    const rows = checks.map((c) => {
      const ratio = Number((c.oac / Math.max(0.001, c.mma)).toFixed(3));
      const pass = ratio <= c.limit;
      if (!pass) failed += 1;
      return {
        metric: c.name,
        ...(c.isRatio
          ? { oac_value: c.oac, baseline_value: c.mma }
          : { oac_ms: Math.round(c.oac), baseline_ms: Math.round(c.mma) }),
        baseline: "mma",
        ratio,
        max_ratio: c.limit,
        pass,
      };
    });
    const long200_self_ratios = {
      oac_last10_vs_first10: oac.long_200_turns.ratio_last10_p95_vs_first10_p95,
      mma_last10_vs_first10: mma.long_200_turns.ratio_last10_p95_vs_first10_p95,
      oac_last9_plain_vs_first9_plain: oac.long_200_turns.ratio_last9_plain_p95_vs_first9_plain_p95,
      mma_last9_plain_vs_first9_plain: mma.long_200_turns.ratio_last9_plain_p95_vs_first9_plain_p95,
    };
    console.log(JSON.stringify({ ok: failed === 0, failed, gates: rows, long200_self_ratios, oac, mma }, null, 2));
    if (failed > 0) process.exit(1);
    return;
  }
  throw new Error(`unknown BENCH_TARGET=${mode}`);
}

await main();
