# AGENTS.md

For contributors and coding agents working in this repository. Read
[`docs/architecture.md`](./docs/architecture.md) for how the parts fit together. The rules
below are given in full in [`docs/contracts.md`](./docs/contracts.md).

## Repository map

| Path | Content |
|---|---|
| `cmd/oac-server` | The server. `-role` selects control plane, runner, dispatcher or all of them |
| `cmd/oac-dispatcher` | The dispatcher alone |
| `cmd/oac` | The installer (`oac install`, `apply`, `status`, `logs`, `uninstall`) and the client: one command per API operation, from the table in `ops.go` |
| `cmd/fake-harness` | A minimal harness in Go, used in tests |
| `cmd/oac-feishu` | The Feishu (Lark) plugin, a process of its own beside the server |
| `internal/contracts` | Shared types, request validators, interfaces, and `schema.sql` |
| `internal/store` | MySQL stores: event log, run queue, work queue, resources, outbox |
| `internal/api` | HTTP API, Console routes, internal RPC, worker RPC |
| `internal/runner` | Claims turns and drives harnesses |
| `internal/harness` | Harness registry and the stdio client for harness drivers |
| `internal/dispatcher` | The dispatcher, its sandbox table (MySQL or a file), its RPC client, repository cloning |
| `internal/sandbox` | Sandbox providers: `docker`, `microsandbox` (build tag), `fake` |
| `internal/policy` | Limits, guards and the safety reviewer |
| `internal/webhooks` | Delivers outbox rows: webhooks and usage reports |
| `internal/automation` | Scheduled and channel-triggered runs |
| `internal/config` | The config file loaded with `-config` |
| `internal/telemetry` | Metrics, traces and log redaction |
| `internal/conformance`, `internal/integration` | Conformance and end-to-end tests |
| `internal/testmysql` | Gives a test its own database |
| `plugins/feishu` | The Feishu plugin: bots, scan-to-create, conversations and cards. Uses only the public `/v1` API and its own `plugin_feishu_` tables |
| `apps/ma-console` | The Console: React, Vite, TypeScript. Served at `/ma/` |
| `harnesses/minimax-code` | The Node harness: a driver, and a worker bundled for the sandbox |
| `deploy/` | `install.sh`, files for each deployment mode, an observability stack, a config example |
| `scripts/` | Release build, CI checks, the install smoke test and its scripted model, the from-source installer |
| `website/` | The landing page published at openagentcore.dev |

## Rules

1. **The event log is the only source of session state.** API responses, SSE streams and
   queue entries are derived from `events` and `sessions`. Do not keep session state
   anywhere else.
2. **Lock order.** `session_metadata`, then `sessions`, then `run_leases`, then `work`.
   Thread rows are locked with `main` last. See
   [Lock order](./docs/contracts.md#lock-order).
3. **Leases.** Every write made for a runner or a worker goes through the lease check. Do
   not add a write path that skips it. See [Leases](./docs/contracts.md#leases).
4. **Harness logic stays in the harness.** `internal/runner` knows the driver protocol and
   nothing about a particular harness or model SDK.
5. **The dispatcher has no MySQL dependency.** `cmd/oac-dispatcher`, `internal/dispatcher`,
   `internal/sandbox` and `internal/telemetry` must not import `internal/store` or the MySQL
   driver; `scripts/ci-check.sh` checks this. A dispatcher in its own process reaches the
   control plane only through the internal RPC.
6. **Edge tokens.** Only the hash is stored, and the token is checked on every request. It
   is limited to its group, to `self_hosted` environments, to the methods in
   `edgeAllowedRPCMethods`, and to memory stores mounted read-write on the session. A
   session that does not exist and one the token may not see get the same `403`.
7. **Metric labels stay low-cardinality.** No group, session or sandbox IDs, error text or
   raw tool names. Pass paths through `telemetry.NormalizeRoute` and tool names through
   `telemetry.NormalizeToolBucket`.
8. **No secrets in logs.** Do not log API keys, tokens or vault values. Server and
   dispatcher logs go through `telemetry.NewScrubbingWriter`; keep it that way.
9. **Schema changes are additive.** A new table goes in `schema.sql`. A new column on an
   existing table also needs an entry in `applyAdditiveMigrations` in `internal/store/db.go`.

## Before you finish a change

Run the checks first:

```bash
bash scripts/ci-check.sh
```

It checks rule 5, runs `go vet`, builds with and without the `microsandbox` tag, builds the
Console if its `node_modules` is installed, parses the Compose and workflow files, and scans
tracked files for home-directory paths and credentials.

Then run the tests. They need MySQL 8.0 and each test creates and drops its own database.
By default they connect as root to `127.0.0.1:33306` with the password in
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
