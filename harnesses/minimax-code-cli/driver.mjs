import readline from 'node:readline';
import { spawn } from 'node:child_process';
import { randomUUID } from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

// Never let incidental logs corrupt JSON-RPC on stdout.
console.log = (...a) => console.error(...a);
console.info = (...a) => console.error(...a);
console.warn = (...a) => console.error(...a);

function parseCliMcodeBin(argv) {
  const prefix = "--mcode-bin=";
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg.startsWith(prefix) && arg.length > prefix.length) {
      return arg.slice(prefix.length);
    }
    if (arg === "--mcode-bin" && i + 1 < argv.length) {
      return argv[i + 1];
    }
  }
  return "";
}

const cliMcodeBin = parseCliMcodeBin(process.argv.slice(2));

// findMcode gives the mcode command a turn runs, if it is there to run.
function findMcode() {
  const bin = process.env.OAC_MCODE_BIN || cliMcodeBin || 'mcode';
  const candidates = bin.includes('/') ? [bin] : (process.env.PATH || '').split(path.delimiter).filter(Boolean).map((dir) => path.join(dir, bin));
  return candidates.find((p) => {
    try {
      fs.accessSync(p, fs.constants.X_OK);
      return fs.statSync(p).isFile();
    } catch {
      return false;
    }
  });
}
const MAX_NATIVE_SESSIONS = 512;

let nextId = 1;
const pendingOutgoing = new Map();
const drives = new Map();
const nativeSessions = new Map(); // `${sessionId}\0${threadId}` -> mcode native sessionId
const activeTempDirs = new Set();

function rememberNativeSession(key, sid) {
  if (nativeSessions.has(key)) {
    nativeSessions.delete(key);
  } else if (nativeSessions.size >= MAX_NATIVE_SESSIONS) {
    const oldest = nativeSessions.keys().next().value;
    if (oldest !== undefined) nativeSessions.delete(oldest);
  }
  nativeSessions.set(key, sid);
}

function sendLine(obj) {
  process.stdout.write(`${JSON.stringify(obj)}\n`);
}

function makeRpcError(code, message, data) {
  return { code, message, ...(data !== undefined ? { data } : {}) };
}

function ownershipLostError(msg = 'lease lost or cancelled') {
  const err = new Error(msg);
  err.name = 'OwnershipLostError';
  return err;
}

function callHost(method, params, scopeId = '', signal = undefined) {
  const id = `cli_drv_${nextId++}`;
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

function terminateChild(child) {
  if (!child || child.exitCode !== null || child.signalCode !== null) {
    return;
  }
  try {
    child.kill('SIGTERM');
  } catch {
    return;
  }
  const killTimer = setTimeout(() => {
    if (child.exitCode === null && child.signalCode === null) {
      try {
        child.kill('SIGKILL');
      } catch {
        // already dead
      }
    }
  }, 800);
  if (typeof killTimer.unref === 'function') {
    killTimer.unref();
  }
}

function cleanupTempDir(dirPath) {
  if (!dirPath) return;
  activeTempDirs.delete(dirPath);
  try {
    fs.rmSync(dirPath, { recursive: true, force: true });
  } catch {
    // ignore cleanup errors
  }
}

function cleanupAllResources() {
  for (const st of drives.values()) {
    st.cancelled = true;
    terminateChild(st.child);
  }
  for (const dirPath of [...activeTempDirs]) {
    cleanupTempDir(dirPath);
  }
}

function extractUserBlocks(inEv) {
  // A system.message (such as the notice that the sandbox was rebuilt) carries `text`.
  let content = inEv?.body?.content ?? inEv?.body?.text;
  if (!Array.isArray(content) && typeof content === 'string') {
    content = [{ type: 'text', text: content }];
  }
  if (!Array.isArray(content)) {
    content = [{ type: 'text', text: '' }];
  }
  return content;
}

function blocksToPromptText(blocks) {
  const parts = [];
  for (const b of Array.isArray(blocks) ? blocks : []) {
    if (b?.type === 'text' && typeof b.text === 'string' && b.text.length > 0) {
      parts.push(b.text);
    }
  }
  return parts.join('\n');
}

// The CLI reaches a model through a provider in its config file. Each turn gets a file with
// one provider: the address, key and protocol of the session's model config. The request
// then goes where the administrator pointed it, whatever the CLI's own profile names.
const PROVIDER_ID = 'oac';

function providerConfig(llm) {
  let baseURL = String(llm.base_url).replace(/\/+$/, '');
  // The CLI appends /chat/completions to this protocol's address as it is given.
  if (llm.api === 'openai-completions' && !baseURL.endsWith('/v1')) baseURL += '/v1';
  return {
    custom_provider: {
      [PROVIDER_ID]: {
        ...(llm.api ? { api: llm.api } : {}),
        options: { baseURL, ...(llm.api_key ? { apiKey: String(llm.api_key) } : {}) },
        models: { [llm.model]: {} },
      },
    },
  };
}

// What the CLI says a turn used, in the four counts the server sums. The CLI reports one
// total for the turn, however many model requests it made, and its reasoningTokens are
// left out: reasoning tokens are output tokens.
function modelUsage(u) {
  return {
    input_tokens: u?.inputTokens ?? 0,
    output_tokens: u?.outputTokens ?? 0,
    cache_read_input_tokens: u?.cacheReadTokens ?? 0,
    cache_creation_input_tokens: u?.cacheWriteTokens ?? 0,
  };
}

function buildChildEnv() {
  const env = { ...process.env, CI: '1' };
  const nodeDir = path.dirname(process.execPath);
  const curPath = env.PATH || '';
  const pathParts = curPath ? curPath.split(path.delimiter) : [];
  if (!pathParts.includes(nodeDir)) {
    env.PATH = curPath ? `${nodeDir}${path.delimiter}${curPath}` : nodeDir;
  }
  return env;
}

async function resolvePriorNativeSessionId(rpc, ref, state) {
  const key = `${ref.sessionId}\0${ref.threadId}`;
  if (nativeSessions.has(key)) {
    return nativeSessions.get(key);
  }
  const recent = await rpc('runner.log.read', { ref, opts: { order: 'desc', types: ['agent.message'], limit: 10 } });
  if (state.cancelled) {
    throw ownershipLostError('cancelled during prior session lookup');
  }
  if (Array.isArray(recent)) {
    for (const ev of recent) {
      const sid = ev?.body?.cli_session_id;
      if (typeof sid === 'string' && sid.trim() !== '') {
        rememberNativeSession(key, sid);
        return sid;
      }
    }
  }
  return '';
}

async function handleDrive(params) {
  const {
    scope_id: scopeId,
    session_id: sessionId,
    thread_id: threadId = 'main',
    llm,
    cwd: paramCwd,
  } = params;

  const ref = { sessionId, threadId };
  const state = {
    scopeId,
    sessionId,
    threadId,
    writeAbort: new AbortController(),
    cancelled: false,
    cancelledAt: 0,
    child: null,
  };
  drives.set(scopeId, state);

  const rpc = async (method, payload = {}) => {
    try {
      return await callHost(method, { scope_id: scopeId, ...payload }, scopeId, state.writeAbort.signal);
    } catch (err) {
      if (err?.data?.name === 'OwnershipLostError') {
        throw ownershipLostError(err.message);
      }
      throw err;
    }
  };

  let turnTempDir = '';
  let outRl = null;
  try {
    const unconsumed = await rpc('runner.log.unconsumedInputs', { ref });
    if (!Array.isArray(unconsumed) || unconsumed.length === 0) {
      return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null };
    }

    let sawInterrupt = false;
    const consumeBatch = [];
    const userPromptChunks = [];
    for (const ev of unconsumed) {
      if (ev.type === 'user.interrupt') {
        sawInterrupt = true;
        consumeBatch.push({
          type: 'user.interrupt',
          affects: '',
          dedupeKey: `use:${threadId}:sevt_${ev.seq}`,
          body: {
            input_event_id: `sevt_${ev.seq}`,
            record: { message_id: `msg-int-${ev.seq}`, turn_id: `turn_int_${ev.seq}`, message: { role: 'user', content: [] } },
          },
        });
        continue;
      }
      const blocks = extractUserBlocks(ev);
      const txt = blocksToPromptText(blocks);
      if (txt) userPromptChunks.push(txt);
      consumeBatch.push({
        type: ev.type,
        affects: 'context',
        dedupeKey: `use:${threadId}:sevt_${ev.seq}`,
        body: {
          input_event_id: `sevt_${ev.seq}`,
          record: {
            message_id: `msg-user-${ev.seq}`,
            turn_id: `turn_in_${ev.seq}`,
            message: { role: 'user', content: blocks, timestamp: ev.createdAt || Date.now() },
          },
        },
      });
    }

    const promptText = userPromptChunks.join('\n').trim();
    const agent = await rpc('runner.agents.getSessionAgent', { sessionId });
    // Without an address the CLI would send the turn to whatever its own profile names.
    // Without the toolset it would still run with its own tools: the one mode that leaves
    // them out also drops the agent's instructions.
    let refusal = '';
    if (!sawInterrupt && !promptText) {
      refusal = 'minimax-code-cli requires at least one non-empty text prompt block';
    } else if (!sawInterrupt && !(llm?.base_url && llm?.model)) {
      refusal = 'minimax-code-cli needs a model config with an address and a model name, and this turn came with none';
    } else if (!sawInterrupt && !(Array.isArray(agent?.tools) && agent.tools.some((t) => t?.type === 'agent_toolset_20260401'))) {
      refusal = 'minimax-code-cli cannot run an agent without the toolset: the mcode command always has its own tools. Add {"type": "agent_toolset_20260401"} to the agent\'s tools, or give the agent another harness';
    }
    if (refusal) {
      await rpc('runner.writer.append', {
        ref,
        events: [
          ...consumeBatch,
          {
            type: 'session.error',
            affects: '',
            body: {
              error: {
                type: 'invalid_request_error',
                message: refusal,
                retry_status: { type: 'exhausted' },
              },
            },
          },
          { type: 'session.status_idle', affects: '', body: { stop_reason: { type: 'end_turn' } } },
        ],
        opts: {},
      });
      return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null };
    }

    if (consumeBatch.length > 0) {
      await rpc('runner.writer.append', { ref, events: consumeBatch, opts: {} });
    }
    if (sawInterrupt) {
      await rpc('runner.writer.append', {
        ref,
        events: [{ type: 'session.status_idle', affects: '', body: { stop_reason: { type: 'interrupted' } } }],
        opts: {},
      });
      return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null };
    }

    const nativeSessionIdBefore = await resolvePriorNativeSessionId(rpc, ref, state);
    const turnId = `turn_${randomUUID().slice(0, 12)}`;
    const spanId = `mr_${randomUUID().slice(0, 12)}`;
    const msgId = `msg_${randomUUID().slice(0, 12)}`;

    await rpc('runner.writer.append', {
      ref,
      events: [
        { type: 'session.status_running', affects: '', body: {} },
        { type: 'span.model_request_start', affects: '', body: { model_request_id: spanId, turn_id: turnId } },
      ],
      opts: {},
    });

    const cwd = paramCwd || process.env.OAC_MCODE_CWD || process.cwd();
    const mcodeBin = process.env.OAC_MCODE_BIN || cliMcodeBin || 'mcode';
    turnTempDir = fs.mkdtempSync(path.join(os.tmpdir(), 'oac-mcode-cli-'));
    activeTempDirs.add(turnTempDir);
    const configFile = path.join(turnTempDir, 'config.yaml');
    fs.writeFileSync(configFile, JSON.stringify(providerConfig(llm)), { mode: 0o600 });
    const args = [
      'exec', '--output-format=stream-json', '--input=-', '--input-format=json', `--cwd=${cwd}`,
      `--config=${configFile}`, `--model=custom_provider:${PROVIDER_ID}/${llm.model}`,
    ];
    if (nativeSessionIdBefore) {
      args.push(`--session=${nativeSessionIdBefore}`);
    }
    const sysPrompt = typeof agent?.system === 'string' ? agent.system : (typeof agent?.system_prompt === 'string' ? agent.system_prompt : '');
    if (sysPrompt.trim()) {
      const promptFile = path.join(turnTempDir, 'system-prompt.txt');
      fs.writeFileSync(promptFile, sysPrompt, { mode: 0o600 });
      args.push(`--system-prompt-file=${promptFile}`);
    }

    const child = spawn(mcodeBin, args, {
      cwd,
      env: buildChildEnv(),
      stdio: ['pipe', 'pipe', 'pipe'],
    });
    state.child = child;
    child.stdin.on('error', () => {
      // Ignore EPIPE when child exits before consuming stdin.
    });

    let nativeSessionId = nativeSessionIdBefore;
    let previewStarted = false;
    let thinkingStarted = false;
    let textStarted = false;
    let streamedThinking = '';
    let streamedText = '';
    let completedThinking = '';
    let completedText = '';
    let turnUsage;
    let turnFailed = null;
    let execCompleted = null;
    let stderrBuf = '';

    const appendPreview = async (batch) => {
      if (state.cancelled || batch.length === 0) return;
      await rpc('runner.previews.append', { sessionId, previews: batch }).catch(() => {});
    };

    const handleFrame = async (frame) => {
      if (!frame || typeof frame !== 'object') return;
      const frameSid = frame.sessionId || frame.session_id;
      if (typeof frameSid === 'string' && frameSid.trim()) {
        nativeSessionId = frameSid.trim();
        rememberNativeSession(`${sessionId}\0${threadId}`, nativeSessionId);
      }
      if (frame.type === 'item.started' || frame.type === 'item.updated' || frame.type === 'item.completed') {
        const item = frame.item;
        if (!item || typeof item !== 'object') return;
        if (item.type === 'reasoning') {
          if (typeof item.contentDelta === 'string' && item.contentDelta.length > 0) {
            streamedThinking += item.contentDelta;
            const batch = [];
            if (!previewStarted) {
              previewStarted = true;
              batch.push({ type: 'start', msg_id: msgId });
            }
            if (!thinkingStarted) {
              thinkingStarted = true;
              batch.push({ type: 'thinking_start', msg_id: msgId, index: 0 });
            }
            batch.push({ type: 'thinking_delta', msg_id: msgId, index: 0, delta: item.contentDelta });
            await appendPreview(batch);
          }
          if (frame.type === 'item.completed' && typeof item.content === 'string' && item.content.length > 0) {
            completedThinking = item.content;
          }
          return;
        }
        if (item.type === 'agent_message') {
          if (typeof item.contentDelta === 'string' && item.contentDelta.length > 0) {
            streamedText += item.contentDelta;
            const batch = [];
            if (!previewStarted) {
              previewStarted = true;
              batch.push({ type: 'start', msg_id: msgId });
            }
            if (!textStarted) {
              textStarted = true;
              // PreviewToCMA requires index: 0 on text_start to emit agent.message event_start.
              batch.push({ type: 'text_start', msg_id: msgId, index: 0 });
            }
            batch.push({ type: 'text_delta', msg_id: msgId, index: 0, delta: item.contentDelta });
            await appendPreview(batch);
          }
          if (frame.type === 'item.completed' && typeof item.content === 'string' && item.content.length > 0) {
            completedText = item.content;
          }
          return;
        }
        return;
      }
      if (frame.type === 'turn.completed') {
        turnUsage = frame.usage;
        return;
      }
      if (frame.type === 'turn.failed') {
        turnFailed = frame;
        return;
      }
      if (frame.type === 'exec.completed') {
        execCompleted = frame.result || frame;
      }
    };

    let stdoutQueue = Promise.resolve();
    outRl = readline.createInterface({ input: child.stdout, crlfDelay: Infinity });
    outRl.on('line', (line) => {
      const trimmed = line.trim();
      if (!trimmed.startsWith('{')) return;
      stdoutQueue = stdoutQueue.then(async () => {
        try {
          const parsed = JSON.parse(trimmed);
          await handleFrame(parsed);
        } catch {
          // ignore malformed partial or diagnostic lines
        }
      });
    });
    child.stderr.on('data', (chunk) => {
      if (stderrBuf.length < 4096) {
        stderrBuf += chunk.toString('utf8');
      }
    });

    const exitResult = await new Promise((resolve, reject) => {
      child.on('error', reject);
      child.on('close', (code, sig) => resolve({ code, sig }));
      const promptPayload = { prompt: promptText };
      child.stdin.write(`${JSON.stringify(promptPayload)}\n`);
      child.stdin.end();
    });
    await stdoutQueue;

    if (state.cancelled) {
      return {
        lost: true,
        closed: false,
        yielded: false,
        waitingSandbox: false,
        driver_cancel_ms: state.cancelledAt ? Date.now() - state.cancelledAt : 0,
      };
    }

    if (previewStarted) {
      await appendPreview([{ type: 'done', msg_id: msgId }]);
    }

    const execFailed = execCompleted?.status && execCompleted.status !== 'succeeded';
    if (exitResult.code !== 0 || turnFailed || execFailed) {
      const errMessage =
        turnFailed?.error?.message ||
        (typeof turnFailed?.error === 'string' ? turnFailed.error : '') ||
        execCompleted?.error?.message ||
        (typeof execCompleted?.error === 'string' ? execCompleted.error : '') ||
        stderrBuf.trim() ||
        `mcode exited with code ${exitResult.code ?? exitResult.sig}`;
      await rpc('runner.writer.append', {
        ref,
        events: [
          {
            type: 'span.model_request_end',
            affects: '',
            body: {
              model_request_id: spanId,
              model: llm.model,
              model_usage: modelUsage(turnUsage ?? execCompleted?.usage),
              stop_reason: 'error',
            },
          },
          {
            type: 'session.error',
            affects: '',
            body: {
              error: {
                type: 'server_error',
                message: errMessage,
                retry_status: { type: 'exhausted' },
              },
            },
          },
          {
            type: 'session.status_idle',
            affects: '',
            body: { stop_reason: { type: 'retries_exhausted' } },
          },
        ],
        opts: {},
      });
      return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null };
    }

    const finalThinking = completedThinking || streamedThinking;
    const finalText = completedText || streamedText || (typeof execCompleted?.finalText === 'string' ? execCompleted.finalText : '');
    const finalBlocks = [];
    if (finalThinking) finalBlocks.push({ type: 'thinking', thinking: finalThinking });
    if (finalText) finalBlocks.push({ type: 'text', text: finalText });

    const endEvents = [
      {
        type: 'span.model_request_end',
        affects: '',
        body: {
          model_request_id: spanId,
          model: llm.model,
          model_usage: modelUsage(turnUsage ?? execCompleted?.usage),
          stop_reason: 'end_turn',
        },
      },
    ];
    if (finalBlocks.length > 0) {
      endEvents.push({
        type: 'agent.message',
        affects: 'context',
        body: {
          msg_id: msgId,
          ...(nativeSessionId ? { cli_session_id: nativeSessionId } : {}),
          record: {
            message_id: msgId,
            turn_id: turnId,
            message: {
              role: 'assistant',
              content: finalBlocks,
            },
          },
        },
      });
    }
    endEvents.push({
      type: 'session.status_idle',
      affects: '',
      body: { stop_reason: { type: 'end_turn' } },
    });
    await rpc('runner.writer.append', { ref, events: endEvents, opts: {} });
    return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null };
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
    if (outRl) {
      try {
        outRl.close();
      } catch {
        // ignore close errors
      }
    }
    if (state.child) {
      terminateChild(state.child);
    }
    cleanupTempDir(turnTempDir);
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
  terminateChild(state.child);
  state.writeAbort.abort(ownershipLostError(params.reason ?? 'cancel'));
  return { cancelled: true };
}

async function dispatchRequest(msg) {
  const { id, method, params = {} } = msg;
  try {
    let result;
    switch (method) {
      case 'ping':
        // The handshake: the protocol this driver speaks; it has none of the optional
        // capabilities. Without mcode it can run nothing, so it says so instead.
        if (!findMcode()) {
          throw new Error('the mcode command is not found: set OAC_MCODE_BIN, pass --mcode-bin, or put mcode on PATH');
        }
        result = { protocol: 1, capabilities: [], active_drives: drives.size };
        break;
      case 'drive':
        result = await handleDrive(params);
        break;
      case 'cancel':
        result = await handleCancel(params);
        break;
      case 'ring':
        result = { delivered: true };
        break;
      case 'shutdown':
        cleanupAllResources();
        sendLine({ jsonrpc: '2.0', id, result: { ok: true } });
        process.exit(0);
        return;
      default:
        sendLine({ jsonrpc: '2.0', id, error: makeRpcError(-32601, `Method not found: ${method}`) });
        return;
    }
    sendLine({ jsonrpc: '2.0', id, result });
  } catch (err) {
    sendLine({
      jsonrpc: '2.0',
      id,
      error: makeRpcError(-32000, err?.message || String(err), { name: err?.name || 'Error' }),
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
  } catch {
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
      e.data = msg.error.data;
      e.code = msg.error.code;
      p.reject(e);
    } else {
      p.resolve(msg.result);
    }
  }
});

rl.on('close', () => {
  cleanupAllResources();
  process.exit(0);
});
