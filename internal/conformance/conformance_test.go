package conformance_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func openScratchMySQLForConformance(t *testing.T) (*sql.DB, *store.EventStore) {
	t.Helper()
	adminDSN := os.Getenv("OAC_TEST_MYSQL_DSN")
	if adminDSN == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Fatal(err)
		}
		pwBytes, err := os.ReadFile(filepath.Join(home, ".config", "openagentcore", "mysql-test.pw"))
		if err != nil {
			t.Fatalf("read mysql password: %v", err)
		}
		adminDSN = fmt.Sprintf("root:%s@tcp(127.0.0.1:33306)/", strings.TrimSpace(string(pwBytes)))
	}
	ctx := context.Background()
	adminDB, err := store.OpenMySQL(ctx, adminDSN)
	if err != nil {
		t.Fatalf("open admin mysql: %v", err)
	}
	rnd := make([]byte, 4)
	_, _ = rand.Read(rnd)
	dbName := "oac_conf_" + hex.EncodeToString(rnd)
	if _, err := adminDB.ExecContext(ctx, "CREATE DATABASE `"+dbName+"` DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"); err != nil {
		_ = adminDB.Close()
		t.Fatalf("create db: %v", err)
	}
	t.Cleanup(func() {
		_, _ = adminDB.Exec("DROP DATABASE IF EXISTS `" + dbName + "`")
		_ = adminDB.Close()
	})
	testDSN := strings.TrimRight(adminDSN, "/") + "/" + dbName
	db, err := store.OpenMySQL(ctx, testDSN)
	if err != nil {
		t.Fatalf("open scratch mysql: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := store.ApplySchema(ctx, db); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	return db, store.NewEventStore(db, nil)
}

func TestBeta7All5RPCConformanceSuites(t *testing.T) {
	db, es := openScratchMySQLForConformance(t)
	bell := store.NewLocalDoorbell()
	previews := store.NewMemoryPreviewChannel()
	sl := store.NewSessionLog(es, store.SessionLogOptions{Doorbell: bell})
	agents := store.NewAgentRegistry(db, nil)
	skills := store.NewSkillRegistry(db, nil)
	rq := store.NewRunQueue(db, es, bell, store.RunQueueOptions{})

	rpcSrv := api.NewRPCServer(db, es, sl, bell, previews, agents, skills, rq, []byte("test-work-secret-32-bytes-long!!"))
	rpcSrv.TestFacade = api.NewTestFacade("conformance")
	defer rpcSrv.RingFeed.Close()

	srv := httptest.NewServer(rpcSrv)
	defer srv.Close()

	var cmd *exec.Cmd
	if fnmBin, err := exec.LookPath("fnm"); err == nil {
		cmd = exec.Command(fnmBin, "exec", "--using=24", "node", "runner.mjs")
	} else if home, err := os.UserHomeDir(); err == nil {
		fnmFallback := filepath.Join(home, ".local", "share", "fnm", "fnm")
		if _, err := os.Stat(fnmFallback); err == nil {
			cmd = exec.Command(fnmFallback, "exec", "--using=24", "node", "runner.mjs")
		}
	}
	if cmd == nil {
		cmd = exec.Command("node", "runner.mjs")
	}
	cmd.Dir = "."
	cmd.Env = append(os.Environ(), "OAC_RPC_URL="+srv.URL)
	out, err := cmd.CombinedOutput()
	t.Log(string(out))
	if err != nil {
		t.Fatalf("node conformance runner failed: %v", err)
	}
	if !strings.Contains(string(out), "ALL_CONFORMANCE_PASSED:") {
		t.Fatalf("missing pass summary in output")
	}
}
