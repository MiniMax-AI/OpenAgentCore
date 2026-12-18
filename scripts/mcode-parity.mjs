// Parity check for moving an agent from the builtin engine to the mcode engine. It replays the
// same recorded tasks on two agents that differ only in harness.id, and reports what a client would
// see from each, side by side, so a person can confirm mcode loses nothing.
//
//   node scripts/mcode-parity.mjs export --session <id> --out tasks.json
//       Pull one session's user turns and agent config (via the oac CLI) into the tasks file.
//   node scripts/mcode-parity.mjs replay --tasks tasks.json --out report.md [--model-log m.jsonl]
//       Run each task on builtin and mcode and write the comparison report.
//
// Server and credentials come from OAC_API_URL and OAC_API_KEY (or --api-url / --api-key). export
// shells out to `oac`, honouring OAC_CONFIG_DIR. Nothing here runs a remote host; the operator runs
// it against the trial install after the release. The card fields are derived from the session
// events, not from the Feishu plugin's Go renderer (it is not importable from here); see
// DEPARTURES.
import fs from 'node:fs';
import { execFileSync } from 'node:child_process';

const args = parseArgs(process.argv.slice(2));
const mode = args._[0];
if (mode === 'export') await cmdExport(args);
else if (mode === 'replay') await cmdReplay(args);
else {
  process.stderr.write('usage: mcode-parity.mjs <export|replay> [flags]\n');
  process.exit(2);
}

function parseArgs(argv) {
  const out = { _: [] };
  for (let i = 0; i < argv.length; i += 1) {
    const a = argv[i];
    if (a.startsWith('--')) out[a.slice(2)] = argv[i + 1]?.startsWith('--') || i + 1 >= argv.length ? true : argv[(i += 1)];
    else out._.push(a);
  }
  return out;
}

function api() {
  const url = (process.env.OAC_API_URL || '').replace(/\/$/, '');
  const key = process.env.OAC_API_KEY || '';
  if (!url || !key) throw new Error('set OAC_API_URL and OAC_API_KEY');
  return async (method, path, body) => {
    const res = await fetch(url + path, {
      method,
      headers: { 'x-api-key': key, ...(body ? { 'content-type': 'application/json' } : {}) },
      ...(body ? { body: JSON.stringify(body) } : {}),
    });
    const text = await res.text();
    if (!res.ok) throw new Error(`${method} ${path}: ${res.status} ${text}`);
    return text ? JSON.parse(text) : {};
  };
}

// export: pull one source session into a task (its user turns and the agent's config).
async function cmdExport(a) {
  const session = a.session;
  const out = a.out || 'tasks.json';
  if (!session) throw new Error('export needs --session');
  const oac = (cmd) => JSON.parse(execFileSync('oac', [...cmd, '--json'], { encoding: 'utf8' }));
  const sess = oac(['sessions', 'retrieve', session]);
  const agent = oac(['agents', 'retrieve', String(sess.agent?.id ?? sess.agent)]);
  const envId = sess.environment_id;
  let networking = { type: 'unrestricted' };
  if (envId) {
    try { networking = oac(['environments', 'retrieve', String(envId)]).networking || networking; } catch { /* keep default */ }
  }
  const events = oac(['sessions', 'events', 'list', session, '--limit', '500', '--order', 'asc']);
  const messages = (events.data || [])
    .filter((e) => e.type === 'user.message')
    .map((e) => e.content);
  const task = {
    label: `session ${session}`,
    model: agent.model?.id ?? agent.model,
    system: agent.system,
    tools: agent.tools,
    skills: agent.skills,
    networking,
    messages,
  };
  const tasks = fs.existsSync(out) ? JSON.parse(fs.readFileSync(out, 'utf8')) : [];
  tasks.push(task);
  fs.writeFileSync(out, JSON.stringify(tasks, null, 2));
  process.stderr.write(`exported ${messages.length} turns from ${session} to ${out}\n`);
}

// replay: run each task on builtin and mcode, compare, and write the report.
async function cmdReplay(a) {
  const call = api();
  const tasks = JSON.parse(fs.readFileSync(a.tasks, 'utf8'));
  const modelLog = a['model-log'] ? readModelLog(a['model-log']) : null;
  const lines = ['# mcode vs builtin parity report', '', `tasks: ${tasks.length}`, ''];
  let diffs = 0;
  for (const [i, task] of tasks.entries()) {
    const builtin = await runTask(call, task, undefined);
    const mcode = await runTask(call, task, 'mcode');
    const cmp = compare(task, builtin, mcode, modelLog);
    diffs += cmp.unexpected;
    lines.push(...renderTask(i, task, builtin, mcode, cmp));
  }
  lines.push('', diffs === 0 ? '## Result: no unexpected differences' : `## Result: ${diffs} unexpected difference(s) to review`);
  fs.writeFileSync(a.out || 'report.md', lines.join('\n'));
  process.stderr.write(`wrote ${a.out || 'report.md'} (${diffs} unexpected)\n`);
}

// Run one task on one engine (undefined harness = builtin) and return its observations.
async function runTask(call, task, harnessId) {
  const model = task.model || process.env.OAC_PARITY_MODEL || 'default';
  const env = await call('POST', '/v1/environments', { name: 'parity', config: { type: 'cloud', networking: task.networking || { type: 'unrestricted' } } });
  const agentBody = {
    name: 'parity-' + (harnessId || 'builtin'),
    model,
    ...(task.system ? { system: task.system } : {}),
    // The toolset must be present for bash, web_fetch and a skill step to be offered.
    tools: task.tools || [{ type: 'agent_toolset_20260401' }],
    ...(task.skills ? { skills: task.skills } : {}),
    ...(harnessId ? { harness: { id: harnessId } } : {}),
  };
  const agent = await call('POST', '/v1/agents', agentBody);
  const messages = normalizeMessages(task.messages);
  const sid = (await call('POST', '/v1/sessions', { agent: agent.id, environment_id: env.id, initial_events: [{ type: 'user.message', content: messages[0] }] })).id;
  if (task.scripted === 'mid_tool') {
    // messages[0] holds a tool open; a message posted while it runs must join the running turn.
    await waitForRunningTool(call, sid);
    await call('POST', `/v1/sessions/${sid}/events`, { events: [{ type: 'user.message', content: messages[1] || [{ type: 'text', text: 'and now?' }] }] });
    await settle(call, sid);
  } else if (task.scripted === 'stop_bash') {
    await waitForRunningTool(call, sid);
    await call('POST', `/v1/sessions/${sid}/events`, { events: [{ type: 'user.interrupt' }] });
    await settle(call, sid);
  } else {
    await settle(call, sid);
    for (const m of messages.slice(1)) {
      await call('POST', `/v1/sessions/${sid}/events`, { events: [{ type: 'user.message', content: m }] });
      await settle(call, sid);
    }
  }
  const events = (await readEvents(call, sid)) || [];
  const usage = (await call('GET', `/v1/sessions/${sid}`)).usage || {};
  return { sid, events, usage, card: cardOf(events), idles: countIdle(events) };
}

async function readEvents(call, sid) {
  return (await call('GET', `/v1/sessions/${sid}/events?order=asc&limit=500`)).data;
}

// Wait until a tool call is running (a req: with no result yet), so a steering message or an
// interrupt lands while it holds the turn, not after it ends.
async function waitForRunningTool(call, sid, timeoutMs = 30000) {
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    const evs = (await readEvents(call, sid)) || [];
    const resolved = new Set(evs.filter((e) => e.type === 'agent.tool_result').map((e) => e.tool_use_id));
    if (evs.some((e) => e.type === 'agent.tool_use' && e.id && !resolved.has(e.id))) return;
    await new Promise((r) => setTimeout(r, 200));
  }
}

function normalizeMessages(messages) {
  return (messages || []).map((m) => (typeof m === 'string' ? [{ type: 'text', text: m }] : m));
}

async function settle(call, sid, timeoutMs = 120000) {
  const read = async () => ((await call('GET', `/v1/sessions/${sid}/events?order=asc&limit=500`)).data) || [];
  const before = countIdle(await read());
  const deadline = Date.now() + timeoutMs;
  while (Date.now() < deadline) {
    await new Promise((r) => setTimeout(r, 300));
    if (countIdle(await read()) > before) return;
  }
}

function countIdle(evs) {
  return evs.filter((e) => e.type === 'session.status_idle').length;
}

// The card a client would draw, derived from the session events (final state, ordered step names,
// failed steps, whether an answer and an error line are present).
function cardOf(events) {
  const steps = [];
  const failed = [];
  let answer = false;
  let error = false;
  let stop = '';
  const resultById = {};
  for (const e of events) {
    if (e.type === 'agent.tool_result' && e.tool_use_id) resultById[e.tool_use_id] = e.is_error === true;
  }
  for (const e of events) {
    if (e.type === 'agent.tool_use' && e.name) {
      steps.push(e.name);
      if (resultById[e.id]) failed.push(e.name);
    }
    if (e.type === 'agent.message' && Array.isArray(e.content) && e.content.some((b) => (b.text || '').trim())) answer = true;
    if (e.type === 'session.error') error = true;
    if (e.type === 'session.status_idle' && e.stop_reason?.type) stop = e.stop_reason.type;
  }
  return { steps, failed, answer, error, stop };
}

// Compare the two engines' observations across the dimensions below. mcode may add a
// `skill` step and may compact; everything else should match.
function compare(task, b, m, modelLog) {
  const notes = [];
  let unexpected = 0;
  const flag = (ok, msg) => { notes.push(`${ok ? 'OK ' : 'XX '} ${msg}`); if (!ok) unexpected += 1; };
  const expect = (cond, msg) => notes.push(`-- ${msg}: ${cond}`);

  // Card: both answer (or both error), and mcode's steps are builtin's plus maybe `skill`.
  flag(b.card.answer === m.card.answer || (b.card.error && m.card.error), `both produce an answer (builtin=${b.card.answer} mcode=${m.card.answer})`);
  const mSteps = m.card.steps.filter((s) => s !== 'skill');
  flag(sameStepMultiset(b.card.steps.filter((s) => s !== 'skill'), mSteps), `step names match aside from skill (builtin=${JSON.stringify(b.card.steps)} mcode=${JSON.stringify(m.card.steps)})`);
  flag(b.card.failed.length === m.card.failed.length, `failed-step count matches (builtin=${b.card.failed.length} mcode=${m.card.failed.length})`);

  // Final stop reason matches (mcode never surfaces max_tokens; /stop is interrupted on both).
  flag(b.card.stop === m.card.stop, `final stop reason matches (builtin=${b.card.stop} mcode=${m.card.stop})`);

  // Usage: nonzero tokens on both; and equal to the model log's sum when a log is given.
  flag((b.usage.input_tokens || 0) > 0 && (m.usage.input_tokens || 0) > 0, `token usage is nonzero (builtin=${b.usage.input_tokens} mcode=${m.usage.input_tokens})`);
  if (modelLog) expect(modelLog.reduce((n, r) => n + (r.usage?.input_tokens || 0), 0), 'model-log input-token sum (compare against usage totals)');

  // web_fetch outcomes: the same number of requests counted on both.
  flag((b.usage.web_fetch_requests || 0) === (m.usage.web_fetch_requests || 0), `web_fetch_requests match (builtin=${b.usage.web_fetch_requests || 0} mcode=${m.usage.web_fetch_requests || 0})`);

  // A mid-run message joins the one running turn: the same (one extra) idle on both.
  if (task.scripted === 'mid_tool') flag(b.idles === m.idles, `mid-run message answered in one turn (builtin idles=${b.idles} mcode idles=${m.idles})`);

  // Observed differences a person reads in the card pairs: thinking, images, the skill body reaching
  // the model, compaction, and the counters the owner decides from.
  expect(hasType(m.events, 'agent.thinking'), 'mcode agent.thinking present');
  expect(firstRequestImages(m.events), 'mcode image blocks on the first user record');
  expect(skillBodyReached(m.events), 'mcode skill body reached the model (tool result)');
  expect(countType(m.events, 'agent.thread_context_compacted'), 'mcode compactions');
  // How often the model reached for a tool the adapter refuses; a nonzero count says a revisit is
  // worth it. A refused call leaves the refusal as the tool result, with no agent.tool_use.
  expect(countDisclosureCalls(m.events), 'mcode tool_search/mcp_invoke calls refused');
  // Failed reads of the attachment reminder's path (an image the core did not inline); if common,
  // revisit by storing the image as a session file.
  expect(countReminderPathReadErrors(m.events), 'mcode failed reads of the reminder path');
  // mcode ends a max_tokens turn end_turn, so a max_tokens stop is not visible in events (the
  // model-request log would show it). See DEPARTURES.
  expect('not observable in events', 'mcode max_tokens stops');
  return { notes, unexpected };
}

function sameStepMultiset(a, b) {
  const s = (x) => x.slice().sort().join(',');
  return s(a) === s(b);
}
function hasType(evs, t) { return evs.some((e) => e.type === t); }
function countType(evs, t) { return evs.filter((e) => e.type === t).length; }
// A refused disclosure tool leaves its refusal as the tool result (no agent.tool_use), so count
// tool results whose text is the adapter's refusal for tool_search or mcp_invoke.
function countDisclosureCalls(evs) {
  return evs.filter((e) => e.type === 'agent.tool_result' && Array.isArray(e.content) && e.content.some((b) => /(tool_search|mcp_invoke) is not available/.test(b.text || ''))).length;
}
// Failed read tool calls whose path looks like an attachment reminder's name (<seq>-<k>.<ext>).
function countReminderPathReadErrors(evs) {
  const errored = new Set(evs.filter((e) => e.type === 'agent.tool_result' && e.is_error === true).map((e) => e.tool_use_id));
  return evs.filter((e) => {
    if (e.type !== 'agent.tool_use' || e.name !== 'read' || !errored.has(e.id)) return false;
    const path = e.input?.file_path || e.input?.path || '';
    return /(^|\/)\d+-\d+\.[a-z0-9]+$/i.test(path);
  }).length;
}
function firstRequestImages(evs) {
  const u = evs.find((e) => e.type === 'user.message');
  return Array.isArray(u?.content) ? u.content.filter((b) => b?.type === 'image').length : 0;
}
function skillBodyReached(evs) {
  return evs.some((e) => e.type === 'agent.tool_result' && Array.isArray(e.content) && e.content.some((b) => /Location: \/mnt\/session\/skills\//.test(b.text || '')));
}

function renderTask(i, task, b, m, cmp) {
  return [
    `## Task ${i + 1}: ${task.label || '(unlabeled)'}`,
    '',
    '| | builtin | mcode |',
    '|---|---|---|',
    `| final stop | ${b.card.stop} | ${m.card.stop} |`,
    `| steps | ${b.card.steps.join(', ') || '(none)'} | ${m.card.steps.join(', ') || '(none)'} |`,
    `| failed steps | ${b.card.failed.join(', ') || '(none)'} | ${m.card.failed.join(', ') || '(none)'} |`,
    `| answer / error | ${b.card.answer}/${b.card.error} | ${m.card.answer}/${m.card.error} |`,
    `| input tokens | ${b.usage.input_tokens || 0} | ${m.usage.input_tokens || 0} |`,
    `| builtin sid / mcode sid | ${b.sid} | ${m.sid} |`,
    '',
    ...cmp.notes.map((n) => `- ${n}`),
    '',
  ];
}

function readModelLog(path) {
  return fs.readFileSync(path, 'utf8').trim().split('\n').filter(Boolean).map((l) => {
    try { return JSON.parse(l); } catch { return {}; }
  });
}
