// Package store implements MySQL 8 persistence, EventStore, SessionLog, Doorbell,
// PreviewChannel, CMA/MA projection, Agent/Skill/Environment/ModelConfig registries,
// RunQueue, and built-in/HTTP authentication providers for OpenAgentCore.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/MiniMax-AI/OpenAgentCore/internal/contracts"
)

// OwnershipLostError indicates the caller's thread epoch or work generation is no longer active.
type OwnershipLostError struct {
	Ref    contracts.ThreadRef `json:"ref"`
	Detail string              `json:"-"`
}

func (*OwnershipLostError) Unwrap() error { return contracts.ErrOwnershipLost }

func (e *OwnershipLostError) Error() string {
	detail := e.Detail
	if detail == "" {
		detail = "the writer no longer holds the execution right"
	}
	return fmt.Sprintf("Session %s/%s: %s.", e.Ref.SessionID, e.Ref.ThreadID, detail)
}

// SeqConflictError indicates expectedSeq did not match the thread tail (ignoring passive events).
type SeqConflictError struct {
	Ref         contracts.ThreadRef `json:"ref"`
	ExpectedSeq int64               `json:"expectedSeq"`
}

func (e *SeqConflictError) Error() string {
	return fmt.Sprintf("Thread %s/%s has moved past seq %d.", e.Ref.SessionID, e.Ref.ThreadID, e.ExpectedSeq)
}

// RevisionConflictError indicates expectedRevision did not match head.ContextSeq.
type RevisionConflictError struct {
	Ref              contracts.ThreadRef `json:"ref"`
	ExpectedRevision int64               `json:"expectedRevision"`
}

func (e *RevisionConflictError) Error() string {
	return fmt.Sprintf("Context of %s/%s is no longer at revision %d.", e.Ref.SessionID, e.Ref.ThreadID, e.ExpectedRevision)
}

// ArchiveConflictError indicates an immutable archive conflict.
type ArchiveConflictError struct {
	Ref contracts.ThreadRef `json:"ref"`
	Key string              `json:"key"`
}

func (e *ArchiveConflictError) Error() string {
	return fmt.Sprintf("Canonical history archive conflict: %s", e.Key)
}

// SkillConflictError indicates publishing different content under an existing skill name and version.
type SkillConflictError struct {
	Skill   string `json:"skill"`
	Version string `json:"version"`
}

func (e *SkillConflictError) Error() string {
	return fmt.Sprintf("Skill %s@%s is already published with different content.", e.Skill, e.Version)
}

// AgentConflictError indicates publishing different content under an existing agent version or conflicting session bind.
type AgentConflictError struct {
	Message string `json:"-"`
}

func (e *AgentConflictError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return "Agent conflict."
}

// AgentNotFoundError indicates the requested agent or version does not exist in the caller's group.
type AgentNotFoundError struct {
	Ref contracts.AgentRef `json:"ref"`
}

func (e *AgentNotFoundError) Error() string {
	if e.Ref.Version != nil {
		return fmt.Sprintf("Agent not found: %s@%d", e.Ref.ID, *e.Ref.Version)
	}
	return fmt.Sprintf("Agent not found: %s", e.Ref.ID)
}

// InvalidAgentError indicates a malformed agent configuration snapshot.
type InvalidAgentError struct {
	Message string
}

func (e *InvalidAgentError) Error() string { return e.Message }

// InvalidInputError indicates client input failed validation (HTTP 400).
type InvalidInputError struct {
	Message string
}

func (e *InvalidInputError) Error() string { return e.Message }

// InvalidCursorError indicates a malformed page cursor, after_seq, or Last-Event-ID.
type InvalidCursorError struct {
	Message string
}

func (e *InvalidCursorError) Error() string { return e.Message }

// ThreadNotFoundError indicates the session thread row does not exist.
type ThreadNotFoundError struct {
	Ref contracts.ThreadRef `json:"ref"`
}

func (e *ThreadNotFoundError) Error() string {
	return fmt.Sprintf("Thread not found: %s/%s", e.Ref.SessionID, e.Ref.ThreadID)
}

// DuplicateEventError indicates a unique (session_id, dedupe_key) collision in a transaction.
type DuplicateEventError struct {
	SessionID string `json:"sessionId"`
	DedupeKey string `json:"dedupeKey"`
}

func (e *DuplicateEventError) Error() string {
	return fmt.Sprintf("Session %s already has an event with dedupe key %s.", e.SessionID, e.DedupeKey)
}

// ToolCallClosedError indicates the referenced tool call has already been answered or closed.
type ToolCallClosedError struct {
	Ref       contracts.ThreadRef `json:"ref"`
	ToolUseID string              `json:"toolUseId"`
}

func (e *ToolCallClosedError) Error() string {
	return fmt.Sprintf("Tool call %s in %s/%s is already answered or closed.", e.ToolUseID, e.Ref.SessionID, e.Ref.ThreadID)
}

// ThreadTerminatedError indicates an operation targeting an already-archived child thread.
type ThreadTerminatedError struct {
	Ref contracts.ThreadRef `json:"ref"`
}

func (e *ThreadTerminatedError) Error() string {
	return fmt.Sprintf("Thread %s of session %s is archived.", e.Ref.ThreadID, e.Ref.SessionID)
}

// ThreadBusyError indicates a thread cannot be archived in its current state.
type ThreadBusyError struct {
	Ref     contracts.ThreadRef `json:"ref"`
	Message string              `json:"-"`
}

func (e *ThreadBusyError) Error() string { return e.Message }

// ResourceNotFoundError indicates a Skill, File, Vault, Credential, or SessionResource does not exist (HTTP 404).
type ResourceNotFoundError struct {
	Kind string
	ID   string
}

func (e *ResourceNotFoundError) Error() string {
	if e.ID != "" {
		return fmt.Sprintf("%s %q not found", e.Kind, e.ID)
	}
	return fmt.Sprintf("%s not found", e.Kind)
}

// ConflictError indicates a duplicate resource slug or state conflict (HTTP 409).
type ConflictError struct {
	Message string
}

func (e *ConflictError) Error() string { return e.Message }

// PermissionError indicates the caller is not permitted to perform the operation (HTTP 403).
type PermissionError struct {
	Message string
}

func (e *PermissionError) Error() string { return e.Message }

// MemoryPathConflictError indicates an active memory path overlaps (exact/ancestor/descendant).
type MemoryPathConflictError struct {
	ConflictingMemoryID string
	ConflictingPath     string
	Message             string
}

func (e *MemoryPathConflictError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("memory path conflicts with %q (%s)", e.ConflictingPath, e.ConflictingMemoryID)
}

// MemoryPreconditionFailedError indicates a content_sha256 precondition did not match current state.
type MemoryPreconditionFailedError struct {
	Message string
}

func (e *MemoryPreconditionFailedError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return "memory content_sha256 precondition failed"
}

// RPCNamedError encodes any typed store/port error into the -32000 JSON-RPC 2.0 format
// expected by the stdio/HTTP JSON-RPC protocol.
type rpcErrorPayload struct {
	Name   string         `json:"name"`
	Fields map[string]any `json:"fields,omitempty"`
}

// EncodeJSONRPCError translates err into a *contracts.JSONRPCError preserving error name and fields.
func EncodeJSONRPCError(err error) *contracts.JSONRPCError {
	if err == nil {
		return nil
	}
	if rpcErr, ok := err.(interface{ JSONRPCError() *contracts.JSONRPCError }); ok {
		return rpcErr.JSONRPCError()
	}

	name := "Error"
	fields := map[string]any{}
	var (
		eOwn  *OwnershipLostError
		eSeq  *SeqConflictError
		eRev  *RevisionConflictError
		eArch *ArchiveConflictError
		eSk   *SkillConflictError
		eAgC  *AgentConflictError
		eAgNF *AgentNotFoundError
		eAgI  *InvalidAgentError
		eInv  *InvalidInputError
		eCur  *InvalidCursorError
		eTNF  *ThreadNotFoundError
		eDup  *DuplicateEventError
		eTCC  *ToolCallClosedError
		eTT   *ThreadTerminatedError
		eTB   *ThreadBusyError
		ePerm *PermissionError
		eRNF  *ResourceNotFoundError
		eTL   *ThreadLimitError
	)
	switch {
	case errors.As(err, &eOwn):
		name = "OwnershipLostError"
		fields["ref"] = eOwn.Ref
	case errors.As(err, &eSeq):
		name = "SeqConflictError"
		fields["ref"] = eSeq.Ref
		fields["expectedSeq"] = eSeq.ExpectedSeq
	case errors.As(err, &eRev):
		name = "RevisionConflictError"
		fields["ref"] = eRev.Ref
		fields["expectedRevision"] = eRev.ExpectedRevision
	case errors.As(err, &eArch):
		name = "ArchiveConflictError"
		fields["ref"] = eArch.Ref
		fields["key"] = eArch.Key
	case errors.As(err, &eSk):
		name = "SkillConflictError"
		fields["skill"] = eSk.Skill
		fields["version"] = eSk.Version
	case errors.As(err, &eAgC):
		name = "AgentConflictError"
	case errors.As(err, &eAgNF):
		name = "AgentNotFoundError"
		fields["ref"] = eAgNF.Ref
	case errors.As(err, &eAgI):
		name = "InvalidAgentError"
	case errors.As(err, &eInv):
		name = "InvalidInputError"
	case errors.As(err, &eCur):
		name = "InvalidCursorError"
	case errors.As(err, &eTNF):
		name = "ThreadNotFoundError"
		fields["ref"] = eTNF.Ref
	case errors.As(err, &eDup):
		name = "DuplicateEventError"
		fields["sessionId"] = eDup.SessionID
		fields["dedupeKey"] = eDup.DedupeKey
	case errors.As(err, &eTCC):
		name = "ToolCallClosedError"
		fields["ref"] = eTCC.Ref
		fields["toolUseId"] = eTCC.ToolUseID
	case errors.As(err, &eTT):
		name = "ThreadTerminatedError"
		fields["ref"] = eTT.Ref
	case errors.As(err, &eTB):
		name = "ThreadBusyError"
		fields["ref"] = eTB.Ref
	case errors.As(err, &ePerm):
		name = "PermissionError"
	case errors.As(err, &eRNF):
		name = "ResourceNotFoundError"
	case errors.As(err, &eTL):
		name = "ThreadLimitError"
		fields["limit"] = eTL.Limit
	}

	payload := rpcErrorPayload{Name: name}
	if len(fields) > 0 {
		payload.Fields = fields
	}
	data, _ := json.Marshal(payload)
	return &contracts.JSONRPCError{
		Code:    contracts.JSONRPCCodeOwnershipLost,
		Message: err.Error(),
		Data:    data,
	}
}

// ToAPIError maps internal store/validation errors to northbound HTTP status codes and CMA error envelopes.
func ToAPIError(err error) (int, contracts.APIErrorEnvelope) {
	if err == nil {
		return http.StatusOK, contracts.APIErrorEnvelope{}
	}
	var valErr *contracts.ValidationError
	if errors.As(err, &valErr) {
		return valErr.Status, valErr.Payload
	}
	switch {
	case errors.As(err, new(*InvalidInputError)),
		errors.As(err, new(*BudgetLimitRejectError)),
		errors.As(err, new(*InvalidCursorError)),
		errors.As(err, new(*InvalidAgentError)),
		errors.As(err, new(*ThreadBusyError)),
		errors.As(err, new(*ThreadTerminatedError)):
		return http.StatusBadRequest, contracts.NewAPIError(contracts.ErrorTypeInvalidRequest, err.Error())
	case errors.As(err, new(*ThreadNotFoundError)),
		errors.As(err, new(*AgentNotFoundError)),
		errors.As(err, new(*ResourceNotFoundError)):
		return http.StatusNotFound, contracts.NewAPIError(contracts.ErrorTypeNotFound, err.Error())
	case errors.As(err, new(*MemoryPathConflictError)):
		var mp *MemoryPathConflictError
		errors.As(err, &mp)
		return http.StatusConflict, contracts.APIErrorEnvelope{
			Type: "error",
			Error: contracts.APIErrorDetail{
				Type:                contracts.APIErrorType("memory_path_conflict_error"),
				Message:             mp.Error(),
				ConflictingMemoryID: mp.ConflictingMemoryID,
				ConflictingPath:     mp.ConflictingPath,
			},
		}
	case errors.As(err, new(*MemoryPreconditionFailedError)):
		return http.StatusConflict, contracts.NewAPIError(contracts.APIErrorType("memory_precondition_failed_error"), err.Error())
	case errors.As(err, new(*ConflictError)),
		errors.As(err, new(*SkillConflictError)):
		return http.StatusConflict, contracts.NewAPIError(contracts.ErrorTypeConflict, err.Error())
	case errors.As(err, new(*AgentConflictError)),
		errors.As(err, new(*ToolCallClosedError)):
		return http.StatusConflict, contracts.NewAPIError(contracts.ToolCallClosedErrorType, err.Error())
	case errors.As(err, new(*OwnershipLostError)),
		errors.As(err, new(*PermissionError)):
		return http.StatusForbidden, contracts.NewAPIError(contracts.ErrorTypePermission, err.Error())
	default:
		return http.StatusInternalServerError, contracts.NewAPIError(contracts.ErrorTypeAPI, err.Error())
	}
}
