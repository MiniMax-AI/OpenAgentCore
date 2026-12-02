package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"bufio"
	"io"
	"os/signal"
	"strconv"
	"sync"
	"strings"
	"syscall"
	"time"

	microsandbox "github.com/superradcompany/microsandbox/sdk/go"
)

type probeReport struct {
	RecordedAt   string                 `json:"recorded_at"`
	Image        string                 `json:"image"`
	SDKVersion   string                 `json:"sdk_version"`
	Boot         map[string]any         `json:"boot"`
	StdinSecret  map[string]any         `json:"stdin_secret"`
	VolumePatch  map[string]any         `json:"volume_patch"`
	Network      map[string]any         `json:"network"`
	ProxyNetwork map[string]any         `json:"proxy_network,omitempty"`
}


func parseQName(buf []byte, off int) (string, int, bool) {
	var labels []string
	i := off
	for i < len(buf) {
		l := int(buf[i])
		if l == 0 {
			return strings.ToLower(strings.Join(labels, ".")), i + 1, true
		}
		i++
		if i+l > len(buf) {
			return "", 0, false
		}
		labels = append(labels, string(buf[i:i+l]))
		i += l
	}
	return "", 0, false
}

func startMockDNS(records map[string][4]byte, fallback [4]byte) (string, func()) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		return "", func() {}
	}
	done := make(chan struct{})
	go func() {
		buf := make([]byte, 512)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				select {
				case <-done:
					return
				default:
					continue
				}
			}
			if n < 12 {
				continue
			}
			qname, labelEnd, ok := parseQName(buf[:n], 12)
			qend := labelEnd + 4
			if !ok || qend > n {
				continue
			}
			qtype := uint16(buf[labelEnd])<<8 | uint16(buf[labelEnd+1])
			ip, found := records[qname]
			if !found {
				ip = fallback
			}
			resp := make([]byte, 0, qend+16)
			resp = append(resp, buf[0], buf[1])             // ID
			resp = append(resp, 0x81, 0x80)               // Standard response, NoError
			resp = append(resp, 0x00, 0x01)               // QDCOUNT=1
			if qtype == 1 {                               // A record
				resp = append(resp, 0x00, 0x01)           // ANCOUNT=1
			} else {
				resp = append(resp, 0x00, 0x00)           // ANCOUNT=0
			}
			resp = append(resp, 0x00, 0x00, 0x00, 0x00)   // NSCOUNT=0, ARCOUNT=0
			resp = append(resp, buf[12:qend]...)          // Question section
			if qtype == 1 {
				resp = append(resp,
					0xc0, 0x0c,
					0x00, 0x01, 0x00, 0x01,
					0x00, 0x00, 0x00, 0x3c,
					0x00, 0x04,
					ip[0], ip[1], ip[2], ip[3],
				)
			}
			_, _ = pc.WriteTo(resp, addr)
		}
	}()
	return pc.LocalAddr().String(), func() {
		close(done)
		_ = pc.Close()
	}
}

// startLocalConnectProxy starts a local origin HTTP server plus an HTTP CONNECT
// tunnel proxy returning origin responses for allowed destinations while
// recording every target dialed through the proxy.
func startLocalConnectProxy() (proxyAddr string, seenTargets func() []string, closeFn func()) {
	originLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	originSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("subdomain-allowed-ok"))
	})}
	go func() { _ = originSrv.Serve(originLn) }()

	proxyLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		panic(err)
	}
	var mu sync.Mutex
	var targets []string

	done := make(chan struct{})
	go func() {
		for {
			c, err := proxyLn.Accept()
			if err != nil {
				select {
				case <-done:
					return
				default:
					continue
				}
			}
			go func(client net.Conn) {
				defer client.Close()
				br := bufio.NewReader(client)
				req, err := http.ReadRequest(br)
				if err != nil {
					return
				}
				target := req.Host
				mu.Lock()
				targets = append(targets, req.Method+" "+target)
				mu.Unlock()
				up, err := net.Dial("tcp", originLn.Addr().String())
				if err != nil {
					_, _ = client.Write([]byte("HTTP/1.1 502 Bad Gateway\r\n\r\n"))
					return
				}
				defer up.Close()
				if req.Method == http.MethodConnect {
					_, _ = client.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
					go func() { _, _ = io.Copy(up, br) }()
					_, _ = io.Copy(client, up)
					return
				}
				_ = req.Write(up)
				_, _ = io.Copy(client, up)
			}(c)
		}
	}()

	return proxyLn.Addr().String(), func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := make([]string, len(targets))
		copy(out, targets)
		return out
	}, func() {
		close(done)
		_ = proxyLn.Close()
		_ = originSrv.Close()
		_ = originLn.Close()
	}
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func cleanupSandbox(name string) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if h, err := microsandbox.GetSandbox(ctx, name); err == nil {
		_ = microsandbox.RemoveSandbox(ctx, h.Name())
	} else {
		_ = microsandbox.RemoveSandbox(ctx, name)
	}
}

func stopAndRemove(sb *microsandbox.Sandbox, name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	stopErr := sb.Stop(ctx)
	closeErr := sb.Close()
	rmErr := microsandbox.RemoveSandbox(ctx, name)
	if stopErr != nil {
		return fmt.Errorf("stop: %w", stopErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close: %w", closeErr)
	}
	if rmErr != nil {
		return fmt.Errorf("remove: %w", rmErr)
	}
	return nil
}

func runStreamScript(ctx context.Context, sb *microsandbox.Sandbox, script string, stdinToken string) (string, string, int, error) {
	opts := []microsandbox.ExecOption{}
	if stdinToken != "" {
		opts = append(opts, microsandbox.WithExecStdinPipe())
	}
	h, err := sb.ExecStream(ctx, "node", []string{"-e", script}, opts...)
	if err != nil {
		return "", "", -1, err
	}
	defer h.Close()

	if stdinToken != "" {
		sink := h.TakeStdin()
		if sink == nil {
			return "", "", -1, fmt.Errorf("TakeStdin returned nil despite WithExecStdinPipe")
		}
		if _, err := sink.Write([]byte(stdinToken)); err != nil {
			_ = sink.Close()
			return "", "", -1, fmt.Errorf("stdin write: %w", err)
		}
		if err := sink.Close(); err != nil {
			return "", "", -1, fmt.Errorf("stdin close: %w", err)
		}
	}

	out, err := h.Collect(ctx)
	if err != nil {
		return "", "", -1, err
	}
	return out.Stdout(), out.Stderr(), out.ExitCode(), nil
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	image := os.Getenv("MSB_PROBE_IMAGE")
	if image == "" {
		image = "node:22-bookworm-slim"
	}

	// Ensure runtime resolves from MSB_HOME without downloading.
	rt, err := microsandbox.ResolveRuntime(microsandbox.RuntimeConfig{Home: os.Getenv("MSB_HOME")})
	if err != nil {
		// Fall back to explicit paths inside isolated MSB_HOME.
		msbHome := os.Getenv("MSB_HOME")
		rt, err = microsandbox.ResolveRuntime(microsandbox.RuntimeConfig{
			Home:          msbHome,
			MSBPath:       msbHome + "/bin/msb",
			LibkrunfwPath: msbHome + "/lib/libkrunfw.so.5.6.1",
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "ResolveRuntime failed: %v\n", err)
			os.Exit(1)
		}
	}

	suffix := fmt.Sprintf("%d-%s", time.Now().Unix(), randomHex(3))
	report := probeReport{
		RecordedAt: time.Now().UTC().Format(time.RFC3339),
		Image:      image,
		SDKVersion: microsandbox.SDKVersion(),
		Boot: map[string]any{
			"msb_path":       rt.MSBPath,
			"libkrunfw_path": rt.LibkrunfwPath,
			"origin":         string(rt.Origin),
		},
	}

	// -------------------------------------------------------------------------
	// 1 + 2. Boot VM from local OCI image + ExecStream + WithExecStdinPipe secret
	// -------------------------------------------------------------------------
	sbBootName := "g0-boot-" + suffix
	t0 := time.Now()
	sbBoot, err := microsandbox.CreateSandbox(ctx, sbBootName,
		microsandbox.WithImage(image),
		microsandbox.WithMemory(1024),
		microsandbox.WithCPUs(1),
		microsandbox.WithReplace(),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "CreateSandbox(%s): %v\n", sbBootName, err)
		os.Exit(1)
	}
	bootCleaned := false
	defer func() {
		if !bootCleaned {
			_ = stopAndRemove(sbBoot, sbBootName)
		}
	}()
	bootMs := time.Since(t0).Milliseconds()

	bootOut, err := sbBoot.Shell(ctx, "node --version && uname -r")
	if err != nil {
		fmt.Fprintf(os.Stderr, "boot shell failed: %v\n", err)
		os.Exit(1)
	}
	report.Boot["boot_ms"] = bootMs
	report.Boot["node_uname"] = strings.TrimSpace(bootOut.Stdout())

	secretToken := "sbx_tok_" + randomHex(24)
	tokHashBytes := sha256.Sum256([]byte(secretToken))
	expectedSHA256 := hex.EncodeToString(tokHashBytes[:])

	secretScript := `
const fs = require('node:fs');
const crypto = require('node:crypto');
const { execFileSync } = require('node:child_process');
let chunks = [];
process.stdin.on('data', (c) => chunks.push(c));
process.stdin.on('end', () => {
  const tok = Buffer.concat(chunks).toString('utf8');
  process.stdin.destroy();
  const sha = crypto.createHash('sha256').update(tok).digest('hex');
  const child = execFileSync(process.execPath, ['-e',
    'const fs = require("node:fs");' +
    'const ppid = process.ppid;' +
    'const surfaces = {' +
    '  self_env: JSON.stringify(process.env),' +
    '  self_environ: fs.readFileSync("/proc/self/environ", "utf8"),' +
    '  self_cmdline: fs.readFileSync("/proc/self/cmdline", "utf8"),' +
    '  parent_environ: fs.readFileSync("/proc/" + ppid + "/environ", "utf8"),' +
    '  parent_cmdline: fs.readFileSync("/proc/" + ppid + "/cmdline", "utf8")' +
    '};' +
    'console.log(JSON.stringify(surfaces));'
  ], { env: { PATH: process.env.PATH, TEST_CHILD: '1' }, stdio: ['ignore', 'pipe', 'pipe'], encoding: 'utf8' });
  const surfaces = JSON.parse(child);
  const leaks = [];
  for (const [k, v] of Object.entries(surfaces)) {
    if (v.includes(tok)) leaks.push(k);
  }
  console.log(JSON.stringify({ len: tok.length, sha256: sha, leaks, surfaceKeys: Object.keys(surfaces) }));
});
`
	stdout, stderr, exitCode, err := runStreamScript(ctx, sbBoot, secretScript, secretToken)
	if err != nil || exitCode != 0 {
		fmt.Fprintf(os.Stderr, "secret stream probe failed (exit=%d err=%v): %s\n", exitCode, err, stderr)
		os.Exit(1)
	}
	var secretRes map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &secretRes); err != nil {
		fmt.Fprintf(os.Stderr, "parse secret probe JSON %q: %v\n", stdout, err)
		os.Exit(1)
	}
	if secretRes["sha256"] != expectedSHA256 {
		fmt.Fprintf(os.Stderr, "secret sha256 mismatch: got %v want %s\n", secretRes["sha256"], expectedSHA256)
		os.Exit(1)
	}
	if leaks, _ := secretRes["leaks"].([]any); len(leaks) != 0 {
		fmt.Fprintf(os.Stderr, "secret leaked into %v\n", leaks)
		os.Exit(1)
	}
	report.StdinSecret = map[string]any{
		"len":          secretRes["len"],
		"sha256_match": true,
		"leaks":        secretRes["leaks"],
		"surfaces":     secretRes["surfaceKeys"],
	}

	if err := stopAndRemove(sbBoot, sbBootName); err != nil {
		fmt.Fprintf(os.Stderr, "stop boot sandbox: %v\n", err)
		os.Exit(1)
	}
	bootCleaned = true

	// -------------------------------------------------------------------------
	// 3. Persistent /workspace volume + Patch.Mkdir/Symlink across generations
	//    + Err/rejection on Remove while volume is in use
	// -------------------------------------------------------------------------
	volName := "g0-vol-" + suffix
	vol, err := microsandbox.CreateVolume(ctx, volName, microsandbox.WithVolumeQuota(256))
	if err != nil {
		fmt.Fprintf(os.Stderr, "CreateVolume(%s): %v\n", volName, err)
		os.Exit(1)
	}
	volCleaned := false
	defer func() {
		if !volCleaned {
			_ = microsandbox.RemoveVolume(context.Background(), volName)
		}
	}()

	dirMode := uint32(0o755)
	patches := []microsandbox.PatchConfig{
		microsandbox.Patch.Mkdir("/mnt/session", microsandbox.PatchOptions{Mode: &dirMode}),
		microsandbox.Patch.Symlink("/workspace/.home", "/root", microsandbox.PatchOptions{Replace: true}),
		microsandbox.Patch.Symlink("/workspace/.ma/events/sesn_g0", "/mnt/session/events", microsandbox.PatchOptions{Replace: true}),
	}
	mounts := map[string]microsandbox.MountConfig{
		"/workspace": microsandbox.Mount.Named(volName, microsandbox.MountOptions{}),
	}

	gen1Name := "g0-gen1-" + suffix
	gen1, err := microsandbox.CreateSandbox(ctx, gen1Name,
		microsandbox.WithImage(image),
		microsandbox.WithMemory(1024),
		microsandbox.WithCPUs(1),
		microsandbox.WithMounts(mounts),
		microsandbox.WithPatches(patches...),
		microsandbox.WithReplace(),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "CreateSandbox(%s): %v\n", gen1Name, err)
		os.Exit(1)
	}
	gen1Cleaned := false
	defer func() {
		if !gen1Cleaned {
			_ = stopAndRemove(gen1, gen1Name)
		}
	}()

	gen1SetupCmd := strings.Join([]string{
		"set -eu",
		"mkdir -p /workspace/.home /workspace/.tmp /workspace/.ma/events/sesn_g0",
		"echo 'proj-v1' > /workspace/project.txt",
		"echo 'home-marker' > /root/.profile_marker",
		"echo 'tmp-marker' > /workspace/.tmp/scratch.txt",
		"echo 'c5_0' > /mnt/session/events/main.cursor",
		"echo 'ephemeral-rootfs' > /tmp/ephemeral_outside_vol.txt",
		"echo \"root_target=$(readlink /root) events_target=$(readlink /mnt/session/events) mnt_mode=$(stat -c %a /mnt/session)\"",
	}, " && ")
	gen1Out, err := gen1.Shell(ctx, gen1SetupCmd)
	if err != nil || gen1Out.ExitCode() != 0 {
		fmt.Fprintf(os.Stderr, "gen1 setup failed (exit=%d err=%v): %s %s\n", gen1Out.ExitCode(), err, gen1Out.Stdout(), gen1Out.Stderr())
		os.Exit(1)
	}

	// Verify volume cannot be removed while gen1 VM holds it.
	inUseErr := vol.Remove(ctx)
	if inUseErr == nil {
		fmt.Fprintf(os.Stderr, "expected RemoveVolume to fail while VM %s is running\n", gen1Name)
		os.Exit(1)
	}
	var msbErr *microsandbox.Error
	inUseKind := "unknown"
	if errors.As(inUseErr, &msbErr) {
		inUseKind = msbErr.Kind.String()
	}

	if err := stopAndRemove(gen1, gen1Name); err != nil {
		fmt.Fprintf(os.Stderr, "stop gen1: %v\n", err)
		os.Exit(1)
	}
	gen1Cleaned = true

	// Gen 2 attaches same persistent volume + patches.
	gen2Name := "g0-gen2-" + suffix
	gen2, err := microsandbox.CreateSandbox(ctx, gen2Name,
		microsandbox.WithImage(image),
		microsandbox.WithMemory(1024),
		microsandbox.WithCPUs(1),
		microsandbox.WithMounts(mounts),
		microsandbox.WithPatches(patches...),
		microsandbox.WithReplace(),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "CreateSandbox(%s): %v\n", gen2Name, err)
		os.Exit(1)
	}
	gen2Cleaned := false
	defer func() {
		if !gen2Cleaned {
			_ = stopAndRemove(gen2, gen2Name)
		}
	}()

	gen2VerifyCmd := `node -e '
const fs = require("node:fs");
console.log(JSON.stringify({
  root_link: fs.readlinkSync("/root"),
  events_link: fs.readlinkSync("/mnt/session/events"),
  project: fs.readFileSync("/workspace/project.txt", "utf8").trim(),
  home_marker: fs.readFileSync("/root/.profile_marker", "utf8").trim(),
  tmp_marker: fs.readFileSync("/workspace/.tmp/scratch.txt", "utf8").trim(),
  cursor: fs.readFileSync("/mnt/session/events/main.cursor", "utf8").trim(),
  ephemeral_exists: fs.existsSync("/tmp/ephemeral_outside_vol.txt"),
}));
'`
	gen2Out, err := gen2.Shell(ctx, gen2VerifyCmd)
	if err != nil || gen2Out.ExitCode() != 0 {
		fmt.Fprintf(os.Stderr, "gen2 verify failed: err=%v stdout=%s stderr=%s\n", err, gen2Out.Stdout(), gen2Out.Stderr())
		os.Exit(1)
	}
	var gen2Res map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(gen2Out.Stdout())), &gen2Res); err != nil {
		fmt.Fprintf(os.Stderr, "parse gen2 JSON %q: %v\n", gen2Out.Stdout(), err)
		os.Exit(1)
	}
	if gen2Res["root_link"] != "/workspace/.home" ||
		gen2Res["events_link"] != "/workspace/.ma/events/sesn_g0" ||
		gen2Res["project"] != "proj-v1" ||
		gen2Res["home_marker"] != "home-marker" ||
		gen2Res["tmp_marker"] != "tmp-marker" ||
		gen2Res["cursor"] != "c5_0" ||
		gen2Res["ephemeral_exists"] != false {
		fmt.Fprintf(os.Stderr, "gen2 persistence/reset assertion failed: %+v\n", gen2Res)
		os.Exit(1)
	}

	if err := stopAndRemove(gen2, gen2Name); err != nil {
		fmt.Fprintf(os.Stderr, "stop gen2: %v\n", err)
		os.Exit(1)
	}
	gen2Cleaned = true

	if err := vol.Remove(ctx); err != nil {
		fmt.Fprintf(os.Stderr, "RemoveVolume after gen2 stop failed: %v\n", err)
		os.Exit(1)
	}
	volCleaned = true

	report.VolumePatch = map[string]any{
		"volume_name":            volName,
		"gen1_setup":             strings.TrimSpace(gen1Out.Stdout()),
		"remove_while_in_use":    map[string]any{"rejected": true, "kind": inUseKind, "error": inUseErr.Error()},
		"gen2_verified":          gen2Res,
		"removed_after_vm_stop":  true,
	}

	// -------------------------------------------------------------------------
	// 4. Network isolation: DefaultIngress/Egress=Deny + Worker port allowed
	//    via Destination="host" + internal admin port blocked + limited egress
	// -------------------------------------------------------------------------
	workerLn, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen worker: %v\n", err)
		os.Exit(1)
	}
	defer workerLn.Close()
	workerPort := workerLn.Addr().(*net.TCPAddr).Port
	workerSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("worker-ok"))
	})}
	go func() { _ = workerSrv.Serve(workerLn) }()
	defer workerSrv.Close()

	adminLn, err := net.Listen("tcp", "0.0.0.0:0")
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen admin: %v\n", err)
		os.Exit(1)
	}
	defer adminLn.Close()
	adminPort := adminLn.Addr().(*net.TCPAddr).Port
	adminSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("admin-secret"))
	})}
	go func() { _ = adminSrv.Serve(adminLn) }()
	defer adminSrv.Close()

	dnsAddr, closeDNS := startMockDNS(map[string][4]byte{
		"example.com":     {93, 184, 216, 34},
		"api.example.com": {93, 184, 216, 35},
		"notallowed.org":  {93, 184, 216, 36},
	}, [4]byte{93, 184, 216, 37})
	defer closeDNS()
	localProxyAddr, seenProxyTargets, closeLocalProxy := startLocalConnectProxy()
	_, localProxyPort, _ := net.SplitHostPort(localProxyAddr)
	defer closeLocalProxy()

	rebindProt := false
	netCfg := &microsandbox.NetworkConfig{
		DefaultIngress: microsandbox.PolicyActionDeny,
		DefaultEgress:  microsandbox.PolicyActionDeny,
		DNS: &microsandbox.DNSConfig{
			RebindProtection: &rebindProt,
			Nameservers:      []string{dnsAddr},
		},
		Rules: []microsandbox.PolicyRule{
			microsandbox.Rule.AllowDNS(),
			{
				Action:      microsandbox.PolicyActionAllow,
				Direction:   microsandbox.PolicyDirectionEgress,
				Destination: "host",
				Protocol:    microsandbox.PolicyProtocolTCP,
				Port:        strconv.Itoa(workerPort),
			},
			{Action: microsandbox.PolicyActionDeny, Direction: microsandbox.PolicyDirectionEgress, Destination: "loopback"},
			{Action: microsandbox.PolicyActionDeny, Direction: microsandbox.PolicyDirectionEgress, Destination: "link-local"},
			{Action: microsandbox.PolicyActionDeny, Direction: microsandbox.PolicyDirectionEgress, Destination: "metadata"},
			{Action: microsandbox.PolicyActionDeny, Direction: microsandbox.PolicyDirectionEgress, Destination: "private"},
			{Action: microsandbox.PolicyActionDeny, Direction: microsandbox.PolicyDirectionEgress, Destination: "host"},
			{
				Action:      microsandbox.PolicyActionAllow,
				Direction:   microsandbox.PolicyDirectionEgress,
				Destination: "subdomain=example.com",
				Protocols:   []microsandbox.PolicyProtocol{microsandbox.PolicyProtocolTCP},
				Ports:       []string{"80", "443"},
			},
		},
	}

	sbNetName := "g0-net-" + suffix
	sbNet, err := microsandbox.CreateSandbox(ctx, sbNetName,
		microsandbox.WithImage(image),
		microsandbox.WithMemory(1024),
		microsandbox.WithCPUs(1),
		microsandbox.WithNetwork(netCfg),
		microsandbox.WithProxy(microsandbox.HTTPConnectProxy(localProxyAddr)),
		microsandbox.WithReplace(),
	)
	if err != nil {
		fmt.Fprintf(os.Stderr, "CreateSandbox(%s): %v\n", sbNetName, err)
		os.Exit(1)
	}
	netCleaned := false
	defer func() {
		if !netCleaned {
			_ = stopAndRemove(sbNet, sbNetName)
		}
	}()

	netScript := fmt.Sprintf(`
const fs = require('node:fs');
const net = require('node:net');
const http = require('node:http');

function defaultGatewayIP() {
  const rows = fs.readFileSync('/proc/net/route', 'utf8').trim().split('\n').slice(1);
  for (const row of rows) {
    const cols = row.trim().split(/\s+/);
    if (cols[1] === '00000000') {
      const hex = cols[2];
      const bytes = [6,4,2,0].map((i) => parseInt(hex.slice(i, i + 2), 16));
      return bytes.join('.');
    }
  }
  return '127.0.0.1';
}

function httpCheck(url) {
  return new Promise((resolve) => {
    const req = http.get(url, { timeout: 1500 }, (res) => {
      let body = '';
      res.on('data', (c) => body += c);
      res.on('end', () => resolve({ ok: true, status: res.statusCode, body }));
    });
    req.on('timeout', () => { req.destroy(new Error('timeout')); });
    req.on('error', (err) => resolve({ ok: false, error: err.message }));
  });
}

function tcpCheck(host, port) {
  return new Promise((resolve) => {
    const sock = net.createConnection({ host, port, timeout: 1200 }, () => {
      sock.destroy();
      resolve({ connected: true });
    });
    sock.on('timeout', () => { sock.destroy(); resolve({ connected: false, reason: 'timeout' }); });
    sock.on('error', (err) => resolve({ connected: false, reason: err.code || err.message }));
  });
}

(async () => {
  const gw = defaultGatewayIP();
  const workerRes = await httpCheck('http://' + gw + ':%d/rpc');
  const adminRes = await tcpCheck(gw, %d);
  const mysqlRes = await tcpCheck(gw, 33306);
  const blockedRawTcp = await tcpCheck('1.1.1.1', 8080);
  const blockedPublicTcp80 = await tcpCheck('1.1.1.1', 80);
  const blockedPublicHttp = await httpCheck('http://1.1.1.1/');
  const blockedApexHttp = await httpCheck('http://example.com/');
  const allowedSubdomainHttp = await httpCheck('http://api.example.com/');
  const blockedDomainHttp = await httpCheck('http://notallowed.org/');
  const metadataRes = await tcpCheck('169.254.169.254', 80);
  const directProxyPortRes = await tcpCheck(gw, %s);
  console.log(JSON.stringify({ gateway: gw, worker: workerRes, admin: adminRes, mysql: mysqlRes, blockedRawTcp, blockedPublicTcp80, blockedPublicHttp, blockedApexHttp, allowedSubdomainHttp, blockedDomainHttp, metadataRes, directProxyPortRes }));
})();
`, workerPort, adminPort, localProxyPort)

	netStdout, netStderr, netExit, err := runStreamScript(ctx, sbNet, netScript, "")
	if err != nil || netExit != 0 {
		fmt.Fprintf(os.Stderr, "network probe failed (exit=%d err=%v): %s\n", netExit, err, netStderr)
		os.Exit(1)
	}
	var netRes map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(netStdout)), &netRes); err != nil {
		fmt.Fprintf(os.Stderr, "parse net probe JSON %q: %v\n", netStdout, err)
		os.Exit(1)
	}
	workerMap, _ := netRes["worker"].(map[string]any)
	adminMap, _ := netRes["admin"].(map[string]any)
	mysqlMap, _ := netRes["mysql"].(map[string]any)
	fmt.Fprintf(os.Stderr, "netRes=%s\n", strings.TrimSpace(netStdout))
	rawTCPMap, _ := netRes["blockedRawTcp"].(map[string]any)
	if rawTCPMap["connected"] != false {
		fmt.Fprintf(os.Stderr, "expected non-HTTP raw TCP 1.1.1.1:8080 to be blocked, got %v\n", rawTCPMap)
		os.Exit(1)
	}
	apexMap, _ := netRes["blockedApexHttp"].(map[string]any)
	apexStatus, _ := apexMap["status"].(float64)
	if apexMap["ok"] != true || apexStatus != 403 {
		fmt.Fprintf(os.Stderr, "expected apex example.com under subdomain=example.com to return 403 network_policy_denied, got %v\n", apexMap)
		os.Exit(1)
	}
	metaMap, _ := netRes["metadataRes"].(map[string]any)
	if metaMap["connected"] != false {
		fmt.Fprintf(os.Stderr, "expected 169.254.169.254:80 metadata to be blocked in sbNet, got %v\n", metaMap)
		os.Exit(1)
	}
	directProxyMap, _ := netRes["directProxyPortRes"].(map[string]any)
	if directProxyMap["connected"] != false {
		fmt.Fprintf(os.Stderr, "expected direct localProxyPort on host to be blocked from guest in sbNet, got %v\n", directProxyMap)
		os.Exit(1)
	}
	domMap, _ := netRes["blockedDomainHttp"].(map[string]any)
	domStatus, _ := domMap["status"].(float64)
	if domMap["ok"] != true || domStatus != 403 {
		fmt.Fprintf(os.Stderr, "expected unallowed domain notallowed.org to return 403 network_policy_denied, got %v\n", domMap)
		os.Exit(1)
	}
	subMap, _ := netRes["allowedSubdomainHttp"].(map[string]any)
	subStatus, _ := subMap["status"].(float64)
	subBody, _ := subMap["body"].(string)
	if subMap["ok"] != true || subStatus != 200 || subBody != "subdomain-allowed-ok" {
		fmt.Fprintf(os.Stderr, "expected subdomain api.example.com to return 200 subdomain-allowed-ok via WithProxy, got %v\n", subMap)
		os.Exit(1)
	}
	proxySeen := seenProxyTargets()
	for _, tgt := range proxySeen {
		if strings.Contains(tgt, "notallowed") || strings.Contains(tgt, "93.184.216.34") || strings.Contains(tgt, "93.184.216.36") || strings.Contains(tgt, "1.1.1.1") {
			fmt.Fprintf(os.Stderr, "blocked target bypassed NetworkConfig into OutboundProxy: %s\n", tgt)
			os.Exit(1)
		}
	}
	netRes["proxy_seen_targets"] = proxySeen
	blockedPubMap, _ := netRes["blockedPublicHttp"].(map[string]any)

	if workerMap["ok"] != true || workerMap["body"] != "worker-ok" {
		fmt.Fprintf(os.Stderr, "expected worker port via host destination to succeed, got %v\n", workerMap)
		os.Exit(1)
	}
	if adminMap["connected"] != false {
		fmt.Fprintf(os.Stderr, "expected internal admin port to be blocked, got %v\n", adminMap)
		os.Exit(1)
	}
	if mysqlMap["connected"] != false {
		fmt.Fprintf(os.Stderr, "expected host 33306 port to be blocked, got %v\n", mysqlMap)
		os.Exit(1)
	}
	statusCode, _ := blockedPubMap["status"].(float64)
	if blockedPubMap["ok"] == true && statusCode != 403 {
		fmt.Fprintf(os.Stderr, "expected unallowed public HTTP to be blocked (error or 403), got %v\n", blockedPubMap)
		os.Exit(1)
	}
	report.Network = map[string]any{
		"worker_port": workerPort,
		"admin_port":  adminPort,
		"result":      netRes,
	}

	if err := stopAndRemove(sbNet, sbNetName); err != nil {
		fmt.Fprintf(os.Stderr, "stop net sandbox: %v\n", err)
		os.Exit(1)
	}
	netCleaned = true

	// Optional proxy.env host-proxy egress verification: confirm allowing the
	// configured host proxy port before Deny host permits controlled outbound.
	if proxyRaw := os.Getenv("HTTPS_PROXY"); proxyRaw != "" {
		if u, err := url.Parse(proxyRaw); err == nil && u.Host != "" {
			proxyPort := u.Port()
			proxyHostAddr := u.Host
			proxyRuleCfg := &microsandbox.NetworkConfig{
				DefaultIngress: microsandbox.PolicyActionDeny,
				DefaultEgress:  microsandbox.PolicyActionDeny,
				Rules: []microsandbox.PolicyRule{
					microsandbox.Rule.AllowDNS(),
					{Action: microsandbox.PolicyActionDeny, Direction: microsandbox.PolicyDirectionEgress, Destination: "loopback"},
					{Action: microsandbox.PolicyActionDeny, Direction: microsandbox.PolicyDirectionEgress, Destination: "link-local"},
					{Action: microsandbox.PolicyActionDeny, Direction: microsandbox.PolicyDirectionEgress, Destination: "metadata"},
					{Action: microsandbox.PolicyActionDeny, Direction: microsandbox.PolicyDirectionEgress, Destination: "private"},
					{Action: microsandbox.PolicyActionDeny, Direction: microsandbox.PolicyDirectionEgress, Destination: "host"},
				},
			}
			sbProxyName := "g0-proxy-" + suffix
			sbProxy, err := microsandbox.CreateSandbox(ctx, sbProxyName,
				microsandbox.WithImage(image),
				microsandbox.WithMemory(512),
				microsandbox.WithCPUs(1),
				microsandbox.WithNetwork(proxyRuleCfg),
				microsandbox.WithProxy(microsandbox.HTTPConnectProxy(proxyHostAddr)),
				microsandbox.WithReplace(),
			)
			if err != nil {
				fmt.Fprintf(os.Stderr, "CreateSandbox(%s): %v\n", sbProxyName, err)
				os.Exit(1)
			}
			proxyCleaned := false
			defer func() {
				if !proxyCleaned {
					_ = stopAndRemove(sbProxy, sbProxyName)
				}
			}()
			gwStr, _ := netRes["gateway"].(string)
			proxyScript := fmt.Sprintf(`
const net = require('node:net');
const http = require('node:http');
function tcp(host, port) {
  return new Promise((resolve) => {
    const sock = net.createConnection({ host, port, timeout: 1200 }, () => { sock.destroy(); resolve({ connected: true }); });
    sock.on('timeout', () => { sock.destroy(); resolve({ connected: false, reason: 'timeout' }); });
    sock.on('error', (e) => resolve({ connected: false, reason: e.code || e.message }));
  });
}
function httpGet(url) {
  return new Promise((resolve) => {
    const req = http.get(url, { timeout: 1500 }, (res) => {
      let body = '';
      res.on('data', (c) => body += c);
      res.on('end', () => resolve({ ok: true, status: res.statusCode, body }));
    });
    req.on('timeout', () => { req.destroy(new Error('timeout')); });
    req.on('error', (e) => resolve({ ok: false, error: e.message }));
  });
}
(async () => {
  const guestProxyPort = await tcp(%q, Number(%q));
  const adminRes = await tcp(%q, %d);
  const metaRes = await tcp('169.254.169.254', 80);
  const publicDenyRes = await httpGet('http://1.1.1.1/');
  if (guestProxyPort.connected || adminRes.connected || metaRes.connected || !publicDenyRes.ok || publicDenyRes.status !== 403) {
    console.log(JSON.stringify({ ok: false, guestProxyPort, adminRes, metaRes, publicDenyRes }));
    process.exit(1);
  }
  console.log(JSON.stringify({ ok: true, guestProxyPort, adminRes, metaRes, publicDenyRes }));
})();
`, gwStr, proxyPort, gwStr, adminPort)
			pStdout, pStderr, pExit, err := runStreamScript(ctx, sbProxy, proxyScript, "")
			if err != nil || pExit != 0 || !strings.Contains(pStdout, `"ok":true`) {
				fmt.Fprintf(os.Stderr, "proxy isolation probe failed (exit=%d err=%v): stdout=%s stderr=%s\n", pExit, err, pStdout, pStderr)
				os.Exit(1)
			}
			report.ProxyNetwork = map[string]any{
				"proxy_port":          proxyPort,
				"isolated_with_proxy": true,
				"stdout":              strings.TrimSpace(pStdout),
			}
			_ = stopAndRemove(sbProxy, sbProxyName)
			proxyCleaned = true
		}
	}

	cleanupSandbox(sbBootName)
	cleanupSandbox(gen1Name)
	cleanupSandbox(gen2Name)
	cleanupSandbox(sbNetName)

	data, err := json.MarshalIndent(report, "", "  ")
	if err != nil {
		fmt.Fprintf(os.Stderr, "marshal report: %v\n", err)
		os.Exit(1)
	}
	if err := os.WriteFile("report.json", append(data, '\n'), 0o644); err != nil {
		fmt.Fprintf(os.Stderr, "write report.json: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("PROBE_B_OK: boot=%dms stdin_sha256_match=true volume_gen2_persisted=true network_isolated=true\n", bootMs)
}
