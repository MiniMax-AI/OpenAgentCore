package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func presentMemoryStore(rec *store.MemoryStoreRecord) map[string]any {
	meta := map[string]any{}
	if len(rec.MetadataJSON) > 0 && string(rec.MetadataJSON) != "null" {
		var m map[string]any
		if json.Unmarshal(rec.MetadataJSON, &m) == nil && m != nil {
			meta = m
		}
	}
	return map[string]any{
		"id":          rec.MemoryStoreID,
		"type":        "memory_store",
		"name":        rec.Name,
		"description": rec.Description,
		"metadata":    meta,
		"archived_at": isoPtr(rec.ArchivedAt),
		"created_at":  isoMs(rec.CreatedAt),
		"updated_at":  isoMs(rec.UpdatedAt),
	}
}

func presentMemory(rec *store.MemoryRecord) map[string]any {
	return map[string]any{
		"id":                 rec.MemoryID,
		"type":               "memory",
		"memory_store_id":    rec.MemoryStoreID,
		"path":               rec.Path,
		"content":            rec.Content,
		"content_size_bytes": rec.ContentSizeBytes,
		"content_sha256":     rec.ContentSHA256,
		"memory_version_id":  rec.MemoryVersionID,
		"created_at":         isoMs(rec.CreatedAt),
		"updated_at":         isoMs(rec.UpdatedAt),
	}
}

func presentMemoryListItem(item store.MemoryListItem) map[string]any {
	if item.PrefixOnly {
		return map[string]any{
			"type": "memory_prefix",
			"path": item.PrefixPath,
		}
	}
	return presentMemory(item.Memory)
}

func presentMemoryVersion(rec *store.MemoryVersionRecord) map[string]any {
	var createdBy any
	if len(rec.CreatedByJSON) > 0 && string(rec.CreatedByJSON) != "null" {
		_ = json.Unmarshal(rec.CreatedByJSON, &createdBy)
	}
	if createdBy == nil {
		createdBy = map[string]any{"type": "api_actor", "api_key_id": "apikey_system"}
	}
	var redactedBy any
	if len(rec.RedactedByJSON) > 0 && string(rec.RedactedByJSON) != "null" {
		_ = json.Unmarshal(rec.RedactedByJSON, &redactedBy)
	}
	return map[string]any{
		"id":                 rec.MemoryVersionID,
		"type":               "memory_version",
		"memory_id":          rec.MemoryID,
		"memory_store_id":    rec.MemoryStoreID,
		"operation":          rec.Operation,
		"path":               rec.Path,
		"content":            rec.Content,
		"content_size_bytes": rec.ContentSizeBytes,
		"content_sha256":     rec.ContentSHA256,
		"created_by":         createdBy,
		"redacted_at":        isoPtr(rec.RedactedAt),
		"redacted_by":        redactedBy,
		"created_at":         isoMs(rec.CreatedAt),
	}
}

func memoryActorFromPrincipal(p *contracts.AuthPrincipal) map[string]any {
	if p == nil {
		return map[string]any{"type": "api_actor", "api_key_id": "apikey_system"}
	}
	if p.TokenType == "session" && p.SubjectID != "" {
		return map[string]any{"type": "user_actor", "user_id": p.SubjectID}
	}
	id := strings.TrimSpace(p.TokenID)
	if id == "" {
		id = strings.TrimSpace(p.SubjectID)
	}
	if id == "" {
		id = "apikey_" + p.GroupID
	}
	return map[string]any{"type": "api_actor", "api_key_id": id}
}

func parseTimeFilterMs(raw string) (*int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, raw); err == nil {
			ms := t.UnixMilli()
			return &ms, nil
		}
	}
	if ms, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return &ms, nil
	}
	return nil, &store.InvalidInputError{Message: fmt.Sprintf("invalid timestamp filter %q (expected RFC 3339)", raw)}
}

func (cp *ControlPlane) handleMemoryStores(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, rest []string) {
	p, ok := PrincipalFromContext(r.Context())
	if !ok {
		writeAPIError(w, http.StatusUnauthorized, contracts.NewAPIError(contracts.ErrorTypeAuthentication, "unauthenticated"))
		return
	}
	if cp.Memory == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "memory_stores endpoint is not enabled"))
		return
	}

	switch len(rest) {
	case 0:
		switch r.Method {
		case http.MethodGet:
			if err := checkQueryParams(r, dialect, "limit", "page", "include_archived", "created_at[gte]", "created_at[lte]"); err != nil {
				writeStoreError(w, err)
				return
			}
			q := r.URL.Query()
			includeArchived := false
			if rawArch := strings.TrimSpace(q.Get("include_archived")); rawArch != "" {
				parsed, perr := strconv.ParseBool(rawArch)
				if perr != nil {
					writeStoreError(w, &store.InvalidInputError{Message: "include_archived must be true or false"})
					return
				}
				includeArchived = parsed
			}
			gteMs, err := parseTimeFilterMs(q.Get("created_at[gte]"))
			if err != nil {
				writeStoreError(w, err)
				return
			}
			lteMs, err := parseTimeFilterMs(q.Get("created_at[lte]"))
			if err != nil {
				writeStoreError(w, err)
				return
			}
			lim, _ := strconv.Atoi(q.Get("limit"))
			list, next, lerr := cp.Memory.ListStoresFiltered(r.Context(), p.GroupID, includeArchived, gteMs, lteMs, q.Get("page"), lim)
			if lerr != nil {
				writeStoreError(w, lerr)
				return
			}
			out := make([]map[string]any, 0, len(list))
			for i := range list {
				out = append(out, presentMemoryStore(&list[i]))
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_page": nextPageValue(next)})

		case http.MethodPost:
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			raw, err := readBodyLimited(r)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			var req struct {
				Name        string            `json:"name"`
				Description string            `json:"description"`
				Metadata    contracts.RawJSON `json:"metadata"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: "invalid memory_store request body"})
				return
			}
			rec, err := cp.Memory.CreateStore(r.Context(), p.GroupID, req.Name, req.Description, req.Metadata)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentMemoryStore(rec))

		default:
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		}

	case 1:
		storeID := rest[0]
		switch r.Method {
		case http.MethodGet:
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			rec, err := cp.Memory.GetStore(r.Context(), p.GroupID, storeID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentMemoryStore(rec))

		case http.MethodPost:
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			raw, err := readBodyLimited(r)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			var req struct {
				Name        *string             `json:"name"`
				Description *string             `json:"description"`
				Metadata    map[string]*string  `json:"metadata"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: "invalid memory_store update body"})
				return
			}
			rec, err := cp.Memory.UpdateStore(r.Context(), p.GroupID, storeID, req.Name, req.Description, req.Metadata)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentMemoryStore(rec))

		case http.MethodDelete:
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			if err := cp.Memory.DeleteStore(r.Context(), p.GroupID, storeID); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"id": storeID, "type": "memory_store_deleted"})

		default:
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		}

	default:
		storeID := rest[0]
		switch rest[1] {
		case "archive":
			if len(rest) != 2 || r.Method != http.MethodPost {
				writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
				return
			}
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			rec, err := cp.Memory.ArchiveStore(r.Context(), p.GroupID, storeID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentMemoryStore(rec))

		case "memories":
			cp.handleMemoryEntries(w, r, dialect, p, storeID, rest[2:])

		case "memory_versions":
			cp.handleMemoryVersions(w, r, dialect, p, storeID, rest[2:])

		default:
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown memory_store subresource"))
		}
	}
}

func (cp *ControlPlane) handleMemoryEntries(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, p *contracts.AuthPrincipal, storeID string, rest []string) {
	actor := memoryActorFromPrincipal(p)
	switch len(rest) {
	case 0:
		switch r.Method {
		case http.MethodGet:
			if err := checkQueryParams(r, dialect, "depth", "limit", "page", "path_prefix", "view"); err != nil {
				writeStoreError(w, err)
				return
			}
			q := r.URL.Query()
			depth := 0
			if rawDepth := strings.TrimSpace(q.Get("depth")); rawDepth != "" {
				d, err := strconv.Atoi(rawDepth)
				if err != nil || (d != 0 && d != 1) {
					writeStoreError(w, &store.InvalidInputError{Message: "depth must be 0 or 1"})
					return
				}
				depth = d
			}
			lim, _ := strconv.Atoi(q.Get("limit"))
			view := strings.TrimSpace(q.Get("view"))
			if view == "" {
				view = "basic"
			}
			items, next, err := cp.Memory.ListMemories(r.Context(), p.GroupID, storeID, q.Get("path_prefix"), depth, view, q.Get("page"), lim)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			out := make([]map[string]any, 0, len(items))
			for _, it := range items {
				out = append(out, presentMemoryListItem(it))
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_page": nextPageValue(next)})

		case http.MethodPost:
			if err := checkQueryParams(r, dialect, "view"); err != nil {
				writeStoreError(w, err)
				return
			}
			raw, err := readBodyLimited(r)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			var req struct {
				Path    string  `json:"path"`
				Content *string `json:"content"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: "invalid memory create body"})
				return
			}
			if req.Content == nil {
				writeStoreError(w, &store.InvalidInputError{Message: "content is required"})
				return
			}
			view := strings.TrimSpace(r.URL.Query().Get("view"))
			if view == "" {
				view = "basic"
			}
			rec, err := cp.Memory.CreateMemory(r.Context(), p.GroupID, storeID, req.Path, *req.Content, view, actor)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentMemory(rec))

		default:
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		}

	case 1:
		memID := rest[0]
		switch r.Method {
		case http.MethodGet:
			if err := checkQueryParams(r, dialect, "view"); err != nil {
				writeStoreError(w, err)
				return
			}
			view := strings.TrimSpace(r.URL.Query().Get("view"))
			if view == "" {
				view = "full"
			}
			rec, err := cp.Memory.GetMemory(r.Context(), p.GroupID, storeID, memID, view)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentMemory(rec))

		case http.MethodPost:
			if err := checkQueryParams(r, dialect, "view"); err != nil {
				writeStoreError(w, err)
				return
			}
			raw, err := readBodyLimited(r)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			var req struct {
				Path         *string `json:"path"`
				Content      *string `json:"content"`
				Precondition *struct {
					Type          string  `json:"type"`
					ContentSHA256 *string `json:"content_sha256"`
				} `json:"precondition"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: "invalid memory update body"})
				return
			}
			var preSHA *string
			if req.Precondition != nil {
				if req.Precondition.Type != "content_sha256" {
					writeStoreError(w, &store.InvalidInputError{Message: fmt.Sprintf("unsupported precondition type %q", req.Precondition.Type)})
					return
				}
				if req.Precondition.ContentSHA256 == nil || strings.TrimSpace(*req.Precondition.ContentSHA256) == "" {
					writeStoreError(w, &store.InvalidInputError{Message: "content_sha256 precondition requires content_sha256"})
					return
				}
				val := strings.TrimSpace(*req.Precondition.ContentSHA256)
				preSHA = &val
			}
			view := strings.TrimSpace(r.URL.Query().Get("view"))
			if view == "" {
				view = "basic"
			}
			rec, err := cp.Memory.UpdateMemory(r.Context(), p.GroupID, storeID, memID, req.Path, req.Content, preSHA, view, actor)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentMemory(rec))

		case http.MethodDelete:
			if err := checkQueryParams(r, dialect, "expected_content_sha256"); err != nil {
				writeStoreError(w, err)
				return
			}
			var expectedSHA *string
			if rawSHA := strings.TrimSpace(r.URL.Query().Get("expected_content_sha256")); rawSHA != "" {
				expectedSHA = &rawSHA
			}
			if err := cp.Memory.DeleteMemory(r.Context(), p.GroupID, storeID, memID, expectedSHA, actor); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"id": memID, "type": "memory_deleted"})

		default:
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		}

	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown memory endpoint"))
	}
}

func (cp *ControlPlane) handleMemoryVersions(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, p *contracts.AuthPrincipal, storeID string, rest []string) {
	actor := memoryActorFromPrincipal(p)
	switch len(rest) {
	case 0:
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
			return
		}
		if err := checkQueryParams(r, dialect, "api_key_id", "created_at[gte]", "created_at[lte]", "limit", "memory_id", "operation", "page", "service_account_id", "session_id", "view"); err != nil {
			writeStoreError(w, err)
			return
		}
		q := r.URL.Query()
		view := strings.TrimSpace(q.Get("view"))
		if view == "" {
			view = "basic"
		}
		lim, _ := strconv.Atoi(q.Get("limit"))
		gteMs, err := parseTimeFilterMs(q.Get("created_at[gte]"))
		if err != nil {
			writeStoreError(w, err)
			return
		}
		lteMs, err := parseTimeFilterMs(q.Get("created_at[lte]"))
		if err != nil {
			writeStoreError(w, err)
			return
		}
		list, next, err := cp.Memory.ListMemoryVersionsFiltered(
			r.Context(), p.GroupID, storeID, q.Get("memory_id"),
			q.Get("operation"), q.Get("session_id"), q.Get("api_key_id"), q.Get("service_account_id"),
			gteMs, lteMs, view, q.Get("page"), lim,
		)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		out := make([]map[string]any, 0, len(list))
		for i := range list {
			out = append(out, presentMemoryVersion(&list[i]))
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_page": nextPageValue(next)})

	case 1:
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
			return
		}
		if err := checkQueryParams(r, dialect, "view"); err != nil {
			writeStoreError(w, err)
			return
		}
		view := strings.TrimSpace(r.URL.Query().Get("view"))
		if view == "" {
			view = "full"
		}
		rec, err := cp.Memory.GetMemoryVersion(r.Context(), p.GroupID, storeID, rest[0], view)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, presentMemoryVersion(rec))

	case 2:
		if rest[1] != "redact" || r.Method != http.MethodPost {
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown memory_version endpoint"))
			return
		}
		if err := checkQueryParams(r, dialect); err != nil {
			writeStoreError(w, err)
			return
		}
		rec, err := cp.Memory.RedactMemoryVersion(r.Context(), p.GroupID, storeID, rest[0], actor)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, presentMemoryVersion(rec))

	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown memory_version endpoint"))
	}
}
