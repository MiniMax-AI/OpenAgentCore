package migrate

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// table is what the stream says of one table: its columns in the order a row lists them,
// its primary key, and the statement that creates it.
type table struct {
	Name    string   `json:"name"`
	Columns []column `json:"columns"`
	Key     []string `json:"key"`
	Create  string   `json:"create"`
}

type column struct {
	Name string `json:"name"`
	// Binary columns are written as bytes and the others as text in the connection's
	// character set.
	Binary bool `json:"binary,omitempty"`
}

// localColumns say where an install keeps a session's files. The import sets them for the
// workspaces it moves, so they are not compared: a row that differs from the source only
// there is left as it is.
var localColumns = map[string]map[string]bool{"work": {"home": true, "moved_from": true}}

// tableSum is a table's end in the stream: how many rows it has and the checksum of them.
type tableSum struct {
	Rows   int    `json:"rows"`
	SHA256 string `json:"sha256"`
}

type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// readTables describes the base tables of the database q is connected to.
func readTables(ctx context.Context, q querier) ([]table, error) {
	byName := map[string]*table{}
	var names []string
	err := scanEach(ctx, q, `SELECT TABLE_NAME FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_SCHEMA = DATABASE() AND TABLE_TYPE = 'BASE TABLE' ORDER BY TABLE_NAME`, func(s ...string) {
		byName[s[0]] = &table{Name: s[0]}
		names = append(names, s[0])
	})
	if err == nil {
		err = scanEach(ctx, q, `SELECT TABLE_NAME, COLUMN_NAME, DATA_TYPE FROM INFORMATION_SCHEMA.COLUMNS WHERE TABLE_SCHEMA = DATABASE() ORDER BY TABLE_NAME, ORDINAL_POSITION`, func(s ...string) {
			if t := byName[s[0]]; t != nil {
				t.Columns = append(t.Columns, column{Name: s[1], Binary: strings.HasSuffix(s[2], "binary") || strings.HasSuffix(s[2], "blob")})
			}
		})
	}
	if err == nil {
		err = scanEach(ctx, q, `SELECT TABLE_NAME, COLUMN_NAME FROM INFORMATION_SCHEMA.KEY_COLUMN_USAGE WHERE TABLE_SCHEMA = DATABASE() AND CONSTRAINT_NAME = 'PRIMARY' ORDER BY TABLE_NAME, ORDINAL_POSITION`, func(s ...string) {
			if t := byName[s[0]]; t != nil {
				t.Key = append(t.Key, s[1])
			}
		})
	}
	if err != nil {
		return nil, err
	}
	out := make([]table, 0, len(names))
	for _, n := range names {
		t := byName[n]
		if len(t.Key) == 0 {
			return nil, fmt.Errorf("table %s has no primary key, so its rows cannot be matched", n)
		}
		if err := scanEach(ctx, q, "SHOW CREATE TABLE "+quote(n), func(s ...string) { t.Create = s[1] }); err != nil {
			return nil, err
		}
		out = append(out, *t)
	}
	return out, nil
}

// scanEach calls fn with the text of every row of a query.
func scanEach(ctx context.Context, q querier, query string, fn func(...string)) error {
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return err
	}
	vals := make([]sql.NullString, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		s := make([]string, len(vals))
		for i, v := range vals {
			s[i] = v.String
		}
		fn(s...)
	}
	return rows.Err()
}

func quote(name string) string { return "`" + strings.ReplaceAll(name, "`", "``") + "`" }

func columnList(t table) string {
	names := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		names[i] = quote(c.Name)
	}
	return strings.Join(names, ", ")
}

// readRows calls fn with each row of t, the values in the order of t.Columns. A NULL is nil.
func readRows(ctx context.Context, q querier, t table, fn func([][]byte) error) error {
	rows, err := q.QueryContext(ctx, "SELECT "+columnList(t)+" FROM "+quote(t.Name))
	if err != nil {
		return err
	}
	defer rows.Close()
	raw := make([]sql.RawBytes, len(t.Columns))
	ptrs := make([]any, len(raw))
	for i := range raw {
		ptrs[i] = &raw[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		vals := make([][]byte, len(raw))
		for i, v := range raw {
			if v != nil {
				vals[i] = append([]byte{}, v...)
			}
		}
		if err := fn(vals); err != nil {
			return err
		}
	}
	return rows.Err()
}

// encodeValues writes the values of the columns that pass keep, each told apart from NULL
// and from its neighbours.
func encodeValues(w interface{ Write([]byte) (int, error) }, t table, vals [][]byte, keep func(column) bool) {
	var n [9]byte
	for i, c := range t.Columns {
		if !keep(c) {
			continue
		}
		if vals[i] == nil {
			_, _ = w.Write(n[:1])
			continue
		}
		n[0] = 1
		binary.BigEndian.PutUint64(n[1:], uint64(len(vals[i])))
		_, _ = w.Write(n[:])
		_, _ = w.Write(vals[i])
		n[0] = 0
	}
}

// rowSum is what two rows are compared by: every column but the local ones.
func rowSum(t table, vals [][]byte) [32]byte {
	h := sha256.New()
	local := localColumns[t.Name]
	encodeValues(h, t, vals, func(c column) bool { return !local[c.Name] })
	return [32]byte(h.Sum(nil))
}

func rowKey(t table, vals [][]byte) string {
	var b strings.Builder
	encodeValues(&b, t, vals, func(c column) bool { return slices.Contains(t.Key, c.Name) })
	return b.String()
}

// sumOf is the checksum of a table: of its rows' sums, in an order that does not depend on
// how the rows were read.
func sumOf(sums [][32]byte) tableSum {
	slices.SortFunc(sums, func(a, b [32]byte) int { return bytes.Compare(a[:], b[:]) })
	h := sha256.New()
	for _, s := range sums {
		h.Write(s[:])
	}
	return tableSum{Rows: len(sums), SHA256: hex.EncodeToString(h.Sum(nil))}
}

// checkTable reads a table back and sums it.
func checkTable(ctx context.Context, q querier, t table) (tableSum, error) {
	var sums [][32]byte
	err := readRows(ctx, q, t, func(vals [][]byte) error {
		sums = append(sums, rowSum(t, vals))
		return nil
	})
	return sumOf(sums), err
}

// chunkBytes is about how much of a table one entry of the stream carries.
const chunkBytes = 8 << 20

// exportTable writes a table's rows in entries db/<table>/<n>, one JSON array per row with
// each value null or base64, and then its end, db/<table>.sum.
func exportTable(ctx context.Context, q querier, t table, s *streamWriter) error {
	var buf bytes.Buffer
	var sums [][32]byte
	part := 0
	flush := func() error {
		part++
		err := s.put(fmt.Sprintf("db/%s/%06d", t.Name, part), buf.Bytes())
		buf.Reset()
		return err
	}
	err := readRows(ctx, q, t, func(vals [][]byte) error {
		sums = append(sums, rowSum(t, vals))
		line, err := json.Marshal(vals)
		if err != nil {
			return err
		}
		buf.Write(line)
		buf.WriteByte('\n')
		if buf.Len() >= chunkBytes {
			return flush()
		}
		return nil
	})
	if err == nil && buf.Len() > 0 {
		err = flush()
	}
	if err != nil {
		return fmt.Errorf("read table %s: %w", t.Name, err)
	}
	return s.putJSON("db/"+t.Name+".sum", sumOf(sums))
}

// tableImport makes a table of this database hold the rows the stream has for it.
type tableImport struct {
	db *sql.DB
	t  table
	// target holds the rows of this database that no row of the stream has matched yet.
	target   map[string]targetRow
	got      [][32]byte
	batch    [][][]byte
	batchLen int
	changes
}

type targetRow struct {
	sum [32]byte
	key [][]byte
}

// changes counts what an import wrote.
type changes struct{ Added, Changed, Removed int }

func (c *changes) add(o changes) {
	c.Added, c.Changed, c.Removed = c.Added+o.Added, c.Changed+o.Changed, c.Removed+o.Removed
}

func startTable(ctx context.Context, db *sql.DB, t table) (*tableImport, error) {
	ti := &tableImport{db: db, t: t, target: map[string]targetRow{}}
	keyIdx := make([]int, len(t.Key))
	for i, k := range t.Key {
		keyIdx[i] = slices.IndexFunc(t.Columns, func(c column) bool { return c.Name == k })
	}
	err := readRows(ctx, db, t, func(vals [][]byte) error {
		key := make([][]byte, len(keyIdx))
		for i, j := range keyIdx {
			key[i] = vals[j]
		}
		ti.target[rowKey(t, vals)] = targetRow{sum: rowSum(t, vals), key: key}
		return nil
	})
	return ti, err
}

// rows takes one entry of the table's rows.
func (ti *tableImport) rows(ctx context.Context, data []byte) error {
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(nil, len(data)+1)
	for sc.Scan() {
		var vals [][]byte
		if err := json.Unmarshal(sc.Bytes(), &vals); err != nil || len(vals) != len(ti.t.Columns) {
			return fmt.Errorf("a row of %s in the stream is not one value per column: %v", ti.t.Name, err)
		}
		sum := rowSum(ti.t, vals)
		ti.got = append(ti.got, sum)
		key := rowKey(ti.t, vals)
		if old, ok := ti.target[key]; ok {
			delete(ti.target, key)
			if old.sum == sum {
				continue
			}
			ti.Changed++
		} else {
			ti.Added++
		}
		ti.batch = append(ti.batch, vals)
		for _, v := range vals {
			ti.batchLen += len(v)
		}
		if len(ti.batch) >= 500 || ti.batchLen >= 4<<20 {
			if err := ti.flush(ctx); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}

// arg is how a value is sent: text columns as text, so the server reads it in the
// connection's character set.
func arg(c column, v []byte) any {
	if v == nil || c.Binary {
		return v
	}
	return string(v)
}

func (ti *tableImport) flush(ctx context.Context) error {
	if len(ti.batch) == 0 {
		return nil
	}
	one := "(" + strings.Repeat("?, ", len(ti.t.Columns)-1) + "?)"
	args := make([]any, 0, len(ti.batch)*len(ti.t.Columns))
	for _, vals := range ti.batch {
		for i, c := range ti.t.Columns {
			args = append(args, arg(c, vals[i]))
		}
	}
	// REPLACE also clears a row of this database that holds a unique value of the new one.
	query := "REPLACE INTO " + quote(ti.t.Name) + " (" + columnList(ti.t) + ") VALUES " + strings.Repeat(one+", ", len(ti.batch)-1) + one
	ti.batch, ti.batchLen = ti.batch[:0], 0
	if _, err := ti.db.ExecContext(ctx, query, args...); err != nil {
		return fmt.Errorf("write rows of %s: %w", ti.t.Name, err)
	}
	return nil
}

// finish takes the table's end: once the stream's rows add up to it, the rows the stream
// does not have are deleted, and the table is read back.
func (ti *tableImport) finish(ctx context.Context, want tableSum) (tableSum, error) {
	if err := ti.flush(ctx); err != nil {
		return tableSum{}, err
	}
	if got := sumOf(ti.got); got != want {
		return tableSum{}, fmt.Errorf("the stream's rows of %s add up to %d rows %s, and its end says %d rows %s", ti.t.Name, got.Rows, got.SHA256, want.Rows, want.SHA256)
	}
	keyCols := make([]column, len(ti.t.Key))
	names := make([]string, len(ti.t.Key))
	for i, k := range ti.t.Key {
		keyCols[i] = ti.t.Columns[slices.IndexFunc(ti.t.Columns, func(c column) bool { return c.Name == k })]
		names[i] = quote(k)
	}
	one := "(" + strings.Repeat("?, ", len(names)-1) + "?)"
	var stale []targetRow
	for _, r := range ti.target {
		stale = append(stale, r)
	}
	for len(stale) > 0 {
		n := min(len(stale), 500)
		var args []any
		for _, r := range stale[:n] {
			for i, c := range keyCols {
				args = append(args, arg(c, r.key[i]))
			}
		}
		query := "DELETE FROM " + quote(ti.t.Name) + " WHERE (" + strings.Join(names, ", ") + ") IN (" + strings.Repeat(one+", ", n-1) + one + ")"
		if _, err := ti.db.ExecContext(ctx, query, args...); err != nil {
			return tableSum{}, fmt.Errorf("delete rows of %s: %w", ti.t.Name, err)
		}
		ti.Removed += n
		stale = stale[n:]
	}
	return checkTable(ctx, ti.db, ti.t)
}

// prepareTables makes this database able to take the source's rows: a table it lacks is
// created and a column added, both as the source defines them.
func prepareTables(ctx context.Context, db *sql.DB, source, here []table) error {
	have := map[string]table{}
	for _, t := range here {
		have[t.Name] = t
	}
	for _, t := range source {
		mine, ok := have[t.Name]
		if !ok {
			if _, err := db.ExecContext(ctx, t.Create); err != nil {
				return fmt.Errorf("create table %s: %w", t.Name, err)
			}
			continue
		}
		for _, c := range t.Columns {
			if slices.ContainsFunc(mine.Columns, func(m column) bool { return m.Name == c.Name }) {
				continue
			}
			def := ""
			for _, line := range strings.Split(t.Create, "\n") {
				if line = strings.TrimSpace(line); strings.HasPrefix(line, quote(c.Name)+" ") {
					def = strings.TrimSuffix(line, ",")
				}
			}
			if def == "" {
				return fmt.Errorf("add column %s.%s: the source's definition of the table does not name it", t.Name, c.Name)
			}
			if _, err := db.ExecContext(ctx, "ALTER TABLE "+quote(t.Name)+" ADD COLUMN "+def); err != nil {
				return fmt.Errorf("add column %s.%s: %w", t.Name, c.Name, err)
			}
		}
	}
	return nil
}
