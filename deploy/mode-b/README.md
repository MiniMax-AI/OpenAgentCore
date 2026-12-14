# Mode B: server and a separate dispatcher

`docker-compose.yml` starts MySQL, one `oac-server` (control plane and runner) and one
`oac-dispatcher`, which has no access to the database. The mode is described in
[`docs/deployment-modes.md`](../../docs/deployment-modes.md).

```bash
docker compose -f deploy/mode-b/docker-compose.yml up -d
```

- Console and API: port 8080
- Dispatcher `/healthz` and `/metrics`: port 9091

## Limits

The file is for trying the layout out. Before using it for real work:

- Set `MYSQL_ROOT_PASSWORD`, `OAC_INTERNAL_RPC_KEY`, `OAC_MASTER_KEY`, `OAC_TOKEN_SECRET` and
  `OAC_WORK_SECRET`. The defaults are placeholders.
- Give MySQL a volume. Without one, removing the container deletes all data.
- Remove `OAC_FAKE_HARNESS_BIN`. It makes a test harness the default, so an agent
  that does not select `minimax-code` echoes its input instead of calling a model.
- Change the sandbox provider. The default, `fake`, runs commands as plain processes inside
  the dispatcher container. For Docker sandboxes, start the dispatcher as shown in
  [`docs/install.md`](../../docs/install.md#somewhere-else).
