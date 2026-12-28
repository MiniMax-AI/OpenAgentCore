![One core. Many agents. Scalable infrastructure for AI agents.](docs/assets/banner.jpg)

# OpenAgentCore

Open-source, scalable infrastructure to run AI agents on your own machines. Define an agent once, then run it in long sessions that call tools and work in a sandbox of their own, with your models.

[![Release](https://img.shields.io/github/v/release/MiniMax-AI/OpenAgentCore)](https://github.com/MiniMax-AI/OpenAgentCore/releases/latest) [![License](https://img.shields.io/github/license/MiniMax-AI/OpenAgentCore)](LICENSE)

[Website](https://openagentcore.dev/) · [Documentation](https://openagentcore.dev/docs/) · **English** · [简体中文](README.zh-CN.md)

<p align="center"><img src="docs/assets/console-session.png" alt="A session in the Console" width="80%"></p>

## Design

- **Scale out.** Runners are stateless: session state lives in one event log. Add nodes as load grows. When a runner fails, another continues from the log.
- **Scale up.** Every session has a sandbox of its own, with CPU and memory set per environment.
- **Scale agents.** A session splits work among sub-agents. Each has its own lease and runner slot, so they can run on different nodes.
- **Pluggable.** Bring any model, harness, sandbox or MCP server.

## Quickstart

On Linux with [Docker](https://docs.docker.com/engine/install/):

```bash
curl -fsSL https://github.com/MiniMax-AI/OpenAgentCore/releases/latest/download/install.sh | bash -s -- --sandbox docker
```

Open the Console address it prints, create the account, and follow the three steps: connect a model, create an agent, send the first message.

## Command line

From any machine, with an [API key](docs/access.md#give-someone-access):

```bash
curl -fsSL https://openagentcore.dev/cli.sh | bash
oac login --api-url http://<server>:8080 --with-api-key
oac agents create -f name=helper -f model=<model> -f system='You are terse.' -f tools:='[{"type":"agent_toolset_20260401"}]'
oac environments create -f name=helper
oac sessions run 'Write a haiku to /workspace/haiku.txt, then read it back.' --agent helper --environment helper
```

`oac models list` lists the models.

## Documentation

| I want to | Start with |
| --- | --- |
| Install, upgrade, attach a sandbox, scale out | [Install](docs/install.md) |
| Give other people access | [Who can do what](docs/access.md) |
| Use it from a terminal, scripts and other agents | [The `oac` client commands](docs/cli.md) |
| Give an agent the credentials it needs | [Credentials](docs/credentials.md) |
| Save a working agent setup and hand it to someone else | [Templates](docs/templates.md) |
| Talk to an agent from Feishu or Lark | [Feishu](docs/feishu.md) |
| Give agents a memory they share across sessions | [PowerContext](docs/powercontext.md) |
| Run the parts on separate machines | [Deployment modes](docs/deployment-modes.md) |
| Understand the design | [Architecture](docs/architecture.md) |
| Look up the API, the storage schema and the harness protocol | [Contracts](docs/contracts.md) |
| Build and run from source | [From source](docs/mode-a-install.md) |
| Change the code | [AGENTS.md](AGENTS.md) |

## License

[MIT](LICENSE)
