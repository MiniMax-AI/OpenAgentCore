# Build and run from source

[`install.md`](./install.md) is the usual way to run OpenAgentCore. Build from source to work
on the code, or to get MicroSandbox support, which the released image does not include.

`scripts/install-mode-a.sh` builds the Console, the worker bundle, `oac-server` and
`oac-dispatcher`, and puts them in one directory with a control script. The result is
Mode A of [`deployment-modes.md`](./deployment-modes.md): one process on this machine.

## Requirements

- Linux
- Go 1.25 or newer, Node.js 22 or newer, and `pnpm`
- MySQL 8.0

If you have no MySQL, this starts one on port 33306:

```bash
docker compose -f deploy/mode-a/docker-compose.mysql.yml up -d
```

It listens on all interfaces with the root password `oac_dev_password`. Set
`OAC_MYSQL_ROOT_PASSWORD` first on a machine others can reach.

## Build

```bash
OAC_SANDBOX_PROVIDER=docker bash scripts/install-mode-a.sh
```

| Variable | Default | Meaning |
|---|---|---|
| `OAC_SANDBOX_PROVIDER` | `microsandbox` | `docker`, `microsandbox`, `fake` or `none` |
| `OAC_INSTALL_DIR` | `dist/mode-a` in the repository | Where the build goes |
| `OAC_MYSQL_DSN` | `root:oac_dev_password@tcp(127.0.0.1:33306)/oac` | Matches the Compose file above |
| `OAC_ADDR` | `127.0.0.1:8080` | Address of the Console and API |

- `docker` runs each session's commands in a container. Your account must be able to use
  the Docker socket. The limits are listed in
  [`install.md`](./install.md#docker-on-the-same-machine).
- `microsandbox` needs extra files; see [MicroSandbox](#microsandbox) below.
- `fake` runs commands as plain processes on this machine with no isolation. Use it only
  for development.
- `none` builds a server without sandboxes.

The installation directory holds:

| Path | Content |
|---|---|
| `bin/` | `oac-server`, `oac-dispatcher` and the control script `oac-ctl` |
| `console/`, `harnesses/` | The Console and the `minimax-code` harness |
| `config.env` | Settings, read by `oac-ctl` |
| `data/` | `secrets.json`, uploaded files, the log and the PID file |

`config.env` is written once. Running the script again rebuilds everything else and keeps
your settings; edit the file and restart to change them.

On first start the server creates the database tables and writes its keys to
`data/secrets.json`. Back that file up with the database: it decrypts the stored model keys.

## Run

```bash
./dist/mode-a/bin/oac-ctl start      # returns once the server answers /healthz
./dist/mode-a/bin/oac-ctl status
./dist/mode-a/bin/oac-ctl health
./dist/mode-a/bin/oac-ctl logs 100   # last 100 log lines
./dist/mode-a/bin/oac-ctl restart
./dist/mode-a/bin/oac-ctl stop
```

Open `http://127.0.0.1:8080/ma/` and create an account. The Console then takes you through
connecting a model, creating an agent and sending the first message.

Sign-up closes once that first account exists. To let more people register, add
`OAC_ALLOW_SIGNUP=true` to `config.env` and restart.

## Use the API

Create an API key under **Account & Keys** in the Console. The `/cma/v1` API works with the
Anthropic SDK:

```ts
import Anthropic from '@anthropic-ai/sdk';

const client = new Anthropic({
  apiKey: process.env.OAC_API_KEY!,
  baseURL: 'http://127.0.0.1:8080/cma',
});
```

## MicroSandbox

MicroSandbox runs each sandbox as a microVM. It needs Linux on amd64 with `/dev/kvm`, a C
compiler, and two files from the `oac-v0.7.11-2` release of the SDK fork that `go.mod` pins:

```bash
mkdir -p ~/.oac/cache && cd ~/.oac/cache
base=https://github.com/SaladDay/microsandbox/releases/download/oac-v0.7.11-2
curl -fLO "$base/libmicrosandbox_go_ffi-linux-amd64.so"
curl -fLO "$base/microsandbox-linux-x86_64.tar.gz"
```

Then, in the repository:

```bash
OAC_SANDBOX_PROVIDER=microsandbox \
OAC_FFI_CACHE=~/.oac/cache/libmicrosandbox_go_ffi-linux-amd64.so \
OAC_MSB_ARCHIVE=~/.oac/cache/microsandbox-linux-x86_64.tar.gz \
bash scripts/install-mode-a.sh
```

The script checks the library's SHA-256, builds both binaries with the `microsandbox` tag,
and unpacks the runtime into `msb-home/` in the installation directory. During the build it
creates a `vendor/` directory and removes it again.

If `MSB_OCI_IMAGE_DIR` names a directory with an OCI image layout, the script loads it into
the runtime as the sandbox image, `node:22-bookworm-slim` unless `OAC_MSB_IMAGE` says
otherwise.

### A separate dispatcher

The build also produces `bin/oac-dispatcher` with MicroSandbox support, for the setup in
[`install.md`](./install.md#somewhere-else). Start it with `-sandbox-provider=microsandbox`
and `-msb-home=<installation directory>/msb-home`, and with `LD_LIBRARY_PATH` set to
`msb-home/lib`, as `oac-ctl` does for the server.

The microVM firewall lets a sandbox reach the dispatcher's own host on `-worker-port` and
refuses other private addresses (`buildNetworkConfig` in `internal/sandbox/microsandbox.go`).
Check that sandboxes can reach the address you pass as `-worker-public-url`.
