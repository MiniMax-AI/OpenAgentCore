package dispatcher

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// MemorySyncer settles a sandbox's copy of a memory store with the store.
type MemorySyncer interface {
	SyncFromSession(ctx context.Context, in contracts.MemorySync) (contracts.MemorySyncResult, error)
}

// memoryCopy is a memory store mounted read-write in a live sandbox.
type memoryCopy struct {
	storeID, mountPath string
	reported           string // what was last reported about it, to report a lasting state once
}

//go:embed memory.js
var memoryScript string

func writableMemory(m contracts.SandboxMemoryMount) bool {
	return m.Access == "read_write" && strings.TrimSpace(m.MemoryStoreID) != "" && strings.TrimSpace(m.MountPath) != ""
}

// memoryRecord is what memory.js keeps beside a writable copy: the store it is a copy of, and what
// the two last agreed on. There it outlives the dispatcher and a paused sandbox.
type memoryRecord struct {
	Store string            `json:"store"`
	Seq   int64             `json:"seq"`
	Base  map[string]string `json:"base"`
}

// memoryRecordPatch writes the first record of a copy. That of a read-only copy names no store: if
// the store is attached read-write later, the copy has to start over.
func memoryRecordPatch(mountPath string, m contracts.SandboxMemoryMount) contracts.RootfsPatch {
	var rec memoryRecord
	writable := writableMemory(m)
	if writable {
		rec = memoryRecord{Store: m.MemoryStoreID, Seq: m.Seq, Base: make(map[string]string, len(m.Files))}
		for _, f := range m.Files {
			rec.Base[f.Path] = f.SHA256
		}
	}
	raw, _ := json.Marshal(rec)
	return contracts.RootfsPatch{
		Kind: contracts.PatchText, Path: path.Dir(mountPath) + "/." + path.Base(mountPath) + ".json",
		Content: string(raw), Mode: 0o644, Replace: true, NewOnly: writable,
	}
}

// SyncSessionMemories brings the memory stores a session has mounted read-write and the copies
// in its sandbox together.
func (d *Dispatcher) SyncSessionMemories(ctx context.Context, sessionID string) error {
	if d == nil || d.cfg.MemorySyncer == nil {
		return nil
	}
	d.mu.Lock()
	act := d.active[sessionID]
	if act == nil || act.instanceRef == "" || len(act.memories) == 0 {
		d.mu.Unlock()
		return nil
	}
	instRef, groupID, memories := act.instanceRef, act.groupID, act.memories
	d.mu.Unlock()

	act.syncMu.Lock()
	defer act.syncMu.Unlock()
	for _, m := range memories {
		if err := d.syncMemory(ctx, instRef, groupID, sessionID, m); err != nil {
			return fmt.Errorf("sync memory store %s: %w", m.storeID, err)
		}
	}
	return nil
}

func (d *Dispatcher) syncMemory(ctx context.Context, instRef, groupID, sessionID string, m *memoryCopy) error {
	for more := true; more; {
		var in contracts.MemorySync
		if err := d.runMemoryScript(ctx, instRef, m, nil, &in); err != nil {
			return err
		}
		// Set last: what the sandbox prints does not say whose store this is.
		in.GroupID, in.SessionID, in.StoreID = groupID, sessionID, m.storeID
		res, err := d.cfg.MemorySyncer.SyncFromSession(ctx, in)
		if err != nil {
			return err
		}
		var applied struct {
			Failed int `json:"failed"`
		}
		var left string
		if len(res.Changes) > 0 || !maps.Equal(res.Base, in.Base) {
			if err := d.runMemoryScript(ctx, instRef, m, &res, &applied); err != nil {
				// The store has what the session saved, so its work goes on; the next sync
				// brings the sandbox the rest.
				res.More, left = false, fmt.Sprintf("session %s: %v", sessionID, err)
			}
		}
		if res.Conflicts > 0 {
			d.reportErr(fmt.Errorf("session %s, memory store %s: %d files were also changed by another writer, whose version was kept", sessionID, m.storeID, res.Conflicts))
		}
		if left == "" && (res.Skipped > 0 || applied.Failed > 0) {
			left = fmt.Sprintf("session %s, memory store %s: %d files in the sandbox cannot be saved as memories, %d memories cannot be written there", sessionID, m.storeID, res.Skipped, applied.Failed)
		}
		if left != "" && left != m.reported {
			d.reportErr(fmt.Errorf("%s", left))
		}
		m.reported = left
		more = res.More && applied.Failed == 0
	}
	return nil
}

// runMemoryScript runs memory.js on a copy, with in as its input if there is any.
func (d *Dispatcher) runMemoryScript(ctx context.Context, instRef string, m *memoryCopy, in *contracts.MemorySyncResult, out any) error {
	var stdin []byte
	env := map[string]string{"OAC_MEMORY_MOUNT": m.mountPath, "OAC_MEMORY_STORE": m.storeID}
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		stdin, env["OAC_MEMORY_APPLY"] = raw, "1"
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var outBuf, errBuf bytes.Buffer
	h, err := d.provider.ExecStream(ctx, instRef, contracts.ExecStreamSpec{
		Cmd:       "node",
		Args:      []string{"-e", memoryScript},
		Env:       env,
		StdinData: stdin,
	}, &outBuf, &errBuf)
	if err != nil {
		return err
	}
	code, waitErr := h.Wait(ctx)
	_ = h.Close()
	if waitErr != nil { // the script may still be writing to the buffers
		return fmt.Errorf("memory script (%s): %w", m.mountPath, waitErr)
	}
	if code != 0 {
		return fmt.Errorf("memory script (%s) exited with %d: %s", m.mountPath, code, strings.TrimSpace(errBuf.String()))
	}
	return json.Unmarshal(outBuf.Bytes(), out)
}
