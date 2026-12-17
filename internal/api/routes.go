package api

import "strings"

// Route is one operation of the API: a method and a path under /v1. A segment in braces
// stands for any one value.
type Route struct {
	Method string
	Path   string
	// Also lists further methods that do the same as Method.
	Also []string
}

// On /v1 an update takes any of these; on /cma/v1 the handler still allows POST only.
var updateAlso = []string{"PATCH", "PUT"}

// routes is every operation served under /v1 and /cma/v1 with a caller's credential,
// Console routes included. A request that matches none of them is answered before any
// handler runs, so a handler is reachable only once its route is listed here. cmd/oac
// reads the list to check that each route has a command or a stated reason to have none.
//
// Not in the list, because they take no caller credential: /v1/work/ (a work token),
// /v1/hooks/ and /v1/connect/ (a secret in the URL) and /v1/oauth/callback (a browser
// redirect).
var routes = []Route{
	{Method: "GET", Path: "/agents"},
	{Method: "POST", Path: "/agents"},
	{Method: "GET", Path: "/agents/{agent_id}"},
	{Method: "POST", Path: "/agents/{agent_id}", Also: updateAlso},
	{Method: "POST", Path: "/agents/{agent_id}/archive"},
	{Method: "GET", Path: "/agents/{agent_id}/versions"},
	{Method: "POST", Path: "/agents/{agent_id}/connect"},
	{Method: "GET", Path: "/agents/{agent_id}/connect/{connect_id}"},

	{Method: "GET", Path: "/environments"},
	{Method: "POST", Path: "/environments"},
	{Method: "GET", Path: "/environments/{environment_id}"},
	{Method: "POST", Path: "/environments/{environment_id}", Also: updateAlso},
	{Method: "DELETE", Path: "/environments/{environment_id}"},
	{Method: "POST", Path: "/environments/{environment_id}/archive"},
	{Method: "GET", Path: "/environments/{environment_id}/builds"},
	{Method: "POST", Path: "/environments/{environment_id}/builds"},
	{Method: "GET", Path: "/environments/{environment_id}/builds/{build_id}"},
	{Method: "GET", Path: "/environments/{environment_id}/builds/{build_id}/status"},
	{Method: "GET", Path: "/environments/{environment_id}/builds/{build_id}/logs"},
	{Method: "POST", Path: "/environments/{environment_id}/builds/{build_id}/activate"},

	{Method: "GET", Path: "/sessions"},
	{Method: "POST", Path: "/sessions"},
	{Method: "GET", Path: "/sessions/{session_id}"},
	{Method: "POST", Path: "/sessions/{session_id}", Also: updateAlso},
	{Method: "DELETE", Path: "/sessions/{session_id}"},
	{Method: "POST", Path: "/sessions/{session_id}/archive"},
	{Method: "GET", Path: "/sessions/{session_id}/events"},
	{Method: "POST", Path: "/sessions/{session_id}/events"},
	{Method: "GET", Path: "/sessions/{session_id}/events/stream"},
	{Method: "GET", Path: "/sessions/{session_id}/resources"},
	{Method: "POST", Path: "/sessions/{session_id}/resources"},
	{Method: "GET", Path: "/sessions/{session_id}/resources/{resource_id}"},
	{Method: "DELETE", Path: "/sessions/{session_id}/resources/{resource_id}"},
	{Method: "GET", Path: "/sessions/{session_id}/threads"},
	{Method: "GET", Path: "/sessions/{session_id}/threads/{thread_id}"},
	{Method: "POST", Path: "/sessions/{session_id}/threads/{thread_id}/archive"},
	{Method: "GET", Path: "/sessions/{session_id}/threads/{thread_id}/events"},
	{Method: "GET", Path: "/sessions/{session_id}/threads/{thread_id}/events/stream"},
	{Method: "GET", Path: "/sessions/{session_id}/threads/{thread_id}/stream"},
	{Method: "GET", Path: "/sessions/{session_id}/outcomes"},
	{Method: "GET", Path: "/sessions/{session_id}/outcomes/{outcome_id}"},
	{Method: "GET", Path: "/sessions/{session_id}/trace"},

	{Method: "GET", Path: "/skills"},
	{Method: "POST", Path: "/skills"},
	{Method: "GET", Path: "/skills/{skill_id}"},
	{Method: "DELETE", Path: "/skills/{skill_id}"},
	{Method: "GET", Path: "/skills/{skill_id}/versions"},
	{Method: "POST", Path: "/skills/{skill_id}/versions"},
	{Method: "GET", Path: "/skills/{skill_id}/versions/{version}"},
	{Method: "DELETE", Path: "/skills/{skill_id}/versions/{version}"},
	{Method: "GET", Path: "/skills/{skill_id}/versions/{version}/content"},

	{Method: "GET", Path: "/files"},
	{Method: "POST", Path: "/files"},
	{Method: "GET", Path: "/files/{file_id}"},
	{Method: "DELETE", Path: "/files/{file_id}"},
	{Method: "GET", Path: "/files/{file_id}/content"},

	{Method: "GET", Path: "/vaults"},
	{Method: "POST", Path: "/vaults"},
	{Method: "GET", Path: "/vaults/{vault_id}"},
	{Method: "POST", Path: "/vaults/{vault_id}", Also: updateAlso},
	{Method: "DELETE", Path: "/vaults/{vault_id}"},
	{Method: "POST", Path: "/vaults/{vault_id}/archive"},
	{Method: "GET", Path: "/vaults/{vault_id}/audit"},
	{Method: "GET", Path: "/vaults/{vault_id}/credentials"},
	{Method: "POST", Path: "/vaults/{vault_id}/credentials"},
	{Method: "GET", Path: "/vaults/{vault_id}/credentials/{credential_id}"},
	{Method: "POST", Path: "/vaults/{vault_id}/credentials/{credential_id}", Also: updateAlso},
	{Method: "DELETE", Path: "/vaults/{vault_id}/credentials/{credential_id}"},
	{Method: "POST", Path: "/vaults/{vault_id}/credentials/{credential_id}/archive"},
	{Method: "POST", Path: "/vaults/{vault_id}/credentials/{credential_id}/refresh"},
	{Method: "POST", Path: "/vaults/{vault_id}/credentials/{credential_id}/mcp_oauth_validate"},
	{Method: "POST", Path: "/vaults/{vault_id}/credentials/oauth/connect"},
	{Method: "POST", Path: "/vaults/{vault_id}/credentials:connect"},
	{Method: "GET", Path: "/vaults/{vault_id}/oauth/clients"},
	{Method: "POST", Path: "/vaults/{vault_id}/oauth/clients"},
	{Method: "DELETE", Path: "/vaults/{vault_id}/oauth/clients/{client_id}"},

	{Method: "GET", Path: "/memory_stores"},
	{Method: "POST", Path: "/memory_stores"},
	{Method: "GET", Path: "/memory_stores/{memory_store_id}"},
	{Method: "POST", Path: "/memory_stores/{memory_store_id}"},
	{Method: "DELETE", Path: "/memory_stores/{memory_store_id}"},
	{Method: "POST", Path: "/memory_stores/{memory_store_id}/archive"},
	{Method: "GET", Path: "/memory_stores/{memory_store_id}/memories"},
	{Method: "POST", Path: "/memory_stores/{memory_store_id}/memories"},
	{Method: "GET", Path: "/memory_stores/{memory_store_id}/memories/{memory_id}"},
	{Method: "POST", Path: "/memory_stores/{memory_store_id}/memories/{memory_id}"},
	{Method: "DELETE", Path: "/memory_stores/{memory_store_id}/memories/{memory_id}"},
	{Method: "GET", Path: "/memory_stores/{memory_store_id}/memory_versions"},
	{Method: "GET", Path: "/memory_stores/{memory_store_id}/memory_versions/{memory_version_id}"},
	{Method: "POST", Path: "/memory_stores/{memory_store_id}/memory_versions/{memory_version_id}/redact"},

	{Method: "GET", Path: "/models"},
	{Method: "GET", Path: "/models/{model_id}"},
	{Method: "GET", Path: "/model_configs"},
	{Method: "POST", Path: "/model_configs"},
	{Method: "POST", Path: "/model_configs/discover"},
	{Method: "GET", Path: "/model_configs/{model_config_id}"},
	{Method: "POST", Path: "/model_configs/{model_config_id}", Also: updateAlso},
	{Method: "DELETE", Path: "/model_configs/{model_config_id}"},
	{Method: "POST", Path: "/model_configs/{model_config_id}/refresh"},
	{Method: "GET", Path: "/model_catalog"},

	{Method: "GET", Path: "/templates"},
	{Method: "POST", Path: "/templates"},
	{Method: "GET", Path: "/templates/{template_id}"},
	{Method: "POST", Path: "/templates/{template_id}", Also: updateAlso},
	{Method: "DELETE", Path: "/templates/{template_id}"},
	{Method: "GET", Path: "/templates/{template_id}/versions"},
	{Method: "POST", Path: "/templates/{template_id}/use"},
	{Method: "POST", Path: "/templates/{template_id}/publish"},
	{Method: "POST", Path: "/templates/{template_id}/unpublish"},

	{Method: "GET", Path: "/usage/segments"},

	{Method: "GET", Path: "/webhook_endpoints"},
	{Method: "POST", Path: "/webhook_endpoints"},
	{Method: "GET", Path: "/webhook_endpoints/{webhook_endpoint_id}"},
	{Method: "PATCH", Path: "/webhook_endpoints/{webhook_endpoint_id}", Also: []string{"POST", "PUT"}},
	{Method: "DELETE", Path: "/webhook_endpoints/{webhook_endpoint_id}"},
	{Method: "GET", Path: "/webhooks"},

	{Method: "GET", Path: "/automations"},
	{Method: "POST", Path: "/automations"},
	{Method: "POST", Path: "/automations/preview-schedule"},
	{Method: "GET", Path: "/automations/{automation_id}"},
	{Method: "POST", Path: "/automations/{automation_id}", Also: []string{"PATCH"}},
	{Method: "DELETE", Path: "/automations/{automation_id}"},
	{Method: "POST", Path: "/automations/{automation_id}/pause"},
	{Method: "POST", Path: "/automations/{automation_id}/resume"},
	{Method: "POST", Path: "/automations/{automation_id}/archive"},
	{Method: "POST", Path: "/automations/{automation_id}/run"},
	{Method: "GET", Path: "/automations/{automation_id}/runs"},
	{Method: "GET", Path: "/automations/{automation_id}/runs/{run_id}"},

	{Method: "GET", Path: "/channels/connections"},
	{Method: "POST", Path: "/channels/connections"},
	{Method: "DELETE", Path: "/channels/connections/{connection_id}"},
	{Method: "GET", Path: "/channels/bindings"},
	{Method: "POST", Path: "/channels/bindings"},
	{Method: "DELETE", Path: "/channels/bindings/{binding_id}"},

	{Method: "GET", Path: "/harnesses"},
	{Method: "GET", Path: "/cluster"},
	{Method: "GET", Path: "/edge_dispatchers"},
	{Method: "POST", Path: "/edge_dispatchers"},
	{Method: "GET", Path: "/edge_dispatchers/{edge_dispatcher_id}"},
	{Method: "DELETE", Path: "/edge_dispatchers/{edge_dispatcher_id}"},

	{Method: "GET", Path: "/plugins"},
	// Everything under a plugin's name goes to the plugin, whatever the method.
	{Method: "*", Path: "/plugins/{plugin}/..."},

	{Method: "GET", Path: "/console/bootstrap"},
	{Method: "POST", Path: "/console/signup"},
	{Method: "POST", Path: "/console/auth/login"},
	{Method: "POST", Path: "/console/auth/logout"},
	{Method: "GET", Path: "/console/auth/me"},
	{Method: "GET", Path: "/console/sandbox"},
	{Method: "GET", Path: "/console/workspaces"},
	{Method: "POST", Path: "/console/groups"},
	{Method: "GET", Path: "/console/groups/{group_id}"},
	{Method: "PATCH", Path: "/console/groups/{group_id}"},
	{Method: "DELETE", Path: "/console/groups/{group_id}"},
	{Method: "GET", Path: "/console/groups/{group_id}/members"},
	{Method: "POST", Path: "/console/groups/{group_id}/members"},
	{Method: "PATCH", Path: "/console/groups/{group_id}/members/{user_id}"},
	{Method: "DELETE", Path: "/console/groups/{group_id}/members/{user_id}"},
	{Method: "GET", Path: "/console/api_keys"},
	{Method: "POST", Path: "/console/api_keys"},
	{Method: "DELETE", Path: "/console/api_keys/{api_key_id}"},
}

// Routes returns the operations the API serves.
func Routes() []Route { return append([]Route(nil), routes...) }

// routed reports whether some route has this path, and whether one of them takes the
// method. path is what follows /v1, without a trailing slash.
func routed(method, path string) (known, allowed bool) {
	segs := strings.Split(strings.Trim(path, "/"), "/")
	for _, rt := range routes {
		if !rt.matches(segs) {
			continue
		}
		known = true
		if rt.Method == "*" || rt.Method == method {
			return true, true
		}
		for _, m := range rt.Also {
			if m == method {
				return true, true
			}
		}
	}
	return known, false
}

func (rt Route) matches(segs []string) bool {
	want := strings.Split(strings.Trim(rt.Path, "/"), "/")
	if want[len(want)-1] == "..." {
		want = want[:len(want)-1]
		if len(segs) < len(want) {
			return false
		}
		segs = segs[:len(want)]
	}
	if len(segs) != len(want) {
		return false
	}
	for i, w := range want {
		if segs[i] == "" || (segs[i] != w && !strings.HasPrefix(w, "{")) {
			return false
		}
	}
	return true
}
