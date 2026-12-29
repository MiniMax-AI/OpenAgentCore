export async function waitForUser(drive, X, answer) {
  drive.waits.inputs.add(X);
  let outcome;
  try {
    drive.statusRunning = false;
    await drive.ports.writer
      .append([{ type: 'session.status_idle', affects: '', body: { stop_reason: { type: 'requires_action', event_ids: [...drive.waits.inputs] } } }], {})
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
      let checking = false;
      let checkQueued = false;
      const stopped = () => {
        if (!done && (drive.fence.state === 'fenced' || drive.cancelled)) {
          finish(reject, new Error('drive fenced while waiting on the user'));
        } else if (!done && drive.interrupted) {
          finish(resolve, { interrupted: true });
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
        do {
          checkQueued = false;
          const value = await answer().catch(() => undefined);
          if (stopped()) return;
          if (value !== undefined) {
            finish(resolve, { value });
            return;
          }
          const superseded = await supersededByUser(drive.ports).catch(() => false);
          if (stopped()) return;
          if (superseded) {
            finish(resolve, { superseded: true });
            return;
          }
        } while (checkQueued);
        checking = false;
      };
      const onBell = () => void check();
      drive.bell.add(onBell);
      const timer = setInterval(() => void check(), 200);
      void check();
    });
    return outcome;
  } finally {
    drive.waits.inputs.delete(X);
    if (outcome && !outcome.interrupted && drive.waits.inputs.size === 0 && !drive.statusRunning) {
      drive.statusRunning = true;
      await drive.ports.writer.append([{ type: 'session.status_running', affects: '', body: {} }], {}).catch(() => {});
    }
  }
}

export async function supersededByUser(ports) {
  const inputs = await ports.log.unconsumedInputs().catch(() => []);
  return (Array.isArray(inputs) ? inputs : []).some((e) => e?.type === 'user.interrupt' || e?.type === 'user.message');
}
