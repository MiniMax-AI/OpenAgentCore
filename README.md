![One core. Many agents. Scalable infrastructure for AI agents.](docs/assets/banner.jpg)

# OpenAgentCore

Scalable infrastructure for AI agents. Deploy on one machine, then scale out by adding processes.

[![Release](https://img.shields.io/github/v/release/MiniMax-AI/OpenAgentCore)](https://github.com/MiniMax-AI/OpenAgentCore/releases/latest) [![License](https://img.shields.io/github/license/MiniMax-AI/OpenAgentCore)](LICENSE)

**English** · [简体中文](README.zh-CN.md)

## Design

**One log at the core.** Messages, tool calls and results are written as events to one log. Session state is read from it.

**Components scale independently.** Control planes, runners and dispatchers keep no session state. Add instances of each as load grows.

**Runners fail over.** A runner claims a turn with a lease. If it fails, another runner takes over and continues from the log.

**A sandbox for every session.** The agent loop runs on a runner. Commands and file operations run in the session's own sandbox, started on demand and stopped when idle.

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
