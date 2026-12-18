// buildRunScope assembles the RunScope the core runs one turn against: the HostBinding (events,
// history, control, session, permissions, tools, compaction) and the agent/model/compute/artifacts
// ports. It mirrors the feasibility host, with OAC as every port's backing: the system prompt and
// agent name come from the session's agent, the model and its credential from DriveParams.llm, and
// compute from the sandbox_ops channel. Tools and the permission port are injected (empty in U6,
// the six core tools behind the gate in U7, approvals in U8), so the scope shape is fixed here.

import { gate } from './calls.mjs';
import { createPermissions, evaluateToolPermission } from './permissions.mjs';
import { createTurnUsageRecorder } from './accounting.mjs';

// The text OAC's own builtin engine gives an agent that has no system prompt of its own.
const DEFAULT_SYSTEM_PROMPT =
  'You are an autonomous agent working inside a Linux sandbox. Use the tools to inspect, edit and run things until the task is done, and verify the result before you stop.';
const MAX_FOREGROUND_TIMEOUT_SECONDS = 300;

export function buildRunScope({ H, drive, agent, historyProvider, facade, compute, ledger, approval, logOp = () => {} }) {
  if (!agent) throw new Error(`the session agent for ${drive.ref.sessionId} could not be read`);
  const llm = drive.llm;
  const agentName = agent.name || agent.agentName || agent.id;
  const systemPrompt = agent.system || DEFAULT_SYSTEM_PROMPT;
  const workspaceDir = drive.layout.workspace;

  const modelConfig = {
    id: llm.model || 'model',
    name: llm.model || 'model',
    api: llm.api || 'anthropic-messages',
    provider: 'oac-model',
    baseUrl: llm.base_url,
    reasoning: Boolean(llm.reasoning),
    input: ['text'],
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    contextWindow: Number(llm.context_window) > 0 ? Number(llm.context_window) : 200_000,
    maxTokens: Number(llm.max_tokens) > 0 ? Number(llm.max_tokens) : 8192,
  };

  const credentials = new WeakMap();
  const prepare = async () => {
    const resolved = { model: modelConfig, maxTokens: modelConfig.maxTokens };
    // The credential reaches the core only through scope.model.credential, for this llm object.
    credentials.set(resolved, { apiKey: llm.api_key });
    return {
      agentConfig: Object.freeze({
        system_prompt: systemPrompt,
        model: { provider: 'oac-model', model_id: modelConfig.id, capabilities: {} },
        ptc_enabled: false,
      }),
      llm: resolved,
    };
  };

  const host = {
    events: facade.events,
    history: historyProvider,
    control: staticTurnControl(),
    session: {
      get: async (sessionId) =>
        sessionId === drive.ref.sessionId
          ? {
              sessionId,
              agentName,
              workspaceDir,
              sessionType: 'root',
              sessionKind: 'conversation',
              archived: false,
              status: 'started',
              createdAtMs: 1,
              updatedAtMs: 1,
            }
          : undefined,
    },
    compaction: {
      control: { beginClose: () => ({ closed: true }) },
      lifecycle: {
        completeCommittedHistory: async () => undefined,
        failCommittedHistory: async () => undefined,
      },
    },
    permissions: createPermissions(drive, agent, approval),
    input: { reminders: NO_REMINDERS },
    tools: {
      contribute: async () => ({
        tools: {
          // The six core tools, built by the core's own factory, each wrapped by the gate so its
          // file and process operations run in the sandbox under this call's id. A tool the agent
          // disabled is not offered to the model.
          nativeTools: H.createComputeCoreTools(compute, { maxForegroundTimeoutSeconds: MAX_FOREGROUND_TIMEOUT_SECONDS })
            .filter((tool) => evaluateToolPermission(agent, tool.def?.name).enabled)
            .map((tool) => gate(tool, drive, ledger)),
          mcpEntries: [],
          threadGoalTools: [],
          cuRuntimeAvailable: false,
        },
      }),
    },
    safety: {
      reviewContent: async () => ({ pass: true }),
      check: async () => ({ kind: 'pass' }),
    },
    // One span.model_request_end per physical request, token counts included, for the agent turn
    // and compaction; keyed by the request's identity so it is written exactly once.
    accounting: { resolveTurnUsageRecorder: () => createTurnUsageRecorder(drive) },
    projection: { attemptRecall: { recallAssistantAttempt: async () => undefined } },
  };

  return {
    agent: {
      source: { getExecutionSnapshot: async (name) => ({ agentName: name, systemPrompt }) },
      preparation: { prepare, prepareCompaction: prepare },
    },
    host,
    model: {
      credential: async (resolved) => {
        const c = credentials.get(resolved);
        if (!c) throw new Error('model was not prepared by this run');
        logOp({ op: 'model.credential', turn: drive.turnId });
        return c;
      },
    },
    artifacts: facade.artifacts,
    turnDiff: { begin: async () => undefined, finalize: async () => undefined, markFailed: async () => undefined },
    compute,
  };
}

const NO_REMINDERS = {
  buildBackground: async () => ({ tasks: [], undeliveredTotal: 0, terminalTotal: 0 }),
  buildSystem: async () => ({ content: '' }),
  confirmBackgroundTaskReads: () => [],
};

function staticTurnControl() {
  return {
    drainSteering: async () => [],
    ackSteering: async () => undefined,
    restoreSteering: async () => undefined,
    tryBeginClose: async () => ({ closed: true }),
    cancelClose: async () => true,
    sealAbnormalTerminal: async () => undefined,
    toolResultTail: { open: async () => true, closeAndClaim: async () => [], ack: async () => undefined },
  };
}
