package store

import (
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// testHarness is the one harness build of a store test: every session is bound to it.
func testHarness(*contracts.HarnessRef) (contracts.HarnessDeclaration, error) {
	return contracts.HarnessDeclaration{
		ID: "test-harness", Version: "1", Protocol: contracts.HarnessProtocolVersion,
		DriverDigest: strings.Repeat("d", 64), WorkerArtifactSHA256: strings.Repeat("w", 64),
		Capabilities:       contracts.HarnessCapabilities,
		SupportedProtocols: []contracts.ModelProtocol{contracts.ModelProtocolAnthropicMessages, contracts.ModelProtocolOpenAICompletions},
	}, nil
}
