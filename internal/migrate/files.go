package migrate

import (
	"archive/tar"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
)

// walkDir calls fn with every entry under root, root left out, as an archive entry named
// relative to root, in the order a directory comes before what it holds. r is a file's
// content.
func walkDir(root string, fn func(hdr *tar.Header, r io.Reader) error) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == root {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		link := ""
		if info.Mode()&fs.ModeSymlink != 0 {
			if link, err = os.Readlink(p); err != nil {
				return err
			}
		}
		hdr, err := tar.FileInfoHeader(info, link)
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		rel, _ := filepath.Rel(root, p)
		hdr.Name = filepath.ToSlash(rel)
		if info.IsDir() {
			hdr.Name += "/"
		}
		if !info.Mode().IsRegular() {
			return fn(hdr, nil)
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		return fn(hdr, f)
	})
}

func listDir(root string) (sandbox.Listing, error) {
	l := sandbox.Listing{}
	return l, walkDir(root, l.Add)
}

// exportDir writes the files under root as entries data/<path>, then data.sums.
func exportDir(root string, s *streamWriter) error {
	l := sandbox.Listing{}
	err := walkDir(root, func(hdr *tar.Header, r io.Reader) error {
		rel := *hdr
		hdr.Name = "data/" + hdr.Name
		if err := s.tw.WriteHeader(hdr); err != nil {
			return err
		}
		if r != nil {
			r = io.TeeReader(r, s.tw)
		}
		return l.Add(&rel, r)
	})
	if err != nil {
		return fmt.Errorf("read the data directory: %w", err)
	}
	return s.putJSON("data.sums", l)
}

// dirImport makes a directory hold the files the stream has for it. A file is written only
// when it differs from what is there.
type dirImport struct {
	root   string
	before sandbox.Listing
	got    sandbox.Listing
	// dirModes are given once the files are in, so a directory without write permission
	// can still be filled.
	dirModes map[string]fs.FileMode
	changes
}

func startDir(root string) (*dirImport, error) {
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, err
	}
	before, err := listDir(root)
	return &dirImport{root: root, before: before, got: sandbox.Listing{}, dirModes: map[string]fs.FileMode{}}, err
}

const modeBits = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

func (d *dirImport) entry(hdr *tar.Header, r io.Reader) error {
	rel := path.Clean(strings.Trim(hdr.Name, "/"))
	if rel == "." || rel == ".." || strings.HasPrefix(rel, "../") || path.IsAbs(rel) {
		return fmt.Errorf("the stream names a file outside the data directory: %q", hdr.Name)
	}
	dst := filepath.Join(d.root, filepath.FromSlash(rel))
	named := *hdr
	named.Name = rel
	mode := hdr.FileInfo().Mode() & modeBits
	tmp := dst + ".oac-migrate"
	switch hdr.Typeflag {
	case tar.TypeReg:
		f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		err = d.got.Add(&named, io.TeeReader(r, f))
		if cErr := f.Close(); err == nil {
			err = cErr
		}
		if err == nil && d.got[rel] == d.before[rel] {
			return os.Remove(tmp)
		}
		if err == nil && strings.HasPrefix(d.before[rel], "d") {
			err = os.RemoveAll(dst)
		}
		if err == nil {
			err = os.Chmod(tmp, mode)
		}
		if err == nil {
			err = os.Rename(tmp, dst)
		}
		if err != nil {
			_ = os.Remove(tmp)
			return err
		}
	case tar.TypeDir:
		_ = d.got.Add(&named, nil)
		d.dirModes[dst] = mode
		if d.got[rel] == d.before[rel] {
			return nil
		}
		if old, ok := d.before[rel]; ok && !strings.HasPrefix(old, "d") {
			if err := os.RemoveAll(dst); err != nil {
				return err
			}
		}
		if err := os.MkdirAll(dst, 0o700); err != nil {
			return err
		}
	case tar.TypeSymlink:
		_ = d.got.Add(&named, nil)
		if d.got[rel] == d.before[rel] {
			return nil
		}
		if err := os.RemoveAll(dst); err != nil {
			return err
		}
		if err := os.Symlink(hdr.Linkname, dst); err != nil {
			return err
		}
	default:
		return fmt.Errorf("the stream has %s in the data directory, of a kind it cannot hold", rel)
	}
	if _, ok := d.before[rel]; ok {
		d.Changed++
	} else {
		d.Added++
	}
	return nil
}

// finish takes the directory's end: once what came adds up to it, what the source does not
// have is removed, and the directory is read back.
func (d *dirImport) finish(want sandbox.Listing) (sandbox.Listing, error) {
	if diff := sandbox.Diff(want, d.got); len(diff) > 0 {
		return nil, fmt.Errorf("the stream's data directory does not add up to its end, first at %q", diff[0])
	}
	for _, rel := range slices.Sorted(maps.Keys(d.before)) {
		if _, ok := d.got[rel]; ok {
			continue
		}
		if err := os.RemoveAll(filepath.Join(d.root, filepath.FromSlash(rel))); err != nil {
			return nil, err
		}
		d.Removed++
	}
	for dir, mode := range d.dirModes {
		if err := os.Chmod(dir, mode); err != nil {
			return nil, err
		}
	}
	return listDir(d.root)
}
