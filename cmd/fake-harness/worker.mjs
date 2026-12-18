// The test harness's sandbox worker. The dispatcher runs it in a session's sandbox for a build
// that sends whole tool calls there: it reads the calls with sandbox.read, runs each one (bash,
// read, write, edit, glob, grep), posts the result with sandbox.submitResult, writes the
// session's events under /mnt/session/events, and fetches files attached to the session later.
// One file with no npm dependencies, so a test copies it as it is.
import { randomUUID, createHash } from 'node:crypto';
import { execFile, spawn } from 'node:child_process';
import { appendFileSync, mkdirSync, readdirSync, readFileSync, renameSync, statSync, writeFileSync } from 'node:fs';
import { dirname, isAbsolute, join, relative, resolve } from 'node:path';
import { promisify } from 'node:util';

class OwnershipLostError extends Error {
  constructor(ref = { sessionId: 'unknown', threadId: 'main' }, message = 'lease lost or cancelled') {
    super(message);
    this.name = 'OwnershipLostError';
    this.ref = ref;
  }
}

class InvalidInputError extends Error {
  constructor(message = 'invalid input') {
    super(message);
    this.name = 'InvalidInputError';
  }
}

class ToolCallClosedError extends Error {
  constructor(ref = { sessionId: 'unknown', threadId: 'main' }, toolUseId = '', message = 'tool call already closed') {
    super(message);
    this.name = 'ToolCallClosedError';
    this.ref = ref;
    this.toolUseId = toolUseId;
  }
}



function defineMethods(specMap) {
  return Object.freeze({ ...specMap });
}

const SESSION_LOG_METHODS = defineMethods({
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

const RUNNER_METHODS = defineMethods({
  ...SESSION_LOG_METHODS,
  'bell.rings': { wait: { arg: 1, maxMs: 25_000 } },
  'agents.getAgent': {},
  'agents.getSessionAgent': {},
  'skills.getSkills': {},
  'previews.append': {},
  'previews.read': {},
});

const SANDBOX_METHODS = defineMethods({
  'sandbox.read': { wait: { arg: 0, maxMs: 25_000 } },
  'sandbox.submitResult': { write: true },
  'work.heartbeat': {},
  'work.stop': { write: true },
  'resources.resolve': {},
  'resources.read': {},
});

function fetchSend({ url, token, headers: extraHeaders, timeoutMs = 30_000 } = {}) {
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

function createRpcClient({ table = {}, send, retryForMs = 5_000, onRetry } = {}) {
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

function clientOf(table, rpcClient, signalOf) {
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



const execFileAsync = promisify(execFile);

const DEFAULT_EVENTS_DIR = '/mnt/session/events';

function resolveTarget(workspaceRoot, rawPath) {
  const root = resolve(workspaceRoot || '/workspace');
  if (!rawPath || rawPath === '.') return root;
  const p = String(rawPath);
  if (isAbsolute(p)) {
    // Allow container paths or map /workspace/* to actual workspaceRoot when running locally.
    if (p === '/workspace') return root;
    if (p.startsWith('/workspace/')) return resolve(root, p.slice('/workspace/'.length));
    return resolve(p);
  }
  return resolve(root, p);
}

function globToRegex(pattern) {
  let pat = String(pattern || '*').trim();
  let re = '^';
  for (let i = 0; i < pat.length; i += 1) {
    const c = pat[i];
    if (c === '*') {
      if (pat[i + 1] === '*') {
        if (pat[i + 2] === '/') {
          re += '(?:.*/)?';
          i += 2;
        } else {
          re += '.*';
          i += 1;
        }
      } else {
        re += '[^/]*';
      }
    } else if (c === '?') {
      re += '[^/]';
    } else if ('\\^$.|+()[]{}'.includes(c)) {
      re += '\\' + c;
    } else {
      re += c;
    }
  }
  re += '$';
  return new RegExp(re);
}

function walkFiles(dir, out = []) {
  let entries;
  try {
    entries = readdirSync(dir, { withFileTypes: true });
  } catch {
    return out;
  }
  for (const ent of entries) {
    if (ent.name === '.git' || ent.name === 'node_modules') continue;
    const full = join(dir, ent.name);
    if (ent.isDirectory()) {
      walkFiles(full, out);
    } else if (ent.isFile()) {
      out.push(full);
    }
  }
  return out;
}

function createToolExecutor({ workspaceRoot = '/workspace', home = '/root' } = {}) {
  const root = resolve(workspaceRoot);

  return {
    async execute(execution, signal) {
      const name = String(execution?.name || '');
      const input = (execution?.input && typeof execution.input === 'object') ? execution.input : {};

      try {
        if (signal?.aborted) {
          return { content: [{ type: 'text', text: 'aborted' }], is_error: true };
        }

        switch (name) {
          case 'bash': {
            const command = String(input.command ?? '');
            if (!command) {
              return { content: [{ type: 'text', text: 'bash requires command' }], is_error: true };
            }
            const timeoutMs = Number(input.timeout) > 0 ? Math.min(Number(input.timeout), 600_000) : 120_000;
            const childEnv = { ...process.env, HOME: home, WORKSPACE: root };
            delete childEnv.OAC_WORK_TOKEN;

            return await new Promise((resolveDone) => {
              const child = spawn('/bin/sh', ['-c', command], {
                cwd: root,
                env: childEnv,
                detached: true,
                stdio: ['ignore', 'pipe', 'pipe'],
              });
              let out = '';
              let truncated = false;
              const MAX_BUF = 512 * 1024;
              const pushChunk = (buf) => {
                if (truncated) return;
                const s = buf.toString('utf8');
                if (out.length + s.length > MAX_BUF) {
                  out += s.slice(0, MAX_BUF - out.length);
                  truncated = true;
                } else {
                  out += s;
                }
              };
              child.stdout?.on('data', pushChunk);
              child.stderr?.on('data', pushChunk);

              const killGroup = () => {
                try {
                  process.kill(-child.pid, 'SIGKILL');
                } catch {
                  try { child.kill('SIGKILL'); } catch { /* ignore */ }
                }
              };
              const timer = setTimeout(() => {
                killGroup();
                resolveDone({ content: [{ type: 'text', text: `${out}\n[timed out after ${timeoutMs}ms]` }], is_error: true });
              }, timeoutMs);

              const onAbort = () => {
                killGroup();
              };
              signal?.addEventListener('abort', onAbort, { once: true });

              child.on('close', (code) => {
                clearTimeout(timer);
                signal?.removeEventListener('abort', onAbort);
                const text = out || (code === 0 ? '(no output)' : `exit status ${code}`);
                resolveDone({ content: [{ type: 'text', text }], is_error: code !== 0 });
              });
              child.on('error', (err) => {
                clearTimeout(timer);
                signal?.removeEventListener('abort', onAbort);
                resolveDone({ content: [{ type: 'text', text: err.message }], is_error: true });
              });
            });
          }

          case 'read': {
            const p = resolveTarget(root, input.path ?? input.file_path);
            const raw = readFileSync(p, 'utf8');
            const lines = raw.split('\n');
            const start = Math.max(1, Number(input.offset) || 1);
            const limit = Number(input.limit) > 0 ? Number(input.limit) : lines.length;
            const slice = lines.slice(start - 1, start - 1 + limit);
            return { content: [{ type: 'text', text: slice.join('\n') }], is_error: false };
          }

          case 'write': {
            const p = resolveTarget(root, input.path ?? input.file_path);
            const content = String(input.content ?? '');
            mkdirSync(dirname(p), { recursive: true });
            writeFileSync(p, content, 'utf8');
            return { content: [{ type: 'text', text: `wrote ${Buffer.byteLength(content)} bytes to ${p}` }], is_error: false };
          }

          case 'edit': {
            const p = resolveTarget(root, input.path ?? input.file_path);
            const oldStr = String(input.old_string ?? '');
            const newStr = String(input.new_string ?? '');
            const raw = readFileSync(p, 'utf8');
            if (!oldStr || !raw.includes(oldStr)) {
              return { content: [{ type: 'text', text: `old_string not found in ${p}` }], is_error: true };
            }
            const next = input.replace_all ? raw.replaceAll(oldStr, newStr) : raw.replace(oldStr, newStr);
            writeFileSync(p, next, 'utf8');
            return { content: [{ type: 'text', text: `edited ${p}` }], is_error: false };
          }

          case 'glob': {
            const base = resolveTarget(root, input.path || '.');
            const re = globToRegex(input.pattern || '*');
            const files = walkFiles(base).map((f) => relative(base, f).replaceAll('\\', '/'));
            const matched = files.filter((rel) => re.test(rel) || re.test(rel.split('/').at(-1) || ''));
            return { content: [{ type: 'text', text: matched.join('\n') || '(no matches)' }], is_error: false };
          }

          case 'grep': {
            const base = resolveTarget(root, input.path || '.');
            const pat = String(input.pattern ?? '');
            if (!pat) {
              return { content: [{ type: 'text', text: 'grep requires pattern' }], is_error: true };
            }
            const re = new RegExp(pat, input.case_insensitive ? 'i' : '');
            const globFilter = input.glob ? globToRegex(input.glob) : null;
            const st = statSync(base);
            const candidates = st.isFile() ? [base] : walkFiles(base);
            const hits = [];
            for (const f of candidates) {
              const rel = st.isFile() ? f : relative(base, f).replaceAll('\\', '/');
              if (globFilter && !globFilter.test(rel) && !globFilter.test(rel.split('/').at(-1) || '')) continue;
              let raw;
              try {
                raw = readFileSync(f, 'utf8');
              } catch {
                continue;
              }
              const lines = raw.split('\n');
              for (let idx = 0; idx < lines.length; idx += 1) {
                if (re.test(lines[idx])) {
                  hits.push(`${rel}:${idx + 1}:${lines[idx]}`);
                  if (hits.length >= 200) break;
                }
              }
              if (hits.length >= 200) break;
            }
            return { content: [{ type: 'text', text: hits.join('\n') || '(no matches)' }], is_error: false };
          }

          default:
            return { content: [{ type: 'text', text: `unknown sandbox tool: ${name}` }], is_error: true };
        }
      } catch (err) {
        return { content: [{ type: 'text', text: err?.message || String(err) }], is_error: true };
      }
    },
  };
}

// A sandbox is given the session's files when it is created. One attached after that is
// fetched here before the next tool call runs: once, and only while nothing is at its path,
// so a file the agent has changed stays as it is.
function sessionFileFetcher(ports, root, onError) {
  const done = new Set();
  return async () => {
    let files;
    try {
      files = await ports.resources.resolve();
    } catch (err) {
      onError?.(err);
      return;
    }
    for (const f of Array.isArray(files) ? files : []) {
      const target = join(root, String(f.mount_path));
      if (done.has(target)) continue;
      try {
        if (!statSync(target, { throwIfNoEntry: false })) {
          mkdirSync(dirname(target), { recursive: true });
          const part = `${target}.part`;
          writeFileSync(part, '');
          for (let offset = 0; offset < f.size_bytes;) {
            const piece = Buffer.from((await ports.resources.read(f.file_id, offset)).data, 'base64');
            if (piece.length === 0) throw new Error(`file ${f.file_id} ends at byte ${offset} of ${f.size_bytes}`);
            appendFileSync(part, piece);
            offset += piece.length;
          }
          renameSync(part, target);
        }
        done.add(target);
      } catch (err) {
        onError?.(err);
      }
    }
  };
}

async function runSandboxWorker(options) {
  const {
    ports,
    executor,
    filesRoot = '/',
    eventsDir = DEFAULT_EVENTS_DIR,
    waitMs = 20_000,
    busyWaitMs = 500,
    idleMs,
    heartbeatMs = 5_000,
    signal,
    onError,
  } = options;

  const fetchSessionFiles = sessionFileFetcher(ports, filesRoot, onError);
  let cursors = {};
  const inFlight = new Map();
  const completed = new Set();
  let lastActiveAt = Date.now();
  let exitReason = 'stopped';

  const workerStopAc = new AbortController();
  const stopWorkers = () => {
    if (!workerStopAc.signal.aborted) {
      workerStopAc.abort(signal?.reason ?? new Error('worker stopped'));
    }
  };
  const onWorkerAbort = () => stopWorkers();
  if (signal) {
    if (signal.aborted) stopWorkers();
    else signal.addEventListener('abort', onWorkerAbort, { once: true });
  }

  let hbIntervalMs = Number(heartbeatMs) > 0 ? Number(heartbeatMs) : 5_000;
  try {
    const firstHb = await ports.work.heartbeat();
    if (Number(firstHb?.ttl_seconds) > 0) {
      const ttlSuggested = Math.max(1_000, Math.floor((Number(firstHb.ttl_seconds) * 1000) / 3));
      hbIntervalMs = Number(heartbeatMs) > 0 ? Math.min(Number(heartbeatMs), ttlSuggested) : ttlSuggested;
    }
  } catch (err) {
    onError?.(err);
  }

  let running = true;
  const hbTimer = setInterval(async () => {
    if (!running || workerStopAc.signal.aborted) return;
    try {
      const hb = await ports.work.heartbeat();
      if (hb && hb.lease_extended === false) {
        exitReason = 'lost';
        running = false;
        stopWorkers();
      }
    } catch (err) {
      if (err?.name === 'OwnershipLostError') {
        exitReason = 'lost';
        running = false;
        stopWorkers();
      } else {
        onError?.(err);
      }
    }
  }, hbIntervalMs);

  const launchTool = (item) => {
    const id = item.tool_use_id;
    const ac = new AbortController();
    const task = (async () => {
      let res;
      try {
        res = await executor.execute({
          toolUseId: id,
          threadId: item.thread_id || 'main',
          name: item.name,
          input: item.input,
        }, ac.signal);
      } catch (err) {
        res = { content: [{ type: 'text', text: err?.message || String(err) }], is_error: true };
      }
      if (signal?.aborted || workerStopAc.signal.aborted) {
        inFlight.delete(id);
        return;
      }
      try {
        await ports.sandbox.submitResult(id, {
          content: Array.isArray(res?.content) ? res.content : [{ type: 'text', text: String(res ?? '') }],
          is_error: Boolean(res?.is_error),
        });
      } catch (subErr) {
        onError?.(subErr);
      }
      completed.add(id);
      inFlight.delete(id);
      lastActiveAt = Date.now();
    })();
    inFlight.set(id, { ac, task });
  };

  try {
    while (running && !signal?.aborted && !workerStopAc.signal.aborted) {
      const known = [...inFlight.keys(), ...completed];
      const pollWait = inFlight.size > 0
        ? Math.min(busyWaitMs, 500)
        : (idleMs > 0 ? Math.min(waitMs, Math.max(200, idleMs)) : waitMs);

      let batch;
      try {
        batch = await ports.sandbox.read({ cursors, waitMs: pollWait, known }, workerStopAc.signal);
      } catch (err) {
        if (signal?.aborted || workerStopAc.signal.aborted) {
          if (signal?.aborted) exitReason = 'stopped';
          break;
        }
        if (err?.name === 'OwnershipLostError') {
          exitReason = 'lost';
          break;
        }
        onError?.(err);
        await new Promise((r) => setTimeout(r, 250));
        continue;
      }

      if (!batch || batch.current === false) {
        exitReason = 'lost';
        break;
      }
      if (batch.cursors && typeof batch.cursors === 'object') {
        cursors = batch.cursors;
      }
      if (eventsDir && Array.isArray(batch.events) && batch.events.length > 0) {
        try {
          mkdirSync(eventsDir, { recursive: true });
          const byThread = new Map();
          for (const item of batch.events) {
            if (!item?.event) continue;
            const tid = String(item.thread_id || 'main').replace(/[^a-zA-Z0-9._-]/g, '_');
            if (!byThread.has(tid)) byThread.set(tid, []);
            byThread.get(tid).push(`${JSON.stringify(item.event)}\n`);
          }
          for (const [tid, lines] of byThread.entries()) {
            appendFileSync(join(eventsDir, `${tid}.jsonl`), lines.join(''), 'utf8');
            const curVal = (batch.cursors && batch.cursors[tid]) ? batch.cursors[tid] : (cursors[tid] || 'c0_0');
            writeFileSync(join(eventsDir, `${tid}.cursor`), String(curVal), 'utf8');
          }
        } catch (mirrorErr) {
          onError?.(mirrorErr);
        }
      }

      const openList = Array.isArray(batch.open) ? batch.open : [];
      const openIds = new Set(openList.map((o) => o.tool_use_id));
      // A finished call the server no longer lists is closed for good. Left in `known`, it
      // would make every later read differ from the server's open set and return at once.
      for (const id of completed) {
        if (!openIds.has(id)) completed.delete(id);
      }
      for (const [id, entry] of inFlight.entries()) {
        if (!openIds.has(id)) {
          entry.ac.abort(new Error('tool call closed externally'));
        }
      }
      if (openList.some((item) => !inFlight.has(item.tool_use_id) && !completed.has(item.tool_use_id))) {
        await fetchSessionFiles();
      }
      for (const item of openList) {
        lastActiveAt = Date.now();
        if (!inFlight.has(item.tool_use_id) && !completed.has(item.tool_use_id)) {
          launchTool(item);
        }
      }

      if (idleMs > 0 && inFlight.size === 0 && Date.now() - lastActiveAt >= idleMs) {
        await ports.work.stop().catch(() => {});
        exitReason = 'idle';
        break;
      }
    }
  } finally {
    running = false;
    clearInterval(hbTimer);
    signal?.removeEventListener('abort', onWorkerAbort);
    if (inFlight.size > 0) {
      for (const [, entry] of inFlight.entries()) {
        entry.ac.abort(new Error('worker stopping'));
      }
      await Promise.allSettled([...inFlight.values()].map((e) => e.task));
    }
  }
  return exitReason;
}



function parseArgs(argv) {
  const out = {};
  for (let i = 0; i < argv.length; i += 1) {
    const k = argv[i];
    if (!k.startsWith('--')) continue;
    const eq = k.indexOf('=');
    if (eq !== -1) {
      out[k.slice(2, eq)] = k.slice(eq + 1);
      continue;
    }
    const val = argv[i + 1];
    if (val !== undefined && !val.startsWith('--')) {
      out[k.slice(2)] = val;
      i += 1;
    } else {
      out[k.slice(2)] = 'true';
    }
  }
  return out;
}

async function readStdinToken() {
  if (process.stdin.isTTY) {
    throw new Error('worker token must be piped on stdin fd 0');
  }
  const chunks = [];
  for await (const chunk of process.stdin) {
    chunks.push(typeof chunk === 'string' ? Buffer.from(chunk, 'utf8') : chunk);
  }
  process.stdin.destroy();
  const token = Buffer.concat(chunks).toString('utf8').trim();
  if (!token) {
    throw new Error('empty worker token on stdin');
  }
  return token;
}

function defaultGatewayIP() {
  try {
    const rows = readFileSync('/proc/net/route', 'utf8').trim().split('\n').slice(1);
    for (const row of rows) {
      const cols = row.trim().split(/\s+/);
      if (cols[1] === '00000000' && cols[2]?.length === 8) {
        const hex = cols[2];
        return [6, 4, 2, 0].map((i) => parseInt(hex.slice(i, i + 2), 16)).join('.');
      }
    }
  } catch {
    // ignore on non-Linux hosts
  }
  return '127.0.0.1';
}

function resolveWorkerUrl(rawUrl) {
  if (!rawUrl || !rawUrl.includes('HOST_GATEWAY')) return rawUrl;
  return rawUrl.replaceAll('HOST_GATEWAY', defaultGatewayIP());
}

function scrubText(str, secretPlaceholders) {
  let out = String(str);
  for (const s of secretPlaceholders) {
    if (out.includes(s.placeholder)) {
      out = out.replaceAll(s.placeholder, `[REDACTED_SECRET:${s.name}]`);
    }
  }
  return out;
}

function scrubValue(val, secretPlaceholders) {
  if (typeof val === 'string') {
    return scrubText(val, secretPlaceholders);
  }
  if (Array.isArray(val)) {
    return val.map((item) => scrubValue(item, secretPlaceholders));
  }
  if (val && typeof val === 'object') {
    const out = {};
    for (const [k, v] of Object.entries(val)) {
      const cleanKey = scrubText(k, secretPlaceholders);
      out[cleanKey] = scrubValue(v, secretPlaceholders);
    }
    return out;
  }
  return val;
}

async function main() {
  const args = parseArgs(process.argv.slice(2));
  const url = resolveWorkerUrl(args.url);
  const sessionId = args['session-id'] ?? args.sessionId;
  const generationRaw = args.generation;
  const workspaceRoot = args.workspace ?? '/workspace';
  const home = args.home ?? '/root';
  const eventsDir = args['events-dir'] ?? DEFAULT_EVENTS_DIR;
  const idleMs = args['idle-ms'] !== undefined ? Number(args['idle-ms']) : undefined;
  const waitMs = args['wait-ms'] !== undefined ? Number(args['wait-ms']) : undefined;
  const busyWaitMs = args['busy-wait-ms'] !== undefined ? Number(args['busy-wait-ms']) : undefined;
  const heartbeatMs = args['heartbeat-ms'] !== undefined ? Number(args['heartbeat-ms']) : undefined;

  if (!url || !sessionId) {
    console.error('[worker] --url and --session-id are required');
    process.exit(2);
  }
  const generation = generationRaw !== undefined ? Number(generationRaw) : undefined;
  if (generationRaw !== undefined && (!Number.isFinite(generation) || generation < 1)) {
    console.error(`[worker] invalid --generation: ${generationRaw}`);
    process.exit(2);
  }

  const rawSecretNames = process.env.OAC_SECRET_ENV_NAMES || '';
  delete process.env.OAC_SECRET_ENV_NAMES;
  const secretPlaceholders = rawSecretNames
    .split(',')
    .map((s) => s.trim())
    .filter(Boolean)
    .map((name) => ({ name, placeholder: process.env[name] }))
    .filter((s) => typeof s.placeholder === 'string' && s.placeholder.length > 0)
    .sort((a, b) => b.placeholder.length - a.placeholder.length);

  let token = await readStdinToken();
  const traceparentEnv = (process.env.OAC_TRACEPARENT || '').trim();
  const rpcHeaders = {
    Authorization: `Bearer ${token}`,
    ...(traceparentEnv ? { traceparent: traceparentEnv } : {}),
  };
  const rawSend = fetchSend({
    url,
    headers: rpcHeaders,
  });
  // Clear top-level reference after closure capture.
  token = '';
  const send = async (request, signal) => {
    const cleanReq = secretPlaceholders.length > 0 ? scrubValue(request, secretPlaceholders) : request;
    const reply = await rawSend(cleanReq, signal);
    const nextTP = typeof reply?.result?.traceparent === 'string' ? reply.result.traceparent.trim() : '';
    if (nextTP) {
      rpcHeaders.traceparent = nextTP;
    }
    return reply;
  };

  const rpcClient = createRpcClient({
    table: SANDBOX_METHODS,
    send,
    onRetry(method, err) {
      console.error(`[worker] rpc retry ${method}:`, scrubText(err?.message ?? String(err), secretPlaceholders));
    },
  });
  const ports = clientOf(SANDBOX_METHODS, rpcClient, () => stopController.signal);
  const baseExecutor = createToolExecutor({ workspaceRoot, home });
  const MAX_INLINE_TOOL_OUTPUT_CHARS = 100000;
  const TOOL_OUTPUT_PREVIEW_CHARS = 4000;
  const safeToolOutputId = (toolUseId) => {
    const rawId = String(toolUseId || `tool_${Date.now()}`);
    const sanitized = rawId.replace(/[^a-zA-Z0-9_-]/g, '_');
    if (sanitized.length > 0 && sanitized.length <= 96 && sanitized === rawId) {
      return sanitized;
    }
    const digest = createHash('sha256').update(rawId).digest('hex').slice(0, 8);
    const prefix = (sanitized || 'tool').slice(0, 80);
    return `${prefix}_${digest}`;
  };
  const executor = {
    async execute(execution, signal) {
      const res = await baseExecutor.execute(execution, signal);
      if (!res || !Array.isArray(res.content)) {
        return res;
      }
      let totalChars = 0;
      const parts = [];
      const nonTextBlocks = [];
      for (const blk of res.content) {
        if (blk && blk.type === 'text' && typeof blk.text === 'string') {
          totalChars += blk.text.length;
          parts.push(blk.text);
        } else {
          nonTextBlocks.push(blk);
        }
      }
      let fullText = '';
      if (totalChars > MAX_INLINE_TOOL_OUTPUT_CHARS) {
        fullText = parts.join('\n');
      } else if (typeof res.details?.fullOutputPath === 'string' && res.details.fullOutputPath.length > 0) {
        try {
          const st = statSync(res.details.fullOutputPath);
          if (st.isFile() && st.size > MAX_INLINE_TOOL_OUTPUT_CHARS) {
            const diskText = readFileSync(res.details.fullOutputPath, 'utf8');
            if (diskText.length > MAX_INLINE_TOOL_OUTPUT_CHARS) {
              fullText = diskText;
            }
          }
        } catch {
          // Ignore unreadable spill path; keep original result.
        }
      }
      if (!fullText) {
        return res;
      }
      try {
        const safeId = safeToolOutputId(execution?.toolUseId);
        const outDir = join(workspaceRoot, '.ma', 'tool-outputs');
        mkdirSync(outDir, { recursive: true });
        const outPath = join(outDir, `${safeId}.txt`);
        writeFileSync(outPath, fullText, 'utf8');
        const head = fullText.slice(0, TOOL_OUTPUT_PREVIEW_CHARS);
        const tail = fullText.slice(-TOOL_OUTPUT_PREVIEW_CHARS);
        const summary = `${head}\n\n... [output truncated: ${fullText.length} chars total saved to ${outPath}; inspect slices with bash/read tools] ...\n\n${tail}`;
        return {
          ...res,
          content: [{ type: 'text', text: summary }, ...nonTextBlocks],
        };
      } catch (extErr) {
        console.error('[worker] failed to externalize tool output:', scrubText(extErr?.message ?? String(extErr), secretPlaceholders));
        return res;
      }
    },
  };

  const stopController = new AbortController();
  const onSig = (sig) => {
    stopController.abort(new Error(`received ${sig}`));
  };
  process.on('SIGTERM', onSig);
  process.on('SIGINT', onSig);

  const reason = await runSandboxWorker({
    ports: {
      sandbox: ports.sandbox,
      work: ports.work,
      resources: ports.resources,
    },
    sessionId,
    generation,
    executor,
    workspaceRoot,
    eventsDir,
    // The fake provider keeps a sandbox's root in a directory of the host and names it here.
    filesRoot: process.env.OAC_FAKE_ROOTFS || '/',
    ...(Number.isFinite(idleMs) ? { idleMs } : {}),
    ...(Number.isFinite(waitMs) ? { waitMs } : {}),
    ...(Number.isFinite(busyWaitMs) ? { busyWaitMs } : {}),
    ...(Number.isFinite(heartbeatMs) ? { heartbeatMs } : {}),
    signal: stopController.signal,
    onError(err) {
      console.error('[worker] error:', scrubText(err?.message ?? String(err), secretPlaceholders));
    },
  });

  process.removeListener('SIGTERM', onSig);
  process.removeListener('SIGINT', onSig);
  console.error(`[worker] exited: ${reason}`);
  process.exit(0);
}

main().catch((err) => {
  console.error('[worker] fatal:', err?.stack ?? err);
  process.exit(1);
});
