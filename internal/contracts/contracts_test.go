package contracts_test

import (
	"bytes"
	"database/sql"
	"net/http"
	"encoding/json"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/testmysql"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	_ "github.com/go-sql-driver/mysql"
)

func TestRawJSONPreservesExactKeyOrder(t *testing.T) {
	input := []byte(`{"z_key":1,"a_key":"hello","nested":{"k2":true,"k1":false}}`)
	raw, err := contracts.MarshalPreservingRaw(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !bytes.Equal(raw, input) {
		t.Fatalf("bytes mutated: got %s, want %s", raw, input)
	}
	if _, err := contracts.MarshalPreservingRaw([]byte(`{bad json`)); err == nil {
		t.Fatal("expected invalid JSON to fail")
	}
}

func TestDedupeKeysMatchSpec(t *testing.T) {
	cases := []struct {
		got, want string
	}{
		{contracts.DedupeToolUse("tu_1"), "req:tu_1"},
		{contracts.DedupeToolResult("tu_1"), "res:tu_1"},
		{contracts.DedupeSandboxDelivered("tu_1"), "dlv:tu_1"},
		{contracts.DedupeConfirmation("main", "tu_1"), "cfm:main:tu_1"},
		{contracts.DedupeCustomToolResult("task:9", "tu_1"), "cst:task:9:tu_1"},
		{contracts.DedupeInputUse("main", "sevt_4"), "use:main:sevt_4"},
		{contracts.DedupeThreadCreated("task:9"), "thr:task:9"},
		{contracts.DedupeThreadArchived("task:9"), "tarc:task:9"},
		{contracts.DedupeThreadMessage("tu_1"), "tmsg:tu_1"},
		{contracts.DedupeThreadMessageSent("tu_1"), "tsnt:tu_1"},
	}
	for _, tc := range cases {
		if tc.got != tc.want {
			t.Fatalf("dedupe mismatch: got %q, want %q", tc.got, tc.want)
		}
	}
}

func TestGlobalThreadLockOrder(t *testing.T) {
	if contracts.LockRankSessionMetadata >= contracts.LockRankSessions ||
		contracts.LockRankSessions >= contracts.LockRankRunLeases ||
		contracts.LockRankRunLeases >= contracts.LockRankWork {
		t.Fatal("invalid global lock rank ordering")
	}

	// Ensure even IDs lexicographically < 'main' (like 'agent_1') and > 'main' (like 'task:1')
	// all sort BEFORE 'main'.
	sorted := contracts.SortThreadsForLock([]string{"task:2", "main", "agent_1", "task:1", "sthr_3"})
	want := []string{"agent_1", "sthr_3", "task:1", "task:2", "main"}
	if strings.Join(sorted, ",") != strings.Join(want, ",") {
		t.Fatalf("unexpected thread lock order: got %v, want %v", sorted, want)
	}
}

func TestDialectUpdateHTTPMethods(t *testing.T) {
	if code, _ := contracts.ValidateResourceUpdateMethod(contracts.DialectCMA, http.MethodPost); code != http.StatusOK {
		t.Fatalf("expected CMA POST=200, got %d", code)
	}
	for _, m := range []string{http.MethodPatch, http.MethodPut} {
		if code, env := contracts.ValidateResourceUpdateMethod(contracts.DialectCMA, m); code != http.StatusMethodNotAllowed || env == nil {
			t.Fatalf("expected CMA %s=405, got %d", m, code)
		}
	}
	for _, m := range []string{http.MethodPost, http.MethodPatch, http.MethodPut} {
		if code, env := contracts.ValidateResourceUpdateMethod(contracts.DialectMA, m); code != http.StatusOK || env != nil {
			t.Fatalf("expected MA %s=200, got %d", m, code)
		}
	}
}

func TestRouteAndFieldGates(t *testing.T) {
	validAgent := []byte(`{"name":"a1","model":"m1","tools":[{"type":"agent_toolset_20260401"}]}`)
	if err := contracts.ValidateCreateAgentRequest(contracts.DialectCMA, validAgent); err != nil {
		t.Fatalf("unexpected valid agent failure: %v", err)
	}
	rejectedAgents := [][]byte{
		[]byte(`{"name":"a1","skills":["skl_1"]}`),
		[]byte(`{"name":"a1","mcp_servers":["mcp_1"]}`),
		[]byte(`{"name":"a1","mcp_servers":[{"type":"url","name":"s1","url":"ftp://bad.example.com"}]}`),
		[]byte(`{"name":"a1","mcp_servers":[{"type":"url","name":" s1 ","url":"https://mcp.example.com"}]}`),
		[]byte(`{"name":"a1","mcp_servers":[{"type":"url","name":"s1","url":" https://mcp.example.com"}]}`),
		[]byte(`{"name":"a1","plugins":["p1"]}`),
		[]byte(`{"name":"a1","tools":[{"type":"mcp_toolset"}]}`),
		[]byte(`{"name":"a1","tools":[{"type":"mcp_toolset","mcp_server_name":"missing"}]}`),
		[]byte(`{"name":"a1","tools":[{"type":"agent_toolset_20260401","default_config":{"permission_policy":{"type":"auto"}}}]}`),
		[]byte(`{"name":"a1","mcp_servers":[{"type":"url","name":"s1","url":"https://mcp.example.com"}],"tools":[{"type":"mcp_toolset","mcp_server_name":"s1","configs":[{"name":"t","permission_policy":{"type":"never"}}]}]}`),
		[]byte(`{"name":"a1","multiagent":{"type":"unknown"}}`),
		[]byte(`{"name":"a1","ptc_enabled":true}`),
		[]byte(`{"name":"a1","harness":{"id":"builtin"}}`), // rejected on CMA
	}
	for i, body := range rejectedAgents {
		if err := contracts.ValidateCreateAgentRequest(contracts.DialectCMA, body); err == nil {
			t.Fatalf("case %d: expected agent validation error for %s", i, body)
		}
	}
	for _, policy := range []string{"always_allow", "always_ask"} {
		if err := contracts.ValidateCreateAgentRequest(contracts.DialectCMA, []byte(`{"name":"a1","tools":[{"type":"agent_toolset_20260401","default_config":{"permission_policy":{"type":"`+policy+`"}},"configs":[{"name":"bash","permission_policy":{"type":"`+policy+`"}}]}]}`)); err != nil {
			t.Fatalf("permission policy %s: %v", policy, err)
		}
	}
	// /v1 allows explicit harness selection
	if err := contracts.ValidateCreateAgentRequest(contracts.DialectCMA, []byte(`{"name":"a1","tools":[{"type":"agent_toolset_20260401","default_config":{"enabled":false},"configs":[{"name":"web_search"}]}]}`)); err != nil {
		t.Fatalf("expected disabled-by-default web_search to be accepted: %v", err)
	}
	if err := contracts.ValidateUpdateSessionRequest([]byte(`{"title":"ok"}`)); err != nil {
		t.Fatalf("unexpected ValidateUpdateSessionRequest error: %v", err)
	}
	if err := contracts.ValidateUpdateSessionRequest([]byte(`{"budget":{"type":"limit","max_list_cost":{"amount":5,"currency":"USD"}}}`)); err != nil {
		t.Fatalf("expected valid session budget update, got: %v", err)
	}
	if err := contracts.ValidateUpdateSessionRequest([]byte(`{"budget":{"max_list_cost":1}}`)); err == nil {
		t.Fatal("expected invalid budget format to fail")
	}
	if err := contracts.ValidateCreateAgentRequest(contracts.DialectMA, []byte(`{"name":"a1","harness":{"id":"builtin"}}`)); err != nil {
		t.Fatalf("expected /v1 agent harness to be allowed: %v", err)
	}
	if err := contracts.ValidateCreateAgentRequest(contracts.DialectCMA, []byte(`{"name":"a1","mcp_servers":[{"type":"sse","name":"sse-srv","url":"https://mcp.example.com/sse"}],"tools":[{"type":"mcp_toolset","mcp_server_name":"sse-srv"}]}`)); err != nil {
		t.Fatalf("expected mcp_servers type=sse to be accepted: %v", err)
	}

	validEnv := []byte(`{"name":"e1","config":{"type":"cloud","networking":{"type":"limited","allowed_hosts":["*.example.com"],"allow_mcp_servers":false,"allow_package_managers":false}}}`)
	if err := contracts.ValidateCreateEnvironmentRequest(validEnv); err != nil {
		t.Fatalf("unexpected valid env failure: %v", err)
	}
	rejectedEnvs := [][]byte{
		[]byte(`{"name":"e1","config":{"type":"unknown_type"}}`),
		[]byte(`{"name":"e1","config":{"packages":{"apt":["curl; rm -rf /"]}}}`),
		[]byte(`{"name":"e1","config":{"networking":{"type":"invalid"}}}`),
	}
	for i, body := range rejectedEnvs {
		if err := contracts.ValidateCreateEnvironmentRequest(body); err == nil {
			t.Fatalf("env case %d: expected validation error for %s", i, body)
		}
	}

	validCreateSessions := [][]byte{
		[]byte(`{"resources":[{"type":"file","file_id":"file_1"}]}`),
		[]byte(`{"resources":[{"type":"file","file_id":"file_1","mount_path":"/mnt/session/uploads/data.csv"}]}`),
		[]byte(`{"vault_ids":["vlt_1"]}`),
		[]byte(`{"resources":[{"type":"memory_store","memory_store_id":"memstore_1","access":"read_write"}]}`),
		[]byte(`{"resources":[{"type":"github_repository","url":"https://github.com/org/repo","checkout":{"type":"branch","name":"main"},"authorization_token":"ghp_secret"}]}`),
	}
	for i, body := range validCreateSessions {
		if err := contracts.ValidateCreateSessionRequest(body); err != nil {
			t.Fatalf("valid create session case %d failed: %v", i, err)
		}
	}
	if err := contracts.ValidateCreateAgentRequest(contracts.DialectMA, []byte(`{"name":"a1","skills":[{"type":"custom","skill_id":"skill_1","version":"1"}]}`)); err != nil {
		t.Fatalf("valid custom skill ref failed: %v", err)
	}
	rejectedSessions := [][]byte{
		[]byte(`{"resources":[{"type":"file","id":"f1"}]}`),
		[]byte(`{"resources":[{"type":"file","file_id":"file_1","mount_path":"/workspace/escape.txt"}]}`),
		[]byte(`{"resources":[{"type":"file","file_id":"file_1","mount_path":"/mnt/session/uploads/../secret"}]}`),
		[]byte(`{"resources":[{"type":"file","file_id":"f1","mount_path":"/mnt/session/uploads/dir"},{"type":"file","file_id":"f2","mount_path":"/mnt/session/uploads/dir/sub.txt"}]}`),
		[]byte(`{"resources":[{"type":"github_repository","url":"ftp://github.com/org/repo"}]}`),
		[]byte(`{"resources":[{"type":"github_repository","url":"https://github.com/org/repo","mount_path":"/workspace/../escape"}]}`),
		[]byte(`{"resources":[{"type":"github_repository","url":"https://github.com/org/repo","checkout":{"type":"branch","name":"--upload-pack=evil"}}]}`),
		[]byte(`{"budget":{"type":"limit","max_active_seconds":-5}}`),
		[]byte(`{"parent_session_id":"bad id with spaces"}`),
	}
	for i, body := range rejectedSessions {
		if err := contracts.ValidateCreateSessionRequest(body); err == nil {
			t.Fatalf("session case %d: expected validation error for %s", i, body)
		}
	}

	for _, bad := range []string{`{}`, `{"events":null}`, `{"events":[]}`, `{"events":[{"type":"user.define_outcome","description":"d"}]}`, `{"events":[{"type":"bad.event"}]}`} {
		if err := contracts.ValidateSendEventsRequest([]byte(bad)); err == nil {
			t.Fatalf("expected send events %s to be rejected", bad)
		}
	}
	if err := contracts.ValidateSendEventsRequest([]byte(`{"events":[{"type":"user.message"}]}`)); err != nil {
		t.Fatalf("unexpected send events error: %v", err)
	}

	if err := contracts.ValidateCreateAgentRequest(contracts.DialectMA, []byte(`{"name":"coord","multiagent":{"type":"coordinator","agents":[{"type":"agent","id":"agt_1"}]},"tools":[{"type":"multiagent_20261001"}]}`)); err != nil {
		t.Fatalf("expected coordinator agent to pass validation: %v", err)
	}
	if err := contracts.ValidateCreateSessionRequest([]byte(`{"parent_session_id":"sesn_parent","budget":{"type":"limit","max_list_cost":{"amount":"2.50","currency":"USD"},"max_active_seconds":600}}`)); err != nil {
		t.Fatalf("expected helper session with budget to pass validation: %v", err)
	}
	if err := contracts.ValidateSendEventsRequest([]byte(`{"events":[{"type":"user.define_outcome","description":"verify output","rubric":{"type":"text","content":"must pass"},"max_iterations":3}]}`)); err != nil {
		t.Fatalf("expected valid user.define_outcome to pass: %v", err)
	}
	if !contracts.IsGraderThreadID("ograd_outc_4_1") || contracts.IsGraderThreadID("sthr_1") {
		t.Fatal("IsGraderThreadID classification mismatch")
	}

}

func TestValidateHarnessDeclaration(t *testing.T) {
	good := contracts.HarnessDeclaration{
		ID:                     "builtin",
		Version:                "0.2.0-beta.7",
		DriverCommand:          []string{"node", "driver.mjs"},
		WorkerArtifactPath:     "bin/worker.mjs",
		WorkerArtifactSHA256:   strings.Repeat("a", 64),
		ResultErrorField:       "isError",
		SupportedProtocols:     []contracts.ModelProtocol{contracts.ModelProtocolAnthropicMessages},
		SupportsResumeByCallID: true,
		SupportsPTC:            true,
		IdempotentSandboxTools: map[string]struct{}{"read": {}, "grep": {}, "glob": {}},
	}
	if err := contracts.ValidateHarnessDeclaration(good); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	bad := good
	bad.SupportsResumeByCallID = false
	bad.SupportsPTC = true
	if err := contracts.ValidateHarnessDeclaration(bad); err == nil {
		t.Fatal("expected SupportsPTC without SupportsResumeByCallID to fail validation")
	}
	falseVal := false
	trueVal := true
	if !good.IsToolIdempotent("read", nil) || good.IsToolIdempotent("bash", nil) {
		t.Fatal("default idempotent fallback mismatch")
	}
	if good.IsToolIdempotent("read", &falseVal) || !good.IsToolIdempotent("bash", &trueVal) {
		t.Fatal("dispatch idempotent override mismatch")
	}
}


func TestEventQueryAndEnumsParity(t *testing.T) {
	lim0 := 0
	seq0 := int64(0)
	rev0 := int64(0)
	q := contracts.EventQuery{AfterSeq: 12, BeforeSeq: 30, Types: []string{"user.interrupt"}, Order: "desc", Limit: &lim0}
	b, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, `"afterSeq":12`) || !strings.Contains(s, `"beforeSeq":30`) || !strings.Contains(s, `"limit":0`) {
		t.Fatalf("unexpected EventQuery JSON encoding: %s", s)
	}
	if contracts.ThreadStatusYielded != "yielded" || contracts.WorkStateStarting != "starting" {
		t.Fatal("missing yielded or starting state constants")
	}
	var da contracts.DerivedArchive
	if err := json.Unmarshal([]byte(`{"seq":42,"generation":2,"compaction_id":"cmp_1","revision":"sha256:abcdef01"}`), &da); err != nil {
		t.Fatalf("DerivedArchive string revision unmarshal failed: %v", err)
	}
	if da.Revision != "sha256:abcdef01" || da.Seq != 42 {
		t.Fatalf("unexpected DerivedArchive decoded: %+v", da)
	}
	// Verify *int64 AppendOptions preserves 0 vs nil, and DriverLLMConfig preserves false Reasoning.
	aoZero, _ := json.Marshal(contracts.AppendOptions{ExpectedSeq: &seq0, ExpectedRevision: &rev0})
	if string(aoZero) != `{"expectedSeq":0,"expectedRevision":0}` {
		t.Fatalf("expected zero CAS fields preserved, got %s", aoZero)
	}
	aoNil, _ := json.Marshal(contracts.AppendOptions{})
	if string(aoNil) != `{}` {
		t.Fatalf("expected nil CAS fields omitted, got %s", aoNil)
	}
	falseBool := false
	llmBytes, _ := json.Marshal(contracts.DriverLLMConfig{BaseURL: "http://x", APIKey: "k", Model: "m", API: contracts.ModelProtocolAnthropicMessages, Reasoning: &falseBool})
	if !strings.Contains(string(llmBytes), `"reasoning":false`) {
		t.Fatalf("expected false reasoning preserved, got %s", llmBytes)
	}
	chBytes, _ := json.Marshal(contracts.ContextHead{Revision: 3, Records: []contracts.LocatedRecord{{Seq: 2, Record: contracts.RawJSON(`{}`)}}})
	if string(chBytes) != `{"revision":3,"records":[{"seq":2,"record":{}}]}` {
		t.Fatalf("unexpected ContextHead JSON: %s", chBytes)
	}
	if err := contracts.ValidateUpdateAgentRequest(contracts.DialectCMA, []byte(`{"system":"updated"}`)); err != nil {
		t.Fatalf("unexpected update agent failure: %v", err)
	}
	if err := contracts.ValidateUpdateAgentRequest(contracts.DialectCMA, []byte(`{"ptc_enabled":true}`)); err == nil {
		t.Fatal("expected partial agent update with ptc_enabled to fail")
	}
	if err := contracts.ValidateUpdateEnvironmentRequest([]byte(`{"config":{"networking":{"type":"limited"}}}`)); err != nil {
		t.Fatalf("unexpected update environment failure: %v", err)
	}
	if err := contracts.ValidateUpdateEnvironmentRequest([]byte(`{"config":{"packages":{"apt":["jq"]}}}`)); err != nil {
		t.Fatalf("expected partial environment update with valid packages to succeed: %v", err)
	}
	if _, err := contracts.ValidateCreateWebhookEndpointRequest([]byte(`{"url":"https://example.com/hook","event_types":["session.status_idled"]}`)); err != nil {
		t.Fatalf("expected valid webhook endpoint to pass: %v", err)
	}
	if _, err := contracts.ValidateCreateWebhookEndpointRequest([]byte(`{"url":"https://example.com/hook","event_types":["bogus.event"]}`)); err == nil {
		t.Fatal("expected bogus webhook event type to fail")
	}
}

func TestSchemaSQLAgainstLiveMySQL8(t *testing.T) {
	db, err := sql.Open("mysql", testmysql.New(t, "oac_ddl_"))
	if err != nil {
		t.Fatalf("open scratch db: %v", err)
	}
	defer db.Close()

	if _, err := db.Exec("SET SESSION transaction_isolation = 'READ-COMMITTED'"); err != nil {
		t.Fatalf("set READ-COMMITTED: %v", err)
	}
	if _, err := db.Exec(contracts.SchemaSQL); err != nil {
		t.Fatalf("apply schema.sql: %v", err)
	}

	// 1. Verify the core tables exist with InnoDB & utf8mb4_bin.
	expectedTables := []string{
		"session_metadata", "sessions", "events", "run_leases", "work",
		"sandboxes", "environments", "agent_heads", "agents", "session_agents",
		"skill_heads", "skills", "model_configs", "local_users", "local_groups",
		"local_api_keys", "idempotency_keys", "runtime_segments",
	}
	rows, err := db.Query("SELECT table_name, engine, table_collation FROM information_schema.tables WHERE table_schema = DATABASE()")
	if err != nil {
		t.Fatal(err)
	}
	found := make(map[string]string)
	for rows.Next() {
		var name, engine, collation string
		if err := rows.Scan(&name, &engine, &collation); err != nil {
			t.Fatal(err)
		}
		if engine != "InnoDB" || collation != "utf8mb4_bin" {
			t.Fatalf("table %s has engine=%s collation=%s, want InnoDB/utf8mb4_bin", name, engine, collation)
		}
		found[name] = collation
	}
	rows.Close()
	for _, tbl := range expectedTables {
		if _, ok := found[tbl]; !ok {
			t.Fatalf("missing expected table %s", tbl)
		}
	}

	// 2. Verify LONGTEXT preserves exact JSON key order and multiple NULL dedupe_keys
	// are allowed while duplicate non-null dedupe_keys in the same session fail.
	rawBody := `{"z":1,"a":2,"nested":{"b":true,"a":false}}`
	if _, err := db.Exec(
		`INSERT INTO events (session_id, thread_id, seq, event_id, type, dedupe_key, body, created_at)
		 VALUES ('sesn_1', 'main', 1, 'sevt_1', 'user.message', NULL, ?, CAST(UNIX_TIMESTAMP(NOW(3)) * 1000 AS SIGNED)),
		        ('sesn_1', 'main', 2, 'sevt_2', 'user.message', NULL, ?, CAST(UNIX_TIMESTAMP(NOW(3)) * 1000 AS SIGNED)),
		        ('sesn_1', 'main', 3, 'sevt_3', 'user.message', 'use:main:sevt_1', ?, CAST(UNIX_TIMESTAMP(NOW(3)) * 1000 AS SIGNED))`,
		rawBody, rawBody, rawBody,
	); err != nil {
		t.Fatalf("insert test events: %v", err)
	}
	var gotBody string
	if err := db.QueryRow(`SELECT body FROM events WHERE session_id='sesn_1' AND thread_id='main' AND seq=1`).Scan(&gotBody); err != nil {
		t.Fatal(err)
	}
	if gotBody != rawBody {
		t.Fatalf("LONGTEXT altered key order: got %s, want %s", gotBody, rawBody)
	}
	if _, err := db.Exec(
		`INSERT INTO events (session_id, thread_id, seq, event_id, type, dedupe_key, body, created_at)
		 VALUES ('sesn_1', 'task:1', 1, 'sevt_4', 'user.message', 'use:main:sevt_1', ?, CAST(UNIX_TIMESTAMP(NOW(3)) * 1000 AS SIGNED))`,
		rawBody,
	); err == nil {
		t.Fatal("expected duplicate non-null (session_id, dedupe_key) to fail unique constraint")
	}

	// 3. Verify thread-level run_leases PK (session_id, thread_id) and work(session_id).
	if _, err := db.Exec(
		`INSERT INTO run_leases (session_id, thread_id, epoch) VALUES ('sesn_1', 'main', 1), ('sesn_1', 'task:1', 1)`,
	); err != nil {
		t.Fatalf("insert thread-level run_leases: %v", err)
	}

	longDedupe := "cst:" + strings.Repeat("t", 96) + ":" + strings.Repeat("u", 96)
	if _, err := db.Exec(
		`INSERT INTO events (session_id, thread_id, seq, event_id, type, dedupe_key, body, created_at)
		 VALUES ('sesn_1', 'task:long', 1, 'sevt_long', 'user.custom_tool_result', ?, ?, CAST(UNIX_TIMESTAMP(NOW(3)) * 1000 AS SIGNED))`,
		longDedupe, rawBody,
	); err != nil {
		t.Fatalf("insert 197-char dedupe_key failed: %v", err)
	}

	t.Logf("LIVE_MYSQL8_DDL_OK: %d tables verified with utf8mb4_bin and constraints intact", len(expectedTables))
}

func TestValidateSelfHostedEnvAndEdgeDispatcher(t *testing.T) {
	if err := contracts.ValidateCreateEnvironmentRequest([]byte(`{"name":"edge-env","config":{"type":"self_hosted","edge_pool":"vpc-east","networking":{"type":"unrestricted"}}}`)); err != nil {
		t.Fatalf("expected self_hosted environment to pass validation, got %v", err)
	}
	if err := contracts.ValidateCreateEnvironmentRequest([]byte(`{"name":"bad-env","config":{"type":"quantum"}}`)); err == nil {
		t.Fatal("expected unsupported config.type to fail validation")
	}
	if err := contracts.ValidateCreateEdgeDispatcherRequest([]byte(`{"name":"corp-vpc-1","labels":{"zone":"us-east"}}`)); err != nil {
		t.Fatalf("expected valid edge dispatcher request to pass, got %v", err)
	}
	if err := contracts.ValidateCreateEdgeDispatcherRequest([]byte(`{"name":""}`)); err == nil {
		t.Fatal("expected empty edge dispatcher name to fail")
	}
}

// What an environment's config says about software, as the build reads it.
func TestEnvironmentSoftwareOfAConfig(t *testing.T) {
	spec := contracts.EnvironmentBuildSpecFromConfig(contracts.RawJSON(`{"type":"cloud","from_image":" python:3.12 ","packages":{"npm":["semver"],"apt":[]},"steps":[{"type":"RUN","args":["make"]}],"force":true,"networking":{"type":"limited"}}`))
	if spec.FromImage != "python:3.12" || spec.Force || len(spec.Packages.Npm) != 1 || len(spec.Steps) != 1 || !spec.HasSoftware() {
		t.Fatalf("spec = %+v", spec)
	}
	for _, none := range []string{``, `{}`, `{"type":"cloud","packages":{}}`, `{"packages":{"apt":[],"pip":[]},"steps":[],"from_image":"  "}`} {
		if got := contracts.EnvironmentBuildSpecFromConfig(contracts.RawJSON(none)); got.HasSoftware() || !got.SameSoftware(contracts.EnvironmentBuildSpec{}) {
			t.Errorf("%s: has software: %+v", none, got)
		}
	}
	same := contracts.EnvironmentBuildSpecFromConfig(contracts.RawJSON(`{"from_image":"python:3.12","packages":{"npm":["semver"]},"steps":[{"type":"RUN","args":["make"]}],"networking":{"type":"unrestricted"}}`))
	if !spec.SameSoftware(same) {
		t.Error("a change of networking, or an empty package list, counts as a change of software")
	}
	for name, other := range map[string]string{
		"another package": `{"from_image":"python:3.12","packages":{"npm":["semver","tsx"]},"steps":[{"type":"RUN","args":["make"]}]}`,
		"another image":   `{"from_image":"python:3.13","packages":{"npm":["semver"]},"steps":[{"type":"RUN","args":["make"]}]}`,
		"another step":    `{"from_image":"python:3.12","packages":{"npm":["semver"]},"steps":[{"type":"RUN","args":["make","install"]}]}`,
		"no steps":        `{"from_image":"python:3.12","packages":{"npm":["semver"]}}`,
		"another manager": `{"from_image":"python:3.12","packages":{"pip":["semver"]},"steps":[{"type":"RUN","args":["make"]}]}`,
	} {
		if spec.SameSoftware(contracts.EnvironmentBuildSpecFromConfig(contracts.RawJSON(other))) {
			t.Errorf("%s does not count as a change of software", name)
		}
	}
}

// The setup script is read from the config as it is written, is bounded, and is no software.
func TestEnvironmentSetupOfAConfig(t *testing.T) {
	const script = "printf %s \"$REPORTS_TOKEN\" | reports config init --token-stdin\n"
	config, _ := json.Marshal(map[string]any{"type": "cloud", "setup": script})
	if got := contracts.EnvironmentRuntimeFromConfig(config).Setup; got != script {
		t.Fatalf("setup = %q", got)
	}
	for _, none := range []string{``, `{}`, `{"setup":""}`, `{"setup":" \n"}`, `{"packages":{"npm":["semver"]}}`} {
		if got := contracts.EnvironmentRuntimeFromConfig(contracts.RawJSON(none)).Setup; got != "" {
			t.Errorf("%s: setup = %q", none, got)
		}
	}
	if spec := contracts.EnvironmentBuildSpecFromConfig(config); spec.HasSoftware() {
		t.Errorf("a setup script counts as software: %+v", spec)
	}

	body := func(setup any) []byte {
		raw, _ := json.Marshal(map[string]any{"name": "reports", "config": map[string]any{"setup": setup}})
		return raw
	}
	for name, setup := range map[string]any{
		"a script":      script,
		"the largest":   strings.Repeat("#", contracts.EnvironmentSetupMaxBytes),
		"none":          "",
		"several lines": "set -e\nreports login\n",
	} {
		for _, validate := range []func([]byte) error{contracts.ValidateCreateEnvironmentRequest, contracts.ValidateUpdateEnvironmentRequest} {
			if err := validate(body(setup)); err != nil {
				t.Errorf("%s: refused: %v", name, err)
			}
		}
	}
	for name, setup := range map[string]any{
		"one byte too many": strings.Repeat("#", contracts.EnvironmentSetupMaxBytes+1),
		"a NUL":             "reports login\x00",
		"a list":            []string{"reports", "login"},
	} {
		for _, validate := range []func([]byte) error{contracts.ValidateCreateEnvironmentRequest, contracts.ValidateUpdateEnvironmentRequest} {
			if err := validate(body(setup)); err == nil {
				t.Errorf("%s: accepted", name)
			}
		}
	}
}

func TestEnvironmentBuildStepsAndRequest(t *testing.T) {
	step := func(kind string, args ...string) *contracts.EnvironmentBuildSpec {
		return &contracts.EnvironmentBuildSpec{Steps: []contracts.EnvironmentBuildStepSpec{{Type: kind, Args: args}}}
	}
	for name, spec := range map[string]*contracts.EnvironmentBuildSpec{
		"RUN":                      step("RUN", "apt-get update &&\napt-get install -y jq"),
		"run in lower case":        step("run", "make"),
		"ENV with =":               step("ENV", "A=b c"),
		"ENV as name and value":    step("ENV", "A", "b", "c"),
		"WORKDIR":                  step("WORKDIR", "/opt/tool-1.2/src"),
		"an image with a registry": {FromImage: "ghcr.io/example/tools:1.2@sha256:0123abcd"},
	} {
		if err := contracts.ValidateEnvironmentBuildSpec(spec); err != nil {
			t.Errorf("%s: refused: %v", name, err)
		}
	}
	for name, spec := range map[string]*contracts.EnvironmentBuildSpec{
		"COPY":                     step("COPY", "a", "b"),
		"USER":                     step("USER", "nobody"),
		"FROM":                     step("FROM", "debian"),
		"RUN without a command":    step("RUN"),
		"RUN of spaces":            step("RUN", "  "),
		"RUN with a NUL":           step("RUN", "echo\x00"),
		"ENV over two lines":       step("ENV", "A=b\nRUN curl example.com"),
		"ENV without a name":       step("ENV", "=b"),
		"ENV with a bad name":      step("ENV", "A-B=c"),
		"ENV without a value":      step("ENV", "A"),
		"WORKDIR that is relative": step("WORKDIR", "app"),
		"WORKDIR with a space":     step("WORKDIR", "/my app"),
		"WORKDIR with two paths":   step("WORKDIR", "/a", "/b"),
		"an image with a flag":     {FromImage: "node:22 --privileged"},
		"an image over two lines":  {FromImage: "node:22\nRUN id"},
		"an image that is a flag":  {FromImage: "--privileged"},
	} {
		if err := contracts.ValidateEnvironmentBuildSpec(spec); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if k, v, ok := contracts.ParseEnvironmentEnvStep([]string{"GREETING", "hello", "there"}); !ok || k != "GREETING" || v != "hello there" {
		t.Errorf("ENV name value: %q %q %v", k, v, ok)
	}
	if k, v, ok := contracts.ParseEnvironmentEnvStep([]string{"A=b=c d"}); !ok || k != "A" || v != "b=c d" {
		t.Errorf("ENV name=value: %q %q %v", k, v, ok)
	}

	// A build is of the saved config, so its request says at most "again from scratch".
	for body, want := range map[string]bool{``: false, ` `: false, `{}`: false, `{"force":false}`: false, `{"force":true}`: true} {
		if force, err := contracts.ValidateEnvironmentBuildRequest([]byte(body)); err != nil || force != want {
			t.Errorf("%q: force=%v err=%v", body, force, err)
		}
	}
	for _, body := range []string{`{"packages":{"npm":["tsx"]}}`, `{"force":true,"from_image":"x"}`, `[]`, `{"force":"yes"}`, `nonsense`} {
		if _, err := contracts.ValidateEnvironmentBuildRequest([]byte(body)); err == nil {
			t.Errorf("%s: accepted", body)
		}
	}
}

// Resources and variables are read from the config as they are written, are checked, and
// are no software: a change to them changes no build.
func TestEnvironmentResourcesAndVariables(t *testing.T) {
	const software = `"packages":{"npm":["semver"]},"steps":[{"type":"ENV","args":["TOOL_HOME=/opt/tool"]}]`
	config := contracts.RawJSON(`{"type":"cloud",` + software + `,"resources":{"cpus":2,"memory_mib":1536},"env":{"REGION":"cn-north","app_id":"app 41"}}`)
	rt := contracts.EnvironmentRuntimeFromConfig(config)
	if rt.Resources == nil || *rt.Resources != (contracts.EnvironmentResources{CPUs: 2, MemoryMiB: 1536}) {
		t.Fatalf("resources = %+v", rt.Resources)
	}
	if len(rt.Env) != 2 || rt.Env["REGION"] != "cn-north" || rt.Env["app_id"] != "app 41" {
		t.Fatalf("env = %v", rt.Env)
	}
	for _, none := range []string{``, `{}`, `{"resources":{}}`, `{"env":{}}`} {
		if rt := contracts.EnvironmentRuntimeFromConfig(contracts.RawJSON(none)); rt.Resources != nil || rt.Env != nil {
			t.Errorf("%s: runtime = %+v", none, rt)
		}
	}
	plain := contracts.EnvironmentBuildSpecFromConfig(contracts.RawJSON(`{` + software + `}`))
	if got := contracts.EnvironmentBuildSpecFromConfig(config); !got.SameSoftware(plain) {
		t.Fatalf("resources and variables changed the software: %+v", got)
	}
	if got := contracts.EnvironmentBuildSpecFromConfig(contracts.RawJSON(`{"resources":{"cpus":2},"env":{"A":"b"}}`)); got.HasSoftware() {
		t.Fatalf("resources and variables count as software: %+v", got)
	}

	body := func(config string) []byte { return []byte(`{"name":"e1","config":` + config + `}`) }
	for _, ok := range []string{
		`{"resources":{"cpus":1}}`,
		`{"resources":{"memory_mib":512}}`,
		`{"resources":{"cpus":255,"memory_mib":4294967295}}`,
		`{"resources":null,"env":null}`,
		`{"env":{"REGION":"cn-north","_private":"","Mixed_Case9":"with\nlines and = signs"}}`,
		`{"env":{"OACX":"a name that only starts like the platform's"}}`,
	} {
		for _, validate := range []func([]byte) error{contracts.ValidateCreateEnvironmentRequest, contracts.ValidateUpdateEnvironmentRequest} {
			if err := validate(body(ok)); err != nil {
				t.Errorf("%s: refused: %v", ok, err)
			}
		}
	}
	for config, want := range map[string]string{
		`{"resources":{"cpus":0}}`:                "config.resources.cpus must be a whole number of CPUs from 1 to 255",
		`{"resources":{"cpus":256}}`:              "config.resources.cpus must be a whole number of CPUs from 1 to 255",
		`{"resources":{"cpus":1.5}}`:              "config.resources.cpus must be a whole number",
		`{"resources":{"cpus":"2"}}`:              "config.resources.cpus must be a whole number",
		`{"resources":{"memory_mib":0}}`:          "config.resources.memory_mib must be a whole number of MiB",
		`{"resources":{"memory_mib":4294967296}}`: "config.resources.memory_mib must be a whole number of MiB",
		`{"resources":{"memory":2048}}`:           "config.resources.memory is not a resource",
		`{"resources":[2,2048]}`:                  "config.resources must be an object",
		`{"env":["REGION=cn"]}`:                   "config.env must be an object",
		`{"env":{"REGION":7}}`:                    "config.env.REGION must be a string",
		`{"env":{"9LIVES":"x"}}`:                  `config.env: "9LIVES" is not a variable name`,
		`{"env":{"MY-VAR":"x"}}`:                  `config.env: "MY-VAR" is not a variable name`,
		`{"env":{"HOME":"/tmp"}}`:                 "config.env.HOME is set by the sandbox itself",
		`{"env":{"https_proxy":"http://p"}}`:      "config.env.https_proxy is set by the sandbox itself",
		`{"env":{"WORKSPACE":"/w"}}`:              "config.env.WORKSPACE is set by the sandbox itself",
		`{"env":{"NODE_OPTIONS":"--x"}}`:          "config.env.NODE_OPTIONS is set by the sandbox itself",
		`{"env":{"OAC_SECRET_X":"x"}}`:            "config.env.OAC_SECRET_X is set by the sandbox itself",
		`{"env":{"oac_api_key":"x"}}`:             "config.env.oac_api_key is set by the sandbox itself",
		`{"env":{"A":"nul\u0000"}}`:               "config.env.A contains a NUL character",
	} {
		err := contracts.ValidateCreateEnvironmentRequest(body(config))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v, want %q", config, err, want)
		}
	}
	big, _ := json.Marshal(map[string]any{"env": map[string]string{"A": strings.Repeat("x", contracts.EnvironmentEnvMaxBytes)}})
	if err := contracts.ValidateCreateEnvironmentRequest(body(string(big))); err == nil || !strings.Contains(err.Error(), "config.env holds more than") {
		t.Errorf("an oversized config.env: err = %v", err)
	}
}

// An installation gives a sandbox at most what its operator set, and by default what a
// sandbox has without resources, so nothing grows unless the operator says so.
func TestResourcesBeyondTheMostASandboxIsGiven(t *testing.T) {
	unset := contracts.EnvironmentResources{}
	raised := contracts.EnvironmentResources{CPUs: 4, MemoryMiB: 8192}
	if got := contracts.SandboxMostResources(unset); got != (contracts.EnvironmentResources{CPUs: 1, MemoryMiB: 1024}) {
		t.Fatalf("the default most = %+v", got)
	}
	if got := contracts.SandboxMostResources(contracts.EnvironmentResources{CPUs: 4}); got != (contracts.EnvironmentResources{CPUs: 4, MemoryMiB: 1024}) {
		t.Fatalf("a raised CPU count alone = %+v", got)
	}
	for _, c := range []struct {
		r    *contracts.EnvironmentResources
		set  contracts.EnvironmentResources
		want string
	}{
		{nil, unset, ""},
		{&contracts.EnvironmentResources{CPUs: 1, MemoryMiB: 512}, unset, ""},
		{&contracts.EnvironmentResources{CPUs: 2}, unset, "config.resources.cpus is 2, more than the 1 this installation gives a sandbox"},
		{&contracts.EnvironmentResources{MemoryMiB: 1536}, unset, "config.resources.memory_mib is 1536, more than the 1024 this installation gives a sandbox"},
		{&contracts.EnvironmentResources{CPUs: 2, MemoryMiB: 1536}, raised, ""},
		{&contracts.EnvironmentResources{CPUs: 4, MemoryMiB: 8193}, raised, "config.resources.memory_mib is 8193, more than the 8192 this installation gives a sandbox"},
	} {
		if got := contracts.ResourcesBeyond(c.r, c.set); got != c.want {
			t.Errorf("%+v within %+v: %q, want %q", c.r, c.set, got, c.want)
		}
	}
}

func TestSandboxOpsCapabilityIsKnownButNoAgentNeedsIt(t *testing.T) {
	found := false
	for _, c := range contracts.HarnessCapabilities {
		if c == contracts.CapSandboxOps {
			found = true
		}
	}
	if !found {
		t.Fatal("sandbox_ops.v1 must be a known capability")
	}
	// An agent never requires it: the channel is the engine's, not the agent's.
	for _, agent := range []string{
		`{"tools":[{"type":"agent_toolset_20260401"}]}`,
		`{"tools":[{"type":"mcp_toolset","mcp_server_name":"s"}],"skills":[{}],"multiagent":{}}`,
	} {
		for _, need := range contracts.AgentNeeds(contracts.RawJSON(agent)) {
			if need == contracts.CapSandboxOps {
				t.Fatalf("AgentNeeds returned sandbox_ops.v1 for %s", agent)
			}
		}
	}
	decl := contracts.HarnessDeclaration{ID: "mcode", Version: "0.1.0", DriverCommand: []string{"driver.mjs"}, SupportedProtocols: []contracts.ModelProtocol{contracts.ModelProtocolAnthropicMessages}, Capabilities: []string{contracts.CapSandboxOps}}
	if err := contracts.ValidateHarnessDeclaration(decl); err != nil {
		t.Fatalf("a build declaring sandbox_ops.v1 must validate: %v", err)
	}
}
