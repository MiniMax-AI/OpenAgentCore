package sandbox

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// The relay server that runs in the sandbox, here as a local process, and the provider's
// side of it: a call to the relay comes out at the control plane with its body and
// credentials, the answer goes back, calls overlap, and one the worker abandons is
// dropped upstream too.
func TestE2BRelayCarriesWorkerCalls(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed")
	}
	abandoned := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch string(body) {
		case "slow":
			time.Sleep(300 * time.Millisecond)
		case "hang":
			<-r.Context().Done()
			close(abandoned)
			return
		case "refuse":
			w.WriteHeader(http.StatusTooManyRequests)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, "%s|%s|%d", r.Header.Get("Authorization"), r.Header.Get("Content-Type"), len(body))
	}))
	defer upstream.Close()

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
	l.Close()
	script := filepath.Join(t.TempDir(), "relay.mjs")
	if err := os.WriteFile(script, []byte(e2bRelayJS), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(node, script, port)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	ready := make(chan struct{})
	go relayCalls(context.Background(), stdout, upstream.URL, func(line []byte) error {
		_, err := stdin.Write(line)
		return err
	}, ready)
	select {
	case <-ready:
	case <-time.After(20 * time.Second):
		t.Fatal("the relay did not start listening")
	}

	call := func(ctx context.Context, body string) (int, string, error) {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://127.0.0.1:"+port+"/rpc", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer wrk")
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out), nil
	}
	ctx := context.Background()
	big := strings.Repeat("x", 3<<20)
	var wg sync.WaitGroup
	for body, want := range map[string]string{"{}": "200 Bearer wrk|application/json|2", "slow": "200 Bearer wrk|application/json|4", big: fmt.Sprintf("200 Bearer wrk|application/json|%d", len(big)), "refuse": "429 Bearer wrk|application/json|6"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, out, err := call(ctx, body)
			if got := fmt.Sprintf("%d %s", code, out); err != nil || got != want {
				t.Errorf("call with %d bytes: got %q, %v; want %q", len(body), got, err, want)
			}
		}()
	}
	wg.Wait()

	short, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, _, err := call(short, "hang"); err == nil {
		t.Fatal("a call that hangs upstream returned")
	}
	select {
	case <-abandoned:
	case <-time.After(10 * time.Second):
		t.Fatal("the call the worker gave up on kept running at the control plane")
	}

	upstream.Close()
	if code, out, err := call(ctx, "{}"); err != nil || code != http.StatusBadGateway || !strings.Contains(out, "control plane unreachable") {
		t.Fatalf("with the control plane down: %d %q %v, want 502", code, out, err)
	}
}
