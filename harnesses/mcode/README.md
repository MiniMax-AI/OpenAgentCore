# mcode engine

`mcode` runs the unmodified MiniMax Code engine core as a second OAC engine. Its
tools' file and process operations run in the session's sandbox over the generic
`sandbox_ops.v1` channel, and OAC's session events are the engine's only recovery
source. It is the default engine: an agent that names no harness runs on `mcode`.

## Layout

- `core.lock.json` pins the core: repo, tag, commit, and the sha256 of each built
  file.
- `build/build-core.mjs` builds the four core files from the locked tag with the
  checkout's own esbuild and verifies them against the lock. `core/` is the built
  output (gitignored; the Docker image builds it, and local tests load a copy).
- `driver.mjs` and `adapter/` are the host composition: the driver loads the core
  bundle and contributes OAC-backed ports (history over the event log, the six
  core tools behind a per-call gate, compute over the channel,
  interrupts, user questions, usage spans). The core itself is never edited or re-hosted.
- `adapter/web-fetch.mjs` and `adapter/runtime/policy.mjs` are OAC's fetcher and its
  domain policy, `adapter/runtime/mcp.mjs` its MCP client, and
  `adapter/runtime/custom_tools.mjs` and `errors.mjs` how it takes a
  `user.custom_tool_result`.
- `worker.mjs` is the sandbox worker: it runs the channel's operations in the
  session's sandbox, journals each open non-idempotent call, and re-attaches a
  re-run so a command never runs twice.

## Capabilities

Starting with `mcode@0.10.0`, the adapter advertises `bypass_permissions.v1`.
All enabled tools on the main thread and child threads run without approval, including
MCP calls and tools set to `always_ask`. Disable any tools that should not run
automatically before upgrading. The sandbox, network and credential boundaries still
apply. A question or an external tool can still wait for its answer or result.

The engine declares `custom_tools.v1`, `submit_custom_tool_result.v1`, `mcp.v1`,
`skills.v1` and `subagents.v1` besides `sandbox_ops.v1` and `resume_by_call_id.v1`, and
`thinking: true`. An agent on `mcode` gets:

- The agent's skills, as an `<available_skills>` catalog in the system prompt and
  the core's `skill` tool, which names where the dispatcher mounts the files.
- The main thread's `todowrite` tool for tracking multi-step work. Each call
  replaces the list. An empty list clears it. The core reads progress from
  session history across driver restarts. A configured tool of the same
  name keeps its existing route.
- `web_fetch` from the toolset, over OAC's own fetcher, subject to the environment's
  networking and the toolset's `allowed_domains`.
- Enabled tools from each MCP server an `mcp_toolset` names. The driver calls
  the server with the headers OAC resolves from the session's vaults; the core's
  own MCP client is not used, and no credential reaches the sandbox or the model.
  For large catalogs the core can offer `tool_search` and `mcp_invoke` in place of
  inline tool definitions. The same server, tool selection, arguments and replay rules
  apply to a resolved call. Search only reads the authorized catalog.
  If either gateway is disabled, authorized tools stay inline. For servers
  with plain tool names, search by keyword. Server-wide lookup requires the
  core's `mcp__server__tool` naming convention.
  An allowed call that a run sent before its driver died is sent again only when
  the tool's annotations say `readOnlyHint` or `idempotentHint`; otherwise its
  result says the outcome is unknown, so the model checks before calling again.
- Context compaction by the core, committed to OAC so a later drive in any process
  resumes from the events alone.
- One `span.model_request_end` per model request, compaction included, counted once, naming
  the model config that served it. A request of the agent's turn also gets a
  `span.model_request_start` when it is sent (the core's request lifecycle); the core gives a
  compaction request no such moment, so it has none.
- The agent's [fallback model](../../docs/contracts.md#fallback-model). A drive ends with
  `model_failed` when its last model request failed for a reason the core classifies as the
  model's: `server_error`, `overloaded`, `timeout`, `network`, `rate_limited`,
  `tpm_rate_limited`, `usage_limit`, `credits_exhausted`, `auth` or `not_found`. When the
  runner has a fallback to go on with, the core tries a request that may pass once more,
  within 20 seconds, instead of its usual ten times over five minutes. Without one, its
  retries are as before. The fallback model is a provider of its own to the core, so signed
  thinking goes back only to whichever of the two made it, and reaches the other, the same
  upstream model behind another endpoint included, as text.
- Thinking as the model config asks. A level the core knows, `xhigh` and `max`
  included, reaches the model as that level. Any other word reaches an OpenAI-protocol
  model as it is and an Anthropic-protocol model as `medium`.
- Images in user messages: shown to models that list image input, and saved as files
  of the session under `/mnt/session/uploads/` for the agent's own tools. An image that
  names its file of the session (`mount_path`, see [the contracts](../../docs/contracts.md#images))
  stays that one file.
- A user message that arrives while a turn runs joins that turn.
- Sub-agents, through the core's own `task`, `task_append`, `task_query`, `task_output`
  and `task_stop` (`adapter/subagents.mjs`). The standard toolset offers `explore`,
  `worker` and `verifier`. The build reads the role prompts and tool lists from the
  locked checkout. A role gets only built-in tools the parent also has. To delegate
  to an agent with custom or MCP tools, name that agent in `multiagent`. Explore has
  no shell because the shared sandbox cannot enforce read-only execution per call.
  To supply a different directory, list agents in `multiagent`. The target determines
  the model and effort. A task's child is a [child thread](../../docs/contracts.md#child-threads)
  of the session, `sthr_<task call id>`, running that agent's config. A background task
  answers with its task id at once, and its end reaches the parent as the core's
  `<background-task-finished>` delivery: it starts a turn on an idle parent and joins a
  running one, and the core's background reminder lists finished tasks not yet read. A
  foreground task waits for its child; past the hold the parent yields and the child's end
  wakes the call. A child gets none of the five tools, nor `todowrite` or `ask_user`. Each
  thread is a core session of its own (`<session>/<thread>` for a child), since the core keys
  its state by session.
- `ask_user` from the toolset: the core's own tool, schema, description and results, built
  by the core from the question port (`adapter/questions.mjs`). A question is an
  `agent.custom_tool_use` named `ask_user` whose input fills in any step or option id the
  model left out. A sync one idles the session `requires_action` listing it, and the
  `user.custom_tool_result` the caller posts is the answer, taken in the same turn. A user
  message sent instead closes the question unanswered and joins the turn. An async one returns
  at once, and its answer arrives later as a message.
- Its custom tools. A call is an `agent.custom_tool_use`, the session idles
  `requires_action` listing it, and the `user.custom_tool_result` the caller posts is
  the call's result. A newer user message supersedes the call; a result posted after
  that reaches the model as a message.

## Requirements

A custom `OAC_SANDBOX_IMAGE` for an `mcode` agent needs `bash` and `rg` (ripgrep)
on its `PATH`; the core's `grep` and `glob` run `rg` through the shell. The core
image has both.

## Credit

The engine core is MiniMax Code, MIT-licensed. Its license and third-party
notices are shipped in `core-notices/` (`LICENSE`, `NOTICE`,
`THIRD_PARTY_NOTICES.md`), copied verbatim from the locked tag. OAC is an
open-source implementation of Managed Agents.
