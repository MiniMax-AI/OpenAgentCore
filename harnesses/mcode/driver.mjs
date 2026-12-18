// The mcode engine driver: a stdio JSON-RPC 2.0 peer that runs the unmodified MiniMax Code core
// (loaded from ./core) as an OAC engine. It speaks the runner's driver protocol (ping, drive,
// cancel, ring, submitCustomToolResult) and calls `runner.*` back for context, history, previews
// and sandbox operations, and `answer.*` for a custom tool result.
//
// stdout is the RPC channel, one frame per line, so console output must go to stderr. This runs
// before the core is imported (an import-time log would corrupt the first frame).
console.log = (...args) => console.error('[mcode-driver]', ...args);
console.info = (...args) => console.error('[mcode-driver]', ...args);
console.warn = (...args) => console.error('[mcode-driver]', ...args);

import { createPeer } from './adapter/rpc.mjs';
import { createEngine } from './adapter/process.mjs';

const peer = createPeer({
  onRequest: async (method, params) => {
    switch (method) {
      case 'ping':
        return engine.ping();
      case 'drive':
        return engine.drive(params);
      case 'cancel':
        return engine.cancel(params);
      case 'ring':
        return engine.ring(params);
      case 'submitCustomToolResult':
        return engine.submitCustomToolResult(params);
      default: {
        const e = new Error(`Method not found: ${method}`);
        e.name = 'MethodNotFound';
        throw e;
      }
    }
  },
});

const engine = await createEngine({ peer });
peer.start();
