package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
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
		{Name: "dangling", Target: "../nowhere", Mode: 0o777},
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

// localSandbox makes the fake daemon run on this machine the commands that the workspace
// is written with: /workspace is ws, and a file uploaded to /tmp is a file in a directory
// of its own. Uploads larger than e2bUploadPart are refused, as a proxy can.
func localSandbox(t *testing.T, f *fakeE2B, ws string) {
	for _, tool := range []string{"sh", "tar", "find", "cat", "node"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	tmp := t.TempDir()
	local := func(guest string) string {
		if guest == "/workspace" {
			return ws
		}
		if strings.HasPrefix(guest, "/tmp/") {
			return filepath.Join(tmp, filepath.Base(guest))
		}
		return guest
	}
	f.maxUpload = e2bUploadPart
	f.run = func(proc *fakeE2BProc) int {
		args := slices.Clone(proc.Start.Process.Args)
		if slices.Contains(args, e2bPatchTar) || slices.Contains(args, e2bIdleGuestJS) {
			return 0
		}
		f.mu.Lock()
		for guest, data := range f.files {
			if err := os.WriteFile(local(guest), data, 0o600); err != nil {
				t.Error(err)
			}
		}
		f.files = map[string][]byte{}
		f.mu.Unlock()
		for i, a := range args {
			args[i] = local(a)
		}
		cmd := exec.Command(proc.Start.Process.Cmd, args...)
		cmd.Stdout, cmd.Stderr = proc.Stdout, proc.Stderr
		if err := cmd.Run(); err != nil {
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				return exit.ExitCode()
			}
			t.Error(err)
			return 1
		}
		return 0
	}
}

func inode(t *testing.T, path string) uint64 {
	t.Helper()
	st, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.Sys().(*syscall.Stat_t).Ino
}

// A workspace is written into the sandbox the dispatcher will resume for the session, sized
// as its environment asks, and left paused. A second write of the same files changes
// nothing, and an archive whose reader fails changes nothing either.
func TestE2BWriteWorkspaceLeavesExactlyTheArchive(t *testing.T) {
	p, f := newTestE2B(t, E2BConfig{Scope: "mig"})
	ws := t.TempDir()
	localSandbox(t, f, ws)
	if err := os.WriteFile(filepath.Join(ws, "stray.txt"), []byte("left from before"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	opts := contracts.SandboxCreateOptions{SessionID: "sesn_A", CPUs: 2, MemoryMiB: 2048}
	big := strings.Repeat("0123456789abcdef", 2*e2bUploadPart/16+1)
	archive := testTar(t, append(slices.Clone(edgeWorkspace), tarEntry{Name: "big.bin", Body: big, Mode: 0o644})...)
	want := maps.Clone(edgeListing)
	want["big.bin"] = "f644 " + sum(big)

	before, after, err := p.WriteWorkspace(ctx, opts, bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(before) != fmt.Sprint(Listing{"stray.txt": "f644 " + sum("left from before")}) || fmt.Sprint(after) != fmt.Sprint(want) {
		t.Fatalf("before = %q\nafter = %q", before, after)
	}
	f.mu.Lock()
	created := slices.Clone(f.created)
	f.mu.Unlock()
	if len(created) != 1 || created[0].CPUCount != 2 || created[0].MemoryMB != 2048 ||
		created[0].Metadata["oac.volume"] != "vol-sesn-a" || created[0].Metadata["oac.session_id"] != "sesn_A" || created[0].Metadata["oac.scope"] != "mig" {
		t.Fatalf("created = %+v", created)
	}
	if b := f.box("sbx1"); b.state != "paused" {
		t.Fatalf("the sandbox is %s, want paused", b.state)
	}
	// An upload runs no command, so nothing else keeps the sandbox from being paused under
	// it: each of the three parts renews its timeout.
	if n := f.count("POST /sandboxes/sbx1/timeout"); n < 3 {
		t.Fatalf("the timeout was renewed %d times for an upload of 3 parts", n)
	}

	kept := inode(t, filepath.Join(ws, "a.txt"))
	before, after, err = p.WriteWorkspace(ctx, opts, bytes.NewReader(archive))
	if err != nil || fmt.Sprint(before) != fmt.Sprint(want) || fmt.Sprint(after) != fmt.Sprint(want) {
		t.Fatalf("second write: before = %q, after = %q, %v", before, after, err)
	}
	f.mu.Lock()
	n := len(f.created)
	f.mu.Unlock()
	if inode(t, filepath.Join(ws, "a.txt")) != kept || n != 1 || f.box("sbx1").state != "paused" {
		t.Fatal("writing the same files again rewrote them or started another sandbox")
	}

	cut := io.MultiReader(bytes.NewReader(archive[:len(archive)/2]), iotest.ErrReader(io.ErrUnexpectedEOF))
	if _, _, err := p.WriteWorkspace(ctx, opts, cut); err == nil {
		t.Fatal("a cut-off archive was accepted")
	}
	if inode(t, filepath.Join(ws, "a.txt")) != kept || f.box("sbx1").state != "paused" {
		t.Fatal("a cut-off archive changed the workspace")
	}
}

// TestE2BRealWriteWorkspace writes a workspace with every case a listing can trip on and a
// file of tens of MB into a real sandbox, and reads it back after a resume.
func TestE2BRealWriteWorkspace(t *testing.T) {
	sid := fmt.Sprintf("e2bws%d", time.Now().UnixNano())
	p := newRealE2B(t, E2BConfig{Scope: sid})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	opts := contracts.SandboxCreateOptions{SessionID: sid}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
		defer ccancel()
		_ = p.RemoveVolume(cctx, WorkspaceVolume(sid))
	})

	big := make([]byte, 9<<20)
	_, _ = rand.NewChaCha8([32]byte{}).Read(big)
	files := append(slices.Clone(edgeWorkspace), tarEntry{Name: "big.bin", Body: string(big), Mode: 0o644})
	want := maps.Clone(edgeListing)
	want["big.bin"] = "f644 " + sum(string(big))
	// What every sandbox makes in /workspace, so a workspace from one of them has it too.
	for _, dir := range []string{".home", ".tmp", ".ma", ".ma/events", ".ma/events/" + sid, ".ma/exec-log", ".ma/exec-log/" + sid} {
		files = append(files, tarEntry{Name: dir + "/", Mode: 0o755})
		want[dir] = "d755"
	}
	archive := testTar(t, files...)

	_, after, err := p.WriteWorkspace(ctx, opts, bytes.NewReader(archive))
	if err != nil {
		t.Fatal(err)
	}
	if diff := Diff(after, want); len(diff) > 0 {
		t.Fatalf("after the write these differ: %q", diff)
	}
	inst, err := p.Create(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if out, _, code := runRealE2B(t, p, inst.InstanceRef, "", "-c", "cd /workspace && sha256sum a.txt big.bin && readlink dangling"); code != 0 ||
		out != sum("alpha")+"  a.txt\n"+sum(string(big))+"  big.bin\n../nowhere\n" {
		t.Fatalf("after a resume: %q, exit %d", out, code)
	}
	// The resume left the workspace as it was, so writing it again finds nothing to change.
	before, after, err := p.WriteWorkspace(ctx, opts, bytes.NewReader(archive))
	if err != nil || len(Diff(before, want)) > 0 || len(Diff(after, want)) > 0 {
		t.Fatalf("second write: before differs in %q, after in %q, %v", Diff(before, want), Diff(after, want), err)
	}
}
