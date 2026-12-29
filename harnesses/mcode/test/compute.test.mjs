import test from 'node:test';
import assert from 'node:assert/strict';
import { callContext, createOpsCompute } from '../adapter/compute.mjs';
import { createRunnerPorts } from '../adapter/runner-ports.mjs';

function pendingCommand(t) {
  const detach = new AbortController();
  const interrupt = new AbortController();
  const drive = {
    scopeId: 'scope',
    ref: { sessionId: 'session', threadId: 'main' },
    layout: { workspace: '/workspace', home: '/home' },
    waits: { ops: 0 },
    fence: { state: 'live' },
    detach,
  };
  const cancellations = [];
  const polls = [];
  drive.ports = createRunnerPorts({
    call(method, params, signal) {
      if (method === 'runner.sandbox.cancelOp') {
        cancellations.push(params);
        return Promise.resolve('ok');
      }
      assert.equal(method, 'runner.sandbox.op');
      return new Promise((resolve, reject) => {
        const onAbort = () => reject(signal.reason);
        signal.addEventListener('abort', onAbort, { once: true });
        polls.push({
          params,
          signal,
          finish(reply) {
            signal.removeEventListener('abort', onAbort);
            resolve(reply);
          },
        });
      });
    },
  }, drive);
  const compute = createOpsCompute(drive);
  const command = callContext.run({ toolUseId: 'call_1', run: { seq: 0 } }, () =>
    compute.process.exec('echo hello', { signal: interrupt.signal }));
  t.after(() => detach.abort());
  return { drive, command, interrupt, cancellations, polls };
}

test('an interrupt bounds a sandbox poll already waiting for an operation', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'], now: 1 });
  const { drive, command, interrupt, cancellations, polls } = pendingCommand(t);
  // Observe rejection now so regression failures can still clean up the in-flight call.
  const outcome = command.catch((error) => error);
  assert.equal(polls[0].params.wait_ms, 20_000);

  interrupt.abort();
  assert.deepEqual(cancellations.map(({ tool_use_id, seq }) => [tool_use_id, seq]), [['call_1', 0]]);
  t.mock.timers.tick(4_999);
  assert.equal(polls[0].signal.aborted, false);
  t.mock.timers.tick(1);
  assert.equal(polls[0].signal.aborted, true);
  assert.equal((await outcome).name, 'AbortError');
  assert.equal(drive.detach.signal.aborted, false);
  assert.equal(drive.waits.ops, 0);
});

test('an interrupted sandbox poll still returns a result before the deadline', async (t) => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'], now: 1 });
  const { drive, command, interrupt, cancellations, polls } = pendingCommand(t);
  interrupt.abort();
  t.mock.timers.tick(4_999);
  const result = { stdout: '', stderr: '', exitCode: null };
  polls[0].finish({ state: 'done', result });
  assert.deepEqual(await command, result);
  t.mock.timers.tick(1);
  assert.equal(polls[0].signal.aborted, false);
  assert.equal(cancellations.length, 1);
  assert.equal(drive.waits.ops, 0);
});

test('a fenced drive detaches immediately without cancelling the sandbox operation', async (t) => {
  const { drive, command, interrupt, cancellations, polls } = pendingCommand(t);
  drive.fence.state = 'fenced';
  interrupt.abort();
  drive.detach.abort();
  await assert.rejects(command, { name: 'AbortError' });
  assert.equal(polls[0].signal.aborted, true);
  assert.deepEqual(cancellations, []);
  assert.equal(drive.waits.ops, 0);
});
