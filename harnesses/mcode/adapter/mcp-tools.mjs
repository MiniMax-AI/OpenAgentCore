import { randomUUID } from 'node:crypto';
import { createMcpPool } from './runtime/mcp.mjs';
import { safeMcpFetch } from './web-fetch.mjs';
import { enabledIn } from './permissions.mjs';
import { maybeCrash } from './crash.mjs';

export function unknownMcpResult(name) {
  return result(name, [{ type: 'text', text: `The outcome of ${name} is unknown after a restart. Check before calling it again.` }], true);
}

export function mcpAllowed(networking) {
  if (!networking) return false;
  return networking.allow_mcp_servers !== false && (networking.type !== 'limited' || networking.allow_mcp_servers === true);
}

export async function mcpTools({ drive, agent, networking }) {
  const serverOf = new Map();
  const tools = [];
  const servers = Array.isArray(agent?.mcp_servers) ? agent.mcp_servers : [];
  if (servers.length === 0 || !mcpAllowed(networking)) return { tools, serverOf };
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
    const set = agent.tools?.find((t) => t?.type === 'mcp_toolset' && t.mcp_server_name === server?.name);
    if (!set) continue;
    const listed = await pool.listTools(server, await headersFor(server), signal).catch(() => []);
    for (const tool of listed) {
      if (!tool?.name || serverOf.has(tool.name) || !enabledIn(set, tool.name)) continue;
      serverOf.set(tool.name, server.name);
      const pending = drive.pendingMcp?.get(tool.name);
      const replaySafe = tool.annotations?.readOnlyHint === true || tool.annotations?.idempotentHint === true;
      tools.push({
        source: 'configured',
        def: {
          name: tool.name,
          ...(pending?.server === server.name ? { loading: pending.loading } : {}),
          description: tool.description || `MCP tool ${tool.name}`,
          schema: tool.inputSchema || { type: 'object', properties: {} },
        },
        impl: {
          execute: async (ctx, input, toolSignal) => {
            // A request alone does not tell a restarted drive whether the RPC started.
            maybeCrash('mcp-requested');
            if (!ctx.toolCallId) throw new Error('MCP call without a tool call id');
            const attempt = randomUUID();
            const { body } = await drive.ports.log.postEvent({
              type: 'mcode.mcp_dispatch', dedupeKey: `mcp:${ctx.toolCallId}`, body: { attempt, replaySafe },
            });
            if (body.attempt !== attempt && !(body.replaySafe && replaySafe)) {
              return unknownMcpResult(tool.name);
            }
            let raw;
            try {
              raw = await pool.callTool(server, tool.name, input ?? {}, await headersFor(server), toolSignal ?? signal);
            } catch (err) {
              return result(tool.name, [{ type: 'text', text: `mcp error: ${err?.message || String(err)}` }], true);
            }
            maybeCrash('mcp-answered');
            const content = Array.isArray(raw?.content) ? raw.content : [{ type: 'text', text: typeof raw === 'string' ? raw : JSON.stringify(raw ?? {}) }];
            return result(tool.name, content, Boolean(raw?.isError));
          },
        },
      });
    }
  }
  return { tools, serverOf };
}

function result(name, content, isError) {
  return { tool_name: name, content, isError, text: content.map((b) => (b?.type === 'text' ? b.text : '')).join('') };
}
