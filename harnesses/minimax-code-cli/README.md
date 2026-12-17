# minimax-code-cli

A harness that runs each turn through `mcode`, the command of `@minimax-ai/code`, without
changing it. Install it with `npm i -g @minimax-ai/code`, or name its binary with
`OAC_MCODE_BIN` or `--mcode-bin`.

The CLI runs on the server's host, not in the session's sandbox, so the server registers
the harness only when it is started with `OAC_ENABLE_MINIMAX_CODE_CLI=1`. It then needs
`mcode` and this directory (`OAC_MINIMAX_CODE_CLI_DIR`, or `harnesses/minimax-code-cli`
above where it runs), and does not start without them. An agent uses the harness with
`"harness": {"id": "minimax-code-cli"}` on `/v1`; it is never the harness of an agent that
names none.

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

A turn succeeds only after the CLI emits `exec.completed` with `result.status` set to
`succeeded` and exits successfully. Empty or incomplete output is reported as a session
error, even if the CLI exits with code zero; partial text is not committed as a completed
assistant message.
