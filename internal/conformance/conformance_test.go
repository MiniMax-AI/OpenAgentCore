package conformance_test

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/testmysql"
	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func openScratchMySQLForConformance(t *testing.T) (*sql.DB, *store.EventStore) {
	t.Helper()
	ctx := context.Background()
	db, err := store.OpenMySQL(ctx, testmysql.New(t, "oac_conf_"))
	if err != nil {
		t.Fatalf("open scratch mysql: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := store.ApplySchema(ctx, db); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	return db, store.NewEventStore(db, nil)
}

func TestAll5RPCConformanceSuites(t *testing.T) {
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
