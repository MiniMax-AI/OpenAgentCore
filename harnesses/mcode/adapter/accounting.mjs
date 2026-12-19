// HostBinding.accounting: each physical model request gets a `span.model_request_end` with its
// token counts and, where the core gives a moment it is sent, a `span.model_request_start`. Both
// carry the request's own id, `<callId>:<attempt>`, and name the model config that served it.
//
// A request of the agent scope goes through the core's request lifecycle: `beforeAttempt` runs
// just before each attempt is handed to the transport, and writes the start. A compaction request
// goes through the counting-only usage recorder, which has no such moment, so it gets an end only.
// Both write the end from `recordAttempts`, after each attempt reports its receipt, and again from
// `settle`, once with every attempt.
//
// Each span is written with `postEvent` under a dedupe key made of the id (`mrs:` for the start,
// `mr:` for the end), which returns the stored row on a repeat. An attempt delivered twice (both
// callbacks, or a re-run in a new driver) is one event, a retried logical call writes one pair per
// attempt, and a crash-and-rerun never doubles a request's tokens. Writes are best effort: a
// failed one never fails the request.

import { maybeCrash } from './crash.mjs';

function servedBy(drive) {
  const llm = drive.llm || {};
  return { model: llm.model || '', ...(llm.model_alias ? { model_alias: llm.model_alias } : {}) };
}

function post(drive, type, dedupeKey, body) {
  return drive.ports.log.postEvent({ type, affects: '', dedupeKey, body }).catch(() => {});
}

function writeStart(drive, scope, callId, requestAttempt) {
  if (drive.fence.state !== 'live') return;
  const id = `${callId}:${requestAttempt}`;
  return post(drive, 'span.model_request_start', `mrs:${id}`, { model_request_id: id, ...servedBy(drive), scope });
}

function writeEnd(drive, scope, attempt) {
  if (!attempt || drive.fence.state !== 'live') return;
  if (scope === 'compaction') maybeCrash('compaction-answered');
  const id = `${attempt.callId}:${attempt.requestAttempt}`;
  const usage = attempt.usage || {};
  return post(drive, 'span.model_request_end', `mr:${id}`, {
    model_request_id: id,
    ...servedBy(drive),
    model_usage: {
      input_tokens: usage.input || 0,
      output_tokens: usage.output || 0,
      cache_read_input_tokens: usage.cacheRead || 0,
      cache_creation_input_tokens: usage.cacheWrite || 0,
    },
    scope,
    outcome: attempt.outcome,
    usage_complete: Boolean(attempt.usageComplete),
    ...(attempt.outcome !== 'success' ? { stop_reason: 'error' } : {}),
  });
}

async function writeEnds(drive, scope, callId, attempts) {
  for (const a of attempts || []) await writeEnd(drive, scope, { ...a, callId });
}

export function createTurnUsageRecorder(drive) {
  return {
    recordAttempts: async (input) => writeEnds(drive, input.scope, input.callId, input.attempts),
    settle: async (input) => writeEnds(drive, input.scope, input.callId, input.attempts),
  };
}

// Unlike the recorder, every method of a request lifecycle is a barrier on the request path, where
// a throw fails the request: each one swallows its own.
export function createRequestLifecycle(drive) {
  const guard = (write) => async (input) => {
    try {
      await write(input);
    } catch {}
  };
  return {
    admit: async () => ({ kind: 'send', tools: 'all' }),
    beforeAttempt: guard((input) => writeStart(drive, 'agent', input.callId, input.requestAttempt)),
    recordAttempts: guard((input) => writeEnds(drive, 'agent', input.callId, input.attempts)),
    settle: guard((input) => writeEnds(drive, 'agent', input.callId, input.attempts)),
  };
}
