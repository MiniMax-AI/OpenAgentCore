package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
)

// machine is a directory with nothing of the server in it, and the settings a server
// started there has. It gives a node that passes for version 22, a minimax-code harness
// directory, and an mcode command, for a test to hand over or leave out.
func machine(t *testing.T) (node, harnessDir, mcode string) {
	t.Helper()
	cliDir, err := filepath.Abs("../../harnesses/minimax-code-cli")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
		return path
	}
	node = write("bin/node", "#!/bin/sh\necho 22.0.0\n")
	mcode = write("bin/mcode", "#!/bin/sh\n")
	write("minimax-code/driver.mjs", "")
	write("minimax-code/dist/worker.bundle.mjs", "")
	t.Chdir(t.TempDir()) // no harnesses directory above it
	t.Setenv("PATH", t.TempDir())
	for _, name := range []string{"OAC_MINIMAX_CODE_DIR", "OAC_ENABLE_MINIMAX_CODE_CLI", "OAC_MCODE_BIN", "OAC_NODE_BIN"} {
		t.Setenv(name, "")
	}
	// Where the server finds the minimax-code-cli harness when it is installed from source.
	t.Setenv("OAC_MINIMAX_CODE_CLI_DIR", cliDir)
	return node, filepath.Join(dir, "minimax-code"), mcode
}

func ids(harnesses *harness.Registry) []string {
	var out []string
	for _, d := range harnesses.List() {
		out = append(out, d.ID)
	}
	slices.Sort(out)
	return out
}

// A server that cannot load minimax-code cannot run an agent that names no harness. It
// says so when it starts, with the reason and the setting, and takes no other harness in
// its place: not minimax-code-cli because the mcode command is on the machine, and not the
// one for tests.
func TestAServerWithoutItsDefaultHarnessDoesNotStart(t *testing.T) {
	node, _, mcode := machine(t)
	fake := filepath.Join(t.TempDir(), "fake-harness")
	if err := os.WriteFile(fake, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		env   [2]string
		other string
	}{
		{name: "nothing else"},
		{name: "mcode on the machine", env: [2]string{"OAC_MCODE_BIN", mcode}},
		{name: "minimax-code-cli switched on", env: [2]string{"OAC_ENABLE_MINIMAX_CODE_CLI", "1"}},
		{name: "the harness for tests", other: fake},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env[0] != "" {
				t.Setenv(tc.env[0], tc.env[1])
			}
			harnesses, err := loadHarnesses("", node, tc.other)
			if err == nil {
				t.Fatalf("started with %v", ids(harnesses))
			}
			for _, want := range []string{"harnesses/minimax-code directory not found", "OAC_MINIMAX_CODE_DIR"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%q does not say %q", err, want)
				}
			}
		})
	}
}

// minimax-code-cli runs its turns on the server's host, not in a sandbox. It is there only
// when the administrator switched it on, and then only for an agent that names it.
func TestMinimaxCodeCLIIsOnlyThereWhenSwitchedOn(t *testing.T) {
	node, dir, mcode := machine(t)
	t.Setenv("OAC_MCODE_BIN", mcode)
	harnesses, err := loadHarnesses(dir, node, "")
	if err != nil || !slices.Equal(ids(harnesses), []string{"minimax-code"}) {
		t.Fatalf("with mcode on the machine: %v, %v", ids(harnesses), err)
	}

	t.Setenv("OAC_ENABLE_MINIMAX_CODE_CLI", "1")
	harnesses, err = loadHarnesses(dir, node, "")
	if err != nil || !slices.Equal(ids(harnesses), []string{"minimax-code", "minimax-code-cli"}) {
		t.Fatalf("switched on: %v, %v", ids(harnesses), err)
	}
	for _, unnamed := range []string{"", "default"} {
		if d, ok := harnesses.Get(unnamed, ""); !ok || d.ID != "minimax-code" {
			t.Errorf("an agent whose harness is %q gets %q", unnamed, d.ID)
		}
	}
	if d, ok := harnesses.Get("minimax-code-cli", ""); !ok || d.ID != "minimax-code-cli" {
		t.Errorf("an agent that names minimax-code-cli gets %q", d.ID)
	}

	// Switched on where it cannot run, the server says so instead of starting without it.
	t.Setenv("OAC_MCODE_BIN", "")
	if harnesses, err = loadHarnesses(dir, node, ""); err == nil || !strings.Contains(err.Error(), "mcode") {
		t.Fatalf("switched on without mcode: %v, %v", ids(harnesses), err)
	}
}

// The harness for tests is registered under its own name, so only an agent that names it
// runs with it.
func TestTheTestHarnessIsNotTheDefault(t *testing.T) {
	node, dir, _ := machine(t)
	fake := filepath.Join(t.TempDir(), "fake-harness")
	if err := os.WriteFile(fake, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	harnesses, err := loadHarnesses(dir, node, fake)
	if err != nil || !slices.Equal(ids(harnesses), []string{"fake-harness", "minimax-code"}) {
		t.Fatalf("%v, %v", ids(harnesses), err)
	}
	for _, unnamed := range []string{"", "default"} {
		if d, ok := harnesses.Get(unnamed, ""); !ok || d.ID != "minimax-code" {
			t.Errorf("an agent whose harness is %q gets %q", unnamed, d.ID)
		}
	}
}
