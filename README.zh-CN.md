![One core. Many agents. Scalable infrastructure for AI agents.](docs/assets/banner.jpg)

# OpenAgentCore

可扩展的智能体基础设施。从一台机器开始，忙不过来就加。

[![Release](https://img.shields.io/github/v/release/MiniMax-AI/OpenAgentCore)](https://github.com/MiniMax-AI/OpenAgentCore/releases/latest) [![License](https://img.shields.io/github/license/MiniMax-AI/OpenAgentCore)](LICENSE)

[English](README.md) · **简体中文**

## 设计理念

**核心是一份日志。** 每条消息、每次工具调用、每个结果，都是同一份日志里的一个事件。日志就是会话本身。

**其余的都能扩。** 控制面、Runner 和调度器都不保存会话状态。哪里忙，就在哪里加。

**谁停了都有人接。** Runner 靠租约领取一轮任务。它停了，另一个就从日志接着做。

**每个会话一个沙箱。** 智能体在 Runner 里思考，在自己的沙箱里动手。沙箱要用时才启动，闲下来就停掉。

## 快速开始

在装有 [Docker](https://docs.docker.com/engine/install/) 的 Linux 上：

```bash
curl -fsSL https://github.com/MiniMax-AI/OpenAgentCore/releases/latest/download/install.sh | bash -s -- --sandbox docker
```

打开它打印的 Console 地址，跟着步骤走就行。

## 文档

其余内容都在[文档](docs/README.md)里。

## 许可

[MIT](LICENSE)
