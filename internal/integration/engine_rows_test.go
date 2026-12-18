package integration_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// engineRow is a bundled engine that the behaviour every engine shares is checked on. Deleting an
// engine deletes its row.
type engineRow struct {
	id string
	// needs is a file the engine runs from that a checkout builds apart; without it the row is
	// skipped.
	needs    string
	ownTools []string
	// subagents: the engine runs an agent's sub-agents (subagents.v1), so the sub-agent checks run
	// on it. builtin's task tool is not wired to the store, and goes with builtin.
	subagents bool
}

var engineRows = []engineRow{
	{id: "builtin"},
	{id: "mcode", needs: filepath.Join(mcodeCoreDir, "harness.mjs"), ownTools: []string{"tool_search", "mcp_invoke"}, subagents: true},
}

// harness gives the row's build of the repository's manifest.
func (r engineRow) harness(t *testing.T) contracts.HarnessDeclaration {
	t.Helper()
	if r.needs != "" {
		if _, err := os.Stat(r.needs); err != nil {
			t.Skipf("%s is not built (%s)", r.id, r.needs)
		}
	}
	decl, err := repoHarness(t, r.id)
	if err != nil {
		t.Fatal(err)
	}
	return decl
}
