# Feishu

With the Feishu plugin, people talk to an agent by messaging a bot in Feishu (or Lark). The
plugin is a separate process beside the server. It connects out to Feishu, so the server
needs no public address. It has no page in the Console; the `oac` command manages it.

## Turn it on

On the machine the server is installed on:

```bash
~/.oac/core/oac plugin enable feishu
```

`oac plugin disable feishu` turns it off again; the bots are kept.

## Connect an agent

Anyone with an API key of the workspace can do this, from any machine ([the client
commands](cli.md)):

```bash
oac feishu add --agent Assistant
```

It shows a QR code and a link. Scan it with Feishu and confirm: that creates the bot, and
`oac feishu add` returns once the bot is connected. Leave out `--agent` when the workspace
has one agent; `--env` chooses the environment its sessions run in.

To use an app you already have instead, pass its ID and give its secret on stdin:
`oac feishu add --app-id cli_... < secret.txt`. Such an app needs the bot capability, event
delivery over a long connection with the event `im.message.receive_v1`, and the scopes to
read and send messages.

```bash
oac feishu ls                              # the bots and whether they are connected
oac feishu set <bot> --agent Other         # also --env, --direct on|off, --groups on|off, --enabled on|off
oac feishu rm <bot>                        # forget the bot; its app stays in Feishu
```

## In Feishu

One bot is one agent.

- **Private chat**: one ongoing conversation per person.
- **Groups**: add the bot and mention it. Its reply opens a topic, and the topic is one
  conversation: whoever has mentioned the bot there is answered without mentioning it again.
- `/clear` starts over, `/stop` stops what is running, `/help` lists the commands.

The bot answers with one card that it keeps up to date while the agent works, and that ends
as the reply with the steps folded under it. Each conversation is a session; it is in the
Console under Sessions like any other.

Limits for now:

- Text only: no files or images in either direction.
- An agent whose tools ask for permission cannot be answered from the chat; give such an
  agent tools that are always allowed.
- Private chats have been used with a real Feishu tenant. Group topics have so far been
  tested against a simulated Feishu only.
