// Command oac-server starts the OpenAgentCore HTTP/SSE Control Plane, Internal RPC,
// dedicated Sandbox Worker RPC listener, stateless Runner, and optional Mode-A Dispatcher.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/MiniMax-AI/OpenAgentCore/internal/api"
	"github.com/MiniMax-AI/OpenAgentCore/internal/automation"
	"github.com/MiniMax-AI/OpenAgentCore/internal/config"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/dispatcher"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/modelinfo"
	"github.com/MiniMax-AI/OpenAgentCore/internal/policy"
	"github.com/MiniMax-AI/OpenAgentCore/internal/runner"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
	"github.com/MiniMax-AI/OpenAgentCore/internal/webhooks"
)

func main() {
	log.SetOutput(telemetry.NewScrubbingWriter(os.Stderr))
	addr := flag.String("addr", ":8080", "public HTTP/SSE listen address")
	rpcAddr := flag.String("rpc-addr", "127.0.0.1:8081", "internal control RPC listen address")
	workerAddr := flag.String("worker-addr", "127.0.0.1:8082", "dedicated sandbox worker RPC listen address")
	workerPublicURL := flag.String("worker-public-url", "", "worker RPC URL passed to sandbox workers (defaults to http://<worker-addr>/rpc)")
	dsn := flag.String("dsn", os.Getenv("OAC_MYSQL_DSN"), "MySQL 8.0 DSN")
	harnessManifest := flag.String("harness-manifest", os.Getenv("OAC_HARNESS_MANIFEST"), "the manifest that lists the harnesses this installation runs")
	defaultHarness := flag.String("default-harness", os.Getenv("OAC_DEFAULT_HARNESS"), "the harness of an agent that names none, as id or id@version")
	sealManifest := flag.String("seal-harness-manifest", "", "write into this manifest the digests of the files its entries name, and exit")
	nodeBin := flag.String("node-bin", os.Getenv("OAC_NODE_BIN"), "optional path to node >=22 binary")
	sandboxProvider := flag.String("sandbox-provider", envOr("OAC_SANDBOX_PROVIDER", "none"), "sandbox provider for Mode A dispatcher: none | fake | microsandbox | docker | e2b")
	msbRuntime := flag.String("msb-runtime", os.Getenv("OAC_MSB_RUNTIME"), "optional directory with bin/msb and lib/libkrunfw.so* to link into -msb-home")
	msbHome := flag.String("msb-home", envOr("OAC_MSB_HOME", os.Getenv("MSB_HOME")), "optional microsandbox runtime home directory")
	msbImage := flag.String("msb-image", envOr("OAC_MSB_IMAGE", "node:22-bookworm-slim"), "microsandbox OCI image")
	msbProxy := flag.String("msb-proxy", os.Getenv("OAC_MSB_PROXY"), "optional HTTP CONNECT outbound proxy address for microsandbox")
	dockerImage := flag.String("docker-image", envOr("OAC_DOCKER_IMAGE", "node:22-bookworm-slim"), "docker provider sandbox image")
	dockerNetwork := flag.String("docker-network", os.Getenv("OAC_DOCKER_NETWORK"), "optional Docker network for sandboxes (default bridge when empty)")
	egressAddr := flag.String("egress-addr", os.Getenv("OAC_EGRESS_ADDR"), "docker and e2b providers: listen address of the proxy that puts vault secrets into sandbox requests, for sandboxes only like -worker-addr (default: the host of -worker-addr, port 8083; off disables it)")
	egressPublicAddr := flag.String("egress-public-addr", os.Getenv("OAC_EGRESS_PUBLIC_ADDR"), "docker and e2b providers: host:port at which sandboxes reach -egress-addr (docker default: the host sandboxes reach the worker RPC at, or host.docker.internal with -role=dispatcher; e2b has no default, and without it E2B sandboxes get no vault secrets)")
	dockerRuntime := flag.String("docker-runtime", os.Getenv("OAC_DOCKER_RUNTIME"), "optional Docker runtime for sandboxes (e.g. runsc)")
	dockerSocket := flag.String("docker-socket", os.Getenv("OAC_DOCKER_SOCKET"), "Docker Engine unix socket (default DOCKER_HOST, then /var/run/docker.sock)")
	dockerScope := flag.String("docker-scope", envOr("OAC_DOCKER_SCOPE", "default"), "name of this deployment's sandboxes on the Docker host; must differ between deployments that share a host")
	var pluginFlags multiFlag
	flag.Var(&pluginFlags, "plugin", "forward /v1/plugins/<name>/ to a plugin process, as name=http://host:port (repeatable, or OAC_PLUGIN_URLS with commas; needs OAC_PLUGIN_TOKEN)")
	allowSignup := flag.Bool("allow-signup", envOr("OAC_ALLOW_SIGNUP", "") == "true", "keep sign-up open after the first account exists")
	sandboxIdle := flag.Duration("sandbox-idle", 0, "stop an idle sandbox after this long (built-in e2b defaults to 5m, 0 disables)")
	startTimeoutDefault, stErr := dispatcher.ParseStartTimeout(os.Getenv("OAC_SANDBOX_START_TIMEOUT"))
	if stErr != nil {
		log.Fatal(stErr)
	}
	sandboxStartTimeout := flag.Duration("sandbox-start-timeout", startTimeoutDefault, "how long one sandbox start may run before it is given up and retried; a cold start on the e2b provider can take tens of seconds. It shares the roughly two-minute wait for the first tool result with any environment setup, so keep it well under that")
	sandboxMaxCPUs := flag.Int("sandbox-max-cpus", envInt("OAC_SANDBOX_MAX_CPUS", contracts.SandboxDefaultCPUs), "the most CPUs an environment may give a sandbox, from 1 to 255; the default is what a sandbox has when its environment sets none")
	sandboxMaxMemory := flag.Int("sandbox-max-memory-mib", envInt("OAC_SANDBOX_MAX_MEMORY_MIB", contracts.SandboxDefaultMemoryMiB), "the most memory, in MiB, an environment may give a sandbox; the default is what a sandbox has when its environment sets none")
	dataDir := flag.String("data-dir", os.Getenv("OAC_DATA_DIR"), "optional directory for persisted runtime state (secrets.json, uploaded files, harness builds)")
	consoleDir := flag.String("console-dir", os.Getenv("OAC_CONSOLE_DIR"), "optional path to built Console SPA directory (index.html + assets)")
	role := flag.String("role", envOr("OAC_ROLE", "all"), "process role: all | control-plane | runner | dispatcher")
	dispatcherOwnerID := flag.String("dispatcher-owner-id", os.Getenv("OAC_DISPATCHER_OWNER_ID"), "optional fixed ID for the built-in dispatcher; with one, a restarted server replaces its old entry at once instead of after it ages out")
	runnerOwnerID := flag.String("runner-owner-id", os.Getenv("OAC_RUNNER_OWNER_ID"), "optional unique owner ID for runner claims")
	metricsAddr := flag.String("metrics-addr", os.Getenv("OAC_METRICS_ADDR"), "optional dedicated HTTP listen address for /metrics, /healthz, /readyz")
	rpcURL := flag.String("rpc-url", os.Getenv("OAC_RPC_URL"), "Control Plane internal RPC URL when -role=dispatcher")
	internalKeyFlag := flag.String("internal-key", envOr("OAC_INTERNAL_RPC_KEY", os.Getenv("OAC_EDGE_TOKEN")), "internal RPC key or edge token when -role=dispatcher")
	stateFile := flag.String("state-file", envOr("OAC_DISPATCHER_STATE_FILE", "./oac-dispatcher-sandboxes.json"), "local sandbox state JSON path when -role=dispatcher")
	dispatcherWebhookURL := flag.String("dispatcher-webhook-url", os.Getenv("OAC_DISPATCHER_WEBHOOK_URL"), "optional HTTP POST webhook URL notified on sandbox demand")
	pollScopeGroup := flag.String("poll-scope-group", os.Getenv("OAC_POLL_SCOPE_GROUP"), "optional group_id filter for dispatcher polling")
	pollScopeEnvType := flag.String("poll-scope-env-type", os.Getenv("OAC_POLL_SCOPE_ENV_TYPE"), "optional environment type filter (cloud|self_hosted) for dispatcher polling")
	e2bArchiveAfter := flag.String("e2b-archive-after", envOr("OAC_E2B_ARCHIVE_AFTER", "48h"), "built-in E2B dispatcher with -data-dir: archive /workspace and delete the sandbox after this long paused (0 = keep)")
	e2bTemplate := flag.String("e2b-template", os.Getenv("OAC_E2B_TEMPLATE"), "e2b provider: template every sandbox starts from (default: one made of -e2b-image); it needs Node.js, sh and tar. The API key is read from E2B_API_KEY")
	e2bImage := flag.String("e2b-image", envOr("OAC_E2B_IMAGE", "node:22-bookworm-slim"), "e2b provider: public image that this deployment's own template is made of, once, when -e2b-template names none")
	e2bDomain := flag.String("e2b-domain", os.Getenv("E2B_DOMAIN"), "e2b provider: E2B deployment (default e2b.app)")
	e2bAPIURL := flag.String("e2b-api-url", os.Getenv("E2B_API_URL"), "e2b provider: API of another E2B-compatible service (default https://api.<e2b-domain>); E2B_ACCESS_TOKEN, when set, is sent with the key")
	e2bSandboxURL := flag.String("e2b-sandbox-url", os.Getenv("E2B_SANDBOX_URL"), "e2b provider: address of the daemons inside its sandboxes, for a service that routes to them by header (default https://49983-<sandbox>.<e2b-domain>)")
	e2bScope := flag.String("e2b-scope", envOr("OAC_E2B_SCOPE", "default"), "e2b provider: name of this deployment's sandboxes in the E2B account; must differ between deployments that share an account")
	modelCatalogURL := flag.String("model-catalog-url", modelCatalogDefault(), "public catalog read for the limits and prices a model's endpoint does not state; it is downloaded whole and searched here (empty = no catalog)")
	configPath := flag.String("config", os.Getenv("OAC_CONFIG_FILE"), "optional path to unified ma.yaml configuration file")
	migrateMode := flag.String("migrate", "", "export: write all of this installation's data to stdout; import: make this installation hold the data read from stdin, and print a report that checks it; oac migrate runs these")
	flag.Parse()
	if *sealManifest != "" {
		if err := harness.Seal(*sealManifest); err != nil {
			log.Fatal(err)
		}
		return
	}
	if *sandboxMaxCPUs < 1 || *sandboxMaxCPUs > math.MaxUint8 || *sandboxMaxMemory < 1 || *sandboxMaxMemory > math.MaxUint32 {
		log.Fatalf("-sandbox-max-cpus must be from 1 to %d and -sandbox-max-memory-mib at least 1", math.MaxUint8)
	}
	sandboxMax := contracts.EnvironmentResources{CPUs: *sandboxMaxCPUs, MemoryMiB: *sandboxMaxMemory}
	e2bCfg := sandbox.E2BConfig{
		APIKey:      os.Getenv("E2B_API_KEY"),
		AccessToken: os.Getenv("E2B_ACCESS_TOKEN"),
		Template:    strings.TrimSpace(*e2bTemplate),
		Image:       strings.TrimSpace(*e2bImage),
		Domain:      strings.TrimSpace(*e2bDomain),
		APIURL:      strings.TrimSpace(*e2bAPIURL),
		SandboxURL:  strings.TrimSpace(*e2bSandboxURL),
		Scope:       strings.TrimSpace(*e2bScope),
	}
	dockerCfg := sandbox.DockerConfig{
		Socket:       *dockerSocket,
		DefaultImage: *dockerImage,
		Network:      *dockerNetwork,
		Runtime:      *dockerRuntime,
		Scope:        *dockerScope,
	}
	if *migrateMode != "" {
		if err := runMigrate(*migrateMode, *dsn, *dataDir, *sandboxProvider, dockerCfg, e2bCfg); err != nil {
			log.Fatal(err)
		}
		return
	}

	rMode := strings.ToLower(strings.TrimSpace(*role))
	switch rMode {
	case "all", "control-plane", "runner", "dispatcher":
	default:
		log.Fatalf("unsupported -role %q (want all|control-plane|runner|dispatcher)", *role)
	}
	var maCfg *config.Config
	if cpPath := strings.TrimSpace(*configPath); cpPath != "" {
		var cfgErr error
		maCfg, cfgErr = config.LoadFile(cpPath)
		if cfgErr != nil {
			log.Fatalf("load config %s: %v", cpPath, cfgErr)
		}
		log.Printf("loaded ma.yaml config from %s", cpPath)
	}
	tel := telemetry.New(applyTelemetryConfig(maCfg, telemetry.ConfigFromEnv("oac-server-"+rMode)))

	if rMode == "dispatcher" {
		if strings.TrimSpace(*rpcURL) == "" {
			log.Fatal("-rpc-url or OAC_RPC_URL is required when -role=dispatcher")
		}
		runDispatcherRole(dispatcherRoleConfig{
			RPCURL:              *rpcURL,
			InternalKey:         *internalKeyFlag,
			WorkerAddr:          *workerAddr,
			WorkerPublicURL:     *workerPublicURL,
			StateFile:           *stateFile,
			MetricsAddr:         *metricsAddr,
			SandboxProvider:     *sandboxProvider,
			MSBHome:             *msbHome,
			MSBRuntime:          *msbRuntime,
			MSBImage:            *msbImage,
			MSBProxy:            *msbProxy,
			Docker:              dockerCfg,
			EgressAddr:          strings.TrimSpace(*egressAddr),
			EgressPublicAddr:    strings.TrimSpace(*egressPublicAddr),
			E2B:                 e2bCfg,
			SandboxIdle:         *sandboxIdle,
			SandboxStartTimeout: *sandboxStartTimeout,
			NodeBin:             *nodeBin,
			PollScopeGroup:      *pollScopeGroup,
			PollScopeEnvType:    *pollScopeEnvType,
			Telemetry:           tel,
		})
		return
	}

	if *dsn == "" {
		log.Fatal("-dsn or OAC_MYSQL_DSN is required")
	}

	ctx := context.Background()
	db, err := store.OpenMySQL(ctx, *dsn)
	if err != nil {
		log.Fatalf("open mysql: %v", err)
	}
	defer db.Close()

	if err := store.ApplySchema(ctx, db); err != nil {
		log.Fatalf("apply schema: %v", err)
	}

	masterKey, tokenSecret, workSecret, internalKey, err := resolveServerSecrets(*dataDir)
	if err != nil {
		log.Fatalf("resolve server secrets: %v", err)
	}

	es := store.NewEventStore(db, nil)
	bell := store.NewLocalDoorbell()
	previews := store.NewMemoryPreviewChannel()

	harnesses := harness.Load(*harnessManifest, *nodeBin)
	if strings.TrimSpace(*dataDir) != "" {
		bound, err := store.BoundHarnesses(ctx, db)
		if err != nil {
			log.Fatalf("the harness builds of sessions: %v", err)
		}
		harnesses.Keep(filepath.Join(*dataDir, "harnesses"), bound, *nodeBin)
	}
	harnesses.SetDefault(*defaultHarness)

	agents := store.NewAgentRegistry(db, nil)
	skills := store.NewSkillRegistry(db, nil)
	envs := store.NewEnvironmentStore(db, nil)

	var sl *store.MySQLSessionLog
	var sessions *store.SessionMetadataStore
	sl = store.NewSessionLog(es, store.SessionLogOptions{
		Doorbell: bell,
		IdempotentToolsForSession: func(c context.Context, sessionID string) map[string]struct{} {
			if sessions == nil {
				return nil
			}
			routing, err := sessions.GetSessionRouting(c, sessionID)
			if err != nil {
				return nil
			}
			decl, err := harnesses.Bound(routing.Harness)
			if err != nil {
				return nil
			}
			return decl.IdempotentSandboxTools
		},
	})
	blobDir := ""
	if strings.TrimSpace(*dataDir) != "" {
		blobDir = *dataDir + "/files"
	}
	fileStore, err := store.NewFileStore(db, blobDir, nil)
	if err != nil {
		log.Fatalf("file store: %v", err)
	}
	vaultStore, err := store.NewVaultStore(db, masterKey, nil)
	if err != nil {
		log.Fatalf("vault store: %v", err)
	}
	vaultOAuthCfg, voErr := resolveVaultOAuthConfig(maCfg)
	if voErr != nil {
		log.Fatalf("vault oauth config: %v", voErr)
	}
	vaultStore.SetOAuthConfig(vaultOAuthCfg)
	if rMode == "all" || rMode == "control-plane" {
		vaultStore.StartOAuthRefreshLoop(ctx, vaultOAuthCfg.RefreshInterval)
		defer vaultStore.Close()
	}

	memStore := store.NewMemoryStore(db, nil)

	sessions = store.NewSessionMetadataStore(db, es, agents, envs, bell, nil)
	sessions.SetFileStore(fileStore)
	sessions.SetVaultStore(vaultStore)
	sessions.SetMemoryStore(memStore)
	sessions.SetSkillRegistry(skills)
	sessions.SetHarnessResolver(harnesses.Resolve)

	rq := store.NewRunQueue(db, es, bell, store.RunQueueOptions{})
	wq := store.NewWorkQueue(db, es, sl, bell, store.WorkQueueOptions{
		WorkSecret:          workSecret,
		Vaults:              vaultStore,
		MasterKey:           masterKey,
		Skills:              skills,
		Telemetry:           tel,
		HarnessResolver:     harnesses.Bound,
		SandboxMaxResources: sandboxMax,
	})

	models, err := store.NewModelConfigStore(db, masterKey, nil)
	if err != nil {
		log.Fatalf("model config store: %v", err)
	}
	models.SetInfoResolver(modelinfo.NewResolver(*modelCatalogURL))
	sessions.SetModelStore(models)
	idem := store.NewIdempotencyStore(db, nil)
	builtinAuth, err := store.NewBuiltinAuthProvider(db, tokenSecret, nil)
	if err != nil {
		log.Fatalf("builtin auth: %v", err)
	}

	cb := harness.HostCallbacks{
		Log:        sl,
		Agents:     agents,
		Skills:     skills,
		Previews:   previews,
		SandboxOps: sl,
		Doorbell:   bell,
		GroupOf: func(c context.Context, sessionID string) (string, error) {
			info, err := sessions.GetSessionRouting(c, sessionID)
			if err != nil {
				return "", err
			}
			return info.GroupID, nil
		},
		SessionSystemSuffix: func(c context.Context, sessionID string) string {
			info, err := sessions.GetSessionRouting(c, sessionID)
			if err != nil {
				return ""
			}
			return sessions.RenderSessionSystemSuffix(c, info.GroupID, sessionID)
		},
		SessionNetworking: func(c context.Context, sessionID string) (contracts.RawJSON, error) {
			return sessions.GetSessionNetworking(c, sessionID)
		},
		ReadFileText: func(c context.Context, groupID, fileID string) (string, error) {
			_, data, err := fileStore.OpenFileContent(c, groupID, fileID)
			if err != nil {
				return "", err
			}
			if !utf8.Valid(data) {
				return "", &store.InvalidInputError{Message: fmt.Sprintf("File %s must be valid UTF-8 text", fileID)}
			}
			if len(data) > store.MaxRubricTextBytes {
				return "", &store.InvalidInputError{Message: fmt.Sprintf("File %s exceeds maximum text rubric size", fileID)}
			}
			return string(data), nil
		},
		FindOrAttachSessionFile: func(c context.Context, groupID, sessionID, mountPath, mimeType string, data []byte) (any, error) {
			return sessions.FindOrAttachSessionFile(c, groupID, sessionID, mountPath, mimeType, data)
		},
		VerifyMainLease: func(c context.Context, ref contracts.ThreadRef, ownership contracts.Ownership) (bool, error) {
			return sl.Holds(c, ref, ownership)
		},
		ResolveMCPHeaders: func(c context.Context, sessionID, serverURL string) (map[string]string, error) {
			allowed, aerr := sessions.IsMCPAllowedForSession(c, sessionID)
			if aerr != nil {
				return nil, aerr
			}
			if !allowed {
				return nil, fmt.Errorf("MCP servers are disabled by environment networking policy")
			}
			info, err := sessions.GetSessionRouting(c, sessionID)
			if err != nil {
				return nil, err
			}
			rec, err := sessions.GetSession(c, info.GroupID, sessionID)
			if err != nil {
				return nil, err
			}
			var vIDs []string
			if len(rec.VaultIDsJSON) > 0 {
				_ = json.Unmarshal(rec.VaultIDsJSON, &vIDs)
			}
			return vaultStore.ResolveMCPHeaders(c, info.GroupID, vIDs, serverURL)
		},
	}
	safetyRev, safetyErr := buildSafetyReviewer(maCfg)
	if safetyErr != nil {
		log.Fatalf("safety reviewer: %v", safetyErr)
	}
	if safetyRev != nil {
		cb.ReviewSafetyEvents = func(c context.Context, groupID, sessionID string, evs []contracts.NewEvent) ([]contracts.NewEvent, error) {
			return policy.ReviewOutputEvents(c, safetyRev, groupID, sessionID, evs)
		}
	}
	// Each driver answers the handshake before the server takes requests: a build whose
	// driver does not start or does not match its declaration is not available.
	var driverPool *harness.DriverPool
	warmCtx, warmCancel := context.WithTimeout(context.Background(), 30*time.Second)
	if rMode == "all" || rMode == "runner" {
		driverPool = harness.NewDriverPool(harnesses, cb, nil)
		defer driverPool.CloseAll()
		driverPool.Warmup(warmCtx)
	} else {
		harnesses.Probe(warmCtx, nil)
	}
	warmCancel()
	answerPool := harness.NewAnswerPool(harnesses, cb, nil)

	edgeDispatchers := store.NewEdgeDispatcherStore(db)
	rpcSrv := api.NewRPCServer(db, es, sl, bell, previews, agents, skills, rq, workSecret)
	rpcSrv.WorkQueue = wq
	rpcSrv.EdgeDispatchers = edgeDispatchers
	rpcSrv.Memory = memStore
	rpcSrv.Telemetry = tel
	rpcSrv.InternalKey = internalKey
	// TestFacade intentionally omitted in production binary.

	workerRPCSrv := api.NewWorkerRPCServer(db, es, sl, bell, wq, workSecret)
	workerRPCSrv.Telemetry = tel
	workerRPCSrv.SandboxOpsFor = func(c context.Context, sessionID string) (bool, error) {
		info, err := sessions.GetSessionRouting(c, sessionID)
		if err != nil {
			return false, err
		}
		decl, err := harnesses.Bound(info.Harness)
		if err != nil {
			return false, nil
		}
		return decl.Has(contracts.CapSandboxOps), nil
	}
	rpcSrv.WorkFailer = workerRPCSrv

	var consoleHandler http.Handler
	if resolvedConsoleDir, cErr := resolveConsoleDir(*consoleDir); cErr != nil {
		log.Fatalf("console dir: %v", cErr)
	} else if resolvedConsoleDir != "" {
		consoleHandler = api.NewConsoleSPAHandler(os.DirFS(resolvedConsoleDir))
		log.Printf("serving Console UI at /ma/ from %s", resolvedConsoleDir)
	}

	outbox := store.NewOutboxStore(db)
	es.SetOutbox(outbox)
	agents.SetOutbox(outbox)
	skills.SetOutbox(outbox)
	envs.SetOutbox(outbox)
	fileStore.SetOutbox(outbox)
	vaultStore.SetOutbox(outbox)
	memStore.SetOutbox(outbox)
	sessions.SetOutbox(outbox)
	_ = sessions.SetMasterKey(masterKey)
	rq.SetOutbox(outbox)
	clusterReg := store.NewClusterRegistry(db)
	rq.SetCluster(clusterReg)
	wq.SetCluster(clusterReg)
	usageSegs := store.NewUsageSegmentStore(db)
	usageSegs.SetOutbox(outbox)

	whEndpoints, err := store.NewWebhookEndpointStore(db, masterKey)
	if err != nil {
		log.Fatalf("webhook endpoint store: %v", err)
	}
	envBuilds := store.NewEnvironmentBuildStore(db, outbox)
	envBuilds.SandboxMaxResources = sandboxMax
	rpcSrv.EnvBuilds = envBuilds

	whCfg, whErr := resolveWebhooksConfig(maCfg, tel)
	if whErr != nil {
		log.Fatalf("webhooks config: %v", whErr)
	}
	whDisp := webhooks.NewDispatcher(outbox, whEndpoints, whCfg)
	var whCancel context.CancelFunc
	whActive := false
	if rMode == "all" || rMode == "control-plane" {
		var whCtx context.Context
		whCtx, whCancel = context.WithCancel(context.Background())
		whDisp.Start(whCtx)
		whActive = true
	}

	guardEntries := buildGuardEntries(maCfg)
	limQPS, limMaxRun, limMaxSSE, limMaxStorage, limErr := resolveLimitsConfig(maCfg)
	if limErr != nil {
		log.Fatalf("limits config: %v", limErr)
	}
	activeAuth, cpBuiltinAuth, authErr := buildAuthProvider(maCfg, builtinAuth)
	if authErr != nil {
		log.Fatalf("auth provider: %v", authErr)
	}
	policyEng := &policy.Engine{
		Limits: policy.NewLimiter(policy.LimitsConfig{
			DefaultQPS:              limQPS,
			MaxRunningSessions:      limMaxRun,
			MaxConcurrentSSE:        limMaxSSE,
			MaxStorageBytesPerGroup: limMaxStorage,
			RunningSessionCounter: func(c context.Context, groupID string) (int, error) {
				var cnt int
				err := db.QueryRowContext(c,
					`SELECT COUNT(*) FROM session_metadata sm
					 JOIN sessions s ON sm.session_id = s.session_id AND s.thread_id = 'main'
					 WHERE sm.group_id = ? AND sm.deleted_at IS NULL AND sm.archived_at IS NULL
					   AND s.status IN ('running', 'yielded')`,
					groupID,
				).Scan(&cnt)
				return cnt, err
			},
			GroupStorageBytesFunc: func(c context.Context, groupID string) (int64, error) {
				var total int64
				err := db.QueryRowContext(c,
					`SELECT COALESCE(SUM(size_bytes), 0) FROM files WHERE group_id = ? AND deleted_at IS NULL`,
					groupID,
				).Scan(&total)
				return total, err
			},
		}),
		Guards:         policy.NewGuardChain(guardEntries),
		SafetyReviewer: safetyRev,
	}

	traceUIURL := strings.TrimSpace(os.Getenv("OAC_TRACE_UI_URL"))
	if traceUIURL == "" && maCfg != nil {
		traceUIURL = strings.TrimSpace(maCfg.Telemetry.TraceUIURL)
	}
	if len(pluginFlags) == 0 && os.Getenv("OAC_PLUGIN_URLS") != "" {
		pluginFlags = strings.Split(os.Getenv("OAC_PLUGIN_URLS"), ",")
	}
	plugins, err := api.ParsePlugins(pluginFlags)
	if err != nil {
		log.Fatal(err)
	}
	if len(plugins) > 0 && os.Getenv("OAC_PLUGIN_TOKEN") == "" {
		log.Fatal("-plugin needs OAC_PLUGIN_TOKEN, the secret this server and its plugins share")
	}
	cp := &api.ControlPlane{
		TraceUIURL:          traceUIURL,
		UsageSegments:       usageSegs,
		Events:              es,
		Log:                 sl,
		Doorbell:            bell,
		Previews:            previews,
		Agents:              agents,
		Skills:              skills,
		Files:               fileStore,
		Vaults:              vaultStore,
		Memory:              memStore,
		Envs:                envs,
		Sessions:            sessions,
		WebhookEndpoints:    whEndpoints,
		Outbox:              outbox,
		EnvBuilds:           envBuilds,
		Policy:              policyEng,
		Models:              models,
		Templates:           store.NewTemplateStore(db, agents, skills, envs, nil),
		Idempotency:         idem,
		BuiltinAuth:         cpBuiltinAuth,
		FirstAccountOnly:    !*allowSignup,
		Auth:                activeAuth,
		DB:                  db,
		WorkQueue:           wq,
		EdgeDispatchers:     edgeDispatchers,
		RPCAddr:             *rpcAddr,
		WorkerAddr:          *workerAddr,
		Cluster:             clusterReg,
		Telemetry:           tel,
		InternalKey:         []byte(internalKey),
		Plugins:             plugins,
		PluginToken:         os.Getenv("OAC_PLUGIN_TOKEN"),
		Harnesses:           harnesses,
		AnswerPool:          answerPool,
		ConsoleHandler:      consoleHandler,
		SandboxMaxResources: sandboxMax,
	}
	autoEnabled, autoCfg := resolveAutomationsConfig(maCfg, whCfg.AllowPrivateIPs)
	var autoEngine *automation.Engine
	if autoEnabled {
		autoStore := automation.NewStore(db, outbox, masterKey, autoCfg)
		autoEngine = automation.NewEngine(autoStore, cp.NewSessionInvoker())
		cp.Automations = autoStore
		cp.AutomationEngine = autoEngine
		defer autoEngine.Stop()
	}

	runCtx, runCancel := context.WithCancel(context.Background())
	var run *runner.Runner
	if rMode == "all" || rMode == "runner" {
		run = runner.New(runner.Config{OwnerID: strings.TrimSpace(*runnerOwnerID)}, es, rq, bell, sessions, agents, models, harnesses, driverPool)
		run.SetUsageSegments(usageSegs)
		run.SetTelemetry(tel)
		go func() {
			if err := run.Start(runCtx); err != nil {
				log.Printf("runner exited: %v", err)
			}
		}()
		log.Printf("runner started (role=%s owner=%s)", rMode, strings.TrimSpace(*runnerOwnerID))
	}

	// Background WorkQueue lease sweep ensures expired workers increment generation
	// and close stale non-idempotent calls even if no Dispatcher poll is active.
	cpInstanceID := ""
	if rMode == "all" || rMode == "control-plane" {
		// Name the control plane by an address other machines can tell apart: a wildcard
		// or empty listen host becomes this machine's host name.
		cpInstanceID = *addr
		if host, port, err := net.SplitHostPort(*addr); err == nil {
			if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
				cpInstanceID = net.JoinHostPort(store.LocalHost(), port)
			}
		}
		go clusterReg.Run(runCtx, store.ClusterRoleControlPlane, cpInstanceID, "", cpInstanceID)
		if autoEngine != nil {
			autoEngine.Start(runCtx)
			log.Printf("automation scheduler & channel engine started (min_interval=%ds max_per_group=%d)", autoCfg.MinIntervalSeconds, autoCfg.MaxPerGroup)
		}
		go func() {
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-runCtx.Done():
					return
				case <-ticker.C:
					if _, err := wq.Sweep(runCtx, 0); err != nil && runCtx.Err() == nil {
						log.Printf("work queue sweep error: %v", err)
					}
				}
			}
		}()
		if whURL := strings.TrimSpace(*dispatcherWebhookURL); whURL != "" {
			startDispatcherWebhookPush(runCtx, bell, whURL, internalKey)
		}
	}

	var dispCancel context.CancelFunc
	dispOwner := ""
	dispDone := make(chan struct{})
	closeDispDone := true
	if provMode := strings.ToLower(strings.TrimSpace(*sandboxProvider)); rMode == "all" && provMode != "" && provMode != "none" {
		wHost, portStr, splitErr := net.SplitHostPort(*workerAddr)
		wPort, portErr := strconv.Atoi(portStr)
		pubURL := strings.TrimSpace(*workerPublicURL)
		if pubURL == "" {
			if splitErr != nil || portErr != nil || wPort <= 0 {
				log.Fatalf("-worker-public-url is required when -worker-addr %q lacks a valid port", *workerAddr)
			}
			if provMode == "microsandbox" || provMode == "docker" {
				if wHost == "127.0.0.1" || wHost == "localhost" || wHost == "::1" {
					log.Fatalf("-worker-addr=%s is loopback-only and unreachable from %s sandboxes; use :%d or specify -worker-public-url", *workerAddr, provMode, wPort)
				}
				pubURL = fmt.Sprintf("http://%s:%d/rpc", sandboxHostAlias(provMode), wPort)
			} else {
				hostPort := *workerAddr
				if strings.HasPrefix(hostPort, ":") {
					hostPort = "127.0.0.1" + hostPort
				}
				pubURL = "http://" + hostPort + "/rpc"
			}
		}

		var prov contracts.SandboxProvider
		var archiveAfter time.Duration
		imageRef := *msbImage
		switch provMode {
		case "fake":
			fp, fErr := sandbox.NewFakeSandboxProvider(sandbox.FakeSandboxOptions{NodeBinary: *nodeBin})
			if fErr != nil {
				log.Fatalf("init fake sandbox provider: %v", fErr)
			}
			defer fp.Close()
			prov = fp
		case "microsandbox":
			mp, mErr := sandbox.NewMicroSandboxProvider(sandbox.MicroSandboxConfig{
				MSBHome:           *msbHome,
				RuntimeDir:        *msbRuntime,
				DefaultImage:      *msbImage,
				OutboundProxyAddr: *msbProxy,
			})
			if mErr != nil {
				log.Fatalf("init microsandbox provider: %v", mErr)
			}
			prov = mp
		case "docker":
			listen := strings.TrimSpace(*egressAddr)
			if listen == "" {
				listen = net.JoinHostPort(wHost, "8083")
			}
			eg, stopEgress := startEgress(listen, strings.TrimSpace(*egressPublicAddr), workerURLInSandbox(provMode, pubURL), masterKey, wq)
			defer stopEgress()
			dockerCfg.Egress = eg
			dp, dErr := sandbox.NewDockerProvider(dockerCfg)
			if dErr != nil {
				log.Fatalf("init docker sandbox provider: %v", dErr)
			}
			prov = dp
			imageRef = dockerCfg.DefaultImage
		case "e2b":
			// The worker's calls come back through this process, so the sandboxes need no
			// address for it: the worker RPC is reached from here.
			e2bCfg.ControlPlaneURL = strings.TrimSpace(*workerPublicURL)
			if e2bCfg.ControlPlaneURL == "" {
				local := *workerAddr
				if strings.HasPrefix(local, ":") {
					local = "127.0.0.1" + local
				}
				e2bCfg.ControlPlaneURL = "http://" + local + "/rpc"
			}
			listen := strings.TrimSpace(*egressAddr)
			if listen == "" {
				listen = net.JoinHostPort(wHost, "8083")
			}
			eg, stopEgress := e2bEgress(listen, strings.TrimSpace(*egressPublicAddr), masterKey, wq)
			defer stopEgress()
			e2bCfg.Egress = eg
			var idleSet bool
			flag.Visit(func(f *flag.Flag) { idleSet = idleSet || f.Name == "sandbox-idle" })
			if !idleSet {
				*sandboxIdle = 5 * time.Minute
			}
			var eErr error
			archiveAfter, eErr = time.ParseDuration(*e2bArchiveAfter)
			if eErr != nil || archiveAfter < 0 {
				log.Fatal("-e2b-archive-after / OAC_E2B_ARCHIVE_AFTER must be a nonnegative duration")
			}
			if strings.TrimSpace(*dataDir) != "" {
				e2bCfg.ArchiveDir = filepath.Join(*dataDir, "e2b-workspaces")
			} else if archiveAfter > 0 {
				log.Print("keeping paused E2B sandboxes: archiving /workspace requires a persistent -data-dir")
				archiveAfter = 0
			}
			ep, eErr := sandbox.NewE2BProvider(e2bCfg)
			if eErr != nil {
				log.Fatalf("init e2b sandbox provider: %v", eErr)
			}
			prov = ep
			// On E2B the template is the image.
			imageRef = e2bCfg.Template
		default:
			log.Fatalf("unsupported -sandbox-provider %q (want none|fake|microsandbox|docker|e2b)", *sandboxProvider)
		}

		dispCtx, dCancel := context.WithCancel(context.Background())
		dispCancel = dCancel
		closeDispDone = false
		disp := dispatcher.New(dispatcher.Config{
			Owner:                 strings.TrimSpace(*dispatcherOwnerID),
			SandboxStartTimeoutMs: sandboxStartTimeout.Milliseconds(),
			WorkerIdleMs:          sandboxIdle.Milliseconds(),
			ArchiveAfter:          archiveAfter,
			WorkerRPCURL:          workerURLInSandbox(provMode, pubURL),
			WorkerPort:            wPort,
			ImageRef:              imageRef,
			CopyWorkerFile:        provMode == "microsandbox",
			AllowPrivateGitURLs:   strings.EqualFold(os.Getenv("OAC_GIT_ALLOW_PRIVATE_URLS"), "true"),
			ProviderName:          provMode,
			PollScope:             contracts.WorkPollScope{GroupID: strings.TrimSpace(*pollScopeGroup), EnvironmentType: strings.TrimSpace(*pollScopeEnvType)},
			Telemetry:             tel,
			RebuildReporter:       wq.ReportDegradedRebuild,
			MemorySyncer:          memStore,
			WorkerStdout:          os.Stderr,
			WorkerStderr:          os.Stderr,
			OnError:               func(e error) { log.Printf("dispatcher error: %v", e) },
		}, localWorkQueue{wq, workerRPCSrv, envBuilds}, prov, dispatcher.NewSandboxTable(db, nil))
		workerRPCSrv.OnToolResult = disp.SyncSessionMemories
		dispOwner = disp.Owner()
		go func() {
			defer close(dispDone)
			if err := disp.Start(dispCtx); err != nil {
				log.Printf("dispatcher exited: %v", err)
			}
		}()
		log.Printf("mode-A dispatcher started (provider=%s worker_url=%s)", provMode, pubURL)
	}
	if closeDispDone {
		close(dispDone)
	}

	srvBaseCtx, srvBaseCancel := context.WithCancel(context.Background())
	defer srvBaseCancel()

	var srv, rpcHTTP, workerHTTP, metricsHTTP *http.Server
	if rMode == "all" || rMode == "control-plane" {
		srv = &http.Server{
			Addr:        *addr,
			Handler:     cp.Handler(),
			BaseContext: func(net.Listener) context.Context { return srvBaseCtx },
		}
		rpcHTTP = &http.Server{
			Addr:    *rpcAddr,
			Handler: rpcSrv,
		}
		workerHTTP = &http.Server{
			Addr:    *workerAddr,
			Handler: workerRPCSrv,
		}
		go func() {
			log.Printf("oac-server (%s) public listening on %s", rMode, *addr)
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Fatalf("http serve: %v", err)
			}
		}()
		go func() {
			log.Printf("oac-server (%s) internal RPC listening on %s", rMode, *rpcAddr)
			if err := rpcHTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Fatalf("rpc serve: %v", err)
			}
		}()
		go func() {
			log.Printf("oac-server (%s) worker RPC listening on %s", rMode, *workerAddr)
			if err := workerHTTP.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				log.Fatalf("worker rpc serve: %v", err)
			}
		}()
	}
	if mAddr := strings.TrimSpace(*metricsAddr); mAddr != "" {
		metricsHTTP = startServerMetricsEndpoint(mAddr, db, tel)
	}

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	shutdownBudget := time.Duration(contracts.DefaultGracefulShutdownBudgetMs) * time.Millisecond
	sCtx, sCancel := context.WithTimeout(context.Background(), shutdownBudget)
	defer sCancel()

	runCancel()
	if run != nil {
		_ = run.Shutdown(sCtx)
	}

	// Reserve a bounded cleanup window so Dispatcher wq.Stop/VM teardown and HTTP
	// shutdown complete even if Runner.Shutdown consumed the full drain budget.
	cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cleanCancel()
	if dispCancel != nil {
		dispCancel()
		select {
		case <-dispDone:
		case <-cleanCtx.Done():
		}
	}
	// Leave the cluster map right away instead of lingering as unreachable until the row ages out.
	clusterReg.Remove(cleanCtx, store.ClusterRoleControlPlane, cpInstanceID)
	clusterReg.Remove(cleanCtx, store.ClusterRoleDispatcher, dispOwner)
	if run != nil {
		clusterReg.Remove(cleanCtx, store.ClusterRoleRunner, run.OwnerID())
	}
	srvBaseCancel()
	answerPool.Close()
	if srv != nil {
		_ = srv.Shutdown(cleanCtx)
	}
	if rpcHTTP != nil {
		_ = rpcHTTP.Shutdown(cleanCtx)
	}
	if workerHTTP != nil {
		_ = workerHTTP.Shutdown(cleanCtx)
	}
	if whCancel != nil {
		whCancel()
	}
	if whActive {
		whDisp.Close()
	}
	if metricsHTTP != nil {
		_ = metricsHTTP.Shutdown(cleanCtx)
	}
	telCtx, telCancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = tel.Shutdown(telCtx)
	telCancel()
	_ = fmt.Sprintf("") // keep fmt import used if conditional branches change
}

// workerURLInSandbox is the worker RPC URL a worker is started with. An E2B sandbox has no
// route to the control plane; its worker talks to the relay the provider runs beside it.
func workerURLInSandbox(provider, url string) string {
	if provider == "e2b" {
		return sandbox.E2BWorkerURL
	}
	return url
}

// modelCatalogDefault is the catalog address unless OAC_MODEL_CATALOG_URL is set; set and
// empty, it turns the catalog off.
func modelCatalogDefault() string {
	if v, ok := os.LookupEnv("OAC_MODEL_CATALOG_URL"); ok {
		return v
	}
	return modelinfo.DefaultCatalogURL
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// envInt reads a whole number from the environment variable k, or def when it is empty.
func envInt(k string, def int) int {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		log.Fatalf("%s must be a whole number: %q", k, v)
	}
	return n
}

func deriveOrRandom32(raw string) []byte {
	if raw != "" {
		sum := sha256.Sum256([]byte(raw))
		return sum[:]
	}
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return b
}

type persistedSecrets struct {
	MasterKeyHex   string `json:"master_key_hex"`
	TokenSecretHex string `json:"token_secret_hex"`
	WorkSecretHex  string `json:"work_secret_hex"`
	InternalRPCKey string `json:"internal_rpc_key"`
}

func resolveServerSecrets(dataDir string) (masterKey, tokenSecret, workSecret []byte, internalRPCKey string, err error) {
	var stored persistedSecrets
	dataDir = strings.TrimSpace(dataDir)
	if dataDir != "" {
		if err := os.MkdirAll(dataDir, 0o700); err != nil {
			return nil, nil, nil, "", err
		}
		secPath := filepath.Join(dataDir, "secrets.json")
		dirty := false
		if raw, rErr := os.ReadFile(secPath); rErr == nil {
			if jErr := json.Unmarshal(raw, &stored); jErr != nil {
				return nil, nil, nil, "", fmt.Errorf("parse %s: %w", secPath, jErr)
			}
		} else if !errors.Is(rErr, os.ErrNotExist) {
			return nil, nil, nil, "", rErr
		} else {
			dirty = true
		}

		ensureHex32 := func(cur string) ([]byte, string) {
			if b, dErr := hex.DecodeString(strings.TrimSpace(cur)); dErr == nil && len(b) == 32 {
				return b, strings.TrimSpace(cur)
			}
			dirty = true
			b := deriveOrRandom32("")
			return b, hex.EncodeToString(b)
		}
		masterKey, stored.MasterKeyHex = ensureHex32(stored.MasterKeyHex)
		tokenSecret, stored.TokenSecretHex = ensureHex32(stored.TokenSecretHex)
		workSecret, stored.WorkSecretHex = ensureHex32(stored.WorkSecretHex)
		if strings.TrimSpace(stored.InternalRPCKey) == "" {
			dirty = true
			stored.InternalRPCKey = hex.EncodeToString(deriveOrRandom32(""))
		}
		internalRPCKey = strings.TrimSpace(stored.InternalRPCKey)

		if dirty {
			out, mErr := json.MarshalIndent(stored, "", "  ")
			if mErr != nil {
				return nil, nil, nil, "", mErr
			}
			tmpFile, tErr := os.CreateTemp(dataDir, "secrets.json.*.tmp")
			if tErr != nil {
				return nil, nil, nil, "", tErr
			}
			tmpName := tmpFile.Name()
			_ = os.Chmod(tmpName, 0o600)
			if _, wErr := tmpFile.Write(out); wErr != nil {
				_ = tmpFile.Close()
				_ = os.Remove(tmpName)
				return nil, nil, nil, "", wErr
			}
			if cErr := tmpFile.Close(); cErr != nil {
				_ = os.Remove(tmpName)
				return nil, nil, nil, "", cErr
			}
			if rErr := os.Rename(tmpName, secPath); rErr != nil {
				_ = os.Remove(tmpName)
				return nil, nil, nil, "", rErr
			}
		} else {
			_ = os.Chmod(secPath, 0o600)
		}
	} else {
		if os.Getenv("OAC_MASTER_KEY") == "" || os.Getenv("OAC_TOKEN_SECRET") == "" || os.Getenv("OAC_WORK_SECRET") == "" {
			log.Printf("WARNING: -data-dir not set and explicit secret env vars missing; using ephemeral keys (sessions/keys/models will not survive restart)")
		}
		masterKey = deriveOrRandom32("")
		tokenSecret = deriveOrRandom32("")
		workSecret = deriveOrRandom32("")
		internalRPCKey = hex.EncodeToString(deriveOrRandom32(""))
	}

	if v := os.Getenv("OAC_MASTER_KEY"); v != "" {
		masterKey = deriveOrRandom32(v)
	}
	if v := os.Getenv("OAC_TOKEN_SECRET"); v != "" {
		tokenSecret = deriveOrRandom32(v)
	}
	if v := os.Getenv("OAC_WORK_SECRET"); v != "" {
		workSecret = deriveOrRandom32(v)
	}
	if v := os.Getenv("OAC_INTERNAL_RPC_KEY"); v != "" {
		internalRPCKey = v
	}
	return masterKey, tokenSecret, workSecret, internalRPCKey, nil
}

func hasConsoleIndex(dir string) bool {
	if dir == "" {
		return false
	}
	st, err := os.Stat(filepath.Join(dir, "index.html"))
	return err == nil && !st.IsDir()
}

func resolveConsoleDir(explicit string) (string, error) {
	explicit = strings.TrimSpace(explicit)
	if explicit != "" {
		if !hasConsoleIndex(explicit) {
			return "", fmt.Errorf("index.html not found in console dir %q", explicit)
		}
		return explicit, nil
	}
	candidates := []string{
		filepath.Join(".", "apps", "ma-console", "dist"),
	}
	if exe, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Clean(filepath.Join(filepath.Dir(exe), "..", "console")))
	}
	for _, c := range candidates {
		if hasConsoleIndex(c) {
			return c, nil
		}
	}
	return "", nil
}

// startEgress starts the proxy that keeps vault secrets out of sandboxes. A proxy that
// cannot start is logged and left out (nil): sandboxes without secrets work as before, and
// one with secrets is refused with the reason. listen "off" means none.
func startEgress(listen, public, workerURL string, seed []byte, secrets contracts.SandboxSecretReader) (*sandbox.Egress, func()) {
	if listen == "off" {
		return nil, func() {}
	}
	eg, stop, err := sandbox.ServeEgress(sandbox.EgressConfig{
		Listen: listen, PublicAddr: public, WorkerURL: workerURL, Seed: seed, Secrets: secrets,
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

// e2bEgress is the proxy for E2B sandboxes, which reach it at public. Without that address
// there is none: E2B sandboxes run elsewhere, and no default reaches this host.
func e2bEgress(listen, public string, seed []byte, secrets contracts.SandboxSecretReader) (*sandbox.Egress, func()) {
	if public == "" {
		log.Printf("E2B sandboxes cannot be given vault secrets: OAC_EGRESS_PUBLIC_ADDR (-egress-public-addr) names no address at which they reach the egress proxy")
		return nil, func() {}
	}
	return startEgress(listen, public, sandbox.E2BWorkerURL, seed, secrets)
}

// sandboxHostAlias is the name a sandbox uses to reach this host. Docker gets
// host.docker.internal (the provider maps it to the host gateway) because on
// Docker Desktop the default gateway the worker would resolve is not the host.
func sandboxHostAlias(provMode string) string {
	if provMode == "docker" {
		return "host.docker.internal"
	}
	return "HOST_GATEWAY"
}

// localWorkQueue is the in-process dispatcher's queue: the MySQL queue plus WorkFailer,
// which the worker RPC server implements because failing work answers its tool calls, and
// the environment builds the dispatcher runs.
type localWorkQueue struct {
	*store.MySQLWorkQueue
	contracts.WorkFailer
	contracts.EnvironmentBuildQueue
}

type dispatcherRoleConfig struct {
	RPCURL              string
	InternalKey         string
	WorkerAddr          string
	WorkerPublicURL     string
	StateFile           string
	MetricsAddr         string
	SandboxProvider     string
	MSBHome             string
	MSBRuntime          string
	MSBImage            string
	MSBProxy            string
	Docker              sandbox.DockerConfig
	EgressAddr          string
	EgressPublicAddr    string
	E2B                 sandbox.E2BConfig
	SandboxIdle         time.Duration
	SandboxStartTimeout time.Duration
	NodeBin             string
	PollScopeGroup      string
	PollScopeEnvType    string
	Telemetry           *telemetry.Telemetry
}

func runDispatcherRole(cfg dispatcherRoleConfig) {
	provMode := strings.ToLower(strings.TrimSpace(cfg.SandboxProvider))
	if provMode == "" || provMode == "none" {
		provMode = "microsandbox"
	}
	var prov contracts.SandboxProvider
	imageRef := cfg.MSBImage
	switch provMode {
	case "fake":
		fp, err := sandbox.NewFakeSandboxProvider(sandbox.FakeSandboxOptions{NodeBinary: cfg.NodeBin})
		if err != nil {
			log.Fatalf("init fake sandbox provider: %v", err)
		}
		defer fp.Close()
		prov = fp
	case "microsandbox":
		mp, err := sandbox.NewMicroSandboxProvider(sandbox.MicroSandboxConfig{
			MSBHome:           cfg.MSBHome,
			RuntimeDir:        cfg.MSBRuntime,
			DefaultImage:      cfg.MSBImage,
			OutboundProxyAddr: cfg.MSBProxy,
		})
		if err != nil {
			log.Fatalf("init microsandbox provider: %v", err)
		}
		prov = mp
	case "docker":
		listen := cfg.EgressAddr
		if listen == "" {
			listen = ":8083"
		}
		public := cfg.EgressPublicAddr
		if _, port, err := net.SplitHostPort(listen); public == "" && err == nil {
			// A dispatcher runs on the Docker host, which its containers know by this name.
			public = net.JoinHostPort("host.docker.internal", port)
		}
		rwq := dispatcher.NewRemoteWorkQueue(cfg.RPCURL, cfg.InternalKey, nil)
		eg, stopEgress := startEgress(listen, public, cfg.WorkerPublicURL, []byte(cfg.InternalKey), rwq)
		defer stopEgress()
		cfg.Docker.Egress = eg
		dp, err := sandbox.NewDockerProvider(cfg.Docker)
		if err != nil {
			log.Fatalf("init docker sandbox provider: %v", err)
		}
		prov = dp
		imageRef = cfg.Docker.DefaultImage
	case "e2b":
		cfg.E2B.ControlPlaneURL = strings.TrimSpace(cfg.WorkerPublicURL)
		if cfg.E2B.ControlPlaneURL == "" {
			log.Fatal("-worker-public-url is required with -sandbox-provider=e2b: the control plane's worker RPC URL as this dispatcher reaches it")
		}
		listen := cfg.EgressAddr
		if listen == "" {
			listen = ":8083"
		}
		eg, stopEgress := e2bEgress(listen, cfg.EgressPublicAddr, []byte(cfg.InternalKey), dispatcher.NewRemoteWorkQueue(cfg.RPCURL, cfg.InternalKey, nil))
		defer stopEgress()
		cfg.E2B.Egress = eg
		ep, err := sandbox.NewE2BProvider(cfg.E2B)
		if err != nil {
			log.Fatalf("init e2b sandbox provider: %v", err)
		}
		prov = ep
		imageRef = cfg.E2B.Template
	default:
		log.Fatalf("unsupported -sandbox-provider %q for dispatcher role", cfg.SandboxProvider)
	}

	_, portStr, splitErr := net.SplitHostPort(cfg.WorkerAddr)
	wPort, portErr := strconv.Atoi(portStr)
	pubURL := strings.TrimSpace(cfg.WorkerPublicURL)
	if pubURL == "" {
		if splitErr != nil || portErr != nil || wPort <= 0 {
			log.Fatalf("-worker-public-url is required when -worker-addr %q lacks a valid port", cfg.WorkerAddr)
		}
		if provMode == "microsandbox" || provMode == "docker" {
			pubURL = fmt.Sprintf("http://%s:%d/rpc", sandboxHostAlias(provMode), wPort)
		} else {
			hostPort := cfg.WorkerAddr
			if strings.HasPrefix(hostPort, ":") {
				hostPort = "127.0.0.1" + hostPort
			}
			pubURL = "http://" + hostPort + "/rpc"
		}
	}

	table, err := dispatcher.NewFileSandboxTable(cfg.StateFile, nil)
	if err != nil {
		log.Fatalf("file sandbox table: %v", err)
	}
	rwq := dispatcher.NewRemoteWorkQueue(cfg.RPCURL, cfg.InternalKey, nil)
	scope := contracts.WorkPollScope{
		GroupID:         strings.TrimSpace(cfg.PollScopeGroup),
		EnvironmentType: strings.TrimSpace(cfg.PollScopeEnvType),
	}
	if strings.HasPrefix(strings.TrimSpace(cfg.InternalKey), "oac_edge_") && scope.EnvironmentType == "" {
		scope.EnvironmentType = "self_hosted"
	}
	disp := dispatcher.NewWithStateStore(dispatcher.Config{
		WorkerIdleMs:          cfg.SandboxIdle.Milliseconds(),
		SandboxStartTimeoutMs: cfg.SandboxStartTimeout.Milliseconds(),
		WorkerRPCURL:          workerURLInSandbox(provMode, pubURL),
		WorkerPort:            wPort,
		ImageRef:              imageRef,
		CopyWorkerFile:        provMode == "microsandbox",
		AllowPrivateGitURLs:   strings.EqualFold(os.Getenv("OAC_GIT_ALLOW_PRIVATE_URLS"), "true"),
		ProviderName:          provMode,
		PollScope:             scope,
		Telemetry:             cfg.Telemetry,
		RebuildReporter:       rwq.ReportDegradedRebuild,
		MemorySyncer:          rwq,
		WorkerStdout:          os.Stderr,
		WorkerStderr:          os.Stderr,
		OnError:               func(e error) { log.Printf("dispatcher error: %v", e) },
	}, rwq, prov, table)

	var metricsHTTP *http.Server
	if mAddr := strings.TrimSpace(cfg.MetricsAddr); mAddr != "" {
		metricsHTTP = startServerMetricsEndpoint(mAddr, nil, cfg.Telemetry)
	}

	dCtx, dCancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		if err := disp.Start(dCtx); err != nil {
			log.Printf("dispatcher exited: %v", err)
		}
	}()
	log.Printf("oac-server dispatcher role started (provider=%s rpc=%s worker_url=%s)", provMode, cfg.RPCURL, pubURL)

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
	<-sigCh

	dCancel()
	cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cleanCancel()
	select {
	case <-doneCh:
	case <-cleanCtx.Done():
	}
	if metricsHTTP != nil {
		_ = metricsHTTP.Shutdown(cleanCtx)
	}
	telCtx, telCancel := context.WithTimeout(context.Background(), 3*time.Second)
	_ = cfg.Telemetry.Shutdown(telCtx)
	telCancel()
}

func startServerMetricsEndpoint(addr string, db *sql.DB, tel *telemetry.Telemetry) *http.Server {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if db != nil {
			pCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			err := db.PingContext(pCtx)
			cancel()
			if err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte("mysql unavailable\n"))
				return
			}
		}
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
		log.Printf("metrics/health endpoint listening on %s", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("metrics serve error: %v", err)
		}
	}()
	return srv
}

func startDispatcherWebhookPush(ctx context.Context, bell contracts.Doorbell, webhookURL, internalKey string) {
	ch, unsub, err := bell.Subscribe(ctx)
	if err != nil {
		return
	}
	client := &http.Client{Timeout: 2 * time.Second}
	go func() {
		defer unsub()
		for {
			select {
			case <-ctx.Done():
				return
			case ring, ok := <-ch:
				if !ok {
					return
				}
				if ring.SandboxPending <= 0 || ring.SessionID == "" {
					continue
				}
				payload, _ := json.Marshal(map[string]any{
					"session_id":      ring.SessionID,
					"thread_id":       ring.ThreadID,
					"sandbox_pending": ring.SandboxPending,
				})
				reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
				req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, webhookURL, bytes.NewReader(payload))
				if err == nil {
					req.Header.Set("Content-Type", "application/json")
					if internalKey != "" {
						req.Header.Set("Authorization", "Bearer "+internalKey)
					}
					resp, err := client.Do(req)
					if err == nil {
						resp.Body.Close()
					}
				}
				cancel()
			}
		}
	}()
}

// multiFlag collects a flag given several times.
type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }
