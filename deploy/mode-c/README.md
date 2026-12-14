# Mode C: control plane, runners and a dispatcher apart

`docker-compose.yml` runs MySQL, a control plane, runners and a dispatcher as separate
containers on one Docker host, built from this checkout. It shows the layout that
[`docs/deployment-modes.md`](../../docs/deployment-modes.md) describes; on several hosts the
same commands and settings apply, with real addresses in place of the service names.

```bash
cd deploy/mode-c
cp .env.example .env
for key in MYSQL_PASSWORD OAC_INTERNAL_RPC_KEY OAC_MASTER_KEY OAC_TOKEN_SECRET OAC_WORK_SECRET; do
  sed -i "s/^$key=\$/$key=$(openssl rand -hex 32)/" .env
done
sed -i "s/^DOCKER_GID=\$/DOCKER_GID=$(stat -c %g /var/run/docker.sock)/" .env

docker compose up -d --build --scale runner=2
```

Open `http://localhost:8080/ma/` and create the account. Console > Cluster lists the
control plane, both runners and the dispatcher.

- Sessions run their commands in containers started by the dispatcher, from the same image.
  The limits of Docker sandboxes are listed in
  [`docs/install.md`](../../docs/install.md#docker-on-the-same-machine).
- To change the number of runners, run the `up` command again with another `--scale`.
- `docker compose down` stops everything and keeps the data. Sandboxes are not part of the
  Compose project; remove them with
  `docker rm -f $(docker ps -aq --filter label=oac.scope=oac-mode-c)`.
