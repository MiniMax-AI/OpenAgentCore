# Mode C: control plane, runners and a dispatcher apart

`docker-compose.yml` runs
[Mode C](../../docs/deployment-modes.md#mode-c-control-plane-runners-and-dispatchers-apart)
with MySQL on one Docker host, built from this checkout. On several hosts the same commands and settings apply,
with real addresses in place of the service names.

```bash
cd deploy/mode-c
cp .env.example .env
for key in MYSQL_PASSWORD OAC_INTERNAL_RPC_KEY OAC_MASTER_KEY OAC_TOKEN_SECRET OAC_WORK_SECRET; do
  sed -i "s/^$key=\$/$key=$(openssl rand -hex 32)/" .env
done
sed -i "s/^DOCKER_GID=\$/DOCKER_GID=$(stat -c %g /var/run/docker.sock)/" .env

docker compose up -d --build --scale runner=2
```

At `http://localhost:8080`, Console > Cluster lists the control plane, both runners and the
dispatcher.

- To change the number of runners, run the `up` command again with another `--scale`.
- `docker compose down` stops everything and keeps the data. The
  [Docker sandboxes](../../docs/install.md#docker-on-the-same-machine) are not part of the
  Compose project; remove them with
  `docker rm -f $(docker ps -aq --filter label=oac.scope=oac-mode-c)`.

## Optional sandbox proxy

To use a [trusted upstream proxy](../../docs/deployment-modes.md#upstream-proxy),
set `OAC_EGRESS_UPSTREAM_PROXY=http://proxy.example.com:3128` in `.env`.
The sandboxes also need to reach the dispatcher. In `docker-compose.yml`,
replace the `dispatcher` service's `environment` block with the following.
This leaves port 8083 unpublished on the host.

```yaml
    networks: [default, sandbox]
    environment:
      OAC_INTERNAL_RPC_KEY: "${OAC_INTERNAL_RPC_KEY}"
      OAC_EGRESS_PUBLIC_ADDR: "dispatcher:8083"
      OAC_EGRESS_UPSTREAM_PROXY: "${OAC_EGRESS_UPSTREAM_PROXY:?set OAC_EGRESS_UPSTREAM_PROXY in .env}"
```

Run the Compose `up` command again. Use a new sandbox to pick up the proxy address.
