# Contracts

Rules that hold across packages. Code in several places relies on each of them, so a change
to one needs a change everywhere it is assumed. The types and request validators are in
[`internal/contracts/contracts.go`](../internal/contracts/contracts.go); the tables are in
[`internal/contracts/schema.sql`](../internal/contracts/schema.sql).

## API

### Two prefixes

| | `/cma/v1` | `/v1` |
|---|---|---|
| Updating a resource | `POST` only; other methods get `405` | `POST`, `PATCH` or `PUT` |
| Updating a webhook endpoint | `PATCH` only | `PATCH`, `POST` or `PUT` |
| `harness` on an agent | `400` on write, left out on read | `{"id": "...", "version": "..."}`, version optional |
| Events | Only the event types and fields in `cmaFields` (`internal/store/projection.go`); `agent.thinking` carries no text | As stored |
| `model_configs`, `cluster`, `automations`, `channels` | `404` | Served |

`/v1` has one event type that Managed Agents does not: `system.message`, a notice about the
session's sandbox, for example that it was restarted or that the session moved to another
sandbox host and its files did not come along. The agent is told the same text.

### Routes

`routes` in [`internal/api/routes.go`](../internal/api/routes.go) lists every operation
served under the two prefixes, Console routes included. A request that matches none of them
gets `404`, or `405` when the path is listed with other methods, before any handler runs: a
new handler needs its route in the list. A test in `cmd/oac` then asks for a command for
it, or for a line in `notExposed` that says why it has none.

### Authentication

A caller sends an API key in `x-api-key` or `Authorization: Bearer`, or the Console's
`oac_session` cookie. An API key belongs to one group, and `X-Group-Id` is ignored with it.
Request headers that start with `x-verified-` or `x-ma-verified-` are dropped on arrival.

An account that is a member of the admin space, or an API key of that space, is an
administrator. `cluster`, `edge_dispatchers`, writes to `model_configs`, and the Console
routes for spaces, members and API keys answer `403` to anyone else. `model_configs`
belong to the installation: every group reads the same list, and a caller who is not an
administrator gets only `model_alias`, `provider_type` and `upstream_model` of the enabled
ones. See [Who can do what](./access.md).

The config file can replace the built-in accounts with fixed keys (`auth.use: static-key`)
or an HTTP service (`auth.use: http`).

### Errors

- Every resource belongs to a group. Asking for another group's resource, or for a deleted
  session, returns `404 not_found_error`.
- Posting events to an archived session returns `400`.
- A `POST .../events` body needs a non-empty `events` array. The accepted types are
  `user.message`, `user.interrupt`, `user.tool_confirmation`, `user.custom_tool_result` and
  `user.define_outcome`; any other returns `400`.
- Answering a tool call that is already closed returns `409` with error type
  `invalid_request_error`.
- `plugins` on an agent, and `ptc` or `ptc_enabled` set to true, return `400`. They are not
  implemented.

### Response headers

Every response carries `request-id` (`req_` and 24 hex digits) and `trace-id` (32 hex
digits). An error body repeats the first as `request_id`. `trace-id` is the trace of the
caller's `traceparent` when one was sent, otherwise a new one.

### Idempotency

A `POST`, `PUT`, `PATCH` or `DELETE` with an `Idempotency-Key` header is remembered for 24
hours under group, method, path and key, with a hash of the body.

- The same key with the same body returns the stored response, with the header
  `idempotent-replayed: true`.
- The same key with another body returns `400 invalid_request_error`.
- The same key while the first request is still running waits for it, up to 10 seconds,
  and returns its response; after that, `409 conflict_error`.
- A response of `402`, `429` or `5xx` is not stored: the same key runs the request again.

### Agent versions

Every update of an agent makes a new version, and the earlier ones stay.
`GET /agents/{id}/versions` lists them, newest first, with `limit` and `page`;
`GET /agents/{id}?version=N` reads one. A version carries its own `version`, and its
`updated_at` is when it was made.

### Models

`GET /models` and `GET /models/{id}`, on both prefixes, give the models an agent can name:
the enabled `model_configs`, the same for administrators and users. A model is
`{"type": "model", "id", "display_name", "created_at", "lifecycle": "active"}`; `id` is the
`model_alias`. `capabilities`, `max_input_tokens`, `max_tokens`, `line`, `deprecated_at`
and `retires_at` are present and `null`. The list is in `id` order and answers
`{"data", "has_more", "first_id", "last_id"}`; it takes `limit` (default 20), `after_id`
and `before_id`.

### Automations

Besides create, read, update and `archive`: `POST /automations/{id}/pause` and `/resume`,
`POST /automations/{id}/run` to start a run now (answers the run), `GET
/automations/{id}/runs` and `/runs/{run_id}` for its history, and `DELETE
/automations/{id}`, which removes the automation with its runs and answers
`{"id", "type": "automation_deleted"}`. A session a run already started stays.

### Builds and usage

- `POST /environments/{id}/builds` answers `202`.
- `GET /usage/segments` takes a time window as `start` and `end`, each an RFC 3339 time or
  milliseconds.

### Console routes

Under `/v1/console`, with the Console's cookie:

| Route | |
|---|---|
| `POST /auth/login`, `POST /auth/logout`, `GET /auth/me` | Sign in with an account or an API key, sign out (`204`), who is signed in |
| `POST /signup` | The first account; later ones when sign-up is open |
| `GET /workspaces`, `POST /groups` | Every space with its size; a new space |
| `GET`, `PATCH`, `DELETE /groups/{group_id}` | Read, rename (`{"name"}`), delete |
| `GET`, `POST /groups/{group_id}/members` | List members; add one by `email` with a `role` |
| `PATCH`, `DELETE /groups/{group_id}/members/{user_id}` | Change a role (`owner`, `admin`, `member`); remove (`204`) |
| `GET`, `POST /api_keys`, `DELETE /api_keys/{id}` | The keys of the space in `X-Group-Id` |

The space, member and key routes are for an administrator signed in with an account;
`GET /workspaces` also takes an administrator's API key. Three things are refused with
`409`:

- Deleting the admin space, or a space that still has an agent that is not
  archived, a session, or an automation that is not archived. Deleting a space revokes
  its API keys and edge dispatcher tokens and removes its memberships; what else it held
  stays in the database, unreachable.
- Changing the role of a space's only owner, or removing them.
- Removing the first account from the admin space.

## RPC

The internal RPC (`-rpc-addr`) and the worker RPC (`-worker-addr`) speak JSON-RPC 2.0 over
`POST`, each on its own port. The caller sends a bearer token: `OAC_INTERNAL_RPC_KEY` or an
edge token on the internal RPC, a work token on the worker RPC.

A dispatcher in another process uses these internal RPC methods and no others:
`queue.poll`, `queue.ack`, `queue.stop`, `queue.fail`, `queue.inspect`,
`queue.pendingDeletes`, `queue.confirmDeleted`, `work.reportDegradedRebuild` and
`memory.syncFromSession`. An edge token may call only these, and only for sessions of its
group that use a `self_hosted` environment.

`queue.fail` is for a sandbox that cannot be created: it answers the session's open sandbox
tool calls with an error and stops the work, so the turn ends.

The worker RPC serves `sandbox.read`, `sandbox.submitResult`, `work.heartbeat`, `work.stop`
and `resources.resolve`.

## Storage

- Tables are InnoDB with `utf8mb4` and `utf8mb4_bin`, and have no foreign keys.
- Every connection runs at `READ COMMITTED`. `OpenMySQL` sets it and fails if it is not in
  effect.
- JSON from clients is stored in `LONGTEXT` columns, not MySQL `JSON` columns, and returned
  byte for byte, key order included.
- Timestamps and lease deadlines are milliseconds from the database clock, never from the
  process clock.
- The server applies the schema at start: `CREATE TABLE IF NOT EXISTS`, then the additive
  changes in `applyAdditiveMigrations` (`internal/store/db.go`). A schema change must be
  additive.

### Dedupe keys

`events` has a unique key on `(session_id, dedupe_key)`. Writing an event with a key that
exists is how a retried write becomes a no-op. The harness writes these keys too. The
builders are in `contracts.go`:

| Key | Event it marks |
|---|---|
| `req:<tool_use_id>` | Tool call requested |
| `res:<tool_use_id>` | Tool result |
| `dlv:<tool_use_id>` | Tool call delivered to a sandbox |
| `cfm:<thread_id>:<tool_use_id>` | Tool confirmation |
| `cst:<thread_id>:<tool_use_id>` | Custom tool result |
| `use:<thread_id>:<event_id>` | Input event consumed by a turn |
| `thr:<thread_id>`, `tarc:<thread_id>` | Thread created, thread archived |

## Lock order

A transaction that locks rows in more than one of these tables takes them in this order:

1. `session_metadata`, the session's row
2. `sessions`, the thread rows: every thread other than `main` in ascending `thread_id`,
   then `main`
3. `run_leases`, in the same thread order
4. `work`, the session's row

`CompareThreadLockOrder` in `contracts.go` gives the thread order. Any other order can
deadlock against existing code.

## Leases

Two things are leased: a thread's turn to a runner (`run_leases.epoch`), and a session's
sandbox to a dispatcher and its worker (`work.generation`). A lease is valid while
`lease_until` is in the future, and for `work` while `state` is not `stopped`.

- **Fencing.** A write on behalf of a holder names its epoch or generation. The store
  locks the lease row, compares the number and the expiry, and only then writes, all in one
  transaction (`VerifyThreadLease` and `VerifyWorkLease` in `internal/store/session_log.go`).
  A stale holder gets `OwnershipLostError`, JSON-RPC code `-32000`, and must stop.
- **Work tokens.** A worker's token is an HMAC over session, generation and expiry. The
  worker RPC answers a missing or invalid token with HTTP `403`.
- **Takeover.** When a sandbox's lease expires, the work queue stops that generation and, in
  the same transaction, closes the tool calls that had been delivered to it and are not safe
  to repeat, with an `unknown_outcome` error result.
- **Retries.** A turn that fails is retried. After three attempts the thread is closed with
  stop reason `retries_exhausted`.
- **Shutdown.** A runner that is shutting down cancels the turns still running and releases
  their leases without counting an attempt. Another runner can claim them at once.

## Closing a thread

Retry exhaustion, archiving a thread that is still busy, and deleting a session all close
a thread through `SettleThreadTerminalTx` (`internal/store/session_log.go`), in one
transaction:

1. Append `user.interrupt` if the caller asks for it and none is pending.
2. Give every open tool call an error result.
3. Mark waiting input events as consumed.
4. Append `session.status_idle` with the stop reason.

## Harness

A harness is two programs and a declaration (`HarnessDeclaration` in `contracts.go`).
Harness-specific logic stays inside them; `internal/runner` knows only the protocol.

- **Driver.** A process the runner starts and talks to over stdio, in newline-delimited
  JSON-RPC 2.0. The runner calls `ping`, `drive`, `cancel` and `ring`. The driver calls back
  with `runner.*` methods to read and append events. One driver process serves many turns
  at once.
- **Worker.** A script the dispatcher runs inside the sandbox. It talks to the server only
  through the worker RPC.

`cmd/fake-harness` is a second implementation of the driver protocol, used in tests.

## Sandbox providers

A provider implements `SandboxProvider` in `contracts.go`: create, exec, stop, remove,
remove volume, inspect.

- The dispatcher records a sandbox before it creates it: in the `sandboxes` table when it
  runs inside `oac-server`, in its state file otherwise. That record is how leftovers are
  found after a crash.
- On session delete, sandboxes are removed before the volume, and the delete is confirmed
  to the control plane last.
