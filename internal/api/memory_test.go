package api_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"bytes"
	"encoding/json"
	"io"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func TestHTTPMemoryStoresMemoriesVersionsAndSessionAttach(t *testing.T) {
	ctx := context.Background()
	db := openConsoleTestDB(t)
	es := store.NewEventStore(db, nil)
	bell := store.NewLocalDoorbell()
	previews := store.NewMemoryPreviewChannel()
	sl := store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell})
	agents := store.NewAgentRegistry(db, nil)
	skills := store.NewSkillRegistry(db, nil)
	envs := store.NewEnvironmentStore(db, nil)
	memStore := store.NewMemoryStore(db, nil)
	sessions := store.NewSessionMetadataStore(db, es, agents, envs, bell, nil)
	sessions.SetHarnessResolver(anyHarness)
	sessions.SetMemoryStore(memStore)
	idem := store.NewIdempotencyStore(db, nil)
	builtin, err := store.NewBuiltinAuthProvider(db, []byte("test-secret-32-bytes-minimum-len!"), nil)
	if err != nil {
		t.Fatal(err)
	}
	uA, _, err := builtin.CreateUser(ctx, "mem-a@example.com", "pass1234", "grp_a")
	if err != nil {
		t.Fatal(err)
	}
	uB, _, err := builtin.CreateUser(ctx, "mem-b@example.com", "pass1234", "grp_b")
	if err != nil {
		t.Fatal(err)
	}
	kA, err := builtin.CreateAPIKey(ctx, "grp_a", uA.UserID, "key-a", 0)
	if err != nil {
		t.Fatal(err)
	}
	kB, err := builtin.CreateAPIKey(ctx, "grp_b", uB.UserID, "key-b", 0)
	if err != nil {
		t.Fatal(err)
	}
	rawKeyA := kA.PlainKey
	rawKeyB := kB.PlainKey

	cp := &api.ControlPlane{
		Events:      es,
		Log:         sl,
		Doorbell:    bell,
		Previews:    previews,
		Agents:      agents,
		Skills:      skills,
		Memory:      memStore,
		Envs:        envs,
		Sessions:    sessions,
		Idempotency: idem,
		BuiltinAuth: builtin,
		Auth:        builtin,
	}
	srv := httptest.NewServer(cp.Handler())
	defer srv.Close()

	// 1. Create / list / retrieve / update memory_store.
	code, stObj, stRaw := memJSONReq(t, "POST", srv.URL+"/v1/memory_stores?beta=true", rawKeyA, map[string]any{
		"name":        "Project Docs",
		"description": "Shared workspace knowledge",
		"metadata":    map[string]any{"env": "prod", "drop": "soon"},
	})
	if code != http.StatusOK || stObj["type"] != "memory_store" {
		t.Fatalf("create memory_store failed: %d %s", code, stRaw)
	}
	storeID := stObj["id"].(string)

	// Cross-tenant isolation -> 404 for grp_b.
	code, _, _ = memJSONReq(t, "GET", srv.URL+"/v1/memory_stores/"+storeID, rawKeyB, nil)
	if code != http.StatusNotFound {
		t.Fatalf("expected 404 cross-tenant, got %d", code)
	}

	// Update store metadata patch (set null removes key).
	code, stUpd, stUpdRaw := memJSONReq(t, "POST", srv.URL+"/v1/memory_stores/"+storeID, rawKeyA, map[string]any{
		"name":     "Project Docs V2",
		"metadata": map[string]any{"drop": nil, "owner": "core"},
	})
	if code != http.StatusOK || stUpd["name"] != "Project Docs V2" {
		t.Fatalf("update store failed: %d %s", code, stUpdRaw)
	}
	metaMap := stUpd["metadata"].(map[string]any)
	if _, hasDrop := metaMap["drop"]; hasDrop || metaMap["owner"] != "core" {
		t.Fatalf("unexpected updated metadata: %+v", metaMap)
	}

	// 2. Memories CRUD + path conflict 409 + sha256 precondition 409 + depth=1 rollup.
	code, m1, m1Raw := memJSONReq(t, "POST", srv.URL+"/v1/memory_stores/"+storeID+"/memories?view=full", rawKeyA, map[string]any{
		"path":    "/guides/setup.md",
		"content": "step 1",
	})
	if code != http.StatusOK || m1["type"] != "memory" || m1["content"] != "step 1" {
		t.Fatalf("create memory m1 failed: %d %s", code, m1Raw)
	}
	mem1ID := m1["id"].(string)
	sha1 := m1["content_sha256"].(string)

	// Path overlap returns 409 memory_path_conflict_error with conflicting_memory_id + conflicting_path.
	code, errBody, errRaw := memJSONReq(t, "POST", srv.URL+"/v1/memory_stores/"+storeID+"/memories", rawKeyA, map[string]any{
		"path":    "/guides",
		"content": "conflict",
	})
	if code != http.StatusConflict {
		t.Fatalf("expected 409 on path conflict, got %d %s", code, errRaw)
	}
	errObj := errBody["error"].(map[string]any)
	if errObj["type"] != "memory_path_conflict_error" || errObj["conflicting_memory_id"] != mem1ID || errObj["conflicting_path"] != "/guides/setup.md" {
		t.Fatalf("unexpected conflict error payload: %s", errRaw)
	}

	_, _, _ = memJSONReq(t, "POST", srv.URL+"/v1/memory_stores/"+storeID+"/memories", rawKeyA, map[string]any{
		"path":    "/guides/deep/ops.md",
		"content": "deep ops",
	})
	_, _, _ = memJSONReq(t, "POST", srv.URL+"/v1/memory_stores/"+storeID+"/memories", rawKeyA, map[string]any{
		"path":    "/root.md",
		"content": "top",
	})

	// List depth=1 under /guides/ with view=basic (default).
	code, listObj, listRaw := memJSONReq(t, "GET", srv.URL+"/v1/memory_stores/"+storeID+"/memories?path_prefix=/guides/&depth=1", rawKeyA, nil)
	if code != http.StatusOK {
		t.Fatalf("list memories depth=1 failed: %d %s", code, listRaw)
	}
	items := listObj["data"].([]any)
	if len(items) != 2 {
		t.Fatalf("expected 2 items in /guides/ depth=1, got %s", listRaw)
	}
	it0 := items[0].(map[string]any)
	it1 := items[1].(map[string]any)
	if it0["type"] != "memory_prefix" || it0["path"] != "/guides/deep/" {
		t.Fatalf("expected memory_prefix /guides/deep/, got %s", listRaw)
	}
	if it1["type"] != "memory" || it1["path"] != "/guides/setup.md" || it1["content"] != nil {
		t.Fatalf("expected basic view setup.md with content=null, got %s", listRaw)
	}

	// Precondition failure -> 409 memory_precondition_failed_error.
	badSHA := strings.Repeat("a", 64)
	code, preErr, preRaw := memJSONReq(t, "POST", srv.URL+"/v1/memory_stores/"+storeID+"/memories/"+mem1ID, rawKeyA, map[string]any{
		"content": "step 2",
		"precondition": map[string]any{
			"type":           "content_sha256",
			"content_sha256": badSHA,
		},
	})
	if code != http.StatusConflict || preErr["error"].(map[string]any)["type"] != "memory_precondition_failed_error" {
		t.Fatalf("expected 409 precondition failed, got %d %s", code, preRaw)
	}

	// Valid precondition update succeeds.
	sum2 := sha256.Sum256([]byte("step 2"))
	code, m1Upd, m1UpdRaw := memJSONReq(t, "POST", srv.URL+"/v1/memory_stores/"+storeID+"/memories/"+mem1ID+"?view=full", rawKeyA, map[string]any{
		"content": "step 2",
		"precondition": map[string]any{
			"type":           "content_sha256",
			"content_sha256": sha1,
		},
	})
	if code != http.StatusOK || m1Upd["content_sha256"] != hex.EncodeToString(sum2[:]) {
		t.Fatalf("valid precondition update failed: %d %s", code, m1UpdRaw)
	}

	// 3. Memory versions list + redact.
	code, versObj, versRaw := memJSONReq(t, "GET", srv.URL+"/v1/memory_stores/"+storeID+"/memory_versions?memory_id="+mem1ID+"&view=full", rawKeyA, nil)
	if code != http.StatusOK {
		t.Fatalf("list versions failed: %d %s", code, versRaw)
	}
	vers := versObj["data"].([]any)
	if len(vers) != 2 {
		t.Fatalf("expected 2 versions, got %s", versRaw)
	}
	ver0 := vers[0].(map[string]any)
	ver0ID := ver0["id"].(string)
	if by := ver0["created_by"].(map[string]any); by["type"] != "api_actor" || by["api_key_id"] != kA.KeyID {
		t.Fatalf("created_by should name the key that wrote it (%s), got %s", kA.KeyID, versRaw)
	}
	code, redObj, redRaw := memJSONReq(t, "POST", srv.URL+"/v1/memory_stores/"+storeID+"/memory_versions/"+ver0ID+"/redact", rawKeyA, map[string]any{})
	if code != http.StatusOK || redObj["redacted_at"] == nil || redObj["content"] != nil || redObj["path"] != nil {
		t.Fatalf("redact failed: %d %s", code, redRaw)
	}

	// 4. Attach memory_store resource on session via POST /v1/sessions/{id}/resources & delete memory + archive store.
	_, err = agents.CreateOrUpdateAgent(ctx, "grp_a", "agt_mem_api", nil, func(id string, ver int64) (contracts.RawJSON, error) {
		return contracts.RawJSON(`{"id":"agt_mem_api","version":1,"name":"mem-api","model":{"id":"m1"}}`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	envRec, err := envs.Create(ctx, "grp_a", "env_mem_api", "", "cloud", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	code, sessObj, sessRaw := memJSONReq(t, "POST", srv.URL+"/v1/sessions", rawKeyA, map[string]any{
		"agent":          "agt_mem_api",
		"environment_id": envRec.EnvID,
	})
	if code != http.StatusOK {
		t.Fatalf("create session: %d %s", code, sessRaw)
	}
	sessID := sessObj["id"].(string)

	// Omitted view on POST /memories returns content: null (basic view default per SDK).
	code, mBasic, mBasicRaw := memJSONReq(t, "POST", srv.URL+"/v1/memory_stores/"+storeID+"/memories", rawKeyA, map[string]any{
		"path":    "/default_basic.md",
		"content": "hidden in basic view",
	})
	if code != http.StatusOK || mBasic["content"] != nil {
		t.Fatalf("expected content=null on default POST /memories, got %d %s", code, mBasicRaw)
	}

	// Attach omitting access defaults to read_write; verify GET /v1/sessions?memory_store_id= filters properly.
	code, resObj, resRaw := memJSONReq(t, "POST", srv.URL+"/v1/sessions/"+sessID+"/resources", rawKeyA, map[string]any{
		"type":            "memory_store",
		"memory_store_id": storeID,
		"instructions":    "Remember project steps",
	})
	if code != http.StatusOK || resObj["type"] != "memory_store" || resObj["access"] != "read_write" || resObj["mount_path"] != "/mnt/memory/project-docs-v2" {
		t.Fatalf("attach memory_store resource failed: %d %s", code, resRaw)
	}
	resID := resObj["id"].(string)

	code, filteredSess, filteredRaw := memJSONReq(t, "GET", srv.URL+"/v1/sessions?memory_store_id="+storeID, rawKeyA, nil)
	if code != http.StatusOK || len(filteredSess["data"].([]any)) != 1 {
		t.Fatalf("expected 1 session filtered by memory_store_id, got %d %s", code, filteredRaw)
	}
	code, emptySess, emptyRaw := memJSONReq(t, "GET", srv.URL+"/v1/sessions?memory_store_id=memstore_other", rawKeyA, nil)
	if code != http.StatusOK || len(emptySess["data"].([]any)) != 0 {
		t.Fatalf("expected 0 sessions for unmatched memory_store_id, got %d %s", code, emptyRaw)
	}

	code, resDel, resDelRaw := memJSONReq(t, "DELETE", srv.URL+"/v1/sessions/"+sessID+"/resources/"+resID, rawKeyA, nil)
	if code != http.StatusOK || resDel["type"] != "session_resource_deleted" {
		t.Fatalf("delete session memory resource failed: %d %s", code, resDelRaw)
	}

	// Archive store & verify include_archived + delete memory expected_content_sha256 + delete store.
	code, archObj, archRaw := memJSONReq(t, "POST", srv.URL+"/v1/memory_stores/"+storeID+"/archive", rawKeyA, map[string]any{})
	if code != http.StatusOK || archObj["archived_at"] == nil {
		t.Fatalf("archive store failed: %d %s", code, archRaw)
	}
	code, lsDef, _ := memJSONReq(t, "GET", srv.URL+"/v1/memory_stores", rawKeyA, nil)
	code2, lsAll, _ := memJSONReq(t, "GET", srv.URL+"/v1/memory_stores?include_archived=true", rawKeyA, nil)
	if code != http.StatusOK || len(lsDef["data"].([]any)) != 0 || code2 != http.StatusOK || len(lsAll["data"].([]any)) != 1 {
		t.Fatalf("include_archived filter mismatch def=%+v all=%+v", lsDef, lsAll)
	}
	code, memDel, memDelRaw := memJSONReq(t, "DELETE", srv.URL+"/v1/memory_stores/"+storeID+"/memories/"+mem1ID+"?expected_content_sha256="+m1Upd["content_sha256"].(string), rawKeyA, nil)
	if code != http.StatusOK || memDel["type"] != "memory_deleted" {
		t.Fatalf("delete memory failed: %d %s", code, memDelRaw)
	}
	code, stDel, stDelRaw := memJSONReq(t, "DELETE", srv.URL+"/v1/memory_stores/"+storeID, rawKeyA, nil)
	if code != http.StatusOK || stDel["type"] != "memory_store_deleted" {
		t.Fatalf("delete store failed: %d %s", code, stDelRaw)
	}
}

func memJSONReq(t *testing.T, method, url, key string, body any) (int, map[string]any, string) {
	t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("x-api-key", key)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	return resp.StatusCode, m, string(raw)
}
