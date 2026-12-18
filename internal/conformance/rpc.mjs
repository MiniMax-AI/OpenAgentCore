// The JSON-RPC client the conformance runner calls the server's internal RPC with: a method
// table, HTTP transport with retries, and clients bound to a session log writer.
import { randomUUID } from 'node:crypto';
import { InvalidInputError, OwnershipLostError, ToolCallClosedError } from './errors.mjs';

export function defineMethods(specMap) {
  return Object.freeze({ ...specMap });
}

export const SESSION_LOG_METHODS = defineMethods({
  'log.events.head': {},
  'log.events.read': {},
  'log.events.readSeqs': {},
  'log.events.byDedupe': {},
  'log.events.threadIds': {},
  'log.events.now': {},
  'log.createThread': { write: true },
  'log.read': {},
  'log.writer.append': { write: true, bound: { via: 'log.bind', arity: 2, props: { ref: 0 } } },
  'log.writer.appendContext': { write: true, bound: { via: 'log.bind', arity: 2, props: { ref: 0 } } },
  'log.writer.requestTool': { write: true, bound: { via: 'log.bind', arity: 2, props: { ref: 0 } } },
  'log.writer.putToolResult': { write: true, bound: { via: 'log.bind', arity: 2, props: { ref: 0 } } },
  'log.holds': {},
  'log.postMessage': { write: true },
  'log.postInterrupt': { write: true },
  'log.postEvent': { write: true },
  'log.unconsumedInputs': {},
  'log.recordClientToolResult': { write: true },
  'log.recordToolConfirmation': { write: true },
  'log.putToolResult': { write: true },
  'log.closeLostSandboxCalls': { write: true },
  'log.markSandboxDelivered': { write: true },
  'log.getToolResult': {},
  'log.toolUse': {},
  'log.toolWait': {},
  'log.pendingSandboxRequests': {},
  'log.context': {},
  'log.contextBefore': {},
  'log.archives': {},
  'log.archiveRecords': {},
});

export const RUNNER_METHODS = defineMethods({
  ...SESSION_LOG_METHODS,
  'bell.rings': { wait: { arg: 1, maxMs: 25_000 } },
  'agents.getAgent': {},
  'agents.getSessionAgent': {},
  'skills.getSkills': {},
  'previews.append': {},
  'previews.read': {},
});

export const SANDBOX_METHODS = defineMethods({
  'sandbox.read': { wait: { arg: 0, maxMs: 25_000 } },
  'sandbox.submitResult': { write: true },
  'work.heartbeat': {},
  'work.stop': { write: true },
  'resources.resolve': {},
  'resources.read': {},
});

export function fetchSend({ url, token, headers: extraHeaders, timeoutMs = 30_000 } = {}) {
  return async (payload, { signal, waitMs } = {}) => {
    const reqTimeout = Math.max(timeoutMs, (Number(waitMs) || 0) + 10_000);
    const ac = new AbortController();
    const timer = setTimeout(() => ac.abort(new Error(`RPC HTTP timeout after ${reqTimeout}ms`)), reqTimeout);
    const onParentAbort = () => ac.abort(signal?.reason ?? new Error('aborted'));
    if (signal) {
      if (signal.aborted) {
        clearTimeout(timer);
        const err = new Error(signal.reason?.message ?? 'aborted');
        err.name = 'AbortError';
        throw err;
      }
      signal.addEventListener('abort', onParentAbort, { once: true });
    }
    try {
      const headers = {
        'content-type': 'application/json',
        accept: 'application/json',
        ...(extraHeaders && typeof extraHeaders === 'object' ? extraHeaders : {}),
      };
      if (token && !headers.authorization && !headers.Authorization) {
        headers.authorization = `Bearer ${token}`;
      }
      const res = await fetch(url, {
        method: 'POST',
        headers,
        body: JSON.stringify(payload),
        signal: ac.signal,
      });
      const text = await res.text();
      if (!res.ok) {
        const httpErr = new Error(`RPC HTTP ${res.status}: ${text.slice(0, 300)}`);
        httpErr.statusCode = res.status;
        httpErr.retryable = res.status >= 500 || res.status === 429;
        throw httpErr;
      }
      try {
        return JSON.parse(text);
      } catch (parseErr) {
        const e = new Error(`invalid JSON-RPC response: ${parseErr.message}`);
        e.retryable = false;
        throw e;
      }
    } finally {
      clearTimeout(timer);
      if (signal) signal.removeEventListener('abort', onParentAbort);
    }
  };
}

function hydrateRpcError(rpcErr) {
  const name = rpcErr?.data?.name || 'Error';
  const fields = (rpcErr?.data?.fields && typeof rpcErr.data.fields === 'object') ? rpcErr.data.fields : {};
  let err;
  if (name === 'OwnershipLostError') {
    err = new OwnershipLostError(fields.ref, rpcErr.message || 'lease lost');
  } else if (name === 'InvalidInputError') {
    err = new InvalidInputError(rpcErr.message || 'invalid input');
  } else if (name === 'ToolCallClosedError') {
    err = new ToolCallClosedError(fields.ref, fields.toolUseId ?? '', rpcErr.message || 'tool call closed');
  } else {
    err = new Error(rpcErr?.message || 'rpc error');
    err.name = name;
    Object.assign(err, fields);
  }
  err.code = rpcErr?.code;
  err.data = rpcErr?.data;
  err.retryable = false;
  return err;
}

export function createRpcClient({ table = {}, send, retryForMs = 5_000, onRetry } = {}) {
  return {
    async call(method, params = [], signal) {
      const spec = table[method] ?? {};
      const id = spec.write ? `w_${randomUUID()}` : `r_${randomUUID()}`;
      let waitMs = 0;
      if (spec.wait && Array.isArray(params)) {
        const argVal = params[spec.wait.arg];
        if (typeof argVal === 'number') waitMs = argVal;
        else if (argVal && typeof argVal.waitMs === 'number') waitMs = argVal.waitMs;
        if (spec.wait.maxMs && waitMs > spec.wait.maxMs) waitMs = spec.wait.maxMs;
      }
      const deadline = Date.now() + Math.max(0, Number(retryForMs) || 0);
      let attempt = 0;
      while (true) {
        if (signal?.aborted) {
          const e = new Error(signal.reason?.message ?? 'aborted');
          e.name = 'AbortError';
          throw e;
        }
        try {
          const frame = await send({ jsonrpc: '2.0', id, method, params }, { signal, waitMs });
          if (frame && frame.error) {
            throw hydrateRpcError(frame.error);
          }
          return frame?.result;
        } catch (err) {
          const isAbort = signal?.aborted || err?.name === 'AbortError';
          const transient = !isAbort && (err?.retryable === true || err?.name === 'TypeError');
          if (!transient || Date.now() >= deadline) {
            throw err;
          }
          attempt += 1;
          onRetry?.(method, err);
          const backoff = Math.min(1000, 50 * Math.pow(2, Math.min(attempt - 1, 4)));
          await new Promise((r) => {
            if (!signal) {
              setTimeout(r, backoff);
              return;
            }
            const onA = () => {
              clearTimeout(t);
              r();
            };
            const t = setTimeout(() => {
              signal.removeEventListener('abort', onA);
              r();
            }, backoff);
            signal.addEventListener('abort', onA, { once: true });
          });
        }
      }
    },
  };
}

function setNested(root, pathParts, val) {
  let cur = root;
  for (let i = 0; i < pathParts.length - 1; i += 1) {
    const seg = pathParts[i];
    if (!cur[seg] || typeof cur[seg] !== 'object') cur[seg] = {};
    cur = cur[seg];
  }
  cur[pathParts[pathParts.length - 1]] = val;
}

export function clientOf(table, rpcClient, signalOf) {
  const root = {};
  const boundCreators = new Map();

  for (const [method, spec] of Object.entries(table || {})) {
    if (spec?.bound?.via) {
      const via = spec.bound.via;
      if (!boundCreators.has(via)) {
        boundCreators.set(via, { arity: spec.bound.arity ?? 2, props: spec.bound.props ?? {}, methods: [] });
      }
      boundCreators.get(via).methods.push({ method, spec });
      continue;
    }
    const parts = method.split('.');
    setNested(root, parts, (...args) => {
      const baseSig = signalOf?.();
      let callArgs = args;
      let argSig;
      const last = args.length > 0 ? args[args.length - 1] : undefined;
      if (last && typeof last === 'object' && typeof last.aborted === 'boolean' && typeof last.addEventListener === 'function') {
        argSig = last;
        callArgs = args.slice(0, -1);
      }
      const sig = baseSig && argSig ? AbortSignal.any([baseSig, argSig]) : (argSig || baseSig);
      return rpcClient.call(method, callArgs, sig);
    });
  }

  for (const [via, info] of boundCreators.entries()) {
    const viaParts = via.split('.');
    setNested(root, viaParts, (...boundArgs) => {
      const prefix = boundArgs.slice(0, info.arity);
      const obj = {};
      for (const [propName, argIdx] of Object.entries(info.props)) {
        obj[propName] = boundArgs[argIdx];
      }
      for (const { method } of info.methods) {
        const subName = method.split('.').at(-1);
        obj[subName] = (...callArgs) => rpcClient.call(method, [...prefix, ...callArgs], signalOf?.());
      }
      return obj;
    });
  }
  return root;
}
