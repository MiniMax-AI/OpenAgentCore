import { waitForUser, supersededByUser } from './wait-for-user.mjs';
import { toToolResult } from './calls.mjs';

const SUPERSEDED = 'Tool call superseded by user input.';
const INTERRUPTED = 'Tool call interrupted by user.';

export function customToolEntries(agent) {
  const tools = Array.isArray(agent?.tools) ? agent.tools : [];
  return tools.filter((t) => t?.type === 'custom' && typeof t.name === 'string' && t.name !== '');
}

export function createClientTool(entry, drive, ledger) {
  const name = entry.name;
  return {
    // A caller tool (even one named task_output) is never a native runtime tool.
    source: 'configured',
    def: {
      name,
      loading: 'default',
      description: entry.description || '',
      schema: entry.input_schema || { type: 'object', properties: {} },
      executionMode: 'parallel',
    },
    impl: {
      execute: async (ctx, input) => {
        const X = ctx?.toolCallId;
        if (!X) throw new Error(`a call to ${name} has no tool call id`);
        const f = await ledger.facts(X);
        if (f.result !== undefined) return toToolResult(f.result, name, X);
        if (!f.requested) {
          await drive.ports.writer.append(
            [
              {
                type: 'agent.custom_tool_use',
                affects: '',
                dedupeKey: `req:${X}`,
                toolUseId: X,
                body: { tool_use_id: X, name, tool_name: name, input: input ?? {}, executor: 'client' },
              },
            ],
            {},
          );
        }
        if (await supersededByUser(drive.ports)) return errorResult(name, SUPERSEDED);
        const answer = await waitForUser(drive, X, async () => (await ledger.facts(X)).result);
        if (answer.value !== undefined) return toToolResult(answer.value, name, X);
        return errorResult(name, answer.interrupted ? INTERRUPTED : SUPERSEDED);
      },
    },
  };
}

function errorResult(name, text) {
  return { tool_name: name, content: [{ type: 'text', text }], isError: true, text };
}
