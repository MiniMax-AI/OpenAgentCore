// Sub-agents: the child tool guard, the callable agents an agent names, and the task tool's
// description, against the built core's own task tools.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';
import { withoutChildBlockedTools, CHILD_BLOCKED_TOOLS, callableRefs, taskDescription, createTaskTools, statusOf } from '../adapter/subagents.mjs';

const coreEntry = join(dirname(fileURLToPath(import.meta.url)), '..', 'core', 'harness.mjs');
const tool = (name) => ({ def: { name }, impl: { execute: async () => ({}) } });

test('a child thread never gets task, task_append, todowrite or ask_user, whatever offers them', () => {
  const offered = ['read', 'bash', 'task', 'task_append', 'task_output', 'todowrite', 'ask_user', 'web_fetch'].map(tool);
  const child = { ref: { sessionId: 's', threadId: 'sthr_x' } };
  const main = { ref: { sessionId: 's', threadId: 'main' } };
  assert.deepEqual(
    withoutChildBlockedTools(child, offered).map((t) => t.def.name),
    ['read', 'bash', 'task_output', 'web_fetch'],
  );
  assert.deepEqual(withoutChildBlockedTools(main, offered).map((t) => t.def.name), offered.map((t) => t.def.name));
  assert.deepEqual([...CHILD_BLOCKED_TOOLS].sort(), ['ask_user', 'task', 'task_append', 'todowrite']);
});

test('the callable agents are the ones the multiagent block lists, or the agent itself', () => {
  const pinned = [{ type: 'agent', id: 'agent_a', version: 2 }, { type: 'self' }];
  assert.deepEqual(callableRefs({ multiagent: { type: 'coordinator', agents: pinned } }), pinned);
  assert.deepEqual(callableRefs({ multiagent: { type: 'multiagent_20261001', subagents: { predefined_agents: pinned } } }), pinned);
  assert.deepEqual(callableRefs({ multiagent: { type: 'multiagent_20261001', subagents: { type: 'disabled', predefined_agents: pinned } } }), []);
  assert.deepEqual(callableRefs({ multiagent: { type: 'multiagent_20261001' } }), [{ type: 'self' }]);
  assert.deepEqual(callableRefs({ tools: [{ type: 'multiagent_20261001' }] }), [{ type: 'self' }]);
  assert.deepEqual(callableRefs({ tools: [{ type: 'agent_toolset_20260401' }] }), []);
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
