package api

import (
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func nextPageValue(next string) any {
	if next == "" {
		return nil
	}
	return next
}

func extractMultipartRawFilename(fh *multipart.FileHeader) string {
	if cd := fh.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil {
			if rawName := strings.TrimSpace(params["filename"]); rawName != "" {
				return rawName
			}
		}
	}
	return fh.Filename
}

func readMultipartFiles(r *http.Request, fieldNames ...string) ([]store.SkillUploadFile, error) {
	if r.MultipartForm == nil {
		return nil, &store.InvalidInputError{Message: "multipart/form-data body is required"}
	}
	var headers []*multipart.FileHeader
	for _, fn := range fieldNames {
		if list := r.MultipartForm.File[fn]; len(list) > 0 {
			headers = append(headers, list...)
		}
	}
	if len(headers) == 0 {
		return nil, &store.InvalidInputError{Message: "multipart files field is required"}
	}
	out := make([]store.SkillUploadFile, 0, len(headers))
	for _, fh := range headers {
		f, err := fh.Open()
		if err != nil {
			return nil, &store.InvalidInputError{Message: "failed to read uploaded file"}
		}
		data, rerr := io.ReadAll(io.LimitReader(f, (16<<20)+1))
		_ = f.Close()
		if rerr != nil {
			return nil, &store.InvalidInputError{Message: "failed to read uploaded file bytes"}
		}
		if len(data) > (16 << 20) {
			return nil, &store.InvalidInputError{Message: "uploaded skill file exceeds 16 MiB"}
		}
		out = append(out, store.SkillUploadFile{
			RelPath: extractMultipartRawFilename(fh),
			Content: data,
		})
	}
	return out, nil
}

// -----------------------------------------------------------------------------
// Skills & Versions (/v1/skills, /cma/v1/skills)
// -----------------------------------------------------------------------------

func presentSkill(rec *store.SkillHeadRecord) map[string]any {
	srcType := rec.SourceType
	if srcType == "" {
		srcType = "custom"
	}
	return map[string]any{
		"id":                rec.SkillID,
		"type":              "skill",
		"name":              rec.Name,
		"display_name":      rec.DisplayName,
		"latest_version_id": rec.LatestVersionID,
		"source":            map[string]any{"type": srcType},
		"created_at":        isoMs(rec.CreatedAt),
		"updated_at":        isoMs(rec.UpdatedAt),
	}
}

func presentSkillVersion(rec *store.SkillVersionRecord) map[string]any {
	return map[string]any{
		"id":          rec.ID,
		"type":        "skill_version",
		"skill_id":    rec.SkillID,
		"name":        rec.Name,
		"description": rec.Description,
		"created_at":  isoMs(rec.CreatedAt),
	}
}

func (cp *ControlPlane) handleSkills(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, rest []string) {
	if cp.Skills == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "skills store is not configured"))
		return
	}
	p, _ := PrincipalFromContext(r.Context())

	switch len(rest) {
	case 0:
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect, "limit", "page", "source"); err != nil {
				writeStoreError(w, err)
				return
			}
			lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			list, next, err := cp.Skills.ListSkills(r.Context(), p.GroupID, strings.TrimSpace(r.URL.Query().Get("source")), r.URL.Query().Get("page"), lim)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			out := make([]map[string]any, 0, len(list))
			for i := range list {
				out = append(out, presentSkill(&list[i]))
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_page": nextPageValue(next)})
			return
		}
		if r.Method == http.MethodPost {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 20<<20)
			if err := r.ParseMultipartForm(16 << 20); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: fmt.Sprintf("invalid multipart skill upload: %v", err)})
				return
			}
			if r.MultipartForm != nil {
				defer func() { _ = r.MultipartForm.RemoveAll() }()
			}
			files, err := readMultipartFiles(r, "files", "files[]")
			if err != nil {
				writeStoreError(w, err)
				return
			}
			displayName := r.FormValue("display_name")
			head, _, err := cp.Skills.CreateCustomSkill(r.Context(), p.GroupID, displayName, files)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentSkill(head))
			return
		}
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))

	case 1:
		skillID := rest[0]
		switch r.Method {
		case http.MethodGet:
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			rec, err := cp.Skills.GetSkill(r.Context(), p.GroupID, skillID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentSkill(rec))
		case http.MethodDelete:
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			if err := cp.Skills.DeleteSkill(r.Context(), p.GroupID, skillID); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"id": skillID, "type": "skill_deleted"})
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		}

	default:
		if rest[1] != "versions" {
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown skill endpoint"))
			return
		}
		cp.handleSkillVersions(w, r, dialect, p.GroupID, rest[0], rest[2:])
	}
}

func (cp *ControlPlane) handleSkillVersions(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, groupID, skillID string, rest []string) {
	switch len(rest) {
	case 0:
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect, "limit", "page"); err != nil {
				writeStoreError(w, err)
				return
			}
			lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			list, next, err := cp.Skills.ListSkillVersions(r.Context(), groupID, skillID, r.URL.Query().Get("page"), lim)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			out := make([]map[string]any, 0, len(list))
			for i := range list {
				out = append(out, presentSkillVersion(&list[i]))
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_page": nextPageValue(next)})
			return
		}
		if r.Method == http.MethodPost {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 20<<20)
			if err := r.ParseMultipartForm(16 << 20); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: fmt.Sprintf("invalid multipart skill version upload: %v", err)})
				return
			}
			if r.MultipartForm != nil {
				defer func() { _ = r.MultipartForm.RemoveAll() }()
			}
			files, err := readMultipartFiles(r, "files", "files[]")
			if err != nil {
				writeStoreError(w, err)
				return
			}
			ver, err := cp.Skills.CreateSkillVersion(r.Context(), groupID, skillID, files)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentSkillVersion(ver))
			return
		}
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))

	case 1:
		verID := rest[0]
		switch r.Method {
		case http.MethodGet:
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			ver, err := cp.Skills.GetSkillVersion(r.Context(), groupID, skillID, verID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentSkillVersion(ver))
		case http.MethodDelete:
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			if err := cp.Skills.DeleteSkillVersion(r.Context(), groupID, skillID, verID); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"id": verID, "type": "skill_version_deleted"})
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		}

	case 2:
		if rest[1] == "content" && r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			zipBytes, slug, err := cp.Skills.BuildSkillVersionZip(r.Context(), groupID, skillID, rest[0])
			if err != nil {
				writeStoreError(w, err)
				return
			}
			safeBase := filepath.Base(slug)
			disp := mime.FormatMediaType("attachment", map[string]string{"filename": safeBase + ".zip"})
			if disp == "" {
				disp = "attachment"
			}
			w.Header().Set("Content-Type", "application/zip")
			w.Header().Set("Content-Disposition", disp)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(zipBytes)
			return
		}
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown skill version endpoint"))

	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown skill version endpoint"))
	}
}

// -----------------------------------------------------------------------------
// Files (/v1/files, /cma/v1/files)
// -----------------------------------------------------------------------------

func presentFile(rec *store.FileRecord) map[string]any {
	var scope any
	if rec.ScopeID != "" {
		st := rec.ScopeType
		if st == "" {
			st = "session"
		}
		scope = map[string]any{"type": st, "id": rec.ScopeID}
	}
	return map[string]any{
		"id":           rec.FileID,
		"type":         "file",
		"filename":     rec.Filename,
		"mime_type":    rec.MimeType,
		"size_bytes":   rec.SizeBytes,
		"downloadable": rec.Downloadable,
		"created_at":   isoMs(rec.CreatedAt),
		"expires_at":   isoPtr(rec.ExpiresAt),
		"scope":        scope,
	}
}

func parseIDsQueryParam(r *http.Request) []string {
	q := r.URL.Query()
	var out []string
	for _, key := range []string{"ids", "ids[]"} {
		for _, raw := range q[key] {
			for _, part := range strings.Split(raw, ",") {
				if trimmed := strings.TrimSpace(part); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
	}
	return out
}

func (cp *ControlPlane) handleFiles(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, rest []string) {
	if cp.Files == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "files store is not configured"))
		return
	}
	p, _ := PrincipalFromContext(r.Context())

	switch len(rest) {
	case 0:
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect, "limit", "page", "ids", "ids[]", "scope_id"); err != nil {
				writeStoreError(w, err)
				return
			}
			ids := parseIDsQueryParam(r)
			page := r.URL.Query().Get("page")
			limStr := r.URL.Query().Get("limit")
			if len(ids) > 0 && (page != "" || limStr != "") {
				writeStoreError(w, &store.InvalidInputError{Message: "ids filter is mutually exclusive with page and limit"})
				return
			}
			lim, _ := strconv.Atoi(limStr)
			list, next, err := cp.Files.ListFiles(r.Context(), p.GroupID, ids, r.URL.Query().Get("scope_id"), page, lim)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			out := make([]map[string]any, 0, len(list))
			for i := range list {
				out = append(out, presentFile(&list[i]))
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": out, "next_page": nextPageValue(next)})
			return
		}
		if r.Method == http.MethodPost {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, store.MaxFileUploadBytes+(2<<20))
			if err := r.ParseMultipartForm(8 << 20); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: fmt.Sprintf("invalid multipart file upload: %v", err)})
				return
			}
			if r.MultipartForm != nil {
				defer func() { _ = r.MultipartForm.RemoveAll() }()
			}
			f, fh, err := r.FormFile("file")
			if err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: "multipart 'file' field is required"})
				return
			}
			data, rerr := io.ReadAll(io.LimitReader(f, store.MaxFileUploadBytes+1))
			_ = f.Close()
			if rerr != nil {
				writeStoreError(w, &store.InvalidInputError{Message: "failed to read file bytes"})
				return
			}
			if int64(len(data)) > store.MaxFileUploadBytes {
				writeStoreError(w, &store.InvalidInputError{Message: fmt.Sprintf("file exceeds maximum %d bytes", store.MaxFileUploadBytes)})
				return
			}
			if perr := cp.Policy.CheckStorageUpload(r.Context(), p.GroupID, int64(len(data))); perr != nil {
				writePolicyError(w, perr)
				return
			}
			var expPtr *int64
			if expStr := strings.TrimSpace(r.FormValue("expires_in_seconds")); expStr != "" {
				expSec, perr := strconv.ParseInt(expStr, 10, 64)
				if perr != nil || expSec <= 0 {
					writeStoreError(w, &store.InvalidInputError{Message: "expires_in_seconds must be a positive integer"})
					return
				}
				expPtr = &expSec
			}
			declMime := fh.Header.Get("Content-Type")
			rec, err := cp.Files.UploadFile(r.Context(), p.GroupID, fh.Filename, declMime, r.FormValue("scope_type"), r.FormValue("scope_id"), expPtr, data)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentFile(rec))
			return
		}
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))

	case 1:
		fileID := rest[0]
		switch r.Method {
		case http.MethodGet:
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			rec, err := cp.Files.GetFile(r.Context(), p.GroupID, fileID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentFile(rec))
		case http.MethodDelete:
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			if err := cp.Files.DeleteFile(r.Context(), p.GroupID, fileID); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"id": fileID, "type": "file_deleted"})
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		}

	case 2:
		if rest[1] == "content" && r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			rec, content, err := cp.Files.OpenFileContent(r.Context(), p.GroupID, rest[0])
			if err != nil {
				writeStoreError(w, err)
				return
			}
			disp := mime.FormatMediaType("attachment", map[string]string{"filename": filepath.Base(rec.Filename)})
			if disp == "" {
				disp = "attachment"
			}
			w.Header().Set("Content-Type", rec.MimeType)
			w.Header().Set("Content-Disposition", disp)
			w.Header().Set("Content-Length", strconv.Itoa(len(content)))
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(content)
			return
		}
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown file endpoint"))

	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown file endpoint"))
	}
}

// -----------------------------------------------------------------------------
// Vaults & Credentials (/v1/vaults, /cma/v1/vaults)
// -----------------------------------------------------------------------------

func presentVault(rec *store.VaultRecord) map[string]any {
	var meta any
	_ = json.Unmarshal(rec.MetadataJSON, &meta)
	if meta == nil {
		meta = map[string]any{}
	}
	return map[string]any{
		"id":           rec.VaultID,
		"type":         "vault",
		"display_name": rec.DisplayName,
		"metadata":     meta,
		"archived_at":  isoPtr(rec.ArchivedAt),
		"created_at":   isoMs(rec.CreatedAt),
		"updated_at":   isoMs(rec.UpdatedAt),
	}
}

func presentCredential(rec *store.VaultCredentialRecord) map[string]any {
	var meta, authObj any
	_ = json.Unmarshal(rec.MetadataJSON, &meta)
	_ = json.Unmarshal(rec.PublicAuthJSON, &authObj)
	if meta == nil {
		meta = map[string]any{}
	}
	var disp any
	if rec.DisplayName != nil {
		disp = *rec.DisplayName
	}
	return map[string]any{
		"id":           rec.CredentialID,
		"type":         "vault_credential",
		"vault_id":     rec.VaultID,
		"display_name": disp,
		"auth":         authObj,
		"metadata":     meta,
		"archived_at":  isoPtr(rec.ArchivedAt),
		"created_at":   isoMs(rec.CreatedAt),
		"updated_at":   isoMs(rec.UpdatedAt),
	}
}

func parseMetadataPatchField(raw json.RawMessage) (map[string]*string, bool, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, false, nil
	}
	var m map[string]*string
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, true, &store.InvalidInputError{Message: "metadata must be an object mapping strings to string or null"}
	}
	return m, true, nil
}

func (cp *ControlPlane) handleVaults(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, rest []string) {
	if cp.Vaults == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "vaults store is not configured"))
		return
	}
	p, _ := PrincipalFromContext(r.Context())

	if len(rest) == 0 {
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect, "limit", "page", "include_archived"); err != nil {
				writeStoreError(w, err)
				return
			}
			inc := r.URL.Query().Get("include_archived") == "true"
			lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			list, next, err := cp.Vaults.ListVaults(r.Context(), p.GroupID, inc, r.URL.Query().Get("page"), lim)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			out := make([]map[string]any, 0, len(list))
			for i := range list {
				out = append(out, presentVault(&list[i]))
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
			var req struct {
				DisplayName string            `json:"display_name"`
				Metadata    contracts.RawJSON `json:"metadata"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: "invalid vault request body"})
				return
			}
			rec, err := cp.Vaults.CreateVault(r.Context(), p.GroupID, req.DisplayName, req.Metadata)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentVault(rec))
			return
		}
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		return
	}

	vaultID := rest[0]
	if len(rest) == 1 {
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			rec, err := cp.Vaults.GetVault(r.Context(), p.GroupID, vaultID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentVault(rec))
			return
		}
		if r.Method == http.MethodDelete {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			if err := cp.Vaults.DeleteVault(r.Context(), p.GroupID, vaultID); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"id": vaultID, "type": "vault_deleted"})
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
		var req struct {
			DisplayName *string         `json:"display_name"`
			Metadata    json.RawMessage `json:"metadata"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			writeStoreError(w, &store.InvalidInputError{Message: "invalid vault update body"})
			return
		}
		metaPatch, _, merr := parseMetadataPatchField(req.Metadata)
		if merr != nil {
			writeStoreError(w, merr)
			return
		}
		rec, err := cp.Vaults.UpdateVault(r.Context(), p.GroupID, vaultID, req.DisplayName, metaPatch)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, presentVault(rec))
		return
	}

	switch rest[1] {
	case "archive":
		if len(rest) != 2 {
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown vault endpoint"))
			return
		}
		if r.Method != http.MethodPost {
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
			return
		}
		if err := checkQueryParams(r, dialect); err != nil {
			writeStoreError(w, err)
			return
		}
		rec, err := cp.Vaults.ArchiveVault(r.Context(), p.GroupID, vaultID)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, presentVault(rec))
	case "credentials":
		cp.handleVaultCredentials(w, r, dialect, p.GroupID, vaultID, rest[2:])
	case "credentials:connect":
		if len(rest) != 2 {
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown vault endpoint"))
			return
		}
		cp.handleVaultOAuthConnect(w, r, dialect, p.GroupID, vaultID)
	case "oauth":
		cp.handleVaultOAuthClients(w, r, dialect, p.GroupID, vaultID, rest[2:])
	case "audit":
		if len(rest) != 2 {
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown vault audit endpoint"))
			return
		}
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "GET required"))
			return
		}
		if err := checkQueryParams(r, dialect, "limit"); err != nil {
			writeStoreError(w, err)
			return
		}
		lim := 0
		if rawLim := strings.TrimSpace(r.URL.Query().Get("limit")); rawLim != "" {
			parsedLim, lErr := strconv.Atoi(rawLim)
			if lErr != nil || parsedLim <= 0 {
				writeStoreError(w, &store.InvalidInputError{Message: "limit must be a positive integer"})
				return
			}
			lim = parsedLim
		}
		list, err := cp.Vaults.ListVaultAudit(r.Context(), p.GroupID, vaultID, lim)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"data": list})
	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown vault endpoint"))
	}
}

func (cp *ControlPlane) handleVaultCredentials(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, groupID, vaultID string, rest []string) {
	switch len(rest) {
	case 0:
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect, "limit", "page", "include_archived"); err != nil {
				writeStoreError(w, err)
				return
			}
			inc := r.URL.Query().Get("include_archived") == "true"
			lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			list, next, err := cp.Vaults.ListCredentials(r.Context(), groupID, vaultID, inc, r.URL.Query().Get("page"), lim)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			out := make([]map[string]any, 0, len(list))
			for i := range list {
				out = append(out, presentCredential(&list[i]))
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
			var req struct {
				Auth        map[string]any    `json:"auth"`
				DisplayName *string           `json:"display_name"`
				Metadata    contracts.RawJSON `json:"metadata"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: "invalid credential create body"})
				return
			}
			rec, err := cp.Vaults.CreateCredential(r.Context(), groupID, vaultID, req.DisplayName, req.Metadata, req.Auth)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentCredential(rec))
			return
		}
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))

	case 1:
		credID := rest[0]
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			rec, err := cp.Vaults.GetCredential(r.Context(), groupID, vaultID, credID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentCredential(rec))
			return
		}
		if r.Method == http.MethodDelete {
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			if err := cp.Vaults.DeleteCredential(r.Context(), groupID, vaultID, credID); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"id": credID, "type": "vault_credential_deleted"})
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
		var top map[string]json.RawMessage
		if err := json.Unmarshal(raw, &top); err != nil {
			writeStoreError(w, &store.InvalidInputError{Message: "invalid credential update body"})
			return
		}
		var dispSet bool
		var dispVal *string
		if rawDisp, hasDisp := top["display_name"]; hasDisp {
			dispSet = true
			if strings.TrimSpace(string(rawDisp)) != "null" {
				var s string
				if err := json.Unmarshal(rawDisp, &s); err != nil {
					writeStoreError(w, &store.InvalidInputError{Message: "display_name must be a string or null"})
					return
				}
				dispVal = &s
			}
		}
		var metaPatch map[string]*string
		if rawMeta, hasMeta := top["metadata"]; hasMeta {
			var merr error
			metaPatch, _, merr = parseMetadataPatchField(rawMeta)
			if merr != nil {
				writeStoreError(w, merr)
				return
			}
		}
		var authPatch map[string]any
		if rawAuth, hasAuth := top["auth"]; hasAuth && strings.TrimSpace(string(rawAuth)) != "null" {
			if err := json.Unmarshal(rawAuth, &authPatch); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: "auth must be an object"})
				return
			}
		}
		rec, err := cp.Vaults.UpdateCredential(r.Context(), groupID, vaultID, credID, dispSet, dispVal, metaPatch, authPatch)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, presentCredential(rec))

	case 2:
		if rest[0] == "oauth" && rest[1] == "connect" {
			cp.handleVaultOAuthConnect(w, r, dialect, groupID, vaultID)
			return
		}
		switch rest[1] {
		case "refresh":
			if r.Method != http.MethodPost {
				writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
				return
			}
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			rec, _, err := cp.Vaults.RefreshMCPOAuthCredential(r.Context(), groupID, vaultID, rest[0], true)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentCredential(rec))
			return
		case "archive":
			if r.Method != http.MethodPost {
				writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
				return
			}
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			rec, err := cp.Vaults.ArchiveCredential(r.Context(), groupID, vaultID, rest[0])
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, presentCredential(rec))
		case "mcp_oauth_validate":
			if r.Method != http.MethodPost {
				writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
				return
			}
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			res, err := cp.Vaults.ValidateCredentialMCPOAuth(r.Context(), groupID, vaultID, rest[0])
			if err != nil {
				writeStoreError(w, err)
				return
			}
			if ms, ok := res["validated_at"].(int64); ok {
				res["validated_at"] = isoMs(ms)
			}
			writeJSON(w, http.StatusOK, res)
		default:
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown credential endpoint"))
		}

	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown credential endpoint"))
	}
}

// -----------------------------------------------------------------------------
// Session Resources (/v1/sessions/{id}/resources)
// -----------------------------------------------------------------------------

func (cp *ControlPlane) handleSessionResources(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, groupID, sessionID string, rest []string) {
	switch len(rest) {
	case 0:
		if r.Method == http.MethodGet {
			if err := checkQueryParams(r, dialect, "limit", "page"); err != nil {
				writeStoreError(w, err)
				return
			}
			list, err := cp.Sessions.ListSessionResources(r.Context(), groupID, sessionID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			if lim <= 0 || lim > 100 {
				lim = 20
			}
			offset := 0
			if pStr := strings.TrimSpace(r.URL.Query().Get("page")); pStr != "" {
				off, perr := strconv.Atoi(pStr)
				if perr != nil || off < 0 {
					writeStoreError(w, &store.InvalidCursorError{Message: "invalid page cursor"})
					return
				}
				offset = off
			}
			if offset > len(list) {
				offset = len(list)
			}
			end := offset + lim
			var nextPage string
			if end < len(list) {
				nextPage = strconv.Itoa(end)
			} else {
				end = len(list)
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": list[offset:end], "next_page": nextPageValue(nextPage)})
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
			var req struct {
				Type          string `json:"type"`
				FileID        string `json:"file_id"`
				MountPath     string `json:"mount_path"`
				MemoryStoreID string `json:"memory_store_id"`
				Access        string `json:"access"`
				Instructions  string `json:"instructions"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: "invalid session resource body"})
				return
			}
			var res *store.SessionFileResource
			switch req.Type {
			case "file":
				res, err = cp.Sessions.AddSessionResource(r.Context(), groupID, sessionID, req.FileID, req.MountPath)
			case "memory_store":
				res, err = cp.Sessions.AddSessionMemoryResource(r.Context(), groupID, sessionID, req.MemoryStoreID, req.Access, req.Instructions)
			case "github_repository":
				var rawObj map[string]any
				_ = json.Unmarshal(raw, &rawObj)
				res, err = cp.Sessions.AddSessionGitHubResource(r.Context(), groupID, sessionID, rawObj)
			default:
				writeStoreError(w, &store.InvalidInputError{Message: fmt.Sprintf("session resource type %q is not supported (expected 'file', 'memory_store', or 'github_repository')", req.Type)})
				return
			}
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, res)
			return
		}
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))

	case 1:
		resID := rest[0]
		switch r.Method {
		case http.MethodGet:
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			res, err := cp.Sessions.GetSessionResource(r.Context(), groupID, sessionID, resID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, res)
		case http.MethodDelete:
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			if err := cp.Sessions.DeleteSessionResource(r.Context(), groupID, sessionID, resID); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"id": resID, "type": "session_resource_deleted"})
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		}

	default:
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown session resource endpoint"))
	}
}

func (cp *ControlPlane) handleVaultOAuthConnect(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, groupID, vaultID string) {
	if cp.Vaults == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "vaults disabled"))
		return
	}
	if r.Method != http.MethodPost {
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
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
	var req store.StartOAuthConnectInput
	if err := json.Unmarshal(raw, &req); err != nil {
		writeStoreError(w, &store.InvalidInputError{Message: "invalid OAuth connect JSON body"})
		return
	}
	res, err := cp.Vaults.StartOAuthConnect(r.Context(), groupID, vaultID, req)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (cp *ControlPlane) handleVaultOAuthClients(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, groupID, vaultID string, rest []string) {
	if _, err := cp.Vaults.GetVault(r.Context(), groupID, vaultID); err != nil {
		writeStoreError(w, err)
		return
	}
	if len(rest) == 1 && rest[0] == "clients" {
		switch r.Method {
		case http.MethodGet:
			if err := checkQueryParams(r, dialect); err != nil {
				writeStoreError(w, err)
				return
			}
			list, err := cp.Vaults.ListOAuthClientRegs(r.Context(), groupID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": list})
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
				ServerOrigin string `json:"server_origin"`
				ClientID     string `json:"client_id"`
				ClientSecret string `json:"client_secret"`
				RedirectURI  string `json:"redirect_uri"`
				Global       bool   `json:"global"`
			}
			if err := json.Unmarshal(raw, &req); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: "invalid oauth client registration body"})
				return
			}
			if req.Global {
				writeAPIError(w, http.StatusForbidden, contracts.NewAPIError(contracts.ErrorTypePermission, "global OAuth client registrations are operator-managed"))
				return
			}
			reg, err := cp.Vaults.UpsertOAuthClientReg(r.Context(), groupID, req.ServerOrigin, req.ClientID, req.ClientSecret, req.RedirectURI)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, reg)
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		}
		return
	}
	if len(rest) == 2 && rest[0] == "clients" && r.Method == http.MethodDelete {
		if err := checkQueryParams(r, dialect); err != nil {
			writeStoreError(w, err)
			return
		}
		if err := cp.Vaults.DeleteOAuthClientReg(r.Context(), groupID, rest[1]); err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": rest[1], "deleted": true})
		return
	}
	writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown vault oauth endpoint"))
}

func (cp *ControlPlane) handleOAuthCallback(w http.ResponseWriter, r *http.Request) {
	if cp.Vaults == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "vaults disabled"))
		return
	}
	var state, code string
	switch r.Method {
	case http.MethodGet:
		state = r.URL.Query().Get("state")
		code = r.URL.Query().Get("code")
		if oauthErr := r.URL.Query().Get("error"); oauthErr != "" {
			desc := r.URL.Query().Get("error_description")
			writeAPIError(w, http.StatusBadRequest, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, fmt.Sprintf("oauth authorization failed: %s %s", oauthErr, desc)))
			return
		}
	case http.MethodPost:
		raw, err := readBodyLimited(r)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
		var body struct {
			State string `json:"state"`
			Code  string `json:"code"`
		}
		switch {
		case strings.Contains(ct, "application/x-www-form-urlencoded"):
			vals, pErr := url.ParseQuery(string(raw))
			if pErr != nil {
				writeStoreError(w, &store.InvalidInputError{Message: "invalid form oauth callback body"})
				return
			}
			state = vals.Get("state")
			code = vals.Get("code")
		case strings.Contains(ct, "application/json") || (len(raw) > 0 && raw[0] == '{'):
			if jErr := json.Unmarshal(raw, &body); jErr != nil {
				writeStoreError(w, &store.InvalidInputError{Message: "invalid JSON oauth callback body"})
				return
			}
			state = body.State
			code = body.Code
		default:
			if jErr := json.Unmarshal(raw, &body); jErr == nil {
				state = body.State
				code = body.Code
			} else if vals, pErr := url.ParseQuery(string(raw)); pErr == nil {
				state = vals.Get("state")
				code = vals.Get("code")
			}
		}
	default:
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "GET or POST required"))
		return
	}
	rec, err := cp.Vaults.CompleteOAuthCallback(r.Context(), state, code)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"type":       "oauth_callback_complete",
		"credential": presentCredential(rec),
	})
}
