// buildRunScope assembles the RunScope the core runs one turn against: the HostBinding (events,
// history, control, session, permissions, tools, compaction) and the agent/model/compute/artifacts
// ports. It mirrors the feasibility host, with OAC as every port's backing: the system prompt and
// agent name come from the session's agent, the model and its credential from DriveParams.llm, and
// compute from the sandbox_ops channel. Tools and the permission port are injected (empty in U6,
// the six core tools behind the gate in U7, approvals in U8), so the scope shape is fixed here.

import { gate } from './calls.mjs';
import { createPermissions, evaluateToolPermission } from './permissions.mjs';
import { createTurnUsageRecorder, createRequestLifecycle } from './accounting.mjs';
import { createAssetMaterializer } from './media.mjs';
import { createSteering } from './steering.mjs';
import { getSkillRecords, createSkillReader, planSkillCatalog } from './skills.mjs';
import { webFetchOffer, webFetchAllowedDomains, createWebFetchAdapter } from './webfetch.mjs';
import { customToolEntries, createClientTool } from './client-tools.mjs';
import { mcpTools } from './mcp-tools.mjs';
import { createTaskTools, createBackgroundReminders, CHILD_BLOCKED_TOOLS, isChild, resolveCallables } from './subagents.mjs';
import { createQuestions } from './questions.mjs';

const MAX_FOREGROUND_TIMEOUT_SECONDS = 300;

const CORE_THINKING_LEVELS = new Set(['minimal', 'low', 'medium', 'high', 'xhigh', 'max']);
const LEVELS_SENT_AS_HIGH_UNLESS_MAPPED = new Set(['xhigh', 'max']);
const PROTOCOLS_TAKING_ANY_EFFORT_WORD = new Set(['openai-completions']);
const THINKING_LEVEL_FOR_AN_UNKNOWN_WORD = 'medium';

function resolveThinking(llm, api) {
  const word = llm.thinking_level;
  if (!word) return { reasoning: false };
  const known = CORE_THINKING_LEVELS.has(word);
  const level = known ? word : THINKING_LEVEL_FOR_AN_UNKNOWN_WORD;
  const sendWordAsIs = known ? LEVELS_SENT_AS_HIGH_UNLESS_MAPPED.has(word) : PROTOCOLS_TAKING_ANY_EFFORT_WORD.has(api);
  return { reasoning: true, thinkingLevel: level, ...(sendWordAsIs ? { thinkingLevelMap: { [level]: word } } : {}) };
}

// The core sends signed thinking back as it is to a model of the same provider and protocol,
// and as text to any other. A thread's fallback model is a provider of its own, since another
// endpoint of the same upstream model cannot verify the primary's signatures, nor the primary
// the fallback's.
const PRIMARY_PROVIDER = 'oac-model';

export function providerOf(llm, onFallback) {
  return onFallback ? `${PRIMARY_PROVIDER}:${llm.model_alias}` : PRIMARY_PROVIDER;
}

const RETRIES_BEFORE_FALLBACK = { maxRetries: 1, maxRetryElapsedMs: 20_000 };

const MODEL_FAILURES = new Set(['server_error', 'overloaded', 'timeout', 'network', 'rate_limited', 'tpm_rate_limited', 'usage_limit', 'credits_exhausted', 'auth', 'not_found']);

export function modelFailed(drive) {
  const last = drive.lastModelCall;
  return last?.outcome === 'error' && MODEL_FAILURES.has(last.errorKind);
}

export function llmRetry(drive) {
  return {
    ...(drive.modelFallback ? { policy: RETRIES_BEFORE_FALLBACK } : {}),
    onCallSettled: (event) => {
      if (event?.scope === 'agent') drive.lastModelCall = event.final;
    },
  };
}

// The core builds its model client from a key. A model saved without one is called without a
// credential: the core gets a stand-in key, and the header made of it is taken off the request.
const NO_KEY = 'oac-model-config-has-no-key';

export function credentialOf(llm) {
  const headers = llm.headers ? { headers: llm.headers } : {};
  if (llm.api_key) return { apiKey: llm.api_key, ...headers };
  return { apiKey: NO_KEY, ...headers, fetch: (url, init = {}) => fetch(url, { ...init, headers: withoutStandIn(init.headers) }) };
}

function withoutStandIn(given) {
  const headers = new Headers(given);
  for (const [name, value] of [...headers]) {
    if (value.includes(NO_KEY)) headers.delete(name);
  }
  return headers;
}

// M Code derives task reminders from the result in canonical history. Release
// its desktop-only copy so a shared driver does not retain every session's list.
function todoTool(H) {
  const { def, impl } = H.toRuntimeTool(new H.LocalTodoWriteTool());
  return { def, impl: {
    async execute(ctx, input, signal) {
      const result = await impl.execute(ctx, input, signal);
      if (input.todos.length) await impl.execute(ctx, { todos: [] });
      return result;
    },
  } };
}

export function buildRunScope({ H, drive, agent, historyProvider, facade, compute, ledger, approval, logOp = () => {} }) {
  if (!agent) throw new Error(`the agent of ${drive.ref.sessionId}/${drive.ref.threadId} could not be read`);
  const llm = drive.llm;
  const agentName = agent.name || agent.agentName || agent.id;
  const systemPrompt = agent.system || '';
  const workspaceDir = drive.layout.workspace;

  const api = llm.api || 'anthropic-messages';
  const thinking = resolveThinking(llm, api);
  const takesImages = Array.isArray(llm.input_modalities) && llm.input_modalities.includes('image');
  const modelConfig = {
    id: llm.model,
    name: llm.model,
    api,
    provider: providerOf(llm, drive.onFallbackModel),
    baseUrl: llm.base_url,
    reasoning: thinking.reasoning,
    input: takesImages ? ['text', 'image'] : ['text'],
    cost: { input: 0, output: 0, cacheRead: 0, cacheWrite: 0 },
    contextWindow: Number(llm.context_window) > 0 ? Number(llm.context_window) : 200_000,
    maxTokens: Number(llm.max_tokens) > 0 ? Number(llm.max_tokens) : 8192,
    ...(thinking.thinkingLevelMap ? { thinkingLevelMap: thinking.thinkingLevelMap } : {}),
    // Send the system prompt with the `system` role, which every OpenAI-compatible server takes,
    // not `developer`; the reasoning effort is still sent.
    ...(api === 'openai-completions' ? { compat: { supportsDeveloperRole: false } } : {}),
  };

  const credentials = new WeakMap();
  const prepare = async (input) => {
    const resolved = {
      model: modelConfig,
      maxTokens: modelConfig.maxTokens,
      ...(thinking.thinkingLevel ? { thinkingLevel: thinking.thinkingLevel } : {}),
    };
    credentials.set(resolved, credentialOf(llm));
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
        system_prompt: [systemPrompt, catalog].filter(Boolean).join('\n\n'),
        model: { provider: modelConfig.provider, model_id: modelConfig.id, capabilities: takesImages ? { support_image: true } : {} },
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
        const skillTool = records.length > 0 && H.LocalSkillTool
          ? [gate(H.toRuntimeTool(new H.LocalSkillTool(reader)), drive, ledger)]
          : [];
        const networking = await drive.ports.session.getNetworking().catch(() => null);
        const offer = webFetchOffer(agent, networking);
        const webFetchTool = offer && H.LocalWebFetchTool
          ? [gate(H.toRuntimeTool(new H.LocalWebFetchTool(createWebFetchAdapter({ domainPolicy: offer.domainPolicy, allowedDomains: webFetchAllowedDomains(agent) }))), drive, ledger)]
          : [];
        // Select each name once, in catalog order, before assigning permissions.
        // The core matches normalized names. Policy and execution keep the winner's spelling.
        const taken = new Set(['tool_search', 'mcp_invoke', ...(isChild(drive) ? CHILD_BLOCKED_TOOLS : [])]);
        const reserve = (name) => {
          const key = typeof name === 'string' && name.trim().normalize('NFKC').toLocaleLowerCase('en-US');
          if (!key || taken.has(key)) return false;
          taken.add(key);
          return true;
        };
        const own = [
          ...H.createComputeCoreTools(compute, { maxForegroundTimeoutSeconds: MAX_FOREGROUND_TIMEOUT_SECONDS })
            .filter((tool) => evaluateToolPermission(agent, tool.def?.name).enabled)
            .map((tool) => gate(tool, drive, ledger)),
          ...skillTool,
          ...webFetchTool,
        ].filter((tool) => reserve(tool.def.name));
        const builtins = own.map((tool) => tool.def.name);
        drive.answeredBy = new Map();
        for (const entry of customToolEntries(agent)) {
          if (!reserve(entry.name)) continue;
          own.push(createClientTool(entry, drive, ledger));
          drive.answeredBy.set(entry.name, 'caller');
        }
        const asks = evaluateToolPermission(agent, 'ask_user').enabled && reserve('ask_user');
        if (asks) drive.answeredBy.set('ask_user', 'user');
        const callables = taken.has('task') ? [] : await resolveCallables(drive, agent, builtins);
        if (callables.length) {
          // Append is always asynchronous and needs the native output reader.
          const output = !taken.has('task_output') && evaluateToolPermission(agent, 'task_output').enabled;
          for (const tool of createTaskTools(H, drive, agent, callables)) {
            const name = tool.def.name;
            if (name === 'task_append' && !output) continue;
            if (evaluateToolPermission(agent, name).enabled && reserve(name)) own.push(gate(tool, drive, ledger));
          }
        }
        const mcp = await mcpTools({ drive, agent, networking });
        drive.mcpServerOf = new Map([...mcp.serverOf].filter(([name]) => reserve(name)));
        if (evaluateToolPermission(agent, 'todowrite').enabled && reserve('todowrite')) {
          own.push(gate(todoTool(H), drive, ledger));
        }
        const search = evaluateToolPermission(agent, 'tool_search');
        const mcpOnly = drive.mcpServerOf.size > 0 && !agent.tools.some((t) => t.type === 'agent_toolset_20260401');
        drive.searchPermission = mcpOnly ? 'allow' : search.enabled ? search.perm : 'deny';
        if (drive.searchPermission === 'deny' || (!mcpOnly && !evaluateToolPermission(agent, 'mcp_invoke').enabled)) {
          for (const tool of mcp.tools) tool.def.loading = 'default';
        }
        return {
          tools: {
            nativeTools: own,
            // The core may defer these entries. Both routes bind the same gated tool.
            mcpEntries: mcp.tools
              .filter((tool) => drive.mcpServerOf.has(tool.def.name))
              .map((tool) => ({
                tool: gate(tool, drive, ledger),
                source: tool.source,
                serverName: drive.mcpServerOf.get(tool.def.name),
              })),
            threadGoalTools: [],
            cuRuntimeAvailable: false,
            // The core's own task authority for a host without its desktop profile.
            catalog: { delegationAuthority: !isChild(drive) },
            ...(records.length > 0 ? { readSkill: reader.readSkill } : {}),
            ...(asks ? { questions: createQuestions(drive, ledger) } : {}),
          },
        };
      },
    },
    safety: {
      check: async () => ({ kind: 'pass' }),
    },
    accounting: {
      resolveTurnUsageRecorder: () => createTurnUsageRecorder(drive),
      resolveLlmRetry: () => ({ ...llmRetry(drive), requestLifecycle: createRequestLifecycle(drive) }),
    },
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

