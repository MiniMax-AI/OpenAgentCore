![One core. Many agents. Open infrastructure for AI agents.](docs/assets/banner.jpg)

# OpenAgentCore

Managed Agents 的开源实现。定义一次智能体，就能让它在长会话里调用工具、在自己的沙箱里干活，跑在你自己的机器上，用你自己的模型。

[![Release](https://img.shields.io/github/v/release/MiniMax-AI/OpenAgentCore)](https://github.com/MiniMax-AI/OpenAgentCore/releases/latest) [![License](https://img.shields.io/github/license/MiniMax-AI/OpenAgentCore)](LICENSE)

[English](README.md) · **简体中文**

![Console 里的一个会话](docs/assets/console-session.png)

## 快速开始

在装有 [Docker](https://docs.docker.com/engine/install/) 的 Linux 上：

```bash
curl -fsSL https://github.com/MiniMax-AI/OpenAgentCore/releases/latest/download/install.sh | bash -s -- --sandbox docker
```

打开它打印的 Console 地址，创建账号，按三步走：连接模型、创建智能体、发送第一条消息。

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

## 文档

| 我想 | 从这里开始 |
| --- | --- |
| 安装、升级、接沙箱、扩容 | [安装](docs/install.md) |
| 让别人也能用 | [谁能做什么](docs/access.md) |
| 在终端、脚本和其他智能体里使用 | [`oac` 客户端命令](docs/cli.md) |
| 给智能体配它要用的凭据 | [凭据](docs/credentials.md) |
| 把配好的智能体存成模板交给别人用 | [模板](docs/templates.md) |
| 在飞书或 Lark 里和智能体对话 | [飞书](docs/feishu.md) |
| 把各部分分到不同机器上 | [部署模式](docs/deployment-modes.md) |
| 了解设计 | [架构](docs/architecture.md) |
| 查 API、存储结构和 Harness 协议 | [契约](docs/contracts.md) |
| 从源码构建和运行 | [源码构建](docs/mode-a-install.md) |
| 改代码 | [AGENTS.md](AGENTS.md) |

## 许可

[MIT](LICENSE)
