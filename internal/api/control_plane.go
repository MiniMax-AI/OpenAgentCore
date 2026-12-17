package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/automation"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/modelinfo"
	"github.com/MiniMax-AI/OpenAgentCore/internal/telemetry"
	"github.com/MiniMax-AI/OpenAgentCore/internal/harness"
	"github.com/MiniMax-AI/OpenAgentCore/internal/policy"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

const ssePollIntervalMs = 200

type ControlPlane struct {
	linkGuesses connectGuesses
	Events         *store.EventStore
	Log            *store.MySQLSessionLog
	Doorbell       contracts.Doorbell
	Previews       contracts.PreviewChannel
	Agents         *store.MySQLAgentRegistry
	Skills         *store.MySQLSkillRegistry
	Files          *store.FileStore
	Vaults         *store.VaultStore
	Memory         *store.MemoryStore
	Envs           *store.EnvironmentStore
	Sessions       *store.SessionMetadataStore
	UsageSegments  *store.UsageSegmentStore
	WebhookEndpoints *store.WebhookEndpointStore
	Outbox           *store.OutboxStore
	DB               *sql.DB
	WorkQueue        *store.MySQLWorkQueue
	Automations      *automation.Store
	AutomationEngine *automation.Engine
	EdgeDispatchers  *store.EdgeDispatcherStore
	// RPCAddr and WorkerAddr are the addresses the internal RPC and the worker RPC listen
	// on. An administrator is shown them to start a dispatcher in another network.
	RPCAddr, WorkerAddr string
	Cluster          *store.ClusterRegistry
	Telemetry        *telemetry.Telemetry
	InternalKey      []byte
	// Plugins are the processes /v1/plugins/<name>/ is forwarded to; PluginToken is the secret
	// they and this server share. See plugins.go.
	Plugins     map[string]*url.URL
	PluginToken string
	EnvBuilds        *store.EnvironmentBuildStore
	Policy           *policy.Engine
	Models           *store.ModelConfigStore
	Templates        *store.TemplateStore
	Idempotency      *store.IdempotencyStore
	BuiltinAuth    *store.BuiltinAuthProvider
	// FirstAccountOnly closes sign-up once an account exists. Anyone who can reach the
	// Console could otherwise register and use the models configured here.
	FirstAccountOnly bool
	Auth           contracts.AuthProvider
	Harnesses      *harness.Registry
	AnswerPool     *harness.AnswerPool
	ConsoleHandler http.Handler
	TraceUIURL     string
	// SandboxMaxResources is the most the installation gives a sandbox, which its
	// operator sets; a field left at zero is the default size.
	SandboxMaxResources contracts.EnvironmentResources
}

// resourcesWithin refuses an environment config that asks for more than the installation
// gives a sandbox.
func (cp *ControlPlane) resourcesWithin(config contracts.RawJSON) error {
	if why := contracts.ResourcesBeyond(contracts.EnvironmentRuntimeFromConfig(config).Resources, cp.SandboxMaxResources); why != "" {
		return &store.InvalidInputError{Message: why}
	}
	return nil
}

func (cp *ControlPlane) Handler() http.Handler {
	topMux := http.NewServeMux()
	topMux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	})
	topMux.HandleFunc("/readyz", func(w http.ResponseWriter, r *http.Request) {
		if cp.DB != nil {
			pCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			if err := cp.DB.PingContext(pCtx); err != nil {
				if cp.Telemetry != nil && cp.Telemetry.Logger != nil {
					cp.Telemetry.Logger.Log(r.Context(), "ERROR", "readyz", "mysql readiness check failed", map[string]any{"err": err.Error()})
				}
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "not_ready", "error": "mysql unavailable"})
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "ready"})
	})
	topMux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		if cp.Telemetry == nil || !cp.Telemetry.MetricsEnabled || cp.Telemetry.Registry == nil {
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "metrics endpoint disabled"))
			return
		}
		cp.Telemetry.Registry.Handler().ServeHTTP(w, r)
	})

	mux := http.NewServeMux()
	// /internal/rpc is served exclusively on its separate loopback/UDS listener, never on public ControlPlane.
	// Mount /v1/console/ and /v1/work/ before protected /v1/ so signup/login and token-scoped work specs use dedicated auth.
	mux.HandleFunc("/console/", cp.handleConsole)
	mux.HandleFunc("/v1/console/", cp.handleConsole)
	mux.HandleFunc("/v1/work/", cp.handleWorkSpec)
	mux.HandleFunc("/v1/hooks/triggers/", cp.handleHookTriggers)
	mux.HandleFunc("/v1/hooks/channels/", cp.handleHookChannels)
	mux.HandleFunc("/v1/oauth/callback", cp.handleOAuthCallback)
	mux.HandleFunc("/v1/connect/", cp.handleConnectLink)

	if cp.ConsoleHandler != nil {
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/ma/", http.StatusFound)
		})
		mux.HandleFunc("/ma", func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/ma/", http.StatusMovedPermanently)
		})
		mux.Handle("/ma/", http.StripPrefix("/ma", cp.ConsoleHandler))
	}

	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "route not found"))
	})

	apiRouter := http.HandlerFunc(cp.routeDialectAPI)
	protected := cp.pluginAuth(AuthMiddleware(cp.effectiveAuthProvider(), cp.Idempotency, apiRouter))
	mux.Handle("/cma/v1/", protected)
	mux.Handle("/v1/", protected)

	wrapped := http.Handler(mux)
	if cp.Telemetry != nil {
		wrapped = cp.Telemetry.HTTPMiddleware(mux)
	}
	topMux.Handle("/", wrapped)
	return withResponseIDs(topMux)
}

// -----------------------------------------------------------------------------
// Console IAM (/v1/console/* & /console/*)
// -----------------------------------------------------------------------------

func isHTTPSRequest(r *http.Request) bool {
	return r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
}

func setSessionCookie(w http.ResponseWriter, r *http.Request, token string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name:     "oac_session",
		Value:    token,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   isHTTPSRequest(r),
		SameSite: http.SameSiteLaxMode,
	})
}

func (cp *ControlPlane) effectiveAuthProvider() contracts.AuthProvider {
	if cp.Auth != nil {
		return cp.Auth
	}
	if cp.BuiltinAuth != nil {
		return cp.BuiltinAuth
	}
	return nil
}

// withConsoleAuth lets in whoever the Console can be opened by: an account, or a
// workspace's API key.
func (cp *ControlPlane) withConsoleAuth(next func(http.ResponseWriter, *http.Request, *contracts.AuthPrincipal)) http.Handler {
	return AuthMiddleware(cp.effectiveAuthProvider(), nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := PrincipalFromContext(r.Context())
		next(w, r, p)
	}))
}

// withAdminAccount guards the routes that hand out access: workspaces, members and keys.
// They take an administrator signed in with an account. A key cannot make keys, also
// when it is an administrator's.
func (cp *ControlPlane) withAdminAccount(what string, next func(http.ResponseWriter, *http.Request, *contracts.AuthPrincipal)) http.Handler {
	return cp.withConsoleAuth(func(w http.ResponseWriter, r *http.Request, p *contracts.AuthPrincipal) {
		if !requireAdmin(w, p, what) {
			return
		}
		if p.TokenType != "session" {
			writeAPIError(w, http.StatusForbidden, contracts.NewAPIError(contracts.ErrorTypePermission, "An API key cannot "+what+". Sign in to the Console with an administrator account."))
			return
		}
		next(w, r, p)
	})
}

func (cp *ControlPlane) handleConsole(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case strings.HasPrefix(path, "/v1/console"):
		path = strings.TrimPrefix(path, "/v1/console")
	case strings.HasPrefix(path, "/console"):
		path = strings.TrimPrefix(path, "/console")
	}

	if _, allowed := routed(r.Method, "/console"+strings.TrimSuffix(path, "/")); !allowed {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown console route"))
		return
	}

	if path == "/bootstrap" && r.Method == http.MethodGet {
		authMode := ""
		if ap := cp.effectiveAuthProvider(); ap != nil {
			authMode = ap.Name()
		}
		type harnessSummary struct {
			ID                 string                    `json:"id"`
			Version            string                    `json:"version"`
			SupportedProtocols []contracts.ModelProtocol `json:"supported_protocols"`
			SupportsThinking   bool                      `json:"supports_thinking"`
		}
		var harnessList []harnessSummary
		var defaultHarness string
		if cp.Harnesses != nil {
			defaultHarness = cp.Harnesses.Default().ID
			decls := cp.Harnesses.List()
			sort.Slice(decls, func(i, j int) bool {
				if decls[i].ID != decls[j].ID {
					return decls[i].ID < decls[j].ID
				}
				return decls[i].Version < decls[j].Version
			})
			harnessList = make([]harnessSummary, 0, len(decls))
			for _, d := range decls {
				harnessList = append(harnessList, harnessSummary{
					ID:                 d.ID,
					Version:            d.Version,
					SupportedProtocols: d.SupportedProtocols,
					SupportsThinking:   d.SupportsThinking,
				})
			}
		}
		authenticated := false
		if ck, cErr := r.Cookie("oac_session"); cErr == nil && strings.TrimSpace(ck.Value) != "" {
			if ap := cp.effectiveAuthProvider(); ap != nil {
				clientIP, _, _ := net.SplitHostPort(r.RemoteAddr)
				if clientIP == "" {
					clientIP = r.RemoteAddr
				}
				bootCtx := store.WithHTTPAuthMeta(r.Context(), store.HTTPAuthRequestMeta{
					Scheme:   "cookie",
					Method:   r.Method,
					Path:     r.URL.Path,
					ClientIP: clientIP,
				})
				// The cookie holds an account's session token or, after signing in with one, an API key.
				if prin, vErr := ap.Verify(bootCtx, strings.TrimSpace(ck.Value), ""); vErr == nil && prin != nil {
					authenticated = true
				}
			}
		}
		bootPayload := map[string]any{
			"shell":               "standalone",
			"base_path":           "/ma",
			"api_base":            "/v1",
			"console_api_base":    "/v1/console",
			"auth_mode":           authMode,
			"allow_signup":        cp.signupOpen(r.Context()),
			"authenticated":       authenticated,
			"brand":               "OpenAgentCore",
			"harnesses":           harnessList,
			"default_harness":     defaultHarness,
			"automations_enabled": cp.Automations != nil,
		}
		if cp.BuiltinAuth != nil && !authenticated {
			if has, err := cp.BuiltinAuth.HasUsers(r.Context()); err == nil && !has {
				bootPayload["first_run"] = true
			}
		}
		if authenticated {
			if safeURL := sanitizeTraceUIURL(cp.TraceUIURL); safeURL != "" {
				bootPayload["trace_ui_url"] = safeURL
			}
		}
		writeJSON(w, http.StatusOK, bootPayload)
		return
	}

	if cp.BuiltinAuth == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "console builtin auth disabled"))
		return
	}

	switch {
	case path == "/signup" && r.Method == http.MethodPost:
		var req struct {
			Email    string `json:"email"`
			Password string `json:"password"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeAPIError(w, http.StatusBadRequest, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "invalid JSON"))
			return
		}
		if !cp.signupOpen(r.Context()) {
			writeAPIError(w, http.StatusForbidden, contracts.NewAPIError(contracts.ErrorTypePermission, "Sign-up is closed on this installation. Its operator can open it with OAC_ALLOW_SIGNUP=true."))
			return
		}
		info, tok, err := cp.BuiltinAuth.CreateUser(r.Context(), req.Email, req.Password, "")
		if err != nil {
			writeStoreError(w, err)
			return
		}
		setSessionCookie(w, r, tok, 0)
		writeJSON(w, http.StatusOK, map[string]any{"user": info, "token": tok})

	case path == "/auth/login" && r.Method == http.MethodPost:
		var req struct {
			Email    string `json:"email"`
			Password string `json:"password"`
			APIKey   string `json:"api_key"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
			writeAPIError(w, http.StatusBadRequest, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "invalid JSON"))
			return
		}
		if key := strings.TrimSpace(req.APIKey); key != "" {
			// A workspace's API key signs in to the Console as it does to the API. The browser
			// keeps it where it keeps an account's token: in the session cookie, out of reach of scripts.
			p, vErr := cp.BuiltinAuth.Verify(r.Context(), key, "")
			if vErr == nil && p.TokenType != "api_key" {
				vErr = &contracts.ValidationError{Status: http.StatusUnauthorized, Payload: contracts.NewAPIError(contracts.ErrorTypeAuthentication, "Invalid API key.")}
			}
			if vErr != nil {
				writeAPIError(w, vErr.Status, vErr.Payload)
				return
			}
			setSessionCookie(w, r, key, 0)
			writeJSON(w, http.StatusOK, map[string]any{"group_id": p.GroupID})
			return
		}
		info, tok, err := cp.BuiltinAuth.Login(r.Context(), req.Email, req.Password)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		setSessionCookie(w, r, tok, 0)
		writeJSON(w, http.StatusOK, map[string]any{"user": info, "token": tok})

	case path == "/auth/logout" && r.Method == http.MethodPost:
		cp.withConsoleAuth(func(w http.ResponseWriter, r *http.Request, p *contracts.AuthPrincipal) {
			// Signing out ends an account's sessions everywhere. A key stays valid; the browser only forgets it.
			if p.TokenType == "session" {
				if err := cp.BuiltinAuth.BumpSessionVersion(r.Context(), p.SubjectID); err != nil {
					writeStoreError(w, err)
					return
				}
			}
			setSessionCookie(w, r, "", -1)
			w.WriteHeader(http.StatusNoContent)
		}).ServeHTTP(w, r)

	case path == "/auth/me" && r.Method == http.MethodGet:
		cp.withConsoleAuth(func(w http.ResponseWriter, r *http.Request, p *contracts.AuthPrincipal) {
			out := map[string]any{
				"current_group_id": p.GroupID,
				"role":             p.Attributes["role"],
				"is_admin":         p.Admin,
			}
			var groups []store.BuiltinGroupInfo
			if p.TokenType == "session" {
				user, memberships, err := cp.BuiltinAuth.GetUserProfile(r.Context(), p.SubjectID)
				if err != nil {
					writeStoreError(w, err)
					return
				}
				out["user"], groups = user, memberships
			}
			// A key has one workspace and no account, and an administrator may have switched
			// into a workspace they are not a member of.
			if !slices.ContainsFunc(groups, func(g store.BuiltinGroupInfo) bool { return g.GroupID == p.GroupID }) {
				g, err := cp.BuiltinAuth.GetGroup(r.Context(), p.GroupID)
				if err != nil {
					writeStoreError(w, err)
					return
				}
				g.Role = p.Attributes["role"]
				groups = append(groups, *g)
			}
			out["groups"] = groups
			if p.Admin {
				// Lets the Console say which workspace is the administrators' own.
				adminGroup, err := cp.BuiltinAuth.AdminGroupID(r.Context())
				if err != nil {
					writeStoreError(w, err)
					return
				}
				out["admin_group_id"] = adminGroup
			}
			writeJSON(w, http.StatusOK, out)
		}).ServeHTTP(w, r)

	case path == "/sandbox" && r.Method == http.MethodGet:
		cp.pluginAuth(cp.withConsoleAuth(func(w http.ResponseWriter, r *http.Request, _ *contracts.AuthPrincipal) {
			// Which sandbox the installation runs, and the most it gives one, decide what an
			// environment or a vault can offer, so everyone who builds agents may know them
			// without seeing the cluster. A plugin asks before it hands a session a file that
			// only a sandbox can open.
			out := map[string]any{"online": false, "provider": "", "max_resources": contracts.SandboxMostResources(cp.SandboxMaxResources)}
			if cp.Cluster != nil {
				instances, _, err := cp.Cluster.List(r.Context())
				if err != nil {
					writeStoreError(w, err)
					return
				}
				for _, in := range instances {
					if in.Role == store.ClusterRoleDispatcher && in.Status == "up" {
						out["online"] = true
						if in.Provider != "" {
							out["provider"] = in.Provider
							break
						}
					}
				}
			}
			writeJSON(w, http.StatusOK, out)
		})).ServeHTTP(w, r)

	case path == "/workspaces" && r.Method == http.MethodGet:
		cp.withConsoleAuth(func(w http.ResponseWriter, r *http.Request, p *contracts.AuthPrincipal) {
			if !requireAdmin(w, p, "list the spaces") {
				return
			}
			list, err := cp.BuiltinAuth.ListWorkspaces(r.Context())
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": list})
		}).ServeHTTP(w, r)

	case path == "/groups" && r.Method == http.MethodPost:
		cp.withAdminAccount("create spaces", func(w http.ResponseWriter, r *http.Request, p *contracts.AuthPrincipal) {
			var req struct {
				Name    string `json:"name"`
				WithKey bool   `json:"with_key"`
			}
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil {
				writeAPIError(w, http.StatusBadRequest, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "invalid JSON"))
				return
			}
			grp, err := cp.BuiltinAuth.CreateGroup(r.Context(), p.SubjectID, req.Name)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			out := struct {
				*store.BuiltinGroupInfo
				FirstKey *store.BuiltinAPIKeyCreated `json:"first_key,omitempty"`
			}{BuiltinGroupInfo: grp}
			if req.WithKey {
				// Giving someone access is one step: the new workspace comes with the key to hand
				// over, named like the workspace.
				if out.FirstKey, err = cp.BuiltinAuth.CreateAPIKey(r.Context(), grp.GroupID, p.SubjectID, grp.GroupName, 0); err != nil {
					writeStoreError(w, err)
					return
				}
			}
			writeJSON(w, http.StatusOK, out)
		}).ServeHTTP(w, r)

	case strings.HasPrefix(path, "/groups/"):
		cp.handleConsoleGroup(w, r, strings.Split(strings.TrimPrefix(path, "/groups/"), "/"))

	case path == "/api_keys" && r.Method == http.MethodGet:
		cp.withAdminAccount("manage API keys", func(w http.ResponseWriter, r *http.Request, p *contracts.AuthPrincipal) {
			keys, err := cp.BuiltinAuth.ListAPIKeys(r.Context(), p.GroupID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": keys})
		}).ServeHTTP(w, r)

	case path == "/api_keys" && r.Method == http.MethodPost:
		cp.withAdminAccount("manage API keys", func(w http.ResponseWriter, r *http.Request, p *contracts.AuthPrincipal) {
			var req struct {
				Name  string `json:"name"`
				TTLMs int64  `json:"ttl_ms"`
			}
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
				writeAPIError(w, http.StatusBadRequest, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "invalid JSON"))
				return
			}
			created, err := cp.BuiltinAuth.CreateAPIKey(r.Context(), p.GroupID, p.SubjectID, req.Name, req.TTLMs)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, created)
		}).ServeHTTP(w, r)

	case strings.HasPrefix(path, "/api_keys/") && r.Method == http.MethodDelete:
		cp.withAdminAccount("manage API keys", func(w http.ResponseWriter, r *http.Request, p *contracts.AuthPrincipal) {
			keyID := strings.TrimPrefix(path, "/api_keys/")
			if keyID == "" {
				writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown console route"))
				return
			}
			if err := cp.BuiltinAuth.RevokeAPIKey(r.Context(), p.GroupID, keyID); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"revoked": true, "key_id": keyID})
		}).ServeHTTP(w, r)

	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown console route"))
	}
}

// handleConsoleGroup serves one workspace, named in the path: /groups/{group_id},
// its /members and /members/{user_id}. An administrator account may name any workspace.
func (cp *ControlPlane) handleConsoleGroup(w http.ResponseWriter, r *http.Request, segs []string) {
	groupID := segs[0]
	readJSON := func(w http.ResponseWriter, r *http.Request, into any) bool {
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(into); err != nil {
			writeAPIError(w, http.StatusBadRequest, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "invalid JSON"))
			return false
		}
		return true
	}
	// A workspace that does not exist is 404 on every route below.
	inGroup := func(what string, next func(http.ResponseWriter, *http.Request, *store.BuiltinGroupInfo)) {
		cp.withAdminAccount(what, func(w http.ResponseWriter, r *http.Request, _ *contracts.AuthPrincipal) {
			g, err := cp.BuiltinAuth.GetGroup(r.Context(), groupID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			next(w, r, g)
		}).ServeHTTP(w, r)
	}

	switch {
	case len(segs) == 1 && r.Method == http.MethodGet:
		inGroup("manage spaces", func(w http.ResponseWriter, r *http.Request, g *store.BuiltinGroupInfo) {
			writeJSON(w, http.StatusOK, g)
		})

	case len(segs) == 1 && r.Method == http.MethodPatch:
		inGroup("rename spaces", func(w http.ResponseWriter, r *http.Request, _ *store.BuiltinGroupInfo) {
			var req struct {
				Name string `json:"name"`
			}
			if !readJSON(w, r, &req) {
				return
			}
			g, err := cp.BuiltinAuth.RenameGroup(r.Context(), groupID, req.Name)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, g)
		})

	case len(segs) == 1 && r.Method == http.MethodDelete:
		inGroup("delete spaces", func(w http.ResponseWriter, r *http.Request, _ *store.BuiltinGroupInfo) {
			if err := cp.BuiltinAuth.DeleteGroup(r.Context(), groupID); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"id": groupID, "type": "group_deleted"})
		})

	case len(segs) == 2 && segs[1] == "members" && r.Method == http.MethodGet:
		inGroup("manage members", func(w http.ResponseWriter, r *http.Request, _ *store.BuiltinGroupInfo) {
			members, err := cp.BuiltinAuth.ListGroupMembers(r.Context(), groupID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": members})
		})

	case len(segs) == 2 && segs[1] == "members" && r.Method == http.MethodPost:
		inGroup("manage members", func(w http.ResponseWriter, r *http.Request, _ *store.BuiltinGroupInfo) {
			var req struct {
				Email string `json:"email"`
				Role  string `json:"role"`
			}
			if !readJSON(w, r, &req) {
				return
			}
			mem, err := cp.BuiltinAuth.AddGroupMember(r.Context(), groupID, req.Email, req.Role)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, mem)
		})

	case len(segs) == 3 && segs[1] == "members" && r.Method == http.MethodPatch:
		inGroup("manage members", func(w http.ResponseWriter, r *http.Request, _ *store.BuiltinGroupInfo) {
			var req struct {
				Role string `json:"role"`
			}
			if !readJSON(w, r, &req) {
				return
			}
			mem, err := cp.BuiltinAuth.SetGroupMemberRole(r.Context(), groupID, segs[2], req.Role)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, mem)
		})

	case len(segs) == 3 && segs[1] == "members" && r.Method == http.MethodDelete:
		inGroup("manage members", func(w http.ResponseWriter, r *http.Request, _ *store.BuiltinGroupInfo) {
			if err := cp.BuiltinAuth.RemoveGroupMember(r.Context(), groupID, segs[2]); err != nil {
				writeStoreError(w, err)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		})

	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown console route"))
	}
}

// -----------------------------------------------------------------------------
// Northbound REST & SSE Routing (/cma/v1/* & /v1/*)
// -----------------------------------------------------------------------------

func (cp *ControlPlane) routeDialectAPI(w http.ResponseWriter, r *http.Request) {
	var dialect contracts.Dialect
	var sub string
	switch {
	case strings.HasPrefix(r.URL.Path, "/cma/v1/"):
		dialect = contracts.DialectCMA
		sub = "/" + strings.TrimPrefix(r.URL.Path, "/cma/v1/")
	case strings.HasPrefix(r.URL.Path, "/v1/"):
		dialect = contracts.DialectMA
		sub = "/" + strings.TrimPrefix(r.URL.Path, "/v1/")
	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown API prefix"))
		return
	}
	sub = strings.TrimSuffix(sub, "/")
	if sub == "" {
		sub = "/"
	}

	segs := strings.Split(strings.TrimPrefix(sub, "/"), "/")
	// Only what routes lists is served, so the list cannot fall behind the handlers.
	if known, allowed := routed(r.Method, sub); !known {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "route not found"))
		return
	} else if !allowed {
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, fmt.Sprintf("method %s not allowed on %s", r.Method, r.URL.Path)))
		return
	}

	switch segs[0] {
	case "agents":
		cp.handleAgents(w, r, dialect, segs[1:])
	case "skills":
		cp.handleSkills(w, r, dialect, segs[1:])
	case "files":
		cp.handleFiles(w, r, dialect, segs[1:])
	case "vaults":
		cp.handleVaults(w, r, dialect, segs[1:])
	case "memory_stores":
		cp.handleMemoryStores(w, r, dialect, segs[1:])
	case "environments":
		cp.handleEnvironments(w, r, dialect, segs[1:])
	case "sessions":
		cp.handleSessions(w, r, dialect, segs[1:])
	case "webhook_endpoints":
		cp.handleWebhookEndpoints(w, r, dialect, segs[1:])
	case "webhooks":
		cp.handleWebhooks(w, r, dialect, segs[1:])
	case "usage":
		cp.handleUsage(w, r, dialect, segs[1:])
	case "edge_dispatchers":
		p, _ := PrincipalFromContext(r.Context())
		if requireAdmin(w, p, "manage edge dispatchers") {
			cp.handleEdgeDispatchers(w, r, p.GroupID, segs[1:])
		}
	case "cluster":
		cp.handleCluster(w, r, dialect, segs[1:])
	case "automations":
		cp.handleAutomations(w, r, dialect, segs[1:])
	case "channels":
		cp.handleChannels(w, r, dialect, segs[1:])
	case "plugins":
		if dialect == contracts.DialectCMA {
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "plugins is only available on /v1"))
			return
		}
		cp.handlePlugins(w, r, segs[1:])
	case "models":
		cp.handleModels(w, r, dialect, segs[1:])
	case "templates":
		cp.handleTemplates(w, r, dialect, segs[1:])
	case "model_catalog":
		// The public catalog of models, searched here for the administrator who says which
		// of its models a connected model is.
		p, _ := PrincipalFromContext(r.Context())
		if dialect == contracts.DialectCMA || cp.Models == nil {
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "model_catalog is only available on /v1"))
		} else if requireAdmin(w, p, "search the model catalog") {
			writeJSON(w, http.StatusOK, map[string]any{"data": cp.Models.SearchCatalog(r.Context(), r.URL.Query().Get("q"))})
		}
	case "model_configs":
		if dialect == contracts.DialectCMA {
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "model_configs is only available on /v1"))
			return
		}
		cp.handleModelConfigs(w, r, segs[1:])
	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, fmt.Sprintf("Unknown resource %q.", segs[0])))
	}
}

func checkQueryParams(r *http.Request, dialect contracts.Dialect, allowed ...string) error {
	if dialect != contracts.DialectCMA {
		return nil
	}
	allowMap := make(map[string]bool, len(allowed)+1)
	allowMap["beta"] = true // CMA beta=true header/query parameter swallowed cleanly
	for _, a := range allowed {
		allowMap[a] = true
	}
	for k := range r.URL.Query() {
		if !allowMap[k] {
			return &store.InvalidInputError{Message: fmt.Sprintf("Query parameter %q is outside CMA.", k)}
		}
	}
	return nil
}

func readBodyLimited(r *http.Request) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, 16<<20))
	if err != nil {
		return nil, &store.InvalidInputError{Message: "failed to read request body"}
	}
	return b, nil
}

func isoMs(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

func isoPtr(ms *int64) any {
	if ms == nil || *ms == 0 {
		return nil
	}
	return isoMs(*ms)
}

// -----------------------------------------------------------------------------
// Agents
// -----------------------------------------------------------------------------

// normalizeAgentModelField puts the agent's model in its object form, and refuses a model
// no turn could run on: one that is not connected, or is switched off.
func (cp *ControlPlane) normalizeAgentModelField(ctx context.Context, groupID string, obj *store.OrderedObject) error {
	rawModel, ok := obj.Fields["model"]
	if !ok || len(rawModel) == 0 || string(rawModel) == "null" {
		return nil
	}
	var modelStr string
	if json.Unmarshal(rawModel, &modelStr) == nil {
		modelStr = strings.TrimSpace(modelStr)
		if modelStr == "" {
			return &store.InvalidInputError{Message: "model string cannot be empty"}
		}
		b, err := json.Marshal(struct {
			ID string `json:"id"`
		}{ID: modelStr})
		if err != nil {
			return err
		}
		obj.Set("model", b)
	}
	var model struct{ ID string }
	if json.Unmarshal(obj.Fields["model"], &model) != nil || model.ID == "" || cp.Models == nil {
		return nil
	}
	v, err := cp.Models.Get(ctx, groupID, model.ID)
	if status, _ := store.ToAPIError(err); err != nil && status != http.StatusNotFound {
		return err
	}
	if err != nil || !v.Enabled {
		return &store.InvalidInputError{Message: fmt.Sprintf("model %q is not connected, or is switched off", model.ID)}
	}
	return nil
}

func (cp *ControlPlane) validateAndPinAgentHarness(obj *store.OrderedObject) error {
	if cp.Harnesses == nil {
		return nil
	}
	var hid, hver string
	if rawH, hasH := obj.Fields["harness"]; hasH && len(rawH) > 0 && string(rawH) != "null" {
		var hObj map[string]any
		if err := json.Unmarshal(rawH, &hObj); err != nil || hObj == nil {
			return &store.InvalidInputError{Message: "harness must be a JSON object"}
		}
		idVal, ok := hObj["id"].(string)
		if !ok || strings.TrimSpace(idVal) == "" {
			return &store.InvalidInputError{Message: "harness.id must be a non-empty string"}
		}
		hid = strings.TrimSpace(idVal)
		if vRaw, hasV := hObj["version"]; hasV && vRaw != nil {
			vStr, ok := vRaw.(string)
			if !ok || strings.TrimSpace(vStr) == "" {
				return &store.InvalidInputError{Message: "harness.version must be a non-empty string"}
			}
			hver = strings.TrimSpace(vStr)
		}
	}
	decl, ok := cp.Harnesses.Get(hid, hver)
	if !ok {
		return &store.InvalidInputError{Message: fmt.Sprintf("unknown harness %q version %q", hid, hver)}
	}
	pinned, err := json.Marshal(struct {
		ID      string `json:"id"`
		Version string `json:"version"`
	}{ID: decl.ID, Version: decl.Version})
	if err != nil {
		return err
	}
	obj.Set("harness", contracts.RawJSON(pinned))
	return nil
}

func (cp *ControlPlane) normalizeAndPinAgentSkills(ctx context.Context, groupID string, obj *store.OrderedObject) error {
	rawSkills, ok := obj.Fields["skills"]
	if !ok || len(rawSkills) == 0 || string(rawSkills) == "null" {
		return nil
	}
	var items []map[string]any
	if err := json.Unmarshal(rawSkills, &items); err != nil {
		return &store.InvalidInputError{Message: "skills must be a JSON array"}
	}
	if len(items) == 0 {
		return nil
	}
	if cp.Skills == nil {
		return &store.InvalidInputError{Message: "skills store is not configured"}
	}
	canonical := make([]map[string]any, 0, len(items))
	for i, item := range items {
		skID, _ := item["skill_id"].(string)
		skName, _ := item["name"].(string)
		skType, _ := item["type"].(string)
		skVer, _ := item["version"].(string)
		skID = strings.TrimSpace(skID)
		skName = strings.TrimSpace(skName)
		skVer = strings.TrimSpace(skVer)
		lookup := skID
		if lookup == "" {
			lookup = skName
		}
		if lookup == "" {
			return &store.InvalidInputError{Message: fmt.Sprintf("skills[%d] requires skill_id or name", i)}
		}
		if skType == "anthropic" {
			return &store.InvalidInputError{Message: fmt.Sprintf("builtin anthropic skill %q is not installed; upload a custom skill instead", lookup)}
		}
		head, err := cp.Skills.GetSkillByIDOrName(ctx, groupID, lookup)
		if err != nil {
			return &store.InvalidInputError{Message: fmt.Sprintf("skills[%d] %q not found", i, lookup)}
		}
		verRec, err := cp.Skills.GetSkillVersion(ctx, groupID, head.SkillID, skVer)
		if err != nil {
			return &store.InvalidInputError{Message: fmt.Sprintf("skills[%d] %q version %q not found", i, lookup, skVer)}
		}
		srcType := head.SourceType
		if srcType == "" {
			srcType = "custom"
		}
		canonical = append(canonical, map[string]any{
			"type":     srcType,
			"skill_id": head.SkillID,
			"name":     head.Name,
			"version":  verRec.ID,
		})
	}
	b, err := json.Marshal(canonical)
	if err != nil {
		return err
	}
	obj.Set("skills", contracts.RawJSON(b))
	return nil
}

func projectAgentSkillsForWire(parsed map[string]any) {
	rawSkills, ok := parsed["skills"].([]any)
	if !ok {
		return
	}
	projected := make([]any, 0, len(rawSkills))
	for _, item := range rawSkills {
		m, ok := item.(map[string]any)
		if !ok {
			projected = append(projected, item)
			continue
		}
		if sid, ok := m["skill_id"].(string); ok && sid != "" {
			typ, _ := m["type"].(string)
			if typ == "" {
				typ = "custom"
			}
			ver, _ := m["version"].(string)
			projected = append(projected, map[string]any{
				"type":     typ,
				"skill_id": sid,
				"version":  ver,
			})
			continue
		}
		projected = append(projected, m)
	}
	parsed["skills"] = projected
}

func presentAgent(rec *store.AgentHeadRecord, dialect contracts.Dialect) map[string]any {
	var parsed map[string]any
	_ = json.Unmarshal(rec.Body, &parsed)
	if parsed == nil {
		parsed = map[string]any{}
	}
	if dialect == contracts.DialectCMA {
		delete(parsed, "harness")
	}
	projectAgentSkillsForWire(parsed)
	parsed["type"] = "agent"
	parsed["id"] = rec.AgentID
	parsed["version"] = rec.Version
	parsed["created_at"] = isoMs(rec.CreatedAt)
	parsed["updated_at"] = isoMs(rec.UpdatedAt)
	parsed["archived_at"] = isoPtr(rec.ArchivedAt)
	return parsed
}

// checkAgentCredentials checks an agent's vault_ids and credentials: well formed, and the
// vaults exist in the workspace and are not archived.
func (cp *ControlPlane) checkAgentCredentials(ctx context.Context, groupID string, obj *store.OrderedObject) error {
	raw, err := obj.MarshalRaw()
	if err != nil {
		return err
	}
	vaultIDs, _, err := store.AgentCredentials(raw)
	if err != nil || len(vaultIDs) == 0 || cp.Vaults == nil {
		return err
	}
	return cp.Vaults.VerifyActiveVaults(ctx, groupID, vaultIDs)
}

func (cp *ControlPlane) handleAgents(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, rest []string) {
	p, _ := PrincipalFromContext(r.Context())
	switch len(rest) {
	case 0:
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect, "limit", "page", "include_archived"); err != nil {
				writeStoreError(w, err)
				return
			}
			inc := r.URL.Query().Get("include_archived") == "true"
			lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			list, err := cp.Agents.ListAgents(r.Context(), p.GroupID, inc, lim)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			out := make([]map[string]any, 0, len(list))
			for i := range list {
				out = append(out, presentAgent(&list[i], dialect))
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_page": nil})
			return
		}
		if r.Method == http.MethodPost {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			raw, err := readBodyLimited(r)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			if err := contracts.ValidateCreateAgentRequest(dialect, raw); err != nil {
				writeStoreError(w, err)
				return
			}
			rec, err := cp.Agents.CreateOrUpdateAgent(r.Context(), p.GroupID, "", nil, func(agentID string, version int64) (contracts.RawJSON, error) {
				obj, err := store.ParseOrderedObject(raw)
				if err != nil {
					return nil, &store.InvalidInputError{Message: "invalid JSON object"}
				}
				if err := cp.normalizeAgentModelField(r.Context(), p.GroupID, obj); err != nil {
					return nil, err
				}
				if err := cp.validateAndPinAgentHarness(obj); err != nil {
					return nil, err
				}
				if err := cp.normalizeAndPinAgentSkills(r.Context(), p.GroupID, obj); err != nil {
					return nil, err
				}
				if err := cp.checkAgentCredentials(r.Context(), p.GroupID, obj); err != nil {
					return nil, err
				}
				idB, _ := json.Marshal(agentID)
				verB, _ := json.Marshal(version)
				obj.Set("id", idB)
				obj.Set("version", verB)
				return obj.MarshalRaw()
			})
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentAgent(rec, dialect))
			return
		}
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))

	case 1:
		agentID := rest[0]
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect, "version"); err != nil {
				writeStoreError(w, err)
				return
			}
			var verPtr *int64
			if vs := r.URL.Query().Get("version"); vs != "" {
				v, err := strconv.ParseInt(vs, 10, 64)
				if err != nil || v < 1 {
					writeStoreError(w, &store.InvalidInputError{Message: "version must be a positive integer"})
					return
				}
				verPtr = &v
			}
			rec, err := cp.Agents.GetAgentHead(r.Context(), p.GroupID, agentID, verPtr)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentAgent(rec, dialect))
			return
		}
		if code, env := contracts.ValidateResourceUpdateMethod(dialect, r.Method); env != nil {
			writeAPIError(w, code, *env)
			return
		}
		if err := checkQueryParams(r, dialect); err != nil {
			writeStoreError(w, err)
			return
		}
		raw, err := readBodyLimited(r)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		if err := contracts.ValidateUpdateAgentRequest(dialect, raw); err != nil {
			writeStoreError(w, err)
			return
		}
		var expectedVer *int64
		var verProbe struct {
			Version *int64 `json:"version"`
		}
		if json.Unmarshal(raw, &verProbe) == nil && verProbe.Version != nil {
			expectedVer = verProbe.Version
		}
		rec, err := cp.Agents.CreateOrUpdateAgent(r.Context(), p.GroupID, agentID, expectedVer, func(id string, version int64) (contracts.RawJSON, error) {
			cur, err := cp.Agents.GetAgentHead(r.Context(), p.GroupID, id, nil)
			if err != nil {
				return nil, err
			}
			baseObj, err := store.ParseOrderedObject(cur.Body)
			if err != nil {
				return nil, err
			}
			updObj, err := store.ParseOrderedObject(raw)
			if err != nil {
				return nil, &store.InvalidInputError{Message: "invalid update JSON object"}
			}
			for _, k := range updObj.Keys {
				if k == "id" || k == "version" {
					continue
				}
				baseObj.Set(k, updObj.Fields[k])
			}
			if err := cp.normalizeAgentModelField(r.Context(), p.GroupID, baseObj); err != nil {
				return nil, err
			}
			if err := cp.validateAndPinAgentHarness(baseObj); err != nil {
				return nil, err
			}
			if err := cp.normalizeAndPinAgentSkills(r.Context(), p.GroupID, baseObj); err != nil {
				return nil, err
			}
			if err := cp.checkAgentCredentials(r.Context(), p.GroupID, baseObj); err != nil {
				return nil, err
			}
			idB, _ := json.Marshal(id)
			verB, _ := json.Marshal(version)
			baseObj.Set("id", idB)
			baseObj.Set("version", verB)
			return baseObj.MarshalRaw()
		})
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, presentAgent(rec, dialect))

	case 2:
		if rest[1] == "archive" && r.Method == http.MethodPost {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			rec, err := cp.Agents.ArchiveAgent(r.Context(), p.GroupID, rest[0])
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentAgent(rec, dialect))
			return
		}
		if rest[1] == "connect" && r.Method == http.MethodPost {
			cp.createAgentConnect(w, r, dialect, p.GroupID, rest[0])
			return
		}
		if rest[1] == "versions" && r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect, "limit", "page"); err != nil {
				writeStoreError(w, err)
				return
			}
			lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			list, next, err := cp.Agents.ListAgentVersions(r.Context(), p.GroupID, rest[0], lim, r.URL.Query().Get("page"))
			if err != nil {
				writeStoreError(w, err)
				return
			}
			out := make([]map[string]any, 0, len(list))
			for i := range list {
				out = append(out, presentAgent(&list[i], dialect))
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_page": nextPageValue(next)})
			return
		}
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown agent endpoint"))

	case 3:
		if rest[1] == "connect" && r.Method == http.MethodGet {
			cp.getAgentConnect(w, r, dialect, p.GroupID, rest[0], rest[2])
			return
		}
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown agent endpoint"))

	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown agent endpoint"))
	}
}

// -----------------------------------------------------------------------------
// Environments
// -----------------------------------------------------------------------------

func validateRawNetworkingJSON(raw contracts.RawJSON) error {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	var nw map[string]any
	if err := json.Unmarshal(raw, &nw); err != nil || nw == nil {
		return &store.InvalidInputError{Message: "environment networking must be a JSON object"}
	}
	if tRaw, exists := nw["type"]; exists && tRaw != nil {
		tStr, ok := tRaw.(string)
		if !ok || (tStr != "" && tStr != "unrestricted" && tStr != "limited") {
			return &store.InvalidInputError{Message: fmt.Sprintf("unsupported networking type %q", fmt.Sprint(tRaw))}
		}
	}
	if v, exists := nw["allow_mcp_servers"]; exists && v != nil {
		if _, ok := v.(bool); !ok {
			return &store.InvalidInputError{Message: "allow_mcp_servers must be a boolean"}
		}
	}
	if v, exists := nw["allow_package_managers"]; exists && v != nil {
		if _, ok := v.(bool); !ok {
			return &store.InvalidInputError{Message: "allow_package_managers must be a boolean"}
		}
	}
	return nil
}

// environmentKindAndNetworking reads from a new environment's config its kind and, when
// the request states no networking beside the config, the networking in it.
func environmentKindAndNetworking(config, networking contracts.RawJSON) (string, contracts.RawJSON) {
	kind := "cloud"
	var c struct {
		Type       string            `json:"type"`
		Networking contracts.RawJSON `json:"networking"`
	}
	if len(config) > 0 && json.Unmarshal(config, &c) == nil {
		if c.Type != "" {
			kind = c.Type
		}
		if len(networking) == 0 && len(c.Networking) > 0 {
			networking = c.Networking
		}
	}
	return kind, networking
}

func presentEnvironment(rec *store.EnvironmentRecord) map[string]any {
	var cfg, net, meta any
	_ = json.Unmarshal(rec.ConfigJSON, &cfg)
	_ = json.Unmarshal(rec.NetworkingJSON, &net)
	_ = json.Unmarshal(rec.MetadataJSON, &meta)
	if cfg == nil {
		cfg = map[string]any{}
	}
	if net == nil {
		net = map[string]any{"type": "limited"}
	}
	if meta == nil {
		meta = map[string]any{}
	}
	out := map[string]any{
		"type":        "environment",
		"id":          rec.EnvID,
		"name":        rec.Name,
		"description": rec.Description,
		"kind":        rec.Kind,
		"config":      cfg,
		"networking":  net,
		"metadata":    meta,
		"created_at":  isoMs(rec.CreatedAt),
		"updated_at":  isoMs(rec.UpdatedAt),
		"archived_at": isoPtr(rec.ArchivedAt),
	}
	if rec.ActiveBuildID != "" {
		out["active_build_id"] = rec.ActiveBuildID
	}
	if rec.LatestBuildID != "" {
		out["latest_build_id"] = rec.LatestBuildID
	}
	return out
}

func (cp *ControlPlane) handleEnvironments(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, rest []string) {
	p, _ := PrincipalFromContext(r.Context())
	switch len(rest) {
	case 0:
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect, "limit", "page", "include_archived"); err != nil {
				writeStoreError(w, err)
				return
			}
			inc := r.URL.Query().Get("include_archived") == "true"
			lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			list, err := cp.Envs.List(r.Context(), p.GroupID, inc, lim)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			out := make([]map[string]any, 0, len(list))
			for i := range list {
				out = append(out, presentEnvironment(&list[i]))
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_page": nil})
			return
		}
		if r.Method == http.MethodPost {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			raw, err := readBodyLimited(r)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			if err := contracts.ValidateCreateEnvironmentRequest(raw); err != nil {
				writeStoreError(w, err)
				return
			}
			var req struct {
				Name        string            `json:"name"`
				Description string            `json:"description"`
				Config      contracts.RawJSON `json:"config"`
				Networking  contracts.RawJSON `json:"networking"`
				Metadata    contracts.RawJSON `json:"metadata"`
			}
			if uErr := json.Unmarshal(raw, &req); uErr != nil {
				writeStoreError(w, &store.InvalidInputError{Message: fmt.Sprintf("invalid environment payload: %v", uErr)})
				return
			}
			kind, networking := environmentKindAndNetworking(req.Config, req.Networking)
			req.Networking = networking
			if err := validateRawNetworkingJSON(req.Networking); err != nil {
				writeStoreError(w, err)
				return
			}
			if err := cp.resourcesWithin(req.Config); err != nil {
				writeStoreError(w, err)
				return
			}
			rec, err := cp.Envs.Create(r.Context(), p.GroupID, req.Name, req.Description, kind, req.Config, req.Networking, req.Metadata)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			// Saving an environment that lists software starts its build.
			if cp.EnvBuilds != nil && contracts.EnvironmentBuildSpecFromConfig(rec.ConfigJSON).HasSoftware() {
				if _, err := cp.EnvBuilds.CreateBuild(r.Context(), p.GroupID, rec.EnvID, false); err != nil {
					writeStoreError(w, err)
					return
				}
				if rec, err = cp.Envs.Get(r.Context(), p.GroupID, rec.EnvID); err != nil {
					writeStoreError(w, err)
					return
				}
			}
			writeJSON(w, http.StatusOK, presentEnvironment(rec))
			return
		}
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))

	case 1:
		envID := rest[0]
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			rec, err := cp.Envs.Get(r.Context(), p.GroupID, envID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentEnvironment(rec))
			return
		}
		if r.Method == http.MethodDelete {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			if err := cp.Envs.Delete(r.Context(), p.GroupID, envID); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"type": "environment_deleted", "id": envID})
			return
		}
		if code, env := contracts.ValidateResourceUpdateMethod(dialect, r.Method); env != nil {
			writeAPIError(w, code, *env)
			return
		}
		if err := checkQueryParams(r, dialect); err != nil {
			writeStoreError(w, err)
			return
		}
		raw, err := readBodyLimited(r)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		if err := contracts.ValidateUpdateEnvironmentRequest(raw); err != nil {
			writeStoreError(w, err)
			return
		}
		var req struct {
			Name        *string            `json:"name"`
			Description *string            `json:"description"`
			Config      *contracts.RawJSON `json:"config"`
			Networking  *contracts.RawJSON `json:"networking"`
			Metadata    *contracts.RawJSON `json:"metadata"`
		}
		if uErr := json.Unmarshal(raw, &req); uErr != nil {
			writeStoreError(w, &store.InvalidInputError{Message: fmt.Sprintf("invalid environment update payload: %v", uErr)})
			return
		}
		if req.Config != nil {
			if err := cp.resourcesWithin(*req.Config); err != nil {
				writeStoreError(w, err)
				return
			}
		}
		if req.Networking != nil {
			if err := validateRawNetworkingJSON(*req.Networking); err != nil {
				writeStoreError(w, err)
				return
			}
		} else if req.Config != nil {
			var c struct {
				Networking contracts.RawJSON `json:"networking"`
			}
			if json.Unmarshal(*req.Config, &c) == nil && len(c.Networking) > 0 && string(c.Networking) != "null" {
				nwCopy := c.Networking
				req.Networking = &nwCopy
			}
		}
		var before contracts.EnvironmentBuildSpec
		if cp.EnvBuilds != nil && req.Config != nil {
			prev, pErr := cp.Envs.Get(r.Context(), p.GroupID, envID)
			if pErr != nil {
				writeStoreError(w, pErr)
				return
			}
			before = contracts.EnvironmentBuildSpecFromConfig(prev.ConfigJSON)
		}
		rec, err := cp.Envs.Update(r.Context(), p.GroupID, envID, req.Name, req.Description, req.Config, req.Networking, req.Metadata)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		// A save that changes the software starts its build; one that removes it sends new
		// sessions back to the installation's image. Anything else changes no build.
		if cp.EnvBuilds != nil && req.Config != nil {
			after := contracts.EnvironmentBuildSpecFromConfig(rec.ConfigJSON)
			if !before.SameSoftware(after) {
				if after.HasSoftware() {
					_, err = cp.EnvBuilds.CreateBuild(r.Context(), p.GroupID, rec.EnvID, false)
				} else {
					err = cp.EnvBuilds.ClearBuilds(r.Context(), p.GroupID, rec.EnvID)
				}
				if err == nil {
					rec, err = cp.Envs.Get(r.Context(), p.GroupID, rec.EnvID)
				}
				if err != nil {
					writeStoreError(w, err)
					return
				}
			}
		}
		writeJSON(w, http.StatusOK, presentEnvironment(rec))

	default:
		if len(rest) >= 2 && rest[1] == "builds" {
			cp.handleEnvironmentBuilds(w, r, dialect, p.GroupID, rest[0], rest[2:])
			return
		}
		if len(rest) == 2 && rest[1] == "archive" && r.Method == http.MethodPost {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			rec, err := cp.Envs.Archive(r.Context(), p.GroupID, rest[0])
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentEnvironment(rec))
			return
		}
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown environment endpoint"))
	}
}

// -----------------------------------------------------------------------------
// Sessions & Events & SSE
// -----------------------------------------------------------------------------

func (cp *ControlPlane) presentSession(ctx context.Context, rec *store.SessionMetadataRecord, dialect contracts.Dialect) map[string]any {
	var meta, res any
	_ = json.Unmarshal(rec.MetadataJSON, &meta)
	_ = json.Unmarshal(rec.ResourcesJSON, &res)
	if meta == nil {
		meta = map[string]any{}
	}
	if res == nil {
		res = []any{}
	}
	status := "idle"
	if rec.MainHead.Status == contracts.ThreadStatusRunning || rec.MainHead.Status == contracts.ThreadStatusYielded {
		status = "running"
	} else if rec.ExternalStatus == "terminated" || rec.ArchivedAt != nil {
		status = "terminated"
	}
	var agentObj any
	if agentRaw, err := cp.Agents.GetAgent(ctx, rec.GroupID, contracts.AgentRef{ID: rec.AgentID, Version: &rec.AgentVersion}); err == nil && len(agentRaw) > 0 {
		var m map[string]any
		if json.Unmarshal(agentRaw, &m) == nil {
			m["type"] = "agent"
			if dialect == contracts.DialectCMA {
				delete(m, "harness")
			}
			projectAgentSkillsForWire(m)
			agentObj = m
		}
	}
	var title any
	if rec.Title != "" {
		title = rec.Title
	}
	var usageVal any
	if dialect == contracts.DialectMA {
		// list_cost is what the session has used at its model's price, null when the model
		// has none.
		var listCost any
		if usd := cp.Sessions.ListCost(ctx, rec); usd != nil {
			listCost = map[string]any{"amount": strconv.FormatFloat(*usd, 'f', 6, 64), "currency": "USD"}
		}
		usageVal = struct {
			store.SessionUsageSnapshot
			ListCost any `json:"list_cost"`
		}{rec.Usage, listCost}
	}
	var vaultIDs []string
	_ = json.Unmarshal(rec.VaultIDsJSON, &vaultIDs)
	if vaultIDs == nil {
		vaultIDs = []string{}
	}
	var budgetVal any
	if rawB := strings.TrimSpace(string(rec.BudgetJSON)); rawB != "" && rawB != "null" {
		var bObj any
		if json.Unmarshal([]byte(rawB), &bObj) == nil {
			budgetVal = bObj
		}
	}
	outcomes, oErr := cp.Sessions.DeriveSessionOutcomes(ctx, rec.SessionID, dialect)
	if oErr != nil || outcomes == nil {
		outcomes = []store.OutcomeEvaluationResource{}
	}
	var activeSeconds float64
	if cp.UsageSegments != nil {
		if ms, sErr := cp.UsageSegments.SessionActiveMs(ctx, rec.SessionID, 0); sErr == nil {
			activeSeconds = float64(ms) / 1000.0
		}
	}
	endMs := time.Now().UTC().UnixMilli()
	if status == "terminated" {
		if rec.ArchivedAt != nil {
			endMs = *rec.ArchivedAt
		} else {
			endMs = rec.UpdatedAt
		}
	}
	durSec := float64(endMs-rec.CreatedAt) / 1000.0
	if durSec < 0 {
		durSec = 0
	}
	var parentSessionVal any
	if rec.ParentSessionID != "" {
		parentSessionVal = rec.ParentSessionID
	}
	out := map[string]any{
		"type":                "session",
		"id":                  rec.SessionID,
		"agent":               agentObj,
		"environment_id":      rec.EnvironmentID,
		"status":              status,
		"title":               title,
		"metadata":            meta,
		"resources":           res,
		"budget":              budgetVal,
		"outcome_evaluations": outcomes,
		"stats": map[string]any{
			"active_seconds":   activeSeconds,
			"duration_seconds": durSec,
		},
		"vault_ids":   vaultIDs,
		"usage":       usageVal,
		"created_at":  isoMs(rec.CreatedAt),
		"updated_at":  isoMs(rec.UpdatedAt),
		"archived_at": isoPtr(rec.ArchivedAt),
	}
	if rec.ParentSessionID != "" {
		out["parent_session_id"] = parentSessionVal
	} else if dialect == contracts.DialectMA {
		out["parent_session_id"] = nil
	}
	if dialect == contracts.DialectMA && rec.ModelAlias != "" {
		out["model_alias"] = rec.ModelAlias
	}
	return out
}

func parseAgentRefFromCreateSession(raw contracts.RawJSON) (contracts.AgentRef, error) {
	var s string
	if json.Unmarshal(raw, &s) == nil && s != "" {
		return contracts.AgentRef{ID: s}, nil
	}
	var obj struct {
		ID      string `json:"id"`
		Version *int64 `json:"version"`
	}
	if json.Unmarshal(raw, &obj) == nil && obj.ID != "" {
		return contracts.AgentRef{ID: obj.ID, Version: obj.Version}, nil
	}
	return contracts.AgentRef{}, &store.InvalidInputError{Message: "session requires agent id or {type:\"agent\", id, version}"}
}

func (cp *ControlPlane) handleSessions(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, rest []string) {
	p, _ := PrincipalFromContext(r.Context())
	if len(rest) == 0 {
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect, "limit", "page", "include_archived", "memory_store_id", "parent_session_id"); err != nil {
				writeStoreError(w, err)
				return
			}
			inc := r.URL.Query().Get("include_archived") == "true"
			lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			memStoreFilter := r.URL.Query().Get("memory_store_id")
			parentFilter := r.URL.Query().Get("parent_session_id")
			list, err := cp.Sessions.ListSessionsWithFilters(r.Context(), p.GroupID, inc, memStoreFilter, parentFilter, lim)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			out := make([]map[string]any, 0, len(list))
			for i := range list {
				out = append(out, cp.presentSession(r.Context(), &list[i], dialect))
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_page": nil})
			return
		}
		if r.Method == http.MethodPost {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			raw, err := readBodyLimited(r)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			if err := contracts.ValidateCreateSessionRequest(raw); err != nil {
				writeStoreError(w, err)
				return
			}
			if perr := cp.Policy.EnforceSessionCreate(r.Context(), p.GroupID, principalQuotaFromAttributes(p), p.Attributes); perr != nil {
				writePolicyError(w, perr)
				return
			}
			var req struct {
				Agent           contracts.RawJSON   `json:"agent"`
				EnvironmentID   string              `json:"environment_id"`
				ParentSessionID string              `json:"parent_session_id"`
				ModelAlias      string              `json:"model_alias"`
				Title           string              `json:"title"`
				Metadata        contracts.RawJSON   `json:"metadata"`
				Resources       contracts.RawJSON   `json:"resources"`
				Budget          contracts.RawJSON   `json:"budget"`
				VaultIDs        []string            `json:"vault_ids"`
				InitialEvents   []contracts.RawJSON `json:"initial_events"`
			}
			if uErr := json.Unmarshal(raw, &req); uErr != nil {
				writeStoreError(w, &store.InvalidInputError{Message: fmt.Sprintf("invalid session payload: %v", uErr)})
				return
			}
			var parsedInit []parsedSessionEvent
			if len(req.InitialEvents) > 0 {
				if len(req.InitialEvents) > 50 {
					writeStoreError(w, &store.InvalidInputError{Message: "initial_events must have at most 50 events"})
					return
				}
				wrapBytes, _ := json.Marshal(map[string]any{"events": req.InitialEvents})
				if vErr := contracts.ValidateSendEventsRequest(wrapBytes); vErr != nil {
					writeStoreError(w, vErr)
					return
				}
				parsedInit, err = validateSessionInputBatch(dialect, req.InitialEvents)
				if err != nil {
					writeStoreError(w, err)
					return
				}
				for _, ev := range parsedInit {
					if ev.typ != "user.message" && ev.typ != "user.define_outcome" {
						writeStoreError(w, &store.InvalidInputError{Message: "initial_events only supports user.message and user.define_outcome"})
						return
					}
				}
				if perr := cp.reviewInputBatchSafety(r.Context(), p.GroupID, "", parsedInit); perr != nil {
					writePolicyError(w, perr)
					return
				}
			}
			ref, err := parseAgentRefFromCreateSession(req.Agent)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			rec, err := cp.Sessions.CreateSession(r.Context(), store.CreateSessionInput{
				GroupID:         p.GroupID,
				ParentSessionID: req.ParentSessionID,
				PrincipalID:     p.SubjectID,
				AgentRef:        ref,
				EnvironmentID:   req.EnvironmentID,
				ModelAlias:      req.ModelAlias,
				Title:           req.Title,
				MetadataJSON:    req.Metadata,
				ResourcesJSON:   req.Resources,
				BudgetJSON:      req.Budget,
				VaultIDs:        req.VaultIDs,
			})
			if err != nil {
				writeStoreError(w, err)
				return
			}
			if len(parsedInit) > 0 {
				if _, dErr := cp.dispatchSessionEvents(r.Context(), rec, parsedInit); dErr != nil {
					cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
					_, _ = cp.Sessions.DeleteSession(cleanCtx, p.GroupID, rec.SessionID)
					cleanCancel()
					writeStoreError(w, dErr)
					return
				}
				refreshed, gErr := cp.Sessions.GetSession(r.Context(), p.GroupID, rec.SessionID)
				if gErr != nil {
					writeStoreError(w, gErr)
					return
				}
				rec = refreshed
			}
			writeJSON(w, http.StatusOK, cp.presentSession(r.Context(), rec, dialect))
			return
		}
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		return
	}

	sessionID := rest[0]
	if len(rest) == 1 {
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			rec, err := cp.Sessions.GetSession(r.Context(), p.GroupID, sessionID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, cp.presentSession(r.Context(), rec, dialect))
			return
		}
		if r.Method == http.MethodDelete {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			if _, err := cp.Sessions.DeleteSession(r.Context(), p.GroupID, sessionID); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"type": "session_deleted", "id": sessionID})
			return
		}
		if code, env := contracts.ValidateResourceUpdateMethod(dialect, r.Method); env != nil {
			writeAPIError(w, code, *env)
			return
		}
		if err := checkQueryParams(r, dialect); err != nil {
			writeStoreError(w, err)
			return
		}
		raw, err := readBodyLimited(r)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		if err := contracts.ValidateUpdateSessionRequest(raw); err != nil {
			writeStoreError(w, err)
			return
		}
		var rawMap map[string]json.RawMessage
		_ = json.Unmarshal(raw, &rawMap)
		budgetRaw, budgetSet := rawMap["budget"]
		var req struct {
			Title    *string            `json:"title"`
			Metadata *contracts.RawJSON `json:"metadata"`
		}
		if uErr := json.Unmarshal(raw, &req); uErr != nil {
			writeStoreError(w, &store.InvalidInputError{Message: fmt.Sprintf("invalid session update payload: %v", uErr)})
			return
		}
		rec, err := cp.Sessions.UpdateSessionWithBudget(r.Context(), p.GroupID, sessionID, req.Title, req.Metadata, budgetSet, contracts.RawJSON(budgetRaw), cp.UsageSegments)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, cp.presentSession(r.Context(), rec, dialect))
		return
	}

	switch rest[1] {
	case "resources":
		cp.handleSessionResources(w, r, dialect, p.GroupID, sessionID, rest[2:])
	case "archive":
		if r.Method != http.MethodPost {
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
			return
		}
		if err := checkQueryParams(r, dialect); err != nil {
			writeStoreError(w, err)
			return
		}
		rec, err := cp.Sessions.ArchiveSession(r.Context(), p.GroupID, sessionID)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, cp.presentSession(r.Context(), rec, dialect))
	case "events":
		if len(rest) == 2 {
			cp.handleSessionEvents(w, r, dialect, p.GroupID, sessionID)
			return
		}
		if len(rest) == 3 && rest[2] == "stream" && r.Method == http.MethodGet {
			cp.handleSessionStream(w, r, dialect, p.GroupID, sessionID)
			return
		}
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown session events endpoint"))
	case "outcomes":
		cp.handleSessionOutcomes(w, r, dialect, p.GroupID, sessionID, rest[2:])
	case "threads":
		cp.handleSessionThreads(w, r, dialect, p.GroupID, sessionID, rest[2:])
	case "trace":
		if len(rest) == 2 && r.Method == http.MethodGet {
			cp.handleSessionTrace(w, r, dialect, p.GroupID, sessionID)
			return
		}
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown session trace endpoint"))
	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown session endpoint"))
	}
}

var cmaInputFields = map[string]map[string]bool{
	"user.message":            {"type": true, "content": true},
	"user.define_outcome":     {"type": true, "description": true, "rubric": true, "max_iterations": true},
	"user.interrupt":          {"type": true, "session_thread_id": true},
	"user.tool_confirmation":  {"type": true, "tool_use_id": true, "result": true, "deny_message": true, "session_thread_id": true},
	"user.custom_tool_result": {"type": true, "custom_tool_use_id": true, "content": true, "is_error": true, "session_thread_id": true},
}

func (cp *ControlPlane) handleSessionEvents(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, groupID, sessionID string) {
	sess, err := cp.Sessions.GetSession(r.Context(), groupID, sessionID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	ref := contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}

	if r.Method == http.MethodGet {
		if err := checkQueryParams(r, dialect, "limit", "order", "page", "after_seq", "types", "types[]", "created_at[gt]", "created_at[gte]", "created_at[lt]", "created_at[lte]"); err != nil {
			writeStoreError(w, err)
			return
		}
		opts, err := parseListEventsQuery(r)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		opts.Dialect = dialect
		opts.IncludePending = true
		page, err := store.ListEvents(r.Context(), cp.Log, ref, opts)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, page)
		return
	}

	if r.Method != http.MethodPost {
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		return
	}
	if err := checkQueryParams(r, dialect); err != nil {
		writeStoreError(w, err)
		return
	}
	if err := contracts.ValidateSessionMutableState(sess.ArchivedAt, sess.DeletedAt); err != nil {
		writeStoreError(w, err)
		return
	}

	raw, err := readBodyLimited(r)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if err := contracts.ValidateSendEventsRequest(raw); err != nil {
		writeStoreError(w, err)
		return
	}
	p, _ := PrincipalFromContext(r.Context())
	sessAlreadyActive := false
	if cp.Policy != nil && cp.Events != nil {
		if mh, hErr := cp.Events.Head(r.Context(), ref); hErr == nil && mh != nil {
			sessAlreadyActive = mh.Status == contracts.ThreadStatusRunning || mh.Status == contracts.ThreadStatusYielded
		}
	}
	if perr := cp.Policy.EnforceSessionSendInput(r.Context(), groupID, raw, sessAlreadyActive, principalQuotaFromAttributes(p), principalAttrsOrEmpty(p)); perr != nil {
		writePolicyError(w, perr)
		return
	}

	var req struct {
		Events []contracts.RawJSON `json:"events"`
	}
	_ = json.Unmarshal(raw, &req)

	parsed, err := validateSessionInputBatch(dialect, req.Events)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if !policy.IsBrakeOnlyBatch(raw) {
		if perr := cp.reviewInputBatchSafety(r.Context(), groupID, sessionID, parsed); perr != nil {
			writePolicyError(w, perr)
			return
		}
	}
	if err := cp.checkSessionBudgetGate(r.Context(), groupID, sessionID, parsed); err != nil {
		writeStoreError(w, err)
		return
	}
	outData, err := cp.dispatchSessionEvents(r.Context(), sess, parsed)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	_ = ref

	writeJSON(w, http.StatusOK, map[string]any{"data": outData})
}

func (cp *ControlPlane) routeToolCall(ctx context.Context, sessionID, toolUseID, explicitThread string) (contracts.ThreadRef, error) {
	ref := contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}
	if contracts.IsGraderThreadID(explicitThread) {
		return ref, &store.ThreadNotFoundError{Ref: contracts.ThreadRef{SessionID: sessionID, ThreadID: explicitThread}}
	}
	useEv, err := cp.Log.ToolUse(ctx, sessionID, toolUseID)
	if err != nil {
		return ref, err
	}
	if useEv == nil {
		if explicitThread != "" {
			ref.ThreadID = explicitThread
		}
		return ref, nil
	}
	if contracts.IsGraderThreadID(useEv.ThreadID) {
		return ref, &store.ThreadNotFoundError{Ref: contracts.ThreadRef{SessionID: sessionID, ThreadID: useEv.ThreadID}}
	}
	if explicitThread != "" && explicitThread != useEv.ThreadID {
		return ref, &store.InvalidInputError{Message: fmt.Sprintf("Call %s belongs to thread %s, not %s.", toolUseID, useEv.ThreadID, explicitThread)}
	}
	target := contracts.ThreadRef{SessionID: sessionID, ThreadID: useEv.ThreadID}
	head, err := cp.Events.Head(ctx, target)
	if err != nil {
		return ref, err
	}
	if head != nil && head.ArchivedAt != nil {
		return ref, &store.InvalidInputError{Message: fmt.Sprintf("Thread %s is archived.", useEv.ThreadID)}
	}
	return target, nil
}

func streamEventID(ev contracts.StoredEvent) string {
	if ev.ThreadID == contracts.MainThreadID {
		return store.EventIDOf(ev.Seq)
	}
	return fmt.Sprintf("t%s_%s", ev.ThreadID, store.EventIDOf(ev.Seq))
}

func parseListEventsQuery(r *http.Request) (store.ListEventsOptions, error) {
	q := r.URL.Query()
	var opts store.ListEventsOptions
	if ls := q.Get("limit"); ls != "" {
		v, err := strconv.Atoi(ls)
		if err != nil || v < 1 || v > 1000 {
			return opts, &store.InvalidInputError{Message: "limit must be an integer between 1 and 1000"}
		}
		opts.Limit = v
	}
	if ord := q.Get("order"); ord != "" {
		if ord != "asc" && ord != "desc" {
			return opts, &store.InvalidInputError{Message: "order must be asc or desc"}
		}
		opts.Order = ord
	}
	if pg := q.Get("page"); pg != "" {
		opts.Page = pg
	}
	if as := q.Get("after_seq"); as != "" {
		v, err := strconv.ParseInt(as, 10, 64)
		if err != nil || v < 0 {
			return opts, &store.InvalidInputError{Message: "after_seq must be a non-negative integer"}
		}
		opts.AfterSeq = &v
	}
	var types []string
	types = append(types, q["types[]"]...)
	types = append(types, q["types"]...)
	if len(types) > 0 {
		opts.Types = types
	}
	var bounds store.CreatedAtBounds
	hasBounds := false
	for key, target := range map[string]**int64{
		"created_at[gt]":  &bounds.GT,
		"created_at[gte]": &bounds.GTE,
		"created_at[lt]":  &bounds.LT,
		"created_at[lte]": &bounds.LTE,
	} {
		if raw := q.Get(key); raw != "" {
			t, err := time.Parse(time.RFC3339Nano, raw)
			if err != nil {
				return opts, &store.InvalidInputError{Message: fmt.Sprintf("%s must be an RFC 3339 timestamp", key)}
			}
			ms := t.UnixMilli()
			*target = &ms
			hasBounds = true
		}
	}
	if hasBounds {
		opts.CreatedAt = &bounds
	}
	return opts, nil
}

func (cp *ControlPlane) handleSessionStream(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, groupID, sessionID string) {
	cp.handleThreadStream(w, r, dialect, groupID, sessionID, contracts.MainThreadID)
}

func (cp *ControlPlane) handleThreadStream(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, groupID, sessionID, threadID string) {
	if err := checkQueryParams(r, dialect, "after_seq", "event_deltas", "event_deltas[]"); err != nil {
		writeStoreError(w, err)
		return
	}
	if _, err := cp.Sessions.GetSession(r.Context(), groupID, sessionID); err != nil {
		writeStoreError(w, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeAPIError(w, http.StatusInternalServerError, contracts.NewAPIError(contracts.ErrorTypeAPI, "streaming unsupported"))
		return
	}

	q := r.URL.Query()
	var afterSeq *int64
	if as := q.Get("after_seq"); as != "" {
		v, err := strconv.ParseInt(as, 10, 64)
		if err != nil || v < 0 {
			writeStoreError(w, &store.InvalidInputError{Message: "after_seq must be a non-negative integer"})
			return
		}
		afterSeq = &v
	}
	lastEventID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	var rawDeltas []string
	rawDeltas = append(rawDeltas, q["event_deltas[]"]...)
	rawDeltas = append(rawDeltas, q["event_deltas"]...)
	deltas, err := store.ParseEventDeltas(rawDeltas)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	ref := contracts.ThreadRef{SessionID: sessionID, ThreadID: threadID}
	tailOpts := store.ReadTailOptions{
		Dialect:      dialect,
		AfterEventID: lastEventID,
		AfterSeq:     afterSeq,
	}
	releaseSSE, perr := cp.Policy.AcquireSSE(sessionID)
	if perr != nil {
		writePolicyError(w, perr)
		return
	}
	defer releaseSSE()

	initial, err := store.ReadTail(r.Context(), cp.Log, ref, tailOpts)
	if err != nil {
		writeStoreError(w, err)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	writeFrame := func(id, evType string, data any) error {
		b, err := json.Marshal(data)
		if err != nil {
			return err
		}
		if id != "" {
			cleanID := strings.NewReplacer("\r", "", "\n", "").Replace(id)
			_, err = fmt.Fprintf(w, "id: %s\nevent: %s\ndata: %s\n\n", cleanID, evType, string(b))
		} else {
			_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", evType, string(b))
		}
		if err == nil {
			flusher.Flush()
		}
		return err
	}

	for _, ev := range initial.Data {
		id, _ := ev["id"].(string)
		typ, _ := ev["type"].(string)
		if err := writeFrame(id, typ, ev); err != nil {
			return
		}
	}

	ctx := r.Context()
	type sseItem struct {
		id  string
		typ string
		ev  any
	}
	outCh := make(chan sseItem, 128)
	subCtx, subCancel := context.WithCancel(ctx)
	defer subCancel()

	// Preview streaming goroutine (no SSE id: per handler.js:390).
	if len(deltas) > 0 && cp.Previews != nil {
		go func() {
			key := store.PreviewKey(ref)
			readRes, err := cp.Previews.Read(subCtx, key, contracts.PreviewReadOptions{})
			for err == nil && subCtx.Err() == nil {
				for _, ent := range readRes.Entries {
					for _, pev := range store.PreviewToCMA(ent.Preview, dialect, deltas) {
						t, _ := pev["type"].(string)
						select {
						case outCh <- sseItem{typ: t, ev: pev}:
						case <-subCtx.Done():
							return
						}
					}
				}
				readRes, err = cp.Previews.Read(subCtx, key, contracts.PreviewReadOptions{
					After:  readRes.Cursor,
					WaitMs: 15_000,
				})
			}
		}()
	}

	// Doorbell + tail reader goroutine.
	go func() {
		var bellCh <-chan contracts.Ring
		var unsub func()
		if cp.Doorbell != nil {
			if c, u, err := cp.Doorbell.Subscribe(subCtx); err == nil {
				bellCh = c
				unsub = u
			}
		}
		if unsub != nil {
			defer unsub()
		}

		cursor := initial.Cursor
		ticker := time.NewTicker(ssePollIntervalMs * time.Millisecond)
		defer ticker.Stop()

		drain := func() bool {
			for subCtx.Err() == nil {
				tail, err := store.ReadTail(subCtx, cp.Log, ref, store.ReadTailOptions{
					Dialect: dialect,
					After:   cursor,
				})
				if err != nil {
					return false
				}
				cursor = tail.Cursor
				for _, ev := range tail.Data {
					id, _ := ev["id"].(string)
					typ, _ := ev["type"].(string)
					select {
					case outCh <- sseItem{id: id, typ: typ, ev: ev}:
					case <-subCtx.Done():
						return false
					}
				}
				if len(tail.Data) < 1000 {
					return true
				}
			}
			return false
		}

		for subCtx.Err() == nil {
			if !drain() {
				return
			}
			select {
			case <-subCtx.Done():
				return
			case ring, ok := <-bellCh:
				if ok && ring.SessionID != "" && ring.SessionID != sessionID {
					continue
				}
			case <-ticker.C:
			}
		}
	}()

	pingTicker := time.NewTicker(15 * time.Second)
	defer pingTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case item := <-outCh:
			if err := writeFrame(item.id, item.typ, item.ev); err != nil {
				return
			}
		case <-pingTicker.C:
			if err := writeFrame("", "ping", map[string]any{}); err != nil {
				return
			}
		}
	}
}

// -----------------------------------------------------------------------------
// Model Configs (/v1/model_configs)
// -----------------------------------------------------------------------------

// modelForUser is what a workspace sees of a model: enough to choose it by name, and its
// record. The address and the key stay with the administrator.
type modelForUser struct {
	ModelAlias    string         `json:"model_alias"`
	ProviderType  string         `json:"provider_type"`
	UpstreamModel string         `json:"upstream_model"`
	Info          modelinfo.Info `json:"info"`
}

func forUser(v *store.ModelConfigView) modelForUser {
	return modelForUser{v.ModelAlias, v.ProviderType, v.UpstreamModel, v.Info}
}

// presentModel is a connected model as a client that lists models expects it: the name
// agents use and when it was connected, nothing of where it points. Its limits and
// capabilities are taken from the model's record, and null where the record does not say.
func presentModel(v *store.ModelConfigView) map[string]any {
	info := &v.Info
	name := v.ModelAlias
	if info.Name != nil {
		name = *info.Name
	}
	var maxInput, maxOutput *int64
	if l := info.Limit; l != nil {
		if maxInput, maxOutput = l.Input, l.Output; maxInput == nil {
			maxInput = l.Context
		}
	}
	supported := func(b *bool) any {
		if b == nil {
			return nil
		}
		return map[string]any{"supported": *b}
	}
	var image *bool
	if m := info.Modalities; m != nil && m.Input != nil {
		has := slices.Contains(m.Input, "image")
		image = &has
	}
	var capabilities any
	if image != nil || info.Reasoning != nil || info.StructuredOutput != nil {
		capabilities = map[string]any{"image_input": supported(image), "thinking": supported(info.Reasoning), "structured_outputs": supported(info.StructuredOutput)}
	}
	return map[string]any{
		"type":             "model",
		"id":               v.ModelAlias,
		"display_name":     name,
		"created_at":       isoMs(v.CreatedAt),
		"capabilities":     capabilities,
		"max_input_tokens": maxInput,
		"max_tokens":       maxOutput,
		"lifecycle":        "active",
		"line":             nil,
		"deprecated_at":    nil,
		"retires_at":       nil,
	}
}

// handleModels serves /models: the models an agent here can name, for administrators and
// users alike. A model that is switched off is not listed. /model_configs is where an
// administrator connects and changes them.
func (cp *ControlPlane) handleModels(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, rest []string) {
	if cp.Models == nil || len(rest) > 1 {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown models endpoint"))
		return
	}
	if r.Method != http.MethodGet {
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "GET required"))
		return
	}
	p, _ := PrincipalFromContext(r.Context())
	if len(rest) == 1 {
		if err := checkQueryParams(r, dialect); err != nil {
			writeStoreError(w, err)
			return
		}
		v, err := cp.Models.Get(r.Context(), p.GroupID, rest[0])
		if err != nil {
			if status, _ := store.ToAPIError(err); status != http.StatusNotFound {
				writeStoreError(w, err)
				return
			}
		}
		if err != nil || !v.Enabled {
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, fmt.Sprintf("Model %s not found.", rest[0])))
			return
		}
		writeJSON(w, http.StatusOK, presentModel(v))
		return
	}

	if err := checkQueryParams(r, dialect, "limit", "after_id", "before_id"); err != nil {
		writeStoreError(w, err)
		return
	}
	all, err := cp.Models.List(r.Context(), p.GroupID)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	usable := all[:0]
	for _, v := range all {
		if v.Enabled {
			usable = append(usable, v)
		}
	}
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	if limit < 1 || limit > 1000 {
		limit = 20
	}
	// The list is in name order. after_id gives the page after a model, before_id the page
	// before one; has_more says whether the list goes on in that direction.
	indexOf := func(id string) int {
		return slices.IndexFunc(usable, func(v store.ModelConfigView) bool { return v.ModelAlias == id })
	}
	hasMore := false
	if before := q.Get("before_id"); before != "" {
		if i := indexOf(before); i >= 0 {
			usable = usable[:i]
		}
		if hasMore = len(usable) > limit; hasMore {
			usable = usable[len(usable)-limit:]
		}
	} else {
		if after := q.Get("after_id"); after != "" {
			usable = usable[indexOf(after)+1:]
		}
		if hasMore = len(usable) > limit; hasMore {
			usable = usable[:limit]
		}
	}
	data := make([]map[string]any, 0, len(usable))
	for i := range usable {
		data = append(data, presentModel(&usable[i]))
	}
	var firstID, lastID any
	if len(usable) > 0 {
		firstID, lastID = usable[0].ModelAlias, usable[len(usable)-1].ModelAlias
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": data, "has_more": hasMore, "first_id": firstID, "last_id": lastID})
}

func (cp *ControlPlane) handleModelConfigs(w http.ResponseWriter, r *http.Request, rest []string) {
	p, _ := PrincipalFromContext(r.Context())
	if cp.Models == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "model_configs store unavailable"))
		return
	}
	// Models are connected once for the whole installation, whichever workspace the caller
	// is in. Everyone may list them to choose one by name; only an administrator changes
	// them or sees where they point.
	if r.Method != http.MethodGet && !requireAdmin(w, p, "connect or change models") {
		return
	}
	switch len(rest) {
	case 0:
		if r.Method == http.MethodGet {
			list, err := cp.Models.List(r.Context(), p.GroupID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			if !p.Admin {
				usable := []modelForUser{}
				for _, v := range list {
					if v.Enabled {
						usable = append(usable, forUser(&v))
					}
				}
				writeJSON(w, http.StatusOK, map[string]any{"data": usable})
				return
			}
			if list == nil {
				list = []store.ModelConfigView{}
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": list})
			return
		}
		if r.Method == http.MethodPost {
			var in store.ModelConfigInput
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: "invalid JSON"})
				return
			}
			view, err := cp.Models.Put(r.Context(), p.GroupID, in)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, view)
			return
		}
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))

	case 1:
		alias := rest[0]
		if alias == "discover" && r.Method == http.MethodPost {
			var in store.ModelConfigInput
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: "invalid JSON"})
				return
			}
			models, reason, err := cp.Models.Discover(r.Context(), in)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			found := map[string]any{"data": models}
			if reason != "" {
				found["reason"] = reason
			}
			writeJSON(w, http.StatusOK, found)
			return
		}
		switch r.Method {
		case http.MethodGet:
			v, err := cp.Models.Get(r.Context(), p.GroupID, alias)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			switch {
			case p.Admin:
				writeJSON(w, http.StatusOK, v)
			case v.Enabled:
				writeJSON(w, http.StatusOK, forUser(v))
			default: // a model nobody can use is not there for a user
				writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, fmt.Sprintf("No model_config %s.", alias)))
			}
		case http.MethodPost, http.MethodPut, http.MethodPatch:
			var in store.ModelConfigInput
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: "invalid JSON"})
				return
			}
			in.ModelAlias = alias
			v, err := cp.Models.Put(r.Context(), p.GroupID, in)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, v)
		case http.MethodDelete:
			if err := cp.Models.Delete(r.Context(), p.GroupID, alias); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"type": "model_config_deleted", "model_alias": alias})
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		}

	case 2: // POST /model_configs/{alias}/refresh
		v, err := cp.Models.Refresh(r.Context(), p.GroupID, rest[0])
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, v)

	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown model_configs endpoint"))
	}
}

func cloneEventWithMeta(input map[string]any, stored *contracts.StoredEvent) map[string]any {
	out := make(map[string]any, len(input)+2)
	for k, v := range input {
		if k == "delivery" {
			continue
		}
		out[k] = v
	}
	if stored != nil {
		out["id"] = streamEventID(*stored)
		out["processed_at"] = isoMs(stored.CreatedAt)
	}
	return out
}

func principalAttrsOrEmpty(p *contracts.AuthPrincipal) map[string]string {
	if p == nil {
		return nil
	}
	return p.Attributes
}

func (cp *ControlPlane) reviewInputBatchSafety(ctx context.Context, groupID, sessionID string, parsed []parsedSessionEvent) *policy.PolicyError {
	if cp == nil || cp.Policy == nil || cp.Policy.SafetyReviewer == nil {
		return nil
	}
	for i := range parsed {
		if parsed[i].typ != "user.message" {
			continue
		}
		rawContent, _ := parsed[i].m["content"].([]any)
		var texts []string
		for _, item := range rawContent {
			if blk, ok := item.(map[string]any); ok {
				if t, _ := blk["type"].(string); t == "text" {
					if txt, _ := blk["text"].(string); txt != "" {
						texts = append(texts, txt)
					}
				}
			}
		}
		if len(texts) == 0 {
			continue
		}
		dec, err := policy.ReviewOrPassthrough(ctx, cp.Policy.SafetyReviewer, policy.SafetyReviewRequest{
			GroupID:   groupID,
			SessionID: sessionID,
			Stage:     "input",
			Content:   strings.Join(texts, "\n"),
		})
		if err != nil {
			return &policy.PolicyError{
				Status: http.StatusServiceUnavailable,
				APIError: contracts.APIErrorEnvelope{
					Type: "error",
					Error: contracts.APIErrorDetail{
						Type:    contracts.ErrorTypeAPI,
						Code:    "safety_reviewer_unavailable",
						Message: "Safety reviewer unavailable.",
					},
				},
			}
		}
		switch dec.Verdict {
		case policy.VerdictBlock:
			msg := "Content rejected by safety policy."
			if dec.Reason != "" {
				msg = dec.Reason
			}
			return &policy.PolicyError{
				Status: http.StatusForbidden,
				APIError: contracts.APIErrorEnvelope{
					Type: "error",
					Error: contracts.APIErrorDetail{
						Type:    contracts.ErrorTypePermission,
						Code:    "content_blocked",
						Message: msg,
					},
				},
			}
		case policy.VerdictReplace:
			if dec.Replacement != "" {
				parsed[i].m["content"] = []map[string]any{{"type": "text", "text": dec.Replacement}}
				if b, mErr := json.Marshal(parsed[i].m); mErr == nil {
					parsed[i].raw = b
				}
			}
		}
	}
	return nil
}


// sanitizeTraceUIURL restricts configured external trace links to safe http/https URLs without embedded credentials.
func sanitizeTraceUIURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" || u.User != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return ""
	}
	return trimmed
}

// signupOpen reports whether a new account may be created now.
func (cp *ControlPlane) signupOpen(ctx context.Context) bool {
	if cp.BuiltinAuth == nil {
		return false
	}
	if !cp.FirstAccountOnly {
		return true
	}
	has, err := cp.BuiltinAuth.HasUsers(ctx)
	return err == nil && !has
}
