package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

func memStrPtr(s string) *string { return &s }

func memSha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestMemoryStoresMemoriesVersionsAndConflictPreconditions(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()

	ms := NewMemoryStore(db, nil)

	// 1. Store CRUD + metadata patch + archive + unarchive.
	st, err := ms.CreateStore(ctx, "grp_a", "Customer Facts", "Persistent facts", contracts.RawJSON(`{"env":"prod","keep":"yes"}`))
	if err != nil {
		t.Fatalf("CreateStore: %v", err)
	}
	if st.Name != "Customer Facts" || !strings.HasPrefix(st.MemoryStoreID, "memstore_") {
		t.Fatalf("unexpected store: %+v", st)
	}
	if _, err := ms.CreateStore(ctx, "grp_a", "   ", "", nil); !errors.As(err, new(*InvalidInputError)) {
		t.Fatalf("expected InvalidInputError on blank store name, got %v", err)
	}

	// Patch metadata (set + delete key).
	st, err = ms.UpdateStore(ctx, "grp_a", st.MemoryStoreID, memStrPtr("Customer Facts V2"), nil, map[string]*string{
		"env":  nil,
		"team": memStrPtr("core"),
	})
	if err != nil {
		t.Fatalf("UpdateStore: %v", err)
	}
	if st.Name != "Customer Facts V2" || strings.Contains(string(st.MetadataJSON), `"env"`) || !strings.Contains(string(st.MetadataJSON), `"team":"core"`) {
		t.Fatalf("unexpected updated store: %+v meta=%s", st, st.MetadataJSON)
	}

	// 2. Memories CRUD + path overlap 409 + content_sha256 optimistic lock.
	m1, err := ms.CreateMemory(ctx, "grp_a", st.MemoryStoreID, "/prefs/theme.md", "dark\n", "full", map[string]any{"type": "user", "id": "u1"})
	if err != nil {
		t.Fatalf("CreateMemory m1: %v", err)
	}
	if m1.Path != "/prefs/theme.md" || m1.Content == nil || *m1.Content != "dark\n" || m1.ContentSHA256 != memSha256Hex("dark\n") {
		t.Fatalf("unexpected m1: %+v", m1)
	}

	// Prefix conflict: /prefs cannot coexist with /prefs/theme.md, nor /prefs/theme.md/sub.
	var conflictErr *MemoryPathConflictError
	if _, err := ms.CreateMemory(ctx, "grp_a", st.MemoryStoreID, "/prefs", "x", "basic", nil); !errors.As(err, &conflictErr) {
		t.Fatalf("expected MemoryPathConflictError on /prefs prefix, got %v", err)
	} else if conflictErr.ConflictingMemoryID != m1.MemoryID || conflictErr.ConflictingPath != "/prefs/theme.md" {
		t.Fatalf("unexpected conflict details: %+v", conflictErr)
	}
	if _, err := ms.CreateMemory(ctx, "grp_a", st.MemoryStoreID, "/prefs/theme.md/sub", "x", "basic", nil); !errors.As(err, &conflictErr) {
		t.Fatalf("expected MemoryPathConflictError on /prefs/theme.md/sub, got %v", err)
	}

	if _, err := ms.CreateMemory(ctx, "grp_a", st.MemoryStoreID, "/notes/todo.md", "buy milk", "full", nil); err != nil {
		t.Fatalf("CreateMemory /notes/todo.md: %v", err)
	}
	if _, err := ms.CreateMemory(ctx, "grp_a", st.MemoryStoreID, "/notes/sub/item.md", "nested", "full", nil); err != nil {
		t.Fatalf("CreateMemory /notes/sub/item.md: %v", err)
	}

	// List with depth=1 rollup under /notes -> /notes/todo.md (memory) + /notes/sub (memory_prefix).
	items, _, err := ms.ListMemories(ctx, "grp_a", st.MemoryStoreID, "/notes/", 1, "basic", "", 20)
	if err != nil {
		t.Fatalf("ListMemories depth=1: %v", err)
	}
	if len(items) != 2 || !items[0].PrefixOnly || items[0].PrefixPath != "/notes/sub/" || items[1].PrefixOnly || items[1].Memory.Path != "/notes/todo.md" || items[1].Memory.Content != nil {
		t.Fatalf("unexpected depth=1 rollup items: %+v", items)
	}

	// Precondition failure vs idempotent same-content update vs matching precondition.
	wrongSHA := "0000000000000000000000000000000000000000000000000000000000000000"
	if _, err := ms.UpdateMemory(ctx, "grp_a", st.MemoryStoreID, m1.MemoryID, nil, memStrPtr("light\n"), &wrongSHA, "full", nil); !errors.As(err, new(*MemoryPreconditionFailedError)) {
		t.Fatalf("expected MemoryPreconditionFailedError, got %v", err)
	}
	m1Updated, err := ms.UpdateMemory(ctx, "grp_a", st.MemoryStoreID, m1.MemoryID, nil, memStrPtr("light\n"), &m1.ContentSHA256, "full", nil)
	if err != nil || m1Updated.Content == nil || *m1Updated.Content != "light\n" {
		t.Fatalf("UpdateMemory failed: m=%+v err=%v", m1Updated, err)
	}
	// Idempotent same-content + same-path update succeeds even without precondition and doesn't lose state.
	m1Idem, err := ms.UpdateMemory(ctx, "grp_a", st.MemoryStoreID, m1.MemoryID, memStrPtr("/prefs/theme.md"), memStrPtr("light\n"), &m1Updated.ContentSHA256, "basic", nil)
	if err != nil || m1Idem.MemoryVersionID != m1Updated.MemoryVersionID || m1Idem.Content != nil {
		t.Fatalf("unexpected idempotent update: m=%+v err=%v", m1Idem, err)
	}

	// 3. Versions + redact (clears path, content, sha256, size).
	vers, _, err := ms.ListMemoryVersions(ctx, "grp_a", st.MemoryStoreID, m1.MemoryID, "full", "", 20)
	if err != nil || len(vers) != 2 {
		t.Fatalf("expected 2 versions for m1, got len=%d err=%v", len(vers), err)
	}
	redacted, err := ms.RedactMemoryVersion(ctx, "grp_a", st.MemoryStoreID, vers[0].MemoryVersionID, map[string]any{"type": "admin"})
	if err != nil {
		t.Fatalf("RedactMemoryVersion: %v", err)
	}
	if redacted.RedactedAt == nil || redacted.Path != nil || redacted.Content != nil || redacted.ContentSHA256 != nil || redacted.ContentSizeBytes != nil {
		t.Fatalf("expected redacted fields nulled, got %+v", redacted)
	}

	// 4. Archive store: writes rejected, reads & DeleteMemory allowed!
	arch, err := ms.ArchiveStore(ctx, "grp_a", st.MemoryStoreID)
	if err != nil || arch.ArchivedAt == nil {
		t.Fatalf("ArchiveStore: %+v err=%v", arch, err)
	}
	// Archived store is hidden from default ListStores unless includeArchived=true.
	activeList, _, _ := ms.ListStores(ctx, "grp_a", false, "", 20)
	allList, _, _ := ms.ListStores(ctx, "grp_a", true, "", 20)
	if len(activeList) != 0 || len(allList) != 1 {
		t.Fatalf("unexpected archived listing active=%d all=%d", len(activeList), len(allList))
	}
	if _, err := ms.CreateMemory(ctx, "grp_a", st.MemoryStoreID, "/blocked.md", "x", "basic", nil); !errors.As(err, new(*InvalidInputError)) {
		t.Fatalf("expected InvalidInputError creating memory in archived store, got %v", err)
	}
	// DeleteMemory on archived store checks wrong sha -> 409, right sha -> succeeds.
	if err := ms.DeleteMemory(ctx, "grp_a", st.MemoryStoreID, m1.MemoryID, &wrongSHA, nil); !errors.As(err, new(*MemoryPreconditionFailedError)) {
		t.Fatalf("expected MemoryPreconditionFailedError on DeleteMemory, got %v", err)
	}
	if err := ms.DeleteMemory(ctx, "grp_a", st.MemoryStoreID, m1.MemoryID, &m1Updated.ContentSHA256, nil); err != nil {
		t.Fatalf("DeleteMemory on archived store should succeed: %v", err)
	}
	if err := ms.DeleteStore(ctx, "grp_a", st.MemoryStoreID); err != nil {
		t.Fatalf("DeleteStore: %v", err)
	}
	if _, err := ms.GetStore(ctx, "grp_a", st.MemoryStoreID); !errors.As(err, new(*ResourceNotFoundError)) {
		t.Fatalf("expected ResourceNotFoundError after DeleteStore, got %v", err)
	}
}

func TestSessionMemoryMountWorkQueueAndSyncFromSession(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()

	es := NewEventStore(db, nil)
	bell := NewLocalDoorbell()
	sl := NewSessionLog(es, SessionLogOptions{Doorbell: bell})
	ar := NewAgentRegistry(db, nil)
	envs := NewEnvironmentStore(db, nil)
	ms := NewMemoryStore(db, nil)
	sms := NewSessionMetadataStore(db, es, ar, envs, bell, nil)
	sms.SetHarnessResolver(testHarness)
	sms.SetMemoryStore(ms)
	wq := NewWorkQueue(db, es, sl, bell, WorkQueueOptions{WorkSecret: []byte("0123456789abcdef0123456789abcdef")})

	_, err := ar.CreateOrUpdateAgent(ctx, "grp_a", "agt_mem", nil, func(id string, ver int64) (contracts.RawJSON, error) {
		return contracts.RawJSON(`{"id":"agt_mem","version":1,"name":"mem-agent","model":{"id":"m1"}}`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	envRec, err := envs.Create(ctx, "grp_a", "e_mem", "", "cloud", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Two stores with identical slugified name -> /mnt/memory/shared-notes & /mnt/memory/shared-notes-2.
	st1, err := ms.CreateStore(ctx, "grp_a", "Shared Notes", "Primary notes", nil)
	if err != nil {
		t.Fatal(err)
	}
	st2, err := ms.CreateStore(ctx, "grp_a", "shared notes", "Secondary readonly notes", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ms.CreateMemory(ctx, "grp_a", st1.MemoryStoreID, "/seed.md", "initial seed\n", "full", nil); err != nil {
		t.Fatal(err)
	}

	sess, err := sms.CreateSession(ctx, CreateSessionInput{
		GroupID:       "grp_a",
		AgentRef:      contracts.AgentRef{ID: "agt_mem"},
		EnvironmentID: envRec.EnvID,
		ResourcesJSON: contracts.RawJSON(`[` +
			`{"type":"memory_store","memory_store_id":"` + st1.MemoryStoreID + `","access":"read_write","instructions":"Save findings"},` +
			`{"type":"memory_store","memory_store_id":"` + st2.MemoryStoreID + `","access":"read_only"}` +
			`]`),
	})
	if err != nil {
		t.Fatalf("CreateSession with memory stores: %v", err)
	}
	list, err := sms.ListSessionResources(ctx, "grp_a", sess.SessionID)
	if err != nil || len(list) != 2 {
		t.Fatalf("ListSessionResources: len=%d err=%v", len(list), err)
	}
	if list[0].MountPath != "/mnt/memory/shared-notes" || list[1].MountPath != "/mnt/memory/shared-notes-2" {
		t.Fatalf("unexpected dedup mount paths: %+v", list)
	}
	// Duplicate attach via AddSessionMemoryResource returns ConflictError.
	if _, err := sms.AddSessionMemoryResource(ctx, "grp_a", sess.SessionID, st1.MemoryStoreID, "read_write", ""); !errors.As(err, new(*ConflictError)) {
		t.Fatalf("expected ConflictError on duplicate memory_store attach, got %v", err)
	}
	// System prompt suffix renders mount path and existing seed file.
	promptSuffix := sms.RenderSessionMemoryPrompt(ctx, "grp_a", sess.SessionID)
	if !strings.Contains(promptSuffix, "/mnt/memory/shared-notes/seed.md") || !strings.Contains(promptSuffix, "Save findings") {
		t.Fatalf("unexpected memory prompt suffix: %s", promptSuffix)
	}

	// Enqueue sandbox tool work & verify WorkQueue.Poll populates MemoryMounts.
	head := sl.Bind(contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: contracts.MainThreadID}, nil)
	if wrote, err := head.RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use",
		Body: contracts.RawJSON(`{"tool_use_id":"tu_mem_1","name":"bash","tool_name":"bash","input":{"command":"ls"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
	}); err != nil || !wrote {
		t.Fatalf("RequestTool: wrote=%v err=%v", wrote, err)
	}
	work, err := wq.Poll(ctx, "disp-mem", 100, 10_000, 10_000)
	if err != nil || work == nil {
		t.Fatalf("WorkQueue.Poll: work=%+v err=%v", work, err)
	}
	if len(work.Spec.MemoryMounts) != 2 {
		t.Fatalf("expected 2 MemoryMounts, got %+v", work.Spec.MemoryMounts)
	}
	if work.Spec.MemoryMounts[0].MountPath != "/mnt/memory/shared-notes" || len(work.Spec.MemoryMounts[0].Files) != 1 || work.Spec.MemoryMounts[0].Files[0].Path != "/seed.md" {
		t.Fatalf("unexpected MemoryMounts[0]: %+v", work.Spec.MemoryMounts[0])
	}

	// SyncFromSession: update seed.md, create learned.md, and check session_actor attribution.
	sync := contracts.MemorySync{
		GroupID: "grp_a", SessionID: sess.SessionID, StoreID: st1.MemoryStoreID,
		Base:  map[string]string{"/seed.md": work.Spec.MemoryMounts[0].Files[0].SHA256},
		Files: map[string]string{"/seed.md": "updated seed\n", "/learned.md": "new knowledge\n"},
	}
	res, err := ms.SyncFromSession(ctx, sync)
	if err != nil {
		t.Fatalf("SyncFromSession: %v", err)
	}
	files, err := ms.ListAllActiveFiles(ctx, "grp_a", st1.MemoryStoreID)
	if err != nil || len(files) != 2 || files[0].Path != "/learned.md" || files[1].Path != "/seed.md" || files[1].Content != "updated seed\n" {
		t.Fatalf("unexpected files after sync: %+v err=%v", files, err)
	}
	vers, _, err := ms.ListMemoryVersions(ctx, "grp_a", st1.MemoryStoreID, "", "full", "", 20)
	if err != nil || len(vers) != 3 {
		t.Fatalf("expected 3 total versions (seed create + seed update + learned create), got %d err=%v", len(vers), err)
	}
	if !strings.Contains(string(vers[0].CreatedByJSON), `"session_actor"`) || !strings.Contains(string(vers[0].CreatedByJSON), sess.SessionID) {
		t.Fatalf("expected session_actor attribution, got %s", vers[0].CreatedByJSON)
	}

	// SyncFromSession removes missing files (soft delete).
	sync.Base, sync.Files = res.Base, map[string]string{"/learned.md": "new knowledge\n"}
	if _, err := ms.SyncFromSession(ctx, sync); err != nil {
		t.Fatalf("SyncFromSession delete: %v", err)
	}
	files, err = ms.ListAllActiveFiles(ctx, "grp_a", st1.MemoryStoreID)
	if err != nil || len(files) != 1 || files[0].Path != "/learned.md" {
		t.Fatalf("expected only /learned.md remaining after delete sync, got %+v err=%v", files, err)
	}
}

func TestMemoryNFCValidationDefaultAccessAndOversizedPreserve(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()

	es := NewEventStore(db, nil)
	bell := NewLocalDoorbell()
	ar := NewAgentRegistry(db, nil)
	envs := NewEnvironmentStore(db, nil)
	ms := NewMemoryStore(db, nil)
	sms := NewSessionMetadataStore(db, es, ar, envs, bell, nil)
	sms.SetHarnessResolver(testHarness)
	sms.SetMemoryStore(ms)

	_, err := ar.CreateOrUpdateAgent(ctx, "grp_nfc", "agt_nfc", nil, func(id string, ver int64) (contracts.RawJSON, error) {
		return contracts.RawJSON(`{"id":"agt_nfc","version":1,"name":"nfc","model":{"id":"m1"}}`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	envRec, err := envs.Create(ctx, "grp_nfc", "e_nfc", "", "cloud", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	st, err := ms.CreateStore(ctx, "grp_nfc", "NFC Store", "", nil)
	if err != nil {
		t.Fatal(err)
	}

	// Non-NFC path (cafe + combining acute accent) must fail validation.
	nfdPath := "/cafe\u0301.md"
	if _, err := ms.CreateMemory(ctx, "grp_nfc", st.MemoryStoreID, nfdPath, "data", "basic", nil); !errors.As(err, new(*contracts.ValidationError)) {
		t.Fatalf("expected InvalidInputError on non-NFC path, got %v", err)
	}

	// Omitted access defaults to read_write in CreateSession & AddSessionMemoryResource.
	sess, err := sms.CreateSession(ctx, CreateSessionInput{
		GroupID:       "grp_nfc",
		AgentRef:      contracts.AgentRef{ID: "agt_nfc"},
		EnvironmentID: envRec.EnvID,
		ResourcesJSON: contracts.RawJSON(`[{"type":"memory_store","memory_store_id":"` + st.MemoryStoreID + `"}]`),
	})
	if err != nil {
		t.Fatalf("CreateSession with omitted access: %v", err)
	}
	resList, err := sms.ListSessionResources(ctx, "grp_nfc", sess.SessionID)
	if err != nil || len(resList) != 1 || resList[0].Access != "read_write" {
		t.Fatalf("expected default access=read_write, got %+v err=%v", resList, err)
	}

	if _, err := ms.CreateMemory(ctx, "grp_nfc", st.MemoryStoreID, "/notes/big.md", "small\n", "basic", nil); err != nil {
		t.Fatal(err)
	}
	// A file grown too large to be a memory, or no longer text, is still there: the store keeps
	// what it has.
	for _, in := range []contracts.MemorySync{{Unread: []string{"/notes"}}, {Files: map[string]string{"/notes/big.md": "\xff"}}} {
		in.GroupID, in.SessionID, in.StoreID = "grp_nfc", sess.SessionID, st.MemoryStoreID
		in.Base = map[string]string{"/notes/big.md": sha256Hex("small\n")}
		if _, err := ms.SyncFromSession(ctx, in); err != nil {
			t.Fatalf("SyncFromSession: %v", err)
		}
		files, err := ms.ListAllActiveFiles(ctx, "grp_nfc", st.MemoryStoreID)
		if err != nil || len(files) != 1 || files[0].Content != "small\n" {
			t.Fatalf("expected /notes/big.md kept, got %+v err=%v", files, err)
		}
	}
}

// Two sandboxes hold copies of one store. What one of them did not change must not undo what
// the other did, and a file both changed settles as the managed service settles it.
func TestSyncFromSessionKeepsOtherWritersChanges(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()
	ms := NewMemoryStore(db, nil)

	const gone = "-" // no such file
	for _, tc := range []struct {
		name                 string
		base, store, sandbox string // what they agreed on, and what each side has now
		wantStore, wantPull  string // the store afterwards; what the sandbox is told, "" for nothing
	}{
		{"nobody changed it", "v1", "v1", "v1", "v1", ""},
		{"changed in the sandbox", "v1", "v1", "v2", "v2", ""},
		{"deleted in the sandbox", "v1", "v1", gone, gone, ""},
		{"created in the sandbox", gone, gone, "v1", "v1", ""},
		{"changed in the store", "v1", "v2", "v1", "v2", "v2"},
		{"deleted in the store", "v1", gone, "v1", gone, gone},
		{"created in the store", gone, "v1", gone, "v1", "v1"},
		{"changed in both", "v1", "v2", "v3", "v2", "v2"},
		{"changed alike in both", "v1", "v2", "v2", "v2", ""},
		{"created in both", gone, "v1", "v2", "v1", "v1"},
		{"changed in the store, deleted in the sandbox", "v1", "v2", gone, "v2", "v2"},
		{"deleted in the store, changed in the sandbox", "v1", gone, "v2", "v2", ""},
		{"deleted in both", "v1", gone, gone, gone, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, err := ms.CreateStore(ctx, "grp_a", tc.name, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			in := contracts.MemorySync{GroupID: "grp_a", SessionID: "sess_b", StoreID: st.MemoryStoreID,
				Base: map[string]string{}, Files: map[string]string{}}
			if tc.store != gone {
				if _, err := ms.CreateMemory(ctx, "grp_a", st.MemoryStoreID, "/a.md", tc.store, "basic", nil); err != nil {
					t.Fatal(err)
				}
			}
			if tc.base != gone {
				in.Base["/a.md"] = sha256Hex(tc.base)
			}
			if tc.sandbox != gone {
				in.Files["/a.md"] = tc.sandbox
			}
			// The second round is a sandbox that could not carry out the first one's result.
			for round := 1; round <= 2; round++ {
				res, err := ms.SyncFromSession(ctx, in)
				if err != nil {
					t.Fatal(err)
				}
				files, err := ms.ListAllActiveFiles(ctx, "grp_a", st.MemoryStoreID)
				if err != nil {
					t.Fatal(err)
				}
				gotStore, gotPull := gone, ""
				if len(files) > 0 {
					gotStore = files[0].Content
				}
				if len(res.Changes) > 0 {
					gotPull = cmp.Or(res.Changes[0].Content, gone)
				}
				if gotStore != tc.wantStore || gotPull != tc.wantPull {
					t.Fatalf("round %d: store has %q and the sandbox is told %q; want %q and %q", round, gotStore, gotPull, tc.wantStore, tc.wantPull)
				}
				in.Base = res.Base
			}
		})
	}
}
