import { test } from 'node:test';
import assert from 'node:assert/strict';
import { setImmediate } from 'node:timers/promises';
import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';
import { callableRefs, resolveCallables, taskAgent, taskDescription, createTaskPorts, createTaskTools, statusOf, recordChildCompletions, createBackgroundReminders } from '../adapter/subagents.mjs';
import { buildRunScope } from '../adapter/scope.mjs';
import { createPermissions } from '../adapter/permissions.mjs';
import { newDrive } from '../adapter/drive.mjs';
import { createOpsCompute } from '../adapter/compute.mjs';
import { createRunnerPorts } from '../adapter/runner-ports.mjs';

const coreEntry = join(dirname(fileURLToPath(import.meta.url)), '..', 'core', 'harness.mjs');

test('a child thread never gets task, task_append, todowrite or ask_user, whatever offers them', async () => {
  const H = await import(coreEntry);
  const offered = ['read', 'bash', 'task', 'task_append', 'task_output', 'todowrite', 'ask_user', 'web_fetch'];
  const agent = { tools: offered.map((name) => ({ type: 'custom', name })) };
  const child = await offeredTools(H, 'sthr_x', agent);
  assert.deepEqual(child.names.filter((n) => offered.includes(n)), ['read', 'bash', 'task_output', 'web_fetch']);
  const main = await offeredTools(H, 'main', agent);
  assert.deepEqual(main.names.filter((n) => offered.includes(n)), offered);
});

async function offeredTools(H, threadId, agent) {
  const drive = newDrive({ scope_id: 's', session_id: 'sess', thread_id: threadId });
  drive.ports = {
    session: { getNetworking: async () => ({ type: 'unrestricted' }) },
    agents: { getAgent: async ({ id }) => ({ name: id, model: { id: 'm1' } }) },
  };
  drive.H = H;
  const scope = buildRunScope({ H, drive, agent, historyProvider: {}, facade: {}, compute: createOpsCompute(drive, 'unrestricted'), ledger: {} });
  const { tools } = await scope.host.tools.contribute({});
  const catalog = H.buildLocalTurnToolCatalog({
    sessionId: 'sess', sources: H.withUserQuestionTools(tools), skillReceipts: H.createSkillReceiptStore(),
    llmModel: { provider: 'anthropic', id: 'm', contextWindow: 200000 },
  });
  return { drive, names: catalog.tools.map((t) => t.def.name) };
}

test('legacy per-tool policies keep the same enabled catalog and tool source in bypass mode', async () => {
  const H = await import(coreEntry);
  const selected = ['read', 'bash', 'ask_user', 'web_fetch', 'tool_search'];
  for (const type of ['always_allow', 'always_ask']) {
    const configs = [...selected, 'task', 'todowrite'].map((name) => ({ name, permission_policy: { type } }));
    configs.push({ name: 'write', permission_policy: { type }, enabled: false });
    const agent = { tools: [
      { type: 'agent_toolset_20260401', default_config: { enabled: false }, configs },
      { type: 'custom', name: 'bash' },
    ] };
    const { drive, names } = await offeredTools(H, 'main', agent);
    const { decisions } = createPermissions(drive, agent);
    assert.equal(drive.answeredBy.has('bash'), false);
    for (const toolName of selected) {
      assert.ok(names.includes(toolName), toolName);
      assert.equal((await decisions.check({ toolName })).behavior, 'allow');
    }
    assert.ok(!names.some((name) => ['write', 'task', 'todowrite'].includes(name)));
  }
});

test('the standard main thread has the native todo list in bypass mode', async () => {
  const H = await import(coreEntry);
  const set = { type: 'agent_toolset_20260401', default_config: { permission_policy: { type: 'always_ask' } } };
  const agent = { tools: [set] };
  const main = await offeredTools(H, 'main', agent);
  assert.ok(main.names.includes('todowrite'));
  assert.equal((await createPermissions(main.drive, agent).decisions.check({ toolName: 'todowrite' })).behavior, 'allow');
  assert.ok(!(await offeredTools(H, 'sthr_x', agent)).names.includes('todowrite'));
  for (const tools of [[], [{ ...set, configs: [{ name: 'todowrite', enabled: false }] }]]) {
    assert.ok(!(await offeredTools(H, 'main', { tools })).names.includes('todowrite'));
  }
  const only = { name: 'todowrite', permission_policy: { type: 'always_allow' } };
  const limited = { ...set, default_config: { enabled: false }, configs: [only] };
  assert.ok(!(await offeredTools(H, 'main', { tools: [limited] })).names.includes('todowrite'));
  assert.ok((await offeredTools(H, 'main', { tools: [{ ...limited, configs: [{ ...only, enabled: true }] }] })).names.includes('todowrite'));
  const custom = { tools: [set, { type: 'custom', name: 'todowrite' }] };
  const { drive, names } = await offeredTools(H, 'main', custom);
  assert.equal(names.filter((n) => n === 'todowrite').length, 1);
  assert.equal(drive.answeredBy.get('todowrite'), 'caller');
});

test("a child thread never gets the core's ask_user, which the main thread gets from the toolset without being asked", async () => {
  const H = await import(coreEntry);
  const agent = { name: 'lead', tools: [{ type: 'agent_toolset_20260401', default_config: { permission_policy: { type: 'always_ask' } } }] };
  const main = await offeredTools(H, 'main', agent);
  assert.ok(main.names.includes('ask_user'), `main offers ${main.names}`);
  assert.equal((await createPermissions(main.drive, agent).decisions.check({ toolName: 'ask_user' })).behavior, 'allow');
  assert.equal((await createPermissions(main.drive, agent).decisions.check({ toolName: 'bash' })).behavior, 'allow');
  const child = await offeredTools(H, 'sthr_x', agent);
  assert.ok(child.names.includes('bash') && !child.names.includes('ask_user'), `child offers ${child.names}`);
  const off = await offeredTools(H, 'main', { name: 'lead', tools: [{ type: 'agent_toolset_20260401', configs: [{ name: 'ask_user', enabled: false }] }] });
  assert.ok(!off.names.includes('ask_user'), 'the toolset turns it off');
});

test('custom names cannot replace an active built-in or a gateway', async () => {
  const H = await import(coreEntry);
  const type = 'agent_toolset_20260401';
  const set = { type, default_config: { permission_policy: { type: 'always_ask' } } };
  const custom = (name) => ({ type: 'custom', name });
  const agent = { tools: [set, custom('bash'), custom('WRITE')] };
  const { drive } = await offeredTools(H, 'main', agent);
  for (const name of ['bash', 'write']) {
    assert.ok(!drive.answeredBy.has(name));
  }
  const gateways = await offeredTools(H, 'main', { tools: [set, custom('tool_search'), custom('mcp_invoke')] });
  for (const name of ['tool_search', 'mcp_invoke']) {
    assert.equal(gateways.names.filter((n) => n === name).length, 1);
    assert.ok(!gateways.drive.answeredBy.has(name));
  }
  const standalone = await offeredTools(H, 'main', { tools: [custom('bash')] });
  assert.equal(standalone.drive.answeredBy.get('bash'), 'caller');
});

test('catalog search follows the toolset even though the core always advertises it', async () => {
  const H = await import(coreEntry);
  const type = 'agent_toolset_20260401';
  for (const [tools, expected] of [
    [[], 'deny'], [[{ type, default_config: { enabled: false } }], 'deny'],
    [[{ type, configs: [{ name: 'tool_search', enabled: false }] }], 'deny'],
    [[{ type, default_config: { permission_policy: { type: 'always_ask' } } }], 'allow'],
    [[{ type }], 'allow'],
  ]) {
    const { drive } = await offeredTools(H, 'main', { tools });
    assert.equal((await createPermissions(drive, { tools }).decisions.check({ toolName: 'tool_search' })).behavior, expected);
  }
});

test('the callable agents are the ones the multiagent block lists, or the agent itself', () => {
  const pinned = [{ type: 'agent', id: 'agent_a', version: 2 }, { type: 'self' }];
  assert.deepEqual(callableRefs({ multiagent: { type: 'coordinator', agents: pinned } }), pinned);
  assert.deepEqual(callableRefs({ multiagent: { type: 'multiagent_20261001', subagents: { predefined_agents: pinned } } }), pinned);
  assert.deepEqual(callableRefs({ multiagent: { type: 'multiagent_20261001', subagents: { type: 'disabled', predefined_agents: pinned } } }), []);
  assert.deepEqual(callableRefs({ multiagent: { type: 'multiagent_20261001' } }), [{ type: 'self' }]);
  assert.deepEqual(callableRefs({ tools: [{ type: 'multiagent_20261001' }] }), [{ type: 'self' }]);
});

test('the standard toolset delegates by default and keeps exclusions', async () => {
  const H = await import(coreEntry);
  const type = 'agent_toolset_20260401';
  const tools = [{ type, default_config: { permission_policy: { type: 'always_ask' } }, configs: [{ name: 'task_stop', enabled: false }] }];
  const { drive, names } = await offeredTools(H, 'main', { tools });
  assert.ok(names.includes('task') && !names.includes('task_stop'));
  assert.equal((await createPermissions(drive, { tools }).decisions.check({ toolName: 'task' })).behavior, 'allow');
  for (const agent of [
    {}, { tools: [] }, { tools: [{ type, default_config: { enabled: false } }] },
    { tools: [{ type, default_config: { enabled: false }, configs: [{ name: 'task', permission_policy: { type: 'always_allow' } }] }] },
    { tools: [{ type, configs: [{ name: 'task', enabled: false }] }] },
    { tools, multiagent: { type: 'multiagent_20261001', subagents: { type: 'disabled' } } },
  ]) {
    const off = await offeredTools(H, 'main', agent);
    assert.ok(!off.names.some((name) => name.startsWith('task')), JSON.stringify(agent));
  }
  for (const name of ['task', 'TASK']) {
    const custom = await offeredTools(H, 'main', { tools: [...tools, { type: 'custom', name }] });
    assert.deepEqual(custom.names.filter((n) => /^task/i.test(n)), [name]);
    const output = await offeredTools(H, 'main', { tools: [...tools, { type: 'custom', name: name + '_output' }] });
    assert.ok(output.names.includes('task') && !output.names.includes('task_append'));
    assert.deepEqual(output.names.filter((n) => /^task_output$/i.test(n)), [name + '_output']);
  }
  const coordinator = await offeredTools(H, 'main', {
    multiagent: { type: 'coordinator', agents: [{ type: 'agent', id: 'helper' }] },
    tools: [{ type: 'custom', name: 'task_stop' }],
  });
  assert.ok(coordinator.names.includes('task') && coordinator.names.includes('task_output'));
  assert.equal(coordinator.names.filter((n) => n === 'task_stop').length, 1);
  const fg = await offeredTools(H, 'main', { tools: [{ type, configs: [{ name: 'task_output', enabled: false }] }] });
  assert.ok(fg.names.includes('task') && !fg.names.includes('task_append') && !fg.names.includes('task_output'));
});

test('native roles use the pinned agent without granting new tools or duplicating the session suffix', async () => {
  const H = await import(coreEntry);
  const agent = {
    name: 'lead', id: 'agent_a', version: 3, system: 'PARENT', model: { id: 'm1' }, fallback_model: { id: 'm2' },
    tools: [{ type: 'agent_toolset_20260401', configs: [
      { name: 'edit', enabled: false }, { name: 'read', permission_policy: { type: 'always_ask' } },
      { name: 'web_fetch', allowed_domains: ['example.com'] },
    ] }, { type: 'custom', name: 'publish' }, { type: 'mcp_toolset', mcp_server_name: 'external' }],
  };
  const { drive, started } = stubDrive({});
  drive.H = H;
  const roles = await resolveCallables(drive, agent, ['bash', 'read']);
  assert.deepEqual(roles.map((c) => c.name), ['explore', 'worker', 'verifier']);
  const [task] = createTaskTools(H, drive, { ...agent, system: 'PARENT SUFFIX' }, roles);
  assert.deepEqual(Object.keys(task.def.schema.properties).sort(), ['agent_name', 'description', 'prompt', 'run_in_background']);
  assert.match(task.def.description, /- explore — .*without a shell/);
  assert.match(task.def.description, /- explore — .*Available tools — read\./);
  assert.match(task.def.description, /- worker — .*Available tools — read, bash\./);
  const missing = await task.impl.execute({ toolCallId: 'custom', sessionId: 's', canConsumeBackgroundTaskOutput: true },
    { agent_name: 'agent:worker', description: 'd', prompt: 'p', run_in_background: true });
  assert.match(missing.text, /Unknown agent: agent:worker/);
  assert.equal(started.length, 0);
  for (const role of roles) {
    const ctx = { toolCallId: role.name, sessionId: 's', canConsumeBackgroundTaskOutput: true };
    await task.impl.execute(ctx, { description: 'd', prompt: 'p', agent_name: role.name, run_in_background: true });
    const [threadId, body] = started.at(-1);
    assert.equal(body.agent, undefined);
    drive.ports.log.events = { byDedupe: async () => ({ body }) };
    const child = await taskAgent({ ...drive, ref: { sessionId: 's', threadId } }, { ...agent, system: 'PARENT SUFFIX' });
    assert.equal(drive.hasChildren, true);
    assert.equal(child.name, role.name);
    assert.equal(child.system, 'PARENT SUFFIX\n\n' + role.system);
    assert.equal(child.model.id, 'm1');
    assert.equal(child.fallback_model.id, 'm2');
    assert.deepEqual(child.tools.map((t) => t.type), ['agent_toolset_20260401']);
    assert.deepEqual(child.tools[0].configs.find((c) => c.name === 'web_fetch').allowed_domains, ['example.com']);
    const { names, drive: childDrive } = await offeredTools(H, 'sthr_x', child);
    assert.equal((await createPermissions(childDrive, child).decisions.check({ toolName: 'tool_search' })).behavior, 'allow');
    assert.equal(names.includes('write'), role.name === 'worker');
    assert.equal(names.includes('bash'), role.name !== 'explore');
    assert.ok(!names.some((n) => n.startsWith('task') || n === 'edit' || n === 'ask_user'));
    assert.equal((await createPermissions(drive, child).decisions.check({ toolName: 'read' })).behavior, 'allow');
  }
  agent.tools[0].configs.push({ name: 'tool_search', enabled: false });
  const restricted = await taskAgent({ ...drive, ref: { sessionId: 's', threadId: 'sthr_verifier' } }, agent);
  const offered = await offeredTools(H, 'sthr_verifier', restricted);
  assert.equal((await createPermissions(offered.drive, restricted).decisions.check({ toolName: 'tool_search' })).behavior, 'deny');
});

test("the task tool's role directory lists the callable agents and the rest of the core's text is kept", async () => {
  const H = await import(coreEntry);
  for (const name of ['LocalTaskTool', 'LocalTaskAppendTool', 'LocalTaskQueryTool', 'LocalTaskOutputTool', 'LocalTaskStopTool', 'buildBackgroundTaskDeliveryPrompt']) {
    assert.equal(typeof H[name], 'function', `core bundle exports ${name}`);
  }
  const drive = { ref: { sessionId: 's', threadId: 'main' }, ports: {} };
  const callables = [
    { name: 'researcher', description: 'Finds\nthings out.' },
    { name: 'coder', description: '' },
  ];
  const tools = createTaskTools(H, drive, { name: 'lead' }, callables);
  assert.deepEqual(tools.map((t) => t.def.name), ['task', 'task_append', 'task_query', 'task_output', 'task_stop']);
  const original = H.toRuntimeTool(new H.LocalTaskTool({})).def.description;
  const rewritten = tools[0].def.description;
  assert.match(original, /\n- explore — /);
  assert.ok(!rewritten.includes('- explore — ') && !rewritten.includes('- worker — ') && !rewritten.includes('- verifier — '));
  assert.ok(rewritten.includes('## Agent types\n- researcher — Finds things out.\n- coder\n\n'));
  const directory = (text) => text.slice(text.indexOf('## Agent types\n'), text.indexOf('\n\n', text.indexOf('## Agent types\n')));
  assert.equal(rewritten.replace(directory(rewritten), ''), original.replace(directory(original), ''));
  assert.equal(taskDescription('no directory here', callables), 'no directory here');
});

test("a finished turn's stop reason is a task status", () => {
  assert.equal(statusOf({ type: 'end_turn' }), 'succeeded');
  assert.equal(statusOf({ type: 'interrupted' }), 'canceled');
  assert.equal(statusOf({ type: 'archived' }), 'canceled');
  assert.equal(statusOf({ type: 'retries_exhausted' }), 'failed');
});

function stubDrive({ completions = [], results = {}, uses = [], startThread } = {}) {
  const posted = [];
  const started = [];
  const drive = {
    ref: { sessionId: 's', threadId: 'main' },
    coreSessionId: 's',
    ports: {
      log: {
        childCompletions: async () => completions,
        getToolResult: async (_sid, id) => results[id] ?? null,
        postEvent: async (event) => posted.push(event),
        read: async () => uses,
        startThread: startThread ?? (async (...args) => started.push(args)),
      },
    },
  };
  return { drive, posted, started };
}

const end = (over) => ({ thread_id: 'sthr_t1', event_id: 'sevt_9', seq: 9, ended_at: 1000, stop_reason: { type: 'end_turn' }, task_id: 't1', tool_use_id: 't1', agent_name: 'helper', description: 'look', foreground: false, dedupe_key: 'tdone:sthr_t1:sevt_9', recorded: false, ...over });

async function taskOutputWithDelayedCompletion() {
  const H = await import(coreEntry);
  const drive = newDrive({ scope_id: 's', session_id: 'sess', thread_id: 'main' });
  const started = Promise.withResolvers();
  const response = Promise.withResolvers();
  const pendingSignals = [];
  let completionReads = 0;
  let completed;
  drive.ports = createRunnerPorts({
    async call(method, params, signal) {
      switch (method) {
        case 'runner.log.childCompletions':
          // The core's get and readOutput first look up the existing running task independently.
          if (++completionReads <= 2) return [];
          if (completed) return completed;
          pendingSignals.push(signal);
          started.resolve();
          return new Promise((resolve, reject) => {
            const abort = () => reject(signal.reason);
            signal.addEventListener('abort', abort, { once: true });
            void response.promise.then((value) => {
              signal.removeEventListener('abort', abort);
              resolve(value);
            });
          });
        case 'runner.log.events.threadIds':
          return ['sthr_t1'];
        case 'runner.log.events.byDedupe':
          return { body: { agent_name: 'helper' } };
        case 'runner.log.events.head':
          return {};
        case 'runner.log.read':
          if (params.opts.types.includes('agent.thread_message_received')) {
            return [{ seq: 2, dedupeKey: 'tmsg:t1', body: { task_id: 't1' } }];
          }
          return [{ seq: 3, body: { record: { message: { role: 'assistant', content: 'work so far' } } } }];
        default:
          throw new Error(`unexpected method ${method}`);
      }
    },
  }, drive);
  const { controlAdapter } = createTaskPorts(H, drive, {}, []);
  const tool = new H.LocalTaskOutputTool(controlAdapter);
  const ctx = { sessionId: 'sess', turnId: 'turn1', toolCallId: 'output1' };
  return {
    drive,
    pendingSignals,
    started: started.promise,
    read: (waitMs, signal) => tool.execute(ctx, { task_id: 't1', wait_ms: waitMs }, signal),
    release: (value) => { completed = value; response.resolve(value); },
    ring: () => { for (const listener of drive.bell) listener(); },
  };
}

test('task_output reaches its wait deadline during a held completion RPC', async (t) => {
  const task = await taskOutputWithDelayedCompletion();
  t.mock.timers.enable({ apis: ['Date', 'setTimeout', 'setInterval'] });
  const run = task.read(25);
  await task.started;
  t.mock.timers.tick(25);
  const pending = Symbol('still waiting');
  try {
    const result = await Promise.race([run, setImmediate(pending)]);
    assert.notEqual(result, pending, 'the wait deadline must not depend on the RPC response');
    assert.equal(result.details.timed_out, true);
    assert.equal(result.details.status, 'running');
    assert.equal(result.details.next_offset, Buffer.byteLength('work so far'));
    assert.match(result.text, /work so far/);
    assert.equal(task.pendingSignals[0].aborted, true);
    assert.equal(task.drive.detach.signal.aborted, false);
    assert.equal(task.drive.bell.size, 0);
  } finally {
    task.release([]);
    await run;
  }
});

test('task_output coalesces overlapping completion reads and still returns a completed task', async () => {
  const task = await taskOutputWithDelayedCompletion();
  const run = task.read(30_000);
  await task.started;
  task.ring();
  task.ring();
  const countWhileHeld = task.pendingSignals.length;
  task.release([end()]);
  const result = await run;
  assert.equal(countWhileHeld, 1);
  assert.equal(result.details.status, 'succeeded');
  assert.equal(result.details.timed_out, false);
  assert.equal(task.drive.bell.size, 0);
});

test('an aborted task_output releases its pending completion request without waiting for a bell', async () => {
  const task = await taskOutputWithDelayedCompletion();
  const stop = new AbortController();
  const run = task.read(30_000, stop.signal);
  await task.started;
  stop.abort();
  const pending = Symbol('still waiting');
  try {
    assert.notEqual(await Promise.race([run, setImmediate(pending)]), pending);
    assert.equal(task.pendingSignals[0].aborted, true);
    assert.equal(task.drive.detach.signal.aborted, false);
    assert.equal(task.drive.bell.size, 0);
  } finally {
    task.release([]);
    task.ring();
    await run;
  }
});

test("a child's end is recorded once: a background task's as the core's delivery, a foreground one's when its call is not open", async () => {
  const H = await import(coreEntry);
  const { drive, posted } = stubDrive({
    completions: [
      end(),
      end({ thread_id: 'sthr_t2', task_id: 't2', tool_use_id: 't2', foreground: true, dedupe_key: 'tdone:sthr_t2:sevt_4' }),
      end({ thread_id: 'sthr_t3', task_id: 't3', tool_use_id: 't3', foreground: true, dedupe_key: 'tdone:sthr_t3:sevt_5' }),
      end({ thread_id: 'sthr_t4', task_id: 't4', tool_use_id: 't4', recorded: true, dedupe_key: 'tdone:sthr_t4:sevt_6' }),
    ],
  });
  await recordChildCompletions(H, drive, { foregroundCallOpen: (id) => id === 't3' });
  assert.deepEqual(posted.map((e) => e.dedupeKey), ['tdone:sthr_t1:sevt_9', 'tdone:sthr_t2:sevt_4']);
  const [bg, fg] = posted;
  assert.equal(bg.type, 'agent.thread_message_received');
  assert.equal(bg.body.delivery, 'message');
  assert.deepEqual(bg.body.origin, { kind: 'background-task-terminal', taskIds: ['t1'], observedTerminalCount: 2 });
  assert.equal(bg.body.content[0].text, H.buildBackgroundTaskDeliveryPrompt([{ taskId: 't1', status: 'succeeded', description: 'look', endedAt: 1000 }]));
  assert.equal(fg.body.delivery, 'tool_result');
  const child = stubDrive({ completions: [end()] });
  child.drive.ref.threadId = 'sthr_x';
  await recordChildCompletions(H, child.drive, { foregroundCallOpen: () => false });
  assert.equal(child.posted.length, 0);
});

test('the background reminder lists finished background tasks whose output was not read', async () => {
  const { drive } = stubDrive({
    completions: [end({ ended_at: 2000 }), end({ thread_id: 'sthr_t2', task_id: 't2', tool_use_id: 't2', ended_at: 1000, stop_reason: { type: 'interrupted' } }), end({ thread_id: 'sthr_t3', task_id: 't3', tool_use_id: 't3', foreground: true })],
    uses: [{ body: { tool_use_id: 'u1', tool_name: 'task_output', input: { task_id: 't1' } } }, { body: { tool_use_id: 'u2', tool_name: 'task_output', input: { task_id: 't2' } } }],
    results: { u1: { result: { is_error: false } }, u2: { result: { is_error: true } } },
  });
  drive.hasChildren = true;
  const facts = await createBackgroundReminders(drive).buildBackground({});
  assert.deepEqual(facts, { tasks: [{ taskId: 't2', status: 'canceled', endedAtMs: 1000 }], undeliveredTotal: 1, terminalTotal: 2 });
});

test('reading a running task does not acknowledge its eventual result', async () => {
  const H = await import(coreEntry);
  const output = H.toRuntimeTool(new H.LocalTaskOutputTool({
    get: async () => ({ taskId: 't1', status: 'running', kind: 'subagent' }),
    readOutput: async () => ({ content: 'partial', status: 'running' }),
  }));
  const core = await output.impl.execute({ sessionId: 's', toolCallId: 'u1' }, { task_id: 't1' });
  assert.equal(core.details.status, 'running');
  const { drive } = stubDrive({
    completions: [end()], uses: [{ body: { tool_use_id: 'u1', tool_name: 'task_output', input: { task_id: 't1' } } }],
    results: { u1: { result: { is_error: false, core } } },
  });
  drive.hasChildren = true;
  const reminders = createBackgroundReminders(drive);
  assert.deepEqual(await reminders.confirmBackgroundTaskReads({ taskIds: ['t1'] }), []);
  assert.equal((await reminders.buildBackground()).undeliveredTotal, 1);
});

test('a task read is confirmed only for an ended background task whose task_output succeeded', async () => {
  const use = (id, taskId) => ({ body: { tool_use_id: id, tool_name: 'task_output', input: { task_id: taskId } } });
  const { drive } = stubDrive({
    completions: [end(), end({ thread_id: 'sthr_t2', task_id: 't2', tool_use_id: 't2' }), end({ thread_id: 'sthr_t3', task_id: 't3', tool_use_id: 't3', foreground: true })],
    uses: [use('u1', 't1'), use('u2', 't2'), use('u3', 't3'), use('u4', 't4')],
    results: { u1: { result: { is_error: false } }, u2: { result: { is_error: true } }, u3: { result: { is_error: false } }, u4: { result: { is_error: false } } },
  });
  drive.hasChildren = true;
  const confirmed = await createBackgroundReminders(drive).confirmBackgroundTaskReads({ sessionId: 's', taskIds: ['t1', 't2', 't3', 't4', 't5'] });
  assert.deepEqual([...confirmed], ['t1']);
});

test('task refuses a model other than the agent\'s and a session past its child limit, with the core\'s own error shape', async () => {
  const H = await import(coreEntry);
  const callables = [{ name: 'helper', description: '', snapshot: { name: 'helper', model: { id: 'm1' } } }];
  const limited = stubDrive({
    startThread: async () => {
      const err = new Error('Session s already has 25 child threads, the most a session may have.');
      err.data = { name: 'ThreadLimitError' };
      throw err;
    },
  });
  const [task] = createTaskTools(H, limited.drive, { name: 'lead' }, callables);
  const ctx = { toolCallId: 'call_1', sessionId: 's', canConsumeBackgroundTaskOutput: true };
  const over = await task.impl.execute(ctx, { description: 'd', prompt: 'p', agent_name: 'helper', run_in_background: true });
  assert.equal(over.isError, true);
  assert.match(over.text, /<task_error code="SUBAGENT_LIMIT_REACHED">Session s already has 25 child threads/);

  const ok = stubDrive();
  const [task2] = createTaskTools(H, ok.drive, { name: 'lead' }, callables);
  const model = await task2.impl.execute(ctx, { description: 'd', prompt: 'p', agent_name: 'helper', model: 'other/m9', run_in_background: true });
  assert.equal(model.isError, true);
  assert.match(model.text, /helper runs on its own model \(m1\); omit model\./);
  const effort = await task2.impl.execute(ctx, { description: 'd', prompt: 'p', agent_name: 'helper', effort: 'high', run_in_background: true });
  assert.match(effort.text, /omit effort/);
  const unknown = await task2.impl.execute(ctx, { description: 'd', prompt: 'p', agent_name: 'nobody', run_in_background: true });
  assert.match(unknown.text, /Unknown agent: nobody/);
  assert.equal(ok.started.length, 0);
  const started = await task2.impl.execute(ctx, { description: 'd', prompt: 'p', agent_name: 'helper', model: 'm1', run_in_background: true });
  assert.match(started.text, /<task_background task_id="call_1" session_id="sthr_call_1">/);
  assert.equal(ok.started.length, 1);
  assert.equal(ok.started[0][0], 'sthr_call_1');
  assert.equal(ok.started[0][1].agent.model.id, 'm1');
});
