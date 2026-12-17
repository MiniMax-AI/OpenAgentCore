package migrate

import (
	"archive/tar"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
)

// leftSession is a session that has files somewhere whose workspace is not in the stream.
type leftSession struct {
	Session string `json:"session"`
	Home    string `json:"home"`
}

// findWorkspaces sorts the sessions that are not deleted: those whose files are in a volume
// ws has, and those whose files are somewhere else. The files are where the dispatcher
// looks for them (see ClaimWork); a volume of a session that has run elsewhere since is out
// of date.
func findWorkspaces(ctx context.Context, q querier, ws WorkspaceReader) (moved []string, left []leftSession, err error) {
	vols, home := map[string]bool{}, ""
	if ws != nil {
		if vols, err = ws.WorkspaceVolumes(ctx); err != nil {
			return nil, nil, fmt.Errorf("list the sessions' files: %w", err)
		}
		if home, err = ws.Home(ctx); err != nil {
			return nil, nil, err
		}
	}
	err = scanEach(ctx, q, `SELECT w.session_id, IF(w.moved_from <> '', w.moved_from, w.home) FROM work w
		JOIN session_metadata sm ON sm.session_id = w.session_id WHERE sm.deleted_at IS NULL ORDER BY w.session_id`, func(s ...string) {
		switch filesAt := s[1]; {
		case vols[sandbox.WorkspaceVolume(s[0])] && (filesAt == "" || filesAt == home):
			moved = append(moved, s[0])
		case filesAt != "":
			left = append(left, leftSession{Session: s[0], Home: filesAt})
		}
	})
	return moved, left, err
}

// exportWorkspace writes a session's /workspace as entries workspaces/<session>/<path>,
// then workspaces/<session>.sums.
func exportWorkspace(ctx context.Context, ws WorkspaceReader, sid string, s *streamWriter) error {
	rc, err := ws.ReadWorkspace(ctx, sid)
	if err != nil {
		return fmt.Errorf("read the /workspace of %s: %w", sid, err)
	}
	defer rc.Close()
	l := sandbox.Listing{}
	tr := tar.NewReader(rc)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("read the /workspace of %s: %w", sid, err)
		}
		rel := strings.TrimPrefix(h.Name, "workspace/")
		if rel == "" || rel == h.Name {
			continue
		}
		if h.Typeflag == tar.TypeLink {
			h.Linkname = strings.TrimPrefix(h.Linkname, "workspace/")
		}
		named := *h
		named.Name = rel
		h.Name = "workspaces/" + sid + "/" + rel
		if err := s.tw.WriteHeader(h); err != nil {
			return err
		}
		if err := l.Add(&named, io.TeeReader(tr, s.tw)); err != nil {
			return err
		}
	}
	if err := rc.Close(); err != nil {
		return fmt.Errorf("read the /workspace of %s: %w", sid, err)
	}
	return s.putJSON("workspaces/"+sid+".sums", l)
}

// workspaceImport hands one workspace's entries to the writer as an archive of its own.
type workspaceImport struct {
	sid  string
	pw   *io.PipeWriter
	tw   *tar.Writer
	done chan workspaceResult
}

type workspaceResult struct {
	before, after sandbox.Listing
	err           error
}

func startWorkspace(ctx context.Context, db *sql.DB, ws WorkspaceWriter, sid string) *workspaceImport {
	opts := contracts.SandboxCreateOptions{SessionID: sid}
	// A sandbox keeps the size it was created with, so it is created as the session's
	// environment sizes its sandboxes.
	var config sql.NullString
	_ = db.QueryRowContext(ctx, `SELECT e.config_json FROM session_metadata sm
		JOIN environments e ON e.env_id = sm.environment_id AND e.group_id = COALESCE(NULLIF(sm.group_id, ''), 'default')
		WHERE sm.session_id = ?`, sid).Scan(&config)
	if r := contracts.EnvironmentRuntimeFromConfig(contracts.RawJSON(config.String)).Resources; r != nil {
		opts.MemoryMiB, opts.CPUs = uint32(r.MemoryMiB), uint8(r.CPUs)
	}
	pr, pw := io.Pipe()
	w := &workspaceImport{sid: sid, pw: pw, tw: tar.NewWriter(pw), done: make(chan workspaceResult, 1)}
	go func() {
		before, after, err := ws.WriteWorkspace(ctx, opts, pr)
		pr.CloseWithError(fmt.Errorf("the /workspace of %s was not written: %v", sid, err))
		w.done <- workspaceResult{before, after, err}
	}()
	return w
}

func (w *workspaceImport) entry(h *tar.Header, r io.Reader) error {
	err := w.tw.WriteHeader(h)
	if err == nil {
		_, err = io.Copy(w.tw, r)
	}
	if err != nil {
		w.pw.CloseWithError(err)
		if res := <-w.done; res.err != nil {
			err = res.err
		}
		w.done = nil
	}
	return err
}

// finish ends the archive, which lets the writer put it in place.
func (w *workspaceImport) finish() (workspaceResult, error) {
	err := w.tw.Close()
	if err != nil {
		w.pw.CloseWithError(err)
	} else {
		w.pw.Close()
	}
	res := <-w.done
	if res.err != nil {
		err = fmt.Errorf("write the /workspace of %s: %w", w.sid, res.err)
	}
	return res, err
}

// abort makes the writer give up before it changes anything.
func (w *workspaceImport) abort(err error) {
	if w.done != nil {
		w.pw.CloseWithError(err)
		<-w.done
	}
}

// importWorkspaces takes the workspaces/ entries. A session whose workspace arrives whole
// is told nothing: its files are where it runs now.
func importWorkspaces(ctx context.Context, in *entries, db *sql.DB, ws WorkspaceWriter, m manifest, rep *report) (err error) {
	want := map[string]bool{}
	for _, sid := range m.Workspaces {
		want[sid] = true
	}
	home := ""
	if ws != nil {
		if home, err = ws.Home(ctx); err != nil {
			return err
		}
	}
	var cur *workspaceImport
	defer func() {
		if cur != nil {
			cur.abort(errors.New("the stream ended inside the files of a session"))
		}
	}()
	for {
		h, err := in.next()
		if err != nil {
			return err
		}
		rest, ok := strings.CutPrefix(h.Name, "workspaces/")
		if !ok {
			in.held = h
			break
		}
		sid, rel, isEntry := strings.Cut(rest, "/")
		if !isEntry {
			sid = strings.TrimSuffix(rest, ".sums")
		}
		if !want[sid] {
			return fmt.Errorf("unexpected entry %s in the stream", h.Name)
		}
		if cur == nil || cur.sid != sid {
			if cur != nil {
				return fmt.Errorf("the /workspace of %s ends without its sums", cur.sid)
			}
			cur = startWorkspace(ctx, db, ws, sid)
		}
		if isEntry {
			h.Name = rel
			if err := cur.entry(h, in.tr); err != nil {
				return fmt.Errorf("write the /workspace of %s: %w", sid, err)
			}
			continue
		}
		source := sandbox.Listing{}
		if err := in.readJSON(&source); err != nil {
			return fmt.Errorf("read the sums of the /workspace of %s: %w", sid, err)
		}
		res, err := cur.finish()
		cur = nil
		if err != nil {
			return err
		}
		delete(want, sid)
		if !rep.workspace(sid, source, res.before, res.after) {
			continue
		}
		if _, err := db.ExecContext(ctx, `UPDATE work SET home = ?, moved_from = '' WHERE session_id = ?`, home, sid); err != nil {
			return fmt.Errorf("record where the files of %s are: %w", sid, err)
		}
	}
	for sid := range want {
		return fmt.Errorf("the stream has no files for %s", sid)
	}
	for _, l := range m.Left {
		rep.left(l)
	}
	return nil
}
