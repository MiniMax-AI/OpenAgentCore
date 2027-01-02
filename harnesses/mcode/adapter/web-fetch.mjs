import dns from 'node:dns/promises';
import http from 'node:http';
import https from 'node:https';
import net from 'node:net';
import { Readable } from 'node:stream';
import { isUrlAllowedByPolicy } from './runtime/policy.mjs';

export function parseIPv6Hextets(ip) {
  const bare = String(ip).split('%')[0].toLowerCase();
  const halves = bare.split('::');
  if (halves.length > 2) return null;
  const expandSide = (side) => {
    if (!side) return [];
    const parts = side.split(':');
    const out = [];
    for (let i = 0; i < parts.length; i += 1) {
      const part = parts[i];
      if (part.includes('.')) {
        if (i !== parts.length - 1 || net.isIPv4(part) === false) return null;
        const octs = part.split('.').map(Number);
        if (octs.length !== 4 || octs.some((n) => Number.isNaN(n) || n < 0 || n > 255)) return null;
        out.push((octs[0] << 8) | octs[1], (octs[2] << 8) | octs[3]);
      } else {
        if (!/^[0-9a-f]{1,4}$/.test(part)) return null;
        out.push(Number.parseInt(part, 16));
      }
    }
    return out;
  };
  const left = expandSide(halves[0]);
  if (!left) return null;
  if (halves.length === 1) {
    return left.length === 8 ? left : null;
  }
  const right = expandSide(halves[1]);
  if (!right) return null;
  const missing = 8 - (left.length + right.length);
  if (missing < 1) return null;
  return [...left, ...new Array(missing).fill(0), ...right];
}

function isBlockedIPv4Parts(parts) {
  if (parts.length !== 4 || parts.some((n) => Number.isNaN(n) || n < 0 || n > 255)) return true;
  const [a, b] = parts;
  if (a === 0 || a === 10 || a === 127) return true;
  if (a === 169 && b === 254) return true;
  if (a === 172 && b >= 16 && b <= 31) return true;
  if (a === 192 && b === 168) return true;
  if (a === 100 && b >= 64 && b <= 127) return true;
  if (a === 198 && (b === 18 || b === 19)) return true;
  if (a >= 224) return true;
  return false;
}

export function isBlockedIP(ip) {
  if (!ip) return true;
  const zoneIdx = ip.indexOf('%');
  const bare = zoneIdx >= 0 ? ip.slice(0, zoneIdx) : ip;
  const v = net.isIP(bare);
  if (v === 4) {
    return isBlockedIPv4Parts(bare.split('.').map(Number));
  }
  if (v === 6) {
    const h = parseIPv6Hextets(bare);
    if (!h) return true;
    const allZeroPrefix = h[0] === 0 && h[1] === 0 && h[2] === 0 && h[3] === 0 && h[4] === 0;
    // :: (unspecified) or ::1 (loopback)
    if (allZeroPrefix && h[5] === 0 && h[6] === 0 && (h[7] === 0 || h[7] === 1)) return true;
    // IPv4-mapped (::ffff:0:0/96) & IPv4-compatible (::/96)
    if (allZeroPrefix && (h[5] === 0xffff || h[5] === 0)) {
      const v4 = [(h[6] >> 8) & 0xff, h[6] & 0xff, (h[7] >> 8) & 0xff, h[7] & 0xff];
      return isBlockedIPv4Parts(v4);
    }
    // IPv4-translated (::ffff:0:0:0/96 -> 0:0:0:0:ffff:0:w.x:y.z)
    if (h[0] === 0 && h[1] === 0 && h[2] === 0 && h[3] === 0 && h[4] === 0xffff && h[5] === 0) {
      const v4 = [(h[6] >> 8) & 0xff, h[6] & 0xff, (h[7] >> 8) & 0xff, h[7] & 0xff];
      return isBlockedIPv4Parts(v4);
    }
    // NAT64 well-known (64:ff9b::/96) and local-use (64:ff9b:1::/48)
    if (h[0] === 0x0064 && h[1] === 0xff9b && ((h[2] === 0 && h[3] === 0 && h[4] === 0 && h[5] === 0) || h[2] === 0x0001)) {
      return true;
    }
    // 6to4 (2002::/16) and Teredo (2001:0000::/32)
    if (h[0] === 0x2002 || (h[0] === 0x2001 && h[1] === 0x0000)) return true;
    // Unique local fc00::/7
    if ((h[0] & 0xfe00) === 0xfc00) return true;
    // Link-local fe80::/10 & deprecated site-local fec0::/10
    if ((h[0] & 0xffc0) === 0xfe80 || (h[0] & 0xffc0) === 0xfec0) return true;
    // Multicast ff00::/8
    if ((h[0] & 0xff00) === 0xff00) return true;
    return false;
  }
  return true;
}

export async function resolveAndValidateUrl(rawUrl, domainPolicy, opts = {}) {
  const label = opts.label || 'web_fetch';
  const allowLoopback = !!opts.allowLoopback;
  const u = new URL(rawUrl);
  if (u.protocol !== 'http:' && u.protocol !== 'https:') {
    throw new Error(`${label} blocked unsupported protocol: ${u.protocol}`);
  }
  if (domainPolicy && !isUrlAllowedByPolicy(u.href, domainPolicy)) {
    throw new Error(`${label} blocked by domain policy: ${u.href}`);
  }
  const host = u.hostname.replace(/^\[|\]$/g, '');
  if (!allowLoopback && (host.toLowerCase() === 'localhost' || host.toLowerCase().endsWith('.localhost'))) {
    throw new Error(`${label} blocked loopback host: ${host}`);
  }
  const literalFamily = net.isIP(host);
  if (literalFamily) {
    if (!allowLoopback && isBlockedIP(host)) {
      throw new Error(`${label} blocked private/loopback IP: ${host}`);
    }
    return { url: u, address: host, family: literalFamily };
  }
  const addrs = await dns.lookup(host, { all: true });
  if (!Array.isArray(addrs) || addrs.length === 0) {
    throw new Error(`${label} DNS lookup returned no addresses for ${host}`);
  }
  for (const a of addrs) {
    if (!allowLoopback && isBlockedIP(a.address)) {
      throw new Error(`${label} blocked resolved private/loopback IP for ${host}: ${a.address}`);
    }
  }
  const chosen = addrs[0];
  return {
    url: u,
    address: chosen.address,
    family: chosen.family || net.isIP(chosen.address) || 4,
  };
}

export async function assertFetchUrlAllowed(rawUrl, domainPolicy) {
  const allowLoopback = process.env.OAC_ALLOW_LOOPBACK_WEB_FETCH === '1';
  const res = await resolveAndValidateUrl(rawUrl, domainPolicy, { allowLoopback, label: 'web_fetch' });
  return res.url.href;
}

function pinnedHttpRequest(resolved, { method = 'GET', headers = {}, body = null, signal } = {}) {
  return new Promise((resolve, reject) => {
    const u = resolved.url;
    const isHttps = u.protocol === 'https:';
    const transport = isHttps ? https : http;
    const hostHeader = u.port ? `${u.hostname}:${u.port}` : u.hostname;
    const reqHeaders = {};
    for (const [k, v] of Object.entries(headers || {})) {
      if (k.toLowerCase() === 'host') continue;
      reqHeaders[k] = v;
    }
    reqHeaders.host = hostHeader;

    const reqOpts = {
      protocol: u.protocol,
      hostname: u.hostname.replace(/^\[|\]$/g, ''),
      port: u.port ? Number(u.port) : isHttps ? 443 : 80,
      path: `${u.pathname}${u.search}`,
      method,
      headers: reqHeaders,
      lookup(_hostname, lopts, cb) {
        if (typeof lopts === 'function') {
          lopts(null, resolved.address, resolved.family);
          return;
        }
        if (lopts?.all) {
          cb(null, [{ address: resolved.address, family: resolved.family }]);
          return;
        }
        cb(null, resolved.address, resolved.family);
      },
      ...(isHttps && net.isIP(u.hostname.replace(/^\[|\]$/g, '')) === 0
        ? { servername: u.hostname }
        : {}),
    };

    let settled = false;
    const onAbort = () => {
      const err = signal?.reason instanceof Error ? signal.reason : new Error('request aborted');
      if (!settled) {
        settled = true;
        reject(err);
      }
      clientReq.destroy(err);
    };

    const clientReq = transport.request(reqOpts, (res) => {
      signal?.removeEventListener('abort', onAbort);
      if (!settled) {
        settled = true;
        resolve(res);
      }
    });
    clientReq.on('error', (err) => {
      signal?.removeEventListener('abort', onAbort);
      if (!settled) {
        settled = true;
        reject(err);
      }
    });
    if (signal) {
      if (signal.aborted) {
        onAbort();
        return;
      }
      signal.addEventListener('abort', onAbort, { once: true });
    }

    if (body === null || body === undefined) {
      clientReq.end();
      return;
    }
    if (typeof body === 'string' || body instanceof Uint8Array) {
      clientReq.end(body);
      return;
    }
    if (typeof body.getReader === 'function') {
      Readable.fromWeb(body).pipe(clientReq);
      return;
    }
    if (typeof body[Symbol.asyncIterator] === 'function') {
      Readable.from(body).pipe(clientReq);
      return;
    }
    clientReq.end(String(body));
  });
}

function readStreamCapped(res, maxBytes, signal) {
  return new Promise((resolve, reject) => {
    const chunks = [];
    let total = 0;
    let done = false;
    const onAbort = () => {
      if (done) return;
      done = true;
      const err = signal?.reason instanceof Error ? signal.reason : new Error('web_fetch aborted');
      res.destroy(err);
      reject(err);
    };
    const cleanup = () => {
      signal?.removeEventListener('abort', onAbort);
    };
    if (signal) {
      if (signal.aborted) {
        onAbort();
        return;
      }
      signal.addEventListener('abort', onAbort, { once: true });
    }
    res.on('data', (chunk) => {
      if (done) return;
      const buf = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk);
      if (buf.byteLength === 0) return;
      const remaining = maxBytes - total;
      // At the exact cap, wait for EOF or one more byte to distinguish truncation.
      if (buf.byteLength > remaining) {
        chunks.push(buf.subarray(0, remaining));
        total += remaining;
        done = true;
        cleanup();
        res.destroy();
        resolve({ bytes: Buffer.concat(chunks, total), truncated: true });
        return;
      }
      chunks.push(buf);
      total += buf.byteLength;
    });
    res.on('end', () => {
      if (!done) {
        done = true;
        cleanup();
        resolve({ bytes: Buffer.concat(chunks, total), truncated: false });
      }
    });
    res.on('close', () => {
      if (!done) {
        done = true;
        cleanup();
        resolve({ bytes: Buffer.concat(chunks, total), truncated: false });
      }
    });
    res.on('error', (err) => {
      if (!done) {
        done = true;
        cleanup();
        reject(err);
      }
    });
  });
}

async function resolveWithPolicies(rawUrl, policies, opts) {
  let resolved;
  const active = policies.filter((p) => Array.isArray(p) && p.length > 0);
  if (active.length === 0) {
    return resolveAndValidateUrl(rawUrl, undefined, opts);
  }
  for (const pol of active) {
    resolved = await resolveAndValidateUrl(rawUrl, pol, opts);
  }
  return resolved;
}

export async function safeWebFetch(reqOrUrl, extraOpts = {}) {
  const req = typeof reqOrUrl === 'string' ? { url: reqOrUrl, ...(extraOpts || {}) } : (reqOrUrl || {});
  const allowLoopback = process.env.OAC_ALLOW_LOOPBACK_WEB_FETCH === '1';
  const deadlineSig = AbortSignal.timeout(30_000);
  const sig = req.signal ? AbortSignal.any([req.signal, deadlineSig]) : deadlineSig;
  const policies = [req.domainPolicy, req.allowedDomains];
  let curResolved = await resolveWithPolicies(req.url, policies, {
    allowLoopback,
    label: 'web_fetch',
  });
  const requestedBytes = Number(req.maxBytes);
  const maxBytes = Number.isFinite(requestedBytes) && requestedBytes > 0
    ? Math.max(1024, Math.min(4 * 1024 * 1024, Math.floor(requestedBytes)))
    : 512 * 1024;
  for (let hop = 0; hop <= 5; hop += 1) {
    const res = await pinnedHttpRequest(curResolved, {
      method: 'GET',
      headers: { 'user-agent': 'OpenAgentCore-WebFetch/1.0' },
      signal: sig,
    });
    const status = res.statusCode ?? 0;
    if (status >= 300 && status < 400) {
      const loc = res.headers.location;
      res.resume();
      if (!loc) throw new Error(`web_fetch redirect ${status} without location`);
      const nextRaw = new URL(Array.isArray(loc) ? loc[0] : loc, curResolved.url.href).href;
      curResolved = await resolveWithPolicies(nextRaw, policies, {
        allowLoopback,
        label: 'web_fetch',
      });
      continue;
    }
    const rawCT = res.headers['content-type'];
    const contentType = (Array.isArray(rawCT) ? rawCT[0] : rawCT) || 'text/plain';
    const { bytes, truncated } = await readStreamCapped(res, maxBytes, sig);
    const text = new TextDecoder('utf-8', { fatal: false }).decode(bytes);
    return {
      url: req.url,
      finalUrl: curResolved.url.href,
      status,
      contentType,
      content: text,
      truncated,
      retrievedAt: new Date().toISOString(),
    };
  }
  throw new Error('web_fetch exceeded maximum redirect hops');
}

function toPlainHeaders(h) {
  const out = {};
  if (!h) return out;
  if (typeof h.forEach === 'function') {
    h.forEach((v, k) => {
      out[k] = v;
    });
    return out;
  }
  if (Array.isArray(h)) {
    for (const [k, v] of h) out[k] = v;
    return out;
  }
  for (const [k, v] of Object.entries(h)) {
    if (v !== undefined) out[k] = String(v);
  }
  return out;
}

export async function safeMcpFetch(input, init = {}) {
  const allowLoopback =
    process.env.OAC_ALLOW_LOOPBACK_MCP === '1' || process.env.OAC_ALLOW_LOOPBACK_WEB_FETCH === '1';
  const rawUrl = typeof input === 'string' || input instanceof URL ? String(input) : input.url;
  const reqMethod = (init.method ?? (typeof input === 'object' && 'method' in input ? input.method : 'GET') ?? 'GET').toUpperCase();
  const baseHeaders = {
    ...(typeof input === 'object' && 'headers' in input ? toPlainHeaders(input.headers) : {}),
    ...toPlainHeaders(init.headers),
  };
  let reqBody = init.body ?? null;
  if (reqBody === null && typeof input === 'object' && 'body' in input && input.body !== null) {
    const ab = await input.arrayBuffer();
    reqBody = new Uint8Array(ab);
  } else if (typeof reqBody === 'object' && reqBody !== null && typeof reqBody.getReader === 'function') {
    const chunks = [];
    const reader = reqBody.getReader();
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      if (value) chunks.push(Buffer.from(value));
    }
    reqBody = Buffer.concat(chunks);
  }

  const parentSig = init.signal ?? (typeof input === 'object' && 'signal' in input ? input.signal : undefined);
  const timeoutSig = AbortSignal.timeout(120_000);
  const sig = parentSig ? AbortSignal.any([parentSig, timeoutSig]) : timeoutSig;

  let curMethod = reqMethod;
  let curHeaders = { ...baseHeaders };
  let curBody = reqBody;
  let curResolved = await resolveAndValidateUrl(rawUrl, undefined, { allowLoopback, label: 'mcp_fetch' });
  const initialOrigin = curResolved.url.origin;

  for (let hop = 0; hop <= 5; hop += 1) {
    const res = await pinnedHttpRequest(curResolved, {
      method: curMethod,
      headers: curHeaders,
      body: curBody,
      signal: sig,
    });
    const status = res.statusCode ?? 0;
    if (status >= 300 && status < 400 && (init.redirect ?? 'follow') === 'follow') {
      const loc = res.headers.location;
      res.resume();
      if (!loc) throw new Error(`mcp_fetch redirect ${status} without location`);
      const nextRaw = new URL(Array.isArray(loc) ? loc[0] : loc, curResolved.url.href).href;
      curResolved = await resolveAndValidateUrl(nextRaw, undefined, { allowLoopback, label: 'mcp_fetch' });
      if (curResolved.url.origin !== initialOrigin) {
        for (const k of Object.keys(curHeaders)) {
          if (k.toLowerCase() === 'authorization' || k.toLowerCase() === 'cookie') {
            delete curHeaders[k];
          }
        }
      }
      if (status === 301 || status === 302 || status === 303) {
        curMethod = 'GET';
        curBody = null;
      }
      continue;
    }

    const respHeaders = new Headers();
    for (const [k, v] of Object.entries(res.headers)) {
      if (v === undefined) continue;
      if (Array.isArray(v)) {
        for (const item of v) respHeaders.append(k, item);
      } else {
        respHeaders.set(k, String(v));
      }
    }
    const noBodyStatus = status === 204 || status === 205 || status === 304 || curMethod === 'HEAD';
    let webBody = null;
    if (!noBodyStatus) {
      const onStreamAbort = () => {
        res.destroy(sig.reason instanceof Error ? sig.reason : new Error('mcp_fetch aborted'));
      };
      const cleanupBodyAbort = () => sig.removeEventListener('abort', onStreamAbort);
      if (sig.aborted) {
        onStreamAbort();
        throw sig.reason instanceof Error ? sig.reason : new Error('mcp_fetch aborted');
      }
      sig.addEventListener('abort', onStreamAbort, { once: true });
      res.once('end', cleanupBodyAbort);
      res.once('close', cleanupBodyAbort);
      res.once('error', cleanupBodyAbort);
      webBody = Readable.toWeb(res);
    }
    return new Response(webBody, {
      status,
      statusText: res.statusMessage || '',
      headers: respHeaders,
    });
  }
  throw new Error('mcp_fetch exceeded maximum redirect hops');
}
