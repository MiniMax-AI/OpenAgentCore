import { imageAttachments } from './media.mjs';
import { maybeCrash } from './crash.mjs';
import { recordChildCompletions } from './subagents.mjs';

const SEVT = /sevt_(\d+)/;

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

function steeringMessage(ev) {
  const text = steerText(ev);
  const attachments = ev.type === 'user.message' ? imageAttachments(ev) : [];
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

  const pending = async () => {
    if (drive.subagents || drive.hasChildren) {
      // A running turn's foreground task calls record their children's ends themselves. A failed
      // record is retried on the next call, and after the turn the store wakes the thread for it.
      await recordChildCompletions(drive.H, drive, { foregroundCallOpen: () => true }).catch((err) =>
        console.error('[mcode-driver] recording sub-agent ends failed:', err?.message ?? err),
      );
    }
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
      if (out.length > 0) maybeCrash('steering-drained');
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
