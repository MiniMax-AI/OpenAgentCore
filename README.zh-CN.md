![One core. Many agents. Open infrastructure for AI agents.](docs/assets/banner.jpg)

# OpenAgentCore

Managed Agents 的开源实现。定义一次智能体，就能让它在长会话里调用工具、在自己的沙箱里干活，跑在你自己的机器上，用你自己的模型。

[![Release](https://img.shields.io/github/v/release/MiniMax-AI/OpenAgentCore)](https://github.com/MiniMax-AI/OpenAgentCore/releases/latest) [![License](https://img.shields.io/github/license/MiniMax-AI/OpenAgentCore)](LICENSE)

[English](README.md) · **简体中文**

![Console 里的一个会话](docs/assets/console-session.png)

- **会话不会丢。** 会话的每个事件都存在 MySQL 里。服务重启后会话继续，运行中可以打断或追加消息，随时可以回读或流式订阅。
- **每个会话一个沙箱。** 命令和文件修改在容器、微虚拟机或 E2B 沙箱里执行，`/workspace` 比它们活得久。沙箱空闲后会被停掉，文件保留。
- **用你自己的模型。** 支持 Anthropic Messages 和 OpenAI Chat Completions 两种协议的任意地址，包括 Ollama 这类本地模型。
- **一个容器起步，加进程扩容。** 控制面、Runner 和沙箱调度器是同一个程序的不同角色，之间只共享数据库。

## 快速开始

在装有 [Docker](https://docs.docker.com/engine/install/) 的 Linux 上：

```bash
curl -fsSL https://github.com/MiniMax-AI/OpenAgentCore/releases/latest/download/install.sh | bash -s -- --sandbox docker
```

这会启动服务和 MySQL，并打印 Console 地址。打开它，创建账号，按三步走：接入模型、创建智能体、发第一条消息。去掉 `-s -- --sandbox docker` 就是不带沙箱安装，智能体能对话和调用 MCP 工具，但不能执行命令。参数、升级和卸载见[安装文档](docs/install.md)。

Console 有中文和英文两种界面，默认跟随浏览器语言，侧边栏可以切换。

你创建的这个账号就是管理员。要让别人用，在「空间」页给对方新建一个空间，把它的 API key 发过去：对方用这个 key 就能登录 Console、使用命令行和 API，并且只看得到这一个空间。创建和修改走命令行或 API，Console 里只查看、停止和删除。详见[谁能做什么](docs/access.md)。

同一个智能体也可以通过 API 调用。在 **Account & Keys** 里创建一个 key，然后：

```bash
OAC=http://localhost:8080
KEY=<你的 API key>

AGENT=$(curl -s "$OAC/v1/agents" -H "x-api-key: $KEY" | jq -r '.data[0].id')
ENVIRONMENT=$(curl -s "$OAC/v1/environments" -H "x-api-key: $KEY" | jq -r '.data[0].id')

SESSION=$(curl -s "$OAC/v1/sessions" -H "x-api-key: $KEY" -H 'content-type: application/json' -d '{
  "agent": "'"$AGENT"'",
  "environment_id": "'"$ENVIRONMENT"'",
  "initial_events": [{"type": "user.message", "content": [{"type": "text", "text": "Write a haiku to /workspace/haiku.txt, then read it back."}]}]
}' | jq -r .id)

curl -s "$OAC/v1/sessions/$SESSION/events" -H "x-api-key: $KEY" | jq -r '.data[] | "\(.type)  \(.content[0].text // "")"'
```

再执行一次最后一条命令可以看到会话的进展，也可以在 Console 里打开它。

`oac` 命令也能做到同样的事，并且边执行边输出这一轮的过程，适合脚本和其他智能体调用。在别的机器上用 `curl -fsSL https://openagentcore.dev/cli.sh | bash` 安装；在本机：先 `~/.oac/core/oac login --api-url http://localhost:8080 --with-api-key`，再 `~/.oac/core/oac sessions run '写一首俳句到 /workspace/haiku.txt，然后读出来。' --agent "$AGENT" --environment "$ENVIRONMENT"`。API 的每个操作都有对应的命令。详见 [docs/cli.md](docs/cli.md)。

## 组成

| 部分 | 做什么 |
| --- | --- |
| 控制面 | 提供 API 和 Console，把每个事件写进 MySQL |
| Runner | 驱动每个运行中会话的智能体循环，调用模型 |
| 调度器 | 会话需要沙箱时启动一个，用完后清理 |
| 沙箱 | 执行会话的命令，把结果报回去 |

安装器把前三个放在一个容器里。机器多了以后，它们可以作为同一个镜像的不同进程分开部署，见[部署模式](docs/deployment-modes.md)。

## 文档

| 我想 | 从这里开始 |
| --- | --- |
| 安装、升级、接沙箱、扩容 | [安装](docs/install.md) |
| 让别人也能用 | [谁能做什么](docs/access.md) |
| 在脚本和其他智能体里使用 | [`oac` 客户端命令](docs/cli.md) |
| 在飞书里和智能体对话 | [飞书](docs/feishu.md) |
| 把各部分分到不同机器上 | [部署模式](docs/deployment-modes.md) |
| 了解设计 | [架构](docs/architecture.md) |
| 查 API、存储结构和 Harness 协议 | [契约](docs/contracts.md) |
| 从源码构建或改代码 | [AGENTS.md](AGENTS.md) |

## 许可

以 [MIT License](LICENSE) 发布。问题和 bug 请提到 [GitHub Issues](https://github.com/MiniMax-AI/OpenAgentCore/issues)。
