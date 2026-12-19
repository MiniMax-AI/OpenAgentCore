package store

import (
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// A stored agent's fallback model is absent, or {"id": "<model>"}.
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
