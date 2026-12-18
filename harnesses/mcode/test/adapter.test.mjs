// Fast unit tests for the adapter's history mapping and drive decisions, with a stub core module
// and a recording ports double. The end-to-end recall-across-restart behaviour is proven by the
// Go integration test against a real oac-server; this file pins the per-record event shapes.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createHistorySink } from '../adapter/history.mjs';
import { pendingToolCalls } from '../adapter/pending.mjs';
import { disclosureToolGuard, DISCLOSURE_TOOLS } from '../adapter/disclosure.mjs';

// A stub core: createHistorySink only needs createSinkCanonicalHistory (to expose the provider),
// the codec, the sanitizer and HistoryMutationError. The returned `.sink` is the adapter's own.
function stubH() {
  return {
    historyArtifactCodec: {},
    sanitizePtcSafetyHistoryMessage: undefined,
    HistoryMutationError: class HistoryMutationError extends Error {
      constructor(code, message) {
        super(message);
        this.code = code;
        this.name = 'HistoryMutationError';
      }
    },
    createSinkCanonicalHistory: ({ sink }) => ({ provider: sink }),
  };
}

function recordingDrive(threadId = 'main') {
  const calls = { appendContext: [], putToolResult: [], context: { revision: 0, records: [] } };
  const drive = {
    ref: { sessionId: 'sess_1', threadId },
    pendingResults: new Map(),
    ports: {
      log: { context: async () => calls.context },
      writer: {
        appendContext: async (expectedRevision, events) => calls.appendContext.push({ expectedRevision, events }),
        putToolResult: async (toolUseId, result) => calls.putToolResult.push({ toolUseId, result }),
      },
    },
  };
  return { drive, calls };
}

test('a user record becomes the consuming context event of its input', async () => {
  const { drive, calls } = recordingDrive();
  const { sink } = createHistorySink(stubH(), () => ({ ports: drive.ports, drive }));
  await sink.append('sess_1', {
    expectedRevision: '0',
    records: [{ message_id: 'msg-user-v1-7', turn_id: 't1', message: { role: 'user', content: [{ type: 'text', text: 'hi' }] } }],
  });
  assert.equal(calls.appendContext.length, 1);
  const ev = calls.appendContext[0].events[0];
  assert.equal(ev.type, 'user.message');
  assert.equal(ev.affects, 'context');
  assert.equal(ev.dedupeKey, 'use:main:sevt_7');
  assert.equal(ev.body.input_event_id, 'sevt_7');
  assert.equal(ev.body.record.message_id, 'msg-user-v1-7');
  assert.equal(calls.appendContext[0].expectedRevision, 0);
});

test('an assistant record becomes an agent.message context event', async () => {
  const { drive, calls } = recordingDrive();
  const { sink } = createHistorySink(stubH(), () => ({ ports: drive.ports, drive }));
  await sink.append('sess_1', {
    expectedRevision: '3',
    records: [{ message_id: 'msg-a-1', turn_id: 't1', message: { role: 'assistant', content: [{ type: 'text', text: 'ok' }] } }],
  });
  const ev = calls.appendContext[0].events[0];
  assert.equal(ev.type, 'agent.message');
  assert.equal(ev.affects, 'context');
  assert.equal(ev.body.record.message_id, 'msg-a-1');
  assert.equal(calls.appendContext[0].expectedRevision, 3);
});

test('a toolResult record writes res:<id> then the context record, with the stashed core result', async () => {
  const { drive, calls } = recordingDrive();
  drive.pendingResults.set('toolu_9', { tool_name: 'bash', text: 'done' });
  const { sink } = createHistorySink(stubH(), () => ({ ports: drive.ports, drive }));
  await sink.append('sess_1', {
    expectedRevision: '5',
    records: [{
      message_id: 'msg-tr-9',
      turn_id: 't1',
      message: { role: 'toolResult', toolCallId: 'toolu_9', toolName: 'bash', content: [{ type: 'text', text: 'done' }], isError: false },
    }],
  });
  assert.equal(calls.putToolResult.length, 1);
  assert.equal(calls.putToolResult[0].toolUseId, 'toolu_9');
  assert.deepEqual(calls.putToolResult[0].result.core, { tool_name: 'bash', text: 'done' });
  assert.equal(calls.putToolResult[0].result.is_error, false);
  const ev = calls.appendContext[0].events[0];
  assert.equal(ev.type, 'agent.tool_result');
  assert.equal(ev.toolUseId, 'toolu_9');
});

test('readActive maps the OAC context head to the core shape', async () => {
  const { drive } = recordingDrive();
  drive.ports.log.context = async () => ({
    revision: 4,
    records: [
      { seq: 1, record: { message_id: 'msg-user-v1-1', message: { role: 'user', content: 'a' } } },
      { seq: 2, record: { message_id: 'msg-a-1', message: { role: 'assistant', content: 'b' } } },
    ],
  });
  const { sink } = createHistorySink(stubH(), () => ({ ports: drive.ports, drive }));
  const head = await sink.readActive('sess_1');
  assert.equal(head.revision, '4');
  assert.equal(head.records.length, 2);
  assert.equal(head.records[0].message_id, 'msg-user-v1-1');
});

test('a revision conflict maps to the core HistoryMutationError', async () => {
  const H = stubH();
  const { drive } = recordingDrive();
  drive.ports.writer.appendContext = async () => {
    const e = new Error('revision changed');
    e.name = 'RevisionConflictError';
    throw e;
  };
  const { sink } = createHistorySink(H, () => ({ ports: drive.ports, drive }));
  await assert.rejects(
    sink.append('sess_1', { expectedRevision: '0', records: [{ message_id: 'm', message: { role: 'assistant', content: 'x' } }] }),
    (err) => err instanceof H.HistoryMutationError && err.code === 'revision-conflict',
  );
});

test('commit and rewind staging fail loudly rather than dropping history', async () => {
  const { drive } = recordingDrive();
  const { sink } = createHistorySink(stubH(), () => ({ ports: drive.ports, drive }));
  await assert.rejects(sink.commit('sess_1', { expectedRevision: '0', active: [], archives: [] }), /does not support/);
  await assert.rejects(sink.saveRewindStage('sess_1', {}), /rewind/);
});

test('the disclosure guard blocks the core-injected tools and lets gated tools run', async () => {
  const guard = disclosureToolGuard();
  // Every offered tool the adapter does not contribute (the two the core always exposes) is
  // refused before it can run ungated.
  for (const name of DISCLOSURE_TOOLS) {
    const decision = await guard.beforeToolCall({ toolContext: { toolCall: { name } } });
    assert.equal(decision?.block, true, `${name} is blocked`);
    assert.match(decision.reason, new RegExp(name));
  }
  // Every tool the adapter contributes and gates (the six core tools, skill, web_fetch) runs.
  for (const name of ['read', 'write', 'edit', 'bash', 'grep', 'glob', 'skill', 'web_fetch']) {
    const decision = await guard.beforeToolCall({ toolContext: { toolCall: { name } } });
    assert.equal(decision, undefined, `${name} is allowed through to its gate`);
  }
});

test('pendingToolCalls returns open calls of the last assistant record', () => {
  const records = [
    { message: { role: 'user', content: 'go' } },
    { message: { role: 'assistant', content: [{ type: 'toolCall', id: 'a', name: 'bash' }, { type: 'toolCall', id: 'b', name: 'read' }] } },
    { message: { role: 'toolResult', toolCallId: 'a' } },
  ];
  assert.deepEqual(pendingToolCalls(records), [{ id: 'b', name: 'read' }]);
  assert.deepEqual(pendingToolCalls([{ message: { role: 'assistant', content: [{ type: 'text', text: 'hi' }] } }]), []);
});
