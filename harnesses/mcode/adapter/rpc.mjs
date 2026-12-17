// The driver's stdio JSON-RPC 2.0 peer. It owns stdout (every line is one frame), reads stdin,
// matches responses to outgoing calls by id, and routes incoming method calls to a handler.
// The runner calls `drive`, `cancel`, `ring`, `ping`; the driver calls `runner.*` back.
import * as readline from 'node:readline';

export class OwnershipLostError extends Error {
  constructor(message = 'lease lost or cancelled') {
    super(message);
    this.name = 'OwnershipLostError';
  }
}

export class CallClosedError extends Error {
  constructor(toolUseId) {
    super(`tool call ${toolUseId} is closed`);
    this.name = 'ToolCallClosedError';
    this.toolUseId = toolUseId;
  }
}

/**
 * Builds the peer over the given streams (process.stdin/stdout by default). `onRequest(method,
 * params)` returns a result or throws; its errors become JSON-RPC error frames.
 */
export function createPeer({ input = process.stdin, output = process.stdout, onRequest } = {}) {
  let nextId = 1;
  const pending = new Map(); // id -> { resolve, reject }

  const send = (obj) => output.write(`${JSON.stringify(obj)}\n`);

  const call = (method, params = {}, signal = undefined) => {
    const id = `drv_${nextId++}`;
    return new Promise((resolve, reject) => {
      let settled = false;
      const onAbort = () => {
        if (settled) return;
        settled = true;
        pending.delete(id);
        reject(signal?.reason instanceof Error ? signal.reason : new OwnershipLostError('cancelled host callback'));
      };
      if (signal) {
        if (signal.aborted) return onAbort();
        signal.addEventListener('abort', onAbort, { once: true });
      }
      pending.set(id, {
        resolve(v) {
          if (settled) return;
          settled = true;
          if (signal) signal.removeEventListener('abort', onAbort);
          resolve(v);
        },
        reject(e) {
          if (settled) return;
          settled = true;
          if (signal) signal.removeEventListener('abort', onAbort);
          reject(e);
        },
      });
      send({ jsonrpc: '2.0', id, method, params });
    });
  };

  const rpcError = (code, message, data) => ({ code, message, ...(data !== undefined ? { data } : {}) });

  const dispatch = async (msg) => {
    const { id, method, params = {} } = msg;
    try {
      const result = await onRequest(method, params);
      send({ jsonrpc: '2.0', id, result });
    } catch (err) {
      const name = err?.name || 'Error';
      let code = -32000;
      if (name === 'InvalidInputError') code = -32602;
      else if (name === 'ToolCallClosedError') code = -32009;
      else if (method && !err?.name) code = -32603;
      const fields = {
        ...(err?.toolUseId !== undefined ? { toolUseId: err.toolUseId } : {}),
        ...(err?.ref !== undefined ? { ref: err.ref } : {}),
      };
      const data = Object.keys(fields).length > 0 ? { name, fields } : { name };
      send({ jsonrpc: '2.0', id, error: rpcError(code, err?.message || String(err), data) });
    }
  };

  const start = () => {
    const rl = readline.createInterface({ input, crlfDelay: Infinity });
    rl.on('line', (line) => {
      const trimmed = line.trim();
      if (!trimmed) return;
      let msg;
      try {
        msg = JSON.parse(trimmed);
      } catch (err) {
        console.error('[mcode-driver] bad json line:', err);
        return;
      }
      if (msg.method) {
        void dispatch(msg);
      } else if (msg.id !== undefined && pending.has(msg.id)) {
        const p = pending.get(msg.id);
        pending.delete(msg.id);
        if (msg.error) {
          const e = errorFromFrame(msg.error);
          p.reject(e);
        } else {
          p.resolve(msg.result);
        }
      }
    });
    rl.on('close', () => process.exit(0));
    return rl;
  };

  return { call, start };
}

/** Rebuilds a thrown Error from an incoming error frame, preserving name and OwnershipLost. */
export function errorFromFrame(frame) {
  const name = frame.data?.name;
  if (name === 'OwnershipLostError') return new OwnershipLostError(frame.message);
  const e = new Error(frame.message || 'rpc error');
  if (name) e.name = name;
  if (frame.data?.fields && typeof frame.data.fields === 'object') Object.assign(e, frame.data.fields);
  e.data = frame.data;
  e.code = frame.code;
  return e;
}
