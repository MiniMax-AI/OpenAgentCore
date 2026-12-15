package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// An E2B sandbox runs in E2B's cloud and has no route to a control plane on a private
// network. Instead of asking for a public address, the worker's calls travel the way the
// provider already reaches the sandbox: a small server inside it prints each request, the
// provider reads the line from the exec stream, makes the call and writes the answer back
// to the server's stdin.

const (
	e2bRelayPort = "49981"
	e2bRelayPath = "/opt/oac/relay.mjs"
	// E2BWorkerURL is the worker RPC URL to give a worker that runs in an E2B sandbox.
	E2BWorkerURL = "http://127.0.0.1:" + e2bRelayPort + "/rpc"
)

const e2bRelayJS = `import http from 'node:http';
import readline from 'node:readline';
const waiting = new Map();
let seq = 0;
const say = (m) => process.stdout.write(JSON.stringify(m) + '\n');
readline.createInterface({ input: process.stdin }).on('line', (line) => {
  let m;
  try { m = JSON.parse(line); } catch { return; }
  const res = waiting.get(m.id);
  if (!res) return;
  waiting.delete(m.id);
  res.writeHead(m.status, { 'content-type': m.type || 'application/json' });
  res.end(Buffer.from(m.body || '', 'base64'));
});
http.createServer((req, res) => {
  const chunks = [];
  req.on('data', (c) => chunks.push(c));
  req.on('end', () => {
    const id = ++seq;
    waiting.set(id, res);
    res.on('close', () => { if (waiting.delete(id)) say({ id, cancel: true }); });
    say({ id, auth: req.headers.authorization || '', type: req.headers['content-type'] || '', body: Buffer.concat(chunks).toString('base64') });
  });
}).listen(Number(process.argv[2]), '127.0.0.1', () => say({ ready: true }));
`

// e2bRelayMsg is one line in either direction. Body travels as base64.
type e2bRelayMsg struct {
	ID     int64  `json:"id,omitempty"`
	Ready  bool   `json:"ready,omitempty"`
	Cancel bool   `json:"cancel,omitempty"`
	Auth   string `json:"auth,omitempty"`
	Type   string `json:"type,omitempty"`
	Status int    `json:"status,omitempty"`
	Body   []byte `json:"body,omitempty"`
}

// relayCalls reads the requests the in-sandbox server prints, makes each call to the
// control plane at upstream, and hands the answer to reply as one line. It returns when
// lines ends. ready is closed once the server listens.
func relayCalls(ctx context.Context, lines io.Reader, upstream string, reply func([]byte) error, ready chan<- struct{}) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu      sync.Mutex
		calls   = map[int64]context.CancelFunc{}
		writeMu sync.Mutex
		client  = &http.Client{}
	)
	br := bufio.NewReaderSize(lines, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		if err != nil {
			return
		}
		var m e2bRelayMsg
		if json.Unmarshal(line, &m) != nil {
			continue
		}
		switch {
		case m.Ready:
			if ready != nil {
				close(ready)
				ready = nil
			}
		case m.Cancel:
			mu.Lock()
			if stop := calls[m.ID]; stop != nil {
				stop()
			}
			mu.Unlock()
		case m.ID != 0:
			callCtx, stop := context.WithCancel(ctx)
			mu.Lock()
			calls[m.ID] = stop
			mu.Unlock()
			go func() {
				defer func() {
					mu.Lock()
					delete(calls, m.ID)
					mu.Unlock()
					stop()
				}()
				out := e2bRelayMsg{ID: m.ID, Status: http.StatusBadGateway, Type: "text/plain"}
				req, err := http.NewRequestWithContext(callCtx, http.MethodPost, upstream, bytes.NewReader(m.Body))
				if err == nil {
					req.Header.Set("Content-Type", m.Type)
					req.Header.Set("Accept", "application/json")
					if m.Auth != "" {
						req.Header.Set("Authorization", m.Auth)
					}
					var resp *http.Response
					if resp, err = client.Do(req); err == nil {
						out.Body, err = io.ReadAll(resp.Body)
						_ = resp.Body.Close()
						out.Status, out.Type = resp.StatusCode, resp.Header.Get("Content-Type")
					}
				}
				if callCtx.Err() != nil {
					return // the worker gave up on this call
				}
				if err != nil {
					out.Status, out.Type, out.Body = http.StatusBadGateway, "text/plain", []byte("control plane unreachable: "+err.Error())
				}
				data, _ := json.Marshal(out)
				writeMu.Lock()
				_ = reply(append(data, '\n'))
				writeMu.Unlock()
			}()
		}
	}
}

// startRelay runs the relay server in the sandbox and serves its calls until the sandbox
// stops or the stream to it ends.
func (p *E2BProvider) startRelay(ctx context.Context, sb e2bSandbox) error {
	pr, pw := io.Pipe()
	var stderr bytes.Buffer
	h, err := p.start(ctx, sb, contracts.ExecStreamSpec{Cmd: "node", Args: []string{e2bRelayPath, e2bRelayPort}, Cwd: "/"}, pw, &stderr, true)
	if err != nil {
		_ = pw.Close()
		return fmt.Errorf("start worker relay: %w", err)
	}
	go func() {
		<-h.done
		_ = pw.Close()
	}()
	ready := make(chan struct{})
	in := e2bInputBody{Process: e2bSelector{Pid: h.pid}}
	go func() {
		relayCalls(context.Background(), pr, p.cfg.ControlPlaneURL, func(line []byte) error {
			for len(line) > 0 {
				n := min(len(line), e2bStdinChunk)
				in.Input.Stdin = line[:n]
				sctx, cancel := context.WithTimeout(context.Background(), time.Minute)
				err := p.rpc(sctx, sb, "SendInput", in, nil)
				cancel()
				if err != nil {
					return err
				}
				line = line[n:]
			}
			return nil
		}, ready)
		_ = pr.Close()
		// Only the stream is dropped here. The sandbox may be paused by now, and a
		// request to its daemon would wake it.
		h.cancel()
		p.relays.CompareAndDelete(sb.ID, h)
	}()
	select {
	case <-ready:
	case <-h.done:
		err = fmt.Errorf("worker relay exited: %s", bytes.TrimSpace(stderr.Bytes()))
	case <-ctx.Done():
		err = ctx.Err()
	case <-time.After(30 * time.Second):
		err = errors.New("worker relay did not start listening")
	}
	if err != nil {
		_ = h.Close()
		return err
	}
	if old, loaded := p.relays.Swap(sb.ID, h); loaded {
		_ = old.(*e2bExecHandle).Close()
	}
	return nil
}

func (p *E2BProvider) stopRelay(id string) {
	if h, ok := p.relays.LoadAndDelete(id); ok {
		_ = h.(*e2bExecHandle).Close()
	}
}
