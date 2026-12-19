// Reading the thread's shape from its context records.

// Pending tool calls: the tool-call ids in the last assistant record that have no toolResult.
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
      return calls.filter((c) => !settled.has(c.id)).map((c) => ({ id: c.id, name: c.name }));
    }
  }
  return [];
}

const TURN_COMPACTION_TURN_ID = /^turn-[^:]+:compaction$/;

export function continuationSpec(H, records) {
  if (!Array.isArray(records) || records.length === 0) return null;
  const located = records.filter((r) => r?.message);
  if (located.length === 0) return null;
  const tail = located[located.length - 1];
  const compactedInTurn = tail.message.role === 'compactionSummary' && TURN_COMPACTION_TURN_ID.test(String(tail.turn_id ?? ''));
  // inspectContinuationHistory reads canonical messages (role at the top), not OAC's record
  // envelopes, so pass each record's inner message.
  const messages = located.map((r) => r.message);
  let state;
  try {
    state = H.inspectContinuationHistory(messages, { compactedInTurn });
  } catch {
    return null;
  }
  if (state !== 'available') return null;
  if (compactedInTurn) return { resumeFrom: 'tail', interruptedToolCalls: true, fromCompactionSummary: true };
  return { resumeFrom: 'tail' };
}

// A sandbox notice (system.message) or any other input type never starts a turn; a notice rides
// along as steering.
export function startsTurn(ev) {
  if (ev?.type !== 'user.message' && ev?.type !== 'user.custom_tool_result' && ev?.type !== 'agent.thread_message_received') return false;
  const b = ev.body || {};
  if (typeof b.text === 'string' && b.text.length > 0) return true;
  if (typeof b.content === 'string' && b.content.length > 0) return true;
  if (Array.isArray(b.content) && b.content.length > 0) return true;
  return false;
}

// The oldest unconsumed user.interrupt event, or null. A raw interrupt carries no input_event_id;
// the adapter writes a consumption event (same type, with input_event_id sevt_<seq>) to settle it.
export function pendingInterrupt(events) {
  const list = Array.isArray(events) ? events : [];
  const consumed = new Set();
  for (const e of list) {
    const id = e?.body?.input_event_id;
    if (id) consumed.add(id);
  }
  for (const e of list) {
    if (!e?.body?.input_event_id && !consumed.has(`sevt_${e.seq}`)) return e;
  }
  return null;
}
