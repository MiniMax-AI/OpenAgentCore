# Who can do what

One Console serves two kinds of people: the administrators who run the installation, and
the users who build and use agents on it.

## Administrators

The first account created on an installation is its administrator. The space that
account starts in is the admin space: every account that is a member of it is an
administrator, and so is every API key created in it.

An administrator sees the whole installation: the cluster, edge dispatchers, models and
spaces. Only an administrator can connect a model, create, rename or delete a
space, add or remove a member or change their role, or create and revoke API keys.

Models are connected once, under **Model Configs**, and every space uses them by name.
A model config also holds what is known of the model: its context window, what it can do
and its prices. The server reads these from the model's endpoint and a public catalog, and
the administrator can set any of them. A cost budget needs a model with a price. See
[Model info](./contracts.md#model-info).

To add an administrator, set `OAC_ALLOW_SIGNUP=true` in `.env` and run `oac apply`, let
them create an account, then add their email under **Account & Keys** while you are in the
admin space. Set `OAC_ALLOW_SIGNUP` back afterwards.

## Give someone access

1. Open **Spaces** in the Console and enter a name: the person or the team.
2. Click **New space**. The page shows the space's API key once.
3. Send them the Console address and the key.

A space is for one person or one team. Everyone who holds its key shares what is in
it. For another key, or to revoke one, switch into the space from **Spaces** and
open **Account & Keys**.

## Users

A user's identity is the API key of their space. The same key

- signs in to the Console, under **API Key** on the sign-in page,
- calls the API, in the `x-api-key` header,
- logs `oac` in: `echo "$KEY" | oac login --api-url http://localhost:8080 --with-api-key`.

A user creates and changes things, and sends messages, through the API, `oac` or a plugin.
The Console shows them what their space holds: its agents, environments, skills, files,
vaults, memory stores, sessions, webhook endpoints and automations, and its traces and
usage. There a user can

- look: every list, session timelines, traces, usage, memory contents, build logs and run
  history, and download files and skills. The name of an agent, an environment, an
  automation, a vault or a credential opens its settings, as does the title of an open
  memory store: the administrator's form with every field disabled. Secrets are never shown;
- stop: interrupt a running session, pause or resume an automation, disable or re-enable a
  webhook endpoint, allow or deny a tool call that waits for confirmation;
- remove: archive or delete.

The Console gives a user no form to create or change anything. That is a rule of the
Console only: the API accepts the same key for all of it.

A user chooses a model by name and sees what is known of it, but neither its address nor
its key. The cluster, edge
dispatchers, model configs and other spaces are not in their Console, and the API
answers `403` for them.

## What an administrator sees of a space

**Spaces** lists every space with its number of agents and sessions, its last
activity, its tokens and its active time, and none of its content. To look inside one, an
administrator switches into it; the sidebar says so until they switch back. Switched in,
an administrator has every form, as in their own space.

## Other auth providers

With `auth.use: static-key` or `auth.use: http` in the config file there are no accounts
and no admin space. Every caller the provider lets in is treated as an administrator,
and each group keeps its own model configs.
