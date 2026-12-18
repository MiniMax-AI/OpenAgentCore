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
// `core`, stashed by the gate (calls.mjs), so a re-run returns the exact object the model saw.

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
            type: 'user.message',
            affects: 'context',
            ...(seq ? { dedupeKey: `use:${threadId}:sevt_${seq}` } : {}),
            body: { ...(seq ? { input_event_id: `sevt_${seq}` } : {}), record },
          });
        } else if (role === 'toolResult') {
          await commitToolResultFact(ports, drive, record);
          events.push({
            type: 'agent.tool_result',
            affects: 'context',
            toolUseId: record.message.toolCallId,
            body: { record },
          });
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
      if (events.some((e) => e.type === 'agent.tool_result')) maybeCrash('C10');
      logEvent({ op: 'history.append', sessionId, revision: input.expectedRevision, count: events.length });
    },

    // Part 1 keeps compaction and rewind off (compactionTriggerAt returns undefined, holds are the
    // adapter's). These paths replace or archive the active history, which OAC's append-only
    // context log has no primitive for, so they fail loudly rather than silently drop history.
    listArchives: async () => [],
    readArchive: async () => {
      throw new Error('mcode engine (part 1) does not read history archives');
    },
    commit: async () => {
      throw new Error('mcode engine (part 1) does not support canonical history commit (compaction/rewind)');
    },
    saveRewindStage: async () => {
      throw new Error('mcode engine (part 1) does not support history rewind staging');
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

function mapRevisionConflict(H, err) {
  if (err?.name === 'RevisionConflictError' || /revision/i.test(String(err?.message ?? ''))) {
    return new H.HistoryMutationError('revision-conflict', 'Canonical history revision changed before the write');
  }
  return err;
}
