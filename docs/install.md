# Install OpenAgentCore

The installer sets up the core only: one `oac-server` container (API, Console, runner) and
MySQL. Sandboxes, more runners, a load balancer and monitoring are yours to attach afterwards.

## Requirements

- Linux, amd64 or arm64. The `oac` command is also built for macOS, where it has not been
  tested yet.
- Docker with Compose v2, running, and usable by your account without `sudo`.
- One free port for the Console and API (8080 by default).

A Docker host holds one core. The installer refuses a second one and tells you where the
first is installed.

## Install

```bash
curl -fsSL https://github.com/MiniMax-AI/OpenAgentCore/releases/latest/download/install.sh | bash
```

The script downloads the `oac` command for your machine, checks it against the release
checksum, and runs `oac install`. When it finishes it prints the Console address. Open it
and create an account; the Console then takes you through connecting a model, creating an
agent and sending the first message.

Sign-up closes once that first account exists, so do this right after installing. That
account is the administrator. Everyone else needs no account: the administrator creates a
space for them and sends its API key, which signs them in to the Console, the CLI and
the API. See [Who can do what](access.md).

Flags go after `bash -s --`:

```bash
curl -fsSL https://github.com/MiniMax-AI/OpenAgentCore/releases/latest/download/install.sh | bash -s -- --web-port 9000
```

| Flag | Default | Meaning |
|---|---|---|
| `--web-port` | `8080` | Host port of the Console and API |
| `--host` | `0.0.0.0` | IPv4 address they listen on; `127.0.0.1` keeps them local |
| `--mysql-dsn` | | Use your own MySQL 8.0 instead of the bundled container, e.g. `user:pass@tcp(db:3306)/oac` |
| `--install-dir` | `~/.oac/core` | Where settings and the `oac` command go; a new or empty directory |
| `--sandbox` | none | `docker` also sets up Docker sandboxes on this machine; see [Attach a sandbox](#attach-a-sandbox) |
| `--version` | the release the script came from | Release tag to install |
| `--image` | | Run this core image instead of the released one |

## Manage

Everything lives in the installation directory: `.env` (settings and secrets), `compose.yaml`
(written from `.env`) and the `oac` command.

```bash
~/.oac/core/oac status       # containers and the Console address
~/.oac/core/oac logs         # follow the logs
~/.oac/core/oac prune        # delete the workspaces of a sandbox kind no longer in use
~/.oac/core/oac apply        # restart with the settings in .env
~/.oac/core/oac uninstall    # stop; add --purge to delete data and settings too
```

To upgrade, run the install command of the new release. Settings, secrets and data are kept.

Back up `.env` together with the database: `OAC_MASTER_KEY` decrypts the stored model keys.

For a connected model, the server reads what the model's endpoint does not state, such as
its context window and prices, from the public catalog at `https://models.dev/api.json`. It
downloads the file whole and sends it no model name. To turn this off, uncomment
`OAC_MODEL_CATALOG_URL=` in `.env` and run `oac apply`; the administrator then sets those
values under **Model Configs**.

## Attach a sandbox

A new install has no sandbox. Agents can talk and call MCP or custom tools; a session that
needs to run a command or edit a file waits until a sandbox is attached.

An install runs one kind of sandbox, set by `OAC_SANDBOX` in `.env` or `--sandbox` at
install time:

| | `docker` | `microsandbox` | `e2b` |
|---|---|---|---|
| A session runs in | a container on this host | a microVM on this host, with its own kernel | a sandbox in your [E2B](https://e2b.dev) account |
| Needs | any Linux with Docker | Linux on amd64 with `/dev/kvm` | an E2B API key |
| Limited networking (`allowed_hosts`) | no | yes | yes |
| When idle | stopped; files kept | stopped; files kept | paused; files and processes kept |

### Docker on the same machine

Set `OAC_SANDBOX=docker` in `.env` and run `oac apply`, or install with `--sandbox docker`.
Each session then runs its commands in a container of its own, started from the core image:
Debian with Python 3, Node.js and npm, git and curl. The agent is root inside it and can
install more. To start from another image, set `OAC_SANDBOX_IMAGE`; it must contain Node.js 22.

- `/workspace` is a volume that lasts as long as the session. Everything else in the
  container is reset when the sandbox is replaced, which happens after 30 minutes without
  a command; the agent is told when it happens.
- The server is given the Docker socket, which is full control of Docker on this host.
- Sandboxes share the host kernel and have open outbound networking. They sit on their own
  Docker network, where they reach the server but not the database.
- Docker cannot restrict a sandbox's network access or keep a vault secret out of the
  sandbox. The Console says so where those are configured, and a session that needs either
  gets an error on its first command. Use an environment with unrestricted networking.

### MicroSandbox on the same machine

Set `OAC_SANDBOX=microsandbox` in `.env` and run `oac apply`, or install with
`--sandbox microsandbox`. Each session then runs in a microVM started from the core image,
or from `OAC_SANDBOX_IMAGE`. The runtime pulls that image from its registry, so the first
session waits for the download.

- `/workspace` is kept as with Docker, in a volume the installer creates for the microVMs.
- The server container is given `/dev/kvm` and runs without Docker's default seccomp and
  AppArmor confinement, which it needs to boot a microVM. It is not given the Docker socket.
- An environment with limited networking reaches the hosts in `allowed_hosts` on ports 80
  and 443 and nothing else. A host is matched by the address its name resolved to and by
  the server name in the TLS handshake; the connection is not decrypted.
- arm64 hosts cannot run it: the runtime exists for amd64 only.

### E2B

Set `OAC_SANDBOX=e2b` and `E2B_API_KEY=<your key>` in `.env` and run `oac apply`, or install
with the key in the environment:

```bash
curl -fsSL https://github.com/MiniMax-AI/OpenAgentCore/releases/latest/download/install.sh | E2B_API_KEY=<your key> bash -s -- --sandbox e2b
```

Each session then runs in a sandbox in your E2B account. Nothing else is needed: the
sandboxes do not connect to this server, so it can stay on a private network.

- Sandboxes start from E2B's `base` template. `OAC_SANDBOX_IMAGE` names another template
  of your account; it needs Node.js, `sh` and `tar`.
- A sandbox that has run nothing for 5 minutes is paused. The session's next command
  resumes it with its files, installed packages and running processes.
- Deleting a session deletes its sandbox. `oac uninstall --purge` deletes all of this
  install's sandboxes; other sandboxes in the account are never touched.
- An environment with limited networking reaches the hosts in `allowed_hosts` on ports 80
  and 443 and nothing else.
- E2B ends a sandbox that has run without a pause for longer than your plan allows.

### Somewhere else

Sandboxes can also be run by `oac-dispatcher`, a separate process that connects to the core.
It ships in the same image:

1. On the core, uncomment `OAC_RPC_PORT` and `OAC_WORKER_PORT` in `.env`, then run `oac apply`.
2. On the host that should run the sandboxes, with `OAC_INTERNAL_RPC_KEY` and `OAC_IMAGE`
   copied from the core's `.env`:

   ```bash
   docker run -d --name oac-dispatcher --restart unless-stopped \
     -e OAC_INTERNAL_RPC_KEY=<key> \
     -v /var/run/docker.sock:/var/run/docker.sock \
     --group-add "$(stat -c %g /var/run/docker.sock)" \
     <image> oac-dispatcher \
       -rpc-url=http://<core host>:<OAC_RPC_PORT> \
       -worker-public-url=http://<core host>:<OAC_WORKER_PORT>/rpc \
       -sandbox-provider=docker -docker-image=<image> \
       -docker-scope=<a name for this dispatcher> -sandbox-idle=30m
   ```

The dispatcher finds waiting sessions on its own, including ones that started before it
connected, and Console > Cluster lists it. Run as many as you need; give each core its own
`-docker-scope` when two cores share a Docker host.

`-sandbox-provider=microsandbox -msb-home=<a directory that persists>` runs each sandbox as
a microVM instead. The amd64 image contains the runtime; give the container `/dev/kvm` and
the security options the installer's Compose file uses. For a dispatcher inside
a private network that only makes outbound connections, see Mode D in
[`deployment-modes.md`](./deployment-modes.md).

### Where a session's files live

`/workspace` is kept by the sandbox host: with Docker, in a volume on the machine whose
dispatcher ran the session. It is not copied anywhere else.

- A session always goes back to the dispatcher that has its files, also after that
  dispatcher restarts or is upgraded.
- When that dispatcher has not been heard from for two minutes, another one continues the
  session. It starts with an empty `/workspace`, and the session shows a notice that says
  so. The conversation is in the database and is not affected.
- To retire a sandbox host, stop its dispatcher; its sessions move on as above.
- Changing `OAC_SANDBOX` to another kind of sandbox is the same move, without the wait:
  after `oac apply` every session continues in the new kind with an empty `/workspace`.
  The files of the old kind are kept, so switching back before a session has run again
  gives it its files back. `oac prune` deletes them.
- A session that moved and later returns to a host it once ran on starts empty there too:
  what it left behind is out of date and is removed.

### An environment's software

An environment can list packages (`apt`, `pip`, `npm`, `gem`, `cargo`, `go`), steps (`RUN`,
`ENV`, `WORKDIR`) and a base image (`from_image`) to use in place of the installation's.
Saving a change to any of them starts a build, and so does `oac environments builds create`.
A build installs the software and then checks that every listed package is there; its log
shows each step and the versions found.

| | `docker` | `microsandbox`, `e2b` |
|---|---|---|
| A build | makes an image on the sandbox host | installs in a sandbox of its own, which it then removes |
| A new sandbox | starts from that image | installs the software again before its first command |

- New sessions use the last build that succeeded, and a session keeps the build it started
  with. `oac environments builds activate` goes back to an earlier build.
- A session created while a build runs waits for it. If that build fails, the session's
  first command is answered with the reason.
- The base image needs Node.js 22 or later. `pip`, `gem`, `cargo` and `go` packages need
  their tool in the image; `apt` packages are installed first and can bring it.
- A Docker sandbox host that does not have the image builds it when a session needs it.
- An E2B sandbox starts from a template, so there a build with a base image fails.
- `oac uninstall --purge` deletes the images, and so does `oac prune` once the install no
  longer runs Docker sandboxes.

## Scale out

The core is one process that serves the API, runs agent turns and, with a sandbox, runs tool
calls. Each of those jobs can also run as its own process, in as many copies as you need:
control planes behind a load balancer, runners, and dispatchers. They share nothing but
MySQL, so install with `--mysql-dsn` pointing at a database the other hosts can reach, then
add processes as Mode C in [`deployment-modes.md`](./deployment-modes.md) describes. Console >
Cluster shows every process that has joined.

[`deploy/mode-c`](../deploy/mode-c/) is that layout as one Compose file, with two runners,
to try on a single host.

## Install from source

```bash
docker build -t openagentcore:dev .
go run ./cmd/oac install --image openagentcore:dev
```
