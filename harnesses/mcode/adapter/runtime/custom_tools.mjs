import { InvalidInputError, ToolCallClosedError } from './errors.mjs';

function validateAndFormatAskUser(steps, answerPayload) {
  if (!Array.isArray(steps) || steps.length === 0) {
    throw new InvalidInputError('ask_user tool call has no steps to validate against');
  }
  if (!Array.isArray(answerPayload.answers)) {
    throw new InvalidInputError('ask_user payload must include answers array');
  }
  const stepMap = new Map();
  for (const s of steps) {
    if (s && s.id) stepMap.set(s.id, s);
  }
  const lines = ['<questionnaire-response>'];
  for (const ans of answerPayload.answers) {
    const step = stepMap.get(ans?.stepId);
    if (!step) {
      throw new InvalidInputError(`unknown ask_user stepId: ${String(ans?.stepId ?? '')}`);
    }
    const optMap = new Map();
    for (const opt of step.options || []) {
      if (opt && opt.id) optMap.set(opt.id, opt);
    }
    const selectedIds = Array.isArray(ans.selectedOptionIds) ? ans.selectedOptionIds : [];
    if (!step.multiSelect && selectedIds.length > 1) {
      throw new InvalidInputError(`step ${step.id} does not allow multiple selections`);
    }
    const labels = [];
    for (const oid of selectedIds) {
      const opt = optMap.get(oid);
      if (!opt) {
        throw new InvalidInputError(`unknown optionId ${String(oid)} for step ${step.id}`);
      }
      labels.push(opt.label || oid);
    }
    if (ans.selectedOther && ans.otherText) {
      labels.push(`Other: ${String(ans.otherText)}`);
    }
    lines.push(`  <answer step="${step.id}">${labels.join(', ') || '(empty)'}</answer>`);
  }
  lines.push('</questionnaire-response>');
  return lines.join('\n');
}

function normalizeContentBlocks(content, overrideText = undefined) {
  if (overrideText !== undefined) {
    return [{ type: 'text', text: overrideText }];
  }
  if (typeof content === 'string') {
    return [{ type: 'text', text: content }];
  }
  if (Array.isArray(content) && content.length > 0) {
    return content;
  }
  return [{ type: 'text', text: '' }];
}

export async function submitCustomToolResult(answerStore, ref, input) {
  const toolUseId = String(input?.custom_tool_use_id ?? '').trim();
  if (!toolUseId) {
    throw new InvalidInputError('custom_tool_use_id is required');
  }
  const useEv = await answerStore.toolUse(ref.sessionId, toolUseId);
  if (!useEv || useEv.type !== 'agent.custom_tool_use') {
    throw new InvalidInputError(`No pending custom tool call ${toolUseId} in session ${ref.sessionId}`);
  }
  const targetRef = { sessionId: ref.sessionId, threadId: useEv.threadId || ref.threadId || 'main' };

  let formattedText;
  let dismissed = false;
  const isAskUser = useEv.body?.name === 'ask_user';
  const rawContent = Array.isArray(input?.content) ? input.content : [];
  const firstText = rawContent.find((b) => b?.type === 'text' && typeof b.text === 'string')?.text;

  if (isAskUser && typeof firstText === 'string') {
    let parsed = null;
    try {
      const candidate = JSON.parse(firstText);
      if (candidate && typeof candidate === 'object' && !Array.isArray(candidate)) {
        parsed = candidate;
      }
    } catch {
      parsed = null;
    }
    if (parsed && (parsed.dismissed === true || Array.isArray(parsed.answers))) {
      if (parsed.dismissed === true) {
        dismissed = true;
      } else {
        formattedText = validateAndFormatAskUser(useEv.body?.input?.steps, parsed);
      }
    }
  }

  // Determine whether the tool call is still actively waiting for sync claim or already superseded/async.
  const isAsync = useEv.body?.input?.async === true || useEv.body?.executor !== 'client';
  let supersededByLaterInput = false;
  if (!isAsync) {
    const ctxHead = await answerStore.context(targetRef);
    const recs = Array.isArray(ctxHead?.records) ? ctxHead.records : [];
    for (const r of recs) {
      if ((r?.seq ?? 0) > (useEv.seq ?? 0) && r?.record?.message?.role === 'user') {
        supersededByLaterInput = true;
        break;
      }
    }
  }

  const normalizedBlocks = normalizeContentBlocks(input?.content, formattedText);
  const bodyObj = {
    type: 'user.custom_tool_result',
    custom_tool_use_id: toolUseId,
    content: normalizedBlocks,
    ...(input?.is_error ? { is_error: true } : {}),
  };

  const stillWaitingSync = !isAsync && !supersededByLaterInput && !dismissed;
  if (stillWaitingSync) {
    return answerStore.recordClientToolResult(targetRef, {
      toolUseId,
      body: bodyObj,
      claim: {
        result: {
          content: normalizedBlocks,
          is_error: Boolean(input?.is_error),
        },
      },
      otherwise: 'message',
    });
  }

  return answerStore.recordClientToolResult(targetRef, {
    toolUseId,
    body: bodyObj,
    otherwise: dismissed ? 'dropped' : 'message',
  });
}
