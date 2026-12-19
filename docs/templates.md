# Templates

A template is a working setup saved as one JSON document: an agent, the environment it
runs in and the skills it uses. Someone else makes their own copy from it and enters only
their own credentials.

## What a template holds

```json
{
  "name": "Weekly reports",
  "description": "Writes the weekly report from the open tickets",
  "icon": "R",
  "tags": ["reports", "weekly"],
  "examples": ["Write the report for this week."],
  "author": "Space A",
  "agent": {
    "name": "reports",
    "description": "Writes the weekly report",
    "model": {"id": "scripted"},
    "system": "You write short weekly reports.",
    "tools": [{"type": "agent_toolset_20260401"}],
    "skills": [{"name": "ticket-summary"}],
    "credentials": [
      {"name": "REPORTS_TOKEN", "secret": true, "allowed_hosts": ["api.example.com"]},
      {"name": "REPORTS_APP_ID"}
    ],
    "harness": {"id": "mcode"}
  },
  "environment": {
    "name": "reports",
    "description": "Python with the reports tool",
    "config": {
      "type": "cloud",
      "packages": {"pip": ["requests"], "apt": ["jq"]},
      "networking": {"type": "unrestricted"},
      "setup": "echo \"app=$REPORTS_APP_ID token=$REPORTS_TOKEN\" > $HOME/.reports-config"
    }
  },
  "skills": [
    {
      "name": "ticket-summary",
      "display_name": "Ticket summary",
      "files": [
        {"path": "SKILL.md", "content": "---\nname: ticket-summary\n…"},
        {"path": "scripts/count.sh", "content": "#!/bin/sh\necho \"open tickets: 7\"\n"}
      ]
    }
  ]
}
```

| Field | Holds |
|---|---|
| `name`, `description`, `icon`, `tags`, `examples`, `author` | what the list and the page of a template show; only `name` is required |
| `agent` | an agent as `POST /v1/agents` takes it, with its skills by name. Its [`credentials`](credentials.md#an-agents-credentials) are what whoever uses the template has to enter |
| `environment` | `name`, `description`, `config` with its [software](install.md#an-environments-software), [setup script](install.md#an-environments-setup-script), [resources and variables](install.md#an-environments-resources-and-variables), `networking`, `metadata` |
| `skills` | every skill the agent names, with its files: `content` for text, `content_base64` for anything else |
| `requires` | [capabilities](contracts.md#capabilities) the agent's harness must have beyond what the agent needs; using the template where it lacks one is refused |

A template holds an agent, an environment, or both. It holds no credential value, no vault
and no id of the space it was saved in. Saving is refused, with the place named, when the
agent has an MCP server with `headers` or with a user and password in its URL, or calls
other agents.

## Save

```bash
oac templates create -f name='Weekly reports' -f description='Writes the weekly report from the open tickets' \
  -f icon=R -f 'tags:=["reports","weekly"]' -f 'examples:=["Write the report for this week."]' -f author='Space A' \
  --agent reports --environment reports
```

`--agent` and `--environment` take a name or an id and save them as they are now, the
agent with the skill versions it uses. In the Console an administrator does the same with
**New Template**, or with **Save as template** on the page of an agent or an environment.

`oac templates update <template> --agent reports` saves it again as a new version.
`oac templates versions list <template>` lists the versions and
`oac templates retrieve <template> --version 1` reads one.

## Share

As a file, to another space or another installation:

```bash
oac templates export 'Weekly reports' -o weekly-reports.json
oac templates import weekly-reports.json
```

With every space of the installation, which only an [administrator](access.md) can do:

```bash
oac templates publish 'Weekly reports'
```

A published template is listed, read and used from every space, with `published: true`;
only an administrator changes or deletes it. `oac templates unpublish` takes it back. A
template of another space that is not published answers `404`.

## Use

```bash
oac templates use 'Weekly reports'
```

```text
Made from Weekly reports, version 1:
  skill        ticket-summary  skill_f68ba0989c4af735477b  (new)
  environment  reports  env_a24f8f6f41dbd100e7f2  (build envb_cbcdcf9c578c10e7175e is waiting)
  agent        reports  agent_69db41b1173435c85e7c

The agent needs REPORTS_TOKEN, REPORTS_APP_ID. Enter them with:
  oac agents connect reports
```

It makes, in the space of the caller:

1. the skills. One that is there with the same files is used as it is, one with other
   files gets a new version, one that is missing is created;
2. the environment, whose build starts if it has software;
3. the agent, on those skill versions and without a vault.

If any of it is refused, nothing is made. Two things can be asked for:

- `--name`, when the space already has an agent or an environment of that name. The new
  agent and environment both get it.
- `--model`, when the template's model is not connected here. The error lists the ones
  that are.

The template's fallback model is left out when it is not connected here or is the model
chosen with `--model`, and the command says so; `--fallback-model` names another one.

The agent and the environment record `template_id` and `template_version` in their
`metadata`. A later version of the template does not change them.

Then [enter the credentials](credentials.md#an-agents-credentials) and start a session:

```bash
oac agents connect reports
oac sessions run "Write the report for this week." --agent reports --environment reports
```

In the Console, **Use** on a template's page does the same, asks for a name or a model
only when one is needed, and shows what it made with **Connect** for the credentials.

## API

| | |
|---|---|
| `GET /v1/templates` | this space's templates and the published ones, without the skills' files |
| `POST /v1/templates` | a document, or `agent_id` and `environment_id` with the descriptive fields |
| `GET /v1/templates/{id}` | the template with `type`, `id`, `version`, `published`, `created_at`, `updated_at` before the document; `?version=N` reads an earlier one |
| `POST /v1/templates/{id}` | the fields to change; makes a new version |
| `DELETE /v1/templates/{id}` | removes it with its versions |
| `GET /v1/templates/{id}/versions` | newest first |
| `POST /v1/templates/{id}/use` | `{"name", "model", "fallback_model"}`, all optional; answers `skills`, `environment`, `agent`, `missing_credentials` and `build`, and `dropped_fallback_model` when the template's was left out |
| `POST /v1/templates/{id}/publish`, `/unpublish` | administrators |
