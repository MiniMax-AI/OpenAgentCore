// U5: the worker's op loop, journal and executor. No server: a scripted rpc and a temp workspace.
import test from 'node:test';
import assert from 'node:assert/strict';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import {
  runOpsWorker,
  executeOp,
  createOpExecutor,
  opDigest,
  canonicalJSON,
  scrubValue,
  OP_BYTE_CAP,
  sessionFileFetcher,
} from '../worker.mjs';

function tmpWorkspace() {
  return fs.mkdtempSync(path.join(os.tmpdir(), 'mcode-wt-'));
}

// drive runs the worker against a scripted sequence of sandbox.ops replies, then stops it and
// returns the posted results in order.
async function drive(responses, executor, opts = {}) {
  const posted = [];
  let i = 0;
  const stop = new AbortController();
  const rpc = {
    ops: async () => {
      if (i < responses.length) return responses[i++];
      queueMicrotask(() => stop.abort(new Error('done')));
      await new Promise((r) => setTimeout(r, 5));
      return { current: true, ops: [], cancel: [], closed_calls: [] };
    },
    opResult: async (p) => {
      posted.push(p);
      return 'accepted';
    },
  };
  await runOpsWorker({ rpc, executor, signal: stop.signal, waitMs: 10, ...opts });
  return posted;
}

function countingExecutor(gate) {
  const runs = [];
  return {
    runs,
    execute: async (op) => {
      runs.push(op);
      if (gate) await gate;
      return { ok: true, result: { ran: op.op_id } };
    },
  };
}

const journaledOp = (opID, args, kind = 'exec') => ({ op_id: opID, tool_use_id: 'call_1', seq: 0, kind, args, journal: true });

test('a journaled (tool_use_id, seq) delivered twice runs once and both op_ids get the result', async () => {
  const ex = countingExecutor();
  const posted = await drive(
    [{ current: true, ops: [journaledOp('sop_a', { command: 'echo hi' }), journaledOp('sop_b', { command: 'echo hi' })] }],
    ex,
  );
  assert.equal(ex.runs.length, 1, 'the command runs once for both deliveries');
  const ids = posted.map((p) => p.op_id).sort();
  assert.deepEqual(ids, ['sop_a', 'sop_b']);
  for (const p of posted) assert.deepEqual(p.result, { ran: 'sop_a' }, 'both op_ids get the one execution result');
});

test('a running entry attaches a later delivery and both settle when it ends', async () => {
  let release;
  const gate = new Promise((r) => { release = r; });
  const ex = countingExecutor(gate);
  const posted = [];
  let i = 0;
  const stop = new AbortController();
  const responses = [
    { current: true, ops: [journaledOp('sop_a', { command: 'sleep' })] },
    { current: true, ops: [journaledOp('sop_b', { command: 'sleep' })] },
  ];
  const rpc = {
    ops: async () => {
      if (i < responses.length) return responses[i++];
      await new Promise((r) => setTimeout(r, 5));
      return { current: true, ops: [] };
    },
    opResult: async (p) => { posted.push(p); return 'accepted'; },
  };
  const loop = runOpsWorker({ rpc, executor: ex, signal: stop.signal, waitMs: 5 });
  // Let both deliveries be processed while the first still runs.
  await new Promise((r) => setTimeout(r, 60));
  assert.equal(ex.runs.length, 1, 'the second delivery attaches instead of running');
  assert.equal(posted.length, 0, 'nothing is posted while the execution is in flight');
  release();
  await new Promise((r) => setTimeout(r, 30));
  stop.abort(new Error('done'));
  await loop;
  assert.deepEqual(posted.map((p) => p.op_id).sort(), ['sop_a', 'sop_b']);
});

test('a delivery whose args differ from the journaled one gets EDIVERGED', async () => {
  const ex = countingExecutor();
  const posted = await drive(
    [{ current: true, ops: [journaledOp('sop_a', { command: 'echo A' }), journaledOp('sop_b', { command: 'echo B' })] }],
    ex,
  );
  assert.equal(ex.runs.length, 1, 'only the first args run');
  const diverged = posted.find((p) => p.op_id === 'sop_b');
  assert.ok(diverged?.error && diverged.error.code === 'EDIVERGED', `sop_b should diverge: ${JSON.stringify(diverged)}`);
});

test('a cancel kills the exec process group and posts a killed result', async () => {
  const ws = tmpWorkspace();
  try {
    const ex = createOpExecutor({ workspaceRoot: ws, home: ws, baseEnv: { PATH: process.env.PATH } });
    const posted = [];
    let i = 0;
    const stop = new AbortController();
    const op = journaledOp('sop_sleep', { command: 'sleep 30' });
    const responses = [
      { current: true, ops: [op] },
      { current: true, ops: [], cancel: ['sop_sleep'] },
    ];
    const rpc = {
      ops: async () => {
        if (i < responses.length) return responses[i++];
        await new Promise((r) => setTimeout(r, 10));
        return { current: true, ops: [] };
      },
      opResult: async (p) => { posted.push(p); return 'accepted'; },
    };
    const started = Date.now();
    const loop = runOpsWorker({ rpc, executor: ex, signal: stop.signal, waitMs: 20 });
    // Wait for the cancelled command's result.
    for (let n = 0; n < 200 && posted.length === 0; n++) await new Promise((r) => setTimeout(r, 25));
    stop.abort(new Error('done'));
    await loop;
    assert.equal(posted.length, 1);
    assert.equal(posted[0].op_id, 'sop_sleep');
    assert.equal(posted[0].result.exitCode, null, 'a killed command has a null exit code');
    assert.ok(Date.now() - started < 10_000, 'cancel did not wait for the 30s sleep');
  } finally {
    fs.rmSync(ws, { recursive: true, force: true });
  }
});

test('file operations carry node error codes', async () => {
  const ws = tmpWorkspace();
  try {
    const ctx = { workspaceRoot: ws, home: ws, baseEnv: {} };
    const missing = await executeOp({ kind: 'readFile', args: { path: path.join(ws, 'nope.txt') } }, ctx);
    assert.equal(missing.ok, false);
    assert.equal(missing.error.code, 'ENOENT');

    fs.writeFileSync(path.join(ws, 'a.txt'), 'hello');
    const mismatch = await executeOp({ kind: 'writeFile', args: { path: path.join(ws, 'a.txt'), data: Buffer.from('x').toString('base64'), opts: { ifMatchSha256: 'deadbeef' } } }, ctx);
    assert.equal(mismatch.ok, false);
    assert.equal(mismatch.error.code, 'ESHA_MISMATCH');

    fs.writeFileSync(path.join(ws, 'b.txt'), 'there');
    const exists = await executeOp({ kind: 'rename', args: { from: path.join(ws, 'a.txt'), to: path.join(ws, 'b.txt'), opts: { overwrite: false } } }, ctx);
    assert.equal(exists.ok, false);
    assert.equal(exists.error.code, 'EEXIST');
  } finally {
    fs.rmSync(ws, { recursive: true, force: true });
  }
});

test('reads and command output stop at the 8 MiB cap', async () => {
  const ws = tmpWorkspace();
  try {
    const ctx = { workspaceRoot: ws, home: ws, baseEnv: { PATH: process.env.PATH } };
    const big = Buffer.alloc(OP_BYTE_CAP + 1024, 0x61);
    fs.writeFileSync(path.join(ws, 'big.bin'), big);
    const read = await executeOp({ kind: 'readFile', args: { path: path.join(ws, 'big.bin') } }, ctx);
    assert.equal(read.ok, true);
    assert.equal(Buffer.from(read.result.data, 'base64').length, OP_BYTE_CAP, 'readFile caps at 8 MiB');

    const chunk = await executeOp({ kind: 'readFileChunk', args: { path: path.join(ws, 'big.bin') } }, ctx);
    assert.equal(chunk.result.eof, false, 'a capped chunk is not at eof');

    const exec = await executeOp({ kind: 'exec', args: { command: `head -c ${OP_BYTE_CAP + 100000} /dev/zero | tr '\\0' 'a'` } }, ctx);
    assert.equal(exec.ok, true);
    assert.ok(Buffer.byteLength(exec.result.stdout) <= OP_BYTE_CAP, 'stdout caps at 8 MiB');
    assert.equal(exec.result.outputTruncated, true);
  } finally {
    fs.rmSync(ws, { recursive: true, force: true });
  }
});

test('secret placeholders are scrubbed from results', async () => {
  const ws = tmpWorkspace();
  try {
    const secret = 'OAC_SECRET_PLACEHOLDER_TOK_value_xyz';
    const scrub = (v) => scrubValue(v, [{ name: 'TOK', placeholder: secret }]);
    const ex = createOpExecutor({ workspaceRoot: ws, home: ws, baseEnv: { PATH: process.env.PATH, TOK: secret }, scrub });
    const outcome = await ex.execute({ kind: 'exec', args: { command: 'echo "$TOK"' } });
    assert.equal(outcome.ok, true);
    assert.ok(!outcome.result.stdout.includes(secret), 'the placeholder must not reach the result');
    assert.ok(outcome.result.stdout.includes('[REDACTED_SECRET:TOK]'));
  } finally {
    fs.rmSync(ws, { recursive: true, force: true });
  }
});

test('the op digest is argument-order independent', () => {
  assert.equal(
    opDigest('exec', { a: 1, b: 2 }),
    opDigest('exec', { b: 2, a: 1 }),
    'canonical JSON sorts keys',
  );
  assert.notEqual(opDigest('exec', { a: 1 }), opDigest('stat', { a: 1 }));
  assert.equal(canonicalJSON({ b: 1, a: [3, { y: 1, x: 2 }] }), '{"a":[3,{"x":2,"y":1}],"b":1}');
});

test('under the fake provider a session file is read from the sandbox root it names', async () => {
  const ws = tmpWorkspace();
  const rootfs = tmpWorkspace();
  const was = process.env.OAC_FAKE_ROOTFS;
  try {
    const at = path.join(rootfs, 'mnt/session/uploads/sevt_1');
    fs.mkdirSync(at, { recursive: true });
    fs.writeFileSync(path.join(at, 'image-1.png'), 'PNGBYTES');
    process.env.OAC_FAKE_ROOTFS = rootfs;
    const ex = createOpExecutor({ workspaceRoot: ws, home: ws, baseEnv: { PATH: process.env.PATH } });
    const outcome = await ex.execute({ kind: 'readFile', args: { path: '/mnt/session/uploads/sevt_1/image-1.png' } });
    assert.equal(outcome.ok, true);
    assert.equal(Buffer.from(outcome.result.data, 'base64').toString(), 'PNGBYTES');
  } finally {
    if (was === undefined) delete process.env.OAC_FAKE_ROOTFS;
    else process.env.OAC_FAKE_ROOTFS = was;
    fs.rmSync(ws, { recursive: true, force: true });
    fs.rmSync(rootfs, { recursive: true, force: true });
  }
});

test('a session file is fetched once, and a file the agent changed is left as it is', async () => {
  const ws = tmpWorkspace();
  const files = [{ file_id: 'file_a', mount_path: 'a.txt', size_bytes: 6 }];
  const bytes = { file_a: Buffer.from('abcdef'), file_b: Buffer.from('second') };
  let reads = 0;
  const client = {
    call: async (method, args) => {
      if (method === 'resources.resolve') return files;
      reads += 1;
      // Two pieces, so the file is put together from both.
      const [id, offset] = args;
      return { data: bytes[id].subarray(offset, offset + 4).toString('base64') };
    },
  };
  const errors = [];
  try {
    const fetchFiles = sessionFileFetcher(client, ws, (e) => errors.push(e));
    await fetchFiles();
    assert.equal(fs.readFileSync(path.join(ws, 'a.txt'), 'utf8'), 'abcdef');
    assert.equal(reads, 2);
    fs.writeFileSync(path.join(ws, 'a.txt'), 'edited by the agent');
    files.push({ file_id: 'file_b', mount_path: 'b.txt', size_bytes: 6 });
    await fetchFiles();
    assert.equal(fs.readFileSync(path.join(ws, 'a.txt'), 'utf8'), 'edited by the agent');
    assert.equal(fs.readFileSync(path.join(ws, 'b.txt'), 'utf8'), 'second');
    assert.equal(reads, 4);
    assert.deepEqual(errors, []);
    assert.equal(fs.existsSync(path.join(ws, 'b.txt.part')), false);
  } finally {
    fs.rmSync(ws, { recursive: true, force: true });
  }
});

test('a session file that ends short is reported and not put at its path', async () => {
  const ws = tmpWorkspace();
  const client = {
    call: async (method) => (method === 'resources.resolve' ? [{ file_id: 'file_c', mount_path: 'c.txt', size_bytes: 10 }] : { data: '' }),
  };
  const errors = [];
  try {
    await sessionFileFetcher(client, ws, (e) => errors.push(e))();
    assert.equal(errors.length, 1);
    assert.match(errors[0].message, /ends at byte 0 of 10/);
    assert.equal(fs.existsSync(path.join(ws, 'c.txt')), false);
  } finally {
    fs.rmSync(ws, { recursive: true, force: true });
  }
});

test('a command runs with the sandbox home and workspace, not the worker process home', async () => {
  const ws = tmpWorkspace();
  const home = tmpWorkspace();
  try {
    const ex = createOpExecutor({ workspaceRoot: ws, home, baseEnv: { PATH: process.env.PATH, HOME: '/var/lib/elsewhere' } });
    const outcome = await ex.execute({ kind: 'exec', args: { command: 'printf "%s|%s" "$HOME" "$WORKSPACE"' } });
    assert.equal(outcome.ok, true);
    assert.equal(outcome.result.stdout, `${home}|${ws}`);
  } finally {
    fs.rmSync(ws, { recursive: true, force: true });
    fs.rmSync(home, { recursive: true, force: true });
  }
});
