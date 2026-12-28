# Install OpenAgentCore

The installer sets up the core: one `oac-server` container and MySQL.

## Requirements

- Linux, amd64 or arm64.
- Docker with Compose v2, running, and usable by your account without `sudo`.
- One free port for the Console and API (8080 by default).

A Docker host holds one core.

## Install

```bash
curl -fsSL https://github.com/MiniMax-AI/OpenAgentCore/releases/latest/download/install.sh | bash
```

The script downloads the `oac` command for your machine, checks it against the release
checksum, and runs `oac install`, which prints the Console address when it finishes. Create
[the first account](access.md#administrators) there right away. The Console is in English
and Chinese; it follows the browser's language, and the sidebar has a switch.

Flags go after `bash -s --`, as in `bash -s -- --web-port 9000`:

| Flag | Default | Meaning |
|---|---|---|
| `--web-port` | `8080` | Host port of the Console and API |
| `--host` | `0.0.0.0` | IPv4 address they listen on; `127.0.0.1` keeps them local |
| `--mysql-dsn` | | Use your own MySQL 8.0 instead of the bundled container, e.g. `user:pass@tcp(db:3306)/oac` |
| `--install-dir` | `~/.oac/core` | Where settings and the `oac` command go; a new or empty directory |
| `--sandbox` | none | The kind of sandbox to [attach](#attach-a-sandbox) |
| `--version` | the release the script came from | Release tag to install |
| `--image` | | Run this core image instead of the released one |

## First session

With the account created, the Console shows three steps: connect a model, create an agent,
send the first message.
A model is any endpoint that speaks Anthropic Messages or OpenAI Chat Completions,
including a local one such as Ollama. The same from a terminal is in
[the client commands](cli.md#from-nothing-to-a-reply).

## Manage

The installation directory holds `.env` (settings and the
[secrets](deployment-modes.md#secrets)), `compose.yaml` (written from `.env`) and the `oac`
command.

```bash
~/.oac/core/oac status       # containers and the Console address
~/.oac/core/oac logs         # follow the logs
~/.oac/core/oac apply        # restart with the settings in .env
~/.oac/core/oac uninstall    # stop; add --purge to delete data and settings too
```

To upgrade, run the install command again. Settings, secrets, data and the
[harness builds of sessions](contracts.md#upgrades) are kept.

The server downloads a public [model catalog](contracts.md#model-info). To stop that,
uncomment `OAC_MODEL_CATALOG_URL=` in `.env` and run `oac apply`.

## Attach a sandbox

Without a sandbox, agents can talk and call MCP or custom tools; a session that needs to
run a command or edit a file waits until a sandbox is attached.

An install runs one kind of sandbox. Set `OAC_SANDBOX` in `.env` and run `oac apply`, or
install with `--sandbox`:

| | `docker` | `microsandbox` | `e2b` |
|---|---|---|---|
| A session runs in | a container on this host | a microVM on this host, with its own kernel | a sandbox in your [E2B](https://e2b.dev) account |
| Needs | any Linux with Docker | Linux on amd64 with `/dev/kvm` | an E2B API key |
| Starts from | the core image: Debian with Python 3, Node.js and npm, git and curl | the core image, pulled from its registry: the first session waits for the download | the core image: the server makes a template of it in your account, which takes about a minute at the first start of each release |
| `OAC_SANDBOX_IMAGE` names | another image, with Node.js 22 | another image, with Node.js 22 | another template of your account, with Node.js, `sh` and `tar` |
| Limited networking (`allowed_hosts`) | no | yes | yes |
| [Vault secrets](credentials.md#what-reaches-the-sandbox), kept out of the sandbox | yes, for programs that use the proxy variables | yes | yes, with `OAC_EGRESS_PUBLIC_ADDR`, for programs that use the proxy variables |
| When idle | removed after 30 minutes; the next command starts a new one with the same `/workspace` and nothing else, and the agent is told | as with `docker` | paused after 5 minutes, then released after 48 hours with [a verified copy of `/workspace`](#e2b) |
| An environment's [`resources`](#an-environments-resources-and-variables) | the container's limits; without them 1 CPU and 1 GiB | the microVM's CPUs and memory; without them 1 CPU and 1 GiB | asked of E2B for a new sandbox, which gives them only if the template allows that size (a template of a fixed size takes only its own); without them the template's |

A custom `OAC_SANDBOX_IMAGE` for an agent on the `mcode` engine needs `bash` and `rg`
(ripgrep) on its `PATH`: the engine runs its `bash` tool through `bash` and its `grep` and
`glob` through `rg`. The core image has both. Without `rg`, those two tools return an error.
The same goes for an E2B template: E2B's own `base` has no `rg`, and its Node.js is too old to
[build an environment](#an-environments-software) on.

An environment with limited networking reaches the hosts in `allowed_hosts` on ports 80
and 443 and nothing else. Where the table says no, the Console says so where the setting
is made, and a session that needs it gets an error: for a vault secret when it is created,
for limited networking on its first command.

### Docker on the same machine

- The agent is root in its container and can install more.
- The server is given the Docker socket, which is full control of Docker on this host.
- Sandboxes share the host kernel. They sit on their own Docker network, where they reach
  the server but not the database.

### MicroSandbox on the same machine

- The server container is given `/dev/kvm` and runs with `seccomp=unconfined`,
  `apparmor=unconfined` and `systempaths=unconfined`, which it needs to boot a microVM. It
  is not given the Docker socket.
- A host in `allowed_hosts` is matched by the address its name resolved to and by the
  server name in the TLS handshake; the connection is not decrypted.

### E2B

The key goes in `.env` as `E2B_API_KEY`. To install with it, put `E2B_API_KEY=<your key>`
in front of `bash -s -- --sandbox e2b`. The other settings below can be put there too.

For another E2B-compatible service, `E2B_API_URL` is its API, `E2B_SANDBOX_URL` the address
of the daemons in its sandboxes when it routes to them by header, and `E2B_ACCESS_TOKEN` a
token it asks for beside the key. If it cannot make a template of a public image, set
`OAC_SANDBOX_IMAGE` to one of its own.

- The sandboxes do not connect to this server, so it can stay on a private network. The
  exception is [vault secrets](credentials.md#what-reaches-the-sandbox): a sandbox that has
  them sends its requests through this server's proxy. Set `OAC_EGRESS_PUBLIC_ADDR` to the
  `ip:port` at which the sandboxes reach this host; the proxy listens on that port, on
  `OAC_HOST`, and answers only a running sandbox, by a password of its own.
- After 5 idle minutes the sandbox pauses. The next command resumes it with its files
  and processes. After 48 hours paused, OAC briefly reconnects to copy `/workspace`
  (including `/root`, which points to `/workspace/.home`) to the server's data volume.
  It checks file contents, permissions and links before deleting the sandbox. If that
  fails the sandbox stays. The next command restores the files on a new sandbox from
  the environment template. Processes, memory and files outside `/workspace` are lost.
- The guest must let OAC check its dedicated cgroup v2 for other jobs. If any remain,
  or this check is unavailable, OAC pauses the instance again and keeps it.
- OAC counts from the first time it sees a sandbox paused, including ones already paused
  at upgrade. Using it again resets the clock. A change to the E2B lease end also
  resets it, except the one OAC's own pause makes. If the service omits the lease end,
  OAC keeps the sandbox. Access these instances through OAC. An independent client writing
  between OAC's own pause and E2B's unconditional delete could lose its changes.
  Set `OAC_E2B_ARCHIVE_AFTER` to another duration or `0` to keep paused sandboxes.
  Protect and back up the data volume and allow space for the compressed files.
- Deleting a session deletes its sandbox and any archive. `oac uninstall --purge` deletes
  this install's sandboxes and data.
- E2B ends a sandbox that has run without a pause for longer than your plan allows.

### Optional upstream proxy for Docker and E2B

If your network requires an HTTP proxy, set the following in the installation's
`.env` and run `oac apply`. For a new install with `--sandbox docker` or
`--sandbox e2b`, you can also set it in the installer's environment.

```dotenv
OAC_EGRESS_UPSTREAM_PROXY=http://proxy.example.com:3128
```

Destination names must resolve locally to public addresses. Use a trusted proxy
that **also blocks private and loopback destinations after its own DNS
resolution**. Read the [network requirements](deployment-modes.md#upstream-proxy)
before enabling it. E2B still needs `OAC_EGRESS_PUBLIC_ADDR`.

This routes only traffic already using OAC's sandbox proxy. It does not change
which sandboxes use the proxy, their direct connections or model API requests.
Clear the setting and run `oac apply` to restore the default direct dialing.

### Somewhere else

`oac-dispatcher`, in the same image, runs sandboxes on another host. This is
[Mode B](deployment-modes.md#mode-b-server-and-a-separate-dispatcher) with an installed
core:

1. On the core, uncomment `OAC_RPC_PORT` and `OAC_WORKER_PORT` in `.env`, then run `oac apply`.
2. On the other host, with `OAC_INTERNAL_RPC_KEY` and `OAC_IMAGE` copied from the core's
   `.env`:

   ```bash
   docker run -d --name oac-dispatcher --restart unless-stopped \
     -e OAC_INTERNAL_RPC_KEY=<key> \
     -v /var/run/docker.sock:/var/run/docker.sock \
     --group-add "$(stat -c %g /var/run/docker.sock)" \
     -v oac-dispatcher:/var/lib/oac-dispatcher \
     <image> oac-dispatcher \
       -rpc-url=http://<core host>:<OAC_RPC_PORT> \
       -worker-public-url=http://<core host>:<OAC_WORKER_PORT>/rpc \
       -state-file=/var/lib/oac-dispatcher/sandboxes.json \
       -sandbox-provider=docker -docker-image=<image> \
       -docker-scope=<a name no other deployment on that Docker host uses> -sandbox-idle=30m
   ```

The dispatcher finds waiting sessions on its own, including ones that started before it
connected, and Console > Cluster lists it.

`-sandbox-provider=microsandbox -msb-home=<a directory that persists>` runs each sandbox as
a microVM instead; give the container the
[device and security options](#microsandbox-on-the-same-machine) the server gets. For a
dispatcher inside a private network, see
[Mode D](deployment-modes.md#mode-d-a-dispatcher-inside-a-private-network).

### Where a session's files live

Docker keeps `/workspace` in a volume on the machine whose dispatcher ran the session.
[E2B](#e2b) keeps it in the sandbox until OAC archives the files in the server's data
volume. The archive stays there until the session resumes or is deleted.

- A session always goes back to the dispatcher that has its files, also after that
  dispatcher restarts or is upgraded.
- When that dispatcher has not been heard from for two minutes, another one continues the
  session. It starts with an empty `/workspace`, and the session shows a notice that says
  so. The conversation is in the database and is not affected.
- To retire a sandbox host, stop its dispatcher; its sessions move on as above.
- Changing `OAC_SANDBOX` to another kind continues every session in the new kind with an
  empty `/workspace`. The files of the old kind are kept, so switching back before a
  session has run again gives it its files back. `oac prune` removes old sandboxes and
  provider volumes. E2B archives in the server's data volume remain.
- A session that moved and later returns to a host it once ran on starts empty there too:
  what it left behind is out of date and is removed.

### An environment's software

An environment can list packages (`apt`, `pip`, `npm`, `gem`, `cargo`, `go`), steps (`RUN`,
`ENV`, `WORKDIR`) and a base image (`from_image`) to use in place of the installation's.
Saving a change to any of them starts a build, and so does `oac environments builds create`.
A build installs the software and then checks that every listed package is there; its log
shows each step and the versions found, and the build keeps those versions and the
operating system, which the environment's page shows for the build new sessions use.

| | `docker` | `microsandbox` | `e2b` |
|---|---|---|---|
| A build | makes an image on the sandbox host | installs in a sandbox of its own, which it then removes | makes a template of the environment's own in your E2B account |
| A new sandbox | starts from that image | installs the software again before its first command | starts from that template |

- New sessions use the last build that succeeded, and a session keeps the build it started
  with. `oac environments builds activate` goes back to an earlier build.
- A session created while a build runs waits for it. If that build fails, the session's
  first command is answered with the reason.
- The base image needs Node.js 22 or later. `pip`, `gem`, `cargo` and `go` packages need
  their tool in the image; `apt` packages are installed first and can bring it.
- Packages and steps are installed as root, whatever user the sandbox runs as. What a step
  writes under its home directory does not reach the sandbox.
- A Docker sandbox host that does not have the image builds it when a session needs it.
- An E2B sandbox starts from a template, so there a build with a base image fails. The E2B
  service runs the build, which fetches the packages over the service's network. An E2B
  sandbox that does not have the build's software, because it was made before the build or
  moved from a Docker install, installs it before its next command.
- A command's time limit runs from when its sandbox takes it: starting the sandbox, and
  installing the software there, does not count.
- `oac uninstall --purge` deletes the images, and so does `oac prune` once the install no
  longer runs Docker sandboxes. The same goes for the templates of an E2B install.

### An environment's setup script

`setup` in an environment's config is a shell script that every new sandbox runs once,
before the agent's first command and the way that command runs: as the same user, in
`/workspace`, with the same variables, the session's
[credentials](credentials.md#what-reaches-the-sandbox) among them. It signs a tool in:

```bash
oac environments create -f name=reports -f config.setup='printf %s "$REPORTS_TOKEN" |
  reports config init --app-id "$REPORTS_APP_ID" --token-stdin'
```

- A secret's variable holds its placeholder, so a config file the script writes holds the
  placeholder too.
- The script is no part of a build: a change applies to the next new sandbox. An E2B
  sandbox that is resumed runs the script only if it has changed.
- What the script prints is dropped. If it fails, or runs longer than 60 seconds, the
  sandbox does not start and the agent's command is answered with the exit status and the
  last lines printed.

### An environment's resources and variables

`resources` in an environment's config gives each of its sandboxes `cpus` whole CPUs and
`memory_mib` MiB of memory; [each kind](#attach-a-sandbox) applies them its own way. `env`
gives every command and the setup script variables:

```bash
oac environments create -f name=reports -f config.resources:='{"cpus": 1, "memory_mib": 512}' \
  -f config.env:='{"REPORTS_REGION": "cn-north"}'
oac environments update env_a24f8f6f41dbd100e7f2 -f config.env.REPORTS_MODE=weekly
```

- A value is shown as it is: a secret belongs in a [vault](credentials.md).
- A vault's variable of the same name wins over the environment's, and the environment's
  wins over an `ENV` step.
- A name the sandbox sets or depends on is refused: `PATH`, `HOME`, `WORKSPACE`, `TMPDIR`,
  `LD_PRELOAD`, `LD_LIBRARY_PATH`, `NODE_OPTIONS`, `MSB_HOME`, the
  [proxy and certificate variables](credentials.md#what-reaches-the-sandbox) and every name
  that starts with `OAC_`.
- Neither is part of a build: a change applies to the next sandbox that starts. A resumed
  E2B sandbox gets the new variables and keeps its size.
- An install gives a sandbox at most 1 CPU and 1024 MiB, what it has without `resources`,
  until `OAC_SANDBOX_MAX_CPUS` and `OAC_SANDBOX_MAX_MEMORY_MIB` in `.env` say more. An
  environment that asks for more is refused; one saved before they were lowered starts no
  sandbox, and its sessions are told why.

## Move to another install

`oac migrate` moves all of an install to another one: the database, the data directory, the
secrets and plugins in `.env`, and, from Docker to E2B, each session's `/workspace`, which
goes into the sandbox the session resumes.

1. Upgrade the source by running the install command on it again.
2. Install the target with the same release. For E2B, set `OAC_EGRESS_PUBLIC_ADDR` (see
   [E2B](#e2b)), or sessions with vault secrets cannot start.
3. Run on the target:

```bash
ssh <old host> '~/.oac/core/oac migrate export' | ~/.oac/core/oac migrate import
```

- The export stops the source's server, Feishu plugin and Docker sandboxes and leaves
  them stopped. The two installs share secrets and Feishu bots once the import is done, so
  only one of them runs: `oac uninstall` on one stops it and keeps its data, and `oac apply`
  starts the other.
- The import makes the target hold what was sent and nothing else. It prints the row count
  and checksum of each table, the sha256 of each file, and a last line
  `checked: ... N mismatches`. On a mismatch or an error it exits non-zero, `.env` stays as
  it was and the server stays stopped. Otherwise it writes the secrets into `.env` and
  starts the server.
- Running the command again is safe and copies only what changed.
- The import refuses, before it writes anything, a stream from another release, and a
  stream with the files of sessions when the target does not run E2B. An install with its
  own MySQL (`OAC_MYSQL_DSN`) is refused.
- A session whose files are not on the source is listed as `not copied`; it starts with an
  empty `/workspace` and a notice.

To go back, run the command the other way. It moves the database, the data directory and
the secrets; the files of sessions are not moved from E2B. A session that has not run on the
target finds its Docker files again; one that has starts with an empty `/workspace` and a
notice. Until the target has been used, `oac uninstall` on the target and `oac apply` on the
source are enough.

## Scale out

Control planes behind a load balancer, runners and dispatchers can each run as more
processes on other hosts. They share nothing but MySQL: install with `--mysql-dsn` pointing
at a database those hosts can reach, then add processes as in
[Mode C](deployment-modes.md#mode-c-control-plane-runners-and-dispatchers-apart).
