// HostBinding.accounting: one `span.model_request_end` per physical model request, with its token
// counts, for every scope the core meters (the agent turn and compaction). The core calls the
// recorder's `recordAttempts` after each attempt reports its receipt and `settle` once with every
// attempt; both write the same spans. Each span is keyed `mr:<callId>:<attempt>` and written with
// `postEvent`, which returns the stored row on a repeat, so an attempt delivered twice (both
// callbacks, or a re-run in a new driver) is one event. That is the exactly-once guarantee: the
// key is the physical request's own identity, so a retried logical call writes one span per
// attempt and a crash-and-rerun never doubles a request's tokens.
//
// No start span is written. The core's `observeLLMRequest` names only the session, turn, model and
// caller, not this `<callId>:<attempt>`, so a start span could not share the end span's id; pairing
// by order would be wrong across retries and crashes. The trace view therefore draws no model span
// for mcode, which the usage fold does not need (it reads the end spans directly).

import { maybeCrash } from './crash.mjs';

export function createTurnUsageRecorder(drive) {
  const write = async (scope, attempt) => {
    if (!attempt || drive.fence.state !== 'live') return;
    // K1: the checkpoint request settled, but the driver dies before its span and the commit. The
    // next drive finds the context unchanged and compacts again.
    if (scope === 'compaction') maybeCrash('K1');
    const id = `${attempt.callId}:${attempt.requestAttempt}`;
    const usage = attempt.usage || {};
    const body = {
      model_request_id: id,
      model: drive.llm.model || '',
      model_usage: {
        input_tokens: usage.input || 0,
        output_tokens: usage.output || 0,
        cache_read_input_tokens: usage.cacheRead || 0,
        cache_creation_input_tokens: usage.cacheWrite || 0,
      },
      scope,
      outcome: attempt.outcome,
      usage_complete: Boolean(attempt.usageComplete),
      // The trace view draws a request as failed only on stop_reason "error"; mark any non-success.
      ...(attempt.outcome !== 'success' ? { stop_reason: 'error' } : {}),
    };
    // Recorder writes are best effort: the core swallows a throw, and the dedupe key makes a retry
    // in this drive or a later one idempotent.
    await drive.ports.log
      .postEvent({ type: 'span.model_request_end', affects: '', dedupeKey: `mr:${id}`, body })
      .catch(() => {});
  };

  const writeAll = async (scope, callId, attempts) => {
    for (const a of attempts || []) await write(scope, { ...a, callId });
  };

  return {
    recordAttempts: async (input) => writeAll(input.scope, input.callId, input.attempts),
    settle: async (input) => writeAll(input.scope, input.callId, input.attempts),
  };
}
