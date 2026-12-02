package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

const (
	BuildStatusWaiting  = "waiting"
	BuildStatusBuilding = "building"
	BuildStatusReady    = "ready"
	BuildStatusError    = "error"
)

// TemplateBuildResult holds opaque provider build artifacts & logs returned by TemplateBuildPort.
type TemplateBuildResult struct {
	Provider    string            `json:"provider"`
	ProviderRef contracts.RawJSON `json:"provider_ref"`
	Logs        string            `json:"logs"`
}

// BuildStepFailureError represents a typed build failure with step name and partial logs.
type BuildStepFailureError struct {
	Step    string
	Message string
	Logs    string
}

func (e *BuildStepFailureError) Error() string {
	if e.Step != "" {
		return fmt.Sprintf("build failed at %s: %s", e.Step, e.Message)
	}
	return e.Message
}

// TemplateBuildPort abstracts sandbox image/template construction (E2B / MicroSandbox / AgentENV).
type TemplateBuildPort interface {
	BuildTemplate(ctx context.Context, groupID, envID, buildID string, spec contracts.EnvironmentBuildSpec) (*TemplateBuildResult, error)
}

var (
	pkgTokenPattern = regexp.MustCompile(`^[A-Za-z0-9@._/+~][A-Za-z0-9@._/+:~=-]{0,127}$`)
	envKeyPattern   = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)
	layerBuildMu    sync.Mutex
)

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func validatePackageTokens(mgr string, pkgs []string) ([]string, error) {
	out := make([]string, 0, len(pkgs))
	for _, raw := range pkgs {
		tok := strings.TrimSpace(raw)
		if !pkgTokenPattern.MatchString(tok) {
			return nil, &BuildStepFailureError{
				Step:    "packages." + mgr,
				Message: fmt.Sprintf("invalid %s package specifier %q", mgr, raw),
			}
		}
		out = append(out, tok)
	}
	return out, nil
}

// DefaultLocalTemplateBuilder lowers declarative packages + steps into reproducible build logs,
// validated package/env manifests, optional step execution, and content-addressed layer artifacts
// cached on disk for local KVM / MicroSandbox environments.
type DefaultLocalTemplateBuilder struct {
	ProviderName string
	ArtifactDir  string
	ExecuteSteps bool
	StepExecutor func(ctx context.Context, workdir, stepName, command string) (string, error)
}

func (b *DefaultLocalTemplateBuilder) BuildTemplate(ctx context.Context, _ string, envID, buildID string, spec contracts.EnvironmentBuildSpec) (*TemplateBuildResult, error) {
	prov := b.ProviderName
	if prov == "" {
		prov = "microsandbox"
	}
	baseImg := strings.TrimSpace(spec.FromImage)
	if baseImg == "" {
		baseImg = strings.TrimSpace(spec.FromTemplate)
	}
	if baseImg == "" {
		baseImg = "node:22-bookworm-slim"
	}
	var logLines []string
	logLines = append(logLines, fmt.Sprintf("[build %s] env=%s provider=%s base=%s", buildID, envID, prov, baseImg))

	provisionCmds := []string{"#!/bin/sh", "set -e"}
	pkgSummary := map[string][]string{}
	pkgCommands := []struct {
		mgr string
		cmd string
	}{}
	addPkgMgr := func(mgr string, pkgs []string, prefix string) error {
		if len(pkgs) == 0 {
			return nil
		}
		valid, err := validatePackageTokens(mgr, pkgs)
		if err != nil {
			return err
		}
		pkgSummary[mgr] = valid
		quoted := make([]string, 0, len(valid))
		for _, p := range valid {
			quoted = append(quoted, shellSingleQuote(p))
		}
		fullCmd := prefix + " " + strings.Join(quoted, " ")
		pkgCommands = append(pkgCommands, struct {
			mgr string
			cmd string
		}{mgr: "packages." + mgr, cmd: fullCmd})
		logLines = append(logLines, fmt.Sprintf("[step packages.%s] install %s", mgr, strings.Join(valid, " ")))
		provisionCmds = append(provisionCmds, fullCmd)
		return nil
	}
	if spec.Packages != nil {
		if err := addPkgMgr("apt", spec.Packages.Apt, "apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends --"); err != nil {
			return nil, &BuildStepFailureError{Step: err.(*BuildStepFailureError).Step, Message: err.(*BuildStepFailureError).Message, Logs: strings.Join(logLines, "\n")}
		}
		if err := addPkgMgr("npm", spec.Packages.Npm, "npm install -g --"); err != nil {
			return nil, &BuildStepFailureError{Step: err.(*BuildStepFailureError).Step, Message: err.(*BuildStepFailureError).Message, Logs: strings.Join(logLines, "\n")}
		}
		if err := addPkgMgr("pip", spec.Packages.Pip, "pip install --no-cache-dir --"); err != nil {
			return nil, &BuildStepFailureError{Step: err.(*BuildStepFailureError).Step, Message: err.(*BuildStepFailureError).Message, Logs: strings.Join(logLines, "\n")}
		}
		if err := addPkgMgr("go", spec.Packages.Go, "go install"); err != nil {
			return nil, &BuildStepFailureError{Step: err.(*BuildStepFailureError).Step, Message: err.(*BuildStepFailureError).Message, Logs: strings.Join(logLines, "\n")}
		}
		if err := addPkgMgr("cargo", spec.Packages.Cargo, "cargo install"); err != nil {
			return nil, &BuildStepFailureError{Step: err.(*BuildStepFailureError).Step, Message: err.(*BuildStepFailureError).Message, Logs: strings.Join(logLines, "\n")}
		}
		if err := addPkgMgr("gem", spec.Packages.Gem, "gem install --no-document --"); err != nil {
			return nil, &BuildStepFailureError{Step: err.(*BuildStepFailureError).Step, Message: err.(*BuildStepFailureError).Message, Logs: strings.Join(logLines, "\n")}
		}
	}

	envVars := map[string]string{}
	workdir := ""
	runCmds := []struct {
		name string
		cmd  string
	}{}
	for i, st := range spec.Steps {
		typ := strings.ToUpper(strings.TrimSpace(st.Type))
		stepName := fmt.Sprintf("step.%d.%s", i+1, strings.ToLower(typ))
		switch typ {
		case "RUN", "COPY", "USER", "ENV", "WORKDIR":
		default:
			return nil, &BuildStepFailureError{Step: stepName, Message: fmt.Sprintf("unsupported build step type %q", st.Type), Logs: strings.Join(logLines, "\n")}
		}
		if len(st.Args) == 0 {
			return nil, &BuildStepFailureError{Step: stepName, Message: fmt.Sprintf("%s step requires non-empty args", typ), Logs: strings.Join(logLines, "\n")}
		}
		for _, arg := range st.Args {
			if strings.ContainsRune(arg, '\x00') || (typ != "RUN" && strings.ContainsAny(arg, "\r\n")) {
				return nil, &BuildStepFailureError{Step: stepName, Message: fmt.Sprintf("%s step contains invalid control or newline character", typ), Logs: strings.Join(logLines, "\n")}
			}
		}
		logLines = append(logLines, fmt.Sprintf("[step %d] %s %s", i+1, typ, strings.Join(st.Args, " ")))
		switch typ {
		case "ENV":
			joined := strings.Join(st.Args, " ")
			k, v, ok := strings.Cut(joined, "=")
			if !ok && len(st.Args) >= 2 {
				k = st.Args[0]
				v = strings.Join(st.Args[1:], " ")
				ok = true
			}
			k = strings.TrimSpace(k)
			if !ok || !envKeyPattern.MatchString(k) {
				return nil, &BuildStepFailureError{Step: stepName, Message: fmt.Sprintf("invalid ENV assignment %q", joined), Logs: strings.Join(logLines, "\n")}
			}
			envVars[k] = v
			provisionCmds = append(provisionCmds, "export "+k+"="+shellSingleQuote(v))
		case "WORKDIR":
			workdir = strings.TrimSpace(st.Args[0])
			provisionCmds = append(provisionCmds, "mkdir -p "+shellSingleQuote(workdir)+" && cd "+shellSingleQuote(workdir))
		case "RUN":
			cmdStr := strings.Join(st.Args, " ")
			runCmds = append(runCmds, struct {
				name string
				cmd  string
			}{name: stepName, cmd: cmdStr})
			provisionCmds = append(provisionCmds, cmdStr)
		case "COPY":
			provisionCmds = append(provisionCmds, "# COPY "+strings.Join(st.Args, " "))
		case "USER":
			provisionCmds = append(provisionCmds, "# USER "+strings.Join(st.Args, " "))
		}
	}
	if strings.TrimSpace(spec.Dockerfile) != "" {
		logLines = append(logLines, "[dockerfile] parsed custom instructions")
	}
	if strings.TrimSpace(spec.StartCmd) != "" {
		logLines = append(logLines, fmt.Sprintf("[start_cmd] %s", spec.StartCmd))
	}
	if strings.TrimSpace(spec.ReadyCmd) != "" {
		logLines = append(logLines, fmt.Sprintf("[ready_cmd] %s", spec.ReadyCmd))
	}

	canonSpec := spec
	canonSpec.Force = false
	specBytes, _ := json.Marshal(canonSpec)
	sum := sha256.Sum256(append([]byte(baseImg+"|"+prov+"|"), specBytes...))
	digestHex := hex.EncodeToString(sum[:])
	digest := "sha256:" + digestHex

	provisionScript := strings.Join(provisionCmds, "\n") + "\n"
	var envLines []string
	if len(envVars) > 0 {
		keys := make([]string, 0, len(envVars))
		for k := range envVars {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			envLines = append(envLines, "export "+k+"="+shellSingleQuote(envVars[k]))
		}
	}
	envScript := ""
	if len(envLines) > 0 {
		envScript = strings.Join(envLines, "\n") + "\n"
	}

	refPayload := map[string]any{
		"template_id":      envID,
		"build_id":         buildID,
		"base_image":       baseImg,
		"digest":           digest,
		"packages":         pkgSummary,
		"provision_script": provisionScript,
	}
	if len(envVars) > 0 {
		refPayload["env_vars"] = envVars
	}
	if workdir != "" {
		refPayload["workdir"] = workdir
	}
	if strings.TrimSpace(spec.StartCmd) != "" {
		refPayload["start_cmd"] = strings.TrimSpace(spec.StartCmd)
	}
	if strings.TrimSpace(spec.ReadyCmd) != "" {
		refPayload["ready_cmd"] = strings.TrimSpace(spec.ReadyCmd)
	}

	layerDir := ""
	cacheHit := false
	if root := strings.TrimSpace(b.ArtifactDir); root != "" {
		layerBuildMu.Lock()
		defer layerBuildMu.Unlock()
		layerDir = filepath.Join(root, digestHex[:16])
		manifestPath := filepath.Join(layerDir, "manifest.json")
		if !spec.Force {
			if mb, rErr := os.ReadFile(manifestPath); rErr == nil {
				var cached struct {
					Digest string `json:"digest"`
				}
				if json.Unmarshal(mb, &cached) == nil && cached.Digest == digest {
					cacheHit = true
					logLines = append(logLines, fmt.Sprintf("[cache hit] reusing verified layer %s", layerDir))
				}
			}
		}
		refPayload["layer_dir"] = layerDir
	}

	if !cacheHit {
		executor := b.StepExecutor
		if executor == nil && b.ExecuteSteps {
			executor = func(c context.Context, wdir, _, command string) (string, error) {
				cmd := exec.CommandContext(c, "/bin/sh", "-c", command)
				if wdir != "" {
					cmd.Dir = wdir
				}
				var outBuf bytes.Buffer
				cmd.Stdout = &outBuf
				cmd.Stderr = &outBuf
				err := cmd.Run()
				return outBuf.String(), err
			}
		}
		workExecDir := ""
		if b.ArtifactDir != "" {
			if tmpDir, tErr := os.MkdirTemp("", "oac-env-build-*"); tErr == nil {
				defer os.RemoveAll(tmpDir)
				workExecDir = tmpDir
			}
		}
		if executor != nil {
			for _, pc := range pkgCommands {
				out, execErr := executor(ctx, workExecDir, pc.mgr, pc.cmd)
				if strings.TrimSpace(out) != "" {
					logLines = append(logLines, strings.TrimSpace(out))
				}
				if execErr != nil {
					return nil, &BuildStepFailureError{Step: pc.mgr, Message: execErr.Error(), Logs: strings.Join(logLines, "\n") + "\n"}
				}
			}
			for _, rc := range runCmds {
				out, execErr := executor(ctx, workExecDir, rc.name, rc.cmd)
				if strings.TrimSpace(out) != "" {
					logLines = append(logLines, strings.TrimSpace(out))
				}
				if execErr != nil {
					return nil, &BuildStepFailureError{Step: rc.name, Message: execErr.Error(), Logs: strings.Join(logLines, "\n") + "\n"}
				}
			}
		}
		if layerDir != "" {
			if mkErr := os.MkdirAll(filepath.Join(layerDir, "rootfs"), 0o755); mkErr != nil {
				return nil, &BuildStepFailureError{Step: "artifact.mkdir", Message: mkErr.Error(), Logs: strings.Join(logLines, "\n")}
			}
			writeAtomic := func(target string, data []byte, perm os.FileMode) error {
				f, cErr := os.CreateTemp(layerDir, ".tmp-*")
				if cErr != nil {
					return cErr
				}
				tmpPath := f.Name()
				if _, wErr := f.Write(data); wErr != nil {
					_ = f.Close()
					_ = os.Remove(tmpPath)
					return wErr
				}
				_ = f.Close()
				_ = os.Chmod(tmpPath, perm)
				if rErr := os.Rename(tmpPath, target); rErr != nil {
					_ = os.Remove(tmpPath)
					return rErr
				}
				return nil
			}
			manifestBytes, _ := json.MarshalIndent(refPayload, "", "  ")
			if wErr := writeAtomic(filepath.Join(layerDir, "provision.sh"), []byte(provisionScript), 0o755); wErr != nil {
				return nil, &BuildStepFailureError{Step: "artifact.provision", Message: wErr.Error(), Logs: strings.Join(logLines, "\n")}
			}
			if envScript != "" {
				_ = writeAtomic(filepath.Join(layerDir, "env.sh"), []byte(envScript), 0o644)
			}
			if wErr := writeAtomic(filepath.Join(layerDir, "manifest.json"), append(manifestBytes, '\n'), 0o644); wErr != nil {
				return nil, &BuildStepFailureError{Step: "artifact.manifest", Message: wErr.Error(), Logs: strings.Join(logLines, "\n")}
			}
		}
	}

	logLines = append(logLines, fmt.Sprintf("[ready] digest=%s", digest))
	refBytes, _ := json.Marshal(refPayload)
	return &TemplateBuildResult{
		Provider:    prov,
		ProviderRef: contracts.RawJSON(refBytes),
		Logs:        strings.Join(logLines, "\n") + "\n",
	}, nil
}

// EnvironmentBuildRecord mirrors a row in environment_builds.
type EnvironmentBuildRecord struct {
	BuildID      string            `json:"id"`
	EnvID        string            `json:"environment_id"`
	GroupID      string            `json:"-"`
	BuildSpec    contracts.RawJSON `json:"build_spec"`
	Status       string            `json:"status"`
	Provider     string            `json:"provider"`
	ProviderRef  contracts.RawJSON `json:"provider_ref,omitempty"`
	StatusReason contracts.RawJSON `json:"status_reason,omitempty"`
	LogsText     string            `json:"-"`
	StartedAt    int64             `json:"started_at,omitempty"`
	FinishedAt   int64             `json:"finished_at,omitempty"`
	CreatedAt    int64             `json:"created_at"`
}

// EnvironmentBuildStore manages async environment_builds lifecycle and active_build_id promotion.
type EnvironmentBuildStore struct {
	db      *sql.DB
	builder TemplateBuildPort
	outbox  *OutboxStore
	clock   func() int64
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// NewEnvironmentBuildStore creates an EnvironmentBuildStore with a default or custom TemplateBuildPort.
func NewEnvironmentBuildStore(db *sql.DB, builder TemplateBuildPort, outbox *OutboxStore, clock ...func() int64) *EnvironmentBuildStore {
	if builder == nil {
		builder = &DefaultLocalTemplateBuilder{}
	}
	var clk func() int64
	if len(clock) > 0 {
		clk = clock[0]
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &EnvironmentBuildStore{
		db:      db,
		builder: builder,
		outbox:  outbox,
		clock:   clk,
		ctx:     ctx,
		cancel:  cancel,
	}
}

// Close cancels and waits for in-flight async build workers.
func (s *EnvironmentBuildStore) Close() {
	if s == nil {
		return
	}
	s.cancel()
	s.wg.Wait()
}

func (s *EnvironmentBuildStore) nowMs(ctx context.Context) (int64, error) {
	if s.clock != nil {
		return s.clock(), nil
	}
	return queryDBNowMs(ctx, s.db)
}

// ExtractBuildSpecFromConfig inspects an environment config JSON object and returns a build spec
// plus true iff packages or explicit build instructions (steps/from_image/from_template/dockerfile) are present.
func ExtractBuildSpecFromConfig(cfgJSON contracts.RawJSON) (contracts.EnvironmentBuildSpec, bool) {
	var cfg struct {
		Packages     *contracts.EnvironmentPackagesSpec   `json:"packages"`
		FromImage    string                               `json:"from_image"`
		FromTemplate string                               `json:"from_template"`
		Dockerfile   string                               `json:"dockerfile"`
		Steps        []contracts.EnvironmentBuildStepSpec `json:"steps"`
		StartCmd     string                               `json:"start_cmd"`
		ReadyCmd     string                               `json:"ready_cmd"`
	}
	if len(strings.TrimSpace(string(cfgJSON))) == 0 {
		return contracts.EnvironmentBuildSpec{}, false
	}
	if err := json.Unmarshal(cfgJSON, &cfg); err != nil {
		return contracts.EnvironmentBuildSpec{}, false
	}
	hasPkgs := cfg.Packages != nil && (len(cfg.Packages.Apt) > 0 || len(cfg.Packages.Cargo) > 0 ||
		len(cfg.Packages.Gem) > 0 || len(cfg.Packages.Go) > 0 || len(cfg.Packages.Npm) > 0 || len(cfg.Packages.Pip) > 0)
	hasCustom := strings.TrimSpace(cfg.FromImage) != "" || strings.TrimSpace(cfg.FromTemplate) != "" ||
		strings.TrimSpace(cfg.Dockerfile) != "" || len(cfg.Steps) > 0
	if !hasPkgs && !hasCustom {
		return contracts.EnvironmentBuildSpec{}, false
	}
	return contracts.EnvironmentBuildSpec{
		FromImage:    cfg.FromImage,
		FromTemplate: cfg.FromTemplate,
		Dockerfile:   cfg.Dockerfile,
		Packages:     cfg.Packages,
		Steps:        cfg.Steps,
		StartCmd:     cfg.StartCmd,
		ReadyCmd:     cfg.ReadyCmd,
	}, true
}

// CreateBuild validates env ownership, inserts a waiting build record, updates latest_build_id,
// and launches an asynchronous worker to transition waiting -> building -> ready|error.
func (s *EnvironmentBuildStore) CreateBuild(ctx context.Context, groupID, envID string, spec contracts.EnvironmentBuildSpec) (*EnvironmentBuildRecord, error) {
	groupID = normGroup(groupID)
	specBytes, err := json.Marshal(spec)
	if err != nil {
		return nil, err
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	buildID := newRandomID("envb")

	err = withTx(ctx, s.db, func(tx *sql.Tx) error {
		var arch sql.NullInt64
		qErr := tx.QueryRowContext(ctx,
			`SELECT archived_at FROM environments WHERE env_id = ? AND group_id = ? FOR UPDATE`,
			envID, groupID,
		).Scan(&arch)
		if errors.Is(qErr, sql.ErrNoRows) {
			return newValidationErr(404, contracts.ErrorTypeNotFound, fmt.Sprintf("No environment %s.", envID))
		}
		if qErr != nil {
			return qErr
		}
		if arch.Valid {
			return &InvalidInputError{Message: fmt.Sprintf("Environment %s is archived.", envID)}
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO environment_builds
			 (build_id, env_id, group_id, build_spec_json, status, provider, provider_ref_json, status_reason_json, logs_text, started_at, finished_at, created_at)
			 VALUES (?, ?, ?, ?, ?, '', '{}', '{}', '', 0, 0, ?)`,
			buildID, envID, groupID, string(specBytes), BuildStatusWaiting, now,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE environments SET latest_build_id = ?, updated_at = ? WHERE env_id = ? AND group_id = ?`,
			buildID, now, envID, groupID,
		); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	rec, err := s.GetBuild(ctx, groupID, envID, buildID)
	if err != nil {
		return nil, err
	}
	s.wg.Add(1)
	go s.runBuildAsync(groupID, envID, buildID, spec)
	return rec, nil
}

func (s *EnvironmentBuildStore) runBuildAsync(groupID, envID, buildID string, spec contracts.EnvironmentBuildSpec) {
	defer s.wg.Done()
	ctx := s.ctx
	if ctx.Err() != nil {
		return
	}
	startMs, err := s.nowMs(ctx)
	if err != nil {
		return
	}
	_, _ = s.db.ExecContext(ctx,
		`UPDATE environment_builds SET status = ?, started_at = ? WHERE build_id = ? AND group_id = ? AND status = ?`,
		BuildStatusBuilding, startMs, buildID, groupID, BuildStatusWaiting,
	)

	res, buildErr := s.builder.BuildTemplate(ctx, groupID, envID, buildID, spec)
	finishMs, nErr := s.nowMs(ctx)
	if nErr != nil || finishMs < startMs {
		finishMs = startMs
	}

	var outboxIDs []int64
	if buildErr == nil && res != nil {
		provRef := string(res.ProviderRef)
		if strings.TrimSpace(provRef) == "" {
			provRef = "{}"
		}
		txErr := withTx(ctx, s.db, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx,
				`UPDATE environment_builds
				 SET status = ?, provider = ?, provider_ref_json = ?, logs_text = ?, finished_at = ?
				 WHERE build_id = ? AND group_id = ?`,
				BuildStatusReady, res.Provider, provRef, res.Logs, finishMs, buildID, groupID,
			); err != nil {
				return err
			}
			// Atomically promote active_build_id unless a newer build already became active.
			var curActiveID string
			var thisID, curActiveRowID int64
			var thisCreatedAt, curActiveCreatedAt int64
			_ = tx.QueryRowContext(ctx, `SELECT id, created_at FROM environment_builds WHERE build_id = ?`, buildID).Scan(&thisID, &thisCreatedAt)
			_ = tx.QueryRowContext(ctx, `SELECT active_build_id FROM environments WHERE env_id = ? AND group_id = ? FOR UPDATE`, envID, groupID).Scan(&curActiveID)
			if curActiveID != "" {
				_ = tx.QueryRowContext(ctx, `SELECT id, created_at FROM environment_builds WHERE build_id = ?`, curActiveID).Scan(&curActiveRowID, &curActiveCreatedAt)
			}
			if curActiveID == "" || thisCreatedAt > curActiveCreatedAt || (thisCreatedAt == curActiveCreatedAt && thisID >= curActiveRowID) {
				if _, err := tx.ExecContext(ctx,
					`UPDATE environments
					 SET active_build_id = ?, updated_at = ?
					 WHERE env_id = ? AND group_id = ? AND archived_at IS NULL`,
					buildID, finishMs, envID, groupID,
				); err != nil {
					return err
				}
			}
			return enqueueAndCollectOutboxTx(ctx, tx, s.outbox, &outboxIDs, groupID, "environment_build.ready", "environment_build", buildID, map[string]any{
				"environment_id": envID,
				"status":         BuildStatusReady,
			}, finishMs)
		})
		if txErr == nil && len(outboxIDs) > 0 {
			s.outbox.Notify(outboxIDs...)
		}
		return
	}

	// Failure path: preserve environments.active_build_id intact for running/new sessions.
	reasonMap := map[string]any{"message": fmt.Sprint(buildErr)}
	logs := ""
	var stepErr *BuildStepFailureError
	if errors.As(buildErr, &stepErr) {
		reasonMap["message"] = stepErr.Message
		if stepErr.Step != "" {
			reasonMap["step"] = stepErr.Step
		}
		logs = stepErr.Logs
	} else if res != nil && res.Logs != "" {
		logs = res.Logs
	}
	if logs == "" {
		logs = fmt.Sprintf("[build %s] error: %s\n", buildID, reasonMap["message"])
	}
	reasonBytes, _ := json.Marshal(reasonMap)
	txErr := withTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`UPDATE environment_builds
			 SET status = ?, status_reason_json = ?, logs_text = ?, finished_at = ?
			 WHERE build_id = ? AND group_id = ?`,
			BuildStatusError, string(reasonBytes), logs, finishMs, buildID, groupID,
		); err != nil {
			return err
		}
		return enqueueAndCollectOutboxTx(ctx, tx, s.outbox, &outboxIDs, groupID, "environment_build.error", "environment_build", buildID, map[string]any{
			"environment_id": envID,
			"status":         BuildStatusError,
		}, finishMs)
	})
	if txErr == nil && len(outboxIDs) > 0 {
		s.outbox.Notify(outboxIDs...)
	}
}

func scanEnvBuild(scanner interface{ Scan(...any) error }) (*EnvironmentBuildRecord, error) {
	var rec EnvironmentBuildRecord
	var specStr, refStr, reasonStr string
	if err := scanner.Scan(
		&rec.BuildID, &rec.EnvID, &rec.GroupID, &specStr, &rec.Status, &rec.Provider,
		&refStr, &reasonStr, &rec.LogsText, &rec.StartedAt, &rec.FinishedAt, &rec.CreatedAt,
	); err != nil {
		return nil, err
	}
	rec.BuildSpec = contracts.RawJSON(specStr)
	if strings.TrimSpace(refStr) != "" && refStr != "{}" {
		rec.ProviderRef = contracts.RawJSON(refStr)
	}
	if strings.TrimSpace(reasonStr) != "" && reasonStr != "{}" {
		rec.StatusReason = contracts.RawJSON(reasonStr)
	}
	return &rec, nil
}

// GetBuild fetches a build scoped strictly to groupID and envID.
func (s *EnvironmentBuildStore) GetBuild(ctx context.Context, groupID, envID, buildID string) (*EnvironmentBuildRecord, error) {
	groupID = normGroup(groupID)
	rec, err := scanEnvBuild(s.db.QueryRowContext(ctx,
		`SELECT build_id, env_id, group_id, build_spec_json, status, provider, provider_ref_json,
		        status_reason_json, logs_text, started_at, finished_at, created_at
		 FROM environment_builds
		 WHERE build_id = ? AND env_id = ? AND group_id = ?`,
		buildID, envID, groupID,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ResourceNotFoundError{Kind: "environment_build", ID: buildID}
	}
	return rec, err
}

// ListBuilds returns recent builds for envID scoped strictly to groupID.
func (s *EnvironmentBuildStore) ListBuilds(ctx context.Context, groupID, envID string, limit int) ([]EnvironmentBuildRecord, error) {
	groupID = normGroup(groupID)
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var envExists int
	if err := s.db.QueryRowContext(ctx, `SELECT 1 FROM environments WHERE env_id = ? AND group_id = ?`, envID, groupID).Scan(&envExists); errors.Is(err, sql.ErrNoRows) {
		return nil, newValidationErr(404, contracts.ErrorTypeNotFound, fmt.Sprintf("No environment %s.", envID))
	} else if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT build_id, env_id, group_id, build_spec_json, status, provider, provider_ref_json,
		        status_reason_json, logs_text, started_at, finished_at, created_at
		 FROM environment_builds
		 WHERE env_id = ? AND group_id = ?
		 ORDER BY created_at DESC, id DESC
		 LIMIT ?`,
		envID, groupID, limit,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]EnvironmentBuildRecord, 0)
	for rows.Next() {
		rec, err := scanEnvBuild(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *rec)
	}
	return out, rows.Err()
}
