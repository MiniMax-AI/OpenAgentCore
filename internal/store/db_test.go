package store

import (
	"testing"

	"github.com/go-sql-driver/mysql"
)

// The DSN the server opens must name the same user, password, host and database as the
// one it was given, whatever characters the password holds.
func TestNormalizeMySQLDSNKeepsThePassword(t *testing.T) {
	for _, dsn := range []string{
		"oac:plain@tcp(db:3306)/oac",
		"oac:p?ss@tcp(db:3306)/oac",
		"oac:p?ss@tcp(db:3306)/oac?parseTime=true&multiStatements=true",
		"oac:a/b?c@tcp(db:3306)/oac?multiStatements=true",
	} {
		want, err := mysql.ParseDSN(dsn)
		if err != nil {
			t.Fatalf("%s: %v", dsn, err)
		}
		got, err := mysql.ParseDSN(NormalizeMySQLDSN(dsn))
		if err != nil {
			t.Errorf("%s: normalized form does not parse: %v", dsn, err)
			continue
		}
		if got.User != want.User || got.Passwd != want.Passwd || got.Addr != want.Addr || got.DBName != want.DBName {
			t.Errorf("%s: normalized to %s:%s@%s/%s", dsn, got.User, got.Passwd, got.Addr, got.DBName)
		}
		if got.Collation != "utf8mb4_bin" || got.MultiStatements != want.MultiStatements {
			t.Errorf("%s: collation=%q multiStatements=%v", dsn, got.Collation, got.MultiStatements)
		}
	}
}
