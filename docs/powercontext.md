# PowerContext

[PowerContext](https://github.com/oceanbase/powercontext) is an open-source memory service
by OceanBase. Connected to it, an agent saves what is worth keeping and finds it again in
later sessions, and other agents connected to the same Scope find it too. A Scope is a
separate set of memories.

You run PowerContext yourself. An agent reaches it as an MCP server, so nothing is
installed in OpenAgentCore.

## Before you start

- A [PowerContext server](https://powercontext.oceanbase.io/en/docs/operate/deploy-server/)
  with authentication on, and its token.
- An HTTPS address for it that resolves to a public one. OpenAgentCore
  [refuses private addresses](architecture.md#security) for MCP servers.
- The id of a Scope. This creates one:

```bash
curl -s https://memory.example.com/v1/scopes -H "Authorization: Bearer $POWERCONTEXT_TOKEN" \
  -H 'content-type: application/json' \
  -d '{"title": "Team notes", "summary": "What our agents learn", "idempotency_key": "team-notes"}' | jq -r .scope_id
```

## Connect an agent

Put the token in a [vault](credentials.md). The server sends it when the agent calls
PowerContext; the agent never sees it.

```bash
oac vaults create -f display_name=PowerContext
oac vaults credentials create <vault id> -f auth.type=static_bearer \
  -f auth.mcp_server_url=https://memory.example.com/mcp -f auth.token="$POWERCONTEXT_TOKEN"
```

Save the agent as `agent.json`, with your model, vault id, address and Scope id:

```json
{
  "name": "with-memory",
  "model": "<model>",
  "system": "You keep a memory in PowerContext, in the Scope <scope id>. Before you start on a request, look for what is known about it with search_memory. When the user states a decision, a rule or a preference that will matter later, save it with remember_memory.",
  "vault_ids": ["<vault id>"],
  "mcp_servers": [
    {"type": "url", "name": "powercontext", "url": "https://memory.example.com/mcp"}
  ],
  "tools": [
    {"type": "agent_toolset_20260401"},
    {
      "type": "mcp_toolset",
      "mcp_server_name": "powercontext",
      "default_config": {"enabled": false},
      "configs": [
        {"name": "search_memory", "enabled": true},
        {"name": "remember_memory", "enabled": true}
      ]
    }
  ]
}
```

```bash
oac agents create -d @agent.json
oac environments create -f name=with-memory
```

Then tell it something in one session and ask in another:

```bash
oac sessions run 'Remember: we deploy billing only from the release branch.' --agent with-memory --environment with-memory
oac sessions run 'Which branch do we deploy billing from?' --agent with-memory --environment with-memory
```

## What to know

- **The agent decides when to search and save.** Conversations are not recorded on their
  own.
- **One PowerContext server for one team.** Its built-in token opens every Scope, and the
  agent names the Scope in each call, so agents that must not read each other's memories
  need separate servers.
- **Keep the other tools off.** PowerContext offers more than sixty, among them the one
  that approves what an agent has proposed.
