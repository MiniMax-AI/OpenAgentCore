# Credentials

A vault holds what an agent needs to sign in somewhere else. A session gets the vaults of
its agent and the ones named in its own `vault_ids`.

## What a vault holds

| Credential | Holds | Used by |
|---|---|---|
| `environment_variable` with `secret_value` | a secret, the hosts it may be sent to (`networking`) and where in a request it may stand (`injection_location`: `header`, `body`, or `bearer` alone) | commands in the sandbox |
| `environment_variable` with `value` | a value that is no secret, such as an app ID | commands in the sandbox |
| `static_bearer`, `mcp_oauth` | a token for one MCP server | the server, when the agent calls that MCP server |

```bash
oac vaults create -f display_name='Reports'
oac vaults credentials create vlt_18f3a6c9d0e2 -f auth.type=environment_variable \
  -f auth.secret_name=REPORTS_APP_ID -f auth.value=app_41c8
oac vaults credentials create vlt_18f3a6c9d0e2 -f auth.type=environment_variable \
  -f auth.secret_name=REPORTS_TOKEN -f auth.secret_value="$TOKEN" \
  -f auth.networking.type=limited -f auth.networking.allowed_hosts:='["api.example.com"]'
```

A secret is encrypted when it is stored and no request returns it. A plain value is shown
as it is. When two vaults of a session fill the same variable, the first vault wins.

## What reaches the sandbox

A plain value is an ordinary environment variable.

A secret never enters the sandbox. Its variable holds a placeholder, and the real value is
put in its place on the way out: in the headers and the body of HTTPS requests to the
secret's hosts, and nowhere else. A request to any other host carries the placeholder.

| Sandbox | How |
|---|---|
| `docker` | The server runs a proxy that only the sandbox network reaches. A sandbox with secrets gets `HTTPS_PROXY` and `HTTP_PROXY` with a password of its own, and trusts the installation's certificate authority, so the proxy can open requests to a secret's hosts. Connections to other hosts pass through unopened. The value is read at each request: a changed or archived credential applies from the next request, on a connection opened before the change too. |
| `microsandbox` | The microVM's own network does the same, for every program. The value is the one stored when the sandbox started. |
| `e2b` | The same proxy as `docker`, which the sandbox reaches at `OAC_EGRESS_PUBLIC_ADDR` (see [E2B](install.md#e2b)). Without that address, or in an environment with limited networking, a sandbox with secrets is refused when it starts. |

On `docker` and `e2b`:

- A program must use the proxy variables. `curl`, `git`, Python's `requests` and Go
  programs do. Node's own `fetch` does from Node 22.21, because the sandbox sets
  `NODE_USE_ENV_PROXY=1`; Node 22 prints a warning about that at every start.
- The certificate authority is in the system bundle and in `SSL_CERT_FILE`,
  `REQUESTS_CA_BUNDLE`, `CURL_CA_BUNDLE`, `GIT_SSL_CAINFO` and `NODE_EXTRA_CA_CERTS`. A
  program with a bundle of its own, or one that pins a certificate, fails on a secret's
  hosts.
- A secret's hosts are spoken to in HTTP/1.1. A placeholder in a request body larger than
  8 MiB, in a compressed body or in the URL is not replaced.
- The proxy connects to public addresses only, unless
  [told otherwise](deployment-modes.md#listeners).

What this does not protect against: a host on a secret's list that sends back what it was
sent, and a token such a host issues, which is real inside the sandbox. Sandboxes share one
Docker network; one sandbox is not protected from another that attacks that network.

A secret with `injection_location.bearer` stands only in `Authorization: Bearer <placeholder>`
of HTTPS requests to its hosts on port 443. Those hosts then refuse a request from the
sandbox with any other `Authorization`, so on them the sandbox has that identity and no other.
On `e2b` such a sandbox reaches nothing but the proxy, so no request goes around it; its
programs then reach the network only if they use the proxy variables. On `docker` a program
that ignores them goes around the proxy. `microsandbox` cannot keep a secret to one header
and refuses such a session.

In session events and command output a placeholder reads `[REDACTED_SECRET:NAME]`.

A tool that keeps its credentials in a config file of its own is signed in by the
environment's [setup script](install.md#an-environments-setup-script).

## An agent's credentials

An agent names its vaults and what it needs from them, never a value:

```bash
oac agents update agent_7c1f04be92aa -f vault_ids:='["vlt_18f3a6c9d0e2"]' -f credentials:='[
  {"name": "REPORTS_TOKEN", "secret": true, "allowed_hosts": ["api.example.com"]},
  {"name": "REPORTS_APP_ID"}]'
```

Every session of the agent gets those vaults, whoever starts it: the API, `oac`, an
automation, a Feishu bot. A session is refused when it is created if a named credential is
in none of its vaults; the error lists what is missing.

To enter what is missing:

```bash
oac agents connect reports
```

It takes the agent's name or id, prints a link and waits until the link is used. Whoever
opens the link, without signing in, sees the agent's name and one field for each missing
credential, and saves them into the agent's first vault; an agent without a vault gets
one. A secret is stored with the hosts the agent names. The link works once, for 30
minutes, and shows no stored value. In the Console an administrator gets the same link
from **Connect** on the agent's page.

## Audit

`oac vaults audit <vault>` lists what happened to a vault's credentials: `create`,
`update`, `archive`, `delete`, a connect link made or used (`connect_link`), and `deliver`
with the `session_id` each time a sandbox of that session was started with the credential.
No row holds a value.
