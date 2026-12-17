package store

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

func TestRuntimeVaultResolversSkillMountsAndWorkQueue(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()

	es := NewEventStore(db, nil)
	bell := NewLocalDoorbell()
	sl := NewSessionLog(es, SessionLogOptions{Doorbell: bell})
	ar := NewAgentRegistry(db, nil)
	sr := NewSkillRegistry(db, nil)
	envs := NewEnvironmentStore(db, nil)
	vs, err := NewVaultStore(db, []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	sms := NewSessionMetadataStore(db, es, ar, envs, bell, nil)
	sms.SetHarnessResolver(testHarness)
	sms.SetVaultStore(vs)
	sms.SetSkillRegistry(sr)
	wq := NewWorkQueue(db, es, sl, bell, WorkQueueOptions{
		WorkSecret: []byte("0123456789abcdef0123456789abcdef"),
		Vaults:     vs,
		Skills:     sr,
	})

	// 1. Vault precedence: v1 vs v2 for same env secret name, archived cred skipped, MCP origin match.
	v1, err := vs.CreateVault(ctx, "grp_rt", "Primary Vault", nil)
	if err != nil {
		t.Fatal(err)
	}
	v2, err := vs.CreateVault(ctx, "grp_rt", "Secondary Vault", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = vs.CreateCredential(ctx, "grp_rt", v1.VaultID, nil, nil, map[string]any{
		"type":         "environment_variable",
		"secret_name":  "SHARED_TOKEN",
		"secret_value": "val-from-v1",
		"networking":   map[string]any{"type": "limited", "allowed_hosts": []any{"api.example.com"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = vs.CreateCredential(ctx, "grp_rt", v2.VaultID, nil, nil, map[string]any{
		"type":         "environment_variable",
		"secret_name":  "SHARED_TOKEN",
		"secret_value": "val-from-v2",
		"networking":   map[string]any{"type": "unrestricted"},
	})
	if err != nil {
		t.Fatal(err)
	}
	archivedCred, err := vs.CreateCredential(ctx, "grp_rt", v1.VaultID, nil, nil, map[string]any{
		"type":         "environment_variable",
		"secret_name":  "ARCHIVED_SECRET",
		"secret_value": "should-not-inject",
		"networking":   map[string]any{"type": "unrestricted"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vs.ArchiveCredential(ctx, "grp_rt", v1.VaultID, archivedCred.CredentialID); err != nil {
		t.Fatal(err)
	}
	if _, err := vs.CreateCredential(ctx, "grp_rt", v1.VaultID, nil, nil, map[string]any{
		"type":           "static_bearer",
		"token":          "mcp-secret-tok-123",
		"mcp_server_url": "https://mcp.example.com:443/v1/mcp",
	}); err != nil {
		t.Fatal(err)
	}

	secs, err := vs.ResolveSandboxSecrets(ctx, "grp_rt", []string{v1.VaultID, v2.VaultID})
	if err != nil || len(secs) != 1 || secs[0].EnvVar != "SHARED_TOKEN" || secs[0].Value != "val-from-v1" {
		t.Fatalf("expected SHARED_TOKEN=val-from-v1 only, got %+v err=%v", secs, err)
	}
	hdrs, err := vs.ResolveMCPHeaders(ctx, "grp_rt", []string{v1.VaultID, v2.VaultID}, "https://mcp.example.com/other")
	if err != nil || hdrs["Authorization"] != "Bearer mcp-secret-tok-123" {
		t.Fatalf("expected matching origin MCP bearer header, got %+v err=%v", hdrs, err)
	}
	noMatch, err := vs.ResolveMCPHeaders(ctx, "grp_rt", []string{v1.VaultID}, "https://evil.example.com/mcp")
	if err != nil || noMatch != nil {
		t.Fatalf("expected nil headers on non-matching host, got %+v err=%v", noMatch, err)
	}

	// 2. Multi-file skill bundle + WorkQueue.Poll populates Secrets and SkillMounts.
	_, skVer, err := sr.CreateCustomSkill(ctx, "grp_rt", "", []SkillUploadFile{
		{RelPath: "deploy-kit/SKILL.md", Content: []byte("---\nname: deploy-kit\ndescription: kit\n---\nRun ./scripts/go.sh")},
		{RelPath: "deploy-kit/scripts/go.sh", Content: []byte("#!/bin/sh\necho OK\n")},
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ar.CreateOrUpdateAgent(ctx, "grp_rt", "agt_rt", nil, func(id string, ver int64) (contracts.RawJSON, error) {
		return contracts.RawJSON(`{"id":"agt_rt","version":1,"name":"rt","model":{"id":"m1"},"skills":[{"type":"custom","name":"deploy-kit","version":"` + skVer.ID + `"}]}`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	envRec, err := envs.Create(ctx, "grp_rt", "e_rt", "", "cloud", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := sms.CreateSession(ctx, CreateSessionInput{
		GroupID:       "grp_rt",
		AgentRef:      contracts.AgentRef{ID: "agt_rt"},
		EnvironmentID: envRec.EnvID,
		VaultIDs:      []string{v1.VaultID, v2.VaultID},
	})
	if err != nil {
		t.Fatal(err)
	}

	suffix := sms.RenderSessionSystemSuffix(ctx, "grp_rt", sess.SessionID)
	if suffix == "" || !containsSub(suffix, "/mnt/session/skills/deploy-kit") {
		t.Fatalf("expected mounted skill dir in RenderSessionSystemSuffix, got %q", suffix)
	}

	head := sl.Bind(contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: contracts.MainThreadID}, nil)
	if wrote, err := head.RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use",
		Body: contracts.RawJSON(`{"tool_use_id":"tu_rt_1","name":"bash","tool_name":"bash","input":{"command":"env"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
	}); err != nil || !wrote {
		t.Fatalf("RequestTool: wrote=%v err=%v", wrote, err)
	}

	work, err := wq.Poll(ctx, "disp-rt", 100, 10_000, 10_000)
	if err != nil || work == nil {
		t.Fatalf("WorkQueue.Poll: work=%+v err=%v", work, err)
	}
	if len(work.Spec.Secrets) != 1 || work.Spec.Secrets[0].Value != "val-from-v1" {
		t.Fatalf("expected 1 secret on WorkItem.Spec, got %+v", work.Spec.Secrets)
	}
	if len(work.Spec.SkillMounts) != 1 || len(work.Spec.SkillMounts[0].Files) != 2 || !work.Spec.SkillMounts[0].Files[1].Executable {
		t.Fatalf("expected 1 skill mount with executable script, got %+v", work.Spec.SkillMounts)
	}
}

func containsSub(s, sub string) bool {
	return len(s) >= len(sub) && (s == sub || (len(sub) > 0 && func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	}()))
}

func TestRuntimeSecurityEdgeCases(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()

	es := NewEventStore(db, nil)
	bell := NewLocalDoorbell()
	ar := NewAgentRegistry(db, nil)
	sr := NewSkillRegistry(db, nil)
	envs := NewEnvironmentStore(db, nil)
	vs, err := NewVaultStore(db, []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	sms := NewSessionMetadataStore(db, es, ar, envs, bell, nil)
	sms.SetHarnessResolver(testHarness)
	sms.SetVaultStore(vs)
	sms.SetSkillRegistry(sr)

	// 1. Validate secret_name rejects commas, '=', whitespace, and reserved runtime env vars.
	v, err := vs.CreateVault(ctx, "grp_sec", "SecVault", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, badName := range []string{"FOO,BAR", "FOO=BAR", " BAD", "NODE_OPTIONS", "PATH", "HOME", "OAC_FAKE_ROOTFS"} {
		if _, err := vs.CreateCredential(ctx, "grp_sec", v.VaultID, nil, nil, map[string]any{
			"type":         "environment_variable",
			"secret_name":  badName,
			"secret_value": "val",
			"networking":   map[string]any{"type": "unrestricted"},
		}); err == nil {
			t.Fatalf("expected secret_name %q to be rejected", badName)
		}
	}

	// 2. Validate mcp_oauth expires_at format & fail-closed expiry.
	if _, err := vs.CreateCredential(ctx, "grp_sec", v.VaultID, nil, nil, map[string]any{
		"type":           "mcp_oauth",
		"mcp_server_url": "https://oauth.example.com/mcp",
		"access_token":   "tok1",
		"expires_at":     "not-rfc3339",
	}); err == nil {
		t.Fatal("expected invalid expires_at to fail creation")
	}
	pastExp := time.Now().Add(-10 * time.Minute).UTC().Format(time.RFC3339)
	expCred, err := vs.CreateCredential(ctx, "grp_sec", v.VaultID, nil, nil, map[string]any{
		"type":           "mcp_oauth",
		"mcp_server_url": "https://oauth.example.com/mcp",
		"access_token":   "expired-tok",
		"expires_at":     pastExp,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vs.UpdateCredential(ctx, "grp_sec", v.VaultID, expCred.CredentialID, false, nil, nil, map[string]any{
		"type":       "mcp_oauth",
		"expires_at": "invalid-update-date",
	}); err == nil {
		t.Fatal("expected invalid expires_at update to fail")
	}
	if hdrs, err := vs.ResolveMCPHeaders(ctx, "grp_sec", []string{v.VaultID}, "https://oauth.example.com/mcp"); err != nil || hdrs != nil {
		t.Fatalf("expected expired OAuth credential to return nil headers, got %+v err=%v", hdrs, err)
	}
	// Verify fail-closed if DB row contains malformed expires_at directly.
	if !vs.isCredentialExpired(ctx, "malformed-ts") {
		t.Fatal("expected unparseable expires_at to fail closed (expired=true)")
	}

	// 3. Binary companion skill files preserved & slug traversal blocked in PutSkill.
	if err := sr.PutSkill(ctx, "grp_sec", contracts.SkillRecord{
		Name:    "../escape",
		Version: "1",
		SkillMd: "bad",
	}); err == nil {
		t.Fatal("expected PutSkill traversal name to be rejected")
	}
	binBytes := []byte{0xff, 0xfe, 0x00, 0x89, 'P', 'N', 'G'}
	skHead, skVer, err := sr.CreateCustomSkill(ctx, "grp_sec", "", []SkillUploadFile{
		{RelPath: "bin-kit/SKILL.md", Content: []byte("---\nname: bin-kit\ndescription: bin\n---\nUse assets/logo.bin")},
		{RelPath: "bin-kit/assets/logo.bin", Content: binBytes},
	})
	if err != nil {
		t.Fatal(err)
	}
	bnd, err := sr.LoadSkillMountBundle(ctx, "grp_sec", skHead.SkillID, skVer.ID)
	if err != nil || bnd == nil || len(bnd.Files) != 2 {
		t.Fatalf("expected 2 files in binary bundle, got %+v err=%v", bnd, err)
	}
	if !bytes.Equal(bnd.Files[1].Content, binBytes) {
		t.Fatalf("expected exact binary payload preserved, got %x", bnd.Files[1].Content)
	}
	recs, err := sr.GetSkills(ctx, "grp_sec", []contracts.SkillRef{{SkillID: skHead.SkillID, Name: "bin-kit", Version: skVer.ID}})
	if err != nil || len(recs) != 1 || recs[0].Name != "bin-kit" {
		t.Fatalf("GetSkills by SkillID failed: %+v err=%v", recs, err)
	}

	// 4. Environment allow_mcp_servers=false blocks CreateSession with MCP agent & GetSessionNetworking reports it.
	_, err = ar.CreateOrUpdateAgent(ctx, "grp_sec", "agt_mcp", nil, func(id string, ver int64) (contracts.RawJSON, error) {
		return contracts.RawJSON(`{"id":"agt_mcp","version":1,"name":"mcp-ag","model":{"id":"m1"},"mcp_servers":[{"type":"sse","name":"s1","url":"https://mcp.example.com/sse"}],"tools":[{"type":"mcp_toolset","mcp_server_name":"s1"}]}`), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	limEnv, err := envs.Create(ctx, "grp_sec", "env_lim_nomcp", "", "cloud", nil, contracts.RawJSON(`{"type":"limited","allowed_hosts":["api.example.com"],"allow_mcp_servers":false}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := sms.CreateSession(ctx, CreateSessionInput{
		GroupID:       "grp_sec",
		AgentRef:      contracts.AgentRef{ID: "agt_mcp"},
		EnvironmentID: limEnv.EnvID,
	}); err == nil {
		t.Fatal("expected CreateSession to reject MCP agent on allow_mcp_servers=false environment")
	}

	unrEnv, err := envs.Create(ctx, "grp_sec", "env_unr", "", "cloud", nil, contracts.RawJSON(`{"type":"unrestricted"}`), nil)
	if err != nil {
		t.Fatal(err)
	}
	sessOK, err := sms.CreateSession(ctx, CreateSessionInput{
		GroupID:       "grp_sec",
		AgentRef:      contracts.AgentRef{ID: "agt_mcp"},
		EnvironmentID: unrEnv.EnvID,
	})
	if err != nil {
		t.Fatalf("expected MCP agent to succeed on unrestricted env: %v", err)
	}
	netRaw, err := sms.GetSessionNetworking(ctx, sessOK.SessionID)
	if err != nil || !strings.Contains(string(netRaw), `"allow_mcp_servers":true`) {
		t.Fatalf("unexpected GetSessionNetworking: %s err=%v", string(netRaw), err)
	}
}
