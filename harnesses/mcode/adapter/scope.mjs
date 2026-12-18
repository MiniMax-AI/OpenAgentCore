// buildRunScope assembles the RunScope the core runs one turn against: the HostBinding (events,
// history, control, session, permissions, tools, compaction) and the agent/model/compute/artifacts
// ports. It mirrors the feasibility host, with OAC as every port's backing: the system prompt and
// agent name come from the session's agent, the model and its credential from DriveParams.llm, and
// compute from the sandbox_ops channel. Tools and the permission port are injected (empty in U6,
// the six core tools behind the gate in U7, approvals in U8), so the scope shape is fixed here.

import { gate } from './calls.mjs';
import { createPermissions, evaluateToolPermission } from './permissions.mjs';
import { createTurnUsageRecorder } from './accounting.mjs';
import { createAssetMaterializer } from './media.mjs';
import { createSteering } from './steering.mjs';
import { getSkillRecords, createSkillReader, planSkillCatalog } from './skills.mjs';
import { webFetchOffer, webFetchAllowedDomains, createWebFetchAdapter } from './webfetch.mjs';
import { customToolEntries, createClientTool } from './client-tools.mjs';
import { mcpTools, guardReplay } from './mcp-tools.mjs';
import { createTaskTools, createBackgroundReminders, withoutChildBlockedTools, isChild } from './subagents.mjs';
import { createQuestions } from './questions.mjs';

// The text OAC's own builtin engine gives an agent that has no system prompt of its own.
const DEFAULT_SYSTEM_PROMPT =
  'You are an autonomous agent working inside a Linux sandbox. Use the tools to inspect, edit and run things until the task is done, and verify the result before you stop.';
const MAX_FOREGROUND_TIMEOUT_SECONDS = 300;

// The thinking levels the core understands. OAC may configure any word the model lists; one the
// core does not know is sent as `medium` carrying the configured word through thinkingLevelMap, so
// an OpenAI-protocol model gets the exact word and an Anthropic-protocol model gets medium's
// budget. OAC has already cleared the level for off, none and non-reasoning models.
const CORE_THINKING_LEVELS = new Set(['minimal', 'low', 'medium', 'high', 'xhigh', 'max']);

function resolveThinking(llm) {
  const level = llm.thinking_level || '';
  if (!level) return { reasoning: false };
  if (CORE_THINKING_LEVELS.has(level)) return { reasoning: true, thinkingLevel: level };
  return { reasoning: true, thinkingLevel: 'medium', thinkingLevelMap: { medium: level } };
}

export function buildRunScope({ H, drive, agent, historyProvider, facade, compute, ledger, approval, logOp = () => {} }) {
  if (!agent) throw new Error(`the agent of ${drive.ref.sessionId}/${drive.ref.threadId} could not be read`);
  const llm = drive.llm;
  const agentName = agent.name || agent.agentName || agent.id;
  const systemPrompt = agent.system || DEFAULT_SYSTEM_PROMPT;
  const workspaceDir = drive.layout.workspace;

  const thinking = resolveThinking(llm);
  const takesImages = Array.isArray(llm.input_modalities) && llm.input_modalities.includes('image');
  const modelConfig = {
    id: llm.model || 'model',
    name: llm.model || 'model',
    api: llm.api || 'anthropic-messages',
    provider: 'oac-model',
    baseUrl: llm.base_url,
    reasoning: thinking.reasoning,
    input: takesImages ? ['text', 'image'] : ['text'],
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    contextWindow: Number(llm.context_window) > 0 ? Number(llm.context_window) : 200_000,
    maxTokens: Number(llm.max_tokens) > 0 ? Number(llm.max_tokens) : 8192,
    ...(thinking.thinkingLevelMap ? { thinkingLevelMap: thinking.thinkingLevelMap } : {}),
    // Keep the OpenAI system-prompt role as `system` (not `developer`), as builtin does, while the
    // reasoning effort is still sent.
    ...((llm.api || 'anthropic-messages') === 'openai-completions' ? { compat: { supportsDeveloperRole: false } } : {}),
  };

  const credentials = new WeakMap();
  const prepare = async (input) => {
    const resolved = {
      model: modelConfig,
      maxTokens: modelConfig.maxTokens,
      ...(thinking.thinkingLevel ? { thinkingLevel: thinking.thinkingLevel } : {}),
    };
    // The credential reaches the core only through scope.model.credential. Its headers carry the
    // model config's extra headers (an auth or routing header the endpoint needs); they never enter
    // a prompt, event body or log.
    credentials.set(resolved, { apiKey: llm.api_key, ...(llm.headers ? { headers: llm.headers } : {}) });
    // The <available_skills> catalog goes in the system prompt, as the core renders it from the
    // agent's skill entries; a changed set produces the core's own availability notice.
    const records = await getSkillRecords(drive, agent);
    const { catalog, notice } = await planSkillCatalog(H, {
      records,
      sessionId: drive.coreSessionId,
      turnId: input?.turnId ?? drive.turnId,
      systemPrompt,
      contextWindowTokens: modelConfig.contextWindow,
      firstTurn: (input?.history?.records?.length ?? 0) === 0,
    });
    return {
      agentConfig: Object.freeze({
        system_prompt: catalog ? `${systemPrompt}\n\n${catalog}` : systemPrompt,
        model: { provider: 'oac-model', model_id: modelConfig.id, capabilities: takesImages ? { support_image: true } : {} },
        ptc_enabled: false,
      }),
      llm: resolved,
      ...(notice ? { skillAvailabilityNotice: notice } : {}),
    };
  };

  const host = {
    events: facade.events,
    history: historyProvider,
    control: createSteering(drive),
    session: {
      get: async (sessionId) =>
        sessionId === drive.coreSessionId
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
    input: { reminders: { ...NO_REMINDERS, ...createBackgroundReminders(drive) }, assets: createAssetMaterializer(drive) },
    tools: {
      contribute: async () => {
        const records = await getSkillRecords(drive, agent);
        const reader = createSkillReader(records);
        // The core's `skill` tool (LocalSkillTool), added only when the agent has skills, wrapped by
        // the gate so its use shows as a card step and records a req: like every offered tool.
        const skillTool = records.length > 0 && H.LocalSkillTool
          ? [gate(H.toRuntimeTool(new H.LocalSkillTool(reader)), drive, ledger)]
          : [];
        // The core's web_fetch tool (LocalWebFetchTool), offered when the toolset enables it and the
        // networking allows it, over OAC's copied fetcher. Gated like the other tools (no dispatch).
        const networking = await drive.ports.session.getNetworking().catch(() => null);
        const offer = webFetchOffer(agent, networking);
        const webFetchTool = offer && H.LocalWebFetchTool
          ? [gate(H.toRuntimeTool(new H.LocalWebFetchTool(createWebFetchAdapter({ domainPolicy: offer.domainPolicy, allowedDomains: webFetchAllowedDomains(agent) }))), drive, ledger)]
          : [];
        // The agent's custom tools, which the caller runs; a call waits for the caller's result.
        const clientTools = customToolEntries(agent).map((entry) => createClientTool(entry, drive, ledger));
        // The core's own ask_user, which the core builds from the question port, as the toolset
        // offers it on builtin. A child thread gets no port, and a custom tool of the same name wins.
        const asks = !isChild(drive) && evaluateToolPermission(agent, 'ask_user').enabled && !clientTools.some((tool) => tool.def.name === 'ask_user');
        drive.clientTools = new Set([...clientTools.map((tool) => tool.def.name), ...(asks ? ['ask_user'] : [])]);
        const taskTools = drive.subagents ? createTaskTools(H, drive, agent, drive.callables).map((tool) => gate(tool, drive, ledger)) : [];
        const own = withoutChildBlockedTools(drive, [
          ...H.createComputeCoreTools(compute, { maxForegroundTimeoutSeconds: MAX_FOREGROUND_TIMEOUT_SECONDS })
            .filter((tool) => evaluateToolPermission(agent, tool.def?.name).enabled)
            .map((tool) => gate(tool, drive, ledger)),
          ...skillTool,
          ...webFetchTool,
          ...clientTools,
          ...taskTools,
        ]);
        const mcp = await mcpTools({ drive, agent, networking });
        const taken = new Set(own.map((tool) => tool.def?.name));
        drive.mcpServerOf = new Map([...mcp.serverOf].filter(([name]) => !taken.has(name)));
        return {
          tools: {
            nativeTools: [
              ...own,
              ...withoutChildBlockedTools(
                drive,
                mcp.tools
                  .filter((tool) => drive.mcpServerOf.has(tool.def.name))
                  .map(({ replaySafe, ...tool }) => guardReplay(gate(tool, drive, ledger), ledger, replaySafe)),
              ),
            ],
            mcpEntries: [],
            threadGoalTools: [],
            cuRuntimeAvailable: false,
            // The core's own task authority for a host without its desktop profile.
            catalog: { delegationAuthority: Boolean(drive.subagents) && !isChild(drive) },
            ...(records.length > 0 ? { readSkill: reader.readSkill } : {}),
            ...(asks ? { questions: createQuestions(drive, ledger) } : {}),
          },
        };
      },
    },
    // The gateway safety form: a check only, no reviewContent. A local reviewContent makes the core
    // hold every streamed chunk until the message ends; without it the chunks stream live.
    safety: {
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

