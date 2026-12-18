// The core's event projectors mapped onto OAC session events. The core emits runtime events (a
// session status, a stream delta) and history-committed notices; the adapter turns the first
// RUNNING into one `status_running` for the drive and streaming text into previews. The drive
// writes the terminal status (idle/yielded) itself, so the session projector only reports the
// terminal outcome back to the core.
//
// RuntimeEventType: 1 STREAM_RESP, 2 ACTION_REQUIRED, 3 SESSION_STATUS, 4 TURN_TERMINAL.
// RuntimeEventStatus: 1 RUNNING, 2 WAITING_ACTION, 3 IDLE, 4 FAILED, 5 ABORTED, 6 COMPLETED.

export function createEventPorts(getDrive, logEvent = () => {}) {
  const terminalOf = (event) => {
    if (event?.type !== 3) return { terminal: false };
    switch (event?.payload?.status) {
      case 6:
        return { terminal: true, outcome: 'completed' };
      case 4:
        return { terminal: true, outcome: 'failed' };
      case 5:
        return { terminal: true, outcome: 'aborted' };
      default:
        return { terminal: false };
    }
  };

  const session = {
    projectRuntimeEvent: async ({ event }) => {
      const drive = getDrive();
      // The first RUNNING status of the drive becomes one status_running event.
      if (drive && event?.type === 3 && event?.payload?.status === 1 && !drive.statusRunning) {
        drive.statusRunning = true;
        try {
          await drive.ports.writer.append([{ type: 'session.status_running', affects: '', body: {} }], {});
        } catch (err) {
          logEvent({ op: 'status_running.failed', message: String(err?.message ?? err) });
        }
      }
      return terminalOf(event);
    },
  };

  // The core streams assistant deltas as RuntimeEventType 1 (STREAM_RESP), whose payload carries a
  // JSON string `stream_resp` of `{type, agent_message_chunk}`. type 6 is a streaming chunk; the
  // adapter maps its thinking_content and msg_content to builtin's preview entries so PreviewToCMA
  // turns them into event_start and event_delta frames. The chunk's msg_id equals the record's
  // message_id (alignAssistantMessageIds), so the preview ids match the committed events'. tool
  // call chunks and the final agent_message (type 2) emit nothing, as on builtin. Previews belong
  // to the session, not a thread, so only main streams them: a child's would reset main's.
  const stream = {
    projectRuntimeEvent: async ({ event }) => {
      const drive = getDrive();
      if (!drive || event?.type !== 1 || drive.ref.threadId !== 'main') return undefined;
      const chunk = parseChunk(event);
      if (!chunk) return undefined;
      const entries = previewEntries(drive, chunk);
      if (entries.length === 0) return undefined;
      // Previews are best effort: a failed preview never fails the turn.
      try {
        await drive.ports.previews.append(drive.ref.sessionId, entries);
      } catch {
        /* ignore preview failures */
      }
      return undefined;
    },
  };

  const ignore = async () => undefined;

  const events = {
    projectors: {
      session: { projectRuntimeEvent: session.projectRuntimeEvent },
      messages: { projectRuntimeEvent: ignore, projectHistoryCommitted: ignore },
      stream: { projectRuntimeEvent: stream.projectRuntimeEvent },
      turnFacts: { projectRuntimeEvent: ignore, projectHistoryCommitted: ignore },
    },
    historyFailures: {
      projectHistoryFailure: async (input) => logEvent({ op: 'history.failure', input: safeShallow(input) }),
    },
  };

  return { events };
}

// The agent_message_chunk of a STREAM_RESP event, or null. The payload's stream_resp is a JSON
// string; only a type-6 chunk carries streaming content.
function parseChunk(event) {
  const raw = event?.payload?.stream_resp;
  if (typeof raw !== 'string') return null;
  let sr;
  try {
    sr = JSON.parse(raw);
  } catch {
    return null;
  }
  if (sr?.type !== 6 || !sr.agent_message_chunk) return null;
  return sr.agent_message_chunk;
}

// The builtin-shaped preview entries for one chunk, tracking per-message stream state on the drive:
// a `start` opens a message's previews (resetting the channel), `thinking_start`/`thinking_delta`
// and `text_start`/`text_delta` carry the content, and `done` closes it. The thinking index counts
// thinking runs in the message from 0, the same index projection.go gives the committed events.
function previewEntries(drive, chunk) {
  const msgId = chunk.msg_id;
  if (!msgId) return [];
  if (!drive.previewState) drive.previewState = new Map();
  let st = drive.previewState.get(msgId);
  const out = [];
  if (!st) {
    st = { thinkingIndex: -1, inThinking: false, textStarted: false };
    drive.previewState.set(msgId, st);
    out.push({ type: 'start', msg_id: msgId, index: 0 });
  }
  if (typeof chunk.thinking_content === 'string' && chunk.thinking_content.length > 0) {
    if (!st.inThinking) {
      st.inThinking = true;
      st.thinkingIndex += 1;
      out.push({ type: 'thinking_start', msg_id: msgId, index: st.thinkingIndex });
    }
    out.push({ type: 'thinking_delta', msg_id: msgId, index: st.thinkingIndex, delta: chunk.thinking_content });
  } else if (typeof chunk.msg_content === 'string' && chunk.msg_content.length > 0) {
    st.inThinking = false;
    if (!st.textStarted) {
      st.textStarted = true;
      out.push({ type: 'text_start', msg_id: msgId, index: 0 });
    }
    out.push({ type: 'text_delta', msg_id: msgId, index: 0, delta: chunk.msg_content });
  } else if (chunk.finish === true) {
    out.push({ type: 'done', msg_id: msgId, index: 0 });
  } else {
    // A tool_calls chunk or an empty chunk: nothing to preview.
    return [];
  }
  return out;
}

function safeShallow(value) {
  try {
    return JSON.parse(JSON.stringify(value, (_k, v) => (v instanceof Error ? { name: v.name, message: v.message } : v)));
  } catch {
    return String(value);
  }
}
