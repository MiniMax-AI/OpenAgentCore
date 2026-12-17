package migrate

import (
	"archive/tar"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/testmysql"
)

// newDB is an installation's database: the schema the server applies, and what each test adds.
func newDB(t *testing.T, prefix string, stmts ...string) *sql.DB {
	t.Helper()
	ctx := context.Background()
	db, err := store.OpenMySQL(ctx, testmysql.New(t, prefix))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.ApplySchema(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	return db
}

// dump is a table as text, read without this package: each row's columns by name, in key order.
func dump(t *testing.T, db *sql.DB, table, order string) string {
	t.Helper()
	rows, err := db.Query("SELECT * FROM " + table + " ORDER BY " + order)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	var b strings.Builder
	for rows.Next() {
		vals := make([]sql.NullString, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		m := map[string]any{}
		for i, c := range cols {
			if vals[i].Valid {
				m[c] = vals[i].String
			} else {
				m[c] = nil
			}
		}
		fmt.Fprintf(&b, "%q\n", fmt.Sprint(m))
	}
	return b.String()
}

func export(t *testing.T, db *sql.DB) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := Export(context.Background(), &buf, db); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// rewrite copies a stream through edit, which may change an entry or, returning false, end
// the stream there.
func rewrite(t *testing.T, stream []byte, edit func(h *tar.Header, body []byte) ([]byte, bool)) []byte {
	t.Helper()
	var out bytes.Buffer
	tr, tw := tar.NewReader(bytes.NewReader(stream)), tar.NewWriter(&out)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		body, _ := io.ReadAll(tr)
		body, keep := edit(h, body)
		if !keep {
			break
		}
		h.Size = int64(len(body))
		_ = tw.WriteHeader(h)
		_, _ = tw.Write(body)
	}
	_ = tw.Close()
	return out.Bytes()
}

const valuesTable = "CREATE TABLE t_values (id BIGINT NOT NULL, txt VARCHAR(64) NULL, raw LONGBLOB NULL, %s PRIMARY KEY (id)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin"

func source(t *testing.T) *sql.DB {
	return newDB(t, "oac_e2b_mig_src_",
		fmt.Sprintf(valuesTable, "legacy INT NOT NULL DEFAULT 0,"),
		`INSERT INTO t_values VALUES (1, 'a', NULL, 5), (2, '', x'00ff10', 0), (3, NULL, '', 1), (4, '中文 é', x'c328', 7)`,
		"CREATE TABLE plugin_x (k VARCHAR(8) NOT NULL, v TEXT NOT NULL, PRIMARY KEY (k)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin",
		`INSERT INTO plugin_x VALUES ('k1', 'v1')`,
		`INSERT INTO work (session_id, state, home, updated_at) VALUES ('sesn_same', 'stopped', 'docker:d1:oac-core', 10), ('sesn_ran', 'stopped', 'docker:d1:oac-core', 10)`,
	)
}

// The target lacks a column and a table of the source, has its columns in another order, a
// table of its own, rows to change and delete, and work rows that say its files are here.
func target(t *testing.T) *sql.DB {
	return newDB(t, "oac_e2b_mig_dst_",
		"CREATE TABLE t_values (raw LONGBLOB NULL, id BIGINT NOT NULL, txt VARCHAR(64) NULL, PRIMARY KEY (id)) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin",
		`INSERT INTO t_values (id, txt, raw) VALUES (1, 'old', NULL), (2, '', x'00ff10'), (9, 'gone', NULL)`,
		"CREATE TABLE only_here (id INT NOT NULL, PRIMARY KEY (id))",
		`INSERT INTO only_here VALUES (1), (2)`,
		`INSERT INTO work (session_id, state, home, updated_at) VALUES ('sesn_same', 'stopped', 'e2b:svc:scope', 10), ('sesn_ran', 'active', 'e2b:svc:scope', 99)`,
	)
}

func TestTablesAreMirroredAndASecondRunWritesNothing(t *testing.T) {
	ctx := context.Background()
	src, dst := source(t), target(t)
	stream := export(t, src)

	var out bytes.Buffer
	totals, err := Import(ctx, bytes.NewReader(stream), &out, dst)
	if err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	// t_values: 1 changed, 3 and 4 added, 9 removed, 2 the same once the column is added
	// with the source's default. plugin_x: 1 added. work: sesn_ran changed. only_here: 2 removed.
	if want := (changes{Added: 3, Changed: 2, Removed: 3}); totals.Rows != want || totals.Mismatches != 0 {
		t.Fatalf("totals = %+v, want rows %+v and no mismatch\n%s", totals, want, out.String())
	}
	for table, order := range map[string]string{"t_values": "id", "plugin_x": "k"} {
		if a, b := dump(t, src, table, order), dump(t, dst, table, order); a != b {
			t.Errorf("%s differs:\nsource\n%shere\n%s", table, a, b)
		}
	}
	if got := dump(t, dst, "only_here", "id"); got != "" {
		t.Errorf("only_here kept %s", got)
	}
	// Where a session's files are is this installation's to say, unless the session changed.
	var homes []string
	rows, _ := dst.Query("SELECT CONCAT(session_id, '=', home) FROM work ORDER BY session_id")
	for rows.Next() {
		var h string
		_ = rows.Scan(&h)
		homes = append(homes, h)
	}
	rows.Close()
	if fmt.Sprint(homes) != "[sesn_ran=docker:d1:oac-core sesn_same=e2b:svc:scope]" {
		t.Errorf("work homes = %v", homes)
	}

	out.Reset()
	totals, err = Import(ctx, bytes.NewReader(stream), &out, dst)
	if err != nil || totals.Rows != (changes{}) || totals.Mismatches != 0 {
		t.Fatalf("second run: totals %+v, %v\n%s", totals, err, out.String())
	}
}

func TestAStreamOfAnotherReleaseIsRefusedBeforeAnyWrite(t *testing.T) {
	src, dst := source(t), target(t)
	stream := rewrite(t, export(t, src), func(h *tar.Header, body []byte) ([]byte, bool) {
		if h.Name == "manifest.json" {
			body = bytes.Replace(body, []byte(schemaStamp), []byte(strings.Repeat("0", 64)), 1)
		}
		return body, true
	})
	before := dump(t, dst, "t_values", "id")
	if _, err := Import(context.Background(), bytes.NewReader(stream), io.Discard, dst); !errors.Is(err, ErrRelease) {
		t.Fatalf("err = %v, want ErrRelease", err)
	}
	if dump(t, dst, "t_values", "id") != before || dump(t, dst, "only_here", "id") == "" {
		t.Fatal("a refused stream changed the database")
	}
}

// A stream cut off before a table's end deletes none of that table's rows, nor empties a
// table the source does not have.
func TestACutStreamDeletesNothing(t *testing.T) {
	src, dst := source(t), target(t)
	stream := rewrite(t, export(t, src), func(h *tar.Header, body []byte) ([]byte, bool) {
		return body, h.Name != "db/t_values.sum"
	})
	if _, err := Import(context.Background(), bytes.NewReader(stream), io.Discard, dst); err == nil {
		t.Fatal("a cut stream was taken")
	}
	if !strings.Contains(dump(t, dst, "t_values", "id"), "gone") || dump(t, dst, "only_here", "id") == "" {
		t.Fatal("a cut stream deleted rows")
	}
}

// What this installation holds after an import is read back, not taken from the stream: a
// row the database stores otherwise than it was sent is a mismatch.
func TestTheReportFailsOnARowStoredOtherwise(t *testing.T) {
	src, dst := source(t), target(t)
	if _, err := dst.Exec("CREATE TRIGGER t_values_bump BEFORE INSERT ON t_values FOR EACH ROW SET NEW.txt = CONCAT(COALESCE(NEW.txt, ''), '!')"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	totals, err := Import(context.Background(), bytes.NewReader(export(t, src)), &out, dst)
	if !errors.Is(err, ErrMismatch) || totals.Mismatches != 1 || !strings.Contains(out.String(), "MISMATCH  table     t_values") {
		t.Fatalf("err = %v, totals %+v\n%s", err, totals, out.String())
	}
}
