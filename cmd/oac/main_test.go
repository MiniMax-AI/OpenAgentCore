package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNewInstallIsCoreAndMySQLOnly(t *testing.T) {
	env, err := newEnv("example/core:1", "0.0.0.0", "8080", "")
	if err != nil {
		t.Fatal(err)
	}
	text, err := renderCompose(env)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"name: oac-core", "  mysql:", "  server:", "-sandbox-provider=none", `"${OAC_HOST}:${OAC_WEB_PORT}:8080"`} {
		if !strings.Contains(text, want) {
			t.Errorf("compose file lacks %q:\n%s", want, text)
		}
	}
	// The RPC ports stay closed until the operator asks for them.
	if strings.Contains(text, "OAC_RPC_PORT") || strings.Contains(text, "OAC_WORKER_PORT") {
		t.Errorf("a new install publishes an RPC port:\n%s", text)
	}
	if a, b := env.get("OAC_MASTER_KEY"), env.get("OAC_TOKEN_SECRET"); len(a) != 64 || a == b {
		t.Errorf("secrets are not distinct 32-byte values: %q %q", a, b)
	}
}

func TestExternalMySQLAndPublishedRPC(t *testing.T) {
	env, err := newEnv("example/core:1", "127.0.0.1", "9000", "oac:pw@tcp(db.internal:3306)/oac")
	if err != nil {
		t.Fatal(err)
	}
	env.set("OAC_RPC_PORT", "8081")
	text, err := renderCompose(env)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "mysql:") {
		t.Errorf("an external MySQL still starts a MySQL container:\n%s", text)
	}
	if got := env.get("OAC_MYSQL_DSN"); got != "oac:pw@tcp(db.internal:3306)/oac?parseTime=true&multiStatements=true" {
		t.Errorf("DSN = %q", got)
	}
	if !strings.Contains(text, `"${OAC_HOST}:${OAC_RPC_PORT}:8081"`) || strings.Contains(text, "OAC_WORKER_PORT") {
		t.Errorf("only the RPC port should be published:\n%s", text)
	}
	if _, err := newEnv("example/core:1", "0.0.0.0", "8080", "not-a-dsn"); err == nil {
		t.Error("a malformed DSN was accepted")
	}
}

func TestEnvFileKeepsCommentsAndOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), envFile)
	before := "# note\nOAC_IMAGE=old\n\n#OAC_RPC_PORT=8081\nOAC_WEB_PORT=8080\n"
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	env, err := readEnv(path)
	if err != nil {
		t.Fatal(err)
	}
	if env.get("OAC_RPC_PORT") != "" {
		t.Error("a commented setting was read as set")
	}
	env.set("OAC_IMAGE", "new")
	if got, want := env.String(), strings.Replace(before, "old", "new", 1); got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

func TestConsoleURLs(t *testing.T) {
	if got := consoleURLs("127.0.0.1", "9000"); len(got) != 1 || got[0] != "http://localhost:9000/ma/" {
		t.Errorf("loopback install: %v", got)
	}
	if got := consoleURLs("10.1.2.3", "8080"); len(got) != 2 || got[1] != "http://10.1.2.3:8080/ma/" {
		t.Errorf("fixed address: %v", got)
	}
}

func TestInstallLeavesAForeignDirectoryAlone(t *testing.T) {
	dir := t.TempDir()
	foreign := "OAC_IMAGE_CORE=ghcr.io/example/core@sha256:abc\n"
	if err := os.WriteFile(filepath.Join(dir, envFile), []byte(foreign), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(t.TempDir(), "docker")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(fake))
	err := install([]string{"--install-dir", dir, "--image", "example/core:1"})
	if err == nil || !strings.Contains(err.Error(), "different installation") {
		t.Fatalf("err = %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, envFile)); string(got) != foreign {
		t.Errorf("the foreign .env was changed: %q", got)
	}
	if _, err := os.Stat(filepath.Join(dir, composeFile)); err == nil {
		t.Error("a compose file was written into the foreign directory")
	}
}
