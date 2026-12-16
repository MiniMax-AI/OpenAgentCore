# Deployment modes

OpenAgentCore is two binaries. `oac-server` runs one or more roles, chosen with `-role`.
`oac-dispatcher` is the dispatcher on its own, built without the MySQL driver.

| Role | What it does | Needs MySQL |
|---|---|---|
| `control-plane` | Serves the API and Console, the internal RPC and the worker RPC; delivers webhooks | yes |
| `runner` | Claims agent turns and runs them through a harness | yes |
| `dispatcher` | Creates sandboxes and starts a worker in each | no |
| `all` (default) | Control plane and runner; also a dispatcher when `-sandbox-provider` is not `none` | yes |

The four modes below are ways of splitting these roles across processes. The commands show
the flags that define each mode; run a binary with `-h` to list all of them. A process that
needs MySQL reads the DSN from `OAC_MYSQL_DSN` or `-dsn`.

`oac install` ([`install.md`](./install.md)) sets up Mode A in a container.

## Listeners

A control plane opens three ports:

| Flag | Default | Who connects |
|---|---|---|
| `-addr` | `:8080` | API clients and the Console |
| `-rpc-addr` | `127.0.0.1:8081` | Dispatchers in other processes |
| `-worker-addr` | `127.0.0.1:8082` | Workers inside sandboxes |

The last two default to loopback. Bind them to a reachable address when dispatchers or
sandboxes run elsewhere, for example `-rpc-addr=:8081 -worker-addr=:8082`, and keep them off
the public internet. A core set up by `oac install` opens them with `OAC_RPC_PORT` and
`OAC_WORKER_PORT` in `.env`; see [`install.md`](./install.md#somewhere-else).

## Secrets

All `oac-server` processes of one deployment must share `OAC_MASTER_KEY`, `OAC_TOKEN_SECRET`,
`OAC_WORK_SECRET` and `OAC_INTERNAL_RPC_KEY`. A dispatcher needs `OAC_INTERNAL_RPC_KEY` only.

A variable that is not set is read from `secrets.json` in `-data-dir`, which the server
creates on first start. With neither, the server makes up new keys at every start and
stored model keys become unreadable.

## Model catalog

A control plane fills in what a connected model's endpoint does not state, such as its
context window and prices, from a public catalog: `-model-catalog-url` or
`OAC_MODEL_CATALOG_URL`, by default `https://models.dev/api.json`. It downloads the file
whole, at most twice a day, and searches its own copy. Empty turns it off; an installation that
cannot reach it works the same, with those values left for the administrator to set. See
[Model info](./contracts.md#model-info).

## Sandbox providers

`-sandbox-provider` selects how a dispatcher runs sandboxes.

| Value | Sandbox | Notes |
|---|---|---|
| `docker` | One container per session | Needs the Docker socket. Limits are listed in [`install.md`](./install.md#docker-on-the-same-machine) |
| `microsandbox` | One microVM per session | Linux amd64 with `/dev/kvm`. The amd64 image has it; a build from source needs the `microsandbox` tag, see [`mode-a-install.md`](./mode-a-install.md) |
| `e2b` | One sandbox per session in an E2B account | `E2B_API_KEY`. The sandboxes need no route to the control plane; the dispatcher carries the worker's calls |
| `fake` | A local process, no isolation | For tests. `oac-dispatcher` takes it from the flag only, not from `OAC_SANDBOX_PROVIDER` |
| `none` | No dispatcher in this process | `oac-server` only, and its default |

`oac-dispatcher` has no default and does not start without a provider.

Docker flags: `-docker-image` (default `node:22-bookworm-slim`), `-docker-network`,
`-docker-runtime`, `-docker-socket`, and `-docker-scope`, a name that must differ between
deployments sharing a Docker host. `-sandbox-idle` stops a sandbox after that long without a
command; `/workspace` is kept. The default `0` never stops it.

## Mode A: one process

```bash
oac-server -role=all -sandbox-provider=docker \
  -addr=:8080 -worker-addr=:8082 -data-dir=/var/lib/oac
```

`-worker-addr` must not be loopback here, because sandboxes connect to it.

## Mode B: server and a separate dispatcher

The server keeps the control plane and runner. The dispatcher runs on a host that has no
database access.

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

`-worker-public-url` is the address sandboxes use to reach the server's worker RPC. The
dispatcher keeps its list of sandboxes in `-state-file`; put it on a disk that survives
restarts.

## Mode C: control plane, runners and dispatchers apart

Compose example: [`deploy/mode-c/`](../deploy/mode-c/).

```bash
oac-server -role=control-plane -addr=:8080 -rpc-addr=:8081 -worker-addr=:8082

oac-server -role=runner -metrics-addr=:9090

oac-dispatcher -sandbox-provider=docker \
  -rpc-url=http://control-plane:8081 \
  -worker-public-url=http://control-plane:8082/rpc -worker-port=8082
```

Start as many runners and dispatchers as you need. Each claims work through a lease in
MySQL, and writes from a process that has lost its lease are refused. A runner names itself
at random unless `-runner-owner-id` is set.

## Mode D: a dispatcher inside a private network

An edge dispatcher runs tool calls inside a network the control plane cannot reach. It only
makes outbound connections and sees only the sessions of one group. Files:
[`deploy/mode-d/`](../deploy/mode-d/).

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

With an edge token the dispatcher is given only sessions of the token's group that use a
`self_hosted` environment, and the control plane refuses anything else it asks for.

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
caller's space that have not stopped. It is for [administrators](access.md); other
callers get `403`.

- Each process refreshes its row about every 5 seconds. It is reported `down` after 20
  seconds without a refresh, unless it still holds an unexpired lease, and dropped after 120
  seconds. A clean shutdown removes the row at once.

`GET /v1/sessions/{id}/trace` names the runner and dispatcher that handled each turn and
sandbox.

**Traces.** Incoming W3C `traceparent` headers are carried through API requests, runner
turns and dispatcher RPCs. To export spans as OTLP/HTTP JSON, set
`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` (or `OTEL_EXPORTER_OTLP_ENDPOINT`). `OTEL_TRACES_SAMPLER_ARG`
sets the sampling ratio, `0.1` by default. Nothing is sent when no endpoint is set.
[`deploy/observability/`](../deploy/observability/) has a collector, Jaeger, Prometheus and
Grafana to try this with.
