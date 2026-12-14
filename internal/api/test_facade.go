package api

import (
	"context"
	"encoding/json"
	"crypto/rand"
	"encoding/hex"
	"sync"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// TestFacade mounts test-only conformance methods (putSkill, putAgent, bindSessionAgent,
// forced test.claim) on RPCServer. Production binaries keep RPCServer.TestFacade == nil.
type TestFacade struct {
	GroupID string

	mu      sync.Mutex
	touched map[contracts.ThreadRef]struct{}
}

func NewTestFacade(groupID string) *TestFacade {
	if groupID == "" {
		groupID = "default"
	}
	return &TestFacade{
		GroupID: groupID,
		touched: make(map[contracts.ThreadRef]struct{}),
	}
}

func (f *TestFacade) RecordThread(ref contracts.ThreadRef) {
	f.mu.Lock()
	f.touched[ref] = struct{}{}
	f.mu.Unlock()
}

func (f *TestFacade) DrainTouchedThreads() []contracts.ThreadRef {
	f.mu.Lock()
	out := make([]contracts.ThreadRef, 0, len(f.touched))
	for ref := range f.touched {
		out = append(out, ref)
	}
	f.touched = make(map[contracts.ThreadRef]struct{})
	f.mu.Unlock()
	return out
}

func (f *TestFacade) Dispatch(ctx context.Context, s *RPCServer, method string, params []json.RawMessage) (bool, any, error) {
	switch method {
	case "test.claim":
		ref, err := decodeArg[contracts.ThreadRef](params, 0, true)
		if err != nil {
			return true, nil, err
		}
		owner, _ := decodeArg[string](params, 1, false)
		if owner == "" {
			owner = "conformance-runner"
		}
		leaseMs, _ := decodeArg[int64](params, 2, false)
		if leaseMs <= 0 {
			leaseMs = 60_000
		}
		claim, err := s.RunQueue.ClaimThread(ctx, ref, owner, leaseMs)
		if err != nil {
			return true, nil, err
		}
		f.RecordThread(ref)
		return true, contracts.Ownership{
			Kind:       contracts.OwnershipThread,
			Generation: claim.Epoch,
		}, nil

	case "skills.putSkill":
		rec, err := decodeArg[contracts.SkillRecord](params, 0, true)
		if err != nil {
			return true, nil, err
		}
		return true, nil, s.Skills.PutSkill(ctx, f.GroupID, rec)

	case "agents.putAgent":
		raw := rawArg(params, 0)
		var meta struct {
			ID      string `json:"id"`
			Version int64  `json:"version"`
		}
		_ = json.Unmarshal(raw, &meta)
		return true, nil, s.Agents.PutAgent(ctx, f.GroupID, meta.ID, meta.Version, raw)

	case "agents.bindSessionAgent":
		sid, err := decodeArg[string](params, 0, true)
		if err != nil {
			return true, nil, err
		}
		ref, err := decodeArg[contracts.AgentRef](params, 1, true)
		if err != nil {
			return true, nil, err
		}
		body, err := s.Agents.BindSessionAgent(ctx, f.GroupID, sid, ref)
		if err != nil || len(body) == 0 {
			return true, nil, err
		}
		return true, json.RawMessage(body), nil

	case "test.newGroup":
		var b [6]byte
		_, _ = rand.Read(b[:])
		f.mu.Lock()
		f.GroupID = "conf_grp_" + hex.EncodeToString(b[:])
		gid := f.GroupID
		f.mu.Unlock()
		return true, map[string]any{"groupId": gid}, nil

	case "test.drainThreads":
		return true, f.DrainTouchedThreads(), nil

	case "test.verifyHeads":
		refs := f.DrainTouchedThreads()
		for _, ref := range refs {
			live, err := s.Events.Head(ctx, ref)
			if err != nil {
				return true, nil, err
			}
			if live == nil {
				continue
			}
			rebuilt, err := store.RebuildHead(ctx, s.Events, ref)
			if err != nil {
				return true, nil, err
			}
			if rebuilt.LastSeq != live.LastSeq ||
				rebuilt.SettledSeq != live.SettledSeq ||
				rebuilt.ContextSeq != live.ContextSeq ||
				rebuilt.BaseSeq != live.BaseSeq ||
				rebuilt.Status != live.Status ||
				rebuilt.SandboxPending != live.SandboxPending ||
				!ptrInt64Eq(rebuilt.WakeAt, live.WakeAt) {
				return true, nil, &store.InvalidInputError{
					Message: "RebuildHead mismatch against live ThreadHead for " + ref.SessionID + "/" + ref.ThreadID,
				}
			}
		}
		return true, map[string]any{"checked": len(refs)}, nil

	default:
		return false, nil, nil
	}
}

func ptrInt64Eq(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func (f *TestFacade) CurrentGroup() string {
	f.mu.Lock()
	g := f.GroupID
	f.mu.Unlock()
	if g == "" {
		return "default"
	}
	return g
}
