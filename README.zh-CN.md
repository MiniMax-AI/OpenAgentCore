![One core. Many agents. Scalable infrastructure for AI agents.](docs/assets/banner.jpg)

# OpenAgentCore

开源的 scalable agent infra，在自己的服务器上运行 agent。Agent 定义一次，就能用自己的模型长期运行 session：调用工具，在独立的 sandbox 里工作。

[![Release](https://img.shields.io/github/v/release/MiniMax-AI/OpenAgentCore)](https://github.com/MiniMax-AI/OpenAgentCore/releases/latest) [![License](https://img.shields.io/github/license/MiniMax-AI/OpenAgentCore)](LICENSE)

[官网](https://openagentcore.dev/zh.html) · [在线文档](https://openagentcore.dev/docs/) · [English](README.md) · **简体中文**

![Console 里的一个 session](docs/assets/console-session.png)

## 设计理念

**Scale out。** Runner 是 stateless 的，session state 统一存放在 event log。负载升高时增加 node，Runner 故障后由其他 Runner 从 event log 继续执行。

**Scale up。** 每个 session 使用独立的 sandbox，CPU 和内存按 environment 配置。

**Scale agents。** 一个 session 可以拆分给多个 sub-agent。每个 sub-agent 有独立的 lease 和 runner slot，可在不同 node 上运行。

**Pluggable。** Model、harness、sandbox、MCP server 任意接入。

## 快速开始

在装有 [Docker](https://docs.docker.com/engine/install/) 的 Linux 上：

```bash
curl -fsSL https://github.com/MiniMax-AI/OpenAgentCore/releases/latest/download/install.sh | bash -s -- --sandbox docker
```

安装完成后会输出 Console 地址。打开它，创建账号，按三步走：连接模型、创建 agent、发送第一条消息。

## 命令行

在任意一台机器上，用一个 [API key](docs/access.md#give-someone-access)：

```bash
curl -fsSL https://openagentcore.dev/cli.sh | bash
oac login --api-url http://<server>:8080 --with-api-key
oac agents create -f name=helper -f model=<model> -f system='You are terse.' -f tools:='[{"type":"agent_toolset_20260401"}]'
oac environments create -f name=helper
oac sessions run '写一首俳句到 /workspace/haiku.txt，然后读出来。' --agent helper --environment helper
```

`oac models list` 列出可用的模型。

## 支持的组件

| 类别 | 已支持 |
| --- | --- |
| 模型 | 任何兼容 Anthropic Messages 或 OpenAI Chat Completions 的服务，包括 Ollama 这样的本地模型 |
| Sandbox | Docker、MicroSandbox、E2B |
| Harness | MiniMax Code |
| 工具 | MCP server、skill |
| 渠道 | 飞书、Lark |
| 记忆 | 内置 memory store、PowerContext |

## 组成

| 部分 | 做什么 |
| --- | --- |
| 控制面 | 提供 API 和 Console，把每个事件写进 MySQL |
| Runner | 驱动每个运行中 session 的 agent loop，调用模型 |
| Dispatcher | session 需要 sandbox 时启动一个，用完后清理 |
| Sandbox | 执行 session 的命令，把结果报回去 |

安装器把前三个放在一个容器里。机器多了以后，它们可以作为同一个镜像的不同进程分开部署，见[部署模式](docs/deployment-modes.md)。

## 文档

| 我想 | 从这里开始 |
| --- | --- |
| 安装、升级、接 sandbox、扩容 | [安装](docs/install.md) |
| 让别人也能用 | [谁能做什么](docs/access.md) |
| 在终端、脚本和其他 agent 里使用 | [`oac` 客户端命令](docs/cli.md) |
| 给 agent 配它要用的凭据 | [凭据](docs/credentials.md) |
| 把配好的 agent 存成模板交给别人用 | [模板](docs/templates.md) |
| 在飞书或 Lark 里和 agent 对话 | [飞书](docs/feishu.md) |
| 让 agent 跨 session 共享记忆 | [PowerContext](docs/powercontext.md) |
| 把各部分分到不同机器上 | [部署模式](docs/deployment-modes.md) |
| 了解设计 | [架构](docs/architecture.md) |
| 查 API、存储结构和 harness 协议 | [契约](docs/contracts.md) |
| 从源码构建和运行 | [源码构建](docs/mode-a-install.md) |
| 改代码 | [AGENTS.md](AGENTS.md) |

## 许可

[MIT](LICENSE)
