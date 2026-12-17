import * as readline from 'node:readline';
import {
  OwnershipLostError,
  createMcpPool,
  driveSession,
  endpointLlm,
  resolveSubagents,
  submitCustomToolResult,
  threadAgent,
} from './runtime/index.mjs';
import { safeMcpFetch, safeWebFetch } from './web-fetch.mjs';



// JSON-RPC 2.0 frames own stdout exclusively; send diagnostics to stderr.
console.log = (...args) => console.error('[minimax-code-driver]', ...args);
console.info = (...args) => console.error('[minimax-code-driver]', ...args);
console.warn = (...args) => console.error('[minimax-code-driver]', ...args);

let nextId = 1;
const pendingOutgoing = new Map(); // id -> { resolve, reject, scopeId }
const drives = new Map(); // scope_id -> active drive state
const NON_OWN_INPUT_TYPES = new Set([
  'user.message',
  'user.define_outcome',
  'user.custom_tool_result',
  'agent.thread_message_received',
  'system.message',
  'session.thread_event',
  'span.outcome_evaluation_ongoing',
  'session.sandbox_delivered',
]);

async function isThreadClosedInLog(log, ref) {
  const tail = await log.read(ref, { order: 'desc', limit: 20 });
  if (!Array.isArray(tail)) return false;
  for (const ev of tail) {
    if (!ev || NON_OWN_INPUT_TYPES.has(ev.type)) continue;
    if (ev.type === 'session.thread_status_terminated') return true;
    if (ev.type === 'session.status_idle') return ev.body?.in_place !== true;
    return false;
  }
  return false;
}

const CONTEXT_RECORD_TYPES = [
  'user.message',
  'user.define_outcome',
  'user.custom_tool_result',
  'agent.thread_message_received',
  'agent.message',
  'agent.tool_result',
  'agent.mcp_tool_result',
  'system.message',
];
const MAX_CONTEXT_CACHE = 64;
const contextCache = new Map(); // `${sessionId}\0${threadId}` -> { baseSeq, revision, records }

function setLRU(map, max, key, entry) {
  if (map.has(key)) {
    map.delete(key);
  } else if (map.size >= max) {
    const oldest = map.keys().next().value;
    if (oldest !== undefined) map.delete(oldest);
  }
  map.set(key, entry);
}

function setCachedContext(key, entry) {
  setLRU(contextCache, MAX_CONTEXT_CACHE, key, entry);
}

function sendLine(obj) {
  process.stdout.write(`${JSON.stringify(obj)}\n`);
}

function callHost(method, params, scopeId = '', signal = undefined) {
  const id = `drv_${nextId++}`;
  return new Promise((resolve, reject) => {
    let settled = false;
    const onAbort = () => {
      if (settled) return;
      settled = true;
      pendingOutgoing.delete(id);
      reject(signal?.reason instanceof Error ? signal.reason : ownershipLostError('cancelled host callback'));
    };
    if (signal) {
      if (signal.aborted) {
        onAbort();
        return;
      }
      signal.addEventListener('abort', onAbort, { once: true });
    }
    pendingOutgoing.set(id, {
      scopeId,
      resolve(val) {
        if (settled) return;
        settled = true;
        if (signal) signal.removeEventListener('abort', onAbort);
        resolve(val);
      },
      reject(err) {
        if (settled) return;
        settled = true;
        if (signal) signal.removeEventListener('abort', onAbort);
        reject(err);
      },
    });
    sendLine({ jsonrpc: '2.0', id, method, params });
  });
}

function makeRpcError(code, message, data) {
  return { code, message, ...(data !== undefined ? { data } : {}) };
}

function ownershipLostError(msg = 'lease lost or cancelled') {
  return new OwnershipLostError({ sessionId: 'unknown', threadId: 'main' }, msg);
}

function makeSyntheticInterrupt(sessionId, threadId) {
  return {
    sessionId,
    threadId,
    seq: Number.MAX_SAFE_INTEGER,
    type: 'user.interrupt',
    body: {},
    createdAt: Date.now(),
  };
}

function createLocalDoorbell() {
  const listeners = new Set();
  return {
    subscribe(fn) {
      listeners.add(fn);
      return () => {
        listeners.delete(fn);
      };
    },
    ring(event) {
      for (const fn of [...listeners]) {
        try {
          fn(event);
        } catch (err) {
          console.error('[minimax-code-driver] doorbell listener error:', err);
        }
      }
    },
    clear() {
      listeners.clear();
    },
  };
}

function createRunnerPortsProxy(state) {
  const { scopeId, sessionId, threadId } = state;
  const assertActiveRead = () => {
    if (state.cancelled) {
      throw ownershipLostError('cancelled before read');
    }
  };
  const rpc = async (method, params = {}) => {
    try {
      return await callHost(method, { scope_id: scopeId, ...params }, scopeId, state.writeAbort.signal);
    } catch (err) {
      if (err?.data?.name === 'OwnershipLostError') {
        throw ownershipLostError(err.message);
      }
      throw err;
    }
  };

  const log = {
    doorbell: state.doorbell,
    async createThread(ref) {
      assertActiveRead();
      return rpc('runner.log.createThread', { ref });
    },
    bind(targetRef) {
      return makeWriter(targetRef);
    },
    async holds(ref, ownership) {
      assertActiveRead();
      return rpc('runner.log.holds', { ref, ownership });
    },
    async postEvent(ref, event) {
      if (state.cancelled) {
        throw ownershipLostError('cancelled postEvent');
      }
      markContextDirty();
      try {
        return await rpc('runner.log.postEvent', { ref, event });
      } finally {
        markContextDirty();
      }
    },
    async read(ref, opts) {
      if (state.cancelled) {
        const isWatchInterrupts =
          !state.interruptDelivered &&
          Array.isArray(opts?.types) &&
          opts.types.includes('user.interrupt') &&
          opts?.order !== 'desc';
        if (isWatchInterrupts) {
          state.interruptDelivered = true;
          return [makeSyntheticInterrupt(ref.sessionId ?? sessionId, ref.threadId ?? threadId)];
        }
        throw ownershipLostError('cancelled read');
      }
      return rpc('runner.log.read', { ref, opts });
    },
    async context(ref) {
      assertActiveRead();
      const targetRef = {
        sessionId: ref?.sessionId ?? sessionId,
        threadId: ref?.threadId ?? threadId,
      };
      const isOwnRef = targetRef.sessionId === sessionId && targetRef.threadId === threadId;
      const key = `${targetRef.sessionId}\0${targetRef.threadId}`;
      if (isOwnRef && state.contextCleanEpoch === state.contextEpoch) {
        const cached = contextCache.get(key);
        if (cached) {
          setCachedContext(key, cached);
          return { revision: cached.revision, records: [...cached.records] };
        }
      }
      const epochBefore = state.contextEpoch;
      const head = await log.events.head(targetRef);
      if (!head) {
        contextCache.delete(key);
        return { revision: 0, records: [] };
      }
      const baseSeq = head.baseSeq ?? 0;
      const contextSeq = head.contextSeq ?? 0;
      const cached = contextCache.get(key);
      if (cached && cached.baseSeq === baseSeq && cached.revision === contextSeq) {
        setCachedContext(key, cached);
        if (isOwnRef && state.contextEpoch === epochBefore) {
          state.contextCleanEpoch = epochBefore;
        }
        return { revision: cached.revision, records: [...cached.records] };
      }
      if (cached && cached.baseSeq === baseSeq && contextSeq > cached.revision) {
        const delta = await log.read(targetRef, {
          types: CONTEXT_RECORD_TYPES,
          afterSeq: cached.revision,
          beforeSeq: contextSeq + 1,
        });
        const nextRecords = [...cached.records];
        if (Array.isArray(delta)) {
          for (const ev of delta) {
            const rec = ev?.body?.record;
            if (rec !== undefined && rec !== null) {
              nextRecords.push({ seq: ev.seq, record: rec });
            }
          }
        }
        const entry = { baseSeq, revision: contextSeq, records: nextRecords };
        const latest = contextCache.get(key);
        if (!latest || latest.baseSeq < baseSeq || (latest.baseSeq === baseSeq && contextSeq >= latest.revision)) {
          setCachedContext(key, entry);
        }
        if (isOwnRef && state.contextEpoch === epochBefore && contextCache.has(key)) {
          state.contextCleanEpoch = epochBefore;
        }
        return { revision: contextSeq, records: [...nextRecords] };
      }
      const full = await rpc('runner.log.context', { ref: targetRef });
      const recs = Array.isArray(full?.records) ? [...full.records] : [];
      const rev = full?.revision ?? 0;
      if (rev === contextSeq) {
        const latest = contextCache.get(key);
        if (!latest || latest.baseSeq < baseSeq || (latest.baseSeq === baseSeq && rev >= latest.revision)) {
          setCachedContext(key, { baseSeq, revision: rev, records: recs });
        }
        if (isOwnRef && state.contextEpoch === epochBefore && contextCache.has(key)) {
          state.contextCleanEpoch = epochBefore;
        }
      }
      return { revision: rev, records: [...recs] };
    },
    async contextBefore(ref, seq) {
      assertActiveRead();
      return rpc('runner.log.contextBefore', { ref, seq });
    },
    async archives(ref) {
      assertActiveRead();
      return rpc('runner.log.archives', { ref });
    },
    async archiveRecords(ref, archive) {
      assertActiveRead();
      return rpc('runner.log.archiveRecords', { ref, archive });
    },
    async unconsumedInputs(ref) {
      assertActiveRead();
      return rpc('runner.log.unconsumedInputs', { ref });
    },
    async pendingSandboxRequests(ref) {
      assertActiveRead();
      return rpc('runner.log.pendingSandboxRequests', { ref });
    },
    async toolWait(ref, toolUseId) {
      if (state.cancelled) {
        throw ownershipLostError('cancelled toolWait');
      }
      return rpc('runner.log.toolWait', { ref, toolUseId });
    },
    async toolUse(sid, toolUseId) {
      assertActiveRead();
      return rpc('runner.log.toolUse', { sessionId: sid, toolUseId });
    },
    async getToolResult(sid, toolUseId) {
      assertActiveRead();
      return rpc('runner.log.getToolResult', { sessionId: sid, toolUseId });
    },
    events: {
      async head(ref) {
        assertActiveRead();
        return rpc('runner.log.events.head', { ref });
      },
      async read(ref, opts) {
        return log.read(ref, opts);
      },
      async readSeqs(ref, seqs) {
        assertActiveRead();
        return rpc('runner.log.events.readSeqs', { ref, seqs });
      },
      async byDedupe(sid, key) {
        assertActiveRead();
        return rpc('runner.log.events.byDedupe', { sessionId: sid, key });
      },
      async threadIds(sid) {
        assertActiveRead();
        return rpc('runner.log.events.threadIds', { sessionId: sid });
      },
      async now() {
        assertActiveRead();
        return rpc('runner.log.events.now', {});
      },
    },
  };

  const markContextDirty = () => {
    state.contextEpoch += 1;
  };
  const writerCall = async (method, payload) => {
    markContextDirty();
    try {
      return await rpc(method, payload);
    } finally {
      markContextDirty();
    }
  };
  const makeWriter = (targetRef) => {
    const boundRef = {
      sessionId: targetRef?.sessionId ?? sessionId,
      threadId: targetRef?.threadId ?? threadId,
    };
    return {
      ref: boundRef,
      async append(events, opts) {
        if (state.cancelled) throw ownershipLostError('cancelled append');
        return writerCall('runner.writer.append', { ref: boundRef, events, opts });
      },
      async appendContext(expectedRevision, events) {
        if (state.cancelled) throw ownershipLostError('cancelled appendContext');
        return writerCall('runner.writer.appendContext', { ref: boundRef, expectedRevision, events });
      },
      async requestTool(event) {
        if (state.cancelled) throw ownershipLostError('cancelled requestTool');
        return writerCall('runner.writer.requestTool', { ref: boundRef, event });
      },
      async putToolResult(toolUseId, result) {
        if (state.cancelled) throw ownershipLostError('cancelled putToolResult');
        return writerCall('runner.writer.putToolResult', { ref: boundRef, toolUseId, result });
      },
    };
  };
  const writer = makeWriter({ sessionId, threadId });

  const driveAgentCache = new Map();
  const agents = {
    async getSessionAgent(sid) {
      assertActiveRead();
      const targetSid = sid ?? sessionId;
      const cached = driveAgentCache.get(targetSid);
      if (cached) {
        return cached;
      }
      const fetched = await rpc('runner.agents.getSessionAgent', { sessionId: targetSid });
      if (fetched) {
        driveAgentCache.set(targetSid, fetched);
      }
      return fetched;
    },
    async getAgent(ref) {
      assertActiveRead();
      return rpc('runner.agents.getAgent', { ref });
    },
  };

  const skills = {
    async getSkills(refs) {
      assertActiveRead();
      return rpc('runner.skills.getSkills', { refs });
    },
  };

  const previews = {
    async append(sessionIdArg, previewBatch) {
      if (state.cancelled) return;
      return rpc('runner.previews.append', { sessionId: sessionIdArg, previews: previewBatch });
    },
  };

  const resolveMCPHeaders = async (srvUrl) => {
    assertActiveRead();
    return rpc('runner.credentials.resolveMCP', { url: srvUrl });
  };

  const getSessionNetworking = async () => {
    assertActiveRead();
    return rpc('runner.session.getNetworking', {});
  };

  const readFileText = async (fileId) => {
    assertActiveRead();
    return rpc('runner.files.readText', { fileId });
  };
  return { log, writer, agents, skills, previews, resolveMCPHeaders, getSessionNetworking, readFileText };
}

async function handleDrive(params) {
  const {
    scope_id: scopeId,
    session_id: sessionId,
    thread_id: threadId = 'main',
    hold_ms: holdMs = 30_000,
    result_timeout_ms: resultTimeoutMs = 120_000,
    traceparent,
    llm,
  } = params;

  const state = {
    scopeId,
    sessionId,
    threadId,
    doorbell: createLocalDoorbell(),
    writeAbort: new AbortController(),
    llmAbort: new AbortController(),
    cancelled: false,
    cancelledAt: 0,
    interruptDelivered: false,
    contextEpoch: 1,
    contextCleanEpoch: 0,
  };
  drives.set(scopeId, state);

  const { log, writer, agents, skills, previews, resolveMCPHeaders, getSessionNetworking, readFileText } = createRunnerPortsProxy(state);

  try {
    const envNet = await getSessionNetworking().catch((err) => {
      if (state.cancelled || err?.name === 'OwnershipLostError') throw err;
      return { type: 'limited', allow_mcp_servers: false };
    });
    const mcpAllowed = envNet?.allow_mcp_servers !== false && (envNet?.type !== 'limited' || envNet?.allow_mcp_servers === true);
    let webToolsHost;
    if (envNet?.type === 'limited') {
      const allowedDomains = Array.isArray(envNet.allowed_hosts)
        ? envNet.allowed_hosts.filter((h) => typeof h === 'string' && h.trim() !== '')
        : [];
      webToolsHost = allowedDomains.length > 0
        ? { enabled: true, allowedDomains, fetch: safeWebFetch }
        : { enabled: false };
    } else {
      webToolsHost = { enabled: true, fetch: safeWebFetch };
    }

    let effectiveAgents = agents;
    let resolvedSubagents;
    if (threadId === 'main') {
      const sessionAgent = await agents.getSessionAgent(sessionId);
      if (sessionAgent) {
        resolvedSubagents = await resolveSubagents(agents, sessionAgent);
      }
    } else {
      effectiveAgents = {
        ...agents,
        async getSessionAgent(sid) {
          const targetSid = sid ?? sessionId;
          const childAgent = await threadAgent(agents, log, { sessionId: targetSid, threadId });
          if (!childAgent) {
            throw new Error(`Missing child thread agent metadata for ${targetSid}/${threadId}`);
          }
          return childAgent;
        },
      };
    }

    // Go Runner owns maxAttempts & retries_exhausted settlement across leases.
    const res = await driveSession({
      ports: { log, agents: effectiveAgents, previews },
      host: {
        skills: { registry: skills },
        ...(mcpAllowed ? {
          mcp: {
            pool: createMcpPool([], { fetchImpl: safeMcpFetch }),
            credentials: async (server) => {
              const srvUrl = server?.transport?.url || server?.url || '';
              if (!srvUrl) return undefined;
              const res = await resolveMCPHeaders(srvUrl);
              const hdrs = res?.headers;
              const merged = { ...(hdrs && typeof hdrs === 'object' ? hdrs : {}) };
              if (traceparent && !merged.traceparent && !merged.Traceparent) {
                merged.traceparent = traceparent;
              }
              if (Object.keys(merged).length === 0) {
                return undefined;
              }
              return { headers: merged };
            },
          },
        } : {}),
        webTools: webToolsHost,
      },
      writer,
      signal: state.writeAbort.signal,
      holdMs,
      resultTimeoutMs,
      run: {
        ...(llm?.thinking_level ? { thinkingLevel: llm.thinking_level } : {}),
        ...(resolvedSubagents ? { subagents: resolvedSubagents } : {}),
        outcomes: { files: { readFileText } },
      },
      llm: () => ({
        ...endpointLlm({
          baseUrl: llm.base_url,
          apiKey: llm.api_key,
          model: llm.model,
          api: llm.api || 'anthropic-messages',
          contextWindow: llm.context_window,
          maxTokens: llm.max_tokens,
          reasoning: llm.reasoning,
        }),
        ...(llm?.thinking_level ? { thinkingLevel: llm.thinking_level } : {}),
        ...(llm?.headers ? { headers: llm.headers } : {}),
        fetch: (url, init) => {
          const sig = init?.signal
            ? AbortSignal.any([init.signal, state.llmAbort.signal])
            : state.llmAbort.signal;
          const headers = new Headers(init?.headers);
          if (llm?.headers && typeof llm.headers === 'object') {
            for (const [k, v] of Object.entries(llm.headers)) {
              if (!headers.has(k)) headers.set(k, String(v));
            }
          }
          if (traceparent && !headers.has('traceparent')) {
            headers.set('traceparent', traceparent);
          }
          return globalThis.fetch(url, { ...init, headers, signal: sig });
        },
      }),
    });
    const lastRes = Array.isArray(res?.results) ? res.results.at(-1) : undefined;
    const resErrName = res?.error?.name ?? lastRes?.outcome?.error?.name ?? lastRes?.error?.name;
    if (state.cancelled || res?.lost || resErrName === 'OwnershipLostError') {
      return {
        lost: true,
        closed: false,
        yielded: false,
        waitingSandbox: false,
        driver_cancel_ms: state.cancelledAt ? Date.now() - state.cancelledAt : 0,
      };
    }
    let errMsg = res?.error !== undefined ? String(res.error?.message ?? res.error) : undefined;
    let verifiedClosed = false;
    if (
      !errMsg &&
      !res?.closed &&
      !res?.yielded &&
      !res?.lost &&
      lastRes &&
      lastRes.status === 'returned' &&
      lastRes.closed &&
      !lastRes.outcome?.error &&
      !lastRes.error
    ) {
      verifiedClosed = await isThreadClosedInLog(log, writer.ref).catch(() => false);
    }
    if (!errMsg && !res?.closed && !res?.yielded && !res?.lost && !verifiedClosed) {
      const candidateErr = lastRes?.outcome?.error ?? lastRes?.error;
      errMsg = candidateErr
        ? String(candidateErr?.message ?? candidateErr)
        : `driveSession ended without closure (closed=${res?.closed} yielded=${res?.yielded} lost=${res?.lost})`;
    }
    return {
      ...res,
      ...(verifiedClosed ? { closed: true, retryAfterMs: undefined } : {}),
      ...(errMsg !== undefined ? { error: errMsg } : {}),
    };
  } catch (err) {
    if (state.cancelled || err?.name === 'OwnershipLostError') {
      return {
        lost: true,
        closed: false,
        yielded: false,
        waitingSandbox: false,
        driver_cancel_ms: state.cancelledAt ? Date.now() - state.cancelledAt : 0,
      };
    }
    throw err;
  } finally {
    state.doorbell.clear();
    drives.delete(scopeId);
  }
}

async function handleCancel(params) {
  const state = drives.get(params.scope_id);
  if (!state) {
    return { cancelled: false, reason: 'not_found' };
  }
  state.cancelled = true;
  state.cancelledAt = Date.now();
  const reason = new OwnershipLostError(
    { sessionId: state.sessionId, threadId: state.threadId },
    params.reason ?? 'cancel',
  );
  state.writeAbort.abort(reason);
  state.llmAbort.abort(reason);
  state.doorbell.ring({
    sessionId: state.sessionId,
    threadId: state.threadId,
    seq: 0,
    types: ['user.interrupt'],
    wakeAt: null,
    sandboxPending: 0,
  });
  return { cancelled: true };
}

async function handleRing(params) {
  const { scope_id: scopeId, ring } = params;
  if (scopeId) {
    const st = drives.get(scopeId);
    if (!st) {
      return { delivered: false };
    }
    st.contextEpoch += 1;
    st.doorbell.ring(ring);
    return { delivered: true };
  }
  if (!ring?.sessionId) {
    return { delivered: false };
  }
  let delivered = false;
  for (const st of drives.values()) {
    if (st.sessionId === ring.sessionId) {
      st.contextEpoch += 1;
      st.doorbell.ring(ring);
      delivered = true;
    }
  }
  return { delivered };
}

async function handleSubmitCustomToolResult(params) {
  const { scope_id: scopeId = 'answer', session_id: sessionId, thread_id: threadId = 'main', input } = params;
  const answerStore = {
    async toolUse(sid, toolUseId) {
      return callHost('answer.log.toolUse', { scope_id: scopeId, sessionId: sid, toolUseId }, scopeId);
    },
    async context(ref) {
      return callHost('answer.log.context', { scope_id: scopeId, ref }, scopeId);
    },
    async getToolResult(sid, toolUseId) {
      return callHost('answer.log.getToolResult', { scope_id: scopeId, sessionId: sid, toolUseId }, scopeId);
    },
    async recordClientToolResult(ref, write) {
      return callHost('answer.log.recordClientToolResult', { scope_id: scopeId, ref, write }, scopeId);
    },
  };
  return submitCustomToolResult(answerStore, { sessionId, threadId }, input);
}

async function dispatchRequest(msg) {
  const { id, method, params = {} } = msg;
  try {
    let result;
    switch (method) {
      case 'ping':
        // The handshake: the protocol this driver speaks and what it can do.
        result = {
          protocol: 1,
          capabilities: ['custom_tools.v1', 'mcp.v1', 'resume_by_call_id.v1', 'skills.v1', 'subagents.v1', 'submit_custom_tool_result.v1'],
          active_drives: drives.size,
        };
        break;
      case 'drive':
        result = await handleDrive(params);
        break;
      case 'cancel':
        result = await handleCancel(params);
        break;
      case 'ring':
        result = await handleRing(params);
        break;
      case 'submitCustomToolResult':
      case 'harness.submitCustomToolResult':
        result = await handleSubmitCustomToolResult(params);
        break;
      default:
        sendLine({ jsonrpc: '2.0', id, error: makeRpcError(-32601, `Method not found: ${method}`) });
        return;
    }
    sendLine({ jsonrpc: '2.0', id, result });
  } catch (err) {
    const name = err?.name || 'Error';
    let code = -32000;
    if (name === 'InvalidInputError') code = -32602;
    else if (name === 'ToolCallClosedError') code = -32009;
    const fields = {
      ...(err?.data?.fields && typeof err.data.fields === 'object' ? err.data.fields : {}),
      ...(err?.ref !== undefined ? { ref: err.ref } : {}),
      ...(err?.toolUseId !== undefined ? { toolUseId: err.toolUseId } : {}),
    };
    const data = Object.keys(fields).length > 0 ? { name, fields } : { name };
    sendLine({
      jsonrpc: '2.0',
      id,
      error: makeRpcError(code, err?.message || String(err), data),
    });
  }
}

const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
rl.on('line', (line) => {
  const trimmed = line.trim();
  if (!trimmed) return;
  let msg;
  try {
    msg = JSON.parse(trimmed);
  } catch (err) {
    console.error('bad json line:', err);
    return;
  }
  if (msg.method) {
    void dispatchRequest(msg);
  } else if (msg.id !== undefined && pendingOutgoing.has(msg.id)) {
    const p = pendingOutgoing.get(msg.id);
    pendingOutgoing.delete(msg.id);
    if (msg.error) {
      const e = new Error(msg.error.message || 'rpc error');
      if (msg.error.data?.name) e.name = msg.error.data.name;
      if (msg.error.data?.fields && typeof msg.error.data.fields === 'object') {
        Object.assign(e, msg.error.data.fields);
      }
      e.data = msg.error.data;
      e.code = msg.error.code;
      p.reject(e);
    } else {
      p.resolve(msg.result);
    }
  }
});

rl.on('close', () => {
  process.exit(0);
});
