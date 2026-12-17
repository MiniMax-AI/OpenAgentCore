package migrate

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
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
	if err := Export(context.Background(), &buf, db, t.TempDir(), nil); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// rewrite copies a stream through edit, which may change an entry or, returning false, end
// the stream there.
func sum(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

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
	totals, err := Import(ctx, bytes.NewReader(stream), &out, dst, t.TempDir(), nil)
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
	totals, err = Import(ctx, bytes.NewReader(stream), &out, dst, t.TempDir(), nil)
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
	if _, err := Import(context.Background(), bytes.NewReader(stream), io.Discard, dst, t.TempDir(), nil); !errors.Is(err, ErrRelease) {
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
	if _, err := Import(context.Background(), bytes.NewReader(stream), io.Discard, dst, t.TempDir(), nil); err == nil {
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
	totals, err := Import(context.Background(), bytes.NewReader(export(t, src)), &out, dst, t.TempDir(), nil)
	if !errors.Is(err, ErrMismatch) || totals.Mismatches != 1 || !strings.Contains(out.String(), "MISMATCH  table     t_values") {
		t.Fatalf("err = %v, totals %+v\n%s", err, totals, out.String())
	}
}

// tree writes files under root: a name ending in "/" is a directory, "-> x" a symlink to x.
func tree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(root, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		var err error
		switch {
		case strings.HasSuffix(name, "/"):
			err = os.MkdirAll(p, 0o750)
		case strings.HasPrefix(body, "-> "):
			err = os.Symlink(strings.TrimPrefix(body, "-> "), p)
		default:
			err = os.WriteFile(p, []byte(body), 0o640)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
}

// listing is a directory as text, read without this package.
func listing(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			t.Fatal(err)
		}
		info, _ := d.Info()
		rel, _ := filepath.Rel(root, p)
		body := ""
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			body, _ = os.Readlink(p)
		case info.Mode().IsRegular():
			data, _ := os.ReadFile(p)
			body = string(data)
		}
		fmt.Fprintf(&b, "%s %v %q\n", rel, info.Mode(), body)
		return nil
	})
	return b.String()
}

func TestTheDataDirectoryIsMirrored(t *testing.T) {
	ctx := context.Background()
	src, dst := source(t), target(t)
	from, to := t.TempDir(), t.TempDir()
	tree(t, from, map[string]string{
		"secrets.json": "{}", "files/f1": "one", "harnesses/b1/worker.mjs": "w", "harnesses/b1/bin/run": "-> ../worker.mjs", "empty/": "",
	})
	_ = os.Chmod(filepath.Join(from, "harnesses/b1/worker.mjs"), 0o755)
	tree(t, to, map[string]string{"files/f1": "stale", "files/extra": "x", "empty": "a file where the source has a directory"})

	var buf bytes.Buffer
	if err := Export(ctx, &buf, src, from, nil); err != nil {
		t.Fatal(err)
	}
	stream := buf.Bytes()
	var out bytes.Buffer
	totals, err := Import(ctx, bytes.NewReader(stream), &out, dst, to, nil)
	if err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	// Added: secrets.json, harnesses, harnesses/b1, worker.mjs, bin, run. Changed: f1, empty.
	if want := (changes{Added: 6, Changed: 2, Removed: 1}); totals.Files != want || totals.Mismatches != 0 {
		t.Fatalf("files %+v, want %+v\n%s", totals.Files, want, out.String())
	}
	if a, b := listing(t, from), listing(t, to); a != b {
		t.Fatalf("source\n%shere\n%s", a, b)
	}
	if !strings.Contains(out.String(), "ok        file      data/harnesses/b1/worker.mjs  f755 ") {
		t.Fatalf("the report has no line for a file:\n%s", out.String())
	}
	totals, err = Import(ctx, bytes.NewReader(stream), io.Discard, dst, to, nil)
	if err != nil || totals.Files != (changes{}) {
		t.Fatalf("second run: files %+v, %v", totals.Files, err)
	}

	// Cut off before the directory's end, the stream removes nothing.
	tree(t, to, map[string]string{"files/late": "kept"})
	cut := rewrite(t, stream, func(h *tar.Header, body []byte) ([]byte, bool) { return body, h.Name != "data.sums" })
	if _, err := Import(ctx, bytes.NewReader(cut), io.Discard, dst, to, nil); err == nil {
		t.Fatal("a cut stream was taken")
	}
	if _, err := os.Stat(filepath.Join(to, "files/late")); err != nil {
		t.Fatal("a cut stream removed a file")
	}
}

// dockerVolumes stands in for the volumes of Docker sandboxes: what a volume's archive is,
// by session, with names under workspace/ as the Engine gives them.
type dockerVolumes map[string][]byte

func (v dockerVolumes) WorkspaceVolumes(context.Context) (map[string]bool, error) {
	vols := map[string]bool{}
	for sid := range v {
		vols[sandbox.WorkspaceVolume(sid)] = true
	}
	return vols, nil
}

func (v dockerVolumes) Home(context.Context) (string, error) { return "docker:d1:oac-core", nil }

func (v dockerVolumes) ReadWorkspace(_ context.Context, sid string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(v[sid])), nil
}

// sandboxes stands in for E2B: the listing each session's /workspace holds, and the size it
// was created with. drop is a path a write leaves out.
type sandboxes struct {
	held  map[string]sandbox.Listing
	sizes map[string][2]int
	drop  string
}

func (s *sandboxes) Home(context.Context) (string, error) { return "e2b:svc:scope", nil }

func (s *sandboxes) WriteWorkspace(_ context.Context, opts contracts.SandboxCreateOptions, files io.Reader) (before, after sandbox.Listing, err error) {
	sent := sandbox.Listing{}
	tr := tar.NewReader(files)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err == nil {
			err = sent.Add(h, tr)
		}
		if err != nil {
			return nil, nil, err
		}
	}
	delete(sent, s.drop)
	before = s.held[opts.SessionID]
	s.held[opts.SessionID] = sent
	s.sizes[opts.SessionID] = [2]int{int(opts.CPUs), int(opts.MemoryMiB)}
	return before, sent, nil
}

func dockerArchive(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	_ = tw.WriteHeader(&tar.Header{Name: "workspace/", Typeflag: tar.TypeDir, Mode: 0o755})
	for _, name := range slices.Sorted(maps.Keys(files)) {
		_ = tw.WriteHeader(&tar.Header{Name: "workspace/" + name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(files[name]))})
		_, _ = tw.Write([]byte(files[name]))
	}
	_ = tw.WriteHeader(&tar.Header{Name: "workspace/again.txt", Typeflag: tar.TypeLink, Linkname: "workspace/" + slices.Sorted(maps.Keys(files))[0]})
	_ = tw.Close()
	return buf.Bytes()
}

// Sessions that ran in Docker sandboxes: one with its volume and an environment that sizes
// it, one from before files had a home, one whose volume is gone, a deleted one, and one
// whose files are no longer in its volume: it ran elsewhere since.
func workspaceSource(t *testing.T) (*sql.DB, dockerVolumes) {
	db := newDB(t, "oac_e2b_mig_src_",
		`INSERT INTO environments (env_id, group_id, name, config_json, networking_json, created_at, updated_at) VALUES ('env_1', 'default', 'sized', '{"resources":{"cpus":2,"memory_mib":2048}}', '{}', 1, 1)`,
		`INSERT INTO session_metadata (session_id, group_id, agent_id, agent_version, harness_id, harness_version, environment_id, deleted_at, created_at, updated_at) VALUES
		  ('sesn_a', 'default', 'agent_1', 1, 'builtin', '1', 'env_1', NULL, 1, 1), ('sesn_old', 'default', 'agent_1', 1, 'builtin', '1', 'env_2', NULL, 1, 1),
		  ('sesn_gone', 'default', 'agent_1', 1, 'builtin', '1', 'env_1', NULL, 1, 1), ('sesn_del', 'default', 'agent_1', 1, 'builtin', '1', 'env_1', 5, 1, 1),
		  ('sesn_ran', 'default', 'agent_1', 1, 'builtin', '1', 'env_1', NULL, 1, 1)`,
		`INSERT INTO work (session_id, home, moved_from) VALUES ('sesn_a', 'docker:d1:oac-core', ''), ('sesn_old', '', ''), ('sesn_gone', 'docker:d1:oac-core', 'docker:d0:oac-core'), ('sesn_del', 'docker:d1:oac-core', ''), ('sesn_ran', 'e2b:svc:scope', '')`,
	)
	return db, dockerVolumes{
		"sesn_a":   dockerArchive(t, map[string]string{"notes.txt": "kept", ".home/.bashrc": "alias ll=ls"}),
		"sesn_old": dockerArchive(t, map[string]string{"old.txt": "older"}),
		"sesn_del": dockerArchive(t, map[string]string{"del.txt": "deleted"}),
		"sesn_ran": dockerArchive(t, map[string]string{"old.txt": "out of date"}),
	}
}

func homes(t *testing.T, db *sql.DB) string {
	t.Helper()
	var out []string
	rows, err := db.Query("SELECT CONCAT(session_id, '=', home, '<', moved_from) FROM work ORDER BY session_id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var h string
		_ = rows.Scan(&h)
		out = append(out, h)
	}
	return strings.Join(out, " ")
}

func TestWorkspacesMoveToTheSandboxTheSessionResumes(t *testing.T) {
	ctx := context.Background()
	src, vols := workspaceSource(t)
	var buf bytes.Buffer
	if err := Export(ctx, &buf, src, t.TempDir(), vols); err != nil {
		t.Fatal(err)
	}
	stream := buf.Bytes()
	dst := newDB(t, "oac_e2b_mig_dst_")
	e2b := &sandboxes{held: map[string]sandbox.Listing{}, sizes: map[string][2]int{}}
	var out bytes.Buffer
	totals, err := Import(ctx, bytes.NewReader(stream), &out, dst, t.TempDir(), e2b)
	if err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	want := sandbox.Listing{"notes.txt": "f644 " + sum("kept"), ".home/.bashrc": "f644 " + sum("alias ll=ls"), "again.txt": "f644 " + sum("alias ll=ls")}
	if fmt.Sprint(e2b.held["sesn_a"]) != fmt.Sprint(want) || len(e2b.held) != 2 || e2b.sizes["sesn_a"] != [2]int{2, 2048} || e2b.sizes["sesn_old"] != [2]int{} {
		t.Fatalf("sandboxes hold %v, sized %v", e2b.held, e2b.sizes)
	}
	// The sessions whose files moved are told nothing: their files are where they run now.
	// One whose volume is gone moves as it would have on its own host, and is told.
	if got := homes(t, dst); got != "sesn_a=e2b:svc:scope< sesn_del=docker:d1:oac-core< sesn_gone=docker:d1:oac-core<docker:d0:oac-core sesn_old=e2b:svc:scope< sesn_ran=e2b:svc:scope<" {
		t.Fatalf("homes: %s", got)
	}
	if totals.Workspaces != 2 || totals.WorkspacePaths != 5 || totals.Left != 2 || totals.Mismatches != 0 ||
		!strings.Contains(out.String(), "not copied  sesn_gone  its files are at docker:d0:oac-core") ||
		!strings.Contains(out.String(), "not copied  sesn_ran  its files are at e2b:svc:scope") {
		t.Fatalf("totals %+v\n%s", totals, out.String())
	}

	totals, err = Import(ctx, bytes.NewReader(stream), io.Discard, dst, t.TempDir(), e2b)
	if err != nil || totals.Workspace != (changes{}) {
		t.Fatalf("second run: %+v, %v", totals, err)
	}
}

func TestAWorkspaceThatDiffersIsAMismatchAndKeepsItsHome(t *testing.T) {
	ctx := context.Background()
	src, vols := workspaceSource(t)
	var buf bytes.Buffer
	if err := Export(ctx, &buf, src, t.TempDir(), vols); err != nil {
		t.Fatal(err)
	}
	dst := newDB(t, "oac_e2b_mig_dst_")
	e2b := &sandboxes{held: map[string]sandbox.Listing{}, sizes: map[string][2]int{}, drop: "notes.txt"}
	var out bytes.Buffer
	totals, err := Import(ctx, bytes.NewReader(buf.Bytes()), &out, dst, t.TempDir(), e2b)
	if !errors.Is(err, ErrMismatch) || totals.Mismatches != 1 || !strings.Contains(out.String(), "MISMATCH  workspace sesn_a/notes.txt  source: f644 ") {
		t.Fatalf("err %v, totals %+v\n%s", err, totals, out.String())
	}
	if !strings.HasPrefix(homes(t, dst), "sesn_a=docker:d1:oac-core<") {
		t.Fatalf("a session whose files did not arrive was told they are here: %s", homes(t, dst))
	}
}

func TestWorkspacesNeedAnInstallThatCanHoldThem(t *testing.T) {
	ctx := context.Background()
	src, vols := workspaceSource(t)
	var buf bytes.Buffer
	if err := Export(ctx, &buf, src, t.TempDir(), vols); err != nil {
		t.Fatal(err)
	}
	dst := newDB(t, "oac_e2b_mig_dst_", `INSERT INTO work (session_id) VALUES ('sesn_here')`)
	if _, err := Import(ctx, bytes.NewReader(buf.Bytes()), io.Discard, dst, t.TempDir(), nil); err == nil || !strings.Contains(err.Error(), "OAC_SANDBOX=e2b") {
		t.Fatalf("err = %v", err)
	}
	if homes(t, dst) != "sesn_here=<" {
		t.Fatal("a refused stream changed the database")
	}

	// Cut off inside a workspace, the stream leaves that sandbox alone.
	cut := rewrite(t, buf.Bytes(), func(h *tar.Header, body []byte) ([]byte, bool) { return body, h.Name != "workspaces/sesn_old.sums" })
	e2b := &sandboxes{held: map[string]sandbox.Listing{}, sizes: map[string][2]int{}}
	if _, err := Import(ctx, bytes.NewReader(cut), io.Discard, dst, t.TempDir(), e2b); err == nil {
		t.Fatal("a cut stream was taken")
	}
	if _, wrote := e2b.held["sesn_old"]; wrote {
		t.Fatal("a workspace cut off was written")
	}
}
