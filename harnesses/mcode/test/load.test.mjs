// U0: the built core imports and createHarness runs. The core bundle (core/harness.mjs with its
// three side files) is build output; build it first with `node build/build-core.mjs <checkout>
// core core.lock.json`. CI builds it in the Dockerfile stage and this test runs against it.
import test from 'node:test';
import assert from 'node:assert/strict';
import { existsSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
import { dirname, join } from 'node:path';

const here = dirname(fileURLToPath(import.meta.url));
const coreEntry = join(here, '..', 'core', 'harness.mjs');

test('the core bundle and its side files are present', () => {
  for (const f of ['harness.mjs', 'quickjs-worker.js', 'emscripten-module.wasm', 'photon_rs_bg.wasm']) {
    assert.ok(existsSync(join(here, '..', 'core', f)), `missing core/${f}; run build/build-core.mjs first`);
  }
});

test('the core bundle exports the harness factory and the two tools folded into it', async () => {
  const H = await import(coreEntry);
  // The harness and its history/skills/usage/continuation mechanisms the adapter builds on.
  for (const name of [
    'createHarness',
    'createSinkCanonicalHistory',
    'createSkillReceiptStore',
    'createComputeCoreTools',
    'planPromptSkillCatalog',
    'inspectContinuationHistory',
    'semanticHistoryRevision',
    'sanitizePtcSafetyHistoryMessage',
    'HistoryMutationError',
  ]) {
    assert.equal(typeof H[name], 'function', `core exports ${name}`);
  }
  assert.equal(typeof H.UNBOUNDED_HARNESS_LIMITS, 'object', 'core exports UNBOUNDED_HARNESS_LIMITS');
  assert.equal(typeof H.historyArtifactCodec, 'object', 'core exports historyArtifactCodec');
  // The skill and web_fetch tools and the binder, added by build-core.mjs's combined entry. These
  // are not in the harness index, so their presence proves the extra entry built into the bundle.
  assert.equal(typeof H.LocalSkillTool, 'function', 'core bundle exports LocalSkillTool');
  assert.equal(typeof H.LocalWebFetchTool, 'function', 'core bundle exports LocalWebFetchTool');
  assert.equal(typeof H.toRuntimeTool, 'function', 'core bundle exports toRuntimeTool');
});

test('createHarness builds a harness from the core bundle', async () => {
  const H = await import(coreEntry);
  assert.equal(typeof H.createHarness, 'function', 'core exports createHarness');
  assert.equal(typeof H.UNBOUNDED_HARNESS_LIMITS, 'object', 'core exports UNBOUNDED_HARNESS_LIMITS');

  const harness = H.createHarness({
    policy: { toolCatalog: { skillReceipts: H.createSkillReceiptStore() }, cliProductPolicy: true },
    compaction: {
      compactionTriggerAt: () => undefined,
      toolResults: () => undefined,
      checkpointRequestMessages: (messages) => messages,
    },
    pools: { disposeSession: async () => undefined },
    limits: H.UNBOUNDED_HARNESS_LIMITS,
    closeDrainTimeoutMs: 0,
    observability: {
      logger: { debug() {}, info() {}, warn() {}, error() {} },
      observeLLMRequest: () => () => undefined,
    },
  });

  assert.equal(typeof harness.run, 'function', 'harness.run');
  assert.equal(typeof harness.compact, 'function', 'harness.compact');
  assert.ok(harness.history, 'harness.history');
  assert.equal(typeof harness.lifecycle.close, 'function', 'harness.lifecycle.close');
  await harness.lifecycle.close();
});
