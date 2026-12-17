package integration_test

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/automation"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
)

// Every response names its request and its trace, and an error repeats the request id.
func TestResponsesCarryRequestAndTraceIDs(t *testing.T) {
	st := newTestStack(t, nil)
	key, _, _ := seedGroupAndEnvAgent(t, st, "grp_ids", "ids@example.com", "fake-model", "")
	reqIDRe := regexp.MustCompile(`^req_[0-9a-f]{24}$`)
	traceIDRe := regexp.MustCompile(`^[0-9a-f]{32}$`)

	seen := map[string]bool{}
	for _, c := range []struct {
		name, method, path, key string
		want                    int
	}{
		{"a list", "GET", "/v1/agents", key, 200},
		{"the other prefix", "GET", "/cma/v1/agents", key, 200},
		{"a missing agent", "GET", "/v1/agents/agent_missing", key, 404},
		{"no credential", "GET", "/v1/agents", "", 401},
		{"an unknown resource", "GET", "/v1/nothing", key, 404},
		{"the console", "GET", "/v1/console/bootstrap", "", 200},
		{"an unknown console route", "GET", "/v1/console/nothing", "", 404},
		{"health", "GET", "/healthz", "", 200},
	} {
		code, h, body, raw := httpJSON(t, c.method, st.srv.URL+c.path, c.key, nil, nil)
		reqID := h.Get("request-id")
		if code != c.want || !reqIDRe.MatchString(reqID) || !traceIDRe.MatchString(h.Get("trace-id")) {
			t.Errorf("%s: %d, request-id %q, trace-id %q: %s", c.name, code, reqID, h.Get("trace-id"), raw)
		}
		if seen[reqID] {
			t.Errorf("%s: request-id %q was given to an earlier request", c.name, reqID)
		}
		seen[reqID] = true
		if code >= 400 && body["request_id"] != reqID {
			t.Errorf("%s: the error names request %v, the header %q: %s", c.name, body["request_id"], reqID, raw)
		}
		if code < 400 && strings.Contains(raw, "request_id") {
			t.Errorf("%s: request_id in a body that is not an error: %s", c.name, raw)
		}
	}

	// A caller that is already tracing gets its own trace id back.
	const trace = "4bf92f3577b34da6a3ce929d0e0e4736"
	_, h, _, _ := httpJSON(t, "GET", st.srv.URL+"/v1/agents", key, map[string]string{"traceparent": "00-" + trace + "-00f067aa0ba902b7-01"}, nil)
	if h.Get("trace-id") != trace {
		t.Errorf("trace-id with a traceparent sent: %q", h.Get("trace-id"))
	}

	// With tracing on, trace-id is the trace of the span the request ran in.
	st.cp.Telemetry = telemetry.New(telemetry.Config{ServiceName: "oac-ids-test"})
	traced := httptest.NewServer(st.cp.Handler())
	defer traced.Close()
	_, h, _, _ = httpJSON(t, "GET", traced.URL+"/v1/agents", key, nil, nil)
	sc, ok := telemetry.ParseTraceparent(h.Get("traceparent"))
	if !ok || h.Get("trace-id") != sc.TraceIDHex() || !reqIDRe.MatchString(h.Get("request-id")) {
		t.Errorf("with tracing on: trace-id %q, traceparent %q, request-id %q", h.Get("trace-id"), h.Get("traceparent"), h.Get("request-id"))
	}
}

// An Idempotency-Key covers every write: the same request is answered once and replayed,
// and the key cannot be used for another request.
func TestIdempotencyKeyOnWrites(t *testing.T) {
	st := newTestStack(t, nil)
	key, envID, _ := seedGroupAndEnvAgent(t, st, "grp_idem", "idem@example.com", "fake-model", "")
	hdr := map[string]string{"Idempotency-Key": "agent-1"}
	agent := map[string]any{"name": "Once", "model": map[string]any{"id": "fake-model"}}

	code, h, first, raw := httpJSON(t, "POST", st.srv.URL+"/v1/agents", key, hdr, agent)
	if code != 200 || h.Get("idempotent-replayed") != "" {
		t.Fatalf("the first request: %d %s", code, raw)
	}
	code, h, again, raw := httpJSON(t, "POST", st.srv.URL+"/v1/agents", key, hdr, agent)
	if code != 200 || h.Get("idempotent-replayed") != "true" || again["id"] != first["id"] {
		t.Errorf("the same request again: %d, idempotent-replayed %q: %s", code, h.Get("idempotent-replayed"), raw)
	}
	code, _, body, raw := httpJSON(t, "POST", st.srv.URL+"/v1/agents", key, hdr, map[string]any{"name": "Another", "model": map[string]any{"id": "fake-model"}})
	if errObj, _ := body["error"].(map[string]any); code != 400 || errObj["type"] != "invalid_request_error" {
		t.Errorf("the key with a different request: want 400 invalid_request_error, got %d %s", code, raw)
	}

	// A delete sent twice with a key is answered twice the same; without one the second finds nothing.
	del := map[string]string{"Idempotency-Key": "drop-env"}
	code, _, gone, raw := httpJSON(t, "DELETE", st.srv.URL+"/v1/environments/"+envID, key, del, nil)
	if code != 200 || gone["type"] != "environment_deleted" {
		t.Fatalf("delete an environment: %d %s", code, raw)
	}
	code, h, gone, raw = httpJSON(t, "DELETE", st.srv.URL+"/v1/environments/"+envID, key, del, nil)
	if code != 200 || h.Get("idempotent-replayed") != "true" || gone["id"] != envID {
		t.Errorf("the delete again with its key: %d, idempotent-replayed %q: %s", code, h.Get("idempotent-replayed"), raw)
	}
	if code, _, _, _ := httpJSON(t, "DELETE", st.srv.URL+"/v1/environments/"+envID, key, nil, nil); code != 404 {
		t.Errorf("the delete again without a key: want 404, got %d", code)
	}
}

// An agent keeps every version it had: they can be listed, and each can be read.
func TestAgentVersionHistory(t *testing.T) {
	st := newTestStack(t, nil)
	key, _, agentID := seedGroupAndEnvAgent(t, st, "grp_ver", "ver@example.com", "fake-model", "fake-harness")
	other, _, _ := seedGroupAndEnvAgent(t, st, "grp_ver_other", "ver-other@example.com", "fake-model", "")
	for _, name := range []string{"Second", "Third"} {
		if code, _, _, raw := httpJSON(t, "POST", st.srv.URL+"/v1/agents/"+agentID, key, nil, map[string]any{"name": name}); code != 200 {
			t.Fatalf("update the agent: %d %s", code, raw)
		}
	}
	names := []string{"", "TestAgent", "Second", "Third"} // by version

	for _, prefix := range []string{"/v1", "/cma/v1"} {
		code, _, body, raw := httpJSON(t, "GET", st.srv.URL+prefix+"/agents/"+agentID+"/versions", key, nil, nil)
		list, _ := body["data"].([]any)
		if next, has := body["next_page"]; code != 200 || len(list) != 3 || !has || next != nil {
			t.Fatalf("%s: list the versions: %d %s", prefix, code, raw)
		}
		for i, item := range list {
			v := item.(map[string]any)
			want := 3 - i // newest first
			if v["type"] != "agent" || v["id"] != agentID || v["version"] != float64(want) || v["name"] != names[want] {
				t.Errorf("%s: entry %d of the versions: %v", prefix, i, v)
			}
			if _, has := v["harness"]; has != (prefix == "/v1") {
				t.Errorf("%s: harness shown on a version: %v", prefix, has)
			}
		}
	}

	// Two at a time.
	code, _, body, raw := httpJSON(t, "GET", st.srv.URL+"/v1/agents/"+agentID+"/versions?limit=2", key, nil, nil)
	list, _ := body["data"].([]any)
	page, _ := body["next_page"].(string)
	if code != 200 || len(list) != 2 || page == "" {
		t.Fatalf("the first page of two: %d %s", code, raw)
	}
	code, _, body, raw = httpJSON(t, "GET", st.srv.URL+"/v1/agents/"+agentID+"/versions?limit=2&page="+page, key, nil, nil)
	if list, _ := body["data"].([]any); code != 200 || len(list) != 1 || list[0].(map[string]any)["version"] != float64(1) || body["next_page"] != nil {
		t.Errorf("the second page: %d %s", code, raw)
	}

	// One version is read as it was, under its own number and with the time it was made.
	_, _, latest, _ := httpJSON(t, "GET", st.srv.URL+"/v1/agents/"+agentID, key, nil, nil)
	code, _, v1, raw := httpJSON(t, "GET", st.srv.URL+"/v1/agents/"+agentID+"?version=1", key, nil, nil)
	if code != 200 || v1["version"] != float64(1) || v1["name"] != "TestAgent" || v1["updated_at"] != v1["created_at"] || v1["created_at"] != latest["created_at"] {
		t.Errorf("read version 1: %d %s", code, raw)
	}
	if latest["version"] != float64(3) || latest["name"] != "Third" {
		t.Errorf("the agent without a version is its latest: %v", latest)
	}

	for what, path := range map[string]string{
		"a version it never had":   "/v1/agents/" + agentID + "?version=9",
		"versions of no agent":     "/v1/agents/agent_missing/versions",
		"a bad page":               "/v1/agents/" + agentID + "/versions?page=x",
		"another workspace's list": "",
	} {
		want, k := 404, key
		switch what {
		case "a bad page":
			want = 400
		case "another workspace's list":
			path, k = "/v1/agents/"+agentID+"/versions", other
		}
		if code, _, _, raw := httpJSON(t, "GET", st.srv.URL+path, k, nil, nil); code != want {
			t.Errorf("%s: want %d, got %d %s", what, want, code, raw)
		}
	}
}

var rfc3339Re = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?Z$`)

// /models lists the models an agent can name, the way a client that lists models reads them.
func TestModelsEndpoint(t *testing.T) {
	st := newTestStack(t, nil)
	key, _, _ := seedGroupAndEnvAgent(t, st, "grp_models", "models@example.com", "fake-model", "")
	off := false
	for _, in := range []store.ModelConfigInput{
		{ModelAlias: "alpha", ProviderType: "anthropic-messages", UpstreamModel: "up-alpha", BaseURL: "https://llm.example.com", APIKey: "sk-upstream-secret"},
		{ModelAlias: "off", ProviderType: "anthropic-messages", UpstreamModel: "up-off", BaseURL: "https://llm.example.com", APIKey: "sk-upstream-secret", Enabled: &off},
	} {
		if _, err := st.models.Put(t.Context(), "grp_models", in); err != nil {
			t.Fatal(err)
		}
	}

	for _, prefix := range []string{"/v1", "/cma/v1"} {
		code, _, body, raw := httpJSON(t, "GET", st.srv.URL+prefix+"/models", key, nil, nil)
		list, _ := body["data"].([]any)
		if code != 200 || len(list) != 2 || body["has_more"] != false || body["first_id"] != "alpha" || body["last_id"] != "fake-model" {
			t.Fatalf("%s: list the models: %d %s", prefix, code, raw)
		}
		m := list[0].(map[string]any)
		if m["type"] != "model" || m["id"] != "alpha" || m["display_name"] != "alpha" || m["lifecycle"] != "active" {
			t.Errorf("%s: a model: %v", prefix, m)
		}
		if at, _ := m["created_at"].(string); !rfc3339Re.MatchString(at) {
			t.Errorf("%s: created_at of a model: %v", prefix, m["created_at"])
		}
		// What is not known about a model is there and null.
		for _, f := range []string{"capabilities", "max_input_tokens", "max_tokens", "line", "deprecated_at", "retires_at"} {
			if v, has := m[f]; !has || v != nil {
				t.Errorf("%s: %s of a model: %v (present %v)", prefix, f, v, has)
			}
		}
		if strings.Contains(raw, "example.com") || strings.Contains(raw, "sk-") || strings.Contains(raw, "up-alpha") {
			t.Errorf("%s: where a model points reached the list: %s", prefix, raw)
		}

		code, _, one, raw := httpJSON(t, "GET", st.srv.URL+prefix+"/models/alpha", key, nil, nil)
		if code != 200 || one["type"] != "model" || one["id"] != "alpha" {
			t.Errorf("%s: read one model: %d %s", prefix, code, raw)
		}
		for _, id := range []string{"off", "missing"} {
			if code, _, _, raw := httpJSON(t, "GET", st.srv.URL+prefix+"/models/"+id, key, nil, nil); code != 404 {
				t.Errorf("%s: model %s: want 404, got %d %s", prefix, id, code, raw)
			}
		}
	}

	// One at a time, forward and back.
	code, _, body, raw := httpJSON(t, "GET", st.srv.URL+"/v1/models?limit=1", key, nil, nil)
	if code != 200 || body["has_more"] != true || body["last_id"] != "alpha" {
		t.Errorf("the first page of one: %d %s", code, raw)
	}
	code, _, body, raw = httpJSON(t, "GET", st.srv.URL+"/v1/models?limit=1&after_id=alpha", key, nil, nil)
	if code != 200 || body["has_more"] != false || body["first_id"] != "fake-model" {
		t.Errorf("the page after alpha: %d %s", code, raw)
	}
	code, _, body, raw = httpJSON(t, "GET", st.srv.URL+"/v1/models?before_id=fake-model", key, nil, nil)
	if code != 200 || body["has_more"] != false || body["first_id"] != "alpha" || body["last_id"] != "alpha" {
		t.Errorf("the page before fake-model: %d %s", code, raw)
	}
	if code, _, _, _ := httpJSON(t, "POST", st.srv.URL+"/v1/models", key, nil, map[string]any{}); code != 405 {
		t.Errorf("/models is read-only: want 405, got %d", code)
	}
}

// An automation is paused and resumed, run now, and deleted with its runs.
func TestAutomationResumeRunAndDelete(t *testing.T) {
	st := newTestStack(t, nil)
	_, engine, srv := attachAutomations(t, st, automation.Config{})
	key, envID, agentID := seedGroupAndEnvAgent(t, st, "grp_auto_api", "auto-api@example.com", "fake-model", "")
	other, _, _ := seedGroupAndEnvAgent(t, st, "grp_auto_api_b", "auto-api-b@example.com", "fake-model", "")
	base := srv.URL + "/v1/automations"

	code, _, dep, raw := httpJSON(t, "POST", base, key, nil, map[string]any{
		"name":            "nightly",
		"session_params":  map[string]any{"agent": agentID, "environment_id": envID},
		"initial_message": map[string]any{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "go"}}},
		"schedule_cron":   "0 3 * * *",
	})
	if code != 200 {
		t.Fatalf("create an automation: %d %s", code, raw)
	}
	one := base + "/" + dep["id"].(string)

	code, _, list, raw := httpJSON(t, "GET", base, key, nil, nil)
	if next, has := list["next_page"]; code != 200 || len(list["data"].([]any)) != 1 || !has || next != nil {
		t.Errorf("list automations: %d %s", code, raw)
	}

	if code, _, body, raw := httpJSON(t, "POST", one+"/pause", key, nil, nil); code != 200 || body["status"] != "paused" {
		t.Fatalf("pause: %d %s", code, raw)
	}
	if code, _, body, raw := httpJSON(t, "POST", one+"/resume", key, nil, nil); code != 200 || body["status"] != "active" || body["next_fire_at"] == nil {
		t.Errorf("resume: %d %s", code, raw)
	}
	if code, _, _, _ := httpJSON(t, "POST", one+"/unpause", key, nil, nil); code != 404 {
		t.Errorf("the action is called resume: unpause answered %d", code)
	}

	code, _, run, raw := httpJSON(t, "POST", one+"/run", key, nil, nil)
	runID, _ := run["id"].(string)
	if code != 200 || runID == "" || run["trigger_source"] != "manual" || run["status"] != "pending" {
		t.Fatalf("run now: %d %s", code, raw)
	}
	if code, _, _, _ := httpJSON(t, "POST", one+"/runs", key, nil, nil); code != 405 {
		t.Errorf("runs is the history, not the way to start one: POST answered %d", code)
	}
	code, _, runs, raw := httpJSON(t, "GET", one+"/runs", key, nil, nil)
	if next, has := runs["next_page"]; code != 200 || len(runs["data"].([]any)) != 1 || !has || next != nil {
		t.Errorf("list runs: %d %s", code, raw)
	}
	if code, _, got, raw := httpJSON(t, "GET", one+"/runs/"+runID, key, nil, nil); code != 200 || got["id"] != runID || got["deployment_id"] != dep["id"] {
		t.Errorf("read one run: %d %s", code, raw)
	}
	for what, c := range map[string]struct{ url, key string }{
		"a run that does not exist":      {one + "/runs/run_missing", key},
		"a run from another workspace":   {one + "/runs/" + runID, other},
		"a run under another automation": {base + "/auto_other/runs/" + runID, key},
		"another workspace's automation": {one, other},
		"deleting another workspace's":   {one, other},
	} {
		method := "GET"
		if strings.HasPrefix(what, "deleting") {
			method = "DELETE"
		}
		if code, _, _, raw := httpJSON(t, method, c.url, c.key, nil, nil); code != 404 {
			t.Errorf("%s: want 404, got %d %s", what, code, raw)
		}
	}

	code, _, gone, raw := httpJSON(t, "DELETE", one, key, nil, nil)
	if code != 200 || gone["id"] != dep["id"] || gone["type"] != "automation_deleted" {
		t.Fatalf("delete: %d %s", code, raw)
	}
	for _, url := range []string{one, one + "/runs", one + "/runs/" + runID} {
		if code, _, _, _ := httpJSON(t, "GET", url, key, nil, nil); code != 404 {
			t.Errorf("GET %s after the delete: want 404, got %d", strings.TrimPrefix(url, srv.URL), code)
		}
	}
	if code, _, _, _ := httpJSON(t, "DELETE", one, key, nil, nil); code != 404 {
		t.Errorf("delete again: want 404, got %d", code)
	}
	// The run that was waiting went with it: nothing is started.
	if n, err := engine.DispatchDueOnce(t.Context()); err != nil || n != 0 {
		t.Errorf("dispatch after the delete: %d runs, %v", n, err)
	}
	if code, _, list, _ := httpJSON(t, "GET", srv.URL+"/v1/sessions", key, nil, nil); code != 200 || len(list["data"].([]any)) != 0 {
		t.Errorf("a session was started for a deleted automation: %v", list["data"])
	}
}

// A webhook endpoint is changed with PATCH on both prefixes.
func TestWebhookEndpointIsChangedWithPatch(t *testing.T) {
	st := newTestStack(t, nil)
	key, _, _ := seedGroupAndEnvAgent(t, st, "grp_whe", "whe@example.com", "fake-model", "")
	code, _, ep, raw := httpJSON(t, "POST", st.srv.URL+"/v1/webhook_endpoints", key, nil, map[string]any{"url": "https://hooks.example.com/a"})
	if code != 200 {
		t.Fatalf("create an endpoint: %d %s", code, raw)
	}
	id := ep["id"].(string)
	for _, prefix := range []string{"/v1", "/cma/v1"} {
		desc := "set on " + prefix
		code, _, body, raw := httpJSON(t, "PATCH", st.srv.URL+prefix+"/webhook_endpoints/"+id, key, nil, map[string]any{
			"description": desc, "url": "https://hooks.example.com/b", "event_types": []string{"agent.created"},
		})
		if code != 200 || body["description"] != desc || body["url"] != "https://hooks.example.com/b" || len(body["event_types"].([]any)) != 1 {
			t.Errorf("PATCH on %s: %d %s", prefix, code, raw)
		}
	}
	if code, _, _, raw := httpJSON(t, "POST", st.srv.URL+"/cma/v1/webhook_endpoints/"+id, key, nil, map[string]any{"description": "x"}); code != 405 {
		t.Errorf("POST to change an endpoint on /cma/v1: want 405, got %d %s", code, raw)
	}
}

// Usage is asked for by window with start and end.
func TestUsageSegmentsWindowParameters(t *testing.T) {
	st := newTestStack(t, nil)
	key, _, _ := seedGroupAndEnvAgent(t, st, "grp_usage_q", "usage-q@example.com", "fake-model", "")
	// /cma/v1 refuses a query parameter it does not know, which shows what the names are.
	if code, _, _, raw := httpJSON(t, "GET", st.srv.URL+"/cma/v1/usage/segments?start=2026-01-01T00:00:00Z&end=2026-02-01T00:00:00Z", key, nil, nil); code != 200 {
		t.Errorf("a window with start and end: %d %s", code, raw)
	}
	if code, _, _, _ := httpJSON(t, "GET", st.srv.URL+"/cma/v1/usage/segments?from=2026-01-01T00:00:00Z", key, nil, nil); code != 400 {
		t.Errorf("from is not a parameter: want 400, got %d", code)
	}
	if code, _, _, _ := httpJSON(t, "GET", st.srv.URL+"/v1/usage/segments?start=yesterday", key, nil, nil); code != 400 {
		t.Errorf("a start that is not a time: want 400, got %d", code)
	}
}

// Every route in the list reaches a handler that knows it: none is answered as an unknown
// route or a method that is not allowed. Routes outside the list are not served.
func TestListedRoutesAreServed(t *testing.T) {
	st := newTestStack(t, nil)
	key, _, _ := seedGroupAndEnvAgent(t, st, "grp_routes", "routes@example.com", "fake-model", "")
	unknown := regexp.MustCompile(`"message":"(route not found|[Uu]nknown [^"]*(endpoint|route|action|resource|subresource)[^"]*)"`)
	param := regexp.MustCompile(`\{[a-z_]+\}`)
	for _, rt := range api.Routes() {
		method := rt.Method
		if method == "*" {
			continue // a plugin's own routes
		}
		path := "/v1" + param.ReplaceAllString(rt.Path, "none")
		if rt.Path == "/cluster" && st.cp.Cluster == nil {
			continue // this stack has no cluster store, which answers as no route
		}
		for _, m := range append([]string{method}, rt.Also...) {
			code, _, _, raw := httpJSON(t, m, st.srv.URL+path, key, nil, nil)
			if code == http.StatusMethodNotAllowed || (code == http.StatusNotFound && unknown.MatchString(raw)) {
				t.Errorf("%s %s is listed and not served: %d %s", m, rt.Path, code, raw)
			}
		}
	}
	for _, c := range []struct{ method, path string }{
		{"GET", "/v1/agents/none/nothing"},
		{"GET", "/v1/sessions/none/archive/more"},
		{"GET", "/v1/console/groups"},
	} {
		if code, _, _, raw := httpJSON(t, c.method, st.srv.URL+c.path, key, nil, nil); code != http.StatusNotFound {
			t.Errorf("%s %s is not listed and got %d %s", c.method, c.path, code, raw)
		}
	}
	if code, _, _, raw := httpJSON(t, "DELETE", st.srv.URL+"/v1/agents", key, nil, nil); code != http.StatusMethodNotAllowed {
		t.Errorf("DELETE /v1/agents: %d %s", code, raw)
	}
}
