package sandbox

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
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
