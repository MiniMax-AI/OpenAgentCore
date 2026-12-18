// The approval port. The core calls request(X) for an ask tool before running it. The adapter
// answers from events: a confirmation allow/deny resolves it; a pending interrupt or a newer user
// message denies it; otherwise it records the ask (req:<id>), marks the thread requires_action
// once, and waits for the confirmation (woken by the ring, with a poll as a backstop). A hold or a
// cancel fences the drive and rejects the wait, so the adapter abandons with the ask recorded and
// a later drive resumes it.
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

      await ensureRequiresAction(drive);

      drive.waits.approvals.add(X);
      try {
        return await waitForConfirmation(drive, X, confirmationOf, () => supersededByUser(ports));
      } finally {
        drive.waits.approvals.delete(X);
      }
    },
  };
}

// Writes session.status_idle{requires_action} once per drive, listing the asked calls.
async function ensureRequiresAction(drive) {
  if (drive.requiresActionWritten) return;
  drive.requiresActionWritten = true;
  // Reset so a RUNNING event after the confirmation writes status_running again.
  drive.statusRunning = false;
  await drive.ports.writer
    .append([{ type: 'session.status_idle', affects: '', body: { stop_reason: { type: 'requires_action' } } }], {})
    .catch(() => {});
}

// Whether an unconsumed user message (new steering) is waiting; the turn's own input is already
// consumed, so one here supersedes the ask as on builtin.
async function supersededByUser(ports) {
  const inputs = await ports.log.unconsumedInputs().catch(() => []);
  return (Array.isArray(inputs) ? inputs : []).some((e) => e?.type === 'user.interrupt' || e?.type === 'user.message');
}

// Resolves when the confirmation arrives (woken by the ring, polled as a backstop), denies when a
// new user message supersedes the ask or an interrupt lands, or rejects when the drive is fenced.
function waitForConfirmation(drive, toolUseId, confirmationOf, superseded) {
  return new Promise((resolve, reject) => {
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
        finish(reject, new Error('drive fenced before approval'));
        return;
      }
      if (drive.interrupted) {
        finish(resolve, 'deny');
        return;
      }
      const c = await confirmationOf(toolUseId).catch(() => undefined);
      if (c === 'allow') finish(resolve, 'allowOnce');
      else if (c === 'deny') finish(resolve, 'deny');
      else if (await superseded().catch(() => false)) finish(resolve, 'deny');
    };
    const onBell = () => void check();
    drive.bell.add(onBell);
    const timer = setInterval(() => void check(), 200);
    void check();
  });
}
