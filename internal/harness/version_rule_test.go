package harness

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The files of a bundled harness change only with its version: scripts/check-harness-versions.py
// fails a repository whose files differ from its latest release while the version does not.
func TestABundledHarnessChangesOnlyWithItsVersion(t *testing.T) {
	for _, tool := range []string{"git", "python3"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("the rule needs %s: %v", tool, err)
		}
	}
	check, err := filepath.Abs("../../scripts/check-harness-versions.py")
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	run := func(name string, args ...string) (string, error) {
		cmd := exec.Command(name, args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@example.com", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@example.com")
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
	write := func(files map[string]string) {
		t.Helper()
		for name, content := range files {
			path := filepath.Join(repo, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if out, err := run("git", "add", "-A"); err != nil {
			t.Fatal(out)
		}
		if out, err := run("git", "commit", "-qm", "change"); err != nil {
			t.Fatal(out)
		}
	}
	version := func(v string) map[string]string {
		return map[string]string{
			"harnesses/harnesses.json":   `{"harnesses":[{"id":"eng","version":"` + v + `","dir":"eng"}]}`,
			"harnesses/eng/package.json": `{"version":"` + v + `"}`,
		}
	}
	if out, err := run("git", "init", "-q"); err != nil {
		t.Fatal(out)
	}
	files := version("1")
	files["harnesses/eng/driver.mjs"] = "// one"
	write(files)
	if out, err := run("git", "tag", "v1.0.0"); err != nil {
		t.Fatal(out)
	}

	if out, err := run("python3", check); err != nil {
		t.Errorf("the release itself: %v %s", err, out)
	}
	write(map[string]string{"harnesses/eng/driver.mjs": "// two"})
	if out, err := run("python3", check); err == nil || !strings.Contains(out, "differ from v1.0.0, and eng is still version 1") {
		t.Errorf("files changed without a new version: %v %s", err, out)
	}
	write(map[string]string{"harnesses/harnesses.json": version("2")["harnesses/harnesses.json"]})
	if out, err := run("python3", check); err == nil || !strings.Contains(out, "package.json gives version 1, and harnesses/harnesses.json 2") {
		t.Errorf("package.json behind the manifest: %v %s", err, out)
	}
	write(version("2"))
	if out, err := run("python3", check); err != nil {
		t.Errorf("a new version: %v %s", err, out)
	}
	// An id the release does not list is new: its version names no files yet.
	write(map[string]string{
		"harnesses/harnesses.json":   `{"harnesses":[{"id":"renamed","version":"1","dir":"eng"}]}`,
		"harnesses/eng/package.json": `{"version":"1"}`,
	})
	if out, err := run("python3", check); err != nil {
		t.Errorf("a new id: %v %s", err, out)
	}
}
