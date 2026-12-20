// The driver's engine: it loads the unmodified core bundle, builds one Harness for the process,
// and keeps a facade per core session (the events and artifacts ports a session's runs share by
// object identity) and a Drive per active `drive` call. The core keys its state by session, so each
// thread of an OAC session is a core session of its own. It owns the runner RPC callbacks (ping,
// drive, cancel, ring). Nothing it holds survives the process; a new process rebuilds it and
// continues each session from OAC events alone.
import { fileURLToPath } from 'node:url';
import path from 'node:path';
import { createRunnerPorts } from './runner-ports.mjs';
import { createHistorySink } from './history.mjs';
import { createEventPorts } from './events.mjs';
import { newDrive, runDrive } from './drive.mjs';
import { createApproval } from './approvals.mjs';
import { createCallLedger } from './calls.mjs';
import { OwnershipLostError } from './rpc.mjs';
import { submitCustomToolResult } from './runtime/custom_tools.mjs';

const CAPABILITIES = ['custom_tools.v1', 'mcp.v1', 'resume_by_call_id.v1', 'sandbox_ops.v1', 'skills.v1', 'subagents.v1', 'submit_custom_tool_result.v1'];
const TEST_COMPACTION_TRIGGER_TOKENS = Number(process.env.OAC_MCODE_TEST_COMPACTION_TRIGGER_TOKENS) || 0;

export async function createEngine({ peer, corePath, logOp = () => {} }) {
  const entry = corePath || path.join(path.dirname(fileURLToPath(import.meta.url)), '..', 'core', 'harness.mjs');
  const H = await import(entry);

  const facadesByCoreSession = new Map();
  const drives = new Map(); // scopeId -> drive

  const getDriveForCoreSession = (coreSessionId) => facadesByCoreSession.get(coreSessionId)?.current ?? null;

  const history = createHistorySink(H, (coreSessionId) => {
    const facade = facadesByCoreSession.get(coreSessionId);
    if (!facade || !facade.current) throw new OwnershipLostError(`no active drive for core session ${coreSessionId}`);
    return { ports: facade.current.ports, drive: facade.current };
  }, logOp);

  const harness = H.createHarness({
    policy: {
      toolCatalog: { skillReceipts: H.createSkillReceiptStore() },
      // Selects the command-line product policy, so the permission port sees the core's own
      // tools (read/write/edit/bash/grep/glob) instead of the Desktop policy's bypass.
      cliProductPolicy: true,
      // The core builds and runs tool_search itself. Log its request here so
      // the public result has a matching call, just like a host-provided tool.
      toolPolicyGuard: {
        beforeToolCall: async ({ turn, toolContext: { toolCall, args } }) => {
          if (toolCall.name !== 'tool_search') return;
          const drive = getDriveForCoreSession(turn.sessionId);
          if (drive.searchPermission === 'allow') await createCallLedger(drive).request(toolCall.id, toolCall.name, args, 'allow');
        },
      },
      // Give each assistant message a display id equal to its record's message_id, so a streamed
      // chunk's msg_id matches the committed event's id and the live previews share ids with the
      // final agent.message and agent.thinking events.
      alignAssistantMessageIds: true,
    },
    compaction: {
      // The core's own trigger (about 95% of the window less an output reserve).
      compactionTriggerAt: TEST_COMPACTION_TRIGGER_TOKENS > 0 ? () => TEST_COMPACTION_TRIGGER_TOKENS : () => undefined,
      toolResults: () => undefined,
      checkpointRequestMessages: (messages) => messages,
    },
    pools: { disposeSession: async () => undefined },
    limits: { ...H.UNBOUNDED_HARNESS_LIMITS },
    closeDrainTimeoutMs: 0,
    observability: {
      logger: {
        debug: () => undefined,
        info: () => undefined,
        // Log the message only; the fields object can carry request headers and must not be logged.
        warn: (_fields, message) => console.error('[mcode core.warn]', message),
        error: (_fields, message) => console.error('[mcode core.error]', message),
      },
      observeLLMRequest: (info) => {
        const drive = getDriveForCoreSession(info?.sessionId);
        if (drive) drive.waits.models += 1;
        return () => {
          if (drive) drive.waits.models -= 1;
        };
      },
    },
  });

  const getFacade = (coreSessionId) => {
    let facade = facadesByCoreSession.get(coreSessionId);
    if (facade) return facade;
    let acc = 0;
    facade = {
      coreSessionId,
      current: null,
      nextAcceptedSequence: () => (acc += 1),
      artifacts: artifactStore(() => facade.current),
    };
    facade.events = createEventPorts(() => facade.current, logOp).events;
    facadesByCoreSession.set(coreSessionId, facade);
    return facade;
  };

  const engine = {
    H,
    harness,
    history,
    logOp,
    // The approval port for ask tools: records the ask, marks requires_action, and waits for the
    // user's confirmation (or a hold abandons and a later drive resumes).
    approval: (drive, ledger) => createApproval(drive, ledger),

    ping: () => ({ protocol: 1, capabilities: CAPABILITIES, active_drives: drives.size }),

    submitCustomToolResult: (params) => {
      const scopeId = params.scope_id || 'answer';
      const call = (method, args) => peer.call(method, { scope_id: scopeId, ...args });
      const answerStore = {
        toolUse: (sessionId, toolUseId) => call('answer.log.toolUse', { sessionId, toolUseId }),
        context: (ref) => call('answer.log.context', { ref }),
        getToolResult: (sessionId, toolUseId) => call('answer.log.getToolResult', { sessionId, toolUseId }),
        recordClientToolResult: (ref, write) => call('answer.log.recordClientToolResult', { ref, write }),
      };
      return submitCustomToolResult(answerStore, { sessionId: params.session_id, threadId: params.thread_id || 'main' }, params.input);
    },

    drive: async (params) => {
      const drive = newDrive(params, peer);
      drive.ports = createRunnerPorts(peer, drive);
      const facade = getFacade(drive.coreSessionId);
      drive.facade = facade;
      drives.set(drive.scopeId, drive);
      const prevCurrent = facade.current;
      facade.current = drive;
      try {
        return await runDrive(engine, drive, facade);
      } catch (err) {
        if (drive.cancelled || err?.name === 'OwnershipLostError') {
          return { lost: true, closed: false, yielded: false, waitingSandbox: false };
        }
        throw err;
      } finally {
        if (facade.current === drive) facade.current = prevCurrent;
        drives.delete(drive.scopeId);
      }
    },

    cancel: (params) => {
      const drive = drives.get(params.scope_id);
      if (!drive) return { cancelled: false, reason: 'not_found' };
      drive.cancelled = true;
      drive.fence = { state: 'fenced', reason: 'cancel' };
      const reason = new OwnershipLostError(params.reason ?? 'cancel');
      drive.lease.abort(reason);
      drive.detach.abort(reason);
      for (const fn of [...drive.bell]) {
        try {
          fn();
        } catch {
          /* ignore */
        }
      }
      return { cancelled: true };
    },

    ring: (params) => {
      const scopeId = params.scope_id;
      if (scopeId) {
        const drive = drives.get(scopeId);
        if (!drive) return { delivered: false };
        wake(drive);
        return { delivered: true };
      }
      let delivered = false;
      for (const drive of drives.values()) {
        if (drive.ref.sessionId === params.ring?.sessionId) {
          wake(drive);
          delivered = true;
        }
      }
      return { delivered };
    },

    close: async () => {
      try {
        await harness.lifecycle.close();
      } catch {
        /* ignore */
      }
    },
  };

  return engine;
}

function wake(drive) {
  for (const fn of [...drive.bell]) {
    try {
      fn();
    } catch {
      /* ignore */
    }
  }
}

// Tool-result overflow goes into the sandbox state dir through the active drive's compute; a later
// process repeats the same write (same path, same bytes), so it is idempotent.
function artifactStore(getDrive) {
  return {
    write: async (input) => {
      const drive = getDrive();
      const dir = `${drive.layout.workspace}/.mavis/tool-results/${drive.coreSessionId}`;
      const p = `${dir}/${input.toolCallId}.txt`;
      const text = typeof input.text === 'string' ? input.text : JSON.stringify(input.content ?? input);
      await drive.compute.fs.writeFile(p, new TextEncoder().encode(text), { mkdirp: true });
      return { reference: p };
    },
    writeImage: async (input) => {
      const drive = getDrive();
      return { reference: `${drive.layout.workspace}/.mavis/tool-results/${drive.coreSessionId}/${input.toolCallId}.png` };
    },
    resolveEarlierFiles: async () => {
      const drive = getDrive();
      const base = `${drive.layout.workspace}/.mavis`;
      return { snapshots: `${base}/snapshots`, toolOutputs: `${base}/tool-results/${drive.coreSessionId}` };
    },
  };
}
