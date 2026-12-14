# Deployment Modes & Observability Guide

OpenAgentCore supports four deployment topologies using the same `oac-server` and `oac-dispatcher` binaries.

---

## Mode Matrix

### Mode A — Single Process (`all`)
Control Plane, Runner, and Dispatcher run inside one `oac-server` process:

```bash
oac-server \
  -role=all \
  -sandbox-provider=microsandbox \
  -addr=:8080 \
  -rpc-addr=127.0.0.1:8081 \
  -worker-addr=:8082 \
  -data-dir=/var/lib/oac
```

### Mode B — Control + Runner (`oac-server`) + Standalone `oac-dispatcher`
Keep Control Plane and Runner co-located while isolating VM orchestration into `oac-dispatcher` (zero MySQL access). See [`deploy/mode-b/docker-compose.yml`](../deploy/mode-b/docker-compose.yml).

```bash
# Node 1 (MySQL access required)
oac-server -role=all -sandbox-provider=none -addr=:8080 -rpc-addr=:8081 -worker-addr=:8082

# Node 2 (zero MySQL dependency)
oac-dispatcher \
  -rpc-url=http://oac-server:8081 \
  -worker-public-url=http://oac-server:8082/rpc \
  -worker-port=8082 \
  -sandbox-provider=microsandbox \
  -state-file=/var/lib/oac-dispatcher/sandboxes.json \
  -metrics-addr=:9091
```

### Mode C — Three-Tier Decoupled Control Plane + Runner Pool + Dispatcher
Scale stateless Runner pools independently from the Control Plane gateway and Sandbox Dispatcher. See [`deploy/mode-c/docker-compose.yml`](../deploy/mode-c/docker-compose.yml).

```bash
# Tier 1: Control Plane API / RPC / Outbox
oac-server -role=control-plane -addr=:8080 -rpc-addr=:8081 -worker-addr=:8082

# Tier 2: Stateless Runner pool (scale N instances with unique owner IDs)
oac-server -role=runner -runner-owner-id=runner-1 -metrics-addr=:9090

# Tier 3: Zero-MySQL Dispatcher
oac-dispatcher -rpc-url=http://control-plane:8081 -worker-public-url=http://control-plane:8082/rpc -worker-port=8082 -poll-scope-env-type=cloud
```

Ensure `OAC_MASTER_KEY`, `OAC_TOKEN_SECRET`, `OAC_WORK_SECRET`, and `OAC_INTERNAL_RPC_KEY` match across Control Plane and Runner processes.

### Mode D — Cloud Control Plane + Outbound-Only Tenant VPC Edge Dispatcher
Execute tools inside a customer's private VPC without inbound firewall holes or cross-tenant visibility. See [`deploy/mode-d/`](../deploy/mode-d/).

1. **Create an edge dispatcher credential** (token `oac_edge_...` is returned once):
   ```bash
   curl -sS -X POST https://control-plane.example.com/v1/edge_dispatchers \
     -H "x-api-key: $API_KEY" \
     -H "Content-Type: application/json" \
     -d '{"name":"vpc-prod"}'
   ```
2. **Create a `self_hosted` environment**:
   ```bash
   curl -sS -X POST https://control-plane.example.com/v1/environments \
     -H "x-api-key: $API_KEY" \
     -H "Content-Type: application/json" \
     -d '{"name":"vpc-prod","config":{"type":"self_hosted"}}'
   ```
3. **Run `oac-dispatcher` in the tenant VPC** with `OAC_EDGE_TOKEN=oac_edge_...` (automatically pins `PollScope.EnvironmentType = "self_hosted"`, and the Control Plane enforces `group_id` + `self_hosted` on every RPC and `/v1/work/{id}/sandbox-spec` request).
4. **Revoke access immediately** at any time via `DELETE /v1/edge_dispatchers/{dispatcher_id}`.

---

## Observability (`OTEL_*` & Health Endpoints)

- **Health & Readiness**:
  - `GET /healthz`: process liveness (`200`).
  - `GET /readyz`: verifies MySQL reachability (`2s` ping timeout) on DB-backed servers (`503 {"status":"not_ready","error":"mysql unavailable"}` when unreachable).
- **Prometheus Metrics (`GET /metrics`)**:
  - Disabled (`404`) unless `OTEL_METRICS_EXPORTER=prometheus`.
  - Exposes golden metrics (`ma_server_http_request_duration_ms`, `ma_server_http_request_total`, `ma_server_turn_queue_duration_ms`, `ma_server_turn_takeover_total`, `ma_server_outbox_dlq_total`, `ma_dispatcher_sandbox_ready_duration_ms`, `ma_dispatcher_orphan_reconciled_total`, `ma_dispatcher_rebuild_total`) with bounded route/tool cardinality.
- **Cluster Map (`GET /v1/cluster`, Console → Cluster)**:
  - Every control plane, runner, and dispatcher refreshes a row in `cluster_instances` about every `5s`; an instance is reported `down` after `20s` without a heartbeat (unless it still holds an unexpired lease) and its row is dropped after `120s`. A clean shutdown removes the row at once.
  - The response lists instances with their current load (leases held), the caller's group's sandboxes that have not stopped, registered harnesses, and whether MySQL and `/metrics` are available. Instances are deployment-wide: set `OAC_CLUSTER_ADMIN_GROUPS` (comma-separated group IDs) on the control plane to limit the map to operator groups; everyone else gets `403`. Unset, every signed-in caller sees it.
  - `run_claims` and `work_claims` record which runner and dispatcher claimed each turn and sandbox, so `GET /v1/sessions/{id}/trace` names them in the `owner` attribute of turn and work spans.
- **Distributed Tracing**:
  - Propagates incoming W3C `traceparent` headers across HTTP APIs, Runner turns, `RemoteWorkQueue` RPCs, and persists active trace context in `events.trace_ctx`.
  - Set `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` (or `OTEL_EXPORTER_OTLP_ENDPOINT`) and `OTEL_TRACES_SAMPLER_ARG` (default `0.1`) to enable asynchronous OTLP/HTTP JSON span export. When unconfigured, zero outbound OTLP traffic is generated.
