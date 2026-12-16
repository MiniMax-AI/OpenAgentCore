package api

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func (cp *ControlPlane) handleEdgeDispatchers(w http.ResponseWriter, r *http.Request, groupID string, sub []string) {
	if cp.EdgeDispatchers == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "edge_dispatchers store not configured"))
		return
	}
	if len(sub) == 0 {
		switch r.Method {
		case http.MethodGet:
			list, err := cp.EdgeDispatchers.List(r.Context(), groupID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": list, "rpc_addr": cp.RPCAddr, "worker_addr": cp.WorkerAddr})
		case http.MethodPost:
			raw, err := readBodyLimited(r)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			if err := contracts.ValidateCreateEdgeDispatcherRequest(raw); err != nil {
				writeStoreError(w, err)
				return
			}
			var req struct {
				Name   string            `json:"name"`
				Labels map[string]string `json:"labels"`
			}
			_ = json.Unmarshal(raw, &req)
			rec, err := cp.EdgeDispatchers.Create(r.Context(), groupID, req.Name, req.Labels)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, rec)
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		}
		return
	}

	if len(sub) == 1 {
		id := strings.TrimSpace(sub[0])
		switch r.Method {
		case http.MethodGet:
			rec, err := cp.EdgeDispatchers.Get(r.Context(), groupID, id)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, rec)
		case http.MethodDelete:
			rec, err := cp.EdgeDispatchers.Revoke(r.Context(), groupID, id)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, rec)
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		}
		return
	}
	writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown edge_dispatchers route"))
}

// handleWorkSpec serves read-only GET /v1/work/{session_id}/sandbox-spec for decoupled Dispatchers (Modes B/C/D).
func (cp *ControlPlane) handleWorkSpec(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/work/"), "/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] != "sandbox-spec" {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown work endpoint"))
		return
	}
	sessionID := parts[0]
	if cp.WorkQueue == nil {
		writeAPIError(w, http.StatusServiceUnavailable, contracts.NewAPIError(contracts.ErrorTypeAPI, "work queue unavailable"))
		return
	}

	bearer := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if bearer == "" {
		bearer = strings.TrimSpace(r.Header.Get("x-internal-key"))
	}
	if bearer == "" {
		writeAPIError(w, http.StatusUnauthorized, contracts.NewAPIError(contracts.ErrorTypeAuthentication, "missing dispatcher authorization"))
		return
	}

	isInternal := len(cp.InternalKey) > 0 && subtle.ConstantTimeCompare([]byte(bearer), cp.InternalKey) == 1
	var edgePrincipal *store.EdgeDispatcherPrincipal
	if !isInternal {
		if cp.EdgeDispatchers == nil {
			writeAPIError(w, http.StatusUnauthorized, contracts.NewAPIError(contracts.ErrorTypeAuthentication, "invalid dispatcher token"))
			return
		}
		p, err := cp.EdgeDispatchers.Authenticate(r.Context(), bearer)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		if p == nil {
			writeAPIError(w, http.StatusUnauthorized, contracts.NewAPIError(contracts.ErrorTypeAuthentication, "invalid or revoked edge dispatcher token"))
			return
		}
		edgePrincipal = p
	}

	if edgePrincipal != nil {
		gid, envType, err := cp.WorkQueue.SessionEnvironmentScope(r.Context(), sessionID)
		if errors.Is(err, sql.ErrNoRows) {
			writeAPIError(w, http.StatusForbidden, contracts.NewAPIError(contracts.ErrorTypePermission, "edge dispatcher cannot access this session"))
			return
		}
		if err != nil {
			writeStoreError(w, err)
			return
		}
		if gid != edgePrincipal.GroupID || envType != "self_hosted" {
			writeAPIError(w, http.StatusForbidden, contracts.NewAPIError(contracts.ErrorTypePermission, "edge dispatcher cannot access this session"))
			return
		}
	}

	spec, _, err := cp.WorkQueue.GetSandboxSpecReadOnly(r.Context(), sessionID)
	if err != nil {
		var nf *store.ResourceNotFoundError
		if errors.As(err, &nf) {
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, err.Error()))
			return
		}
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, spec)
}
