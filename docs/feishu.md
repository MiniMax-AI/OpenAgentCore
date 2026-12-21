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
oac feishu set <bot> --agent Other         # also --env, --direct on|off, --groups on|off, --enabled on|off, --cli on|off
oac feishu rm <bot>                        # forget the bot; its app stays in Feishu
```

## The Feishu CLI

`oac feishu set <bot> --cli on` (or `oac feishu add --cli`) lets the bot's agent use the
official Feishu command-line tool, `lark-cli`, as the bot, in every session of the agent
started from then on: from Feishu, from the API or the Console, and by schedules.

- The plugin keeps a vault for the bot and adds it to the agent's vaults. It holds the
  app's ID and a tenant token, which the plugin gets for the app's secret and renews before
  it runs out. The app secret stays with the plugin.
- The token never enters the sandbox: the sandbox holds a placeholder, which the proxy
  replaces only in `Authorization: Bearer` of HTTPS requests to `open.feishu.cn`
  (`open.larksuite.com` for an app on Lark). A request there with any other
  `Authorization` is refused, so the sandbox acts as the bot and as no one else. How the
  sandboxes [keep secrets out](credentials.md#what-reaches-the-sandbox) says where this
  holds for requests that skip the proxy.
- The tool runs in strict mode for the bot: `--as user` fails, and a profile or user
  token found in the sandbox is not used.
- The bot's environment gets a step that installs the tool with npm, unless the image
  already has `lark-cli` or the environment lists `@larksuite/cli`.
- An agent acts as one bot: a second bot with the CLI on for the same agent is refused.
- `--cli off`, `--enabled off` or `oac feishu rm` take the vault from the agent and archive
  it. Sessions that had it lose the token from their next request.
- What the bot may do is what the app's scopes allow; add the scopes the agent needs to
  the app in the Feishu developer console.

## In Feishu

One bot is one agent.

- **Private chat**: one ongoing conversation per person.
- **Groups**: add the bot and mention it. Its reply opens a topic, and the topic is one
  conversation: whoever has mentioned the bot there is answered without mentioning it again.
- `/clear` starts over, `/stop` stops what is running, `/help` lists the commands.

The bot updates one card in place. A reply to the card stays in the same topic.
A message sent while the agent works reaches it at once. When it joins the task, the
earlier card says 已并入下一条 (merged into the next message) and the new card carries
the answer. If the agent finished before taking the message in, the message gets a turn
and a reply of its own. Each conversation is a session in the Console under Sessions.

## Reading a reply card

- A blue card shows the current stage and recent steps. Expand a group of tool calls to
  see individual actions, failures and durations. The step list omits command arguments,
  file paths, tool output and the text of the model's reasoning.
- A green card puts the answer above the folded steps. A red card shows a failure. When the
  engine a conversation ran on is no longer installed, the card says to send `/clear`.
  An orange **Input needed** card asks a question you can answer in the chat. The plugin
  suggests this heading to the agent. The `mcode@0.10.0` adapter runs enabled tools without approval.
- Once the agent takes the message, the footer shows the model alias and the
  thinking level OAC sent to the engine, for example `Model main · Thinking high`.
  When the main agent switches, it shows `Model main (switched to fallback model backup) · Thinking medium`
  for the rest of the turn. A sub-agent's switch leaves the footer alone.
  A provider may map the level to an effort or token budget. Older messages
  without these settings keep the timing line alone.
- While the agent works, elapsed time and output tokens per second (TPS) refresh about
  every three seconds. A leading `≈` marks an estimate for an unfinished model request,
  using about four UTF-8 bytes per token. Once usage arrives it replaces the estimate.
- The final footer shows TPS for the main thread, sandbox creation time or reuse, and total
  time since the message reached the plugin. Sandbox creation time adds up the recorded
  attempts, including retries and failures. TPS divides reported output tokens by time
  spent on the model requests that answered, excluding tools, failed attempts and the waits
  between attempts. A dash means the measurement is unavailable.

## Mention people in a topic

Use `oac feishu set <bot> --notify on` or add `--notify` to `oac feishu add`. Turn it off
with `oac feishu set <bot> --notify off`. The setting is per bot. To enable it by default
for future registrations, set `OAC_FEISHU_NOTIFY_NEW_BOTS=1` in the plugin's environment.
Existing bots keep their settings. Pass `--notify=false` on creation to override that default.

After a group card shows a question, a result or a failure, the plugin replies in the
same topic with just a mention of the requester. When someone else answers a question,
the next question or result mentions both people in one message. The most recent other
responder stays on the task until it ends. A new task starts with its own requester.
The plugin uses the senders of the messages it accepted. You can reply to the card
or the mention. On engines that ask for tool approval, the plugin also sends a reminder.
Only an OAC tool confirmation can approve such a call.

There is no extra message for private chats, progress updates, commands, stopped turns
or cards merged into a later reply. The agent does not need to write mentions. For a
question or a preview awaiting confirmation it should use the usual `Input needed`
heading so the plugin can tell that the task continues.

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
- Disable any tool the agent should not run automatically. A chat reply cannot grant tool permissions.
- Private text chats have been used with a real Feishu tenant. Group topics, and everything
  under "What a message carries", have so far been tested against a simulated Feishu only.
