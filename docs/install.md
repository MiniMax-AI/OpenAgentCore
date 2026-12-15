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

Sign-up closes once that first account exists, so do this right after installing. To let
more people register, set `OAC_ALLOW_SIGNUP=true` in `.env` and run `oac apply`; set it back
when they are in.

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
~/.oac/core/oac apply        # restart with the settings in .env
~/.oac/core/oac uninstall    # stop; add --purge to delete data and settings too
```

To upgrade, run the install command of the new release. Settings, secrets and data are kept.

Back up `.env` together with the database: `OAC_MASTER_KEY` decrypts the stored model keys.

## Attach a sandbox

A new install has no sandbox. Agents can talk and call MCP or custom tools; a session that
needs to run a command or edit a file waits until a sandbox is attached.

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
       -rpc-url=http://<core host>:8081 \
       -worker-public-url=http://<core host>:8082/rpc -worker-port=8082 \
       -sandbox-provider=docker -docker-image=<image> \
       -docker-scope=<a name for this dispatcher> -sandbox-idle=30m
   ```

The dispatcher finds waiting sessions on its own, including ones that started before it
connected, and Console > Cluster lists it. Run as many as you need; give each core its own
`-docker-scope` when two cores share a Docker host.

`-sandbox-provider=microsandbox` runs each sandbox as a microVM instead and enforces limited
networking; it needs a Linux amd64 host with `/dev/kvm` and a dispatcher built with
MicroSandbox support, see [`mode-a-install.md`](./mode-a-install.md). For a dispatcher inside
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
- Changing `OAC_SANDBOX` to another kind of sandbox is the same move: every session
  continues in the new kind with an empty `/workspace`. An install runs one kind at a time.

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
