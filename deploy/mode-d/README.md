# Mode D: a dispatcher inside a private network

`docker-compose.edge.yml` runs one `oac-dispatcher` that connects out to a control plane
elsewhere and publishes no ports. The mode, and how to create the credential and the
environment it needs, are described in
[`docs/deployment-modes.md`](../../docs/deployment-modes.md#mode-d-a-dispatcher-inside-a-private-network).

```bash
cp deploy/mode-d/edge-dispatcher.env.example deploy/mode-d/edge-dispatcher.env
# Set OAC_RPC_URL, OAC_WORKER_PUBLIC_URL and OAC_EDGE_TOKEN in the copy, then:
docker compose -f deploy/mode-d/docker-compose.edge.yml up -d
```

The example sets `OAC_SANDBOX_PROVIDER=fake`, which runs commands as plain processes inside
the dispatcher container. For Docker sandboxes, start the dispatcher as shown in
[`docs/install.md`](../../docs/install.md#somewhere-else), with `OAC_EDGE_TOKEN` in place of
`OAC_INTERNAL_RPC_KEY`.
