![One core. Many agents. Scalable infrastructure for AI agents.](docs/assets/banner.jpg)

# OpenAgentCore

开源的 scalable agent infra，在自己的服务器上运行 agent。

[![Release](https://img.shields.io/github/v/release/MiniMax-AI/OpenAgentCore)](https://github.com/MiniMax-AI/OpenAgentCore/releases/latest) [![License](https://img.shields.io/github/license/MiniMax-AI/OpenAgentCore)](LICENSE)

[English](README.md) · **简体中文**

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

安装完成后会输出 Console 地址，打开后按页面步骤完成配置。

## 文档

其余内容都在[文档](docs/README.md)里。

## 许可

[MIT](LICENSE)
