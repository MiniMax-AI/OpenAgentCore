package dispatcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

type fileSandboxSnapshot struct {
	Rows []SandboxRow `json:"rows"`
}

// FileSandboxTable persists the Dispatcher's `sandboxes` desired-state table as an atomic
// local JSON file for decoupled Modes B/C/D where the Dispatcher has no direct MySQL access.
type FileSandboxTable struct {
	mu    sync.Mutex
	path  string
	clock func() int64
	rows  map[string]SandboxRow // sandbox_id -> row
}

func NewFileSandboxTable(path string, clock func() int64) (*FileSandboxTable, error) {
	if path == "" {
		return nil, fmt.Errorf("file sandbox table path is required")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("create sandbox state dir: %w", err)
	}
	ft := &FileSandboxTable{
		path:  path,
		clock: clock,
		rows:  make(map[string]SandboxRow),
	}
	if data, err := os.ReadFile(path); err == nil && len(data) > 0 {
		var snap fileSandboxSnapshot
		if uErr := json.Unmarshal(data, &snap); uErr != nil {
			return nil, fmt.Errorf("decode sandbox state file %s: %w", path, uErr)
		}
		for _, r := range snap.Rows {
			if r.SandboxID != "" {
				ft.rows[r.SandboxID] = r
			}
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read sandbox state file %s: %w", path, err)
	}
	return ft, nil
}

func (f *FileSandboxTable) nowMs() int64 {
	if f.clock != nil {
		return f.clock()
	}
	return time.Now().UnixMilli()
}

func cloneSandboxRow(r SandboxRow) SandboxRow {
	if r.VolumeDeletedAt != nil {
		v := *r.VolumeDeletedAt
		r.VolumeDeletedAt = &v
	}
	return r
}

func (f *FileSandboxTable) flushLocked() error {
	list := make([]SandboxRow, 0, len(f.rows))
	for _, r := range f.rows {
		list = append(list, cloneSandboxRow(r))
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].SessionID != list[j].SessionID {
			return list[i].SessionID < list[j].SessionID
		}
		if list[i].Generation != list[j].Generation {
			return list[i].Generation < list[j].Generation
		}
		return list[i].SandboxID < list[j].SandboxID
	})
	raw, err := json.MarshalIndent(fileSandboxSnapshot{Rows: list}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(f.path), ".sandboxes.*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}
	if err := os.Chmod(tmpPath, 0o600); err != nil {
		cleanup()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, f.path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if df, dErr := os.Open(filepath.Dir(f.path)); dErr == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}

func (f *FileSandboxTable) UpsertCreating(
	_ context.Context,
	groupID, sessionID string,
	generation int64,
	provider, volumeRef, envBuildID string,
) (SandboxRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.nowMs()
	for id, cur := range f.rows {
		if cur.SessionID == sessionID && cur.Generation == generation {
			prev := cur
			cur.Attempt++
			cur.Provider = provider
			cur.ProviderInstanceRef = ""
			cur.VolumeRef = volumeRef
			cur.EnvironmentBuildID = envBuildID
			cur.State = "creating"
			cur.StateDetail = ""
			cur.UpdatedAt = now
			f.rows[id] = cur
			if err := f.flushLocked(); err != nil {
				f.rows[id] = prev
				return SandboxRow{}, err
			}
			return cloneSandboxRow(cur), nil
		}
	}
	row := SandboxRow{
		SandboxID:          newSandboxID(),
		GroupID:            groupID,
		SessionID:          sessionID,
		Generation:         generation,
		Attempt:            1,
		Provider:           provider,
		VolumeRef:          volumeRef,
		EnvironmentBuildID: envBuildID,
		State:              "creating",
		CreatedAt:          now,
		UpdatedAt:          now,
	}
	f.rows[row.SandboxID] = row
	if err := f.flushLocked(); err != nil {
		delete(f.rows, row.SandboxID)
		return SandboxRow{}, err
	}
	return cloneSandboxRow(row), nil
}

func (f *FileSandboxTable) MarkRunning(_ context.Context, sandboxID, instanceRef string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.rows[sandboxID]
	if !ok {
		return nil
	}
	prev := cur
	cur.ProviderInstanceRef = instanceRef
	cur.State = "running"
	cur.StateDetail = ""
	cur.UpdatedAt = f.nowMs()
	f.rows[sandboxID] = cur
	if err := f.flushLocked(); err != nil {
		f.rows[sandboxID] = prev
		return err
	}
	return nil
}

func (f *FileSandboxTable) MarkState(_ context.Context, sandboxID, state, detail string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	cur, ok := f.rows[sandboxID]
	if !ok {
		return nil
	}
	prev := cur
	now := f.nowMs()
	cur.State = state
	cur.StateDetail = detail
	if state == "stopped" {
		cur.IdleSince = now
	}
	cur.UpdatedAt = now
	f.rows[sandboxID] = cur
	if err := f.flushLocked(); err != nil {
		f.rows[sandboxID] = prev
		return err
	}
	return nil
}

func (f *FileSandboxTable) MarkVolumeDeleted(_ context.Context, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	now := f.nowMs()
	prev := make(map[string]SandboxRow)
	for id, cur := range f.rows {
		if cur.SessionID == sessionID {
			prev[id] = cloneSandboxRow(cur)
			cur.State = "deleted"
			if cur.VolumeDeletedAt == nil {
				v := now
				cur.VolumeDeletedAt = &v
			}
			cur.UpdatedAt = now
			f.rows[id] = cur
		}
	}
	if len(prev) == 0 {
		return nil
	}
	if err := f.flushLocked(); err != nil {
		for id, old := range prev {
			f.rows[id] = old
		}
		return err
	}
	return nil
}

func (f *FileSandboxTable) HasPriorGeneration(_ context.Context, sessionID string, generation int64) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, cur := range f.rows {
		if cur.SessionID == sessionID && cur.Generation < generation {
			return true, nil
		}
	}
	return false, nil
}

func (f *FileSandboxTable) ListNonDeleted(_ context.Context) ([]SandboxRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []SandboxRow
	for _, cur := range f.rows {
		if cur.VolumeDeletedAt == nil && cur.State != "deleted" {
			out = append(out, cloneSandboxRow(cur))
		}
	}
	return out, nil
}

func (f *FileSandboxTable) ListBySession(_ context.Context, sessionID string) ([]SandboxRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []SandboxRow
	for _, cur := range f.rows {
		if cur.SessionID == sessionID {
			out = append(out, cloneSandboxRow(cur))
		}
	}
	return out, nil
}
