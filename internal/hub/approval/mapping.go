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
	"github.com/jackc/pgx/v5/pgconn"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// ============================================================================
// Internal Helpers
// ============================================================================

func (s *Service) resolveRequiredWorkspaceScope(ctx context.Context, reqWorkspaceID string) (db.Scope, uuid.UUID, error) {
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return db.Scope{}, uuid.Nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}
	if scope.UserID == nil && scope.DeviceID == nil {
		return db.Scope{}, uuid.Nil, connect.NewError(connect.CodeUnauthenticated, errors.New("missing authenticated principal"))
	}

	var reqWS *uuid.UUID
	if strings.TrimSpace(reqWorkspaceID) != "" {
		parsed, err := connectx.ParseNonNilUUID(reqWorkspaceID, "workspace_id")
		if err != nil {
			return db.Scope{}, uuid.Nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		reqWS = &parsed
	}

	if scope.WorkspaceID != nil && reqWS != nil && *scope.WorkspaceID != *reqWS {
		return db.Scope{}, uuid.Nil, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
	}
	if scope.WorkspaceID == nil {
		if reqWS == nil {
			return db.Scope{}, uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace_id is required"))
		}
		scope.WorkspaceID = reqWS
	}
	return scope, *scope.WorkspaceID, nil
}

func actorIDsFromContext(ctx context.Context, scope db.Scope) (*uuid.UUID, *uuid.UUID) {
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		return p.UserID, p.DeviceID
	}
	return scope.UserID, scope.DeviceID
}

// ensureApprovalDecisionUser fail-closes approval decisions to human workspace
// users (owner/admin/member). Devices may create approval batches and read
// approvals, but must never approve or reject on their own.
func ensureApprovalDecisionUser(ctx context.Context, scope db.Scope) error {
	if scope.DeviceID != nil {
		return connect.NewError(connect.CodePermissionDenied, errors.New("approval decisions require a workspace user"))
	}
	if scope.UserID == nil || *scope.UserID == uuid.Nil {
		return connect.NewError(connect.CodePermissionDenied, errors.New("approval decisions require a workspace user"))
	}
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		if p.IsDevice || !p.IsUser {
			return connect.NewError(connect.CodePermissionDenied, errors.New("approval decisions require a workspace user"))
		}
		switch p.UserRole {
		case "", "owner", "admin", "member":
		default:
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("workspace role %q cannot decide approvals", p.UserRole))
		}
	}
	return nil
}

func ensureWorkspaceWriteAccess(ctx context.Context, tx pgx.Tx, scope db.Scope, wsID uuid.UUID) error {
	if scope.UserID != nil {
		var role string
		err := tx.QueryRow(ctx, `
			SELECT role
			FROM workspace_members
			WHERE workspace_id = $1 AND user_id = $2`,
			wsID, *scope.UserID,
		).Scan(&role)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodePermissionDenied, errors.New("user is not a member of workspace"))
			}
			return err
		}
		if role != "owner" && role != "admin" && role != "member" {
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("workspace role %q cannot mutate approvals", role))
		}
		return nil
	}
	if scope.DeviceID != nil {
		var accessMode string
		err := tx.QueryRow(ctx, `
			SELECT access_mode
			FROM device_workspaces
			WHERE workspace_id = $1 AND device_id = $2`,
			wsID, *scope.DeviceID,
		).Scan(&accessMode)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodePermissionDenied, errors.New("device does not have access to workspace"))
			}
			return err
		}
		if accessMode != "execute" {
			return connect.NewError(connect.CodePermissionDenied, fmt.Errorf("device access_mode %q cannot mutate approvals", accessMode))
		}
		return nil
	}
	return connect.NewError(connect.CodeUnauthenticated, errors.New("missing authenticated principal"))
}

func lookupToolPolicyMetadata(ctx context.Context, tx pgx.Tx, wsID uuid.UUID, toolID *uuid.UUID, toolName string) ([]byte, []byte, error) {
	var schema, execCfg []byte
	if toolID != nil {
		err := tx.QueryRow(ctx, `
			SELECT input_schema, execution_config
			FROM tools
			WHERE id = $1`,
			*toolID,
		).Scan(&schema, &execCfg)
		if err == nil {
			return schema, execCfg, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, err
		}
	}
	if strings.TrimSpace(toolName) != "" {
		err := tx.QueryRow(ctx, `
			SELECT input_schema, execution_config
			FROM tools
			WHERE (workspace_id = $1 OR workspace_id IS NULL)
			  AND name = $2
			ORDER BY workspace_id NULLS LAST
			LIMIT 1`,
			wsID, toolName,
		).Scan(&schema, &execCfg)
		if err == nil {
			return schema, execCfg, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return nil, nil, err
		}
	}
	return nil, nil, nil
}

type approvalRow struct {
	id                   uuid.UUID
	workspaceID          uuid.UUID
	sessionID            uuid.UUID
	messageBlockID       uuid.UUID
	toolID               *uuid.UUID
	requestedByDeviceID  *uuid.UUID
	requestedByUserID    *uuid.UUID
	toolName             string
	argumentsSnapshot    []byte
	riskReason           *string
	status               string
	modifiedArguments    []byte
	decisionNote         *string
	decidedByDeviceID    *uuid.UUID
	decidedByUserID      *uuid.UUID
	checkpointID         *uuid.UUID
	expectedGitTreeSHA   *string
	expectedFencingToken *int64
	approvalBatchID      *uuid.UUID
	expiresAt            time.Time
	createdAt            time.Time
	decidedAt            *time.Time
}

func scanApprovalRow(row pgx.Row) (approvalRow, error) {
	var r approvalRow
	err := row.Scan(
		&r.id,
		&r.workspaceID,
		&r.sessionID,
		&r.messageBlockID,
		&r.toolID,
		&r.requestedByDeviceID,
		&r.requestedByUserID,
		&r.toolName,
		&r.argumentsSnapshot,
		&r.riskReason,
		&r.status,
		&r.modifiedArguments,
		&r.decisionNote,
		&r.decidedByDeviceID,
		&r.decidedByUserID,
		&r.checkpointID,
		&r.expectedGitTreeSHA,
		&r.expectedFencingToken,
		&r.approvalBatchID,
		&r.expiresAt,
		&r.createdAt,
		&r.decidedAt,
	)
	return r, err
}

// scanApprovalRowTask scans an approval row followed by the session task_id.
func scanApprovalRowTask(row pgx.Row) (approvalRow, *uuid.UUID, error) {
	var (
		r      approvalRow
		taskID *uuid.UUID
	)
	err := row.Scan(
		&r.id,
		&r.workspaceID,
		&r.sessionID,
		&r.messageBlockID,
		&r.toolID,
		&r.requestedByDeviceID,
		&r.requestedByUserID,
		&r.toolName,
		&r.argumentsSnapshot,
		&r.riskReason,
		&r.status,
		&r.modifiedArguments,
		&r.decisionNote,
		&r.decidedByDeviceID,
		&r.decidedByUserID,
		&r.checkpointID,
		&r.expectedGitTreeSHA,
		&r.expectedFencingToken,
		&r.approvalBatchID,
		&r.expiresAt,
		&r.createdAt,
		&r.decidedAt,
		&taskID,
	)
	return r, taskID, err
}

func approvalDecisionFromDB(status string) hubv1.ApprovalDecision {
	switch status {
	case "approved":
		return hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED
	case "modified_approved":
		return hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED
	case "rejected":
		return hubv1.ApprovalDecision_APPROVAL_DECISION_REJECTED
	default:
		return hubv1.ApprovalDecision_APPROVAL_DECISION_UNSPECIFIED
	}
}

func (r approvalRow) toProto() *hubv1.ToolApproval {
	out := &hubv1.ToolApproval{
		Id:                    r.id.String(),
		WorkspaceId:           r.workspaceID.String(),
		SessionId:             r.sessionID.String(),
		MessageBlockId:        r.messageBlockID.String(),
		ToolId:                connectx.UUIDPtrString(r.toolID),
		RequestedByDeviceId:   connectx.UUIDPtrString(r.requestedByDeviceID),
		RequestedByUserId:     connectx.UUIDPtrString(r.requestedByUserID),
		ToolName:              r.toolName,
		ArgumentsSnapshotJson: string(r.argumentsSnapshot),
		Status:                approvalStatusFromDB(r.status),
		DecidedByDeviceId:     connectx.UUIDPtrString(r.decidedByDeviceID),
		DecidedByUserId:       connectx.UUIDPtrString(r.decidedByUserID),
		CheckpointId:          connectx.UUIDPtrString(r.checkpointID),
		ApprovalBatchId:       connectx.UUIDPtrString(r.approvalBatchID),
		ExpiresAt:             timestamppb.New(r.expiresAt.UTC()),
		CreatedAt:             timestamppb.New(r.createdAt.UTC()),
	}
	if r.riskReason != nil {
		out.RiskReason = *r.riskReason
	}
	if len(r.modifiedArguments) > 0 {
		out.ModifiedArgumentsJson = string(r.modifiedArguments)
	}
	if r.decisionNote != nil {
		out.DecisionNote = *r.decisionNote
	}
	if r.expectedGitTreeSHA != nil {
		out.ExpectedGitTreeSha = *r.expectedGitTreeSHA
	}
	if r.expectedFencingToken != nil {
		out.ExpectedFencingToken = *r.expectedFencingToken
	}
	if r.decidedAt != nil {
		out.DecidedAt = timestamppb.New(r.decidedAt.UTC())
	}
	return out
}

// approvalDecisionLabel maps a persisted decision status onto the bounded
// metric label set documented in docs/ops/observability.md.
func approvalDecisionLabel(status string) string {
	switch status {
	case "approved", "modified_approved":
		return "approved"
	case "rejected":
		return "rejected"
	case "expired":
		return "expired"
	case "cancelled":
		return "cancelled"
	default:
		return "other"
	}
}

func decisionToDBStatus(d hubv1.ApprovalDecision) (string, error) {
	switch d {
	case hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED:
		return "approved", nil
	case hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED:
		return "modified_approved", nil
	case hubv1.ApprovalDecision_APPROVAL_DECISION_REJECTED:
		return "rejected", nil
	default:
		return "", errors.New("decision must be APPROVED, MODIFIED_APPROVED, or REJECTED")
	}
}

func approvalStatusFromDB(s string) hubv1.ApprovalStatus {
	switch s {
	case "pending":
		return hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING
	case "approved":
		return hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED
	case "modified_approved":
		return hubv1.ApprovalStatus_APPROVAL_STATUS_MODIFIED_APPROVED
	case "rejected":
		return hubv1.ApprovalStatus_APPROVAL_STATUS_REJECTED
	case "expired":
		return hubv1.ApprovalStatus_APPROVAL_STATUS_EXPIRED
	case "cancelled":
		return hubv1.ApprovalStatus_APPROVAL_STATUS_CANCELLED
	default:
		return hubv1.ApprovalStatus_APPROVAL_STATUS_UNSPECIFIED
	}
}

func isTerminalSessionStatus(status string) bool {
	switch status {
	case "completed", "failed", "aborted", "archived":
		return true
	default:
		return false
	}
}

func approvalBindingFromBlockPayload(payload []byte) (string, []byte, error) {
	if len(bytes.TrimSpace(payload)) == 0 {
		return "", nil, errors.New("empty tool_use payload")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil {
		return "", nil, errors.New("tool_use payload is not a JSON object")
	}
	var toolName string
	for _, key := range []string{"tool_name", "name"} {
		raw, ok := obj[key]
		if !ok {
			continue
		}
		var value string
		if err := json.Unmarshal(raw, &value); err != nil || strings.TrimSpace(value) == "" {
			continue
		}
		toolName = strings.TrimSpace(value)
		break
	}
	if toolName == "" {
		return "", nil, errors.New("tool_use payload has no tool_name")
	}
	var args []byte
	for _, key := range []string{"arguments", "input"} {
		if raw, ok := obj[key]; ok && len(bytes.TrimSpace(raw)) > 0 {
			args = raw
			break
		}
	}
	if len(args) == 0 {
		args = payload
	}
	var check any
	if err := json.Unmarshal(args, &check); err != nil {
		return "", nil, errors.New("tool_use arguments are not valid JSON")
	}
	return toolName, args, nil
}

func redactedCanonicalJSON(raw []byte) ([]byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		trimmed = []byte("{}")
	}
	if !json.Valid(trimmed) {
		return nil, errors.New("invalid JSON")
	}
	redacted, _ := protocol.DefaultRedactor.RedactJSON(trimmed)
	if len(bytes.TrimSpace(redacted)) == 0 {
		redacted = trimmed
	}
	return protocol.CanonicalizeJSON(redacted)
}

func mapPGToConnectError(err error) error {
	if err == nil {
		return nil
	}
	var cErr *connect.Error
	if errors.As(err, &cErr) {
		return cErr
	}
	if errors.Is(err, db.ErrMissingPrincipal) {
		return connect.NewError(connect.CodeUnauthenticated, err)
	}
	if errors.Is(err, db.ErrMissingWorkspaceID) || errors.Is(err, db.ErrNilUUID) {
		return connect.NewError(connect.CodeInvalidArgument, err)
	}
	if errors.Is(err, vault.ErrPermissionDenied) {
		return connect.NewError(connect.CodePermissionDenied, err)
	}
	if errors.Is(err, vault.ErrSecretNotFound) {
		return connect.NewError(connect.CodeNotFound, err)
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "42501": // insufficient_privilege / RLS violation
			return connect.NewError(connect.CodePermissionDenied, errors.New("permission denied by workspace policy"))
		case "23505": // unique_violation
			return connect.NewError(connect.CodeAlreadyExists, errors.New("resource already exists"))
		case "23503": // foreign_key_violation
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid scope or foreign key reference: %s", pgErr.ConstraintName))
		case "23514": // check_violation
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("constraint violation: %s", pgErr.Message))
		case "25006": // read_only_sql_transaction
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("write attempted in read-only transaction"))
		}
	}
	return connect.NewError(connect.CodeInternal, err)
}
