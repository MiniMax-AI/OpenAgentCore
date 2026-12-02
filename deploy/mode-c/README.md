# Deployment Mode C (3-Tier Decoupled Control Plane + Runner Pool + Dispatcher)

Mode C separates stateless HTTP/SSE Control Plane (`-role=control-plane`), horizontally scalable Harness Runners (`-role=runner`), and zero-MySQL Sandbox Dispatchers (`oac-dispatcher`).

## Scaling

Scale stateless runner pools independently without touching active sandboxes (each replica auto-generates a unique owner ID when `-runner-owner-id` is omitted):

```bash
docker compose -f deploy/mode-c/docker-compose.yml up -d --scale runner=2
```

- Control Plane HTTP & Console: `:8080`
- Runner (`:9090`) and Dispatcher (`:9091`) expose `/healthz`, `/readyz`, and `/metrics` inside the Compose network.
- For full sandboxed `minimax-code` tool execution or MicroSandbox KVM, mount pre-built `harnesses/minimax-code` (`OAC_MINIMAX_CODE_DIR`) into `control-plane`, `runner`, and `dispatcher`, and build with `-tags microsandbox` + `/dev/kvm`.
