package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

const MaxFileUploadBytes = 32 << 20 // 32 MiB

// FileRecord mirrors a workspace-scoped uploaded file in the files table.
type FileRecord struct {
	FileID       string `json:"id"`
	GroupID      string `json:"-"`
	Filename     string `json:"filename"`
	MimeType     string `json:"mime_type"`
	SizeBytes    int64  `json:"size_bytes"`
	SHA256       string `json:"-"`
	StoragePath  string `json:"-"`
	Downloadable bool   `json:"downloadable"`
	ScopeType    string `json:"-"`
	ScopeID      string `json:"-"`
	ExpiresAt    *int64 `json:"-"`
	CreatedAt    int64  `json:"-"`
	DeletedAt    *int64 `json:"-"`
}

// FileStore manages durable file metadata in MySQL and file blobs under BlobDir.
type FileStore struct {
	db      *sql.DB
	blobDir string
	outbox  *OutboxStore
	clock   func() int64
}

func NewFileStore(db *sql.DB, blobDir string, clock func() int64) (*FileStore, error) {
	dir := strings.TrimSpace(blobDir)
	if dir == "" {
		dir = filepath.Join(os.TempDir(), "oac-files")
	}
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(absDir, 0o700); err != nil {
		return nil, fmt.Errorf("init files blob dir %s: %w", absDir, err)
	}
	return &FileStore{db: db, blobDir: absDir, clock: clock}, nil
}

func (s *FileStore) BlobDir() string          { return s.blobDir }
func (s *FileStore) SetOutbox(o *OutboxStore) { s.outbox = o }

func (s *FileStore) nowMs(ctx context.Context) (int64, error) {
	if s.clock != nil {
		return s.clock(), nil
	}
	return queryDBNowMs(ctx, s.db)
}

func sanitizeUploadFilename(raw string) (string, error) {
	clean := strings.TrimSpace(strings.ReplaceAll(raw, `\`, "/"))
	clean = filepath.Base(clean)
	if clean == "" || clean == "." || clean == ".." || clean == "/" || strings.ContainsRune(clean, 0) {
		return "", &InvalidInputError{Message: "valid filename is required"}
	}
	for len(clean) > 255 {
		_, size := utf8.DecodeLastRuneInString(clean)
		if size <= 0 {
			break
		}
		clean = clean[:len(clean)-size]
	}
	if clean == "" || !utf8.ValidString(clean) {
		return "", &InvalidInputError{Message: "filename must be valid UTF-8 and <= 255 bytes"}
	}
	return clean, nil
}

func detectUploadMime(filename, declared string, content []byte) string {
	if d := strings.TrimSpace(strings.Split(declared, ";")[0]); d != "" && d != "application/octet-stream" {
		return d
	}
	if ext := filepath.Ext(filename); ext != "" {
		if m := mime.TypeByExtension(ext); m != "" {
			return strings.TrimSpace(strings.Split(m, ";")[0])
		}
	}
	if len(content) > 0 {
		return strings.TrimSpace(strings.Split(http.DetectContentType(content), ";")[0])
	}
	return "application/octet-stream"
}

func (s *FileStore) groupBlobDir(groupID string) string {
	sum := sha256.Sum256([]byte(normGroup(groupID)))
	return filepath.Join(s.blobDir, hex.EncodeToString(sum[:6]))
}

func (s *FileStore) UploadFile(ctx context.Context, groupID, filename, declaredMime, scopeType, scopeID string, expiresInSeconds *int64, content []byte) (*FileRecord, error) {
	groupID = normGroup(groupID)
	if int64(len(content)) > MaxFileUploadBytes {
		return nil, &InvalidInputError{Message: fmt.Sprintf("file size exceeds maximum %d bytes", MaxFileUploadBytes)}
	}
	cleanName, err := sanitizeUploadFilename(filename)
	if err != nil {
		return nil, err
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	cleanScopeType := strings.TrimSpace(scopeType)
	cleanScopeID := strings.TrimSpace(scopeID)
	if len(cleanScopeType) > 64 || len(cleanScopeID) > 128 {
		return nil, &InvalidInputError{Message: "scope_type (<=64) or scope_id (<=128) exceeds maximum length"}
	}
	var expiresAtSQL any
	if expiresInSeconds != nil {
		if *expiresInSeconds <= 0 || *expiresInSeconds > (math.MaxInt64-now)/1000 {
			return nil, &InvalidInputError{Message: "expires_in_seconds must be a positive duration within valid bounds"}
		}
		exp := now + (*expiresInSeconds)*1000
		expiresAtSQL = exp
	}
	mimeType := detectUploadMime(cleanName, declaredMime, content)
	if len(mimeType) > 255 {
		mimeType = "application/octet-stream"
	}
	sum := sha256.Sum256(content)
	shaHex := hex.EncodeToString(sum[:])

	fileID := newRandomID("file")
	gDir := s.groupBlobDir(groupID)
	if err := os.MkdirAll(gDir, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp(gDir, fileID+".tmp-*")
	if err != nil {
		return nil, err
	}
	tmpName := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	finalPath := filepath.Join(gDir, fileID+".blob")
	if err := os.Rename(tmpName, finalPath); err != nil {
		return nil, err
	}
	cleanupTmp = false

	var outIDs []int64
	err = withTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO files (file_id, group_id, filename, mime_type, size_bytes, sha256, storage_path, downloadable, scope_type, scope_id, expires_at, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?, ?)`,
			fileID, groupID, cleanName, mimeType, int64(len(content)), shaHex, finalPath,
			cleanScopeType, cleanScopeID, expiresAtSQL, now,
		); err != nil {
			return err
		}
		return enqueueAndCollectOutboxTx(ctx, tx, s.outbox, &outIDs, groupID, "file.created", "file", fileID, nil, now)
	})
	if err != nil {
		_ = os.Remove(finalPath)
		return nil, err
	}
	if s.outbox != nil && len(outIDs) > 0 {
		s.outbox.Notify(outIDs...)
	}
	return s.GetFile(ctx, groupID, fileID)
}

func scanFileRow(scanner interface{ Scan(...any) error }) (*FileRecord, error) {
	var rec FileRecord
	var dl int
	var exp, del sql.NullInt64
	err := scanner.Scan(
		&rec.FileID, &rec.GroupID, &rec.Filename, &rec.MimeType, &rec.SizeBytes,
		&rec.SHA256, &rec.StoragePath, &dl, &rec.ScopeType, &rec.ScopeID,
		&exp, &rec.CreatedAt, &del,
	)
	if err != nil {
		return nil, err
	}
	rec.Downloadable = dl != 0
	if exp.Valid {
		v := exp.Int64
		rec.ExpiresAt = &v
	}
	if del.Valid {
		v := del.Int64
		rec.DeletedAt = &v
	}
	return &rec, nil
}

const fileSelectCols = `file_id, group_id, filename, mime_type, size_bytes, sha256, storage_path, downloadable, scope_type, scope_id, expires_at, created_at, deleted_at`

func (s *FileStore) GetFile(ctx context.Context, groupID, fileID string) (*FileRecord, error) {
	groupID = normGroup(groupID)
	row := s.db.QueryRowContext(ctx,
		`SELECT `+fileSelectCols+` FROM files WHERE group_id = ? AND file_id = ? AND deleted_at IS NULL`,
		groupID, fileID,
	)
	rec, err := scanFileRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ResourceNotFoundError{Kind: "file", ID: fileID}
	}
	if err != nil {
		return nil, err
	}
	return rec, nil
}

func (s *FileStore) OpenFileContent(ctx context.Context, groupID, fileID string) (*FileRecord, []byte, error) {
	rec, err := s.GetFile(ctx, groupID, fileID)
	if err != nil {
		return nil, nil, err
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, nil, err
	}
	if rec.ExpiresAt != nil && *rec.ExpiresAt <= now {
		return nil, nil, &InvalidInputError{Message: fmt.Sprintf("file %s has expired", fileID)}
	}
	if !rec.Downloadable {
		return nil, nil, &InvalidInputError{Message: fmt.Sprintf("file %s is not downloadable", fileID)}
	}
	cleanBlob := filepath.Clean(rec.StoragePath)
	rel, err := filepath.Rel(s.blobDir, cleanBlob)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return nil, nil, fmt.Errorf("file storage path escapes configured blob directory")
	}
	data, err := os.ReadFile(cleanBlob)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil, &ResourceNotFoundError{Kind: "file", ID: fileID}
		}
		return nil, nil, err
	}
	return rec, data, nil
}

func (s *FileStore) ListFiles(ctx context.Context, groupID string, ids []string, scopeID, page string, limit int) ([]FileRecord, string, error) {
	groupID = normGroup(groupID)
	if len(ids) > 0 {
		if len(ids) > 100 {
			return nil, "", &InvalidInputError{Message: "ids filter supports at most 100 entries"}
		}
		placeholders := make([]string, 0, len(ids))
		args := make([]any, 0, len(ids)+2)
		args = append(args, groupID)
		for _, id := range ids {
			trimmed := strings.TrimSpace(id)
			if trimmed == "" {
				continue
			}
			placeholders = append(placeholders, "?")
			args = append(args, trimmed)
		}
		if len(placeholders) == 0 {
			return []FileRecord{}, "", nil
		}
		q := `SELECT ` + fileSelectCols + ` FROM files WHERE group_id = ? AND deleted_at IS NULL AND file_id IN (` + strings.Join(placeholders, ",") + `)`
		if strings.TrimSpace(scopeID) != "" {
			q += ` AND scope_id = ?`
			args = append(args, strings.TrimSpace(scopeID))
		}
		q += ` ORDER BY created_at DESC, file_id DESC`
		rows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, "", err
		}
		defer rows.Close()
		var out []FileRecord
		for rows.Next() {
			rec, err := scanFileRow(rows)
			if err != nil {
				return nil, "", err
			}
			out = append(out, *rec)
		}
		return out, "", rows.Err()
	}

	if limit <= 0 || limit > 100 {
		limit = 20
	}
	cTs, cID, err := decodePageCursor(page)
	if err != nil {
		return nil, "", err
	}
	q := `SELECT ` + fileSelectCols + ` FROM files WHERE group_id = ? AND deleted_at IS NULL`
	args := []any{groupID}
	if strings.TrimSpace(scopeID) != "" {
		q += ` AND scope_id = ?`
		args = append(args, strings.TrimSpace(scopeID))
	}
	if cID != "" {
		q += ` AND (created_at < ? OR (created_at = ? AND file_id < ?))`
		args = append(args, cTs, cTs, cID)
	}
	q += ` ORDER BY created_at DESC, file_id DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := make([]FileRecord, 0, limit)
	for rows.Next() {
		rec, err := scanFileRow(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	var nextPage string
	if len(out) > limit {
		last := out[limit-1]
		nextPage = encodePageCursor(last.CreatedAt, last.FileID)
		out = out[:limit]
	}
	return out, nextPage, nil
}

func (s *FileStore) DeleteFile(ctx context.Context, groupID, fileID string) error {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return err
	}
	var storagePath string
	var outIDs []int64
	err = withTx(ctx, s.db, func(tx *sql.Tx) error {
		var del sql.NullInt64
		err := tx.QueryRowContext(ctx,
			`SELECT storage_path, deleted_at FROM files WHERE group_id = ? AND file_id = ? FOR UPDATE`,
			groupID, fileID,
		).Scan(&storagePath, &del)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && del.Valid) {
			return &ResourceNotFoundError{Kind: "file", ID: fileID}
		}
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx,
			`UPDATE files SET deleted_at = ? WHERE group_id = ? AND file_id = ?`,
			now, groupID, fileID,
		); err != nil {
			return err
		}
		return enqueueAndCollectOutboxTx(ctx, tx, s.outbox, &outIDs, groupID, "file.deleted", "file", fileID, nil, now)
	})
	if err != nil {
		return err
	}
	if s.outbox != nil && len(outIDs) > 0 {
		s.outbox.Notify(outIDs...)
	}
	if storagePath != "" {
		_ = os.Remove(storagePath)
	}
	return nil
}

// SessionFile is a file attached to a session: where its bytes are stored and where the
// session's sandbox has it.
type SessionFile struct {
	FileID      string `json:"file_id"`
	MountPath   string `json:"mount_path"`
	SizeBytes   int64  `json:"size_bytes"`
	StoragePath string `json:"-"`
}

// SessionFiles lists the files attached to a session now. A file that was deleted or has
// expired is left out.
func SessionFiles(ctx context.Context, db *sql.DB, sessionID string) ([]SessionFile, error) {
	var groupID string
	var resources sql.NullString
	err := db.QueryRowContext(ctx, `SELECT group_id, resources_json FROM session_metadata WHERE session_id = ? AND deleted_at IS NULL`, sessionID).Scan(&groupID, &resources)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []SessionFile
	for _, res := range decodeSessionFileResources(contracts.RawJSON(resources.String)) {
		if res.Type != "file" {
			continue
		}
		f := SessionFile{FileID: res.FileID, MountPath: res.MountPath}
		err := db.QueryRowContext(ctx, `SELECT storage_path, size_bytes FROM files WHERE group_id = ? AND file_id = ? AND deleted_at IS NULL AND (expires_at IS NULL OR expires_at > ?)`,
			groupID, res.FileID, time.Now().UnixMilli()).Scan(&f.StoragePath, &f.SizeBytes)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, nil
}
