package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// MemoryStoreRecord mirrors a workspace-scoped memory_store row.
type MemoryStoreRecord struct {
	MemoryStoreID string            `json:"id"`
	GroupID       string            `json:"-"`
	Name          string            `json:"name"`
	Description   string            `json:"description"`
	MetadataJSON  contracts.RawJSON `json:"-"`
	ArchivedAt    *int64            `json:"-"`
	CreatedAt     int64             `json:"-"`
	UpdatedAt     int64             `json:"-"`
}

// MemoryRecord mirrors one active document in a memory store.
type MemoryRecord struct {
	MemoryID         string  `json:"id"`
	MemoryStoreID    string  `json:"memory_store_id"`
	GroupID          string  `json:"-"`
	Path             string  `json:"path"`
	Content          *string `json:"content"`
	ContentSizeBytes int64   `json:"content_size_bytes"`
	ContentSHA256    string  `json:"content_sha256"`
	MemoryVersionID  string  `json:"memory_version_id"`
	CreatedAt        int64   `json:"-"`
	UpdatedAt        int64   `json:"-"`
}

// MemoryListItem represents either a MemoryRecord or a rolled-up MemoryPrefix marker (depth=1).
type MemoryListItem struct {
	PrefixOnly bool
	PrefixPath string
	Memory     *MemoryRecord
}

// MemoryVersionRecord mirrors an immutable audit version of a memory mutation.
type MemoryVersionRecord struct {
	MemoryVersionID  string            `json:"id"`
	MemoryID         string            `json:"memory_id"`
	MemoryStoreID    string            `json:"memory_store_id"`
	GroupID          string            `json:"-"`
	Operation        string            `json:"operation"`
	Path             *string           `json:"path"`
	Content          *string           `json:"content"`
	ContentSizeBytes *int64            `json:"content_size_bytes"`
	ContentSHA256    *string           `json:"content_sha256"`
	CreatedByJSON    contracts.RawJSON `json:"-"`
	RedactedAt       *int64            `json:"-"`
	RedactedByJSON   contracts.RawJSON `json:"-"`
	CreatedAt        int64             `json:"-"`
}

// MemoryStore persists memory stores, memories, optimistic preconditions, versions, and sandbox sync.
type MemoryStore struct {
	db     *sql.DB
	outbox *OutboxStore
	clock  func() int64
}

func NewMemoryStore(db *sql.DB, clock func() int64) *MemoryStore {
	return &MemoryStore{db: db, clock: clock}
}

func (s *MemoryStore) SetOutbox(o *OutboxStore) { s.outbox = o }

func (s *MemoryStore) nowMs(ctx context.Context) (int64, error) {
	if s.clock != nil {
		return s.clock(), nil
	}
	return queryDBNowMs(ctx, s.db)
}

func validateMemoryStoreName(raw string) (string, error) {
	if strings.TrimSpace(raw) == "" || len(raw) > 255 || !utf8.ValidString(raw) {
		return "", &InvalidInputError{Message: "memory store name must be non-blank valid UTF-8 (1..255 bytes)"}
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", &InvalidInputError{Message: "memory store name must not contain control characters"}
		}
	}
	return raw, nil
}


func validateMemoryView(raw string, defaultView string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return defaultView, nil
	}
	if v != "basic" && v != "full" {
		return "", &InvalidInputError{Message: fmt.Sprintf("view %q must be 'basic' or 'full'", raw)}
	}
	return v, nil
}

func validateMemoryMetadata(raw contracts.RawJSON) (contracts.RawJSON, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return contracts.RawJSON(`{}`), nil
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, &InvalidInputError{Message: "metadata must be a JSON object"}
	}
	if len(obj) > 16 {
		return nil, &InvalidInputError{Message: "metadata supports at most 16 entries"}
	}
	out := make(map[string]string, len(obj))
	for k, v := range obj {
		if len(k) == 0 || len(k) > 64 {
			return nil, &InvalidInputError{Message: "metadata key must be 1..64 chars"}
		}
		s, ok := v.(string)
		if !ok {
			return nil, &InvalidInputError{Message: fmt.Sprintf("metadata[%q] must be a string", k)}
		}
		if len(s) > 512 {
			return nil, &InvalidInputError{Message: "metadata value must be <= 512 chars"}
		}
		out[k] = s
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil, err
	}
	return contracts.RawJSON(b), nil
}

func validateMemoryContent(raw string) error {
	if !utf8.ValidString(raw) {
		return &InvalidInputError{Message: "memory content must be valid UTF-8"}
	}
	if len(raw) > contracts.MemoryContentMaxBytes {
		return &InvalidInputError{Message: fmt.Sprintf("memory content exceeds %d bytes", contracts.MemoryContentMaxBytes)}
	}
	return nil
}

func memoryPathsOverlap(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

func encodeActorJSON(actor map[string]any) string {
	if len(actor) == 0 {
		return `{"type":"api_actor"}`
	}
	b, err := json.Marshal(actor)
	if err != nil {
		return `{"type":"api_actor"}`
	}
	return string(b)
}

func scanMemoryStoreRow(scanner interface{ Scan(...any) error }) (*MemoryStoreRecord, error) {
	var rec MemoryStoreRecord
	var meta string
	var arch sql.NullInt64
	if err := scanner.Scan(&rec.MemoryStoreID, &rec.GroupID, &rec.Name, &rec.Description, &meta, &arch, &rec.CreatedAt, &rec.UpdatedAt); err != nil {
		return nil, err
	}
	if meta == "" {
		meta = "{}"
	}
	rec.MetadataJSON = contracts.RawJSON(meta)
	if arch.Valid {
		v := arch.Int64
		rec.ArchivedAt = &v
	}
	return &rec, nil
}

func (s *MemoryStore) CreateStore(ctx context.Context, groupID, name, description string, metadata contracts.RawJSON) (*MemoryStoreRecord, error) {
	groupID = normGroup(groupID)
	cleanName, err := validateMemoryStoreName(name)
	if err != nil {
		return nil, err
	}
	if len(description) > 1024 || !utf8.ValidString(description) {
		return nil, &InvalidInputError{Message: "memory store description must be <= 1024 bytes valid UTF-8"}
	}
	normMeta, err := validateMemoryMetadata(metadata)
	if err != nil {
		return nil, err
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	id := newRandomID("memstore")
	var outIDs []int64
	if err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO memory_stores (memory_store_id, group_id, name, description, metadata_json, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			id, groupID, cleanName, description, string(normMeta), now, now,
		); err != nil {
			return err
		}
		return enqueueAndCollectOutboxTx(ctx, tx, s.outbox, &outIDs, groupID, "memory_store.created", "memory_store", id, nil, now)
	}); err != nil {
		return nil, err
	}
	if s.outbox != nil && len(outIDs) > 0 {
		s.outbox.Notify(outIDs...)
	}
	return s.GetStore(ctx, groupID, id)
}

func (s *MemoryStore) GetStore(ctx context.Context, groupID, storeID string) (*MemoryStoreRecord, error) {
	groupID = normGroup(groupID)
	row := s.db.QueryRowContext(ctx,
		`SELECT memory_store_id, group_id, name, description, metadata_json, archived_at, created_at, updated_at
		 FROM memory_stores WHERE group_id = ? AND memory_store_id = ? AND deleted_at IS NULL`,
		groupID, storeID,
	)
	rec, err := scanMemoryStoreRow(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ResourceNotFoundError{Kind: "memory_store", ID: storeID}
	}
	if err != nil {
		return nil, err
	}
	return rec, nil
}

func (s *MemoryStore) ListStores(ctx context.Context, groupID string, includeArchived bool, page string, limit int) ([]MemoryStoreRecord, string, error) {
	return s.ListStoresFiltered(ctx, groupID, includeArchived, nil, nil, page, limit)
}

func (s *MemoryStore) ListStoresFiltered(ctx context.Context, groupID string, includeArchived bool, gteMs, lteMs *int64, page string, limit int) ([]MemoryStoreRecord, string, error) {
	groupID = normGroup(groupID)
	if limit <= 0 {
		limit = 20
	} else if limit > 100 {
		limit = 100
	}
	cTs, cID, err := decodePageCursor(page)
	if err != nil {
		return nil, "", err
	}
	q := `SELECT memory_store_id, group_id, name, description, metadata_json, archived_at, created_at, updated_at
	      FROM memory_stores WHERE group_id = ? AND deleted_at IS NULL`
	args := []any{groupID}
	if !includeArchived {
		q += ` AND archived_at IS NULL`
	}
	if gteMs != nil {
		q += ` AND created_at >= ?`
		args = append(args, *gteMs)
	}
	if lteMs != nil {
		q += ` AND created_at <= ?`
		args = append(args, *lteMs)
	}
	if cID != "" {
		q += ` AND (created_at < ? OR (created_at = ? AND memory_store_id < ?))`
		args = append(args, cTs, cTs, cID)
	}
	q += ` ORDER BY created_at DESC, memory_store_id DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	out := make([]MemoryStoreRecord, 0, limit)
	for rows.Next() {
		rec, err := scanMemoryStoreRow(rows)
		if err != nil {
			return nil, "", err
		}
		out = append(out, *rec)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	var next string
	if len(out) > limit {
		last := out[limit-1]
		next = encodePageCursor(last.CreatedAt, last.MemoryStoreID)
		out = out[:limit]
	}
	return out, next, nil
}

func (s *MemoryStore) UpdateStore(ctx context.Context, groupID, storeID string, name, description *string, metaPatch map[string]*string) (*MemoryStoreRecord, error) {
	groupID = normGroup(groupID)
	if name != nil {
		if _, nerr := validateMemoryStoreName(*name); nerr != nil {
			return nil, nerr
		}
	}
	if description != nil {
		if len(*description) > 1024 || !utf8.ValidString(*description) {
			return nil, &InvalidInputError{Message: "memory store description must be <= 1024 bytes valid UTF-8"}
		}
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	var updated *MemoryStoreRecord
	var outIDs []int64
	err = withTx(ctx, s.db, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx,
			`SELECT memory_store_id, group_id, name, description, metadata_json, archived_at, created_at, updated_at
			 FROM memory_stores WHERE group_id = ? AND memory_store_id = ? AND deleted_at IS NULL FOR UPDATE`,
			groupID, storeID,
		)
		cur, serr := scanMemoryStoreRow(row)
		if errors.Is(serr, sql.ErrNoRows) {
			return &ResourceNotFoundError{Kind: "memory_store", ID: storeID}
		}
		if serr != nil {
			return serr
		}
		if cur.ArchivedAt != nil {
			return &InvalidInputError{Message: fmt.Sprintf("memory store %s is archived", storeID)}
		}
		newName := cur.Name
		if name != nil {
			newName = *name
		}
		newDesc := cur.Description
		if description != nil {
			newDesc = *description
		}
		metaMap := map[string]string{}
		_ = json.Unmarshal(cur.MetadataJSON, &metaMap)
		if metaPatch != nil {
			for k, v := range metaPatch {
				if len(k) == 0 || len(k) > 64 {
					return &InvalidInputError{Message: "metadata key must be 1..64 chars"}
				}
				if v == nil {
					delete(metaMap, k)
				} else {
					if len(*v) > 512 {
						return &InvalidInputError{Message: "metadata value must be <= 512 chars"}
					}
					metaMap[k] = *v
				}
			}
			if len(metaMap) > 16 {
				return &InvalidInputError{Message: "metadata supports at most 16 entries"}
			}
		}
		metaBytes, _ := json.Marshal(metaMap)
		if _, uerr := tx.ExecContext(ctx,
			`UPDATE memory_stores SET name = ?, description = ?, metadata_json = ?, updated_at = ?
			 WHERE group_id = ? AND memory_store_id = ? AND deleted_at IS NULL AND archived_at IS NULL`,
			newName, newDesc, string(metaBytes), now, groupID, storeID,
		); uerr != nil {
			return uerr
		}
		cur.Name = newName
		cur.Description = newDesc
		cur.MetadataJSON = contracts.RawJSON(metaBytes)
		cur.UpdatedAt = now
		updated = cur
		return enqueueAndCollectOutboxTx(ctx, tx, s.outbox, &outIDs, groupID, "memory_store.updated", "memory_store", storeID, nil, now)
	})
	if err != nil {
		return nil, err
	}
	if s.outbox != nil && len(outIDs) > 0 {
		s.outbox.Notify(outIDs...)
	}
	return updated, nil
}

func (s *MemoryStore) ArchiveStore(ctx context.Context, groupID, storeID string) (*MemoryStoreRecord, error) {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	var archived *MemoryStoreRecord
	var archOutIDs []int64
	err = withTx(ctx, s.db, func(tx *sql.Tx) error {
		row := tx.QueryRowContext(ctx,
			`SELECT memory_store_id, group_id, name, description, metadata_json, archived_at, created_at, updated_at
			 FROM memory_stores WHERE group_id = ? AND memory_store_id = ? AND deleted_at IS NULL FOR UPDATE`,
			groupID, storeID,
		)
		cur, serr := scanMemoryStoreRow(row)
		if errors.Is(serr, sql.ErrNoRows) {
			return &ResourceNotFoundError{Kind: "memory_store", ID: storeID}
		}
		if serr != nil {
			return serr
		}
		if cur.ArchivedAt != nil {
			archived = cur
			return nil
		}
		if _, uerr := tx.ExecContext(ctx,
			`UPDATE memory_stores SET archived_at = ?, updated_at = ?
			 WHERE group_id = ? AND memory_store_id = ? AND deleted_at IS NULL AND archived_at IS NULL`,
			now, now, groupID, storeID,
		); uerr != nil {
			return uerr
		}
		cur.ArchivedAt = &now
		cur.UpdatedAt = now
		archived = cur
		return enqueueAndCollectOutboxTx(ctx, tx, s.outbox, &archOutIDs, groupID, "memory_store.archived", "memory_store", storeID, nil, now)
	})
	if err != nil {
		return nil, err
	}
	if s.outbox != nil && len(archOutIDs) > 0 {
		s.outbox.Notify(archOutIDs...)
	}
	return archived, nil
}

func (s *MemoryStore) DeleteStore(ctx context.Context, groupID, storeID string) error {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return err
	}
	var outIDs []int64
	if err := withTx(ctx, s.db, func(tx *sql.Tx) error {
		var del sql.NullInt64
		err := tx.QueryRowContext(ctx,
			`SELECT deleted_at FROM memory_stores WHERE group_id = ? AND memory_store_id = ? FOR UPDATE`,
			groupID, storeID,
		).Scan(&del)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && del.Valid) {
			return &ResourceNotFoundError{Kind: "memory_store", ID: storeID}
		}
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE memory_stores SET deleted_at = ?, updated_at = ? WHERE group_id = ? AND memory_store_id = ?`,
			now, now, groupID, storeID,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE memories SET deleted_at = ?, active_guard = memory_id, updated_at = ?
			 WHERE group_id = ? AND memory_store_id = ? AND deleted_at IS NULL`,
			now, now, groupID, storeID,
		); err != nil {
			return err
		}
		return enqueueAndCollectOutboxTx(ctx, tx, s.outbox, &outIDs, groupID, "memory_store.deleted", "memory_store", storeID, nil, now)
	}); err != nil {
		return err
	}
	if s.outbox != nil && len(outIDs) > 0 {
		s.outbox.Notify(outIDs...)
	}
	return nil
}

func checkMemoryPathConflictTx(ctx context.Context, tx *sql.Tx, groupID, storeID, targetPath, excludeMemID string) error {
	rows, err := tx.QueryContext(ctx,
		`SELECT memory_id, path FROM memories
		 WHERE group_id = ? AND memory_store_id = ? AND deleted_at IS NULL FOR UPDATE`,
		groupID, storeID,
	)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var mid, p string
		if err := rows.Scan(&mid, &p); err != nil {
			return err
		}
		if mid == excludeMemID {
			continue
		}
		if memoryPathsOverlap(targetPath, p) {
			return &MemoryPathConflictError{
				ConflictingMemoryID: mid,
				ConflictingPath:     p,
				Message:             fmt.Sprintf("memory path %q conflicts with existing memory %q (%s)", targetPath, p, mid),
			}
		}
	}
	return rows.Err()
}

func lockActiveStoreTx(ctx context.Context, tx *sql.Tx, groupID, storeID string, allowArchived bool) error {
	var arch, del sql.NullInt64
	err := tx.QueryRowContext(ctx,
		`SELECT archived_at, deleted_at FROM memory_stores
		 WHERE group_id = ? AND memory_store_id = ? FOR UPDATE`,
		groupID, storeID,
	).Scan(&arch, &del)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && del.Valid) {
		return &ResourceNotFoundError{Kind: "memory_store", ID: storeID}
	}
	if err != nil {
		return err
	}
	if !allowArchived && arch.Valid {
		return &InvalidInputError{Message: fmt.Sprintf("memory store %s is archived", storeID)}
	}
	return nil
}

func (s *MemoryStore) CreateMemory(ctx context.Context, groupID, storeID, rawPath, content string, view string, actor map[string]any) (*MemoryRecord, error) {
	groupID = normGroup(groupID)
	normView, err := validateMemoryView(view, "basic")
	if err != nil {
		return nil, err
	}
	cleanPath, err := contracts.ValidateMemoryPath(rawPath)
	if err != nil {
		return nil, err
	}
	if err := validateMemoryContent(content); err != nil {
		return nil, err
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	memID := newRandomID("mem")
	verID := newRandomID("memver")
	contentSHA := sha256Hex(content)
	pathSHA := sha256Hex(cleanPath)
	actorStr := encodeActorJSON(actor)

	err = withTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := lockActiveStoreTx(ctx, tx, groupID, storeID, false); err != nil {
			return err
		}
		if err := checkMemoryPathConflictTx(ctx, tx, groupID, storeID, cleanPath, ""); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO memories
			 (memory_id, memory_store_id, group_id, path, path_sha256, content, content_size_bytes, content_sha256, current_version_id, active_guard, created_at, updated_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?)`,
			memID, storeID, groupID, cleanPath, pathSHA, content, int64(len(content)), contentSHA, verID, now, now,
		); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO memory_versions
			 (memory_version_id, memory_id, memory_store_id, group_id, operation, path, content, content_size_bytes, content_sha256, created_by_json, created_at)
			 VALUES (?, ?, ?, ?, 'created', ?, ?, ?, ?, ?, ?)`,
			verID, memID, storeID, groupID, cleanPath, content, int64(len(content)), contentSHA, actorStr, now,
		)
		return err
	})
	if err != nil {
		return nil, err
	}
	rec := &MemoryRecord{
		MemoryID:         memID,
		MemoryStoreID:    storeID,
		GroupID:          groupID,
		Path:             cleanPath,
		ContentSizeBytes: int64(len(content)),
		ContentSHA256:    contentSHA,
		MemoryVersionID:  verID,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	if normView == "full" {
		c := content
		rec.Content = &c
	}
	return rec, nil
}

func (s *MemoryStore) GetMemory(ctx context.Context, groupID, storeID, memID, view string) (*MemoryRecord, error) {
	groupID = normGroup(groupID)
	view, vErr := validateMemoryView(view, "full")
	if vErr != nil {
		return nil, vErr
	}
	if _, err := s.GetStore(ctx, groupID, storeID); err != nil {
		return nil, err
	}
	var rec MemoryRecord
	var content string
	err := s.db.QueryRowContext(ctx,
		`SELECT memory_id, memory_store_id, group_id, path, content, content_size_bytes, content_sha256, current_version_id, created_at, updated_at
		 FROM memories
		 WHERE group_id = ? AND memory_store_id = ? AND memory_id = ? AND deleted_at IS NULL`,
		groupID, storeID, memID,
	).Scan(&rec.MemoryID, &rec.MemoryStoreID, &rec.GroupID, &rec.Path, &content, &rec.ContentSizeBytes, &rec.ContentSHA256, &rec.MemoryVersionID, &rec.CreatedAt, &rec.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ResourceNotFoundError{Kind: "memory", ID: memID}
	}
	if err != nil {
		return nil, err
	}
	if view == "full" {
		rec.Content = &content
	}
	return &rec, nil
}

func (s *MemoryStore) ListMemories(ctx context.Context, groupID, storeID, pathPrefix string, depth int, view, page string, limit int) ([]MemoryListItem, string, error) {
	groupID = normGroup(groupID)
	view, vErr := validateMemoryView(view, "basic")
	if vErr != nil {
		return nil, "", vErr
	}
	if depth != 0 && depth != 1 {
		return nil, "", &InvalidInputError{Message: "depth must be 0 or 1"}
	}
	if _, err := s.GetStore(ctx, groupID, storeID); err != nil {
		return nil, "", err
	}
	prefix := strings.TrimSpace(pathPrefix)
	if prefix == "" {
		prefix = "/"
	}
	if !strings.HasPrefix(prefix, "/") || !strings.HasSuffix(prefix, "/") || !utf8.ValidString(prefix) {
		return nil, "", &InvalidInputError{Message: "path_prefix must start and end with '/'"}
	}
	maxLimit := 100
	if view == "full" {
		maxLimit = 20
	}
	if limit <= 0 {
		limit = 20
	} else if limit > maxLimit {
		limit = maxLimit
	}
	offset := 0
	if strings.TrimSpace(page) != "" {
		n, perr := strconv.Atoi(strings.TrimSpace(page))
		if perr != nil || n < 0 {
			return nil, "", &InvalidCursorError{Message: "invalid page cursor"}
		}
		offset = n
	}

	rows, err := s.db.QueryContext(ctx,
		`SELECT memory_id, memory_store_id, group_id, path, content, content_size_bytes, content_sha256, current_version_id, created_at, updated_at
		 FROM memories
		 WHERE group_id = ? AND memory_store_id = ? AND deleted_at IS NULL
		 ORDER BY path ASC`,
		groupID, storeID,
	)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()

	var all []MemoryListItem
	seenPrefixes := make(map[string]bool)
	for rows.Next() {
		var rec MemoryRecord
		var content string
		if err := rows.Scan(&rec.MemoryID, &rec.MemoryStoreID, &rec.GroupID, &rec.Path, &content, &rec.ContentSizeBytes, &rec.ContentSHA256, &rec.MemoryVersionID, &rec.CreatedAt, &rec.UpdatedAt); err != nil {
			return nil, "", err
		}
		if !strings.HasPrefix(rec.Path, prefix) {
			continue
		}
		if depth == 1 {
			rel := strings.TrimPrefix(rec.Path, prefix)
			if slash := strings.IndexByte(rel, '/'); slash >= 0 {
				pfx := prefix + rel[:slash+1]
				if !seenPrefixes[pfx] {
					seenPrefixes[pfx] = true
					all = append(all, MemoryListItem{PrefixOnly: true, PrefixPath: pfx})
				}
				continue
			}
		}
		if view == "full" {
			c := content
			rec.Content = &c
		}
		recCopy := rec
		all = append(all, MemoryListItem{Memory: &recCopy})
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	if offset > len(all) {
		offset = len(all)
	}
	end := offset + limit
	var next string
	if end < len(all) {
		next = strconv.Itoa(end)
	} else {
		end = len(all)
	}
	return all[offset:end], next, nil
}

func (s *MemoryStore) UpdateMemory(ctx context.Context, groupID, storeID, memID string, newPath, newContent, precondSHA *string, view string, actor map[string]any) (*MemoryRecord, error) {
	groupID = normGroup(groupID)
	normView, vErr := validateMemoryView(view, "basic")
	if vErr != nil {
		return nil, vErr
	}
	if newPath != nil {
		if _, err := contracts.ValidateMemoryPath(*newPath); err != nil {
			return nil, err
		}
	}
	if newContent != nil {
		if err := validateMemoryContent(*newContent); err != nil {
			return nil, err
		}
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	var result *MemoryRecord
	err = withTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := lockActiveStoreTx(ctx, tx, groupID, storeID, false); err != nil {
			return err
		}
		var curPath, curContent, curSHA, curVer string
		var createdAt, updatedAt int64
		var delAt sql.NullInt64
		err := tx.QueryRowContext(ctx,
			`SELECT path, content, content_sha256, current_version_id, created_at, updated_at, deleted_at
			 FROM memories
			 WHERE group_id = ? AND memory_store_id = ? AND memory_id = ? FOR UPDATE`,
			groupID, storeID, memID,
		).Scan(&curPath, &curContent, &curSHA, &curVer, &createdAt, &updatedAt, &delAt)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && delAt.Valid) {
			return &ResourceNotFoundError{Kind: "memory", ID: memID}
		}
		if err != nil {
			return err
		}
		buildRec := func(p, c, sha, vID string, cAt, uAt int64) *MemoryRecord {
			rec := &MemoryRecord{
				MemoryID:         memID,
				MemoryStoreID:    storeID,
				GroupID:          groupID,
				Path:             p,
				ContentSizeBytes: int64(len(c)),
				ContentSHA256:    sha,
				MemoryVersionID:  vID,
				CreatedAt:        cAt,
				UpdatedAt:        uAt,
			}
			if normView == "full" {
				cc := c
				rec.Content = &cc
			}
			return rec
		}
		targetPath := curPath
		if newPath != nil {
			targetPath = *newPath
		}
		targetContent := curContent
		if newContent != nil {
			targetContent = *newContent
		}
		sameState := targetPath == curPath && targetContent == curContent
		if precondSHA != nil && *precondSHA != curSHA {
			if sameState {
				result = buildRec(curPath, curContent, curSHA, curVer, createdAt, updatedAt)
				return nil
			}
			return &MemoryPreconditionFailedError{Message: fmt.Sprintf("expected content_sha256 %s, stored %s", *precondSHA, curSHA)}
		}
		if sameState {
			result = buildRec(curPath, curContent, curSHA, curVer, createdAt, updatedAt)
			return nil
		}
		if targetPath != curPath {
			if err := checkMemoryPathConflictTx(ctx, tx, groupID, storeID, targetPath, memID); err != nil {
				return err
			}
		}
		verID := newRandomID("memver")
		targetSHA := sha256Hex(targetContent)
		targetPathSHA := sha256Hex(targetPath)
		if _, err := tx.ExecContext(ctx,
			`UPDATE memories
			 SET path = ?, path_sha256 = ?, content = ?, content_size_bytes = ?, content_sha256 = ?, current_version_id = ?, updated_at = ?
			 WHERE group_id = ? AND memory_store_id = ? AND memory_id = ?`,
			targetPath, targetPathSHA, targetContent, int64(len(targetContent)), targetSHA, verID, now, groupID, storeID, memID,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO memory_versions
			 (memory_version_id, memory_id, memory_store_id, group_id, operation, path, content, content_size_bytes, content_sha256, created_by_json, created_at)
			 VALUES (?, ?, ?, ?, 'modified', ?, ?, ?, ?, ?, ?)`,
			verID, memID, storeID, groupID, targetPath, targetContent, int64(len(targetContent)), targetSHA, encodeActorJSON(actor), now,
		); err != nil {
			return err
		}
		result = buildRec(targetPath, targetContent, targetSHA, verID, createdAt, now)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *MemoryStore) DeleteMemory(ctx context.Context, groupID, storeID, memID string, expectedSHA *string, actor map[string]any) error {
	groupID = normGroup(groupID)
	now, err := s.nowMs(ctx)
	if err != nil {
		return err
	}
	return withTx(ctx, s.db, func(tx *sql.Tx) error {
		// Deletion is allowed even when parent store is archived (but not deleted).
		if err := lockActiveStoreTx(ctx, tx, groupID, storeID, true); err != nil {
			return err
		}
		var curPath, curSHA string
		var delAt sql.NullInt64
		err := tx.QueryRowContext(ctx,
			`SELECT path, content_sha256, deleted_at FROM memories
			 WHERE group_id = ? AND memory_store_id = ? AND memory_id = ? FOR UPDATE`,
			groupID, storeID, memID,
		).Scan(&curPath, &curSHA, &delAt)
		if errors.Is(err, sql.ErrNoRows) || (err == nil && delAt.Valid) {
			return &ResourceNotFoundError{Kind: "memory", ID: memID}
		}
		if err != nil {
			return err
		}
		if expectedSHA != nil && *expectedSHA != "" && *expectedSHA != curSHA {
			return &MemoryPreconditionFailedError{Message: fmt.Sprintf("expected_content_sha256 %s, stored %s", *expectedSHA, curSHA)}
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE memories SET deleted_at = ?, active_guard = ?, updated_at = ?
			 WHERE group_id = ? AND memory_store_id = ? AND memory_id = ?`,
			now, memID, now, groupID, storeID, memID,
		); err != nil {
			return err
		}
		verID := newRandomID("memver")
		_, err = tx.ExecContext(ctx,
			`INSERT INTO memory_versions
			 (memory_version_id, memory_id, memory_store_id, group_id, operation, path, content, content_size_bytes, content_sha256, created_by_json, created_at)
			 VALUES (?, ?, ?, ?, 'deleted', ?, NULL, NULL, NULL, ?, ?)`,
			verID, memID, storeID, groupID, curPath, encodeActorJSON(actor), now,
		)
		return err
	})
}

func scanMemoryVersionRow(scanner interface{ Scan(...any) error }, includeContent bool) (*MemoryVersionRecord, error) {
	var rec MemoryVersionRecord
	var pathStr, contentStr, shaStr, createdByStr, redactedByStr sql.NullString
	var sizeVal, redactedVal sql.NullInt64
	if err := scanner.Scan(
		&rec.MemoryVersionID, &rec.MemoryID, &rec.MemoryStoreID, &rec.GroupID, &rec.Operation,
		&pathStr, &contentStr, &sizeVal, &shaStr, &createdByStr, &redactedVal, &redactedByStr, &rec.CreatedAt,
	); err != nil {
		return nil, err
	}
	if redactedVal.Valid {
		v := redactedVal.Int64
		rec.RedactedAt = &v
	} else {
		if pathStr.Valid {
			v := pathStr.String
			rec.Path = &v
		}
		if sizeVal.Valid {
			v := sizeVal.Int64
			rec.ContentSizeBytes = &v
		}
		if shaStr.Valid {
			v := shaStr.String
			rec.ContentSHA256 = &v
		}
		if includeContent && contentStr.Valid {
			v := contentStr.String
			rec.Content = &v
		}
	}
	if createdByStr.Valid && createdByStr.String != "" {
		rec.CreatedByJSON = contracts.RawJSON(createdByStr.String)
	}
	if redactedByStr.Valid && redactedByStr.String != "" {
		rec.RedactedByJSON = contracts.RawJSON(redactedByStr.String)
	}
	return &rec, nil
}

const memVerSelectCols = `memory_version_id, memory_id, memory_store_id, group_id, operation, path, content, content_size_bytes, content_sha256, created_by_json, redacted_at, redacted_by_json, created_at`

func (s *MemoryStore) ListMemoryVersions(ctx context.Context, groupID, storeID, memoryID, view, page string, limit int) ([]MemoryVersionRecord, string, error) {
	return s.ListMemoryVersionsFiltered(ctx, groupID, storeID, memoryID, "", "", "", "", nil, nil, view, page, limit)
}

func (s *MemoryStore) ListMemoryVersionsFiltered(ctx context.Context, groupID, storeID, memoryID, op, sessID, apiKeyID, svcID string, gteMs, lteMs *int64, view, page string, limit int) ([]MemoryVersionRecord, string, error) {
	groupID = normGroup(groupID)
	view, vErr := validateMemoryView(view, "basic")
	if vErr != nil {
		return nil, "", vErr
	}
	if _, err := s.GetStore(ctx, groupID, storeID); err != nil {
		return nil, "", err
	}
	maxLimit := 100
	if view == "full" {
		maxLimit = 20
	}
	if limit <= 0 {
		limit = 20
	} else if limit > maxLimit {
		limit = maxLimit
	}
	cursorSeq, cID, err := decodePageCursor(page)
	if err != nil {
		return nil, "", err
	}
	q := `SELECT seq, ` + memVerSelectCols + ` FROM memory_versions WHERE group_id = ? AND memory_store_id = ?`
	args := []any{groupID, storeID}
	if strings.TrimSpace(memoryID) != "" {
		q += ` AND memory_id = ?`
		args = append(args, strings.TrimSpace(memoryID))
	}
	if strings.TrimSpace(op) != "" {
		q += ` AND operation = ?`
		args = append(args, strings.TrimSpace(op))
	}
	if strings.TrimSpace(sessID) != "" {
		q += ` AND JSON_UNQUOTE(JSON_EXTRACT(created_by_json, '$.session_id')) = ?`
		args = append(args, strings.TrimSpace(sessID))
	}
	if strings.TrimSpace(apiKeyID) != "" {
		q += ` AND JSON_UNQUOTE(JSON_EXTRACT(created_by_json, '$.api_key_id')) = ?`
		args = append(args, strings.TrimSpace(apiKeyID))
	}
	if strings.TrimSpace(svcID) != "" {
		q += ` AND JSON_UNQUOTE(JSON_EXTRACT(created_by_json, '$.service_account_id')) = ?`
		args = append(args, strings.TrimSpace(svcID))
	}
	if gteMs != nil {
		q += ` AND created_at >= ?`
		args = append(args, *gteMs)
	}
	if lteMs != nil {
		q += ` AND created_at <= ?`
		args = append(args, *lteMs)
	}
	if cID != "" {
		q += ` AND seq < ?`
		args = append(args, cursorSeq)
	}
	q += ` ORDER BY seq DESC LIMIT ?`
	args = append(args, limit+1)

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, "", err
	}
	defer rows.Close()
	type rowItem struct {
		seq int64
		rec MemoryVersionRecord
	}
	var collected []rowItem
	for rows.Next() {
		var seq int64
		var rec MemoryVersionRecord
		var pathStr, contentStr, shaStr, createdByStr, redactedByStr sql.NullString
		var sizeVal, redactedVal sql.NullInt64
		if err := rows.Scan(
			&seq, &rec.MemoryVersionID, &rec.MemoryID, &rec.MemoryStoreID, &rec.GroupID, &rec.Operation,
			&pathStr, &contentStr, &sizeVal, &shaStr, &createdByStr, &redactedVal, &redactedByStr, &rec.CreatedAt,
		); err != nil {
			return nil, "", err
		}
		if redactedVal.Valid {
			v := redactedVal.Int64
			rec.RedactedAt = &v
		} else {
			if pathStr.Valid {
				v := pathStr.String
				rec.Path = &v
			}
			if sizeVal.Valid {
				v := sizeVal.Int64
				rec.ContentSizeBytes = &v
			}
			if shaStr.Valid {
				v := shaStr.String
				rec.ContentSHA256 = &v
			}
			if view == "full" && contentStr.Valid {
				v := contentStr.String
				rec.Content = &v
			}
		}
		if createdByStr.Valid && createdByStr.String != "" {
			rec.CreatedByJSON = contracts.RawJSON(createdByStr.String)
		}
		if redactedByStr.Valid && redactedByStr.String != "" {
			rec.RedactedByJSON = contracts.RawJSON(redactedByStr.String)
		}
		collected = append(collected, rowItem{seq: seq, rec: rec})
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}
	var next string
	if len(collected) > limit {
		last := collected[limit-1]
		next = encodePageCursor(last.seq, last.rec.MemoryVersionID)
		collected = collected[:limit]
	}
	out := make([]MemoryVersionRecord, len(collected))
	for i, it := range collected {
		out[i] = it.rec
	}
	return out, next, nil
}

func (s *MemoryStore) GetMemoryVersion(ctx context.Context, groupID, storeID, verID, view string) (*MemoryVersionRecord, error) {
	groupID = normGroup(groupID)
	view, vErr := validateMemoryView(view, "full")
	if vErr != nil {
		return nil, vErr
	}
	if _, err := s.GetStore(ctx, groupID, storeID); err != nil {
		return nil, err
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT `+memVerSelectCols+` FROM memory_versions WHERE group_id = ? AND memory_store_id = ? AND memory_version_id = ?`,
		groupID, storeID, verID,
	)
	rec, err := scanMemoryVersionRow(row, view == "full")
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ResourceNotFoundError{Kind: "memory_version", ID: verID}
	}
	return rec, err
}

func (s *MemoryStore) RedactMemoryVersion(ctx context.Context, groupID, storeID, verID string, actor map[string]any) (*MemoryVersionRecord, error) {
	groupID = normGroup(groupID)
	if _, err := s.GetStore(ctx, groupID, storeID); err != nil {
		return nil, err
	}
	now, err := s.nowMs(ctx)
	if err != nil {
		return nil, err
	}
	res, err := s.db.ExecContext(ctx,
		`UPDATE memory_versions
		 SET path = NULL, content = NULL, content_size_bytes = NULL, content_sha256 = NULL,
		     redacted_at = COALESCE(redacted_at, ?), redacted_by_json = COALESCE(redacted_by_json, ?)
		 WHERE group_id = ? AND memory_store_id = ? AND memory_version_id = ?`,
		now, encodeActorJSON(actor), groupID, storeID, verID,
	)
	if err != nil {
		return nil, err
	}
	// Check existence cleanly
	if n, _ := res.RowsAffected(); n == 0 {
		var exists int
		if err := s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM memory_versions WHERE group_id = ? AND memory_store_id = ? AND memory_version_id = ?`,
			groupID, storeID, verID,
		).Scan(&exists); err != nil || exists == 0 {
			return nil, &ResourceNotFoundError{Kind: "memory_version", ID: verID}
		}
	}
	return s.GetMemoryVersion(ctx, groupID, storeID, verID, "basic")
}

// ListAllActiveFiles returns all active memory files in storeID (used when booting a sandbox).
func (s *MemoryStore) ListAllActiveFiles(ctx context.Context, groupID, storeID string) ([]contracts.SandboxMemoryFile, error) {
	groupID = normGroup(groupID)
	rows, err := s.db.QueryContext(ctx,
		`SELECT path, content, content_sha256 FROM memories
		 WHERE group_id = ? AND memory_store_id = ? AND deleted_at IS NULL
		 ORDER BY path ASC`,
		groupID, storeID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []contracts.SandboxMemoryFile
	for rows.Next() {
		var f contracts.SandboxMemoryFile
		if err := rows.Scan(&f.Path, &f.Content, &f.SHA256); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// memoryPullMaxBytes is about how much content one sync carries to a sandbox. A dispatcher in
// another process reads at most 4 MiB of an RPC response.
const memoryPullMaxBytes = 1 << 20

const memoryStoreSeqSQL = `SELECT COALESCE(MAX(seq), 0) FROM memory_versions WHERE group_id = ? AND memory_store_id = ?`

// SyncFromSession brings the store and a session's sandbox together. A file only one side
// changed since they last agreed is carried to the other. When both changed it the store's
// version stands, except that a file changed in the sandbox outlives its deletion in the store.
func (s *MemoryStore) SyncFromSession(ctx context.Context, in contracts.MemorySync) (contracts.MemorySyncResult, error) {
	groupID, storeID := normGroup(in.GroupID), in.StoreID
	out := contracts.MemorySyncResult{Base: make(map[string]string, len(in.Files))}
	now, err := s.nowMs(ctx)
	if err != nil {
		return out, err
	}
	actor := encodeActorJSON(map[string]any{"type": "session_actor", "session_id": in.SessionID})

	unread := make(map[string]bool, len(in.Unread))
	for _, p := range in.Unread {
		unread[p] = true
	}
	held := make(map[string]string, len(in.Files))
	for raw, content := range in.Files {
		p, err := contracts.ValidateMemoryPath(raw)
		if err != nil {
			out.Skipped++
			continue
		}
		if validateMemoryContent(content) != nil {
			unread[p] = true
			continue
		}
		held[p] = content
	}
	out.Skipped += len(unread)

	err = withTx(ctx, s.db, func(tx *sql.Tx) error {
		if err := lockActiveStoreTx(ctx, tx, groupID, storeID, false); err != nil {
			if errors.As(err, new(*ResourceNotFoundError)) || errors.As(err, new(*InvalidInputError)) {
				out.Base, out.Seq = in.Base, in.Seq
				return nil
			}
			return err
		}
		type row struct{ id, sha string }
		stored := make(map[string]row)
		rows, err := tx.QueryContext(ctx,
			`SELECT memory_id, path, content_sha256 FROM memories
			 WHERE group_id = ? AND memory_store_id = ? AND deleted_at IS NULL FOR UPDATE`,
			groupID, storeID,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var p string
			var r row
			if err := rows.Scan(&r.id, &p, &r.sha); err != nil {
				return err
			}
			stored[p] = r
		}
		if err := rows.Err(); err != nil {
			return err
		}

		// What this session has written since the sandbox made its record, "" for a deletion: the
		// answer to an earlier sync that never arrived. The record is brought up to date with it,
		// or the session's own change would look like another writer's.
		own := make(map[string]string)
		versions, err := tx.QueryContext(ctx,
			`SELECT path, COALESCE(content_sha256, '') FROM memory_versions
			 WHERE group_id = ? AND memory_store_id = ? AND seq > ? AND created_by_json = ? AND path IS NOT NULL ORDER BY seq`,
			groupID, storeID, in.Seq, actor,
		)
		if err != nil {
			return err
		}
		defer versions.Close()
		for versions.Next() {
			var p, sha string
			if err := versions.Scan(&p, &sha); err != nil {
				return err
			}
			own[p] = sha
		}
		if err := versions.Err(); err != nil {
			return err
		}
		isUnread := func(p string) bool {
			for ; p != "/" && p != "."; p = path.Dir(p) {
				if unread[p] {
					return true
				}
			}
			return false
		}

		// Decide each path first; the store's rows change only below.
		seen := make(map[string]bool, len(stored))
		var pull, remove, drop, put []string
		decide := func(p string) {
			if seen[p] {
				return
			}
			seen[p] = true
			base, agreed := in.Base[p]
			if isUnread(p) {
				if agreed {
					out.Base[p] = base
				}
				return
			}
			content, here := held[p]
			r, there := stored[p]
			sha := ""
			if here {
				sha = sha256Hex(content)
			}
			// A file that is still as recorded is left as the store has it: the write may have come
			// from an earlier sandbox of the session.
			if last, wrote := own[p]; wrote && (sha != base || last == "") {
				base, agreed = last, last != ""
			}
			switch {
			case here && there && sha == r.sha:
				out.Base[p] = sha
			case there && r.sha != base:
				pull = append(pull, p)
				if agreed {
					out.Base[p] = base
				}
				if sha != base {
					out.Conflicts++
				}
			case here && sha != base:
				put = append(put, p)
			case here:
				remove = append(remove, p)
				out.Base[p] = base
			case there:
				drop = append(drop, p)
			}
		}
		for p := range stored {
			decide(p)
		}
		for p := range held {
			decide(p)
		}
		for p := range unread {
			decide(p)
		}
		sort.Strings(pull)
		sort.Strings(remove)
		sort.Strings(drop)
		sort.Strings(put)

		addVersion := func(verID, memID, op, p string, content, size, sha any) error {
			_, err := tx.ExecContext(ctx,
				`INSERT INTO memory_versions
				 (memory_version_id, memory_id, memory_store_id, group_id, operation, path, content, content_size_bytes, content_sha256, created_by_json, created_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				verID, memID, storeID, groupID, op, p, content, size, sha, actor, now,
			)
			return err
		}
		// Deletions go first, so that a file can take the place of a directory.
		for _, p := range drop {
			id := stored[p].id
			if _, err := tx.ExecContext(ctx,
				`UPDATE memories SET deleted_at = ?, active_guard = ?, updated_at = ?
				 WHERE group_id = ? AND memory_store_id = ? AND memory_id = ?`,
				now, id, now, groupID, storeID, id,
			); err != nil {
				return err
			}
			if err := addVersion(newRandomID("memver"), id, "deleted", p, nil, nil, nil); err != nil {
				return err
			}
			delete(stored, p)
		}
	put:
		for _, p := range put {
			content, size := held[p], int64(len(held[p]))
			sha, verID := sha256Hex(content), newRandomID("memver")
			if r, there := stored[p]; there {
				if _, err := tx.ExecContext(ctx,
					`UPDATE memories
					 SET content = ?, content_size_bytes = ?, content_sha256 = ?, current_version_id = ?, updated_at = ?
					 WHERE group_id = ? AND memory_store_id = ? AND memory_id = ?`,
					content, size, sha, verID, now, groupID, storeID, r.id,
				); err != nil {
					return err
				}
				if err := addVersion(verID, r.id, "modified", p, content, size, sha); err != nil {
					return err
				}
				out.Base[p] = sha
				continue
			}
			for other := range stored {
				if memoryPathsOverlap(p, other) {
					out.Skipped++
					continue put
				}
			}
			memID := newRandomID("mem")
			if _, err := tx.ExecContext(ctx,
				`INSERT INTO memories
				 (memory_id, memory_store_id, group_id, path, path_sha256, content, content_size_bytes, content_sha256, current_version_id, active_guard, created_at, updated_at)
				 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?)`,
				memID, storeID, groupID, p, sha256Hex(p), content, size, sha, verID, now, now,
			); err != nil {
				return err
			}
			if err := addVersion(verID, memID, "created", p, content, size, sha); err != nil {
				return err
			}
			stored[p] = row{id: memID, sha: sha}
			out.Base[p] = sha
		}
		// The sandbox too deletes first.
		for _, p := range remove {
			out.Changes = append(out.Changes, contracts.MemoryChange{Path: p, Was: sha256Hex(held[p])})
		}
		room := memoryPullMaxBytes
		for _, p := range pull {
			if out.More = room <= 0; out.More {
				break
			}
			c := contracts.MemoryChange{Path: p, SHA256: stored[p].sha}
			if content, here := held[p]; here {
				c.Was = sha256Hex(content)
			}
			if err := tx.QueryRowContext(ctx,
				`SELECT content FROM memories WHERE group_id = ? AND memory_store_id = ? AND memory_id = ?`,
				groupID, storeID, stored[p].id,
			).Scan(&c.Content); err != nil {
				return err
			}
			wire, err := json.Marshal(c.Content)
			if err != nil {
				return err
			}
			room -= len(wire)
			out.Changes = append(out.Changes, c)
		}
		if err := tx.QueryRowContext(ctx, memoryStoreSeqSQL, groupID, storeID).Scan(&out.Seq); err != nil {
			return err
		}
		return nil
	})
	return out, err
}
