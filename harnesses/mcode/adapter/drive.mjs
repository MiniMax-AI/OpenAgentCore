// One drive: read the thread's context and unconsumed inputs, decide what the core should run
// (a new turn from an input, a continuation of pending tool calls, a tail re-entry, or nothing),
// run it once against a fresh scope, and map the core's outcome back to OAC's status and the
// driver's reply. Nothing here survives the process; recovery reads only OAC events.

import { randomUUID } from 'node:crypto';
import { buildRunScope } from './scope.mjs';
import { createOpsCompute } from './compute.mjs';
import { createCallLedger } from './calls.mjs';
import { pendingToolCalls, continuationSpec, pendingInterrupt, startsTurn } from './pending.mjs';
import { imageAttachments } from './media.mjs';
import { settleInterrupted } from './settle.mjs';
import { maybeCrash } from './crash.mjs';
import { isChild, resolveCallables, recordChildCompletions } from './subagents.mjs';

const USER_MSG_ID = (seq) => `msg-user-v1-${seq}`;

export function newDrive(params, peer) {
  const ref = { sessionId: params.session_id, threadId: params.thread_id || 'main' };
  return {
    scopeId: params.scope_id,
    ref,
    // The session id the core knows this thread by (see process.mjs).
    coreSessionId: ref.threadId === 'main' ? ref.sessionId : `${ref.sessionId}/${ref.threadId}`,
    llm: params.llm || {},
    holdMs: Number(params.hold_ms) > 0 ? Number(params.hold_ms) : 30_000,
    resultTimeoutMs: Number(params.result_timeout_ms) > 0 ? Number(params.result_timeout_ms) : 120_000,
    layout: {
      workspace: params.sandbox?.workspace || '/workspace',
      home: params.sandbox?.home || '/root',
    },
    capabilities: Array.isArray(params.capabilities) ? params.capabilities : [],
    fence: { state: 'live' },
    // lease aborts the core run (interrupt, cancel, abandon). detach aborts the sandbox-op poll,
    // the approval wait and the port writes (cancel, abandon) but not an interrupt, so the adapter
    // can still settle the interrupted calls with live ports.
    lease: new AbortController(),
    detach: new AbortController(),
    waits: { models: 0, ops: 0, approvals: new Set(), children: new Set() },
    // Steering claims live in memory for this drive only. `carried` is the input seq the turn's own
    // request carries (not re-drained); `claimed` are the seqs this drive has drained but whose user
    // record is not yet appended. Durable consumption is the user record's `use:` key (history.mjs).
    steering: { carried: new Set(), claimed: new Set() },
    // The type of each input this drive takes, by seq, so its user record is written as that
    // input's consumption (history.mjs): a late custom tool result stays a user.custom_tool_result.
    inputTypes: new Map(),
    // The names of the offered tools the caller runs (the agent's custom tools).
    clientTools: new Set(),
    mcpServerOf: new Map(),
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

  // The agent this thread runs (a child's own), and whether it may hand work to other agents.
  const agent = await (async () => ports.agents.getThreadAgent())().catch(() => undefined);
  drive.callables = !isChild(drive) && agent ? await resolveCallables(drive, agent) : [];
  drive.subagents = drive.callables.length > 0;

  const ctxHead = await ports.log.context();
  const located = Array.isArray(ctxHead?.records) ? ctxHead.records : [];
  const records = located.map((r) => r.record);
  // A child's turn that ended and this thread has not recorded becomes an input of this thread (or
  // the record of a foreground task whose call is not open any more). One that fails to record
  // keeps this thread woken, and a later drive records it.
  await recordChildCompletions(H, drive, new Set(pendingToolCalls(records).map((c) => c.id))).catch(() => {});
  // The context revision is the seq of the latest context-advancing event. A kept record after a
  // compaction keeps its original (older) seq, so the revision, not the last record's seq, is the
  // boundary for "did a closing idle follow the context".
  const contextSeq = Number(ctxHead?.revision) || 0;
  const inputs = await ports.log.unconsumedInputs();

  const interrupt = pendingInterrupt(await ports.log.interrupts().catch(() => []));
  const pending = pendingToolCalls(records);
  // Only a user message (or a late custom tool result, see startsTurn) starts a turn. A sandbox
  // notice (system.message) wakes an idle thread (the store treats it as a client-wake event) but
  // never starts a turn of its own: it rides along with the next turn as steering, and on a bare
  // wake the turn-continuation guard below idles again.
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
    // Continue an interrupted turn, but only when no closing idle follows the tail. A turn that
    // already ended (/stop, a failure, or a normal close) must not be resumed by a spurious wake
    // such as a sandbox notice (which wakes an idle thread); a requires_action idle is in place and
    // does not close the turn.
    const closingReason = await closingStopReason(ports, contextSeq);
    const spec = closingReason ? null : continuationSpec(H, records);
    if (spec) {
      request = continuationRequest(drive, spec);
    } else {
      // Nothing to continue: re-assert the turn's own closing idle (keeping interrupted/end_turn),
      // or close a finished-but-unidled or empty context (e.g. C11). A spurious wake returns the
      // head to idle, unchanged, and does not re-sample the model.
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
    approval: engine.approval(drive, ledger),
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
    return { error: String(err?.message ?? err) };
  }
  supervisor.stop();

  if (drive.interrupted) return settleInterrupted(drive);
  if (drive.heldResult) return drive.heldResult;
  if (drive.cancelled) return lost(drive);
  return mapOutcome(drive, outcome);
}

// The supervisor runs while the core runs. It turns a user interrupt into a ports-live abort of the
// core run, and abandons the drive when only approvals or sandbox operations are in flight past the
// hold. Both wake on the ring and poll as a backstop.
function startSupervisor(drive) {
  let holdSince = 0;
  let abandoning = false;
  const check = async () => {
    if (drive.interrupted || drive.fence.state === 'fenced' || abandoning) return;
    const interrupt = pendingInterrupt(await drive.ports.log.interrupts().catch(() => []));
    if (interrupt) {
      drive.interrupted = true;
      drive.lease.abort(new Error('user interrupt')); // ports (detach) stay live to settle
      wakeBell(drive);
      return;
    }
    const onlyWaiting = drive.waits.models === 0 && (drive.waits.approvals.size > 0 || drive.waits.ops > 0 || drive.waits.children.size > 0);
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
  };
  const onBell = () => void check();
  drive.bell.add(onBell);
  const timer = setInterval(() => void check(), 150);
  return {
    stop: () => {
      clearInterval(timer);
      drive.bell.delete(onBell);
    },
  };
}

// Abandons the core run with fenced ports. For an approval the requires_action is already written,
// so the session waits for the user; for a foreground task the thread yields with no wake time, and
// the store wakes it when the child's turn ends; for a sandbox operation it yields with a wake time.
async function abandon(drive) {
  if (drive.waits.approvals.size > 0) {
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

async function mapOutcome(drive, outcome) {
  const ports = drive.ports;
  const status = outcome?.status;
  if (status === 'completed') {
    // C11: the final assistant record is committed; the driver dies before the idle status.
    maybeCrash('C11');
    await ensureIdle(ports, outcome?.waitingForUser ? { type: 'requires_action' } : stopReasonOf());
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
  return { error: err ? String(err?.message ?? err) : 'the engine run failed' };
}

// A completed turn idles end_turn, as builtin does. The core's max_tokens stop reason is not
// surfaced as its own idle (the Feishu card draws that as a failed turn); the turn produced a
// reply, so it ends like any other. max_turns cannot occur under UNBOUNDED_HARNESS_LIMITS.
function stopReasonOf() {
  return { type: 'end_turn' };
}

function newTurnRequest(drive, inputEvent) {
  const text = textOfInput(inputEvent);
  const attachments = imageAttachments(inputEvent);
  // A child's finished task reaches its parent with the core's background-task origin.
  const origin = inputEvent.body?.origin?.kind === 'background-task-terminal' ? inputEvent.body.origin : undefined;
  // The request carries this input, so steering must not re-drain it.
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

// The stop reason of the closing idle written after the context tail, or null if the turn is still
// open. A requires_action pause does not close the turn. A closed turn must not be continued by a
// spurious wake (a sandbox notice wakes an idle thread), and its reason is re-asserted unchanged so
// an interrupted turn stays interrupted.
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

