// RunScope.compute: the core's ComputeEnvironment, every operation sent to the session's sandbox
// over the sandbox_ops.v1 channel (runner.sandbox.op). The driver process never touches the
// workspace. Each operation carries the call's (tool_use_id, seq) from callContext, which the gate
// sets around a tool's execute; a session operation (artifacts, input preparer) runs with no call
// in context, so seq 0 and an empty tool_use_id.
import { AsyncLocalStorage } from 'node:async_hooks';
import { appendFileSync } from 'node:fs';
import { CallClosedError } from './rpc.mjs';
import { maybeCrash } from './crash.mjs';

// A test-only operation log: when MCODE_OP_LOG names a file, each operation issued appends a line.
// It records only the call id, seq and kind (never bytes or commands), so a test can count the
// operations a tool issues.
const OP_LOG = process.env.MCODE_OP_LOG || '';
function logOperation(req) {
  if (!OP_LOG) return;
  try {
    appendFileSync(OP_LOG, `${JSON.stringify({ tool_use_id: req.tool_use_id, seq: req.seq, kind: req.kind })}\n`);
  } catch {
    /* ignore */
  }
}

/** Set by the gate (calls.mjs) around each core tool's execute; absent for session operations. */
export const callContext = new AsyncLocalStorage();

const B64 = (u8) => Buffer.from(u8).toString('base64');
const fromB64 = (s) => new Uint8Array(Buffer.from(s ?? '', 'base64'));

function nodeError(info) {
  const e = new Error(info?.message || info?.code || 'sandbox operation failed');
  e.code = info?.code || 'EIO';
  return e;
}

function abortError(message = 'The sandbox operation was detached because the drive was fenced') {
  const e = new Error(message);
  e.name = 'AbortError';
  return e;
}

export function createOpsCompute(drive, network = 'none') {
  const op = async (kind, args, signal) => {
    const c = callContext.getStore();
    const req = { tool_use_id: c?.toolUseId ?? '', seq: c ? c.run.seq++ : 0, kind, args };
    logOperation(req);
    drive.waits.ops += 1;
    const interruptDeadline = new AbortController();
    const pollSignal = AbortSignal.any([drive.detach.signal, interruptDeadline.signal]);
    let cancelTimer;
    const onAbort = () => {
      // A fenced drive detaches (the op keeps running; the next drive re-attaches, no cancel). A
      // user interrupt, with the drive still live, cancels the op; the poll then returns its killed
      // result, which the adapter settles.
      if (cancelTimer || drive.fence.state !== 'live') return;
      // Bound the current long poll too, even if the worker never posts a killed result.
      cancelTimer = setTimeout(() => {
        interruptDeadline.abort(abortError('The sandbox operation did not settle after interruption'));
      }, 5_000);
      void drive.ports.sandbox.cancelOp(req.tool_use_id, req.seq).catch(() => {});
    };
    if (signal) {
      if (signal.aborted) onAbort();
      else signal.addEventListener('abort', onAbort, { once: true });
    }
    try {
      // C6: released, the first operation of the call not yet claimed.
      if (req.seq === 0 && req.tool_use_id) maybeCrash('C6');
      for (;;) {
        if (drive.fence.state === 'fenced') throw abortError();
        interruptDeadline.signal.throwIfAborted();
        let r;
        try {
          r = await drive.ports.sandbox.op(req, cancelTimer ? 1_000 : 20_000, pollSignal);
        } catch (err) {
          if (drive.fence.state === 'fenced') throw abortError();
          throw err;
        }
        if (r?.state === 'done') {
          // C8: the operation finished; the driver dies before the core commits the result.
          if (req.tool_use_id) maybeCrash('C8');
          if (r.error) throw nodeError(r.error);
          return r.result;
        }
        if (r?.state === 'closed') {
          // OAC closed the call, usually with a result of its own (why the sandbox could not start).
          // The gate answers with that result, whatever the core's tool makes of this error.
          if (req.tool_use_id) (drive.closedCalls ??= new Set()).add(req.tool_use_id);
          throw new CallClosedError(req.tool_use_id);
        }
        if (r?.state === 'no_sandbox') throw nodeError({ code: 'EUNAVAILABLE', message: 'the session has no running sandbox' });
        // C7: the operation is running in the live sandbox; the driver dies mid-command.
        if (req.tool_use_id) maybeCrash('C7');
        // 'pending': poll again with the same (tool_use_id, seq).
      }
    } finally {
      drive.waits.ops -= 1;
      clearTimeout(cancelTimer);
      signal?.removeEventListener('abort', onAbort);
    }
  };

  const fs = {
    stat: (path, opts) => op('stat', { path, opts }),
    readFile: async (path, opts) => fromB64((await op('readFile', { path, opts })).data),
    readFileChunk: async (path, opts) => {
      const r = await op('readFileChunk', { path, opts });
      return { content: fromB64(r.content), eof: Boolean(r.eof), ...(r.stat ? { stat: r.stat } : {}) };
    },
    writeFile: (path, data, opts) => op('writeFile', { path, data: B64(data), opts }),
    readdir: (path, opts) => op('readdir', { path, opts }),
    mkdir: async (path, opts) => {
      await op('mkdir', { path, opts });
    },
    rename: async (from, to, opts) => {
      await op('rename', { from, to, opts });
    },
    realpath: (path) => op('realpath', { path }),
    remove: async (path, opts) => {
      await op('remove', { path, opts });
    },
    digest: (paths) => op('digest', { paths }),
  };

  const process = {
    exec: async (command, opts) => {
      const result = await op('exec', { command, cwd: opts?.cwd, env: opts?.env, timeoutMs: opts?.timeoutMs }, opts?.signal);
      // streamingOutput is false: the one onData callback fires after the command ends.
      if (opts?.onData) {
        if (result.stdout) opts.onData(new TextEncoder().encode(result.stdout), 'stdout');
        if (result.stderr) opts.onData(new TextEncoder().encode(result.stderr), 'stderr');
      }
      return result;
    },
  };

  return {
    kind: 'cloud-sandbox',
    id: `oac-${drive.ref.sessionId}`,
    capabilities: {
      fileSystem: true,
      shell: true,
      backgroundProcess: false,
      streamingOutput: false,
      transfer: false,
      network,
      gui: false,
      separatesOutputStreams: true,
    },
    workspace: {
      root: drive.layout.workspace,
      stateDir: `${drive.layout.workspace}/.mavis`,
      home: drive.layout.home,
    },
    fs,
    process,
    onInvocationEnd: async () => undefined,
  };
}
