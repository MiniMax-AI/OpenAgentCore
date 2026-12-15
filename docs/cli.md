# The `oac` client commands

Besides installing a server, `oac` can use one: start a session, wait for the agent and
print its reply. This is for scripts and for other agents that have a shell, in place of
`curl`, `jq` and a polling loop. The server can be on this machine or another.

## Get it

On the machine the server was installed on, `oac` is `~/.oac/core/oac`. Anywhere else,
download it from the release; it is one file:

```bash
curl -fsSL -o oac https://github.com/MiniMax-AI/OpenAgentCore/releases/latest/download/oac-$(uname -s | tr A-Z a-z)-$(uname -m | sed 's/x86_64/amd64/; s/aarch64/arm64/')
chmod +x oac
```

The examples below assume it is on your `PATH`.

## Login

```bash
oac login http://localhost:8080                             # asks for email and password, creates an API key
echo "$KEY" | oac login --key-stdin http://localhost:8080   # stores a key you already have
```

The address and the key go to `~/.config/oac/config.json` (or under `$XDG_CONFIG_HOME`),
readable by you only. `OAC_URL` and `OAC_API_KEY` override the file; with both set, no login
is needed.

## Commands

```bash
oac run 'Write a haiku to /workspace/haiku.txt, then read it back.'
oac send sess_6625f6cacf12f246545d 'Now translate it to French.'
git diff | oac send sess_6625f6cacf12f246545d -
```

`run` starts a session with the task and `send` adds a message to an existing one; `-` reads
the text from stdin. Both wait for the agent to finish. `run` takes `--agent` and `--env`, a
name or an id each, needed only when the workspace has more than one, and `--title`.

stdout carries only the agent's messages of this turn. The session id (`session sess_...`)
and one line per tool call (`bash: cat /workspace/haiku.txt`) go to stderr.

- `--json` prints one object instead:
  `{"session_id":"sess_...","status":"idle","stop_reason":"end_turn","reply":"..."}`, with
  an `error` field when the turn did not end normally.
- `--no-wait` returns once the message is sent; `run --no-wait` prints the session id.
- `--timeout 10m` sets how long to wait (default 30m, `0` for no limit). The session goes on
  after a timeout.

```bash
oac events sess_6625f6cacf12f246545d             # time, type and a short text, one event per line
oac events -f --json sess_6625f6cacf12f246545d   # keep following; each event in full as JSON
oac ls                                           # the 20 newest sessions: id, title, status, updated
oac ls agents                                    # also environments, models; --json gives the API's list
oac api GET /v1/sessions/sess_6625f6cacf12f246545d   # any endpoint, with the stored address and key
oac api POST /v1/agents -d @agent.json           # -d takes JSON, @file, or @- for stdin
```

## Exit status

`run` and `send` exit 0 when the turn ended normally. They exit 1, with the reason and the
next step in one line on stderr, when the session stopped on an error, was archived or
deleted, did not finish within `--timeout`, was interrupted, or waits for something:
permission for a tool call, or the result of a custom tool. In that last case the line
contains the `oac api` command that answers it.

`oac api` exits 1 when the HTTP status is 400 or more, after printing the body. Every
command exits 1 when it cannot reach the server or the key is rejected.
