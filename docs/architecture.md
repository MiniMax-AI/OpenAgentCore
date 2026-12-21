# Architecture

## Parts

| Part | Code | Job |
|---|---|---|
| Control plane | `internal/api`, `internal/policy`, `internal/webhooks` | Serves the API, the Console and two RPC listeners; authenticates callers; appends their events to the log |
| Runner | `internal/runner`, `internal/harness` | Claims a thread that has work and runs one turn of it through a harness |
| Harness driver | `harnesses/mcode/driver.mjs` | The agent loop: calls the model and decides on tool calls |
| Dispatcher | `internal/dispatcher`, `internal/sandbox` | Creates a sandbox for a session with tool calls waiting, starts a worker in it, and removes sandboxes nobody owns |
| Worker | `harnesses/mcode/worker.mjs` | Runs inside the sandbox, executes tool calls and reports the results |
| Store | `internal/store`, `internal/contracts/schema.sql` | MySQL 8 tables and the queries on them |
| Console | `apps/ma-console` | Web UI, served at `/ma/` |

[Deployment modes](./deployment-modes.md) says which process runs which part.

## State

Four MySQL tables carry a session:

- `events` is an append-only log, one sequence per thread of a session: the main thread
  and one for each sub-agent. Event lists, SSE streams and session status are all read
  from it.
- `sessions` has one row per thread: the end of its log, its status, and how many sandbox
  tool calls are waiting.
- `run_leases` records which runner holds a thread's turn.
- `work` records which sandbox, if any, serves a session.

An event and the thread row it changes are written in one transaction.

## How a turn runs

1. A client posts an event to `/v1/sessions/{id}/events`. The control plane appends it.
2. A runner claims the thread by taking its lease and asks the harness driver to run the
   turn. The driver calls the model itself. It reads and appends events through the runner.
3. When the model calls a tool that runs in the sandbox, the driver records the call. A
   dispatcher finds the session in the work queue, creates its sandbox if it has none, and
   starts the worker.
4. The worker fetches open tool calls from the worker RPC, runs them and submits the
   results. The driver continues the turn.
5. The turn ends with a `session.status_idle` event that carries the stop reason.

### Comparing MiniMax Code releases

The Go test job publishes a compatibility report in its GitHub Actions summary.
It compares the pinned checkout's built-in tool list and task schema with the
tools a standard main agent sees, then lists the integration checks that ran.
Skipped and incomplete checks appear separately. For a local report after
building the locked core, run the following commands from the repository root.

```bash
OAC_REAL_LLM_TEST=0 go test -json -count=1 ./internal/integration > /tmp/oac-tests.jsonl
node scripts/report-mcode.mjs /tmp/mcode-checkout /tmp/oac-tests.jsonl
```

## Leases

A runner or a sandbox can stall and be replaced while it still believes it is in charge,
which is why every claim is a [lease](./contracts.md#leases).

## Limits and policy

`internal/policy` applies per-group limits on request rate, running sessions, open SSE
streams and stored bytes. It can also call an HTTP guard before a session is created or
given input, and a safety reviewer on content. A request that only interrupts a session,
denies a tool call or deletes a session always passes.

These are set in a config file passed with `-config`; see
[`deploy/ma.yaml.example`](../deploy/ma.yaml.example).

## Webhooks and usage reports

A webhook or usage report is written to the `outbox` table in the transaction of the change
that caused it. The control plane delivers it afterwards and retries on failure.

## Security

- **Secrets at rest.** Model keys, vault credentials and repository tokens are each
  encrypted with their own AES-256-GCM key, which is stored encrypted under
  `OAC_MASTER_KEY`.
- **Outbound requests.** Webhook delivery, the harness's `web_fetch` and remote MCP calls,
  OAuth discovery for vaults, and repository clones resolve the host name themselves, refuse
  loopback, private and link-local addresses, and connect to the address they checked.
- **Vault secrets.** A sandbox holds a placeholder, and the real value is put into its
  requests [on the way out](./credentials.md#what-reaches-the-sandbox).
- **Worker tokens.** The dispatcher passes a worker its token on stdin, not in the command
  line or environment.
- **Edge tokens.** Only a SHA-256 hash is stored.
- **Logs.** Server and dispatcher logs pass through a filter that redacts known token
  formats.
