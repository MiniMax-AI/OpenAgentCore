# Mode D: a dispatcher inside a private network

`docker-compose.edge.yml` runs the `oac-dispatcher` of
[Mode D](../../docs/deployment-modes.md#mode-d-a-dispatcher-inside-a-private-network). It
publishes no ports.

```bash
cp deploy/mode-d/edge-dispatcher.env.example deploy/mode-d/edge-dispatcher.env
# Set OAC_RPC_URL, OAC_WORKER_PUBLIC_URL, OAC_EDGE_TOKEN and OAC_SANDBOX_PROVIDER in the copy, then:
docker compose -f deploy/mode-d/docker-compose.edge.yml up -d
```

What each `OAC_SANDBOX_PROVIDER` needs here:

- `docker`: uncomment `group_add` and the Docker socket in the Compose file.
- `e2b`: add `E2B_API_KEY` to the env file, and `OAC_E2B_IMAGE` with the released core image
  this dispatcher runs, which its sandboxes then start from. Another E2B-compatible service
  also needs `E2B_API_URL`, `E2B_SANDBOX_URL` and `E2B_ACCESS_TOKEN`.
- `microsandbox`: give the container the
  [device and security options](../../docs/install.md#microsandbox-on-the-same-machine)
  an installed server gets.
