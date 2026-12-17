package store

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// An agent's vaults reach every session of it; a secret arrives as a spec the sandbox
// turns into a placeholder, a plain value as an environment variable; and each credential
// handed to a sandbox leaves an audit row naming the session.
func TestAgentVaultsReachItsSessionsAndAreAudited(t *testing.T) {
	ctx := context.Background()
	db, es := openScratchMySQL(t)
	defer db.Close()
	bell := NewLocalDoorbell()
	sl := NewSessionLog(es, SessionLogOptions{Doorbell: bell})
	ar := NewAgentRegistry(db, nil)
	envs := NewEnvironmentStore(db, nil)
	vs, err := NewVaultStore(db, []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	sms := NewSessionMetadataStore(db, es, ar, envs, bell, nil)
	sms.SetHarnessResolver(testHarness)
	sms.SetVaultStore(vs)
	wq := NewWorkQueue(db, es, sl, bell, WorkQueueOptions{WorkSecret: []byte("0123456789abcdef0123456789abcdef"), Vaults: vs,
		SandboxMaxResources: contracts.EnvironmentResources{CPUs: 2, MemoryMiB: 2048}})

	const grp = "grp_ac"
	vault, err := vs.CreateVault(ctx, grp, "Agent vault", nil)
	if err != nil {
		t.Fatal(err)
	}
	own, err := vs.CreateVault(ctx, grp, "Session vault", nil)
	if err != nil {
		t.Fatal(err)
	}
	agent := func(body string) {
		t.Helper()
		if _, err := ar.CreateOrUpdateAgent(ctx, grp, "agt_ac", nil, func(string, int64) (contracts.RawJSON, error) {
			return contracts.RawJSON(body), nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	agent(`{"id":"agt_ac","version":1,"name":"calendar","model":{"id":"m1"},"vault_ids":["` + vault.VaultID + `"],
		"credentials":[{"name":"APP_SECRET","secret":true,"allowed_hosts":["accounts.example.com"]},{"name":"APP_ID"}]}`)
	// The environment's variables fill what no vault does; the names a vault fills are the vault's.
	env, err := envs.Create(ctx, grp, "e_ac", "", "cloud", contracts.RawJSON(`{"type":"cloud",
		"env":{"APP_ID":"from-the-environment","APP_SECRET":"from-the-environment","REGION":"cn-north"},
		"resources":{"cpus":2,"memory_mib":1536},"setup":"login"}`), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	create := func() (*SessionMetadataRecord, error) {
		return sms.CreateSession(ctx, CreateSessionInput{GroupID: grp, AgentRef: contracts.AgentRef{ID: "agt_ac"}, EnvironmentID: env.EnvID, VaultIDs: []string{own.VaultID}})
	}

	// Nothing in the vault yet: the session is refused with what is missing and what to do.
	if _, err := create(); err == nil || !strings.Contains(err.Error(), "APP_SECRET, APP_ID") || !strings.Contains(err.Error(), "oac agents connect agt_ac") {
		t.Fatalf("a session of an agent without its credentials: %v", err)
	}

	secret, err := vs.CreateCredential(ctx, grp, vault.VaultID, nil, nil, map[string]any{
		"type": "environment_variable", "secret_name": "APP_SECRET", "secret_value": "real-secret-1",
		"networking": map[string]any{"type": "limited", "allowed_hosts": []any{"accounts.example.com"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// A plain value of the name of a needed secret does not stand in for it.
	wrong, err := vs.CreateCredential(ctx, grp, own.VaultID, nil, nil, map[string]any{"type": "environment_variable", "secret_name": "APP_ID", "secret_value": "x", "networking": map[string]any{"type": "unrestricted"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := create(); err == nil || !strings.Contains(err.Error(), "needs APP_ID as a plain value") || !strings.Contains(err.Error(), wrong.CredentialID) {
		t.Fatalf("a secret where a plain value is needed: %v", err)
	}
	if err := vs.DeleteCredential(ctx, grp, own.VaultID, wrong.CredentialID); err != nil {
		t.Fatal(err)
	}
	if _, err := vs.CreateCredential(ctx, grp, own.VaultID, nil, nil, map[string]any{"type": "environment_variable", "secret_name": "APP_ID", "value": "cli_app_1"}); err != nil {
		t.Fatal(err)
	}
	plain, _, err := vs.ListCredentials(ctx, grp, own.VaultID, false, "", 10)
	if err != nil || len(plain) != 1 {
		t.Fatalf("list: %v %v", plain, err)
	}
	if shown := string(plain[0].PublicAuthJSON); !strings.Contains(shown, `"value":"cli_app_1"`) {
		t.Fatalf("a plain value is shown as it is: %s", shown)
	}
	if shown := string(secret.PublicAuthJSON); strings.Contains(shown, "real-secret-1") {
		t.Fatalf("a secret is never shown: %s", shown)
	}

	sess, err := create()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	_ = json.Unmarshal(sess.VaultIDsJSON, &got)
	if !slices.Equal(got, []string{vault.VaultID, own.VaultID}) {
		t.Fatalf("the session's vaults are the agent's, then its own: %v", got)
	}

	head := sl.Bind(contracts.ThreadRef{SessionID: sess.SessionID, ThreadID: contracts.MainThreadID}, nil)
	if wrote, err := head.RequestTool(ctx, contracts.NewEvent{
		Type: "agent.tool_use",
		Body: contracts.RawJSON(`{"tool_use_id":"tu_1","name":"bash","tool_name":"bash","input":{"command":"env"},"evaluated_permission":"allow","dispatch":{"kind":"sandbox"}}`),
	}); err != nil || !wrote {
		t.Fatalf("RequestTool: wrote=%v err=%v", wrote, err)
	}
	work, err := wq.Poll(ctx, "disp-ac", 100, 10_000, 10_000)
	if err != nil || work == nil {
		t.Fatalf("Poll: %+v %v", work, err)
	}
	if len(work.Spec.Secrets) != 1 || work.Spec.Secrets[0].EnvVar != "APP_SECRET" || work.Spec.Secrets[0].Value != "real-secret-1" {
		t.Fatalf("secrets of the work item: %+v", work.Spec.Secrets)
	}
	wantEnv := map[string]string{"APP_ID": "cli_app_1", "REGION": "cn-north"}
	if !maps.Equal(work.Spec.Env, wantEnv) {
		t.Fatalf("variables of the work item: %+v, want %v", work.Spec.Env, wantEnv)
	}
	if r := work.Spec.Resources; r == nil || *r != (contracts.EnvironmentResources{CPUs: 2, MemoryMiB: 1536}) || work.Spec.Setup != "login" {
		t.Fatalf("resources %+v and setup %q of the work item", r, work.Spec.Setup)
	}
	if spec, _, err := wq.GetSandboxSpecReadOnly(ctx, sess.SessionID); err != nil || !maps.Equal(spec.Env, wantEnv) || spec.Resources == nil || spec.ResourcesRefused != "" {
		t.Fatalf("the spec read again: %+v %v", spec, err)
	}
	// Where the operator gives a sandbox less than the environment was saved with, the
	// sandbox is refused with the reason, and given nothing beyond the default.
	lowered := NewWorkQueue(db, es, sl, bell, WorkQueueOptions{WorkSecret: []byte("0123456789abcdef0123456789abcdef"), Vaults: vs})
	if spec, _, err := lowered.GetSandboxSpecReadOnly(ctx, sess.SessionID); err != nil || spec.Resources != nil ||
		spec.ResourcesRefused != "the environment's config.resources.cpus is 2, more than the 1 this installation gives a sandbox" {
		t.Fatalf("the spec under the default limits: %+v %v", spec, err)
	}

	audit, err := vs.ListVaultAudit(ctx, grp, vault.VaultID, 50)
	if err != nil {
		t.Fatal(err)
	}
	var actions []string
	for _, a := range audit {
		actions = append(actions, a.Action+":"+a.SessionID)
		if strings.Contains(a.Detail, "real-secret-1") {
			t.Fatalf("an audit row holds the secret: %+v", a)
		}
	}
	slices.Sort(actions)
	if !slices.Equal(actions, []string{"create:", "deliver:" + sess.SessionID}) {
		t.Fatalf("audit of the agent's vault: %v", actions)
	}

	// The proxy reads the value at each request: a change is there on the next read, an
	// archived credential is gone, and a work item that has ended gets nothing.
	generation := work.Generation
	read := func() []contracts.SandboxSecretSpec {
		t.Helper()
		secs, err := wq.SandboxSecrets(ctx, sess.SessionID, generation)
		if err != nil {
			t.Fatal(err)
		}
		return secs
	}
	if secs := read(); len(secs) != 1 || secs[0].Value != "real-secret-1" {
		t.Fatalf("live secrets: %+v", secs)
	}
	if _, err := vs.UpdateCredential(ctx, grp, vault.VaultID, secret.CredentialID, false, nil, nil, map[string]any{"type": "environment_variable", "secret_value": "real-secret-2"}); err != nil {
		t.Fatal(err)
	}
	if secs := read(); len(secs) != 1 || secs[0].Value != "real-secret-2" {
		t.Fatalf("after rotation: %+v", secs)
	}
	if _, err := vs.ArchiveCredential(ctx, grp, vault.VaultID, secret.CredentialID); err != nil {
		t.Fatal(err)
	}
	if secs := read(); len(secs) != 0 {
		t.Fatalf("after archive: %+v", secs)
	}
	if _, err := wq.SandboxSecrets(ctx, sess.SessionID, generation+1); err == nil {
		t.Fatal("a work item that does not exist was given secrets")
	}
	if ok, err := wq.Stop(ctx, work.WorkID, work.Secret); err != nil || !ok {
		t.Fatalf("Stop: %v %v", ok, err)
	}
	if _, err := wq.SandboxSecrets(ctx, sess.SessionID, generation); err == nil {
		t.Fatal("a stopped work item was given secrets")
	}
	audit, _ = vs.ListVaultAudit(ctx, grp, vault.VaultID, 50)
	actions = actions[:0]
	for _, a := range audit {
		actions = append(actions, a.Action)
	}
	slices.Sort(actions)
	if !slices.Equal(actions, []string{"archive", "create", "deliver", "update"}) {
		t.Fatalf("audit after the changes: %v", actions)
	}
}

// Where every sandbox is of a kind that cannot keep a secret out, a session that would
// get one is refused when it is created, with the reason; a plain value is no obstacle.
func TestASessionWithASecretIsRefusedWhereNoSandboxCanKeepIt(t *testing.T) {
	ctx := context.Background()
	db, es := openScratchMySQL(t)
	defer db.Close()
	bell := NewLocalDoorbell()
	ar := NewAgentRegistry(db, nil)
	envs := NewEnvironmentStore(db, nil)
	vs, err := NewVaultStore(db, []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	sms := NewSessionMetadataStore(db, es, ar, envs, bell, nil)
	sms.SetHarnessResolver(testHarness)
	sms.SetVaultStore(vs)
	kinds := []string{"e2b"}
	sms.SetSandboxKinds(func(context.Context) []string { return kinds })

	const grp = "grp_e2b"
	if _, err := ar.CreateOrUpdateAgent(ctx, grp, "agt_e", nil, func(string, int64) (contracts.RawJSON, error) {
		return contracts.RawJSON(`{"id":"agt_e","version":1,"name":"e","model":{"id":"m1"}}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	env, err := envs.Create(ctx, grp, "e_e", "", "cloud", nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	vault, _ := vs.CreateVault(ctx, grp, "v", nil)
	create := func() error {
		_, err := sms.CreateSession(ctx, CreateSessionInput{GroupID: grp, AgentRef: contracts.AgentRef{ID: "agt_e"}, EnvironmentID: env.EnvID, VaultIDs: []string{vault.VaultID}})
		return err
	}
	if _, err := vs.CreateCredential(ctx, grp, vault.VaultID, nil, nil, map[string]any{"type": "environment_variable", "secret_name": "REGION", "value": "cn"}); err != nil {
		t.Fatal(err)
	}
	if err := create(); err != nil {
		t.Fatalf("a vault of plain values on e2b: %v", err)
	}
	cred, err := vs.CreateCredential(ctx, grp, vault.VaultID, nil, nil, map[string]any{
		"type": "environment_variable", "secret_name": "TOKEN", "secret_value": "s3cret", "networking": map[string]any{"type": "unrestricted"},
	})
	if err != nil {
		t.Fatal(err)
	}
	err = create()
	if err == nil || !strings.Contains(err.Error(), "TOKEN") || !strings.Contains(err.Error(), cred.CredentialID) || !strings.Contains(err.Error(), "e2b") || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("a secret on e2b: %v", err)
	}
	// One sandbox kind that can keep it is enough; with none running, nothing is known.
	for _, k := range [][]string{{"e2b", "docker"}, nil} {
		kinds = k
		if err := create(); err != nil {
			t.Fatalf("kinds %v: %v", k, err)
		}
	}
}

func TestAgentCredentialsAreChecked(t *testing.T) {
	for body, want := range map[string]string{
		`{"credentials":[{"name":"A","secret":true}]}`:                                           "needs allowed_hosts",
		`{"credentials":[{"name":"A","allowed_hosts":["a.example.com"]}]}`:                       "plain value",
		`{"credentials":[{"name":"A"},{"name":"A"}]}`:                                            "twice",
		`{"credentials":[{"name":"PATH"}]}`:                                                      "credentials[0].name",
		`{"credentials":[{"name":"A","value":"x"}],"vault_ids":["v","v"]}`:                       "repeated",
		`{"vault_ids":"vlt_1"}`:                                                                  "vault_ids must be a list",
		`{"credentials":[{"name":"A","secret":true,"allowed_hosts":["https://a.example.com"]}]}`: "invalid allowed_host",
	} {
		if _, _, err := AgentCredentials(contracts.RawJSON(body)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", body, err, want)
		}
	}
	ids, needs, err := AgentCredentials(contracts.RawJSON(`{"vault_ids":["vlt_1"],"credentials":[{"name":"S","secret":true,"allowed_hosts":["*.example.com"]},{"name":"P"}]}`))
	if err != nil || len(ids) != 1 || len(needs) != 2 || !needs[0].Secret || needs[1].Secret {
		t.Fatalf("%v %v %v", ids, needs, err)
	}
}
