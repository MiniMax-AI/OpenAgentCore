# Deployment modes

OpenAgentCore is two binaries. `oac-server` runs the [parts](./architecture.md#parts) that
`-role` names: `control-plane`, `runner`, `dispatcher`, or `all`, the default, which is
control plane and runner, and also a dispatcher when `-sandbox-provider` is not `none`.
`oac-dispatcher` is the dispatcher alone, built without the MySQL driver. A control plane
or runner reads the MySQL DSN from `OAC_MYSQL_DSN` or `-dsn`.

The commands below show the flags that define each mode; run a binary with `-h` to list
all of them. [`oac install`](./install.md) sets up Mode A in a container.

## Listeners

A control plane opens three ports:

| Flag | Default | Who connects |
|---|---|---|
| `-addr` | `:8080` | API clients and the Console |
| `-rpc-addr` | `127.0.0.1:8081` | Dispatchers in other processes |
| `-worker-addr` | `127.0.0.1:8082` | Workers inside sandboxes |

Bind the last two to a reachable address when dispatchers or sandboxes run elsewhere, for
example `-rpc-addr=:8081 -worker-addr=:8082`, and keep them off the public internet. A core
set up by `oac install` opens them [from `.env`](./install.md#somewhere-else).

A process that runs Docker or E2B sandboxes opens one more, for those that hold
[vault secrets](./credentials.md#what-reaches-the-sandbox):

| Flag | Default | Who connects |
|---|---|---|
| `-egress-addr` | port 8083 on the host of `-worker-addr`; `:8083` in a dispatcher | Programs inside sandboxes, through `HTTPS_PROXY` |

Only sandboxes need to reach it, and it answers only a sandbox that is running, by a
password of its own. `-egress-public-addr` is the host and port the sandboxes are told:
by default the host they reach the worker RPC at, and `host.docker.internal` from a
dispatcher. E2B sandboxes run elsewhere and have no default: without
`-egress-public-addr` (`OAC_EGRESS_PUBLIC_ADDR`) the proxy does not start for them.
`-egress-addr=off` closes it; a session with a vault secret then fails on its first
command.

It connects to public addresses only. `OAC_EGRESS_ALLOW_PRIVATE=true` lets it reach
private ones too, for a secret whose host is inside your network; sandboxes then reach,
through it, whatever this process can reach.

### Upstream proxy

Set `OAC_EGRESS_UPSTREAM_PROXY=http://proxy.example.com:3128` on the process
running the sandbox proxy (`oac-server` or a separate `oac-dispatcher`).
Use an HTTP URL with an explicit port and no credentials. The default is unset.

OAC sends a fresh HTTP CONNECT with the original destination host and port
for each new connection, including plain HTTP (usually port 80). The upstream
must support CONNECT on the ports you use. A refusal, timeout or connection
failure fails the request without a direct retry. Sandbox proxy passwords stay
with OAC. The upstream sees destinations and plain HTTP traffic. OAC still
verifies the destination certificate before sending vault secrets over HTTPS.

**Only enable this with a trusted upstream.** The proxy itself can be on a
private network. Leave `OAC_EGRESS_ALLOW_PRIVATE` off. Before sending CONNECT,
OAC rejects non-public IP literals, localhost names and names with any
non-public local DNS answer. A name must resolve locally, even if the
upstream could resolve it.

OAC sends the name unchanged. The upstream may get different DNS answers
and OAC cannot see the final address. The upstream must check the address
it actually connects to every time and deny non-public destinations including
loopback, private, link-local, cloud metadata and internal service addresses,
for both IPv4 and IPv6. If it cannot enforce this, leave the setting empty.

## Secrets

All `oac-server` processes of one deployment must share `OAC_MASTER_KEY`, `OAC_TOKEN_SECRET`,
`OAC_WORK_SECRET` and `OAC_INTERNAL_RPC_KEY`. A dispatcher needs `OAC_INTERNAL_RPC_KEY` only.

A variable that is not set is read from `secrets.json` in `-data-dir`, which the server
creates on first start. With neither, the server makes up new keys at every start.

Back the secrets up together with the database: stored model keys cannot be read without
`OAC_MASTER_KEY`.

## Sandbox providers

`-sandbox-provider` selects how a dispatcher runs sandboxes: `docker`, `microsandbox`,
`e2b` ([what each needs](./install.md#attach-a-sandbox)), `fake` or `none`.

- `fake` is a local process with no isolation, for tests. `oac-dispatcher` takes it from
  the flag only, not from `OAC_SANDBOX_PROVIDER`.
- `none` is no dispatcher in this process, and the default of `oac-server`.
  `oac-dispatcher` has no default and does not start without a provider.
- `docker` takes `-docker-image` (default `node:22-bookworm-slim`), `-docker-network`,
  `-docker-runtime`, `-docker-socket`, and `-docker-scope`, a name that must differ between
  deployments sharing a Docker host.
- `microsandbox` in a build from source needs the `microsandbox` tag; see
  [building from source](./mode-a-install.md#microsandbox).
- `e2b` reads `E2B_API_KEY`. Its sandboxes start from the template `-e2b-template`
  (`OAC_E2B_TEMPLATE`) names. Without one, the dispatcher makes a template of the public image
  `-e2b-image` (`OAC_E2B_IMAGE`, default `node:22-bookworm-slim`) in the account when it first
  starts. For another E2B-compatible service, `-e2b-api-url` and
  `-e2b-sandbox-url` (`E2B_API_URL`, `E2B_SANDBOX_URL`) name its API and the daemons in its
  sandboxes, and `E2B_ACCESS_TOKEN` is sent with the key. The dispatcher carries the
  worker's calls to the control plane.
- `-sandbox-idle` stops an idle sandbox once all threads have finished and no outputs are
  pending. A turn waiting for a reply remains open. The default is `5m` for the
  built-in E2B dispatcher and `0` (disabled) otherwise.
- With `-role=all`, E2B and a persistent `-data-dir`, `-e2b-archive-after`
  (`OAC_E2B_ARCHIVE_AFTER`) defaults to `48h`. After that long paused, OAC
  [archives the session's files](install.md#e2b) in `e2b-workspaces` under that
  directory and releases the sandbox. Set `0` to stop making new archives. Keep the
  same directory for restores. Use one dispatcher per E2B scope, or share that
  directory with file locking across all of them. Without `-data-dir` or with a
  separate dispatcher, OAC keeps paused sandboxes.
- `-sandbox-start-timeout` (`OAC_SANDBOX_START_TIMEOUT`) is how long one sandbox start may
  run before the dispatcher gives it up and retries. A cold start on the `e2b` provider can
  take tens of seconds; the default is 60s. It shares the roughly two-minute wait for the
  first tool result with any environment setup, so keep it well under that.
- `-sandbox-max-cpus` and `-sandbox-max-memory-mib` (`OAC_SANDBOX_MAX_CPUS`,
  `OAC_SANDBOX_MAX_MEMORY_MIB`) are the most an environment's
  [`resources`](./install.md#an-environments-resources-and-variables) may give a sandbox; by
  default 1 and 1024, what a sandbox has without them. The control plane holds them.

## Mode A: one process

```bash
oac-server -role=all -sandbox-provider=docker \
  -addr=:8080 -worker-addr=:8082 -data-dir=/var/lib/oac
```

`-worker-addr` must not be loopback here, because sandboxes connect to it.

## Mode B: server and a separate dispatcher

The dispatcher runs on a host that has no database access.

```bash
# Server
oac-server -role=all -sandbox-provider=none \
  -addr=:8080 -rpc-addr=:8081 -worker-addr=:8082

# Dispatcher
oac-dispatcher -sandbox-provider=docker \
  -rpc-url=http://oac-server:8081 \
  -worker-public-url=http://oac-server:8082/rpc -worker-port=8082 \
  -state-file=/var/lib/oac-dispatcher/sandboxes.json
```

`-worker-public-url` is the address sandboxes use to reach the server's worker RPC. Put
`-state-file`, the dispatcher's [record of its sandboxes](./contracts.md#sandbox-providers),
on a disk that survives restarts.

## Mode C: control plane, runners and dispatchers apart

Compose example: [`deploy/mode-c/`](../deploy/mode-c/).

```bash
oac-server -role=control-plane -addr=:8080 -rpc-addr=:8081 -worker-addr=:8082

oac-server -role=runner -metrics-addr=:9090

oac-dispatcher -sandbox-provider=docker \
  -rpc-url=http://control-plane:8081 \
  -worker-public-url=http://control-plane:8082/rpc -worker-port=8082
```

A runner names itself at random unless `-runner-owner-id` is set.

## Mode D: a dispatcher inside a private network

An edge dispatcher runs tool calls inside a network the control plane cannot reach. It only
makes outbound connections, and its token [limits it](./contracts.md#rpc) to one group.
Compose example: [`deploy/mode-d/`](../deploy/mode-d/).

1. Create a credential. The `token` field (`oac_edge_...`) is returned once.

   ```bash
   curl -sS -X POST https://control-plane.example.com/v1/edge_dispatchers \
     -H "x-api-key: $API_KEY" -H "Content-Type: application/json" \
     -d '{"name":"vpc-prod"}'
   ```

2. Create an environment of type `self_hosted`.

   ```bash
   curl -sS -X POST https://control-plane.example.com/v1/environments \
     -H "x-api-key: $API_KEY" -H "Content-Type: application/json" \
     -d '{"name":"vpc-prod","config":{"type":"self_hosted"}}'
   ```

3. Start `oac-dispatcher` in the private network with `OAC_EDGE_TOKEN` set to the token,
   and `-rpc-url` and `-worker-public-url` pointing at the control plane's internal RPC and
   worker RPC [listeners](#listeners). Both must be reachable from that network; put TLS in
   front of them. Console > Edge Dispatchers shows the command with the ports this server
   listens on when it registers a dispatcher, unless a listener is bound to loopback.

4. To revoke the credential, call `DELETE /v1/edge_dispatchers/{id}`. It stops working at
   once.

A dispatcher without an edge token takes every session, `self_hosted` ones included. If you
run both kinds, start the others with `-poll-scope-env-type=cloud`.

## Health, metrics and traces

**Health.** The public port serves `GET /healthz` and `GET /readyz`. `/readyz` returns `503`
when MySQL does not answer a ping within two seconds. A runner or dispatcher has no public
port; give it `-metrics-addr` to serve the same paths. A standalone dispatcher's `/readyz`
checks nothing.

**Metrics.** `GET /metrics` returns Prometheus metrics when `OTEL_METRICS_EXPORTER=prometheus`
is set, and `404` otherwise. It is served without authentication, on the public port and on
`-metrics-addr`. Metric names start with `ma_server_` and `ma_dispatcher_`; they are defined
in `internal/telemetry/metrics.go`.

**Cluster map.** `GET /v1/cluster`, shown in Console > Cluster, lists every control plane,
runner and dispatcher with the number of leases it holds, plus the sandboxes of the
caller's space that have not stopped. Each process refreshes its row about every 5 seconds.
It is reported `down` after 20 seconds without a refresh, unless it still holds an unexpired
lease, and dropped after 120 seconds. A clean shutdown removes the row at once.

`GET /v1/sessions/{id}/trace` names the runner and dispatcher that handled each turn and
sandbox.

**Traces.** Incoming W3C `traceparent` headers are carried through API requests, runner
turns and dispatcher RPCs. To export spans as OTLP/HTTP JSON, set
`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` (or `OTEL_EXPORTER_OTLP_ENDPOINT`). `OTEL_TRACES_SAMPLER_ARG`
sets the sampling ratio, `0.1` by default. Nothing is sent when no endpoint is set.
[`deploy/observability/`](../deploy/observability/) has a stack to try this with.
