# OpenAgentCore System Architecture

## 1. Layered Design & Data Flow

OpenAgentCore separates stateful coordination from execution across four clean layers:

1. **Control Plane (`internal/api`, `internal/store`, `internal/policy`, `internal/webhooks`)**:
   - Exposes northbound REST/SSE (`/cma/v1` and `/v1`), Console IAM (`/v1/console/*`), read-only spec lookup (`GET /v1/work/{session_id}/sandbox-spec`), Internal RPC (`/rpc` on `rpcAddr`), and Sandbox Worker RPC (`/rpc` on `workerAddr`).
   - Enforces authentication (`AuthShell`), per-group `Limits` & HTTP `Guards` (with hardcoded safety-valve bypasses for `user.interrupt`, `user.tool_confirmation` `deny`, and `DELETE /sessions/{id}`), and `SafetyReviewer` checks on input/output/tool boundaries.
   - Persists events atomically via `EventStore.AppendAndAdvanceTx`, notifies `LocalDoorbell`, and enqueues transactional `outbox` items (`cma.webhook`, `usage.report`).
2. **Stateless Harness Runner (`internal/runner`, `internal/harness`)**:
   - Claims main and child threads from `MySQLRunQueue` (`run_leases`), computes queue latency (`QueueWaitMs`), checks `runtime_segments` / session budgets before, during, and after turns, and calls harness `Driver` processes over stdio JSON-RPC.
   - Settles terminal states (`completed`, `failed`, `interrupted`, `budget_reached`, `retries_exhausted`) atomically via `settleThreadTerminal`.
3. **Sandbox Dispatcher & Reconciler (`internal/dispatcher`, `internal/sandbox`)**:
   - Consumes pending tool work from `MySQLWorkQueue` (Mode A/B embedded) or `RemoteWorkQueue` over JSON-RPC (`oac-dispatcher` in Modes B/C/D).
   - Writes desired state before `SandboxProvider.Create` into MySQL `sandboxes` (`SandboxTable`) or crash-safe atomic JSON (`FileSandboxTable` with temp-file `fsync`, rename, and directory `fsync`).
   - Streams `worker.mjs` inside the VM via `ExecStream` passing the work token solely over `stdin` (`OAC_SECRET_ENV_NAMES` placeholders resolved inside the runtime proxy/sandbox rather than env vars).
   - Runs periodic orphan VM reconciliation and ordered `DELETE` cleanup (destroys VMs before `RemoveVolume`, then `ConfirmDeleted`).
4. **Observability (`internal/telemetry`)**:
   - Wraps API and Internal RPC servers in W3C `traceparent` propagation middleware (`HTTPMiddleware`), writes sampled trace context into `events.trace_ctx`, records low-cardinality Prometheus golden metrics (`ma_server_*`, `ma_dispatcher_*`), and asynchronously exports OTLP/HTTP JSON spans only when configured.

---

## 2. Database & Fencing Invariants

- **Canonical Lock Order**: Transactions touch tables strictly in order: `session_metadata` -> `sessions` -> `run_leases` / `work`.
- **Dual Active-Period Fencing**:
  - Runner writes carry `leaseEpoch` and require an active `run_leases` row (`lease_until > NOW`).
  - Sandbox Worker writes carry HMAC `wrk.*` tokens bound to `(session_id, generation)` and fail immediately with HTTP `403` / JSON-RPC `-32000 OwnershipLostError` once `WorkQueue` bumps `generation`.

---

## 3. Security Controls

- **Envelope Encryption**: Vault credentials and transient session git tokens are encrypted per-row using unique Data Encryption Keys wrapped by `OAC_MASTER_KEY` via AES-256-GCM with AAD binding. Secret values never appear on read responses or in `events`.
- **Outbound SSRF Protection**: Outbound webhook delivery (`internal/webhooks`), external HTTP guards/reviewers, `web_fetch`/remote MCP fetches (`harnesses/minimax-code/web-fetch.mjs`), and ephemeral git clone proxies (`internal/dispatcher/git_clone.go`) resolve DNS explicitly and pin connections to validated public IPs (blocking loopback, RFC1918/4193, link-local metadata `169.254.169.254`, IPv6 transition ranges, and 3xx redirects unless explicitly opted in for private dev testing).
- **Mode D Edge Isolation**: `oac_edge_*` tokens restrict every query and mutation on `/rpc` and `/v1/work/{id}/sandbox-spec` to matching `group_id` + `environment.config.type == "self_hosted"` + writable mounted `memory_store`.
