# Architecture

OpenAgentCore is an open-source implementation of Managed Agents: an API to define agents,
run them in sessions, and let them use tools inside a sandbox. This page describes the
parts and how a turn moves through them. The rules the code must keep are in
[`contracts.md`](./contracts.md); how to spread the parts over hosts is in
[`deployment-modes.md`](./deployment-modes.md).

## Parts

| Part | Code | Job |
|---|---|---|
| Control plane | `internal/api`, `internal/policy`, `internal/webhooks` | Serves the API, the Console and two RPC listeners; authenticates callers; appends their events to the log |
| Runner | `internal/runner`, `internal/harness` | Claims a thread that has work and runs one turn of it through a harness |
| Harness driver | `harnesses/minimax-code/driver.mjs` | The agent loop: calls the model and decides on tool calls. A separate process the runner talks to over stdio |
| Dispatcher | `internal/dispatcher`, `internal/sandbox` | Creates a sandbox for a session with tool calls waiting, starts a worker in it, and removes sandboxes nobody owns |
| Worker | `harnesses/minimax-code/worker.mjs` | Runs inside the sandbox, executes tool calls and reports the results |
| Store | `internal/store`, `internal/contracts/schema.sql` | MySQL 8 tables and the queries on them |
| Console | `apps/ma-console` | Web UI, served at `/ma/` |

The control plane, runner and dispatcher are roles of `oac-server`. `oac-dispatcher` is the
dispatcher alone.

## State

Session state lives in MySQL. Four tables carry a session:

- `events` is an append-only log, one sequence per thread of a session. Event lists, SSE
  streams and session status are all read from it.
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

A session's `/workspace` is a volume that outlives any one sandbox.

## Leases

A runner or a sandbox can stall and be replaced while it still believes it is in charge.
Every claim therefore has a number and an expiry: `epoch` on `run_leases`, `generation` on
`work`. Each write carries the number, and the store checks it in the same transaction as
the write. A holder with an old number or an expired lease is refused. The exact checks are
in [`contracts.md`](./contracts.md#leases).

## API

The same resources are served under two prefixes. `/cma/v1` follows the Managed Agents wire
format, so existing SDKs work against it. `/v1` adds this project's own fields and
resources. The differences are listed in [`contracts.md`](./contracts.md#two-prefixes).

Resources: `agents`, `environments`, `sessions`, `skills`, `files`, `vaults`,
`memory_stores`, `webhook_endpoints`, `models`, `usage` and `edge_dispatchers`; on `/v1` only,
`model_configs`, `cluster`, `automations` and `channels`. The Console signs people in and
manages workspaces and API keys through `/v1/console/*`. `cluster`, `edge_dispatchers` and
writes to `model_configs` are for administrators; see [Who can do what](./access.md).

Dispatchers in other processes use the internal RPC listener. Workers use the worker RPC
listener. Neither is mounted on the public port.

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
- **Worker tokens.** A worker authenticates with a token bound to one session and one
  generation. The dispatcher passes it on stdin, not in the command line or environment.
- **Edge tokens.** Only a SHA-256 hash is stored. A token is limited to its group, to
  `self_hosted` environments and to the dispatcher RPC methods.
- **Logs.** Server and dispatcher logs pass through a filter that redacts known token
  formats.

Health checks, metrics and traces are described in
[`deployment-modes.md`](./deployment-modes.md#health-metrics-and-traces).
