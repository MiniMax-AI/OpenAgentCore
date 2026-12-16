# AGENTS.md

For contributors and coding agents working in this repository. Read
[`docs/architecture.md`](./docs/architecture.md) for how the parts fit together.

## Repository map

| Path | Content |
|---|---|
| `cmd/oac-server` | The server |
| `cmd/oac-dispatcher` | The dispatcher alone |
| `cmd/oac` | The installer (`oac install`, `apply`, `status`, `logs`, `prune`, `uninstall`, `plugin`) and the client: one command per API operation, from the table in `ops.go` |
| `cmd/fake-harness` | A minimal harness in Go, used in tests |
| `cmd/oac-feishu` | The Feishu (Lark) plugin's process |
| `internal/contracts` | Shared types, request validators, interfaces, and `schema.sql` |
| `internal/store` | MySQL stores: event log, run queue, work queue, resources, outbox |
| `internal/api` | HTTP API, Console routes, internal RPC, worker RPC |
| `internal/runner` | Claims turns and drives harnesses |
| `internal/harness` | Harness registry and the stdio client for harness drivers |
| `internal/dispatcher` | The dispatcher, its sandbox table (MySQL or a file), its RPC client, repository cloning |
| `internal/sandbox` | Sandbox providers: `docker`, `microsandbox` (build tag), `e2b`, `fake` |
| `internal/modelinfo` | What is known of a model: the endpoint and catalog lookups |
| `internal/policy` | Limits, guards and the safety reviewer |
| `internal/webhooks` | Delivers outbox rows: webhooks and usage reports |
| `internal/automation` | Scheduled and channel-triggered runs |
| `internal/config` | The config file loaded with `-config` |
| `internal/telemetry` | Metrics, traces and log redaction |
| `internal/conformance`, `internal/integration` | Conformance and end-to-end tests |
| `internal/testmysql` | Gives a test its own database |
| `plugins/feishu` | The Feishu plugin: bots, scan-to-create, conversations and cards. Uses only the public `/v1` API and its own `plugin_feishu_` tables |
| `apps/ma-console` | The Console: React, Vite, TypeScript |
| `harnesses/minimax-code` | The Node harness: a driver, and a worker bundled for the sandbox |
| `harnesses/minimax-code-cli` | A harness that wraps the `mcode` command |
| `deploy/` | `install.sh`, files for each deployment mode, an observability stack, a config example |
| `scripts/` | Release build, CI checks, the install smoke test and its scripted model, the from-source installer |
| `website/` | The landing page published at openagentcore.dev |

## Rules

[`docs/contracts.md`](./docs/contracts.md) holds the rules that code in several packages
relies on: the [lock order](./docs/contracts.md#lock-order), [leases](./docs/contracts.md#leases),
[storage](./docs/contracts.md#storage), the [harness](./docs/contracts.md#harness) boundary and
[edge tokens](./docs/contracts.md#rpc). A change must also keep these:

1. **The event log is the only source of session state.** Do not keep session state
   anywhere but `events` and `sessions`.
2. **Every write made for a runner or a worker goes through the lease check.** Do not add
   a write path that skips it.
3. **The dispatcher has no MySQL dependency.** `cmd/oac-dispatcher`, `internal/dispatcher`,
   `internal/sandbox` and `internal/telemetry` must not import `internal/store` or the MySQL
   driver. A dispatcher in its own process reaches the control plane only through the
   internal RPC.
4. **Metric labels stay low-cardinality.** No group, session or sandbox IDs, error text or
   raw tool names. Pass paths through `telemetry.NormalizeRoute` and tool names through
   `telemetry.NormalizeToolBucket`.
5. **No secrets in logs.** Do not log API keys, tokens or vault values. Server and
   dispatcher logs go through `telemetry.NewScrubbingWriter`; keep it that way.

## Before you finish a change

```bash
bash scripts/ci-check.sh
```

It checks rule 3, runs `go vet`, builds with and without the `microsandbox` tag, builds the
Console if its `node_modules` is installed, parses the Compose and workflow files, and scans
tracked files for home-directory paths and credentials.

The tests need MySQL 8.0, and each test creates and drops its own database. By default they
connect as root to `127.0.0.1:33306` with the password in
`~/.config/openagentcore/mysql-test.pw`; `OAC_TEST_MYSQL_DSN` names another server.

```bash
mkdir -p ~/.config/openagentcore
openssl rand -hex 16 > ~/.config/openagentcore/mysql-test.pw
echo "OAC_MYSQL_ROOT_PASSWORD=$(cat ~/.config/openagentcore/mysql-test.pw)" > deploy/mode-a/.env
docker compose -f deploy/mode-a/docker-compose.mysql.yml up -d

node harnesses/minimax-code/build.mjs   # the worker bundle the end-to-end tests load
go test -count=1 ./...
```

CI runs the same tests, most of them with the race detector.

`scripts/install-smoke.sh <oac command> <core image>` installs a core with Docker, sends a
first message that runs a command in a sandbox, and uninstalls. CI runs it on every pull
request.

Do not commit build output or `vendor/`.
