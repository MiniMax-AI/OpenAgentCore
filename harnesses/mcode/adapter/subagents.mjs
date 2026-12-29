import { maybeCrash } from './crash.mjs';
import { toolEnabled } from './permissions.mjs';

// MiniMax Code's rule for a task child (the core's task-child surface): it does not delegate, keep
// a todo list or ask the user.
export const CHILD_BLOCKED_TOOLS = new Set(['task', 'task_append', 'todowrite', 'ask_user']);

const CHILD_PREFIX = 'sthr_';
const POLL_MS = 200;
const MAX_OUTPUT_WAIT_MS = 30_000;
const REMINDER_TASKS = 10;

export const isChild = (drive) => drive.ref.threadId !== 'main';

export function callableRefs(agent) {
  const ma = agent?.multiagent;
  if (ma && typeof ma === 'object') {
    if (ma.type === 'coordinator') return Array.isArray(ma.agents) ? ma.agents : [];
    if (ma.subagents?.type === 'disabled') return [];
    const listed = ma.subagents?.predefined_agents;
    if (Array.isArray(listed) && listed.length > 0) return listed;
    return [{ type: 'self' }];
  }
  const tools = Array.isArray(agent?.tools) ? agent.tools : [];
  return tools.some((t) => t?.type === 'multiagent_20261001') ? [{ type: 'self' }] : undefined;
}

// The shared sandbox cannot make a shell read-only for Explore.
function nativeRoles(H) {
  return H.taskRoles.map((role) => role.name === 'explore'
    ? { ...role, description: 'Read-only investigation using file and search tools, without a shell.', tools: role.tools.filter((name) => name !== 'bash') }
    : role);
}

export async function resolveCallables(drive, agent, builtins) {
  if (!toolEnabled(agent, 'task')) return [];
  const refs = callableRefs(agent);
  if (!refs) return nativeRoles(drive.H).map((role) => {
    const tools = role.tools.filter((name) => builtins.includes(name));
    return { ...role, description: `${role.description} Available tools — ${tools.join(', ') || 'none'}.` };
  });
  const out = [];
  for (const ref of refs) {
    let snapshot;
    if (ref?.type === 'self') {
      snapshot = agent?.id ? await drive.ports.agents.getAgent({ id: agent.id, ...(agent.version ? { version: agent.version } : {}) }).catch(() => null) : null;
      snapshot ??= agent;
    } else {
      const id = typeof ref === 'string' ? ref : ref?.id;
      if (!id) continue;
      snapshot = await drive.ports.agents.getAgent({ id, ...(ref?.version ? { version: ref.version } : {}) }).catch(() => null);
    }
    if (snapshot?.name && !out.some((c) => c.name === snapshot.name)) {
      out.push({ name: snapshot.name, description: snapshot.description || '', snapshot });
    }
  }
  return out;
}

// A named agent has its own snapshot. A native role stays on the session's
// agent and model (including a session override), narrowed by the pinned core.
export async function taskAgent(drive, parent) {
  const { sessionId, threadId } = drive.ref;
  if (!threadId.startsWith(CHILD_PREFIX)) return parent;
  const { body } = await drive.ports.log.events.byDedupe(sessionId, `thr:${threadId}`);
  if (body.agent) return parent;
  const role = nativeRoles(drive.H).find((r) => r.name === body.agent_name);
  if (!role) throw new Error('Unknown native task role');
  const set = parent.tools.find((t) => t.type === 'agent_toolset_20260401');
  // The core also offers catalog search to children, even for an empty catalog.
  const configs = [...role.tools, 'tool_search']
    .filter((name) => toolEnabled(parent, name))
    .map((name) => ({ ...set.configs?.find((c) => c.name === name), name, enabled: true }));
  // Only the role's built-ins. An external tool can share a name with a tool
  // removed above and would otherwise become callable on the child.
  const tools = [{ ...set, default_config: { ...set.default_config, enabled: false }, configs }];
  return { ...parent, name: role.name, system: [parent.system, role.system].filter(Boolean).join('\n\n'), tools };
}

// The task tool's description with its role directory (the core's explore/worker/verifier lines)
// replaced by the callable agents in the same "- name — description" form; the rest is the core's
// text, unchanged.
export function taskDescription(description, callables) {
  const head = '## Agent types\n';
  const at = description.indexOf(head);
  const end = at < 0 ? -1 : description.indexOf('\n\n', at + head.length);
  if (at < 0 || end < 0) return description;
  const lines = callables.map((c) => {
    const text = String(c.description || '').replace(/\s+/g, ' ').trim();
    return text ? `- ${c.name} — ${text}` : `- ${c.name}`;
  });
  return description.slice(0, at + head.length) + lines.join('\n') + description.slice(end);
}

function findCallable(callables, requested) {
  const name = String(requested || '').trim();
  const exactAgent = name.toLowerCase().startsWith('agent:');
  const bare = exactAgent ? name.slice('agent:'.length) : name;
  const targets = exactAgent ? callables.filter((c) => c.snapshot) : callables;
  return targets.find((c) => c.name === bare) ?? targets.find((c) => c.name.toLowerCase() === bare.toLowerCase());
}

export function statusOf(stopReason) {
  const type = stopReason?.type;
  if (type === 'end_turn') return 'succeeded';
  if (type === 'interrupted' || type === 'archived') return 'canceled';
  return 'failed';
}

const textOfContent = (content) =>
  Array.isArray(content) ? content.map((b) => (b?.type === 'text' ? String(b.text ?? '') : '')).join('') : typeof content === 'string' ? content : '';

// An input starts a task when it carries its own call's id as the task id: a task call's first
// input, or a task_append to an idle child. A task_append to a running task carries that task's id.
const startsTask = (ev) => Boolean(ev.body?.task_id) && ev.dedupeKey === `tmsg:${ev.body.task_id}`;

async function loadTasks(drive) {
  const ports = drive.ports;
  const sid = drive.ref.sessionId;
  const completions = await ports.log.childCompletions();
  const tids = (await ports.log.events.threadIds()) ?? [];
  const tasks = [];
  for (const tid of tids) {
    if (!String(tid).startsWith(CHILD_PREFIX)) continue;
    const created = await ports.log.events.byDedupe(sid, `thr:${tid}`);
    if (!created || (created.body?.parent_thread_id || 'main') !== drive.ref.threadId) continue;
    const ref = { sessionId: sid, threadId: tid };
    const [inputs, head] = await Promise.all([
      ports.log.read(ref, { types: ['agent.thread_message_received'], order: 'asc' }),
      ports.log.events.head(ref),
    ]);
    const ends = (completions ?? []).filter((c) => c.thread_id === tid);
    for (const ev of inputs ?? []) {
      const b = ev.body || {};
      if (b.record || !startsTask(ev)) continue;
      const end = ends.find((c) => c.seq > ev.seq);
      tasks.push({
        taskId: b.task_id,
        threadId: tid,
        ref,
        created: created.body || {},
        input: ev,
        end,
        archived: Boolean(head?.archivedAt),
        mode: b.execution_mode === 'foreground' ? 'foreground' : 'background',
      });
    }
  }
  return tasks;
}

function backgroundTask(drive, t) {
  const status = t.end ? statusOf(t.end.stop_reason) : 'running';
  return {
    taskId: t.taskId,
    kind: 'subagent',
    status,
    ownerSessionId: drive.coreSessionId,
    ...(t.input.body?.description ? { description: t.input.body.description } : {}),
    toolCallId: t.taskId,
    parentTaskId: null,
    createdAt: t.input.createdAt,
    updatedAt: t.end?.ended_at ?? t.input.createdAt,
    startedAt: t.input.createdAt,
    ...(t.end ? { endedAt: t.end.ended_at } : {}),
    ...(t.end && status !== 'succeeded' ? { lastError: { message: `the sub-agent stopped (${t.end.stop_reason?.type ?? 'unknown'})` } } : {}),
    metadata: { childSessionId: t.threadId, executionMode: t.mode, agentName: t.created.agent_name },
  };
}

async function taskText(drive, t) {
  const opts = { types: ['agent.message'], afterSeq: t.input.seq, order: 'asc' };
  if (t.end) opts.beforeSeq = t.end.seq;
  const rows = (await drive.ports.log.read(t.ref, opts)) ?? [];
  let text = '';
  for (const row of rows) {
    const m = row.body?.record?.message;
    if (m?.role !== 'assistant') continue;
    const said = textOfContent(m.content);
    if (said.trim()) text = said;
  }
  return text;
}

async function waitForEnd(drive, threadId, taskId, { waitMs, abandonOnHold, signal } = {}) {
  if (abandonOnHold) drive.waits.children.add(taskId);
  try {
    return await new Promise((resolve, reject) => {
      let done = false;
      let checking = false;
      let checkQueued = false;
      const lookup = new AbortController();
      const finish = (fn, v) => {
        if (done) return;
        done = true;
        drive.bell.delete(onBell);
        signal?.removeEventListener('abort', onBell);
        clearInterval(interval);
        clearTimeout(deadline);
        lookup.abort();
        fn(v);
      };
      const stopped = () => {
        if (!done && (drive.fence.state === 'fenced' || drive.cancelled)) {
          finish(reject, new Error('drive fenced while waiting on a sub-agent'));
        } else if (!done && (drive.interrupted || signal?.aborted)) {
          finish(resolve, undefined);
        }
        return done;
      };
      const check = async () => {
        if (stopped()) return;
        if (checking) {
          checkQueued = true;
          return;
        }
        checking = true;
        const all = await drive.ports.log.childCompletions(lookup.signal).catch(() => null);
        checking = false;
        if (stopped()) return;
        const end = (all ?? []).find((c) => c.thread_id === threadId && (c.task_id || c.tool_use_id) === taskId);
        if (end) return finish(resolve, end);
        if (checkQueued) {
          checkQueued = false;
          void check();
        }
      };
      const onBell = () => void check();
      drive.bell.add(onBell);
      const interval = setInterval(onBell, POLL_MS);
      const deadline = waitMs === undefined ? undefined : setTimeout(() => {
        if (!stopped()) finish(resolve, undefined);
      }, waitMs);
      signal?.addEventListener('abort', onBell, { once: true });
      void check();
    });
  } finally {
    if (abandonOnHold) drive.waits.children.delete(taskId);
  }
}

function completionRecord(H, c, { foreground, terminalTotal, text }) {
  const taskId = c.task_id || c.tool_use_id;
  const status = statusOf(c.stop_reason);
  const base = {
    from_session_thread_id: c.thread_id,
    from_agent_name: c.agent_name,
    task_id: taskId,
    status,
  };
  if (foreground) {
    return {
      type: 'agent.thread_message_received',
      dedupeKey: c.dedupe_key,
      body: { ...base, delivery: 'tool_result', tool_use_id: c.tool_use_id, content: [{ type: 'text', text: text ?? '' }] },
    };
  }
  const prompt = H.buildBackgroundTaskDeliveryPrompt([
    { taskId, status, ...(taskId === c.tool_use_id && c.description ? { description: c.description } : {}), endedAt: c.ended_at },
  ]);
  return {
    type: 'agent.thread_message_received',
    dedupeKey: c.dedupe_key,
    body: {
      ...base,
      delivery: 'message',
      content: [{ type: 'text', text: prompt }],
      origin: { kind: 'background-task-terminal', taskIds: [taskId], observedTerminalCount: terminalTotal },
    },
  };
}

const isForegroundEnd = (c) => c.foreground && (c.task_id || c.tool_use_id) === c.tool_use_id;

// foregroundCallOpen(toolUseId) says whether a foreground task call is still open, so that the call
// records its child's end as its result.
export async function recordChildCompletions(H, drive, { foregroundCallOpen }) {
  if (isChild(drive)) return;
  const all = (await drive.ports.log.childCompletions()) ?? [];
  let terminalTotal = all.filter((c) => !isForegroundEnd(c) && c.recorded).length;
  for (const c of all) {
    if (c.recorded) continue;
    const foreground = isForegroundEnd(c);
    if (foreground && foregroundCallOpen(c.tool_use_id)) continue;
    if (!foreground) terminalTotal += 1;
    await drive.ports.log.postEvent(completionRecord(H, c, { foreground, terminalTotal }));
  }
}

export function createBackgroundReminders(drive) {
  return {
    buildBackground: async () => {
      if (!drive.hasChildren) return { tasks: [], undeliveredTotal: 0, terminalTotal: 0 };
      const all = ((await drive.ports.log.childCompletions().catch(() => [])) ?? []).filter((c) => !isForegroundEnd(c));
      const read = await readTaskIds(drive);
      const unread = all.filter((c) => !read.has(c.task_id || c.tool_use_id)).sort((a, b) => a.ended_at - b.ended_at);
      return {
        tasks: unread.slice(0, REMINDER_TASKS).map((c) => ({ taskId: c.task_id || c.tool_use_id, status: statusOf(c.stop_reason), endedAtMs: c.ended_at })),
        undeliveredTotal: unread.length,
        terminalTotal: all.length,
      };
    },
    confirmBackgroundTaskReads: async ({ taskIds }) => {
      if (!drive.hasChildren) return [];
      const ended = ((await drive.ports.log.childCompletions()) ?? []).filter((c) => !isForegroundEnd(c)).map((c) => c.task_id || c.tool_use_id);
      const read = await readTaskIds(drive);
      return (taskIds ?? []).filter((id) => read.has(id) && ended.includes(id));
    },
  };
}

async function readTaskIds(drive) {
  const uses = (await drive.ports.log.read(undefined, { types: ['agent.tool_use'], order: 'asc' }).catch(() => [])) ?? [];
  const read = new Set();
  for (const use of uses) {
    const b = use.body || {};
    if ((b.tool_name || b.name) !== 'task_output' || !b.input?.task_id) continue;
    const res = await drive.ports.log.getToolResult(drive.ref.sessionId, b.tool_use_id).catch(() => null);
    // A successful poll may have returned just the child's work so far.
    if (res?.result && !res.result.is_error && res.result.core?.details?.status !== 'running') read.add(b.input.task_id);
  }
  return read;
}

function failure(code, status, message) {
  const err = new Error(message);
  err.code = code;
  err.status = status;
  return err;
}

export function createTaskPorts(H, drive, agent, callables) {
  const ports = drive.ports;
  const sid = drive.ref.sessionId;
  const me = drive.ref.threadId;
  const myName = agent?.name || '';

  const findTask = async (taskId) => (await loadTasks(drive)).find((t) => t.taskId === taskId);

  const dispatch = async (ctx, input, mode) => {
    const X = ctx?.toolCallId;
    const requestedAgentName = String(input.agent_name ?? '');
    if (!X) return { status: 'failed', requestedAgentName, errorMessage: 'a task call has no id' };
    const callable = findCallable(callables, requestedAgentName);
    if (!callable) return { status: 'failed', requestedAgentName, errorMessage: `Unknown agent: ${requestedAgentName}` };
    const modelId = callable.snapshot?.model?.id ?? drive.llm?.model_alias ?? agent.model?.id;
    if (input.model && input.model !== modelId && input.model !== `oac-model/${modelId}`) {
      return { status: 'failed', requestedAgentName, resolvedAgentName: callable.name, errorMessage: `${callable.name} runs on its own model (${modelId}); omit model.` };
    }
    if (input.effort) {
      return { status: 'failed', requestedAgentName, resolvedAgentName: callable.name, errorMessage: `${callable.name} runs with its own model's settings; omit effort.` };
    }
    const threadId = `${CHILD_PREFIX}${X}`;
    try {
      await ports.log.startThread(
        threadId,
        {
          tool_use_id: X,
          foreground: mode === 'foreground',
          agent_name: callable.name,
          agent: callable.snapshot,
          ...(input.description ? { description: input.description } : {}),
        },
        {
          type: 'agent.thread_message_received',
          dedupeKey: `tmsg:${X}`,
          body: {
            from_session_thread_id: me,
            from_agent_name: myName,
            task_id: X,
            tool_use_id: X,
            execution_mode: mode,
            ...(input.description ? { description: input.description } : {}),
            delivery: 'message',
            content: [{ type: 'text', text: String(input.prompt ?? '') }],
          },
        },
      );
    } catch (err) {
      if (err?.data?.name === 'ThreadLimitError') {
        return { status: 'failed', requestedAgentName, resolvedAgentName: callable.name, errorCode: 'SUBAGENT_LIMIT_REACHED', errorMessage: err.message };
      }
      throw err;
    }
    drive.hasChildren = true;
    maybeCrash('task-child-started');
    return { status: 'started', requestedAgentName, resolvedAgentName: callable.name, agentDisplayName: callable.name, taskId: X, subSessionId: threadId };
  };

  const taskAdapter = {
    startBackground: async (ctx, input) => {
      const started = await dispatch(ctx, input, 'background');
      if (started.status !== 'started') return { status: 'failed', ...pick(started, ['errorMessage', 'errorCode']) };
      return { status: 'started', taskId: started.taskId, subSessionId: started.subSessionId, agentDisplayName: started.agentDisplayName };
    },
    runForeground: async (ctx, input, signal, onChildStarted) => {
      const started = await dispatch(ctx, input, 'foreground');
      if (started.status !== 'started') return started;
      onChildStarted?.({ subSessionId: started.subSessionId, subTurnId: started.taskId, agentDisplayName: started.agentDisplayName });
      const end = await waitForEnd(drive, started.subSessionId, started.taskId, { abandonOnHold: true, signal });
      const result = { requestedAgentName: started.requestedAgentName, resolvedAgentName: started.resolvedAgentName, agentDisplayName: started.agentDisplayName, taskId: started.taskId, subSessionId: started.subSessionId };
      if (!end) return { ...result, status: 'aborted', errorMessage: 'The task was interrupted before its sub-agent finished.' };
      const t = await findTask(started.taskId);
      const finalText = t ? await taskText(drive, t) : '';
      await ports.log.postEvent(completionRecord(H, end, { foreground: true, text: finalText }));
      const status = statusOf(end.stop_reason);
      return {
        ...result,
        status: status === 'succeeded' ? 'succeeded' : status === 'canceled' ? 'aborted' : 'failed',
        finalText,
        ...(status === 'succeeded' ? {} : { errorMessage: `The sub-agent stopped (${end.stop_reason?.type ?? 'unknown'}).` }),
      };
    },
  };

  const appendAdapter = {
    append: async (ctx, { taskId, content }) => {
      const X = ctx?.toolCallId;
      if (!X) throw failure('INVALID_ARGUMENT', 400, 'a task_append call has no id');
      const tasks = await loadTasks(drive);
      const t = tasks.find((x) => x.taskId === taskId);
      if (!t) throw failure('TASK_NOT_FOUND', 404, `No task ${taskId} of this conversation.`);
      if (t.archived) throw failure('TASK_ARCHIVED', 409, `The sub-agent of task ${taskId} is archived.`);
      const prior = await ports.log.events.byDedupe(sid, `tmsg:${X}`);
      if (prior) return { taskId: prior.body?.task_id ?? X, mode: 'duplicate', subSessionId: t.threadId };
      const running = tasks.filter((x) => x.threadId === t.threadId && !x.end).sort((a, b) => b.input.seq - a.input.seq)[0];
      const into = running ? running.taskId : X;
      await ports.log.postEventTo(t.ref, {
        type: 'agent.thread_message_received',
        dedupeKey: `tmsg:${X}`,
        body: {
          from_session_thread_id: me,
          from_agent_name: myName,
          task_id: into,
          tool_use_id: X,
          execution_mode: 'background',
          delivery: 'message',
          content: [{ type: 'text', text: String(content ?? '') }],
        },
      });
      return { taskId: into, mode: running ? 'steered' : 'activated', subSessionId: t.threadId, subTurnId: into };
    },
  };

  const controlAdapter = {
    get: async (_ctx, taskId) => {
      const t = await findTask(taskId);
      return t ? backgroundTask(drive, t) : undefined;
    },
    list: async (_ctx, query) => {
      let items = (await loadTasks(drive)).map((t) => backgroundTask(drive, t));
      if (Array.isArray(query?.statuses) && query.statuses.length > 0) items = items.filter((t) => query.statuses.includes(t.status));
      return { items };
    },
    readOutput: async (_ctx, taskId, options = {}) => {
      let t = await findTask(taskId);
      if (!t) return { content: '', status: 'lost' };
      const waitMs = Math.min(Math.max(Number(options.waitMs) || 0, 0), MAX_OUTPUT_WAIT_MS);
      let timedOut;
      if (!t.end && waitMs > 0) {
        const end = await waitForEnd(drive, t.threadId, taskId, { waitMs, signal: options.signal });
        timedOut = !end;
        if (end) t = await findTask(taskId);
      }
      const full = Buffer.from(await taskText(drive, t), 'utf8');
      const offset = Math.min(Math.max(Number(options.offset) || 0, 0), full.length);
      const task = backgroundTask(drive, t);
      return { content: full.subarray(offset).toString('utf8'), nextOffset: full.length, status: task.status, task, ...(timedOut === undefined ? {} : { timedOut }) };
    },
    stop: async (ctx, taskId) => {
      const t = await findTask(taskId);
      if (!t) return undefined;
      if (t.end) return backgroundTask(drive, t);
      await ports.log.postEventTo(t.ref, { type: 'user.interrupt', dedupeKey: `tstp:${ctx?.toolCallId ?? taskId}`, body: {} });
      return { ...backgroundTask(drive, t), status: 'stopping' };
    },
  };

  return { taskAdapter, appendAdapter, controlAdapter };
}

function pick(obj, keys) {
  const out = {};
  for (const k of keys) if (obj[k] !== undefined) out[k] = obj[k];
  return out;
}

export function createTaskTools(H, drive, agent, callables) {
  const { taskAdapter, appendAdapter, controlAdapter } = createTaskPorts(H, drive, agent, callables);
  const task = H.toRuntimeTool(new H.LocalTaskTool(taskAdapter));
  // The runner binds the model and effort. Do not advertise overrides it cannot run.
  const { schema } = task.def;
  const { model, effort, ...properties } = schema.properties;
  const description = taskDescription(task.def.description, callables);
  return [
    { ...task, def: { ...task.def, description, schema: { ...schema, properties } } },
    H.toRuntimeTool(new H.LocalTaskAppendTool(appendAdapter)),
    H.toRuntimeTool(new H.LocalTaskQueryTool(controlAdapter)),
    H.toRuntimeTool(new H.LocalTaskOutputTool(controlAdapter)),
    H.toRuntimeTool(new H.LocalTaskStopTool(controlAdapter)),
  ];
}
