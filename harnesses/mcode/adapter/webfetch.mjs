// web_fetch from the agent toolset, run by the core's LocalWebFetchTool over OAC's own fetcher.
// safeWebFetch and its policy helper (runtime/policy.mjs) are copied byte for byte from
// harnesses/builtin (a test asserts the copies are equal), so mcode fetches exactly as builtin
// does: GET only, the private-address guard, the networking allowed_hosts and the allowed_domains.
import { safeWebFetch } from './web-fetch.mjs';
import { evaluateToolPermission } from './permissions.mjs';

// The domain policy when web_fetch is offered, else null. It is offered when the toolset enables it
// and the session networking allows it: unrestricted, or limited with at least one allowed host.
export function webFetchOffer(agent, networking) {
  if (!evaluateToolPermission(agent, 'web_fetch').enabled) return null;
  const type = networking?.type;
  if (type === 'limited') {
    const hosts = (Array.isArray(networking.allowed_hosts) ? networking.allowed_hosts : []).filter((h) => typeof h === 'string' && h.trim() !== '');
    if (hosts.length === 0) return null;
    return { domainPolicy: hosts };
  }
  if (!type || type === 'none' || type === 'offline') return null;
  return { domainPolicy: undefined }; // unrestricted: no host allowlist
}

// The agent's web_fetch allowed_domains (toolset config), the second policy safeWebFetch applies.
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
