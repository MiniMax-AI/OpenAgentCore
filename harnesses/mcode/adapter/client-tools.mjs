// The agent's custom tools: tools the caller runs. Each is offered to the model as the agent
// defines it. A call is recorded as an agent.custom_tool_use (req:<id>) and waits on the user for
// the caller's result, as on builtin: the thread idles requires_action listing the call, and the
// user.custom_tool_result the caller posts commits res:<id>, which the call returns. A wait past
// the hold abandons the drive; the result wakes the thread, and the next drive runs the pending
// call again, which returns the committed result. A newer user message supersedes the call.
import { waitForUser, supersededByUser } from './approvals.mjs';
import { toToolResult } from './calls.mjs';

const SUPERSEDED = 'Tool call superseded by user input.';
const INTERRUPTED = 'Tool call interrupted by user.';

// The agent's custom tool entries, in the order the agent lists them.
export function customToolEntries(agent) {
  const tools = Array.isArray(agent?.tools) ? agent.tools : [];
  return tools.filter((t) => t?.type === 'custom' && typeof t.name === 'string' && t.name !== '');
}

// A core RuntimeTool for one custom tool entry. Calls run in parallel, so every custom call of one
// model message waits at once and the requires_action lists them all, as on builtin.
export function createClientTool(entry, drive, ledger) {
  const name = entry.name;
  return {
    def: {
      name,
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
