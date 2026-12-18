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

  const stream = {
    projectRuntimeEvent: async ({ event }) => {
      const drive = getDrive();
      if (!drive) return undefined;
      const text = streamText(event);
      if (!text) return undefined;
      // Previews are best-effort: a failed preview never fails the turn.
      try {
        await drive.ports.previews.append(drive.ref.sessionId, [
          { thread_id: drive.ref.threadId, kind: 'assistant_text', text },
        ]);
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

function streamText(event) {
  const p = event?.payload;
  if (!p) return '';
  if (typeof p.text === 'string') return p.text;
  if (typeof p.delta === 'string') return p.delta;
  if (p.delta && typeof p.delta.text === 'string') return p.delta.text;
  return '';
}

function safeShallow(value) {
  try {
    return JSON.parse(JSON.stringify(value, (_k, v) => (v instanceof Error ? { name: v.name, message: v.message } : v)));
  } catch {
    return String(value);
  }
}
