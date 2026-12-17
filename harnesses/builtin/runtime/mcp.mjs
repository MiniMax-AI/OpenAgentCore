import { randomUUID } from 'node:crypto';

export function createMcpPool(_initialServers = [], opts = {}) {
  const fetchImpl = opts.fetchImpl || globalThis.fetch;
  const sessions = new Map();

  async function rpcPost(server, body, headersMap, signal) {
    const url = server?.transport?.url || server?.url;
    if (!url) throw new Error(`MCP server ${server?.name || 'unknown'} missing url`);
    const cacheKey = server?._cacheKey || url;
    const headers = {
      'content-type': 'application/json',
      accept: 'application/json, text/event-stream',
      ...(server?.transport?.headers || server?.headers || {}),
      ...(headersMap || {}),
    };
    const sid = sessions.get(cacheKey);
    if (sid) headers['mcp-session-id'] = sid;

    const res = await fetchImpl(url, {
      method: 'POST',
      headers,
      body: JSON.stringify(body),
      signal,
    });
    const newSid = res.headers?.get?.('mcp-session-id');
    if (newSid) sessions.set(cacheKey, newSid);

    const raw = await res.text();
    if (!res.ok) {
      if (res.status === 401 || res.status === 403 || res.status === 404 || res.status === 410) {
        sessions.delete(cacheKey);
      }
      throw new Error(`MCP HTTP ${res.status}: ${raw.slice(0, 300)}`);
    }
    const ct = String(res.headers?.get?.('content-type') || '').toLowerCase();
    let parsed;
    if (ct.includes('text/event-stream')) {
      for (const line of raw.split('\n')) {
        if (line.startsWith('data:')) {
          const payload = line.slice(5).trim();
          if (payload && payload !== '[DONE]') {
            try {
              parsed = JSON.parse(payload);
            } catch {
              // skip non-json frames
            }
          }
        }
      }
    } else if (raw.trim()) {
      parsed = JSON.parse(raw);
    }
    if (parsed?.error) {
      throw new Error(parsed.error.message || 'MCP tool error');
    }
    return parsed?.result;
  }

  return {
    async listTools(server, headersMap, signal) {
      const url = server?.transport?.url || server?.url;
      const cacheKey = server?._cacheKey || url;
      if (cacheKey && !sessions.has(cacheKey)) {
        await rpcPost(server, {
          jsonrpc: '2.0',
          id: randomUUID(),
          method: 'initialize',
          params: {
            protocolVersion: '2025-03-26',
            capabilities: {},
            clientInfo: { name: 'oac-harness', version: '1.0.0' },
          },
        }, headersMap, signal).catch(() => {});
      }
      const res = await rpcPost(server, {
        jsonrpc: '2.0',
        id: randomUUID(),
        method: 'tools/list',
        params: {},
      }, headersMap, signal);
      return Array.isArray(res?.tools) ? res.tools : [];
    },
    async callTool(server, name, args, headersMap, signal) {
      return rpcPost(server, {
        jsonrpc: '2.0',
        id: randomUUID(),
        method: 'tools/call',
        params: { name, arguments: args ?? {} },
      }, headersMap, signal);
    },
  };
}
