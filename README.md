# OpenAgentCore (`oac-go`)

[中文说明](./README.zh-CN.md)

OpenAgentCore is a Go control plane, stateless agent runner, and zero-MySQL sandbox dispatcher for long-running, tool-using AI agents. It preserves an append-only MySQL 8 `EventLog` as the single source of truth, isolates agent harness runtimes behind explicit process boundaries, and executes untrusted tools inside ephemeral MicroSandbox KVM VMs backed by persistent `/workspace` volumes.

---

## Core Architecture

- **Dual Northbound HTTP/SSE Dialects**:
  - `/cma/v1`: strict Managed Agents wire compatibility (`POST`-only resource updates, filtered internal fields).
  - `/v1`: extended API dialect adding multi-harness selection, Console IAM, model configuration, Skills, Files, Vaults, Memory Stores, GitHub repository mounts, Multi-Agent Threads, Outcomes, Session Budgets, Webhooks, Environment Builds, and Edge Dispatchers.
- **Single-Source `EventLog` & Stateless `Runner`**:
  - `events` and `sessions` in MySQL 8 form the canonical state machine. Every REST view, SSE stream, and `WorkQueue` item is projected from the log.
  - Lock ordering invariant: `session_metadata -> sessions -> run_leases / work`. Dual active-period lease fencing (`lease_until > NOW` and `leaseEpoch`) prevents split-brain writes across takeovers.
- **Multi-Harness Process Isolation**:
  - Harnesses live outside the Go core behind bidirectional stdio JSON-RPC (`Driver`) and token-scoped HTTP JSON-RPC (`Worker`) boundaries (`internal/contracts`, `internal/harness`).
  - Ships with the `minimax-code` Node.js harness adapter (`harnesses/minimax-code`) and an independent Go `fake-harness` (`cmd/fake-harness`).
- **Sandbox Provisioning & Reconciliation (`oac-dispatcher`)**:
  - `microsandbox` (`/dev/kvm`, L0 persistent `/workspace` volume, stdin secret delivery without env/proc exposure, default-deny egress + `HTTPConnectProxy`) and `fake` local provider for fast integration testing.
  - Generation fencing (`work_<gen>_<session_id>`) revokes stale worker writes immediately with HTTP `403` / JSON-RPC `-32000 OwnershipLostError`.
- **Managed Resources & Extensibility**:
  - **Skills / Files / Vaults**: multi-file skill mounts, persistent disk/DB files (`/mnt/session/uploads`), per-credential DEK + AES-256-GCM encrypted Vaults, and outbound SSRF-protected MCP/web tooling.
  - **Memory Stores**: optimistic-locked (`content_sha256`) markdown memories mounted into `/mnt/memory/...` with serialized bidirectional sync.
  - **GitHub Repositories & Environment Builds**: transient `GIT_ASKPASS` + SSRF-pinned proxy clones into `/workspace/<repo>`, plus content-addressed declarative `packages` builds (`environment_builds`).
  - **Multi-Agent Threads, Outcomes & Budgets**: child threads, hidden grader threads (`ograd_*`), 12-hour `runtime_segments` usage ledger, and budget preemption.
  - **Policy, Webhooks & Observability**: per-group rate/session/SSE/storage `Limits`, HTTP `Guards`, pluggable `SafetyReviewer`, transactional `outbox` + Standard Webhooks `v1`, and zero-dependency OpenTelemetry Prometheus `/metrics`, W3C `traceparent` (`events.trace_ctx`), and OTLP/HTTP JSON span export.

---

## Deployment Topologies

| Mode | Topology | Entry Commands | Manifest |
| --- | --- | --- | --- |
| **Mode A** | All-in-one single process | `oac-server -role=all -sandbox-provider=microsandbox` | [`deploy/mode-a/`](./deploy/mode-a/) |
| **Mode B** | Co-located Control + Runner + standalone Dispatcher | `oac-server -role=all -sandbox-provider=none` + `oac-dispatcher` | [`deploy/mode-b/`](./deploy/mode-b/) |
| **Mode C** | 3-tier decoupled Control Plane, Runner Pool, and zero-MySQL Dispatcher | `oac-server -role=control-plane` + `oac-server -role=runner` + `oac-dispatcher` | [`deploy/mode-c/`](./deploy/mode-c/) |
| **Mode D** | Cloud Control/Runner + outbound-only Tenant VPC Edge Dispatcher | Cloud `oac-server` + VPC `oac-dispatcher` (`OAC_EDGE_TOKEN=oac_edge_...`) | [`deploy/mode-d/`](./deploy/mode-d/) |

For full operator details, see [`docs/deployment-modes.md`](./docs/deployment-modes.md).

---

## Install

```bash
curl -fsSL https://github.com/MiniMax-AI/OpenAgentCore/releases/download/v0.1.0-beta.1/install.sh | bash
```

Needs Docker. Installs the core only (server and MySQL) and prints the Console address, where three steps lead to the first agent reply. Sandboxes and other components are attached afterwards; to let agents run commands in Docker containers on the same machine from the start, end the command with `| bash -s -- --sandbox docker` instead. See [`docs/install.md`](./docs/install.md).

## Build from Source (Mode A)

Prerequisites: Linux `x86_64` with MySQL 8.0 (`utf8mb4` / `utf8mb4_bin`), Go 1.25+, Node.js 22+, and `pnpm` (`10+`). For `microsandbox`, `/dev/kvm` and cached MicroSandbox runtime artifacts are required (use `-sandbox-provider=fake` for local development without KVM).

```bash
# 1. Start local MySQL 8.0
docker compose -f deploy/mode-a/docker-compose.mysql.yml up -d

# 2. Build Console UI + binaries and verify health
OAC_INSTALL_DIR=./dist/mode-a \
OAC_MYSQL_DSN='root:oac_dev_password@tcp(127.0.0.1:33306)/oac?parseTime=true&multiStatements=true' \
OAC_SANDBOX_PROVIDER=fake \
bash scripts/install-mode-a.sh

./dist/mode-a/bin/oac-ctl start
./dist/mode-a/bin/oac-ctl health
```

The standalone Console UI is served at `http://127.0.0.1:8080/ma/`. Detailed installation instructions are in [`docs/mode-a-install.md`](./docs/mode-a-install.md).

---

## Key Environment Variables

| Variable | Component | Purpose |
| --- | --- | --- |
| `OAC_MYSQL_DSN` | `oac-server` | MySQL 8.0 connection string (`role != dispatcher`). |
| `OAC_ROLE` | `oac-server` | Process role: `all`, `control-plane`, `runner`, or `dispatcher`. |
| `OAC_SANDBOX_PROVIDER` | `oac-server`, `oac-dispatcher` | `none` \| `fake` \| `microsandbox`. |
| `OAC_DATA_DIR` | `oac-server` | Persistent runtime directory (`secrets.json` `0600` + uploaded files). |
| `OAC_MASTER_KEY`, `OAC_TOKEN_SECRET`, `OAC_WORK_SECRET`, `OAC_INTERNAL_RPC_KEY` | `oac-server` | Explicit encryption, session/work HMAC, and internal RPC keys (required across multi-process Modes B/C/D). |
| `OAC_RPC_URL`, `OAC_WORKER_PUBLIC_URL`, `OAC_WORKER_PORT` | `oac-dispatcher` | Control-plane JSON-RPC and sandbox worker callback endpoints. |
| `OAC_EDGE_TOKEN` | `oac-dispatcher` | Mode D tenant-scoped `oac_edge_*` bearer credential. |
| `OAC_POLL_SCOPE_GROUP`, `OAC_POLL_SCOPE_ENV_TYPE` | `oac-server`, `oac-dispatcher` | Optional `group_id` and environment type (`cloud` \| `self_hosted`) poll filter. |
| `OAC_DISPATCHER_WEBHOOK_URL` | `oac-server` | Optional async webhook URL pinged when sandbox demand arrives. |
| `OAC_METRICS_ADDR` | `oac-server`, `oac-dispatcher` | Optional dedicated listen address for `/healthz`, `/readyz`, `/metrics`. |
| `OTEL_METRICS_EXPORTER`, `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, `OTEL_TRACES_SAMPLER_ARG`, `OTEL_SERVICE_NAME` | `oac-server`, `oac-dispatcher` | Enable `prometheus` `/metrics` and async OTLP/HTTP JSON trace export (disabled with zero outbound calls when unset). |
| `OAC_LIMIT_QPS`, `OAC_LIMIT_MAX_RUNNING_SESSIONS`, `OAC_LIMIT_MAX_SSE`, `OAC_LIMIT_MAX_STORAGE_BYTES` | `oac-server` | Per-group tenant rate/concurrency/storage limits. |
| `OAC_GUARD_HTTP_URL`, `OAC_SAFETY_REVIEWER_URL`, `OAC_USAGE_EXPORTER_URL` | `oac-server` | External HTTP policy guard, content safety reviewer, and async usage exporter adapters. |

---

## Development & Verification

```bash
# Architecture, build, vet, Console UI, and hygiene checks
bash scripts/ci-check.sh

# Full Go test suite with race detector (uses local MySQL 8.0 or OAC_TEST_MYSQL_DSN)
go test -race -count=1 ./...
```

---

## Documentation

- [`AGENTS.md`](./AGENTS.md) — Repository layout, invariants, and verification rules for contributors and coding agents.
- [`docs/architecture.md`](./docs/architecture.md) — System architecture, data flow, security boundaries, and telemetry design.
- [`docs/deployment-modes.md`](./docs/deployment-modes.md) — Deployment Modes A/B/C/D and observability setup.
- [`docs/contracts.md`](./docs/contracts.md) — HTTP dialects, storage schema, lock ordering, multi-harness protocol, and resource extensions.
- [`docs/mode-a-install.md`](./docs/mode-a-install.md) — Single-node Mode A installation and `oac-ctl` operations guide.
