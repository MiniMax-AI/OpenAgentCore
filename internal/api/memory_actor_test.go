package api

import (
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// The author of a memory change is the caller's own id; none is made up for a caller without one.
func TestMemoryActorIsTheCaller(t *testing.T) {
	for _, c := range []struct {
		p           contracts.AuthPrincipal
		field, want string
	}{
		{contracts.AuthPrincipal{GroupID: "grp_a", SubjectID: "usr_1", TokenType: "session"}, "user_id", "usr_1"},
		{contracts.AuthPrincipal{GroupID: "grp_a", SubjectID: "usr_1", TokenID: "key_1", TokenType: "api_key"}, "api_key_id", "key_1"},
		{contracts.AuthPrincipal{GroupID: "grp_a", SubjectID: "ci", TokenType: "static-key"}, "api_key_id", "ci"},
		{contracts.AuthPrincipal{GroupID: "grp_a"}, "api_key_id", ""},
	} {
		if got := memoryActorFromPrincipal(&c.p)[c.field]; got != c.want {
			t.Errorf("%+v: %s = %q, want %q", c.p, c.field, got, c.want)
		}
	}
}
