# mcode engine

`mcode` runs the unmodified MiniMax Code engine core as a second OAC engine. Its
tools' file and process operations run in the session's sandbox over the generic
`sandbox_ops.v1` channel, and OAC's session events are the engine's only recovery
source. The engine is not the default; `builtin` stays the default, and an agent
selects `mcode` with `{"harness": {"id": "mcode"}}`.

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
- `worker.mjs` is the sandbox worker: it runs the channel's operations in the
  session's sandbox, journals each open non-idempotent call, and re-attaches a
  re-run so a command never runs twice.

## Requirements

A custom `OAC_SANDBOX_IMAGE` for an `mcode` agent needs `bash` and `rg` (ripgrep)
on its `PATH`; the core's `grep` and `glob` run `rg` through the shell. The core
image has both.

## Credit

The engine core is MiniMax Code, MIT-licensed. Its license and third-party
notices are shipped in `core-notices/` (`LICENSE`, `NOTICE`,
`THIRD_PARTY_NOTICES.md`), copied verbatim from the locked tag. OAC is an
open-source implementation of Managed Agents.
