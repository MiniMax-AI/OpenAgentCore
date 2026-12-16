package main

import (
	"strings"
	"testing"
)

// A server that finds no harness cannot run an agent. It says so when it starts, with the
// reason and the setting, instead of answering "unknown harness" to whoever creates one.
func TestAServerWithoutAHarnessDoesNotStart(t *testing.T) {
	t.Chdir(t.TempDir()) // no harnesses/minimax-code above it
	t.Setenv("OAC_MINIMAX_CODE_DIR", "")
	t.Setenv("OAC_ENABLE_MINIMAX_CODE_CLI", "0")
	harnesses, err := loadHarnesses("", "", "")
	if err == nil {
		t.Fatalf("started with %d harnesses", len(harnesses.List()))
	}
	for _, want := range []string{"harnesses/minimax-code directory not found", "OAC_MINIMAX_CODE_DIR"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q does not say %q", err, want)
		}
	}
}
