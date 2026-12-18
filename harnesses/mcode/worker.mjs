// The mcode sandbox worker. It runs inside the session's sandbox and serves the sandbox_ops.v1
// channel: it long-polls sandbox.ops for the file and process operations the core's tools issue in
// the driver, runs each on the real sandbox filesystem, and posts the result with sandbox.opResult.
//
// It never calls sandbox.read and never takes whole tool calls, so it never marks a call delivered.
// It keeps a journal of the operations of open non-idempotent calls, keyed by (tool_use_id, seq), so
// that when a drive re-runs a call the same operations re-attach to the one execution the live
// worker already ran or is running: a command is never run twice, and the driver may stop at any
// instant. The journal dies with the worker (the sandbox generation), which is what recovery waits
// for.
//
// Like the builtin worker it takes the work token on stdin, resolves HOST_GATEWAY, scrubs secret
// placeholders from every outgoing payload, heartbeats, and fetches session files attached later.
import { createHash, randomUUID } from 'node:crypto';
import { spawn } from 'node:child_process';
import fs from 'node:fs';
import fsp from 'node:fs/promises';
import path from 'node:path';

// A single operation reads or writes at most this many bytes (compute/contracts.ts: 8 MiB).
export const OP_BYTE_CAP = 8 * 1024 * 1024;
const DEFAULT_EXEC_TIMEOUT_MS = 60_000;

// ---- Operation executor -----------------------------------------------------------------------

function sha256(buf) {
  return createHash('sha256').update(buf).digest('hex');
}
function md5(buf) {
  return createHash('md5').update(buf).digest('hex');
}

// Canonical JSON with sorted object keys, so the digest of (kind, args) is order-independent.
export function canonicalJSON(value) {
  if (Array.isArray(value)) return `[${value.map(canonicalJSON).join(',')}]`;
  if (value && typeof value === 'object') {
    return `{${Object.keys(value).sort().map((k) => `${JSON.stringify(k)}:${canonicalJSON(value[k])}`).join(',')}}`;
  }
  return JSON.stringify(value === undefined ? null : value);
}

export function opDigest(kind, args) {
  return sha256(`${kind}\0${canonicalJSON(args ?? {})}`);
}

function codedError(code, message) {
  const e = new Error(message);
  e.code = code;
  return e;
}

const SESSION_DIR = '/mnt/session/';

// rootfsPath is where a path of the sandbox's own root (a session file) lives. The fake provider,
// which has no container, keeps a sandbox's root in a directory of the host and names it in
// OAC_FAKE_ROOTFS, as the builtin worker reads it; a real sandbox leaves it unset.
function rootfsPath(p) {
  const root = process.env.OAC_FAKE_ROOTFS || '';
  return root ? path.join(root, p) : p;
}

// resolveTarget maps the sandbox paths the core uses (/workspace, /root, the session's files) to
// where they actually live. In a real sandbox these are identity (workspaceRoot === '/workspace');
// under the fake provider they point into this session's directories on the host.
function resolveTarget(workspaceRoot, home, rawPath) {
  const root = path.resolve(workspaceRoot || '/workspace');
  if (!rawPath || rawPath === '.') return root;
  const p = String(rawPath);
  if (p.startsWith(SESSION_DIR)) return rootfsPath(path.resolve(p));
  if (p === '/workspace') return root;
  if (p.startsWith('/workspace/')) return path.resolve(root, p.slice('/workspace/'.length));
  if (home) {
    const h = path.resolve(home);
    if (p === '/root') return h;
    if (p.startsWith('/root/')) return path.resolve(h, p.slice('/root/'.length));
  }
  if (path.isAbsolute(p)) return path.resolve(p);
  return path.resolve(root, p);
}

async function statOf(p, withSha) {
  let st;
  try {
    st = await fsp.lstat(p);
  } catch (e) {
    if (e.code === 'ENOENT') return null;
    throw e;
  }
  let target = st;
  if (st.isSymbolicLink()) {
    try {
      target = await fsp.stat(p);
    } catch {
      // a dangling symlink: report it as a symlink with the link's own size
    }
  }
  const type = st.isSymbolicLink() ? 'symlink' : st.isDirectory() ? 'dir' : 'file';
  const out = { path: p, type, size: target.size, mtimeMs: Math.floor(target.mtimeMs) };
  if (withSha && target.isFile && target.isFile()) {
    out.sha256 = sha256(await fsp.readFile(p));
  }
  return out;
}

async function walkDir(dir, recursive, maxEntries, exclude, out) {
  let ents;
  try {
    ents = await fsp.readdir(dir, { withFileTypes: true });
  } catch (e) {
    if (out.length === 0) throw e;
    return false;
  }
  for (const ent of ents) {
    if (exclude.includes(ent.name)) continue;
    if (out.length >= maxEntries) return true;
    const p = path.join(dir, ent.name);
    const st = await statOf(p, false);
    if (st) out.push(st);
    if (recursive && ent.isDirectory()) {
      if (await walkDir(p, true, maxEntries, exclude, out)) return true;
    }
  }
  return false;
}

async function readRange(p, range) {
  const buf = await fsp.readFile(p);
  const start = range?.offset ?? 0;
  const end = range?.length === undefined ? buf.length : start + range.length;
  const capEnd = Math.min(end, start + OP_BYTE_CAP);
  const slice = buf.subarray(start, capEnd);
  const eof = capEnd >= buf.length;
  return { slice, eof };
}

// runFsOp runs one file operation and returns its JSON-serialisable result (bytes as base64). The
// result reports the original sandbox path, while the operation runs on the resolved one.
async function runFsOp(op, { workspaceRoot, home }) {
  const a = op.args ?? {};
  const r = (p) => resolveTarget(workspaceRoot, home, p);
  switch (op.kind) {
    case 'stat': {
      const st = await statOf(r(a.path), a.opts?.sha256 === true);
      return st ? { ...st, path: a.path } : null;
    }
    case 'readFile': {
      const { slice } = await readRange(r(a.path), a.opts?.range);
      return { data: slice.toString('base64') };
    }
    case 'readFileChunk': {
      const { slice, eof } = await readRange(r(a.path), a.opts?.range);
      const stat = await statOf(r(a.path), false);
      return { content: slice.toString('base64'), eof, ...(stat ? { stat: { ...stat, path: a.path } } : {}) };
    }
    case 'writeFile': {
      const p = r(a.path);
      const buf = Buffer.from(a.data ?? '', 'base64');
      if (a.opts?.mkdirp) await fsp.mkdir(path.dirname(p), { recursive: true });
      if (a.opts?.ifMatchSha256) {
        const cur = await fsp.readFile(p).catch(() => null);
        if (!cur || sha256(cur) !== a.opts.ifMatchSha256) {
          throw codedError('ESHA_MISMATCH', `sha256 precondition failed for ${a.path}`);
        }
      }
      // Write through a temp file and rename, so a reader never sees a half-written file.
      const tmp = `${p}.mcode-tmp-${process.pid}-${randomUUID().slice(0, 8)}`;
      await fsp.writeFile(tmp, buf, a.opts?.mode ? { mode: a.opts.mode } : undefined);
      await fsp.rename(tmp, p);
      const st = await statOf(p, true);
      return { ...st, path: a.path };
    }
    case 'readdir': {
      const out = [];
      const truncated = await walkDir(r(a.path), a.opts?.recursive === true, a.opts?.maxEntries ?? 10_000, a.opts?.exclude ?? [], out);
      return { entries: out, truncated };
    }
    case 'mkdir':
      await fsp.mkdir(r(a.path), { recursive: a.opts?.recursive === true });
      return null;
    case 'rename': {
      const to = r(a.to);
      if (a.opts?.overwrite === false && fs.existsSync(to)) {
        throw codedError('EEXIST', `rename target exists: ${a.to}`);
      }
      await fsp.rename(r(a.from), to);
      return null;
    }
    case 'realpath':
      return fsp.realpath(r(a.path));
    case 'remove':
      await fsp.rm(r(a.path), { recursive: a.opts?.recursive === true, force: false });
      return null;
    case 'digest': {
      const out = [];
      for (const p of a.paths ?? []) {
        try {
          const b = await fsp.readFile(r(p));
          out.push({ path: p, size: b.length, sha256: sha256(b), md5: md5(b) });
        } catch (e) {
          out.push({ path: p, error: e.code || String(e) });
        }
      }
      return out;
    }
    default:
      throw codedError('ENOSYS', `unknown operation ${op.kind}`);
  }
}

function runExec(op, { workspaceRoot, home, baseEnv, signal }) {
  const a = op.args ?? {};
  const started = Date.now();
  const cwd = a.cwd ? resolveTarget(workspaceRoot, home, a.cwd) : path.resolve(workspaceRoot || '/workspace');
  const timeoutMs = Number(a.timeoutMs) > 0 ? Number(a.timeoutMs) : DEFAULT_EXEC_TIMEOUT_MS;
  return new Promise((resolve) => {
    let child;
    try {
      child = spawn('/bin/bash', ['-c', a.command], {
        cwd,
        // A command runs with the sandbox's home and workspace, as builtin's do, whatever the
        // worker process itself was started with: an environment's setup script wrote there.
        env: { ...baseEnv, HOME: home || '/root', WORKSPACE: path.resolve(workspaceRoot || '/workspace'), ...(a.env ?? {}) },
        detached: true,
        stdio: ['ignore', 'pipe', 'pipe'],
      });
    } catch (e) {
      resolve({ ok: false, error: { code: e.code || 'EIO', message: e.message } });
      return;
    }
    let outBytes = 0;
    let errBytes = 0;
    const outParts = [];
    const errParts = [];
    let truncated = false;
    let timedOut = false;
    const take = (isOut) => (chunk) => {
      const kept = isOut ? outBytes : errBytes;
      if (kept >= OP_BYTE_CAP) {
        truncated = true;
        return;
      }
      const room = OP_BYTE_CAP - kept;
      const parts = isOut ? outParts : errParts;
      let next = kept;
      if (chunk.length > room) {
        parts.push(chunk.subarray(0, room));
        next = OP_BYTE_CAP;
        truncated = true;
      } else {
        parts.push(chunk);
        next = kept + chunk.length;
      }
      if (isOut) outBytes = next;
      else errBytes = next;
    };
    child.stdout.on('data', take(true));
    child.stderr.on('data', take(false));
    const killGroup = (sig) => {
      try {
        process.kill(-child.pid, sig);
      } catch {
        // already gone
      }
    };
    const timer = setTimeout(() => {
      timedOut = true;
      killGroup('SIGKILL');
    }, timeoutMs);
    const onAbort = () => killGroup('SIGKILL');
    if (signal) {
      if (signal.aborted) onAbort();
      else signal.addEventListener('abort', onAbort, { once: true });
    }
    child.on('error', (e) => {
      clearTimeout(timer);
      signal?.removeEventListener('abort', onAbort);
      resolve({ ok: false, error: { code: e.code || 'EIO', message: e.message } });
    });
    child.on('close', (code, sig) => {
      clearTimeout(timer);
      signal?.removeEventListener('abort', onAbort);
      resolve({
        ok: true,
        result: {
          exitCode: sig ? null : code,
          stdout: Buffer.concat(outParts).toString('utf8'),
          stderr: Buffer.concat(errParts).toString('utf8'),
          timedOut,
          outputTruncated: truncated,
          durationMs: Date.now() - started,
        },
      });
    });
  });
}

// executeOp runs one operation and resolves to {ok:true, result} or {ok:false, error:{code,message}}.
// It throws only for a bug, never for an operation-level failure (those become a coded error result,
// because the core's tools branch on the error code). exec takes an AbortSignal so a cancel kills it.
export async function executeOp(op, ctx) {
  if (op.kind === 'exec') {
    return runExec(op, ctx);
  }
  try {
    const result = await runFsOp(op, ctx);
    return { ok: true, result };
  } catch (e) {
    return { ok: false, error: { code: e.code || 'EIO', message: e.message } };
  }
}

// ---- Journal and ops loop ---------------------------------------------------------------------

export function makeJournal() {
  const entries = new Map(); // "tool_use_id#seq" -> { digest, state, opIds:Set, outcome, ac }
  return {
    get: (key) => entries.get(key),
    set: (key, entry) => entries.set(key, entry),
    // The open journaled calls, for sandbox.ops to report which have since closed.
    calls() {
      const ids = new Set();
      for (const key of entries.keys()) ids.add(key.slice(0, key.lastIndexOf('#')));
      return [...ids];
    },
    drop(toolUseID) {
      for (const key of [...entries.keys()]) {
        if (key.slice(0, key.lastIndexOf('#')) !== toolUseID) continue;
        // The call closed (res:<id> was written, e.g. an interrupt settlement): abort any exec
        // still running for it, so a killed command cannot outlive its closed call.
        entries.get(key)?.ac?.abort(new Error('call closed'));
        entries.delete(key);
      }
    },
    size: () => entries.size,
  };
}

// runOpsWorker drives the channel until the generation is lost or the signal aborts. rpc.ops and
// rpc.opResult are the two worker RPC methods; executor is createOpExecutor's result; onNewCall is
// called once per freshly seen tool call (to stage session files). It returns the exit reason.
export async function runOpsWorker({ rpc, executor, journal = makeJournal(), signal, waitMs = 20_000, onNewCall, onError }) {
  const acByOpId = new Map(); // op_id -> AbortController that cancels its exec
  const seenCalls = new Set();
  const inflight = new Set();

  const post = async (opId, outcome) => {
    try {
      if (outcome.ok) {
        await rpc.opResult({ op_id: opId, result: outcome.result });
      } else {
        await rpc.opResult({ op_id: opId, error: outcome.error });
      }
    } catch (e) {
      onError?.(e);
    } finally {
      acByOpId.delete(opId);
    }
  };

  const handleOp = (op) => {
    if (!op.journal) {
      const ac = new AbortController();
      acByOpId.set(op.op_id, ac);
      const task = executor.execute(op, ac.signal).then((outcome) => post(op.op_id, outcome));
      inflight.add(task);
      task.finally(() => inflight.delete(task));
      return;
    }
    const key = `${op.tool_use_id}#${op.seq}`;
    const d = opDigest(op.kind, op.args);
    const existing = journal.get(key);
    if (!existing) {
      const ac = new AbortController();
      const entry = { digest: d, state: 'running', opIds: new Set([op.op_id]), outcome: null, ac };
      journal.set(key, entry);
      acByOpId.set(op.op_id, ac);
      const task = executor.execute(op, ac.signal).then(async (outcome) => {
        entry.state = 'done';
        entry.outcome = outcome;
        for (const id of entry.opIds) await post(id, outcome);
      });
      inflight.add(task);
      task.finally(() => inflight.delete(task));
    } else if (existing.digest !== d) {
      const task = post(op.op_id, { ok: false, error: { code: 'EDIVERGED', message: 'a re-run issued a different operation for the same (tool_use_id, seq)' } });
      inflight.add(task);
      task.finally(() => inflight.delete(task));
    } else if (existing.state === 'done') {
      const task = post(op.op_id, existing.outcome);
      inflight.add(task);
      task.finally(() => inflight.delete(task));
    } else {
      existing.opIds.add(op.op_id);
      acByOpId.set(op.op_id, existing.ac);
    }
  };

  let reason = 'stopped';
  while (!signal?.aborted) {
    let r;
    try {
      r = await rpc.ops({ wait_ms: waitMs, journal_calls: journal.calls() }, signal);
    } catch (e) {
      if (signal?.aborted) break;
      onError?.(e);
      await new Promise((res) => setTimeout(res, 250));
      continue;
    }
    if (!r || r.current === false) {
      reason = 'lost';
      break;
    }
    for (const id of r.closed_calls ?? []) journal.drop(id);
    for (const opId of r.cancel ?? []) acByOpId.get(opId)?.abort(new Error('cancelled'));
    const ops = Array.isArray(r.ops) ? r.ops : [];
    if (onNewCall) {
      for (const op of ops) {
        if (op.tool_use_id && !seenCalls.has(op.tool_use_id)) {
          seenCalls.add(op.tool_use_id);
          try {
            await onNewCall(op.tool_use_id);
          } catch (e) {
            onError?.(e);
          }
        }
      }
    }
    for (const op of ops) handleOp(op);
  }
  await Promise.allSettled([...inflight]);
  return reason;
}

// createOpExecutor wraps executeOp with the sandbox paths and base environment, and scrubs secret
// placeholders from every result it hands back.
export function createOpExecutor({ workspaceRoot, home, baseEnv, scrub }) {
  const id = (x) => x;
  const scrubOutcome = scrub
    ? (outcome) => (outcome.ok ? { ok: true, result: scrub(outcome.result) } : { ok: false, error: scrub(outcome.error) })
    : id;
  return {
    async execute(op, signal) {
      const outcome = await executeOp(op, { workspaceRoot, home, baseEnv, signal });
      return scrubOutcome(outcome);
    },
  };
}

// ---- Secret scrubbing (ported from the builtin worker) ----------------------------------------

export function scrubText(str, secretPlaceholders) {
  let out = String(str);
  for (const s of secretPlaceholders) {
    if (s.placeholder && out.includes(s.placeholder)) {
      out = out.replaceAll(s.placeholder, `[REDACTED_SECRET:${s.name}]`);
    }
  }
  return out;
}

export function scrubValue(val, secretPlaceholders) {
  if (!secretPlaceholders || secretPlaceholders.length === 0) return val;
  if (typeof val === 'string') return scrubText(val, secretPlaceholders);
  if (Array.isArray(val)) return val.map((v) => scrubValue(v, secretPlaceholders));
  if (val && typeof val === 'object') {
    const out = {};
    for (const [k, v] of Object.entries(val)) out[scrubText(k, secretPlaceholders)] = scrubValue(v, secretPlaceholders);
    return out;
  }
  return val;
}

// ---- Process wiring ---------------------------------------------------------------------------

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
  if (process.stdin.isTTY) throw new Error('worker token must be piped on stdin fd 0');
  const chunks = [];
  for await (const chunk of process.stdin) chunks.push(typeof chunk === 'string' ? Buffer.from(chunk, 'utf8') : chunk);
  process.stdin.destroy();
  const token = Buffer.concat(chunks).toString('utf8').trim();
  if (!token) throw new Error('empty worker token on stdin');
  return token;
}

function defaultGatewayIP() {
  try {
    const rows = fs.readFileSync('/proc/net/route', 'utf8').trim().split('\n').slice(1);
    for (const row of rows) {
      const cols = row.trim().split(/\s+/);
      if (cols[1] === '00000000' && cols[2]?.length === 8) {
        const hex = cols[2];
        return [6, 4, 2, 0].map((i) => parseInt(hex.slice(i, i + 2), 16)).join('.');
      }
    }
  } catch {
    // non-Linux host
  }
  return '127.0.0.1';
}

function resolveWorkerUrl(rawUrl) {
  if (!rawUrl || !rawUrl.includes('HOST_GATEWAY')) return rawUrl;
  return rawUrl.replaceAll('HOST_GATEWAY', defaultGatewayIP());
}

// A tiny JSON-RPC 2.0 client over HTTP, enough for the channel's three methods. opResult carries a
// stable request_id so a retry is deduped by the server.
function createRpcClient({ url, headers }) {
  const call = async (method, params, { requestID, signal, waitMs } = {}) => {
    const reqTimeout = Math.max(30_000, (Number(waitMs) || 0) + 10_000);
    const ac = new AbortController();
    const timer = setTimeout(() => ac.abort(new Error(`RPC timeout after ${reqTimeout}ms`)), reqTimeout);
    const onAbort = () => ac.abort(signal?.reason ?? new Error('aborted'));
    if (signal) {
      if (signal.aborted) {
        clearTimeout(timer);
        const e = new Error('aborted');
        e.name = 'AbortError';
        throw e;
      }
      signal.addEventListener('abort', onAbort, { once: true });
    }
    try {
      const body = { jsonrpc: '2.0', id: randomUUID(), method, params };
      if (requestID) body.request_id = requestID;
      const res = await fetch(url, { method: 'POST', headers: { 'content-type': 'application/json', ...headers }, body: JSON.stringify(body), signal: ac.signal });
      const text = await res.text();
      if (!res.ok) throw Object.assign(new Error(`RPC HTTP ${res.status}: ${text.slice(0, 200)}`), { retryable: res.status >= 500 });
      const frame = JSON.parse(text);
      if (frame.error) throw Object.assign(new Error(frame.error.message || 'rpc error'), { name: frame.error.data?.name || 'Error', code: frame.error.code });
      return frame.result;
    } finally {
      clearTimeout(timer);
      if (signal) signal.removeEventListener('abort', onAbort);
    }
  };
  return { call };
}

async function main() {
  const args = parseArgs(process.argv.slice(2));
  const url = resolveWorkerUrl(args.url);
  const sessionId = args['session-id'] ?? args.sessionId;
  const workspaceRoot = args.workspace ?? '/workspace';
  const home = args.home ?? '/root';
  const waitMs = args['wait-ms'] !== undefined ? Number(args['wait-ms']) : 20_000;
  const heartbeatMs = args['heartbeat-ms'] !== undefined ? Number(args['heartbeat-ms']) : 5_000;
  if (!url || !sessionId) {
    console.error('[mcode-worker] --url and --session-id are required');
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

  const token = await readStdinToken();
  const traceparent = (process.env.OAC_TRACEPARENT || '').trim();
  const rpcHeaders = { Authorization: `Bearer ${token}`, ...(traceparent ? { traceparent } : {}) };
  const client = createRpcClient({ url, headers: rpcHeaders });

  const stop = new AbortController();
  const onSig = () => stop.abort(new Error('signal'));
  process.on('SIGTERM', onSig);
  process.on('SIGINT', onSig);

  // Heartbeat so the work lease stays live; a lost lease ends the worker.
  const hb = setInterval(async () => {
    try {
      const r = await client.call('work.heartbeat', [], {});
      if (r && r.lease_extended === false) stop.abort(new Error('lease lost'));
    } catch {
      // a transient heartbeat error is retried next tick
    }
  }, Math.max(1_000, heartbeatMs));

  const scrub = (v) => scrubValue(v, secretPlaceholders);
  const baseEnv = { ...process.env };
  const executor = createOpExecutor({ workspaceRoot, home, baseEnv, scrub });

  const rpc = {
    ops: (req, signal) => client.call('sandbox.ops', [req], { signal, waitMs: req.wait_ms }),
    opResult: (payload) => client.call('sandbox.opResult', [scrub(payload)], { requestID: payload.op_id }),
  };

  const onError = (e) => console.error('[mcode-worker]', scrubText(e?.message ?? String(e), secretPlaceholders));
  const reason = await runOpsWorker({
    rpc,
    executor,
    signal: stop.signal,
    waitMs,
    onNewCall: sessionFileFetcher(client, workspaceRoot, onError),
    onError,
  });

  clearInterval(hb);
  process.removeListener('SIGTERM', onSig);
  process.removeListener('SIGINT', onSig);
  console.error(`[mcode-worker] exited: ${reason}`);
  process.exit(0);
}

// A sandbox is given the session's files when it is created. One attached after that (an image a
// user posted, a file from a chat) is fetched here before the next tool call runs: once, and only
// while nothing is at its path, so a file the agent has changed stays as it is. client is the
// worker's RPC client (resources.resolve lists the files, resources.read returns each in pieces).
export function sessionFileFetcher(client, workspaceRoot, onError) {
  const done = new Set();
  return async () => {
    let files;
    try {
      files = await client.call('resources.resolve', [], {});
    } catch (err) {
      onError?.(err);
      return;
    }
    for (const f of Array.isArray(files) ? files : []) {
      const target = f.mount_path && f.mount_path.startsWith('/') ? rootfsPath(f.mount_path) : path.join(workspaceRoot, f.mount_path || f.filename || f.file_id);
      if (done.has(target)) continue;
      try {
        if (!fs.existsSync(target)) {
          await fsp.mkdir(path.dirname(target), { recursive: true });
          const part = `${target}.part`;
          await fsp.writeFile(part, '');
          for (let offset = 0; offset < f.size_bytes;) {
            const piece = Buffer.from((await client.call('resources.read', [f.file_id, offset], {}))?.data ?? '', 'base64');
            if (piece.length === 0) throw new Error(`file ${f.file_id} ends at byte ${offset} of ${f.size_bytes}`);
            await fsp.appendFile(part, piece);
            offset += piece.length;
          }
          await fsp.rename(part, target);
        }
        done.add(target);
      } catch (err) {
        onError?.(err);
      }
    }
  };
}

if (import.meta.url === `file://${process.argv[1]}`) {
  main().catch((err) => {
    console.error('[mcode-worker] fatal:', err?.stack ?? err);
    process.exit(1);
  });
}
