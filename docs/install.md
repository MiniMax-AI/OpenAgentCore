# Install OpenAgentCore

The installer sets up the core only: one `oac-server` container (API, Console, runner) and
MySQL. Sandboxes, more runners, a load balancer and monitoring are yours to attach afterwards.

## Requirements

- Linux or macOS, amd64 or arm64.
- Docker with Compose v2, running, and usable by your account without `sudo`.
- One free port for the Console and API (8080 by default).

## Install

```bash
curl -fsSL https://github.com/MiniMax-AI/OpenAgentCore/releases/download/v0.1.0-beta.1/install.sh | bash
```

The script downloads the `oac` command for your machine, checks it against the release
checksum, and runs `oac install`. When it finishes it prints the Console address. Open it,
create an account, and add a model under **Model Configs**.

Flags go after `bash -s --`:

```bash
curl -fsSL https://github.com/MiniMax-AI/OpenAgentCore/releases/download/v0.1.0-beta.1/install.sh | bash -s -- --web-port 9000
```

| Flag | Default | Meaning |
|---|---|---|
| `--web-port` | `8080` | Host port of the Console and API |
| `--host` | `0.0.0.0` | Address they listen on; `127.0.0.1` keeps them local |
| `--mysql-dsn` | | Use your own MySQL 8.0 instead of the bundled container, e.g. `user:pass@tcp(db:3306)/oac` |
| `--install-dir` | `~/.oac/core` | Where settings and the `oac` command go |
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

Sandboxes are run by `oac-dispatcher`, a separate process that connects to the core:

1. In `.env`, uncomment `OAC_RPC_PORT` and `OAC_WORKER_PORT`, then run `oac apply`.
2. Start a dispatcher where the sandboxes should run, with `OAC_INTERNAL_RPC_KEY` from `.env`:

   ```bash
   oac-dispatcher -rpc-url=http://<core host>:8081 \
     -worker-public-url=http://<core host>:8082/rpc -worker-port=8082 \
     -sandbox-provider=microsandbox
   ```

The dispatcher finds waiting sessions on its own, including ones that started before it connected.

`microsandbox` is the provider available today. It needs a Linux amd64 host with `/dev/kvm` and a
dispatcher built with MicroSandbox support; see [`mode-a-install.md`](./mode-a-install.md). For a
dispatcher inside a private network that only makes outbound connections, see Mode D in
[`deployment-modes.md`](./deployment-modes.md).

## Install from source

```bash
docker build -t openagentcore:dev .
go run ./cmd/oac install --image openagentcore:dev
```
