// The call ledger and the gate. The ledger reads a call's facts from OAC events (req:, res:, the
// confirmation) and writes req: when a call first runs. The gate wraps each core tool's execute:
// it reuses a committed result, writes req: before any operation, runs the tool inside the call's
// operation context (so every sandbox operation carries this call's id and seq), and on a closed
// call returns the committed result instead of running again. seq restarts at 0 each execution, so
// a re-run issues the same operation keys and the worker's journal re-attaches it.
import { isDeepStrictEqual } from 'node:util';
import { callContext } from './compute.mjs';
import { maybeCrash } from './crash.mjs';
import { TASK_TOOL_NAMES } from './permissions.mjs';

// A session deduplicates calls by ID. Only the issuing thread, after the
// assistant message containing the call, may use the corresponding facts.
export function ownsRequest(drive, use) {
  return Boolean(use && use.threadId === drive.ref.threadId && (!drive.assistantSeq || use.seq > drive.assistantSeq));
}

export function createCallLedger(drive) {
  const ports = drive.ports;
  const sid = drive.ref.sessionId;
  const readUse = async (id) => {
    const use = await ports.log.toolUse(sid, id);
    if (use && !ownsRequest(drive, use)) throw new Error('Tool call ID belongs to another thread or earlier turn. Use a new ID.');
    return use;
  };
  const confirmation = async (id, use) => {
    const ev = await ports.log.events.byDedupe(sid, `cfm:${drive.ref.threadId}:${id}`);
    if (!ev) return;
    // Only an answer recorded after this request can authorize it.
    const request = use ?? await readUse(id);
    return ev.seq > request?.seq ? ev.body.result : 'deny';
  };
  return {
    confirmation,
    async facts(toolUseId, name, input) {
      const [use, res] = await Promise.all([
        readUse(toolUseId),
        ports.log.getToolResult(sid, toolUseId),
      ]);
      const body = use?.body || {};
      // Approval and execution must resolve to the same request, even when
      // the catalog or its argument schema changed while the drive was idle.
      if (use && name && (name !== (body.tool_name || body.name) ||
          body.mcp_server_name !== drive.mcpServerOf?.get(name) || !isDeepStrictEqual(input, body.input))) {
        return { id: toolUseId, requested: true, permission: 'deny' };
      }
      return {
        id: toolUseId,
        name: body.tool_name || body.name,
        requested: Boolean(use),
        permission: body.evaluated_permission,
        confirmation: use ? await confirmation(toolUseId, use) : undefined,
        result: use ? res?.result : undefined,
      };
    },
    async request(toolUseId, name, input, permission) {
      const server = drive.mcpServerOf?.get(name);
      const inProcess = name === 'skill' || name === 'web_fetch' || name === 'tool_search' || name === 'todowrite' || server !== undefined || TASK_TOOL_NAMES.has(name);
      const inserted = await ports.writer.requestTool({
        type: server !== undefined ? 'agent.mcp_tool_use' : 'agent.tool_use',
        affects: '',
        dedupeKey: `req:${toolUseId}`,
        toolUseId,
        body: {
          tool_use_id: toolUseId,
          name,
          tool_name: name,
          ...(server !== undefined ? { mcp_server_name: server } : {}),
          input,
          evaluated_permission: permission,
          // Idempotency is left to the store, which reads the engine's manifest idempotent_tools.
          ...(inProcess ? {} : { dispatch: { kind: 'sandbox_ops', result_timeout_ms: drive.resultTimeoutMs } }),
        },
      });
      if (inserted === false) await readUse(toolUseId);
      if (server !== undefined) drive.mcpCalls.add(toolUseId);
    },
  };
}

// Ungated results include errors for duplicate IDs. Keep the error in this
// thread's history without closing another thread's outstanding call.
export async function recordToolResult(drive, id, result) {
  if (!drive.pendingResults?.has(id)) {
    const use = await drive.ports.log.toolUse(drive.ref.sessionId, id);
    if (!ownsRequest(drive, use)) return;
  }
  return drive.ports.writer.putToolResult(id, result);
}

// Reconstructs the core ToolResult from a committed res:<id>. The gate stashed the core's own
// result in `core`, so a reused call returns the exact object the model saw the first time.
export function toToolResult(stored, name, toolUseId) {
  if (stored && stored.core !== undefined) return stored.core;
  const content = Array.isArray(stored?.content) ? stored.content : [{ type: 'text', text: String(stored?.content ?? '') }];
  return { tool_name: name, content, isError: Boolean(stored?.is_error), text: content.map((b) => (b?.type === 'text' ? b.text : '')).join('') };
}

export function gate(tool, drive, ledger) {
  const name = tool.def?.name;
  return {
    ...tool,
    impl: {
      ...tool.impl,
      execute: async (ctx, input, signal, onUpdate) => {
        const X = ctx?.toolCallId;
        if (!X) return tool.impl.execute(ctx, input, signal, onUpdate);
        const f = await ledger.facts(X, name, input);
        if (f.result !== undefined) return toToolResult(f.result, name, X);
        if (f.permission === 'deny' || f.confirmation === 'deny') {
          return denyResult(name);
        }
        // C4: the assistant record is committed (the core did so before calling execute) but req:
        // is not written yet; the driver dies here.
        maybeCrash('C4');
        // An allow tool reaches the gate with no req: yet (an ask tool's req: was written by the
        // approval port before the core called execute). req: precedes the first operation.
        if (!f.requested) await ledger.request(X, name, input, 'allow');
        // A call OAC closed while it ran is answered with the result OAC recorded, whether the
        // core's tool threw the closure or turned it into a result of its own.
        const closedResult = async () => {
          if (!drive.closedCalls?.has(X)) return undefined;
          const after = await ledger.facts(X);
          return after.result !== undefined ? toToolResult(after.result, name, X) : undefined;
        };
        let result;
        try {
          result = await callContext.run({ toolUseId: X, run: { seq: 0 } }, () => tool.impl.execute(ctx, input, signal, onUpdate));
        } catch (err) {
          if (err?.name === 'ToolCallClosedError') (drive.closedCalls ??= new Set()).add(X);
          const recorded = await closedResult();
          if (recorded) return recorded;
          throw err;
        }
        const recorded = await closedResult();
        if (recorded) return recorded;
        drive.pendingResults.set(X, result);
        return result;
      },
    },
  };
}

function denyResult(name) {
  const text = 'Permission to run this tool was denied.';
  return { tool_name: name, content: [{ type: 'text', text }], isError: true, text };
}
