//go:build microsandbox

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/sandbox"
)

type instRecord struct {
	sessionID  string
	generation int64
	attempt    int
	volumeRef  string
}

func requirePost(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodPost {
		writeErr(w, http.StatusMethodNotAllowed, fmt.Errorf("method %s not allowed", r.Method))
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	return true
}

func main() {
	addr := flag.String("addr", "127.0.0.1:18095", "HTTP listen address for MicroSandbox SPI bridge")
	msbHome := flag.String("msb-home", os.Getenv("MSB_HOME"), "MicroSandbox home dir")
	image := flag.String("image", "node:22-bookworm-slim", "MicroSandbox OCI image")
	workerPath := flag.String("worker-path", "", "Path to worker bundle JS copied to /opt/oac/worker.mjs")
	workerPort := flag.Int("worker-port", 18400, "Host RPC port used by guest sandbox worker")
	flag.Parse()

	if *workerPath == "" {
		log.Fatal("-worker-path is required")
	}
	wBytes, err := os.ReadFile(*workerPath)
	if err != nil {
		log.Fatalf("read worker-path: %v", err)
	}
	sum := sha256.Sum256(wBytes)
	workerSHA := hex.EncodeToString(sum[:])

	prov, err := sandbox.NewMicroSandboxProvider(sandbox.MicroSandboxConfig{
		MSBHome:         *msbHome,
		DefaultImage:    *image,
		WorkerArtifacts: map[string]string{workerSHA: *workerPath},
	})
	if err != nil {
		log.Fatalf("NewMicroSandboxProvider: %v", err)
	}

	var instMu sync.Mutex
	instances := make(map[string]instRecord)

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			writeErr(w, http.StatusMethodNotAllowed, fmt.Errorf("method %s not allowed", r.Method))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("/create", func(w http.ResponseWriter, r *http.Request) {
		if !requirePost(w, r) {
			return
		}
		var req struct {
			SessionID   string `json:"session_id"`
			Generation  int64  `json:"generation"`
			Attempt     int    `json:"attempt"`
			NetworkMode string `json:"network_mode"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		if req.Attempt <= 0 {
			req.Attempt = 1
		}
		netJSON := contracts.RawJSON(`{"type":"limited"}`)
		if req.NetworkMode == "public-internet" {
			netJSON = contracts.RawJSON(`{"type":"unrestricted"}`)
		}
		sbName := fmt.Sprintf("oac-mma-%s-g%d-a%d", req.SessionID, req.Generation, req.Attempt)
		volName := "vol-" + req.SessionID
		patches := []contracts.RootfsPatch{
			{Kind: contracts.PatchSymlink, Target: "/workspace/.home", Link: "/root", Replace: true},
			{Kind: contracts.PatchMkdir, Path: "/mnt/session", Mode: 0o755},
			{Kind: contracts.PatchSymlink, Target: "/workspace/.ma/events/" + req.SessionID, Link: "/mnt/session/events", Replace: true},
		}
		inst, err := prov.Create(r.Context(), contracts.SandboxCreateOptions{
			SandboxName:    sbName,
			SessionID:      req.SessionID,
			Generation:     req.Generation,
			Attempt:        req.Attempt,
			ImageRef:       *image,
			VolumeName:     volName,
			NetworkingJSON: netJSON,
			WorkerPort:     *workerPort,
			Patches:        patches,
			Labels: map[string]string{
				"oac.worker_artifact_sha256": workerSHA,
				"mma.session_id":             req.SessionID,
				"mma.generation":             strconv.FormatInt(req.Generation, 10),
				"mma.attempt":                strconv.Itoa(req.Attempt),
			},
		})
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		volRef := inst.VolumeRef
		if volRef == "" {
			volRef = volName
		}
		instMu.Lock()
		instances[inst.InstanceRef] = instRecord{
			sessionID:  req.SessionID,
			generation: req.Generation,
			attempt:    req.Attempt,
			volumeRef:  volRef,
		}
		instMu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"provider_instance_ref": inst.InstanceRef,
			"state":                 "ready",
			"tags": map[string]any{
				"session_id": req.SessionID,
				"generation": req.Generation,
				"attempt":    req.Attempt,
			},
		})
	})

	mux.HandleFunc("/bootstrap", func(w http.ResponseWriter, r *http.Request) {
		if !requirePost(w, r) {
			return
		}
		var req struct {
			InstanceRef string            `json:"provider_instance_ref"`
			Command     []string          `json:"command"`
			Env         map[string]string `json:"env"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		launchCmd := `set -eu
HEX=$(awk '$2 == "00000000" { print $3; exit }' /proc/net/route 2>/dev/null || true)
if [ "${#HEX}" -eq 8 ] && [ -n "${MA_WORKER__CONTROL_PLANE_URL:-}" ]; then
  GW=$(printf "%d.%d.%d.%d" "0x${HEX:6:2}" "0x${HEX:4:2}" "0x${HEX:2:2}" "0x${HEX:0:2}" 2>/dev/null || true)
  if [ -n "$GW" ]; then
    MA_WORKER__CONTROL_PLANE_URL=$(printf "%s" "$MA_WORKER__CONTROL_PLANE_URL" | sed "s/HOST_GATEWAY/$GW/g")
    export MA_WORKER__CONTROL_PLANE_URL
  fi
fi
mkdir -p /workspace/.ma/events/"$MA_WORKER__SESSION_ID" /mnt/session
ln -sfn /workspace/.ma/events/"$MA_WORKER__SESSION_ID" /mnt/session/events
`
		if len(req.Command) > 0 {
			var shArgs string
			for _, a := range req.Command {
				shArgs += " '" + escapeSingleQuote(a) + "'"
			}
			launchCmd += "nohup" + shArgs + " >/workspace/.ma/worker.log 2>&1 </dev/null &\n"
		} else {
			launchCmd += "nohup node /opt/oac/worker.mjs >/workspace/.ma/worker.log 2>&1 </dev/null &\n"
		}
		envMap := map[string]string{
			"HOME":                  "/workspace/.home",
			"TMPDIR":                "/workspace/.tmp",
			"MA_WORKER__WORKSPACE":  "/workspace",
			"MA_WORKER__EVENTS_DIR": "/mnt/session/events",
		}
		for k, v := range req.Env {
			envMap[k] = v
		}
		h, err := prov.ExecStream(r.Context(), req.InstanceRef, contracts.ExecStreamSpec{
			Cmd:  "bash",
			Args: []string{"-c", launchCmd},
			Cwd:  "/workspace",
			Env:  envMap,
		}, io.Discard, os.Stderr)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		code, wErr := h.Wait(r.Context())
		_ = h.Close()
		if wErr != nil || code != 0 {
			writeErr(w, http.StatusInternalServerError, fmt.Errorf("bootstrap worker exited code=%d err=%v", code, wErr))
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("/get", func(w http.ResponseWriter, r *http.Request) {
		if !requirePost(w, r) {
			return
		}
		var req struct {
			InstanceRef string `json:"provider_instance_ref"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		inst, err := prov.Inspect(r.Context(), req.InstanceRef)
		if err != nil {
			if errors.Is(err, sandbox.ErrSandboxNotFound) {
				writeJSON(w, http.StatusOK, map[string]any{"found": false})
				return
			}
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		instMu.Lock()
		rec, ok := instances[inst.InstanceRef]
		instMu.Unlock()
		gen := rec.generation
		att := rec.attempt
		if !ok || att <= 0 {
			att = 1
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"found": true,
			"instance": map[string]any{
				"provider_instance_ref": inst.InstanceRef,
				"state":                 mapBridgeState(inst.State),
				"tags": map[string]any{
					"session_id": rec.sessionID,
					"generation": gen,
					"attempt":    att,
				},
			},
		})
	})

	mux.HandleFunc("/destroy", func(w http.ResponseWriter, r *http.Request) {
		if !requirePost(w, r) {
			return
		}
		var req struct {
			InstanceRef        string `json:"provider_instance_ref"`
			SessionID          string `json:"session_id"`
			RetainWorkspaceVol bool   `json:"retain_workspace_volume"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		instMu.Lock()
		rec, ok := instances[req.InstanceRef]
		delete(instances, req.InstanceRef)
		instMu.Unlock()
		volRef := rec.volumeRef
		if volRef == "" && req.SessionID != "" {
			volRef = "vol-" + req.SessionID
		}
		if !ok && volRef == "" {
			if inst, iErr := prov.Inspect(r.Context(), req.InstanceRef); iErr == nil && inst != nil {
				volRef = inst.VolumeRef
			}
		}
		if err := prov.Stop(r.Context(), req.InstanceRef); err != nil && !errors.Is(err, sandbox.ErrSandboxNotFound) {
			writeErr(w, http.StatusInternalServerError, fmt.Errorf("stop %s: %w", req.InstanceRef, err))
			return
		}
		if err := prov.Remove(r.Context(), req.InstanceRef); err != nil && !errors.Is(err, sandbox.ErrSandboxNotFound) {
			writeErr(w, http.StatusInternalServerError, fmt.Errorf("remove %s: %w", req.InstanceRef, err))
			return
		}
		if !req.RetainWorkspaceVol && volRef != "" {
			if err := prov.RemoveVolume(r.Context(), volRef); err != nil && !errors.Is(err, sandbox.ErrSandboxNotFound) {
				writeErr(w, http.StatusInternalServerError, fmt.Errorf("remove volume %s: %w", volRef, err))
				return
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("/list", func(w http.ResponseWriter, r *http.Request) {
		if !requirePost(w, r) {
			return
		}
		list, err := prov.List(r.Context())
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		out := make([]map[string]any, 0, len(list))
		for _, item := range list {
			sid := ""
			var gen int64
			attempt := 1
			if item.Labels != nil {
				sid = item.Labels["mma.session_id"]
				gen, _ = strconv.ParseInt(item.Labels["mma.generation"], 10, 64)
				if a, err := strconv.Atoi(item.Labels["mma.attempt"]); err == nil && a > 0 {
					attempt = a
				}
			}
			if sid == "" {
				continue
			}
			out = append(out, map[string]any{
				"provider_instance_ref": item.InstanceRef,
				"state":                 mapBridgeState(item.State),
				"tags":                  map[string]any{"session_id": sid, "generation": gen, "attempt": attempt},
			})
		}
		writeJSON(w, http.StatusOK, map[string]any{"items": out})
	})

	srv := &http.Server{
		Addr:              *addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	shutdownDone := make(chan struct{})
	go func() {
		defer close(shutdownDone)
		sigCh := make(chan os.Signal, 2)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)

		instMu.Lock()
		remaining := make(map[string]instRecord, len(instances))
		for k, v := range instances {
			remaining[k] = v
		}
		instMu.Unlock()
		for ref, rec := range remaining {
			_ = prov.Stop(ctx, ref)
			_ = prov.Remove(ctx, ref)
			if rec.volumeRef != "" {
				_ = prov.RemoveVolume(ctx, rec.volumeRef)
			}
		}
	}()
	log.Printf("msb-bridge listening on %s (worker=%s sha=%s)", *addr, filepath.Base(*workerPath), workerSHA[:12])
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatalf("msb-bridge: %v", err)
	}
	<-shutdownDone
}

func mapBridgeState(state string) string {
	switch state {
	case "", "running", "started", "ready":
		return "ready"
	case "stopped", "paused":
		return "paused"
	case "creating", "starting":
		return "creating"
	default:
		return state
	}
}

func escapeSingleQuote(s string) string {
	out := ""
	for _, r := range s {
		if r == '\'' {
			out += `'\''`
		} else {
			out += string(r)
		}
	}
	return out
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]any{"error": err.Error()})
}
