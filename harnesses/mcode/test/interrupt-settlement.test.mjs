import assert from 'node:assert/strict';
import { test } from 'node:test';
import { runDrive } from '../adapter/drive.mjs';
import { settleInterrupted } from '../adapter/settle.mjs';

function interruptedDrive({ failContextWrite = false, failIdleWrite = false } = {}) {
  const toolCallId = 'call-1';
  const records = [{
    seq: 3,
    record: { message: { role: 'assistant', content: [{ type: 'toolCall', id: toolCallId, name: 'read' }] } },
  }];
  const interrupt = { type: 'user.interrupt', seq: 12, body: {} };
  const terminal = [];
  const contextEvents = [];
  const results = new Map();
  const drive = {
    ref: { sessionId: 'session-1', threadId: 'main' },
    ports: {
      agents: { getThreadAgent: async () => ({}) },
      log: {
        context: async () => ({ revision: records.length, records }),
        pendingSandboxRequests: async () => [],
        toolUse: async () => ({ seq: 5, threadId: 'main' }),
        getToolResult: async (_sessionId, id) => results.has(id) ? { result: results.get(id) } : null,
        unconsumedInputs: async () => [],
        events: {
          now: async () => 100,
          threadIds: async () => ['main'],
          byDedupe: async (_sessionId, key) => key === 'res:call-1' && results.has(toolCallId) ? { type: 'user.tool_result' } : null,
        },
        interrupts: async () => [interrupt, ...terminal.filter((event) => event.type === 'user.interrupt')],
      },
      writer: {
        putToolResult: async (id, result) => {
          if (results.has(id)) return false;
          results.set(id, result);
          return true;
        },
        appendContext: async (_revision, events) => {
          if (failContextWrite) {
            failContextWrite = false;
            throw new Error('context store unavailable');
          }
          contextEvents.push(...events);
          records.push(...events.map((event) => ({ record: event.body.record })));
        },
        append: async (events) => {
          if (failIdleWrite && events.some((event) => event.type === 'session.status_idle')) {
            failIdleWrite = false;
            throw new Error('closing transaction unavailable');
          }
          terminal.push(...events);
        },
      },
    },
  };
  return { drive, records, results, terminal, contextEvents };
}

function assertSettled({ records, results, terminal }) {
  assert.equal(results.size, 1);
  assert.equal(records.length, 2);
  assert.equal(records[1].record.message.role, 'toolResult');
  assert.equal(records[1].record.message.toolCallId, 'call-1');
  assert.equal(records[1].record.message.isError, true);
  assert.deepEqual(terminal.map(({ type }) => type), ['user.interrupt', 'session.status_idle']);
  assert.equal(terminal[0].body.input_event_id, 'sevt_12');
  assert.equal(terminal[1].body.stop_reason.type, 'interrupted');
}

test('an interrupted drive leaves the interrupt pending when writing the tool result context fails', async () => {
  const fixture = interruptedDrive({ failContextWrite: true });

  await assert.rejects(settleInterrupted(fixture.drive), /context store unavailable/);
  assert.deepEqual(fixture.terminal, []);
  assert.equal(fixture.results.size, 1);
  assert.equal(fixture.records.length, 1);

  const reply = await settleInterrupted(fixture.drive);
  assert.equal(reply.closed, true);
  assertSettled(fixture);
});

test('consuming the interrupt and idling the thread commit together', async () => {
  const fixture = interruptedDrive({ failIdleWrite: true });

  await assert.rejects(settleInterrupted(fixture.drive), /closing transaction unavailable/);
  assert.deepEqual(fixture.terminal, []);
  assert.equal(fixture.records.length, 2);

  await settleInterrupted(fixture.drive);
  assertSettled(fixture);
});

test('a replacement drive settles an interrupt before allocating a lease to resume its tools', async () => {
  const fixture = interruptedDrive({ failContextWrite: true });
  const facade = { nextAcceptedSequence: () => assert.fail('the interrupted turn must not prepare another lease') };

  await assert.rejects(settleInterrupted(fixture.drive), /context store unavailable/);

  const reply = await runDrive({ H: {} }, fixture.drive, facade);
  assert.equal(reply.closed, true);
  assertSettled(fixture);
});

test('failure to read pending interrupts does not start a replacement drive', async () => {
  const fixture = interruptedDrive();
  fixture.drive.ports.log.interrupts = async () => { throw new Error('interrupt log unavailable'); };
  const facade = { nextAcceptedSequence: () => assert.fail('an unread interrupt log must not be treated as empty') };

  await assert.rejects(runDrive({ H: {} }, fixture.drive, facade), /interrupt log unavailable/);
  assert.deepEqual(fixture.terminal, []);
  assert.equal(fixture.results.size, 0);
});

test('settlement keeps a client answer that was committed just before the interrupt', async () => {
  const fixture = interruptedDrive();
  const content = [{ type: 'text', text: 'completed before the interruption' }];
  fixture.results.set('call-1', { content, is_error: false });
  fixture.drive.ports.log.events.byDedupe = async () => ({ type: 'user.custom_tool_result', seq: 11 });

  await settleInterrupted(fixture.drive);

  const [event] = fixture.contextEvents;
  assert.equal(event.type, 'user.custom_tool_result');
  assert.equal(event.body.input_event_id, 'sevt_11');
  assert.equal(event.body.record.message.isError, false);
  assert.deepEqual(event.body.record.message.content, content);
  assert.equal(fixture.terminal[1].body.stop_reason.type, 'interrupted');
});
