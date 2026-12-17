package store

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// A bearer secret stands only as "Authorization: Bearer" on its hosts: the vault keeps that
// through a change of its value, and refuses it beside header or body.
func TestABearerSecretKeepsItsPlaceThroughARotation(t *testing.T) {
	ctx := context.Background()
	db, _ := openScratchMySQL(t)
	defer db.Close()
	vs, err := NewVaultStore(db, []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	v, err := vs.CreateVault(ctx, "grp_b", "Bot", nil)
	if err != nil {
		t.Fatal(err)
	}
	limited := map[string]any{"type": "limited", "allowed_hosts": []any{"open.feishu.cn"}}
	for _, bad := range []map[string]any{{"bearer": true, "header": true}, {"bearer": true, "body": true}, {"bearer": false, "header": false, "body": false}} {
		_, err := vs.CreateCredential(ctx, "grp_b", v.VaultID, nil, nil, map[string]any{
			"type": "environment_variable", "secret_name": "BOT_TOKEN", "secret_value": "t-1", "networking": limited, "injection_location": bad,
		})
		var inv *InvalidInputError
		if !errors.As(err, &inv) {
			t.Errorf("injection_location %v: err = %v, want refused", bad, err)
		}
	}
	cred, err := vs.CreateCredential(ctx, "grp_b", v.VaultID, nil, nil, map[string]any{
		"type": "environment_variable", "secret_name": "BOT_TOKEN", "secret_value": "t-1", "networking": limited,
		"injection_location": map[string]any{"bearer": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cred.PublicAuthJSON), `"injection_location":{"bearer":true,"body":false,"header":false}`) {
		t.Errorf("the credential reads %s", cred.PublicAuthJSON)
	}
	if _, err := vs.UpdateCredential(ctx, "grp_b", v.VaultID, cred.CredentialID, false, nil, nil, map[string]any{"type": "environment_variable", "secret_value": "t-2"}); err != nil {
		t.Fatal(err)
	}
	got, err := vs.ResolveSandboxSecrets(ctx, "grp_b", []string{v.VaultID})
	if err != nil || len(got) != 1 {
		t.Fatalf("resolved %+v, %v", got, err)
	}
	if s := got[0]; s.Value != "t-2" || !s.Bearer || s.InjectHeader || s.InjectBody || len(s.Allow) != 1 || s.Allow[0] != "open.feishu.cn" {
		t.Fatalf("resolved %+v, want the new value as a bearer token for its host only", s)
	}
}
