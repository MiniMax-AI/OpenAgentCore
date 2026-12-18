package store

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

const maxSkillUploadTotalBytes = 16 << 20 // 16 MiB

var skillSlugRegexp = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)

// skillMountPath is where a skill's files mount in the session sandbox, the one rule both the mount
// bundle and GetSkills use so a driver's mount_path matches what the dispatcher mounts.
func skillMountPath(slug string) string { return "/mnt/session/skills/" + slug }

// skillSlugFromName derives a skill's mount slug from its (frontmatter) name, the ingestion rule's
// primary path. The CI install smoke checks the path resolves against the real mount.
func skillSlugFromName(name string) string { return strings.ToLower(strings.TrimSpace(name)) }

// SkillUploadFile represents a single file entry uploaded in a multipart skill request.
type SkillUploadFile struct {
	RelPath string
	Content []byte
}

// SkillHeadRecord mirrors a workspace-scoped active custom/builtin skill head.
type SkillHeadRecord struct {
	SkillID         string `json:"id"`
	GroupID         string `json:"-"`
	Name            string `json:"name"`
	DisplayName     string `json:"display_name"`
	SourceType      string `json:"source"`
	LatestVersionID string `json:"latest_version_id"`
	CreatedAt       int64  `json:"-"`
	UpdatedAt       int64  `json:"-"`
}

// SkillVersionRecord mirrors one immutable version of a skill.
type SkillVersionRecord struct {
	ID          string            `json:"id"`
	SkillID     string            `json:"skill_id"`
	GroupID     string            `json:"-"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	SkillMd     string            `json:"-"`
	Files       []SkillUploadFile `json:"-"`
	CreatedAt   int64             `json:"-"`
}

func encodePageCursor(createdAt int64, id string) string {
	raw := fmt.Sprintf("%d:%s", createdAt, id)
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodePageCursor(cursor string) (int64, string, error) {
	if strings.TrimSpace(cursor) == "" {
		return 0, "", nil
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(cursor))
	if err != nil {
		return 0, "", &InvalidCursorError{Message: "invalid page cursor"}
	}
	parts := strings.SplitN(string(b), ":", 2)
	if len(parts) != 2 || parts[1] == "" {
		return 0, "", &InvalidCursorError{Message: "invalid page cursor"}
	}
	ts, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return 0, "", &InvalidCursorError{Message: "invalid page cursor timestamp"}
	}
	return ts, parts[1], nil
}

func normalizeSkillRelPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" || strings.ContainsRune(p, 0) || strings.Contains(p, `\`) {
		return "", &InvalidInputError{Message: fmt.Sprintf("invalid skill file path %q", raw)}
	}
	p = strings.TrimLeft(p, "/")
	cleaned := path.Clean(p)
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.Contains(cleaned, "/../") {
		return "", &InvalidInputError{Message: fmt.Sprintf("skill file path traversal is not allowed: %q", raw)}
	}
	return cleaned, nil
}

func parseSkillFrontmatter(md string) (name, description string) {
	norm := strings.ReplaceAll(md, "\r\n", "\n")
	if !strings.HasPrefix(norm, "---\n") {
		return "", ""
	}
	rest := strings.TrimPrefix(norm, "---\n")
	endIdx := strings.Index(rest, "\n---\n")
	if endIdx < 0 {
		endIdx = strings.Index(rest, "\n---")
		if endIdx < 0 {
			return "", ""
		}
	}
	fm := rest[:endIdx]
	for _, line := range strings.Split(fm, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		k, v, ok := strings.Cut(trimmed, ":")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		switch key {
		case "name":
			name = strings.TrimSpace(val)
		case "description":
			description = strings.TrimSpace(val)
		}
	}
	return name, description
}

// ParseUploadedSkillFiles validates an uploaded multi-file directory bundle, ensures a
// root SKILL.md exists inside a single top-level directory, and extracts slug/metadata.
func ParseUploadedSkillFiles(displayName string, files []SkillUploadFile) (slug, resolvedDisplay, description, skillMd string, normalized []SkillUploadFile, err error) {
	if len(files) == 0 {
		return "", "", "", "", nil, &InvalidInputError{Message: "at least one skill file is required"}
	}
	var totalBytes int64
	topDir := ""
	seen := make(map[string]struct{}, len(files))
	normalized = make([]SkillUploadFile, 0, len(files))
	foundSkillMd := false

	for _, f := range files {
		totalBytes += int64(len(f.Content))
		if totalBytes > maxSkillUploadTotalBytes {
			return "", "", "", "", nil, &InvalidInputError{Message: "uploaded skill files exceed 16 MiB limit"}
		}
		clean, nerr := normalizeSkillRelPath(f.RelPath)
		if nerr != nil {
			return "", "", "", "", nil, nerr
		}
		parts := strings.SplitN(clean, "/", 2)
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return "", "", "", "", nil, &InvalidInputError{Message: fmt.Sprintf("all uploaded skill files must sit inside one top-level directory (got %q)", f.RelPath)}
		}
		if topDir == "" {
			topDir = parts[0]
		} else if topDir != parts[0] {
			return "", "", "", "", nil, &InvalidInputError{Message: fmt.Sprintf("all files must share one top-level directory (%q vs %q)", topDir, parts[0])}
		}
		rel := parts[1]
		if len(rel) > 255 {
			return "", "", "", "", nil, &InvalidInputError{Message: fmt.Sprintf("skill relative path %q exceeds 255 bytes", rel)}
		}
		if _, dup := seen[rel]; dup {
			return "", "", "", "", nil, &InvalidInputError{Message: fmt.Sprintf("duplicate file %q in skill upload", rel)}
		}
		seen[rel] = struct{}{}
		if rel == "SKILL.md" {
			foundSkillMd = true
			skillMd = string(f.Content)
		}
		normalized = append(normalized, SkillUploadFile{
			RelPath: rel,
			Content: bytes.Clone(f.Content),
		})
	}
	if !foundSkillMd {
		return "", "", "", "", nil, &InvalidInputError{Message: "skill bundle must contain SKILL.md at the root of the top-level directory"}
	}

	fmName, fmDesc := parseSkillFrontmatter(skillMd)
	slug = strings.ToLower(strings.TrimSpace(fmName))
	if slug == "" {
		slug = strings.ToLower(strings.TrimSpace(topDir))
	}
	if !skillSlugRegexp.MatchString(slug) {
		return "", "", "", "", nil, &InvalidInputError{Message: fmt.Sprintf("skill slug %q must be kebab-case matching ^[a-z0-9][a-z0-9-]{0,63}$", slug)}
	}

	resolvedDisplay = strings.TrimSpace(displayName)
	if resolvedDisplay == "" {
		if fmName != "" {
			resolvedDisplay = fmName
		} else {
			resolvedDisplay = slug
		}
	}
	if len(resolvedDisplay) > 255 {
		return "", "", "", "", nil, &InvalidInputError{Message: "display_name must be <= 255 characters"}
	}
	sort.Slice(normalized, func(i, j int) bool { return normalized[i].RelPath < normalized[j].RelPath })
	return slug, resolvedDisplay, fmDesc, skillMd, normalized, nil
}

func (r *MySQLSkillRegistry) CreateCustomSkill(ctx context.Context, groupID, displayName string, files []SkillUploadFile) (*SkillHeadRecord, *SkillVersionRecord, error) {
	groupID = normGroup(groupID)
	now, err := r.nowMs(ctx)
	if err != nil {
		return nil, nil, err
	}
	var skillID string
	var outIDs []int64
	err = withTx(ctx, r.db, func(tx *sql.Tx) error {
		skillID, err = r.createCustomSkillTx(ctx, tx, groupID, displayName, files, now, &outIDs)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	if r.outbox != nil && len(outIDs) > 0 {
		r.outbox.Notify(outIDs...)
	}
	head, err := r.GetSkill(ctx, groupID, skillID)
	if err != nil {
		return nil, nil, err
	}
	ver, err := r.GetSkillVersion(ctx, groupID, skillID, head.LatestVersionID)
	if err != nil {
		return nil, nil, err
	}
	return head, ver, nil
}

// createCustomSkillTx writes a new skill at version 1 and returns its id.
func (r *MySQLSkillRegistry) createCustomSkillTx(ctx context.Context, tx *sql.Tx, groupID, displayName string, files []SkillUploadFile, now int64, outIDs *[]int64) (string, error) {
	slug, resolvedDisplay, desc, skillMd, normFiles, err := ParseUploadedSkillFiles(displayName, files)
	if err != nil {
		return "", err
	}
	skillID := newRandomID("skill")
	version := "1"
	var existingID string
	err = tx.QueryRowContext(ctx,
		`SELECT skill_id FROM skill_heads WHERE group_id = ? AND name = ? AND active_guard = '' FOR UPDATE`,
		groupID, slug,
	).Scan(&existingID)
	if err == nil {
		return "", &ConflictError{Message: fmt.Sprintf("Skill with name %q already exists (%s). Add a new version instead.", slug, existingID)}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}

	if _, err := tx.ExecContext(ctx,
		`INSERT INTO skill_heads (skill_id, group_id, name, display_name, source_type, latest_version, active_guard, created_at, updated_at)
		 VALUES (?, ?, ?, ?, 'custom', ?, '', ?, ?)`,
		skillID, groupID, slug, resolvedDisplay, version, now, now,
	); err != nil {
		if isMySQLDuplicateKey(err) {
			return "", &ConflictError{Message: fmt.Sprintf("Skill with name %q already exists.", slug)}
		}
		return "", err
	}
	if err := insertSkillVersionTx(ctx, tx, groupID, skillID, slug, version, desc, skillMd, normFiles, now); err != nil {
		return "", err
	}
	return skillID, enqueueAndCollectOutboxTx(ctx, tx, r.outbox, outIDs, groupID, "skill.created", "skill", skillID, map[string]any{"version": version}, now)
}

func insertSkillVersionTx(ctx context.Context, tx *sql.Tx, groupID, skillID, slug, version, desc, skillMd string, files []SkillUploadFile, now int64) error {
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO skills (skill_id, group_id, name, version, description, skill_md, active_guard, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, '', ?)`,
		skillID, groupID, slug, version, desc, skillMd, now,
	); err != nil {
		return err
	}
	for _, f := range files {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO skill_files (skill_id, group_id, version, rel_path, content, size_bytes, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			skillID, groupID, version, f.RelPath, f.Content, int64(len(f.Content)), now,
		); err != nil {
			return err
		}
	}
	return nil
}

func (r *MySQLSkillRegistry) CreateSkillVersion(ctx context.Context, groupID, skillID string, files []SkillUploadFile) (*SkillVersionRecord, error) {
	groupID = normGroup(groupID)
	now, err := r.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	var newVer string
	var outIDs []int64
	err = withTx(ctx, r.db, func(tx *sql.Tx) error {
		newVer, err = r.createSkillVersionTx(ctx, tx, groupID, skillID, files, now, &outIDs)
		return err
	})
	if err != nil {
		return nil, err
	}
	if r.outbox != nil && len(outIDs) > 0 {
		r.outbox.Notify(outIDs...)
	}
	return r.GetSkillVersion(ctx, groupID, skillID, newVer)
}

// createSkillVersionTx writes the next version of a skill and returns its number.
func (r *MySQLSkillRegistry) createSkillVersionTx(ctx context.Context, tx *sql.Tx, groupID, skillID string, files []SkillUploadFile, now int64, outIDs *[]int64) (string, error) {
	slug, _, desc, skillMd, normFiles, err := ParseUploadedSkillFiles("", files)
	if err != nil {
		return "", err
	}
	var headName, latestVer string
	var delAt sql.NullInt64
	err = tx.QueryRowContext(ctx,
		`SELECT name, latest_version, deleted_at FROM skill_heads
		 WHERE group_id = ? AND skill_id = ? FOR UPDATE`,
		groupID, skillID,
	).Scan(&headName, &latestVer, &delAt)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && delAt.Valid) {
		return "", &ResourceNotFoundError{Kind: "skill", ID: skillID}
	}
	if err != nil {
		return "", err
	}
	if slug != headName {
		return "", &InvalidInputError{Message: fmt.Sprintf("skill version slug %q must match skill slug %q", slug, headName)}
	}
	maxNum := 0
	rows, err := tx.QueryContext(ctx,
		`SELECT version FROM skills WHERE group_id = ? AND skill_id = ?`,
		groupID, skillID,
	)
	if err != nil {
		return "", err
	}
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			_ = rows.Close()
			return "", err
		}
		if n, perr := strconv.Atoi(v); perr == nil && n > maxNum {
			maxNum = n
		}
	}
	if err := rows.Close(); err != nil {
		return "", err
	}
	newVer := strconv.Itoa(maxNum + 1)
	if err := insertSkillVersionTx(ctx, tx, groupID, skillID, headName, newVer, desc, skillMd, normFiles, now); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE skill_heads SET latest_version = ?, updated_at = ? WHERE group_id = ? AND skill_id = ?`,
		newVer, now, groupID, skillID,
	); err != nil {
		return "", err
	}
	return newVer, enqueueAndCollectOutboxTx(ctx, tx, r.outbox, outIDs, groupID, "skill.updated", "skill", skillID, map[string]any{"version": newVer}, now)
}

func (r *MySQLSkillRegistry) GetSkill(ctx context.Context, groupID, skillID string) (*SkillHeadRecord, error) {
	groupID = normGroup(groupID)
	var rec SkillHeadRecord
	err := r.db.QueryRowContext(ctx,
		`SELECT skill_id, group_id, name, display_name, source_type, latest_version, created_at, updated_at
		 FROM skill_heads WHERE group_id = ? AND skill_id = ? AND deleted_at IS NULL`,
		groupID, skillID,
	).Scan(&rec.SkillID, &rec.GroupID, &rec.Name, &rec.DisplayName, &rec.SourceType, &rec.LatestVersionID, &rec.CreatedAt, &rec.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ResourceNotFoundError{Kind: "skill", ID: skillID}
	}
	if err != nil {
		return nil, err
	}
	if rec.DisplayName == "" {
		rec.DisplayName = rec.Name
	}
	if rec.SourceType == "" {
		rec.SourceType = "custom"
	}
	return &rec, nil
}

// GetSkillByIDOrName looks up an active skill by ID first, falling back to slug name.
func (r *MySQLSkillRegistry) GetSkillByIDOrName(ctx context.Context, groupID, idOrName string) (*SkillHeadRecord, error) {
	groupID = normGroup(groupID)
	rec, err := r.GetSkill(ctx, groupID, idOrName)
	if err == nil {
		return rec, nil
	}
	if !errors.As(err, new(*ResourceNotFoundError)) {
		return nil, err
	}
	var out SkillHeadRecord
	qerr := r.db.QueryRowContext(ctx,
		`SELECT skill_id, group_id, name, display_name, source_type, latest_version, created_at, updated_at
		 FROM skill_heads WHERE group_id = ? AND name = ? AND deleted_at IS NULL AND active_guard = ''`,
		groupID, idOrName,
	).Scan(&out.SkillID, &out.GroupID, &out.Name, &out.DisplayName, &out.SourceType, &out.LatestVersionID, &out.CreatedAt, &out.UpdatedAt)
	if errors.Is(qerr, sql.ErrNoRows) {
		return nil, &ResourceNotFoundError{Kind: "skill", ID: idOrName}
	}
	if qerr != nil {
		return nil, qerr
	}
	if out.DisplayName == "" {
		out.DisplayName = out.Name
	}
	if out.SourceType == "" {
		out.SourceType = "custom"
	}
	return &out, nil
}

func (r *MySQLSkillRegistry) ListSkills(ctx context.Context, groupID, sourceFilter, page string, limit int) ([]SkillHeadRecord, string, error) {
	groupID = normGroup(groupID)
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	cTs, cID, err := decodePageCursor(page)
	if err != nil {
		return nil, "", err
	}
	q := `SELECT skill_id, group_id, name, display_name, source_type, latest_version, created_at, updated_at
	      FROM skill_heads WHERE group_id = ? AND deleted_at IS NULL`
	args := []any{groupID}
	if sourceFilter != "" {
		q += ` AND source_type = ?`
		args = append(args, sourceFilter)
	}
	if cID != "" {
		q += ` AND (created_at < ? OR (created_at = ? AND skill_id < ?))`
		args = append(args, cTs, cTs, cID)
	}
	q += ` ORDER BY created_at DESC, skill_id DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := make([]SkillHeadRecord, 0, limit)
	for rows.Next() {
		var rec SkillHeadRecord
		if err := rows.Scan(&rec.SkillID, &rec.GroupID, &rec.Name, &rec.DisplayName, &rec.SourceType, &rec.LatestVersionID, &rec.CreatedAt, &rec.UpdatedAt); err != nil {
			return nil, "", err
		}
		if rec.DisplayName == "" {
			rec.DisplayName = rec.Name
		}
		if rec.SourceType == "" {
			rec.SourceType = "custom"
		}
		out = append(out, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	var nextPage string
	if len(out) > limit {
		last := out[limit-1]
		nextPage = encodePageCursor(last.CreatedAt, last.SkillID)
		out = out[:limit]
	}
	return out, nextPage, nil
}

func (r *MySQLSkillRegistry) DeleteSkill(ctx context.Context, groupID, skillID string) error {
	groupID = normGroup(groupID)
	now, err := r.nowMs(ctx)
	if err != nil {
		return err
	}
	var outIDs []int64
	if err := withTx(ctx, r.db, func(tx *sql.Tx) error {
		var delAt sql.NullInt64
		err := tx.QueryRowContext(ctx,
			`SELECT deleted_at FROM skill_heads WHERE group_id = ? AND skill_id = ? FOR UPDATE`,
			groupID, skillID,
		).Scan(&delAt)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && delAt.Valid) {
			return &ResourceNotFoundError{Kind: "skill", ID: skillID}
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE skill_heads SET deleted_at = ?, active_guard = ?, updated_at = ? WHERE group_id = ? AND skill_id = ?`,
			now, skillID, now, groupID, skillID,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE skills SET deleted_at = ?, active_guard = CAST(seq AS CHAR(64)) WHERE group_id = ? AND skill_id = ? AND deleted_at IS NULL`,
			now, groupID, skillID,
		); err != nil {
			return err
		}
		return enqueueAndCollectOutboxTx(ctx, tx, r.outbox, &outIDs, groupID, "skill.deleted", "skill", skillID, nil, now)
	}); err != nil {
		return err
	}
	if r.outbox != nil && len(outIDs) > 0 {
		r.outbox.Notify(outIDs...)
	}
	return nil
}

func (r *MySQLSkillRegistry) ListSkillVersions(ctx context.Context, groupID, skillID, page string, limit int) ([]SkillVersionRecord, string, error) {
	groupID = normGroup(groupID)
	if _, err := r.GetSkill(ctx, groupID, skillID); err != nil {
		return nil, "", err
	}
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	cursorSeq, cID, err := decodePageCursor(page)
	if err != nil {
		return nil, "", err
	}
	q := `SELECT seq, version, skill_id, group_id, name, description, skill_md, created_at
	      FROM skills WHERE group_id = ? AND skill_id = ? AND deleted_at IS NULL`
	args := []any{groupID, skillID}
	if cID != "" {
		q += ` AND seq < ?`
		args = append(args, cursorSeq)
	}
	q += ` ORDER BY seq DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := r.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	type seqVer struct {
		seq int64
		rec SkillVersionRecord
	}
	var collected []seqVer
	for rows.Next() {
		var sv seqVer
		if err := rows.Scan(&sv.seq, &sv.rec.ID, &sv.rec.SkillID, &sv.rec.GroupID, &sv.rec.Name, &sv.rec.Description, &sv.rec.SkillMd, &sv.rec.CreatedAt); err != nil {
			return nil, "", err
		}
		collected = append(collected, sv)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	var nextPage string
	if len(collected) > limit {
		last := collected[limit-1]
		nextPage = encodePageCursor(last.seq, last.rec.ID)
		collected = collected[:limit]
	}
	out := make([]SkillVersionRecord, len(collected))
	for i, sv := range collected {
		out[i] = sv.rec
	}
	return out, nextPage, nil
}

func (r *MySQLSkillRegistry) GetSkillVersion(ctx context.Context, groupID, skillID, versionOrLatest string) (*SkillVersionRecord, error) {
	groupID = normGroup(groupID)
	head, err := r.GetSkill(ctx, groupID, skillID)
	if err != nil {
		return nil, err
	}
	targetVer := strings.TrimSpace(versionOrLatest)
	if targetVer == "" || targetVer == "latest" {
		targetVer = head.LatestVersionID
	}
	var rec SkillVersionRecord
	err = r.db.QueryRowContext(ctx,
		`SELECT version, skill_id, group_id, name, description, skill_md, created_at
		 FROM skills WHERE group_id = ? AND skill_id = ? AND version = ? AND deleted_at IS NULL`,
		groupID, skillID, targetVer,
	).Scan(&rec.ID, &rec.SkillID, &rec.GroupID, &rec.Name, &rec.Description, &rec.SkillMd, &rec.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ResourceNotFoundError{Kind: "skill_version", ID: fmt.Sprintf("%s@%s", skillID, targetVer)}
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (r *MySQLSkillRegistry) BuildSkillVersionZip(ctx context.Context, groupID, skillID, versionOrLatest string) ([]byte, string, error) {
	ver, err := r.GetSkillVersion(ctx, groupID, skillID, versionOrLatest)
	if err != nil {
		return nil, "", err
	}
	rows, err := r.db.QueryContext(ctx,
		`SELECT rel_path, content FROM skill_files
		 WHERE group_id = ? AND skill_id = ? AND version = ?
		 ORDER BY rel_path ASC`,
		ver.GroupID, ver.SkillID, ver.ID,
	)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	var files []SkillUploadFile
	for rows.Next() {
		var f SkillUploadFile
		if err := rows.Scan(&f.RelPath, &f.Content); err != nil {
			return nil, "", err
		}
		files = append(files, f)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if len(files) == 0 && ver.SkillMd != "" {
		files = append(files, SkillUploadFile{RelPath: "SKILL.md", Content: []byte(ver.SkillMd)})
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		w, err := zw.Create(ver.Name + "/" + f.RelPath)
		if err != nil {
			_ = zw.Close()
			return nil, "", err
		}
		if _, err := w.Write(f.Content); err != nil {
			_ = zw.Close()
			return nil, "", err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), ver.Name, nil
}

func (r *MySQLSkillRegistry) DeleteSkillVersion(ctx context.Context, groupID, skillID, version string) error {
	groupID = normGroup(groupID)
	now, err := r.nowMs(ctx)
	if err != nil {
		return err
	}
	return withTx(ctx, r.db, func(tx *sql.Tx) error {
		var latestVer string
		var delAt sql.NullInt64
		err := tx.QueryRowContext(ctx,
			`SELECT latest_version, deleted_at FROM skill_heads WHERE group_id = ? AND skill_id = ? FOR UPDATE`,
			groupID, skillID,
		).Scan(&latestVer, &delAt)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && delAt.Valid) {
			return &ResourceNotFoundError{Kind: "skill", ID: skillID}
		}
		if err != nil {
			return err
		}

		var verDel sql.NullInt64
		err = tx.QueryRowContext(ctx,
			`SELECT deleted_at FROM skills WHERE group_id = ? AND skill_id = ? AND version = ? FOR UPDATE`,
			groupID, skillID, version,
		).Scan(&verDel)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && verDel.Valid) {
			return &ResourceNotFoundError{Kind: "skill_version", ID: fmt.Sprintf("%s@%s", skillID, version)}
		}
		if err != nil {
			return err
		}

		var activeCount int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM skills WHERE group_id = ? AND skill_id = ? AND deleted_at IS NULL`,
			groupID, skillID,
		).Scan(&activeCount); err != nil {
			return err
		}
		if activeCount <= 1 {
			return &InvalidInputError{Message: "cannot delete the only remaining version of a skill; delete the skill instead"}
		}

		if _, err := tx.ExecContext(ctx,
			`UPDATE skills SET deleted_at = ?, active_guard = CAST(seq AS CHAR(64)) WHERE group_id = ? AND skill_id = ? AND version = ?`,
			now, groupID, skillID, version,
		); err != nil {
			return err
		}
		if latestVer == version {
			var fallbackVer string
			if err := tx.QueryRowContext(ctx,
				`SELECT version FROM skills WHERE group_id = ? AND skill_id = ? AND deleted_at IS NULL ORDER BY seq DESC LIMIT 1`,
				groupID, skillID,
			).Scan(&fallbackVer); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx,
				`UPDATE skill_heads SET latest_version = ?, updated_at = ? WHERE group_id = ? AND skill_id = ?`,
				fallbackVer, now, groupID, skillID,
			); err != nil {
				return err
			}
		}
		return nil
	})
}

func isExecutableSkillFile(relPath string) bool {
	clean := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(relPath)), "/")
	return strings.HasPrefix(clean, "scripts/") || strings.HasSuffix(clean, ".sh")
}

// LoadSkillMountBundle returns the complete multi-file bundle for a skill version to mount at /mnt/session/skills/<slug>.
func (r *MySQLSkillRegistry) LoadSkillMountBundle(ctx context.Context, groupID, skillIDOrName, versionOrLatest string) (*contracts.SandboxSkillMount, error) {
	if r == nil {
		return nil, nil
	}
	return r.LoadSkillMountBundleTx(ctx, r.db, groupID, skillIDOrName, versionOrLatest)
}

// LoadSkillMountBundleTx resolves a multi-file skill mount bundle using the supplied querier (e.g. a *sql.Tx).
func (r *MySQLSkillRegistry) LoadSkillMountBundleTx(ctx context.Context, q sqlQuerier, groupID, skillIDOrName, versionOrLatest string) (*contracts.SandboxSkillMount, error) {
	if r == nil || q == nil {
		return nil, nil
	}
	groupID = normGroup(groupID)
	key := strings.TrimSpace(skillIDOrName)
	if key == "" {
		return nil, nil
	}
	var skillID, slug, latestVer string
	var headDel sql.NullInt64
	hErr := q.QueryRowContext(ctx,
		`SELECT skill_id, name, latest_version, deleted_at FROM skill_heads WHERE group_id = ? AND skill_id = ?`,
		groupID, key,
	).Scan(&skillID, &slug, &latestVer, &headDel)
	if errors.Is(hErr, sql.ErrNoRows) {
		hErr = q.QueryRowContext(ctx,
			`SELECT skill_id, name, latest_version, deleted_at FROM skill_heads WHERE group_id = ? AND name = ? AND active_guard = ''`,
			groupID, key,
		).Scan(&skillID, &slug, &latestVer, &headDel)
	}
	if errors.Is(hErr, sql.ErrNoRows) || (hErr == nil && headDel.Valid) {
		return nil, nil
	}
	if hErr != nil {
		return nil, hErr
	}
	if !skillSlugRegexp.MatchString(slug) {
		return nil, &InvalidInputError{Message: fmt.Sprintf("invalid skill slug %q", slug)}
	}

	verTarget := strings.TrimSpace(versionOrLatest)
	if verTarget == "" || verTarget == "latest" {
		verTarget = latestVer
	}
	var verName, skillMd string
	var verDel sql.NullInt64
	var vErr error
	if verTarget != "" {
		vErr = q.QueryRowContext(ctx,
			`SELECT name, skill_md, deleted_at FROM skills WHERE group_id = ? AND skill_id = ? AND version = ?`,
			groupID, skillID, verTarget,
		).Scan(&verName, &skillMd, &verDel)
	} else {
		vErr = q.QueryRowContext(ctx,
			`SELECT version, name, skill_md, deleted_at FROM skills WHERE group_id = ? AND skill_id = ? AND deleted_at IS NULL ORDER BY seq DESC LIMIT 1`,
			groupID, skillID,
		).Scan(&verTarget, &verName, &skillMd, &verDel)
	}
	if errors.Is(vErr, sql.ErrNoRows) || (vErr == nil && verDel.Valid) {
		return nil, nil
	}
	if vErr != nil {
		return nil, vErr
	}
	if verName != "" && skillSlugRegexp.MatchString(verName) {
		slug = verName
	}

	rows, err := q.QueryContext(ctx,
		`SELECT rel_path, content FROM skill_files
		 WHERE group_id = ? AND skill_id = ? AND version = ?
		 ORDER BY rel_path ASC`,
		groupID, skillID, verTarget,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var files []contracts.SandboxSkillFile
	for rows.Next() {
		var rel string
		var content []byte
		if sErr := rows.Scan(&rel, &content); sErr != nil {
			return nil, sErr
		}
		cleanRel, nErr := normalizeSkillRelPath(rel)
		if nErr != nil {
			continue
		}
		files = append(files, contracts.SandboxSkillFile{
			RelPath:    cleanRel,
			Content:    bytes.Clone(content),
			Executable: isExecutableSkillFile(cleanRel),
		})
	}
	if rErr := rows.Err(); rErr != nil {
		return nil, rErr
	}
	if len(files) == 0 && skillMd != "" {
		files = append(files, contracts.SandboxSkillFile{
			RelPath: "SKILL.md",
			Content: []byte(skillMd),
		})
	}
	if len(files) == 0 {
		return nil, nil
	}
	return &contracts.SandboxSkillMount{
		SkillID:   skillID,
		Slug:      slug,
		MountPath: skillMountPath(slug),
		Files:     files,
	}, nil
}
