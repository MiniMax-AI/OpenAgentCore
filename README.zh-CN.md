![One core. Many agents. Scalable infrastructure for AI agents.](docs/assets/banner.jpg)

# OpenAgentCore

可水平扩展的智能体基础设施。单机即可部署，按负载增加实例。

[![Release](https://img.shields.io/github/v/release/MiniMax-AI/OpenAgentCore)](https://github.com/MiniMax-AI/OpenAgentCore/releases/latest) [![License](https://img.shields.io/github/license/MiniMax-AI/OpenAgentCore)](LICENSE)

[English](README.md) · **简体中文**

## 设计理念

**以事件日志为核心。** 消息、工具调用和执行结果都以事件形式写入同一份日志，会话状态从日志读取。

**组件独立扩容。** 控制面、Runner 和调度器均不保存会话状态，可按负载分别增加实例。

**Runner 故障接管。** Runner 通过租约领取任务。实例故障后，其他实例接管任务，从日志继续执行。

**每个会话独立沙箱。** Agent loop 运行在 Runner 中，命令和文件操作在会话自己的沙箱中执行。沙箱按需启动，空闲时停止。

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
