package api_test

import (
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
)

// testBuild is a harness build of an API test, which never starts it.
func testBuild(id, version string, caps ...string) contracts.HarnessDeclaration {
	return contracts.HarnessDeclaration{
		ID: id, Version: version, Protocol: contracts.HarnessProtocolVersion,
		DriverCommand: []string{"/bin/true"}, WorkerArtifactPath: "/bin/true", WorkerArtifactSHA256: strings.Repeat("0", 64),
		SupportedProtocols: []contracts.ModelProtocol{contracts.ModelProtocolAnthropicMessages, contracts.ModelProtocolOpenAICompletions},
		SupportsThinking:   true,
		Capabilities:       caps,
	}
}

// installed gives the harnesses of an API test; the first is the default.
func installed(t *testing.T, builds ...contracts.HarnessDeclaration) *harness.Registry {
	t.Helper()
	reg := harness.NewRegistry()
	for _, b := range builds {
		if err := reg.Register(b); err != nil {
			t.Fatal(err)
		}
	}
	if len(builds) > 0 {
		reg.SetDefault(builds[0].ID)
	}
	return reg
}

// anyHarness is the one harness of an API test that has no installation: every session is
// bound to it.
func anyHarness(*contracts.HarnessRef) (contracts.HarnessDeclaration, error) {
	return testBuild("test-harness", "1", contracts.HarnessCapabilities...), nil
}
