# Observability stack

An OpenTelemetry Collector, Jaeger, Prometheus and Grafana on one machine, for looking at
[traces and metrics](../../docs/deployment-modes.md#health-metrics-and-traces).

```bash
echo "GRAFANA_ADMIN_PASSWORD=$(openssl rand -hex 16)" > deploy/observability/.env
docker compose -f deploy/observability/docker-compose.yml up -d
```

Every port is published on `127.0.0.1` only.

Then start `oac-server` and any dispatchers with:

```bash
export OTEL_EXPORTER_OTLP_TRACES_ENDPOINT=http://127.0.0.1:4318/v1/traces
export OTEL_METRICS_EXPORTER=prometheus
```

For `oac-server`, also set where the Console should link to for a trace:

```bash
export OAC_TRACE_UI_URL='http://localhost:16686/trace/{trace_id}'
```

The session trace view in the Console then shows a `Jaeger ↗` link. `{trace_id}` and
`{session_id}` in the URL are filled in.

`oac-server` can read the same three settings from its config file
([`../ma.yaml.example`](../ma.yaml.example)) as `telemetry.otlp_traces_endpoint`,
`telemetry.metrics_exporter` and `telemetry.trace_ui_url`.

Prometheus scrapes `/metrics` on port 8080 of this host. Grafana starts without data
sources; add Prometheus (`http://prometheus:9090`) and Jaeger (`http://jaeger:16686`) in its
UI.

| Service | Address |
|---|---|
| Jaeger UI | `http://localhost:16686` |
| Collector, OTLP/HTTP | `http://127.0.0.1:4318` |
| Collector, OTLP/gRPC | `127.0.0.1:4317` |
| Collector's own metrics | `http://127.0.0.1:8888/metrics` |
| Prometheus | `http://localhost:9090` |
| Grafana | `http://localhost:3000`, user `admin`, the password in `.env` |
