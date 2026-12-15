package api

import (
	"context"
	"net/http"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// ClusterHarness names one harness the server can run sessions with.
type ClusterHarness struct {
	ID      string `json:"id"`
	Version string `json:"version"`
}

// ClusterResponse is the cluster map: which processes are alive and what they are doing.
type ClusterResponse struct {
	Type           string                  `json:"type"`
	NowMs          int64                   `json:"now_ms"`
	StaleAfterMs   int64                   `json:"stale_after_ms"`
	StoreStatus    string                  `json:"store_status"` // up | down
	MetricsEnabled bool                    `json:"metrics_enabled"`
	Instances      []store.ClusterInstance `json:"instances"`
	Sandboxes      []store.ClusterSandbox  `json:"sandboxes"`
	Harnesses      []ClusterHarness        `json:"harnesses"`
}

// handleCluster serves GET /v1/cluster to administrators. Instances are installation-wide;
// sandboxes are limited to the workspace the administrator is in.
func (cp *ControlPlane) handleCluster(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, sub []string) {
	if cp.Cluster == nil || dialect == contracts.DialectCMA || len(sub) != 0 {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "route not found"))
		return
	}
	if r.Method != http.MethodGet {
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		return
	}
	p, _ := PrincipalFromContext(r.Context())
	if !requireAdmin(w, p, "see the cluster") {
		return
	}

	out := ClusterResponse{
		Type:           "cluster",
		StaleAfterMs:   store.ClusterStaleAfterMs,
		StoreStatus:    "up",
		MetricsEnabled: cp.Telemetry != nil && cp.Telemetry.MetricsEnabled && cp.Telemetry.Registry != nil,
		Instances:      []store.ClusterInstance{},
		Sandboxes:      []store.ClusterSandbox{},
		Harnesses:      []ClusterHarness{},
	}
	if cp.Harnesses != nil {
		for _, h := range cp.Harnesses.List() {
			out.Harnesses = append(out.Harnesses, ClusterHarness{ID: h.ID, Version: h.Version})
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	instances, nowMs, err := cp.Cluster.List(ctx)
	if err != nil {
		// The map is most useful exactly when MySQL is unreachable, so report that instead of failing.
		out.StoreStatus = "down"
		out.NowMs = time.Now().UnixMilli()
		writeJSON(w, http.StatusOK, out)
		return
	}
	out.NowMs, out.Instances = nowMs, instances
	if sandboxes, err := cp.Cluster.Sandboxes(ctx, p.GroupID, 100); err == nil {
		out.Sandboxes = sandboxes
	}
	writeJSON(w, http.StatusOK, out)
}
