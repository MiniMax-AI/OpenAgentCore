// One drive: read the thread's context and unconsumed inputs, decide what the core should run
// (a new turn from an input, a continuation of pending tool calls, a tail re-entry, or nothing),
// run it once against a fresh scope, and map the core's outcome back to OAC's status and the
// driver's reply. Nothing here survives the process; recovery reads only OAC events.

import { randomUUID } from 'node:crypto';
import { buildRunScope, modelFailed } from './scope.mjs';
import { createOpsCompute } from './compute.mjs';
import { createCallLedger } from './calls.mjs';
import { pendingToolCalls, continuationSpec, pendingInterrupt, startsTurn } from './pending.mjs';
import { imageAttachments } from './media.mjs';
import { recoverCatalogResults, settleInterrupted } from './settle.mjs';
import { maybeCrash } from './crash.mjs';
import { isChild, recordChildCompletions, taskAgent } from './subagents.mjs';

const USER_MSG_ID = (seq) => `msg-user-v1-${seq}`;

export function newDrive(params, peer) {
  const ref = { sessionId: params.session_id, threadId: params.thread_id || 'main' };
  return {
    scopeId: params.scope_id,
    ref,
    coreSessionId: ref.threadId === 'main' ? ref.sessionId : `${ref.sessionId}/${ref.threadId}`,
    llm: params.llm || {},
    modelFallback: params.model_fallback === true,
    onFallbackModel: params.on_fallback_model === true,
    lastModelCall: null,
    holdMs: Number(params.hold_ms) > 0 ? Number(params.hold_ms) : 30_000,
    resultTimeoutMs: Number(params.result_timeout_ms) > 0 ? Number(params.result_timeout_ms) : 120_000,
    layout: {
      workspace: params.sandbox?.workspace || '/workspace',
      home: params.sandbox?.home || '/root',
    },
    capabilities: Array.isArray(params.capabilities) ? params.capabilities : [],
    fence: { state: 'live' },
    // lease aborts the core run (interrupt, cancel, abandon). detach aborts the sandbox-op poll,
    // the user input wait and the port writes (cancel, abandon) but not an interrupt, so the adapter
    // can still settle the interrupted calls with live ports.
    lease: new AbortController(),
    detach: new AbortController(),
    waits: { models: 0, ops: 0, inputs: new Set(), children: new Set() },
    steering: { carried: new Set(), claimed: new Set() },
    inputTypes: new Map(),
    answeredBy: new Map(),
    mcpServerOf: new Map(),
    mcpCalls: new Set(),
    pendingMcp: new Map(),
    traceparent: params.traceparent || '',
    bell: new Set(),
    cancelled: false,
    interrupted: false,
    heldResult: null,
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
  drive.H = H;

  const boundAgent = await (async () => ports.agents.getThreadAgent())().catch(() => undefined);
  const agent = await taskAgent(drive, boundAgent);

  let ctxHead = await ports.log.context();
  drive.assistantSeq = ctxHead?.records?.findLast((r) => r.record?.message?.role === 'assistant')?.seq;
  ctxHead = await recoverCatalogResults(drive, ctxHead, engine.history?.sink);
  const located = Array.isArray(ctxHead?.records) ? ctxHead.records : [];
  const records = located.map((r) => r.record);
  const pending = pendingToolCalls(records);
  const openCalls = new Set(pending.map((c) => c.id));
  // Only this main drive can add a child. Avoid polling tasks on every tool
  // call just because the agent has the standard toolset.
  drive.hasChildren = !isChild(drive) && ((await ports.log.events.threadIds()) ?? []).some((id) => id !== 'main');
  if (drive.hasChildren) await recordChildCompletions(H, drive, { foregroundCallOpen: (id) => openCalls.has(id) });
  const contextRevision = Number(ctxHead?.revision) || 0;
  const inputs = await ports.log.unconsumedInputs();

  const interrupt = pendingInterrupt(await ports.log.interrupts().catch(() => []));
  const firstMessage = inputs.find((e) => startsTurn(e));

  // DECIDE.
  let request;
  if (interrupt && pending.length === 0) {
    // An interrupt with nothing running: settle any open calls and idle interrupted.
    return settleInterrupted(drive);
  }
  if (pending.length > 0) {
    request = continuationRequest(drive, { resumeFrom: 'pending-tool-calls' });
  } else if (firstMessage) {
    request = newTurnRequest(drive, firstMessage);
  } else {
    const closingReason = await closingStopReason(ports, contextRevision);
    const spec = closingReason ? null : continuationSpec(H, records);
    if (spec) {
      request = continuationRequest(drive, spec);
    } else {
      await ensureIdle(ports, closingReason ?? { type: 'end_turn' });
      return done(null);
    }
  }

  // RUN.
  const lease = {
    sessionId: drive.coreSessionId,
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
    agent,
    historyProvider: engine.history.provider,
    facade,
    compute,
    ledger,
    logOp: engine.logOp,
  });

  const supervisor = startSupervisor(drive);
  let outcome;
  try {
    outcome = await engine.harness.run({ lease, request, scope });
  } catch (err) {
    supervisor.stop();
    if (drive.interrupted) return settleInterrupted(drive);
    if (drive.cancelled || drive.fence.state === 'fenced') return drive.heldResult ?? lost(drive);
    if (err?.name === 'OwnershipLostError') return lost(drive);
    return { error: String(err?.message ?? err), ...(modelFailed(drive) ? { model_failed: true } : {}) };
  }
  supervisor.stop();

  if (drive.interrupted) return settleInterrupted(drive);
  if (drive.heldResult) return drive.heldResult;
  if (drive.cancelled) return lost(drive);
  return mapOutcome(drive, outcome);
}

// The supervisor runs while the core runs. It turns a user interrupt into a ports-live abort of the
// core run, and abandons the drive when only user input, sandbox operations or foreground sub-agents
// are in flight past the hold. Both wake on the ring and poll as a backstop.
function startSupervisor(drive) {
  let holdSince = 0;
  let abandoning = false;
  let checking = false;
  let checkAgain = false;
  let stopped = false;
  const inactive = () => stopped || drive.interrupted || drive.fence.state === 'fenced' || abandoning;
  const check = async () => {
    if (checking || inactive()) return;
    checking = true;
    try {
      const interrupt = pendingInterrupt(await drive.ports.log.interrupts().catch(() => []));
      // The drive can finish or lose ownership while the poll is in flight.
      if (inactive()) return;
      if (interrupt) {
        drive.interrupted = true;
        drive.lease.abort(new Error('user interrupt')); // ports (detach) stay live to settle
        wakeBell(drive);
        return;
      }
      const onlyWaiting = drive.waits.models === 0 && (drive.waits.inputs.size > 0 || drive.waits.ops > 0 || drive.waits.children.size > 0);
      if (!onlyWaiting) {
        holdSince = 0;
        return;
      }
      if (!holdSince) {
        holdSince = Date.now();
        return;
      }
      if (Date.now() - holdSince >= drive.holdMs) {
        abandoning = true;
        await abandon(drive);
      }
    } finally {
      checking = false;
      if (checkAgain) {
        checkAgain = false;
        void check();
      }
    }
  };
  const onBell = () => {
    // A wake can arrive after the in-flight read took its snapshot.
    if (checking) checkAgain = true;
    else void check();
  };
  drive.bell.add(onBell);
  const timer = setInterval(() => void check(), 150);
  return {
    stop: () => {
      stopped = true;
      clearInterval(timer);
      drive.bell.delete(onBell);
    },
  };
}

// Abandons the core run with fenced ports.
async function abandon(drive) {
  if (drive.waits.inputs.size > 0) {
    drive.heldResult = { closed: true, yielded: false, waitingSandbox: false, wakeAt: null };
  } else if (drive.waits.children.size > 0) {
    await drive.ports.writer.append([{ type: 'session.status_yielded', affects: '', body: { wake_at: null } }], {}).catch(() => {});
    drive.heldResult = { closed: false, yielded: true, waitingSandbox: false, wakeAt: null };
  } else {
    const wakeAt = Date.now() + Math.min(drive.holdMs, drive.resultTimeoutMs);
    await drive.ports.writer.append([{ type: 'session.status_yielded', affects: '', body: { wake_at: wakeAt } }], {}).catch(() => {});
    drive.heldResult = { closed: false, yielded: true, waitingSandbox: true, wakeAt };
  }
  drive.fence = { state: 'fenced', reason: 'hold' };
  drive.lease.abort(new Error('hold'));
  drive.detach.abort(new Error('hold'));
  wakeBell(drive);
}

function wakeBell(drive) {
  for (const fn of [...drive.bell]) {
    try {
      fn();
    } catch {
      /* ignore */
    }
  }
}

export async function mapOutcome(drive, outcome) {
  const ports = drive.ports;
  const status = outcome?.status;
  if (status === 'completed') {
    // C11: the final assistant record is committed; the driver dies before the idle status.
    maybeCrash('C11');
    await ensureIdle(ports, outcome?.waitingForUser ? { type: 'requires_action' } : { type: 'end_turn' });
    return done(null);
  }
  if (status === 'yielded') {
    // Part 1 keeps the core's own holds off, so a core yield is not expected; report it plainly.
    return { closed: false, yielded: true, waitingSandbox: true, wakeAt: null };
  }
  if (status === 'aborted') {
    return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null };
  }
  const err = outcome?.error;
  const message = err ? String(err?.message ?? err) : 'the engine run failed';
  return { error: message, ...(err?.retryable === false ? { stop: true } : {}), ...(modelFailed(drive) ? { model_failed: true } : {}) };
}

function newTurnRequest(drive, inputEvent) {
  const text = textOfInput(inputEvent);
  const attachments = imageAttachments(inputEvent);
  const origin = inputEvent.body?.origin?.kind === 'background-task-terminal' ? inputEvent.body.origin : undefined;
  drive.steering.carried.add(inputEvent.seq);
  drive.inputTypes.set(inputEvent.seq, inputEvent.type);
  return {
    input: { text, ...(attachments.length > 0 ? { attachments } : {}), ...(origin ? { origin } : {}) },
    genuineUserQueryText: text,
    provenance: origin
      ? { source: 'background-task', routingFingerprint: `background-task:${drive.scopeId}` }
      : { source: 'api', routingFingerprint: `api:${drive.scopeId}` },
    userMessageId: USER_MSG_ID(inputEvent.seq),
  };
}

export async function closingStopReason(ports, seq) {
  const idles = await ports.log.read(undefined, { types: ['session.status_idle'], afterSeq: seq, order: 'asc' }).catch(() => []);
  const closing = (Array.isArray(idles) ? idles : []).filter((e) => {
    const type = e?.body?.stop_reason?.type;
    return (e.seq || 0) > seq && type && type !== 'requires_action';
  });
  return closing.length ? closing[closing.length - 1].body.stop_reason : null;
}

function continuationRequest(drive, continuation) {
  return {
    input: { text: '' },
    genuineUserQueryText: '',
    provenance: { source: 'turn-continuation', routingFingerprint: `turn-continuation:${drive.scopeId}` },
    executionMode: 'continuation',
    continuation,
  };
}

function done(reply) {
  return reply ?? { closed: true, yielded: false, waitingSandbox: false, wakeAt: null };
}

function lost(drive) {
  return { lost: true, closed: false, yielded: false, waitingSandbox: false };
}

async function ensureIdle(ports, stopReason) {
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

function textOfInput(ev) {
  const b = ev?.body || {};
  if (typeof b.text === 'string') return b.text;
  if (typeof b.content === 'string') return b.content;
  if (Array.isArray(b.content)) {
    return b.content.map((blk) => (blk && blk.type === 'text' ? String(blk.text ?? '') : '')).join('');
  }
  return '';
}

