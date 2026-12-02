# OpenAgentCore Phase-1 Frozen Boundary Contracts (`G0`)

This document freezes the Phase-1 HTTP/SSE dialects, storage schema, database lock order, unified terminal settlement, multi-harness process boundaries, and sandbox runtime invariants defined in [schema.sql](../internal/contracts/schema.sql) and [contracts.go](../internal/contracts/contracts.go).

---

## 1. Northbound Dialects & Strict Phase-1 Error Gates

OpenAgentCore serves two northbound REST/SSE dialects and isolates internal traffic on separate ports:

| Listener | Exposure | Role & Auth |
| --- | --- | --- |
| Public HTTP/SSE | External clients (`/cma/v1`, `/v1`) | Authenticated via configured `AuthProvider` (`builtin`, `static-key`, or `http`). For API key authentication, `X-Group-Id` headers are ignored and spoofed internal identity headers are stripped at ingress. |
| Internal Control RPC | Dedicated loopback / private listener (`-rpc-addr`, normalized as `/rpc`) | Control-plane JSON-RPC endpoints (`SessionLog`, `RunQueue`, `WorkQueue`, `AgentRegistry`, `SkillRegistry`, and Mode D edge-scoped `queue.*`/`memory.syncFromSession`) protected by internal service keys or Mode D `oac_edge_*` tokens and never mounted on public ControlPlane `:8080`. |
| Sandbox Worker RPC | Dedicated host listen port (`SANDBOX_METHODS`) | HTTP JSON-RPC 2.0 endpoint reachable only by in-sandbox Worker processes carrying a `(session_id, generation)` HMAC token. |

### Dialect Rules (`/cma/v1` vs `/v1`)

| Boundary Aspect | `/cma/v1` (Strict CMA SDK Dialect) | `/v1` (MA Dialect) |
| --- | --- | --- |
| Resource Updates (`/agents/{id}`, `/environments/{id}`, `/sessions/{id}`) | `POST` only; `PATCH` and `PUT` return `405 Method Not Allowed` (`ValidateResourceUpdateMethod`). | `POST`, `PATCH`, and `PUT`. |
| Extended Fields | Strips `agent.thinking.thinking` text, `delivery`, internal `usage` projections, and rejects `harness` selection (`400`). | Preserves `agent.thinking` raw thinking text, extended fields, and accepts optional `harness: { id, version? }`. |
| Harness Answer HTTP Response | Strips internal `delivery` field from `POST .../events` responses; retains `{ ...input, id, processed_at }`. | Same HTTP response sanitization. |

### Error & Tenant Isolation Rules

- **Cross-group isolation:** Every resource and session carries `group_id`. Accessing a foreign `group_id` resource or a soft-deleted session returns `404 not_found_error`.
- **Archived sessions:** `POST .../sessions/{id}/events` on an archived session returns `400 invalid_request_error`.
- **`Idempotency-Key`:** Scoped by `(group_id, method, path, idempotency_key)` with SHA-256 request body verification (`24h` TTL). Body mismatches or concurrent in-flight conflicts return `409 conflict_error`.
- **Closed tool call (`409`):** Answering an already-closed `ask_user`, `custom` tool, or confirmation returns HTTP `409` with `error.type = "invalid_request_error"` (matching reference SDK behavior, which maps HTTP `409` to `ConflictError` for both `invalid_request_error` and `conflict_error`).
- **Current Unimplemented Fields (`400`) & Historical Phase-1 Gates (`G0`–`G5`):**
  - During `G0`–`G5`, Phase-2 routes and fields returned `404`/`400`. All Phase-2 capabilities (`G6.1`–`G6.6`, summarized in Section 6) are now mounted and enabled.
  - Currently rejected unimplemented fields: `plugins[]` and `ptc` / `ptc_enabled` continue to return `400 invalid_request_error` (`ValidateCreate*` / `ValidateUpdate*`).
  - Empty or missing `events` in `POST .../events` returns `400 invalid_request_error`.

---

## 2. MySQL 8 Storage, Lock Ordering & Active Lease Fencing

All persistence lives in MySQL 8.0 (`ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin`, zero physical foreign keys) with `SET SESSION transaction_isolation = 'READ-COMMITTED'`.

- **Byte-Exact JSON Persistence:** `events.body`, `agents.body`, `environments.config_json`, and `environments.networking_json` use `LONGTEXT`. Raw wire bytes are validated and stored unchanged without re-serialization, preserving prompt cache key ordering and history hashes.
- **Database Clock:** Every timestamp and lease deadline uses `CAST(UNIX_TIMESTAMP(NOW(3)) * 1000 AS SIGNED)`.
- **Dedupe Keys:** Stored in `events.dedupe_key VARCHAR(255) NULL` (`UNIQUE (session_id, dedupe_key)`), accommodating up to `197`-char composite thread keys (`cst:<thread_id(96)>:<tool_use_id(96)>`). All 10 reference keys are frozen in `contracts.go`: `req:<id>`, `res:<id>`, `dlv:<id>`, `cfm:<th_id>:<id>`, `cst:<th_id>:<id>`, `use:<th_id>:<evt_id>`, `thr:<th_id>`, `tarc:<th_id>`, `tmsg:<id>`, `tsnt:<id>`.
- **Zero-Valued Optional & CAS Wire Fields:** Pointer types distinguish explicit `0`/`false` from omitted fields: `AppendOptions.ExpectedSeq` / `ExpectedRevision` (`*int64`), `EventQuery.Limit` (`*int`), and `DriverLLMConfig.Reasoning` (`*bool`). `ThreadStatus` preserves `'idle' | 'running' | 'yielded'`; `WorkState` preserves `'queued' | 'starting' | 'active' | 'stopped'`; `EventQuery` uses `afterSeq` / `beforeSeq`; `DerivedArchive.Revision` uses `string` (`sha256:<hex>`).

### Global Transaction Lock Order

Any transaction locking multiple scheduling tables MUST acquire row locks strictly in this order (`CompareThreadLockOrder`):

1. `session_metadata (session_id)` `FOR UPDATE` (only when modifying session metadata)
2. `sessions (session_id, thread_id)` `FOR UPDATE`, ordered by:
   ```sql
   ORDER BY (CASE WHEN thread_id = 'main' THEN 1 ELSE 0 END ASC, thread_id ASC)
   ```
   (all non-`main` threads locked in lexicographical ascending order before `'main'`)
3. `run_leases (session_id, thread_id)` `FOR UPDATE` (in the same thread order)
4. `work (session_id)` `FOR UPDATE`

### Dual-Side Active Lease Fencing & Queue Invariants

- **`guard("thread")`:** Locks `run_leases(session_id, thread_id) FOR UPDATE` and requires `epoch = ? AND lease_until IS NOT NULL AND lease_until > UNIX_TIMESTAMP(NOW(3)) * 1000`.
- **`guard("work")` & `sandbox.read`:** Locks `work(session_id) FOR UPDATE` and requires `generation = ? AND state <> 'stopped' AND lease_until IS NOT NULL AND lease_until > UNIX_TIMESTAMP(NOW(3)) * 1000`.
- **Atomic `Sweep`/`Reclaim`:** Expired `active` `work` generations close delivered non-idempotent calls (`unknown_outcome` / `worker_lost`) via `closeLostSandboxCalls` and set `work.state = 'stopped'` in the same DB transaction (`queued`/`starting` expired generations transition directly to `stopped` without writing failures).
- **Safe `RunQueue.Release(..., RestoreAttempts: true)`:** When gracefully preempted (`T=20s` cancel within the `25s` shutdown budget) and `sessions.status = 'running'` OR `sessions.wake_at IS NOT NULL` (while unarchived and undeleted), `Release` sets `lease_until = CAST(UNIX_TIMESTAMP(NOW(3)) * 1000 AS SIGNED)`, `owner = NULL`, `epoch = epoch + 1`, `attempts = GREATEST(0, attempts - 1)`, and notifies the Doorbell so another healthy Runner immediately takes over without burning retry attempts. `lease_until = NULL` is set only for idle settled or archived/deleted threads.
- **3-Attempt Exhaustion (`max_attempts = 3`):** On normal release with `attempts >= 3` or when a 4th `Claim` encounters an expired lease with `attempts >= 3`, Runner settles the thread atomically via `settleThreadTerminal(..., retries_exhausted)` with `last_error` and resets `attempts = 0, last_error = NULL, lease_until = NULL, owner = NULL`.
- **`WorkQueue.Acquire`:** Locks all `sessions` rows for the session in canonical lock order, verifies the `'main'` row has `archived_at IS NULL AND deleted_at IS NULL` and `SUM(CASE WHEN archived_at IS NULL AND deleted_at IS NULL THEN sandbox_pending ELSE 0 END) > 0`, and then locks `work(session_id) FOR UPDATE`.

---

## 3. Unified Terminal Settlement (`settleThreadTerminal`)

Used identically for `retries_exhausted`, `archive` (when `!IsIdleAndSettled`), and hard-stop `DELETE`:

1. Optionally append `user.interrupt {}` if `WriteInterrupt` is true and no unresolved interrupt exists after `context.revision`.
2. Partition open calls:
   - `P = pendingToolCalls(context)` (trailing assistant `toolCall` blocks lacking a context `toolResult`)
   - `T = toolCallStates(settled_seq)` that are neither denied nor closed by `res:<id>`
   - Append cancellation `user.tool_result` (`res:<id>`, `isError: true`) for every open call in `P ∪ T`.
   - **Only for `P`** (never for calls in `T \ P` absent from `context`): backfill `agent.tool_use` (`req:<id>`) if missing, then append `affects: "context"` `toolResult` preserving existing `res:<id>` or `deniedResult` content and preserving exact wire event type (`user.custom_tool_result`, `agent.mcp_tool_result`, or `agent.tool_result`).
3. Consume all `unconsumedInputsAfter(settled_seq)` (`dedupeKey: use:<thread>:<event_id>`) while **preserving original input event type** (`user.message`, `system.message`, or late `user.custom_tool_result`).
4. Append terminal `session.status_idle` with `stop_reason` and optional `error`, deterministically advancing `settled_seq = closure.seq` and zeroing `sandbox_pending`.

---

## 4. Multi-Harness Process Boundaries

Each Harness registers a `HarnessDeclaration` and connects solely through:

1. **Runner-Side Stdio `Driver`:** Bidirectional `id`-multiplexed newline-delimited JSON-RPC 2.0 (`ping`, `drive`, `cancel`, `ring` + reverse `runner.*` callbacks scoped by `scope_id`). Runners never pass `maxAttempts` into `drive`. On `cancel`, the Driver performs 4 synchronous preemption steps:
   - Abort writer `signal` and LLM `fetch` `AbortSignal`.
   - Flip `scope_id` `RunnerPorts` to cancelled mode (`toolWait` and normal `read` reject `OwnershipLostError`; return one-shot synthetic `user.interrupt` **only** when `types` includes `"user.interrupt"` and `order !== "desc"`).
   - Deliver a full `Ring` (`types: ["user.interrupt"]`) to the local Doorbell to wake `bell.wait`.
   - Catch trailing `OwnershipLostError` in the outer `drive` handler and return `{ lost: true }`.
2. **Control-Plane Local Answer Helper:** Stateless stdio invocation of `harness.submitCustomToolResult` (when `HarnessHandledCustomToolResults == true`) backed by read/write callbacks (`toolUse`, `context`, `getToolResult`, `recordClientToolResult`).
3. **In-Sandbox `Worker` (`SANDBOX_METHODS`):** Token-authenticated HTTP JSON-RPC 2.0 (`sandbox.read`, `sandbox.submitResult`, `work.heartbeat`, `work.stop`, `resources.resolve`). In OpenAgentCore's Go Worker RPC server, all stale-generation calls (including `sandbox.read` and failed token checks) return HTTP `403` / JSON-RPC `-32000` (`OwnershipLostError`) so stale workers immediately exit `"lost"` without polling or receiving post-takeover events. (Probe A also recorded the reference in-memory helper where stale `sandbox.read` returns `current: false, open: []` and stale `work.heartbeat` returns `lease_extended: false, state: "stopped"`, both also terminating the worker.)

---

## 5. SandboxProvider & Verified Probe Baselines (`G0`)

- **Network Policy + Host Proxy Isolation:** Host-side outbound proxies (`SandboxCreateOptions.OutboundProxyAddr`) are wired exclusively via runtime `WithProxy(HTTPConnectProxy(addr))`, **never** by allowing host proxy ports in guest `NetworkConfig.Rules`. The sandbox firewall evaluates `DefaultIngress/Egress: Deny` and `subdomain=...` rules before proxying, keeping the proxy port unreachable (`ECONNREFUSED`) from guest sockets.

| Probe | Target | Verified Measurements & Locked Invariants |
| --- | --- | --- |
| **Probe A** | Reference driver/session behavioral baseline | Plain text & `/v1` vs `/cma/v1` thinking split; `POST` `200` / `PATCH` `405` on `/cma/v1`; `dlv:<id>` + hold timeout yield + `pending-tool-calls` resume; `user.interrupt` + queued input; `ask_user` sync/`400`/`409 invalid_request_error` (recognized by `@anthropic-ai/sdk` `ConflictError`), async `cst:`, late `new_message`, late `dismissed` (`dropped`); stale gen takeover + `-32000 OwnershipLostError` + `unknown_outcome`. |
| **Probe B** | Live `/dev/kvm` MicroSandbox SDK v0.7.11 (`probes/microsandbox/report.json`) | Matched runtime archive (`msb` v0.7.11-2) required with SDK `0.7.11` for `Destination: "subdomain=..."`; `585ms` boot; `WithExecStdinPipe()` zero leaks in `env`/`cmdline`/`/proc/*/environ`; `/workspace` volume + `Patch.Mkdir("/mnt/session")` + `Patch.Symlink` (`/root -> /workspace/.home`, `/mnt/session/events -> /workspace/.ma/events/...`) survived Gen-1 to Gen-2 while `/tmp` reset; `Volume.Remove` rejected (`InvalidConfig`) while active and succeeded after stop; `DefaultIngress/Egress: Deny` allowed `Destination: "host"` worker port (`200 "worker-ok"`), blocked host admin/MySQL `33306`/raw TCP `8080`/`169.254.169.254:80`/host proxy port (`ECONNREFUSED`), denied `1.1.1.1`, apex `example.com`, and `notallowed.org` (`403 network_policy_denied` with 0 proxy hits), permitted `api.example.com` (`200 "subdomain-allowed-ok"` via `WithProxy(HTTPConnectProxy)`), and verified `proxy.env` (`HTTPS_PROXY` port `10801`) stays unreachable from guest sockets (`ECONNREFUSED`) while blocking `1.1.1.1` (`403`). |
| **Probe C** | Live Driver stdio runtime (`probes/mcode-driver/report.json`) | Bidirectional concurrent `ping` (`0ms` during in-flight `drive`); plain turn closure with custom `llm.headers` & `previews.append(sessionId, previews)`; `expectedSeq` CAS enforcement; 4-step `cancel` preemption of real `toolHold` `bell.wait` (`toolWait(ref, toolUseId)` verified via single LLM call / `62ms` under `-race`) and hung LLM SSE stream (`53ms` under `-race`) with `0` post-cancel writes, shared process survival, and historical `afterSeq` `user.interrupt` regression check; stateless `harness.submitCustomToolResult` (`200`/`InvalidInputError`/`ToolCallClosedError`/`dropped`). |


---

## 6. Phase-2 Extensions (`G6.1`–`G6.6`)

Phase-2 milestones extend the core EventLog & multi-harness foundation without changing the canonical lock order or Worker/Driver isolation boundaries:

- **Managed Resources (`G6.1`–`G6.3`)**: `/v1/skills` (multi-file bundles & versions), `/v1/files` (content uploads & `/mnt/session/uploads` mounts), `/v1/vaults` (DEK + AES-256-GCM credentials), `/v1/memory_stores` (versioned markdown stores & bidirectional sandbox sync), `/v1/sessions/{id}/resources` (`file`, `memory_store`, `github_repository`), remote `mcp_toolset` + Vault secret proxy substitution, and SSRF-pinned `web_fetch`.
- **Multi-Agent, Outcomes & Budgets (`G6.4`)**: `/v1/sessions/{id}/threads`, `/v1/sessions/{id}/outcomes`, `runtime_segments` (`GET /v1/usage/segments`), `parent_session_id`, and `budget` preemption.
- **Extensibility & Policy (`G6.5`)**: transactional `outbox`, `/v1/webhook_endpoints` + `/v1/webhooks` (Standard Webhooks `v1`), `/v1/environments/{id}/builds` (`packages` + `allow_package_managers`), `github_repository` mounts, >100k tool output externalization (`/workspace/.ma/tool-outputs/`), per-group `Limits`, `Guards`, and `SafetyReviewer`.
- **Observability & Modes B/C/D (`G6.6`)**: `events.trace_ctx`, `edge_dispatchers` (`POST/GET/DELETE /v1/edge_dispatchers`), read-only `GET /v1/work/{session_id}/sandbox-spec`, `self_hosted` environments, zero-MySQL `oac-dispatcher` + `FileSandboxTable` + `RemoteWorkQueue`, Prometheus `/metrics`, `/readyz`, and async OTLP/HTTP trace export.
