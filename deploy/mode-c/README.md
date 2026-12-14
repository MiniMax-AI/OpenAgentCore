# Mode C: control plane, runners and dispatchers apart

`docker-compose.yml` starts MySQL, a control plane, a runner and a dispatcher as separate
containers. The mode is described in
[`docs/deployment-modes.md`](../../docs/deployment-modes.md).

```bash
docker compose -f deploy/mode-c/docker-compose.yml up -d --scale runner=2
```

- Console and API: port 8080
- The runner (port 9090) and the dispatcher (port 9091) serve `/healthz` and `/metrics`
  inside the Compose network only.

The file is for trying the layout out. The limits listed for
[Mode B](../mode-b/README.md#limits) apply here too.
