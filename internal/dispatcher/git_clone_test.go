package dispatcher

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
)

func TestStageGitReposHTTPAuthCleanConfigAndSSRF(t *testing.T) {
	ctx := context.Background()
	bareRoot := t.TempDir()
	workSrc := filepath.Join(t.TempDir(), "src")
	if err := os.MkdirAll(workSrc, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = []string{
			"PATH=/usr/local/bin:/usr/bin:/bin",
			"GIT_AUTHOR_NAME=OAC", "GIT_AUTHOR_EMAIL=oac@example.com",
			"GIT_COMMITTER_NAME=OAC", "GIT_COMMITTER_EMAIL=oac@example.com",
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	runGit(workSrc, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(workSrc, "README.md"), []byte("hello from cloned repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(workSrc, "add", "README.md")
	runGit(workSrc, "commit", "-m", "initial")

	bareRepo := filepath.Join(bareRoot, "demo-repo.git")
	runGit(bareRoot, "clone", "--bare", workSrc, bareRepo)
	runGit(bareRepo, "update-server-info")

	const expectedTok = "ghp_disp_token_abc123"
	fsHandler := http.FileServer(http.Dir(bareRoot))
	gitSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+expectedTok))
		if r.Header.Get("Authorization") != wantAuth {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fsHandler.ServeHTTP(w, r)
	}))
	defer gitSrv.Close()

	// 1. Strict SSRF blocks 127.0.0.1 when AllowPrivateGitURLs == false
	repoMount := contracts.SandboxGitRepoMount{
		ResourceID: "sesrsc_1",
		URL:        gitSrv.URL + "/demo-repo.git",
		MountPath:  "/workspace/demo-repo",
		Branch:     "main",
		Token:      expectedTok,
	}
	if _, err := cloneGitRepoToTar(ctx, repoMount, false); err == nil {
		t.Fatal("expected SSRF error when AllowPrivateGitURLs=false on loopback")
	}

	// 2. Stage via FakeSandboxProvider with AllowPrivateGitURLs=true
	volRoot := t.TempDir()
	fp, err := sandbox.NewFakeSandboxProvider(sandbox.FakeSandboxOptions{BaseDir: volRoot})
	if err != nil {
		t.Fatal(err)
	}
	defer fp.Close()

	inst, err := fp.Create(ctx, contracts.SandboxCreateOptions{
		SessionID:  "sess_git",
		Generation: 1,
		Attempt:    1,
		VolumeName: "vol-sess_git",
	})
	if err != nil {
		t.Fatal(err)
	}

	d := &Dispatcher{
		cfg:      Config{AllowPrivateGitURLs: true},
		provider: fp,
	}
	if err := d.stageGitRepos(ctx, inst.InstanceRef, []contracts.SandboxGitRepoMount{repoMount}); err != nil {
		t.Fatalf("stageGitRepos: %v", err)
	}

	// Verify README.md cloned and .git/config has zero token using sandbox ExecStream
	var outBuf, cfgBuf strings.Builder
	h1, err := fp.ExecStream(ctx, inst.InstanceRef, contracts.ExecStreamSpec{
		Cmd: "cat", Args: []string{"demo-repo/README.md"}, Cwd: "/workspace",
	}, &outBuf, &outBuf)
	if err != nil {
		t.Fatalf("ExecStream cat README: %v", err)
	}
	if code, err := h1.Wait(ctx); err != nil || code != 0 || !strings.Contains(outBuf.String(), "hello from cloned repo") {
		t.Fatalf("unexpected README content code=%d err=%v out=%q", code, err, outBuf.String())
	}
	_ = h1.Close()

	h2, err := fp.ExecStream(ctx, inst.InstanceRef, contracts.ExecStreamSpec{
		Cmd: "cat", Args: []string{"demo-repo/.git/config"}, Cwd: "/workspace",
	}, &cfgBuf, &cfgBuf)
	if err != nil {
		t.Fatalf("ExecStream cat .git/config: %v", err)
	}
	if code, err := h2.Wait(ctx); err != nil || code != 0 {
		t.Fatalf("read .git/config failed code=%d err=%v out=%q", code, err, cfgBuf.String())
	}
	_ = h2.Close()
	if strings.Contains(cfgBuf.String(), expectedTok) {
		t.Fatalf("security violation: token leaked into .git/config: %s", cfgBuf.String())
	}

	// Idempotent re-stage skips cleanly without error
	if err := d.stageGitRepos(ctx, inst.InstanceRef, []contracts.SandboxGitRepoMount{repoMount}); err != nil {
		t.Fatalf("idempotent re-stage failed: %v", err)
	}
}

func TestGitCloneBlocksHTTPRedirectAndChainedSymlinkEscape(t *testing.T) {
	ctx := context.Background()

	// 1. HTTP 302 redirect MUST be blocked even when allowPrivate=true (http.followRedirects=false)
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
	}))
	defer redirSrv.Close()
	if _, err := cloneGitRepoToTar(ctx, contracts.SandboxGitRepoMount{
		URL: redirSrv.URL + "/demo.git",
	}, true); err == nil {
		t.Fatal("expected HTTP 302 redirect to fail when http.followRedirects=false")
	}

	// 2. Chained relative symlinks (a/c -> ../.. and a/b -> c/../../etc/passwd) MUST be rejected
	repoDir := t.TempDir()
	aDir := filepath.Join(repoDir, "a")
	if err := os.MkdirAll(aDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../..", filepath.Join(aDir, "c")); err != nil {
		t.Fatal(err)
	}
	linkB := filepath.Join(aDir, "b")
	if err := os.Symlink("c/../../etc/passwd", linkB); err != nil {
		t.Fatal(err)
	}
	if err := validateRepoSymlink(repoDir, repoDir, linkB, "c/../../etc/passwd", "a/b"); err == nil {
		t.Fatal("expected chained relative symlink escape a/b -> c/../../etc/passwd to be rejected")
	}

	// Valid in-repo relative symlink MUST pass
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	validLink := filepath.Join(aDir, "readme_link")
	if err := os.Symlink("../README.md", validLink); err != nil {
		t.Fatal(err)
	}
	if err := validateRepoSymlink(repoDir, repoDir, validLink, "../README.md", "a/readme_link"); err != nil {
		t.Fatalf("expected valid relative symlink to pass, got %v", err)
	}
}
