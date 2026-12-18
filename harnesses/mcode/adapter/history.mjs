// The core's canonical history sink mapped onto OAC's event log. A new driver process continues a
// session from OAC events alone: `readActive` reads the thread context, and `append` writes each
// core record as the OAC context event of its role. The revision is OAC's contextSeq as a string;
// append hands it back as `expectedRevision`, and OAC's compare-and-swap rejects a stale write,
// which maps to the core's `revision-conflict` so the core rereads and plans again.
//
// A user record consumes the input event it came from: its message_id is `msg-user-v1-<seq>`, the
// adapter set it from the input at seq <seq>, so the record is written as that input's consumption
// (dedupe `use:<thread>:sevt_<seq>`, body.input_event_id), recording and consuming in one write.
//
// A toolResult record writes `res:<id>` (the committed result OAC reuses on a re-run) and then the
// context record, builtin's order. The committed result carries the core's own ToolResult in
// `core`, stashed by the gate (calls.mjs), so a re-run returns the exact object the model saw. The
// record of a custom tool's result that the caller posted is a user.custom_tool_result naming the
// caller's event, as on builtin; any other result is an agent.tool_result.
//
// An input other than a user message (a custom tool result the caller posted after its call was
// closed) is consumed under its own type, which the drive noted when it took the input.

import { maybeCrash } from './crash.mjs';

const USER_MSG_ID = /^msg-user-v1-(\d+)$/;

export function createHistorySink(H, resolve, logEvent = () => {}) {
  const sink = {
    codec: H.historyArtifactCodec,
    supportsArchiveStream: true,

    readActive: async (sessionId) => {
      const { ports } = resolve(sessionId);
      const head = await ports.log.context();
      const records = Array.isArray(head?.records) ? head.records.map((r) => r.record) : [];
      return { revision: String(head?.revision ?? 0), records };
    },

    append: async (sessionId, input) => {
      const { ports, drive } = resolve(sessionId);
      const threadId = drive.ref.threadId;
      const events = [];
      for (const record of input.records) {
        const role = record?.message?.role;
        if (role === 'user') {
          const m = USER_MSG_ID.exec(String(record.message_id ?? ''));
          const seq = m ? m[1] : undefined;
          events.push({
            type: (seq && drive.inputTypes?.get(Number(seq))) || 'user.message',
            affects: 'context',
            ...(seq ? { dedupeKey: `use:${threadId}:sevt_${seq}` } : {}),
            body: { ...(seq ? { input_event_id: `sevt_${seq}` } : {}), record },
          });
        } else if (role === 'toolResult') {
          await commitToolResultFact(ports, drive, record);
          events.push({ ...(await toolResultEvent(ports, drive, record)), affects: 'context', toolUseId: record.message.toolCallId });
        } else {
          // assistant, custom, compactionSummary: a plain context record.
          events.push({ type: 'agent.message', affects: 'context', body: { msg_id: record.message_id, record } });
        }
      }
      if (events.length === 0) return;
      try {
        await ports.writer.appendContext(Number(input.expectedRevision), events);
      } catch (err) {
        throw mapRevisionConflict(H, err);
      }
      // C10: a toolResult record is committed to the context; the driver dies before the next step.
      if (events.some((e) => e.toolUseId)) maybeCrash('C10');
      logEvent({ op: 'history.append', sessionId, revision: input.expectedRevision, count: events.length });
    },

    // Compaction. The core asks for a checkpoint over budget, then commits: the archived pre-image
    // first, then the active switch to the summary. OAC's revision CAS makes the batch one write,
    // so an archive never exists apart from its switch. A later drive, in any process, reads the
    // lineage back through listArchives/readArchive and resumes from OAC events alone.
    listArchives: async (sessionId) => {
      const { ports } = resolve(sessionId);
      const archives = await ports.log.archives();
      // The codec keys an archive by {compactionId, generation} (historyArtifactCodec.archiveEntry).
      return (Array.isArray(archives) ? archives : []).map((a) => ({ compactionId: a.compaction_id, generation: a.generation }));
    },
    readArchive: async (sessionId, entry) => {
      const { ports } = resolve(sessionId);
      const archives = await ports.log.archives();
      const archive = (Array.isArray(archives) ? archives : []).find(
        (a) => a.compaction_id === entry.compactionId && a.generation === entry.generation,
      );
      if (!archive) throw new Error(`archive ${entry.compactionId}@${entry.generation} not found`);
      const located = await ports.log.archiveRecords(archive);
      return (Array.isArray(located) ? located : []).map((r) => r.record);
    },
    commit: async (sessionId, input) => {
      const { ports, drive } = resolve(sessionId);
      // detached (a replacement backup) and a commit with no archives (turn-tail settling, rewind)
      // are not 2a paths. They replace or drop active history with no counterpart OAC primitive,
      // so they fail loudly rather than lose history silently.
      if (input.detached) throw new Error('mcode engine does not support a detached archive');
      const archives = [...(input.archives ?? [])];
      if (input.archiveStream) for await (const a of input.archiveStream()) archives.push(a);
      if (archives.length === 0) throw new Error('mcode engine does not support a canonical commit with no archives');

      // The active context at expectedRevision, with each record's OAC seq, so a kept record can be
      // carried by reference. The archive pre-image equals this context in every observed commit.
      const head = await ports.log.context();
      const located = Array.isArray(head?.records) ? head.records : [];
      const currentRev = H.semanticHistoryRevision(located.map((r) => r.record));

      const events = [];
      for (const a of archives) {
        const body = { generation: a.generation, compaction_id: a.compactionId, revision: a.revision };
        // The common case: the archive is the whole active context, so OAC resolves it as the
        // context before the archived event (empty context). Any other archive carries explicit
        // entries (by reference when the record is in the context, else inline).
        if (a.revision !== currentRev) body.context = a.records.map((rec) => entryFor(rec, located));
        events.push({ type: 'agent.thread_context_archived', affects: '', body });
      }
      events.push({
        type: 'agent.thread_context_compacted',
        affects: 'base',
        body: { context: input.active.map((rec) => entryFor(rec, located)) },
      });

      // K2: the checkpoint's span is written, but the driver dies before the batch. Nothing is
      // committed (the batch is one transaction), so the next drive compacts again.
      maybeCrash('K2');
      try {
        await ports.writer.appendContext(Number(input.expectedRevision), events);
      } catch (err) {
        throw mapRevisionConflict(H, err);
      }
      // K4/K5: the batch is committed, but the driver dies before the next request. The next drive
      // reads the compacted context and continues the turn: from a user or toolResult tail (K4), or
      // from a compaction summary tail with the sampling flags (K5).
      maybeCrash(input.active[input.active.length - 1]?.message?.role === 'compactionSummary' ? 'K5' : 'K4');
      logEvent({ op: 'history.commit', sessionId, revision: input.expectedRevision, archives: archives.length });
    },
    saveRewindStage: async () => {
      throw new Error('mcode engine (part 2a) does not support history rewind staging');
    },
    loadRewindStage: async () => undefined,
  };

  const { provider } = H.createSinkCanonicalHistory({
    sink,
    rules: { sanitizeSafetyMessage: H.sanitizePtcSafetyHistoryMessage },
  });
  return { provider, sink };
}

// Writes res:<id> with the committed result. The gate stashes the core ToolResult in
// drive.pendingResults so a later drive returns the same object; on a re-run where res:<id> already
// exists, putToolResult is a dedupe no-op and the stash is not needed.
async function commitToolResultFact(ports, drive, record) {
  const toolUseId = record.message.toolCallId;
  if (!toolUseId) return;
  const core = drive.pendingResults?.get(toolUseId);
  const raw = {
    content: Array.isArray(record.message.content) ? record.message.content : [{ type: 'text', text: String(record.message.content ?? '') }],
    is_error: Boolean(record.message.isError),
    ...(core !== undefined ? { core } : {}),
  };
  await ports.writer.putToolResult(toolUseId, raw);
  // C9: res:<id> is written; the driver dies before the toolResult context record is appended.
  maybeCrash('C9');
}

// The context event of a toolResult record: a user.custom_tool_result that names the caller's
// event when the result of a custom tool's call is the one the caller posted, an
// agent.mcp_tool_result for an MCP tool's call, else an agent.tool_result. A custom call closed
// some other way (superseded, interrupted) is an agent.tool_result, as on builtin.
async function toolResultEvent(ports, drive, record) {
  const toolUseId = record.message.toolCallId;
  if (toolUseId && drive.clientTools?.has(record.message.toolName)) {
    const res = await ports.log.events.byDedupe(drive.ref.sessionId, `res:${toolUseId}`).catch(() => null);
    if (res?.type === 'user.custom_tool_result') {
      return { type: 'user.custom_tool_result', body: { input_event_id: `sevt_${res.seq}`, record } };
    }
  }
  if (drive.mcpTools?.has(record.message.toolName)) return { type: 'agent.mcp_tool_result', body: { record } };
  return { type: 'agent.tool_result', body: { record } };
}

// A context entry for one record in a compaction batch: a reference to the record already in the
// active context (by message_id and seq, carrying the compaction's marker), or the record inline
// when it is new. A new `user` record is refused: inlining it would not write the input's `use:`
// consumption, so its input would be lost; this shape was never observed and fails loudly.
function entryFor(rec, located) {
  const id = rec?.message_id;
  const bare = stripArtifact(rec);
  for (const lr of located) {
    if (lr.record?.message_id !== id) continue;
    if (!deepEqual(stripArtifact(lr.record), bare)) break;
    const entry = { message_id: id, seq: lr.seq };
    if (rec.history_artifact !== undefined) entry.history_artifact = rec.history_artifact;
    return entry;
  }
  if (rec?.message?.role === 'user') {
    throw new Error(`mcode engine will not inline a user record (${id}) absent from the active context`);
  }
  return { record: rec };
}

function stripArtifact(rec) {
  if (!rec || typeof rec !== 'object') return rec;
  const { history_artifact, ...rest } = rec;
  return rest;
}

// Order-independent deep equality (object keys sorted), matching the store's reflect.DeepEqual.
function deepEqual(a, b) {
  return canonical(a) === canonical(b);
}

function canonical(v) {
  if (Array.isArray(v)) return `[${v.map(canonical).join(',')}]`;
  if (v && typeof v === 'object') {
    return `{${Object.keys(v)
      .sort()
      .map((k) => `${JSON.stringify(k)}:${canonical(v[k])}`)
      .join(',')}}`;
  }
  return JSON.stringify(v);
}

function mapRevisionConflict(H, err) {
  if (err?.name === 'RevisionConflictError' || /revision/i.test(String(err?.message ?? ''))) {
    return new H.HistoryMutationError('revision-conflict', 'Canonical history revision changed before the write');
  }
  return err;
}
