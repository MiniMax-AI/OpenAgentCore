package sandbox

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

var unrestrictedNet = contracts.RawJSON(`{"type":"unrestricted"}`)

// fakeEngine imitates the Engine API endpoints Create touches and records what it saw.
type fakeEngine struct {
	mu           sync.Mutex
	calls        []string
	created      []dockerCreateBody
	names        []string
	volumes      []string
	pulled       []string
	uploaded     map[string]tar.Header
	contents     map[string]string
	existing     map[string]bool // guest paths the stat endpoint reports as present
	missingImage bool            // first create answers 404 until the image is pulled
	pullReply    string
	volumeScopes map[string]string // the oac.scope label of each volume GET /volumes lists
	archives     map[string][]byte // what GET archive of /workspace returns, by the volume mounted there
}

func (e *fakeEngine) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /volumes/create", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Name string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		e.volumes = append(e.volumes, body.Name)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("POST /containers/create", func(w http.ResponseWriter, r *http.Request) {
		if e.missingImage && len(e.pulled) == 0 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"No such image"}`))
			return
		}
		var body dockerCreateBody
		_ = json.NewDecoder(r.Body).Decode(&body)
		e.created = append(e.created, body)
		e.names = append(e.names, r.URL.Query().Get("name"))
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"c1"}`))
	})
	mux.HandleFunc("POST /images/create", func(w http.ResponseWriter, r *http.Request) {
		e.pulled = append(e.pulled, r.URL.Query().Get("fromImage"))
		_, _ = w.Write([]byte(e.pullReply))
	})
	mux.HandleFunc("HEAD /containers/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		if !e.existing[r.URL.Query().Get("path")] {
			w.WriteHeader(http.StatusNotFound)
		}
	})
	mux.HandleFunc("PUT /containers/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		e.uploaded, e.contents = map[string]tar.Header{}, map[string]string{}
		tr := tar.NewReader(r.Body)
		for {
			hdr, err := tr.Next()
			if err != nil {
				break
			}
			data, _ := io.ReadAll(tr)
			e.uploaded[hdr.Name], e.contents[hdr.Name] = *hdr, string(data)
		}
	})
	mux.HandleFunc("GET /volumes", func(w http.ResponseWriter, r *http.Request) {
		var filters struct{ Label []string }
		_ = json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters)
		list := []map[string]any{}
		for name, scope := range e.volumeScopes {
			if slices.Equal(filters.Label, []string{"oac.scope=" + scope}) {
				list = append(list, map[string]any{"Name": name, "Labels": map[string]string{"oac.scope": scope}})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"Volumes": list})
	})
	mux.HandleFunc("GET /containers/{id}/archive", func(w http.ResponseWriter, r *http.Request) {
		i := slices.Index(e.names, r.PathValue("id"))
		if i < 0 || r.URL.Query().Get("path") != "/workspace" || len(e.created[i].HostConfig.Mounts) != 1 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write(e.archives[e.created[i].HostConfig.Mounts[0].Source])
	})
	mux.HandleFunc("POST /containers/{id}/start", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("DELETE /containers/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.mu.Lock()
		defer e.mu.Unlock()
		e.calls = append(e.calls, r.Method+" "+r.URL.Path)
		mux.ServeHTTP(w, r)
	})
}

func newTestDocker(t *testing.T, cfg DockerConfig, h http.Handler) *DockerProvider {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/_ping" {
			_, _ = w.Write([]byte("OK"))
			return
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	cfg.Dial = func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}
	p, err := NewDockerProvider(cfg)
	if err != nil {
		t.Fatalf("NewDockerProvider: %v", err)
	}
	return p
}

// A sandbox is given the CPUs and memory it is asked for, and without them what it always
// was: one CPU and 1 GiB.
func TestDockerCreateGivesTheSizeAskedFor(t *testing.T) {
	for _, c := range []struct {
		mem    uint32
		cpus   uint8
		memory int64
		nano   int64
	}{{0, 0, 1024 << 20, 1_000_000_000}, {1536, 3, 1536 << 20, 3_000_000_000}} {
		eng := &fakeEngine{}
		p := newTestDocker(t, DockerConfig{DefaultImage: "img:1"}, eng.handler())
		if _, err := p.Create(context.Background(), contracts.SandboxCreateOptions{
			SandboxName: "oac-s-g1-a1", SessionID: "s", Generation: 1, NetworkingJSON: unrestrictedNet, MemoryMiB: c.mem, CPUs: c.cpus,
		}); err != nil {
			t.Fatal(err)
		}
		if hc := eng.created[0].HostConfig; hc.Memory != c.memory || hc.NanoCpus != c.nano {
			t.Errorf("asked for %d MiB and %d CPUs: Memory=%d NanoCpus=%d", c.mem, c.cpus, hc.Memory, hc.NanoCpus)
		}
	}
}

func TestDockerCreateSendsConfigAndUploadsPatches(t *testing.T) {
	src := filepath.Join(t.TempDir(), "upload.bin")
	if err := os.WriteFile(src, []byte("upload-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	eng := &fakeEngine{existing: map[string]bool{"/etc": true}}
	p := newTestDocker(t, DockerConfig{DefaultImage: "img:1", Network: "oacnet", Runtime: "runsc"}, eng.handler())

	inst, err := p.Create(context.Background(), contracts.SandboxCreateOptions{
		SandboxName:    "oac-Sess_1-g2-a1",
		SessionID:      "Sess_1",
		Generation:     2,
		VolumeName:     "vol-Sess_1",
		MemoryMiB:      512,
		CPUs:           2,
		NetworkingJSON: unrestrictedNet,
		Labels:         map[string]string{"oac.attempt": "1"},
		Patches: []contracts.RootfsPatch{
			{Kind: contracts.PatchMkdir, Path: "/etc", Mode: 0o755},
			{Kind: contracts.PatchMkdir, Path: "/mnt/session/skills", Mode: 0o555},
			{Kind: contracts.PatchText, Path: "/opt/oac/worker.mjs", Content: "worker-js", Mode: 0o644, Replace: true},
			{Kind: contracts.PatchCopyFile, Src: src, Path: "/mnt/session/uploads/a.bin", Mode: 0o600, Replace: true},
		},
	})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	want := contracts.SandboxInstance{InstanceRef: "oac-sess-1-g2-a1", VolumeRef: "vol-sess-1", State: "running"}
	if *inst != want {
		t.Fatalf("instance = %+v, want %+v", *inst, want)
	}

	eng.mu.Lock()
	defer eng.mu.Unlock()
	if len(eng.created) != 1 || eng.names[0] != want.InstanceRef || !slices.Equal(eng.volumes, []string{want.VolumeRef}) {
		t.Fatalf("created=%d names=%v volumes=%v", len(eng.created), eng.names, eng.volumes)
	}
	body := eng.created[0]
	wantLabels := map[string]string{
		"oac.managed": "true", "oac.scope": "default", "oac.session_id": "Sess_1", "oac.generation": "2",
		"oac.volume": want.VolumeRef, "oac.attempt": "1",
	}
	if body.Image != "img:1" || body.User != "root" || body.WorkingDir != "/workspace" || fmt.Sprint(body.Labels) != fmt.Sprint(wantLabels) {
		t.Fatalf("container config = %+v", body)
	}
	hc := body.HostConfig
	if !hc.Init || hc.Memory != 512<<20 || hc.NanoCpus != 2_000_000_000 || hc.PidsLimit <= 0 ||
		hc.NetworkMode != "oacnet" || hc.Runtime != "runsc" ||
		!slices.Equal(hc.Mounts, []dockerMount{{Type: "volume", Source: want.VolumeRef, Target: "/workspace"}}) ||
		!slices.Equal(hc.SecurityOpt, []string{"no-new-privileges"}) ||
		!slices.Equal(hc.ExtraHosts, []string{"host.docker.internal:host-gateway"}) {
		t.Fatalf("host config = %+v", hc)
	}

	if eng.contents["opt/oac/worker.mjs"] != "worker-js" || eng.uploaded["opt/oac/worker.mjs"].Mode != 0o644 {
		t.Fatalf("worker.mjs not uploaded as sent: %+v", eng.uploaded["opt/oac/worker.mjs"])
	}
	if eng.contents["mnt/session/uploads/a.bin"] != "upload-bytes" || eng.uploaded["mnt/session/uploads/a.bin"].Mode != 0o600 {
		t.Fatalf("copy_file patch not uploaded: %+v", eng.uploaded["mnt/session/uploads/a.bin"])
	}
	if h := eng.uploaded["mnt/session/skills"]; h.Typeflag != tar.TypeDir || h.Mode != 0o555 {
		t.Fatalf("mkdir patch = %+v", h)
	}
	if h := eng.uploaded["root"]; h.Typeflag != tar.TypeSymlink || h.Linkname != "/workspace/.home" {
		t.Fatalf("/root symlink = %+v", h)
	}
	if h := eng.uploaded["mnt/session/events"]; h.Linkname != "/workspace/.ma/events/Sess_1" {
		t.Fatalf("events symlink = %+v", h)
	}
	if _, ok := eng.uploaded["etc"]; ok {
		t.Fatal("mkdir of an existing directory must not be uploaded (it would reset its mode)")
	}
	upload := slices.Index(eng.calls, "PUT /containers/"+want.InstanceRef+"/archive")
	start := slices.Index(eng.calls, "POST /containers/"+want.InstanceRef+"/start")
	if upload < 0 || start < upload {
		t.Fatalf("patches must be uploaded before start: %v", eng.calls)
	}
}

func TestDockerCreatePullsMissingImage(t *testing.T) {
	opts := contracts.SandboxCreateOptions{SandboxName: "oac-s-g1-a1", SessionID: "s", ImageRef: "repo/img:2", NetworkingJSON: unrestrictedNet}

	eng := &fakeEngine{missingImage: true, pullReply: `{"status":"Pulling"}` + "\n" + `{"status":"Downloaded"}` + "\n"}
	p := newTestDocker(t, DockerConfig{}, eng.handler())
	if _, err := p.Create(context.Background(), opts); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if !slices.Equal(eng.pulled, []string{"repo/img:2"}) || len(eng.created) != 1 || eng.created[0].Image != "repo/img:2" {
		t.Fatalf("pulled=%v created=%+v", eng.pulled, eng.created)
	}

	eng = &fakeEngine{missingImage: true, pullReply: `{"status":"Pulling"}` + "\n" + `{"error":"pull access denied"}` + "\n"}
	p = newTestDocker(t, DockerConfig{}, eng.handler())
	if _, err := p.Create(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "pull access denied") {
		t.Fatalf("Create with a failing pull: err=%v", err)
	}
	if len(eng.created) != 0 {
		t.Fatalf("container created despite failed pull: %+v", eng.created)
	}
}

func TestDockerCreateFailsClosed(t *testing.T) {
	cases := map[string]contracts.SandboxCreateOptions{
		"limited network": {NetworkingJSON: contracts.RawJSON(`{"type":"limited","allowed_hosts":["example.com"]}`)},
		"default network": {},
		"outbound proxy":  {NetworkingJSON: unrestrictedNet, OutboundProxyAddr: "10.0.0.1:3128"},
		"secrets":         {NetworkingJSON: unrestrictedNet, Secrets: []contracts.SandboxSecretSpec{{EnvVar: "TOKEN", Value: "s3cret"}}},
	}
	for name, opts := range cases {
		t.Run(name, func(t *testing.T) {
			eng := &fakeEngine{}
			p := newTestDocker(t, DockerConfig{}, eng.handler())
			opts.SandboxName, opts.SessionID = "oac-s-g1-a1", "s"
			if _, err := p.Create(context.Background(), opts); err == nil || !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "the docker provider cannot") {
				t.Fatalf("Create err = %v, want a fail-closed refusal", err)
			}
			if len(eng.calls) != 0 {
				t.Fatalf("refused Create still called the Engine: %v", eng.calls)
			}
		})
	}
}

func dockerFrame(stream byte, payload string) []byte {
	hdr := make([]byte, 8, 8+len(payload))
	hdr[0] = stream
	binary.BigEndian.PutUint32(hdr[4:], uint32(len(payload)))
	return append(hdr, payload...)
}

func hijackExec(t *testing.T, w http.ResponseWriter, r *http.Request) (net.Conn, *bufio.ReadWriter) {
	// Like the Engine, consume the start request first so only stdin follows on the connection.
	_, _ = io.Copy(io.Discard, r.Body)
	conn, rw, err := w.(http.Hijacker).Hijack()
	if err != nil {
		t.Errorf("hijack: %v", err)
		return nil, nil
	}
	_, _ = conn.Write([]byte("HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.raw-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n"))
	return conn, rw
}

type execCreateBody struct {
	AttachStdin bool
	Cmd         []string
	Env         []string
	WorkingDir  string
	User        string
}

func TestDockerExecStreamSplitsOutputAndReportsExit(t *testing.T) {
	var got execCreateBody
	mux := http.NewServeMux()
	mux.HandleFunc("POST /containers/sbx/exec", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"Id":"e1"}`))
	})
	mux.HandleFunc("POST /exec/e1/start", func(w http.ResponseWriter, r *http.Request) {
		conn, rw := hijackExec(t, w, r)
		if conn == nil {
			return
		}
		defer conn.Close()
		// Returns only once the client half-closes, which is the stdin EOF under test.
		stdin, _ := io.ReadAll(rw)
		_, _ = conn.Write(dockerFrame(1, string(stdin)))
		_, _ = conn.Write(dockerFrame(2, "err\n"))
		_, _ = conn.Write(dockerFrame(1, "!"))
	})
	mux.HandleFunc("GET /exec/e1/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Running":false,"ExitCode":3}`))
	})
	p := newTestDocker(t, DockerConfig{}, mux)

	var stdout, stderr bytes.Buffer
	h, err := p.ExecStream(context.Background(), "sbx", contracts.ExecStreamSpec{
		Cmd:       "node",
		Args:      []string{"/opt/oac/worker.mjs"},
		Cwd:       "/workspace",
		Env:       map[string]string{"K": "V"},
		User:      "root",
		StdinData: []byte("work-secret"),
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("ExecStream: %v", err)
	}
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	code, err := h.Wait(ctx)
	if err != nil || code != 3 {
		t.Fatalf("Wait = %d, %v; want 3, nil", code, err)
	}
	if stdout.String() != "work-secret!" || stderr.String() != "err\n" {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
	if !got.AttachStdin || !slices.Equal(got.Cmd, []string{"node", "/opt/oac/worker.mjs"}) ||
		got.WorkingDir != "/workspace" || !slices.Contains(got.Env, "K=V") || got.User != "root" {
		t.Fatalf("exec config = %+v", got)
	}
}

func TestDockerDemuxPassesThroughUnframedStartError(t *testing.T) {
	const msg = "OCI runtime exec failed: exec: \"node\": executable file not found in $PATH\r\n"
	var stdout, stderr bytes.Buffer
	demuxDockerStream(strings.NewReader(msg), &stdout, &stderr)
	if stdout.Len() != 0 || stderr.String() != msg {
		t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestDockerExecKillRunsKillInsideContainer(t *testing.T) {
	var mu sync.Mutex
	var execs []execCreateBody
	killed := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /containers/sbx/exec", func(w http.ResponseWriter, r *http.Request) {
		var body execCreateBody
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		execs = append(execs, body)
		id := len(execs)
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"Id":"e%d"}`, id)
	})
	mux.HandleFunc("POST /exec/e1/start", func(w http.ResponseWriter, r *http.Request) {
		conn, _ := hijackExec(t, w, r)
		if conn == nil {
			return
		}
		<-killed
		_ = conn.Close()
	})
	mux.HandleFunc("POST /exec/e2/start", func(http.ResponseWriter, *http.Request) { close(killed) })
	mux.HandleFunc("GET /exec/e1/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Running":false,"ExitCode":137}`))
	})
	p := newTestDocker(t, DockerConfig{}, mux)

	h, err := p.ExecStream(context.Background(), "sbx", contracts.ExecStreamSpec{Cmd: "sleep", Args: []string{"300"}}, nil, nil)
	if err != nil {
		t.Fatalf("ExecStream: %v", err)
	}
	defer h.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := h.Kill(ctx); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if code, err := h.Wait(ctx); err != nil || code != 137 {
		t.Fatalf("Wait after Kill = %d, %v; want 137, nil", code, err)
	}
	mu.Lock()
	defer mu.Unlock()
	marker, ok := strings.CutPrefix(execs[0].Env[0], dockerExecMarkerEnv+"=")
	if !ok || len(execs) != 2 || execs[1].Cmd[len(execs[1].Cmd)-1] != marker {
		t.Fatalf("kill exec must target the first exec's marker: %+v", execs)
	}
}

func TestDockerErrorMapping(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /volumes/vol-busy", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"message":"remove vol-busy: volume is in use - [abc]"}`))
	})
	mux.HandleFunc("GET /containers/gone/json", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"message":"No such container: gone"}`))
	})
	p := newTestDocker(t, DockerConfig{}, mux)

	if err := p.RemoveVolume(context.Background(), "vol-busy"); !errors.Is(err, ErrVolumeInUse) {
		t.Fatalf("RemoveVolume err = %v, want ErrVolumeInUse", err)
	}
	if _, err := p.Inspect(context.Background(), "gone"); !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("Inspect err = %v, want ErrSandboxNotFound", err)
	}
}

// A process that closes its own output ends the stream while it keeps running. Kill must
// still reach it.
func TestDockerKillAfterTheStreamEndedEarly(t *testing.T) {
	defer func(d time.Duration) { dockerExitWait = d }(dockerExitWait)
	dockerExitWait = 300 * time.Millisecond
	var mu sync.Mutex
	var execCreates []execCreateBody
	mux := http.NewServeMux()
	mux.HandleFunc("POST /containers/sbx/exec", func(w http.ResponseWriter, r *http.Request) {
		var body execCreateBody
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		execCreates = append(execCreates, body)
		id := len(execCreates)
		mu.Unlock()
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, `{"Id":"e%d"}`, id)
	})
	// The process closed its stdout and stderr (e.g. `exec >/dev/null 2>&1; long-job`),
	// so the attach stream ends at once, but the process is still running.
	mux.HandleFunc("POST /exec/e1/start", func(w http.ResponseWriter, r *http.Request) {
		conn, _ := hijackExec(t, w, r)
		if conn != nil {
			_ = conn.Close()
		}
	})
	mux.HandleFunc("POST /exec/e2/start", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /exec/e1/json", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"Running":true,"ExitCode":null}`))
	})
	p := newTestDocker(t, DockerConfig{}, mux)

	h, err := p.ExecStream(context.Background(), "sbx", contracts.ExecStreamSpec{Cmd: "sh", Args: []string{"-c", "exec >/dev/null 2>&1; sleep 3600"}}, nil, nil)
	if err != nil {
		t.Fatalf("ExecStream: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := h.Wait(ctx); err == nil {
		t.Fatal("Wait reported a clean exit for a process the Engine says is running")
	}
	if err := h.Kill(ctx); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(execCreates) != 2 || !slices.Contains(execCreates[1].Cmd, dockerKillScript) {
		t.Fatalf("Kill sent no kill exec: %+v", execCreates)
	}
}

// TestDockerRealDaemon exercises the provider against a real Engine; it creates
// and removes its own containers and volume.
func TestDockerRealDaemon(t *testing.T) {
	if os.Getenv("OAC_DOCKER_TEST") != "1" {
		t.Skip("set OAC_DOCKER_TEST=1 to run against a real Docker daemon")
	}
	p, err := NewDockerProvider(DockerConfig{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	sid := fmt.Sprintf("dockertest%d", time.Now().UnixNano())
	opts := contracts.SandboxCreateOptions{
		SandboxName:    "oac-" + sid + "-g1-a1",
		SessionID:      sid,
		Generation:     1,
		VolumeName:     "vol-" + sid,
		NetworkingJSON: unrestrictedNet,
		Patches:        []contracts.RootfsPatch{{Kind: contracts.PatchText, Path: "/opt/oac/worker.mjs", Content: "worker-js", Replace: true}},
	}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
		defer ccancel()
		_ = p.Remove(cctx, "oac-"+sid+"-g1-a1")
		_ = p.Remove(cctx, "oac-"+sid+"-g2-a1")
		_ = p.RemoveVolume(cctx, opts.VolumeName)
	})
	run := func(ref, stdin string, args ...string) (string, string, int) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		h, err := p.ExecStream(ctx, ref, contracts.ExecStreamSpec{Cmd: "sh", Args: args, StdinData: []byte(stdin)}, &stdout, &stderr)
		if err != nil {
			t.Fatalf("ExecStream %v: %v", args, err)
		}
		defer h.Close()
		code, err := h.Wait(ctx)
		if err != nil {
			t.Fatalf("Wait %v: %v", args, err)
		}
		return stdout.String(), stderr.String(), code
	}

	inst, err := p.Create(ctx, opts)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if out, errOut, code := run(inst.InstanceRef, "hello", "-c", "cat; echo err >&2; exit 3"); out != "hello" || errOut != "err\n" || code != 3 {
		t.Fatalf("exec: stdout=%q stderr=%q code=%d", out, errOut, code)
	}
	if out, errOut, code := run(inst.InstanceRef, "", "-c", "cat /opt/oac/worker.mjs > /workspace/keep.txt && readlink /root"); out != "/workspace/.home\n" || code != 0 {
		t.Fatalf("patches: stdout=%q stderr=%q code=%d", out, errOut, code)
	}

	sleeper, err := p.ExecStream(ctx, inst.InstanceRef, contracts.ExecStreamSpec{Cmd: "sh", Args: []string{"-c", "sleep 300 & sleep 300"}}, nil, nil)
	if err != nil {
		t.Fatalf("ExecStream sleep: %v", err)
	}
	if err := sleeper.Kill(ctx); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if code, err := sleeper.Wait(ctx); err != nil || code != 137 {
		t.Fatalf("Wait after Kill = %d, %v; want 137, nil", code, err)
	}
	_ = sleeper.Close()
	if out, _, _ := run(inst.InstanceRef, "", "-c", "cat /proc/[0-9]*/comm | grep -c '^sleep$'"); strings.TrimSpace(out) != "1" {
		t.Fatalf("only the container's keep-alive sleep should survive Kill, sleep count = %q", out)
	}

	if err := p.Stop(ctx, inst.InstanceRef); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if got, err := p.Inspect(ctx, inst.InstanceRef); err != nil || got.State != "stopped" {
		t.Fatalf("Inspect after Stop = %+v, %v", got, err)
	}
	if err := p.Remove(ctx, inst.InstanceRef); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if _, err := p.Inspect(ctx, inst.InstanceRef); !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("Inspect after Remove err = %v, want ErrSandboxNotFound", err)
	}

	opts.SandboxName, opts.Generation = "oac-"+sid+"-g2-a1", 2
	inst, err = p.Create(ctx, opts)
	if err != nil {
		t.Fatalf("recreate: %v", err)
	}
	if out, _, code := run(inst.InstanceRef, "", "-c", "cat /workspace/keep.txt"); out != "worker-js" || code != 0 {
		t.Fatalf("volume did not persist: stdout=%q code=%d", out, code)
	}
	if err := p.RemoveVolume(ctx, opts.VolumeName); !errors.Is(err, ErrVolumeInUse) {
		t.Fatalf("RemoveVolume while mounted err = %v, want ErrVolumeInUse", err)
	}
	if err := p.Remove(ctx, inst.InstanceRef); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := p.RemoveVolume(ctx, opts.VolumeName); err != nil {
		t.Fatalf("RemoveVolume: %v", err)
	}
}

// TestDockerRealDaemonEdges covers the paths the happy-path test leaves out. Like it,
// this only runs against a real Engine.
func TestDockerRealDaemonEdges(t *testing.T) {
	if os.Getenv("OAC_DOCKER_TEST") != "1" {
		t.Skip("set OAC_DOCKER_TEST=1 to run against a real Docker daemon")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	sid := fmt.Sprintf("dockeredge%d", time.Now().UnixNano())
	p, err := NewDockerProvider(DockerConfig{Scope: sid})
	if err != nil {
		t.Fatal(err)
	}
	opts := contracts.SandboxCreateOptions{
		SandboxName: "oac-" + sid + "-g1-a1", SessionID: sid, Generation: 1,
		VolumeName: "vol-" + sid, NetworkingJSON: unrestrictedNet, MemoryMiB: 256, CPUs: 1,
	}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
		defer ccancel()
		_ = p.Remove(cctx, opts.SandboxName)
		_ = p.RemoveVolume(cctx, opts.VolumeName)
	})
	exec := func(spec contracts.ExecStreamSpec) (string, string, int) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		h, err := p.ExecStream(ctx, opts.SandboxName, spec, &stdout, &stderr)
		if err != nil {
			t.Fatalf("ExecStream %v: %v", spec.Args, err)
		}
		defer h.Close()
		code, err := h.Wait(ctx)
		if err != nil {
			t.Fatalf("Wait %v: %v", spec.Args, err)
		}
		return stdout.String(), stderr.String(), code
	}

	if _, err := p.Create(ctx, opts); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if out, _, _ := exec(contracts.ExecStreamSpec{Cmd: "sh", Args: []string{"-c", "echo kept > /tmp/marker"}}); out != "" {
		t.Fatalf("unexpected output %q", out)
	}
	// A second Create for the same name is the same sandbox, not a fresh one.
	if _, err := p.Create(ctx, opts); err != nil {
		t.Fatalf("second Create: %v", err)
	}
	if out, _, _ := exec(contracts.ExecStreamSpec{Cmd: "cat", Args: []string{"/tmp/marker"}}); out != "kept\n" {
		t.Fatalf("second Create replaced the container: %q", out)
	}

	out, _, code := exec(contracts.ExecStreamSpec{Cmd: "sh", Args: []string{"-c", "pwd; echo $GREETING"}, Cwd: "/tmp", Env: map[string]string{"GREETING": "hi there"}})
	if out != "/tmp\nhi there\n" || code != 0 {
		t.Fatalf("cwd/env: %q code=%d", out, code)
	}
	// 3 MiB in one go and a matching checksum: nothing lost or reordered in the framing.
	out, _, _ = exec(contracts.ExecStreamSpec{Cmd: "sh", Args: []string{"-c", "head -c 3145728 /dev/urandom | tee /tmp/blob | base64 -w0; sha256sum /tmp/blob >&2"}})
	raw, decErr := base64.StdEncoding.DecodeString(out)
	if decErr != nil || len(raw) != 3<<20 {
		t.Fatalf("large output: %d bytes, %v", len(raw), decErr)
	}
	if _, errOut, _ := exec(contracts.ExecStreamSpec{Cmd: "sh", Args: []string{"-c", "sha256sum /tmp/blob >&2"}}); !strings.HasPrefix(errOut, fmt.Sprintf("%x", sha256.Sum256(raw))) {
		t.Fatalf("large output differs from what the sandbox wrote: %q", errOut)
	}
	// 1 MiB of stdin arrives whole.
	big := strings.Repeat("0123456789abcdef", 1<<16)
	if out, _, _ := exec(contracts.ExecStreamSpec{Cmd: "wc", Args: []string{"-c"}, StdinData: []byte(big)}); strings.TrimSpace(out) != "1048576" {
		t.Fatalf("stdin bytes seen by the process = %q", out)
	}
	if _, errOut, code := exec(contracts.ExecStreamSpec{Cmd: "no-such-command"}); code == 0 {
		t.Fatalf("a missing command reported success (stderr %q)", errOut)
	}
	// The memory limit is the sandbox's, not the host's.
	if out, _, _ := exec(contracts.ExecStreamSpec{Cmd: "sh", Args: []string{"-c", "cat /sys/fs/cgroup/memory.max 2>/dev/null || cat /sys/fs/cgroup/memory/memory.limit_in_bytes"}}); strings.TrimSpace(out) != "268435456" {
		t.Fatalf("memory limit = %q", out)
	}

	listed, err := p.List(ctx)
	if err != nil || len(listed) != 1 || listed[0].InstanceRef != opts.SandboxName || listed[0].State != "running" {
		t.Fatalf("List = %+v, %v", listed, err)
	}
	other, err := NewDockerProvider(DockerConfig{Scope: sid + "-other"})
	if err != nil {
		t.Fatal(err)
	}
	if listed, err := other.List(ctx); err != nil || len(listed) != 0 {
		t.Fatalf("another deployment sees this sandbox: %+v, %v", listed, err)
	}

	if err := p.Stop(ctx, opts.SandboxName); err != nil {
		t.Fatal(err)
	}
	if _, err := p.ExecStream(ctx, opts.SandboxName, contracts.ExecStreamSpec{Cmd: "true"}, nil, nil); !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("exec in a stopped sandbox err = %v, want ErrSandboxNotFound", err)
	}
	// Create brings a stopped sandbox back with its files.
	if _, err := p.Create(ctx, opts); err != nil {
		t.Fatalf("Create on a stopped sandbox: %v", err)
	}
	if out, _, _ := exec(contracts.ExecStreamSpec{Cmd: "cat", Args: []string{"/tmp/marker"}}); out != "kept\n" {
		t.Fatalf("restart lost the container's files: %q", out)
	}
	for i := 0; i < 2; i++ {
		if err := p.Remove(ctx, opts.SandboxName); err != nil {
			t.Fatalf("Remove #%d: %v", i+1, err)
		}
		if err := p.RemoveVolume(ctx, opts.VolumeName); err != nil {
			t.Fatalf("RemoveVolume #%d: %v", i+1, err)
		}
	}

	limited := opts
	limited.NetworkingJSON = contracts.RawJSON(`{"type":"limited","allowed_hosts":["example.com"]}`)
	if _, err := p.Create(ctx, limited); err == nil {
		t.Fatal("a limited network policy was accepted")
	}
	if _, err := p.Inspect(ctx, opts.SandboxName); !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("a refused Create left a container behind: %v", err)
	}
	missing := opts
	missing.ImageRef = "oac-no-such-image-" + sid + ":1"
	if _, err := p.Create(ctx, missing); err == nil {
		t.Fatal("an image that does not exist was accepted")
	}
	if _, err := p.Inspect(ctx, opts.SandboxName); !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("a failed Create left a container behind: %v", err)
	}
}
