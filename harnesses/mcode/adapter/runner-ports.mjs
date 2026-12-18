// The OAC-side ports the adapter uses, scoped to one drive. Every call carries the drive's
// scope_id and is rejected once the drive is fenced (a hold, an approval pause, a cancel), so a
// stale drive never reaches OAC. These are thin wrappers over the stdio peer's `runner.*` methods.
import { OwnershipLostError } from './rpc.mjs';

export function createRunnerPorts(peer, drive) {
  // Reads and writes reject once the drive is fenced (a hold, an approval pause, a cancel) so a
  // stale drive never reaches OAC, and ride on detach so a cancel or abandon aborts in flight; an
  // interrupt leaves detach live so the adapter can settle the interrupted calls.
  const rpc = async (method, params = {}, signal = drive.detach.signal) => {
    if (drive.fence.state === 'fenced' || drive.cancelled) throw new OwnershipLostError('drive fenced');
    try {
      return await peer.call(method, { scope_id: drive.scopeId, ...params }, signal);
    } catch (err) {
      if (err?.data?.name === 'OwnershipLostError') throw new OwnershipLostError(err.message);
      throw err;
    }
  };
  const ref = drive.ref;

  const log = {
    context: (r = ref) => rpc('runner.log.context', { ref: r }),
    // A keyed event (dedupe by body-carried key): postEvent returns the stored row on a repeat, so
    // the same key written twice is one event. Usage spans use it (mr:<callId>:<attempt>).
    postEvent: (event) => rpc('runner.log.postEvent', { ref, event }),
    // The same onto another thread of the session (main only: an input or an interrupt for a child).
    postEventTo: (r, event) => rpc('runner.log.postEvent', { ref: r, event }),
    // Sub-agents (subagents.v1). startThread starts a child thread of this thread in one
    // transaction: its rows, its session.thread_created record and its first input. childCompletions
    // gives each end of a child's turn and whether this thread recorded it (tdone:<child>:<event>).
    startThread: (threadId, created, input, request) => rpc('runner.log.startThread', { threadId, created, input, ...(request ? { request } : {}) }),
    childCompletions: () => rpc('runner.log.childCompletions', {}),
    unconsumedInputs: (r = ref) => rpc('runner.log.unconsumedInputs', { ref: r }),
    read: (r, opts) => rpc('runner.log.read', { ref: r ?? ref, opts }),
    // user.interrupt is not an input type, so it is read directly rather than via unconsumedInputs.
    interrupts: () => rpc('runner.log.read', { ref, opts: { types: ['user.interrupt'], order: 'asc' } }),
    toolUse: (sessionId, toolUseId) => rpc('runner.log.toolUse', { sessionId, toolUseId }),
    getToolResult: (sessionId, toolUseId) => rpc('runner.log.getToolResult', { sessionId, toolUseId }),
    pendingSandboxRequests: (r = ref) => rpc('runner.log.pendingSandboxRequests', { ref: r }),
    // Compaction lineage: the stored archives (each DerivedArchive with its seq) and one archive's
    // records (the active context just before that archive, or its explicit entries).
    archives: (r = ref) => rpc('runner.log.archives', { ref: r }),
    archiveRecords: (archive, r = ref) => rpc('runner.log.archiveRecords', { ref: r, archive }),
    events: {
      now: () => rpc('runner.log.events.now', {}),
      head: (r = ref) => rpc('runner.log.events.head', { ref: r }),
      byDedupe: (sessionId, key) => rpc('runner.log.events.byDedupe', { sessionId, key }),
      threadIds: () => rpc('runner.log.events.threadIds', { sessionId: ref.sessionId }),
    },
  };

  const writer = {
    ref,
    append: (events, opts = {}) => rpc('runner.writer.append', { ref, events, opts }),
    appendContext: (expectedRevision, events) => rpc('runner.writer.appendContext', { ref, expectedRevision, events }),
    requestTool: (event) => rpc('runner.writer.requestTool', { ref, event }),
    putToolResult: (toolUseId, result) => rpc('runner.writer.putToolResult', { ref, toolUseId, result }),
  };

  const previews = {
    append: (sessionId, batch) => rpc('runner.previews.append', { sessionId, previews: batch }),
  };

  const agents = {
    getSessionAgent: (sessionId) => rpc('runner.agents.getSessionAgent', { sessionId: sessionId ?? ref.sessionId }),
    // The agent this thread runs: a child's from its session.thread_created record.
    getThreadAgent: (r = ref) => rpc('runner.agents.getThreadAgent', { ref: r }),
    getAgent: (agentRef) => rpc('runner.agents.getAgent', { ref: agentRef }),
  };

  const skills = {
    getSkills: (refs) => rpc('runner.skills.getSkills', { refs }),
  };

  const session = {
    getNetworking: () => rpc('runner.session.getNetworking', {}),
  };

  const credentials = {
    resolveMCP: (url) => rpc('runner.credentials.resolveMCP', { url }),
  };

  // A file of the session at a path under /mnt/session/uploads/ (data in base64), once per path.
  const files = {
    attach: (mountPath, mimeType, data) => rpc('runner.files.attach', { mountPath, mimeType, data }),
  };

  // The operations channel (U7). Enqueue-or-reattach and cancel, both guarded by the drive's lease.
  const sandbox = {
    op: (op, waitMs, signal) => rpc('runner.sandbox.op', { ref, op, wait_ms: waitMs }, signal),
    cancelOp: (toolUseId, seq) => rpc('runner.sandbox.cancelOp', { ref, tool_use_id: toolUseId, seq }),
  };

  return { log, writer, previews, agents, skills, session, credentials, files, sandbox };
}
