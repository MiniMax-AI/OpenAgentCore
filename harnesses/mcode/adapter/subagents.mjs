// Sub-agents (subagents.v1). The model gets MiniMax Code's own task tools (task, task_append,
// task_query, task_output, task_stop: the core's LocalTask* classes, unmodified) over the host port
// they ask for: LocalTaskAdapter, LocalTaskAppendAdapter and LocalTaskControlAdapter. A task's
// child is a thread of the same OAC session, `sthr_<task tool_use_id>`, that shares the session's
// event log and sandbox and runs one of the agent's callable agents. OAC holds every fact: the
// child's session.thread_created record and its inputs (agent.thread_message_received, tmsg:<call>)
// are written by runner.log.startThread or onto the child, a task's state is read back from the
// child's events, and a finished turn of a child is read with runner.log.childCompletions and
// recorded by its parent once (tdone:<child>:<event>). Nothing here survives the process.
//
// A task is one turn of a child: the turn the input with task_id equal to its own call id started
// (the task call itself, or a task_append that found the child idle). A task_append that finds the
// child busy joins the turn it is running and carries that task's id.
//
// A background task's end reaches the parent as MiniMax Code's own <background-task-finished>
// delivery (buildBackgroundTaskDeliveryPrompt, with its background-task-terminal origin): the parent
// records it as an input, so it starts a turn on an idle parent and joins a running one. The core's
// background reminder (buildBackground) lists finished tasks whose output the parent has not read.
// A foreground task waits for its child in the call; past the hold the drive yields, the store
// wakes it when the child ends, and the re-run of the call returns the child's result.

import { maybeCrash } from './crash.mjs';

export const TASK_TOOL_NAMES = new Set(['task', 'task_append', 'task_query', 'task_output', 'task_stop']);
// MiniMax Code's rule for a task child (the core's task-child surface): it does not delegate, keep
// a todo list or ask the user. This engine offers neither todowrite nor ask_user today; the guard
// keeps them off a child when it does.
export const CHILD_BLOCKED_TOOLS = new Set(['task', 'task_append', 'todowrite', 'ask_user']);

const CHILD_PREFIX = 'sthr_';
const POLL_MS = 200;
const MAX_OUTPUT_WAIT_MS = 30_000;
const REMINDER_TASKS = 10;

export const isChild = (drive) => drive.ref.threadId !== 'main';

// The tools a child thread may have: every tool but the ones a task child never gets.
export function withoutChildBlockedTools(drive, tools) {
  if (!isChild(drive)) return tools;
  return tools.filter((tool) => !CHILD_BLOCKED_TOOLS.has(tool?.def?.name));
}

// The agents an agent may hand a task to, as its multiagent block (or a bare multiagent_20261001
// tool, which names the agent itself) lists them.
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
  return tools.some((t) => t?.type === 'multiagent_20261001') ? [{ type: 'self' }] : [];
}

// The callable agents with the snapshot each child runs: {type: self} is the agent itself.
export async function resolveCallables(drive, agent) {
  const out = [];
  for (const ref of callableRefs(agent)) {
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

// The task tool's description with its role directory (the core's explore/worker/verifier lines)
// replaced by the callable agents in the same "- name — description" form; the rest is the core's
// text, unchanged. A description of another shape is kept as it is.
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
  const bare = name.toLowerCase().startsWith('agent:') ? name.slice('agent:'.length) : name;
  return callables.find((c) => c.name === bare) ?? callables.find((c) => c.name.toLowerCase() === bare.toLowerCase());
}

// A finished turn's status as MiniMax Code's task status.
export function statusOf(stopReason) {
  const type = stopReason?.type;
  if (type === 'end_turn') return 'succeeded';
  if (type === 'interrupted' || type === 'archived') return 'canceled';
  return 'failed';
}

const textOfContent = (content) =>
  Array.isArray(content) ? content.map((b) => (b?.type === 'text' ? String(b.text ?? '') : '')).join('') : typeof content === 'string' ? content : '';

// The tasks of this thread's children, from their records and events: each task's child, the input
// that started it, and the end of its turn when it has one.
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
      if (b.record || !b.task_id || ev.dedupeKey !== `tmsg:${b.task_id}`) continue;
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

// The last assistant text of a task's turn so far (its final text once the turn has ended).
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

// Waits until the task's turn ends (resolves its completion), the wait passes waitMs (resolves
// undefined), the drive is interrupted, or the drive is fenced (rejects). With count, the wait is
// one the hold may abandon the drive for.
async function waitForEnd(drive, threadId, taskId, { waitMs, count, signal } = {}) {
  const deadline = waitMs === undefined ? Infinity : Date.now() + waitMs;
  if (count) drive.waits.children.add(taskId);
  try {
    return await new Promise((resolve, reject) => {
      let done = false;
      const finish = (fn, v) => {
        if (done) return;
        done = true;
        drive.bell.delete(onBell);
        clearInterval(timer);
        fn(v);
      };
      const check = async () => {
        if (done) return;
        if (drive.fence.state === 'fenced' || drive.cancelled) return finish(reject, new Error('drive fenced while waiting on a sub-agent'));
        if (drive.interrupted || signal?.aborted) return finish(resolve, undefined);
        const all = await drive.ports.log.childCompletions().catch(() => null);
        const end = (all ?? []).find((c) => c.thread_id === threadId && (c.task_id || c.tool_use_id) === taskId);
        if (end) return finish(resolve, end);
        if (Date.now() >= deadline) finish(resolve, undefined);
      };
      const onBell = () => void check();
      drive.bell.add(onBell);
      const timer = setInterval(() => void check(), POLL_MS);
      void check();
    });
  } finally {
    if (count) drive.waits.children.delete(taskId);
  }
}

// The <background-task-finished> delivery of one finished background task, or the record of a
// foreground task's end (its result is the call's own), written on this thread once.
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

// Records every end of a child's turn this thread has not recorded: a background task's as its
// delivery, a foreground task's as a plain record. A foreground task whose call is still open
// (openCalls, the ids the context leaves pending) is recorded by that call when it runs again.
// It records whether or not this thread may delegate now: an end left unrecorded keeps the
// thread woken (store rule).
export async function recordChildCompletions(H, drive, openCalls) {
  if (isChild(drive)) return;
  const all = (await drive.ports.log.childCompletions()) ?? [];
  if (all.length > 0) drive.hasChildren = true;
  let terminalTotal = all.filter((c) => !isForegroundEnd(c) && c.recorded).length;
  for (const c of all) {
    if (c.recorded) continue;
    const foreground = isForegroundEnd(c);
    if (foreground && (openCalls === undefined || openCalls.has(c.tool_use_id))) continue;
    if (!foreground) terminalTotal += 1;
    await drive.ports.log.postEvent(completionRecord(H, c, { foreground, terminalTotal }));
  }
}

// The core's background reminder facts: this thread's finished background tasks whose output it
// has not read with task_output, oldest first. A read is a committed task_output call that did not
// fail, so the read confirmation the core asks for holds once its turn is committed.
export function createBackgroundReminders(drive) {
  return {
    buildBackground: async () => {
      if (!drive.subagents) return { tasks: [], undeliveredTotal: 0, terminalTotal: 0 };
      const all = ((await drive.ports.log.childCompletions().catch(() => [])) ?? []).filter((c) => !isForegroundEnd(c));
      const read = await readTaskIds(drive);
      const unread = all.filter((c) => !read.has(c.task_id || c.tool_use_id)).sort((a, b) => a.ended_at - b.ended_at);
      return {
        tasks: unread.slice(0, REMINDER_TASKS).map((c) => ({ taskId: c.task_id || c.tool_use_id, status: statusOf(c.stop_reason), endedAtMs: c.ended_at })),
        undeliveredTotal: unread.length,
        terminalTotal: all.length,
      };
    },
    confirmBackgroundTaskReads: ({ taskIds }) => [...(taskIds ?? [])],
  };
}

async function readTaskIds(drive) {
  const uses = (await drive.ports.log.read(undefined, { types: ['agent.tool_use'], order: 'asc' }).catch(() => [])) ?? [];
  const read = new Set();
  for (const use of uses) {
    const b = use.body || {};
    if ((b.tool_name || b.name) !== 'task_output' || !b.input?.task_id) continue;
    const res = await drive.ports.log.getToolResult(drive.ref.sessionId, b.tool_use_id).catch(() => null);
    if (res?.result && !res.result.is_error) read.add(b.input.task_id);
  }
  return read;
}

function failure(code, status, message) {
  const err = new Error(message);
  err.code = code;
  err.status = status;
  return err;
}

// The three host ports the core's task tools take.
export function createTaskPorts(H, drive, agent, callables) {
  const ports = drive.ports;
  const sid = drive.ref.sessionId;
  const me = drive.ref.threadId;
  const myName = agent?.name || '';

  const findTask = async (taskId) => (await loadTasks(drive)).find((t) => t.taskId === taskId);

  // Starts the task's child, or finds it after a crash: the same call gives the same thread.
  const dispatch = async (ctx, input, mode) => {
    const X = ctx?.toolCallId;
    const requestedAgentName = String(input.agent_name ?? '');
    if (!X) return { status: 'failed', requestedAgentName, errorMessage: 'a task call has no id' };
    const callable = findCallable(callables, requestedAgentName);
    if (!callable) return { status: 'failed', requestedAgentName, errorMessage: `Unknown agent: ${requestedAgentName}` };
    const modelId = callable.snapshot?.model?.id;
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
    // T1: the child exists with its first input; the driver dies before the call returns. The
    // re-run of the call reaches the same child.
    maybeCrash('T1');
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
      const end = await waitForEnd(drive, started.subSessionId, started.taskId, { count: true, signal });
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
      // The task's turn is open: interrupt the child, which closes the turn interrupted.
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

// The five task tools for a thread that may delegate, built from the core's own classes.
export function createTaskTools(H, drive, agent, callables) {
  const { taskAdapter, appendAdapter, controlAdapter } = createTaskPorts(H, drive, agent, callables);
  const task = H.toRuntimeTool(new H.LocalTaskTool(taskAdapter));
  return [
    { ...task, def: { ...task.def, description: taskDescription(task.def.description, callables) } },
    H.toRuntimeTool(new H.LocalTaskAppendTool(appendAdapter)),
    H.toRuntimeTool(new H.LocalTaskQueryTool(controlAdapter)),
    H.toRuntimeTool(new H.LocalTaskOutputTool(controlAdapter)),
    H.toRuntimeTool(new H.LocalTaskStopTool(controlAdapter)),
  ];
}
