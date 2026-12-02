# Deployment Mode B (Control + Core + Standalone Dispatcher)

Mode B runs the Control Plane and Agent Harness Runner together inside `oac-server -role=all -sandbox-provider=none`, while isolating sandbox provisioning and reconciliation into `oac-dispatcher` without sharing MySQL credentials.

## Quick Start

```bash
docker compose -f deploy/mode-b/docker-compose.yml up -d
```

- Public API & Console: `:8080` (includes `/healthz`, `/readyz`, `/metrics`)
- Standalone Dispatcher metrics/health: `:9091`
- The default `Dockerfile` bundles `fake-harness` and Node.js 22 (`OAC_SANDBOX_PROVIDER=fake`) for portable non-sandboxed turns; for full sandboxed `minimax-code` tool calls or MicroSandbox KVM, mount pre-built `harnesses/minimax-code` (`OAC_MINIMAX_CODE_DIR`) into both `oac-server` and `oac-dispatcher` and build with `-tags microsandbox` + `/dev/kvm`.
