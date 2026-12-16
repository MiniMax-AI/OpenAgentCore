# Build and run from source

`scripts/install-mode-a.sh` builds the Console, the worker bundle, `oac-server` and
`oac-dispatcher`, and puts them in one directory with a control script:
[Mode A](./deployment-modes.md#mode-a-one-process) on this machine.

## Requirements

- Linux
- Go 1.25 or newer, Node.js 22 or newer, and `pnpm`
- MySQL 8.0. The build uses the one [the tests start](../AGENTS.md#before-you-finish-a-change)
  unless `OAC_MYSQL_DSN` names another.

## Build

```bash
OAC_SANDBOX_PROVIDER=docker bash scripts/install-mode-a.sh
```

| Variable | Default | Meaning |
|---|---|---|
| `OAC_SANDBOX_PROVIDER` | `microsandbox` | `docker`, `microsandbox` (needs [extra files](#microsandbox)), `fake` or `none`; see [Sandbox providers](./deployment-modes.md#sandbox-providers) |
| `OAC_INSTALL_DIR` | `dist/mode-a` in the repository | Where the build goes |
| `OAC_MYSQL_DSN` | The tests' MySQL, with the password in `deploy/mode-a/.env` | Any other MySQL, as `user:password@tcp(host:port)/database` |
| `OAC_ADDR` | `127.0.0.1:8080` | Address of the Console and API |

The installation directory holds:

| Path | Content |
|---|---|
| `bin/` | `oac-server`, `oac-dispatcher` and the control script `oac-ctl` |
| `console/`, `harnesses/` | The Console and the `minimax-code` harness |
| `config.env` | Settings, read by `oac-ctl` |
| `data/` | `secrets.json`, uploaded files, the log and the PID file |

`config.env` is written once. Running the script again rebuilds everything else and keeps
your settings; edit the file and restart to change them.

Back up `data/secrets.json` with the database: it holds the
[secrets](./deployment-modes.md#secrets).

## Run

```bash
./dist/mode-a/bin/oac-ctl start      # returns once the server answers /healthz
./dist/mode-a/bin/oac-ctl status
./dist/mode-a/bin/oac-ctl health
./dist/mode-a/bin/oac-ctl logs 100   # last 100 log lines
./dist/mode-a/bin/oac-ctl restart
./dist/mode-a/bin/oac-ctl stop
```

The Console is at `http://127.0.0.1:8080/ma/`.

## MicroSandbox

Besides [what this kind of sandbox needs](./install.md#attach-a-sandbox), the build needs a
C compiler and two files from the `oac-v0.8.5-1` release of the SDK fork that `go.mod` pins:

```bash
mkdir -p ~/.oac/cache && cd ~/.oac/cache
base=https://github.com/SaladDay/microsandbox/releases/download/oac-v0.8.5-1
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

For a [dispatcher on another host](./install.md#somewhere-else), start
`bin/oac-dispatcher` with `-sandbox-provider=microsandbox` and
`-msb-home=<installation directory>/msb-home`, and with `LD_LIBRARY_PATH` set to
`msb-home/lib`, as `oac-ctl` does for the server.

The microVM firewall lets a sandbox reach the dispatcher's own host on `-worker-port` and
refuses other private addresses (`buildNetworkConfig` in `internal/sandbox/microsandbox.go`).
Check that sandboxes can reach the address you pass as `-worker-public-url`.

## The installer with an image built here

```bash
docker build -t openagentcore:dev .
go run ./cmd/oac install --image openagentcore:dev
```
