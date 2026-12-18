// The approval port. The core calls request(X) for an ask tool before running it. The adapter
// answers from events: a confirmation allow/deny resolves it; a pending interrupt or a newer user
// message denies it; otherwise it records the ask (req:<id>) and waits on the user for it
// (waitForUser). A hold or a cancel fences the drive and rejects the wait, so the adapter abandons
// with the ask recorded and a later drive resumes it.
export function createApproval(drive, ledger) {
  const ports = drive.ports;
  const sid = drive.ref.sessionId;
  const threadId = drive.ref.threadId;

  const confirmationOf = async (toolUseId) => {
    const ev = await ports.log.events.byDedupe(sid, `cfm:${threadId}:${toolUseId}`).catch(() => null);
    return ev?.body?.result;
  };

  return {
    request: async (input) => {
      const X = input.toolCallId;
      const name = input.toolName;

      const existing = await confirmationOf(X);
      if (existing === 'allow') return 'allowOnce';
      if (existing === 'deny') return 'deny';

      // A pending interrupt or a newer unconsumed user message supersedes the ask and denies it,
      // as on builtin. The turn's own input is already consumed, so any user.message here is new.
      if (await supersededByUser(ports)) return 'deny';

      const f = await ledger.facts(X);
      if (f.result !== undefined) return 'deny';
      if (!f.requested) await ledger.request(X, name, input.toolInput, 'ask');

      const answer = await waitForUser(drive, X, async () => {
        const c = await confirmationOf(X);
        if (c === 'allow') return 'allowOnce';
        if (c === 'deny') return 'deny';
        return undefined;
      });
      return answer.value ?? 'deny';
    },
  };
}

// Waits on the user for call X: an ask's confirmation, or the result of a tool the caller runs.
// It marks the thread requires_action, listing every call the drive waits on, and resolves with
// {value} once answer() gives one (woken by the ring, polled as a backstop), {superseded} when a
// newer user message supersedes the call, or {interrupted} on an interrupt. A fenced drive rejects.
// While it waits the hold watchdog counts it, so a wait past the hold abandons the drive and a
// later drive asks again. When the last wait ends and the turn goes on, the thread is running
// again, as it is when builtin's next drive starts.
export async function waitForUser(drive, X, answer) {
  drive.waits.approvals.add(X);
  let outcome;
  try {
    drive.statusRunning = false;
    await drive.ports.writer
      .append([{ type: 'session.status_idle', affects: '', body: { stop_reason: { type: 'requires_action', event_ids: [...drive.waits.approvals] } } }], {})
      .catch(() => {});
    outcome = await new Promise((resolve, reject) => {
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
        if (drive.fence.state === 'fenced' || drive.cancelled) {
          finish(reject, new Error('drive fenced while waiting on the user'));
          return;
        }
        if (drive.interrupted) {
          finish(resolve, { interrupted: true });
          return;
        }
        const v = await answer().catch(() => undefined);
        if (v !== undefined) finish(resolve, { value: v });
        else if (await supersededByUser(drive.ports).catch(() => false)) finish(resolve, { superseded: true });
      };
      const onBell = () => void check();
      drive.bell.add(onBell);
      const timer = setInterval(() => void check(), 200);
      void check();
    });
    return outcome;
  } finally {
    drive.waits.approvals.delete(X);
    if (outcome && !outcome.interrupted && drive.waits.approvals.size === 0 && !drive.statusRunning) {
      drive.statusRunning = true;
      await drive.ports.writer.append([{ type: 'session.status_running', affects: '', body: {} }], {}).catch(() => {});
    }
  }
}

// Whether an unconsumed user message (new steering) is waiting; the turn's own input is already
// consumed, so one here supersedes the ask as on builtin.
export async function supersededByUser(ports) {
  const inputs = await ports.log.unconsumedInputs().catch(() => []);
  return (Array.isArray(inputs) ? inputs : []).some((e) => e?.type === 'user.interrupt' || e?.type === 'user.message');
}
