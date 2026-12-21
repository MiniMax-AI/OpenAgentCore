package integration_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// Large enough for the pinned core to defer the catalog.
func largeMCPList(tools []map[string]any) []map[string]any {
	for i := range 65 {
		tools = append(tools, map[string]any{"name": fmt.Sprintf("extra%d", i), "inputSchema": map[string]any{"type": "object"}})
	}
	return tools
}

// An MCP server's tools are the agent's only through an mcp_toolset entry that names the
// server, and that entry's enabled and permission_policy are applied to them as the
// built-in toolset's are to the built-in tools.
func TestMCPToolsFollowTheirToolset(t *testing.T) {
	for _, row := range engineRows {
		t.Run(row.id, func(t *testing.T) { mcpToolsFollowTheirToolset(t, row) })
	}
}

func mcpToolsFollowTheirToolset(t *testing.T, row engineRow) {
	decl := row.harness(t)
	// The MCP server and the model are on this machine.
	st := newTestStack(t, []string{"OAC_ALLOW_LOOPBACK_MCP=1"}, decl)
	ctx := context.Background()

	// An MCP server with two tools. It keeps the calls it was sent.
	var mu sync.Mutex
	var called []string
	calls := func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(called)
	}
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Name      string         `json:"name"`
				Arguments map[string]any `json:"arguments"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var result any = map[string]any{}
		switch req.Method {
		case "tools/list":
			schema := map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}}
			tools := []map[string]any{
				{"name": "lookup", "description": "Look something up", "inputSchema": schema},
				{"name": "wipe", "description": "Remove everything", "inputSchema": schema},
			}
			switch r.URL.Path {
			case "/catalog":
				tools = largeMCPList(tools)
			case "/controls":
				tools = []map[string]any{{"name": "task_stop", "inputSchema": schema}, {"name": "task_output", "inputSchema": schema}}
			}
			result = map[string]any{"tools": tools}
		case "tools/call":
			mu.Lock()
			called = append(called, req.Params.Name)
			mu.Unlock()
			result = map[string]any{"content": []map[string]any{{"type": "text", "text": fmt.Sprintf("%s found %v", req.Params.Name, req.Params.Arguments["q"])}}}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer mcp.Close()

	// A model that calls the tool the user names as "call <tool>", whether or not it was
	// offered, and repeats a tool's result. It reads the messages after its last one, since an
	// engine may add one of its own after a tool's result.
	offered := map[string][]string{}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Model string `json:"model"`
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &req)
		names := []string{}
		for _, tool := range req.Tools {
			names = append(names, tool.Name)
		}
		mu.Lock()
		offered[req.Model] = names
		mu.Unlock()
		var last []struct {
			Type    string          `json:"type"`
			Text    string          `json:"text"`
			Content json.RawMessage `json:"content"`
		}
		for i := len(req.Messages) - 1; i >= 0 && req.Messages[i].Role == "user"; i-- {
			var blocks []struct {
				Type    string          `json:"type"`
				Text    string          `json:"text"`
				Content json.RawMessage `json:"content"`
			}
			_ = json.Unmarshal(req.Messages[i].Content, &blocks)
			last = append(blocks, last...)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, block := range last {
			if block.Type == "tool_result" {
				fmt.Fprint(w, sseAnthropicText("tool said: "+string(block.Content)))
				return
			}
		}
		for _, block := range last {
			id := "tu_" + req.Model + "_" + fmt.Sprint(len(req.Messages))
			action, name, _ := strings.Cut(block.Text, " ")
			switch action {
			case "call":
				fmt.Fprint(w, sseAnthropicToolUse(id, name, map[string]any{"q": "x"}))
			case "search":
				fmt.Fprint(w, sseAnthropicToolUse(id, "tool_search", map[string]any{"query": name}))
			case "invoke":
				fmt.Fprint(w, sseAnthropicToolUse(id, "mcp_invoke", map[string]any{"tool_name": name, "arguments": map[string]any{"q": "x"}}))
			default:
				continue
			}
			return
		}
		fmt.Fprint(w, sseAnthropicText("nothing to call"))
	}))
	defer model.Close()

	const grp = "mcp-group"
	u, _, err := st.builtin.CreateUser(ctx, "mcp@test.local", "pass123456", grp)
	if err != nil {
		t.Fatal(err)
	}
	ak, err := st.builtin.CreateAPIKey(ctx, grp, u.UserID, "mcp-key", 0)
	if err != nil {
		t.Fatal(err)
	}
	key := ak.PlainKey
	call := func(method, path string, body any) map[string]any {
		t.Helper()
		code, _, resp, raw := httpJSON(t, method, st.srv.URL+path, key, nil, body)
		if code != http.StatusOK {
			t.Fatalf("%s %s: %d %s", method, path, code, raw)
		}
		return resp
	}
	env := call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}})["id"]
	// Each agent has its own model name, so that the model's record of what it was offered
	// is the agent's.
	session := func(name string, tools []map[string]any) string {
		t.Helper()
		if _, err := st.models.Put(ctx, grp, store.ModelConfigInput{ModelAlias: name, ProviderType: "anthropic-messages", UpstreamModel: name, BaseURL: model.URL, APIKey: "none"}); err != nil {
			t.Fatal(err)
		}
		url := mcp.URL
		if strings.HasPrefix(name, "catalog") {
			url += "/catalog"
		} else if name == "controls" {
			url += "/controls"
		}
		agent := call("POST", "/v1/agents", map[string]any{
			"name": name, "model": name, "harness": map[string]any{"id": decl.ID},
			"mcp_servers": []map[string]any{{"type": "url", "name": "docs", "url": url}},
			"tools":       tools,
		})["id"]
		return call("POST", "/v1/sessions", map[string]any{"agent": agent, "environment_id": env})["id"].(string)
	}
	send := func(sid string, event map[string]any) {
		t.Helper()
		call("POST", "/v1/sessions/"+sid+"/events", map[string]any{"events": []map[string]any{event}})
	}
	say := func(sid, text string) {
		t.Helper()
		send(sid, map[string]any{"type": "user.message", "content": []map[string]any{{"type": "text", "text": text}}})
	}
	// Waits for the session's nth stop and gives the session's events as the API lists them.
	stopped := func(sid string, n int) []map[string]any {
		t.Helper()
		ref := contracts.ThreadRef{SessionID: sid, ThreadID: "main"}
		for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(30 * time.Millisecond) {
			idles, err := st.es.Read(ctx, ref, contracts.EventQuery{Types: []string{"session.status_idle"}})
			if err != nil {
				t.Fatal(err)
			}
			if h, _ := st.es.Head(ctx, ref); len(idles) >= n && h != nil && h.Status == contracts.ThreadStatusIdle {
				var out []map[string]any
				for _, ev := range call("GET", "/v1/sessions/"+sid+"/events?order=asc&limit=200", nil)["data"].([]any) {
					out = append(out, ev.(map[string]any))
				}
				return out
			}
		}
		t.Fatalf("session %s did not stop %d times", sid, n)
		return nil
	}
	ofType := func(events []map[string]any, typ string) []map[string]any {
		var out []map[string]any
		for _, ev := range events {
			if ev["type"] == typ {
				out = append(out, ev)
			}
		}
		return out
	}
	text := func(ev map[string]any) string {
		b, _ := json.Marshal(ev["content"])
		return string(b)
	}
	wasOffered := func(name string) []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.DeleteFunc(slices.Clone(offered[name]), func(tool string) bool { return slices.Contains(row.ownTools, tool) })
	}

	t.Run("a server no mcp_toolset names gives the agent no tools", func(t *testing.T) {
		sid := session("unlisted", []map[string]any{})
		say(sid, "call lookup")
		events := stopped(sid, 1)
		if got := wasOffered("unlisted"); len(got) != 0 {
			t.Errorf("offered %v", got)
		}
		if results := ofType(events, "agent.tool_result"); len(results) != 1 || results[0]["is_error"] != true || !strings.Contains(text(results[0]), "lookup") {
			t.Errorf("results %v", results)
		}
		if got := calls(); len(got) != 0 {
			t.Errorf("the MCP server was called: %v", got)
		}
	})

	t.Run("a tool the toolset turns off is not the agent's, and the others run", func(t *testing.T) {
		sid := session("listed", []map[string]any{{
			"type": "mcp_toolset", "mcp_server_name": "docs",
			"default_config": map[string]any{"permission_policy": map[string]any{"type": "always_allow"}},
			"configs":        []map[string]any{{"name": "wipe", "enabled": false}},
		}})
		say(sid, "call lookup")
		events := stopped(sid, 1)
		if got := wasOffered("listed"); !slices.Equal(got, []string{"lookup"}) {
			t.Errorf("offered %v, want lookup alone", got)
		}
		uses, results := ofType(events, "agent.mcp_tool_use"), ofType(events, "agent.mcp_tool_result")
		if len(uses) != 1 || uses[0]["evaluated_permission"] != "allow" || len(results) != 1 || !strings.Contains(text(results[0]), "lookup found x") {
			t.Errorf("uses %v, results %v", uses, results)
		}
		say(sid, "call wipe")
		events = stopped(sid, 2)
		if results := ofType(events, "agent.tool_result"); len(results) != 1 || results[0]["is_error"] != true || !strings.Contains(text(results[0]), "wipe") {
			t.Errorf("a call to the tool that is turned off: %v", results)
		}
		if got := calls(); !slices.Equal(got, []string{"lookup"}) {
			t.Errorf("the MCP server was called with %v", got)
		}
	})

	// An mcp_toolset that states no policy asks.
	t.Run("with no policy stated, a call waits for the user", func(t *testing.T) {
		sid := session("unstated", []map[string]any{{
			"type": "mcp_toolset", "mcp_server_name": "docs",
			"configs": []map[string]any{{"name": "wipe", "permission_policy": map[string]any{"type": "always_allow"}}},
		}})
		before := len(calls())
		say(sid, "call lookup")
		events := stopped(sid, 1)
		uses := ofType(events, "agent.mcp_tool_use")
		if idle := events[len(events)-1]; len(uses) != 1 || uses[0]["evaluated_permission"] != "ask" || fmt.Sprint(idle["stop_reason"]) != fmt.Sprintf("map[event_ids:[%v] type:requires_action]", uses[0]["id"]) {
			t.Fatalf("uses %v, stopped with %v", uses, idle)
		}
		if got := calls(); len(got) != before {
			t.Fatalf("the MCP server was called before the user answered: %v", got)
		}
		send(sid, map[string]any{"type": "user.tool_confirmation", "tool_use_id": uses[0]["id"], "result": "deny"})
		stopped(sid, 2)
		// The one tool whose config allows it runs at once.
		say(sid, "call wipe")
		events = stopped(sid, 3)
		if uses := ofType(events, "agent.mcp_tool_use"); len(uses) != 2 || uses[1]["evaluated_permission"] != "allow" {
			t.Fatalf("uses %v", uses)
		}
		if got := calls(); !slices.Equal(got[before:], []string{"wipe"}) {
			t.Fatalf("the MCP server was called with %v", got[before:])
		}
	})

	t.Run("always_ask holds a call until the user allows or denies it", func(t *testing.T) {
		sid := session("asking", []map[string]any{{
			"type": "mcp_toolset", "mcp_server_name": "docs",
			"default_config": map[string]any{"permission_policy": map[string]any{"type": "always_ask"}},
		}})
		before := len(calls())
		say(sid, "call lookup")
		events := stopped(sid, 1)
		uses := ofType(events, "agent.mcp_tool_use")
		idle := events[len(events)-1]
		if len(uses) != 1 || uses[0]["evaluated_permission"] != "ask" || fmt.Sprint(idle["stop_reason"]) != fmt.Sprintf("map[event_ids:[%v] type:requires_action]", uses[0]["id"]) {
			t.Fatalf("uses %v, stopped with %v", uses, idle)
		}
		if got := calls(); len(got) != before {
			t.Fatalf("the MCP server was called before the user answered: %v", got)
		}
		send(sid, map[string]any{"type": "user.tool_confirmation", "tool_use_id": uses[0]["id"], "result": "allow"})
		events = stopped(sid, 2)
		if results := ofType(events, "agent.mcp_tool_result"); len(results) != 1 || results[0]["is_error"] == true || !strings.Contains(text(results[0]), "lookup found x") {
			t.Fatalf("after allow: %v", results)
		}
		if got := calls(); len(got) != before+1 {
			t.Fatalf("after allow the MCP server was called %d times", len(got)-before)
		}
		if messages := ofType(events, "agent.message"); len(messages) != 1 || !strings.Contains(text(messages[0]), "lookup found x") {
			t.Errorf("the model was not given the result: %v", messages)
		}

		say(sid, "call wipe")
		events = stopped(sid, 3)
		uses = ofType(events, "agent.mcp_tool_use")
		send(sid, map[string]any{"type": "user.tool_confirmation", "tool_use_id": uses[1]["id"], "result": "deny"})
		events = stopped(sid, 4)
		if results := ofType(events, "agent.mcp_tool_result"); len(results) != 2 || results[1]["is_error"] != true || !strings.Contains(text(results[1]), "denied") {
			t.Fatalf("after deny: %v", results)
		}
		if got := calls(); len(got) != before+1 {
			t.Errorf("a denied call reached the MCP server: %v", got)
		}
	})

	if row.id == "mcode" {
		t.Run("an independently configured MCP control is not a native task reader", func(t *testing.T) {
			sid := session("controls", []map[string]any{
				{"type": "agent_toolset_20260401", "configs": []map[string]any{{"name": "task_stop", "enabled": false}, {"name": "task_output", "enabled": false}}},
				{"type": "mcp_toolset", "mcp_server_name": "docs", "default_config": map[string]any{"permission_policy": map[string]any{"type": "always_allow"}}},
			})
			say(sid, "call task_stop")
			results := ofType(stopped(sid, 1), "agent.mcp_tool_result")
			tools := wasOffered("controls")
			if len(results) != 1 || !strings.Contains(text(results[0]), "task_stop found x") || !slices.Contains(tools, "task_output") || !slices.Contains(tools, "task") || slices.Contains(tools, "task_append") {
				t.Fatalf("offered %v, MCP results %v", tools, results)
			}
		})

		t.Run("disabling search keeps an authorized catalog inline", func(t *testing.T) {
			sid := session("catalog-inline", []map[string]any{
				{"type": "agent_toolset_20260401", "configs": []map[string]any{{"name": "tool_search", "enabled": false}}},
				{"type": "mcp_toolset", "mcp_server_name": "docs", "configs": []map[string]any{{"name": "wipe", "enabled": false}}},
			})
			say(sid, "search lookup")
			results := ofType(stopped(sid, 1), "agent.tool_result")
			tools := wasOffered("catalog-inline")
			if !slices.Contains(tools, "lookup") || slices.Contains(tools, "wipe") || len(results) != 1 || results[0]["is_error"] != true {
				t.Fatalf("offered %v, search %v", tools, results)
			}
		})

		t.Run("deferred tools keep their identity and policy", func(t *testing.T) {
			sid := session("catalog", []map[string]any{{
				"type": "mcp_toolset", "mcp_server_name": "docs",
				"configs": []map[string]any{{"name": "wipe", "enabled": false}},
			}})
			before := len(calls())
			say(sid, "search lookup wipe")
			events := stopped(sid, 1)
			found := ofType(events, "agent.tool_result")
			if slices.Contains(wasOffered("catalog"), "lookup") || len(found) != 1 || !strings.Contains(text(found[0]), "Look something up") || strings.Contains(text(found[0]), "Remove everything") {
				t.Fatalf("offered %v, search result %v", wasOffered("catalog"), found)
			}
			say(sid, "invoke wipe")
			events = stopped(sid, 2)
			if len(ofType(events, "agent.mcp_tool_use")) != 0 || len(calls()) != before {
				t.Fatalf("a disabled tool was reachable: %v", calls()[before:])
			}
			for i, answer := range []string{"deny", "allow"} {
				say(sid, "invoke lookup")
				events = stopped(sid, 3+2*i)
				uses := ofType(events, "agent.mcp_tool_use")
				if len(uses) != i+1 || uses[i]["name"] != "lookup" || uses[i]["evaluated_permission"] != "ask" || len(calls()) != before {
					t.Fatalf("requests %v, calls %v", uses, calls()[before:])
				}
				send(sid, map[string]any{"type": "user.tool_confirmation", "tool_use_id": uses[i]["id"], "result": answer})
				events = stopped(sid, 4+2*i)
				results := ofType(events, "agent.mcp_tool_result")
				if len(results) != i+1 || (results[i]["is_error"] == true) != (answer == "deny") {
					t.Fatalf("after %s: %v", answer, results)
				}
			}
			if !slices.Equal(calls()[before:], []string{"lookup"}) || !strings.Contains(text(ofType(events, "agent.mcp_tool_result")[1]), "lookup found x") {
				t.Fatalf("unexpected deferred call or result: %v", calls()[before:])
			}
		})
	}
}

func TestMcodeMCPCallAfterCrash(t *testing.T) {
	row := engineRows[slices.IndexFunc(engineRows, func(r engineRow) bool { return r.id == "mcode" })]
	for _, tc := range []struct {
		name, tool, result, crash string
		deferred                  bool
		onResume                  string
	}{
		{"wipe", "wipe", "unknown", "mcp-answered", false, ""},
		{"lookup", "lookup", "lookup ran", "mcp-answered", false, ""},
		{"deferred-approved", "wipe", "unknown", "mcp-answered", true, "missing"},
		{"deferred-committed", "wipe", "wipe ran", "C9", true, "missing"},
		{"search-committed", "tool_search", "Original catalog", "C9", true, "missing"},
		{"smaller-catalog", "wipe", "wipe ran", "C4", true, "small"},
		{"larger-catalog", "lookup", "lookup ran", "mcp-answered", false, "large"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			decl := row.harness(t)
			sentinel := filepath.Join(t.TempDir(), "crash")
			st := newTestStack(t, []string{"OAC_ALLOW_LOOPBACK_MCP=1", "OAC_MCODE_CRASH_AT=" + tc.crash, "OAC_MCODE_CRASH_SENTINEL=" + sentinel}, decl)
			ctx := context.Background()
			var mu sync.Mutex
			var called, prefixes []string
			mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ID     any    `json:"id"`
					Method string `json:"method"`
					Params struct {
						Name string `json:"name"`
					} `json:"params"`
				}
				_ = json.NewDecoder(r.Body).Decode(&req)
				var result any = map[string]any{}
				switch req.Method {
				case "tools/list":
					tools := []map[string]any{
						{"name": "lookup", "description": "Original catalog", "inputSchema": map[string]any{"type": "object"}, "annotations": map[string]any{"readOnlyHint": true}},
						{"name": "wipe", "inputSchema": map[string]any{"type": "object"}},
					}
					if _, err := os.Stat(sentinel); err == nil {
						switch tc.onResume {
						case "missing":
							tools = nil
						case "large":
							tools = largeMCPList(tools)
						}
					} else if tc.deferred {
						tools = largeMCPList(tools)
					}
					result = map[string]any{"tools": tools}
				case "tools/call":
					mu.Lock()
					called = append(called, req.Params.Name)
					mu.Unlock()
					result = map[string]any{"content": []map[string]any{{"type": "text", "text": req.Params.Name + " ran"}}}
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
			}))
			defer mcp.Close()
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				var req struct {
					System json.RawMessage `json:"system"`
					Tools  json.RawMessage `json:"tools"`
				}
				_ = json.Unmarshal(raw, &req)
				mu.Lock()
				prefixes = append(prefixes, string(req.System)+string(req.Tools))
				mu.Unlock()
				w.Header().Set("Content-Type", "text/event-stream")
				if strings.Contains(string(raw), `"tool_result"`) {
					if !strings.Contains(string(raw), tc.result) {
						t.Errorf("model did not receive %q", tc.result)
					}
					fmt.Fprint(w, sseAnthropicText("done"))
					return
				}
				if tc.tool == "tool_search" {
					fmt.Fprint(w, sseAnthropicToolUse("tu_crash_1", tc.tool, map[string]any{"query": "lookup"}))
				} else if tc.deferred {
					fmt.Fprint(w, sseAnthropicToolUse("tu_crash_1", "mcp_invoke", map[string]any{"tool_name": tc.tool}))
				} else {
					fmt.Fprint(w, sseAnthropicToolUse("tu_crash_1", tc.tool, map[string]any{}))
				}
			}))
			defer model.Close()

			const grp = "mcp-crash"
			u, _, err := st.builtin.CreateUser(ctx, "mcp-crash@test.local", "pass123456", grp)
			if err != nil {
				t.Fatal(err)
			}
			ak, err := st.builtin.CreateAPIKey(ctx, grp, u.UserID, "k", 0)
			if err != nil {
				t.Fatal(err)
			}
			call := func(method, path string, body any) map[string]any {
				t.Helper()
				code, _, resp, raw := httpJSON(t, method, st.srv.URL+path, ak.PlainKey, nil, body)
				if code != http.StatusOK {
					t.Fatalf("%s %s: %d %s", method, path, code, raw)
				}
				return resp
			}
			if _, err := st.models.Put(ctx, grp, store.ModelConfigInput{ModelAlias: "m", ProviderType: "anthropic-messages", UpstreamModel: "m", BaseURL: model.URL, APIKey: "none"}); err != nil {
				t.Fatal(err)
			}
			env := call("POST", "/v1/environments", map[string]any{"name": "e", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "unrestricted"}}})["id"]
			policy := "always_allow"
			if tc.deferred {
				policy = "always_ask"
			}
			agent := call("POST", "/v1/agents", map[string]any{
				"name": "a", "model": "m", "harness": map[string]any{"id": decl.ID},
				"mcp_servers": []map[string]any{{"type": "url", "name": "docs", "url": mcp.URL}},
				"tools":       []map[string]any{{"type": "mcp_toolset", "mcp_server_name": "docs", "default_config": map[string]any{"permission_policy": map[string]any{"type": policy}}}},
			})["id"]
			sid := call("POST", "/v1/sessions", map[string]any{"agent": agent, "environment_id": env})["id"].(string)
			call("POST", "/v1/sessions/"+sid+"/events", map[string]any{"events": []map[string]any{{"type": "user.message", "content": []map[string]any{{"type": "text", "text": "go"}}}}})

			ref := contracts.ThreadRef{SessionID: sid, ThreadID: "main"}
			var result map[string]any
			resultType := "agent.mcp_tool_result"
			if tc.tool == "tool_search" {
				resultType = "agent.tool_result"
			}
			confirmed := false
			for deadline := time.Now().Add(90 * time.Second); result == nil && time.Now().Before(deadline); time.Sleep(200 * time.Millisecond) {
				messages, _ := st.es.Read(ctx, ref, contracts.EventQuery{Types: []string{"agent.message"}})
				if h, _ := st.es.Head(ctx, ref); h == nil || h.Status != contracts.ThreadStatusIdle {
					continue
				}
				for _, ev := range call("GET", "/v1/sessions/"+sid+"/events?order=asc&limit=200", nil)["data"].([]any) {
					ev := ev.(map[string]any)
					if tc.deferred && !confirmed && ev["type"] == "agent.mcp_tool_use" {
						call("POST", "/v1/sessions/"+sid+"/events", map[string]any{"events": []map[string]any{{"type": "user.tool_confirmation", "tool_use_id": ev["id"], "result": "allow"}}})
						confirmed = true
					}
					if len(messages) > 0 && ev["type"] == resultType {
						result = ev
					}
				}
			}
			if _, err := os.Stat(sentinel); err != nil {
				t.Fatal("the driver did not die after the call")
			}
			mu.Lock()
			defer mu.Unlock()
			content, _ := json.Marshal(result["content"])
			if !strings.Contains(string(content), tc.result) {
				t.Errorf("result %v", result)
			}
			if want := map[string][]string{"wipe": {"wipe"}, "lookup": {"lookup", "lookup"}}[tc.tool]; !slices.Equal(called, want) {
				t.Errorf("the MCP server was called with %v, want %v", called, want)
			}
			if len(prefixes) != 2 || (tc.onResume == "" && prefixes[0] != prefixes[1]) {
				t.Errorf("the run after the restart was offered something else: %d requests", len(prefixes))
			}
		})
	}
}
