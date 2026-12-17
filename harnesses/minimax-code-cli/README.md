# minimax-code-cli

A harness that runs each turn through `mcode`, the command of `@minimax-ai/code`, without
changing it. Install it with `npm i -g @minimax-ai/code`, or name its binary with
`OAC_MCODE_BIN` or `--mcode-bin`.

The CLI runs on the server's host, not in the session's sandbox, so the harness is
installed only when the operator adds it to the [manifest](../../docs/contracts.md#manifest),
with this directory beside the manifest and the version in its `package.json`. It has no
sandbox worker:

```json
{"id": "minimax-code-cli", "version": "0.8.1", "dir": "minimax-code-cli",
 "driver": {"runtime": "node", "command": ["driver.mjs"]},
 "protocol": 1, "capabilities": [], "model_protocols": ["anthropic-messages", "openai-completions"], "thinking": true}
```

Then `oac-server -seal-harness-manifest` and a restart. Its driver says it is not available
when `mcode` cannot be found. An agent uses the harness with
`"harness": {"id": "minimax-code-cli"}` on `/v1`.

The CLI runs with its own tools; its mode without them drops the agent's instructions. So
the agent has to list `{"type": "agent_toolset_20260401"}` in its `tools`, and a turn of
one that does not is refused. Nothing else in `tools` or `mcp_servers` reaches the CLI.

`driver.mjs` speaks the [driver protocol](../../docs/contracts.md#harness). For each turn it:

1. Reads the unconsumed user inputs from the event log and consumes them.
2. Writes a config file with one provider, `custom_provider:oac`, that carries the address,
   key and protocol of the session's model config, so the CLI calls the endpoint the
   administrator configured and not one from its own profile. A turn that comes without an
   address or a model name is refused.
3. Starts `mcode exec --output-format=stream-json --input=- --input-format=json --cwd=<cwd> --config=<file> --model=custom_provider:oac/<model>`
   with the prompt on stdin, and with `--session=<id>` when the thread already has a CLI
   session.
4. Turns the CLI's `schemaVersion: 1` frames into preview deltas and the turn's events
   (`span.model_request_*`, `agent.message`, `session.status_idle`). The CLI reports the
   tokens of a turn as one total, however many model requests it made, so a turn is one
   `span.model_request_end` with that total as its [usage](../../docs/contracts.md#usage).
5. Stops the `mcode` process on `cancel`, and removes the config and system prompt files
   when the turn ends.
