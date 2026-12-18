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

// The continuation a context tail owes, or null when the tail is a finished turn. The core's own
// inspectContinuationHistory reads every tail: a user, toolResult or custom tail is continuable (a
// driver that died before the answer resumes it); a compaction summary tail is continuable only
// when the summary was written mid-turn, which on mcode it always is (the only time a drive runs on
// a summary tail is an interrupted turn, so compactedInTurn is true); a terminated tool or a
// stopped assistant tail is a finished turn. A summary tail resumes with the flags the core needs
// to sample from the summary. This replaces part 1's tailOwed, which treated a custom tail (the
// core writes a session_identity_reminder right before a request) as finished and lost the turn.
export function continuationSpec(H, records) {
  if (!Array.isArray(records) || records.length === 0) return null;
  // inspectContinuationHistory reads canonical messages (role at the top), not OAC's record
  // envelopes, so pass each record's inner message.
  const messages = records.map((r) => r?.message).filter(Boolean);
  if (messages.length === 0) return null;
  const compactedInTurn = messages[messages.length - 1]?.role === 'compactionSummary';
  let state;
  try {
    state = H.inspectContinuationHistory(messages, { compactedInTurn });
  } catch {
    return null; // a tail the core cannot read is not continued; idle instead.
  }
  if (state !== 'available') return null;
  if (compactedInTurn) return { resumeFrom: 'tail', interruptedToolCalls: true, fromCompactionSummary: true };
  return { resumeFrom: 'tail' };
}

// Whether an input event starts a new turn: a user.message with content, a custom tool result the
// caller posted after its call was closed, which the store delivers as a message, as builtin takes
// it, or a message from another thread of the session (a task for a child, a finished task for its
// parent). A sandbox notice (system.message) or any other input type never starts a turn; a notice
// rides along as steering.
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
