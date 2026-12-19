package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

func TestAgentSnapshotFallbackModel(t *testing.T) {
	for body, want := range map[string]string{
		`{}`:                              "",
		`{"fallback_model":null}`:         "",
		`{"fallback_model":{"id":"b"}}`:   "",
		`{"fallback_model":"b"}`:          "fallback_model must be an object",
		`{"fallback_model":{"id":""}}`:    "fallback_model.id",
		`{"fallback_model":{"name":"b"}}`: "fallback_model.id",
	} {
		raw := `{"id":"agent_1","version":1,"name":"a","model":{"id":"m"},` + strings.TrimPrefix(body, "{")
		raw = strings.Replace(raw, ",}", "}", 1)
		_, err := ValidateAgentSnapshot(contracts.RawJSON(raw))
		switch {
		case want == "" && err != nil:
			t.Errorf("%s: %v", body, err)
		case want != "" && (err == nil || !strings.Contains(err.Error(), want)):
			t.Errorf("%s: %v, want an error holding %q", body, err, want)
		}
		if got := agentFallbackModelID([]byte(raw)); err == nil && strings.Contains(body, `"b"`) != (got == "b") {
			t.Errorf("%s: fallback model %q", body, got)
		}
	}
}

// A session's model or fallback model that is not there is left to the turn, and one the store
// cannot read refuses the session.
func TestHarnessFitsReportsAModelItCannotRead(t *testing.T) {
	ctx := context.Background()
	db, es := openScratchMySQL(t)
	sessions := NewSessionMetadataStore(db, es, NewAgentRegistry(db, nil), NewEnvironmentStore(db, nil), NewLocalDoorbell(), nil)
	build := contracts.HarnessDeclaration{ID: "h", Version: "1", SupportedProtocols: []contracts.ModelProtocol{contracts.ModelProtocolAnthropicMessages}}
	key := []byte("0123456789abcdef0123456789abcdef")
	agents := []string{`{"name":"a","model":{"id":"m"}}`, `{"name":"a","fallback_model":{"id":"b"}}`}

	present, err := NewModelConfigStore(db, key, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := present.Put(ctx, "grp", ModelConfigInput{ModelAlias: "m", ProviderType: "anthropic-messages", UpstreamModel: "m", BaseURL: "http://127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}
	sessions.SetModelStore(present)
	for _, agent := range agents {
		if err := sessions.checkHarnessFits(ctx, "grp", build, contracts.RawJSON(agent), ""); err != nil {
			t.Errorf("%s, a model there or not there: %v", agent, err)
		}
	}

	unreachable, err := sql.Open("mysql", "root:none@tcp(127.0.0.1:1)/none?timeout=1s")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unreachable.Close() })
	broken, err := NewModelConfigStore(unreachable, key, nil)
	if err != nil {
		t.Fatal(err)
	}
	sessions.SetModelStore(broken)
	for _, agent := range agents {
		err := sessions.checkHarnessFits(ctx, "grp", build, contracts.RawJSON(agent), "")
		if err == nil || errors.As(err, new(*InvalidInputError)) {
			t.Errorf("%s with models the store cannot read: %v", agent, err)
		}
	}
}
