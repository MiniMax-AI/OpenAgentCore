// One drive: read the thread's context and unconsumed inputs, decide what the core should run
// (a new turn from an input, a continuation of pending tool calls, a tail re-entry, or nothing),
// run it once against a fresh scope, and map the core's outcome back to OAC's status and the
// driver's reply. Nothing here survives the process; recovery reads only OAC events.

import { randomUUID } from 'node:crypto';
import { buildRunScope } from './scope.mjs';
import { createOpsCompute } from './compute.mjs';
import { createCallLedger } from './calls.mjs';

const USER_MSG_ID = (seq) => `msg-user-v1-${seq}`;

export function newDrive(params, peer) {
  return {
    scopeId: params.scope_id,
    ref: { sessionId: params.session_id, threadId: params.thread_id || 'main' },
    llm: params.llm || {},
    holdMs: Number(params.hold_ms) > 0 ? Number(params.hold_ms) : 30_000,
    resultTimeoutMs: Number(params.result_timeout_ms) > 0 ? Number(params.result_timeout_ms) : 120_000,
    layout: {
      workspace: params.sandbox?.workspace || '/workspace',
      home: params.sandbox?.home || '/root',
    },
    capabilities: Array.isArray(params.capabilities) ? params.capabilities : [],
    fence: { state: 'live' },
    lease: new AbortController(),
    waits: { models: 0, ops: 0, approvals: new Set() },
    bell: new Set(),
    cancelled: false,
    statusRunning: false,
    pendingResults: new Map(),
    turnId: `turn-${randomUUID().slice(0, 12)}`,
    ports: null,
  };
}

// Runs one drive end to end and returns the driver reply the runner expects.
export async function runDrive(engine, drive, facade) {
  const H = engine.H;
  const ports = drive.ports;

  const ctxHead = await ports.log.context();
  const records = Array.isArray(ctxHead?.records) ? ctxHead.records.map((r) => r.record) : [];
  const inputs = await ports.log.unconsumedInputs();

  const interrupt = inputs.find((e) => e?.type === 'user.interrupt');
  const pending = pendingToolCalls(records);
  const firstMessage = inputs.find((e) => e && e.type !== 'user.interrupt' && hasText(e));

  // DECIDE. Part 1 handles interrupts in U8; here, with no pending calls and a plain message, the
  // common path is a new turn or a continuation.
  let request;
  if (interrupt && pending.length === 0) {
    // Nothing is running and nothing is pending: consume the interrupt and idle.
    await ensureIdle(ports, records, { type: 'interrupted' });
    return done(null);
  }
  if (pending.length > 0) {
    request = continuationRequest(drive, 'pending-tool-calls');
  } else if (firstMessage) {
    request = newTurnRequest(drive, firstMessage);
  } else if (endsOpen(records)) {
    request = continuationRequest(drive, 'tail');
  } else {
    await ensureIdle(ports, records, { type: 'end_turn' });
    return done(null);
  }

  // RUN.
  const lease = {
    sessionId: drive.ref.sessionId,
    turnId: drive.turnId,
    leaseId: drive.scopeId,
    busyReason: 'turn',
    acceptedSequence: facade.nextAcceptedSequence(),
    acceptedAtMs: Date.now(),
    signal: drive.lease.signal,
  };

  const network = await resolveNetwork(ports);
  const compute = createOpsCompute(drive, network);
  drive.compute = compute;
  const ledger = createCallLedger(drive);
  const scope = buildRunScope({
    H,
    drive,
    agent: await ports.agents.getSessionAgent().catch(() => undefined),
    historyProvider: engine.history.provider,
    facade,
    compute,
    ledger,
    approval: engine.approval(drive, ledger),
    logOp: engine.logOp,
  });

  let outcome;
  try {
    outcome = await engine.harness.run({ lease, request, scope });
  } catch (err) {
    if (drive.cancelled || err?.name === 'OwnershipLostError') return lost(drive);
    return { error: String(err?.message ?? err) };
  }

  if (drive.cancelled) return lost(drive);
  return mapOutcome(ports, records, outcome);
}

async function mapOutcome(ports, priorRecords, outcome) {
  const status = outcome?.status;
  if (status === 'completed') {
    const current = await ports.log.context().catch(() => ({ records: priorRecords.map((r) => ({ record: r })) }));
    const curRecords = Array.isArray(current?.records) ? current.records.map((r) => r.record) : priorRecords;
    await ensureIdle(ports, curRecords, outcome?.waitingForUser ? { type: 'requires_action' } : { type: 'end_turn' });
    return done(null);
  }
  if (status === 'yielded') {
    // Part 1 keeps the core's own holds off, so a core yield is not expected. Report it plainly.
    return { closed: false, yielded: true, waitingSandbox: true, wakeAt: null };
  }
  if (status === 'aborted') {
    return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null };
  }
  // failed
  const err = outcome?.error;
  return { error: err ? String(err?.message ?? err) : 'the engine run failed' };
}

function newTurnRequest(drive, inputEvent) {
  const text = textOfInput(inputEvent);
  return {
    input: { text },
    genuineUserQueryText: text,
    provenance: { source: 'api', routingFingerprint: `api:${drive.scopeId}` },
    userMessageId: USER_MSG_ID(inputEvent.seq),
  };
}

function continuationRequest(drive, resumeFrom) {
  return {
    input: { text: '' },
    genuineUserQueryText: '',
    provenance: { source: 'turn-continuation', routingFingerprint: `turn-continuation:${drive.scopeId}` },
    executionMode: 'continuation',
    continuation: { resumeFrom },
  };
}

function done(reply) {
  return reply ?? { closed: true, yielded: false, waitingSandbox: false, wakeAt: null };
}

function lost(drive) {
  return { lost: true, closed: false, yielded: false, waitingSandbox: false };
}

// Writes session.status_idle unless the thread's last status is already a settled idle.
async function ensureIdle(ports, records, stopReason) {
  await ports.writer.append([{ type: 'session.status_idle', affects: '', body: { stop_reason: stopReason } }], {});
}

async function resolveNetwork(ports) {
  try {
    const net = await ports.session.getNetworking();
    if (net?.type === 'unrestricted') return 'unrestricted';
    if (net?.type === 'none' || net?.type === 'offline') return 'none';
    return 'policy';
  } catch {
    return 'none';
  }
}

function hasText(ev) {
  const b = ev?.body || {};
  if (typeof b.text === 'string' && b.text.length > 0) return true;
  if (typeof b.content === 'string' && b.content.length > 0) return true;
  if (Array.isArray(b.content) && b.content.length > 0) return true;
  return false;
}

function textOfInput(ev) {
  const b = ev?.body || {};
  if (typeof b.text === 'string') return b.text;
  if (typeof b.content === 'string') return b.content;
  if (Array.isArray(b.content)) {
    return b.content.map((blk) => (blk && blk.type === 'text' ? String(blk.text ?? '') : '')).join('');
  }
  return '';
}

// Pending tool calls: tool-call ids in the last assistant record that have no toolResult record.
export function pendingToolCalls(records) {
  const settled = new Set();
  for (let i = records.length - 1; i >= 0; i -= 1) {
    const m = records[i]?.message;
    if (!m) continue;
    if (m.role === 'toolResult' && m.toolCallId) {
      settled.add(m.toolCallId);
      continue;
    }
    if (m.role === 'assistant') {
      const calls = (Array.isArray(m.content) ? m.content : []).filter((b) => b && b.type === 'toolCall');
      const open = calls.filter((c) => !settled.has(c.id)).map((c) => ({ id: c.id, name: c.name }));
      return open;
    }
  }
  return [];
}

// Whether the context ends in a place a tail continuation should resume from: a user record, a
// toolResult, or an assistant record (the last record is not a settled boundary of its own).
function endsOpen(records) {
  const last = records[records.length - 1]?.message;
  if (!last) return false;
  return last.role === 'user' || last.role === 'toolResult' || last.role === 'assistant';
}
