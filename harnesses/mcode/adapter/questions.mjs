import { waitForUser, supersededByUser } from './wait-for-user.mjs';

const STOPPED = 'The turn stopped before the question was answered.';

export function createQuestions(drive, ledger) {
  const ports = drive.ports;
  const sid = drive.ref.sessionId;

  const outcomeIfClosed = async (X) => {
    const res = await ports.log.events.byDedupe(sid, `res:${X}`).catch(() => null);
    if (!res) return undefined;
    if (res.type !== 'user.custom_tool_result') return { kind: 'new_message' };
    const result = (await ledger.facts(X)).result;
    const content = textOf(result?.content);
    return result?.is_error ? { kind: 'dismissed', content } : { kind: 'answered', content };
  };

  return {
    featureEnable: false,
    begin: async (ctx, input, signal) => {
      if (signal?.aborted) throw new Error(STOPPED);
      const X = ctx?.toolCallId;
      if (!X) throw new Error('an ask_user call has no tool call id');
      const responseMode = input?.async === true ? 'async' : 'sync';
      const question = shapeForAnswerCheck(input);
      if (!(await ledger.facts(X)).requested) {
        // The core's rule: a question raised while the user's new message waits is not asked.
        if (await supersededByUser(ports)) return { suppressed: true, reason: 'user-steering-pending' };
        await ports.writer.append(
          [
            {
              type: 'agent.custom_tool_use',
              affects: '',
              dedupeKey: `req:${X}`,
              toolUseId: X,
              body: { tool_use_id: X, name: 'ask_user', tool_name: 'ask_user', input: question, executor: responseMode === 'sync' ? 'client' : 'loop' },
            },
          ],
          {},
        );
      }
      return { requestId: X, schemaVersion: 2, stepCount: question.steps.length, responseMode, policyOverridden: false };
    },
    await: async (handle, signal) => {
      const X = handle?.requestId;
      if (signal?.aborted) throw new Error(STOPPED);
      const now = await outcomeIfClosed(X);
      if (now) return now;
      if (await supersededByUser(ports)) return { kind: 'new_message' };
      const answer = await waitForUser(drive, X, () => outcomeIfClosed(X));
      if (answer.interrupted) throw new Error(STOPPED);
      return answer.value ?? { kind: 'new_message' };
    },
  };
}

// The core's schema leaves step and option ids optional, "generated when omitted".
export function shapeForAnswerCheck(input) {
  const steps = Array.isArray(input?.steps) ? input.steps : [];
  const stepIds = ids(steps, (i) => `q${i + 1}`);
  return {
    ...input,
    steps: steps.map((step, i) => {
      const id = stepIds[i];
      const options = Array.isArray(step?.options) ? step.options : [];
      const optionIds = ids(options, (j) => `${id}_opt${j + 1}`);
      return {
        ...step,
        id,
        ...(Array.isArray(step?.options) ? { options: options.map((o, j) => ({ ...o, id: optionIds[j] })) } : {}),
        ...(step?.selectionMode === 'multiple' ? { multiSelect: true } : {}),
      };
    }),
  };
}

function ids(items, fallback) {
  const given = (item) => (typeof item?.id === 'string' && item.id !== '' ? item.id : undefined);
  const reserved = new Set(items.map(given).filter(Boolean));
  const used = new Set();
  return items.map((item, i) => {
    let id = given(item);
    if (id === undefined || used.has(id)) {
      id = fallback(i);
      while (reserved.has(id) || used.has(id)) id = `${id}_`;
    }
    used.add(id);
    return id;
  });
}

function textOf(content) {
  if (typeof content === 'string') return content;
  return (Array.isArray(content) ? content : []).map((b) => (b?.type === 'text' ? String(b.text ?? '') : '')).join('');
}
