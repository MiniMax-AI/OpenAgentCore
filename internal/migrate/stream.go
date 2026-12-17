// Package migrate moves all the data of an installation to another one as one archive
// stream, and checks that the other one then holds the same: the database's rows, the files
// of the data directory, and the files of sessions' workspaces.
//
// The stream's entries, in order:
//
//	manifest.json             the schema's stamp, the tables and the sessions whose workspace follows
//	db/<table>/<n>            rows: one JSON array per row, each value null or base64
//	db/<table>.sum            the table's end: its row count and checksum
//	data/<path>               the data directory
//	data.sums                 its end: the listing of what it holds
//	workspaces/<session>/...  a session's /workspace
//	workspaces/<session>.sums its end
//	end
//
// An import deletes nothing a section's end has not been read for, so a stream that is cut
// off leaves rows and files it did not reach as they were.
package migrate

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
)

// schemaStamp names the schema this build writes. Rows move only between installs that
// have the same one: the same release.
var schemaStamp = func() string {
	sum := sha256.Sum256([]byte(contracts.SchemaSQL))
	return hex.EncodeToString(sum[:])
}()

type manifest struct {
	Schema     string        `json:"schema"`
	Tables     []table       `json:"tables"`
	Workspaces []string      `json:"workspaces"`
	Left       []leftSession `json:"left"`
}

type streamWriter struct{ tw *tar.Writer }

func (s *streamWriter) put(name string, data []byte) error {
	if err := s.tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(data)), ModTime: time.Unix(0, 0)}); err != nil {
		return err
	}
	_, err := s.tw.Write(data)
	return err
}

func (s *streamWriter) putJSON(name string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return s.put(name, data)
}

// WorkspaceReader is where an export reads sessions' workspaces from.
type WorkspaceReader interface {
	Home(ctx context.Context) (string, error)
	WorkspaceVolumes(ctx context.Context) (map[string]bool, error)
	ReadWorkspace(ctx context.Context, sessionID string) (io.ReadCloser, error)
}

// WorkspaceWriter is where an import writes them.
type WorkspaceWriter interface {
	Home(ctx context.Context) (string, error)
	WriteWorkspace(ctx context.Context, opts contracts.SandboxCreateOptions, files io.Reader) (before, after sandbox.Listing, err error)
}

// Export writes the stream of this installation's data to w: the database, the data
// directory, and the workspaces ws has. Nothing may write to any of them meanwhile.
func Export(ctx context.Context, w io.Writer, db *sql.DB, dataDir string, ws WorkspaceReader) error {
	tx, err := db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	tables, err := readTables(ctx, tx)
	if err != nil {
		return err
	}
	m := manifest{Schema: schemaStamp, Tables: tables}
	if m.Workspaces, m.Left, err = findWorkspaces(ctx, tx, ws); err != nil {
		return err
	}
	s := &streamWriter{tw: tar.NewWriter(w)}
	if err := s.putJSON("manifest.json", m); err != nil {
		return err
	}
	for _, t := range tables {
		if err := exportTable(ctx, tx, t, s); err != nil {
			return err
		}
	}
	if err := exportDir(dataDir, s); err != nil {
		return err
	}
	for _, sid := range m.Workspaces {
		if err := exportWorkspace(ctx, ws, sid, s); err != nil {
			return err
		}
	}
	if err := s.put("end", nil); err != nil {
		return err
	}
	return s.tw.Close()
}

// ErrRelease is a stream from an installation with another schema.
var ErrRelease = errors.New("the stream comes from an installation of another release; install the same release on both sides")

// ErrMismatch is an import after which this installation does not hold what the stream
// says the source held.
var ErrMismatch = errors.New("this installation does not hold what the source held")

// Totals is what an import wrote and what it checked.
type Totals struct {
	Rows, Files, Workspace changes
	Tables                 int
	DataFiles              int
	Workspaces             int
	WorkspacePaths         int
	// Left counts sessions with files somewhere that are not in the stream.
	Left       int
	Mismatches int
}

// entries reads a stream one entry at a time, and can put one back.
type entries struct {
	tr   *tar.Reader
	held *tar.Header
}

func (e *entries) next() (*tar.Header, error) {
	if h := e.held; h != nil {
		e.held = nil
		return h, nil
	}
	h, err := e.tr.Next()
	if err == io.EOF {
		return nil, errors.New("the stream ended before its end entry; nothing it did not reach was deleted, so run the same command again")
	}
	return h, err
}

func (e *entries) readJSON(v any) error {
	return json.NewDecoder(e.tr).Decode(v)
}

// Import makes this installation hold the data of the stream read from r: the database, the
// data directory and the workspaces, which ws writes. It prints to out a report that checks
// every table and file against the source, and returns ErrMismatch when any differs.
func Import(ctx context.Context, r io.Reader, out io.Writer, db *sql.DB, dataDir string, ws WorkspaceWriter) (Totals, error) {
	in := &entries{tr: tar.NewReader(r)}
	var m manifest
	if h, err := in.next(); err != nil || h.Name != "manifest.json" {
		return Totals{}, fmt.Errorf("the stream does not start with a manifest: %v", err)
	}
	if err := in.readJSON(&m); err != nil {
		return Totals{}, fmt.Errorf("read the manifest: %w", err)
	}
	if m.Schema != schemaStamp {
		return Totals{}, ErrRelease
	}
	if len(m.Workspaces) > 0 && ws == nil {
		return Totals{}, fmt.Errorf("the stream has the files of %d sessions, and only an install with OAC_SANDBOX=e2b can take them", len(m.Workspaces))
	}
	here, err := readTables(ctx, db)
	if err != nil {
		return Totals{}, err
	}
	if err := prepareTables(ctx, db, m.Tables, here); err != nil {
		return Totals{}, err
	}
	rep := &report{w: out}
	if err := importTables(ctx, in, db, m.Tables, here, rep); err != nil {
		return rep.Totals, err
	}
	if err := importDir(in, dataDir, rep); err != nil {
		return rep.Totals, err
	}
	if err := importWorkspaces(ctx, in, db, ws, m, rep); err != nil {
		return rep.Totals, err
	}
	h, err := in.next()
	if err != nil {
		return rep.Totals, err
	}
	if h.Name != "end" {
		return rep.Totals, fmt.Errorf("unexpected entry %s in the stream", h.Name)
	}
	rep.summary()
	if rep.Mismatches > 0 {
		return rep.Totals, ErrMismatch
	}
	return rep.Totals, nil
}

// importTables takes the db/ entries. A table only this installation has is emptied, as the
// source has no rows for it.
func importTables(ctx context.Context, in *entries, db *sql.DB, source, here []table, rep *report) error {
	byName := map[string]table{}
	for _, t := range source {
		byName[t.Name] = t
	}
	var cur *tableImport
	done := map[string]bool{}
	for {
		h, err := in.next()
		if err != nil {
			return err
		}
		rest, ok := strings.CutPrefix(h.Name, "db/")
		if !ok {
			in.held = h
			break
		}
		name, part, chunk := strings.Cut(rest, "/")
		if !chunk {
			name = strings.TrimSuffix(rest, ".sum")
		}
		t, known := byName[name]
		if !known || done[name] {
			return fmt.Errorf("unexpected entry %s in the stream", h.Name)
		}
		if cur == nil || cur.t.Name != name {
			if cur != nil {
				return fmt.Errorf("the rows of %s end without their sum", cur.t.Name)
			}
			if cur, err = startTable(ctx, db, t); err != nil {
				return fmt.Errorf("read table %s: %w", name, err)
			}
		}
		if chunk && part != "" {
			data, err := io.ReadAll(in.tr)
			if err == nil {
				err = cur.rows(ctx, data)
			}
			if err != nil {
				return err
			}
			continue
		}
		var want tableSum
		if err := in.readJSON(&want); err != nil {
			return fmt.Errorf("read the sum of %s: %w", name, err)
		}
		got, err := cur.finish(ctx, want)
		if err != nil {
			return err
		}
		rep.table(name, want, got, cur.changes)
		done[name], cur = true, nil
	}
	if cur != nil {
		return fmt.Errorf("the rows of %s end without their sum", cur.t.Name)
	}
	for _, t := range source {
		if !done[t.Name] {
			return fmt.Errorf("the stream has no rows for table %s", t.Name)
		}
	}
	for _, t := range here {
		if _, ok := byName[t.Name]; ok {
			continue
		}
		res, err := db.ExecContext(ctx, "DELETE FROM "+quote(t.Name))
		if err != nil {
			return fmt.Errorf("empty table %s: %w", t.Name, err)
		}
		n, _ := res.RowsAffected()
		got, err := checkTable(ctx, db, t)
		if err != nil {
			return err
		}
		rep.table(t.Name, sumOf(nil), got, changes{Removed: int(n)})
	}
	return nil
}

// importDir takes the data/ entries and data.sums.
func importDir(in *entries, root string, rep *report) error {
	d, err := startDir(root)
	if err != nil {
		return fmt.Errorf("read the data directory: %w", err)
	}
	for {
		h, err := in.next()
		if err != nil {
			return err
		}
		if rest, ok := strings.CutPrefix(h.Name, "data/"); ok {
			h.Name = rest
			if err := d.entry(h, in.tr); err != nil {
				return fmt.Errorf("write %s in the data directory: %w", rest, err)
			}
			continue
		}
		if h.Name != "data.sums" {
			return fmt.Errorf("unexpected entry %s in the stream", h.Name)
		}
		want := sandbox.Listing{}
		if err := in.readJSON(&want); err != nil {
			return fmt.Errorf("read data.sums: %w", err)
		}
		got, err := d.finish(want)
		if err != nil {
			return err
		}
		rep.Files.add(d.changes)
		rep.DataFiles += len(want)
		rep.listing("file", "data/", want, got)
		return nil
	}
}

// report prints a line for every check as it is made, and the totals at the end.
type report struct {
	w io.Writer
	Totals
}

func (r *report) check(kind, name, source, here, note string) {
	if source == here {
		fmt.Fprintf(r.w, "ok        %-9s %s  %s%s\n", kind, name, source, note)
		return
	}
	r.Mismatches++
	fmt.Fprintf(r.w, "MISMATCH  %-9s %s  source: %s  here: %s%s\n", kind, name, source, here, note)
}

func (r *report) table(name string, source, here tableSum, c changes) {
	r.Tables++
	r.Rows.add(c)
	show := func(s tableSum) string { return fmt.Sprintf("%d rows %s", s.Rows, s.SHA256[:16]) }
	r.check("table", name, show(source), show(here), fmt.Sprintf("  (+%d ~%d -%d)", c.Added, c.Changed, c.Removed))
}

// listing checks every path of a directory.
func (r *report) listing(kind, prefix string, source, here sandbox.Listing) {
	show := func(v string, ok bool) string {
		if !ok {
			return "(absent)"
		}
		return v
	}
	paths := slices.Sorted(maps.Keys(source))
	for p := range here {
		if _, ok := source[p]; !ok {
			paths = append(paths, p)
		}
	}
	for _, p := range paths {
		s, inSource := source[p]
		h, inHere := here[p]
		// A name with a line break stays on its line.
		q := strconv.Quote(p)
		r.check(kind, prefix+q[1:len(q)-1], show(s, inSource), show(h, inHere), "")
	}
}

// workspace checks a session's /workspace and reports whether it matches.
func (r *report) workspace(sid string, source, before, after sandbox.Listing) bool {
	mismatches := r.Mismatches
	r.Workspaces++
	r.WorkspacePaths += len(source)
	for _, p := range sandbox.Diff(before, after) {
		switch _, was := before[p]; {
		case !was:
			r.Workspace.Added++
		case after[p] == "":
			r.Workspace.Removed++
		default:
			r.Workspace.Changed++
		}
	}
	r.listing("workspace", sid+"/", source, after)
	return r.Mismatches == mismatches
}

func (r *report) left(l leftSession) {
	r.Left++
	fmt.Fprintf(r.w, "not copied  %s  its files are at %s\n", l.Session, l.Home)
}

func (r *report) summary() {
	fmt.Fprintf(r.w, "\nwritten: rows +%d ~%d -%d; data files +%d ~%d -%d; session file paths +%d ~%d -%d\n",
		r.Rows.Added, r.Rows.Changed, r.Rows.Removed, r.Files.Added, r.Files.Changed, r.Files.Removed,
		r.Workspace.Added, r.Workspace.Changed, r.Workspace.Removed)
	fmt.Fprintf(r.w, "checked: %d tables, %d data files, the files of %d sessions with %d paths; %d sessions not copied; %d mismatches\n",
		r.Tables, r.DataFiles, r.Workspaces, r.WorkspacePaths, r.Left, r.Mismatches)
}
