package sandbox

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/egress"
)

const fakeE2BKey = "test-key"

func TestE2BRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "30")
		http.Error(w, "no capacity", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	_, err := NewE2BProvider(E2BConfig{APIKey: fakeE2BKey, APIURL: srv.URL})
	var hint interface{ RetryAfter() time.Duration }
	if !errors.As(err, &hint) || hint.RetryAfter() <= 0 || hint.RetryAfter() > 30*time.Second {
		t.Fatalf("missing cooldown on wrapped capacity error: %v", err)
	}
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		err := &e2bError{retryAt: e2bRetryTime("50")}
		time.Sleep(10 * time.Second) // cleanup after failed initialisation
		if !WaitForRetry(t.Context(), err, start.Add(58*time.Second)) || time.Since(start) != 50*time.Second {
			t.Fatal("retry did not account for cleanup time")
		}
	})
	when := time.Now().Add(time.Minute).UTC().Format(http.TimeFormat)
	if got := (&e2bError{retryAt: e2bRetryTime(when)}).RetryAfter(); got < 58*time.Second || got > time.Minute {
		t.Fatalf("HTTP date: got %v", got)
	}
	if at := e2bRetryTime("0"); at.IsZero() || at.After(time.Now()) {
		t.Fatal("a zero-second delay should allow immediate retry")
	}
	for _, raw := range []string{"", "-2", "invalid", "9999999999ms", time.Unix(0, 0).UTC().Format(http.TimeFormat)} {
		if got := e2bRetryTime(raw); !got.IsZero() {
			t.Fatalf("Retry-After %q: got %v", raw, got)
		}
	}
}

func TestE2BDispatcherStartsDuringCooldown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		cfg := E2BConfig{APIKey: fakeE2BKey, ControlPlaneURL: "http://control.test/rpc"}
		cfg.HTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls++
			w := httptest.NewRecorder()
			if calls == 1 {
				w.Header().Set("Retry-After", "30")
				http.Error(w, "no capacity", http.StatusServiceUnavailable)
			} else {
				fmt.Fprint(w, "[]")
			}
			return w.Result(), nil
		})}
		p, err := NewE2BProvider(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.List(t.Context()); e2bStatus(err) != http.StatusServiceUnavailable || calls != 1 {
			t.Fatalf("startup reconciliation: err=%v calls=%d", err, calls)
		}
		_, err = p.Create(t.Context(), e2bOpts("test", 1))
		if e2bStatus(err) != http.StatusServiceUnavailable || calls != 1 || !WaitForRetry(t.Context(), err, time.Now().Add(time.Minute)) {
			t.Fatalf("start during cooldown: err=%v calls=%d", err, calls)
		}
		if _, err := p.List(t.Context()); err != nil || calls != 2 {
			t.Fatalf("after cooldown: err=%v calls=%d", err, calls)
		}
	})
}

func TestE2BStartupCooldownCanEndWhileReadingTheError(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := E2BConfig{APIKey: fakeE2BKey, ControlPlaneURL: "http://control.test/rpc"}
		cfg.HTTPClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
			r, w := io.Pipe()
			time.AfterFunc(2*time.Second, func() { w.Close() })
			return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"1"}}, Body: r}, nil
		})}
		if _, err := NewE2BProvider(cfg); err != nil {
			t.Fatal(err)
		}
	})
}

func TestE2BResumeRespectsCooldownBeforeDiskFallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var calls []string
		transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			var body struct{ Memory *bool }
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			id := strings.Split(r.URL.Path, "/")[2]
			w := httptest.NewRecorder()
			if body.Memory != nil && !*body.Memory {
				calls = append(calls, id+" disk")
				fmt.Fprint(w, `{"sandboxID":"resumed"}`)
			} else {
				calls = append(calls, id+" memory")
				switch id {
				case "busy":
					w.Header().Set("Retry-After", "61")
				case "slow":
					w.Header().Set("Retry-After", "1")
				}
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, `{"error_code":"sandbox_snapshot_guest_agent_unresponsive"}`)
			}
			return w.Result(), nil
		})
		p := &E2BProvider{cfg: E2BConfig{APIURL: "https://example.test"}, http: &http.Client{Transport: transport}}
		ctx := WithStartRetries(t.Context())
		first, cancel := context.WithTimeout(ctx, 60*time.Second)
		_, err := p.connect(first, "busy")
		cancel()
		if e2bStatus(err) != http.StatusTooManyRequests || !WaitForRetry(ctx, err, start.Add(88*time.Second)) {
			t.Fatalf("expected a retryable capacity error, got %v", err)
		}
		next, cancel := context.WithDeadline(ctx, start.Add(90*time.Second))
		defer cancel()
		for _, id := range []string{"busy", "slow", "ready"} {
			if sb, err := p.connect(next, id); err != nil || sb.ID != "resumed" {
				t.Fatalf("%s at %v: %v, calls %v", id, time.Since(start), err, calls)
			}
		}
		if _, err := p.connect(WithStartRetries(next), "busy"); e2bStatus(err) != http.StatusTooManyRequests {
			t.Fatalf("a new start reused a prior decision: %v", err)
		}
		want := []string{"busy memory", "busy disk", "slow memory", "slow disk", "ready memory", "ready disk", "busy memory"}
		if !slices.Equal(calls, want) || time.Since(start) != 62*time.Second {
			t.Fatalf("calls %v after %v", calls, time.Since(start))
		}
	})
}

type fakeE2BBox struct {
	id    string
	state string
	meta  map[string]string
	endAt string
}

// fakeE2BProc is one process the fake daemon runs. Stdin ends when the client
// closes it; Killed closes on SIGKILL.
type fakeE2BProc struct {
	Box    string
	User   string
	Start  e2bStartBody
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
	Killed chan struct{}

	pid    uint32
	stdinR *io.PipeReader
	stdinW *io.PipeWriter
	once   sync.Once
}

func (p *fakeE2BProc) kill() { p.once.Do(func() { close(p.Killed) }) }

type fakeE2BFile struct {
	Mode    int64
	Content string
}

// fakeE2B imitates the E2B control API and the daemon inside each sandbox on one
// server, and records what it saw.
type fakeE2B struct {
	mu       sync.Mutex
	calls    []string
	boxes    map[string]*fakeE2BBox
	created  []e2bCreateBody
	networks []e2bNetwork
	uploads  []map[string]fakeE2BFile
	files    map[string][]byte // uploads to any other path, as sent
	started  []*fakeE2BProc
	procs    map[uint32]*fakeE2BProc
	pageSize int
	// run is what a started process does; nil reads its stdin and exits 0.
	run func(p *fakeE2BProc) int
	// maxUpload, when set, refuses a larger upload as a proxy in front of a service does.
	maxUpload int
	// templates are the service's templates by ID; a build ends with buildFails as its
	// reason when that is set, and buildLog as its log.
	templates  map[string]*fakeE2BTemplate
	buildFails string
	buildLog   []string
	createGate chan struct{}
}

func (f *fakeE2B) count(call string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if c == call {
			n++
		}
	}
	return n
}

func (f *fakeE2B) box(id string) fakeE2BBox {
	f.mu.Lock()
	defer f.mu.Unlock()
	if b := f.boxes[id]; b != nil {
		return *b
	}
	return fakeE2BBox{}
}

func fakeE2BError(w http.ResponseWriter, status int, msg string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"code": status, "message": msg})
}

func (f *fakeE2B) boxJSON(b *fakeE2BBox) map[string]any {
	return map[string]any{
		"sandboxID": b.id, "templateID": "tpl", "clientID": "c", "envdVersion": "0.14.0",
		"envdAccessToken": "token-" + b.id, "state": b.state, "metadata": b.meta, "endAt": b.endAt,
	}
}

func (f *fakeE2B) handler() http.Handler {
	mux := http.NewServeMux()

	// The control API. Handlers run with f.mu held.
	api := func(pattern string, h func(w http.ResponseWriter, r *http.Request)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if pattern == "POST /sandboxes" {
				f.mu.Lock()
				gate := f.createGate
				f.mu.Unlock()
				if gate != nil {
					<-gate
				}
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			f.calls = append(f.calls, r.Method+" "+r.URL.Path)
			if r.Header.Get("X-API-Key") != fakeE2BKey {
				fakeE2BError(w, http.StatusUnauthorized, "bad api key")
				return
			}
			if id := r.PathValue("id"); id != "" && f.boxes[id] == nil {
				// The real API refuses an ID that is not lowercase letters and digits.
				if strings.ContainsAny(id, "-_") {
					fakeE2BError(w, http.StatusBadRequest, "Invalid sandbox ID")
				} else {
					fakeE2BError(w, http.StatusNotFound, "sandbox not found")
				}
				return
			}
			h(w, r)
		})
	}
	api("POST /sandboxes", func(w http.ResponseWriter, r *http.Request) {
		var body e2bCreateBody
		_ = json.NewDecoder(r.Body).Decode(&body)
		if strings.HasPrefix(body.TemplateID, "made") && f.templates[body.TemplateID] == nil {
			fakeE2BError(w, http.StatusNotFound, "template not found")
			return
		}
		f.created = append(f.created, body)
		b := &fakeE2BBox{id: "sbx" + strconv.Itoa(len(f.created)), state: "running", meta: body.Metadata, endAt: time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)}
		f.boxes[b.id] = b
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(f.boxJSON(b))
	})
	api("GET /v2/sandboxes", func(w http.ResponseWriter, r *http.Request) {
		// Parsed the way the real API does: the value is unescaped, split, and each
		// side unescaped again.
		filter := map[string]string{}
		raw, _ := url.QueryUnescape(r.URL.Query().Get("metadata"))
		for _, kv := range strings.Split(raw, "&") {
			k, v, _ := strings.Cut(kv, "=")
			k, _ = url.QueryUnescape(k)
			filter[k], _ = url.QueryUnescape(v)
		}
		// One state per value, as some compatible services take it.
		states := r.URL.Query()["state"]
		for _, st := range states {
			if st != "running" && st != "paused" {
				fakeE2BError(w, http.StatusBadRequest, "unknown state "+st)
				return
			}
		}
		var ids []string
		for id, b := range f.boxes {
			ok := slices.Contains(states, b.state)
			for k, v := range filter {
				ok = ok && b.meta[k] == v
			}
			if ok {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		from, _ := strconv.Atoi(r.URL.Query().Get("nextToken"))
		to := len(ids)
		if f.pageSize > 0 && from+f.pageSize < to {
			to = from + f.pageSize
			w.Header().Set("X-Next-Token", strconv.Itoa(to))
		}
		out := []map[string]any{}
		for _, id := range ids[from:to] {
			out = append(out, f.boxJSON(f.boxes[id]))
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	api("POST /sandboxes/{id}/connect", func(w http.ResponseWriter, r *http.Request) {
		b := f.boxes[r.PathValue("id")]
		if b.state == "paused" {
			w.WriteHeader(http.StatusCreated)
		}
		b.state = "running"
		b.endAt = time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)
		_ = json.NewEncoder(w).Encode(f.boxJSON(b))
	})
	api("GET /sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(f.boxJSON(f.boxes[r.PathValue("id")]))
	})
	api("DELETE /sandboxes/{id}", func(w http.ResponseWriter, r *http.Request) {
		delete(f.boxes, r.PathValue("id"))
		w.WriteHeader(http.StatusNoContent)
	})
	api("POST /sandboxes/{id}/pause", func(w http.ResponseWriter, r *http.Request) {
		b := f.boxes[r.PathValue("id")]
		if b.state == "paused" {
			fakeE2BError(w, http.StatusConflict, "already paused")
			return
		}
		b.state, b.endAt = "paused", time.Now().UTC().Format(time.RFC3339Nano)
		w.WriteHeader(http.StatusNoContent)
	})
	api("POST /sandboxes/{id}/timeout", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	f.templateRoutes(api)
	api("PUT /sandboxes/{id}/network", func(w http.ResponseWriter, r *http.Request) {
		var body e2bNetwork
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.networks = append(f.networks, body)
		w.WriteHeader(http.StatusNoContent)
	})

	// The daemon. Like the proxy in front of a real sandbox, it only answers for a
	// running sandbox, and only with that sandbox's token.
	envd := func(pattern string, h func(w http.ResponseWriter, r *http.Request, box string)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			f.calls = append(f.calls, r.Method+" "+r.URL.Path)
			f.mu.Unlock()
			id := r.Header.Get("E2b-Sandbox-Id")
			if f.box(id).state != "running" {
				fakeE2BError(w, http.StatusBadGateway, "The sandbox was not found")
				return
			}
			if r.Header.Get("X-Access-Token") != "token-"+id {
				fakeE2BError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
			h(w, r, id)
		})
	}
	proc := func(w http.ResponseWriter, r *http.Request, into any) *fakeE2BProc {
		var ref e2bProcessRef
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &ref)
		_ = json.Unmarshal(raw, into)
		f.mu.Lock()
		defer f.mu.Unlock()
		p := f.procs[ref.Process.Pid]
		if p == nil {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"code":"not_found","message":"process not found"}`))
		}
		return p
	}
	envd("POST /files", func(w http.ResponseWriter, r *http.Request, _ string) {
		if guest := r.URL.Query().Get("path"); guest != e2bPatchTar && r.URL.Query().Get("username") == "root" {
			data, err := io.ReadAll(r.Body)
			if err != nil {
				fakeE2BError(w, http.StatusBadRequest, err.Error())
				return
			}
			if f.maxUpload > 0 && len(data) > f.maxUpload {
				fakeE2BError(w, http.StatusRequestEntityTooLarge, "Request Entity Too Large")
				return
			}
			f.mu.Lock()
			f.files[guest] = data
			f.mu.Unlock()
			_, _ = w.Write([]byte(`[]`))
			return
		}
		if r.Header.Get("Content-Type") != "application/octet-stream" || r.URL.Query().Get("path") != e2bPatchTar || r.URL.Query().Get("username") != "root" {
			fakeE2BError(w, http.StatusBadRequest, "unexpected upload "+r.URL.RawQuery)
			return
		}
		files := map[string]fakeE2BFile{}
		tr := tar.NewReader(r.Body)
		for {
			hdr, err := tr.Next()
			if err != nil {
				break
			}
			data, _ := io.ReadAll(tr)
			files[hdr.Name] = fakeE2BFile{Mode: hdr.Mode, Content: string(data)}
		}
		f.mu.Lock()
		f.uploads = append(f.uploads, files)
		f.mu.Unlock()
		_, _ = w.Write([]byte(`[]`))
	})
	envd("POST /process.Process/Start", func(w http.ResponseWriter, r *http.Request, box string) {
		var hdr [5]byte
		_, _ = io.ReadFull(r.Body, hdr[:])
		raw := make([]byte, binary.BigEndian.Uint32(hdr[1:]))
		_, _ = io.ReadFull(r.Body, raw)
		user, _, _ := r.BasicAuth()
		p := &fakeE2BProc{Box: box, User: user, Stdin: strings.NewReader(""), Killed: make(chan struct{})}
		_ = json.Unmarshal(raw, &p.Start)
		if p.Start.Stdin {
			p.stdinR, p.stdinW = io.Pipe()
			p.Stdin = p.stdinR
			// Once the process is gone, writes to its stdin fail instead of blocking.
			defer p.stdinR.Close()
		}
		var wmu sync.Mutex
		send := func(flags byte, event any) {
			wmu.Lock()
			defer wmu.Unlock()
			_, _ = w.Write(e2bEnvelope(flags, event))
			w.(http.Flusher).Flush()
		}
		data := func(stream string) io.Writer {
			return writerFunc(func(b []byte) (int, error) {
				send(0, map[string]any{"event": map[string]any{"data": map[string]any{stream: b}}})
				return len(b), nil
			})
		}
		p.Stdout, p.Stderr = data("stdout"), data("stderr")
		f.mu.Lock()
		p.pid = uint32(100 + len(f.started))
		f.started = append(f.started, p)
		f.procs[p.pid] = p
		run := f.run
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/connect+json")
		send(0, map[string]any{"event": map[string]any{"start": map[string]any{"pid": p.pid}}})
		code := 0
		if run != nil {
			code = run(p)
		} else {
			_, _ = io.Copy(io.Discard, p.Stdin)
		}
		f.mu.Lock()
		delete(f.procs, p.pid)
		f.mu.Unlock()
		end := map[string]any{"exitCode": code, "exited": true, "status": "exit status " + strconv.Itoa(code)}
		select {
		case <-p.Killed:
			end = map[string]any{"exitCode": -1, "status": "signal: killed"}
		default:
		}
		send(0, map[string]any{"event": map[string]any{"end": end}})
		send(2, struct{}{})
	})
	envd("POST /process.Process/SendInput", func(w http.ResponseWriter, r *http.Request, _ string) {
		var in e2bInputBody
		if p := proc(w, r, &in); p != nil {
			if _, err := p.stdinW.Write(in.Input.Stdin); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"code":"failed_precondition","message":"error writing to stdin: broken pipe"}`))
				return
			}
			_, _ = w.Write([]byte(`{}`))
		}
	})
	envd("POST /process.Process/CloseStdin", func(w http.ResponseWriter, r *http.Request, _ string) {
		if p := proc(w, r, &struct{}{}); p != nil {
			_ = p.stdinW.Close()
			_, _ = w.Write([]byte(`{}`))
		}
	})
	envd("POST /process.Process/SendSignal", func(w http.ResponseWriter, r *http.Request, _ string) {
		var sig e2bSignalBody
		if p := proc(w, r, &sig); p != nil {
			if sig.Signal != e2bSigKill {
				fakeE2BError(w, http.StatusBadRequest, "unexpected signal "+sig.Signal)
				return
			}
			p.kill()
			_, _ = w.Write([]byte(`{}`))
		}
	})
	envd("POST /process.Process/List", func(w http.ResponseWriter, _ *http.Request, box string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		list := []map[string]any{}
		for pid, p := range f.procs {
			if p.Box == box {
				list = append(list, map[string]any{"pid": pid, "tag": p.Start.Tag})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"processes": list})
	})
	return mux
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

func newTestE2B(t *testing.T, cfg E2BConfig) (*E2BProvider, *fakeE2B) {
	t.Helper()
	f := &fakeE2B{boxes: map[string]*fakeE2BBox{}, procs: map[uint32]*fakeE2BProc{}, files: map[string][]byte{}, templates: map[string]*fakeE2BTemplate{}}
	srv := httptest.NewServer(f.handler())
	t.Cleanup(srv.Close)
	// Runs before srv.Close, which waits for the streams of processes still running.
	t.Cleanup(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, p := range f.procs {
			p.kill()
		}
	})
	return newTestE2BOn(t, cfg, srv.URL), f
}

func newTestE2BOn(t *testing.T, cfg E2BConfig, serverURL string) *E2BProvider {
	t.Helper()
	cfg.APIKey, cfg.APIURL, cfg.SandboxURL = fakeE2BKey, serverURL, serverURL
	if cfg.Template == "" && cfg.Image == "" {
		cfg.Template = "tpl"
	}
	p, err := NewE2BProvider(cfg)
	if err != nil {
		t.Fatalf("NewE2BProvider: %v", err)
	}
	return p
}

func e2bOpts(session string, generation int64) contracts.SandboxCreateOptions {
	return contracts.SandboxCreateOptions{
		SandboxName:    fmt.Sprintf("oac-%s-g%d-a1", session, generation),
		SessionID:      session,
		Generation:     generation,
		VolumeName:     "vol-" + session,
		NetworkingJSON: unrestrictedNet,
		Labels:         map[string]string{"oac.generation": strconv.FormatInt(generation, 10), "oac.attempt": "1"},
	}
}

func TestE2BCreateStartsSandboxAndWritesPatches(t *testing.T) {
	src := filepath.Join(t.TempDir(), "upload.bin")
	if err := os.WriteFile(src, []byte("upload-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	p, f := newTestE2B(t, E2BConfig{Template: "my-template", Scope: "prod", Timeout: 5 * time.Minute, PausedRetention: 48 * time.Hour})

	opts := e2bOpts("Sess_1", 2)
	opts.MemoryMiB, opts.CPUs = 512, 2
	opts.Patches = []contracts.RootfsPatch{
		{Kind: contracts.PatchMkdir, Path: "/mnt/skills", Mode: 0o555},
		{Kind: contracts.PatchText, Path: "/opt/oac/worker.mjs", Content: "worker-js", Replace: true},
		{Kind: contracts.PatchText, Path: "/mnt/skills/run.sh", RawBytes: []byte("#!/bin/sh"), Mode: 0o755, Replace: true},
		{Kind: contracts.PatchCopyFile, Src: src, Path: "/mnt/user/it's.bin", Replace: true},
	}
	inst, err := p.Create(context.Background(), opts)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if inst.InstanceRef != "sbx1" || inst.VolumeRef != "vol-sess-1" || inst.State != "running" {
		t.Fatalf("instance = %+v", inst)
	}

	body := f.created[0]
	if body.TemplateID != "my-template" || body.Timeout != 300 || !body.AutoPause || body.PausedRetentionSeconds != 172800 || body.Network != nil {
		t.Fatalf("create body = %+v", body)
	}
	// E2B is asked for the size; the template decides whether it gives it.
	if body.CPUCount != 2 || body.MemoryMB != 512 {
		t.Fatalf("create body asks for %d CPUs and %d MiB, want 2 and 512", body.CPUCount, body.MemoryMB)
	}
	if raw, _ := json.Marshal(e2bCreateBody{TemplateID: "base"}); strings.Contains(string(raw), "cpuCount") || strings.Contains(string(raw), "memoryMB") {
		t.Fatalf("a sandbox without a size asks for one: %s", raw)
	}
	wantMeta := map[string]string{
		"oac.managed": "true", "oac.scope": "prod", "oac.volume": "vol-sess-1",
		"oac.session_id": "Sess_1", "oac.generation": "2", "oac.attempt": "1",
	}
	for k, v := range wantMeta {
		if body.Metadata[k] != v {
			t.Errorf("metadata[%s] = %q, want %q", k, body.Metadata[k], v)
		}
	}

	wantFiles := map[string]fakeE2BFile{
		"opt/oac/worker.mjs": {Mode: 0o644, Content: "worker-js"},
		"mnt/skills/run.sh":  {Mode: 0o755, Content: "#!/bin/sh"},
		"mnt/user/it's.bin":  {Mode: 0o644, Content: "upload-bytes"},
	}
	if len(f.uploads) != 1 || fmt.Sprint(f.uploads[0]) != fmt.Sprint(wantFiles) {
		t.Fatalf("uploaded files = %v, want %v", f.uploads, wantFiles)
	}

	if len(f.started) != 1 {
		t.Fatalf("started %d processes, want the patch script only", len(f.started))
	}
	run := f.started[0]
	if run.User != "root" || run.Start.Process.Cmd != "sh" || run.Start.Process.Cwd != "/" || run.Start.Tag != e2bExecTag {
		t.Fatalf("patch script started as %q: %+v", run.User, run.Start)
	}
	if got := run.Start.Process.Args; len(got) != 4 || got[0] != "-c" || got[3] != e2bPatchTar {
		t.Fatalf("patch script args = %q", got)
	}
	script := run.Start.Process.Args[1]
	for _, line := range []string{
		"[ -d '/opt/oac' ] || mkdir -p -m 755 '/opt/oac'\n",
		"[ -d '/mnt/skills' ] || mkdir -p -m 555 '/mnt/skills'\n",
		"mkdir -p '/' && rm -rf '/root' && ln -s '/workspace/.home' '/root'\n",
		"rm -rf '/mnt/session/events' && ln -s '/workspace/.ma/events/Sess_1' '/mnt/session/events'\n",
		"[ -d '/workspace/.ma/exec-log/Sess_1' ] || mkdir -p -m 755 '/workspace/.ma/exec-log/Sess_1'\n",
		"tar -xf \"$1\" -C \"$1.d\"\n",
		"mkdir -p '/opt/oac' && mv -f \"$1.d\"'/opt/oac/worker.mjs' '/opt/oac/worker.mjs'\n",
	} {
		if !strings.Contains(script, line) {
			t.Errorf("patch script lacks %q:\n%s", line, script)
		}
	}
}

// TestE2BPatchScriptRuns executes a generated script for real, on paths under a
// temporary directory.
func TestE2BPatchScriptRuns(t *testing.T) {
	for _, tool := range []string{"sh", "tar"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not available", tool)
		}
	}
	root := t.TempDir()
	in := func(rel string) string { return filepath.Join(root, rel) }
	if err := os.MkdirAll(in("home/old"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(in("shared"), 0o777); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(in("shared"), os.ModeSticky|0o777)
	patches := []contracts.RootfsPatch{
		{Kind: contracts.PatchMkdir, Path: in("fixed"), Replace: true},
		{Kind: contracts.PatchText, Path: in("fixed/a.md"), Content: "a", Replace: true},
		{Kind: contracts.PatchMkdir, Path: in("shared")},
		{Kind: contracts.PatchMkdir, Path: in("a/own"), Mode: 0o750},
		{Kind: contracts.PatchSymlink, Target: in("data/home"), Link: in("home"), Replace: true},
		{Kind: contracts.PatchMkdir, Path: in("data/home")},
		{Kind: contracts.PatchText, Path: in("home/it's a file"), Content: "hello", Mode: 0o600, Replace: true},
		{Kind: contracts.PatchText, Path: in("a/own/run.sh"), Content: "run", Mode: 0o755},
	}
	apply := func(fresh bool) (string, error) {
		t.Helper()
		script, files, err := e2bPatchPlan(patches, fresh)
		if err != nil {
			t.Fatal(err)
		}
		tarPath := in("patches.tar")
		var buf bytes.Buffer
		if err := writeDockerTar(&buf, files); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(tarPath, buf.Bytes(), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("sh", "-c", script, "sh", tarPath).CombinedOutput()
		if _, statErr := os.Stat(tarPath); statErr == nil {
			t.Errorf("the script left %s behind", tarPath)
		}
		return string(out), err
	}

	if out, err := apply(true); err != nil {
		t.Fatalf("script failed: %v\n%s", err, out)
	}
	if got, _ := os.Readlink(in("home")); got != in("data/home") {
		t.Errorf("home -> %q, want the symlink to replace the directory", got)
	}
	if got, _ := os.ReadFile(in("data/home/it's a file")); string(got) != "hello" {
		t.Errorf("file written through the symlink = %q", got)
	}
	for rel, want := range map[string]os.FileMode{
		"shared": os.ModeDir | os.ModeSticky | 0o777, "a/own": os.ModeDir | 0o750,
		"data/home/it's a file": 0o600, "a/own/run.sh": 0o755,
	} {
		if st, err := os.Stat(in(rel)); err != nil || st.Mode() != want {
			t.Errorf("%s: mode %v, err %v; want %v", rel, st.Mode(), err, want)
		}
	}

	// A fresh sandbox that already has the file is a conflict; a resumed one has it
	// from the last Create and takes the new content.
	out, err := apply(true)
	if err == nil || !strings.Contains(out, "a/own/run.sh already exists and replace is not set") {
		t.Errorf("second run on a fresh sandbox: err %v, output %q", err, out)
	}
	patches[len(patches)-1].Content = "run-v2"
	if err := os.WriteFile(in("fixed/b.md"), []byte("left from before"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := apply(false); err != nil {
		t.Fatalf("script on a resumed sandbox failed: %v\n%s", err, out)
	}
	if got, _ := os.ReadFile(in("a/own/run.sh")); string(got) != "run-v2" {
		t.Errorf("resumed sandbox kept %q", got)
	}
	if left, _ := filepath.Glob(in("fixed/*")); len(left) != 1 || left[0] != in("fixed/a.md") {
		t.Errorf("a directory to be replaced holds %v on a resumed sandbox", left)
	}
}

func TestE2BCreateResumesTheSandboxOfTheVolume(t *testing.T) {
	p, f := newTestE2B(t, E2BConfig{})
	f.run = func(proc *fakeE2BProc) int {
		if proc.Start.Process.Cmd == "worker" {
			<-proc.Killed
		}
		return 0
	}
	ctx := context.Background()
	first, err := p.Create(ctx, e2bOpts("s1", 1))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	worker, err := p.ExecStream(ctx, first.InstanceRef, contracts.ExecStreamSpec{Cmd: "worker"}, nil, nil)
	if err != nil {
		t.Fatalf("ExecStream: %v", err)
	}
	if err := p.Stop(ctx, first.InstanceRef); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := p.Remove(ctx, first.InstanceRef); err != nil {
		t.Fatalf("Remove: %v", err)
	}

	opts := e2bOpts("s1", 2)
	opts.Patches = []contracts.RootfsPatch{
		{Kind: contracts.PatchText, Path: "/opt/oac/worker.mjs", Content: "v2", Replace: true},
		{Kind: contracts.PatchText, Path: "/mnt/memory/team/a.md", Content: "v2", Replace: true, NewOnly: true},
	}
	second, err := p.Create(ctx, opts)
	if err != nil {
		t.Fatalf("second Create: %v", err)
	}
	if second.InstanceRef != first.InstanceRef || f.box(first.InstanceRef).state != "running" {
		t.Fatalf("second Create returned %+v, want %s resumed", second, first.InstanceRef)
	}
	if n := f.count("POST /sandboxes"); n != 1 {
		t.Errorf("created %d sandboxes, want 1", n)
	}
	if n := f.count("POST /sandboxes/sbx1/connect"); n != 1 {
		t.Errorf("connect called %d times, want 1", n)
	}
	// The policy of this Create replaces the one the sandbox was created with.
	// An empty policy is not taken everywhere as one that allows everything.
	if len(f.networks) != 1 || len(f.networks[0].DenyOut) != 0 || !slices.Equal(f.networks[0].AllowOut, []string{"0.0.0.0/0"}) {
		t.Errorf("network updates = %+v, want one that allows all traffic", f.networks)
	}
	if len(f.uploads) != 1 || len(f.uploads[0]) != 1 || f.uploads[0]["opt/oac/worker.mjs"].Content != "v2" {
		t.Errorf("patches on resume = %v", f.uploads)
	}
	// The worker of generation 1 must not run next to the one of generation 2.
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := worker.Wait(wctx); err != nil {
		t.Errorf("the earlier worker was not killed: %v", err)
	}
}

func TestE2BCreateFailsClosed(t *testing.T) {
	limited := contracts.RawJSON(`{"type":"limited","allowed_hosts":["API.example.com","*.npmjs.org"]}`)
	cases := map[string]func(*contracts.SandboxCreateOptions){
		"outbound proxy": func(o *contracts.SandboxCreateOptions) { o.OutboundProxyAddr = "127.0.0.1:8080" },
		"secrets": func(o *contracts.SandboxCreateOptions) {
			o.Secrets = []contracts.SandboxSecretSpec{{EnvVar: "TOKEN", Value: "v"}}
		},
	}
	p, f := newTestE2B(t, E2BConfig{})
	for name, mutate := range cases {
		opts := e2bOpts("s1", 1)
		mutate(&opts)
		if _, err := p.Create(context.Background(), opts); !errors.Is(err, ErrUnsupported) {
			t.Errorf("%s: err = %v, want ErrUnsupported", name, err)
		}
	}
	if len(f.boxes) != 0 {
		t.Errorf("a refused Create started %d sandboxes", len(f.boxes))
	}

	// A limited policy becomes an egress allow-list of its hosts and nothing else: the
	// worker reaches the control plane through the provider, not the network.
	p2 := newTestE2BOn(t, E2BConfig{}, p.cfg.APIURL)
	opts := e2bOpts("s2", 1)
	opts.NetworkingJSON = limited
	if _, err := p2.Create(context.Background(), opts); err != nil {
		t.Fatalf("limited Create: %v", err)
	}
	got := f.created[len(f.created)-1].Network
	want := e2bNetwork{AllowOut: []string{"api.example.com", "*.npmjs.org"}, DenyOut: []string{"0.0.0.0/0"}}
	if got == nil || fmt.Sprint(*got) != fmt.Sprint(want) {
		t.Fatalf("network = %+v, want %+v", got, want)
	}
}

func TestE2BClaimLostDuringInitializationLeavesTheInstanceRunning(t *testing.T) {
	p, f := newTestE2B(t, E2BConfig{})
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	f.run = func(*fakeE2BProc) int {
		cancel(contracts.ErrOwnershipLost)
		return 1
	}
	if _, err := p.Create(ctx, e2bOpts("s1", 1)); !errors.Is(err, contracts.ErrOwnershipLost) {
		t.Fatalf("Create after losing the claim: %v", err)
	}
	if _, ok := p.envd.Load("sbx1"); ok || f.box("sbx1").state != "running" {
		t.Fatal("expected to detach without deleting or pausing the new owner's sandbox")
	}
}

func TestE2BCleanupOutlivesOnlyTheAttempt(t *testing.T) {
	for _, lost := range []bool{false, true} {
		p, f := newTestE2B(t, E2BConfig{})
		owner, release := context.WithCancelCause(t.Context())
		attempt, cancel := context.WithCancel(WithStartRetries(owner))
		f.run = func(*fakeE2BProc) int { cancel(); return 1 }
		p.http = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if lost && r.Method == http.MethodDelete {
				release(contracts.ErrOwnershipLost)
			}
			return http.DefaultTransport.RoundTrip(r)
		})}
		_, err := p.Create(attempt, e2bOpts("s1", 1))
		cancel()
		release(nil)
		if err == nil || errors.Is(err, contracts.ErrOwnershipLost) != lost || (f.box("sbx1").state == "running") != lost {
			t.Fatalf("claim lost=%v: error=%v state=%q", lost, err, f.box("sbx1").state)
		}
	}
}

func TestE2BCreateDropsASandboxItCouldNotPrepare(t *testing.T) {
	p, f := newTestE2B(t, E2BConfig{})
	f.run = func(proc *fakeE2BProc) int {
		_, _ = proc.Stderr.Write([]byte("tar: not found\n"))
		return 127
	}
	ctx := context.Background()
	if _, err := p.Create(ctx, e2bOpts("s1", 1)); err == nil || !strings.Contains(err.Error(), "exit 127: tar: not found") {
		t.Fatalf("Create err = %v, want the script's failure", err)
	}
	if len(f.boxes) != 0 {
		t.Fatalf("the half-initialised sandbox is still there: %v", f.boxes)
	}

	// A sandbox that already holds a session's files is paused instead.
	f.run = nil
	inst, err := p.Create(ctx, e2bOpts("s2", 1))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	f.run = func(*fakeE2BProc) int { return 1 }
	if _, err := p.Create(ctx, e2bOpts("s2", 2)); err == nil {
		t.Fatal("second Create succeeded with a failing patch script")
	}
	if got := f.box(inst.InstanceRef).state; got != "paused" {
		t.Fatalf("state after a failed resume = %q, want paused", got)
	}
}

func TestE2BExecStreamsOutputAndReportsExit(t *testing.T) {
	p, f := newTestE2B(t, E2BConfig{})
	ctx := context.Background()
	inst, err := p.Create(ctx, e2bOpts("s1", 1))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	stdin := bytes.Repeat([]byte("0123456789abcdef"), (e2bStdinChunk+4096)/16)
	firstOut := make(chan struct{})
	f.run = func(proc *fakeE2BProc) int {
		_, _ = proc.Stdout.Write([]byte("ready\n"))
		<-firstOut
		got, _ := io.ReadAll(proc.Stdin)
		fmt.Fprintf(proc.Stdout, "%d %v", len(got), bytes.Equal(got, stdin))
		_, _ = proc.Stderr.Write([]byte("warn\n"))
		return 3
	}
	var stderr bytes.Buffer
	stdout := &notifyWriter{first: firstOut}
	h, err := p.ExecStream(ctx, inst.InstanceRef, contracts.ExecStreamSpec{
		Cmd: "node", Args: []string{"/opt/oac/worker.mjs", "--x"}, Env: map[string]string{"K": "v"}, StdinData: stdin,
	}, stdout, &stderr)
	if err != nil {
		t.Fatalf("ExecStream: %v", err)
	}
	defer h.Close()
	code, err := h.Wait(ctx)
	if err != nil || code != 3 {
		t.Fatalf("Wait = %d, %v; want 3", code, err)
	}
	if want := fmt.Sprintf("ready\n%d true", len(stdin)); stdout.buf.String() != want || stderr.String() != "warn\n" {
		t.Fatalf("stdout=%q stderr=%q", stdout.buf.String(), stderr.String())
	}
	got := f.started[len(f.started)-1]
	want := e2bStartBody{
		Process: e2bProcessConfig{Cmd: "node", Args: []string{"/opt/oac/worker.mjs", "--x"}, Envs: map[string]string{"K": "v"}, Cwd: "/workspace"},
		Stdin:   true, Tag: e2bExecTag,
	}
	if got.User != "root" || fmt.Sprint(got.Start) != fmt.Sprint(want) {
		t.Fatalf("started as %q: %+v, want %+v", got.User, got.Start, want)
	}
	if in, closed := f.count("POST /process.Process/SendInput"), f.count("POST /process.Process/CloseStdin"); in != 2 || closed != 1 {
		t.Fatalf("stdin went out in %d pieces and was closed %d times, want 2 and 1", in, closed)
	}

	// Without stdin data the process gets no stdin at all, and a cwd is passed on.
	f.run = nil
	h2, err := p.ExecStream(ctx, inst.InstanceRef, contracts.ExecStreamSpec{Cmd: "true", Cwd: "/tmp"}, nil, nil)
	if err != nil {
		t.Fatalf("ExecStream: %v", err)
	}
	defer h2.Close()
	if code, err := h2.Wait(ctx); err != nil || code != 0 {
		t.Fatalf("Wait = %d, %v; want 0", code, err)
	}
	if last := f.started[len(f.started)-1].Start; last.Stdin || last.Process.Cwd != "/tmp" {
		t.Fatalf("start = %+v", last)
	}
}

// notifyWriter closes first when the first output arrives, which proves output is
// streamed while the process still runs.
type notifyWriter struct {
	buf   bytes.Buffer
	first chan struct{}
	once  sync.Once
}

func (w *notifyWriter) Write(b []byte) (int, error) {
	w.once.Do(func() { close(w.first) })
	return w.buf.Write(b)
}

func TestE2BExecToleratesAProcessThatExitsBeforeItsStdin(t *testing.T) {
	p, f := newTestE2B(t, E2BConfig{})
	ctx := context.Background()
	inst, err := p.Create(ctx, e2bOpts("s1", 1))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	f.run = func(*fakeE2BProc) int { return 4 }
	for range 20 {
		h, err := p.ExecStream(ctx, inst.InstanceRef, contracts.ExecStreamSpec{Cmd: "false", StdinData: []byte("x")}, nil, nil)
		if err != nil {
			t.Fatalf("ExecStream: %v", err)
		}
		if code, err := h.Wait(ctx); err != nil || code != 4 {
			t.Fatalf("Wait = %d, %v; want 4", code, err)
		}
		_ = h.Close()
	}
}

func TestE2BExecKillAndKeepAlive(t *testing.T) {
	p, f := newTestE2B(t, E2BConfig{})
	p.keepAlive = 5 * time.Millisecond
	ctx := context.Background()
	inst, err := p.Create(ctx, e2bOpts("s1", 1))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	f.run = func(proc *fakeE2BProc) int {
		<-proc.Killed
		return 0
	}
	// The exec outlives the context it was started with, as the dispatcher needs.
	startCtx, cancelStart := context.WithCancel(ctx)
	h, err := p.ExecStream(startCtx, inst.InstanceRef, contracts.ExecStreamSpec{Cmd: "sleep", Args: []string{"300"}}, nil, nil)
	cancelStart()
	if err != nil {
		t.Fatalf("ExecStream: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for f.count("POST /sandboxes/sbx1/timeout") < 2 {
		if time.Now().After(deadline) {
			t.Fatal("a running exec did not renew the sandbox timeout")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := h.Kill(ctx); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if code, err := h.Wait(ctx); err != nil || code != 137 {
		t.Fatalf("Wait after Kill = %d, %v; want 137, nil", code, err)
	}
	if err := h.Kill(ctx); err != nil {
		t.Fatalf("second Kill: %v", err)
	}
	_ = h.Close()
	time.Sleep(50 * time.Millisecond)
	renewed := f.count("POST /sandboxes/sbx1/timeout")
	time.Sleep(50 * time.Millisecond)
	if n := f.count("POST /sandboxes/sbx1/timeout"); n != renewed {
		t.Fatalf("the timeout was renewed %d more times after the exec ended", n-renewed)
	}
}

func TestE2BWaitReturnsWhenTheStreamGoesSilent(t *testing.T) {
	old := e2bStreamIdle
	e2bStreamIdle = 50 * time.Millisecond
	defer func() { e2bStreamIdle = old }()
	p, f := newTestE2B(t, E2BConfig{})
	ctx := context.Background()
	inst, err := p.Create(ctx, e2bOpts("s1", 1))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	f.run = func(proc *fakeE2BProc) int {
		<-proc.Killed
		return 0
	}
	h, err := p.ExecStream(ctx, inst.InstanceRef, contracts.ExecStreamSpec{Cmd: "sleep", Args: []string{"300"}}, nil, nil)
	if err != nil {
		t.Fatalf("ExecStream: %v", err)
	}
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if code, err := h.Wait(wctx); err == nil || wctx.Err() != nil {
		t.Fatalf("Wait = %d, %v; want the lost stream reported", code, err)
	}
	// The process may still run, so Close has to kill it.
	_ = h.Close()
	select {
	case <-f.started[len(f.started)-1].Killed:
	default:
		t.Fatal("Close did not kill the process behind a lost stream")
	}
}

func TestE2BStopPausesAndRemoveVolumeKills(t *testing.T) {
	p, f := newTestE2B(t, E2BConfig{})
	ctx := context.Background()
	inst, err := p.Create(ctx, e2bOpts("s1", 1))
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if err := p.Stop(ctx, inst.InstanceRef); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	// What the dispatcher does after every run, and again when it reconciles.
	if err := p.Remove(ctx, inst.InstanceRef); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := p.Stop(ctx, inst.InstanceRef); err != nil {
		t.Fatalf("Stop of a paused sandbox: %v", err)
	}
	if got, err := p.Inspect(ctx, inst.InstanceRef); err != nil || got.State != "stopped" || got.VolumeRef != "vol-s1" {
		t.Fatalf("Inspect after Stop and Remove = %+v, %v; want the sandbox kept, stopped", got, err)
	}
	if _, err := p.ExecStream(ctx, inst.InstanceRef, contracts.ExecStreamSpec{Cmd: "true"}, nil, nil); !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("ExecStream on a paused sandbox err = %v, want ErrSandboxNotFound", err)
	}
	// After a failed Create the dispatcher cleans up by sandbox name.
	if err := p.Stop(ctx, "oac-s1-g1-a1"); err != nil {
		t.Fatalf("Stop by name: %v", err)
	}
	if err := p.Stop(ctx, "gone"); err != nil {
		t.Fatalf("Stop of a missing sandbox: %v", err)
	}

	if err := p.RemoveVolume(ctx, "vol-s1"); err != nil {
		t.Fatalf("RemoveVolume: %v", err)
	}
	if len(f.boxes) != 0 {
		t.Fatalf("sandboxes left after RemoveVolume: %v", f.boxes)
	}
	if _, err := p.Inspect(ctx, inst.InstanceRef); !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("Inspect after RemoveVolume err = %v, want ErrSandboxNotFound", err)
	}
	if err := p.RemoveVolume(ctx, "vol-s1"); err != nil {
		t.Fatalf("second RemoveVolume: %v", err)
	}
	// A provider that did not create the sandbox has no token for it and asks the API.
	if _, err := newTestE2BOn(t, E2BConfig{}, p.cfg.APIURL).ExecStream(ctx, "gone", contracts.ExecStreamSpec{Cmd: "true"}, nil, nil); !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("ExecStream on a missing sandbox err = %v, want ErrSandboxNotFound", err)
	}
}

func TestE2BListAndScopeIsolation(t *testing.T) {
	a, f := newTestE2B(t, E2BConfig{Scope: "a"})
	b := newTestE2BOn(t, E2BConfig{Scope: "b"}, a.cfg.APIURL)
	f.pageSize = 1
	ctx := context.Background()
	refs := map[string]string{}
	for _, c := range []struct {
		p       *E2BProvider
		session string
	}{{a, "s1"}, {a, "s2"}, {a, "s3"}, {b, "s1"}} {
		inst, err := c.p.Create(ctx, e2bOpts(c.session, 7))
		if err != nil {
			t.Fatalf("Create %s: %v", c.session, err)
		}
		refs[c.p.cfg.Scope+"/"+c.session] = inst.InstanceRef
	}
	if refs["a/s1"] == refs["b/s1"] {
		t.Fatal("two deployments share the sandbox of a volume with the same name")
	}
	if err := a.Stop(ctx, refs["a/s3"]); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	listed, err := a.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var got []string
	for _, sb := range listed {
		got = append(got, sb.InstanceRef)
		if sb.State != "running" || sb.VolumeRef == "" || sb.Labels["oac.session_id"] == "" {
			t.Errorf("listed %+v", sb)
		}
		// The dispatcher reads a missing generation as "unknown", not as stale.
		if _, ok := sb.Labels["oac.generation"]; ok {
			t.Errorf("listed %s with the generation it was created by", sb.InstanceRef)
		}
	}
	slices.Sort(got)
	if want := []string{refs["a/s1"], refs["a/s2"]}; !slices.Equal(got, want) {
		t.Fatalf("List = %v, want the running sandboxes of scope a %v", got, want)
	}

	if err := b.RemoveVolume(ctx, "vol-s1"); err != nil {
		t.Fatalf("RemoveVolume: %v", err)
	}
	if f.box(refs["a/s1"]).id == "" || f.box(refs["b/s1"]).id != "" {
		t.Fatal("RemoveVolume in scope b must kill b's sandbox and leave a's")
	}
	// A paused sandbox is not listed, and is still found when its volume goes.
	if err := a.RemoveVolume(ctx, "vol-s3"); err != nil {
		t.Fatalf("RemoveVolume: %v", err)
	}
	if f.box(refs["a/s3"]).id != "" {
		t.Fatal("RemoveVolume left the paused sandbox")
	}
}

func TestE2BNeedsAKey(t *testing.T) {
	if _, err := NewE2BProvider(E2BConfig{Template: "tpl"}); err == nil {
		t.Fatal("NewE2BProvider accepted a config without an API key")
	}
	if _, err := NewE2BProvider(E2BConfig{APIKey: "k", Template: "tpl", PausedRetention: time.Minute}); err == nil {
		t.Fatal("NewE2BProvider accepted a retention E2B refuses")
	}
	srv := httptest.NewServer((&fakeE2B{}).handler())
	defer srv.Close()
	if _, err := NewE2BProvider(E2BConfig{APIKey: "wrong", Template: "tpl", APIURL: srv.URL, ControlPlaneURL: "http://control.test/rpc"}); e2bStatus(err) != http.StatusUnauthorized {
		t.Fatalf("NewE2BProvider with a bad key err = %v, want the API's 401", err)
	}
}

func newRealE2B(t *testing.T, cfg E2BConfig) *E2BProvider {
	t.Helper()
	if os.Getenv("OAC_E2B_TEST") != "1" || os.Getenv("E2B_API_KEY") == "" {
		t.Skip("set OAC_E2B_TEST=1, E2B_API_KEY and OAC_E2B_TEMPLATE, or OAC_E2B_IMAGE to have a template made of it, to run against the real E2B API; E2B_API_URL, E2B_SANDBOX_URL and E2B_DOMAIN name another E2B service")
	}
	cfg.APIKey, cfg.Template, cfg.Domain = os.Getenv("E2B_API_KEY"), os.Getenv("OAC_E2B_TEMPLATE"), os.Getenv("E2B_DOMAIN")
	cfg.APIURL, cfg.SandboxURL, cfg.AccessToken = os.Getenv("E2B_API_URL"), os.Getenv("E2B_SANDBOX_URL"), os.Getenv("E2B_ACCESS_TOKEN")
	cfg.Image = os.Getenv("OAC_E2B_IMAGE")
	p, err := NewE2BProvider(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Template == "" {
		t.Cleanup(func() {
			if _, err := p.Purge(context.Background()); err != nil {
				t.Errorf("remove the template: %v", err)
			}
		})
	}
	return p
}

func runRealE2B(t *testing.T, p *E2BProvider, ref, stdin string, args ...string) (string, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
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

// TestE2BReal walks one session through the calls the dispatcher makes. It only
// runs against the real E2B API, with a template that has sh, tar and node.
// realE2BControlPlane stands in for the control plane, on this machine: the sandbox cannot
// reach it.
func realE2BControlPlane(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%s|%d", r.Header.Get("Authorization"), len(body))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// realE2BCallsHome makes worker calls from inside the sandbox and expects the control
// plane's answers.
func realE2BCallsHome(t *testing.T, p *E2BProvider, ref string) {
	t.Helper()
	const js = `fetch(process.argv[1],{method:"POST",headers:{authorization:"Bearer wrk"},body:"x".repeat(Number(process.argv[2]))}).then(r=>r.text()).then(t=>console.log(t))`
	for _, size := range []string{"2", "3000000"} {
		if out, errOut, code := runRealE2B(t, p, ref, "", "-c", `node -e "$1" "$2" "$3"`, "sh", js, E2BWorkerURL, size); out != "Bearer wrk|"+size+"\n" || code != 0 {
			t.Fatalf("worker call of %s bytes through the relay: stdout=%q stderr=%q code=%d", size, out, errOut, code)
		}
	}
}

func TestE2BReal(t *testing.T) {
	sid := fmt.Sprintf("e2btest%d", time.Now().UnixNano())
	p := newRealE2B(t, E2BConfig{Scope: sid, ControlPlaneURL: realE2BControlPlane(t)})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	opts := e2bOpts(sid, 1)
	opts.Patches = []contracts.RootfsPatch{{Kind: contracts.PatchText, Path: "/opt/oac/worker.mjs", Content: "worker-js", Replace: true}}
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
		defer ccancel()
		_ = p.RemoveVolume(cctx, opts.VolumeName)
	})

	inst, err := p.Create(ctx, opts)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	realE2BCallsHome(t, p, inst.InstanceRef)
	if out, errOut, code := runRealE2B(t, p, inst.InstanceRef, "hello", "-c", "cat; echo err >&2; exit 3"); out != "hello" || errOut != "err\n" || code != 3 {
		t.Fatalf("exec: stdout=%q stderr=%q code=%d", out, errOut, code)
	}
	if out, errOut, code := runRealE2B(t, p, inst.InstanceRef, "", "-c", "cat /opt/oac/worker.mjs > /workspace/keep.txt && readlink /root && id -u && pwd && echo $HOME && node -p 1"); out != "/workspace/.home\n0\n/workspace\n/root\n1\n" || code != 0 {
		t.Fatalf("patches and identity: stdout=%q stderr=%q code=%d", out, errOut, code)
	}
	big := strings.Repeat("0123456789abcdef", 3*e2bStdinChunk/16)
	if out, _, code := runRealE2B(t, p, inst.InstanceRef, big, "-c", "wc -c | tr -d ' '"); out != fmt.Sprintf("%d\n", len(big)) || code != 0 {
		t.Fatalf("large stdin: stdout=%q code=%d", out, code)
	}

	sleeper, err := p.ExecStream(ctx, inst.InstanceRef, contracts.ExecStreamSpec{Cmd: "sleep", Args: []string{"300"}}, nil, nil)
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

	listed, err := p.List(ctx)
	if err != nil || len(listed) != 1 || listed[0].InstanceRef != inst.InstanceRef || listed[0].Labels["oac.session_id"] != sid {
		t.Fatalf("List = %+v, %v", listed, err)
	}

	// A worker left running when the sandbox is paused must be gone after the next Create.
	if _, err := p.ExecStream(ctx, inst.InstanceRef, contracts.ExecStreamSpec{Cmd: "sleep", Args: []string{"3600"}}, nil, nil); err != nil {
		t.Fatalf("ExecStream leftover: %v", err)
	}
	if err := p.Stop(ctx, inst.InstanceRef); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := p.Remove(ctx, inst.InstanceRef); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if got, err := p.Inspect(ctx, inst.InstanceRef); err != nil || got.State != "stopped" {
		t.Fatalf("Inspect after Stop and Remove = %+v, %v", got, err)
	}
	if listed, err := p.List(ctx); err != nil || len(listed) != 0 {
		t.Fatalf("List while paused = %+v, %v", listed, err)
	}
	if err := p.Stop(ctx, opts.SandboxName); err != nil {
		t.Fatalf("Stop by sandbox name: %v", err)
	}

	opts2 := e2bOpts(sid, 2)
	opts2.Patches = opts.Patches
	again, err := p.Create(ctx, opts2)
	if err != nil {
		t.Fatalf("second Create: %v", err)
	}
	if again.InstanceRef != inst.InstanceRef {
		t.Fatalf("second Create started %s, want %s resumed", again.InstanceRef, inst.InstanceRef)
	}
	realE2BCallsHome(t, p, again.InstanceRef)
	if out, _, code := runRealE2B(t, p, again.InstanceRef, "", "-c", "cat /workspace/keep.txt; cat /proc/[0-9]*/comm 2>/dev/null | grep -c '^sleep$' || true"); out != "worker-js0\n" || code != 0 {
		t.Fatalf("after resume: stdout=%q code=%d, want the file kept and no leftover sleep", out, code)
	}

	if err := p.RemoveVolume(ctx, opts.VolumeName); err != nil {
		t.Fatalf("RemoveVolume: %v", err)
	}
	if _, err := p.Inspect(ctx, inst.InstanceRef); !errors.Is(err, ErrSandboxNotFound) {
		t.Fatalf("Inspect after RemoveVolume err = %v, want ErrSandboxNotFound", err)
	}
}

// TestE2BRealLimitedNetwork checks the egress allow-list, and that a resume applies
// the policy of the new Create.
func TestE2BRealLimitedNetwork(t *testing.T) {
	sid := fmt.Sprintf("e2bnet%d", time.Now().UnixNano())
	// The control plane stands in as an address nothing here talks to.
	p := newRealE2B(t, E2BConfig{Scope: sid, ControlPlaneURL: realE2BControlPlane(t)})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	opts := e2bOpts(sid, 1)
	opts.NetworkingJSON = contracts.RawJSON(`{"type":"limited","allowed_hosts":["example.com"]}`)
	t.Cleanup(func() {
		cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
		defer ccancel()
		_ = p.RemoveVolume(cctx, opts.VolumeName)
	})
	fetch := func(ref, target string) int {
		t.Helper()
		// A service may refuse a host by answering for it, with an error status.
		const js = `fetch(process.argv[1],{signal:AbortSignal.timeout(20000)}).then((r)=>process.exit(r.ok?0:7),()=>process.exit(7))`
		_, _, code := runRealE2B(t, p, ref, "", "-c", `node -e "$1" "$2"`, "sh", js, target)
		return code
	}

	inst, err := p.Create(ctx, opts)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	// The worker still reaches the control plane: its calls do not use the network.
	realE2BCallsHome(t, p, inst.InstanceRef)
	if code := fetch(inst.InstanceRef, "https://example.com"); code != 0 {
		t.Fatalf("an allowed host is unreachable (exit %d)", code)
	}
	if code := fetch(inst.InstanceRef, "https://example.org"); code != 7 {
		t.Fatalf("a host outside the allow-list answered (exit %d)", code)
	}

	if err := p.Stop(ctx, inst.InstanceRef); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	opts.Generation, opts.NetworkingJSON = 2, unrestrictedNet
	if inst, err = p.Create(ctx, opts); err != nil {
		t.Fatalf("second Create: %v", err)
	}
	if code := fetch(inst.InstanceRef, "https://example.org"); code != 0 {
		t.Fatalf("the unrestricted policy did not replace the limited one (exit %d)", code)
	}
}

// A service named by its API URL is a home of its own; E2B's own keep the home they had,
// since a changed home empties every session's workspace.
func TestE2BHomeAndAccessToken(t *testing.T) {
	f := &fakeE2B{boxes: map[string]*fakeE2BBox{}, procs: map[uint32]*fakeE2BProc{}}
	var bearer []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer = append(bearer, r.Header.Get("Authorization"))
		f.handler().ServeHTTP(w, r)
	}))
	defer srv.Close()
	p, err := NewE2BProvider(E2BConfig{APIKey: fakeE2BKey, AccessToken: "tok", APIURL: srv.URL + "/", Scope: "s1"})
	if err != nil {
		t.Fatal(err)
	}
	if home, _ := p.Home(context.Background()); home != "e2b:"+srv.URL+":s1" {
		t.Errorf("home of a named service = %q", home)
	}
	if len(bearer) == 0 || bearer[0] != "Bearer tok" {
		t.Errorf("Authorization = %q, want the access token", bearer)
	}
	// E2B itself, reached here through the fake.
	fake, _ := url.Parse(srv.URL)
	toFake := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r.URL.Scheme, r.URL.Host = fake.Scheme, fake.Host
		return http.DefaultTransport.RoundTrip(r)
	})
	p, err = NewE2BProvider(E2BConfig{APIKey: fakeE2BKey, Scope: "s1", HTTPClient: &http.Client{Transport: toFake}})
	if err != nil {
		t.Fatal(err)
	}
	if home, _ := p.Home(context.Background()); home != "e2b:e2b.app:s1" {
		t.Errorf("home of E2B = %q", home)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// An E2B sandbox with secrets holds placeholders and sends its requests through this
// server's proxy, which it reaches at the address the server is given.
func TestE2BSandboxWithSecretsUsesTheProxy(t *testing.T) {
	const secret = "s3cret-value-that-must-stay-out"
	proxy, err := egress.New(egress.Options{Seed: []byte("an installation secret for tests"), AllowPrivate: true})
	if err != nil {
		t.Fatal(err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer upstream.Close()
	live := &liveSecrets{secrets: []contracts.SandboxSecretSpec{{EnvVar: "API_KEY", Value: secret, Allow: []string{"api.example.com"}, InjectHeader: true}}}
	p, f := newTestE2B(t, E2BConfig{Egress: &Egress{Proxy: proxy, Addr: "10.0.0.5:18083", NoProxy: []string{"10.0.0.0/8"}, Secrets: live}})
	opts := e2bOpts("sess_1", 2)
	opts.Secrets = live.secrets
	inst, err := p.Create(context.Background(), opts)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	name := opts.SandboxName
	h, err := p.ExecStream(context.Background(), inst.InstanceRef, contracts.ExecStreamSpec{Cmd: "node", Env: map[string]string{"OWN": "1", "HTTPS_PROXY": "http://elsewhere:1"}}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = h.Wait(context.Background())
	f.mu.Lock()
	env := f.started[len(f.started)-1].Start.Process.Envs
	given := fmt.Sprint(f.started) + fmt.Sprint(f.uploads)
	ca := f.uploads[0]["opt/oac/egress-ca.pem"].Content
	f.mu.Unlock()
	proxyURL := "http://" + name + ":" + proxy.Password(name) + "@10.0.0.5:18083"
	for k, v := range map[string]string{
		"HTTPS_PROXY": proxyURL, "https_proxy": proxyURL, "NODE_USE_ENV_PROXY": "1", "SSL_CERT_FILE": "/opt/oac/ca-bundle.crt",
		"NODE_EXTRA_CA_CERTS": "/opt/oac/egress-ca.pem", "API_KEY": proxy.Placeholder(name, "API_KEY"), "OWN": "1",
	} {
		if env[k] != v {
			t.Errorf("the command's %s = %q, want %q", k, env[k], v)
		}
	}
	if !strings.Contains(env["NO_PROXY"], "10.0.0.0/8") {
		t.Errorf("NO_PROXY = %q", env["NO_PROXY"])
	}
	if ca != string(proxy.CACertPEM()) {
		t.Error("the proxy's certificate was not written into the sandbox")
	}
	if strings.Contains(given, secret) || strings.Contains(given, "PRIVATE KEY") {
		t.Fatal("the sandbox was given a secret value or a private key")
	}
	if code := viaProxy(t, proxy, name, upstream.URL); code != http.StatusOK {
		t.Fatalf("the sandbox's request through the proxy answered %d", code)
	}
	if err := p.Stop(context.Background(), inst.InstanceRef); err != nil {
		t.Fatal(err)
	}
	if code := viaProxy(t, proxy, name, upstream.URL); code != http.StatusProxyAuthRequired {
		t.Fatalf("a paused sandbox's request answered %d", code)
	}
}

// Without the proxy, or with a network the proxy would open, a sandbox with secrets is
// refused rather than given them.
func TestE2BRefusesSecretsItCannotKeepOut(t *testing.T) {
	proxy, _ := egress.New(egress.Options{Seed: []byte("an installation secret for tests")})
	secrets := []contracts.SandboxSecretSpec{{EnvVar: "API_KEY", Value: "v", Allow: []string{"api.example.com"}, InjectHeader: true}}
	for name, tc := range map[string]struct {
		cfg     E2BConfig
		network contracts.RawJSON
		want    string
	}{
		"no proxy":        {E2BConfig{}, unrestrictedNet, "egress"},
		"limited network": {E2BConfig{Egress: &Egress{Proxy: proxy, Addr: "10.0.0.5:18083"}}, contracts.RawJSON(`{"type":"limited","allowed_hosts":["api.example.com"]}`), "limited"},
	} {
		t.Run(name, func(t *testing.T) {
			p, f := newTestE2B(t, tc.cfg)
			opts := e2bOpts("sess_1", 1)
			opts.Secrets, opts.NetworkingJSON = secrets, tc.network
			if _, err := p.Create(context.Background(), opts); !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("Create err = %v, want a refusal that names %q", err, tc.want)
			}
			if n := f.count("POST /sandboxes"); n != 0 {
				t.Fatalf("a refused Create created %d sandboxes", n)
			}
		})
	}
}

// After a restart the server has a new proxy on the same seed, which knows no sandbox: the
// previous generation's processes are shut out, and the next generation, on the same
// sandbox, gets in.
func TestE2BSecretsAfterARestart(t *testing.T) {
	seed := []byte("an installation secret for tests")
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") }))
	defer upstream.Close()
	live := &liveSecrets{secrets: []contracts.SandboxSecretSpec{{EnvVar: "API_KEY", Value: "v", Allow: []string{"api.example.com"}, InjectHeader: true}}}
	before, _ := egress.New(egress.Options{Seed: seed, AllowPrivate: true})
	p, f := newTestE2B(t, E2BConfig{Scope: "s", Egress: &Egress{Proxy: before, Addr: "10.0.0.5:18083", Secrets: live}})
	opts := e2bOpts("sess_1", 1)
	opts.Secrets = live.secrets
	inst, err := p.Create(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}

	after, _ := egress.New(egress.Options{Seed: seed, AllowPrivate: true})
	restarted := newTestE2BOn(t, E2BConfig{Scope: "s", Egress: &Egress{Proxy: after, Addr: "10.0.0.5:18083", Secrets: live}}, p.cfg.APIURL)
	if code := viaProxy(t, after, opts.SandboxName, upstream.URL); code != http.StatusProxyAuthRequired {
		t.Fatalf("the previous generation through the new proxy answered %d", code)
	}
	opts2 := e2bOpts("sess_1", 2)
	opts2.Secrets = live.secrets
	inst2, err := restarted.Create(context.Background(), opts2)
	if err != nil {
		t.Fatal(err)
	}
	if inst2.InstanceRef != inst.InstanceRef || f.count("POST /sandboxes") != 1 {
		t.Fatalf("the next generation got sandbox %s, want %s again", inst2.InstanceRef, inst.InstanceRef)
	}
	if code := viaProxy(t, after, opts2.SandboxName, upstream.URL); code != http.StatusOK {
		t.Fatalf("the next generation through the new proxy answered %d", code)
	}
	h, err := restarted.ExecStream(context.Background(), inst2.InstanceRef, contracts.ExecStreamSpec{Cmd: "true"}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = h.Wait(context.Background())
	f.mu.Lock()
	env := f.started[len(f.started)-1].Start.Process.Envs
	f.mu.Unlock()
	if env["API_KEY"] != after.Placeholder(opts2.SandboxName, "API_KEY") || !strings.Contains(env["HTTPS_PROXY"], opts2.SandboxName+":") {
		t.Fatalf("the next generation's command has API_KEY=%q HTTPS_PROXY=%q", env["API_KEY"], env["HTTPS_PROXY"])
	}
}

// A sandbox that holds a bearer token reaches nothing but the proxy, which refuses any
// other identity on that token's hosts: a request that skips the proxy goes nowhere. It
// keeps that when it is reclaimed, and loses it with the token.
func TestE2BSandboxWithABearerTokenReachesOnlyTheProxy(t *testing.T) {
	proxy, _ := egress.New(egress.Options{Seed: []byte("an installation secret for tests")})
	bearer := []contracts.SandboxSecretSpec{{EnvVar: "BOT_TOKEN", Value: "t", Allow: []string{"open.feishu.cn"}, Bearer: true}}
	// The service matches a host name on ports 80 and 443 only, so the proxy is named by
	// its address.
	named, _ := newTestE2B(t, E2BConfig{Egress: &Egress{Proxy: proxy, Addr: "proxy.example.net:18083"}})
	byName := e2bOpts("sess_0", 1)
	byName.Secrets = bearer
	if _, err := named.Create(context.Background(), byName); !errors.Is(err, ErrUnsupported) || !strings.Contains(err.Error(), "OAC_EGRESS_PUBLIC_ADDR") {
		t.Fatalf("a proxy named by host name: %v", err)
	}
	for addr, want := range map[string]string{"10.0.0.5:18083": "10.0.0.5/32", "[fd00::5]:18083": "fd00::5/128"} {
		p, f := newTestE2B(t, E2BConfig{Egress: &Egress{Proxy: proxy, Addr: addr}})
		opts := e2bOpts("sess_1", 1)
		opts.Secrets = bearer
		if _, err := p.Create(context.Background(), opts); err != nil {
			t.Fatal(err)
		}
		locked := e2bNetwork{AllowOut: []string{want}, DenyOut: []string{"0.0.0.0/0"}}
		if got := f.created[0].Network; got == nil || fmt.Sprint(*got) != fmt.Sprint(locked) {
			t.Fatalf("proxy at %s: network = %+v, want %+v", addr, got, locked)
		}
		opts2 := e2bOpts("sess_1", 2)
		opts2.Secrets = bearer
		if _, err := p.Create(context.Background(), opts2); err != nil {
			t.Fatal(err)
		}
		opts3 := e2bOpts("sess_1", 3)
		if _, err := p.Create(context.Background(), opts3); err != nil {
			t.Fatal(err)
		}
		if len(f.networks) != 2 || fmt.Sprint(f.networks[0]) != fmt.Sprint(locked) || fmt.Sprint(f.networks[1]) != fmt.Sprint(e2bNetwork{AllowOut: []string{"0.0.0.0/0"}}) {
			t.Fatalf("network updates = %+v, want the lock kept, then lifted", f.networks)
		}
	}
}

// A create cancelled mid-POST can still leave a sandbox on the service. It carries the
// volume's label, so the next Create for the same session finds and resumes it instead of
// making a second one: one sandbox, not a leak and not a duplicate.
func TestE2BCancelledCreateIsAdoptedNotDuplicated(t *testing.T) {
	gate := make(chan struct{})
	f := &fakeE2B{boxes: map[string]*fakeE2BBox{}, procs: map[uint32]*fakeE2BProc{}, files: map[string][]byte{}, templates: map[string]*fakeE2BTemplate{}, createGate: gate}
	srv := httptest.NewServer(f.handler())
	defer srv.Close()
	p := newTestE2BOn(t, E2BConfig{Scope: "prod"}, srv.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := p.Create(ctx, e2bOpts("sess_adopt", 1)); err == nil {
		t.Fatal("Create returned no error though its context ended")
	}
	// Let the held POST through, as a slow service would, and wait for its sandbox.
	close(gate)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if n, err := p.Count(context.Background()); err == nil && n == 1 {
			break
		} else if time.Now().After(deadline) {
			t.Fatalf("the cancelled create's sandbox never appeared: count=%d err=%v", n, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	// The next Create for the same session adopts it: it resumes the existing sandbox and
	// does not POST a second one.
	inst, err := p.Create(context.Background(), e2bOpts("sess_adopt", 2))
	if err != nil {
		t.Fatalf("second Create: %v", err)
	}
	if got := f.count("POST /sandboxes"); got != 1 {
		t.Fatalf("second Create made another sandbox: %d POST /sandboxes, want 1", got)
	}
	if n, err := p.Count(context.Background()); err != nil || n != 1 {
		t.Fatalf("session has %d sandboxes, want exactly 1 (err=%v)", n, err)
	}
	if inst.StartKind != contracts.SandboxStartResumedRunning {
		t.Fatalf("adopted start kind = %q, want %q", inst.StartKind, contracts.SandboxStartResumedRunning)
	}
}
