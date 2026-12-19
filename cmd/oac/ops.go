package main

// op is one command of the form `oac <resource> <action>`: one operation of the API.
type op struct {
	cmd    string // the words after oac
	method string
	path   string // under /v1; each {name} is an argument, in order
	about  string
	// query lists the query parameters, each a flag: "name" takes a value, "name?" is a
	// switch, "name*" may repeat.
	query []string
	// body is what the command sends: "json" built from --data and --field, "document" the
	// JSON file named as its argument, "file" one multipart request per path, "files" one
	// multipart request with every path.
	body string
	// kind is what comes back when it is not JSON: "sse" an event stream, "bytes" a
	// download, "document" a template without what the server says of it.
	kind    string
	example string // the flags of the example in the help
	account bool   // needs an account signed in, not an API key
	follow  bool   // answers with a build: --follow stays until the build ends
	link    bool   // answers with a connect link: prints its address and waits until it is used
	columns string // the columns of the table when the usual ones do not fit
	// named is what the first argument may be given by name in place of its id: "agent"
	// or "template".
	named string
	// refs are flags that take the name or id of something in the space, sent as
	// <flag>_id; set are body fields with a flag of their own.
	refs, set []string
	next      bool // answers with what a template made: says what to run next
	// merge is for an update whose server replaces a nested object whole: a --field that
	// reaches into one (config.setup=...) is applied to the object as it is saved.
	merge bool
}

// Lists of agents, environments, sessions, threads, automations, runs and builds are one
// page of at most limit items, and the server gives no cursor for more.
var (
	paged    = []string{"limit", "page"}
	archived = []string{"limit", "page", "include_archived?"}
	onePage  = []string{"limit", "include_archived?"}
	events   = []string{"limit", "page", "order", "after_seq", "types*", "created_at[gt]", "created_at[gte]", "created_at[lt]", "created_at[lte]"}
)

// ops is every resource command. TestEveryRouteHasACommand holds it against the routes
// the server serves.
var ops = []op{
	{cmd: "agents list", method: "GET", path: "/agents", about: "List agents, the latest version of each", query: onePage},
	{cmd: "agents create", method: "POST", path: "/agents", about: "Create an agent", body: "json", set: []string{"model", "fallback_model"},
		example: `-f name=helper --model fast --fallback-model backup -f system='You are terse.'`},
	{cmd: "agents retrieve", method: "GET", path: "/agents/{agent_id}", about: "Get an agent", query: []string{"version"}},
	{cmd: "agents update", method: "POST", path: "/agents/{agent_id}", about: "Change an agent, which makes a new version", body: "json", merge: true, set: []string{"model", "fallback_model"},
		example: `-f system='You are thorough.'`},
	{cmd: "agents archive", method: "POST", path: "/agents/{agent_id}/archive", about: "Archive an agent: no new sessions, running ones go on"},
	{cmd: "agents versions list", method: "GET", path: "/agents/{agent_id}/versions", about: "List the versions of an agent, newest first", query: paged},
	{cmd: "agents connect", method: "POST", path: "/agents/{agent_id}/connect", about: "Make a link for entering the credentials an agent still needs, and wait until it is used", link: true, named: "agent"},
	{cmd: "agents connect retrieve", method: "GET", path: "/agents/{agent_id}/connect/{connect_id}", about: "See whether a connect link has been used", columns: "id,status,expires_at,used_at"},

	{cmd: "environments list", method: "GET", path: "/environments", about: "List environments", query: onePage},
	{cmd: "environments create", method: "POST", path: "/environments", about: "Create an environment", body: "json",
		example: `-f name=python -f config:='{"type":"cloud"}'`},
	{cmd: "environments retrieve", method: "GET", path: "/environments/{environment_id}", about: "Get an environment"},
	{cmd: "environments update", method: "POST", path: "/environments/{environment_id}", about: "Change an environment", body: "json", merge: true,
		example: `-f description='Python 3.12'`},
	{cmd: "environments delete", method: "DELETE", path: "/environments/{environment_id}", about: "Delete an environment that no session uses"},
	{cmd: "environments archive", method: "POST", path: "/environments/{environment_id}/archive", about: "Archive an environment"},
	{cmd: "environments builds list", method: "GET", path: "/environments/{environment_id}/builds", about: "List an environment's builds, newest first", query: []string{"limit"}},
	{cmd: "environments builds create", method: "POST", path: "/environments/{environment_id}/builds", about: "Build the environment's software as it is saved", follow: true},
	{cmd: "environments builds retrieve", method: "GET", path: "/environments/{environment_id}/builds/{build_id}", about: "Get a build"},
	{cmd: "environments builds status", method: "GET", path: "/environments/{environment_id}/builds/{build_id}/status", about: "Get a build's status"},
	{cmd: "environments builds logs", method: "GET", path: "/environments/{environment_id}/builds/{build_id}/logs", about: "Get a build's log", follow: true},
	{cmd: "environments builds activate", method: "POST", path: "/environments/{environment_id}/builds/{build_id}/activate", about: "Make an earlier ready build the one new sessions start from"},

	{cmd: "sessions list", method: "GET", path: "/sessions", about: "List sessions, newest first",
		query: []string{"limit", "include_archived?", "memory_store_id", "parent_session_id"}},
	{cmd: "sessions create", method: "POST", path: "/sessions", about: "Create a session", body: "json",
		example: `-f agent=agent_7c1f04be92aa -f environment_id=env_52d1c0a9e3b7`},
	{cmd: "sessions retrieve", method: "GET", path: "/sessions/{session_id}", about: "Get a session"},
	{cmd: "sessions update", method: "POST", path: "/sessions/{session_id}", about: "Change a session's title, metadata or budget", body: "json",
		example: `-f title='Weekly report'`},
	{cmd: "sessions delete", method: "DELETE", path: "/sessions/{session_id}", about: "Delete a session with its events and files"},
	{cmd: "sessions archive", method: "POST", path: "/sessions/{session_id}/archive", about: "Archive a session, which ends it"},
	{cmd: "sessions events list", method: "GET", path: "/sessions/{session_id}/events", about: "List a session's events", query: events,
		columns: "id,type,processed_at", example: `--types agent.message --all`},
	{cmd: "sessions events send", method: "POST", path: "/sessions/{session_id}/events", about: "Send events: a message, an interrupt, the answer to a tool call", body: "json", columns: "id,type,processed_at",
		example: `-d '{"events":[{"type":"user.tool_confirmation","tool_use_id":"sevt_12","result":"allow"}]}'`},
	{cmd: "sessions events stream", method: "GET", path: "/sessions/{session_id}/events/stream", about: "Follow a session's events, one JSON object per line", kind: "sse",
		query: []string{"after_seq", "event_deltas*"}},
	{cmd: "sessions resources list", method: "GET", path: "/sessions/{session_id}/resources", about: "List what is mounted into a session", query: paged, columns: "id,type,mount_path,created_at"},
	{cmd: "sessions resources add", method: "POST", path: "/sessions/{session_id}/resources", about: "Mount a file into a session", body: "json",
		example: `-f type=file -f file_id=file_c2b7e9140a6f -f mount_path=/mnt/session/uploads/report.pdf`},
	{cmd: "sessions resources retrieve", method: "GET", path: "/sessions/{session_id}/resources/{resource_id}", about: "Get a mounted resource"},
	{cmd: "sessions resources delete", method: "DELETE", path: "/sessions/{session_id}/resources/{resource_id}", about: "Unmount a resource"},
	{cmd: "sessions threads list", method: "GET", path: "/sessions/{session_id}/threads", about: "List a session's threads: the main one and each sub-agent's", query: []string{"limit"}},
	{cmd: "sessions threads retrieve", method: "GET", path: "/sessions/{session_id}/threads/{thread_id}", about: "Get a thread"},
	{cmd: "sessions threads archive", method: "POST", path: "/sessions/{session_id}/threads/{thread_id}/archive", about: "Archive a thread, which ends it"},
	{cmd: "sessions threads events list", method: "GET", path: "/sessions/{session_id}/threads/{thread_id}/events", about: "List a thread's events", query: events,
		columns: "id,type,processed_at"},
	{cmd: "sessions threads events stream", method: "GET", path: "/sessions/{session_id}/threads/{thread_id}/stream", about: "Follow a thread's events, one JSON object per line", kind: "sse",
		query: []string{"after_seq", "event_deltas*"}},
	{cmd: "sessions outcomes list", method: "GET", path: "/sessions/{session_id}/outcomes", about: "List a session's outcomes and how each was graded"},
	{cmd: "sessions outcomes retrieve", method: "GET", path: "/sessions/{session_id}/outcomes/{outcome_id}", about: "Get an outcome"},
	{cmd: "sessions trace", method: "GET", path: "/sessions/{session_id}/trace", about: "Get a session's trace: its turns, model calls and tool calls with their times", query: []string{"limit"}},

	{cmd: "skills list", method: "GET", path: "/skills", about: "List skills", query: []string{"limit", "page", "source"}},
	{cmd: "skills create", method: "POST", path: "/skills", about: "Upload a skill: a directory with SKILL.md at its top", body: "files",
		example: `./deploy-check --form display_name='Deploy check'`},
	{cmd: "skills retrieve", method: "GET", path: "/skills/{skill_id}", about: "Get a skill"},
	{cmd: "skills delete", method: "DELETE", path: "/skills/{skill_id}", about: "Delete a skill"},
	{cmd: "skills versions list", method: "GET", path: "/skills/{skill_id}/versions", about: "List a skill's versions", query: paged},
	{cmd: "skills versions create", method: "POST", path: "/skills/{skill_id}/versions", about: "Upload a new version of a skill", body: "files",
		example: `./deploy-check`},
	{cmd: "skills versions retrieve", method: "GET", path: "/skills/{skill_id}/versions/{version}", about: "Get a version of a skill"},
	{cmd: "skills versions delete", method: "DELETE", path: "/skills/{skill_id}/versions/{version}", about: "Delete a version of a skill"},
	{cmd: "skills versions download", method: "GET", path: "/skills/{skill_id}/versions/{version}/content", about: "Download a version of a skill as a zip", kind: "bytes"},

	{cmd: "files list", method: "GET", path: "/files", about: "List files", query: []string{"limit", "page", "ids*", "scope_id"}},
	{cmd: "files upload", method: "POST", path: "/files", about: "Upload files", body: "file",
		example: `report.pdf --form expires_in_seconds=86400`},
	{cmd: "files retrieve-metadata", method: "GET", path: "/files/{file_id}", about: "Get a file's name, size and type"},
	{cmd: "files delete", method: "DELETE", path: "/files/{file_id}", about: "Delete a file"},
	{cmd: "files download", method: "GET", path: "/files/{file_id}/content", about: "Download a file", kind: "bytes"},

	{cmd: "vaults list", method: "GET", path: "/vaults", about: "List vaults", query: archived},
	{cmd: "vaults create", method: "POST", path: "/vaults", about: "Create a vault", body: "json",
		example: `-f display_name='Team secrets'`},
	{cmd: "vaults retrieve", method: "GET", path: "/vaults/{vault_id}", about: "Get a vault"},
	{cmd: "vaults update", method: "POST", path: "/vaults/{vault_id}", about: "Change a vault", body: "json",
		example: `-f display_name='Team secrets'`},
	{cmd: "vaults delete", method: "DELETE", path: "/vaults/{vault_id}", about: "Delete a vault and its credentials"},
	{cmd: "vaults archive", method: "POST", path: "/vaults/{vault_id}/archive", about: "Archive a vault"},
	{cmd: "vaults audit", method: "GET", path: "/vaults/{vault_id}/audit", about: "List who used or changed a vault's credentials", query: []string{"limit"},
		columns: "action,status,credential_id,session_id,detail,created_at"},
	{cmd: "vaults credentials list", method: "GET", path: "/vaults/{vault_id}/credentials", about: "List a vault's credentials, without their secrets", query: archived},
	{cmd: "vaults credentials create", method: "POST", path: "/vaults/{vault_id}/credentials", about: "Add a credential to a vault", body: "json",
		example: `-f auth.type=static_bearer -f auth.mcp_server_url=https://mcp.example.com/mcp -f auth.token="$TOKEN"`},
	{cmd: "vaults credentials retrieve", method: "GET", path: "/vaults/{vault_id}/credentials/{credential_id}", about: "Get a credential, without its secret"},
	{cmd: "vaults credentials update", method: "POST", path: "/vaults/{vault_id}/credentials/{credential_id}", about: "Change a credential", body: "json",
		example: `-f display_name='GitHub token'`},
	{cmd: "vaults credentials delete", method: "DELETE", path: "/vaults/{vault_id}/credentials/{credential_id}", about: "Delete a credential"},
	{cmd: "vaults credentials archive", method: "POST", path: "/vaults/{vault_id}/credentials/{credential_id}/archive", about: "Archive a credential"},
	{cmd: "vaults credentials refresh", method: "POST", path: "/vaults/{vault_id}/credentials/{credential_id}/refresh", about: "Get an MCP OAuth credential a fresh token now"},
	{cmd: "vaults credentials mcp-oauth-validate", method: "POST", path: "/vaults/{vault_id}/credentials/{credential_id}/mcp_oauth_validate", about: "Check an MCP OAuth credential against its server"},
	{cmd: "vaults credentials connect", method: "POST", path: "/vaults/{vault_id}/credentials/oauth/connect", about: "Start an MCP OAuth connection; the answer holds the address to open", body: "json",
		example: `-f mcp_server_url=https://mcp.example.com/mcp`},
	{cmd: "vaults oauth-clients list", method: "GET", path: "/vaults/{vault_id}/oauth/clients", about: "List the space's own OAuth clients for MCP servers", columns: "id,server_origin,client_id,created_at"},
	{cmd: "vaults oauth-clients upsert", method: "POST", path: "/vaults/{vault_id}/oauth/clients", about: "Register the space's own OAuth client for an MCP server", body: "json",
		example: `-f server_origin=https://mcp.example.com -f client_id=abc -f client_secret="$SECRET"`},
	{cmd: "vaults oauth-clients delete", method: "DELETE", path: "/vaults/{vault_id}/oauth/clients/{client_id}", about: "Remove one of the space's own OAuth clients"},

	{cmd: "memory-stores list", method: "GET", path: "/memory_stores", about: "List memory stores",
		query: []string{"limit", "page", "include_archived?", "created_at[gte]", "created_at[lte]"}},
	{cmd: "memory-stores create", method: "POST", path: "/memory_stores", about: "Create a memory store", body: "json",
		example: `-f name='Team notes' -f description='What the team agreed on'`},
	{cmd: "memory-stores retrieve", method: "GET", path: "/memory_stores/{memory_store_id}", about: "Get a memory store"},
	{cmd: "memory-stores update", method: "POST", path: "/memory_stores/{memory_store_id}", about: "Change a memory store", body: "json",
		example: `-f description='What the team agreed on'`},
	{cmd: "memory-stores delete", method: "DELETE", path: "/memory_stores/{memory_store_id}", about: "Delete a memory store and its memories"},
	{cmd: "memory-stores archive", method: "POST", path: "/memory_stores/{memory_store_id}/archive", about: "Archive a memory store"},
	{cmd: "memory-stores memories list", method: "GET", path: "/memory_stores/{memory_store_id}/memories", about: "List the memories under a path",
		query: []string{"limit", "page", "view", "path_prefix", "depth"}, columns: "id,path,updated_at"},
	{cmd: "memory-stores memories create", method: "POST", path: "/memory_stores/{memory_store_id}/memories", about: "Write a memory", body: "json", query: []string{"view"},
		example: `-f path=/rules.md -f content='Deploy on Tuesdays.'`},
	{cmd: "memory-stores memories retrieve", method: "GET", path: "/memory_stores/{memory_store_id}/memories/{memory_id}", about: "Get a memory", query: []string{"view"}},
	{cmd: "memory-stores memories update", method: "POST", path: "/memory_stores/{memory_store_id}/memories/{memory_id}", about: "Change a memory's content or path", body: "json", query: []string{"view"},
		example: `-f content='Deploy on Wednesdays.'`},
	{cmd: "memory-stores memories delete", method: "DELETE", path: "/memory_stores/{memory_store_id}/memories/{memory_id}", about: "Delete a memory", query: []string{"expected_content_sha256"}},
	{cmd: "memory-stores memory-versions list", method: "GET", path: "/memory_stores/{memory_store_id}/memory_versions", about: "List the changes made to a store's memories",
		query:   []string{"limit", "page", "view", "created_at[gte]", "created_at[lte]", "memory_id", "operation", "session_id", "api_key_id", "service_account_id"},
		columns: "id,operation,path,created_at"},
	{cmd: "memory-stores memory-versions retrieve", method: "GET", path: "/memory_stores/{memory_store_id}/memory_versions/{memory_version_id}", about: "Get one change", query: []string{"view"}},
	{cmd: "memory-stores memory-versions redact", method: "POST", path: "/memory_stores/{memory_store_id}/memory_versions/{memory_version_id}/redact", about: "Erase the content of one change and keep its record"},

	{cmd: "models list", method: "GET", path: "/models", about: "List the models an agent can name", query: []string{"limit", "after_id", "before_id"}},
	{cmd: "models retrieve", method: "GET", path: "/models/{model_id}", about: "Get a model"},

	{cmd: "harnesses list", method: "GET", path: "/harnesses", about: "List the installed harnesses; an administrator also sees the ones that cannot run, and why", columns: "id,version,default,status,reason"},

	{cmd: "model-configs list", method: "GET", path: "/model_configs", about: "List the connected models; an administrator also sees where each points", columns: "model_alias,provider_type,upstream_model,base_url,enabled"},
	{cmd: "model-configs create", method: "POST", path: "/model_configs", about: "Connect a model (administrators)", body: "json",
		example: `-f model_alias=fast -f provider_type=openai-completions -f upstream_model=qwen-large -f base_url=http://10.0.0.5:8000/v1`},
	{cmd: "model-configs discover", method: "POST", path: "/model_configs/discover", about: "List the models an endpoint serves, with what is known of each (administrators)", body: "json", columns: "id,catalog_model",
		example: `-f provider_type=openai-completions -f base_url=http://10.0.0.5:8000/v1`},
	{cmd: "model-configs retrieve", method: "GET", path: "/model_configs/{model_config_id}", about: "Get a connected model"},
	{cmd: "model-configs update", method: "POST", path: "/model_configs/{model_config_id}", about: "Change a connected model, or state which catalog model it is and what it can do (administrators)", body: "json",
		example: `-f catalog_model=alibaba/qwen4-35b-a3b -f info.limit.context:=262144 -f info.tool_call:=true`},
	{cmd: "model-configs delete", method: "DELETE", path: "/model_configs/{model_config_id}", about: "Disconnect a model (administrators)"},
	{cmd: "model-configs refresh", method: "POST", path: "/model_configs/{model_config_id}/refresh", about: "Read a model's limits and prices again from its endpoint and the catalog (administrators)"},
	{cmd: "model-catalog search", method: "GET", path: "/model_catalog", about: "Find a model in the public catalog by words of its name or id (administrators)", query: []string{"q"}, columns: "id,name"},

	{cmd: "templates list", method: "GET", path: "/templates", about: "List templates: the space's own and the published ones", query: paged, columns: "id,name,version,published,updated_at"},
	{cmd: "templates create", method: "POST", path: "/templates", about: "Save an agent, an environment, or both as a template", body: "json", refs: []string{"agent", "environment"},
		example: `-f name='Weekly reports' --agent reports --environment reports`},
	{cmd: "templates import", method: "POST", path: "/templates", about: "Save a template from an exported file", body: "document",
		example: `reports.json`},
	{cmd: "templates retrieve", method: "GET", path: "/templates/{template_id}", about: "Get a template", query: []string{"version"}, named: "template"},
	{cmd: "templates export", method: "GET", path: "/templates/{template_id}", about: "Write a template as a file another space or installation can import", query: []string{"version"}, kind: "document", named: "template"},
	{cmd: "templates update", method: "POST", path: "/templates/{template_id}", about: "Change a template, which makes a new version", body: "json", refs: []string{"agent", "environment"}, named: "template",
		example: `--agent reports`},
	{cmd: "templates delete", method: "DELETE", path: "/templates/{template_id}", about: "Delete a template; what was made from it stays", named: "template"},
	{cmd: "templates versions list", method: "GET", path: "/templates/{template_id}/versions", about: "List the versions of a template, newest first", query: paged, named: "template", columns: "id,name,version,updated_at"},
	{cmd: "templates use", method: "POST", path: "/templates/{template_id}/use", about: "Make the template's skills, environment and agent in this space", body: "json", set: []string{"name", "model", "fallback_model"}, named: "template", next: true,
		example: `--name reports`},
	{cmd: "templates publish", method: "POST", path: "/templates/{template_id}/publish", about: "Show a template to every space (administrators)", named: "template"},
	{cmd: "templates unpublish", method: "POST", path: "/templates/{template_id}/unpublish", about: "Show a template to its own space only again (administrators)", named: "template"},

	{cmd: "usage segments list", method: "GET", path: "/usage/segments", about: "List usage: tokens and active time per stretch of a session",
		query: []string{"limit", "page", "start", "end", "session_id"}, columns: "session_id,input_tokens,output_tokens,started_at,ended_at",
		example: `--start 2026-12-01T00:00:00Z --end 2026-12-31T00:00:00Z`},

	{cmd: "webhook-endpoints list", method: "GET", path: "/webhook_endpoints", about: "List webhook endpoints", query: paged},
	{cmd: "webhook-endpoints create", method: "POST", path: "/webhook_endpoints", about: "Create a webhook endpoint; the answer shows its signing secret once", body: "json",
		example: `-f url=https://example.com/hook -f event_types:='["session.status_idled"]'`},
	{cmd: "webhook-endpoints retrieve", method: "GET", path: "/webhook_endpoints/{webhook_endpoint_id}", about: "Get a webhook endpoint"},
	{cmd: "webhook-endpoints update", method: "PATCH", path: "/webhook_endpoints/{webhook_endpoint_id}", about: "Change a webhook endpoint, or enable it again", body: "json",
		example: `-f status=disabled`},
	{cmd: "webhook-endpoints delete", method: "DELETE", path: "/webhook_endpoints/{webhook_endpoint_id}", about: "Delete a webhook endpoint"},

	{cmd: "automations list", method: "GET", path: "/automations", about: "List automations", query: []string{"limit", "include_archived?"}},
	{cmd: "automations create", method: "POST", path: "/automations", about: "Create an automation: a session started on a schedule or by a webhook", body: "json",
		example: `-f name=nightly -f session_params.agent=agent_7c1f04be92aa -f session_params.environment_id=env_52d1c0a9e3b7 -f initial_message:='{"type":"user.message","content":[{"type":"text","text":"Summarise yesterday."}]}' -f schedule_cron='0 3 * * *'`},
	{cmd: "automations preview-schedule", method: "POST", path: "/automations/preview-schedule", about: "Show when a schedule fires next", body: "json",
		example: `-f schedule_cron='0 9 * * 1' -f schedule_timezone=Asia/Shanghai`},
	{cmd: "automations retrieve", method: "GET", path: "/automations/{automation_id}", about: "Get an automation"},
	{cmd: "automations update", method: "POST", path: "/automations/{automation_id}", about: "Change an automation", body: "json",
		example: `-f schedule_cron='0 9 * * 1'`},
	{cmd: "automations delete", method: "DELETE", path: "/automations/{automation_id}", about: "Delete an automation and its run history"},
	{cmd: "automations pause", method: "POST", path: "/automations/{automation_id}/pause", about: "Pause an automation"},
	{cmd: "automations resume", method: "POST", path: "/automations/{automation_id}/resume", about: "Resume a paused automation"},
	{cmd: "automations archive", method: "POST", path: "/automations/{automation_id}/archive", about: "Archive an automation"},
	{cmd: "automations run", method: "POST", path: "/automations/{automation_id}/run", about: "Start a run now"},
	{cmd: "automations runs list", method: "GET", path: "/automations/{automation_id}/runs", about: "List an automation's runs, newest first", query: []string{"limit"}},
	{cmd: "automations runs retrieve", method: "GET", path: "/automations/{automation_id}/runs/{run_id}", about: "Get a run"},

	{cmd: "console auth me", method: "GET", path: "/console/auth/me", about: "Who is signed in, and the spaces they are in"},
	{cmd: "console groups list", method: "GET", path: "/console/workspaces", about: "List every space with its size and use (administrators)", account: true, columns: "group_id,group_name,agents,sessions,last_active_at"},
	{cmd: "console groups create", method: "POST", path: "/console/groups", about: "Create a space; with_key also makes its first API key", body: "json", account: true,
		example: `-f name='Data team' -f with_key:=true`},
	{cmd: "console groups retrieve", method: "GET", path: "/console/groups/{group_id}", about: "Get a space", account: true},
	{cmd: "console groups update", method: "PATCH", path: "/console/groups/{group_id}", about: "Rename a space", body: "json", account: true,
		example: `-f name='Data team'`},
	{cmd: "console groups delete", method: "DELETE", path: "/console/groups/{group_id}", about: "Delete a space that holds no agent, session or automation", account: true},
	{cmd: "console groups members list", method: "GET", path: "/console/groups/{group_id}/members", about: "List a space's members", account: true, columns: "user_id,email,role,created_at"},
	{cmd: "console groups members add", method: "POST", path: "/console/groups/{group_id}/members", about: "Add an account to a space", body: "json", account: true,
		example: `-f email=you@example.com -f role=member`},
	{cmd: "console groups members update", method: "PATCH", path: "/console/groups/{group_id}/members/{user_id}", about: "Change a member's role: owner, admin or member", body: "json", account: true,
		example: `-f role=admin`},
	{cmd: "console groups members remove", method: "DELETE", path: "/console/groups/{group_id}/members/{user_id}", about: "Remove a member from a space", account: true},
	{cmd: "console api-keys list", method: "GET", path: "/console/api_keys", about: "List the API keys of the current space", account: true, columns: "key_id,name,key_prefix,created_at,expires_at,revoked_at"},
	{cmd: "console api-keys create", method: "POST", path: "/console/api_keys", about: "Create an API key for the current space; the answer shows it once", body: "json", account: true,
		example: `-f name=ci`},
	{cmd: "console api-keys revoke", method: "DELETE", path: "/console/api_keys/{api_key_id}", about: "Revoke an API key", account: true},
}

// notExposed gives the routes that have no resource command, by method and path prefix,
// and why.
var notExposed = []struct{ method, path, why string }{
	{"POST", "/console/auth/login", "`oac login` signs in and keeps the token off the screen"},
	{"POST", "/console/auth/logout", "`oac logout`"},
	{"GET", "/console/bootstrap", "what the Console page needs before anyone has signed in"},
	{"POST", "/console/signup", "accounts are created in the Console"},
	{"GET", "/console/sandbox", "the Console's notice of which sandbox the installation runs"},
	{"*", "/cluster", "the installation's own view, in the Console"},
	{"*", "/edge_dispatchers", "set up once per remote host, in the Console"},
	{"*", "/channels", "used by channel plugins, not by people"},
	{"*", "/plugins", "a plugin brings its own commands, as `oac feishu` does"},
	{"GET", "/webhooks", "the Console's list of pending deliveries"},
	{"GET", "/sessions/{session_id}/threads/{thread_id}/events/stream", "the same stream as .../threads/{thread_id}/stream"},
	{"POST", "/vaults/{vault_id}/credentials:connect", "the same as .../credentials/oauth/connect"},
}
