package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// Listing is what a copy of a directory is checked against: each path under it, with
// "f<mode> <sha256>" for a file, "l <target>" for a symlink, "d<mode>" for a directory and
// "?" for anything else. Modes are octal permission bits.
type Listing map[string]string

// Add records one entry of an archive whose names are relative to the directory; r is
// its content. A hard link is the file it links to.
func (l Listing) Add(hdr *tar.Header, r io.Reader) error {
	name := strings.Trim(strings.TrimPrefix(hdr.Name, "./"), "/")
	if name == "" || name == "." {
		return nil
	}
	mode := hdr.Mode & 0o7777
	switch hdr.Typeflag {
	case tar.TypeDir:
		l[name] = fmt.Sprintf("d%o", mode)
	case tar.TypeReg:
		h := sha256.New()
		if _, err := io.Copy(h, r); err != nil {
			return err
		}
		l[name] = fmt.Sprintf("f%o %x", mode, h.Sum(nil))
	case tar.TypeSymlink:
		l[name] = "l " + hdr.Linkname
	case tar.TypeLink:
		target, ok := l[strings.Trim(strings.TrimPrefix(hdr.Linkname, "./"), "/")]
		if !ok {
			return fmt.Errorf("%s links to %s, which comes later or not at all", name, hdr.Linkname)
		}
		l[name] = target
	default:
		l[name] = "?"
	}
	return nil
}

// Diff lists, sorted, the paths whose entries differ between a and b.
func Diff(a, b Listing) []string {
	var out []string
	for p, v := range a {
		if b[p] != v {
			out = append(out, p)
		}
	}
	for p := range b {
		if _, ok := a[p]; !ok {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

// WorkspaceVolume is the volume that holds a session's /workspace, named as the dispatcher
// names it.
func WorkspaceVolume(sessionID string) string { return sanitizeSandboxName("vol-" + sessionID) }

// WorkspaceVolumes lists the volumes of this deployment.
func (p *DockerProvider) WorkspaceVolumes(ctx context.Context) (map[string]bool, error) {
	filters, _ := json.Marshal(map[string][]string{"label": {dockerScopeLabel + "=" + p.cfg.Scope}})
	var out struct{ Volumes []struct{ Name string } }
	if err := p.call(ctx, http.MethodGet, "/volumes?filters="+url.QueryEscape(string(filters)), nil, &out); err != nil {
		return nil, err
	}
	vols := make(map[string]bool, len(out.Volumes))
	for _, v := range out.Volumes {
		vols[v.Name] = true
	}
	return vols, nil
}

// ReadWorkspace returns a session's /workspace as an archive whose names start with
// "workspace/". Nothing is started: a container that mounts the volume is created, read
// and removed by Close.
func (p *DockerProvider) ReadWorkspace(ctx context.Context, sessionID string) (io.ReadCloser, error) {
	vol := WorkspaceVolume(sessionID)
	name := "migrate-" + vol
	// A run that died left its container behind under this name.
	if err := p.Remove(ctx, name); err != nil {
		return nil, err
	}
	err := p.call(ctx, http.MethodPost, "/containers/create?name="+url.QueryEscape(name), dockerCreateBody{
		Image:      p.cfg.DefaultImage,
		Labels:     map[string]string{dockerScopeLabel: p.cfg.Scope},
		HostConfig: dockerHostConfig{Mounts: []dockerMount{{Type: "volume", Source: vol, Target: "/workspace"}}},
	}, nil)
	if err != nil {
		return nil, fmt.Errorf("create a container to read %s: %w", vol, err)
	}
	resp, err := p.send(ctx, http.MethodGet, "/containers/"+name+"/archive?path=/workspace", nil)
	if err != nil {
		_ = p.Remove(context.Background(), name)
		return nil, fmt.Errorf("read %s: %w", vol, err)
	}
	return &workspaceReader{ReadCloser: resp.Body, close: func() error { return p.Remove(context.Background(), name) }}, nil
}

type workspaceReader struct {
	io.ReadCloser
	close func() error
}

func (r *workspaceReader) Close() error {
	return errors.Join(r.ReadCloser.Close(), r.close())
}

// e2bWorkspaceTar is where a workspace's archive is put together inside the sandbox, from
// parts of e2bUploadPart bytes, to be unpacked.
const e2bWorkspaceTar = "/tmp/oac-workspace.tar"

// e2bUploadPart is the most one upload sends: a proxy in front of a service can refuse a
// larger body. One refused 30 MB and took 4 MiB.
var e2bUploadPart = 4 << 20

// e2bListJS prints, as JSON, the Listing of the directory named by its argument.
const e2bListJS = `const fs = require("fs"), crypto = require("crypto"), buf = Buffer.alloc(1 << 20), out = {};
(function walk(dir, rel) {
  for (const name of fs.readdirSync(dir)) {
    const p = dir + "/" + name, r = rel + name, st = fs.lstatSync(p), mode = (st.mode & 0o7777).toString(8);
    if (st.isSymbolicLink()) out[r] = "l " + fs.readlinkSync(p);
    else if (st.isDirectory()) { out[r] = "d" + mode; walk(p, r + "/"); }
    else if (st.isFile()) {
      const h = crypto.createHash("sha256"), fd = fs.openSync(p, "r");
      for (let n; (n = fs.readSync(fd, buf, 0, buf.length, null)) > 0; ) h.update(buf.subarray(0, n));
      fs.closeSync(fd);
      out[r] = "f" + mode + " " + h.digest("hex");
    } else out[r] = "?";
  }
})(process.argv[1], "");
process.stdout.write(JSON.stringify(out));`

// WriteWorkspace leaves a session's /workspace holding exactly the files of an archive whose
// names are relative to it, in the sandbox the dispatcher resumes for the session: Create
// starts or resumes it by the session's volume, and it is paused at the end. /workspace is
// not touched unless files is read to its end without an error and differs from it. before
// and after are what /workspace held, read inside the sandbox.
func (p *E2BProvider) WriteWorkspace(ctx context.Context, opts contracts.SandboxCreateOptions, files io.Reader) (before, after Listing, err error) {
	inst, err := p.Create(ctx, opts)
	if err != nil {
		return nil, nil, err
	}
	ref := inst.InstanceRef
	defer func() {
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if sErr := p.Stop(sctx, ref); err == nil && sErr != nil {
			err = fmt.Errorf("pause sandbox %s: %w", ref, sErr)
		}
	}()
	return p.writeWorkspace(ctx, ref, files)
}

func (p *E2BProvider) writeWorkspace(ctx context.Context, ref string, files io.Reader) (before, after Listing, err error) {
	if before, err = p.listWorkspace(ctx, ref); err != nil {
		return nil, nil, err
	}
	// Parts an earlier run left would be joined to this run's.
	if _, err = p.output(ctx, ref, "sh", "-c", `rm -f "$1".*`, "sh", e2bWorkspaceTar); err != nil {
		return nil, nil, err
	}

	// The archive is uploaded as it is read, and read for what it holds.
	sent := Listing{}
	pr, pw := io.Pipe()
	read := make(chan error, 1)
	go func() {
		err := listArchive(sent, io.TeeReader(files, pw))
		pw.CloseWithError(err)
		read <- err
	}()
	buf := make([]byte, e2bUploadPart)
	for part := 0; err == nil; part++ {
		var n int
		n, err = io.ReadFull(pr, buf)
		if n > 0 {
			// An upload is not a command, which is what keeps a sandbox from being paused.
			_, uErr := p.api(ctx, http.MethodPost, "/sandboxes/"+ref+"/timeout", p.timeoutBody(), nil)
			if uErr == nil {
				uErr = p.upload(ctx, ref, fmt.Sprintf("%s.%06d", e2bWorkspaceTar, part), bytes.NewReader(buf[:n]))
			}
			if uErr != nil {
				err = uErr
			}
		}
	}
	pr.CloseWithError(errors.New("upload ended"))
	if rErr := <-read; err == io.EOF || err == io.ErrUnexpectedEOF {
		err = rErr
	}
	if err != nil {
		return nil, nil, fmt.Errorf("upload /workspace: %w", err)
	}

	script, after := `rm -f "$2".*`, before
	if !maps.Equal(before, sent) {
		// Consume parts in order and release their space while extracting. A
		// sandbox that fits the files may not fit a second uncompressed copy.
		script, after = `find "$1" -mindepth 1 -delete &&
			(for part in "$2".*; do cat "$part" && rm -f "$part" || exit 1; done) | tar -xpf - -C "$1"`, nil
	}
	if _, err = p.output(ctx, ref, "sh", "-c", script, "sh", "/workspace", e2bWorkspaceTar); err != nil {
		return nil, nil, fmt.Errorf("unpack /workspace: %w", err)
	}
	if after == nil {
		after, err = p.listWorkspace(ctx, ref)
		if err == nil && !maps.Equal(sent, after) {
			err = errors.New("restored /workspace differs from the archive")
		}
	}
	return before, after, err
}

// listArchive adds every entry of the archive r to l, then reads r to its end.
func listArchive(l Listing, r io.Reader) error {
	tr := tar.NewReader(r)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if err := l.Add(hdr, tr); err != nil {
			return err
		}
	}
	_, err := io.Copy(io.Discard, r)
	return err
}

func (p *E2BProvider) listWorkspace(ctx context.Context, ref string) (Listing, error) {
	out, err := p.output(ctx, ref, "node", "-e", e2bListJS, "/workspace")
	if err != nil {
		return nil, fmt.Errorf("list /workspace: %w", err)
	}
	l := Listing{}
	return l, json.Unmarshal(out, &l)
}

// output runs a command as root in a running sandbox and returns what it printed.
func (p *E2BProvider) output(ctx context.Context, ref, cmd string, args ...string) ([]byte, error) {
	var out, errOut bytes.Buffer
	h, err := p.ExecStream(ctx, ref, contracts.ExecStreamSpec{Cmd: cmd, Args: args, Cwd: "/"}, &out, &errOut)
	if err != nil {
		return nil, err
	}
	defer h.Close()
	code, err := h.Wait(ctx)
	if err == nil && code != 0 {
		err = fmt.Errorf("%s exited with %d: %s", cmd, code, strings.TrimSpace(errOut.String()))
	}
	return out.Bytes(), err
}

// upload writes r to a file in a sandbox this provider started or resumed.
func (p *E2BProvider) upload(ctx context.Context, ref, guest string, r io.Reader) error {
	sb, ok := p.envd.Load(ref)
	if !ok {
		return fmt.Errorf("%w: %s", ErrSandboxNotFound, ref)
	}
	resp, err := p.envdDo(ctx, sb.(e2bSandbox), "/files?"+url.Values{"path": {guest}, "username": {"root"}}.Encode(), "application/octet-stream", r)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Body.Close()
}
