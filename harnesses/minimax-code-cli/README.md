# minimax-code-cli

Zero-patch OAC harness adapter wrapping the public `@minimax-ai/code` CLI (`mcode`).

## How it works

1. Keeps `@minimax-ai/code` completely unmodified (no fork, no source patch). Install it globally or alongside your runtime (`npm i -g @minimax-ai/code` or point `OAC_MCODE_BIN` / `--mcode-bin` to the `mcode` binary).
2. `driver.mjs` speaks OAC's stdio JSON-RPC 2.0 Driver protocol (`ping`, `drive`, `cancel`, `ring`, `shutdown`) with the Go Runner.
3. For each turn (`drive`), it:
   - Reads unconsumed user inputs from OAC `EventLog` (`runner.log.unconsumedInputs`) and consumes them into context.
   - Reuses per-thread native CLI session IDs (`--session=<id>`) across turns when available.
   - Writes a config file with one provider, `custom_provider:oac`, that carries the address, key and protocol of the session's model config, so the CLI calls the endpoint the administrator configured and not one from its own profile. The CLI reads this file in place of its profile's `config.yaml`. A turn that comes without an address or a model name is refused.
   - Spawns `mcode exec --output-format=stream-json --input=- --input-format=json --cwd=<cwd> --config=<file> --model=custom_provider:oac/<model>` (sending `{ "prompt": "..." }` on stdin).
   - Parses `schemaVersion: 1` NDJSON frames (`exec.*`, `session.*`, `turn.*`, `item.*` for `reasoning` and `agent_message`) into OAC `PreviewChannel` deltas (`runner.previews.append`) and `EventLog` turn records (`span.model_request_*`, `agent.message`, `session.status_idle`).
   - Terminates the child `mcode` process on `cancel` and removes the config and system prompt files when the turn ends.
