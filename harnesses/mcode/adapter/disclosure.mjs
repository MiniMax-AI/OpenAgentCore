// The core's tool assembly always exposes two tools the host does not contribute and cannot turn
// off by config: `tool_search` and `mcp_invoke` (the MCP-disclosure gateways, appended with
// `alwaysExpose: true`). They run in the driver process, never reach the sandbox, and so never
// pass the adapter's call gate (no `req:` is recorded for them). The adapter offers an MCP
// server's tools as its own gated tools, never through the core's MCP client, and defers none, so
// neither gateway has anything to reach, matching `builtin`; the adapter refuses any call to them
// through the core's `toolPolicyGuard` hook. The refusal is the gate decision: the only
// offered tools that run are the ones the adapter contributed and wrapped.

export const DISCLOSURE_TOOLS = Object.freeze(['tool_search', 'mcp_invoke']);

// A harness `toolPolicyGuard`: block a disclosure tool before it runs, let every other tool
// through to its gate. Returns the block decision, or undefined to allow.
export function disclosureToolGuard() {
  return {
    beforeToolCall: async (input) => {
      const name = input?.toolContext?.toolCall?.name;
      if (DISCLOSURE_TOOLS.includes(name)) {
        return { block: true, reason: `${name} is not available in this engine` };
      }
      return undefined;
    },
  };
}
