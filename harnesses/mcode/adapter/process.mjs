// The driver's engine: it loads the unmodified core bundle, builds one Harness for the process,
// and keeps a facade per core session (the events and artifacts ports a session's runs share by
// object identity) and a Drive per active `drive` call. The core keys its state by session, so each
// thread of an OAC session is a core session of its own: main is the OAC session id, and a child
// thread is `<session>/<thread>` (newDrive). The id never leaves this process. It owns the runner RPC callbacks (ping, drive,
// cancel, ring). Nothing it holds survives the process; a new process rebuilds it and continues
// each session from OAC events alone.
import { fileURLToPath } from 'node:url';
import path from 'node:path';
import { createRunnerPorts } from './runner-ports.mjs';
import { createHistorySink } from './history.mjs';
import { createEventPorts } from './events.mjs';
import { newDrive, runDrive } from './drive.mjs';
import { createApproval } from './approvals.mjs';
import { disclosureToolGuard } from './disclosure.mjs';
import { OwnershipLostError } from './rpc.mjs';
import { submitCustomToolResult } from './runtime/custom_tools.mjs';

const CAPABILITIES = ['custom_tools.v1', 'mcp.v1', 'resume_by_call_id.v1', 'sandbox_ops.v1', 'skills.v1', 'subagents.v1', 'submit_custom_tool_result.v1'];
// Test-only: an explicit compaction trigger in tokens. Unset in production, where the core's
// built-in window trigger is used.
const COMPACTION_TRIGGER_TOKENS = Number(process.env.MCODE_COMPACTION_TRIGGER_TOKENS) || 0;

export async function createEngine({ peer, corePath, logOp = () => {} }) {
  const entry = corePath || path.join(path.dirname(fileURLToPath(import.meta.url)), '..', 'core', 'harness.mjs');
  const H = await import(entry);

  const facades = new Map(); // core session id -> facade
  const drives = new Map(); // scopeId -> drive

  const getDriveForSession = (sessionId) => facades.get(sessionId)?.current ?? null;

  const history = createHistorySink(H, (sessionId) => {
    const facade = facades.get(sessionId);
    if (!facade || !facade.current) throw new OwnershipLostError(`no active drive for session ${sessionId}`);
    return { ports: facade.current.ports, drive: facade.current };
  }, logOp);

  const harness = H.createHarness({
    policy: {
      toolCatalog: { skillReceipts: H.createSkillReceiptStore() },
      // Selects the command-line product policy, so the permission port sees the core's builtin
      // tools (read/write/edit/bash/grep/glob) instead of the Desktop policy's bypass.
      cliProductPolicy: true,
      // Refuse the two disclosure tools the core always exposes (tool_search, mcp_invoke).
      toolPolicyGuard: disclosureToolGuard(),
      // Give each assistant message a display id equal to its record's message_id, so a streamed
      // chunk's msg_id matches the committed event's id and the live previews share ids with the
      // final agent.message and agent.thinking events (as on builtin).
      alignAssistantMessageIds: true,
    },
    compaction: {
      // The core's own trigger (about 95% of the window less an output reserve). A test may set an
      // explicit token count with MCODE_COMPACTION_TRIGGER_TOKENS to exercise compaction against a
      // scripted model without a large window; unset (production) uses the built-in trigger.
      compactionTriggerAt: COMPACTION_TRIGGER_TOKENS > 0 ? () => COMPACTION_TRIGGER_TOKENS : () => undefined,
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
      // Count a physical model request in flight, so the hold watchdog can tell a request from a
      // sandbox-operation or approval wait. The usage span is written by the accounting recorder
      // (adapter/accounting.mjs), which knows the request's <callId>:<attempt> and its tokens;
      // observeLLMRequest's info does not, so it writes no span.
      observeLLMRequest: (info) => {
        const drive = getDriveForSession(info?.sessionId);
        if (drive) drive.waits.models += 1;
        return () => {
          if (drive) drive.waits.models -= 1;
        };
      },
    },
  });

  const getFacade = (sessionId) => {
    let facade = facades.get(sessionId);
    if (facade) return facade;
    let acc = 0;
    facade = {
      sessionId,
      current: null,
      nextAcceptedSequence: () => (acc += 1),
      artifacts: artifactStore(() => facade.current),
    };
    facade.events = createEventPorts(() => facade.current, logOp).events;
    facades.set(sessionId, facade);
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

    // A user.custom_tool_result the caller posts (submit_custom_tool_result.v1). The server calls
    // it on a driver of its own, with no drive, so it reads and records through the answer.log.*
    // callbacks; the store commits res:<id>, which wakes the thread and ends the call's wait.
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
