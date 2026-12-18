// Package runner implements the RunQueue polling loop, thread-lease renewal,
// non-resumable harness pre-drive recovery/folding, and bounded graceful shutdown.
package runner

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

func customTimeoutResult(name string) contracts.RawJSON {
	b, _ := json.Marshal(struct {
		Type    string `json:"type"`
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}{
		Type: "tool_result",
		Content: []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}{{Type: "text", Text: "Tool call timed out: " + name}},
		IsError: true,
	})
	return contracts.RawJSON(b)
}

func sameRequiresAction(ev *contracts.StoredEvent, eventIDs []string) bool {
	if ev == nil || ev.Type != "session.status_idle" {
		return false
	}
	var b struct {
		InPlace    bool `json:"in_place"`
		StopReason struct {
			Type     string   `json:"type"`
			EventIDs []string `json:"event_ids"`
		} `json:"stop_reason"`
	}
	if json.Unmarshal(ev.Body, &b) != nil || b.InPlace || b.StopReason.Type != "requires_action" {
		return false
	}
	return slices.Equal(b.StopReason.EventIDs, eventIDs)
}

// PrepareNonResumableDrive reconciles context/log tool-call state before invoking drive
// on harnesses where SupportsResumeByCallID == false. Returns skipDrive=true when the
// thread settled on user.interrupt or is still legitimately paused waiting on tool
// confirmation or an unexpired timer/sandbox deadline (transitioning/updating via log
// status events so RebuildHead always matches Head without busy-spinning).
func PrepareNonResumableDrive(
	ctx context.Context,
	es *store.EventStore,
	doorbell contracts.Doorbell,
	ref contracts.ThreadRef,
	ownership contracts.Ownership,
) (bool, error) {
	var skipDrive bool
	var rings []contracts.Ring

	err := es.WithLockedTx(ctx, func(_ *sql.Tx, lockThread func(contracts.ThreadRef) (*store.EventTx, error)) error {
		etx, err := lockThread(ref)
		if err != nil {
			return err
		}
		if ref.ThreadID != contracts.MainThreadID {
			if _, err := lockThread(contracts.ThreadRef{SessionID: ref.SessionID, ThreadID: contracts.MainThreadID}); err != nil {
				var tnf *store.ThreadNotFoundError
				if !errors.As(err, &tnf) {
					return err
				}
			}
		}
		ok, err := store.VerifyThreadLease(ctx, etx, ref, ownership)
		if err != nil {
			return err
		}
		if !ok {
			return &store.OwnershipLostError{Ref: ref}
		}

		head := etx.Current()
		if head.ArchivedAt != nil || head.DeletedAt != nil {
			skipDrive = true
			return nil
		}

		ctxHead, err := store.ReadContext(ctx, etx, ref)
		if err != nil {
			return err
		}
		rawRecs := make([]contracts.RawJSON, len(ctxHead.Records))
		for i := range ctxHead.Records {
			rawRecs[i] = ctxHead.Records[i].Record
		}
		pendingP := store.PendingToolCalls(rawRecs)
		pendingByID := make(map[string]store.PendingCall, len(pendingP))
		for _, pc := range pendingP {
			pendingByID[pc.ID] = pc
		}

		states, err := store.ToolCallStates(ctx, etx, ref, head.SettledSeq)
		if err != nil {
			return err
		}
		stateByID := make(map[string]store.ToolCallState, len(states))
		deniedSet := make(map[string]string)
		nameByID := make(map[string]string)
		tOpen := make([]string, 0)
		for _, st := range states {
			id, name, evalPerm, _ := store.ParseToolUseBody(st.Use.Body)
			if id == "" {
				continue
			}
			stateByID[id] = st
			nameByID[id] = name
			isDenied := evalPerm == "deny"
			if !isDenied && st.Confirmation != nil {
				var cb struct {
					Result string `json:"result"`
				}
				if json.Unmarshal(st.Confirmation.Body, &cb) == nil && cb.Result == "deny" {
					isDenied = true
				}
			}
			if isDenied {
				deniedSet[id] = name
				continue
			}
			if st.Result == nil {
				tOpen = append(tOpen, id)
			}
		}

		var appended []contracts.StoredEvent
		appendHead := func(evs []contracts.NewEvent) ([]contracts.StoredEvent, error) {
			out, err := store.AppendAndAdvanceTx(ctx, etx, evs)
			if err != nil {
				return nil, err
			}
			appended = append(appended, out...)
			return out, nil
		}

		nowMs, err := etx.Now(ctx)
		if err != nil {
			return err
		}
		held, err := etx.SandboxHeld(ctx, ref.SessionID, nowMs)
		if err != nil {
			return err
		}

		// Clause (1): If an unresolved user.interrupt arrived after max(SettledSeq, Context.Revision),
		// atomically settle the turn with end_turn and skip driving.
		afterInt := max(head.SettledSeq, ctxHead.Revision)
		interrupts, err := etx.Read(ctx, ref, contracts.EventQuery{
			Types:    []string{"user.interrupt"},
			AfterSeq: afterInt,
			Order:    "desc",
		})
		if err != nil {
			return err
		}
		if len(interrupts) > 0 {
			if _, err := store.SettleThreadTerminalTx(ctx, etx, appendHead, ref, contracts.SettleThreadTerminalOptions{
				WriteInterrupt: false,
				StopReason:     contracts.RawJSON(`{"type":"end_turn"}`),
			}); err != nil {
				return err
			}
			skipDrive = true
		} else if head.Status != contracts.ThreadStatusRunning {
			// Clause (2): Paused (yielded or idle/requires_action) thread with open calls in P U T.
			if len(pendingP) > 0 || len(tOpen) > 0 {
				var yieldWakeAt *int64
				if head.Status == contracts.ThreadStatusYielded {
					lim1 := 1
					yRows, err := etx.Read(ctx, ref, contracts.EventQuery{
						Types:    []string{"session.status_yielded"},
						AfterSeq: head.SettledSeq,
						Order:    "desc",
						Limit:    &lim1,
					})
					if err != nil {
						return err
					}
					if len(yRows) > 0 {
						var yb struct {
							WakeAt *int64 `json:"wake_at"`
						}
						if json.Unmarshal(yRows[0].Body, &yb) == nil && yb.WakeAt != nil {
							v := *yb.WakeAt
							yieldWakeAt = &v
						}
					}
				}
				yieldTimerDue := head.Status == contracts.ThreadStatusYielded && yieldWakeAt != nil && nowMs >= *yieldWakeAt

				seen := make(map[string]bool, len(pendingP)+len(tOpen))
				allIDs := make([]string, 0, len(pendingP)+len(tOpen))
				for _, pc := range pendingP {
					if !seen[pc.ID] {
						seen[pc.ID] = true
						allIDs = append(allIDs, pc.ID)
					}
				}
				for _, id := range tOpen {
					if !seen[id] {
						seen[id] = true
						allIDs = append(allIDs, id)
					}
				}

				hasWaitingSandboxOrTimer := false
				var minWakeAt *int64
				bumpMin := func(ts int64) {
					if minWakeAt == nil || ts < *minWakeAt {
						v := ts
						minWakeAt = &v
					}
				}
				hasWaitingAction := false
				var actionEventIDs []string

				for _, id := range allIDs {
					if _, denied := deniedSet[id]; denied {
						continue
					}
					resEv, err := etx.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolResult(id))
					if err != nil {
						return err
					}
					if resEv != nil {
						continue
					}

					pc, inP := pendingByID[id]
					name := nameByID[id]
					if name == "" && inP {
						name = pc.Name
					}

					st, hasUse := stateByID[id]
					if !hasUse && inP {
						args := pc.Arguments
						if len(args) == 0 {
							args = contracts.RawJSON(`{}`)
						}
						tuBody, _ := json.Marshal(struct {
							ToolUseID string            `json:"tool_use_id"`
							Name      string            `json:"name"`
							Input     contracts.RawJSON `json:"input"`
						}{ToolUseID: id, Name: name, Input: args})
						created, err := appendHead([]contracts.NewEvent{{
							Type:      "agent.tool_use",
							DedupeKey: contracts.DedupeToolUse(id),
							ToolUseID: id,
							Body:      contracts.RawJSON(tuBody),
						}})
						if err != nil {
							return err
						}
						if len(created) > 0 {
							st.Use = created[0]
							stateByID[id] = st
							hasUse = true
						} else if fetched, err := etx.ByDedupe(ctx, ref.SessionID, contracts.DedupeToolUse(id)); err == nil && fetched != nil {
							st.Use = *fetched
							stateByID[id] = st
							hasUse = true
						}
					}
					if !hasUse {
						continue
					}

					tw := store.ToToolWait(st.Use, st.Confirmation, st.Delivered, held, nil, nowMs)
					if !tw.Released {
						hasWaitingAction = true
						actionEventIDs = append(actionEventIDs, id)
						continue
					}
					if tw.Sandbox {
						if tw.RemainingMs <= 0 {
							if _, err := store.InsertToolResultTx(ctx, etx, appendHead, id, store.SandboxTimeoutResult(name, id, tw.TimeoutMs)); err != nil {
								return err
							}
						} else {
							hasWaitingSandboxOrTimer = true
							bumpMin(nowMs + tw.RemainingMs)
						}
						continue
					}
					if yieldTimerDue {
						if _, err := store.InsertToolResultTx(ctx, etx, appendHead, id, customTimeoutResult(name)); err != nil {
							return err
						}
					} else if head.Status == contracts.ThreadStatusYielded && yieldWakeAt != nil && *yieldWakeAt > nowMs {
						hasWaitingSandboxOrTimer = true
						bumpMin(*yieldWakeAt)
					} else {
						hasWaitingAction = true
						actionEventIDs = append(actionEventIDs, id)
					}
				}

				if hasWaitingSandboxOrTimer {
					cur := etx.Current()
					if cur.Status != contracts.ThreadStatusYielded || cur.WakeAt == nil || *cur.WakeAt != *minWakeAt {
						if _, err := appendHead([]contracts.NewEvent{{
							Type: "session.status_yielded",
							Body: contracts.RawJSON(fmt.Sprintf(`{"wake_at":%d}`, *minWakeAt)),
						}}); err != nil {
							return err
						}
					}
					skipDrive = true
				} else if hasWaitingAction {
					cur := etx.Current()
					lastOwn, err := store.LastOwnEvent(ctx, etx, ref)
					if err != nil {
						return err
					}
					if cur.Status != contracts.ThreadStatusIdle || cur.WakeAt != nil || !sameRequiresAction(lastOwn, actionEventIDs) {
						idleBody, _ := json.Marshal(struct {
							StopReason struct {
								Type     string   `json:"type"`
								EventIDs []string `json:"event_ids"`
							} `json:"stop_reason"`
						}{
							StopReason: struct {
								Type     string   `json:"type"`
								EventIDs []string `json:"event_ids"`
							}{Type: "requires_action", EventIDs: actionEventIDs},
						})
						if _, err := appendHead([]contracts.NewEvent{{
							Type: "session.status_idle",
							Body: contracts.RawJSON(idleBody),
						}}); err != nil {
							return err
						}
					}
					skipDrive = true
				} else if len(pendingP) > 0 {
					if err := store.FoldPendingToolResultsTx(ctx, etx, appendHead, ref, pendingP, deniedSet, nameByID); err != nil {
						return err
					}
				}
			}
		} else if head.Status == contracts.ThreadStatusRunning {
			// Clause (3): Previous driver crashed mid-turn while running; cancel open calls and fold P.
			if len(pendingP) > 0 || len(tOpen) > 0 {
				if err := cancelOpenAndFoldTx(ctx, etx, appendHead, ref, pendingP, tOpen, deniedSet, nameByID); err != nil {
					return err
				}
			}
		}

		if len(appended) > 0 {
			rings = append(rings, ringFromStored(etx.Current(), appended))
			if ref.ThreadID != contracts.MainThreadID {
				mainTx, feedAppended, err := store.WriteThreadFeedTx(ctx, etx, appended)
				if err != nil {
					return err
				}
				if mainTx != nil && len(feedAppended) > 0 {
					rings = append(rings, ringFromStored(mainTx.Current(), feedAppended))
				}
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	if doorbell != nil {
		for _, r := range rings {
			_ = doorbell.Notify(ctx, r)
		}
	}
	return skipDrive, nil
}

func cancelOpenAndFoldTx(
	ctx context.Context,
	etx *store.EventTx,
	appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error),
	ref contracts.ThreadRef,
	pendingP []store.PendingCall,
	tOpen []string,
	deniedSet map[string]string,
	nameByID map[string]string,
) error {
	cancelWritten := make(map[string]bool)
	for _, pc := range pendingP {
		if _, denied := deniedSet[pc.ID]; denied {
			continue
		}
		name := pc.Name
		if name == "" {
			name = nameByID[pc.ID]
		}
		nameByID[pc.ID] = name
		if _, err := store.InsertToolResultTx(ctx, etx, appendHead, pc.ID, store.CancelledResult(name)); err != nil {
			return err
		}
		cancelWritten[pc.ID] = true
	}
	for _, id := range tOpen {
		if cancelWritten[id] {
			continue
		}
		if _, err := store.InsertToolResultTx(ctx, etx, appendHead, id, store.CancelledResult(nameByID[id])); err != nil {
			return err
		}
	}
	return store.FoldPendingToolResultsTx(ctx, etx, appendHead, ref, pendingP, deniedSet, nameByID)
}

func ringFromStored(head contracts.ThreadHead, appended []contracts.StoredEvent) contracts.Ring {
	types := make([]string, 0, len(appended))
	for _, ev := range appended {
		types = append(types, ev.Type)
	}
	return contracts.Ring{
		SessionID:      head.SessionID,
		ThreadID:       head.ThreadID,
		Seq:            head.LastSeq,
		Types:          types,
		WakeAt:         head.WakeAt,
		SandboxPending: head.SandboxPending,
	}
}
