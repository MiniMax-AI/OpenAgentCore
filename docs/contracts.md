# Contracts

Rules that code in several packages relies on; changing one means changing every place
that assumes it. The types and request validators are in
[`internal/contracts/contracts.go`](../internal/contracts/contracts.go); the tables are in
[`internal/contracts/schema.sql`](../internal/contracts/schema.sql).

## API

```bash
OAC=http://localhost:8080
KEY=<your API key>

SESSION=$(curl -s "$OAC/v1/sessions" -H "x-api-key: $KEY" -H 'content-type: application/json' -d '{
  "agent": "<agent id>",
  "environment_id": "<environment id>",
  "initial_events": [{"type": "user.message", "content": [{"type": "text", "text": "Write a haiku to /workspace/haiku.txt, then read it back."}]}]
}' | jq -r .id)

curl -s "$OAC/v1/sessions/$SESSION/events" -H "x-api-key: $KEY" | jq -r '.data[] | "\(.type)  \(.content[0].text // "")"'
```

`oac <resource> <command> --help` prints the method and path of every operation.

### Two prefixes

The same resources are served under two prefixes. `/cma/v1` follows the Managed Agents wire
format: a Managed Agents client works against it with `<server address>/cma` as its base
URL. `/v1` adds this project's own fields and resources.

| | `/cma/v1` | `/v1` |
|---|---|---|
| Updating a resource | `POST` only; other methods get `405` | `POST`, `PATCH` or `PUT` |
| Updating a webhook endpoint | `PATCH` only | `PATCH`, `POST` or `PUT` |
| `harness` on an agent | `400` on write, left out on read | `{"id": "...", "version": "..."}`, version optional |
| `fallback_model` on an agent | `400` on write, left out on read | `{"id": "..."}` |
| Events | Only the event types and fields in `cmaFields` (`internal/store/projection.go`); `agent.thinking` carries no text | As stored |
| `model_configs`, `cluster`, `harnesses`, `automations`, `channels` | `404` | Served |

`/v1` has two event types that Managed Agents does not: `system.message`, a notice about the
session's sandbox, for example that it was restarted or that the session
[moved to another sandbox host](./install.md#where-a-sessions-files-live), whose text the
agent is told too; and `session.model_switched`, when a turn goes on with the agent's
[fallback model](#fallback-model).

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

What only an [administrator](./access.md#administrators) may do answers `403` to anyone
else. `model_configs` belong to the installation: every group reads the same list, and a
caller who is not an administrator gets only `model_alias`, `provider_type`,
`upstream_model` and `info` of the enabled ones.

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
- Creating or updating an agent whose `model` is not one of [`/models`](#models) returns
  `400`.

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

### Fallback model

An agent may name a second model as `fallback_model`, `{"id": "<model alias>"}` or the alias
alone, beside `model`. It is kept with the agent's version, and a sub-agent has its own. It
must be connected and switched on, and be another model than `model`, when the agent is
saved; `null` removes it. A session is refused when its harness does not speak the
fallback model's protocol.

When a drive reports that its model failed (`model_failed`, see [Retries](#leases)), the
runner writes a `session.model_switched` event and drives the turn again, from where it
stopped, on the fallback model:

```json
{"type": "session.model_switched", "id": "sevt_12", "processed_at": "...",
 "model": {"id": "main"}, "fallback_model": {"id": "backup"},
 "thinking_level": "high",
 "error": {"message": "what the model's endpoint said"}}
```

The rest of the turn stays on the fallback model, through yields, approvals and restarts; the
next turn starts on `model` again. If the fallback model fails too, the turn ends with its
error. A sub-agent's thread switches to its own fallback model, and the session's stream
shows the event with `session_thread_id`. A fallback model that was switched off after the
agent was saved, or is the model the session runs with, is not used. A session's
[usage](#usage) counts the tokens of each model request under the model that served it, and
its list cost prices them at that model's price.

### Tools

An agent has the tools its definition lists, and no others:

- `{"type": "agent_toolset_20260401"}` in `tools` gives it `bash`, `read`, `write`, `edit`,
  `glob`, `grep` and `ask_user`, and `web_fetch` where the environment's networking allows
  a host. On `mcode` it also gives the main thread `todowrite` for the session's task
  list and the [task tools](#child-threads) for delegation.
- `{"type": "mcp_toolset", "mcp_server_name": "..."}` in `tools` gives it the tools of the
  entry of `mcp_servers` with that name. A server that no `mcp_toolset` names gives it none.
  MiniMax Code can defer large catalogs. `tool_search` finds deferred tools and
  `mcp_invoke` runs one as a direct call. The MCP events name the target tool and its arguments.
- Each `custom` entry in `tools` is a tool the caller runs.

An agent that lists none of these can only answer in text. When the model calls a tool the
agent does not have, the call gets an error result and nothing runs.

Both toolsets take a `default_config` for all their tools and `configs` for one tool each,
by `name`. `"enabled": false` removes a tool. A per-tool `enabled` overrides the default.
For compatibility, a per-tool policy with no `enabled` flag still selects the tool
on M Code. With the default off, `todowrite` and the native task tools still
need `enabled: true`. A separate delegation declaration also enables the task tools.

**The `mcode@0.10.0` adapter runs enabled tools without approval.** This includes commands, file writes,
sub-agents and MCP calls, even for agents saved with `always_ask` or no MCP policy. Before
upgrading, disable tools that should not run automatically. Existing sessions keep their
pinned builds. `ask_user` questions and caller-run tools still wait for answers or results.

The API accepts `permission_policy.type` of `always_allow` or `always_ask` and rejects
other values with `400`. Builds advertising `bypass_permissions.v1` ignore that field
and record `evaluated_permission: allow` for enabled tools. On builds that honor it,
`always_allow` runs the tool immediately and `always_ask` pauses with `requires_action`
until `user.tool_confirmation` answers `allow` or `deny` for that `tool_use_id`.
Earlier M Code builds default to `always_allow` for built-ins and `always_ask` for MCP.

### Models

`GET /models` and `GET /models/{id}`, on both prefixes, give the models an agent can name:
the enabled `model_configs`, the same for administrators and users. A model is
`{"type": "model", "id", "display_name", "created_at", "lifecycle": "active"}`; `id` is the
`model_alias`. `line`, `deprecated_at` and `retires_at` are present and `null`. The list is
in `id` order and answers `{"data", "has_more", "first_id", "last_id"}`; it takes `limit`
(default 20), `after_id` and `before_id`.

Four fields come from the model's info, and are `null` where it says nothing:

| Field | From |
|---|---|
| `display_name` | `info.name`; the `model_alias` without one |
| `max_input_tokens` | `info.limit.input`, else `info.limit.context` |
| `max_tokens` | `info.limit.output` |
| `capabilities` | `image_input` from `info.modalities.input`, `thinking` from `info.reasoning`, `structured_outputs` from `info.structured_output`, each `{"supported": bool}` or `null` |

### Model info

A model config carries `info`, what is known of the model, and `catalog_model`, the
`provider/model` id of the model in the public catalog. `info` has the catalog's fields:
`name`, `description`, `family`, `release_date`, `knowledge`, `open_weights`, `status`,
`modalities` (`input`, `output`), `attachment`, `tool_call`, `reasoning`,
`reasoning_options`, `interleaved`, `structured_output`, `temperature`, `limit` (`context`,
`input`, `output`, in tokens) and `cost` (`input`, `output`, `cache_read`, `cache_write`, in
USD per million tokens). A value nobody has stated is `null`: the server holds no list of
models or prices of its own.

Each value comes from the first of three sources that states it, and `info.source` names it
per value (`manual`, `endpoint`, `catalog`):

1. The administrator. A write sets the fields it names under `info`, and `null` clears one;
   the next refresh fills a cleared value from the other two.
2. The model's endpoint: `GET {base_url}/models` and `/models/{id}` for `openai-completions`,
   `GET {base_url}/v1/models/{id}` for `anthropic-messages`, with the model's key.
3. The catalog: `-model-catalog-url` or `OAC_MODEL_CATALOG_URL`, by default
   `https://models.dev/api.json`, empty for none. The server downloads it whole, at most
   twice a day, and searches its own copy, so no model name leaves the installation.

The catalog lists a model once per provider that serves it. What a model is (`name` to
`temperature` in the list above) is read from the entry `catalog_model` names. `limit` and
`cost` belong to one provider's service, and are read only from the entry of the provider
at the config's `base_url`: the one whose API host is that host or, for a provider the
catalog gives no API address, the one whose documentation is on the same domain, taken as
the last two labels of the host (`api.anthropic.com` is the provider documented at
`docs.anthropic.com`). Where several providers are found there, a value is filled only
when they all state the same. `catalog_model` is filled in when the
upstream model's name points to one model: it is a model id of that provider, or, without
its `vendor/` prefix and whatever its case, the name of exactly one model. Otherwise the
administrator sets it; `GET /model_catalog?q=` searches the catalog and answers up to 20
`{"id", "name"}`.

The endpoint and the catalog are asked when a config is created, when its address,
upstream model, key or `catalog_model` changes, and by `POST
/model_configs/{alias}/refresh`. Each is given a few seconds; a source that does not answer
leaves its values empty and the write succeeds. `POST /model_configs/discover` with
`{"provider_type", "base_url", "api_key"?}` answers the endpoint's models before one is
saved, as `{"data": [{"id", "catalog_model", "info"}]}`; an endpoint that gives no list
answers an empty `data` and a `reason`. These three routes are the administrator's.

A driver is given `base_url` in its protocol's form: for `openai-completions` it ends in the
API version, `/v1` when the path names none (`/api/v3` stays as it is); for
`anthropic-messages` it does not end in `/v1`. A trailing slash is dropped. The config keeps
what was saved.

A turn's request carries `info.limit.output` as `max_tokens` (8192 without one). When
`info.reasoning_options` lists effort levels, `thinking_level` must be `off` or one of them.
A model whose `thinking_level` is `off` or `none`, or whose `info.reasoning` is `false`, is
not asked to think.

On `/v1`, consumed user messages and committed agent messages, thinking events
and tool calls carry `model.id` (the primary alias) and `thinking_level` (the
level sent to the driver, or `off`). Only a drive using the fallback also reports
`fallback_model.id`. In that case the level is the fallback's, just as on
`session.model_switched`. Pending inputs, older message records and the
`/cma/v1` projection omit these fields.

### Usage

A session's `usage` adds up what the model's endpoint said each of its requests used, in
four counts: `input_tokens` that were neither read from a cache nor written to one,
`cache_read_input_tokens`, `cache_creation_input_tokens` and `output_tokens`. Reasoning
tokens are output tokens and are counted there, once. An `openai-completions` endpoint
does not report cache writes, so that count stays 0 for its models. A thread's `usage` and
the tokens of a usage segment are the same counts. On `/v1`, a session's `usage.by_model`
splits all four counts by the model config that served each request, keyed by its alias, so
its parts add up to them. The alias is the `model_alias` a driver puts on the request's
`span.model_request_end`, which is its drive's `llm.model_alias` (the fallback model's on a
drive that runs it). A request whose span names none, such as one written before spans named
it or an outcome grader's, is counted under the session's model. A sub-agent's requests are
its own model's. `web_fetch_requests` counts the
`web_fetch` calls that ran: an allowed call from its `agent.tool_use`, and an asked-then-allowed
call from its `user.tool_confirmation` (which carries the confirmed call's `tool_name`), each once.

### Budgets

A session's `budget.max_tokens` is held against the four counts of its `usage` together,
and `budget.max_list_cost` is counted from `usage.by_model`, each model's tokens at that
model's `info.cost`: input and output tokens at `input` and `output`, cache reads and writes
at `cache_read` and `cache_write`, or at `input` where the model has no price for them. Other
prices the catalog may list (per tier, per modality) are not used. A cost budget needs a
price for each model the session can run on: its model, its agent's fallback model, and the
model and fallback model of each agent its agent can call. Creating or updating a session
with `max_list_cost` answers `400` and names a model without `cost`; a fallback model or a
called agent's model that is not connected needs none. Token and time budgets do not need a
price.

A model that serves the session without a price, such as one whose price was removed later,
has its tokens counted at the price of the session's model, so the limit still holds. On
`/v1`, `usage.unpriced_models` names such models, and `usage.list_cost` is what the tokens
have cost, `{"amount": "0.004200", "currency": "USD"}`. It is `null` only when the session's
own model has no price; a cost limit cannot be held then.

### Automations

Besides create, read, update and `archive`: `POST /automations/{id}/pause` and `/resume`,
`POST /automations/{id}/run` to start a run now (answers the run), `GET
/automations/{id}/runs` and `/runs/{run_id}` for its history, and `DELETE
/automations/{id}`, which removes the automation with its runs and answers
`{"id", "type": "automation_deleted"}`. A session a run already started stays.

### Builds and usage

- `POST /environments/{id}/builds` builds the environment as it is saved and answers `202`.
  The body is empty or `{"force": true}`. A build is `waiting` until a dispatcher takes it,
  then `building`, then `ready` or `error` with `status_reason` `{"step", "message"}`. A
  `ready` build has `installed`, what it found: `{"os", "packages": [{"manager", "name",
  "version"}]}`. `GET .../builds/{build_id}/logs` answers the log so far at any time.
- `POST /environments/{id}/builds/{build_id}/activate` makes a `ready` build the one new
  sessions start from, and answers the environment.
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
`queue.poll`, `queue.beat`, `queue.ack`, `queue.stop`, `queue.fail`, `queue.inspect`,
`queue.pendingDeletes`, `queue.confirmDeleted`, `queue.secrets`, `build.claim`,
`build.report`, `work.reportDegradedRebuild` and `memory.sync`. An edge token is checked on
every request. It may call only these, only for sessions and builds of its group that use a
`self_hosted` environment, and only for memory stores mounted read-write on the session. A
session that does not exist and one the token may not see get the same `403`.

`queue.secrets` returns the vault secrets of a session whose work item is running, as they
are now, for the proxy of a [Docker sandbox](./credentials.md#what-reaches-the-sandbox).

`queue.fail` is for a sandbox that cannot be created: it answers the session's open sandbox
tool calls with an error and stops the work, so the turn ends.

The worker RPC serves `sandbox.read`, `sandbox.submitResult`, `work.heartbeat`, `work.stop`,
`resources.resolve` and `resources.read`. A sandbox has the session's files from the start.
With the last two the worker fetches a file attached later, before the next tool call runs.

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
  additive: a new table goes in `schema.sql`, a new column on an existing table also in
  `applyAdditiveMigrations`.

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
| `mswitch:<thread_id>:<epoch>` | A turn's switch to its fallback model, in the claim of that epoch |
| `use:<thread_id>:<event_id>` | Input event consumed by a turn |
| `thr:<thread_id>`, `tarc:<thread_id>` | Thread created, thread archived |
| `tmsg:<tool_use_id>`, `tstp:<tool_use_id>` | Input, interrupt a call put on a child thread |
| `tdone:<thread_id>:<event_id>` | A parent's record of the end of its child's turn |
| `mr:<call_id>:<attempt>` | A model request's usage span (an engine that meters each physical attempt) |
| `mrs:<call_id>:<attempt>` | The start span of that model request |

### Memory stores

A sandbox works on a copy of each memory store its session has mounted read-write. The copy and
the store are brought together every 30 seconds while the sandbox runs, when it stops, and before
the worker starts in a resumed one. In the server's own process, a result handed in through
`sandbox.submitResult` is preceded by a sync too. `memory.sync` compares each file with the
content the two last agreed on, which is recorded beside the copy, as `/mnt/memory/.<name>.json`:

| In the store | In the sandbox | Result |
| --- | --- | --- |
| Not changed | Changed, added or deleted | The store takes it over |
| Changed, added or deleted | Not changed | The sandbox takes it over |
| Changed | Changed or deleted | The sandbox gets the store's version |
| Deleted | Changed | The store gets the sandbox's version |

The third row drops what the agent wrote, and the dispatcher logs it. Every version that reached
the store is in the memory's versions. A file that is too large or not text is not saved, and does
not count as deleted. When the directory itself is gone, the sandbox gets the whole store again.

The record also holds the store's last version at that time. A sync that finds later versions
written by its own session takes them as agreed: the store had carried out an earlier sync, but
the answer did not reach the sandbox.

What the store wants changed in the sandbox is recorded before the files are touched. If that is
cut short, the next sync does not take the changes that did get made for the agent's own. A
sandbox that cannot be written to does not hold up the session: the store has what the agent
saved, and the next sync tries again.

## Lock order

A transaction that locks rows in more than one of these tables takes them in this order:

1. `session_metadata`, the session's row
2. `sessions`, the thread rows: every thread other than `main` in ascending `thread_id`,
   then `main`
3. `run_leases`, in the same thread order
4. `work`, the session's row

`CompareThreadLockOrder` in `contracts.go` gives the thread order. Any other order can
deadlock against existing code. A transaction that writes the end of a child thread's turn
locks the parent's thread row up front, in this order; the store refuses the write when it
does not.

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
  stop reason `retries_exhausted`. A driver whose `drive` result carries `error` and
  `"stop": true`, because another try would fail the same way, has the thread closed so at
  once, with that error. A result with `"model_failed": true` says the model failed: its
  endpoint was down or timed out, or refused the request for a rate limit, a quota, the
  credentials or a model it does not have. The runner then goes on with the agent's
  [fallback model](#fallback-model) if it has one. `drive` params carry
  `"model_fallback": true` when the runner would, so a driver may end the drive at the
  model's first failure instead of retrying it, and `"on_fallback_model": true` when `llm`
  is the fallback model.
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

### Manifest

The harnesses of an installation are the entries of one JSON file, the manifest. The
image ships `/opt/oac/harnesses/harnesses.json` (`harnesses/harnesses.json` here), with the
harness it bundles:

```json
{"harnesses": [{
  "id": "mcode",
  "version": "0.10.0",
  "dir": "mcode",
  "driver": {"runtime": "node", "command": ["driver.mjs"]},
  "worker": "worker.mjs",
  "protocol": 1,
  "capabilities": ["bypass_permissions.v1", "custom_tools.v1", "mcp.v1", "resume_by_call_id.v1", "sandbox_ops.v1", "skills.v1", "subagents.v1", "submit_custom_tool_result.v1"],
  "model_protocols": ["anthropic-messages", "openai-completions"],
  "thinking": true,
  "idempotent_tools": ["read", "grep", "glob"],
  "driver_digest": "<sha256>",
  "worker_sha256": "<sha256>"
}], "retired": ["builtin", "minimax-code"]}
```

| Field | Holds |
|---|---|
| `id`, `version` | Lowercase letters, digits, `.`, `_` and `-`. A pair is listed once. |
| `default` | This is the version an agent that names only the `id` runs with. Without it, the highest version, by semver precedence; a version that is not semver ranks below every one that is. |
| `dir` | The build's files, a path inside the manifest's directory. |
| `driver` | `command` is the program and its arguments, the program a path inside `dir`. With `runtime: "node"`, node 22 or later runs it: `-node-bin` (`OAC_NODE_BIN`), else the one on `PATH`. |
| `worker` | What the dispatcher runs in a session's sandbox, a path inside `dir`. A dispatcher on another host reads it at the same path. Without it the build runs no sandbox. |
| `protocol` | The driver protocol the build speaks. This server speaks `1`. |
| `capabilities` | What the build can do, from the [list](#capabilities). |
| `model_protocols` | The model protocols the driver calls. A session whose model speaks another is refused. |
| `thinking` | Whether the driver reports thinking. It is shown and decides nothing. |
| `idempotent_tools` | The tools whose calls a turn that crashed may run again. |
| `driver_digest` | SHA-256 of what `sha256sum` prints for every regular file under `dir`, sorted by path: one `<sha256>  <path>` line each. Links are not followed. |
| `worker_sha256` | SHA-256 of the worker. |

Beside `harnesses`, `retired` lists the ids of harnesses the installation runs no more, in
any version. An id is listed or retired, not both.

`oac-server -seal-harness-manifest <file>` writes both digests from the files. Only the
manifest names files to run; an agent or a user names a harness by `id` and `version`.

At start the server checks every entry against its files and starts each driver once. An
entry that fails is not available: the reason is logged, and administrators see it in
`GET /v1/harnesses` and on the Console's cluster page. The server starts all the same.

| Setting | Flag | |
|---|---|---|
| `OAC_HARNESS_MANIFEST` | `-harness-manifest` | The manifest. Without it no harness is installed. |
| `OAC_DEFAULT_HARNESS` | `-default-harness` | `id` or `id@version`: the harness of an agent that names none. The image and the Mode A control script set `mcode`. |

When the default is not set, not installed or not available, a session of an agent that
names no harness is refused at creation with the reason. No other harness takes its place.

### Handshake

The runner starts a driver with `ping {"protocol": 1}`, and the driver answers
`{"protocol": 1, "capabilities": [...]}`. A driver that speaks another protocol than its
entry, or does not confirm a capability its entry declares, makes the entry unavailable
with the reason. If the driver advertises `bypass_permissions.v1`, the manifest must
also declare it so clients can tell whether tools run without approval. Other extra
capabilities are ignored. The server checks `driver_digest` before each start. An entry whose
files changed becomes unavailable.

### Capabilities

| Capability | An agent needs it when it has | What it decides |
|---|---|---|
| `bypass_permissions.v1` | | Enabled tools run immediately, regardless of `permission_policy`. |
| `subagents.v1` | a `multiagent` block or a `multiagent_20261001` tool | The driver runs the agent's [child threads](#child-threads). |
| `mcp.v1` | an `mcp_toolset` tool | |
| `custom_tools.v1` | a `custom` tool | |
| `skills.v1` | `skills` | |
| `resume_by_call_id.v1` | | The driver resumes a turn at the tool call it waited on. Without it the runner settles the tool calls of a thread and drives it again. |
| `submit_custom_tool_result.v1` | | A `user.custom_tool_result` goes to the driver. Without it the server appends it. |

An agent also needs what the agents it calls need. A template may require more with
`requires`. A missing capability is refused, with the harness, its version and the missing
names, when an agent that names a harness is saved, when a template is used and when a
session is created. An agent that needs none runs on any harness.

### Child threads

On `mcode`, the standard agent toolset includes `task`, `task_append`, `task_query`,
`task_output` and `task_stop`. The model can choose MiniMax Code's `explore`, `worker`
or `verifier` without a separate agent definition. Each role uses the session's pinned
agent, including its model, fallback, instructions and skills. The role can narrow
tool access. The toolset's exclusions still apply. Disable
`task` to turn off delegation, or use `multiagent.subagents.type: "disabled"`.
Without `task_output`, tasks run in the foreground and `task_append` is unavailable.
M Code reserves `tool_search` and `mcp_invoke`. Enabled compute, skill and web
tools take precedence over a custom tool with the same name. A custom `task` takes the place of the native task
family. Other custom controls replace only the matching tool. A custom `task_output`
cannot read native background results, so delegation stays in the foreground.

An explicit `multiagent` block supplies its own directory in place of those roles.
A bare `multiagent_20261001` tool lists the agent itself. Each piece of work runs in a child thread
of the same session: it shares the session's event log and sandbox and has its own context,
run lease and runner slot. Only `main` starts children, and a child starts none. A session
has at most 25 children; one more is refused with `ThreadLimitError`.

- **Start.** `runner.log.startThread {threadId, created, input, request?}` does in one
  transaction, fenced on the caller's lease: the child's rows; its `session.thread_created`
  (`thr:<thread_id>`), which is `created` with `session_thread_id` and `parent_thread_id`
  set; its first input (an `agent.thread_message_received` keyed `tmsg:<tool_use_id>`); and
  `request` on the caller's thread when its `req:` key is not there yet. The id derives from
  the call that starts the child, so a call run again after a crash reaches the same thread
  and writes nothing. A native role sets only `agent_name` and inherits the session's
  agent and model selection. When set, `created.agent` is the snapshot the child runs. The runner
  resolves the child's model from it, and `runner.agents.getThreadAgent {ref}` gives it
  (any other thread gets the session's agent).
- **More input.** The parent posts another `agent.thread_message_received` onto the child
  with `runner.log.postEvent`, or a `user.interrupt` to stop its turn. A message that comes
  while the child's turn runs and is not taken runs the child again when the turn closes, as
  a user message does.
- **Ends.** A child's turn ends at a closing `session.status_idle` that is not
  `requires_action`, or when the child is archived while a turn is open (the archive closes
  it first). Nothing is written to the parent for it. While its parent has not recorded an
  end, the parent is claimable: the end wakes an idle or yielded parent, and a parent that
  closes or yields with one unrecorded stays woken, unless the store closed it
  (`retries_exhausted`, `budget_reached`); then only a later end wakes it. `runner.log.childCompletions` lists each
  end of the caller's children (`thread_id`, `event_id`, `stop_reason`, the turn's
  `task_id`, `ended_at`, `dedupe_key`, `recorded`); the parent's own run records one with an
  event keyed `dedupe_key` (`tdone:<thread_id>:<event_id>`).
- **Approvals.** On builds that ask, a child request appears on the session stream with its
  `session_thread_id`, and a `user.tool_confirmation` posted to the session answers it.

`GET /v1/sessions/{id}/threads` lists the children with their parent and agent.

### Binding

A session is bound to one build when it is created: its `id`, `version` and both digests
are stored with it, and `/v1` shows `harness: {"id", "version"}` on the session. Every
turn, sub-agent thread and sandbox of the session uses that build, whatever the default
becomes. When the build is gone or its digests differ, the turn stops with the reason and
runs nowhere else, and the dispatcher does not start a worker whose SHA-256 is not the
bound one. A turn whose build is no longer installed ends with a `session.error` of type
`harness_not_installed_error`: the session cannot go on, and a new one runs with what is
installed.

### Upgrades

With `-data-dir` (`OAC_DATA_DIR`), the server keeps a copy of each available build of the
manifest there, in `harnesses/<id>/<version>/<driver_digest>`. A copy of a build the
manifest no longer lists runs the sessions bound to it and nothing else: no agent or
default gets it. At start the server deletes such a copy when no session that is not
archived is bound to it, and the copies of a retired harness whatever is bound to them. So an
upgrade leaves every session running with its build, unless the release retires it. A
session from before bindings were stored, which ran what was installed at each turn, is
bound at its next turn to its `version` if that is installed, else to the default version
of its `id`, else, once the manifest no longer lists its `id`, to the highest version of it
that a copy holds. The one-click install keeps the copies in its `data` volume. A dispatcher
keeps none: on another host it cannot start the worker of a build that only a copy holds.
Without `-data-dir`, a build the manifest no longer lists is gone. `scripts/ci-check.sh`
fails when the files of a bundled harness differ from the latest release tag while its
`version` does not.

### Tokens

A driver reports each model request with a `span.model_request_end` event whose
`model_usage` holds the four counts of [usage](#usage) under those names. That event is
the only place the server reads tokens from. A driver that meters each physical attempt keys the
event `mr:<call_id>:<attempt>`, so a retried or re-run request counts once. The event names the
model that served the request twice: `model` is its upstream model, and `model_alias` the
`llm.model_alias` of the drive, which is the fallback model's on a drive that runs it.

A driver that knows when it sends a request writes a `span.model_request_start` then, with the
same `model_request_id`, `model` and `model_alias`, keyed `mrs:<call_id>:<attempt>`. The trace
draws a model request from the two, so the time between them is the time that request took,
without the tools that ran before or after it or a wait between two attempts. A start and an
end pair by `model_request_id` alone: an end without a start, such as a compaction request's,
draws nothing. A start whose end never comes (its driver died) is drawn as an aborted request
with no tokens, ending when its thread starts its next drive or request, or ends its turn.

When a thread switches models, the trace annotates its failed primary request
with an HTTP status or error category, the number of retries when known, and the
fallback alias. `switch_delay_ms` measures the time from the switch event to
the first fallback request. `fallback_result` follows that call through its
retries and stays `unknown` without a recorded outcome. The switch adds no
model request or tokens to the trace. The trace omits the provider's raw
error text and does not infer a duration from an unrelated request.

A driver reads two optional fields the server fills for it: a
model config's `input_modalities` (so it passes a user's image only to a model that lists `image`),
and a skill record's `mount_path` (where the dispatcher mounts that skill's files).

### Images

An image block of a `user.message` may name the file of the session that holds the same
bytes, as `mount_path` beside `source`, once the client has attached that file. A driver
that keeps a posted image as a file of the session keeps it at that path and attaches no
copy; the file already there is taken as it is. A driver may ignore the field.

## Sandbox providers

A provider implements `SandboxProvider` in `contracts.go`: create, exec, stop, remove,
remove volume, inspect.

- The dispatcher records a sandbox before it creates it: in the `sandboxes` table when it
  runs inside `oac-server`, in its state file otherwise. That record is how leftovers are
  found after a crash.
- On session delete, sandboxes are removed before the volume, and the delete is confirmed
  to the control plane last.
- One `Create` call is bounded by the sandbox-start timeout (`-sandbox-start-timeout`,
  `OAC_SANDBOX_START_TIMEOUT`, default 60s), apart from the queue's handoff wait. A cold
  start can run tens of seconds; the dispatcher keeps the work claim alive for the whole
  start so the queue does not reclaim it and start a second sandbox for the session.
- `Create` reports on `SandboxInstance.StartKind` whether it made a new sandbox
  (`SandboxStartNew`, the empty default) or reused a running or paused one
  (`SandboxStartResumedRunning`, `SandboxStartResumedPaused`). A provider that never
  reuses reports new. On a timeout during a provider's own create call, any sandbox the
  service still made is reused on the next `Create` for that volume or cleaned up, never
  leaked.

### Sandbox start timing

The dispatcher opens one `ma.sandbox.create` span per `Create` call, with these
attributes, so a turn's first start, reuse and start retries are told apart with their
durations:

| Attribute | Meaning |
|---|---|
| `ma.sandbox.kind` | `SandboxInstance.StartKind` of a start that succeeded: `new`, `resumed_running` or `resumed_paused` |
| `ma.sandbox.attempt` | how many create attempts of this start came before this one; `0` is the first try |
| `ma.sandbox.outcome` | `ok` or `error` |

A tool call runs in the session's sandbox when its `dispatch` names any `sandbox…` kind
(`sandbox` for a whole command, `sandbox_ops` for the fine-grained channel); readers of
the trace treat them alike. The span is in-memory, so after a restart, from a separate
dispatcher process, or once it ages out of the tracer's ring it is gone; the durable
`work.gen_<n>` lease rows still tell one generation from the next.
