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

With an API key of the space, from any machine ([the client commands](cli.md)):

```bash
oac feishu add --agent helper --env python
```

It shows a QR code and a link. Scan it with Feishu and confirm: that creates the bot, and
`oac feishu add` returns once the bot is connected. `--agent` and `--env` take a name or
an id. Each can be left out when the space has only one; the plugin creates neither.

To use an app you already have instead, pass its ID and give its secret on stdin:
`oac feishu add --app-id cli_... < secret.txt`, with `--lark` for an app on Lark. Such an
app needs the bot capability, event delivery over a long connection with the event
`im.message.receive_v1`, and the scopes to read and send messages. Downloading what a
message carries and reading the message it replies to take `im:message` or
`im:message:readonly`, and in a group `im:message.group_msg` as well; an app created by
scanning has them.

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

## What a message carries

The agent gets a message's material as it was sent. The plugin does not summarise, convert
or open anything; the agent does that with its own tools.

| Sent | The agent gets |
|---|---|
| Text, rich text | The text, rich text as Markdown. A link keeps its address, so a link to a Feishu document, sheet, base or wiki arrives whole. |
| Image, also inside rich text | A file in the sandbox under `/mnt/session/uploads/<message id>/`. A model whose record says it reads images (`info.modalities.input`, see [the client commands](cli.md)) is also shown the image itself: PNG, JPEG, GIF or WebP, up to 5 MB each and 8 MB a message. |
| File, recording, video | A file in the sandbox in the same place, under its own name. A PDF is a file like any other. |
| A reply to a message | The message replied to, before the reply: its text and what it carries, handled as above. Only that one message is read, not what it replies to in turn. |

A file may be 32 MB; Feishu does not let a bot download 100 MB or more. Stickers, merged
forwards, cards, shared chats and contacts, locations and other message types are not
passed on. An installation without a sandbox takes no files, and images only for a model
that reads them. Whatever is not passed on is named, with the reason, in a note to the
person and in the agent's message.

Limits:

- The agent answers in text: it cannot send files or images to the chat.
- An agent on the `minimax-code-cli` harness gets the text only: that harness shows its
  model no images and does not run in the sandbox.
- An agent whose tools ask for permission cannot be answered from the chat; give such an
  agent tools that are always allowed.
- Private text chats have been used with a real Feishu tenant. Group topics, and everything
  under "What a message carries", have so far been tested against a simulated Feishu only.
