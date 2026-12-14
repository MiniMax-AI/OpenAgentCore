package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

const (
	DefaultOutcomeMaxIterations = 3
	MaxRubricTextBytes          = 262144
)

// OutcomeEvaluationResource matches BetaManagedAgentsOutcomeEvaluationResource (+ MA fields).
type OutcomeEvaluationResource struct {
	Type          string               `json:"type"`
	OutcomeID     string               `json:"outcome_id"`
	Description   string               `json:"description"`
	Result        string               `json:"result"`
	Iteration     int                  `json:"iteration"`
	Explanation   *string              `json:"explanation"`
	CompletedAt   *string              `json:"completed_at"`
	Rubric        contracts.RawJSON    `json:"rubric,omitempty"`
	MaxIterations int                  `json:"max_iterations,omitempty"`
	Usage         *SessionUsageSnapshot `json:"usage,omitempty"`
	CreatedAt     string               `json:"created_at,omitempty"`
	UpdatedAt     string               `json:"updated_at,omitempty"`
}

func OutcomeIDOf(seq int64) string {
	return fmt.Sprintf("outc_%d", seq)
}

func isTerminalOutcomeResult(res string) bool {
	switch res {
	case "satisfied", "max_iterations_reached", "failed", "interrupted":
		return true
	default:
		return false
	}
}

func escapeXMLText(v string) string {
	v = strings.ReplaceAll(v, "&", "&amp;")
	v = strings.ReplaceAll(v, "<", "&lt;")
	v = strings.ReplaceAll(v, ">", "&gt;")
	return v
}

func BuildOutcomeKickoffPrompt(description string) string {
	return "An outcome has been defined for this session. Complete the deliverable described below and verify your work before finishing your turn.\n\n<outcome_description>\n" +
		escapeXMLText(strings.TrimSpace(description)) +
		"\n</outcome_description>"
}

// ValidateAndPostDefineOutcome validates outcome state, resolves any file rubric, and appends user.define_outcome to main.
func (s *SessionMetadataStore) ValidateAndPostDefineOutcome(
	ctx context.Context,
	sl *MySQLSessionLog,
	files *FileStore,
	groupID, sessionID string,
	rawEv contracts.RawJSON,
) (*contracts.StoredEvent, string, error) {
	sess, err := s.GetSession(ctx, groupID, sessionID)
	if err != nil {
		return nil, "", err
	}
	if err := contracts.ValidateSessionMutableState(sess.ArchivedAt, sess.DeletedAt); err != nil {
		return nil, "", err
	}
	if sess.ExternalStatus == "terminated" {
		return nil, "", &ConflictError{Message: fmt.Sprintf("Session %s is terminated.", sessionID)}
	}

	var parsed struct {
		Type          string         `json:"type"`
		Description   string         `json:"description"`
		Rubric        map[string]any `json:"rubric"`
		MaxIterations *int           `json:"max_iterations"`
	}
	if err := json.Unmarshal(rawEv, &parsed); err != nil {
		return nil, "", &InvalidInputError{Message: "invalid user.define_outcome payload"}
	}
	maxIter := DefaultOutcomeMaxIterations
	if parsed.MaxIterations != nil {
		maxIter = *parsed.MaxIterations
	}



	bodyMap := map[string]any{
		"description":    strings.TrimSpace(parsed.Description),
		"rubric":         parsed.Rubric,
		"max_iterations": maxIter,
		"prompt_text":    BuildOutcomeKickoffPrompt(parsed.Description),
	}

	if rubricType, _ := parsed.Rubric["type"].(string); rubricType == "file" {
		fileID, _ := parsed.Rubric["file_id"].(string)
		fileID = strings.TrimSpace(fileID)
		if files == nil || fileID == "" {
			return nil, "", &InvalidInputError{Message: "rubric.file_id is required"}
		}
		_, content, err := files.OpenFileContent(ctx, groupID, fileID)
		if err != nil {
			var rnf *ResourceNotFoundError
			if errors.As(err, &rnf) {
				return nil, "", &InvalidInputError{Message: fmt.Sprintf("Rubric file %s was not found or is empty.", fileID)}
			}
			return nil, "", err
		}
		if !utf8.Valid(content) {
			return nil, "", &InvalidInputError{Message: fmt.Sprintf("Rubric file %s must be valid UTF-8 text.", fileID)}
		}
		if len(content) > MaxRubricTextBytes {
			return nil, "", &InvalidInputError{Message: fmt.Sprintf("Rubric file %s exceeds 262144 bytes.", fileID)}
		}
		text := string(content)
		if strings.TrimSpace(text) == "" {
			return nil, "", &InvalidInputError{Message: fmt.Sprintf("Rubric file %s was not found or is empty.", fileID)}
		}
		bodyMap["resolved_rubric_text"] = text
	}

	var buf strings.Builder
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(bodyMap); err != nil {
		return nil, "", err
	}
	bodyBytes := []byte(strings.TrimSpace(buf.String()))
	mainRef := contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}
	var stored *contracts.StoredEvent
	err = sl.write(ctx, mainRef, func(etx *EventTx, appendHead func([]contracts.NewEvent) ([]contracts.StoredEvent, error)) error {
		head := etx.Current()
		if err := contracts.ValidateSessionMutableState(head.ArchivedAt, head.DeletedAt); err != nil {
			return err
		}
		var extStatus string
		if err := etx.SQLTx().QueryRowContext(ctx,
			`SELECT external_status FROM sessions WHERE session_id = ? AND thread_id = ?`,
			sessionID, contracts.MainThreadID,
		).Scan(&extStatus); err != nil {
			return err
		}
		if extStatus == "terminated" {
			return &ConflictError{Message: fmt.Sprintf("Session %s is terminated.", sessionID)}
		}
		awaiting, err := isSessionAwaitingClientActionWithReader(ctx, etx.SQLTx(), etx, sessionID)
		if err != nil {
			return err
		}
		if awaiting {
			return &ConflictError{Message: "Cannot define a new outcome while the session is awaiting client action (requires_action)."}
		}
		existing, err := deriveSessionOutcomesWithReader(ctx, etx, sessionID, contracts.DialectMA)
		if err != nil {
			return err
		}
		for _, oc := range existing {
			if !isTerminalOutcomeResult(oc.Result) {
				return &ConflictError{
					Message: fmt.Sprintf("Session %s already has an active outcome (%s). Interrupt or complete it before defining another.", sessionID, oc.OutcomeID),
				}
			}
		}
		res, err := appendHead([]contracts.NewEvent{{
			Type: "user.define_outcome",
			Body: contracts.RawJSON(bodyBytes),
		}})
		if err != nil {
			return err
		}
		ev := res[0]
		stored = &ev
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return stored, OutcomeIDOf(stored.Seq), nil
}

// DeriveSessionOutcomes replays outcome lifecycle events on the primary thread into sorted evaluation resources.
func (s *SessionMetadataStore) DeriveSessionOutcomes(ctx context.Context, sessionID string, dialect contracts.Dialect) ([]OutcomeEvaluationResource, error) {
	return deriveSessionOutcomesWithReader(ctx, s.events, sessionID, dialect)
}

func deriveSessionOutcomesWithReader(ctx context.Context, r threadEventReader, sessionID string, dialect contracts.Dialect) ([]OutcomeEvaluationResource, error) {
	mainRef := contracts.ThreadRef{SessionID: sessionID, ThreadID: contracts.MainThreadID}
	rows, err := r.Read(ctx, mainRef, contracts.EventQuery{
		Types: []string{"user.define_outcome", "span.outcome_evaluation_start", "span.outcome_evaluation_end"},
		Order: "asc",
	})
	if err != nil || len(rows) == 0 {
		return []OutcomeEvaluationResource{}, err
	}

	consumedByInputID := make(map[string]contracts.StoredEvent)
	type iterRow struct {
		iter int
		ev   contracts.StoredEvent
	}
	starts := make(map[string]map[int]contracts.StoredEvent)
	ends := make(map[string]map[int]contracts.StoredEvent)

	for _, r := range rows {
		var body map[string]any
		if json.Unmarshal(r.Body, &body) != nil || body == nil {
			continue
		}
		switch r.Type {
		case "user.define_outcome":
			if _, isConsumed := body["record"]; isConsumed {
				inID, _ := body["input_event_id"].(string)
				if inID != "" {
					if _, exists := consumedByInputID[inID]; !exists {
						consumedByInputID[inID] = r
					}
				}
			}
		case "span.outcome_evaluation_start":
			oid, _ := body["outcome_id"].(string)
			itFloat, ok := body["iteration"].(float64)
			if oid == "" || !ok {
				continue
			}
			it := int(itFloat)
			if starts[oid] == nil {
				starts[oid] = make(map[int]contracts.StoredEvent)
			}
			if _, exists := starts[oid][it]; !exists {
				starts[oid][it] = r
			}
		case "span.outcome_evaluation_end":
			oid, _ := body["outcome_id"].(string)
			itFloat, ok := body["iteration"].(float64)
			if oid == "" || !ok {
				continue
			}
			it := int(itFloat)
			if ends[oid] == nil {
				ends[oid] = make(map[int]contracts.StoredEvent)
			}
			if _, exists := ends[oid][it]; !exists {
				ends[oid][it] = r
			}
		}
	}

	out := make([]OutcomeEvaluationResource, 0)
	for _, r := range rows {
		if r.Type != "user.define_outcome" {
			continue
		}
		var body struct {
			OutcomeID     string            `json:"outcome_id"`
			Description   string            `json:"description"`
			Rubric        contracts.RawJSON `json:"rubric"`
			MaxIterations *int              `json:"max_iterations"`
			Record        any               `json:"record"`
		}
		if json.Unmarshal(r.Body, &body) != nil || body.Record != nil {
			continue
		}
		oid := body.OutcomeID
		if oid == "" {
			oid = OutcomeIDOf(r.Seq)
		}
		maxIter := DefaultOutcomeMaxIterations
		if body.MaxIterations != nil && *body.MaxIterations > 0 {
			maxIter = *body.MaxIterations
		}
		defEventID := EventIDOf(r.Seq)
		consumedRow, isConsumed := consumedByInputID[defEventID]
		updatedAt := r.CreatedAt
		if isConsumed && consumedRow.CreatedAt > updatedAt {
			updatedAt = consumedRow.CreatedAt
		}
		startMap := starts[oid]
		for _, sr := range startMap {
			if sr.CreatedAt > updatedAt {
				updatedAt = sr.CreatedAt
			}
		}

		endMap := ends[oid]
		endList := make([]iterRow, 0, len(endMap))
		for it, er := range endMap {
			endList = append(endList, iterRow{iter: it, ev: er})
		}
		// Sort ascending by iteration.
		for i := 0; i < len(endList); i++ {
			for j := i + 1; j < len(endList); j++ {
				if endList[j].iter < endList[i].iter {
					endList[i], endList[j] = endList[j], endList[i]
				}
			}
		}

		var usage SessionUsageSnapshot
		var terminalResult, terminalExpl string
		var terminalIter int
		var hasTerminal bool
		var lastRevisionExpl *string
		revisions := 0

		for _, item := range endList {
			if item.ev.CreatedAt > updatedAt {
				updatedAt = item.ev.CreatedAt
			}
			var eb struct {
				Iteration   int     `json:"iteration"`
				Result      string  `json:"result"`
				Explanation *string `json:"explanation"`
				Usage       *struct {
					InputTokens              int64 `json:"input_tokens"`
					OutputTokens             int64 `json:"output_tokens"`
					CacheCreationInputTokens int64 `json:"cache_creation_input_tokens"`
					CacheReadInputTokens     int64 `json:"cache_read_input_tokens"`
				} `json:"usage"`
			}
			if json.Unmarshal(item.ev.Body, &eb) != nil {
				continue
			}
			if eb.Usage != nil {
				usage.InputTokens += eb.Usage.InputTokens
				usage.OutputTokens += eb.Usage.OutputTokens
				usage.CacheCreationInputTokens += eb.Usage.CacheCreationInputTokens
				usage.CacheReadInputTokens += eb.Usage.CacheReadInputTokens
			}
			if isTerminalOutcomeResult(eb.Result) {
				hasTerminal = true
				terminalResult = eb.Result
				terminalIter = eb.Iteration
				if eb.Explanation != nil {
					terminalExpl = *eb.Explanation
				}
			} else if eb.Result == "needs_revision" {
				revisions++
				if eb.Explanation != nil {
					cp := *eb.Explanation
					lastRevisionExpl = &cp
				}
			}
		}

		res := OutcomeEvaluationResource{
			Type:        "outcome_evaluation",
			OutcomeID:   oid,
			Description: body.Description,
		}
		if hasTerminal {
			res.Result = terminalResult
			res.Iteration = terminalIter
			if terminalExpl != "" {
				cp := terminalExpl
				res.Explanation = &cp
			}
			comp := formatRFC3339Ms(updatedAt)
			res.CompletedAt = &comp
		} else {
			res.Iteration = revisions
			if _, evaluating := startMap[revisions]; evaluating {
				res.Result = "evaluating"
			} else if isConsumed {
				res.Result = "running"
			} else {
				res.Result = "pending"
			}
			res.Explanation = lastRevisionExpl
			res.CompletedAt = nil
		}
		if dialect != contracts.DialectCMA {
			res.Rubric = body.Rubric
			res.MaxIterations = maxIter
			uCopy := usage
			res.Usage = &uCopy
			res.CreatedAt = formatRFC3339Ms(r.CreatedAt)
			res.UpdatedAt = formatRFC3339Ms(updatedAt)
		}
		out = append(out, res)
	}
	return out, nil
}

// ListSessionOutcomes lists all outcome evaluations on a session (group-scoped).
func (s *SessionMetadataStore) ListSessionOutcomes(ctx context.Context, groupID, sessionID string, dialect contracts.Dialect) ([]OutcomeEvaluationResource, error) {
	if _, err := s.GetSession(ctx, groupID, sessionID); err != nil {
		return nil, err
	}
	return s.DeriveSessionOutcomes(ctx, sessionID, dialect)
}

// GetSessionOutcome fetches a single outcome evaluation by outcomeID.
func (s *SessionMetadataStore) GetSessionOutcome(ctx context.Context, groupID, sessionID, outcomeID string, dialect contracts.Dialect) (*OutcomeEvaluationResource, error) {
	list, err := s.ListSessionOutcomes(ctx, groupID, sessionID, dialect)
	if err != nil {
		return nil, err
	}
	for i := range list {
		if list[i].OutcomeID == outcomeID {
			cp := list[i]
			return &cp, nil
		}
	}
	return nil, &ResourceNotFoundError{Kind: "outcome", ID: outcomeID}
}
