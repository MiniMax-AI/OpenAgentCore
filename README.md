![One core. Many agents. Scalable infrastructure for AI agents.](docs/assets/banner.jpg)

# OpenAgentCore

Scalable infrastructure for AI agents. Start on one machine. When work piles up, add more.

[![Release](https://img.shields.io/github/v/release/MiniMax-AI/OpenAgentCore)](https://github.com/MiniMax-AI/OpenAgentCore/releases/latest) [![License](https://img.shields.io/github/license/MiniMax-AI/OpenAgentCore)](LICENSE)

**English** · [简体中文](README.zh-CN.md)

## Design

**One log at the core.** Every message, tool call and result is an event in one log. The log is the session.

**Everything around it scales.** Control planes, runners and dispatchers keep no session state of their own. Add more of whichever is busy.

**Any runner can take over.** A runner holds a turn on a lease. When it stops, another one goes on from the log.

**A sandbox for every session.** An agent thinks on a runner and works in a sandbox of its own, started when it is needed and stopped when it is idle.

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
