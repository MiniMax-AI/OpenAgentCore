package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/policy"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func writePolicyError(w http.ResponseWriter, err *policy.PolicyError) {
	if err == nil {
		return
	}
	if err.RetryAfterSeconds > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(err.RetryAfterSeconds))
	}
	writeAPIError(w, err.Status, err.APIError)
}

func principalQuotaFromAttributes(p *contracts.AuthPrincipal) *policy.QuotaOverride {
	if p == nil || len(p.Attributes) == 0 {
		return nil
	}
	var out policy.QuotaOverride
	hasAny := false
	if v := strings.TrimSpace(p.Attributes["quota_qps"]); v != "" {
		if f, err := strconv.ParseFloat(v, 64); err == nil && f >= 0 {
			out.QPS = &f
			hasAny = true
		}
	}
	if v := strings.TrimSpace(p.Attributes["quota_max_running_sessions"]); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			out.MaxRunningSessions = &n
			hasAny = true
		}
	}
	if !hasAny {
		return nil
	}
	return &out
}

func presentWebhookEndpoint(rec *store.WebhookEndpointRecord, plainSecret string) map[string]any {
	out := map[string]any{
		"type":             "webhook_endpoint",
		"id":               rec.EndpointID,
		"url":              rec.URL,
		"description":      rec.Description,
		"event_types":      rec.EventTypes,
		"status":           rec.Status,
		"disabled_reason":  rec.DisabledReason,
		"failing_since_ms": rec.FailingSinceMs,
		"created_at":       isoMs(rec.CreatedAt),
		"updated_at":       isoMs(rec.UpdatedAt),
	}
	if plainSecret != "" {
		out["secret"] = plainSecret
	}
	return out
}

func presentEnvironmentBuild(rec *store.EnvironmentBuildRecord) map[string]any {
	var specAny, refAny, reasonAny any
	_ = json.Unmarshal(rec.BuildSpec, &specAny)
	if len(rec.ProviderRef) > 0 {
		_ = json.Unmarshal(rec.ProviderRef, &refAny)
	}
	if len(rec.StatusReason) > 0 {
		_ = json.Unmarshal(rec.StatusReason, &reasonAny)
	}
	out := map[string]any{
		"type":           "environment_build",
		"id":             rec.BuildID,
		"environment_id": rec.EnvID,
		"status":         rec.Status,
		"provider":       rec.Provider,
		"build_spec":     specAny,
		"created_at":     isoMs(rec.CreatedAt),
	}
	if refAny != nil {
		out["provider_ref"] = refAny
	}
	if reasonAny != nil {
		out["status_reason"] = reasonAny
	}
	if len(rec.Installed) > 0 {
		out["installed"] = json.RawMessage(rec.Installed)
	}
	if rec.StartedAt > 0 {
		out["started_at"] = isoMs(rec.StartedAt)
	}
	if rec.FinishedAt > 0 {
		out["finished_at"] = isoMs(rec.FinishedAt)
	}
	return out
}

func (cp *ControlPlane) handleWebhookEndpoints(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, rest []string) {
	if cp.WebhookEndpoints == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "webhook endpoints store is not configured"))
		return
	}
	p, _ := PrincipalFromContext(r.Context())

	switch len(rest) {
	case 0:
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect, "limit", "page"); err != nil {
				writeStoreError(w, err)
				return
			}
			lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			list, next, err := cp.WebhookEndpoints.List(r.Context(), p.GroupID, r.URL.Query().Get("page"), lim)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			out := make([]map[string]any, 0, len(list))
			for i := range list {
				out = append(out, presentWebhookEndpoint(&list[i], ""))
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_page": nextPageValue(next)})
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
			req, err := contracts.ValidateCreateWebhookEndpointRequest(raw)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			rec, plainSecret, err := cp.WebhookEndpoints.Create(r.Context(), p.GroupID, req.URL, req.Description, req.EventTypes, req.Status)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentWebhookEndpoint(rec, plainSecret))
			return
		}
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))

	case 1:
		epID := rest[0]
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			rec, err := cp.WebhookEndpoints.Get(r.Context(), p.GroupID, epID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentWebhookEndpoint(rec, ""))
			return
		}
		if r.Method == http.MethodDelete {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			if err := cp.WebhookEndpoints.Delete(r.Context(), p.GroupID, epID); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"type": "webhook_endpoint_deleted", "id": epID})
			return
		}
		// An endpoint is changed with PATCH on both prefixes. /v1 also takes POST and PUT,
		// as it does for every resource.
		if r.Method != http.MethodPatch && (dialect != contracts.DialectMA || (r.Method != http.MethodPost && r.Method != http.MethodPut)) {
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, fmt.Sprintf("method %s not allowed on a webhook endpoint; use PATCH to change it", r.Method)))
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
		req, err := contracts.ValidateUpdateWebhookEndpointRequest(raw)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		rec, err := cp.WebhookEndpoints.Update(r.Context(), p.GroupID, epID, req.URL, req.Description, req.EventTypes, req.HasEvents, req.Status)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, presentWebhookEndpoint(rec, ""))

	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown webhook endpoint route"))
	}
}

func (cp *ControlPlane) handleWebhooks(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, rest []string) {
	if cp.Outbox == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "outbox store is not configured"))
		return
	}
	p, _ := PrincipalFromContext(r.Context())
	if len(rest) == 0 && r.Method == http.MethodGet {
		if err := checkQueryParams(r, dialect, "limit", "topic"); err != nil {
			writeStoreError(w, err)
			return
		}
		lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		topic := strings.TrimSpace(r.URL.Query().Get("topic"))
		if topic == "" {
			topic = contracts.OutboxTopicCMAWebhook
		}
		list, err := cp.Outbox.ListDeliveries(r.Context(), p.GroupID, topic, lim)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": list, "next_page": nil})
		return
	}
	writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown webhooks endpoint"))
}

func (cp *ControlPlane) handleEnvironmentBuilds(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, groupID, envID string, rest []string) {
	if cp.EnvBuilds == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "environment builds store is not configured"))
		return
	}
	switch len(rest) {
	case 0:
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect, "limit"); err != nil {
				writeStoreError(w, err)
				return
			}
			lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			list, err := cp.EnvBuilds.ListBuilds(r.Context(), groupID, envID, lim)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			out := make([]map[string]any, 0, len(list))
			for i := range list {
				out = append(out, presentEnvironmentBuild(&list[i]))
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
			force, err := contracts.ValidateEnvironmentBuildRequest(raw)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			rec, err := cp.EnvBuilds.CreateBuild(r.Context(), groupID, envID, force)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			// 202: the build goes on after this answer.
			writeJSON(w, http.StatusAccepted, presentEnvironmentBuild(rec))
			return
		}
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))

	case 1:
		buildID := rest[0]
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "GET required"))
			return
		}
		if err := checkQueryParams(r, dialect); err != nil {
			writeStoreError(w, err)
			return
		}
		rec, err := cp.EnvBuilds.GetBuild(r.Context(), groupID, envID, buildID)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, presentEnvironmentBuild(rec))

	case 2:
		buildID := rest[0]
		if err := checkQueryParams(r, dialect); err != nil {
			writeStoreError(w, err)
			return
		}
		if rest[1] == "activate" {
			if r.Method != http.MethodPost {
				writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
				return
			}
			if _, err := cp.EnvBuilds.SetActiveBuild(r.Context(), groupID, envID, buildID); err != nil {
				writeStoreError(w, err)
				return
			}
			env, err := cp.Envs.Get(r.Context(), groupID, envID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentEnvironment(env))
			return
		}
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "GET required"))
			return
		}
		rec, err := cp.EnvBuilds.GetBuild(r.Context(), groupID, envID, buildID)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		switch rest[1] {
		case "status":
			out := map[string]any{
				"type":           "environment_build_status",
				"id":             rec.BuildID,
				"environment_id": rec.EnvID,
				"status":         rec.Status,
			}
			if len(rec.StatusReason) > 0 {
				var sr any
				if json.Unmarshal(rec.StatusReason, &sr) == nil {
					out["status_reason"] = sr
				}
			}
			if len(rec.ProviderRef) > 0 {
				var pr any
				if json.Unmarshal(rec.ProviderRef, &pr) == nil {
					out["provider_ref"] = pr
				}
			}
			writeJSON(w, http.StatusOK, out)
		case "logs":
			// The log grows while the build runs; status says whether more will come, and
			// status_reason why it ended in error.
			out := map[string]any{
				"type":           "environment_build_logs",
				"id":             rec.BuildID,
				"environment_id": rec.EnvID,
				"status":         rec.Status,
				"logs":           rec.LogsText,
			}
			if len(rec.StatusReason) > 0 {
				var sr any
				if json.Unmarshal(rec.StatusReason, &sr) == nil {
					out["status_reason"] = sr
				}
			}
			writeJSON(w, http.StatusOK, out)
		default:
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown environment build endpoint"))
		}

	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown environment build endpoint"))
	}
}
