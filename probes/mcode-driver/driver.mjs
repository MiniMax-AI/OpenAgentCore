import readline from 'node:readline';
import {
  OwnershipLostError,
  driveSession,
  endpointLlm,
  submitCustomToolResult,
} from '../../harnesses/minimax-code/runtime/index.mjs';

// Redirect stdout helpers so JSON-RPC 2.0 frames own stdout exclusively.
console.log = (...args) => console.error('[driver]', ...args);
console.info = (...args) => console.error('[driver]', ...args);
console.warn = (...args) => console.error('[driver]', ...args);

let nextId = 1;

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
        } catch {
          // ignore listener errors
        }
      }
    },
    clear() {
      listeners.clear();
    },
  };
}

const pendingOutgoing = new Map();
const drives = new Map(); // scope_id -> drive state

function sendLine(obj) {
  process.stdout.write(`${JSON.stringify(obj)}\n`);
}

function callHost(method, params) {
  const id = `drv_${nextId++}`;
  return new Promise((resolve, reject) => {
    pendingOutgoing.set(id, { resolve, reject });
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

function createRunnerPortsProxy(state) {
  const { scopeId, sessionId, threadId } = state;
  const assertActiveRead = () => {
    if (state.cancelled) {
      throw ownershipLostError('cancelled before read');
    }
  };
  const rpc = async (method, params = {}) => {
    try {
      return await callHost(method, { scope_id: scopeId, ...params });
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
    bind() {
      return writer;
    },
    async holds(ref, ownership) {
      assertActiveRead();
      return rpc('runner.log.holds', { ref, ownership });
    },
    async postEvent(ref, event) {
      if (state.cancelled) throw ownershipLostError('cancelled postEvent');
      return rpc('runner.log.postEvent', { ref, event });
    },
    async read(ref, opts) {
      if (state.cancelled) {
        // Step 2 of 4-step preemption: one-shot synthetic user.interrupt ONLY for watchInterrupts
        // (types includes "user.interrupt" and order !== "desc"). All other/subsequent reads reject.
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
      return rpc('runner.log.context', { ref });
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
    // Matches SessionLog.toolWait(ref: ThreadRef, toolUseId: string).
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

  const writer = {
    ref: { sessionId, threadId },
    async append(events, opts) {
      if (state.cancelled) throw ownershipLostError('cancelled append');
      return rpc('runner.writer.append', { ref: writer.ref, events, opts });
    },
    async appendContext(expectedRevision, events) {
      if (state.cancelled) throw ownershipLostError('cancelled appendContext');
      return rpc('runner.writer.appendContext', { ref: writer.ref, expectedRevision, events });
    },
    async requestTool(event) {
      if (state.cancelled) throw ownershipLostError('cancelled requestTool');
      return rpc('runner.writer.requestTool', { ref: writer.ref, event });
    },
    async putToolResult(toolUseId, result) {
      if (state.cancelled) throw ownershipLostError('cancelled putToolResult');
      return rpc('runner.writer.putToolResult', { ref: writer.ref, toolUseId, result });
    },
  };

  const agents = {
    async getSessionAgent(sid) {
      assertActiveRead();
      return rpc('runner.agents.getSessionAgent', { sessionId: sid });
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

  return { log, writer, agents, skills, previews };
}

async function handleDrive(params) {
  const {
    scope_id: scopeId,
    session_id: sessionId,
    thread_id: threadId = 'main',
    hold_ms: holdMs = 30_000,
    result_timeout_ms: resultTimeoutMs = 120_000,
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
  };
  drives.set(scopeId, state);

  const { log, writer, agents, skills, previews } = createRunnerPortsProxy(state);

  try {
    // Do NOT pass maxAttempts so Go Runner retains retry/settlement authority.
    const res = await driveSession({
      ports: { log, agents, skills, previews },
      writer,
      signal: state.writeAbort.signal,
      holdMs,
      resultTimeoutMs,
      llm: () => ({
        ...endpointLlm({
          baseUrl: llm.base_url,
          apiKey: llm.api_key ?? 'sk-test',
          model: llm.model,
          api: llm.api ?? 'anthropic-messages',
          contextWindow: llm.context_window,
          maxTokens: llm.max_tokens,
          reasoning: llm.reasoning,
        }),
        ...(llm.thinking_level ? { thinkingLevel: llm.thinking_level } : {}),
        ...(llm.headers ? { headers: llm.headers } : {}),
        fetch: (url, init) => {
          const sig = init?.signal
            ? AbortSignal.any([init.signal, state.llmAbort.signal])
            : state.llmAbort.signal;
          const headers = new Headers(init?.headers);
          if (llm.headers && typeof llm.headers === 'object') {
            for (const [k, v] of Object.entries(llm.headers)) {
              if (!headers.has(k)) headers.set(k, String(v));
            }
          }
          return globalThis.fetch(url, { ...init, headers, signal: sig });
        },
      }),
    });
    if (state.cancelled) {
      return {
        lost: true,
        closed: false,
        yielded: false,
        waitingSandbox: false,
        driver_cancel_ms: state.cancelledAt ? Date.now() - state.cancelledAt : 0,
      };
    }
    return {
      ...res,
      ...(res?.error !== undefined ? { error: String(res.error?.message ?? res.error) } : {}),
    };
  } catch (err) {
    if (state.cancelled || err?.name === 'OwnershipLostError' || err?.name === 'AbortError') {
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
    drives.delete(scopeId);
  }
}

async function handleCancel(params) {
  const state = drives.get(params.scope_id);
  if (!state) {
    return { cancelled: false, reason: 'not_found' };
  }
  // 4-step immediate cancel preemption:
  // 1. Abort writer signal & in-flight LLM fetch AbortSignal
  state.cancelled = true;
  state.cancelledAt = Date.now();
  const reason = new OwnershipLostError({ sessionId: state.sessionId, threadId: state.threadId }, params.reason ?? 'cancel');
  state.writeAbort.abort(reason);
  state.llmAbort.abort(reason);
  // 2. state.cancelled flips RunnerPorts reads/toolWait immediately in closure
  // 3. Wake bell.wait with valid Ring object including 'user.interrupt'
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
  if (scopeId && drives.has(scopeId)) {
    drives.get(scopeId).doorbell.ring(ring);
    return { delivered: true };
  }
  for (const state of drives.values()) {
    if (!ring?.sessionId || state.sessionId === ring.sessionId) {
      state.doorbell.ring(ring);
    }
  }
  return { delivered: true };
}

async function handleSubmitCustomToolResult(params) {
  const { scope_id: scopeId = 'answer', session_id: sessionId, thread_id: threadId = 'main', input } = params;
  const answerStore = {
    async toolUse(sid, toolUseId) {
      return callHost('answer.log.toolUse', { scope_id: scopeId, sessionId: sid, toolUseId });
    },
    async context(ref) {
      return callHost('answer.log.context', { scope_id: scopeId, ref });
    },
    async getToolResult(sid, toolUseId) {
      return callHost('answer.log.getToolResult', { scope_id: scopeId, sessionId: sid, toolUseId });
    },
    async recordClientToolResult(ref, write) {
      return callHost('answer.log.recordClientToolResult', { scope_id: scopeId, ref, write });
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
        result = { ok: true, active_drives: drives.size };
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
    sendLine({
      jsonrpc: '2.0',
      id,
      error: makeRpcError(code, err?.message || String(err), { name }),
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
    // Dispatch concurrently so drive never blocks ping/cancel/ring.
    void dispatchRequest(msg);
  } else if (msg.id !== undefined && pendingOutgoing.has(msg.id)) {
    const p = pendingOutgoing.get(msg.id);
    pendingOutgoing.delete(msg.id);
    if (msg.error) {
      const e = new Error(msg.error.message || 'rpc error');
      if (msg.error.data?.name) e.name = msg.error.data.name;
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
