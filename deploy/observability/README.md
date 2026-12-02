# OpenAgentCore External Observability Stack

Optional sidecar stack (OpenTelemetry Collector, Jaeger v2, Prometheus, Grafana) for persisting distributed traces and Prometheus metrics outside the built-in MA Console Telemetry Cockpit.

## Quick Start

```bash
docker compose -f deploy/observability/docker-compose.yml up -d
```

Then configure `oac-server` / `oac-dispatcher`:

```bash
export OTEL_EXPORTER_OTLP_TRACES_ENDPOINT="http://127.0.0.1:4318/v1/traces"
export OAC_TRACE_UI_URL="http://localhost:16686/trace/{trace_id}"
```

Or in `ma.yaml`:

```yaml
telemetry:
  otlp_traces_endpoint: "http://127.0.0.1:4318/v1/traces"
  trace_ui_url: "http://localhost:16686/trace/{trace_id}"
```

When `trace_ui_url` is set, MA Console displays a `Jaeger / Grafana ↗` button on every session trace view that deep-links directly to `{trace_id}` / `{session_id}`.
Notice that Prometheus (`prometheus.yml`) scrapes `host.docker.internal:8080/metrics`, and Grafana (`http://localhost:3000`, `admin`/`admin`) can add Prometheus (`http://prometheus:9090`) and Jaeger (`http://jaeger:16686`) as datasources in the UI.

## Endpoints

- **Jaeger UI**: `http://localhost:16686`
- **OTel Collector OTLP/HTTP**: `http://127.0.0.1:4318/v1/traces`
- **OTel Collector OTLP/gRPC**: `127.0.0.1:4317`
- **OTel Collector Metrics**: `http://127.0.0.1:8888/metrics`
- **Prometheus**: `http://localhost:9090`
- **Grafana**: `http://localhost:3000` (default credentials `admin` / `admin`)
