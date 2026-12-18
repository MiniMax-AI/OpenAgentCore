import { safeWebFetch } from './web-fetch.mjs';
import { evaluateToolPermission } from './permissions.mjs';

export function webFetchOffer(agent, networking) {
  if (!evaluateToolPermission(agent, 'web_fetch').enabled) return null;
  const type = networking?.type;
  if (type === 'limited') {
    const hosts = (Array.isArray(networking.allowed_hosts) ? networking.allowed_hosts : []).filter((h) => typeof h === 'string' && h.trim() !== '');
    if (hosts.length === 0) return null;
    return { domainPolicy: hosts };
  }
  if (!type || type === 'none' || type === 'offline') return null;
  return { domainPolicy: undefined };
}

export function webFetchAllowedDomains(agent) {
  const toolset = (Array.isArray(agent?.tools) ? agent.tools : []).find((t) => t?.type === 'agent_toolset_20260401');
  const cfg = Array.isArray(toolset?.configs) ? toolset.configs.find((c) => c?.name === 'web_fetch') : undefined;
  if (!Array.isArray(cfg?.allowed_domains)) return undefined;
  const list = cfg.allowed_domains.filter((h) => typeof h === 'string' && h.trim() !== '');
  return list.length > 0 ? list : undefined;
}

// A LocalWebFetchAdapter over the copied safeWebFetch, run in the driver (never the sandbox). GET
// only; a refusal or network error becomes a non-zero base_resp.status_code so the core returns an
// error result rather than taking the message for page content.
export function createWebFetchAdapter({ domainPolicy, allowedDomains }) {
  return {
    fetch: async (_ctx, input, signal) => {
      if (input?.method && String(input.method).toUpperCase() !== 'GET') {
        return { base_resp: { status_code: 1, status_msg: 'web_fetch supports GET only' } };
      }
      try {
        const r = await safeWebFetch({ url: input.url, domainPolicy, allowedDomains, signal });
        const content = typeof r.content === 'string' ? r.content : '';
        return {
          content,
          status: r.status,
          finalUrl: r.finalUrl,
          contentType: r.contentType,
          bytes: Buffer.byteLength(content, 'utf8'),
          truncated: false,
          base_resp: { status_code: 0 },
        };
      } catch (err) {
        return { base_resp: { status_code: 1, status_msg: String(err?.message ?? err) } };
      }
    },
  };
}
