# AGENTS.md — Contributor & Agent Engineering Guide

This guide defines the structural invariants, directory map, and verification gates for `OpenAgentCore`.

---

## Repository Map

| Path | Purpose |
| --- | --- |
| `cmd/oac-server` | Unified server binary supporting `-role=all\|control-plane\|runner\|dispatcher`. |
| `cmd/oac-dispatcher` | Standalone, zero-MySQL Sandbox Dispatcher & Reconciler binary for Modes B/C/D. |
| `cmd/fake-harness` | Minimal Go harness proving core harness neutrality over stdio JSON-RPC. |
| `internal/contracts` | Canonical wire structs, HTTP request validators, SQL schema (`schema.sql`), and interfaces (`WorkQueue`, `ScopedWorkQueue`, `SandboxProvider`). |
| `internal/store` | MySQL 8 stores (`EventStore`, `MySQLSessionLog`, `MySQLRunQueue`, `MySQLWorkQueue`, resource stores, outbox, usage segments, `EdgeDispatcherStore`). |
| `internal/api` | HTTP Control Plane (`/v1`, `/cma/v1`, `/v1/console/*`, `/v1/work/{id}/sandbox-spec`), Internal `RPCServer`, and `WorkerRPCServer`. |
| `internal/runner` | Stateless `Runner` claiming `run_leases`, enforcing turn budgets and terminal settlement, and driving harnesses via `DriverPool`. |
| `internal/harness` | Multi-harness registry, stdio `DriverPool`, local `AnswerPool`, and `minimax-code` declaration. |
| `internal/dispatcher` | Sandbox `Dispatcher` / Reconciler, MySQL `SandboxTable`, atomic `FileSandboxTable`, `RemoteWorkQueue` HTTP/RPC client, and git clone staging. |
| `internal/sandbox` | `MicroSandboxProvider` (`/dev/kvm` via `microsandbox` build tag) and `FakeSandboxProvider`. |
| `internal/policy` | Per-group `Limiter`, HTTP `GuardChain`, hardcoded interrupt/deny/delete exemptions, and `SafetyReviewer`. |
| `internal/webhooks` | Outbox worker delivering Standard Webhooks `v1` HMAC payloads and `usage.report` batches with IP-pinned SSRF dialing and DLQ handling. |
| `internal/telemetry` | Zero-dependency Prometheus `Registry`, W3C `traceparent` + OTLP/HTTP JSON exporter, `NormalizeRoute` / `NormalizeToolBucket`, and `ScrubSecrets`. |
| `internal/conformance` | Self-contained Node JSON-RPC conformance harness and MySQL `EventStore` conformance tests. |
| `internal/integration` | Full-stack Go integration suites (`g1`–`g6_ops_modes_test.go`). |
| `apps/ma-console` | Standalone React + Vite + TypeScript Console SPA served at `/ma/`. |
| `harnesses/minimax-code` | Node.js driver & bundled in-sandbox worker adapter. |
| `deploy/mode-{a,b,c,d}` | Deployment scripts and Compose manifests for Modes A, B, C, and D. |
| `scripts/` | Installers, `ci-check.sh`, and `/dev/kvm` MicroSandbox acceptance suites. |

---

## Hard Architectural Invariants

1. **EventLog as Single Source of Truth**:
   - Do not maintain shadow workflow states outside `events` and `sessions`. API projections, SSE streams, and `WorkQueue` claims must derive cleanly from committed `EventStore` rows.
2. **Canonical MySQL Lock Order**:
   - All multi-table MySQL transactions must lock in strict order: `session_metadata` -> `sessions` -> (`run_leases` / `work`). Never invert lock order.
3. **Multi-Harness Process Boundary**:
   - Never embed harness-specific reasoning loops or LLM SDK state inside Go `internal/runner`. Harness adapters stay behind `internal/contracts.HarnessDeclaration` (stdio `Driver` + sandbox `Worker`).
4. **Zero-MySQL Boundary for `cmd/oac-dispatcher`**:
   - `cmd/oac-dispatcher`, `internal/dispatcher`, `internal/sandbox`, and `internal/telemetry` must NEVER import `internal/store` or `github.com/go-sql-driver/mysql`. Standalone dispatchers state-persist locally (`FileSandboxTable`) and talk to Control Plane strictly via `/rpc` and `GET /v1/work/{session_id}/sandbox-spec`.
5. **Mode D Edge Token Isolation (`oac_edge_*`)**:
   - Edge dispatcher credentials are stored as SHA-256 hashes (`edge_dispatchers.token_hash`), returned in plaintext once on creation, and checked live on every request (immediate revocation).
   - Edge tokens are strictly restricted to: (a) their own `group_id`, (b) `self_hosted` environments, (c) dispatcher RPC methods (`queue.*`, `work.reportDegradedRebuild`, `memory.syncFromSession`), and (d) `memory_store` resources explicitly mounted `read_write` on the target session. Unknown vs unauthorized sessions must not differ in `/v1/work/{id}/sandbox-spec` or `/v1/work/{id}/state` HTTP status (`403`).
6. **Prometheus Cardinality & Secret Hygiene**:
   - Never register or emit high-cardinality metric labels (`group_id`, `session_id`, `sandbox_id`, `error_message`, `tool_name`). Always route paths through `telemetry.NormalizeRoute` (`_unmatched` fallback) and tools through `telemetry.NormalizeToolBucket`.
   - Never log raw API keys, webhook secrets, vault secrets, session tokens, work tokens, or `oac_edge_*` tokens; runtime server/dispatcher logs use `telemetry.NewScrubbingWriter`.

---

## Verification Workflow

Before finishing any change:

1. Run repository build, vet, Console SPA check, zero-MySQL dep gate, and hygiene scan:
   ```bash
   bash scripts/ci-check.sh
   ```
2. Run race-enabled Go tests:
   ```bash
   go test -race -count=1 ./...
   ```
3. Do not commit compiled binaries (`bin/`, root `oac-server`/`oac-dispatcher`), `vendor/`, or test artifacts (`probes/mcode-driver/report.json` diffs).
