package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func openScratchMySQL(t *testing.T, clock ...func() int64) (*sql.DB, *EventStore) {
	t.Helper()
	adminDSN := os.Getenv("OAC_TEST_MYSQL_DSN")
	if adminDSN == "" {
		pwPath := os.Getenv("OAC_TEST_MYSQL_PW_FILE")
		if pwPath == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			pwPath = filepath.Join(home, ".config", "openagentcore", "mysql-test.pw")
		}
		pwBytes, err := os.ReadFile(pwPath)
		if err != nil {
			t.Fatalf("read mysql password file %s: %v", pwPath, err)
		}
		pw := strings.TrimSpace(string(pwBytes))
		if pw == "" {
			t.Fatalf("empty password in %s", pwPath)
		}
		adminDSN = fmt.Sprintf("root:%s@tcp(127.0.0.1:33306)/", pw)
	}

	ctx := context.Background()
	adminDB, err := OpenMySQL(ctx, adminDSN)
	if err != nil {
		t.Fatalf("open admin mysql: %v", err)
	}

	rnd := make([]byte, 4)
	if _, err := rand.Read(rnd); err != nil {
		_ = adminDB.Close()
		t.Fatal(err)
	}
	dbName := "oac_g1_" + hex.EncodeToString(rnd)
	if _, err := adminDB.ExecContext(ctx, "CREATE DATABASE `"+dbName+"` DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"); err != nil {
		_ = adminDB.Close()
		t.Fatalf("create scratch db: %v", err)
	}

	t.Cleanup(func() {
		_, _ = adminDB.Exec("DROP DATABASE IF EXISTS `" + dbName + "`")
		_ = adminDB.Close()
	})

	testDSN := adminDSN
	if strings.Contains(testDSN, ")/") {
		idx := strings.Index(testDSN, ")/")
		suffix := testDSN[idx+2:]
		qIdx := strings.IndexByte(suffix, '?')
		query := ""
		if qIdx >= 0 {
			query = suffix[qIdx:]
		}
		testDSN = testDSN[:idx+2] + dbName + query
	} else {
		testDSN = strings.TrimRight(testDSN, "/") + "/" + dbName
	}

	db, err := OpenMySQL(ctx, testDSN)
	if err != nil {
		t.Fatalf("open scratch mysql: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	if err := ApplySchema(ctx, db); err != nil {
		t.Fatalf("apply schema: %v", err)
	}
	return db, NewEventStore(db, clock...)
}
