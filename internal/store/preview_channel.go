package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

var ValidDeltaTypes = []string{"agent.message", "agent.thinking"}

func ParseEventDeltas(values []string) ([]string, error) {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, v := range values {
		if !slices.Contains(ValidDeltaTypes, v) {
			return nil, &InvalidInputError{Message: fmt.Sprintf("event_deltas: unsupported type %s.", v)}
		}
		if _, ok := seen[v]; !ok {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out, nil
}

func PreviewKey(ref contracts.ThreadRef) string {
	if ref.ThreadID == contracts.MainThreadID {
		return ref.SessionID
	}
	return ref.SessionID + ":" + ref.ThreadID
}

// MemoryPreviewChannel implements contracts.PreviewChannel matching log/preview.js semantics
// (in-progress message replay without cursor, last finished retention for active cursors,
// blocking wait with WaitMs, and cancellation returning empty entries).
type MemoryPreviewChannel struct {
	mu       sync.Mutex
	sessions map[string]*previewSession
}

type previewSession struct {
	last     int64
	entries  []storedPreview
	finished []storedPreview
	waiters  map[chan struct{}]struct{}
}

type storedPreview struct {
	id      int64
	preview contracts.RawJSON
}

var _ contracts.PreviewChannel = (*MemoryPreviewChannel)(nil)

func NewMemoryPreviewChannel() *MemoryPreviewChannel {
	return &MemoryPreviewChannel{
		sessions: make(map[string]*previewSession),
	}
}

func (c *MemoryPreviewChannel) sessionLocked(sessionID string) *previewSession {
	s, ok := c.sessions[sessionID]
	if !ok {
		s = &previewSession{
			waiters: make(map[chan struct{}]struct{}),
		}
		c.sessions[sessionID] = s
	}
	return s
}

func (c *MemoryPreviewChannel) Append(_ context.Context, sessionID string, previews []contracts.RawJSON) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.sessionLocked(sessionID)

	for _, raw := range previews {
		copied := slices.Clone(raw)
		var hdr struct {
			Type string `json:"type"`
		}
		_ = json.Unmarshal(copied, &hdr)
		s.last++
		entry := storedPreview{id: s.last, preview: contracts.RawJSON(copied)}
		switch hdr.Type {
		case "start":
			if len(s.entries) > 0 {
				s.finished = slices.Clone(s.entries)
			}
			s.entries = []storedPreview{entry}
		case "done":
			s.finished = append(slices.Clone(s.entries), entry)
			s.entries = nil
		default:
			s.entries = append(s.entries, entry)
		}
	}
	for ch := range s.waiters {
		close(ch)
		delete(s.waiters, ch)
	}
	return nil
}

func (c *MemoryPreviewChannel) Read(ctx context.Context, sessionID string, opts contracts.PreviewReadOptions) (*contracts.PreviewRead, error) {
	if opts.After == "" {
		c.mu.Lock()
		s := c.sessionLocked(sessionID)
		out := make([]contracts.PreviewEntry, len(s.entries))
		for i, e := range s.entries {
			out[i] = contracts.PreviewEntry{
				ID:      strconv.FormatInt(e.id, 10),
				Preview: contracts.RawJSON(slices.Clone(e.preview)),
			}
		}
		cursor := strconv.FormatInt(s.last, 10)
		c.mu.Unlock()
		return &contracts.PreviewRead{Entries: out, Cursor: cursor}, nil
	}

	afterID, err := strconv.ParseInt(opts.After, 10, 64)
	if err != nil {
		return nil, &InvalidCursorError{Message: fmt.Sprintf("invalid preview cursor: %q", opts.After)}
	}

	takeLocked := func(s *previewSession) *contracts.PreviewRead {
		combined := make([]storedPreview, 0, len(s.finished)+len(s.entries))
		combined = append(combined, s.finished...)
		combined = append(combined, s.entries...)
		var out []contracts.PreviewEntry
		var lastID int64
		for _, e := range combined {
			if e.id > afterID {
				out = append(out, contracts.PreviewEntry{
					ID:      strconv.FormatInt(e.id, 10),
					Preview: contracts.RawJSON(slices.Clone(e.preview)),
				})
				lastID = e.id
			}
		}
		if len(out) == 0 {
			return nil
		}
		return &contracts.PreviewRead{
			Entries: out,
			Cursor:  strconv.FormatInt(lastID, 10),
		}
	}

	c.mu.Lock()
	s := c.sessionLocked(sessionID)
	if hit := takeLocked(s); hit != nil {
		c.mu.Unlock()
		return hit, nil
	}
	if opts.WaitMs <= 0 || ctx.Err() != nil {
		c.mu.Unlock()
		return &contracts.PreviewRead{Entries: []contracts.PreviewEntry{}, Cursor: opts.After}, nil
	}
	ch := make(chan struct{})
	s.waiters[ch] = struct{}{}
	c.mu.Unlock()

	timer := time.NewTimer(time.Duration(opts.WaitMs) * time.Millisecond)
	defer timer.Stop()

	select {
	case <-ch:
	case <-timer.C:
	case <-ctx.Done():
	}

	c.mu.Lock()
	delete(s.waiters, ch)
	hit := takeLocked(s)
	c.mu.Unlock()
	if hit != nil {
		return hit, nil
	}
	return &contracts.PreviewRead{Entries: []contracts.PreviewEntry{}, Cursor: opts.After}, nil
}

// PreviewToCMA projects a raw preview frame to external SSE event payloads.
func PreviewToCMA(raw contracts.RawJSON, dialect contracts.Dialect, eventDeltas []string) []map[string]any {
	var p struct {
		Type  string `json:"type"`
		MsgID string `json:"msg_id"`
		Index int    `json:"index"`
		Delta string `json:"delta"`
	}
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil
	}
	wantsMsg := slices.Contains(eventDeltas, "agent.message")
	wantsThinking := slices.Contains(eventDeltas, "agent.thinking")
	msgEventID := p.MsgID + ":message"
	thinkingEventID := fmt.Sprintf("%s:thinking:%d", p.MsgID, p.Index)

	switch p.Type {
	case "text_start":
		if wantsMsg && p.Index == 0 {
			return []map[string]any{{
				"type":  "event_start",
				"event": map[string]any{"type": "agent.message", "id": msgEventID},
			}}
		}
	case "text_delta":
		if wantsMsg {
			return []map[string]any{{
				"type":     "event_delta",
				"event_id": msgEventID,
				"delta": map[string]any{
					"type":  "content_delta",
					"index": p.Index,
					"content": map[string]any{
						"type": "text",
						"text": p.Delta,
					},
				},
			}}
		}
	case "thinking_start":
		if wantsThinking {
			return []map[string]any{{
				"type":  "event_start",
				"event": map[string]any{"type": "agent.thinking", "id": thinkingEventID},
			}}
		}
	case "thinking_delta":
		if wantsThinking && dialect == contracts.DialectMA {
			return []map[string]any{{
				"type":     "event_delta",
				"event_id": thinkingEventID,
				"delta": map[string]any{
					"type":     "thinking_delta",
					"thinking": p.Delta,
				},
			}}
		}
	}
	return nil
}
