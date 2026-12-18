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

// Whether a tail continuation is owed: the context ends in a record the model must still answer (a
// user record or a toolResult). A trailing assistant record is a finished turn, not an open tail.
export function tailOwed(records) {
  const last = records[records.length - 1]?.message;
  if (!last) return false;
  return last.role === 'user' || last.role === 'toolResult';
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
