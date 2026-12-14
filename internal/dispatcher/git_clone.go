package dispatcher

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

var (
	gitCGNATPrefix = netip.MustParsePrefix("100.64.0.0/10")
	gitULAPrefix   = netip.MustParsePrefix("fc00::/7")
)

func checkGitIP(host string, ip net.IP) (netip.Addr, error) {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return netip.Addr{}, fmt.Errorf("invalid IP for git host %q", host)
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() || !addr.IsGlobalUnicast() ||
		gitCGNATPrefix.Contains(addr) || gitULAPrefix.Contains(addr) {
		return netip.Addr{}, fmt.Errorf("git host %q resolves to non-public IP %s", host, addr.String())
	}
	return addr, nil
}

func resolveAllowedGitAddrs(ctx context.Context, host string, allowPrivate bool) ([]string, error) {
	if allowPrivate {
		return nil, nil
	}
	if parsed := net.ParseIP(host); parsed != nil {
		addr, err := checkGitIP(host, parsed)
		if err != nil {
			return nil, err
		}
		return []string{addr.String()}, nil
	}
	addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil, fmt.Errorf("resolve git host %q: %v", host, err)
	}
	out := make([]string, 0, len(addrs))
	for _, a := range addrs {
		addr, err := checkGitIP(host, a.IP)
		if err != nil {
			return nil, err
		}
		out = append(out, addr.String())
	}
	return out, nil
}

func isAllowedGitHost(ctx context.Context, rawURL string, allowPrivate bool) error {
	if allowPrivate {
		return nil
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("invalid git repository URL %q", rawURL)
	}
	_, err = resolveAllowedGitAddrs(ctx, u.Hostname(), false)
	return err
}

func dialSSRFChecked(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	ips, err := resolveAllowedGitAddrs(ctx, host, false)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	var lastErr error
	for _, ip := range ips {
		c, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip, port))
		if err == nil {
			return c, nil
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, lastErr
	}
	return nil, fmt.Errorf("no valid public IP for %q", host)
}

func startSSRFCheckedGitProxy() (string, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	tr := &http.Transport{
		DialContext:           dialSSRFChecked,
		ForceAttemptHTTP2:     false,
		DisableKeepAlives:     true,
		IdleConnTimeout:       5 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodConnect {
				up, err := dialSSRFChecked(r.Context(), "tcp", r.Host)
				if err != nil {
					http.Error(w, err.Error(), http.StatusForbidden)
					return
				}
				hj, ok := w.(http.Hijacker)
				if !ok {
					_ = up.Close()
					http.Error(w, "hijack unsupported", http.StatusInternalServerError)
					return
				}
				clientConn, brw, err := hj.Hijack()
				if err != nil {
					_ = up.Close()
					return
				}
				_, _ = io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n")
				_ = brw.Flush()
				done := make(chan struct{}, 2)
				go func() { _, _ = io.Copy(up, brw); done <- struct{}{} }()
				go func() { _, _ = io.Copy(clientConn, up); done <- struct{}{} }()
				<-done
				_ = up.Close()
				_ = clientConn.Close()
				return
			}
			outReq := r.Clone(r.Context())
			outReq.RequestURI = ""
			outReq.Header.Del("Proxy-Connection")
			resp, err := tr.RoundTrip(outReq)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode >= 300 && resp.StatusCode < 400 {
				http.Error(w, "git HTTP redirect blocked", http.StatusForbidden)
				return
			}
			for k, vals := range resp.Header {
				for _, v := range vals {
					w.Header().Add(k, v)
				}
			}
			w.WriteHeader(resp.StatusCode)
			_, _ = io.Copy(w, resp.Body)
		}),
	}
	go func() { _ = srv.Serve(ln) }()
	cleanup := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		tr.CloseIdleConnections()
		_ = ln.Close()
	}
	return "http://" + ln.Addr().String(), cleanup, nil
}

func isWithinRoot(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolveRepoPathChecked(repoRealDir, startDir, relTarget string, depth int) (string, error) {
	if depth > 16 {
		return "", fmt.Errorf("symlink recursion depth exceeded")
	}
	if filepath.IsAbs(relTarget) {
		return "", fmt.Errorf("disallowed absolute symlink target %q", relTarget)
	}
	cur := startDir
	if !isWithinRoot(repoRealDir, cur) {
		return "", fmt.Errorf("symlink directory %q escapes repository root", cur)
	}
	segs := strings.Split(filepath.ToSlash(relTarget), "/")
	for _, seg := range segs {
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if cur == repoRealDir {
				return "", fmt.Errorf("symlink traversal escapes repository root")
			}
			cur = filepath.Dir(cur)
			if !isWithinRoot(repoRealDir, cur) {
				return "", fmt.Errorf("symlink traversal escapes repository root")
			}
			continue
		}
		next := filepath.Join(cur, seg)
		linfo, err := os.Lstat(next)
		if err != nil {
			if os.IsNotExist(err) {
				cur = next
				continue
			}
			return "", err
		}
		if linfo.Mode()&os.ModeSymlink != 0 {
			nestedTarget, rErr := os.Readlink(next)
			if rErr != nil {
				return "", rErr
			}
			resolvedNested, err := resolveRepoPathChecked(repoRealDir, cur, nestedTarget, depth+1)
			if err != nil {
				return "", err
			}
			resolvedNext, eErr := filepath.EvalSymlinks(next)
			if eErr != nil {
				cur = resolvedNested
				continue
			}
			if !isWithinRoot(repoRealDir, resolvedNext) {
				return "", fmt.Errorf("resolved symlink escapes repository root: %s", resolvedNext)
			}
			cur = resolvedNext
			continue
		}
		cur = next
	}
	if !isWithinRoot(repoRealDir, cur) {
		return "", fmt.Errorf("symlink target escapes repository root: %s", cur)
	}
	return cur, nil
}

func validateRepoSymlink(repoDir, repoRealDir, linkPath, linkTarget, slashRel string) error {
	if filepath.IsAbs(linkTarget) {
		return fmt.Errorf("disallowed absolute symlink in repository: %s -> %s", slashRel, linkTarget)
	}
	cleaned := filepath.Clean(filepath.Join(filepath.Dir(linkPath), linkTarget))
	if !isWithinRoot(repoDir, cleaned) {
		return fmt.Errorf("disallowed symlink escaping repository root: %s -> %s", slashRel, linkTarget)
	}
	parentReal, err := filepath.EvalSymlinks(filepath.Dir(linkPath))
	if err != nil {
		return fmt.Errorf("disallowed symlink parent in repository %s: %w", slashRel, err)
	}
	if !isWithinRoot(repoRealDir, parentReal) {
		return fmt.Errorf("disallowed symlink parent outside repository: %s", slashRel)
	}
	if _, err := resolveRepoPathChecked(repoRealDir, parentReal, linkTarget, 0); err != nil {
		return fmt.Errorf("disallowed symlink chain in repository %s -> %s: %w", slashRel, linkTarget, err)
	}
	if evalTarget, err := filepath.EvalSymlinks(linkPath); err == nil {
		if !isWithinRoot(repoRealDir, evalTarget) {
			return fmt.Errorf("disallowed resolved symlink escaping repository root: %s -> %s", slashRel, evalTarget)
		}
	}
	return nil
}

func writeGitRegularFileToTar(tw *tar.Writer, p, slashRel string, info os.FileInfo) error {
	f, err := os.Open(p)
	if err != nil {
		return err
	}
	defer f.Close()
	hdr := &tar.Header{
		Name:     slashRel,
		Typeflag: tar.TypeReg,
		Mode:     int64(info.Mode().Perm()),
		Size:     info.Size(),
	}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}

func cloneGitRepoToTar(ctx context.Context, repo contracts.SandboxGitRepoMount, allowPrivate bool) ([]byte, error) {
	if err := isAllowedGitHost(ctx, repo.URL, allowPrivate); err != nil {
		return nil, err
	}
	tmpRoot, err := os.MkdirTemp("", "oac-git-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpRoot)

	repoDir := filepath.Join(tmpRoot, "repo")
	env := []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOW_PROTOCOL=http:https",
		"http_proxy=",
		"https_proxy=",
		"HTTP_PROXY=",
		"HTTPS_PROXY=",
		"all_proxy=",
		"ALL_PROXY=",
	}

	if strings.TrimSpace(repo.Token) != "" {
		tokFile := filepath.Join(tmpRoot, "tok")
		if err := os.WriteFile(tokFile, []byte(repo.Token), 0o600); err != nil {
			return nil, err
		}
		askPass := filepath.Join(tmpRoot, "askpass.sh")
		askScript := fmt.Sprintf("#!/bin/sh\ncase \"$1\" in\n  *Username*|*username*) printf 'x-access-token\\n' ;;\n  *) cat '%s' ;;\nesac\n", tokFile)
		if err := os.WriteFile(askPass, []byte(askScript), 0o700); err != nil {
			return nil, err
		}
		env = append(env, "GIT_ASKPASS="+askPass)
	}

	cloneArgs := []string{
		"-c", "protocol.file.allow=never",
		"-c", "protocol.ext.allow=never",
		"-c", "http.followRedirects=false",
		"-c", "credential.helper=",
	}
	if !allowPrivate {
		proxyURL, closeProxy, pErr := startSSRFCheckedGitProxy()
		if pErr != nil {
			return nil, pErr
		}
		defer closeProxy()
		cloneArgs = append(cloneArgs, "-c", "http.proxy="+proxyURL)
	}
	cloneArgs = append(cloneArgs, "clone")
	if repo.Branch != "" {
		cloneArgs = append(cloneArgs, "--branch", repo.Branch)
	}
	cloneArgs = append(cloneArgs, "--", repo.URL, repoDir)

	cmd := exec.CommandContext(ctx, "git", cloneArgs...)
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("git clone %s: %v (%s)", repo.URL, err, strings.TrimSpace(string(out)))
	}

	if repo.CommitSHA != "" {
		coCmd := exec.CommandContext(ctx, "git", "-C", repoDir, "checkout", "--", repo.CommitSHA)
		coCmd.Env = env
		if out, err := coCmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("git checkout %s: %v (%s)", repo.CommitSHA, err, strings.TrimSpace(string(out)))
		}
	}

	if strings.TrimSpace(repo.Token) != "" {
		if cfgBytes, rErr := os.ReadFile(filepath.Join(repoDir, ".git", "config")); rErr == nil {
			if strings.Contains(string(cfgBytes), repo.Token) {
				return nil, fmt.Errorf("security violation: git config unexpectedly retained token")
			}
		}
	}

	repoRealDir, err := filepath.EvalSymlinks(repoDir)
	if err != nil {
		repoRealDir = repoDir
	}

	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	err = filepath.Walk(repoDir, func(p string, info os.FileInfo, wErr error) error {
		if wErr != nil {
			return wErr
		}
		rel, err := filepath.Rel(repoDir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		slashRel := filepath.ToSlash(rel)
		if info.IsDir() {
			return tw.WriteHeader(&tar.Header{
				Name:     slashRel + "/",
				Typeflag: tar.TypeDir,
				Mode:     int64(info.Mode().Perm()),
			})
		}
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if err := validateRepoSymlink(repoDir, repoRealDir, p, linkTarget, slashRel); err != nil {
				return err
			}
			return tw.WriteHeader(&tar.Header{
				Name:     slashRel,
				Typeflag: tar.TypeSymlink,
				Linkname: linkTarget,
				Mode:     0o777,
			})
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return writeGitRegularFileToTar(tw, p, slashRel, info)
	})
	if err != nil {
		_ = tw.Close()
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (d *Dispatcher) stageGitRepos(ctx context.Context, instanceRef string, repos []contracts.SandboxGitRepoMount) error {
	for _, repo := range repos {
		tarBytes, err := cloneGitRepoToTar(ctx, repo, d.cfg.AllowPrivateGitURLs)
		if err != nil {
			return err
		}
		relPath := strings.TrimPrefix(strings.TrimSpace(repo.MountPath), "/workspace/")
		if relPath == "" || strings.HasPrefix(relPath, "/") || strings.Contains(relPath, "..") {
			return fmt.Errorf("invalid git repo mount path %q", repo.MountPath)
		}
		var outBuf bytes.Buffer
		h, err := d.provider.ExecStream(ctx, instanceRef, contracts.ExecStreamSpec{
			Cmd: "sh",
			Args: []string{
				"-eu", "-c",
				`target="$1"; if [ -e "$target/.git" ]; then cat >/dev/null; exit 0; fi; mkdir -p "$target" && tar -xf - -C "$target"`,
				"--", relPath,
			},
			Cwd:   "/workspace",
			StdinData: tarBytes,
		}, &outBuf, &outBuf)
		if err != nil {
			return fmt.Errorf("stage git repo %s: %w", repo.MountPath, err)
		}
		code, waitErr := h.Wait(ctx)
		_ = h.Close()
		if waitErr != nil || code != 0 {
			return fmt.Errorf("stage git repo %s exit=%d err=%v out=%s", repo.MountPath, code, waitErr, strings.TrimSpace(outBuf.String()))
		}
	}
	return nil
}

