# OpenAgentCore (`oac-go`)

[English README](./README.md)

OpenAgentCore 是一套面向长时运行、多工具调用场景的 Agent 控制面、无状态 Runner 与零 MySQL 依赖沙箱调度系统。系统以 MySQL 8 的 append-only `EventLog` 作为唯一真实状态源，通过独立进程边界隔离多 Harness 运行时，并在挂载持久化 `/workspace` 卷的 MicroSandbox KVM 虚拟机内执行不可信工具调用。

---

## 核心能力与架构边界

- **双北向 HTTP/SSE 方言**：
  - `/cma/v1`：严格兼容 Managed Agents SDK 线缆契约（更新接口仅开放 `POST`，剥离内部扩展字段）。
  - `/v1`：扩展控制面方言，提供多 Harness 选择、Console IAM、模型配置、Skills、Files、Vaults、Memory Stores、GitHub 仓库挂载、多 Agent 线程、Outcomes 评测、会话 Budget、Webhooks、Environment Builds 与 Mode D 边端调度管理。
- **EventLog 单一事实与无状态 Runner**：
  - 所有对话上下文、工具状态与唤醒队列均由 MySQL 8 中的 `events` 和 `sessions` 投影而成。
  - 全局锁序强制为 `session_metadata -> sessions -> run_leases / work`，并由 `lease_until > NOW` 与 `leaseEpoch` 构成双侧活跃期栅栏。
- **多 Harness 进程级隔离**：
  - 控制面与 Runner 不耦合特定 Agent 内核，仅通过双向并发 stdio JSON-RPC（`Driver`）及带令牌鉴权的 HTTP JSON-RPC（`Worker`）协同（`internal/contracts`、`internal/harness`）。
  - 仓库内置 Node.js `minimax-code` 适配层（`harnesses/minimax-code`）以及用于验证内核中立性的独立 Go `fake-harness`（`cmd/fake-harness`）。
- **沙箱调度与代次围栏（`oac-dispatcher`）**：
  - 支持 MicroSandbox KVM（`/dev/kvm`、L0 持久 `/workspace` 卷、`stdin` 管道注密防环境变量与 `/proc` 泄漏、默认拒绝出网配合 `HTTPConnectProxy`）与本地开发用 `fake` 底座。
  - 会话重建自动递增 `generation`，旧代 Worker 的读写与心跳会立即触发 HTTP `403` / JSON-RPC `-32000 OwnershipLostError` 并退出。
- **托管资源、策略与可观测性**：
  - **Skills / Files / Vaults**：支持多文件 Skill 挂载、持久文件挂载（`/mnt/session/uploads`）以及逐条随机 DEK + AES-256-GCM 信封加密凭据与 SSRF 防护的 MCP / 网页工具调用。
  - **Memory Stores & GitHub Repositories**：支持 `content_sha256` 乐观锁与沙盒目录双向串行同步，以及通过临时 `GIT_ASKPASS` + IP 固定代理克隆干净仓库到 `/workspace/<repo>`。
  - **多线程、Outcomes、Budget 与 Outbox**：支持子线程与隐藏评分线程（`ograd_*`）、12 小时 `runtime_segments` 客观用量分段、预算强停、事务级 `outbox` 与 Standard Webhooks `v1` 投递。
  - **OpenTelemetry 观测**：零外依 Prometheus `/metrics` 注册表（严格限制高基数标签、路线与工具桶白名单收敛）、`/healthz` / `/readyz`、W3C `traceparent` 持久化至 `events.trace_ctx` 与异步 OTLP/HTTP JSON 导出。

---

## 四种部署形态

| 模式 | 拓扑说明 | 启动命令 | 部署清单 |
| --- | --- | --- | --- |
| **Mode A** | 控制面 + Runner + 内嵌 Dispatcher 单进程合设 | `oac-server -role=all -sandbox-provider=microsandbox` | [`deploy/mode-a/`](./deploy/mode-a/) |
| **Mode B** | 控制面与 Runner 合设 + 独立 Dispatcher 微服务 | `oac-server -role=all -sandbox-provider=none` + `oac-dispatcher` | [`deploy/mode-b/`](./deploy/mode-b/) |
| **Mode C** | 控制面、无状态 Runner 池与零 MySQL Dispatcher 三层解耦 | `oac-server -role=control-plane` + `oac-server -role=runner` + `oac-dispatcher` | [`deploy/mode-c/`](./deploy/mode-c/) |
| **Mode D** | 云端控制面/Runner + 租户私有 VPC 仅出站边端 Dispatcher | 云端 `oac-server` + VPC `oac-dispatcher`（`OAC_EDGE_TOKEN=oac_edge_...`） | [`deploy/mode-d/`](./deploy/mode-d/) |

各模式详细操作与配置见 [`docs/deployment-modes.md`](./docs/deployment-modes.md)。

---

## 安装

```bash
curl -fsSL https://github.com/MiniMax-AI/OpenAgentCore/releases/download/v0.1.0-beta.1/install.sh | bash
```

需要 Docker。只安装 core（server 和 MySQL），完成后输出 Console 地址，在 Console 里三步就能收到第一条 agent 回复。沙箱等其他组件装好后再接入；想一开始就让 agent 在本机的 Docker 容器里执行命令，把结尾换成 `| bash -s -- --sandbox docker`。详见 [`docs/install.md`](./docs/install.md)。

## 从源码构建（Mode A）

前置依赖：Linux `x86_64`、MySQL 8.0（`utf8mb4` / `utf8mb4_bin`）、Go 1.25+、Node.js 22+ 与 `pnpm`（`10+`）。使用 `microsandbox` 时需要 `/dev/kvm` 与 MicroSandbox 运行时产物，本地无 KVM 环境时可使用 `-sandbox-provider=fake`。

```bash
# 1. 启动本地 MySQL 8.0
docker compose -f deploy/mode-a/docker-compose.mysql.yml up -d

# 2. 构建 Console UI 与二进制并检查健康状态
OAC_INSTALL_DIR=./dist/mode-a \
OAC_MYSQL_DSN='root:oac_dev_password@tcp(127.0.0.1:33306)/oac?parseTime=true&multiStatements=true' \
OAC_SANDBOX_PROVIDER=fake \
bash scripts/install-mode-a.sh

./dist/mode-a/bin/oac-ctl start
./dist/mode-a/bin/oac-ctl health
```

Console 控制台默认访问地址为 `http://127.0.0.1:8080/ma/`，完整安装与 `oac-ctl` 运维说明见 [`docs/mode-a-install.md`](./docs/mode-a-install.md)。

---

## 关键环境变量

| 变量名 | 生效组件 | 说明 |
| --- | --- | --- |
| `OAC_MYSQL_DSN` | `oac-server` | MySQL 8.0 连接串（`-role=dispatcher` 不需要）。 |
| `OAC_ROLE` | `oac-server` | 运行角色：`all`、`control-plane`、`runner` 或 `dispatcher`。 |
| `OAC_SANDBOX_PROVIDER` | `oac-server`、`oac-dispatcher` | 沙箱底座：`none` \| `fake` \| `microsandbox`。 |
| `OAC_DATA_DIR` | `oac-server` | 运行时持久化目录（保存 `0600` `secrets.json` 与上传文件）。 |
| `OAC_MASTER_KEY`、`OAC_TOKEN_SECRET`、`OAC_WORK_SECRET`、`OAC_INTERNAL_RPC_KEY` | `oac-server` | 主密钥、签名密钥与内部 RPC 密钥（多进程 Modes B/C/D 必须一致注入）。 |
| `OAC_RPC_URL`、`OAC_WORKER_PUBLIC_URL`、`OAC_WORKER_PORT` | `oac-dispatcher` | 控制面内部 JSON-RPC 地址及沙箱 Worker 回连地址。 |
| `OAC_EDGE_TOKEN` | `oac-dispatcher` | Mode D 租户隔离边端凭证（`oac_edge_*`）。 |
| `OAC_POLL_SCOPE_GROUP`、`OAC_POLL_SCOPE_ENV_TYPE` | `oac-server`、`oac-dispatcher` | 按 `group_id` 与环境类型（`cloud` \| `self_hosted`）过滤拉取工作项。 |
| `OAC_DISPATCHER_WEBHOOK_URL` | `oac-server` | 沙箱需求入队时的轻量异步 Webhook 通知地址。 |
| `OAC_METRICS_ADDR` | `oac-server`、`oac-dispatcher` | 可选独立监听地址，暴露 `/healthz`、`/readyz` 与 `/metrics`。 |
| `OTEL_METRICS_EXPORTER`、`OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`、`OTEL_TRACES_SAMPLER_ARG`、`OTEL_SERVICE_NAME` | `oac-server`、`oac-dispatcher` | 控制 Prometheus `/metrics` 与 OTLP/HTTP JSON span 异步导出（未配置时零出网请求）。 |
| `OAC_LIMIT_QPS`、`OAC_LIMIT_MAX_RUNNING_SESSIONS`、`OAC_LIMIT_MAX_SSE`、`OAC_LIMIT_MAX_STORAGE_BYTES` | `oac-server` | 每工作空间 QPS、并发运行会话、SSE 连接数与存储容量配额。 |
| `OAC_GUARD_HTTP_URL`、`OAC_SAFETY_REVIEWER_URL`、`OAC_USAGE_EXPORTER_URL` | `oac-server` | 外部 HTTP 前置 Guard、安全审查器与异步 Usage 导出端点。 |

---

## 本地校验与测试

```bash
# 运行构建、go vet、oac-dispatcher 零 MySQL 依赖门禁、Console UI 编译与仓库卫生检查
bash scripts/ci-check.sh

# 运行全量 Go 竞态测试（依赖本地 MySQL 8.0 或 OAC_TEST_MYSQL_DSN）
go test -race -count=1 ./...
```

---

## 文档索引

- [`AGENTS.md`](./AGENTS.md)：仓库结构、架构不变量与开发校验规范。
- [`docs/architecture.md`](./docs/architecture.md)：系统分层、锁序、安全边界、多 Harness 与遥测设计。
- [`docs/deployment-modes.md`](./docs/deployment-modes.md)：Modes A/B/C/D 部署与可观测性操作手册。
- [`docs/contracts.md`](./docs/contracts.md)：HTTP 方言契约、MySQL 表模型、边界协议与 Phase-2 扩展。
- [`docs/mode-a-install.md`](./docs/mode-a-install.md)：单机 Mode A 安装与运维指南。
