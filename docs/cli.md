# The `oac` client commands

Besides installing a server, `oac` uses one: every operation of the API is a command, and
`oac sessions run` starts a session and prints the turn as it happens. The server can be on
this machine or another.

## Get it

On the machine the server was installed on, `oac` is `~/.oac/core/oac`. Anywhere else, on
Linux or macOS:

```bash
curl -fsSL https://openagentcore.dev/cli.sh | bash
```

It downloads the one file for this machine, checks it, and puts it in `/usr/local/bin`, or in
`~/.local/bin` when that is not writable. `OAC_BIN_DIR` names another directory, and
`bash -s -- --version v0.7.1` another release. Run it again to upgrade.

The examples below assume it is on your `PATH`.

## Sign in

```bash
oac login --api-url http://localhost:8080 --with-api-key            # a space's API key: asked for, or read from stdin
oac login --api-url http://localhost:8080 --email you@example.com   # an account: asks for the password
```

A key is what a user has; an account is what an administrator has. An account's sign-in
lasts seven days and ends when the account signs out anywhere. `--password-stdin` reads the
password from stdin. `oac logout` forgets the credential, and signs an account out on the
server, the Console included.

The credential goes to a profile in `~/.config/oac/config.json` (or under
`$XDG_CONFIG_HOME`, or in `$OAC_CONFIG_DIR`), a file only you can read. A profile is one
server and one credential, and its credential is sent to that server only.

```bash
oac login --api-url https://oac.example.com --with-api-key --profile work
oac profile list          # the profiles; * marks the current one
oac profile use work
oac profile delete work
```

Every command takes these flags, each with an environment variable. A flag wins over the
variable, which wins over the profile; with `OAC_API_URL` and `OAC_API_KEY` set, no login
is needed.

| Flag | Variable | |
|---|---|---|
| `--profile <name>` | `OAC_PROFILE` | Profile to use (default: the current one) |
| `--api-url <url>` | `OAC_API_URL` | Server address |
| `--api-key <key>` | `OAC_API_KEY` | API key of a space |
| `--group-id <id>` | `OAC_GROUP_ID` | Space to act in, for an account |

### Spaces

An API key belongs to one space. An account acts in the spaces it is a member of, and an
administrator's account in every space:

```bash
oac space                 # the server, who is signed in, and the current space
oac space list
oac space use 'Data team' # by name or id; kept in the profile
```

## Run a session

```bash
oac sessions run 'Write a haiku to /workspace/haiku.txt, then read it back.' --agent agent_7c1f04be92aa --environment env_52d1c0a9e3b7
oac sessions run 'Now translate it to French.' --session sess_6625f6cacf12
git diff | oac sessions run --session sess_6625f6cacf12
oac sessions run --agent agent_7c1f04be92aa --environment env_52d1c0a9e3b7   # in a terminal: a chat
```

A new session needs `--agent` and `--environment`, ids both (`oac agents list`,
`oac environments list`); `--session` continues one. The message is the argument, or stdin
when there is none. In a terminal without a message, `oac` keeps asking for the next one
until Ctrl-D or `/exit`.

The agent's messages go to stdout. The session id and one line per tool call
(`  [tool] bash`) go to stderr.

| Flag | |
|---|---|
| `--agent-version <n>` | A version of the agent (default: the latest) |
| `--title <text>` | Title of the new session |
| `--vault <id>` | Vault the new session may use. Repeatable. |
| `--file <path\|file_id>[:<mount>]` | Mount a file, uploading a local one first. Repeatable. |
| `--memory-store <id>[:<access>]` | Mount a memory store, `read_write` or `read_only`. Repeatable. |
| `--verbose` | Also print thinking, tool arguments and results, and sub-agents |
| `--json` | Print every event as one line of JSON |

When a tool call waits for permission, or a custom tool for its result, `oac` asks in the
terminal:

```text
  [confirm] bash (toolu_01)
    $ rm -rf build
Allow this tool call? [y/N]: n not on this branch
```

`y` allows; `n`, or nothing, denies, and what follows `n` is given to the agent as the
reason. Where there is no terminal, and with `--json`, the command exits 1 and prints the
`oac sessions events send` command that answers.

Ctrl-C interrupts the turn and the command exits 130; in a chat it returns to the prompt. A
second Ctrl-C leaves without waiting for the session to stop.

The exit status is 0 when the turn ended normally. It is 1, with the reason and the next
step in one line on stderr, when the session stopped on an error, was archived or deleted,
or waits for an answer nobody is there to give.

## One command per operation

```bash
oac <resource> <command> [arguments] [flags]
```

The resources are `agents`, `environments`, `sessions`, `skills`, `files`, `vaults`,
`memory-stores`, `models`, `model-configs`, `model-catalog`, `usage`, `webhook-endpoints`,
`automations` and `console`.
`oac <resource> --help` lists a resource's commands, and `oac <resource> <command> --help`
shows the arguments, the flags, the request it makes and an example. Ids in the path are
arguments, in order; query parameters are flags.

```bash
oac models list
oac agents create -f name=helper -f model=fast -f system='You are terse.'
oac environments create -f name=python -f config:='{"type":"cloud"}'
oac agents update agent_7c1f04be92aa -d @agent.json
oac sessions events list sess_6625f6cacf12 --types agent.message --all
oac sessions events stream sess_6625f6cacf12         # follows; one JSON event per line
oac files upload report.pdf
oac files download file_c2b7e9140a6f -o report.pdf
oac skills create ./deploy-check                     # a directory with SKILL.md at its top
oac automations pause auto_6d8f0a2c4e1b
```

An administrator connects models with `model-configs`, and completes what is known of one:

```bash
oac model-configs discover -f provider_type=openai-completions -f base_url=http://10.0.0.5:8000/v1
oac model-configs create -f model_alias=fast -f provider_type=openai-completions \
  -f base_url=http://10.0.0.5:8000/v1 -f upstream_model=Qwen/Qwen4-35B-A3B
oac model-catalog search --q 'qwen4 35b'
oac model-configs update fast -f catalog_model=alibaba/qwen4-35b-a3b
oac model-configs update fast -f info.limit.context:=262144 -f info.limit.output:=32768 \
  -f info.tool_call:=true -f info.reasoning:=true -f info.modalities.input:='["text","image"]'
oac model-configs update fast -f info.cost:='{"input":0.06,"output":0.36}'
oac model-configs update fast -f info.cost:=null     # no price again
oac model-configs refresh fast                       # ask the endpoint and the catalog again
```

A build of an environment's software can be followed to its end:

```bash
oac environments builds create env_52d1c0a9e3b7 --follow    # the log as it grows; exit status 1 if the build failed
oac environments builds logs env_52d1c0a9e3b7 envb_0b9e6a41d2f3 --follow
oac environments builds activate env_52d1c0a9e3b7 envb_0b9e6a41d2f3   # new sessions start from this earlier build
```

`builds create --force` builds everything again, reusing nothing of earlier builds.

### The body of a write

| Flag | |
|---|---|
| `-d, --data <json>` | The body as JSON; `@file` reads a file, `@-` stdin |
| `-f, --field key=value` | Set one field to a text. Repeatable. |
| `-f, --field key:=json` | Set one field to any JSON value: a number, `true`, a list, an object |
| `-f a.b=value` | Set a field of a nested object |
| `--idempotency-key <value>` | Sent again with the same key, the request is not done twice |

Fields are applied on top of `--data`. `files upload`, `skills create` and
`skills versions create` take paths in place of a body, and `--form name=value` for other
form fields.

### What is printed

A list prints as a table: the id, a name, a status, a version and the times, as far as the
items have them. Anything else prints as JSON. `--json` prints JSON always, as the server
gave it. An empty list prints `No results.` on stderr.

Lists of skills, files, vaults, credentials, memory stores, memories, events, usage,
webhook endpoints and models come in pages: `--limit` sets the size, and `--all` reads every
page. Lists of agents, environments, sessions, automations, runs and builds are one page:
`--limit` goes up to 100, and the server gives no cursor for more.

An API key or a session token in use is never printed: it shows as `[REDACTED]`. A secret
the server gives out once, such as a new API key or a webhook's signing secret, is printed
as it comes.

Commands under `console groups` and `console api-keys` need an account, not an API key, and
`console groups list` an administrator's.

## Any request

```bash
oac api agents                                  # GET /v1/agents
oac api POST model_configs -d @model.json       # the same as oac model-configs create
oac api sessions -q limit=5 -H 'X-Trace: on'
oac api GET /healthz --no-auth
oac api GET sessions/sess_6625f6cacf12/events -o events.json
```

The method defaults to `GET`, and a path without a leading slash is under `/v1`. `-q` adds
a query parameter, `-H` a header, `-d` and `-f` build the body as above, and `-o` saves the
answer to a file. The routes without a command of their own are reached this way: the
cluster, edge dispatchers, channels and plugins.

## Open the Console

```bash
oac open                              # the Console
oac open agents                       # also sessions, environments, skills, files, vaults,
                                      # memory-stores, webhooks, automations, models, usage
oac open sessions sess_6625f6cacf12   # one session
```

`--print` prints the address and opens nothing. `--console-url` or `OAC_CONSOLE_URL` names
the Console when it is not at the server's `/ma`.

## Shell completion

```bash
eval "$(oac completion bash)"   # in ~/.bashrc
eval "$(oac completion zsh)"    # in ~/.zshrc
```

## Exit status

0 on success. 1 on any error, with the reason and the next step on stderr; an error from
the server reads `<message> (HTTP <status> <type> on <METHOD> <path>)`. 130 when
`sessions run` was interrupted with Ctrl-C.
