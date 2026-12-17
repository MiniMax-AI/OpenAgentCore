package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// repoManifest gives a sealed copy of the repository's manifest, next to links to the
// harnesses it lists, with the given entries added.
func repoManifest(t *testing.T, extra ...ManifestEntry) string {
	t.Helper()
	repo, err := filepath.Abs("../../harnesses")
	if err != nil {
		t.Fatal(err)
	}
	m, err := ReadManifest(filepath.Join(repo, "harnesses.json"))
	if err != nil {
		t.Fatal(err)
	}
	m.Harnesses = append(m.Harnesses, extra...)
	dir := t.TempDir()
	for _, e := range m.Harnesses {
		if _, err := os.Lstat(filepath.Join(dir, e.Dir)); err == nil {
			continue
		}
		if err := os.Symlink(filepath.Join(repo, e.Dir), filepath.Join(dir, e.Dir)); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(dir, "harnesses.json")
	raw, _ := json.Marshal(m)
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Seal(path); err != nil {
		t.Fatal(err)
	}
	return path
}

// The repository's manifest, sealed, loads its harness, whose driver answers the handshake.
func TestRepoManifestLoadsAndItsDriverAnswersTheHandshake(t *testing.T) {
	reg := Load(repoManifest(t), "")
	// The shipped manifest lists builtin and mcode. mcode's availability depends on whether its
	// core bundle is built (the image builds it; a bare go-test checkout may not have it), so this
	// test checks the always-available bundled engine, builtin.
	var decl contracts.HarnessDeclaration
	found := false
	for _, b := range reg.Available() {
		if b.ID == "builtin" {
			decl, found = b, true
		}
	}
	if !found {
		entries, problems := reg.Entries()
		t.Fatalf("builtin not available; entries %+v; problems %v", entries, problems)
	}
	if len(decl.WorkerArtifactSHA256) != 64 || len(decl.DriverDigest) != 64 {
		t.Fatalf("digests %q %q", decl.WorkerArtifactSHA256, decl.DriverDigest)
	}
	if !decl.IsToolIdempotent("read", nil) || decl.IsToolIdempotent("bash", nil) {
		t.Fatalf("unexpected idempotent tool defaults")
	}
	if !decl.SupportsResumeByCallID || !decl.HarnessHandledCustomToolResults {
		t.Fatalf("the capabilities do not set what the runner and the API decide with: %+v", decl)
	}
	pool := NewDriverPool(reg, HostCallbacks{}, nil)
	defer pool.CloseAll()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	pool.Warmup(ctx)
	builtinUp := false
	for _, b := range reg.Available() {
		if b.ID == "builtin" {
			builtinUp = true
		}
	}
	if !builtinUp {
		entries, _ := reg.Entries()
		t.Fatalf("the builtin handshake failed: %+v", entries)
	}
	dp1, err := pool.Acquire(ctx, decl, "sess_a", false)
	if err != nil {
		t.Fatalf("Acquire 1: %v", err)
	}
	dp2, err := pool.Acquire(ctx, decl, "sess_b", false)
	if err != nil {
		t.Fatalf("Acquire 2: %v", err)
	}
	if dp1 != dp2 || !dp1.IsAlive() {
		t.Fatalf("expected Warmup shared driver process reuse: dp1=%p dp2=%p alive=%v", dp1, dp2, dp1.IsAlive())
	}
}

// node comes from the flag, the environment or PATH, never from a version manager's
// directory under the home of whoever runs the server.
func TestNodeIsNotLookedUpUnderHome(t *testing.T) {
	home := t.TempDir()
	full := filepath.Join(home, ".local/share/fnm/node-versions/v24.0.0/installation/bin/node")
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte("#!/bin/sh\necho 24.0.0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("OAC_NODE_BIN", "")
	if got, err := ResolveNodeBinary(""); err == nil {
		t.Errorf("node found at %s", got)
	}
}

const builtinDir = "../../harnesses/builtin"

// A model config that names no model is an error in the harness; it does not call the
// endpoint with a name of its own.
func TestHarnessRefusesAConfigWithoutAModelName(t *testing.T) {
	dir, err := filepath.Abs(builtinDir)
	if err != nil {
		t.Fatal(err)
	}
	node, err := ResolveNodeBinary("")
	if err != nil {
		t.Fatal(err)
	}
	script := `import { endpointLlm } from ` + strconv.Quote(filepath.Join(dir, "runtime", "llm.mjs")) + `;
try { console.log('model=' + endpointLlm({ baseUrl: 'http://127.0.0.1:1' }).model); } catch (e) { console.log('error=' + e.message); }`
	out, err := exec.Command(node, "--input-type=module", "-e", script).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "error=The model config names no model." {
		t.Fatalf("%v: %s", err, out)
	}
}

// The harness reports what a request used in four counts: input tokens that were neither
// read from a cache nor written to it, output tokens (reasoning included, once), and the
// tokens read from and written to a cache. Each protocol's response says this its own way.
func TestHarnessReadsUsageFromBothProtocols(t *testing.T) {
	dir, err := filepath.Abs(builtinDir)
	if err != nil {
		t.Fatal(err)
	}
	node, err := ResolveNodeBinary("")
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"input_tokens":20,"output_tokens":30,"cache_read_input_tokens":100,"cache_creation_input_tokens":7}`
	for _, tc := range []struct{ name, api, path, body, want string }{
		{
			// The usage chunk follows the last choice and has none of its own. prompt_tokens
			// counts the cached tokens, completion_tokens the reasoning tokens.
			name: "chat completions", api: "openai-completions", path: "/v1/chat/completions",
			body: `data: {"model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"hi"},"finish_reason":null}],"usage":null}

data: {"model":"m","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":null}

data: {"model":"m","choices":[],"usage":{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150,"prompt_tokens_details":{"cached_tokens":100},"completion_tokens_details":{"reasoning_tokens":12}}}

data: [DONE]

`,
			want: `{"input_tokens":20,"output_tokens":30,"cache_read_input_tokens":100,"cache_creation_input_tokens":0}`,
		},
		{
			name: "messages", api: "anthropic-messages", path: "/v1/messages",
			body: `event: message_start
data: {"type":"message_start","message":{"model":"m","usage":{"input_tokens":20,"cache_creation_input_tokens":7,"cache_read_input_tokens":100,"output_tokens":1}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"hi"}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":30}}

`,
			want: want,
		},
		{
			// Some endpoints of this protocol count the input only at the end.
			name: "messages, input counted at the end", api: "anthropic-messages", path: "/v1/messages",
			body: `event: message_start
data: {"type":"message_start","message":{"model":"m","usage":{"input_tokens":0,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":"hi"}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"input_tokens":20,"output_tokens":30,"cache_creation_input_tokens":7,"cache_read_input_tokens":100}}

`,
			want: want,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != tc.path {
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			script := `import { endpointLlm } from ` + strconv.Quote(filepath.Join(dir, "runtime", "llm.mjs")) + `;
const res = await endpointLlm({ baseUrl: ` + strconv.Quote(srv.URL) + `, model: 'm', api: ` + strconv.Quote(tc.api) + ` }).request({ messages: [{ role: 'user', content: 'hi' }] });
console.log(JSON.stringify(res.usage));`
			out, err := exec.Command(node, "--input-type=module", "-e", script).CombinedOutput()
			if got := strings.TrimSpace(string(out)); err != nil || got != tc.want {
				t.Fatalf("usage %s, want %s (%v)", got, tc.want, err)
			}
		})
	}
}

// An image in a user message reaches the model in the way its protocol takes images.
func TestHarnessPassesAUsersImageInBothProtocols(t *testing.T) {
	dir, err := filepath.Abs(builtinDir)
	if err != nil {
		t.Fatal(err)
	}
	node, err := ResolveNodeBinary("")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ api, path, want string }{
		{"openai-completions", "/v1/chat/completions", `[{"type":"text","text":"what is this?"},{"type":"image_url","image_url":{"url":"data:image/png;base64,aGk="}}]`},
		{"anthropic-messages", "/v1/messages", `[{"type":"text","text":"what is this?"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGk="}}]`},
	} {
		t.Run(tc.api, func(t *testing.T) {
			var got string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Messages []struct {
						Content json.RawMessage `json:"content"`
					} `json:"messages"`
				}
				if r.URL.Path == tc.path && json.NewDecoder(r.Body).Decode(&body) == nil && len(body.Messages) > 0 {
					got = string(body.Messages[len(body.Messages)-1].Content)
				}
				w.Header().Set("Content-Type", "text/event-stream")
			}))
			defer srv.Close()
			script := `import { endpointLlm } from ` + strconv.Quote(filepath.Join(dir, "runtime", "llm.mjs")) + `;
await endpointLlm({ baseUrl: ` + strconv.Quote(srv.URL) + `, model: 'm', api: ` + strconv.Quote(tc.api) + ` }).request({ messages: [{ role: 'user', content: [
  { type: 'text', text: 'what is this?' },
  { type: 'image', source: { type: 'base64', media_type: 'image/png', data: 'aGk=' } },
] }] });`
			if out, err := exec.Command(node, "--input-type=module", "-e", script).CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			if got != tc.want {
				t.Errorf("the model was sent %s, want %s", got, tc.want)
			}
		})
	}
}

// A file attached to the session after the sandbox started is in place before the next tool
// call runs, and a file the agent has changed since is not fetched over.
func TestWorkerFetchesAFileAttachedAfterItStarted(t *testing.T) {
	dir, err := filepath.Abs(builtinDir)
	if err != nil {
		t.Fatal(err)
	}
	node, err := ResolveNodeBinary("")
	if err != nil {
		t.Fatal(err)
	}
	script := `import { readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { runSandboxWorker } from ` + strconv.Quote(filepath.Join(dir, "runtime", "worker.mjs")) + `;
const root = ` + strconv.Quote(t.TempDir()) + `;
const path = join(root, 'mnt/session/uploads/om_1/note.txt');
const stop = new AbortController();
const seen = [];
let reads = 0;
await runSandboxWorker({
  filesRoot: root, eventsDir: '', signal: stop.signal, onError: (err) => seen.push('error: ' + err.message),
  ports: {
    work: { heartbeat: async () => ({}), stop: async () => {} },
    resources: {
      resolve: async () => [{ file_id: 'file_1', mount_path: '/mnt/session/uploads/om_1/note.txt', size_bytes: 11 }],
      read: async (id, offset) => ({ data: Buffer.from('hello world').subarray(offset, offset + 4).toString('base64') }),
    },
    sandbox: {
      read: async () => {
        reads += 1;
        if (seen.length === 2) stop.abort();
        return { current: true, open: reads > 2 ? [] : [{ tool_use_id: 'tu_' + reads, name: 'read', input: {} }] };
      },
      submitResult: async (id, res) => { seen.push(res.content[0].text); },
    },
  },
  executor: { execute: async () => {
    const text = readFileSync(path, 'utf8');
    writeFileSync(path, 'changed by the agent');
    return { content: [{ type: 'text', text }] };
  } },
});
console.log(JSON.stringify(seen));`
	out, err := exec.Command(node, "--input-type=module", "-e", script).CombinedOutput()
	if got, want := strings.TrimSpace(string(out)), `["hello world","changed by the agent"]`; err != nil || got != want {
		t.Fatalf("the tool calls read %s, want %s (%v)", got, want, err)
	}
}
