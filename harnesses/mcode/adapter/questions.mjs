// The core's question port (UserQuestionHost). The core builds its own ask_user tool from it, with
// its own schema, description and results; the port only puts the question on the session and reads
// the answer back, as builtin's ask_user does for clients. A question is an agent.custom_tool_use
// (req:<id>) named ask_user. A sync one waits on the user: the thread idles requires_action listing
// it, and the user.custom_tool_result the caller posts commits res:<id>, which is the answer. An
// async one returns at once, and an answer posted later arrives as a message. Its request id is the
// tool call id, so a re-run after a crash or a hold finds the question already asked and its answer
// once posted.
import { waitForUser, supersededByUser } from './approvals.mjs';

const STOPPED = 'The turn stopped before the question was answered.';

export function createQuestions(drive, ledger) {
  const ports = drive.ports;
  const sid = drive.ref.sessionId;

  // The outcome once the call is closed: the caller's answer, or unanswered when an earlier run of
  // this call closed it without one.
  const closed = async (X) => {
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
      const question = withIds(input);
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
      const now = await closed(X);
      if (now) return now;
      // A newer user message closes the question unanswered; the turn takes the message as steering.
      if (await supersededByUser(ports)) return { kind: 'new_message' };
      const answer = await waitForUser(drive, X, () => closed(X));
      if (answer.interrupted) throw new Error(STOPPED);
      return answer.value ?? { kind: 'new_message' };
    },
  };
}

// The question as clients read builtin's: every step and option has the id an answer names (the
// core's schema leaves them optional, "generated when omitted"), filled the same way on every run
// and kept where the model gave a unique one, and a multiple-choice step says multiSelect.
export function withIds(input) {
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
