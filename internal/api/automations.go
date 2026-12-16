package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MiniMax-AI/OpenAgentCore/internal/automation"
	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
	"github.com/MiniMax-AI/OpenAgentCore/internal/policy"
	"github.com/MiniMax-AI/OpenAgentCore/internal/store"
)

// NewSessionInvoker returns ControlPlane's SessionInvokerPort implementation for Automation.
// It shares the exact Limits, Guards, Safety, and Idempotency enforcement used by public /v1/sessions.
func (cp *ControlPlane) NewSessionInvoker() automation.SessionInvokerPort {
	return &controlPlaneSessionInvoker{cp: cp}
}

type controlPlaneSessionInvoker struct {
	cp *ControlPlane
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func invokeErrorFromPolicy(perr *policy.PolicyError) *automation.InvokeError {
	if perr == nil {
		return nil
	}
	return &automation.InvokeError{
		StatusCode: perr.Status,
		Code:       string(perr.APIError.Error.Type),
		Message:    perr.APIError.Error.Message,
		Retryable:  perr.Status == http.StatusTooManyRequests || perr.Status >= 500,
	}
}

func invokeErrorFromStore(err error) *automation.InvokeError {
	if err == nil {
		return nil
	}
	status, env := store.ToAPIError(err)
	retryable := status == http.StatusTooManyRequests || status == http.StatusServiceUnavailable || status >= 500
	if status == http.StatusConflict && strings.Contains(strings.ToLower(env.Error.Message), "in progress") {
		retryable = true
	}
	return &automation.InvokeError{
		StatusCode: status,
		Code:       string(env.Error.Type),
		Message:    env.Error.Message,
		Retryable:  retryable,
	}
}

func (inv *controlPlaneSessionInvoker) CreateSession(ctx context.Context, principal contracts.AuthPrincipal, idempotencyKey string, paramsJSON contracts.RawJSON) (string, error) {
	cp := inv.cp
	if err := contracts.ValidateCreateSessionRequest(paramsJSON); err != nil {
		return "", invokeErrorFromStore(err)
	}

	const idemPath = "/v1/automations/_internal/sessions"
	idemClaimed := false
	idemToken := ""
	if cp.Idempotency != nil && idempotencyKey != "" {
		res, err := cp.Idempotency.Begin(ctx, principal.GroupID, http.MethodPost, idemPath, idempotencyKey, sha256HexBytes(paramsJSON))
		if err != nil {
			return "", invokeErrorFromStore(err)
		}
		if res.Replayed {
			var cached struct {
				ID string `json:"id"`
			}
			if json.Unmarshal(res.Body, &cached) == nil && cached.ID != "" {
				return cached.ID, nil
			}
		}
		idemClaimed = true
		idemToken = res.ClaimToken
	}
	completed := false
	defer func() {
		if idemClaimed && !completed && cp.Idempotency != nil {
			abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			_ = cp.Idempotency.AbortClaimed(abortCtx, principal.GroupID, http.MethodPost, idemPath, idempotencyKey, idemToken)
		}
	}()

	if perr := cp.Policy.EnforceSessionCreate(ctx, principal.GroupID, principalQuotaFromAttributes(&principal), principal.Attributes); perr != nil {
		return "", invokeErrorFromPolicy(perr)
	}

	var req struct {
		Agent           contracts.RawJSON `json:"agent"`
		EnvironmentID   string            `json:"environment_id"`
		ParentSessionID string            `json:"parent_session_id"`
		ModelAlias      string            `json:"model_alias"`
		Title           string            `json:"title"`
		Metadata        contracts.RawJSON `json:"metadata"`
		Resources       contracts.RawJSON `json:"resources"`
		Budget          contracts.RawJSON `json:"budget"`
		VaultIDs        []string          `json:"vault_ids"`
	}
	if err := json.Unmarshal(paramsJSON, &req); err != nil {
		return "", &automation.InvokeError{StatusCode: http.StatusBadRequest, Code: string(contracts.ErrorTypeInvalidRequest), Message: err.Error()}
	}
	agentRef, err := parseAgentRefFromCreateSession(req.Agent)
	if err != nil {
		return "", invokeErrorFromStore(err)
	}
	rec, err := cp.Sessions.CreateSession(ctx, store.CreateSessionInput{
		GroupID:         principal.GroupID,
		ParentSessionID: req.ParentSessionID,
		PrincipalID:     principal.SubjectID,
		AgentRef:        agentRef,
		EnvironmentID:   req.EnvironmentID,
		ModelAlias:      req.ModelAlias,
		Title:           req.Title,
		MetadataJSON:    req.Metadata,
		ResourcesJSON:   req.Resources,
		BudgetJSON:      req.Budget,
		VaultIDs:        req.VaultIDs,
	})
	if err != nil {
		return "", invokeErrorFromStore(err)
	}
	if idemClaimed && cp.Idempotency != nil {
		cacheBody, _ := json.Marshal(map[string]any{"id": rec.SessionID})
		_ = cp.Idempotency.CompleteClaimed(ctx, principal.GroupID, http.MethodPost, idemPath, idempotencyKey, idemToken, http.StatusOK, "application/json", cacheBody)
		completed = true
	}
	return rec.SessionID, nil
}

func (inv *controlPlaneSessionInvoker) SendUserMessage(ctx context.Context, principal contracts.AuthPrincipal, sessionID, idempotencyKey string, msgJSON contracts.RawJSON) (string, error) {
	cp := inv.cp
	raw, err := json.Marshal(map[string]any{"events": []json.RawMessage{json.RawMessage(msgJSON)}})
	if err != nil {
		return "", &automation.InvokeError{StatusCode: http.StatusBadRequest, Code: string(contracts.ErrorTypeInvalidRequest), Message: err.Error()}
	}
	if err := contracts.ValidateSendEventsRequest(raw); err != nil {
		return "", invokeErrorFromStore(err)
	}
	var wrap struct {
		Events []contracts.RawJSON `json:"events"`
	}
	_ = json.Unmarshal(raw, &wrap)
	parsed, err := validateSessionInputBatch(contracts.DialectMA, wrap.Events)
	if err != nil {
		return "", invokeErrorFromStore(err)
	}

	idemPath := "/v1/automations/_internal/sessions/" + sessionID + "/events"
	idemClaimed := false
	idemToken := ""
	if cp.Idempotency != nil && idempotencyKey != "" {
		res, bErr := cp.Idempotency.Begin(ctx, principal.GroupID, http.MethodPost, idemPath, idempotencyKey, sha256HexBytes(raw))
		if bErr != nil {
			return "", invokeErrorFromStore(bErr)
		}
		if res.Replayed {
			var cached struct {
				EventID string `json:"event_id"`
			}
			if json.Unmarshal(res.Body, &cached) == nil && cached.EventID != "" {
				return cached.EventID, nil
			}
		}
		idemClaimed = true
		idemToken = res.ClaimToken
	}
	completed := false
	defer func() {
		if idemClaimed && !completed && cp.Idempotency != nil {
			abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			_ = cp.Idempotency.AbortClaimed(abortCtx, principal.GroupID, http.MethodPost, idemPath, idempotencyKey, idemToken)
		}
	}()

	sess, err := cp.Sessions.GetSession(ctx, principal.GroupID, sessionID)
	if err != nil {
		return "", invokeErrorFromStore(err)
	}
	if err := contracts.ValidateSessionMutableState(sess.ArchivedAt, sess.DeletedAt); err != nil {
		return "", invokeErrorFromStore(err)
	}

	ref := contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}
	sessAlreadyActive := false
	if cp.Policy != nil && cp.Events != nil {
		if mh, hErr := cp.Events.Head(ctx, ref); hErr == nil && mh != nil {
			sessAlreadyActive = mh.Status == contracts.ThreadStatusRunning || mh.Status == contracts.ThreadStatusYielded
		}
	}
	if perr := cp.Policy.EnforceSessionSendInput(ctx, principal.GroupID, raw, sessAlreadyActive, principalQuotaFromAttributes(&principal), principalAttrsOrEmpty(&principal)); perr != nil {
		return "", invokeErrorFromPolicy(perr)
	}
	if perr := cp.reviewInputBatchSafety(ctx, principal.GroupID, sessionID, parsed); perr != nil {
		return "", invokeErrorFromPolicy(perr)
	}
	if err := cp.checkSessionBudgetGate(ctx, principal.GroupID, sessionID, parsed); err != nil {
		return "", invokeErrorFromStore(err)
	}
	outData, err := cp.dispatchSessionEvents(ctx, sess, parsed)
	if err != nil {
		return "", invokeErrorFromStore(err)
	}
	eventID := ""
	if len(outData) > 0 {
		eventID, _ = outData[0]["id"].(string)
	}
	if idemClaimed && cp.Idempotency != nil {
		cacheBody, _ := json.Marshal(map[string]any{"event_id": eventID})
		_ = cp.Idempotency.CompleteClaimed(ctx, principal.GroupID, http.MethodPost, idemPath, idempotencyKey, idemToken, http.StatusOK, "application/json", cacheBody)
		completed = true
	}
	return eventID, nil
}

func (inv *controlPlaneSessionInvoker) GetSessionStatus(ctx context.Context, groupID, sessionID string) (*automation.SessionStatusSnapshot, error) {
	cp := inv.cp
	sess, err := cp.Sessions.GetSession(ctx, groupID, sessionID)
	if err != nil {
		var notFound *store.ThreadNotFoundError
		if errors.As(err, &notFound) {
			return &automation.SessionStatusSnapshot{SessionID: sessionID, Status: "terminated"}, nil
		}
		return nil, err
	}
	if sess.DeletedAt != nil || sess.ArchivedAt != nil {
		return &automation.SessionStatusSnapshot{SessionID: sessionID, Status: "terminated"}, nil
	}
	ref := contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}
	head, err := cp.Events.Head(ctx, ref)
	if err != nil {
		return nil, err
	}
	status := "idle"
	switch head.Status {
	case contracts.ThreadStatusRunning, contracts.ThreadStatusYielded:
		status = "running"
	case contracts.ThreadStatusIdle:
		status = "idle"
	}
	if head.WakeAt != nil || head.SandboxPending > 0 {
		status = "running"
	} else if status == "idle" && head.SettledSeq < head.LastSeq {
		if unconsumed, uErr := store.UnconsumedInputsAfter(ctx, cp.Events, ref, head.SettledSeq, nil); uErr == nil && len(unconsumed) > 0 {
			status = "running"
		}
	}
	return &automation.SessionStatusSnapshot{
		SessionID:  sessionID,
		Status:     status,
		SettledSeq: head.SettledSeq,
	}, nil
}

func (inv *controlPlaneSessionInvoker) ReadSessionReplySummary(ctx context.Context, groupID, sessionID string, afterSeq int64) (*automation.ReplySummary, error) {
	cp := inv.cp
	if _, err := cp.Sessions.GetSession(ctx, groupID, sessionID); err != nil {
		return nil, err
	}
	ref := contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}
	summary := &automation.ReplySummary{LastSeq: afterSeq}
	if head, hErr := cp.Events.Head(ctx, ref); hErr == nil && head != nil {
		if head.LastSeq > summary.LastSeq {
			summary.LastSeq = head.LastSeq
		}
		if head.SettledSeq > summary.LastSeq {
			summary.LastSeq = head.SettledSeq
		}
	}
	var lastMsgText, lastError string
	var failed bool // the run this reply is for stopped on an error
	var pageCursor string
	for pageIdx := 0; pageIdx < 50; pageIdx++ {
		page, err := store.ListEvents(ctx, cp.Log, ref, store.ListEventsOptions{
			Dialect:        contracts.DialectMA,
			AfterSeq:       &afterSeq,
			Page:           pageCursor,
			Limit:          100,
			IncludePending: true,
		})
		if err != nil {
			return nil, err
		}
		for _, evMap := range page.Data {
			rawEv, _ := json.Marshal(evMap)
			var ev struct {
				Type       string          `json:"type"`
				Content    json.RawMessage `json:"content"`
				StopReason struct {
					Type string `json:"type"`
				} `json:"stop_reason"`
				Error struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			if json.Unmarshal(rawEv, &ev) != nil {
				continue
			}
			switch ev.Type {
			case "agent.message":
				var blocks []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}
				if json.Unmarshal(ev.Content, &blocks) == nil {
					var sb strings.Builder
					for _, b := range blocks {
						if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
							if sb.Len() > 0 {
								sb.WriteString("\n")
							}
							sb.WriteString(strings.TrimSpace(b.Text))
						}
					}
					if sb.Len() > 0 {
						lastMsgText = sb.String()
					}
				}
			case "session.error":
				lastError = ev.Error.Message
			case "session.status_idled", "session.status_idle":
				failed = ev.StopReason.Type == "retries_exhausted"
				if ev.StopReason.Type == "requires_action" {
					summary.RequiresAction = true
					summary.ConsoleURL = "/ma/sessions/" + sessionID
				} else {
					summary.RequiresAction = false
					summary.ConsoleURL = ""
				}
			case "agent.custom_tool_use":
				summary.RequiresAction = true
				summary.ConsoleURL = "/ma/sessions/" + sessionID
			}
		}
		if page.NextPage == nil || *page.NextPage == "" || len(page.Data) == 0 {
			break
		}
		pageCursor = *page.NextPage
	}
	summary.Text = lastMsgText
	switch {
	case failed && lastError != "":
		summary.Text = "Session failed: " + lastError
	case failed:
		summary.Text = "Session failed."
	case summary.Text == "" && summary.RequiresAction:
		summary.Text = "Session is waiting for user action in Console."
	case summary.Text == "":
		summary.Text = "Session completed."
	}
	return summary, nil
}

// -----------------------------------------------------------------------------
// Unauthenticated Inbound HMAC Hook Routes (/v1/hooks/triggers/{id}, /v1/hooks/channels/{id})
// -----------------------------------------------------------------------------

func readHookBodyLimited(r *http.Request) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, (1<<20)+1))
	if err != nil {
		return nil, &store.InvalidInputError{Message: "failed to read webhook payload"}
	}
	if len(b) > 1<<20 {
		return nil, &store.InvalidInputError{Message: "webhook payload exceeds 1 MiB limit"}
	}
	return b, nil
}

func (cp *ControlPlane) handleHookTriggers(w http.ResponseWriter, r *http.Request) {
	if cp.Automations == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "automations disabled"))
		return
	}
	if r.Method != http.MethodPost {
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
		return
	}
	depID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/hooks/triggers/"), "/")
	if depID == "" || strings.Contains(depID, "/") {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown trigger id"))
		return
	}
	rawBody, err := readHookBodyLimited(r)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	run, dedup, err := cp.Automations.RegisterWebhookTriggerRun(r.Context(), depID, "", r.Header, rawBody)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"run":          run,
		"deduplicated": dedup,
	})
}

func (cp *ControlPlane) handleHookChannels(w http.ResponseWriter, r *http.Request) {
	if cp.Automations == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "automations disabled"))
		return
	}
	if r.Method != http.MethodPost {
		writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
		return
	}
	connID := strings.Trim(strings.TrimPrefix(r.URL.Path, "/v1/hooks/channels/"), "/")
	if connID == "" || strings.Contains(connID, "/") {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown channel connection id"))
		return
	}
	rawBody, err := readHookBodyLimited(r)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	run, ignored, dedup, err := cp.Automations.RegisterChannelInbound(r.Context(), connID, r.Header, rawBody)
	if err != nil {
		writeStoreError(w, err)
		return
	}
	if ignored {
		writeJSON(w, http.StatusOK, map[string]any{"ignored": true})
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{
		"run":          run,
		"deduplicated": dedup,
	})
}

// -----------------------------------------------------------------------------
// Authenticated /v1/automations/* and /v1/channels/* Routes
// -----------------------------------------------------------------------------

func (cp *ControlPlane) handleAutomations(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, rest []string) {
	if dialect == contracts.DialectCMA || cp.Automations == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "automations endpoint is not available"))
		return
	}
	p, _ := PrincipalFromContext(r.Context())

	if len(rest) == 0 {
		switch r.Method {
		case http.MethodGet:
			inc := r.URL.Query().Get("include_archived") == "true"
			lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			list, err := cp.Automations.ListDeployments(r.Context(), p.GroupID, inc, lim)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": list, "next_page": nil})
		case http.MethodPost:
			raw, err := readBodyLimited(r)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			var in automation.CreateDeploymentInput
			if err := json.Unmarshal(raw, &in); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: fmt.Sprintf("invalid automation payload: %v", err)})
				return
			}
			rec, err := cp.Automations.CreateDeployment(r.Context(), *p, in)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, rec)
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		}
		return
	}

	if len(rest) == 1 && rest[0] == "preview-schedule" {
		if r.Method != http.MethodPost {
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
			return
		}
		raw, err := readBodyLimited(r)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		var req struct {
			ScheduleCron     string `json:"schedule_cron"`
			ScheduleTimezone string `json:"schedule_timezone"`
		}
		if err := json.Unmarshal(raw, &req); err != nil {
			writeStoreError(w, &store.InvalidInputError{Message: "invalid JSON"})
			return
		}
		formatted, err := cp.Automations.ValidateSchedulePreview(req.ScheduleCron, req.ScheduleTimezone)
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"next_fire_times": formatted})
		return
	}

	depID := strings.TrimSpace(rest[0])
	if len(rest) == 1 {
		switch r.Method {
		case http.MethodGet:
			rec, err := cp.Automations.GetDeployment(r.Context(), p.GroupID, depID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, rec)
		case http.MethodPatch, http.MethodPost:
			raw, err := readBodyLimited(r)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			var in automation.UpdateDeploymentInput
			if err := json.Unmarshal(raw, &in); err != nil {
				writeStoreError(w, &store.InvalidInputError{Message: fmt.Sprintf("invalid update payload: %v", err)})
				return
			}
			rec, err := cp.Automations.UpdateDeployment(r.Context(), p.GroupID, depID, in)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, rec)
		case http.MethodDelete:
			if err := cp.Automations.DeleteDeployment(r.Context(), p.GroupID, depID); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"id": depID, "type": "automation_deleted"})
		default:
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
		}
		return
	}

	if len(rest) == 2 {
		switch rest[1] {
		case "pause":
			if r.Method != http.MethodPost {
				writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
				return
			}
			raw, _ := readBodyLimited(r)
			var req struct {
				Reason string `json:"reason"`
			}
			if len(raw) > 0 {
				_ = json.Unmarshal(raw, &req)
			}
			rec, err := cp.Automations.PauseDeployment(r.Context(), p.GroupID, depID, req.Reason)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, rec)
		case "resume":
			if r.Method != http.MethodPost {
				writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
				return
			}
			rec, err := cp.Automations.ResumeDeployment(r.Context(), p.GroupID, depID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, rec)
		case "archive":
			if r.Method != http.MethodPost {
				writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
				return
			}
			rec, err := cp.Automations.ArchiveDeployment(r.Context(), p.GroupID, depID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, rec)
		case "run":
			if r.Method != http.MethodPost {
				writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "POST required"))
				return
			}
			run, err := cp.Automations.TriggerManualRun(r.Context(), p.GroupID, depID)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, run)
		case "runs":
			if r.Method != http.MethodGet {
				writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "GET required"))
				return
			}
			lim, _ := strconv.Atoi(r.URL.Query().Get("limit"))
			runs, err := cp.Automations.ListRuns(r.Context(), p.GroupID, depID, lim)
			if err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"data": runs, "next_page": nil})
		default:
			writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown automation action"))
		}
		return
	}

	if len(rest) == 3 && rest[1] == "runs" {
		if r.Method != http.MethodGet {
			writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "GET required"))
			return
		}
		run, err := cp.Automations.GetRun(r.Context(), p.GroupID, rest[2])
		if err == nil && run.DeploymentID != depID {
			err = &store.ResourceNotFoundError{Kind: "deployment_run", ID: rest[2]}
		}
		if err != nil {
			writeStoreError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, run)
		return
	}

	writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown automation endpoint"))
}

func (cp *ControlPlane) handleChannels(w http.ResponseWriter, r *http.Request, dialect contracts.Dialect, rest []string) {
	if dialect == contracts.DialectCMA || cp.Automations == nil {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "channels endpoint is not available"))
		return
	}
	p, _ := PrincipalFromContext(r.Context())
	if len(rest) == 0 {
		writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown channel resource"))
		return
	}

	switch rest[0] {
	case "connections":
		if len(rest) == 1 {
			switch r.Method {
			case http.MethodGet:
				list, err := cp.Automations.ListChannelConnections(r.Context(), p.GroupID)
				if err != nil {
					writeStoreError(w, err)
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{"data": list})
			case http.MethodPost:
				raw, err := readBodyLimited(r)
				if err != nil {
					writeStoreError(w, err)
					return
				}
				var in automation.CreateChannelConnectionInput
				if err := json.Unmarshal(raw, &in); err != nil {
					writeStoreError(w, &store.InvalidInputError{Message: fmt.Sprintf("invalid connection payload: %v", err)})
					return
				}
				rec, err := cp.Automations.CreateChannelConnection(r.Context(), *p, in)
				if err != nil {
					writeStoreError(w, err)
					return
				}
				writeJSON(w, http.StatusOK, rec)
			default:
				writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
			}
			return
		}
		if len(rest) == 2 && r.Method == http.MethodDelete {
			if err := cp.Automations.DeleteChannelConnection(r.Context(), p.GroupID, rest[1]); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": rest[1]})
			return
		}
	case "bindings":
		if len(rest) == 1 {
			switch r.Method {
			case http.MethodGet:
				list, err := cp.Automations.ListChannelBindings(r.Context(), p.GroupID)
				if err != nil {
					writeStoreError(w, err)
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{"data": list})
			case http.MethodPost:
				raw, err := readBodyLimited(r)
				if err != nil {
					writeStoreError(w, err)
					return
				}
				var in automation.CreateChannelBindingInput
				if err := json.Unmarshal(raw, &in); err != nil {
					writeStoreError(w, &store.InvalidInputError{Message: fmt.Sprintf("invalid binding payload: %v", err)})
					return
				}
				rec, err := cp.Automations.CreateChannelBinding(r.Context(), *p, in)
				if err != nil {
					writeStoreError(w, err)
					return
				}
				writeJSON(w, http.StatusOK, rec)
			default:
				writeAPIError(w, http.StatusMethodNotAllowed, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, "method not allowed"))
			}
			return
		}
		if len(rest) == 2 && r.Method == http.MethodDelete {
			if err := cp.Automations.DeleteChannelBinding(r.Context(), p.GroupID, rest[1]); err != nil {
				writeStoreError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": rest[1]})
			return
		}
	}
	_ = errors.New
	writeAPIError(w, http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, "unknown channel endpoint"))
}
