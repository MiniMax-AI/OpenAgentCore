![One core. Many agents. Scalable infrastructure for AI agents.](docs/assets/banner.jpg)

# OpenAgentCore

Open-source, scalable infrastructure to run AI agents on your own machines.

[![Release](https://img.shields.io/github/v/release/MiniMax-AI/OpenAgentCore)](https://github.com/MiniMax-AI/OpenAgentCore/releases/latest) [![License](https://img.shields.io/github/license/MiniMax-AI/OpenAgentCore)](LICENSE)

**English** · [简体中文](README.zh-CN.md)

## Design

**Scale out.** Runners are stateless: session state lives in one event log. Add nodes as load grows. When a runner fails, another continues from the log.

**Scale up.** Every session has a sandbox of its own, with CPU and memory set per environment.

**Scale agents.** A session splits work among sub-agents. Each has its own lease and runner slot, so they can run on different nodes.

**Pluggable.** Bring any model, harness, sandbox or MCP server.

## Quickstart

On Linux with [Docker](https://docs.docker.com/engine/install/):

```bash
curl -fsSL https://github.com/MiniMax-AI/OpenAgentCore/releases/latest/download/install.sh | bash -s -- --sandbox docker
```

It prints the address of the Console. Open it and follow the steps.

## Documentation

Everything else is in the [documentation](docs/README.md).

## License

[MIT](LICENSE)
