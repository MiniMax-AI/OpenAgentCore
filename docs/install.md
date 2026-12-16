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
the first account there right away: it is the [administrator](access.md#administrators).
The Console is in English and Chinese; it follows the browser's language, and the sidebar
has a switch.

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

## Manage

The installation directory holds `.env` (settings and secrets), `compose.yaml` (written
from `.env`) and the `oac` command.

```bash
~/.oac/core/oac status       # containers and the Console address
~/.oac/core/oac logs         # follow the logs
~/.oac/core/oac apply        # restart with the settings in .env
~/.oac/core/oac uninstall    # stop; add --purge to delete data and settings too
```

To upgrade, run the install command again. Settings, secrets and data are kept.

Back up `.env` together with the database: it holds the
[secrets](deployment-modes.md#secrets).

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
| Limited networking (`allowed_hosts`) | no | yes | yes |
| When idle | removed after 30 minutes; `/workspace` kept | removed after 30 minutes; `/workspace` kept | paused after 5 minutes; the next command resumes it with its files and processes |

An environment with limited networking reaches the hosts in `allowed_hosts` on ports 80
and 443 and nothing else.

### Docker on the same machine

A sandbox starts from the core image: Debian with Python 3, Node.js and npm, git and curl.
The agent is root inside it and can install more. `OAC_SANDBOX_IMAGE` names another image;
it must contain Node.js 22.

- Everything outside `/workspace` is reset when an idle sandbox is replaced; the agent is
  told when that happens.
- The server is given the Docker socket, which is full control of Docker on this host.
- Sandboxes share the host kernel. They sit on their own Docker network, where they reach
  the server but not the database.
- Docker cannot restrict a sandbox's network access or keep a vault secret out of the
  sandbox. The Console says so where those are configured, and a session that needs either
  gets an error on its first command.

### MicroSandbox on the same machine

A microVM starts from the core image, or from `OAC_SANDBOX_IMAGE`. The runtime pulls that
image from its registry, so the first session waits for the download.

- The server container is given `/dev/kvm` and runs with `seccomp=unconfined`,
  `apparmor=unconfined` and `systempaths=unconfined`, which it needs to boot a microVM. It
  is not given the Docker socket.
- A host in `allowed_hosts` is matched by the address its name resolved to and by the
  server name in the TLS handshake; the connection is not decrypted.

### E2B

The key goes in `.env` as `E2B_API_KEY`. To install with it, put `E2B_API_KEY=<your key>`
in front of `bash -s -- --sandbox e2b`.

The sandboxes do not connect to this server, so it can stay on a private network.

- Sandboxes start from E2B's `base` template. `OAC_SANDBOX_IMAGE` names another template
  of your account; it needs Node.js, `sh` and `tar`.
- Deleting a session deletes its sandbox. `oac uninstall --purge` deletes all of this
  install's sandboxes; other sandboxes in the account are never touched.
- E2B ends a sandbox that has run without a pause for longer than your plan allows.

### Somewhere else

`oac-dispatcher`, a separate process in the same image, runs sandboxes on another host:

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
connected, and Console > Cluster lists it. Run as many as you need.

`-sandbox-provider=microsandbox -msb-home=<a directory that persists>` runs each sandbox as
a microVM instead; give the container the
[device and security options](#microsandbox-on-the-same-machine) the server gets. For a dispatcher inside a private network that only makes outbound
connections, see [Mode D](deployment-modes.md#mode-d-a-dispatcher-inside-a-private-network).

### Where a session's files live

`/workspace` lasts as long as the session. The sandbox host keeps it: with Docker, in a
volume on the machine whose dispatcher ran the session. It is not copied anywhere else.

- A session always goes back to the dispatcher that has its files, also after that
  dispatcher restarts or is upgraded.
- When that dispatcher has not been heard from for two minutes, another one continues the
  session. It starts with an empty `/workspace`, and the session shows a notice that says
  so. The conversation is in the database and is not affected.
- To retire a sandbox host, stop its dispatcher; its sessions move on as above.
- Changing `OAC_SANDBOX` to another kind of sandbox is the same move, without the wait.
  The files of the old kind are kept, so switching back before a session has run again
  gives it its files back. `oac prune` deletes them.
- A session that moved and later returns to a host it once ran on starts empty there too:
  what it left behind is out of date and is removed.

## Scale out

Control planes behind a load balancer, runners and dispatchers can each run as more
processes on other hosts. They share nothing but MySQL: install with `--mysql-dsn` pointing
at a database those hosts can reach, then add processes as in
[Mode C](deployment-modes.md#mode-c-control-plane-runners-and-dispatchers-apart).
