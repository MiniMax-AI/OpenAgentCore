import { execFile, spawn } from 'node:child_process';
import { appendFileSync, mkdirSync, readdirSync, readFileSync, renameSync, statSync, writeFileSync } from 'node:fs';
import { dirname, isAbsolute, join, relative, resolve } from 'node:path';
import { promisify } from 'node:util';

const execFileAsync = promisify(execFile);

export const DEFAULT_EVENTS_DIR = '/mnt/session/events';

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

export function createToolExecutor({ workspaceRoot = '/workspace', home = '/root' } = {}) {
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

export async function runSandboxWorker(options) {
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
