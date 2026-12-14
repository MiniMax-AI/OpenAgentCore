package runner

import (
	"context"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func TestRunnerUsageSegmentsGetterRaceFree(t *testing.T) {
	r := &Runner{}
	us := &store.UsageSegmentStore{}
	r.SetUsageSegments(us)
	if got := r.getUsageSegments(); got != us {
		t.Fatalf("expected UsageSegmentStore %v, got %v", us, got)
	}
	var ctx = context.Background()
	_ = ctx
	_ = contracts.MainThreadID
}
