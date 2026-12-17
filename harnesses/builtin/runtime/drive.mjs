import { randomUUID } from 'node:crypto';
import { OwnershipLostError } from './errors.mjs';

export const SANDBOX_EVENTS_DIR = '/mnt/session/events';
export const DEFAULT_SYSTEM_PROMPT =
  'You are an autonomous agent working inside a Linux sandbox. Use the tools to inspect, edit and run things until the task is done, and verify the result before you stop.';

const SANDBOX_TOOL_SCHEMAS = {
  bash: {
    name: 'bash',
    description: 'Execute a shell command in the sandbox workspace.',
    input_schema: {
      type: 'object',
      properties: {
        command: { type: 'string', description: 'Shell command to run' },
        timeout: { type: 'number', description: 'Optional timeout in milliseconds' },
      },
      required: ['command'],
    },
  },
  read: {
    name: 'read',
    description: 'Read a file from the sandbox workspace.',
    input_schema: {
      type: 'object',
      properties: {
        path: { type: 'string', description: 'File path' },
        file_path: { type: 'string', description: 'File path alias' },
        offset: { type: 'number', description: '1-based starting line' },
        limit: { type: 'number', description: 'Max lines to read' },
      },
    },
  },
  write: {
    name: 'write',
    description: 'Write content to a file in the sandbox workspace.',
    input_schema: {
      type: 'object',
      properties: {
        path: { type: 'string' },
        file_path: { type: 'string' },
        content: { type: 'string' },
      },
      required: ['content'],
    },
  },
  edit: {
    name: 'edit',
    description: 'Replace old_string with new_string in a file.',
    input_schema: {
      type: 'object',
      properties: {
        path: { type: 'string' },
        file_path: { type: 'string' },
        old_string: { type: 'string' },
        new_string: { type: 'string' },
        replace_all: { type: 'boolean' },
      },
      required: ['old_string', 'new_string'],
    },
  },
  glob: {
    name: 'glob',
    description: 'Find files matching a glob pattern inside the workspace.',
    input_schema: {
      type: 'object',
      properties: {
        pattern: { type: 'string' },
        path: { type: 'string' },
      },
      required: ['pattern'],
    },
  },
  grep: {
    name: 'grep',
    description: 'Search file contents with a regular expression inside the workspace.',
    input_schema: {
      type: 'object',
      properties: {
        pattern: { type: 'string' },
        path: { type: 'string' },
        glob: { type: 'string' },
        case_insensitive: { type: 'boolean' },
      },
      required: ['pattern'],
    },
  },
  web_fetch: {
    name: 'web_fetch',
    description: 'Fetch content from an HTTP/HTTPS URL subject to session network policy.',
    input_schema: {
      type: 'object',
      properties: {
        url: { type: 'string' },
        max_bytes: { type: 'number' },
      },
      required: ['url'],
    },
  },
  ask_user: {
    name: 'ask_user',
    description: 'Ask the user a structured multi-step question or wait for confirmation.',
    input_schema: {
      type: 'object',
      properties: {
        async: { type: 'boolean' },
        steps: { type: 'array', items: { type: 'object' } },
      },
    },
  },
};

export function sandboxEventsPrompt(dir = SANDBOX_EVENTS_DIR) {
  return `Session event logs may be inspected under ${dir}/<thread_id>.jsonl.`;
}

function normalizeAgentRef(ref) {
  if (!ref) return null;
  if (typeof ref === 'string') return { type: 'agent', id: ref };
  if (typeof ref === 'object' && ref.id) {
    return { type: 'agent', id: ref.id, ...(ref.version !== undefined ? { version: ref.version } : {}) };
  }
  return null;
}

export async function resolveSubagents(agents, sessionAgent) {
  const rawList = sessionAgent?.multiagent?.agents || sessionAgent?.subagents || sessionAgent?.predefined_agents;
  if (!Array.isArray(rawList) || rawList.length === 0) return undefined;
  const resolved = [];
  for (const item of rawList) {
    if (typeof item === 'string' || (item && item.id && !item.model)) {
      const ref = normalizeAgentRef(item);
      if (ref && agents?.getAgent) {
        const snap = await agents.getAgent(ref);
        if (snap) resolved.push(snap);
      }
    } else if (item && typeof item === 'object') {
      resolved.push(item);
    }
  }
  return resolved.length > 0 ? resolved : undefined;
}

export async function threadAgent(agents, log, ref) {
  if (!log || !ref) return undefined;
  const rows = await log.read(ref, { types: ['session.thread_created'], limit: 5 });
  const ev = Array.isArray(rows) ? rows.find((r) => r?.type === 'session.thread_created') : null;
  const agentRef = normalizeAgentRef(ev?.body?.agent);
  if (!agentRef || !agents?.getAgent) return undefined;
  return agents.getAgent(agentRef);
}

function hydrateMessages(records) {
  const msgs = [];
  const pushUser = (blocks) => {
    const arr = Array.isArray(blocks) ? blocks : [{ type: 'text', text: String(blocks ?? '') }];
    if (arr.length === 0) return;
    const prev = msgs.at(-1);
    if (prev && prev.role === 'user' && Array.isArray(prev.content)) {
      prev.content.push(...arr);
    } else {
      msgs.push({ role: 'user', content: [...arr] });
    }
  };
  const pushAssistant = (blocks) => {
    const clean = [];
    for (const b of Array.isArray(blocks) ? blocks : []) {
      if (!b || !b.type) continue;
      if (b.type === 'redacted') continue;
      if (b.type === 'toolCall') {
        clean.push({ type: 'tool_use', id: b.id, name: b.name, input: b.arguments ?? {} });
        continue;
      }
      clean.push(b);
    }
    if (clean.length > 0) {
      msgs.push({ role: 'assistant', content: clean });
    }
  };

  for (const item of Array.isArray(records) ? records : []) {
    const m = item?.record?.message;
    if (!m) continue;
    if (m.role === 'user') {
      pushUser(m.content);
    } else if (m.role === 'assistant') {
      pushAssistant(m.content);
    } else if (m.role === 'toolResult') {
      let trContent = m.content ?? '';
      if (Array.isArray(trContent)) {
        const allText = trContent.every((b) => b && b.type === 'text' && typeof b.text === 'string');
        if (allText) {
          trContent = trContent.map((b) => b.text).join('\n');
        }
      } else if (typeof trContent !== 'string') {
        trContent = JSON.stringify(trContent);
      }
      pushUser([{
        type: 'tool_result',
        tool_use_id: m.toolCallId,
        content: trContent,
        ...(m.isError ? { is_error: true } : {}),
      }]);
    }
  }
  return msgs;
}

function toolResultRecord(toolUseId, name, resultObj, nowMs) {
  const content = Array.isArray(resultObj?.content)
    ? resultObj.content
    : [{ type: 'text', text: typeof resultObj === 'string' ? resultObj : JSON.stringify(resultObj ?? '') }];
  return {
    message_id: `msg-tr-${toolUseId}-${randomUUID().slice(0, 6)}`,
    turn_id: `turn_${randomUUID().slice(0, 8)}`,
    message: {
      role: 'toolResult',
      toolCallId: toolUseId,
      toolName: name,
      content,
      isError: Boolean(resultObj?.is_error || resultObj?.isError),
      timestamp: nowMs,
    },
  };
}

function extractUserInputRecord(inEv) {
  // A system.message (such as the notice that the sandbox was rebuilt) carries `text`.
  let content = inEv?.body?.content ?? inEv?.body?.text;
  if (!Array.isArray(content) && typeof content === 'string') {
    content = [{ type: 'text', text: content }];
  }
  if (!Array.isArray(content)) {
    content = [{ type: 'text', text: '' }];
  }
  return {
    input_event_id: `sevt_${inEv.seq}`,
    record: {
      message_id: `msg-user-${inEv.seq}`,
      turn_id: `turn_in_${inEv.seq}`,
      message: {
        role: 'user',
        content,
        timestamp: inEv.createdAt || Date.now(),
      },
    },
  };
}

function getAgentWebFetchAllowedDomains(agent) {
  const tools = Array.isArray(agent?.tools) ? agent.tools : [];
  for (const t of tools) {
    if (t?.type !== 'agent_toolset_20260401' || !Array.isArray(t.configs)) continue;
    for (const c of t.configs) {
      if (c?.name === 'web_fetch' && Array.isArray(c.allowed_domains)) {
        return c.allowed_domains.filter((h) => typeof h === 'string' && h.trim() !== '');
      }
    }
  }
  return undefined;
}

// What a toolset entry says of one of its tools: whether the agent has it, and whether a
// call to it runs at once, waits for the user to confirm it, or is refused. unstated is
// what a call does where the entry states no permission policy for the tool.
function toolsetPermission(toolset, name, unstated) {
  // Without the entry the agent has none of the toolset's tools.
  if (!toolset) return { enabled: false, perm: 'deny' };
  let defaultPerm = unstated;
  const defaultEnabled = toolset.default_config?.enabled !== false;
  const pType = toolset.default_config?.permission_policy?.type;
  if (pType === 'always_ask') defaultPerm = 'ask';
  else if (pType === 'always_allow') defaultPerm = 'allow';

  const cfg = Array.isArray(toolset.configs) ? toolset.configs.find((c) => c?.name === name) : undefined;
  if (cfg) {
    if (cfg.enabled === false) return { enabled: false, perm: 'deny' };
    const cPerm = cfg.permission_policy?.type;
    if (cPerm === 'always_ask') return { enabled: true, perm: 'ask' };
    if (cPerm === 'always_allow') return { enabled: true, perm: 'allow' };
    return { enabled: cfg.enabled !== undefined ? Boolean(cfg.enabled) : defaultEnabled, perm: defaultPerm };
  }
  return { enabled: defaultEnabled, perm: defaultPerm };
}

function agentTools(agent) {
  return Array.isArray(agent?.tools) ? agent.tools : [];
}

// The built-in tools come with the agent_toolset_20260401 entry, and run at once unless
// it says to ask.
function evaluateToolPermission(agent, name) {
  return toolsetPermission(agentTools(agent).find((t) => t?.type === 'agent_toolset_20260401'), name, 'allow');
}

// An MCP server's tools come with the mcp_toolset entry that names the server, and wait
// for the user unless it says to allow them.
function evaluateMcpToolPermission(agent, serverName, name) {
  return toolsetPermission(agentTools(agent).find((t) => t?.type === 'mcp_toolset' && t.mcp_server_name === serverName), name, 'ask');
}

function buildToolSet(agent, { hasWebFetch, mcpTools, subagents }) {
  const defs = [];
  const customMap = new Map();
  const mcpMap = new Map();
  const toolsCfg = Array.isArray(agent?.tools) ? agent.tools : [];

  for (const builtinName of ['bash', 'read', 'write', 'edit', 'glob', 'grep']) {
    if (evaluateToolPermission(agent, builtinName).enabled) {
      defs.push(SANDBOX_TOOL_SCHEMAS[builtinName]);
    }
  }
  if (hasWebFetch && evaluateToolPermission(agent, 'web_fetch').enabled) {
    defs.push(SANDBOX_TOOL_SCHEMAS.web_fetch);
  }
  if (evaluateToolPermission(agent, 'ask_user').enabled) {
    defs.push(SANDBOX_TOOL_SCHEMAS.ask_user);
  }

  for (const t of toolsCfg) {
    if (t?.type === 'custom' && t.name) {
      customMap.set(t.name, t);
      defs.push({
        name: t.name,
        description: t.description || '',
        input_schema: t.input_schema || { type: 'object', properties: {} },
      });
    }
  }
  for (const mt of mcpTools || []) {
    mcpMap.set(mt.tool.name, mt);
    defs.push({
      name: mt.tool.name,
      description: mt.tool.description || `MCP tool ${mt.tool.name}`,
      input_schema: mt.tool.inputSchema || { type: 'object', properties: {} },
    });
  }
  if (Array.isArray(subagents) && subagents.length > 0) {
    defs.push({
      name: 'task',
      description: 'Spawn or message a specialized subagent thread.',
      input_schema: {
        type: 'object',
        properties: {
          agent_name: { type: 'string' },
          description: { type: 'string' },
          prompt: { type: 'string' },
        },
        required: ['prompt'],
      },
    });
  }
  return { defs, customMap, mcpMap };
}

async function resolveSkillPromptBlock(skillsRegistry, agent) {
  if (!skillsRegistry?.getSkills || !Array.isArray(agent?.skills) || agent.skills.length === 0) {
    return '';
  }
  const refs = agent.skills.map((s) => ({
    name: s.name || s.skill_id,
    ...(s.version !== undefined ? { version: String(s.version) } : {}),
  })).filter((r) => r.name);
  if (refs.length === 0) return '';
  const recs = await skillsRegistry.getSkills(refs).catch(() => []);
  if (!Array.isArray(recs) || recs.length === 0) return '';
  const chunks = recs.map((r) => {
    const md = r.skill_md ?? r.skillMd ?? '';
    return `<skill name="${r.name}" version="${r.version ?? ''}">\n${r.description ? `${r.description}\n` : ''}${md}\n</skill>`;
  });
  return `\n\n<available-skills>\n${chunks.join('\n')}\n</available-skills>`;
}

export async function driveSession(options) {
  const {
    ports,
    writer,
    llm: llmFactory,
    holdMs = 30_000,
    resultTimeoutMs = 120_000,
    host,
    run,
    eventsDir = SANDBOX_EVENTS_DIR,
    signal,
  } = options;

  const { log, agents, previews } = ports;
  const ref = writer.ref;
  const checkAbort = () => {
    if (signal?.aborted) {
      throw signal.reason instanceof Error ? signal.reason : new OwnershipLostError(ref, 'drive aborted');
    }
  };

  checkAbort();
  const preStartHead = await log.events.head(ref).catch(() => null);
  let lastClosureSeq = preStartHead?.settledSeq ?? 0;
  const recentTail = await log.read(ref, { order: 'desc', limit: 20 }).catch(() => []);
  if (Array.isArray(recentTail)) {
    for (const ev of recentTail) {
      if ((ev?.type === 'session.status_idle' && ev?.body?.in_place !== true) || ev?.type === 'session.status_yielded') {
        if ((ev.seq ?? 0) > lastClosureSeq) lastClosureSeq = ev.seq;
        break;
      }
    }
  }
  const entryInterruptSeq = lastClosureSeq;
  const agent = await agents?.getSessionAgent?.(ref.sessionId);
  const model = llmFactory(agent);
  const skillBlock = await resolveSkillPromptBlock(host?.skills?.registry, agent);
  let systemPrompt = (agent?.system || DEFAULT_SYSTEM_PROMPT);
  if (eventsDir !== false) {
    systemPrompt += `\n\n${sandboxEventsPrompt(eventsDir)}`;
  }
  if (skillBlock) {
    systemPrompt += skillBlock;
  }

  // The MCP tools the agent has: those of the servers an mcp_toolset entry names, less the
  // ones that entry turns off.
  const mcpTools = [];
  if (host?.mcp?.pool && Array.isArray(agent?.mcp_servers)) {
    for (const srv of agent.mcp_servers) {
      if (!agentTools(agent).some((t) => t?.type === 'mcp_toolset' && t.mcp_server_name === srv.name)) {
        continue;
      }
      const creds = await host.mcp.credentials?.(srv).catch(() => undefined);
      const list = await host.mcp.pool.listTools(srv, creds?.headers, signal).catch(() => []);
      for (const tool of list) {
        if (evaluateMcpToolPermission(agent, srv.name, tool.name).enabled) {
          mcpTools.push({ server: srv, tool });
        }
      }
    }
  }
  const callMcpTool = async (server, name, input) => {
    try {
      const creds = await host.mcp.credentials?.(server).catch(() => undefined);
      const rawCall = await host.mcp.pool.callTool(server, name, input, creds?.headers, signal);
      return {
        content: Array.isArray(rawCall?.content)
          ? rawCall.content
          : [{ type: 'text', text: typeof rawCall === 'string' ? rawCall : JSON.stringify(rawCall ?? {}) }],
        is_error: Boolean(rawCall?.isError),
      };
    } catch (err) {
      return { content: [{ type: 'text', text: `mcp error: ${err?.message || String(err)}` }], is_error: true };
    }
  };

  const { defs: toolDefs, customMap, mcpMap } = buildToolSet(agent, {
    hasWebFetch: Boolean(host?.webTools?.enabled),
    mcpTools,
    subagents: run?.subagents,
  });

  // Subscribe doorbell early so mid-turn interrupts or sandbox results never miss notifications.
  let interruptRequested = false;
  const notifyWaiters = new Set();
  const wakeAll = () => {
    for (const fn of [...notifyWaiters]) fn();
  };
  const unsubBell = log.doorbell?.subscribe((ring) => {
    if (!ring?.sessionId || (ring.sessionId === ref.sessionId && (!ring.threadId || ring.threadId === ref.threadId))) {
      if (Array.isArray(ring?.types) && ring.types.includes('user.interrupt')) {
        interruptRequested = true;
      }
      wakeAll();
    }
  });

  const awaitDoorbellOrTimeout = (ms, abortSig) => new Promise((resolve) => {
    if (ms <= 0 || abortSig?.aborted) {
      resolve();
      return;
    }
    let done = false;
    const finish = () => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      notifyWaiters.delete(onWake);
      abortSig?.removeEventListener('abort', finish);
      resolve();
    };
    const onWake = () => finish();
    const timer = setTimeout(finish, ms);
    notifyWaiters.add(onWake);
    abortSig?.addEventListener('abort', finish, { once: true });
  });

  const consumePendingInputs = async () => {
    const unconsumed = await log.unconsumedInputs(ref);
    if (!Array.isArray(unconsumed) || unconsumed.length === 0) return { sawInterrupt: false, count: 0 };
    const batch = [];
    let sawInterrupt = false;
    for (const ev of unconsumed) {
      if (ev.type === 'user.interrupt') {
        sawInterrupt = true;
        batch.push({
          type: 'user.interrupt',
          affects: '',
          dedupeKey: `use:${ref.threadId}:sevt_${ev.seq}`,
          body: { input_event_id: `sevt_${ev.seq}`, record: { message_id: `msg-int-${ev.seq}`, turn_id: `turn_int_${ev.seq}`, message: { role: 'user', content: [] } } },
        });
        continue;
      }
      batch.push({
        type: ev.type,
        affects: 'context',
        dedupeKey: `use:${ref.threadId}:sevt_${ev.seq}`,
        body: extractUserInputRecord(ev),
      });
    }
    if (batch.length > 0) {
      await writer.append(batch, {});
    }
    return { sawInterrupt, count: batch.length };
  };

  try {
    checkAbort();

    // Reconcile any unresolved toolCall blocks in context (custom tool answers, confirmations, sandbox results/timeouts).
    const entryCtx = await log.context(ref);
    const entryRecords = Array.isArray(entryCtx?.records) ? entryCtx.records : [];
    const settledCallIds = new Set();
    const openContextCalls = [];
    for (const item of entryRecords) {
      const m = item?.record?.message;
      if (!m) continue;
      if (m.role === 'toolResult' && m.toolCallId) {
        settledCallIds.add(m.toolCallId);
      } else if (m.role === 'assistant' && Array.isArray(m.content)) {
        for (const b of m.content) {
          if (b?.type === 'toolCall' && b.id) {
            openContextCalls.push({ id: b.id, name: b.name || 'tool', seq: item.seq ?? 0 });
          }
        }
      }
    }
    const unresolvedCalls = openContextCalls.filter((c) => !settledCallIds.has(c.id));
    if (unresolvedCalls.length > 0) {
      const deadline = Date.now() + Math.max(0, holdMs);
      const minCallSeq = unresolvedCalls.reduce((min, c) => (c.seq > 0 && (min === 0 || c.seq < min) ? c.seq : min), 0);
      const pendingIn = await log.unconsumedInputs(ref).catch(() => []);
      const interruptRows = await log.read(ref, { types: ['user.interrupt'], afterSeq: minCallSeq }).catch(() => []);
      const hasInterruptAfterCall = Array.isArray(interruptRows) && interruptRows.length > 0;
      const hasSupersedingInput = Array.isArray(pendingIn) && pendingIn.length > 0;
      const waitingRequiresAction = [];
      const settledInUnresolved = new Set();

      for (const call of unresolvedCalls) {
        const nowMs = await log.events.now().catch(() => Date.now());
        const useEv = await log.toolUse?.(ref.sessionId, call.id).catch(() => null);
        const existingRes = await log.getToolResult?.(ref.sessionId, call.id).catch(() => null);
        if (existingRes?.result !== undefined) {
          let evType = 'agent.tool_result';
          const bodyObj = { record: toolResultRecord(call.id, call.name, existingRes.result, nowMs) };
          if (useEv?.type === 'agent.custom_tool_use') {
            evType = 'user.custom_tool_result';
            const resEv = await log.events.byDedupe?.(ref.sessionId, `res:${call.id}`).catch(() => null);
            if (resEv?.seq && resEv?.type === 'user.custom_tool_result') {
              bodyObj.input_event_id = `sevt_${resEv.seq}`;
            } else {
              const cst = await log.events.byDedupe?.(ref.sessionId, `cst:${ref.threadId}:${call.id}`).catch(() => null);
              if (cst?.seq) bodyObj.input_event_id = `sevt_${cst.seq}`;
            }
          } else if (useEv?.type === 'agent.mcp_tool_use') {
            evType = 'agent.mcp_tool_result';
          }
          await writer.append([{
            type: evType,
            affects: 'context',
            toolUseId: call.id,
            body: bodyObj,
          }], {});
          settledInUnresolved.add(call.id);
          continue;
        }
        const isMcp = useEv?.type === 'agent.mcp_tool_use';
        const resultType = isMcp ? 'agent.mcp_tool_result' : 'agent.tool_result';
        let tw = await log.toolWait(ref, call.id).catch(() => null);
        if (tw?.denied) {
          await writer.append([{
            type: resultType,
            affects: 'context',
            toolUseId: call.id,
            body: {
              record: toolResultRecord(call.id, call.name, {
                content: [{ type: 'text', text: 'Tool execution denied by user.' }],
                is_error: true,
              }, nowMs),
            },
          }], {});
          settledInUnresolved.add(call.id);
          continue;
        }
        // An MCP call the user was asked about and allowed runs now. The harness makes the
        // call itself; a sandbox call is released to the sandbox by the same confirmation.
        if (isMcp && useEv.body?.evaluated_permission === 'ask' && tw?.released && !hasInterruptAfterCall) {
          const offered = mcpMap.get(call.name);
          const mcpRes = offered
            ? await callMcpTool(offered.server, call.name, useEv.body.input ?? {})
            : { content: [{ type: 'text', text: `This agent has no tool named ${JSON.stringify(call.name)}.` }], is_error: true };
          await writer.append([{
            type: resultType,
            affects: 'context',
            toolUseId: call.id,
            body: { record: toolResultRecord(call.id, call.name, mcpRes, nowMs) },
          }], {});
          settledInUnresolved.add(call.id);
          continue;
        }
        if (tw?.sandbox) {
          if (!tw.released) {
            if (!hasInterruptAfterCall && !hasSupersedingInput) {
              waitingRequiresAction.push(call.id);
              continue;
            }
            const doneMs = await log.events.now().catch(() => Date.now());
            const reasonText = hasInterruptAfterCall ? 'Tool confirmation interrupted by user.' : 'Tool confirmation superseded by user input.';
            await writer.append([{
              type: 'agent.tool_result',
              affects: 'context',
              toolUseId: call.id,
              body: {
                record: toolResultRecord(call.id, call.name, {
                  content: [{ type: 'text', text: reasonText }],
                  is_error: true,
                }, doneMs),
              },
            }], {});
            settledInUnresolved.add(call.id);
            continue;
          }
          while (tw && !tw.result && !tw.denied && tw.released && (tw.remainingMs === undefined || tw.remainingMs > 0) && Date.now() < deadline) {
            checkAbort();
            const intCheck = await log.read(ref, { types: ['user.interrupt'], afterSeq: minCallSeq }).catch(() => []);
            if (Array.isArray(intCheck) && intCheck.length > 0) {
              const intMs = await log.events.now().catch(() => Date.now());
              for (const remCall of unresolvedCalls) {
                if (settledInUnresolved.has(remCall.id)) continue;
                const remTw = await log.toolWait(ref, remCall.id).catch(() => null);
                if (remTw?.result || remTw?.denied) continue;
                const intRes = {
                  content: [{ type: 'text', text: 'Tool call interrupted by user.' }],
                  isError: true,
                  is_error: true,
                };
                if (remTw?.sandbox) {
                  await writer.putToolResult(remCall.id, intRes).catch(() => {});
                }
                await writer.append([{
                  type: 'agent.tool_result',
                  affects: 'context',
                  toolUseId: remCall.id,
                  body: { record: toolResultRecord(remCall.id, remCall.name, intRes, intMs) },
                }], {});
              }
              await consumePendingInputs();
              await writer.append([{ type: 'session.status_idle', affects: '', body: { stop_reason: { type: 'interrupted' } } }], {});
              return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null, results: [] };
            }
            const rem = Math.max(50, Math.min(500, deadline - Date.now()));
            await awaitDoorbellOrTimeout(rem, signal);
            tw = await log.toolWait(ref, call.id);
          }
          checkAbort();
          if (tw?.result) {
            const doneMs = await log.events.now().catch(() => Date.now());
            await writer.append([{
              type: 'agent.tool_result',
              affects: 'context',
              toolUseId: call.id,
              body: { record: toolResultRecord(call.id, tw.name || call.name, tw.result.result, doneMs) },
            }], {});
            settledInUnresolved.add(call.id);
          } else if (tw && !tw.denied && tw.released) {
            if (typeof tw.remainingMs === 'number' && tw.remainingMs <= 0) {
              const timeoutRes = {
                content: [{ type: 'text', text: `Tool call timed out after ${tw.timeoutMs || resultTimeoutMs}ms.` }],
                isError: true,
                is_error: true,
              };
              await writer.putToolResult(call.id, timeoutRes).catch(() => {});
              const doneMs = await log.events.now().catch(() => Date.now());
              await writer.append([{
                type: 'agent.tool_result',
                affects: 'context',
                toolUseId: call.id,
                body: { record: toolResultRecord(call.id, tw.name || call.name, timeoutRes, doneMs) },
              }], {});
              settledInUnresolved.add(call.id);
              continue;
            }
            const wakeNow = await log.events.now();
            const remMs = typeof tw.remainingMs === 'number' ? tw.remainingMs : resultTimeoutMs;
            const wakeAt = wakeNow + Math.max(250, Math.min(remMs, resultTimeoutMs));
            await writer.append([{ type: 'session.status_yielded', affects: '', body: { wake_at: wakeAt } }], {});
            return { closed: false, yielded: true, waitingSandbox: true, wakeAt, results: [] };
          }
        } else if (hasInterruptAfterCall || hasSupersedingInput) {
          const doneMs = await log.events.now().catch(() => Date.now());
          const reasonText = hasInterruptAfterCall ? 'Tool call interrupted by user.' : 'Tool call superseded by user input.';
          await writer.append([{
            type: resultType,
            affects: 'context',
            toolUseId: call.id,
            body: {
              record: toolResultRecord(call.id, call.name, {
                content: [{ type: 'text', text: reasonText }],
                is_error: true,
              }, doneMs),
            },
          }], {});
          settledInUnresolved.add(call.id);
          continue;
        } else {
          waitingRequiresAction.push(call.id);
        }
      }
      if (hasInterruptAfterCall) {
        await consumePendingInputs();
        await writer.append([{ type: 'session.status_idle', affects: '', body: { stop_reason: { type: 'interrupted' } } }], {});
        return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null, results: [] };
      }
      if (waitingRequiresAction.length > 0 && !hasSupersedingInput) {
        return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null, results: [] };
      }
    }

    let afterInterruptSeq = entryInterruptSeq;

    const initInputs = await consumePendingInputs();
    if (initInputs.sawInterrupt) {
      await writer.append([{ type: 'session.status_idle', affects: '', body: { stop_reason: { type: 'interrupted' } } }], {});
      return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null, results: [] };
    }

    await writer.append([{ type: 'session.status_running', affects: '', body: {} }], {});
    const results = [];
    for (let step = 0; step < 64; step += 1) {
      checkAbort();

      // Poll user.interrupts explicitly when woken by doorbell or before calling model.
      const checkInterrupts = async () => {
        if (signal?.aborted) return false;
        const rows = await log.read(ref, { types: ['user.interrupt'], afterSeq: afterInterruptSeq });
        return Array.isArray(rows) && rows.length > 0;
      };
      if (await checkInterrupts()) {
        await consumePendingInputs();
        await writer.append([{ type: 'session.status_idle', affects: '', body: { stop_reason: { type: 'interrupted' } } }], {});
        return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null, results };
      }

      // Input that arrived while tools ran (a user message, or the notice that the sandbox
      // was rebuilt) joins this model call instead of costing a turn of its own afterwards.
      if (step > 0) {
        const mid = await consumePendingInputs();
        if (mid.sawInterrupt) {
          await writer.append([{ type: 'session.status_idle', affects: '', body: { stop_reason: { type: 'interrupted' } } }], {});
          return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null, results };
        }
      }

      const ctxHead = await log.context(ref);
      const messages = hydrateMessages(ctxHead?.records);
      const msgId = `msg_${randomUUID().slice(0, 12)}`;
      const turnId = `turn_${randomUUID().slice(0, 12)}`;
      const spanId = `mr_${randomUUID().slice(0, 12)}`;

      await writer.append([{
        type: 'span.model_request_start',
        affects: '',
        body: { model_request_id: spanId, model: model.model },
      }], {});

      const llmAc = new AbortController();
      const onParentAbort = () => llmAc.abort(signal?.reason ?? new OwnershipLostError(ref, 'aborted'));
      signal?.addEventListener('abort', onParentAbort, { once: true });

      // Watch for runtime user.interrupt while LLM streams.
      let watchStop = false;
      const interruptWatcher = (async () => {
        while (!watchStop && !llmAc.signal.aborted && !signal?.aborted) {
          if (interruptRequested) {
            interruptRequested = false;
            try {
              const hit = await checkInterrupts();
              if (hit) {
                llmAc.abort(new Error('user.interrupt'));
                return;
              }
            } catch (err) {
              if (err?.name === 'OwnershipLostError' || signal?.aborted) {
                llmAc.abort(err);
                return;
              }
            }
          }
          await awaitDoorbellOrTimeout(250, llmAc.signal);
        }
      })();

      let previewStarted = false;
      const startedIndexes = new Set();
      let llmResp;
      try {
        llmResp = await model.request(
          { system: systemPrompt, messages, tools: toolDefs, signal: llmAc.signal },
          {
            onThinkingDelta(delta, idx = 0) {
              if (!previews) return;
              const batch = [];
              if (!previewStarted) {
                previewStarted = true;
                batch.push({ type: 'start', msg_id: msgId });
              }
              if (!startedIndexes.has(`t:${idx}`)) {
                startedIndexes.add(`t:${idx}`);
                batch.push({ type: 'thinking_start', msg_id: msgId, index: idx });
              }
              batch.push({ type: 'thinking_delta', msg_id: msgId, index: idx, delta });
              void previews.append(ref.sessionId, batch).catch(() => {});
            },
            onTextDelta(delta, idx = 0) {
              if (!previews) return;
              const batch = [];
              if (!previewStarted) {
                previewStarted = true;
                batch.push({ type: 'start', msg_id: msgId });
              }
              if (!startedIndexes.has(`m:${idx}`)) {
                startedIndexes.add(`m:${idx}`);
                batch.push({ type: 'text_start', msg_id: msgId, index: idx });
              }
              batch.push({ type: 'text_delta', msg_id: msgId, index: idx, delta });
              void previews.append(ref.sessionId, batch).catch(() => {});
            },
          },
        );
      } catch (err) {
        watchStop = true;
        wakeAll();
        await interruptWatcher.catch(() => {});
        signal?.removeEventListener('abort', onParentAbort);

        checkAbort();
        if (err?.message === 'user.interrupt' || await checkInterrupts()) {
          await consumePendingInputs();
          await writer.append([{ type: 'session.status_idle', affects: '', body: { stop_reason: { type: 'interrupted' } } }], {});
          return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null, results };
        }
        // Deterministic 4xx settles immediately with retries_exhausted; transient 5xx lets Runner retry.
        if (err && err.retryable === false && err.statusCode && err.statusCode >= 400 && err.statusCode < 500) {
          await writer.append([
            {
              type: 'session.error',
              affects: '',
              body: {
                error: {
                  type: 'invalid_request_error',
                  message: err.message,
                  retry_status: { type: 'exhausted' },
                },
              },
            },
            {
              type: 'session.status_idle',
              affects: '',
              body: { stop_reason: { type: 'retries_exhausted' } },
            },
          ], {});
          return { closed: true, yielded: false, waitingSandbox: false, exhausted: true, wakeAt: null, results };
        }
        return {
          closed: false,
          yielded: false,
          waitingSandbox: false,
          wakeAt: null,
          retryAfterMs: 250,
          error: err?.message || String(err),
          results,
        };
      }

      watchStop = true;
      wakeAll();
      await interruptWatcher.catch(() => {});
      signal?.removeEventListener('abort', onParentAbort);

      if (previewStarted && previews) {
        await previews.append(ref.sessionId, [{ type: 'done', msg_id: msgId }]).catch(() => {});
      }

      checkAbort();
      const assistantBlocks = Array.isArray(llmResp?.content) ? llmResp.content : [];
      const storedAssistantBlocks = assistantBlocks.map((b) => {
        if (b?.type === 'tool_use') {
          return { type: 'toolCall', id: b.id, name: b.name, arguments: b.input ?? {} };
        }
        return b;
      });
      const assistantEvents = [
        {
          type: 'span.model_request_end',
          affects: '',
          body: {
            model_request_id: spanId,
            model: llmResp?.model || model.model,
            model_usage: llmResp?.usage || {},
            stop_reason: llmResp?.stopReason || 'end_turn',
          },
        },
      ];
      if (assistantBlocks.length > 0) {
        assistantEvents.push({
          type: 'agent.message',
          affects: 'context',
          body: {
            msg_id: msgId,
            record: {
              message_id: msgId,
              turn_id: turnId,
              message: {
                role: 'assistant',
                content: storedAssistantBlocks,
              },
            },
          },
        });
      }
      await writer.append(assistantEvents, {});

      const toolCalls = assistantBlocks.filter((b) => b?.type === 'tool_use');
      if (toolCalls.length === 0) {
        // Mid-turn steering: absorb any newly arrived user.message before closing turn.
        const steered = await consumePendingInputs();
        if (steered.sawInterrupt) {
          await writer.append([{ type: 'session.status_idle', affects: '', body: { stop_reason: { type: 'interrupted' } } }], {});
          return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null, results };
        }
        if (steered.count > 0) {
          continue;
        }
        await writer.append([{
          type: 'session.status_idle',
          affects: '',
          body: { stop_reason: { type: 'end_turn' } },
        }], {});
        results.push({ status: 'returned', closed: true });
        return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null, results };
      }

      // Execute/dispatch ALL requested tool calls cleanly before any requires_action pause.
      const pendingSandboxCalls = [];
      const requiresActionIds = [];
      const agentWfAllowed = getAgentWebFetchAllowedDomains(agent);

      for (const tc of toolCalls) {
        checkAbort();
        const tId = tc.id || `tu_${randomUUID().slice(0, 10)}`;
        const tName = tc.name;
        const tInput = tc.input ?? {};
        const nowMs = await log.events.now().catch(() => Date.now());

        // The model can name a tool it was not offered. The agent does not have it.
        if (!toolDefs.some((d) => d.name === tName)) {
          await writer.append([
            {
              type: 'agent.tool_use',
              affects: '',
              dedupeKey: `req:${tId}`,
              toolUseId: tId,
              body: { tool_use_id: tId, name: tName, tool_name: tName, input: tInput, evaluated_permission: 'deny' },
            },
            {
              type: 'agent.tool_result',
              affects: 'context',
              toolUseId: tId,
              body: {
                record: toolResultRecord(tId, tName, {
                  content: [{ type: 'text', text: `This agent has no tool named ${JSON.stringify(tName)}.` }],
                  is_error: true,
                }, nowMs),
              },
            },
          ], {});
          continue;
        }

        if (tName === 'ask_user' || customMap.has(tName)) {
          const isAsyncAsk = tName === 'ask_user' && tInput?.async === true;
          await writer.append([{
            type: 'agent.custom_tool_use',
            affects: '',
            dedupeKey: `req:${tId}`,
            toolUseId: tId,
            body: {
              tool_use_id: tId,
              name: tName,
              tool_name: tName,
              input: tInput,
              executor: isAsyncAsk ? 'loop' : 'client',
            },
          }], {});
          if (isAsyncAsk) {
            await writer.append([{
              type: 'agent.tool_result',
              affects: 'context',
              toolUseId: tId,
              body: {
                record: toolResultRecord(tId, tName, {
                  content: [{ type: 'text', text: 'ask_async_displayed' }],
                  is_error: false,
                }, nowMs),
              },
            }], {});
            continue;
          }
          requiresActionIds.push(tId);
          continue;
        }

        if (tName === 'web_fetch') {
          await writer.append([{
            type: 'agent.tool_use',
            affects: '',
            dedupeKey: `req:${tId}`,
            toolUseId: tId,
            body: {
              tool_use_id: tId,
              name: 'web_fetch',
              tool_name: 'web_fetch',
              input: tInput,
              evaluated_permission: 'allow',
            },
          }], {});
          let wfRes;
          try {
            const rawFetch = await host.webTools.fetch({
              url: tInput.url,
              domainPolicy: host.webTools.allowedDomains,
              allowedDomains: agentWfAllowed,
              maxBytes: tInput.max_bytes,
              signal,
            });
            wfRes = Array.isArray(rawFetch?.content)
              ? rawFetch
              : {
                  content: [{ type: 'text', text: typeof rawFetch === 'string' ? rawFetch : JSON.stringify(rawFetch ?? {}) }],
                  is_error: false,
                };
          } catch (err) {
            wfRes = { content: [{ type: 'text', text: `web_fetch failed: ${err?.message || String(err)}` }], is_error: true };
          }
          await writer.append([{
            type: 'agent.tool_result',
            affects: 'context',
            toolUseId: tId,
            body: { record: toolResultRecord(tId, 'web_fetch', wfRes, nowMs) },
          }], {});
          continue;
        }

        if (mcpMap.has(tName)) {
          const { server } = mcpMap.get(tName);
          const { perm } = evaluateMcpToolPermission(agent, server.name, tName);
          await writer.append([{
            type: 'agent.mcp_tool_use',
            affects: '',
            dedupeKey: `req:${tId}`,
            toolUseId: tId,
            body: {
              tool_use_id: tId,
              name: tName,
              tool_name: tName,
              mcp_server_name: server.name,
              input: tInput,
              evaluated_permission: perm,
            },
          }], {});
          // The call waits for the user's user.tool_confirmation, and runs when this thread
          // is next driven.
          if (perm === 'ask') {
            requiresActionIds.push(tId);
            continue;
          }
          const mcpRes = perm === 'deny'
            ? { content: [{ type: 'text', text: 'Permission denied by policy' }], is_error: true }
            : await callMcpTool(server, tName, tInput);
          await writer.append([{
            type: 'agent.mcp_tool_result',
            affects: 'context',
            toolUseId: tId,
            body: { record: toolResultRecord(tId, tName, mcpRes, nowMs) },
          }], {});
          continue;
        }

        if (tName === 'task') {
          const childThreadId = `sthr_${tId}`;
          const targetAgentName = String(tInput.agent_name || run?.subagents?.[0]?.name || 'subagent');
          const subSnap = (run?.subagents || []).find((a) => a.name === targetAgentName) || run?.subagents?.[0];
          const childRef = { sessionId: ref.sessionId, threadId: childThreadId };
          await writer.append([{
            type: 'agent.tool_use',
            affects: '',
            dedupeKey: `req:${tId}`,
            toolUseId: tId,
            body: { tool_use_id: tId, name: 'task', input: tInput, evaluated_permission: 'allow' },
          }], {});
          await log.createThread(childRef);
          if (subSnap) {
            await log.postEvent(childRef, {
              type: 'session.thread_created',
              dedupeKey: `thrc:${childThreadId}`,
              body: {
                parent_thread_id: ref.threadId,
                tool_use_id: tId,
                agent: subSnap,
              },
            });
          }
          await log.postMessage(childRef, tInput.prompt || tInput.task || '');
          await writer.append([{
            type: 'agent.tool_result',
            affects: 'context',
            toolUseId: tId,
            body: {
              record: toolResultRecord(tId, 'task', {
                content: [{ type: 'text', text: JSON.stringify({ thread_id: childThreadId, status: 'started' }) }],
                is_error: false,
              }, nowMs),
            },
          }], {});
          continue;
        }

        // Sandbox tool (bash/read/write/edit/glob/grep)
        const { perm } = evaluateToolPermission(agent, tName);
        await writer.requestTool({
          type: 'agent.tool_use',
          affects: '',
          toolUseId: tId,
          body: {
            tool_use_id: tId,
            name: tName,
            tool_name: tName,
            input: tInput,
            evaluated_permission: perm,
            dispatch: { kind: 'sandbox', result_timeout_ms: resultTimeoutMs },
          },
        });
        if (perm === 'deny') {
          const denyRes = {
            content: [{ type: 'text', text: 'Permission denied by policy' }],
            isError: true,
            is_error: true,
          };
          await writer.putToolResult(tId, denyRes);
          await writer.append([{
            type: 'agent.tool_result',
            affects: 'context',
            toolUseId: tId,
            body: { record: toolResultRecord(tId, tName, denyRes, nowMs) },
          }], {});
          continue;
        }
        if (perm === 'ask') {
          requiresActionIds.push(tId);
          continue;
        }
        pendingSandboxCalls.push({ id: tId, name: tName });
      }

      if (requiresActionIds.length > 0) {
        await writer.append([{
          type: 'session.status_idle',
          affects: '',
          body: { stop_reason: { type: 'requires_action', event_ids: requiresActionIds } },
        }], {});
        results.push({ status: 'returned', closed: true });
        return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null, results };
      }

      if (pendingSandboxCalls.length > 0) {
        const holdDeadline = Date.now() + Math.max(0, holdMs);
        const settledInLoop = new Set();
        for (const callInfo of pendingSandboxCalls) {
          const tId = callInfo.id;
          let tw = await log.toolWait(ref, tId);
          while (tw && !tw.result && !tw.denied && tw.released && (tw.remainingMs === undefined || tw.remainingMs > 0) && Date.now() < holdDeadline) {
            checkAbort();
            if (await checkInterrupts()) {
              const intMs = await log.events.now().catch(() => Date.now());
              for (const openCall of pendingSandboxCalls) {
                if (settledInLoop.has(openCall.id)) continue;
                const intRes = {
                  content: [{ type: 'text', text: 'Tool call interrupted by user.' }],
                  isError: true,
                  is_error: true,
                };
                await writer.putToolResult(openCall.id, intRes).catch(() => {});
                await writer.append([{
                  type: 'agent.tool_result',
                  affects: 'context',
                  toolUseId: openCall.id,
                  body: { record: toolResultRecord(openCall.id, openCall.name || 'tool', intRes, intMs) },
                }], {});
              }
              await consumePendingInputs();
              await writer.append([{ type: 'session.status_idle', affects: '', body: { stop_reason: { type: 'interrupted' } } }], {});
              return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null, results };
            }
            const slice = Math.max(50, Math.min(500, holdDeadline - Date.now()));
            await awaitDoorbellOrTimeout(slice, signal);
            tw = await log.toolWait(ref, tId);
          }
          checkAbort();
          if (tw?.result) {
            settledInLoop.add(tId);
            const doneMs = await log.events.now().catch(() => Date.now());
            await writer.append([{
              type: 'agent.tool_result',
              affects: 'context',
              toolUseId: tId,
              body: { record: toolResultRecord(tId, tw.name || callInfo.name || 'tool', tw.result.result, doneMs) },
            }], {});
          } else if (tw && !tw.denied && tw.released) {
            if (typeof tw.remainingMs === 'number' && tw.remainingMs <= 0) {
              settledInLoop.add(tId);
              const timeoutRes = {
                content: [{ type: 'text', text: `Tool call timed out after ${tw.timeoutMs || resultTimeoutMs}ms.` }],
                isError: true,
                is_error: true,
              };
              await writer.putToolResult(tId, timeoutRes).catch(() => {});
              const doneMs = await log.events.now().catch(() => Date.now());
              await writer.append([{
                type: 'agent.tool_result',
                affects: 'context',
                toolUseId: tId,
                body: { record: toolResultRecord(tId, tw.name || callInfo.name || 'tool', timeoutRes, doneMs) },
              }], {});
              continue;
            }
            const nowMs = await log.events.now();
            const remMs = typeof tw.remainingMs === 'number' ? tw.remainingMs : resultTimeoutMs;
            const wakeAt = nowMs + Math.max(250, Math.min(remMs, resultTimeoutMs));
            await writer.append([{
              type: 'session.status_yielded',
              affects: '',
              body: { wake_at: wakeAt },
            }], {});
            return { closed: false, yielded: true, waitingSandbox: true, wakeAt, results };
          }
        }
      }
    }
    await writer.append([{
      type: 'session.status_idle',
      affects: '',
      body: { stop_reason: { type: 'max_turns' } },
    }], {});
    results.push({ status: 'returned', closed: true });
    return { closed: true, yielded: false, waitingSandbox: false, wakeAt: null, results };
  } finally {
    unsubBell?.();
  }
}
