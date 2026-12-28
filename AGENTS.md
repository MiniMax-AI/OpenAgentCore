# AGENTS.md

[`docs/architecture.md`](./docs/architecture.md) says how the parts fit together.

## Repository map

| Path | Content |
|---|---|
| `internal/api`, `internal/policy`, `internal/webhooks`, `internal/runner`, `internal/harness`, `internal/dispatcher`, `internal/sandbox`, `internal/store`, `apps/ma-console`, `harnesses/mcode` | The [parts](./docs/architecture.md#parts) |
| `cmd/oac-server`, `cmd/oac-dispatcher` | The two [binaries](./docs/deployment-modes.md) |
| `cmd/oac` | The installer (`oac install`, `apply`, `status`, `logs`, `prune`, `uninstall`, `plugin`) and the client: one command per API operation, from the table in `ops.go` |
| `cmd/fake-harness` | A minimal harness in Go, used in tests |
| `cmd/oac-feishu`, `plugins/feishu` | The Feishu (Lark) plugin: bots, creating a bot by scanning a code, conversations and cards. Uses only the public `/v1` API and its own `plugin_feishu_` tables |
| `internal/contracts` | Shared types, request validators, interfaces, and `schema.sql` |
| `internal/modelinfo` | What is known of a model: the endpoint and catalog lookups |
| `internal/automation` | Scheduled and channel-triggered runs |
| `internal/config` | The config file loaded with `-config` |
| `internal/telemetry` | Metrics, traces and log redaction |
| `internal/conformance`, `internal/integration` | Conformance and end-to-end tests |
| `internal/testmysql` | Gives a test its own database |
| `deploy/` | `install.sh`, files for each deployment mode, an observability stack, a config example |
| `scripts/` | Release build, CI checks, the install smoke test and its scripted model, the from-source installer; `scripts/docs-site` renders `docs/` for the site |
| `website/` | The pages published at openagentcore.dev, with `docs/` under `/docs` |

## Rules

A change keeps the rules in [`docs/contracts.md`](./docs/contracts.md), and these:

1. **The event log is the only source of session state.** Do not keep session state
   anywhere but `events` and `sessions`.
2. **The dispatcher has no MySQL dependency.** `cmd/oac-dispatcher`, `internal/dispatcher`,
   `internal/sandbox` and `internal/telemetry` must not import `internal/store` or the MySQL
   driver. A dispatcher in its own process reaches the control plane only through the
   internal RPC.
3. **Metric labels stay low-cardinality.** No group, session or sandbox IDs, error text or
   raw tool names. Pass paths through `telemetry.NormalizeRoute` and tool names through
   `telemetry.NormalizeToolBucket`.
4. **No secrets in logs.** Do not log API keys, tokens or vault values.

## Before you finish a change

```bash
bash scripts/ci-check.sh
```

It checks rule 2, runs `go vet`, builds with and without the `microsandbox` tag, builds the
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

go test -count=1 ./...
```

The tests of the `mcode` engine load its core from `harnesses/mcode/core`, which a checkout
does not hold; without it they skip. This builds it from the MiniMax Code tag
`harnesses/mcode/core.lock.json` pins, as CI does:

```bash
harnesses/mcode/build/build-core.sh /tmp/mcode-checkout harnesses/mcode/core
```

CI runs the same tests, most of them with the race detector.

`scripts/install-smoke.sh <oac command> <core image>` installs a core with Docker, sends a
first message that runs a command in a sandbox, and uninstalls. CI runs it on every pull
request.

Do not commit build output or `vendor/`.
