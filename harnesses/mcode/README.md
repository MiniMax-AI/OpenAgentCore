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
  core tools behind a per-call gate, compute over the channel, approvals and
  interrupt, usage spans). The core itself is never edited or re-hosted.
- `adapter/web-fetch.mjs` and `adapter/runtime/policy.mjs` are byte copies of the
  builtin fetcher, `adapter/runtime/mcp.mjs` of the builtin MCP client, and
  `adapter/runtime/custom_tools.mjs` and `errors.mjs` of the builtin custom tool
  answer (a test asserts equality), so `web_fetch` fetches, MCP servers are reached
  and a `user.custom_tool_result` is taken as builtin does.
- `worker.mjs` is the sandbox worker: it runs the channel's operations in the
  session's sandbox, journals each open non-idempotent call, and re-attaches a
  re-run so a command never runs twice.

## Capabilities

The engine declares `custom_tools.v1`, `submit_custom_tool_result.v1`, `mcp.v1` and
`skills.v1` besides `sandbox_ops.v1` and `resume_by_call_id.v1`, and `thinking: true`.
An agent on `mcode` gets what it had on `builtin`:

- The agent's skills, as an `<available_skills>` catalog in the system prompt and
  the core's `skill` tool, which names where the dispatcher mounts the files.
- `web_fetch` from the toolset, over OAC's own fetcher, honouring the networking,
  the toolset's `allowed_domains` and the ask policy.
- The tools of each MCP server an `mcp_toolset` names, less the ones it turns off,
  under its permission policy (a call asks when it states none). The driver calls
  the server with the headers OAC resolves from the session's vaults; the core's
  own MCP client is not used, and no credential reaches the sandbox or the model.
  An allowed call that a run sent before its driver died is sent again only when
  the tool's annotations say `readOnlyHint` or `idempotentHint`; otherwise its
  result says the outcome is unknown, so the model checks before calling again.
- Context compaction by the core, committed to OAC so a later drive in any process
  resumes from the events alone.
- One `span.model_request_end` per model request, compaction included, counted once.
- Thinking as the model config asks. A thinking level the core does not know is sent
  as `medium` carrying the configured word, so an OpenAI-protocol model gets that
  word and an Anthropic-protocol model gets the core's medium budget.
- Images in user messages: shown to models that list image input, and saved as files
  of the session under `/mnt/session/uploads/` for the agent's own tools.
- A user message that arrives while a turn runs joins that turn.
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
