// HostBinding.control: boundary steering. A user message that arrives while a turn runs joins it at
// the next step boundary (before a model call, or at the exit after a final answer), as the core's
// cloud host does. mcode does not preempt a running generation, so a message waits for the
// generation or tool call in progress, never for the turn's end.
//
// The adapter does not guard the closing idle. OAC's store wakes the thread when a closing idle
// leaves an untaken user message (store `leftInput`), so a message that lands after the close
// starts the next drive. A sandbox notice (system.message) rides along with the next turn as a
// steering message but never wakes the thread on its own, so it does not start a turn.
import { imageAttachments } from './media.mjs';
import { maybeCrash } from './crash.mjs';
import { recordChildCompletions } from './subagents.mjs';

const SEVT = /sevt_(\d+)/;

// The inputs a running turn can absorb: a user message, a custom tool result delivered as a
// message, a message from another thread of the session, or a sandbox notice carrying text.
function isSteerable(ev) {
  if (ev?.type === 'user.message' || ev?.type === 'user.custom_tool_result' || ev?.type === 'agent.thread_message_received') return true;
  if (ev?.type === 'system.message') return typeof ev?.body?.text === 'string' && ev.body.text.length > 0;
  return false;
}

function steerText(ev) {
  const b = ev?.body || {};
  if (typeof b.text === 'string') return b.text;
  if (typeof b.content === 'string') return b.content;
  if (Array.isArray(b.content)) return b.content.map((blk) => (blk?.type === 'text' ? String(blk.text ?? '') : '')).join('');
  return '';
}

// One AgentHostSteeringMessage. Its userMessageId carries the input seq, so when the core appends
// the user record OAC writes that input's `use:` consumption, recording and consuming in one write.
function steeringMessage(ev) {
  const text = steerText(ev);
  const attachments = ev.type === 'user.message' ? imageAttachments(ev) : [];
  // A child's finished task joins its parent's running turn as the core's background delivery.
  const origin = ev.body?.origin?.kind === 'background-task-terminal' ? ev.body.origin : undefined;
  return {
    producerId: origin ? 'background-task-delivery' : 'cloud-steer',
    idempotencyKey: `sevt_${ev.seq}`,
    userMessageId: `msg-user-v1-${ev.seq}`,
    message: { text, ...(attachments.length > 0 ? { attachments } : {}), ...(origin ? { origin } : {}) },
    genuineUserQueryText: text,
    provenance: origin ? { source: 'background-task', routingFingerprint: `background-task:sevt_${ev.seq}` } : { source: 'api', routingFingerprint: `api:sevt_${ev.seq}` },
  };
}

export function createSteering(drive) {
  const ports = drive.ports;
  const state = drive.steering;

  // Unconsumed steerable inputs the request does not already carry and this drive has not claimed.
  // A child's turn that ended while this turn runs is recorded first, so it joins this turn.
  const pending = async () => {
    if (drive.subagents || drive.hasChildren) await recordChildCompletions(drive.H, drive).catch(() => {});
    const inputs = await ports.log.unconsumedInputs().catch(() => []);
    return (Array.isArray(inputs) ? inputs : [])
      .filter((e) => isSteerable(e) && !state.carried.has(e.seq) && !state.claimed.has(e.seq))
      .sort((a, b) => a.seq - b.seq);
  };

  return {
    drainSteering: async () => {
      const out = [];
      for (const ev of await pending()) {
        state.claimed.add(ev.seq);
        drive.inputTypes.set(ev.seq, ev.type);
        out.push(steeringMessage(ev));
      }
      // S4: the driver dies after a message is drained and claimed (in memory), before its user
      // record is written. The claim is lost, the input stays unconsumed in OAC, and the next drive
      // takes it.
      if (out.length > 0) maybeCrash('S4');
      return out;
    },
    ackSteering: async () => undefined,
    restoreSteering: async (messages) => {
      for (const m of messages || []) {
        const match = SEVT.exec(m?.idempotencyKey ?? m?.userMessageId ?? '');
        if (match) state.claimed.delete(Number(match[1]));
      }
    },
    // steer-pending keeps a message that arrives during the exit drain in the same turn; `final`
    // and `workClosed` close anyway and leave it for the store to wake the next drive.
    tryBeginClose: async (options) => {
      if (options?.final || options?.workClosed) return { closed: true };
      return (await pending()).length > 0 ? { closed: false, reason: 'steer-pending' } : { closed: true };
    },
    cancelClose: async () => true,
    sealAbnormalTerminal: async () => undefined,
    toolResultTail: { open: async () => true, closeAndClaim: async () => [], ack: async () => undefined },
  };
}
