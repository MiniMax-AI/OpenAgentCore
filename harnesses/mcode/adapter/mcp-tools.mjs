// MCP: the tools of the servers the agent's mcp_toolset entries name, reached as builtin reaches
// them. The driver calls each server itself over OAC's guarded fetcher (safeMcpFetch) with the
// headers OAC resolves for the server's URL from the session's vaults (runner.credentials.resolveMCP),
// so a credential never enters the sandbox, the core's config or the model. The core's own MCP
// client is not used: each tool is a native tool behind the gate, so its call records an
// agent.mcp_tool_use and follows the mcp_toolset's permission policy, which asks when it states none.
import { createMcpPool } from './runtime/mcp.mjs';
import { safeMcpFetch } from './web-fetch.mjs';
import { evaluateMcpToolPermission } from './permissions.mjs';
import { maybeCrash } from './crash.mjs';

// Whether the session's networking lets the agent reach MCP servers, as builtin decides it. When
// the networking cannot be read, it does not.
export function mcpAllowed(networking) {
  if (!networking) return false;
  return networking.allow_mcp_servers !== false && (networking.type !== 'limited' || networking.allow_mcp_servers === true);
}

function toolsetNames(agent, serverName) {
  const tools = Array.isArray(agent?.tools) ? agent.tools : [];
  return tools.some((t) => t?.type === 'mcp_toolset' && t.mcp_server_name === serverName);
}

// The core tools for the agent's MCP servers, ungated, and a map of each tool's name to its
// server's name. A server that no mcp_toolset names gives none, nor does one whose tools cannot be
// listed; a tool its toolset turns off is left out. A tool whose annotations say it changes
// nothing or can be repeated (readOnlyHint, idempotentHint) is marked `replaySafe`.
export async function mcpTools({ drive, agent, networking }) {
  const byName = new Map();
  const tools = [];
  const servers = Array.isArray(agent?.mcp_servers) ? agent.mcp_servers : [];
  if (servers.length === 0 || !mcpAllowed(networking)) return { tools, byName };
  const pool = createMcpPool([], { fetchImpl: safeMcpFetch });
  const signal = drive.lease.signal;
  const headersFor = async (server) => {
    const url = server?.transport?.url || server?.url || '';
    if (!url) return undefined;
    const res = await drive.ports.credentials.resolveMCP(url).catch(() => undefined);
    const headers = { ...(res?.headers && typeof res.headers === 'object' ? res.headers : {}) };
    if (drive.traceparent && !headers.traceparent && !headers.Traceparent) headers.traceparent = drive.traceparent;
    return Object.keys(headers).length > 0 ? headers : undefined;
  };
  for (const server of servers) {
    if (!toolsetNames(agent, server?.name)) continue;
    const listed = await pool.listTools(server, await headersFor(server), signal).catch(() => []);
    for (const tool of listed) {
      if (!tool?.name || byName.has(tool.name) || !evaluateMcpToolPermission(agent, server.name, tool.name).enabled) continue;
      byName.set(tool.name, server.name);
      tools.push({
        replaySafe: tool.annotations?.readOnlyHint === true || tool.annotations?.idempotentHint === true,
        def: {
          name: tool.name,
          description: tool.description || `MCP tool ${tool.name}`,
          schema: tool.inputSchema || { type: 'object', properties: {} },
        },
        impl: {
          execute: async (_ctx, input, toolSignal) => {
            let raw;
            try {
              raw = await pool.callTool(server, tool.name, input ?? {}, await headersFor(server), toolSignal ?? signal);
            } catch (err) {
              return result(tool.name, [{ type: 'text', text: `mcp error: ${err?.message || String(err)}` }], true);
            }
            // M1: the server ran the call; the driver dies before the result is recorded.
            maybeCrash('M1');
            const content = Array.isArray(raw?.content) ? raw.content : [{ type: 'text', text: typeof raw === 'string' ? raw : JSON.stringify(raw ?? {}) }];
            return result(tool.name, content, Boolean(raw?.isError));
          },
        },
      });
    }
  }
  return { tools, byName };
}

// Wraps a gated MCP tool. A call the gate already recorded as allowed but with no result was sent
// by a run that died before its result was recorded, so whether the server ran it is unknown. It
// is sent again only when the tool is replaySafe; otherwise the model is told the outcome is
// unknown, so it checks before calling again. A call that waited for the user's approval is
// recorded when it asks, not when it is sent, so it cannot be told apart this way and runs once
// approved, as on builtin.
export function guardReplay(gated, ledger, replaySafe) {
  if (replaySafe) return gated;
  return {
    ...gated,
    impl: {
      ...gated.impl,
      execute: async (ctx, input, signal, onUpdate) => {
        const X = ctx?.toolCallId;
        const f = X ? await ledger.facts(X) : undefined;
        if (f && f.result === undefined && f.requested && f.permission === 'allow') {
          const name = gated.def?.name;
          return result(name, [{ type: 'text', text: `The call to ${name} was sent, but the engine stopped before its result came back, so whether it took effect is unknown. Check before calling it again.` }], true);
        }
        return gated.impl.execute(ctx, input, signal, onUpdate);
      },
    },
  };
}

function result(name, content, isError) {
  return { tool_name: name, content, isError, text: content.map((b) => (b?.type === 'text' ? b.text : '')).join('') };
}
