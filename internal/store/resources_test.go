package store

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

func TestSkillsCRUDVersionsZipAndReuploadAfterDelete(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()

	sr := NewSkillRegistry(db, nil)

	bundleV1 := []SkillUploadFile{
		{
			RelPath: "deploy-check/SKILL.md",
			Content: []byte("---\nname: deploy-check\ndescription: Checks deploy readiness\n---\nRun verification steps."),
		},
		{
			RelPath: "deploy-check/scripts/check.sh",
			Content: []byte("#!/bin/sh\necho ok\n"),
		},
	}
	head, v1, err := sr.CreateCustomSkill(ctx, "grp_a", "", bundleV1)
	if err != nil {
		t.Fatalf("CreateCustomSkill: %v", err)
	}
	if head.Name != "deploy-check" || head.DisplayName != "deploy-check" || head.LatestVersionID != "1" || v1.ID != "1" {
		t.Fatalf("unexpected skill head/v1: head=%+v v1=%+v", head, v1)
	}

	// Duplicate slug creation in same group returns ConflictError.
	if _, _, err := sr.CreateCustomSkill(ctx, "grp_a", "Dup", bundleV1); !errors.As(err, new(*ConflictError)) {
		t.Fatalf("expected ConflictError on duplicate skill slug, got %v", err)
	}
	// Another group can create the same slug cleanly.
	if _, _, err := sr.CreateCustomSkill(ctx, "grp_b", "", bundleV1); err != nil {
		t.Fatalf("cross-group skill create failed: %v", err)
	}

	// Mismatched slug on new version must fail.
	if _, err := sr.CreateSkillVersion(ctx, "grp_a", head.SkillID, []SkillUploadFile{
		{RelPath: "wrong-slug/SKILL.md", Content: []byte("---\nname: wrong-slug\ndescription: x\n---\nhi")},
	}); !errors.As(err, new(*InvalidInputError)) {
		t.Fatalf("expected InvalidInputError on mismatched version slug, got %v", err)
	}

	// Upload valid v2.
	v2, err := sr.CreateSkillVersion(ctx, "grp_a", head.SkillID, []SkillUploadFile{
		{RelPath: "deploy-check/SKILL.md", Content: []byte("---\nname: deploy-check\ndescription: v2 desc\n---\nUpdated steps.")},
		{RelPath: "deploy-check/notes.txt", Content: []byte("note v2")},
	})
	if err != nil || v2.ID != "2" {
		t.Fatalf("CreateSkillVersion v2 failed: v2=%+v err=%v", v2, err)
	}

	// Upload versions v3..v11 and verify deterministic seq-DESC cursor pagination across v10/v9/v2 boundaries.
	for _, vid := range []string{"3", "4", "5", "6", "7", "8", "9", "10", "11"} {
		if _, err := sr.CreateSkillVersion(ctx, "grp_a", head.SkillID, []SkillUploadFile{
			{RelPath: "deploy-check/SKILL.md", Content: []byte("---\nname: deploy-check\ndescription: ver " + vid + "\n---\nhi")},
		}); err != nil {
			t.Fatalf("CreateSkillVersion %s: %v", vid, err)
		}
	}
	p1, c1, err := sr.ListSkillVersions(ctx, "grp_a", head.SkillID, "", 4)
	if err != nil || len(p1) != 4 || c1 == "" || p1[0].ID != "11" || p1[3].ID != "8" {
		t.Fatalf("page1 version order mismatch: got %+v next=%q err=%v", p1, c1, err)
	}
	p2, _, err := sr.ListSkillVersions(ctx, "grp_a", head.SkillID, c1, 4)
	if err != nil || len(p2) != 4 || p2[0].ID != "7" || p2[3].ID != "4" {
		t.Fatalf("page2 version order mismatch: got %+v err=%v", p2, err)
	}
	for _, vid := range []string{"11", "10", "9", "8", "7", "6", "5", "4", "3"} {
		if err := sr.DeleteSkillVersion(ctx, "grp_a", head.SkillID, vid); err != nil {
			t.Fatalf("cleanup ver %s: %v", vid, err)
		}
	}
	// Resolve "latest" and zip archive.
	latestVer, err := sr.GetSkillVersion(ctx, "grp_a", head.SkillID, "latest")
	if err != nil || latestVer.ID != "2" || latestVer.Description != "v2 desc" {
		t.Fatalf("GetSkillVersion latest: ver=%+v err=%v", latestVer, err)
	}
	zipBytes, zipName, err := sr.BuildSkillVersionZip(ctx, "grp_a", head.SkillID, "1")
	if err != nil || zipName != "deploy-check" {
		t.Fatalf("BuildSkillVersionZip: name=%q err=%v", zipName, err)
	}
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	if err != nil {
		t.Fatalf("open skill zip: %v", err)
	}
	gotFiles := map[string]string{}
	for _, zf := range zr.File {
		rc, err := zf.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(rc)
		_ = rc.Close()
		gotFiles[zf.Name] = string(b)
	}
	if _, ok := gotFiles["deploy-check/SKILL.md"]; !ok {
		t.Fatalf("zip missing deploy-check/SKILL.md: %+v", gotFiles)
	}
	if gotFiles["deploy-check/scripts/check.sh"] != "#!/bin/sh\necho ok\n" {
		t.Fatalf("zip companion script mismatch: %+v", gotFiles)
	}

	// Existing SkillRegistry.GetSkills resolves v2 by default and v1 pinned.
	recs, err := sr.GetSkills(ctx, "grp_a", []contracts.SkillRef{{Name: "deploy-check"}, {Name: "deploy-check", Version: "1"}})
	if err != nil || len(recs) != 2 || recs[0].Version != "2" || recs[1].Version != "1" {
		t.Fatalf("GetSkills mismatch: recs=%+v err=%v", recs, err)
	}

	// Deleting v2 reverts latest_version to v1; deleting v1 (only remaining) returns 400.
	if err := sr.DeleteSkillVersion(ctx, "grp_a", head.SkillID, "2"); err != nil {
		t.Fatalf("DeleteSkillVersion v2: %v", err)
	}
	headAfterDel, err := sr.GetSkill(ctx, "grp_a", head.SkillID)
	if err != nil || headAfterDel.LatestVersionID != "1" {
		t.Fatalf("expected latest_version_id=1 after deleting v2, got %+v err=%v", headAfterDel, err)
	}
	if err := sr.DeleteSkillVersion(ctx, "grp_a", head.SkillID, "1"); !errors.As(err, new(*InvalidInputError)) {
		t.Fatalf("expected error deleting last remaining version, got %v", err)
	}

	// Delete skill then re-upload same slug succeeds (active_guard released).
	if err := sr.DeleteSkill(ctx, "grp_a", head.SkillID); err != nil {
		t.Fatalf("DeleteSkill: %v", err)
	}
	if _, err := sr.GetSkill(ctx, "grp_a", head.SkillID); !errors.As(err, new(*ResourceNotFoundError)) {
		t.Fatalf("expected ResourceNotFoundError after delete, got %v", err)
	}
	head2, _, err := sr.CreateCustomSkill(ctx, "grp_a", "Deploy Check Reborn", bundleV1)
	if err != nil || head2.SkillID == head.SkillID {
		t.Fatalf("re-upload after delete failed: head2=%+v err=%v", head2, err)
	}
}

func TestFilesStoreCRUDListExpiryAndIsolation(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()

	var nowMs int64 = 1_700_000_000_000
	fs, err := NewFileStore(db, t.TempDir(), func() int64 { return nowMs })
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	f1, err := fs.UploadFile(ctx, "grp_a", "../../evil/report.csv", "text/csv", "session", "sess_1", nil, []byte("a,b\n1,2\n"))
	if err != nil {
		t.Fatalf("UploadFile f1: %v", err)
	}
	if f1.Filename != "report.csv" || f1.MimeType != "text/csv" || f1.SizeBytes != 8 {
		t.Fatalf("unexpected f1 metadata: %+v", f1)
	}
	ttl := int64(10)
	nowMs += 100
	f2, err := fs.UploadFile(ctx, "grp_a", "secret.txt", "text/plain", "", "", &ttl, []byte("ephemeral"))
	if err != nil {
		t.Fatalf("UploadFile f2: %v", err)
	}

	// Cross-group access denied (404).
	if _, err := fs.GetFile(ctx, "grp_b", f1.FileID); !errors.As(err, new(*ResourceNotFoundError)) {
		t.Fatalf("expected ResourceNotFoundError on cross-group GetFile, got %v", err)
	}

	// ListFiles with ids omits missing IDs cleanly; scope_id filters cleanly.
	byIDs, nextPage, err := fs.ListFiles(ctx, "grp_a", []string{f1.FileID, "file_nonexistent"}, "", "", 10)
	if err != nil || nextPage != "" || len(byIDs) != 1 || byIDs[0].FileID != f1.FileID {
		t.Fatalf("ListFiles ids mismatch: items=%+v next=%q err=%v", byIDs, nextPage, err)
	}
	byScope, _, err := fs.ListFiles(ctx, "grp_a", nil, "sess_1", "", 10)
	if err != nil || len(byScope) != 1 || byScope[0].FileID != f1.FileID {
		t.Fatalf("ListFiles scope_id mismatch: %+v err=%v", byScope, err)
	}

	// OpenFileContent works before expiry, rejects after expiry.
	_, content, err := fs.OpenFileContent(ctx, "grp_a", f2.FileID)
	if err != nil || string(content) != "ephemeral" {
		t.Fatalf("OpenFileContent f2 before expiry: %q err=%v", content, err)
	}
	nowMs += 15_000
	if _, _, err := fs.OpenFileContent(ctx, "grp_a", f2.FileID); !errors.As(err, new(*InvalidInputError)) {
		t.Fatalf("expected InvalidInputError on expired file, got %v", err)
	}

	// Delete removes metadata and blob file.
	blobPath := f1.StoragePath
	if err := fs.DeleteFile(ctx, "grp_a", f1.FileID); err != nil {
		t.Fatalf("DeleteFile: %v", err)
	}
	if _, err := os.Stat(blobPath); !os.IsNotExist(err) {
		t.Fatalf("expected blob %s removed after DeleteFile, stat err=%v", blobPath, err)
	}
}

func TestVaultsCredentialsEncryptionAndSessionFileMounts(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()

	mk := bytes.Repeat([]byte{0x42}, 32)
	vs, err := NewVaultStore(db, mk, nil)
	if err != nil {
		t.Fatalf("NewVaultStore: %v", err)
	}
	fs, err := NewFileStore(db, t.TempDir(), nil)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}
	es := NewEventStore(db, nil)
	bell := NewLocalDoorbell()
	sl := NewSessionLog(es, SessionLogOptions{Doorbell: bell})
	ar := NewAgentRegistry(db, nil)
	envs := NewEnvironmentStore(db, nil)
	sms := NewSessionMetadataStore(db, es, ar, envs, bell, nil)
	sms.SetHarnessResolver(testHarness)
	sms.SetFileStore(fs)
	sms.SetVaultStore(vs)
	wq := NewWorkQueue(db, es, sl, bell, WorkQueueOptions{WorkSecret: []byte("0123456789abcdef0123456789abcdef")})

	// 1. Vault create, metadata patch, credential create & zero secret leakage.
	vlt, err := vs.CreateVault(ctx, "grp_a", "Prod Secrets", json.RawMessage(`{"env":"prod","drop":"me"}`))
	if err != nil {
		t.Fatalf("CreateVault: %v", err)
	}
	newVal := "staging"
	vlt, err = vs.UpdateVault(ctx, "grp_a", vlt.VaultID, nil, map[string]*string{"env": &newVal, "drop": nil})
	if err != nil {
		t.Fatalf("UpdateVault: %v", err)
	}
	if !strings.Contains(string(vlt.MetadataJSON), `"staging"`) || strings.Contains(string(vlt.MetadataJSON), `"drop"`) {
		t.Fatalf("unexpected patched metadata: %s", vlt.MetadataJSON)
	}

	secretToken := "super-secret-env-token-9988"
	cred, err := vs.CreateCredential(ctx, "grp_a", vlt.VaultID, nil, nil, map[string]any{
		"type":         "environment_variable",
		"secret_name":  "MY_API_TOKEN",
		"secret_value": secretToken,
		"networking":   map[string]any{"type": "limited", "allowed_hosts": []any{"api.example.com"}},
	})
	if err != nil {
		t.Fatalf("CreateCredential env_var: %v", err)
	}
	if strings.Contains(string(cred.PublicAuthJSON), secretToken) {
		t.Fatalf("secret leaked into PublicAuthJSON: %s", cred.PublicAuthJSON)
	}
	// Verify immutable secret_name on update & ability to rotate secret.
	if _, err := vs.UpdateCredential(ctx, "grp_a", vlt.VaultID, cred.CredentialID, false, nil, nil, map[string]any{
		"type":        "environment_variable",
		"secret_name": "OTHER_NAME",
	}); !errors.As(err, new(*InvalidInputError)) {
		t.Fatalf("expected InvalidInputError mutating secret_name, got %v", err)
	}
	if _, err := vs.UpdateCredential(ctx, "grp_a", vlt.VaultID, cred.CredentialID, false, nil, nil, map[string]any{
		"type":         "environment_variable",
		"secret_value": "rotated-secret-1122",
	}); err != nil {
		t.Fatalf("rotate secret_value failed: %v", err)
	}
	var rawCT []byte
	if err := db.QueryRowContext(ctx, `SELECT secret_ciphertext FROM vault_credentials WHERE credential_id = ?`, cred.CredentialID).Scan(&rawCT); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(rawCT, []byte("rotated-secret-1122")) {
		t.Fatal("plaintext secret found inside stored ciphertext")
	}
	opened, err := vs.openCredentialSecrets("grp_a", vlt.VaultID, cred.CredentialID, rawCT)
	if err != nil || opened.SecretValue != "rotated-secret-1122" {
		t.Fatalf("decrypted secret mismatch: %+v err=%v", opened, err)
	}

	// 2. Wire Session creation with file resource + vault_id & verify WorkQueue.Poll produces FileMounts.
	fRec, err := fs.UploadFile(ctx, "grp_a", "input.txt", "text/plain", "", "", nil, []byte("hello from mount"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = ar.CreateOrUpdateAgent(ctx, "grp_a", "agt_g6_store", nil, func(id string, ver int64) (contracts.RawJSON, error) {
		return contracts.RawJSON(`{"id":"agt_g6_store","version":1,"name":"g6","model":{"id":"m1"}}`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	envRec, err := envs.Create(ctx, "grp_a", "e1", "", "cloud", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	// Reject nonexistent file in CreateSession.
	_, err = sms.CreateSession(ctx, CreateSessionInput{
		GroupID:       "grp_a",
		AgentRef:      contracts.AgentRef{ID: "agt_g6_store"},
		EnvironmentID: envRec.EnvID,
		ResourcesJSON: contracts.RawJSON(`[{"type":"file","file_id":"file_missing"}]`),
	})
	if !errors.As(err, new(*InvalidInputError)) {
		t.Fatalf("expected InvalidInputError on missing file in CreateSession, got %v", err)
	}

	sess, err := sms.CreateSession(ctx, CreateSessionInput{
		GroupID:       "grp_a",
		AgentRef:      contracts.AgentRef{ID: "agt_g6_store"},
		EnvironmentID: envRec.EnvID,
		ResourcesJSON: contracts.RawJSON(`[{"type":"file","file_id":"` + fRec.FileID + `","mount_path":"/mnt/session/uploads/sub/input.txt"}]`),
		VaultIDs:      []string{vlt.VaultID},
	})
	if err != nil {
		t.Fatalf("CreateSession with file+vault: %v", err)
	}
	if !strings.Contains(string(sess.VaultIDsJSON), vlt.VaultID) {
		t.Fatalf("expected VaultIDsJSON to include %s, got %s", vlt.VaultID, sess.VaultIDsJSON)
	}

	// Add second file resource via AddSessionResource & delete first.
	f2, err := fs.UploadFile(ctx, "grp_a", "extra.json", "application/json", "", "", nil, []byte(`{"x":1}`))
	if err != nil {
		t.Fatal(err)
	}
	addedRes, err := sms.AddSessionResource(ctx, "grp_a", sess.SessionID, f2.FileID, "")
	if err != nil || addedRes.MountPath != "/mnt/session/uploads/"+f2.FileID {
		t.Fatalf("AddSessionResource failed: res=%+v err=%v", addedRes, err)
	}

	// Enqueue user message so WorkQueue.Poll returns a WorkItem with FileMounts.
	head := sl.Bind(contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: contracts.MainThreadID}, nil)
	if wrote, err := head.RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use",
		Body: contracts.RawJSON(`{"tool_use_id":"tu_mount_1","name":"bash","tool_name":"bash","input":{"command":"ls"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
	}); err != nil || !wrote {
		t.Fatalf("RequestTool: wrote=%v err=%v", wrote, err)
	}
	work, err := wq.Poll(ctx, "disp-test", 100, 10_000, 10_000)
	if err != nil || work == nil {
		t.Fatalf("WorkQueue.Poll: work=%+v err=%v", work, err)
	}
	if len(work.Spec.FileMounts) != 2 {
		t.Fatalf("expected 2 FileMounts on WorkItem.Spec, got %+v", work.Spec.FileMounts)
	}
	if work.Spec.FileMounts[0].MountPath != "/mnt/session/uploads/sub/input.txt" || work.Spec.FileMounts[0].HostPath != fRec.StoragePath {
		t.Fatalf("unexpected FileMounts[0]: %+v", work.Spec.FileMounts[0])
	}

	// Archived vault rejects new credential and new session binding.
	if _, err := vs.ArchiveVault(ctx, "grp_a", vlt.VaultID); err != nil {
		t.Fatal(err)
	}
	if _, err := vs.UpdateCredential(ctx, "grp_a", vlt.VaultID, cred.CredentialID, false, nil, nil, map[string]any{
		"type": "environment_variable", "secret_value": "blocked",
	}); !errors.As(err, new(*InvalidInputError)) {
		t.Fatalf("expected error updating cred in archived vault, got %v", err)
	}
	if _, err := vs.CreateCredential(ctx, "grp_a", vlt.VaultID, nil, nil, map[string]any{
		"type": "static_bearer", "token": "t", "mcp_server_url": "https://mcp.example.com",
	}); !errors.As(err, new(*InvalidInputError)) {
		t.Fatalf("expected error adding cred to archived vault, got %v", err)
	}
	if err := vs.DeleteVault(ctx, "grp_a", vlt.VaultID); err != nil {
		t.Fatalf("DeleteVault: %v", err)
	}
	if _, err := vs.GetCredential(ctx, "grp_a", vlt.VaultID, cred.CredentialID); !errors.As(err, new(*ResourceNotFoundError)) {
		t.Fatalf("expected credential soft-deleted with vault, got %v", err)
	}
}

// An engine attaches a file of the session at a path under /mnt/session/uploads/, once: a second
// attach at the same path (a re-run) returns the first one and stores nothing new.
func TestAttachSessionFileIsKeyedByItsPath(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()
	fs, err := NewFileStore(db, t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	es := NewEventStore(db, nil)
	ar := NewAgentRegistry(db, nil)
	envs := NewEnvironmentStore(db, nil)
	sms := NewSessionMetadataStore(db, es, ar, envs, NewLocalDoorbell(), nil)
	sms.SetHarnessResolver(testHarness)
	sms.SetFileStore(fs)
	if _, err := ar.CreateOrUpdateAgent(ctx, "grp_a", "agt_attach", nil, func(id string, ver int64) (contracts.RawJSON, error) {
		return contracts.RawJSON(`{"id":"agt_attach","version":1,"name":"a","model":{"id":"m1"}}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	envRec, err := envs.Create(ctx, "grp_a", "e1", "", "cloud", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := sms.CreateSession(ctx, CreateSessionInput{GroupID: "grp_a", AgentRef: contracts.AgentRef{ID: "agt_attach"}, EnvironmentID: envRec.EnvID})
	if err != nil {
		t.Fatal(err)
	}

	const at = "/mnt/session/uploads/sevt_1/image-1.png"
	data := []byte("\x89PNG original bytes")
	first, err := sms.AttachSessionFile(ctx, "grp_a", sess.SessionID, at, "image/png", data)
	if err != nil || first.MountPath != at {
		t.Fatalf("attach: %+v %v", first, err)
	}
	again, err := sms.AttachSessionFile(ctx, "grp_a", sess.SessionID, at, "image/png", data)
	if err != nil || again.ID != first.ID || again.FileID != first.FileID {
		t.Fatalf("a second attach at the same path: %+v %v, want %+v", again, err, first)
	}
	list, err := sms.ListSessionResources(ctx, "grp_a", sess.SessionID)
	if err != nil || len(list) != 1 {
		t.Fatalf("resources: %+v %v", list, err)
	}
	if _, got, err := fs.OpenFileContent(ctx, "grp_a", first.FileID); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("the attached file holds %q (%v), want the original bytes", got, err)
	}
	if files, _, err := fs.ListFiles(ctx, "grp_a", nil, sess.SessionID, "", 100); err != nil || len(files) != 1 {
		t.Fatalf("a re-run stored another file: %d files (%v)", len(files), err)
	}
	if _, err := sms.AttachSessionFile(ctx, "grp_a", sess.SessionID, "/workspace/x.png", "image/png", data); !errors.As(err, new(*contracts.ValidationError)) {
		t.Fatalf("a path outside the uploads: %v, want a validation error", err)
	}
}
