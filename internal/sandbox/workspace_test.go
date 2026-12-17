package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
)

// tarEntry is one entry of a test archive: a directory ends in "/", Link is a hard link,
// Target a symlink.
type tarEntry struct {
	Name, Body, Link, Target string
	Mode                     int64
}

func testTar(t *testing.T, entries ...tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.Name, Mode: e.Mode, Typeflag: tar.TypeReg, Size: int64(len(e.Body))}
		switch {
		case strings.HasSuffix(e.Name, "/"):
			hdr.Typeflag = tar.TypeDir
		case e.Link != "":
			hdr.Typeflag, hdr.Linkname, hdr.Size = tar.TypeLink, e.Link, 0
		case e.Target != "":
			hdr.Typeflag, hdr.Linkname, hdr.Size = tar.TypeSymlink, e.Target, 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag == tar.TypeReg {
			_, _ = tw.Write([]byte(e.Body))
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func sum(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

// The cases where a listing taken from an archive and one taken inside a sandbox could
// part ways: a hard link has no body of its own, a symlink may point nowhere, a directory
// may be empty, and names may be long or hold a space and a line break.
var (
	longName      = strings.Repeat("d", 60) + "/" + strings.Repeat("f", 60) + ".txt"
	edgeWorkspace = []tarEntry{
		{Name: "a.txt", Body: "alpha", Mode: 0o600},
		{Name: "run.sh", Body: "#!/bin/sh\n", Mode: 0o755},
		{Name: "same.txt", Link: "a.txt"},
		{Name: "dangling", Target: "../nowhere"},
		{Name: "empty/", Mode: 0o700},
		{Name: strings.Repeat("d", 60) + "/", Mode: 0o755},
		{Name: longName, Body: "long", Mode: 0o644},
		{Name: "odd name\nwith a line break", Body: "odd", Mode: 0o644},
	}
	edgeListing = Listing{
		"a.txt":                       "f600 " + sum("alpha"),
		"run.sh":                      "f755 " + sum("#!/bin/sh\n"),
		"same.txt":                    "f600 " + sum("alpha"),
		"dangling":                    "l ../nowhere",
		"empty":                       "d700",
		strings.Repeat("d", 60):       "d755",
		longName:                      "f644 " + sum("long"),
		"odd name\nwith a line break": "f644 " + sum("odd"),
	}
)

func TestListingOfAnArchive(t *testing.T) {
	got := Listing{}
	tr := tar.NewReader(bytes.NewReader(testTar(t, edgeWorkspace...)))
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := got.Add(hdr, tr); err != nil {
			t.Fatal(err)
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(edgeListing) {
		t.Fatalf("listing =\n%q\nwant\n%q", got, edgeListing)
	}
	if d := Diff(got, Listing{"a.txt": got["a.txt"], "new": "d755"}); !slices.Equal(d, []string{"dangling", strings.Repeat("d", 60), longName, "empty", "new", "odd name\nwith a line break", "run.sh", "same.txt"}) {
		t.Fatalf("Diff = %q", d)
	}
}

// A session's files are read out of its volume without starting anything there, and only
// this deployment's volumes are offered.
func TestDockerReadWorkspaceStartsNothing(t *testing.T) {
	dockerTar := testTar(t, append([]tarEntry{{Name: "workspace/", Mode: 0o755}}, edgeWorkspace...)...)
	eng := &fakeEngine{
		volumeScopes: map[string]string{"vol-sesn-a": "oac-core", "vol-sesn-b": "another-core"},
		archives:     map[string][]byte{"vol-sesn-a": dockerTar},
	}
	p := newTestDocker(t, DockerConfig{DefaultImage: "core:1", Scope: "oac-core"}, eng.handler())
	ctx := context.Background()

	vols, err := p.WorkspaceVolumes(ctx)
	if err != nil || fmt.Sprint(vols) != fmt.Sprint(map[string]bool{"vol-sesn-a": true}) {
		t.Fatalf("WorkspaceVolumes = %v, %v", vols, err)
	}
	if v := WorkspaceVolume("sesn_A"); v != "vol-sesn-a" {
		t.Fatalf("WorkspaceVolume = %q", v)
	}
	rc, err := p.ReadWorkspace(ctx, "sesn_A")
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	if err != nil || rc.Close() != nil || !bytes.Equal(got, dockerTar) {
		t.Fatalf("ReadWorkspace returned %d bytes, %v; want the volume's archive", len(got), err)
	}

	eng.mu.Lock()
	defer eng.mu.Unlock()
	if len(eng.created) != 1 || eng.created[0].Image != "core:1" ||
		!slices.Equal(eng.created[0].HostConfig.Mounts, []dockerMount{{Type: "volume", Source: "vol-sesn-a", Target: "/workspace"}}) {
		t.Fatalf("created = %+v", eng.created)
	}
	for _, c := range eng.calls {
		if strings.HasSuffix(c, "/start") || strings.HasPrefix(c, "POST /volumes") {
			t.Fatalf("reading a workspace called %s: %v", c, eng.calls)
		}
	}
	if last := eng.calls[len(eng.calls)-1]; last != "DELETE /containers/"+eng.names[0] {
		t.Fatalf("the container that read the volume is left behind: %v", eng.calls)
	}
}
