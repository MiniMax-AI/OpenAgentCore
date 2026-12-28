# The `oac` client commands

`oac --help`, `oac <resource> --help` and `oac <resource> <command> --help` list every
command with its arguments, its flags, the request it makes and an example. This page
covers what they do not.

## Get it

On the machine the server was installed on, `oac` is in the
[installation directory](install.md#manage). Anywhere else, on Linux or macOS:

```bash
curl -fsSL https://openagentcore.dev/cli.sh | bash
```

It puts `oac` in `/usr/local/bin`, or in `~/.local/bin` when that is not writable.
`OAC_BIN_DIR` names another directory, and `bash -s -- --version <tag>` another release.
Run it again to upgrade. The macOS build has not been tested yet.

The examples below assume `oac` is on your `PATH`.

## Sign in

```bash
oac login --api-url http://localhost:8080 --with-api-key            # a space's API key: asked for, or read from stdin
oac login --api-url http://localhost:8080 --email you@example.com   # an account: asks for the password
```

An account's sign-in lasts seven days. `oac logout` forgets the credential and signs an
account out everywhere, the Console included.

The credential goes to a profile in `~/.config/oac/config.json` (or under
`$XDG_CONFIG_HOME`, or in `$OAC_CONFIG_DIR`), a file only you can read. A profile is one
server and one credential, and its credential is sent to that server only.

```bash
oac login --api-url https://oac.example.com --with-api-key --profile work
oac profile use work
```

A connection flag wins over its environment variable, which wins over the profile; with
`OAC_API_URL` and `OAC_API_KEY` set, no login is needed.

An API key acts in its one [space](access.md). An account chooses:

```bash
oac space list
oac space use 'Data team' # by name or id; kept in the profile
```

## From nothing to a reply

With a model connected, this creates an agent that may run commands and edit files, an
environment for its sandbox, and a first session:

```bash
oac models list
oac agents create -f name=helper -f model=<model> -f system='You are terse.' -f tools:='[{"type":"agent_toolset_20260401"}]'
oac environments create -f name=helper
oac sessions run 'Write a haiku to /workspace/haiku.txt, then read it back.' --agent helper --environment helper
```

## Run a session

```bash
oac sessions run 'Write a haiku to /workspace/haiku.txt, then read it back.' --agent helper --environment helper
oac sessions run 'Now translate it to French.' --session sess_6625f6cacf12
git diff | oac sessions run --session sess_6625f6cacf12
oac sessions run --agent helper --environment helper   # in a terminal: a chat
```

A new session needs `--agent` and `--environment`; they and `--vault` take a name or an id.
A name that several have is refused, with their ids. `--session` continues a session. The
message is the argument, or stdin when there is none. In a terminal without a message,
`oac` keeps asking for the next one until Ctrl-D or `/exit`.

The agent's messages go to stdout. The session id and one line per tool call
(`  [tool] bash`) go to stderr.

When a tool call waits for permission, or a custom tool for its result, `oac` asks in the
terminal:

```text
  [confirm] bash (toolu_01)
    $ rm -rf build
Allow this tool call? [y/N]: n not on this branch
```

`y` allows; `n`, or nothing, denies, and what follows `n` is given to the agent as the
reason. Where there is no terminal, and with `--json`, the command exits and prints the
`oac sessions events send` command that answers.

Ctrl-C interrupts the turn; in a chat it returns to the prompt. A second Ctrl-C leaves
without waiting for the session to stop.

## One command per operation

```bash
oac agents update agent_7c1f04be92aa -d @agent.json
oac sessions events list sess_6625f6cacf12 --types agent.message --all
oac files download file_c2b7e9140a6f -o report.pdf
oac skills create ./deploy-check                     # a directory with SKILL.md at its top
```

Ids in the path are arguments, in order; query parameters are flags.

### The body of a write

```bash
oac agents create -f name=helper -f model=fast -f system='You are terse.'
oac model-configs update fast -f info.limit.context:=262144 -f info.modalities.input:='["text","image"]'
oac model-configs update fast -f info.cost:=null
```

`-f key=value` sets a field to a text, `key:=json` to any JSON value, and `a.b` reaches
into a nested object. `-d` gives the whole body, and fields are applied on top of it.

An update of an agent or an environment replaces a nested object whole, so there `a.b`
is applied to the object as it is saved: `-f config.setup=…` on an environment keeps its
packages. An object given whole (`-f config:=…`, or in `-d`) is sent as given.

An administrator connects a model and sets [what is known of it](contracts.md#model-info)
the same way:

```bash
oac model-configs discover -f provider_type=openai-completions -f base_url=http://10.0.0.5:8000/v1
oac model-configs create -f model_alias=fast -f provider_type=openai-completions \
  -f base_url=http://10.0.0.5:8000/v1 -f upstream_model=Qwen/Qwen4-35B-A3B
oac model-catalog search --q 'qwen4 35b'
oac model-configs update fast -f catalog_model=alibaba/qwen4-35b-a3b
oac model-configs refresh fast                       # ask the endpoint and the catalog again
```

### Following a build

```bash
oac environments builds create env_52d1c0a9e3b7 --follow
oac environments builds logs env_52d1c0a9e3b7 envb_0b9e6a41d2f3 --follow
```

`--follow` prints the log of a [build](install.md#an-environments-software) as it grows and
ends when the build does, with exit status 1 if it failed. `builds create --force` reuses
nothing of earlier builds.

### What is printed

A list prints as a table: the id, a name, a status, a version and the times, as far as the
items have them. Anything else prints as JSON. `--json` prints JSON always, as the server
gave it. An empty list prints `No results.` on stderr.

Lists of skills, files, vaults, credentials, memory stores, memories, events, usage,
webhook endpoints, models and templates come in pages: `--limit` sets the size, and `--all` reads every
page. Lists of agents, environments, sessions, automations, runs and builds are one page:
`--limit` goes up to 100, and the server gives no cursor for more.

An API key or a session token in use is never printed: it shows as `[REDACTED]`. A secret
the server gives out once, such as a new API key or a webhook's signing secret, is printed
as it comes.

Commands under `console groups` and `console api-keys` need an account, not an API key.

## Any request

```bash
oac api POST model_configs -d @model.json       # the same as oac model-configs create
oac api GET sessions/sess_6625f6cacf12/events -o events.json
```

The routes without a command of their own are reached this way: the cluster, edge
dispatchers, channels and plugins.

## Exit status

0 on success. 1 on any error, with the reason and the next step in one line on stderr; an
error from the server reads `<message> (HTTP <status> <type> on <METHOD> <path>)`.

`sessions run` also exits 1 when the session stopped on an error, was archived or deleted,
or waits for an answer nobody is there to give, and 130 when it was interrupted with Ctrl-C.
