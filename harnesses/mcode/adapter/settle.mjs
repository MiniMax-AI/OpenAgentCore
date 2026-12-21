// Settling interrupted calls, used by DECIDE (an interrupt on an idle thread) and after a run the
// interrupt aborted. For each open tool call it writes res:<id> (the fact) and the toolResult
// context record (so the model sees the call closed and does not re-run it), consumes the
// interrupt input, and idles the thread with stop_reason interrupted. Ports are live here: an
// interrupt aborts the core run, not the adapter's writes.
import { randomUUID } from 'node:crypto';
import { ownsRequest, recordToolResult } from './calls.mjs';
import { unknownMcpResult } from './mcp-tools.mjs';
import { pendingToolCalls, pendingInterrupt } from './pending.mjs';

const INTERRUPT_TEXT = 'Tool call interrupted by user.';

export function toolResultRecord(toolUseId, name, result, nowMs) {
  const content = Array.isArray(result?.content) ? result.content : [{ type: 'text', text: String(result ?? '') }];
  return {
    message_id: `msg-tr-${toolUseId}-${randomUUID().slice(0, 6)}`,
    turn_id: `turn-${randomUUID().slice(0, 8)}`,
    message: {
      role: 'toolResult', toolCallId: toolUseId, toolName: name, content, isError: Boolean(result?.is_error || result?.isError), timestamp: nowMs,
      ...(result?.core?.details ? { details: result.core.details } : {}),
    },
  };
}

// The catalog can change across a restart. Recover the request identity and
// any committed result before the core tries to resolve a pending call again.
export async function recoverCatalogResults(drive, head, sink) {
  const { ports, ref } = drive;
  const records = [];
  for (const { id, name } of pendingToolCalls((head?.records ?? []).map((r) => r.record))) {
    const use = await ports.log.toolUse(ref.sessionId, id);
    if (!ownsRequest(drive, use)) continue;
    const mcp = use.type === 'agent.mcp_tool_use';
    if (mcp) {
      if (name !== 'mcp_invoke' && name !== use.body.tool_name) continue;
      drive.mcpCalls.add(id);
    } else if (use.type !== 'agent.tool_use' || !['tool_search', 'todowrite'].includes(name) || use.body.tool_name !== name) continue;
    let result = (await ports.log.getToolResult(ref.sessionId, id))?.result;
    if (!result) {
      if (!mcp) continue;
      const sent = await ports.log.events.byDedupe(ref.sessionId, `mcp:${id}`);
      if (!sent || sent.body.replaySafe) {
        // Catalog size may change across a restart. The core must still
        // resolve this pending call in its original form.
        drive.pendingMcp.set(use.body.tool_name, {
          server: use.body.mcp_server_name, loading: name === 'mcp_invoke' ? 'on_demand' : 'default',
        });
        continue;
      }
      result = unknownMcpResult(use.body.tool_name);
    }
    records.push(toolResultRecord(id, name, result, await ports.log.events.now()));
  }
  if (!records.length) return head;
  await sink.append(drive.coreSessionId, { expectedRevision: String(head.revision), records });
  return ports.log.context();
}

function interruptConsume(threadId, seq) {
  return {
    type: 'user.interrupt',
    affects: '',
    dedupeKey: `use:${threadId}:sevt_${seq}`,
    body: { input_event_id: `sevt_${seq}`, record: { message_id: `msg-int-${seq}`, turn_id: `turn-int-${seq}`, message: { role: 'user', content: [] } } },
  };
}

// Settles every open tool call, consumes any pending interrupt, and idles the thread interrupted.
// Open calls come from req: events without a result (pendingSandboxRequests), which includes a call
// still running whose assistant record the core has not committed yet, plus any call already in the
// context. Returns the driver's closed reply.
export async function settleInterrupted(drive) {
  const ports = drive.ports;
  const head = await ports.log.context().catch(() => ({ records: [] }));
  const records = Array.isArray(head?.records) ? head.records.map((r) => r.record) : [];
  const byId = new Map();
  for (const w of await ports.log.pendingSandboxRequests().catch(() => [])) {
    if (w?.toolUseId) byId.set(w.toolUseId, { id: w.toolUseId, name: w.name || 'tool' });
  }
  for (const call of pendingToolCalls(records)) byId.set(call.id, call);
  const open = [...byId.values()];
  const nowMs = await ports.log.events.now().catch(() => Date.now());
  for (const call of open) {
    const type = drive.mcpCalls?.has(call.id) ? 'agent.mcp_tool_result' : 'agent.tool_result';
    const result = { content: [{ type: 'text', text: INTERRUPT_TEXT }], isError: true, is_error: true };
    await recordToolResult(drive, call.id, result).catch(() => {});
    await ports.writer
      .appendContext(await currentRevision(ports), [{ type, affects: 'context', toolUseId: call.id, body: { record: toolResultRecord(call.id, call.name, result, nowMs) } }])
      .catch(() => {});
  }
  const interrupt = pendingInterrupt(await ports.log.interrupts().catch(() => []));
  if (interrupt) {
    await ports.writer.append([interruptConsume(drive.ref.threadId, interrupt.seq)], {}).catch(() => {});
  }
  await ports.writer.append([{ type: 'session.status_idle', affects: '', body: { stop_reason: { type: 'interrupted' } } }], {}).catch(() => {});
  return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null };
}

async function currentRevision(ports) {
  const head = await ports.log.context().catch(() => ({ revision: 0 }));
  return Number(head?.revision ?? 0);
}
