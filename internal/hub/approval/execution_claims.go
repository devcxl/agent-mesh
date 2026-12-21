package approval

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	// ExecutionClaimProtocolVersion is the current approval execution claim
	// protocol advertised by claim-capable nodes. Version 1 creates durable
	// `authorized` claim rows atomically with the approval batch so legacy
	// (pre-cutover) approvals without a claim row can never be auto-executed.
	ExecutionClaimProtocolVersion int32 = 1

	maxApprovalExecutionContentBytes    = protocol.ApprovalExecutionContentLimit
	maxApprovalExecutionFullOutputBytes = protocol.ApprovalExecutionFullOutputLimit
	maxApprovalExecutionMetadataBytes   = protocol.ApprovalExecutionMetadataLimit
	maxApprovalExecutionAggregateBytes  = protocol.ApprovalExecutionAggregateLimit
)

// ApprovalExecutionResult is the bounded result persisted with a completed
// execution claim. It mirrors runtime.ToolResult so a restarted node can push
// the original result without re-executing the tool.
type ApprovalExecutionResult struct {
	Content      string
	FullOutput   string
	Truncated    bool
	IsError      bool
	MetadataJSON string
}

// ApprovalExecutionRecord is the durable Hub-side execution claim.
type ApprovalExecutionRecord struct {
	ApprovalID           uuid.UUID
	WorkspaceID          uuid.UUID
	SessionID            uuid.UUID
	DeviceID             uuid.UUID
	MessageBlockID       uuid.UUID
	ToolCallID           string
	ToolName             string
	ArgumentsFingerprint string
	Status               string // claimed | completed
	Result               *ApprovalExecutionResult
	CreatedAt            time.Time
	CompletedAt          *time.Time
}

// GetApprovalExecutionParams identifies one read of a durable claim.
type GetApprovalExecutionParams struct {
	Scope        db.Scope
	WorkspaceID  uuid.UUID
	SessionID    uuid.UUID
	ApprovalID   uuid.UUID
	FencingToken int64
}

// ClaimApprovalExecutionParams requests an atomic at-most-once claim.
type ClaimApprovalExecutionParams struct {
	Scope                db.Scope
	WorkspaceID          uuid.UUID
	SessionID            uuid.UUID
	ApprovalID           uuid.UUID
	MessageBlockID       uuid.UUID
	ToolCallID           string
	ToolName             string
	ArgumentsFingerprint string
	FencingToken         int64
}

// ClaimApprovalExecutionResult is the classified outcome of a claim request.
type ClaimApprovalExecutionResult struct {
	State     hubv1.ApprovalExecutionClaimState
	Execution *ApprovalExecutionRecord
	Reason    string
}

// CompleteApprovalExecutionParams completes a previously claimed execution.
type CompleteApprovalExecutionParams struct {
	Scope        db.Scope
	WorkspaceID  uuid.UUID
	SessionID    uuid.UUID
	ApprovalID   uuid.UUID
	FencingToken int64
	Result       ApprovalExecutionResult
}

// ApprovalExecutionStore is implemented by the PostgreSQL store. It is kept
// separate from Store so existing test doubles remain source-compatible while
// the production Hub always backs execution claims in PostgreSQL.
type ApprovalExecutionStore interface {
	GetApprovalExecution(ctx context.Context, p GetApprovalExecutionParams) (*ApprovalExecutionRecord, bool, error)
	ClaimApprovalExecution(ctx context.Context, p ClaimApprovalExecutionParams) (*ClaimApprovalExecutionResult, error)
	CompleteApprovalExecution(ctx context.Context, p CompleteApprovalExecutionParams) (*ApprovalExecutionRecord, error)
}

func (s *Service) executionStore() (ApprovalExecutionStore, error) {
	store, ok := s.store.(ApprovalExecutionStore)
	if !ok {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("approval execution claims are unavailable on this store"))
	}
	return store, nil
}

// GetApprovalExecution returns the Hub-owned execution claim for one approval,
// or found=false when no tool has ever been claimed for it.
func (s *Service) GetApprovalExecution(
	ctx context.Context,
	req *connect.Request[hubv1.GetApprovalExecutionRequest],
) (*connect.Response[hubv1.GetApprovalExecutionResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, wsID, err := s.resolveRequiredWorkspaceScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if scope.DeviceID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("approval execution claims require an authenticated executing device"))
	}
	sessionID, err := connectx.ParseNonNilUUID(req.Msg.GetSessionId(), "session_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	approvalID, err := connectx.ParseNonNilUUID(req.Msg.GetApprovalId(), "approval_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	store, err := s.executionStore()
	if err != nil {
		return nil, err
	}
	rec, found, err := store.GetApprovalExecution(ctx, GetApprovalExecutionParams{
		Scope: scope, WorkspaceID: wsID, SessionID: sessionID,
		ApprovalID: approvalID, FencingToken: req.Msg.GetFencingToken(),
	})
	if err != nil {
		return nil, mapPGToConnectError(err)
	}
	if !found {
		return connect.NewResponse(&hubv1.GetApprovalExecutionResponse{Found: false}), nil
	}
	return connect.NewResponse(&hubv1.GetApprovalExecutionResponse{
		Found: true, Execution: approvalExecutionToProto(rec),
	}), nil
}

// ClaimApprovalExecution atomically reserves one approved tool execution for
// the assigned executing device. It is idempotent for the same execution
// identity and rejects a conflicting identity/tool/argument binding.
func (s *Service) ClaimApprovalExecution(
	ctx context.Context,
	req *connect.Request[hubv1.ClaimApprovalExecutionRequest],
) (*connect.Response[hubv1.ClaimApprovalExecutionResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	msg := req.Msg
	scope, wsID, err := s.resolveRequiredWorkspaceScope(ctx, msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if scope.DeviceID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("approval execution claims require an authenticated executing device"))
	}
	sessionID, err := connectx.ParseNonNilUUID(msg.GetSessionId(), "session_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	approvalID, err := connectx.ParseNonNilUUID(msg.GetApprovalId(), "approval_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	blockID, err := connectx.ParseNonNilUUID(msg.GetMessageBlockId(), "message_block_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	toolCallID := strings.TrimSpace(msg.GetToolCallId())
	if toolCallID == "" || len(toolCallID) > 128 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("tool_call_id must be 1..128 characters"))
	}
	toolName := strings.TrimSpace(msg.GetToolName())
	if toolName == "" || len(toolName) > maxToolNameLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("tool_name must be 1..%d characters", maxToolNameLen))
	}
	fingerprint := strings.ToLower(strings.TrimSpace(msg.GetArgumentsFingerprint()))
	if len(fingerprint) != 64 || !isLowerHex64(fingerprint) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("arguments_fingerprint must be a 64-character lowercase hex SHA-256"))
	}
	if msg.GetFencingToken() <= 0 {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("fencing_token is required"))
	}
	store, err := s.executionStore()
	if err != nil {
		return nil, err
	}
	res, err := store.ClaimApprovalExecution(ctx, ClaimApprovalExecutionParams{
		Scope:                scope,
		WorkspaceID:          wsID,
		SessionID:            sessionID,
		ApprovalID:           approvalID,
		MessageBlockID:       blockID,
		ToolCallID:           toolCallID,
		ToolName:             toolName,
		ArgumentsFingerprint: fingerprint,
		FencingToken:         msg.GetFencingToken(),
	})
	if err != nil {
		return nil, mapPGToConnectError(err)
	}
	out := &hubv1.ClaimApprovalExecutionResponse{State: res.State, Reason: res.Reason}
	if res.Execution != nil {
		out.Execution = approvalExecutionToProto(res.Execution)
	}
	return connect.NewResponse(out), nil
}

// CompleteApprovalExecution persists the result/error of a claimed execution
// before the node may push its tool_result message. Repeating the completion
// for an already-completed claim is idempotent.
func (s *Service) CompleteApprovalExecution(
	ctx context.Context,
	req *connect.Request[hubv1.CompleteApprovalExecutionRequest],
) (*connect.Response[hubv1.CompleteApprovalExecutionResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	msg := req.Msg
	scope, wsID, err := s.resolveRequiredWorkspaceScope(ctx, msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if scope.DeviceID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("approval execution completion requires an authenticated executing device"))
	}
	sessionID, err := connectx.ParseNonNilUUID(msg.GetSessionId(), "session_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	approvalID, err := connectx.ParseNonNilUUID(msg.GetApprovalId(), "approval_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	result, err := sanitizeApprovalExecutionResult(ApprovalExecutionResult{
		Content:      msg.GetResultContent(),
		FullOutput:   msg.GetResultFullOutput(),
		Truncated:    msg.GetResultTruncated(),
		IsError:      msg.GetResultIsError(),
		MetadataJSON: strings.TrimSpace(msg.GetResultMetadataJson()),
	})
	if err != nil {
		return nil, err
	}
	store, err := s.executionStore()
	if err != nil {
		return nil, err
	}
	rec, err := store.CompleteApprovalExecution(ctx, CompleteApprovalExecutionParams{
		Scope:        scope,
		WorkspaceID:  wsID,
		SessionID:    sessionID,
		ApprovalID:   approvalID,
		FencingToken: msg.GetFencingToken(),
		Result:       result,
	})
	if err != nil {
		return nil, mapPGToConnectError(err)
	}
	return connect.NewResponse(&hubv1.CompleteApprovalExecutionResponse{
		Execution: approvalExecutionToProto(rec),
	}), nil
}

// sanitizeApprovalExecutionResult applies the Hub persistence boundary:
// metadata must be a JSON object, text/JSON are redacted with the shared
// protocol redactor, and aggregate/in-field byte limits are enforced. The
// claim stores only the bounded result fields needed to reconcile/publish the
// original tool_result after a node restart.
func sanitizeApprovalExecutionResult(in ApprovalExecutionResult) (ApprovalExecutionResult, error) {
	meta := strings.TrimSpace(in.MetadataJSON)
	if meta != "" {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal([]byte(meta), &obj); err != nil || obj == nil {
			return ApprovalExecutionResult{}, connect.NewError(connect.CodeInvalidArgument,
				errors.New("result_metadata_json must be a JSON object"))
		}
	}
	redactedContent, _ := protocol.RedactText(in.Content)
	redactedFull, _ := protocol.RedactText(in.FullOutput)
	redactedMeta := meta
	if meta != "" {
		raw, _ := protocol.RedactJSON([]byte(meta))
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
			return ApprovalExecutionResult{}, connect.NewError(connect.CodeInvalidArgument,
				errors.New("result_metadata_json must be a JSON object"))
		}
		redactedMeta = string(raw)
	}
	if len(redactedContent) > maxApprovalExecutionContentBytes {
		return ApprovalExecutionResult{}, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("result_content exceeds %d bytes", maxApprovalExecutionContentBytes))
	}
	if len(redactedFull) > maxApprovalExecutionFullOutputBytes {
		return ApprovalExecutionResult{}, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("result_full_output exceeds %d bytes", maxApprovalExecutionFullOutputBytes))
	}
	if len(redactedMeta) > maxApprovalExecutionMetadataBytes {
		return ApprovalExecutionResult{}, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("result_metadata_json exceeds %d bytes", maxApprovalExecutionMetadataBytes))
	}
	if len(redactedContent)+len(redactedFull)+len(redactedMeta) > maxApprovalExecutionAggregateBytes {
		return ApprovalExecutionResult{}, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("approval execution result exceeds aggregate limit of %d bytes", maxApprovalExecutionAggregateBytes))
	}
	return ApprovalExecutionResult{
		Content:      redactedContent,
		FullOutput:   redactedFull,
		Truncated:    in.Truncated,
		IsError:      in.IsError,
		MetadataJSON: redactedMeta,
	}, nil
}

// ValidateApprovalExecutionBindings is the shared executable-approval
// binding check used by Hub execution claims and direct builtin-tool
// authorization: checkpoint/tree/positive epoch are required and the executing
// fencing token must strictly advance past the approval epoch.
func ValidateApprovalExecutionBindings(checkpointID *uuid.UUID, treeSHA *string, expectedFence *int64, fencingToken int64) error {
	if checkpointID == nil || treeSHA == nil || strings.TrimSpace(*treeSHA) == "" ||
		expectedFence == nil || *expectedFence <= 0 {
		return connect.NewError(connect.CodeFailedPrecondition,
			errors.New("approval is missing required checkpoint/tree/epoch bindings"))
	}
	if fencingToken <= 0 || fencingToken <= *expectedFence {
		return connect.NewError(connect.CodeFailedPrecondition,
			errors.New("stale_fencing_token: execution epoch must advance past the approval epoch"))
	}
	return nil
}

// EffectiveApprovedArguments resolves the redacted effective arguments for an
// approved/modified_approved approval.
func EffectiveApprovedArguments(status string, snapshot, modified []byte) ([]byte, error) {
	switch status {
	case "approved":
		return snapshot, nil
	case "modified_approved":
		trimmed := bytes.TrimSpace(modified)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || !json.Valid(trimmed) {
			return nil, connect.NewError(connect.CodeFailedPrecondition,
				errors.New("modified approval is missing valid modified arguments"))
		}
		return trimmed, nil
	default:
		return nil, connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("approval status %q does not authorize tool execution", status))
	}
}

func isLowerHex64(s string) bool {
	for _, r := range s {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return len(s) == 64
}

func approvalExecutionToProto(rec *ApprovalExecutionRecord) *hubv1.ApprovalExecution {
	if rec == nil {
		return nil
	}
	status := hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_UNSPECIFIED
	switch rec.Status {
	case "authorized":
		status = hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_AUTHORIZED
	case "claimed":
		status = hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_CLAIMED
	case "completed":
		status = hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_COMPLETED
	}
	out := &hubv1.ApprovalExecution{
		ApprovalId:           rec.ApprovalID.String(),
		WorkspaceId:          rec.WorkspaceID.String(),
		SessionId:            rec.SessionID.String(),
		DeviceId:             rec.DeviceID.String(),
		MessageBlockId:       rec.MessageBlockID.String(),
		ToolCallId:           rec.ToolCallID,
		ToolName:             rec.ToolName,
		ArgumentsFingerprint: rec.ArgumentsFingerprint,
		Status:               status,
		CreatedAt:            timestamppb.New(rec.CreatedAt.UTC()),
	}
	if rec.Result != nil {
		out.ResultContent = rec.Result.Content
		out.ResultFullOutput = rec.Result.FullOutput
		out.ResultTruncated = rec.Result.Truncated
		out.ResultIsError = rec.Result.IsError
		out.ResultMetadataJson = rec.Result.MetadataJSON
	}
	if rec.CompletedAt != nil {
		out.CompletedAt = timestamppb.New(rec.CompletedAt.UTC())
	}
	return out
}

// ---- pgxStore implementation ----------------------------------------------

type approvalExecutionRow struct {
	approvalID           uuid.UUID
	workspaceID          uuid.UUID
	sessionID            uuid.UUID
	deviceID             uuid.UUID
	messageBlockID       uuid.UUID
	toolCallID           string
	toolName             string
	argumentsFingerprint string
	status               string
	result               []byte
	createdAt            time.Time
	completedAt          *time.Time
}

func scanApprovalExecutionRow(row pgx.Row) (approvalExecutionRow, error) {
	var r approvalExecutionRow
	err := row.Scan(
		&r.approvalID, &r.workspaceID, &r.sessionID, &r.deviceID,
		&r.messageBlockID, &r.toolCallID, &r.toolName, &r.argumentsFingerprint,
		&r.status, &r.result, &r.createdAt, &r.completedAt,
	)
	return r, err
}

func (r approvalExecutionRow) toRecord() (*ApprovalExecutionRecord, error) {
	rec := &ApprovalExecutionRecord{
		ApprovalID:           r.approvalID,
		WorkspaceID:          r.workspaceID,
		SessionID:            r.sessionID,
		DeviceID:             r.deviceID,
		MessageBlockID:       r.messageBlockID,
		ToolCallID:           r.toolCallID,
		ToolName:             r.toolName,
		ArgumentsFingerprint: r.argumentsFingerprint,
		Status:               r.status,
		CreatedAt:            r.createdAt,
		CompletedAt:          r.completedAt,
	}
	if len(bytes.TrimSpace(r.result)) > 0 {
		var stored struct {
			Content      string `json:"content"`
			FullOutput   string `json:"full_output"`
			Truncated    bool   `json:"truncated"`
			IsError      bool   `json:"is_error"`
			MetadataJSON string `json:"metadata_json"`
		}
		if err := json.Unmarshal(r.result, &stored); err != nil {
			return nil, fmt.Errorf("decode approval execution result: %w", err)
		}
		rec.Result = &ApprovalExecutionResult{
			Content:      stored.Content,
			FullOutput:   stored.FullOutput,
			Truncated:    stored.Truncated,
			IsError:      stored.IsError,
			MetadataJSON: stored.MetadataJSON,
		}
	}
	return rec, nil
}

const approvalExecutionColumns = `
	approval_id, workspace_id, session_id, device_id, message_block_id,
	tool_call_id, tool_name, arguments_fingerprint, status, result,
	created_at, completed_at`

func (s *pgxStore) GetApprovalExecution(ctx context.Context, p GetApprovalExecutionParams) (*ApprovalExecutionRecord, bool, error) {
	var (
		rec   *ApprovalExecutionRecord
		found bool
	)
	err := db.WithScopeTx(ctx, s.pool, p.Scope, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := validateExecutionSessionTx(ctx, tx, p.Scope, p.WorkspaceID, p.SessionID, p.ApprovalID, p.FencingToken, false, false); err != nil {
			return err
		}
		row, err := scanApprovalExecutionRow(tx.QueryRow(ctx, `
			SELECT `+approvalExecutionColumns+`
			FROM approval_execution_claims
			WHERE approval_id = $1 AND workspace_id = $2 AND session_id = $3`,
			p.ApprovalID, p.WorkspaceID, p.SessionID,
		))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		found = true
		rec, err = row.toRecord()
		return err
	})
	if err != nil {
		return nil, false, err
	}
	return rec, found, nil
}

func (s *pgxStore) ClaimApprovalExecution(ctx context.Context, p ClaimApprovalExecutionParams) (*ClaimApprovalExecutionResult, error) {
	var out *ClaimApprovalExecutionResult
	err := db.WithScopeTx(ctx, s.pool, p.Scope, func(ctx context.Context, tx pgx.Tx) error {
		approvedArgsFingerprint, err := validateExecutionSessionTx(ctx, tx, p.Scope, p.WorkspaceID, p.SessionID, p.ApprovalID, p.FencingToken, true, true)
		if err != nil {
			return err
		}
		// Bind the request to the authoritative approval + persisted tool_use
		// block before mutating the durable claim. The approval row is already
		// locked by validateExecutionSessionTx; re-reading keeps the binding
		// checks explicit and race-free under the session/approval locks.
		var (
			blockID         uuid.UUID
			approvalTool    string
			approvalSnap    []byte
			approvalBinding []byte
		)
		if err := tx.QueryRow(ctx, `
			SELECT message_block_id, tool_name, arguments_snapshot
			FROM tool_approvals
			WHERE id = $1 AND workspace_id = $2 AND session_id = $3
			FOR UPDATE`,
			p.ApprovalID, p.WorkspaceID, p.SessionID,
		).Scan(&blockID, &approvalTool, &approvalSnap); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("approval not found"))
			}
			return err
		}
		if blockID != p.MessageBlockID {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("approval belongs to a different message block"))
		}
		var (
			blockType        string
			blockPayload     []byte
			blockCallID      *string
			blockMessageID   uuid.UUID
			blockWorkspaceID uuid.UUID
		)
		if err := tx.QueryRow(ctx, `
			SELECT block_type, payload, tool_call_id, message_id, workspace_id
			FROM message_blocks
			WHERE id = $1 AND workspace_id = $2 AND session_id = $3`,
			p.MessageBlockID, p.WorkspaceID, p.SessionID,
		).Scan(&blockType, &blockPayload, &blockCallID, &blockMessageID, &blockWorkspaceID); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("approval message block not found"))
			}
			return err
		}
		if blockWorkspaceID != p.WorkspaceID {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("approval block workspace mismatch"))
		}
		_ = blockMessageID
		if blockType != "tool_use" {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("approval block is not a tool_use block"))
		}
		if blockCallID == nil || strings.TrimSpace(*blockCallID) != p.ToolCallID {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("tool_call_id does not match the persisted tool_use block"))
		}
		derivedTool, derivedArgs, err := approvalBindingFromBlockPayload(blockPayload)
		if err != nil {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("persisted tool_use block is invalid: %w", err))
		}
		if derivedTool != strings.TrimSpace(approvalTool) || derivedTool != p.ToolName {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("tool_name does not match the persisted approval/block binding"))
		}
		blockArgs, err := redactedCanonicalJSON(derivedArgs)
		if err != nil {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("persisted tool_use arguments invalid: %w", err))
		}
		approvalBinding, err = redactedCanonicalJSON(approvalSnap)
		if err != nil {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("approval arguments snapshot invalid: %w", err))
		}
		if !bytes.Equal(blockArgs, approvalBinding) {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("persisted tool_use arguments do not match the approval snapshot"))
		}
		if approvedArgsFingerprint != p.ArgumentsFingerprint {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("arguments_fingerprint does not match the approved execution arguments"))
		}

		// No implicit claim creation: only a row created atomically with the
		// approval batch (authorized) or an existing claim under this protocol
		// proves the approval is eligible for execution. Legacy approvals have
		// no row and fail closed deterministically.
		existing, err := scanApprovalExecutionRow(tx.QueryRow(ctx, `
			SELECT `+approvalExecutionColumns+`
			FROM approval_execution_claims
			WHERE approval_id = $1 AND workspace_id = $2 AND session_id = $3
			FOR UPDATE`,
			p.ApprovalID, p.WorkspaceID, p.SessionID,
		))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeFailedPrecondition,
					errors.New("approval_execution_legacy_cutover: approval has no claim-protocol authority; refusing to auto-execute; manual reconciliation required"))
			}
			return err
		}
		if existing.deviceID != *p.Scope.DeviceID ||
			existing.messageBlockID != p.MessageBlockID ||
			existing.toolCallID != p.ToolCallID ||
			existing.toolName != p.ToolName ||
			existing.argumentsFingerprint != p.ArgumentsFingerprint {
			out = &ClaimApprovalExecutionResult{
				State:  hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CONFLICT,
				Reason: "approval execution claim conflicts with the persisted execution identity",
			}
			return nil
		}
		switch existing.status {
		case "authorized":
			claimed, updErr := scanApprovalExecutionRow(tx.QueryRow(ctx, `
				UPDATE approval_execution_claims
				SET status = 'claimed', updated_at = clock_timestamp()
				WHERE approval_id = $1 AND workspace_id = $2 AND session_id = $3 AND status = 'authorized'
				RETURNING `+approvalExecutionColumns,
				p.ApprovalID, p.WorkspaceID, p.SessionID,
			))
			if updErr != nil {
				return updErr
			}
			rec, convErr := claimed.toRecord()
			if convErr != nil {
				return convErr
			}
			out = &ClaimApprovalExecutionResult{
				State:     hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED,
				Execution: rec,
			}
			return nil
		case "claimed":
			rec, convErr := existing.toRecord()
			if convErr != nil {
				return convErr
			}
			out = &ClaimApprovalExecutionResult{
				State:     hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_IN_FLIGHT,
				Execution: rec,
			}
			return nil
		case "completed":
			rec, convErr := existing.toRecord()
			if convErr != nil {
				return convErr
			}
			out = &ClaimApprovalExecutionResult{
				State:     hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_COMPLETED,
				Execution: rec,
			}
			return nil
		default:
			return connect.NewError(connect.CodeInternal, fmt.Errorf("unknown approval execution claim status %q", existing.status))
		}
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *pgxStore) CompleteApprovalExecution(ctx context.Context, p CompleteApprovalExecutionParams) (*ApprovalExecutionRecord, error) {
	var out *ApprovalExecutionRecord
	err := db.WithScopeTx(ctx, s.pool, p.Scope, func(ctx context.Context, tx pgx.Tx) error {
		// Completion-reconciliation semantics: the executing device must still
		// own the session/worktree epoch, but the lease may have been released
		// or expired after the side effect; only a takeover/epoch advance makes
		// completion stale. Head movement does not block persisting completion.
		if _, err := validateExecutionSessionTx(ctx, tx, p.Scope, p.WorkspaceID, p.SessionID, p.ApprovalID, p.FencingToken, false, false); err != nil {
			return err
		}
		existing, err := scanApprovalExecutionRow(tx.QueryRow(ctx, `
			SELECT `+approvalExecutionColumns+`
			FROM approval_execution_claims
			WHERE approval_id = $1 AND workspace_id = $2 AND session_id = $3
			FOR UPDATE`,
			p.ApprovalID, p.WorkspaceID, p.SessionID,
		))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeFailedPrecondition, errors.New("approval execution has no durable claim"))
			}
			return err
		}
		if existing.deviceID != *p.Scope.DeviceID {
			return connect.NewError(connect.CodePermissionDenied, errors.New("approval execution claim belongs to another device"))
		}
		switch existing.status {
		case "completed":
			out, err = existing.toRecord()
			return err
		case "authorized":
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("approval execution has not been claimed"))
		case "claimed":
		default:
			return connect.NewError(connect.CodeInternal, fmt.Errorf("unknown approval execution claim status %q", existing.status))
		}
		payload, err := json.Marshal(struct {
			Content      string `json:"content"`
			FullOutput   string `json:"full_output"`
			Truncated    bool   `json:"truncated"`
			IsError      bool   `json:"is_error"`
			MetadataJSON string `json:"metadata_json"`
		}{
			Content:      p.Result.Content,
			FullOutput:   p.Result.FullOutput,
			Truncated:    p.Result.Truncated,
			IsError:      p.Result.IsError,
			MetadataJSON: p.Result.MetadataJSON,
		})
		if err != nil {
			return err
		}
		updated, err := scanApprovalExecutionRow(tx.QueryRow(ctx, `
			UPDATE approval_execution_claims
			SET status = 'completed', result = $4::jsonb,
			    completed_at = clock_timestamp(), updated_at = clock_timestamp()
			WHERE approval_id = $1 AND workspace_id = $2 AND session_id = $3
			  AND status = 'claimed'
			RETURNING `+approvalExecutionColumns,
			p.ApprovalID, p.WorkspaceID, p.SessionID, payload,
		))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				// Concurrent completion won; return the durable completed row.
				again, scanErr := scanApprovalExecutionRow(tx.QueryRow(ctx, `
					SELECT `+approvalExecutionColumns+`
					FROM approval_execution_claims
					WHERE approval_id = $1 AND workspace_id = $2 AND session_id = $3`,
					p.ApprovalID, p.WorkspaceID, p.SessionID,
				))
				if scanErr != nil {
					return scanErr
				}
				out, scanErr = again.toRecord()
				return scanErr
			}
			return err
		}
		out, err = updated.toRecord()
		return err
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// validateExecutionSessionTx enforces device assignment, execute grant,
// session executability, fencing epoch, approval bindings and, when
// requireApproved, returns the canonical redacted fingerprint of the approved
// effective arguments for the caller to compare. requireLiveLease is true only
// for new execution claims: it serializes the worktree row under transaction
// lock and requires an active, unexpired lease held by this session/device at
// the matching epoch. Get/Complete pass false (weaker reconciliation semantics)
// but still reject epoch advancement or holder/device changes.
func validateExecutionSessionTx(
	ctx context.Context,
	tx pgx.Tx,
	scope db.Scope,
	workspaceID, sessionID, approvalID uuid.UUID,
	fencingToken int64,
	requireApproved bool,
	requireLiveLease bool,
) (string, error) {
	if scope.DeviceID == nil || *scope.DeviceID == uuid.Nil {
		return "", connect.NewError(connect.CodePermissionDenied, errors.New("approval execution claims require an authenticated executing device"))
	}
	var accessMode, deviceStatus string
	if err := tx.QueryRow(ctx, `
		SELECT dw.access_mode, d.status
		FROM device_workspaces dw
		JOIN devices d ON d.id = dw.device_id
		WHERE dw.workspace_id = $1 AND dw.device_id = $2`,
		workspaceID, *scope.DeviceID,
	).Scan(&accessMode, &deviceStatus); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", connect.NewError(connect.CodePermissionDenied, errors.New("device has no workspace grant"))
		}
		return "", err
	}
	if deviceStatus == "revoked" {
		return "", connect.NewError(connect.CodePermissionDenied, errors.New("device is revoked"))
	}
	if accessMode != "execute" {
		return "", connect.NewError(connect.CodePermissionDenied,
			fmt.Errorf("device access_mode %q cannot execute approved tools", accessMode))
	}

	var (
		sessStatus      string
		sessDevice      *uuid.UUID
		sessFence       *int64
		worktreeID      *uuid.UUID
		headID          *uuid.UUID
		deadlineExpired bool
	)
	if err := tx.QueryRow(ctx, `
		SELECT status, device_id, execution_fencing_token, worktree_id, head_message_id,
		       (execution_deadline_at IS NOT NULL AND execution_deadline_at <= clock_timestamp())
		FROM sessions
		WHERE id = $1 AND workspace_id = $2
		FOR UPDATE`,
		sessionID, workspaceID,
	).Scan(&sessStatus, &sessDevice, &sessFence, &worktreeID, &headID, &deadlineExpired); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", connect.NewError(connect.CodeNotFound, errors.New("session not found"))
		}
		return "", err
	}
	if sessDevice == nil || *sessDevice != *scope.DeviceID {
		return "", connect.NewError(connect.CodePermissionDenied, errors.New("session is not assigned to this device"))
	}
	if isTerminalSessionStatus(sessStatus) {
		return "", connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("session is terminal (%s)", sessStatus))
	}
	if sessStatus != "waiting_approval" && sessStatus != "active" {
		return "", connect.NewError(connect.CodeFailedPrecondition,
			fmt.Errorf("session status %q is not executable for an approved tool", sessStatus))
	}
	if fencingToken <= 0 || sessFence == nil || *sessFence != fencingToken {
		return "", connect.NewError(connect.CodeFailedPrecondition, errors.New("stale_fencing_token"))
	}
	if requireLiveLease && deadlineExpired {
		return "", connect.NewError(connect.CodeFailedPrecondition, errors.New("execution_deadline_expired"))
	}
	if worktreeID != nil {
		var (
			worktreeFence int64
			worktreeState string
			leaseSession  *uuid.UUID
			leaseDevice   *uuid.UUID
			leaseLive     bool
		)
		if err := tx.QueryRow(ctx, `
			SELECT fencing_token, status, lease_session_id, lease_device_id,
			       (lease_expires_at IS NOT NULL AND lease_expires_at > clock_timestamp())
			FROM worktrees
			WHERE id = $1 AND workspace_id = $2
			FOR UPDATE`,
			*worktreeID, workspaceID,
		).Scan(&worktreeFence, &worktreeState, &leaseSession, &leaseDevice, &leaseLive); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return "", connect.NewError(connect.CodeFailedPrecondition, errors.New("session worktree not found"))
			}
			return "", err
		}
		if worktreeFence != fencingToken {
			return "", connect.NewError(connect.CodeFailedPrecondition, errors.New("stale_fencing_token: worktree epoch advanced"))
		}
		if requireLiveLease {
			if worktreeState != "active" {
				return "", connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("worktree status %q is not active", worktreeState))
			}
			if leaseSession == nil || *leaseSession != sessionID {
				return "", connect.NewError(connect.CodeFailedPrecondition,
					errors.New("worktree lease is not held by this session"))
			}
			if leaseDevice == nil || *leaseDevice != *scope.DeviceID {
				return "", connect.NewError(connect.CodeFailedPrecondition,
					errors.New("worktree lease is held by another device"))
			}
			if !leaseLive {
				return "", connect.NewError(connect.CodeFailedPrecondition,
					errors.New("worktree lease expired; re-acquire before executing an approved tool"))
			}
		}
	}

	var (
		approvalBlockID     uuid.UUID
		approvalToolName    string
		approvalStatus      string
		approvalExpiresAt   time.Time
		liveSnapshot        []byte
		modifiedArgs        []byte
		checkpointID        *uuid.UUID
		expectedTreeSHA     *string
		expectedFencing     *int64
		blockMessageID      uuid.UUID
		blockType           string
		blockToolCallID     *string
		messageRole         string
		messageSessionID    uuid.UUID
		blockSessionID      uuid.UUID
		blockWorkspaceID    uuid.UUID
		approvalWorkspaceID uuid.UUID
		approvalSessionID   uuid.UUID
	)
	if err := tx.QueryRow(ctx, `
		SELECT ta.message_block_id, ta.tool_name, ta.arguments_snapshot, COALESCE(ta.modified_arguments, 'null'::jsonb),
		       ta.status, ta.expires_at, ta.checkpoint_id, ta.expected_git_tree_sha, ta.expected_fencing_token,
		       mb.message_id, mb.block_type, mb.tool_call_id, mb.session_id, mb.workspace_id,
		       m.role, m.session_id, ta.workspace_id, ta.session_id
		FROM tool_approvals ta
		JOIN message_blocks mb
		  ON mb.id = ta.message_block_id
		 AND mb.session_id = ta.session_id
		 AND mb.workspace_id = ta.workspace_id
		JOIN messages m
		  ON m.id = mb.message_id
		 AND m.session_id = ta.session_id
		WHERE ta.id = $1 AND ta.workspace_id = $2 AND ta.session_id = $3
		FOR UPDATE OF ta`,
		approvalID, workspaceID, sessionID,
	).Scan(&approvalBlockID, &approvalToolName, &liveSnapshot, &modifiedArgs,
		&approvalStatus, &approvalExpiresAt, &checkpointID, &expectedTreeSHA, &expectedFencing,
		&blockMessageID, &blockType, &blockToolCallID, &blockSessionID, &blockWorkspaceID,
		&messageRole, &messageSessionID, &approvalWorkspaceID, &approvalSessionID); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", connect.NewError(connect.CodeNotFound, errors.New("approval not found"))
		}
		return "", err
	}
	_ = approvalBlockID
	if approvalWorkspaceID != workspaceID || approvalSessionID != sessionID ||
		blockWorkspaceID != workspaceID || blockSessionID != sessionID || messageSessionID != sessionID {
		return "", connect.NewError(connect.CodeFailedPrecondition, errors.New("approval scope binding mismatch"))
	}
	if blockType != "tool_use" || blockToolCallID == nil || strings.TrimSpace(*blockToolCallID) == "" {
		return "", connect.NewError(connect.CodeFailedPrecondition, errors.New("approval block is not a persisted tool_use"))
	}
	if requireApproved {
		if headID == nil || *headID != blockMessageID {
			return "", connect.NewError(connect.CodeFailedPrecondition,
				errors.New("stale_branch_head: approval block does not belong to the current session head"))
		}
		if messageRole != "assistant" {
			return "", connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("approval block message role %q is not assistant", messageRole))
		}
	}
	if checkpointID == nil || expectedTreeSHA == nil || strings.TrimSpace(*expectedTreeSHA) == "" ||
		expectedFencing == nil || *expectedFencing <= 0 {
		return "", connect.NewError(connect.CodeFailedPrecondition,
			errors.New("approval is missing required checkpoint/tree/epoch bindings"))
	}
	if requireApproved {
		if err := ValidateApprovalExecutionBindings(checkpointID, expectedTreeSHA, expectedFencing, fencingToken); err != nil {
			return "", err
		}
		if !approvalExpiresAt.After(time.Now().UTC()) {
			return "", connect.NewError(connect.CodeFailedPrecondition, errors.New("approval has expired"))
		}
		effectiveArgs, err := EffectiveApprovedArguments(approvalStatus, liveSnapshot, modifiedArgs)
		if err != nil {
			return "", err
		}
		fp, err := protocol.RedactedJSONFingerprint(effectiveArgs)
		if err != nil {
			return "", connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("approved arguments invalid: %w", err))
		}
		_ = approvalToolName
		return fp, nil
	}
	return "", nil
}
