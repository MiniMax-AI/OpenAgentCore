# minimax-code-cli

Zero-patch OAC harness adapter wrapping the public `@minimax-ai/code` CLI (`mcode`).

## How it works

1. Keeps `@minimax-ai/code` completely unmodified (no fork, no source patch). Install it globally or alongside your runtime (`npm i -g @minimax-ai/code` or point `OAC_MCODE_BIN` / `--mcode-bin` to the `mcode` binary).
2. `driver.mjs` speaks OAC's stdio JSON-RPC 2.0 Driver protocol (`ping`, `drive`, `cancel`, `ring`, `shutdown`) with the Go Runner.
3. For each turn (`drive`), it:
   - Reads unconsumed user inputs from OAC `EventLog` (`runner.log.unconsumedInputs`) and consumes them into context.
   - Reuses per-thread native CLI session IDs (`--session=<id>`) across turns when available.
   - Spawns `mcode exec --output-format=stream-json --input=- --input-format=json --cwd=<cwd>` (sending `{ "prompt": "..." }` on stdin) and formats `--model=<provider>/<model>`.
   - Parses `schemaVersion: 1` NDJSON frames (`exec.*`, `session.*`, `turn.*`, `item.*` for `reasoning` and `agent_message`) into OAC `PreviewChannel` deltas (`runner.previews.append`) and `EventLog` turn records (`span.model_request_*`, `agent.message`, `session.status_idle`).
   - Terminates the child `mcode` process on `cancel` and cleans up temporary system prompt files on exit.
