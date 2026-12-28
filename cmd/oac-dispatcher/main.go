// Command oac-dispatcher runs the standalone zero-MySQL Sandbox Dispatcher and Reconciler
// for decoupled deployment Modes B, C, and D.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/dispatcher"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
)

func main() {
	log.SetOutput(telemetry.NewScrubbingWriter(os.Stderr))
	rpcURL := flag.String("rpc-url", os.Getenv("OAC_RPC_URL"), "Control Plane JSON-RPC URL (e.g. http://127.0.0.1:8081)")
	internalKey := flag.String("internal-key", envFirst("OAC_EDGE_TOKEN", "OAC_INTERNAL_RPC_KEY"), "internal RPC key or Mode-D oac_edge_* bearer token")
	workerPublicURL := flag.String("worker-public-url", os.Getenv("OAC_WORKER_PUBLIC_URL"), "Control Plane Worker RPC URL reachable from sandboxes (e.g. http://HOST_GATEWAY:8082/rpc)")
	workerPort := flag.Int("worker-port", envInt("OAC_WORKER_PORT", 8082), "Control Plane Worker RPC TCP port")
	stateFile := flag.String("state-file", envOr("OAC_DISPATCHER_STATE_FILE", "./oac-dispatcher-sandboxes.json"), "atomic local JSON file for desired sandbox state")
	metricsAddr := flag.String("metrics-addr", os.Getenv("OAC_METRICS_ADDR"), "optional HTTP listen address exposing /healthz, /readyz, /metrics")
	flag.String("sandbox-provider", os.Getenv("OAC_SANDBOX_PROVIDER"), "sandbox provider: docker | microsandbox | e2b. fake runs commands with no isolation, for tests, and is taken from this flag only")
	msbRuntime := flag.String("msb-runtime", os.Getenv("OAC_MSB_RUNTIME"), "optional directory with bin/msb and lib/libkrunfw.so* to link into -msb-home")
	msbHome := flag.String("msb-home", envFirst("OAC_MSB_HOME", "MSB_HOME"), "optional microsandbox runtime home directory")
	msbImage := flag.String("msb-image", envOr("OAC_MSB_IMAGE", "node:22-bookworm-slim"), "microsandbox OCI image")
	msbProxy := flag.String("msb-proxy", os.Getenv("OAC_MSB_PROXY"), "optional HTTP CONNECT outbound proxy address for microsandbox")
	e2bTemplate := flag.String("e2b-template", os.Getenv("OAC_E2B_TEMPLATE"), "e2b provider: template every sandbox starts from (default: one made of -e2b-image); it needs Node.js, sh and tar. The API key is read from E2B_API_KEY")
	e2bImage := flag.String("e2b-image", envOr("OAC_E2B_IMAGE", "node:22-bookworm-slim"), "e2b provider: public image that this deployment's own template is made of, once, when -e2b-template names none")
	e2bDomain := flag.String("e2b-domain", os.Getenv("E2B_DOMAIN"), "e2b provider: E2B deployment (default e2b.app)")
	e2bAPIURL := flag.String("e2b-api-url", os.Getenv("E2B_API_URL"), "e2b provider: API of another E2B-compatible service (default https://api.<e2b-domain>); E2B_ACCESS_TOKEN, when set, is sent with the key")
	e2bSandboxURL := flag.String("e2b-sandbox-url", os.Getenv("E2B_SANDBOX_URL"), "e2b provider: address of the daemons inside its sandboxes, for a service that routes to them by header (default https://49983-<sandbox>.<e2b-domain>)")
	e2bScope := flag.String("e2b-scope", envOr("OAC_E2B_SCOPE", "default"), "e2b provider: name of this deployment's sandboxes in the E2B account; must differ between deployments that share an account")
	dockerImage := flag.String("docker-image", envOr("OAC_DOCKER_IMAGE", "node:22-bookworm-slim"), "docker provider sandbox image")
	dockerNetwork := flag.String("docker-network", os.Getenv("OAC_DOCKER_NETWORK"), "optional Docker network for sandboxes (default bridge when empty)")
	egressAddr := flag.String("egress-addr", envOr("OAC_EGRESS_ADDR", ":8083"), "docker and e2b providers: listen address of the proxy that puts vault secrets into sandbox requests; it is for sandboxes only (off disables it)")
	egressPublicAddr := flag.String("egress-public-addr", os.Getenv("OAC_EGRESS_PUBLIC_ADDR"), "docker and e2b providers: host:port at which sandboxes reach -egress-addr (docker default: host.docker.internal and its port; e2b has none, and without it E2B sandboxes get no vault secrets)")
	dockerRuntime := flag.String("docker-runtime", os.Getenv("OAC_DOCKER_RUNTIME"), "optional Docker runtime for sandboxes (e.g. runsc)")
	dockerSocket := flag.String("docker-socket", os.Getenv("OAC_DOCKER_SOCKET"), "Docker Engine unix socket (default DOCKER_HOST, then /var/run/docker.sock)")
	dockerScope := flag.String("docker-scope", envOr("OAC_DOCKER_SCOPE", "default"), "name of this deployment's sandboxes on the Docker host; must differ between deployments that share a host")
	sandboxIdle := flag.Duration("sandbox-idle", 0, "stop a sandbox after its session has run no command for this long; /workspace is kept and the next command starts a new sandbox (0 = never)")
	startTimeoutDefault, stErr := dispatcher.ParseStartTimeout(os.Getenv("OAC_SANDBOX_START_TIMEOUT"))
	if stErr != nil {
		log.Fatal(stErr)
	}
	sandboxStartTimeout := flag.Duration("sandbox-start-timeout", startTimeoutDefault, "how long one sandbox start may run before it is given up and retried; a cold start on the e2b provider can take tens of seconds. It shares the roughly two-minute wait for the first tool result with any environment setup, so keep it well under that")
	nodeBin := flag.String("node-bin", os.Getenv("OAC_NODE_BIN"), "optional path to node >=22 binary (for fake sandbox provider)")
	ownerID := flag.String("owner-id", os.Getenv("OAC_DISPATCHER_OWNER_ID"), "optional explicit dispatcher owner ID")
	pollScopeGroup := flag.String("poll-scope-group", os.Getenv("OAC_POLL_SCOPE_GROUP"), "optional group_id scope filter")
	pollScopeEnvType := flag.String("poll-scope-env-type", os.Getenv("OAC_POLL_SCOPE_ENV_TYPE"), "optional environment type filter (cloud|self_hosted)")
	maxSandboxes := flag.Int("max-sandboxes", envInt("OAC_MAX_SANDBOXES", 0), "optional concurrent sandbox limit")
	flag.Parse()

	if strings.TrimSpace(*rpcURL) == "" {
		log.Fatal("-rpc-url or OAC_RPC_URL is required")
	}
	pubURL := strings.TrimSpace(*workerPublicURL)
	if pubURL == "" {
		log.Fatal("-worker-public-url or OAC_WORKER_PUBLIC_URL is required")
	}

	provMode, err := sandboxProviderName(flag.CommandLine)
	if err != nil {
		log.Fatal(err)
	}

	// An E2B sandbox has no route to the control plane; its worker talks to the relay the
	// provider runs beside it, and the provider makes the calls from here.
	workerRPCURL := pubURL
	if provMode == "e2b" {
		workerRPCURL = sandbox.E2BWorkerURL
	}

	tel := telemetry.New(telemetry.ConfigFromEnv("oac-dispatcher"))

	var prov contracts.SandboxProvider
	imageRef := *msbImage
	switch provMode {
	case "fake":
		resolvedNode := strings.TrimSpace(*nodeBin)
		if resolvedNode == "" {
			resolvedNode, _ = exec.LookPath("node")
		}
		fp, err := sandbox.NewFakeSandboxProvider(sandbox.FakeSandboxOptions{NodeBinary: resolvedNode})
		if err != nil {
			log.Fatalf("init fake sandbox provider: %v", err)
		}
		defer fp.Close()
		prov = fp
	case "microsandbox":
		mp, err := sandbox.NewMicroSandboxProvider(sandbox.MicroSandboxConfig{
			MSBHome:           *msbHome,
			RuntimeDir:        *msbRuntime,
			DefaultImage:      *msbImage,
			OutboundProxyAddr: *msbProxy,
		})
		if err != nil {
			log.Fatalf("init microsandbox provider: %v", err)
		}
		prov = mp
	case "docker":
		dockerCfg := sandbox.DockerConfig{
			Socket:       *dockerSocket,
			DefaultImage: *dockerImage,
			Network:      *dockerNetwork,
			Runtime:      *dockerRuntime,
			Scope:        *dockerScope,
		}
		// The proxy that keeps vault secrets out of the sandboxes. If it cannot start,
		// sandboxes without secrets work as before and one with secrets is refused.
		if listen := strings.TrimSpace(*egressAddr); listen != "off" {
			public := strings.TrimSpace(*egressPublicAddr)
			if _, port, err := net.SplitHostPort(listen); public == "" && err == nil {
				// A dispatcher runs on the Docker host, which its containers know by this name.
				public = net.JoinHostPort("host.docker.internal", port)
			}
			eg, stop := serveEgress(listen, public, pubURL, *internalKey, *rpcURL)
			defer stop()
			dockerCfg.Egress = eg
		}
		dp, err := sandbox.NewDockerProvider(dockerCfg)
		if err != nil {
			log.Fatalf("init docker sandbox provider: %v", err)
		}
		prov = dp
		imageRef = *dockerImage
	case "e2b":
		// E2B sandboxes run elsewhere: they reach the proxy only at an address given here.
		var eg *sandbox.Egress
		if listen, public := strings.TrimSpace(*egressAddr), strings.TrimSpace(*egressPublicAddr); listen != "off" && public != "" {
			var stop func()
			eg, stop = serveEgress(listen, public, sandbox.E2BWorkerURL, *internalKey, *rpcURL)
			defer stop()
		} else {
			log.Printf("E2B sandboxes cannot be given vault secrets: OAC_EGRESS_PUBLIC_ADDR (-egress-public-addr) names no address at which they reach the egress proxy")
		}
		ep, err := sandbox.NewE2BProvider(sandbox.E2BConfig{
			Egress:      eg,
			APIKey:      os.Getenv("E2B_API_KEY"),
			AccessToken: os.Getenv("E2B_ACCESS_TOKEN"),
			Template:    strings.TrimSpace(*e2bTemplate),
			Image:       strings.TrimSpace(*e2bImage),
			Domain:      strings.TrimSpace(*e2bDomain),
			APIURL:      strings.TrimSpace(*e2bAPIURL),
			SandboxURL:  strings.TrimSpace(*e2bSandboxURL),
			Scope:       strings.TrimSpace(*e2bScope),
			// The worker's calls come back through this process, so this is the control
			// plane as the dispatcher reaches it.
			ControlPlaneURL: pubURL,
		})
		if err != nil {
			log.Fatalf("init e2b sandbox provider: %v", err)
		}
		prov = ep
		// On E2B the template is the image.
		imageRef = strings.TrimSpace(*e2bTemplate)
	}

	table, err := dispatcher.NewFileSandboxTable(*stateFile, nil)
	if err != nil {
		log.Fatalf("init file sandbox table: %v", err)
	}
	rwq := dispatcher.NewRemoteWorkQueue(*rpcURL, *internalKey, nil)
	scope := contracts.WorkPollScope{
		GroupID:         strings.TrimSpace(*pollScopeGroup),
		EnvironmentType: strings.TrimSpace(*pollScopeEnvType),
	}
	if strings.HasPrefix(strings.TrimSpace(*internalKey), "oac_edge_") && scope.EnvironmentType == "" {
		scope.EnvironmentType = "self_hosted"
	}

	disp := dispatcher.NewWithStateStore(dispatcher.Config{
		WorkerIdleMs:          sandboxIdle.Milliseconds(),
		SandboxStartTimeoutMs: sandboxStartTimeout.Milliseconds(),
		Owner:                 strings.TrimSpace(*ownerID),
		MaxSandboxes:          *maxSandboxes,
		WorkerRPCURL:          workerRPCURL,
		WorkerPort:            *workerPort,
		ImageRef:              imageRef,
		CopyWorkerFile:        provMode == "microsandbox",
		AllowPrivateGitURLs:   strings.EqualFold(os.Getenv("OAC_GIT_ALLOW_PRIVATE_URLS"), "true"),
		ProviderName:          provMode,
		PollScope:             scope,
		Telemetry:             tel,
		RebuildReporter:       rwq.ReportDegradedRebuild,
		MemorySyncer:          rwq,
		WorkerStdout:          os.Stderr,
		WorkerStderr:          os.Stderr,
		OnError:               func(e error) { log.Printf("dispatcher error: %v", e) },
	}, rwq, prov, table)

	var metricsSrv *http.Server
	if mAddr := strings.TrimSpace(*metricsAddr); mAddr != "" {
		metricsSrv = startDispatcherHealthServer(mAddr, tel)
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		if err := disp.Start(runCtx); err != nil {
			log.Printf("dispatcher exited: %v", err)
		}
	}()
	log.Printf("oac-dispatcher started (provider=%s rpc=%s worker_url=%s state=%s scope=%s/%s)",
		provMode, *rpcURL, pubURL, *stateFile, scope.GroupID, scope.EnvironmentType)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	runCancel()
	drainCtx, drainCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer drainCancel()
	select {
	case <-doneCh:
	case <-drainCtx.Done():
	}
	if metricsSrv != nil {
		_ = metricsSrv.Shutdown(drainCtx)
	}
	telCtx, telCancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = tel.Shutdown(telCtx)
	telCancel()
}

// sandboxProviderName is the provider named by -sandbox-provider or OAC_SANDBOX_PROVIDER.
// There is no default: the operator chooses. fake runs every command as a plain process
// of the dispatcher, so it has to be typed as the flag; a value that arrives in the
// environment, as from a copied env file, is refused.
func sandboxProviderName(fs *flag.FlagSet) (string, error) {
	f := fs.Lookup("sandbox-provider")
	name := strings.ToLower(strings.TrimSpace(f.Value.String()))
	typed := false
	fs.Visit(func(set *flag.Flag) { typed = typed || set == f })
	switch name {
	case "docker", "microsandbox", "e2b":
		return name, nil
	case "fake":
		if typed {
			return name, nil
		}
		return "", errors.New("OAC_SANDBOX_PROVIDER=fake is refused: the fake provider runs commands with no isolation. Choose docker, microsandbox or e2b; for a test, pass -sandbox-provider=fake")
	case "":
		return "", errors.New("-sandbox-provider or OAC_SANDBOX_PROVIDER is required: docker, microsandbox or e2b")
	}
	return "", fmt.Errorf("unsupported sandbox provider %q (want docker, microsandbox or e2b)", name)
}

func startDispatcherHealthServer(addr string, tel *telemetry.Telemetry) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		if tel == nil || !tel.MetricsEnabled || tel.Registry == nil {
			http.NotFound(w, r)
			return
		}
		tel.Registry.Handler().ServeHTTP(w, r)
	})
	srv := &http.Server{Addr: addr, Handler: mux}
	go func() {
		log.Printf("oac-dispatcher metrics/health listening on %s", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("metrics serve error: %v", err)
		}
	}()
	return srv
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func envFirst(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func envInt(k string, def int) int {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

// serveEgress starts the proxy that keeps vault secrets out of the sandboxes. If it cannot
// start, sandboxes without secrets work as before and one with secrets is refused.
func serveEgress(listen, public, workerURL, internalKey, rpcURL string) (*sandbox.Egress, func()) {
	eg, stop, err := sandbox.ServeEgress(sandbox.EgressConfig{
		Listen: listen, PublicAddr: public, WorkerURL: workerURL, Seed: []byte(strings.TrimSpace(internalKey)),
		Secrets:       dispatcher.NewRemoteWorkQueue(rpcURL, internalKey, nil),
		AllowPrivate:  strings.EqualFold(os.Getenv("OAC_EGRESS_ALLOW_PRIVATE"), "true"),
		UpstreamProxy: os.Getenv("OAC_EGRESS_UPSTREAM_PROXY"),
	})
	if err != nil {
		log.Printf("the sandbox egress proxy did not start on %s, so sandboxes cannot be given vault secrets: %v", listen, err)
		return nil, func() {}
	}
	log.Printf("sandbox egress proxy on %s, reached by sandboxes at %s", listen, eg.Addr)
	return eg, stop
}
