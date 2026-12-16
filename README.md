![One core. Many agents. Open infrastructure for AI agents.](docs/assets/banner.jpg)

# OpenAgentCore

An open-source implementation of Managed Agents. Define an agent once, then run it in long sessions that call tools and work in a sandbox of their own, on your machines and with your models.

[![Release](https://img.shields.io/github/v/release/MiniMax-AI/OpenAgentCore)](https://github.com/MiniMax-AI/OpenAgentCore/releases/latest) [![License](https://img.shields.io/github/license/MiniMax-AI/OpenAgentCore)](LICENSE)

**English** · [简体中文](README.zh-CN.md)

![A session in the Console](docs/assets/console-session.png)

- **Sessions that keep going.** Every event of a session is stored in MySQL. A session survives a restart of the server, can be interrupted or given a new message while it works, and can be read back or streamed at any time.
- **A sandbox per session.** Commands and file edits run in a container, a microVM or an E2B sandbox, with a `/workspace` that outlives it. An idle sandbox is stopped and its files are kept.
- **Your models.** Any endpoint that speaks Anthropic Messages or OpenAI Chat Completions, including a local one such as Ollama.
- **One container to start, more processes to grow.** The control plane, the runners and the sandbox dispatchers are roles of the same binary and share only the database.

## Quickstart

On Linux with [Docker](https://docs.docker.com/engine/install/):

```bash
curl -fsSL https://github.com/MiniMax-AI/OpenAgentCore/releases/latest/download/install.sh | bash -s -- --sandbox docker
```

This starts the server and MySQL and prints the Console address. Open it, create the account, and follow the three steps: connect a model, create an agent, send the first message. Leave out `-s -- --sandbox docker` to install without a sandbox; agents can then talk and call MCP tools but not run commands. [Install](docs/install.md) covers the flags, upgrades and removal.

The Console is in English and Chinese. It follows the language of the browser, and the sidebar has a switch.

The account you created is the administrator. To let someone else in, create a space for them under **Spaces** and send them its API key: it signs them in to the Console, the CLI and the API, and they see only that space. They create and change things through the CLI or the API; the Console shows them what they have. See [Who can do what](docs/access.md).

The same agent is available over the API. Create a key under **Account & Keys**, then:

```bash
OAC=http://localhost:8080
KEY=<your API key>

AGENT=$(curl -s "$OAC/v1/agents" -H "x-api-key: $KEY" | jq -r '.data[0].id')
ENVIRONMENT=$(curl -s "$OAC/v1/environments" -H "x-api-key: $KEY" | jq -r '.data[0].id')

SESSION=$(curl -s "$OAC/v1/sessions" -H "x-api-key: $KEY" -H 'content-type: application/json' -d '{
  "agent": "'"$AGENT"'",
  "environment_id": "'"$ENVIRONMENT"'",
  "initial_events": [{"type": "user.message", "content": [{"type": "text", "text": "Write a haiku to /workspace/haiku.txt, then read it back."}]}]
}' | jq -r .id)

curl -s "$OAC/v1/sessions/$SESSION/events" -H "x-api-key: $KEY" | jq -r '.data[] | "\(.type)  \(.content[0].text // "")"'
```

Run the last command again to see the session progress, or open it in the Console.

The `oac` command does the same and prints the turn as it happens, which suits scripts and other agents. On another machine, `curl -fsSL https://openagentcore.dev/cli.sh | bash` installs it. On this one: `~/.oac/core/oac login --api-url http://localhost:8080 --with-api-key`, then `~/.oac/core/oac sessions run 'Write a haiku to /workspace/haiku.txt, then read it back.' --agent "$AGENT" --environment "$ENVIRONMENT"`. It has a command for every operation of the API. See [docs/cli.md](docs/cli.md).

## How it works

| Part | What it does |
| --- | --- |
| Control plane | Serves the API and the Console, and writes every event to MySQL |
| Runner | Drives the agent loop of each running session against the model |
| Dispatcher | Starts a sandbox when a session needs one and removes it afterwards |
| Sandbox | Runs the session's commands and reports the results back |

The installer runs the first three in one container. On more machines they run as separate processes of the same image; see [Deployment modes](docs/deployment-modes.md).

## Documentation

| I want to | Start with |
| --- | --- |
| Install, upgrade, attach a sandbox, scale out | [Install](docs/install.md) |
| Give other people access | [Who can do what](docs/access.md) |
| Use it from scripts and other agents | [The `oac` client commands](docs/cli.md) |
| Talk to an agent from Feishu or Lark | [Feishu](docs/feishu.md) |
| Run the parts on separate machines | [Deployment modes](docs/deployment-modes.md) |
| Understand the design | [Architecture](docs/architecture.md) |
| Look up the API, the storage schema and the harness protocol | [Contracts](docs/contracts.md) |
| Build from source or change the code | [AGENTS.md](AGENTS.md) |

## License

Released under the [MIT License](LICENSE). Report bugs and ask questions in [GitHub Issues](https://github.com/MiniMax-AI/OpenAgentCore/issues).
