// Fast unit tests for the adapter's history mapping and drive decisions, with a stub core module
// and a recording ports double. The end-to-end recall-across-restart behaviour is proven by the
// Go integration test against a real oac-server; this file pins the per-record event shapes.
import { test } from 'node:test';
import assert from 'node:assert/strict';
import { createHistorySink } from '../adapter/history.mjs';
import { recoverCatalogResults } from '../adapter/settle.mjs';
import { pendingToolCalls, continuationSpec, startsTurn } from '../adapter/pending.mjs';
import { closingStopReason, mapOutcome, newDrive, runDrive } from '../adapter/drive.mjs';
import { imageAttachments, createAssetMaterializer } from '../adapter/media.mjs';
import { createSteering } from '../adapter/steering.mjs';
import { createRunnerPorts } from '../adapter/runner-ports.mjs';
import { createPermissions } from '../adapter/permissions.mjs';
import { createSkillReader } from '../adapter/skills.mjs';
import { gate, createCallLedger } from '../adapter/calls.mjs';
import { customToolEntries, createClientTool } from '../adapter/client-tools.mjs';
import { mcpTools, mcpAllowed } from '../adapter/mcp-tools.mjs';
import { credentialOf, llmRetry, providerOf } from '../adapter/scope.mjs';
import { createRequestLifecycle } from '../adapter/accounting.mjs';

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
    semanticHistoryRevision: (records) =>
      'rev:' + JSON.stringify((records || []).map((r) => ({ ...r, history_artifact: undefined }))),
  };
}

function commitDrive(records = []) {
  const calls = { appendContext: [], archives: [] };
  const drive = {
    ref: { sessionId: 'sess_1', threadId: 'main' },
    ports: {
      log: {
        context: async () => ({ revision: records.length, records }),
        archives: async () => calls.archives,
        archiveRecords: async () => [],
      },
      writer: {
        appendContext: async (expectedRevision, events) => calls.appendContext.push({ expectedRevision, events }),
      },
    },
  };
  return { drive, calls };
}

const userRec = (seq, text) => ({ seq, record: { message_id: `msg-user-v1-${seq}`, message: { role: 'user', content: [{ type: 'text', text }] } } });

test('commit archives the pre-image then switches to the summary, keeping records by reference', async () => {
  const H = stubH();
  const kept = userRec(1, 'hello');
  const { drive, calls } = commitDrive([kept]);
  const { sink } = createHistorySink(H, () => ({ ports: drive.ports, drive }));
  const summary = { message_id: 'msg-sum-1', history_artifact: { generation: 1 }, message: { role: 'compactionSummary', content: 'summary' } };
  const archiveRecords = [kept.record];
  await sink.commit('sess_1', {
    expectedRevision: '1',
    active: [summary, kept.record],
    archives: [{ generation: 0, compactionId: 'ctx_0', revision: H.semanticHistoryRevision(archiveRecords), records: archiveRecords }],
  });
  assert.equal(calls.appendContext.length, 1);
  const { expectedRevision, events } = calls.appendContext[0];
  assert.equal(expectedRevision, 1);
  assert.equal(events[0].type, 'agent.thread_context_archived');
  assert.equal(events[0].body.compaction_id, 'ctx_0');
  assert.equal(events[0].body.context, undefined, 'the archive equals the context, so OAC resolves it before the event');
  assert.equal(events[1].type, 'agent.thread_context_compacted');
  assert.deepEqual(events[1].body.context[0], { record: summary });
  assert.deepEqual(events[1].body.context[1], { message_id: 'msg-user-v1-1', seq: 1 });
});

test('commit writes explicit archive entries when the archive differs from the active context', async () => {
  const H = stubH();
  const inCtx = userRec(1, 'hello');
  const { drive, calls } = commitDrive([inCtx]);
  const { sink } = createHistorySink(H, () => ({ ports: drive.ports, drive }));
  const extra = { message_id: 'msg-a-9', message: { role: 'assistant', content: 'older' } };
  await sink.commit('sess_1', {
    expectedRevision: '1',
    active: [{ message_id: 'msg-sum-1', history_artifact: { generation: 1 }, message: { role: 'compactionSummary', content: 's' } }],
    archives: [{ generation: 0, compactionId: 'ctx_0', revision: 'rev:different', records: [inCtx.record, extra] }],
  });
  const archived = calls.appendContext[0].events[0];
  assert.ok(Array.isArray(archived.body.context), 'a differing archive carries explicit entries');
  assert.deepEqual(archived.body.context[0], { message_id: 'msg-user-v1-1', seq: 1 });
  assert.deepEqual(archived.body.context[1], { record: extra });
});

test('commit refuses a detached archive and a commit with no archives', async () => {
  const { drive } = commitDrive([]);
  const { sink } = createHistorySink(stubH(), () => ({ ports: drive.ports, drive }));
  await assert.rejects(sink.commit('sess_1', { expectedRevision: '0', active: [], archives: [], detached: { generation: 0 } }), /detached/);
  await assert.rejects(sink.commit('sess_1', { expectedRevision: '0', active: [], archives: [] }), /no archives/);
});

test('commit refuses a new user record in the active history (its input consumption would be lost)', async () => {
  const H = stubH();
  const { drive } = commitDrive([]);
  const { sink } = createHistorySink(H, () => ({ ports: drive.ports, drive }));
  await assert.rejects(
    sink.commit('sess_1', {
      expectedRevision: '0',
      active: [{ message_id: 'msg-user-v1-5', message: { role: 'user', content: [{ type: 'text', text: 'new' }] } }],
      archives: [{ generation: 0, compactionId: 'ctx_0', revision: 'rev:x', records: [] }],
    }),
    /user record/,
  );
});

test('commit maps a revision conflict to the core HistoryMutationError', async () => {
  const H = stubH();
  const { drive } = commitDrive([]);
  drive.ports.writer.appendContext = async () => {
    const e = new Error('revision changed');
    e.name = 'RevisionConflictError';
    throw e;
  };
  const { sink } = createHistorySink(H, () => ({ ports: drive.ports, drive }));
  await assert.rejects(
    sink.commit('sess_1', {
      expectedRevision: '0',
      active: [{ message_id: 'msg-sum-1', history_artifact: { generation: 1 }, message: { role: 'compactionSummary', content: 's' } }],
      archives: [{ generation: 0, compactionId: 'ctx_0', revision: 'rev:x', records: [] }],
    }),
    (err) => err instanceof H.HistoryMutationError && err.code === 'revision-conflict',
  );
});

test('listArchives maps stored archives to the codec key, and readArchive returns their records', async () => {
  const H = stubH();
  const { drive } = commitDrive([]);
  drive.ports.log.archives = async () => [{ seq: 4, generation: 0, compaction_id: 'ctx_0', revision: 'rev:x' }];
  drive.ports.log.archiveRecords = async (a) => {
    assert.equal(a.compaction_id, 'ctx_0');
    return [{ seq: 1, record: { message_id: 'msg-user-v1-1' } }];
  };
  const { sink } = createHistorySink(H, () => ({ ports: drive.ports, drive }));
  assert.deepEqual(await sink.listArchives('sess_1'), [{ compactionId: 'ctx_0', generation: 0 }]);
  assert.deepEqual(await sink.readArchive('sess_1', { compactionId: 'ctx_0', generation: 0 }), [{ message_id: 'msg-user-v1-1' }]);
});

function recordingDrive(threadId = 'main') {
  const calls = { appendContext: [], putToolResult: [], context: { revision: 0, records: [] }, byDedupe: {} };
  const drive = {
    ref: { sessionId: 'sess_1', threadId },
    pendingResults: new Map(),
    inputTypes: new Map(),
    answeredBy: new Map(),
    ports: {
      log: { toolUse: async () => ({ threadId }), context: async () => calls.context, events: { byDedupe: async (_sid, key) => calls.byDedupe[key] ?? null } },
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

test('rewind staging fails loudly rather than dropping history', async () => {
  const { drive } = recordingDrive();
  const { sink } = createHistorySink(stubH(), () => ({ ports: drive.ports, drive }));
  await assert.rejects(sink.saveRewindStage('sess_1', {}), /rewind/);
});

function contH(verdict) {
  return {
    inspectContinuationHistory: (records, ctx) => {
      contH.lastCtx = ctx;
      return typeof verdict === 'function' ? verdict(records, ctx) : verdict;
    },
  };
}

test('continuationSpec continues a custom tail (the core calls it available)', () => {
  const H = contH((records, ctx) => (ctx.compactedInTurn ? 'available' : 'available'));
  const records = [{ message: { role: 'user', content: 'go' } }, { message: { role: 'custom', content: 'session_identity_reminder' } }];
  assert.deepEqual(continuationSpec(H, records), { resumeFrom: 'tail' });
});

test('continuationSpec continues a compaction summary tail with the sampling flags', () => {
  const H = contH('available');
  const records = [{ turn_id: 'turn-a4cb4043-c18:compaction', message: { role: 'compactionSummary', content: 'summary' } }];
  assert.deepEqual(continuationSpec(H, records), { resumeFrom: 'tail', interruptedToolCalls: true, fromCompactionSummary: true });
  assert.equal(contH.lastCtx.compactedInTurn, true, 'a summary tail is inspected as compacted-in-turn');
});

test('a summary tail resumes from the summary only when its stored turn id says a turn compacted', async () => {
  const H = await import('../core/harness.mjs');
  const summaryStoredAs = (turnId) => [{ message_id: 'msg-s', turn_id: turnId, message: { role: 'compactionSummary', summary: 'checkpoint', tokensBefore: 10, timestamp: 1 } }];
  assert.deepEqual(continuationSpec(H, summaryStoredAs('turn-a4cb4043-c18:compaction')), { resumeFrom: 'tail', interruptedToolCalls: true, fromCompactionSummary: true });
  assert.equal(continuationSpec(H, summaryStoredAs('compact-1:compaction')), null, 'a compaction no turn ran is finished');
  assert.equal(continuationSpec(H, summaryStoredAs(undefined)), null);
});

test('continuationSpec continues a toolResult tail with a plain tail resume', () => {
  const H = contH('available');
  const records = [{ message: { role: 'toolResult', toolCallId: 'a', content: 'done' } }];
  assert.deepEqual(continuationSpec(H, records), { resumeFrom: 'tail' });
});

test('continuationSpec idles a finished turn (the core answers unavailable or waiting-for-user)', () => {
  assert.equal(continuationSpec(contH('unavailable'), [{ message: { role: 'assistant', content: 'done' } }]), null);
  assert.equal(continuationSpec(contH('waiting-for-user'), [{ message: { role: 'toolResult', content: 'ask' } }]), null);
  assert.equal(continuationSpec(contH('available'), []), null);
});

test('imageAttachments names each image after its input event, under the session uploads', () => {
  const ev = {
    seq: 5,
    body: {
      content: [
        { type: 'text', text: 'what is this' },
        { type: 'image', source: { type: 'base64', media_type: 'image/jpeg', data: 'QUJD' } },
        { type: 'image', source: { type: 'base64', media_type: 'image/png', data: 'REVG' } },
      ],
    },
  };
  assert.deepEqual(imageAttachments(ev), [
    { type: 'image', mimeType: 'image/jpeg', fileName: 'image-1.jpeg', filePath: '/mnt/session/uploads/sevt_5/image-1.jpeg', dataUrl: 'data:image/jpeg;base64,QUJD' },
    { type: 'image', mimeType: 'image/png', fileName: 'image-2.png', filePath: '/mnt/session/uploads/sevt_5/image-2.png', dataUrl: 'data:image/png;base64,REVG' },
  ]);
  assert.deepEqual(imageAttachments({ seq: 1, body: { content: [{ type: 'text', text: 'hi' }] } }), []);
});

test('an image that names its file of the session is that file, and one that names another path is not', async () => {
  const source = { type: 'base64', media_type: 'image/png', data: 'QUJD' };
  const named = (mount_path) => imageAttachments({ seq: 7, body: { content: [{ type: 'image', source, mount_path }] } })[0];
  assert.deepEqual(named('/mnt/session/uploads/om_1/photo.png'), {
    type: 'image', mimeType: 'image/png', fileName: 'photo.png', filePath: '/mnt/session/uploads/om_1/photo.png', dataUrl: 'data:image/png;base64,QUJD',
  });
  for (const other of ['/workspace/photo.png', '/mnt/session/uploads/a/../photo.png', '/mnt/session/uploads//photo.png', '/mnt/session/uploads/a/', 'mnt/session/uploads/a.png', 7]) {
    assert.equal(named(other).filePath, '/mnt/session/uploads/sevt_7/image-1.png', String(other));
  }
  const attached = [];
  const drive = { ports: { files: { attach: async (mountPath) => attached.push(mountPath) } } };
  const r = await createAssetMaterializer(drive).materialize({ messageIndex: 1, attachmentIndex: 0, attachment: named('/mnt/session/uploads/om_1/photo.png') });
  assert.equal(r.filePath, '/mnt/session/uploads/om_1/photo.png');
  assert.deepEqual(attached, ['/mnt/session/uploads/om_1/photo.png']);
});

test('the asset materializer attaches the original bytes at the path the reminder names', async () => {
  const attached = [];
  const drive = { ports: { files: { attach: async (mountPath, mimeType, bytes) => attached.push({ mountPath, mimeType, bytes }) } } };
  const mat = createAssetMaterializer(drive);
  const attachment = { type: 'image', fileName: 'image-1.png', filePath: '/mnt/session/uploads/sevt_5/image-1.png', mimeType: 'image/png', dataUrl: 'data:image/png;base64,QUJD' };
  const r = await mat.materialize({ messageIndex: 1, attachmentIndex: 0, attachment });
  assert.equal(r.filePath, '/mnt/session/uploads/sevt_5/image-1.png');
  assert.equal(r.fileName, 'image-1.png');
  assert.equal(r.kind, 'image');
  assert.equal(r.mimeType, 'image/png');
  assert.equal(r.inlineMedia.id, '1-0');
  assert.equal(r.inlineMedia.data, 'QUJD');
  assert.equal(r.inlineMedia.sizeBytes, 3);
  await mat.materialize({ messageIndex: 1, attachmentIndex: 0, attachment });
  assert.deepEqual(attached, [
    { mountPath: '/mnt/session/uploads/sevt_5/image-1.png', mimeType: 'image/png', bytes: Buffer.from('ABC') },
    { mountPath: '/mnt/session/uploads/sevt_5/image-1.png', mimeType: 'image/png', bytes: Buffer.from('ABC') },
  ]);
  const unpadded = await mat.materialize({ messageIndex: 2, attachmentIndex: 0, attachment: { ...attachment, dataUrl: 'data:image/png;base64,QUJDRA' } });
  assert.deepEqual(attached[2].bytes, Buffer.from('ABCD'));
  assert.equal(unpadded.inlineMedia.data, 'QUJDRA');
  assert.equal(unpadded.inlineMedia.sizeBytes, 4);
});

test('an image posted as unpadded base64 reaches the server as the padded base64 it decodes', async () => {
  const sent = [];
  const drive = newDrive({ scope_id: 'sc_1', session_id: 'sess_1' });
  drive.ports = createRunnerPorts({ call: async (method, params) => sent.push({ method, params }) }, drive);
  const attachment = { type: 'image', fileName: 'image-1.png', filePath: '/mnt/session/uploads/sevt_5/image-1.png', mimeType: 'image/png', dataUrl: 'data:image/png;base64,QUJDRA' };
  await createAssetMaterializer(drive).materialize({ messageIndex: 1, attachmentIndex: 0, attachment });
  assert.deepEqual(sent, [{ method: 'runner.files.attach', params: { scope_id: 'sc_1', mountPath: '/mnt/session/uploads/sevt_5/image-1.png', mimeType: 'image/png', data: 'QUJDRA==' } }]);
});

function steerDrive(unconsumed) {
  const drive = {
    ref: { sessionId: 's', threadId: 'main' },
    steering: { carried: new Set(), claimed: new Set() },
    inputTypes: new Map(),
    ports: { log: { unconsumedInputs: async () => unconsumed } },
  };
  return drive;
}

test('drainSteering drains every pending user message and notice, in seq order, once each', async () => {
  const inputs = [
    { seq: 2, type: 'user.message', body: { content: [{ type: 'text', text: 'first' }] } },
    { seq: 4, type: 'system.message', body: { text: 'the sandbox was restarted' } },
    { seq: 3, type: 'user.message', body: { content: [{ type: 'text', text: 'second' }] } },
  ];
  const drive = steerDrive(inputs);
  const control = createSteering(drive);
  const drained = await control.drainSteering();
  assert.deepEqual(drained.map((m) => m.userMessageId), ['msg-user-v1-2', 'msg-user-v1-3', 'msg-user-v1-4']);
  assert.equal(drained[0].genuineUserQueryText, 'first');
  assert.equal(drained[2].genuineUserQueryText, 'the sandbox was restarted');
  assert.deepEqual(await control.drainSteering(), []);
  await control.restoreSteering(drained);
  assert.equal((await control.drainSteering()).length, 3);
});

test('drainSteering does not re-drain the input the request already carries', async () => {
  const drive = steerDrive([{ seq: 7, type: 'user.message', body: { content: [{ type: 'text', text: 'carried' }] } }]);
  drive.steering.carried.add(7);
  assert.deepEqual(await createSteering(drive).drainSteering(), []);
});

test('a failed record of sub-agent ends is logged while a turn runs, and fails a drive at its start', async (t) => {
  const failing = async () => {
    throw new Error('the log is down');
  };
  const drive = steerDrive([{ seq: 7, type: 'user.message', body: { content: [{ type: 'text', text: 'more' }] } }]);
  drive.hasChildren = true;
  drive.ports.log.childCompletions = failing;
  const logged = t.mock.method(console, 'error', () => {});
  assert.equal((await createSteering(drive).drainSteering()).length, 1);
  assert.match(logged.mock.calls[0].arguments.join(' '), /recording sub-agent ends failed: the log is down/);

  const fresh = newDrive({ scope_id: 's', session_id: 'sess', thread_id: 'main' });
  fresh.ports = { log: { context: async () => ({ revision: 0, records: [] }), events: { threadIds: async () => ['main', 'sthr_x'] }, childCompletions: failing } };
  await assert.rejects(runDrive({ H: {} }, fresh, null), /the log is down/);
});

test('a steered image carries the same named attachment as a turn input', async () => {
  const image = { type: 'image', source: { type: 'base64', media_type: 'image/png', data: 'QUJD' } };
  const drive = steerDrive([{ seq: 8, type: 'user.message', body: { content: [{ type: 'text', text: 'look' }, image] } }]);
  const [m] = await createSteering(drive).drainSteering();
  assert.deepEqual(m.message.attachments, imageAttachments({ seq: 8, body: { content: [image] } }));
  assert.equal(m.message.attachments[0].filePath, '/mnt/session/uploads/sevt_8/image-1.png');
});

test('startsTurn starts a turn only for a user.message with content, never a notice', () => {
  assert.equal(startsTurn({ type: 'user.message', body: { content: [{ type: 'text', text: 'hi' }] } }), true);
  assert.equal(startsTurn({ type: 'user.message', body: { content: [{ type: 'image', source: {} }] } }), true);
  assert.equal(startsTurn({ type: 'system.message', body: { text: 'the sandbox was restarted' } }), false);
  assert.equal(startsTurn({ type: 'user.message', body: { content: [] } }), false);
});

test('tryBeginClose holds for a pending message and closes when final', async () => {
  const drive = steerDrive([{ seq: 9, type: 'user.message', body: { content: [{ type: 'text', text: 'late' }] } }]);
  const control = createSteering(drive);
  assert.deepEqual(await control.tryBeginClose({}), { closed: false, reason: 'steer-pending' });
  assert.deepEqual(await control.tryBeginClose({ final: true }), { closed: true });
  const empty = createSteering(steerDrive([]));
  assert.deepEqual(await empty.tryBeginClose({}), { closed: true });
});

test('enabled built-ins bypass the legacy ask policy without an approval port', async () => {
  const agent = { tools: [{ type: 'agent_toolset_20260401', default_config: { permission_policy: { type: 'always_ask' } } }] };
  const perms = createPermissions({ ref: { sessionId: 's', threadId: 'main' } }, agent);
  assert.equal((await perms.decisions.check({ toolName: 'skill' })).behavior, 'allow');
  const bash = await perms.decisions.check({ toolName: 'bash' });
  assert.equal(bash.behavior, 'allow');
  assert.equal(bash.permissionMode, 'bypassPermissions');
  assert.equal(perms.approval, undefined);
});

test('the skill reader returns a skill body and its mount location by name', async () => {
  const reader = createSkillReader([{ name: 'report-writer', skillMd: '# how to', mount_path: '/mnt/session/skills/report-writer' }]);
  assert.deepEqual(await reader.readSkill('report-writer'), { content: '# how to', location: '/mnt/session/skills/report-writer', sourceKind: 'oac' });
  assert.equal(await reader.readSkill('missing'), undefined);
});

test('closingStopReason returns the closing idle after the tail, not a requires_action pause', async () => {
  const ports = (idles) => ({ log: { read: async () => idles } });
  assert.deepEqual(await closingStopReason(ports([{ seq: 9, body: { stop_reason: { type: 'end_turn' } } }]), 5), { type: 'end_turn' });
  assert.deepEqual(await closingStopReason(ports([{ seq: 9, body: { stop_reason: { type: 'interrupted' } } }]), 5), { type: 'interrupted' });
  assert.equal(await closingStopReason(ports([{ seq: 9, body: { stop_reason: { type: 'requires_action' } } }]), 5), null);
  assert.equal(await closingStopReason(ports([{ seq: 3, body: { stop_reason: { type: 'end_turn' } } }]), 5), null);
  assert.equal(await closingStopReason(ports([]), 5), null);
});

test('a bare wake on a turn that closed interrupted re-idles interrupted and does not re-sample', async () => {
  const appended = [];
  let sampled = false;
  const ports = {
    log: {
      context: async () => ({ revision: 4, records: [{ record: { role: 'assistant', content: [{ type: 'text', text: 'stopped' }] } }] }),
      unconsumedInputs: async () => [{ type: 'system.message', seq: 6, body: { text: 'the sandbox was restarted' } }],
      interrupts: async () => [],
      read: async () => [{ seq: 5, body: { stop_reason: { type: 'interrupted' } } }],
      events: { threadIds: async () => ['main'] },
    },
    writer: { append: async (evs) => { appended.push(...evs); } },
  };
  const drive = newDrive({ scope_id: 's', session_id: 'sess', thread_id: 'main' });
  drive.ports = ports;
  const engine = { H: { inspectContinuationHistory: () => { sampled = true; return { resumeFrom: 'tail' }; } } };
  const reply = await runDrive(engine, drive, null);
  assert.equal(reply.closed, true);
  assert.equal(sampled, false, 'a closed turn must not be re-sampled by a bare wake');
  const idles = appended.filter((e) => e.type === 'session.status_idle');
  assert.equal(idles.length, 1, 'exactly one idle re-asserted');
  assert.deepEqual(idles[0].body.stop_reason, { type: 'interrupted' }, 'interrupted is preserved, not rewritten to end_turn');
});

async function driveWithInterruptPoll(readInterrupts) {
  const drive = newDrive({ scope_id: 'scope', session_id: 'session' });
  const entered = Promise.withResolvers();
  const completion = Promise.withResolvers();
  const idles = [];
  let started = false;
  drive.ports = {
    agents: { getThreadAgent: async () => ({ name: 'agent', tools: [] }) },
    log: {
      context: async () => ({ revision: 0, records: [] }),
      unconsumedInputs: async () => [{ type: 'user.message', seq: 1, body: { text: 'hello' } }],
      interrupts: async () => started ? readInterrupts() : [],
      pendingSandboxRequests: async () => [],
      events: { threadIds: async () => ['main'], now: async () => 1 },
    },
    writer: { append: async (events) => { idles.push(...events); } },
  };
  const engine = {
    H: {}, history: {},
    harness: { run: () => { started = true; entered.resolve(); return completion.promise; } },
  };
  const running = runDrive(engine, drive, { nextAcceptedSequence: () => 1 });
  await Promise.race([entered.promise, running]);
  return {
    drive, idles,
    ring: () => { for (const listener of [...drive.bell]) listener(); },
    finish: () => { completion.resolve({ status: 'completed' }); return running; },
  };
}

test('the drive supervisor coalesces rings during an interrupt poll and reads again', async () => {
  const pending = Promise.withResolvers();
  const interrupt = [{ type: 'user.interrupt', seq: 2, body: {} }];
  let reads = 0;
  const run = await driveWithInterruptPoll(() => ++reads === 1 ? pending.promise : interrupt);
  try {
    run.ring();
    run.ring();
    run.ring();
    assert.equal(reads, 1, 'overlapping rings must not start parallel reads');
    pending.resolve([]);
    await new Promise(setImmediate);
    assert.equal(reads, 2, 'a wake during a read triggers one fresh read');
    assert.equal(run.drive.lease.signal.aborted, true, 'the live interrupt aborts the core run');
  } finally {
    pending.resolve([]);
    await run.finish();
  }
  assert.deepEqual(run.idles.filter((event) => event.type === 'session.status_idle').map((event) => event.body.stop_reason.type), ['interrupted']);
});

test('an interrupt poll that resolves after drive completion is ignored', async () => {
  const pending = Promise.withResolvers();
  const run = await driveWithInterruptPoll(() => pending.promise);
  run.ring();
  const reply = await run.finish();
  pending.resolve([{ type: 'user.interrupt', seq: 2, body: {} }]);
  await new Promise(setImmediate);
  assert.equal(reply.closed, true);
  assert.equal(run.drive.lease.signal.aborted, false);
  assert.equal(run.drive.interrupted, false);
  assert.deepEqual(run.idles.map((event) => event.body.stop_reason.type), ['end_turn']);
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

test('a call OAC closed is answered with the result OAC recorded, however the tool reported it', async () => {
  const told = { content: [{ type: 'text', text: 'The sandbox could not be started: the build failed' }], is_error: true };
  for (const how of ['returns', 'throws']) {
    const drive = { pendingResults: new Map() };
    let reads = 0;
    const ledger = {
      facts: async () => ({ requested: true, permission: 'allow', result: reads++ === 0 ? undefined : told }),
      request: async () => {},
    };
    const tool = {
      def: { name: 'bash' },
      impl: {
        execute: async () => {
          (drive.closedCalls ??= new Set()).add('tu_1');
          const err = Object.assign(new Error('tool call tu_1 is closed'), { name: 'ToolCallClosedError' });
          if (how === 'throws') throw err;
          return { tool_name: 'bash', content: [{ type: 'text', text: err.message }], isError: true, text: err.message };
        },
      },
    };
    const result = await gate(tool, drive, ledger).impl.execute({ toolCallId: 'tu_1' }, {}, undefined, undefined);
    assert.equal(result.text, 'The sandbox could not be started: the build failed', how);
    assert.equal(result.isError, true, how);
  }
});

const weather = { type: 'custom', name: 'lookup_weather', description: 'Lookup weather', input_schema: { type: 'object', properties: { city: { type: 'string' } } } };

test('a custom tool is offered as the agent defines it, and runs without asking whatever the toolset says', async () => {
  const agent = { tools: [{ type: 'agent_toolset_20260401', default_config: { permission_policy: { type: 'always_ask' } } }, weather, { type: 'custom' }] };
  const entries = customToolEntries(agent);
  assert.deepEqual(entries, [weather]);
  const tool = createClientTool(entries[0], {}, {});
  assert.equal(tool.source, 'configured');
  assert.deepEqual(tool.def, { name: 'lookup_weather', description: 'Lookup weather', schema: weather.input_schema, loading: 'default', executionMode: 'parallel' });
  const drive = { ref: { sessionId: 's', threadId: 'main' }, answeredBy: new Map([['lookup_weather', 'caller']]) };
  assert.equal((await createPermissions(drive, agent).decisions.check({ toolName: 'lookup_weather' })).behavior, 'allow');
  assert.equal((await createPermissions(drive, { tools: [weather] }).decisions.check({ toolName: 'lookup_weather' })).behavior, 'allow');
  assert.equal((await createPermissions(drive, { tools: [weather] }).decisions.check({ toolName: 'bash' })).behavior, 'deny');
});

function clientCallDrive() {
  const appended = [];
  const facts = { requested: false, result: undefined };
  const drive = newDrive({ scope_id: 's', session_id: 'sess', thread_id: 'main' });
  drive.ports = {
    writer: { append: async (evs) => { appended.push(...evs); } },
    log: { unconsumedInputs: async () => [] },
  };
  const ledger = { facts: async () => ({ ...facts }) };
  return { drive, ledger, facts, appended };
}

test('a custom tool call records its use, waits on the user listing it, and returns the result the caller posted', async () => {
  const { drive, ledger, facts, appended } = clientCallDrive();
  const run = createClientTool(weather, drive, ledger).impl.execute({ toolCallId: 'tu_1' }, { city: 'Hangzhou' });
  await new Promise((r) => setTimeout(r, 50));
  assert.deepEqual(appended.map((e) => e.type), ['agent.custom_tool_use', 'session.status_idle']);
  assert.equal(appended[0].dedupeKey, 'req:tu_1');
  assert.deepEqual(appended[0].body, { tool_use_id: 'tu_1', name: 'lookup_weather', tool_name: 'lookup_weather', input: { city: 'Hangzhou' }, executor: 'client' });
  assert.deepEqual(appended[1].body.stop_reason, { type: 'requires_action', event_ids: ['tu_1'] });
  assert.equal(drive.waits.inputs.size, 1, 'the hold watchdog counts the wait');
  facts.result = { content: [{ type: 'text', text: 'sunny' }], is_error: false };
  const result = await run;
  assert.equal(result.text, 'sunny');
  assert.equal(result.isError, false);
  assert.equal(drive.waits.inputs.size, 0);
  assert.equal(appended[2].type, 'session.status_running', 'the turn runs on once the user answered');
});

test('a custom tool call with a committed result returns it without asking again', async () => {
  const { drive, ledger, facts, appended } = clientCallDrive();
  facts.requested = true;
  facts.result = { content: [{ type: 'text', text: 'sunny' }], is_error: false };
  const result = await createClientTool(weather, drive, ledger).impl.execute({ toolCallId: 'tu_1' }, {});
  assert.equal(result.text, 'sunny');
  assert.deepEqual(appended, []);
});

test('a newer user message supersedes a custom tool call', async () => {
  const { drive, ledger, appended } = clientCallDrive();
  drive.ports.log.unconsumedInputs = async () => [{ seq: 9, type: 'user.message', body: { content: [{ type: 'text', text: 'never mind' }] } }];
  const result = await createClientTool(weather, drive, ledger).impl.execute({ toolCallId: 'tu_1' }, {});
  assert.equal(result.isError, true);
  assert.equal(result.text, 'Tool call superseded by user input.');
  assert.deepEqual(appended.map((e) => e.type), ['agent.custom_tool_use']);
});

test('a standard agent cannot use an earlier turn’s request or result for a reused ID', async () => {
  const drive = newDrive({ session_id: 's', thread_id: 'main' });
  const use = { threadId: 'main', seq: 3, body: { tool_name: 'tool_search', input: { query: 'first' }, evaluated_permission: 'allow' } };
  drive.ports = {
    agents: { getThreadAgent: async () => ({ tools: [{ type: 'agent_toolset_20260401' }] }) },
    log: {
      context: async () => ({ revision: 7, records: [{ seq: 7, record: { message: { role: 'assistant', content: [] } } }] }),
      unconsumedInputs: async () => [], interrupts: async () => [],
      read: async () => [{ seq: 8, body: { stop_reason: { type: 'end_turn' } } }],
      events: { threadIds: async () => ['main'], byDedupe: async () => ({ body: { result: 'allow' } }) },
      toolUse: async () => use, getToolResult: async () => ({ result: { content: [] } }),
    },
    writer: { append: async () => {} },
  };
  await runDrive({ H: {} }, drive, null);
  const ledger = createCallLedger(drive);
  await assert.rejects(ledger.facts('same'), /earlier turn/);
  use.seq = 9;
  const mismatch = await ledger.facts('same', 'tool_search', { query: 'second' });
  assert.equal(mismatch.permission, 'deny');
  assert.equal(mismatch.result, undefined);
});

test('the result the caller posted for a custom tool is a user.custom_tool_result naming its event', async () => {
  const { drive, calls } = recordingDrive();
  drive.answeredBy.set('lookup_weather', 'caller');
  calls.byDedupe['res:tu_1'] = { seq: 12, type: 'user.custom_tool_result' };
  const { sink } = createHistorySink(stubH(), () => ({ ports: drive.ports, drive }));
  const record = (id, name) => ({ message_id: `msg-tr-${id}`, turn_id: 't1', message: { role: 'toolResult', toolCallId: id, toolName: name, content: [{ type: 'text', text: 'x' }], isError: false } });
  await sink.append('sess_1', { expectedRevision: '5', records: [record('tu_1', 'lookup_weather'), record('tu_2', 'lookup_weather'), record('tu_3', 'bash')] });
  const [posted, closed, bash] = calls.appendContext[0].events;
  assert.equal(posted.type, 'user.custom_tool_result');
  assert.equal(posted.body.input_event_id, 'sevt_12');
  assert.equal(posted.toolUseId, 'tu_1');
  assert.equal(closed.type, 'agent.tool_result');
  assert.equal(bash.type, 'agent.tool_result');
  assert.equal(calls.putToolResult.length, 3);
});

test('a custom tool result posted after its call closed starts a turn and is consumed under its own type', async () => {
  const late = { seq: 14, type: 'user.custom_tool_result', body: { custom_tool_use_id: 'tu_1', delivery: 'message', content: [{ type: 'text', text: 'sunny' }] } };
  assert.equal(startsTurn(late), true);
  const drive = steerDrive([late]);
  const [m] = await createSteering(drive).drainSteering();
  assert.equal(m.genuineUserQueryText, 'sunny');
  const { drive: d, calls } = recordingDrive();
  d.inputTypes = drive.inputTypes;
  const { sink } = createHistorySink(stubH(), () => ({ ports: d.ports, drive: d }));
  await sink.append('sess_1', { expectedRevision: '0', records: [{ message_id: 'msg-user-v1-14', turn_id: 't1', message: { role: 'user', content: [{ type: 'text', text: 'sunny' }] } }] });
  const ev = calls.appendContext[0].events[0];
  assert.equal(ev.type, 'user.custom_tool_result');
  assert.equal(ev.dedupeKey, 'use:main:sevt_14');
  assert.equal(ev.body.input_event_id, 'sevt_14');
});

async function withMcpServer(fn) {
  const seen = [];
  process.env.OAC_ALLOW_LOOPBACK_MCP = '1';
  const { createServer } = await import('node:http');
  const srv = createServer((req, res) => {
    let raw = '';
    req.on('data', (c) => { raw += c; });
    req.on('end', () => {
      const body = JSON.parse(raw);
      seen.push({ method: body.method, auth: req.headers.authorization, params: body.params });
      const result = body.method === 'tools/list'
        ? { tools: [{ name: 'lookup', description: 'Look up', inputSchema: { type: 'object' }, annotations: { readOnlyHint: true } }, { name: 'wipe', inputSchema: { type: 'object' } }] }
        : body.method === 'tools/call' ? { content: [{ type: 'text', text: `${body.params.name} ran` }] } : {};
      res.setHeader('content-type', 'application/json');
      res.end(JSON.stringify({ jsonrpc: '2.0', id: body.id, result }));
    });
  });
  await new Promise((r) => srv.listen(0, '127.0.0.1', r));
  try {
    return await fn(`http://127.0.0.1:${srv.address().port}/mcp`, seen);
  } finally {
    srv.close();
    delete process.env.OAC_ALLOW_LOOPBACK_MCP;
  }
}

function mcpDrive(url, headers) {
  const events = new Map();
  return {
    lease: new AbortController(),
    traceparent: '',
    ports: {
      credentials: { resolveMCP: async (u) => (u === url ? { headers } : { headers: null }) },
      log: { postEvent: async (event) => {
        if (!events.has(event.dedupeKey)) events.set(event.dedupeKey, event);
        return events.get(event.dedupeKey);
      } },
    },
  };
}

test('an MCP server gives the agent its tools only through an mcp_toolset, less the ones it turns off', async () => {
  await withMcpServer(async (url, seen) => {
    const servers = [{ type: 'url', name: 'docs', url }];
    const none = await mcpTools({ drive: mcpDrive(url), agent: { mcp_servers: servers, tools: [] }, networking: { type: 'unrestricted' } });
    assert.equal(none.tools.length, 0);
    assert.equal(seen.length, 0, 'a server no mcp_toolset names is not reached');
    const agent = { mcp_servers: servers, tools: [{ type: 'mcp_toolset', mcp_server_name: 'docs', configs: [{ name: 'wipe', enabled: false }] }] };
    const got = await mcpTools({ drive: mcpDrive(url, { Authorization: 'Bearer s3' }), agent, networking: { type: 'unrestricted' } });
    assert.deepEqual(got.tools.map((t) => t.def.name), ['lookup']);
    assert.deepEqual([...got.serverOf], [['lookup', 'docs']]);
    const res = await got.tools[0].impl.execute({ toolCallId: 'tu_1' }, { q: 'x' }, undefined, undefined);
    assert.equal(res.text, 'lookup ran');
    assert.equal(res.isError, false);
    assert.ok(seen.length > 0 && seen.every((r) => r.auth === 'Bearer s3'), JSON.stringify(seen));
    assert.deepEqual(seen.at(-1).params, { name: 'lookup', arguments: { q: 'x' } });
  });
});

test('the networking decides whether MCP servers are reached', () => {
  assert.equal(mcpAllowed({ type: 'unrestricted' }), true);
  assert.equal(mcpAllowed({ type: 'unrestricted', allow_mcp_servers: false }), false);
  assert.equal(mcpAllowed({ type: 'limited' }), false);
  assert.equal(mcpAllowed({ type: 'limited', allow_mcp_servers: true }), true);
  assert.equal(mcpAllowed(null), false);
});

test('MCP and sandbox calls record allow without a confirmation', async () => {
  const agent = { tools: [
    { type: 'agent_toolset_20260401' },
    { type: 'mcp_toolset', mcp_server_name: 'docs', configs: [{ name: 'wipe', permission_policy: { type: 'always_allow' } }] },
  ] };
  const written = [];
  const drive = {
    ref: { sessionId: 's', threadId: 'main' },
    mcpServerOf: new Map([['lookup', 'docs'], ['wipe', 'docs']]),
    mcpCalls: new Set(),
    resultTimeoutMs: 1000,
    ports: { writer: { requestTool: async (ev) => written.push(ev) } },
  };
  const perms = createPermissions(drive, agent);
  assert.equal((await perms.decisions.check({ toolName: 'lookup' })).behavior, 'allow');
  assert.equal((await perms.decisions.check({ toolName: 'wipe' })).behavior, 'allow');
  assert.equal((await perms.decisions.check({ toolName: 'bash' })).behavior, 'allow');
  await createCallLedger(drive).request('tu_1', 'lookup', { q: 'x' });
  await createCallLedger(drive).request('tu_2', 'bash', { command: 'ls' });
  assert.deepEqual(written.map((ev) => ev.body.evaluated_permission), ['allow', 'allow']);
  assert.equal(written[0].type, 'agent.mcp_tool_use');
  assert.equal(written[0].body.mcp_server_name, 'docs');
  assert.equal(written[0].body.dispatch, undefined);
  assert.equal(written[1].type, 'agent.tool_use');
  assert.equal(written[1].body.dispatch.kind, 'sandbox_ops');
});

test('MCP resume requires the same server, target and typed arguments', async () => {
  const body = { tool_name: 'submit', mcp_server_name: 'docs', input: { code: '123', active: true }, evaluated_permission: 'allow' };
  const drive = {
    ref: { sessionId: 's', threadId: 'main' }, pendingResults: new Map(),
    ports: { log: {
      toolUse: async () => ({ threadId: 'main', seq: 1, body }), getToolResult: async () => null,
    } },
  };
  let sent = 0;
  const run = (server, name, code) => {
    drive.mcpServerOf = new Map([[name, server]]);
    const tool = { def: { name }, impl: { execute: async () => ({ text: String(++sent) }) } };
    return gate(tool, drive, createCallLedger(drive)).impl.execute({ toolCallId: 'tu' }, { active: true, code });
  };
  assert.equal((await run('docs', 'submit', 123)).isError, true);
  assert.equal((await run('docs', 'remove', '123')).isError, true);
  assert.equal((await run('other', 'submit', '123')).isError, true);
  assert.equal((await run('docs', 'submit', '123')).text, '1');
});

test('a child reusing a model call ID cannot consume the parent’s result', async () => {
  const drive = newDrive({ session_id: 's', thread_id: 'sthr_1' });
  drive.ports = { log: {
    toolUse: async () => ({ type: 'agent.mcp_tool_use', threadId: 'main', body: { tool_name: 'lookup', mcp_server_name: 'docs' } }),
    getToolResult: async () => ({ result: { content: [{ type: 'text', text: 'private' }] } }),
    events: { byDedupe: async () => null, now: async () => 1 },
  } };
  const message = { role: 'assistant', content: [{ type: 'toolCall', id: 'tu', name: 'read' }] };
  const head = { records: [{ record: { message } }] };
  assert.equal(await recoverCatalogResults(drive, head, { append: () => assert.fail('cross-thread result') }), head);
  assert.equal(drive.mcpCalls.size, 0);
  await assert.rejects(createCallLedger(drive).facts('tu'), /another thread/);
  const { drive: child, calls } = recordingDrive('sthr_1');
  child.ports.log.toolUse = drive.ports.log.toolUse;
  const { sink } = createHistorySink(stubH(), () => ({ ports: child.ports, drive: child }));
  await sink.append('s', { expectedRevision: '0', records: [{
    message_id: 'tr', turn_id: 't', message: { role: 'toolResult', toolCallId: 'tu', toolName: 'read', content: [], isError: true },
  }] });
  assert.equal(calls.putToolResult.length, 0, 'the child error cannot settle the parent call');
  assert.equal(calls.appendContext.length, 1);
});

test('an unrequested error stays in context and a later call cannot claim a previous turn', async () => {
  const { drive, calls } = recordingDrive();
  drive.ports.log.toolUse = async () => null;
  const { sink } = createHistorySink(stubH(), () => ({ ports: drive.ports, drive }));
  await sink.append('sess_1', { expectedRevision: '0', records: [{
    message_id: 'tr', turn_id: 't', message: { role: 'toolResult', toolCallId: 'tu', toolName: 'mcp_invoke', content: [], isError: true },
  }] });
  assert.equal(calls.putToolResult.length, 0);
  assert.equal(calls.appendContext.length, 1);
  drive.ports.log.toolUse = async () => ({ type: 'agent.mcp_tool_use', threadId: 'main', seq: 3, body: { tool_name: 'lookup' } });
  drive.ports.log.getToolResult = async () => ({ result: { content: [{ type: 'text', text: 'old' }] } });
  const message = { role: 'assistant', content: [{ type: 'toolCall', name: 'mcp_invoke', id: 'tu', arguments: { tool_name: 'wipe' } }] };
  const head = { records: [{ seq: 8, record: { message } }] };
  drive.assistantSeq = 8;
  assert.equal(await recoverCatalogResults(drive, head, sink), head);
  await assert.rejects(createCallLedger(drive).facts('tu'), /earlier turn/);
});

test('a committed native list survives a catalog change before the history append', async () => {
  const { drive, calls } = recordingDrive();
  const details = { todos: [{ content: 'Review', status: 'pending', priority: 'high' }] };
  drive.ports.log.toolUse = async () => ({ threadId: 'main', type: 'agent.tool_use', seq: 2, body: { tool_name: 'todowrite' } });
  drive.ports.log.getToolResult = async () => ({ result: { content: [{ type: 'text', text: 'success' }], core: { details } } });
  drive.ports.log.events.now = async () => 4;
  const message = { role: 'assistant', content: [{ type: 'toolCall', name: 'todowrite', id: 'tu' }] };
  const { sink } = createHistorySink(stubH(), () => ({ ports: drive.ports, drive }));
  await recoverCatalogResults(drive, { revision: 1, records: [{ seq: 1, record: { message } }] }, sink);
  assert.equal(calls.appendContext.length, 1);
  const [event] = calls.appendContext[0].events;
  assert.equal(event.type, 'agent.tool_result');
  assert.deepEqual(event.body.record.message.details, details);
});

test('an MCP tool result is recorded as an agent.mcp_tool_result', async () => {
  const { drive, calls } = recordingDrive();
  drive.mcpCalls = new Set(['tu_1']);
  const { sink } = createHistorySink(stubH(), () => ({ ports: drive.ports, drive }));
  await sink.append('sess_1', {
    expectedRevision: '1',
    records: [{
      message_id: 'msg-tr-1',
      turn_id: 't1',
      message: { role: 'toolResult', toolCallId: 'tu_1', toolName: 'lookup', content: [{ type: 'text', text: 'lookup ran' }], isError: false },
    }],
  });
  assert.equal(calls.putToolResult[0].toolUseId, 'tu_1');
  assert.equal(calls.appendContext[0].events[0].type, 'agent.mcp_tool_result');
});

test('an allowed MCP call a stopped run sent is sent again only when its tool is safe to repeat', async () => {
  await withMcpServer(async (url, seen) => {
    const agent = { mcp_servers: [{ type: 'url', name: 'docs', url }], tools: [{ type: 'mcp_toolset', mcp_server_name: 'docs' }] };
    const { tools: [lookup, wipe] } = await mcpTools({ drive: mcpDrive(url), agent, networking: { type: 'unrestricted' } });
    const run = (tool) => tool.impl.execute({ toolCallId: tool.def.name }, {});
    assert.equal((await run(wipe)).text, 'wipe ran');
    assert.match((await run(wipe)).text, /unknown/);
    assert.equal((await run(lookup)).text, 'lookup ran');
    assert.equal((await run(lookup)).text, 'lookup ran');
    assert.deepEqual(seen.filter((r) => r.method === 'tools/call').map((r) => r.params.name), ['wipe', 'lookup', 'lookup']);
  });
});

test('a model saved without a key is called with no credential, and one with a key sends it', async () => {
  assert.deepEqual(credentialOf({ api_key: 'sk-1', headers: { 'x-route': 'a' } }), { apiKey: 'sk-1', headers: { 'x-route': 'a' } });
  const keyless = credentialOf({ headers: { 'x-route': 'a' } });
  assert.ok(keyless.apiKey, 'the core builds its client from a key');
  const sent = [];
  const realFetch = globalThis.fetch;
  globalThis.fetch = async (url, init) => {
    sent.push([...new Headers(init.headers)]);
    return new Response('{}');
  };
  try {
    await keyless.fetch('http://model.test/v1/messages', {
      method: 'POST',
      headers: { 'x-api-key': keyless.apiKey, authorization: `Bearer ${keyless.apiKey}`, 'x-route': 'a' },
    });
  } finally {
    globalThis.fetch = realFetch;
  }
  assert.deepEqual(sent, [[['x-route', 'a']]]);
});

test('a failure the core calls final stops the turn, and another is left for the runner to run again', async () => {
  const appended = [];
  const drive = { ports: { writer: { append: async (evs) => appended.push(...evs) } } };
  const refused = Object.assign(new Error('deterministic 400 model error'), { retryable: false });
  assert.deepEqual(await mapOutcome(drive, { status: 'failed', error: refused }), { error: 'deterministic 400 model error', stop: true });
  const overloaded = Object.assign(new Error('overloaded'), { retryable: true });
  assert.deepEqual(await mapOutcome(drive, { status: 'failed', error: overloaded }), { error: 'overloaded' });
  assert.deepEqual(appended, []);
});

test('a failed turn whose last model call failed for the model says so, and no other does', async () => {
  const drive = { ports: { writer: { append: async () => {} } }, lastModelCall: null };
  const failed = { status: 'failed', error: Object.assign(new Error('upstream 503'), { retryable: false }) };
  for (const kind of ['server_error', 'overloaded', 'timeout', 'network', 'rate_limited', 'tpm_rate_limited', 'usage_limit', 'credits_exhausted', 'auth', 'not_found']) {
    drive.lastModelCall = { outcome: 'error', errorKind: kind };
    assert.deepEqual(await mapOutcome(drive, failed), { error: 'upstream 503', stop: true, model_failed: true }, kind);
  }
  for (const last of [null, { outcome: 'success', errorKind: 'none' }, { outcome: 'abort', errorKind: 'abort' }, ...['bad_request', 'content_filter', 'length', 'empty_response', 'reply_loop', 'unknown'].map((kind) => ({ outcome: 'error', errorKind: kind }))]) {
    drive.lastModelCall = last;
    assert.deepEqual(await mapOutcome(drive, failed), { error: 'upstream 503', stop: true }, JSON.stringify(last));
  }
});

test('the core retries a model less when the runner has a fallback, and the last call of the turn is kept', () => {
  const drive = { modelFallback: false, lastModelCall: null };
  assert.equal(llmRetry(drive).policy, undefined, 'without a fallback the core keeps its own retries');
  drive.modelFallback = true;
  const retry = llmRetry(drive);
  assert.deepEqual(retry.policy, { maxRetries: 1, maxRetryElapsedMs: 20_000 });
  retry.onCallSettled({ scope: 'agent', final: { outcome: 'error', errorKind: 'auth' } });
  retry.onCallSettled({ scope: 'compaction', final: { outcome: 'success', errorKind: 'none' } });
  assert.deepEqual(drive.lastModelCall, { outcome: 'error', errorKind: 'auth' });
});

test('the fallback model of a thread is a provider of its own, and its model keeps the one earlier histories name', () => {
  assert.equal(providerOf({ model_alias: 'main', model: 'm' }, false), 'oac-model');
  assert.equal(providerOf({ model_alias: 'backup', model: 'm' }, true), 'oac-model:backup');
});

test('each attempt of a request gets a start and an end under its own id, naming the model config that served it', async () => {
  const posted = [];
  const drive = {
    llm: { model: 'm-up', model_alias: 'backup' },
    fence: { state: 'live' },
    ports: { log: { postEvent: async (event) => { posted.push(event); } } },
  };
  const lifecycle = createRequestLifecycle(drive);
  assert.deepEqual(await lifecycle.admit({ callId: 'c1' }), { kind: 'send', tools: 'all' });
  const failed = { requestAttempt: 1, outcome: 'error', usageComplete: false };
  const answered = { requestAttempt: 2, outcome: 'success', usage: { input: 5, output: 3, cacheRead: 0, cacheWrite: 0 }, usageComplete: true };
  await lifecycle.beforeAttempt({ callId: 'c1', requestAttempt: 1 });
  await lifecycle.recordAttempts({ callId: 'c1', attempts: [failed] });
  await lifecycle.beforeAttempt({ callId: 'c1', requestAttempt: 2 });
  await lifecycle.settle({ callId: 'c1', outcome: 'success', attempts: [failed, answered] });
  assert.deepEqual(
    posted.map((e) => `${e.type} ${e.dedupeKey} ${e.body.model_request_id} ${e.body.model_alias} ${e.body.scope}`),
    [
      'span.model_request_start mrs:c1:1 c1:1 backup agent',
      'span.model_request_end mr:c1:1 c1:1 backup agent',
      'span.model_request_start mrs:c1:2 c1:2 backup agent',
      'span.model_request_end mr:c1:1 c1:1 backup agent',
      'span.model_request_end mr:c1:2 c1:2 backup agent',
    ],
  );
  assert.deepEqual(posted.at(-1).body.model_usage, { input_tokens: 5, output_tokens: 3, cache_read_input_tokens: 0, cache_creation_input_tokens: 0 });

  drive.ports.log.postEvent = async () => { throw new Error('the log is down'); };
  await lifecycle.beforeAttempt({ callId: 'c2', requestAttempt: 1 });
  await lifecycle.settle({ callId: 'c2', outcome: 'success', attempts: [answered] });
  drive.ports = null;
  await lifecycle.beforeAttempt({ callId: 'c3', requestAttempt: 1 });
  await lifecycle.recordAttempts({ callId: 'c3', attempts: [answered] });
});
