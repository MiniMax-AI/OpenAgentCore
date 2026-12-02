# OpenAgentCore Mode-A Installation & Operations Guide

Mode-A packages OpenAgentCore as a single self-hosted binary (`oac-server`) serving:
- **Public REST/SSE Control Plane**: `/cma/v1/*`, `/v1/*`, `/v1/console/*`, `/healthz`
- **Standalone Console Web UI (`SHELL=standalone`)**: `/ma/` (root `/` redirects to `/ma/`)
- **Loopback Internal RPC**: dedicated `-rpc-addr` listener (`POST /` or `/rpc`, never exposed on public `:8080`)
- **Dedicated Sandbox Worker RPC**: `/rpc` (listening separately for MicroSandbox VM callbacks)
- **Built-in Runner + Mode-A Dispatcher**: backed by MySQL 8.0 and MicroSandbox (`L0` persistent `/workspace` volume)

## 1. Prerequisites

- Linux x86_64 host with `/dev/kvm` enabled (for `microsandbox`) or `-sandbox-provider fake` for local development
- MySQL 8.0 (`utf8mb4` / `utf8mb4_bin`; sample Compose file at `deploy/mode-a/docker-compose.mysql.yml`)
- Go 1.25+, Node.js 22+, and `pnpm` (for building `apps/ma-console`)
- MicroSandbox cached artifacts in `OAC_CACHE_DIR` (when installing with `microsandbox`)

Start a local MySQL 8.0 instance if you do not have one yet:

```bash
docker compose -f deploy/mode-a/docker-compose.mysql.yml up -d
```

## 2. Clean Installation

Run the installer targeting a clean directory (for example `./dist/mode-a` or `/opt/oac`):

```bash
OAC_INSTALL_DIR=./dist/mode-a \
OAC_MYSQL_DSN='root:oac_dev_password@tcp(127.0.0.1:33306)/oac' \
OAC_SANDBOX_PROVIDER=microsandbox \
bash scripts/install-mode-a.sh
```

The installer builds:
1. `harnesses/minimax-code/dist/worker.bundle.mjs`
2. `apps/ma-console` static bundle into `<INSTALL_DIR>/console/`
3. `oac-server` into `<INSTALL_DIR>/bin/oac-server`
4. Control script `<INSTALL_DIR>/bin/oac-ctl` and initial `0600` `<INSTALL_DIR>/config.env`

On first start, `oac-server` applies the database schema and persists 32-byte encryption/signing secrets in `<INSTALL_DIR>/data/secrets.json` (`0600`), so session cookies, `model_configs` keys, and worker HMAC tokens survive server restarts. Explicit `OAC_MASTER_KEY`, `OAC_TOKEN_SECRET`, `OAC_WORK_SECRET`, and `OAC_INTERNAL_RPC_KEY` environment variables override persisted secrets when provided.

## 3. Lifecycle Commands

```bash
./dist/mode-a/bin/oac-ctl start
./dist/mode-a/bin/oac-ctl status
./dist/mode-a/bin/oac-ctl health
./dist/mode-a/bin/oac-ctl restart
./dist/mode-a/bin/oac-ctl logs 100
./dist/mode-a/bin/oac-ctl stop
```

## 4. Console & Official SDK Quickstart

1. Open `http://127.0.0.1:8080/ma/` and create an account.
2. Add a provider under **Model Configs** (e.g., `default` alias pointing to your Anthropic-compatible or OpenAI-compatible endpoint).
3. Create an **Environment**, create an **Agent** bound to `minimax-code`, and launch a live **Session**.
4. Under **Account & Keys**, mint an `oac_...` API key and connect with `@anthropic-ai/sdk`:

```ts
import Anthropic from '@anthropic-ai/sdk';

const client = new Anthropic({
  apiKey: process.env.OAC_API_KEY!,
  baseURL: 'http://127.0.0.1:8080/cma',
});
```
