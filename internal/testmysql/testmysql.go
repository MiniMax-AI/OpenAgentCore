// Package testmysql gives a test its own MySQL database.
package testmysql

import (
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-sql-driver/mysql"
)

// New creates an empty database and returns a DSN for it, with parseTime and
// multiStatements on. The database is dropped when the test ends.
//
// The server is the one OAC_TEST_MYSQL_DSN names (its database name is ignored).
// Without it, the server is root at 127.0.0.1:33306 with the password in the file
// OAC_TEST_MYSQL_PW_FILE names, by default ~/.config/openagentcore/mysql-test.pw.
func New(t testing.TB, prefix string) string {
	t.Helper()
	cfg := mysql.NewConfig()
	if dsn := os.Getenv("OAC_TEST_MYSQL_DSN"); dsn != "" {
		parsed, err := mysql.ParseDSN(dsn)
		if err != nil {
			t.Fatalf("OAC_TEST_MYSQL_DSN: %v", err)
		}
		cfg = parsed
	} else {
		path := os.Getenv("OAC_TEST_MYSQL_PW_FILE")
		if path == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				t.Fatal(err)
			}
			path = filepath.Join(home, ".config", "openagentcore", "mysql-test.pw")
		}
		password, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("the tests need MySQL 8.0; set OAC_TEST_MYSQL_DSN or put the root password of 127.0.0.1:33306 in %s: %v", path, err)
		}
		cfg.User, cfg.Passwd, cfg.Net, cfg.Addr = "root", strings.TrimSpace(string(password)), "tcp", "127.0.0.1:33306"
	}
	cfg.ParseTime, cfg.MultiStatements = true, true

	cfg.DBName = ""
	admin, err := sql.Open("mysql", cfg.FormatDSN())
	if err != nil {
		t.Fatal(err)
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	name := prefix + hex.EncodeToString(suffix)
	if _, err := admin.Exec("CREATE DATABASE `" + name + "` DEFAULT CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"); err != nil {
		admin.Close()
		t.Fatalf("create test database on %s: %v", cfg.Addr, err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP DATABASE IF EXISTS `" + name + "`")
		admin.Close()
	})
	cfg.DBName = name
	return cfg.FormatDSN()
}
