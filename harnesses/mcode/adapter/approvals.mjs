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

      const f = await ledger.facts(X, name, input.toolInput);
      if (f.permission === 'deny' || f.confirmation === 'deny') return 'deny';
      if (f.confirmation === 'allow') return 'allowOnce';

      if (await supersededByUser(ports)) return 'deny';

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

export async function supersededByUser(ports) {
  const inputs = await ports.log.unconsumedInputs().catch(() => []);
  return (Array.isArray(inputs) ? inputs : []).some((e) => e?.type === 'user.interrupt' || e?.type === 'user.message');
}
