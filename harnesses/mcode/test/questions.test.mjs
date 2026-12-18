// The question port behind the core's own ask_user: the tool is the core's (built by its
// withUserQuestionTools), and these tests drive it through that tool against a session double.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';
import { createQuestions, withIds } from '../adapter/questions.mjs';
import { newDrive } from '../adapter/drive.mjs';

const coreEntry = join(dirname(fileURLToPath(import.meta.url)), '..', 'core', 'harness.mjs');
const H = await import(coreEntry);

const question = {
  async: false,
  steps: [{ id: 'env', question: 'Pick target?', options: [{ id: 'staging', label: 'Staging' }, { id: 'prod', label: 'Prod' }] }],
};
const ANSWER = '<questionnaire-response>\n  <answer step="env">Staging</answer>\n</questionnaire-response>';

// A session double: the events the port appends, the inputs not yet taken, and the res:<id> the
// caller's answer commits.
function session() {
  const appended = [];
  const state = { requested: false, res: null, result: undefined, inputs: [] };
  const drive = newDrive({ scope_id: 's', session_id: 'sess', thread_id: 'main' });
  drive.ports = {
    writer: {
      append: async (evs) => {
        appended.push(...evs);
        if (evs.some((e) => e.type === 'agent.custom_tool_use')) state.requested = true;
      },
    },
    log: {
      unconsumedInputs: async () => state.inputs,
      events: { byDedupe: async (_sid, key) => (key === 'res:tu_ask' ? state.res : null) },
    },
  };
  const ledger = { facts: async () => ({ requested: state.requested, result: state.result }) };
  const [askUser] = H.withUserQuestionTools({ nativeTools: [], questions: createQuestions(drive, ledger) }).nativeTools;
  const ask = (input = question, signal) => askUser.impl.execute({ toolCallId: 'tu_ask' }, input, signal);
  const answer = (text = ANSWER, isError = false) => {
    state.res = { seq: 12, type: 'user.custom_tool_result' };
    state.result = { content: [{ type: 'text', text }], is_error: isError };
  };
  return { drive, state, appended, askUser, ask, answer };
}

const tick = (ms = 50) => new Promise((r) => setTimeout(r, ms));

test('the port gives the core its own ask_user, and no feature-enable tool', () => {
  const { askUser } = session();
  assert.equal(askUser.def.name, 'ask_user');
  assert.deepEqual(Object.keys(askUser.def.schema.properties).sort(), ['async', 'mode', 'steps', 'title']);
  assert.equal(H.withUserQuestionTools({ nativeTools: [], questions: createQuestions(session().drive, {}) }).nativeTools.length, 1);
});

test('a sync question is an ask_user custom tool use, waits requires_action listing it, and returns the answer in the turn', async () => {
  const { drive, appended, ask, answer } = session();
  const run = ask();
  await tick();
  assert.deepEqual(appended.map((e) => e.type), ['agent.custom_tool_use', 'session.status_idle']);
  assert.equal(appended[0].dedupeKey, 'req:tu_ask');
  assert.deepEqual(appended[0].body, { tool_use_id: 'tu_ask', name: 'ask_user', tool_name: 'ask_user', input: question, executor: 'client' });
  assert.deepEqual(appended[1].body.stop_reason, { type: 'requires_action', event_ids: ['tu_ask'] });
  assert.equal(drive.waits.approvals.size, 1, 'the hold watchdog counts the wait');
  answer();
  const result = await run;
  assert.equal(result.text, ANSWER);
  assert.equal(result.details.answered, true);
  assert.equal(result.details.waiting_for_user, false, 'the turn goes on');
  assert.equal(appended[2].type, 'session.status_running');
});

test('a user message sent instead of an answer closes the question unanswered, with the core\'s text', async () => {
  const { state, appended, ask } = session();
  const run = ask();
  await tick();
  state.inputs = [{ seq: 9, type: 'user.message', body: { content: [{ type: 'text', text: 'never mind' }] } }];
  const result = await run;
  assert.equal(result.details.answered, false);
  assert.match(result.text, /sent a new message instead\. Handle the new message\./);
  assert.deepEqual(appended.map((e) => e.type), ['agent.custom_tool_use', 'session.status_idle', 'session.status_running']);
});

test('a question raised while a user message waits is not asked', async () => {
  const { state, appended, ask } = session();
  state.inputs = [{ seq: 9, type: 'user.message', body: { content: [{ type: 'text', text: 'do this instead' }] } }];
  const result = await ask();
  assert.equal(result.details.suppressed, true);
  assert.deepEqual(appended, []);
});

test('a re-run after a restart finds the question asked: it waits again, uses an answer posted meanwhile, and yields to a newer message', async () => {
  const waiting = session();
  waiting.state.requested = true;
  const run = waiting.ask();
  await tick();
  assert.deepEqual(waiting.appended.map((e) => e.type), ['session.status_idle'], 'asked once, waiting again');
  waiting.answer();
  assert.equal((await run).text, ANSWER);

  const answered = session();
  answered.state.requested = true;
  answered.answer();
  assert.equal((await answered.ask()).text, ANSWER);
  assert.deepEqual(answered.appended, []);

  const superseded = session();
  superseded.state.requested = true;
  superseded.state.inputs = [{ seq: 9, type: 'user.message', body: { content: [{ type: 'text', text: 'never mind' }] } }];
  assert.match((await superseded.ask()).text, /sent a new message instead/);
  assert.deepEqual(superseded.appended, [], 'closed unanswered without waiting');
});

test('an async question returns at once and is recorded for the caller to answer later', async () => {
  const { appended, ask } = session();
  const result = await ask({ ...question, async: true });
  assert.equal(result.details.response_mode, 'async');
  assert.deepEqual(appended.map((e) => e.type), ['agent.custom_tool_use']);
  assert.equal(appended[0].body.executor, 'loop');
});

test('a stopped turn opens no question and rejects a wait', async () => {
  const stopped = session();
  const aborted = new AbortController();
  aborted.abort();
  await assert.rejects(stopped.ask(question, aborted.signal));
  assert.deepEqual(stopped.appended, []);

  const interrupted = session();
  const run = interrupted.ask();
  await tick();
  interrupted.drive.interrupted = true;
  await assert.rejects(run, /stopped before the question was answered/);
});

test('an answer posted as an error is the core\'s dismissed question', async () => {
  const { ask, answer } = session();
  answer('user rejected ask_user', true);
  const result = await ask();
  assert.equal(result.details.answered, false);
  assert.match(result.text, /^user rejected ask_user\n\nThe user did not answer this question/);
});

test('every step and option gets the id an answer names, the same on every run, and a multiple choice says multiSelect', () => {
  const input = {
    steps: [
      { question: 'A?', options: [{ label: 'x' }, { id: 'keep', label: 'y' }] },
      { id: 'q1', question: 'B?', selectionMode: 'multiple', options: [{ id: 'o', label: 'x' }, { id: 'o', label: 'y' }] },
    ],
  };
  const out = withIds(input);
  assert.deepEqual(out.steps.map((s) => s.id), ['q1_', 'q1']);
  assert.deepEqual(out.steps[0].options.map((o) => o.id), ['q1__opt1', 'keep']);
  assert.deepEqual(out.steps[1].options.map((o) => o.id), ['o', 'q1_opt2']);
  assert.equal(out.steps[0].multiSelect, undefined);
  assert.equal(out.steps[1].multiSelect, true);
  assert.deepEqual(withIds(input), out);
});
