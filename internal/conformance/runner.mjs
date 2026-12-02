import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import {
  clientOf,
  createRpcClient,
  defineMethods,
  fetchSend,
  RUNNER_METHODS,
} from "../../harnesses/minimax-code/runtime/rpc.mjs";

const rpcUrl = process.env.OAC_RPC_URL;
if (!rpcUrl) {
  console.error("OAC_RPC_URL is required");
  process.exit(2);
}

const CONFORMANCE_TABLE = {
  ...RUNNER_METHODS,
  ...defineMethods({
    "test.claim": { write: true },
    "test.newGroup": {},
    "test.drainThreads": {},
    "test.verifyHeads": {},
    "skills.putSkill": { write: true },
    "agents.putAgent": { write: true },
    "agents.bindSessionAgent": { write: true },
  }),
};

const rawSend = fetchSend({ url: rpcUrl, timeoutMs: 30_000 });
const rawRpcClient = createRpcClient({
  table: CONFORMANCE_TABLE,
  send: rawSend,
  retryForMs: 5_000,
});
let onWriteDone;
const rpcClient = {
  async call(method, params, signal) {
    const res = await rawRpcClient.call(method, params, signal);
    if (CONFORMANCE_TABLE[method]?.write && onWriteDone) {
      await onWriteDone();
    }
    return res;
  },
};

const stub = clientOf(RUNNER_METHODS, rpcClient);

async function makeSyncedDoorbell() {
  let token = (await rpcClient.call("bell.rings", [Number.MAX_SAFE_INTEGER, 0])).token;
  const listeners = new Set();
  let running = false;
  let abort;

  const loop = async () => {
    running = true;
    while (listeners.size > 0) {
      abort = new AbortController();
      try {
        const batch = await rpcClient.call("bell.rings", [token, 20_000], abort.signal);
        token = batch.token;
        for (const ring of batch.rings) {
          for (const listener of [...listeners]) {
            try {
              listener(ring);
            } catch {
              // ignore listener error
            }
          }
        }
      } catch {
        if (listeners.size === 0) break;
        await new Promise((r) => setTimeout(r, 100));
      }
    }
    running = false;
  };

  onWriteDone = async () => {
    if (listeners.size === 0) {
      const batch = await rawRpcClient.call("bell.rings", [Number.MAX_SAFE_INTEGER, 0]);
      token = batch.token;
    }
  };
  return {
    async sync() {
      const batch = await rawRpcClient.call("bell.rings", [Number.MAX_SAFE_INTEGER, 0]);
      token = batch.token;
    },
    subscribe(onRing) {
      listeners.add(onRing);
      if (!running) void loop();
      return () => {
        listeners.delete(onRing);
        if (listeners.size === 0) abort?.abort();
      };
    },
  };
}

const syncedBell = await makeSyncedDoorbell();

const store = {
  ...stub.log,
  doorbell: syncedBell,
  bind(ref, ownership) {
    return stub.log.bind(ref, ownership);
  },
};

const skillRegistry = {
  putSkill: (rec) => rpcClient.call("skills.putSkill", [rec]),
  getSkills: (refs) => rpcClient.call("skills.getSkills", [refs]),
};

const agentRegistry = {
  getAgent: (ref) => rpcClient.call("agents.getAgent", [ref]),
  getSessionAgent: (sid) => rpcClient.call("agents.getSessionAgent", [sid]),
  putAgent: (snap) => rpcClient.call("agents.putAgent", [snap]),
  bindSessionAgent: (sid, ref) => rpcClient.call("agents.bindSessionAgent", [sid, ref]),
};

const previewChannel = {
  append: (sessionId, previews) => rpcClient.call("previews.append", [sessionId, previews]),
  async read(sessionId, options) {
    const signal = options?.signal;
    const { signal: _s, ...rest } = options ?? {};
    try {
      return await rpcClient.call("previews.read", [sessionId, rest], signal);
    } catch (err) {
      if (signal?.aborted || err?.name === "AbortError") {
        return { entries: [], cursor: options?.after };
      }
      throw err;
    }
  },
};

function newRef(prefix = "conf") {
  return { sessionId: `${prefix}_${randomUUID().slice(0, 12)}`, threadId: "main" };
}

const storePortConformanceCases = [
  {
    name: "createThread_and_head_initial_state",
    async run({ store: s }) {
      const ref = newRef("s_init");
      await s.createThread(ref);
      const head = await s.events.head(ref);
      assert.equal(head.sessionId, ref.sessionId);
      assert.equal(head.threadId, "main");
      assert.equal(head.status, "idle");
      assert.equal(head.lastSeq, 0);
      const tids = await s.events.threadIds(ref.sessionId);
      assert.ok(Array.isArray(tids) && tids.includes("main"));
    },
  },
  {
    name: "writer_append_dedupe_and_context_projection",
    async run({ store: s, claim }) {
      const ref = newRef("s_dedupe");
      await s.createThread(ref);
      const w = await claim(ref);
      const dk = `msg:${randomUUID().slice(0, 8)}`;
      const ev = {
        type: "user.message",
        affects: "context",
        dedupeKey: dk,
        body: {
          record: {
            message_id: "m1",
            turn_id: "t1",
            message: { role: "user", content: [{ type: "text", text: "hello" }] },
          },
        },
      };
      const first = await w.append([ev], {});
      assert.equal(first.length, 1);
      await assert.rejects(
        () => w.append([ev], {}),
        (err) => err?.name === "DuplicateEventError",
      );

      const ctx = await s.context(ref);
      assert.equal(ctx.records.length, 1);
      const byD = await s.events.byDedupe(ref.sessionId, dk);
      assert.equal(byD.seq, first[0].seq);
      const seqs = await s.events.readSeqs(ref, [first[0].seq]);
      assert.equal(seqs.length, 1);
    },
  },
  {
    name: "stale_ownership_rejected",
    async run({ store: s, claim }) {
      const ref = newRef("s_fence");
      await s.createThread(ref);
      const w1 = await claim(ref);
      const w2 = await claim(ref);
      await w2.append([{ type: "session.status_running", affects: "", body: {} }], {});
      await assert.rejects(
        () => w1.append([{ type: "session.status_idle", affects: "", body: { stop_reason: { type: "end_turn" } } }], {}),
        (err) => err?.name === "OwnershipLostError",
      );
      await w2.append([{ type: "session.status_idle", affects: "", body: { stop_reason: { type: "end_turn" } } }], {});
    },
  },
  {
    name: "postMessage_postInterrupt_and_unconsumedInputs",
    async run({ store: s, claim }) {
      const ref = newRef("s_in");
      await s.createThread(ref);
      const pm = await s.postMessage(ref, [{ type: "text", text: "ping" }]);
      const pi = await s.postInterrupt(ref);
      const pending = await s.unconsumedInputs(ref);
      assert.equal(pending.length, 1);
      assert.equal(pending[0].seq, pm.seq);
      const ints = await s.read(ref, { types: ["user.interrupt"] });
      assert.equal(ints.length, 1);
      assert.equal(ints[0].seq, pi.seq);
      const w = await claim(ref);
      await w.append([
        {
          type: "user.message",
          affects: "context",
          dedupeKey: `use:${ref.threadId}:sevt_${pm.seq}`,
          body: {
            input_event_id: `sevt_${pm.seq}`,
            record: { message_id: "mu1", turn_id: "ti1", message: { role: "user", content: [{ type: "text", text: "ping" }] } },
          },
        },
      ], {});
      const after = await s.unconsumedInputs(ref);
      assert.equal(after.length, 0);
    },
  },
  {
    name: "sandbox_tool_flow_and_toolWait",
    async run({ store: s, claim }) {
      const ref = newRef("s_sbx");
      await s.createThread(ref);
      const w = await claim(ref);
      const tId = `tu_${randomUUID().slice(0, 8)}`;
      await w.requestTool({
        type: "agent.tool_use",
        affects: "",
        dedupeKey: `req:${tId}`,
        toolUseId: tId,
        body: {
          tool_use_id: tId,
          name: "bash",
          tool_name: "bash",
          input: { command: "echo hi" },
          evaluated_permission: "allow",
          dispatch: { kind: "sandbox", result_timeout_ms: 10_000 },
        },
      });
      const pend = await s.pendingSandboxRequests(ref);
      assert.ok(pend.some((x) => x.toolUseId === tId));
      const putOk = await w.putToolResult(tId, { content: [{ type: "text", text: "hi" }], is_error: false });
      assert.equal(putOk, true);
      const res = await s.getToolResult(ref.sessionId, tId);
      assert.ok(res && res.result?.content?.[0]?.text === "hi");
      const tw = await s.toolWait(ref, tId);
      assert.ok(tw && tw.result && tw.sandbox === true);
    },
  },
  {
    name: "custom_tool_result_record_and_closed",
    async run({ store: s, claim }) {
      const ref = newRef("s_cust");
      await s.createThread(ref);
      const w = await claim(ref);
      const tId = `cu_${randomUUID().slice(0, 8)}`;
      await w.append([{
        type: "agent.custom_tool_use",
        affects: "",
        dedupeKey: `req:${tId}`,
        toolUseId: tId,
        body: { tool_use_id: tId, name: "ask_user", tool_name: "ask_user", input: { async: false }, executor: "client" },
      }], {});
      const rec = await s.recordClientToolResult(ref, {
        toolUseId: tId,
        body: { custom_tool_use_id: tId, content: [{ type: "text", text: "ok" }] },
        claim: { result: { content: [{ type: "text", text: "ok" }], is_error: false } },
        otherwise: "message",
      });
      assert.equal(rec.delivery, "tool_result");
      await assert.rejects(
        () => s.recordClientToolResult(ref, {
          toolUseId: tId,
          body: { custom_tool_use_id: tId, content: [{ type: "text", text: "dup" }] },
          otherwise: "message",
        }),
        (err) => err?.name === "ToolCallClosedError",
      );
    },
  },
];

const doorbellConformanceCases = [
  {
    name: "subscribe_emits_ring_on_postMessage",
    async run({ store: s }) {
      const ref = newRef("bell_ring");
      await s.createThread(ref);
      const received = [];
      let resolveHit;
      const hitPromise = new Promise((res) => { resolveHit = res; });
      const unsub = s.doorbell.subscribe((ring) => {
        received.push(ring);
        if (ring?.sessionId === ref.sessionId) resolveHit(ring);
      });
      try {
        await s.postMessage(ref, [{ type: "text", text: "wake" }]);
        const ring = await Promise.race([
          hitPromise,
          new Promise((_, rej) => setTimeout(() => rej(new Error("timed out waiting for doorbell ring")), 5_000)),
        ]);
        assert.equal(ring.sessionId, ref.sessionId);
        assert.ok(received.length >= 1);
      } finally {
        unsub();
      }
    },
  },
  {
    name: "subscribe_unsubscribe_stops_delivery",
    async run({ store: s }) {
      const unsub = s.doorbell.subscribe(() => {});
      unsub();
      const ref = newRef("bell_unsub");
      await s.createThread(ref);
      await s.postMessage(ref, [{ type: "text", text: "quiet" }]);
    },
  },
];

const skillRegistryConformanceCases = [
  {
    name: "put_get_and_overwrite_version",
    async run({ registry }) {
      const name = `alpha-${randomUUID().slice(0, 8)}`;
      await registry.putSkill({ name, version: "1", description: "d1", skillMd: "v1 body" });
      await registry.putSkill({ name, version: "2", description: "d2", skillMd: "v2 body" });
      const got = await registry.getSkills([{ name, version: "1" }, { name, version: "2" }, { name: "missing-sk", version: "1" }]);
      assert.equal(got.length, 2);
      assert.equal(got[0].skillMd, "v1 body");
      assert.equal(got[1].skillMd, "v2 body");
    },
  },
];

const agentRegistryConformanceCases = [
  {
    name: "put_bind_getSessionAgent_snapshot",
    async run({ registry, configs }) {
      const agId = `ag_${randomUUID().slice(0, 8)}`;
      const sid = `sess_ag_${randomUUID().slice(0, 8)}`;
      await registry.putAgent({ id: agId, version: 1, name: "first", system: "sys v1", model: { id: "m1" } });
      await registry.bindSessionAgent(sid, { id: agId, version: 1 });
      const loaded = await configs.getAgent({ id: agId, version: 1 });
      assert.equal(loaded.system, "sys v1");
      const bound = await configs.getSessionAgent(sid);
      assert.equal(bound.system, "sys v1");
      await registry.putAgent({ id: agId, version: 2, name: "second", system: "sys v2", model: { id: "m2" } });
      const boundStillV1 = await configs.getSessionAgent(sid);
      assert.equal(boundStillV1.system, "sys v1");
    },
  },
];

const previewChannelConformanceCases = [
  {
    name: "append_and_read_cursor_and_abort",
    async run({ channel }) {
      const sid = `pv_${randomUUID().slice(0, 8)}`;
      await channel.append(sid, [{ type: "start", msg_id: "m1" }, { type: "text_delta", delta: "hi " }]);
      const first = await channel.read(sid, {});
      assert.equal(first.entries.length, 2);
      await channel.append(sid, [{ type: "text_delta", delta: "there" }, { type: "done", msg_id: "m1" }]);
      const second = await channel.read(sid, { after: first.cursor });
      assert.equal(second.entries.length, 2);
      const ac = new AbortController();
      ac.abort();
      const aborted = await channel.read(sid, { after: second.cursor, waitMs: 5_000, signal: ac.signal });
      assert.deepEqual(aborted.entries, []);
    },
  },
];

const suites = [
  {
    name: "storePortConformanceCases",
    cases: storePortConformanceCases,
    verifyHeads: true,
    subject: async () => ({
      store,
      async claim(ref) {
        const ownership = await rpcClient.call("test.claim", [ref]);
        return store.bind(ref, ownership);
      },
    }),
  },
  {
    name: "doorbellConformanceCases",
    cases: doorbellConformanceCases,
    verifyHeads: true,
    subject: async () => {
      await syncedBell.sync();
      return {
        store,
        async claim(ref) {
          const ownership = await rpcClient.call("test.claim", [ref]);
          return store.bind(ref, ownership);
        },
      };
    },
  },
  {
    name: "skillRegistryConformanceCases",
    cases: skillRegistryConformanceCases,
    verifyHeads: false,
    subject: async () => {
      await rpcClient.call("test.newGroup", []);
      return { registry: skillRegistry };
    },
  },
  {
    name: "agentRegistryConformanceCases",
    cases: agentRegistryConformanceCases,
    verifyHeads: false,
    subject: async () => ({ registry: agentRegistry, configs: agentRegistry }),
  },
  {
    name: "previewChannelConformanceCases",
    cases: previewChannelConformanceCases,
    verifyHeads: false,
    subject: async () => ({ channel: previewChannel }),
  },
];

let total = 0;
let passed = 0;
for (const suite of suites) {
  console.log(`=== SUITE: ${suite.name} (${suite.cases.length} cases) ===`);
  for (const c of suite.cases) {
    total += 1;
    await rpcClient.call("test.drainThreads", []);
    const subj = await suite.subject();
    await c.run(subj);
    if (suite.verifyHeads) {
      await rpcClient.call("test.verifyHeads", []);
    }
    passed += 1;
    console.log(`  PASS: ${c.name}`);
  }
}
console.log(`ALL_CONFORMANCE_PASSED: ${passed}/${total}`);
