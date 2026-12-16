# Mode D: a dispatcher inside a private network

`docker-compose.edge.yml` runs one `oac-dispatcher` that connects out to a control plane
elsewhere and publishes no ports. The mode, and how to create the credential and the
environment it needs, are described in
[`docs/deployment-modes.md`](../../docs/deployment-modes.md#mode-d-a-dispatcher-inside-a-private-network).

```bash
cp deploy/mode-d/edge-dispatcher.env.example deploy/mode-d/edge-dispatcher.env
# Set OAC_RPC_URL, OAC_WORKER_PUBLIC_URL, OAC_EDGE_TOKEN and OAC_SANDBOX_PROVIDER in the copy, then:
docker compose -f deploy/mode-d/docker-compose.edge.yml up -d
```

`OAC_SANDBOX_PROVIDER` names how sandboxes run. The dispatcher does not start without it:

- `docker`: uncomment `group_add` and the Docker socket in the Compose file. Sandboxes are
  containers on this host.
- `e2b`: add `E2B_API_KEY` to the env file.
- `microsandbox`: on an amd64 host, give the container `/dev/kvm` and the security options
  described in [`docs/install.md`](../../docs/install.md#somewhere-else).

The `fake` provider, which runs commands as plain processes with no isolation, is for tests.
`oac-dispatcher` takes it only as `-sandbox-provider=fake` on its command line and refuses it
from the env file.
