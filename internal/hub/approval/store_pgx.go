package approval

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// ============================================================================
// PostgreSQL RLS Store
// ============================================================================

type pgxStore struct {
	pool           *pgxpool.Pool
	now            func() time.Time
	idempotencyTTL time.Duration
}

func (s *pgxStore) CreateApprovalBatch(ctx context.Context, p CreateBatchParams) (*CreateBatchResult, error) {
	var (
		resp          *hubv1.CreateApprovalBatchResponse
		sessionTaskID *uuid.UUID
		replayed      bool
	)

	err := db.WithScopeTx(ctx, s.pool, p.Scope, func(ctx context.Context, tx pgx.Tx) error {
		if err := ensureWorkspaceWriteAccess(ctx, tx, p.Scope, p.WorkspaceID); err != nil {
			return err
		}

		if p.IdempotencyKey != "" {
			cached, hit, err := idempotency.AcquireHashed(ctx, tx, p.WorkspaceID, p.IdempotencyKey, "approval.CreateApprovalBatch", p.RequestHash, s.now().UTC(), s.idempotencyTTL)
			if err != nil {
				return err
			}
			if hit {
				var out hubv1.CreateApprovalBatchResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return fmt.Errorf("unmarshal cached CreateApprovalBatch response: %w", err)
				}
				resp = &out
				replayed = true
				return nil
			}
		}

		var (
			sessStatus string
			sessFence  *int64
			sessDevice *uuid.UUID
		)
		if err := tx.QueryRow(ctx, `
			SELECT task_id, status, execution_fencing_token, device_id
			FROM sessions
			WHERE id = $1 AND workspace_id = $2
			FOR UPDATE`,
			p.SessionID, p.WorkspaceID,
		).Scan(&sessionTaskID, &sessStatus, &sessFence, &sessDevice); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found"))
			}
			return err
		}
		if isTerminalSessionStatus(sessStatus) {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("session is terminal (%s)", sessStatus))
		}
		if p.ExecutionClaimProtocolVersion == ExecutionClaimProtocolVersion {
			if p.Scope.DeviceID == nil || *p.Scope.DeviceID == uuid.Nil {
				return connect.NewError(connect.CodeFailedPrecondition,
					errors.New("execution claim protocol requires an authenticated executing device"))
			}
			if sessDevice == nil || *sessDevice != *p.Scope.DeviceID {
				return connect.NewError(connect.CodePermissionDenied,
					errors.New("execution claim protocol requires the session's assigned executing device"))
			}
		}

		// The epoch frozen onto an approval batch must match the session's live
		// fenced execution epoch (0 when the session is unfenced).
		var currentFence int64
		if sessFence != nil {
			currentFence = *sessFence
		}
		if p.ExpectedFencingToken != currentFence {
			return connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("stale_fencing_token: approval epoch %d does not match session epoch %d", p.ExpectedFencingToken, currentFence))
		}

		// Every new approval batch must be pinned to a checkpoint, frozen tree
		// and fencing epoch matching the session (0 is permitted only for an
		// unfenced session; node execution claims require a positive epoch).
		// Legacy rows created before this invariant remain readable and fail
		// closed in runtime/execution-claim recovery; they are never silently
		// accepted for new execution.
		if p.CheckpointID == nil {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("checkpoint_id is required for an approval batch"))
		}
		if p.ExpectedGitTreeSHA == nil || strings.TrimSpace(*p.ExpectedGitTreeSHA) == "" {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("expected_git_tree_sha is required for an approval batch"))
		}
		if p.ExpectedFencingToken < 0 {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("expected_fencing_token must be non-negative"))
		}
		var (
			cpSessionID uuid.UUID
			cpTreeSHA   *string
		)
		if err := tx.QueryRow(ctx, `
			SELECT session_id, git_tree_sha
			FROM checkpoints
			WHERE id = $1 AND workspace_id = $2`,
			*p.CheckpointID, p.WorkspaceID,
		).Scan(&cpSessionID, &cpTreeSHA); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeInvalidArgument, errors.New("checkpoint not found"))
			}
			return err
		}
		if cpSessionID != p.SessionID {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("checkpoint belongs to another session"))
		}
		if cpTreeSHA == nil || strings.TrimSpace(*cpTreeSHA) == "" {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("checkpoint has no tree to bind the approval batch"))
		}
		if *cpTreeSHA != *p.ExpectedGitTreeSHA {
			return connect.NewError(connect.CodeFailedPrecondition,
				fmt.Errorf("checkpoint tree %s does not match expected tree %s", *cpTreeSHA, *p.ExpectedGitTreeSHA))
		}

		// Derive and verify every approval item against its authoritative
		// persisted tool_use block. Caller-supplied tool_name/arguments are
		// never trusted without this binding check.
		toolCallIDs := make(map[uuid.UUID]string, len(p.Items))
		for i := range p.Items {
			item := &p.Items[i]
			var (
				blockSessionID uuid.UUID
				blockWorkspace uuid.UUID
				blockType      string
				blockPayload   []byte
				toolCallID     *string
			)
			if err := tx.QueryRow(ctx, `
				SELECT mb.session_id, mb.workspace_id, mb.block_type, mb.payload, mb.tool_call_id
				FROM message_blocks mb
				JOIN messages m ON m.id = mb.message_id AND m.session_id = mb.session_id
				WHERE mb.id = $1`,
				item.MessageBlockID,
			).Scan(&blockSessionID, &blockWorkspace, &blockType, &blockPayload, &toolCallID); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return connect.NewError(connect.CodeInvalidArgument,
						fmt.Errorf("items[%d].message_block_id does not belong to this workspace", i))
				}
				return err
			}
			if blockSessionID != p.SessionID || blockWorkspace != p.WorkspaceID {
				return connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("items[%d].message_block_id belongs to another session", i))
			}
			if blockType != "tool_use" {
				return connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("items[%d].message_block_id is not a tool_use block", i))
			}
			if toolCallID == nil || strings.TrimSpace(*toolCallID) == "" {
				return connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("items[%d].message_block_id has no tool_call_id", i))
			}
			derivedName, derivedArgs, err := approvalBindingFromBlockPayload(blockPayload)
			if err != nil {
				return connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("items[%d] authoritative tool_use block is invalid: %w", i, err))
			}
			if strings.TrimSpace(item.ToolName) != derivedName {
				return connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("items[%d] tool_name %q does not match persisted tool_use block %q", i, item.ToolName, derivedName))
			}
			redactedItem, err := redactedCanonicalJSON(item.ArgumentsSnapshot)
			if err != nil {
				return connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("items[%d].arguments_snapshot_json must be valid JSON", i))
			}
			redactedBlock, err := redactedCanonicalJSON(derivedArgs)
			if err != nil {
				return connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("items[%d] persisted tool_use arguments are invalid: %w", i, err))
			}
			if !bytes.Equal(redactedItem, redactedBlock) {
				return connect.NewError(connect.CodeFailedPrecondition,
					fmt.Errorf("items[%d] arguments do not match persisted tool_use block", i))
			}
			// Persist the authoritative derived values (already redacted).
			item.ToolName = derivedName
			item.ArgumentsSnapshot, _ = protocol.DefaultRedactor.RedactJSON(derivedArgs)
			toolCallIDs[item.MessageBlockID] = strings.TrimSpace(*toolCallID)
		}

		if sessStatus == "active" {
			if _, err := tx.Exec(ctx, `
				UPDATE sessions
				SET status = 'waiting_approval'
				WHERE id = $1 AND workspace_id = $2 AND status = 'active'`,
				p.SessionID, p.WorkspaceID,
			); err != nil {
				return err
			}
		}

		pbApprovals := make([]*hubv1.ToolApproval, 0, len(p.Items))
		for _, item := range p.Items {
			row, err := scanApprovalRow(tx.QueryRow(ctx, `
				INSERT INTO tool_approvals (
					id, workspace_id, session_id, message_block_id, tool_id,
					requested_by_device_id, requested_by_user_id,
					tool_name, arguments_snapshot, risk_reason, status,
					checkpoint_id, expected_git_tree_sha, expected_fencing_token,
					approval_batch_id, expires_at
				) VALUES (
					$1, $2, $3, $4, $5,
					$6, $7,
					$8, $9, $10, 'pending',
					$11, $12, $13,
					$14, $15
				)
				RETURNING
					id, workspace_id, session_id, message_block_id, tool_id,
					requested_by_device_id, requested_by_user_id,
					tool_name, arguments_snapshot, risk_reason, status,
					modified_arguments, decision_note,
					decided_by_device_id, decided_by_user_id,
					checkpoint_id, expected_git_tree_sha, expected_fencing_token,
					approval_batch_id, expires_at, created_at, decided_at`,
				item.ID, p.WorkspaceID, p.SessionID, item.MessageBlockID, item.ToolID,
				p.RequestedByDeviceID, p.RequestedByUserID,
				item.ToolName, item.ArgumentsSnapshot, item.RiskReason,
				p.CheckpointID, p.ExpectedGitTreeSHA, &p.ExpectedFencingToken,
				&p.ApprovalBatchID, p.ExpiresAt,
			))
			if err != nil {
				return err
			}
			if p.ExecutionClaimProtocolVersion == ExecutionClaimProtocolVersion {
				fingerprint, fpErr := protocol.RedactedJSONFingerprint(item.ArgumentsSnapshot)
				if fpErr != nil {
					return connect.NewError(connect.CodeInternal, fmt.Errorf("derive approval execution fingerprint: %w", fpErr))
				}
				callID := toolCallIDs[item.MessageBlockID]
				if callID == "" {
					return connect.NewError(connect.CodeFailedPrecondition,
						errors.New("approval item has no persisted tool_call_id"))
				}
				if _, err := tx.Exec(ctx, `
					INSERT INTO approval_execution_claims (
						approval_id, workspace_id, session_id, device_id, message_block_id,
						tool_call_id, tool_name, arguments_fingerprint, status
					) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'authorized')`,
					item.ID, p.WorkspaceID, p.SessionID, *p.Scope.DeviceID, item.MessageBlockID,
					callID, item.ToolName, fingerprint,
				); err != nil {
					return err
				}
			}
			pbApprovals = append(pbApprovals, row.toProto())
		}

		resp = &hubv1.CreateApprovalBatchResponse{
			ApprovalBatchId: p.ApprovalBatchID.String(),
			Approvals:       pbApprovals,
		}

		if p.IdempotencyKey != "" {
			payload, err := protojson.Marshal(resp)
			if err != nil {
				return err
			}
			if err := idempotency.CompletePayload(ctx, tx, p.WorkspaceID, p.IdempotencyKey, payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &CreateBatchResult{
		Response:      resp,
		SessionTaskID: sessionTaskID,
		Replayed:      replayed,
	}, nil
}

func (s *pgxStore) ListPendingApprovals(ctx context.Context, p ListPendingParams) (*ListPendingResult, error) {
	var results []*hubv1.ToolApproval
	var nextToken string

	err := db.WithScopeReadOnlyTx(ctx, s.pool, p.Scope, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				id, workspace_id, session_id, message_block_id, tool_id,
				requested_by_device_id, requested_by_user_id,
				tool_name, arguments_snapshot, risk_reason, status,
				modified_arguments, decision_note,
				decided_by_device_id, decided_by_user_id,
				checkpoint_id, expected_git_tree_sha, expected_fencing_token,
				approval_batch_id, expires_at, created_at, decided_at
			FROM tool_approvals
			WHERE status = 'pending'
			  AND expires_at > now()
			  AND ($1::uuid IS NULL OR workspace_id = $1::uuid)
			  AND ($2::uuid IS NULL OR session_id = $2::uuid)
			  AND ($3::timestamptz IS NULL OR (created_at, id) < ($3::timestamptz, $4::uuid))
			ORDER BY created_at DESC, id DESC
			LIMIT $5`,
			p.WorkspaceID, p.SessionID, p.CursorCreatedAt, p.CursorID, p.PageSize+1,
		)
		if err != nil {
			return err
		}
		defer rows.Close()

		var collected []approvalRow
		for rows.Next() {
			r, err := scanApprovalRow(rows)
			if err != nil {
				return err
			}
			collected = append(collected, r)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		if len(collected) > p.PageSize {
			last := collected[p.PageSize-1]
			nextToken = connectx.EncodePageCursor(last.createdAt, last.id)
			collected = collected[:p.PageSize]
		}

		results = make([]*hubv1.ToolApproval, 0, len(collected))
		for i := range collected {
			results = append(results, collected[i].toProto())
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &ListPendingResult{
		Approvals:     results,
		NextPageToken: nextToken,
	}, nil
}

func (s *pgxStore) GetApproval(ctx context.Context, p GetApprovalParams) (*GetApprovalResult, error) {
	var result *GetApprovalResult

	err := db.WithScopeReadOnlyTx(ctx, s.pool, p.Scope, func(ctx context.Context, tx pgx.Tx) error {
		row, taskID, err := scanApprovalRowTask(tx.QueryRow(ctx, `
			SELECT
				ta.id, ta.workspace_id, ta.session_id, ta.message_block_id, ta.tool_id,
				ta.requested_by_device_id, ta.requested_by_user_id,
				ta.tool_name, ta.arguments_snapshot, ta.risk_reason, ta.status,
				ta.modified_arguments, ta.decision_note,
				ta.decided_by_device_id, ta.decided_by_user_id,
				ta.checkpoint_id, ta.expected_git_tree_sha, ta.expected_fencing_token,
				ta.approval_batch_id, ta.expires_at, ta.created_at, ta.decided_at,
				s.task_id
			FROM tool_approvals ta
			LEFT JOIN sessions s
				ON s.id = ta.session_id AND s.workspace_id = ta.workspace_id
			WHERE ta.workspace_id = $1 AND ta.id = $2`,
			p.WorkspaceID, p.ApprovalID,
		))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("approval not found"))
			}
			return err
		}

		approval := row.toProto()
		approval.TaskId = connectx.UUIDPtrString(taskID)
		approval.Decision = approvalDecisionFromDB(row.status)
		// Redact at read time as a defense-in-depth measure over persisted redaction.
		redactedArgs, _ := protocol.DefaultRedactor.RedactJSON([]byte(approval.GetArgumentsSnapshotJson()))
		approval.ArgumentsSnapshotJson = string(redactedArgs)
		if approval.GetModifiedArgumentsJson() != "" {
			redactedMod, _ := protocol.DefaultRedactor.RedactJSON([]byte(approval.GetModifiedArgumentsJson()))
			approval.ModifiedArgumentsJson = string(redactedMod)
		}

		var pending, total int32
		if row.approvalBatchID != nil {
			if err := tx.QueryRow(ctx, `
				SELECT count(*) FILTER (WHERE status = 'pending'), count(*)
				FROM tool_approvals
				WHERE workspace_id = $1 AND session_id = $2 AND approval_batch_id = $3`,
				p.WorkspaceID, row.sessionID, *row.approvalBatchID,
			).Scan(&pending, &total); err != nil {
				return err
			}
		} else {
			total = 1
			if row.status == "pending" {
				pending = 1
			}
		}

		result = &GetApprovalResult{
			Approval:          approval,
			BatchPendingCount: pending,
			BatchTotalCount:   total,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *pgxStore) ListSessionApprovals(ctx context.Context, p ListSessionApprovalsParams) (*ListSessionApprovalsResult, error) {
	if p.Scope.DeviceID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("ListSessionApprovals requires an authenticated executing device"))
	}
	var (
		results       []*hubv1.ToolApproval
		fence         *int64
		sessStatus    string
		sessionDevice *uuid.UUID
		nextToken     string
	)
	err := db.WithScopeReadOnlyTx(ctx, s.pool, p.Scope, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `
			SELECT status, execution_fencing_token, device_id
			FROM sessions
			WHERE workspace_id = $1 AND id = $2`,
			p.WorkspaceID, p.SessionID,
		).Scan(&sessStatus, &fence, &sessionDevice); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found"))
			}
			return err
		}
		var accessMode string
		if err := tx.QueryRow(ctx, `
			SELECT dw.access_mode
			FROM device_workspaces dw
			JOIN devices d ON d.id = dw.device_id
			WHERE dw.workspace_id = $1
			  AND dw.device_id = $2
			  AND d.status <> 'revoked'`,
			p.WorkspaceID, *p.Scope.DeviceID,
		).Scan(&accessMode); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodePermissionDenied, errors.New("device has no workspace grant"))
			}
			return err
		}
		if accessMode != "execute" {
			return connect.NewError(connect.CodePermissionDenied,
				fmt.Errorf("device access_mode %q cannot read approval recovery state", accessMode))
		}
		if sessionDevice == nil || *sessionDevice != *p.Scope.DeviceID {
			return connect.NewError(connect.CodePermissionDenied, errors.New("session is not assigned to this device"))
		}
		pageSize := p.PageSize
		if pageSize <= 0 {
			pageSize = maxPageSize
		}
		if pageSize > maxPageSize {
			pageSize = maxPageSize
		}
		rows, err := tx.Query(ctx, `
			SELECT
				ta.id, ta.workspace_id, ta.session_id, ta.message_block_id, ta.tool_id,
				ta.requested_by_device_id, ta.requested_by_user_id,
				ta.tool_name, ta.arguments_snapshot, ta.risk_reason, ta.status,
				ta.modified_arguments, ta.decision_note,
				ta.decided_by_device_id, ta.decided_by_user_id,
				ta.checkpoint_id, ta.expected_git_tree_sha, ta.expected_fencing_token,
				ta.approval_batch_id, ta.expires_at, ta.created_at, ta.decided_at,
				s.task_id
			FROM tool_approvals ta
			LEFT JOIN sessions s
				ON s.id = ta.session_id AND s.workspace_id = ta.workspace_id
			WHERE ta.workspace_id = $1
			  AND ta.session_id = $2
			  AND ($3::uuid IS NULL OR ta.approval_batch_id = $3::uuid)
			  AND ($5::timestamptz IS NULL OR (ta.created_at, ta.id) < ($5::timestamptz, $6::uuid))
			ORDER BY ta.created_at DESC, ta.id DESC
			LIMIT $4`,
			p.WorkspaceID, p.SessionID, p.BatchID, pageSize+1, p.CursorCreatedAt, p.CursorID,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		type scannedApproval struct {
			row    approvalRow
			taskID *uuid.UUID
		}
		var collected []scannedApproval
		for rows.Next() {
			row, taskID, err := scanApprovalRowTask(rows)
			if err != nil {
				return err
			}
			collected = append(collected, scannedApproval{row: row, taskID: taskID})
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(collected) > pageSize {
			last := collected[pageSize-1]
			nextToken = connectx.EncodePageCursor(last.row.createdAt, last.row.id)
			collected = collected[:pageSize]
		}
		for _, item := range collected {
			approval := item.row.toProto()
			approval.TaskId = connectx.UUIDPtrString(item.taskID)
			approval.Decision = approvalDecisionFromDB(item.row.status)
			redactedArgs, _ := protocol.DefaultRedactor.RedactJSON([]byte(approval.GetArgumentsSnapshotJson()))
			approval.ArgumentsSnapshotJson = string(redactedArgs)
			if approval.GetModifiedArgumentsJson() != "" {
				redactedMod, _ := protocol.DefaultRedactor.RedactJSON([]byte(approval.GetModifiedArgumentsJson()))
				approval.ModifiedArgumentsJson = string(redactedMod)
			}
			results = append(results, approval)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	var fenceValue int64
	if fence != nil {
		fenceValue = *fence
	}
	return &ListSessionApprovalsResult{
		Approvals:      results,
		ExecutionFence: fenceValue,
		SessionStatus:  sessStatus,
		NextPageToken:  nextToken,
	}, nil
}

func (s *pgxStore) ResolveApproval(ctx context.Context, p ResolveParams) (*ResolveResult, error) {
	var (
		resp        *hubv1.ResolveApprovalResponse
		wakeupEvent *BatchWakeupEvent
		replayed    bool
	)

	if err := ensureApprovalDecisionUser(ctx, p.Scope); err != nil {
		return nil, err
	}
	err := db.WithScopeTx(ctx, s.pool, p.Scope, func(ctx context.Context, tx pgx.Tx) error {
		if err := ensureWorkspaceWriteAccess(ctx, tx, p.Scope, p.WorkspaceID); err != nil {
			return err
		}

		if p.IdempotencyKey != "" {
			cached, hit, err := idempotency.AcquireHashed(ctx, tx, p.WorkspaceID, p.IdempotencyKey, "approval.ResolveApproval", p.RequestHash, s.now().UTC(), s.idempotencyTTL)
			if err != nil {
				return err
			}
			if hit {
				var out hubv1.ResolveApprovalResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return fmt.Errorf("unmarshal cached ResolveApproval response: %w", err)
				}
				resp = &out
				replayed = true
				// A retry after a commit that failed to publish the wakeup must
				// still deliver it; the event is reconstructed from durable rows
				// instead of being silently skipped by idempotency replay.
				if out.GetBatchWoken() {
					if ev, err := s.reconstructWakeupEventTx(ctx, tx, p.WorkspaceID, p.ApprovalID); err != nil {
						return err
					} else {
						wakeupEvent = ev
					}
				}
				return nil
			}
		}

		existing, err := scanApprovalRow(tx.QueryRow(ctx, `
			SELECT
				id, workspace_id, session_id, message_block_id, tool_id,
				requested_by_device_id, requested_by_user_id,
				tool_name, arguments_snapshot, risk_reason, status,
				modified_arguments, decision_note,
				decided_by_device_id, decided_by_user_id,
				checkpoint_id, expected_git_tree_sha, expected_fencing_token,
				approval_batch_id, expires_at, created_at, decided_at
			FROM tool_approvals
			WHERE workspace_id = $1 AND id = $2`,
			p.WorkspaceID, p.ApprovalID,
		))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("approval not found"))
			}
			return err
		}

		// Serialize concurrent resolutions on the same session so READ COMMITTED batch completion counts are linearizable.
		var (
			sessionTaskID   *uuid.UUID
			sessionStatus   string
			sessionFenceTok *int64
		)
		if err := tx.QueryRow(ctx, `
			SELECT task_id, status, execution_fencing_token
			FROM sessions
			WHERE id = $1 AND workspace_id = $2
			FOR UPDATE`,
			existing.sessionID, p.WorkspaceID,
		).Scan(&sessionTaskID, &sessionStatus, &sessionFenceTok); err != nil {
			return err
		}

		if p.Decision == hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED {
			inputSchema, execConfig, err := lookupToolPolicyMetadata(ctx, tx, p.WorkspaceID, existing.toolID, existing.toolName)
			if err != nil {
				return err
			}
			if err := ValidateModifiedArguments(existing.toolName, inputSchema, execConfig, p.ModifiedArgsJSON); err != nil {
				return connect.NewError(connect.CodeInvalidArgument, err)
			}
		}

		var modArgParam []byte
		if len(p.ModifiedArgsJSON) > 0 {
			modArgParam = p.ModifiedArgsJSON
		}

		casRow, casErr := scanApprovalRow(tx.QueryRow(ctx, `
			UPDATE tool_approvals
			SET status = $3,
			    modified_arguments = $4,
			    decision_note = $5,
			    decided_by_device_id = $6,
			    decided_by_user_id = $7,
			    decided_at = now()
			WHERE workspace_id = $1
			  AND id = $2
			  AND status = 'pending'
			  AND expires_at > now()
			RETURNING
				id, workspace_id, session_id, message_block_id, tool_id,
				requested_by_device_id, requested_by_user_id,
				tool_name, arguments_snapshot, risk_reason, status,
				modified_arguments, decision_note,
				decided_by_device_id, decided_by_user_id,
				checkpoint_id, expected_git_tree_sha, expected_fencing_token,
				approval_batch_id, expires_at, created_at, decided_at`,
			p.WorkspaceID, p.ApprovalID, p.TargetStatus, modArgParam, p.DecisionNote, p.DecidedByDeviceID, p.DecidedByUserID,
		))

		wonCAS := casErr == nil
		var finalRow approvalRow
		if wonCAS {
			finalRow = casRow
			// Claim protocol v1 creates the authorized claim row atomically at
			// batch creation, bound to the original arguments snapshot. A human
			// MODIFIED_APPROVED decision changes the effective execution
			// arguments, so rebind the still-authorized claim in the same
			// transaction as the CAS win. Legacy approvals (no claim row) and
			// idempotent/conflicting repeats (wonCAS=false) update zero rows and
			// never mutate a consumed or already-resolved claim.
			if p.TargetStatus == "modified_approved" {
				fingerprint, fpErr := protocol.RedactedJSONFingerprint(p.ModifiedArgsJSON)
				if fpErr != nil {
					return connect.NewError(connect.CodeInvalidArgument,
						fmt.Errorf("modified_arguments_json is not valid canonical JSON: %w", fpErr))
				}
				if _, err := tx.Exec(ctx, `
					UPDATE approval_execution_claims
					SET arguments_fingerprint = $2, updated_at = clock_timestamp()
					WHERE approval_id = $1
					  AND workspace_id = $3
					  AND session_id = $4
					  AND status = 'authorized'`,
					p.ApprovalID, fingerprint, p.WorkspaceID, finalRow.sessionID,
				); err != nil {
					return err
				}
			}
		} else {
			if !errors.Is(casErr, pgx.ErrNoRows) {
				return casErr
			}
			finalRow, err = scanApprovalRow(tx.QueryRow(ctx, `
				SELECT
					id, workspace_id, session_id, message_block_id, tool_id,
					requested_by_device_id, requested_by_user_id,
					tool_name, arguments_snapshot, risk_reason, status,
					modified_arguments, decision_note,
					decided_by_device_id, decided_by_user_id,
					checkpoint_id, expected_git_tree_sha, expected_fencing_token,
					approval_batch_id, expires_at, created_at, decided_at
				FROM tool_approvals
				WHERE workspace_id = $1 AND id = $2`,
				p.WorkspaceID, p.ApprovalID,
			))
			if err != nil {
				return err
			}
		}

		var remaining int32
		if finalRow.approvalBatchID != nil {
			if err := tx.QueryRow(ctx, `
				SELECT count(*)::int
				FROM tool_approvals
				WHERE workspace_id = $1
				  AND session_id = $2
				  AND approval_batch_id = $3
				  AND status = 'pending'`,
				p.WorkspaceID, finalRow.sessionID, *finalRow.approvalBatchID,
			).Scan(&remaining); err != nil {
				return err
			}
		} else if finalRow.status == "pending" {
			remaining = 1
		}

		batchWoken := false
		if wonCAS && remaining == 0 {
			batchWoken = true
			var batchApprovals []*hubv1.ToolApproval
			if finalRow.approvalBatchID != nil {
				rows, err := tx.Query(ctx, `
					SELECT
						id, workspace_id, session_id, message_block_id, tool_id,
						requested_by_device_id, requested_by_user_id,
						tool_name, arguments_snapshot, risk_reason, status,
						modified_arguments, decision_note,
						decided_by_device_id, decided_by_user_id,
						checkpoint_id, expected_git_tree_sha, expected_fencing_token,
						approval_batch_id, expires_at, created_at, decided_at
					FROM tool_approvals
					WHERE workspace_id = $1
					  AND session_id = $2
					  AND approval_batch_id = $3
					ORDER BY created_at ASC, id ASC`,
					p.WorkspaceID, finalRow.sessionID, *finalRow.approvalBatchID,
				)
				if err != nil {
					return err
				}
				for rows.Next() {
					r, err := scanApprovalRow(rows)
					if err != nil {
						rows.Close()
						return err
					}
					batchApprovals = append(batchApprovals, r.toProto())
				}
				rows.Close()
				if err := rows.Err(); err != nil {
					return err
				}
			} else {
				batchApprovals = []*hubv1.ToolApproval{finalRow.toProto()}
			}

			var sessionPending int32
			if err := tx.QueryRow(ctx, `
				SELECT count(*)::int
				FROM tool_approvals
				WHERE workspace_id = $1
				  AND session_id = $2
				  AND status = 'pending'`,
				p.WorkspaceID, finalRow.sessionID,
			).Scan(&sessionPending); err != nil {
				return err
			}
			if sessionPending == 0 && sessionStatus == "waiting_approval" {
				if _, err := tx.Exec(ctx, `
					UPDATE sessions
					SET status = 'active'
					WHERE id = $1 AND workspace_id = $2 AND status = 'waiting_approval'`,
					finalRow.sessionID, p.WorkspaceID,
				); err != nil {
					return err
				}
			}

			var batchUUID uuid.UUID
			if finalRow.approvalBatchID != nil {
				batchUUID = *finalRow.approvalBatchID
			}
			var expectedTree string
			if finalRow.expectedGitTreeSHA != nil {
				expectedTree = *finalRow.expectedGitTreeSHA
			}
			fencing := finalRow.expectedFencingToken
			if fencing == nil {
				fencing = sessionFenceTok
			}
			resolvedAt := s.now().UTC()
			if finalRow.decidedAt != nil {
				resolvedAt = finalRow.decidedAt.UTC()
			}
			wakeupEvent = &BatchWakeupEvent{
				WorkspaceID:     p.WorkspaceID,
				SessionID:       finalRow.sessionID,
				TaskID:          sessionTaskID,
				ApprovalBatchID: batchUUID,
				CheckpointID:    finalRow.checkpointID,
				ExpectedTreeSHA: expectedTree,
				FencingToken:    fencing,
				Approvals:       batchApprovals,
				ResolvedAt:      resolvedAt,
			}
		} else if !wonCAS && remaining == 0 && isRetryableResolvedStatus(p.TargetStatus, finalRow.status) {
			// The first request may have committed the decision and then failed
			// to publish the wakeup. A retry without an idempotency key still
			// loses the CAS; rebuild the wakeup from durable rows so SSE clients
			// can heal. This path performs no writes: claim/session mutations
			// only happen on the CAS winner.
			ev, rerr := s.reconstructWakeupEventTx(ctx, tx, p.WorkspaceID, p.ApprovalID)
			if rerr != nil {
				return rerr
			}
			wakeupEvent = ev
		}

		resp = &hubv1.ResolveApprovalResponse{
			Approval:                finalRow.toProto(),
			WonCas:                  wonCAS,
			RemainingPendingInBatch: remaining,
			BatchWoken:              batchWoken,
		}

		if p.IdempotencyKey != "" {
			payload, err := protojson.Marshal(resp)
			if err != nil {
				return err
			}
			if err := idempotency.CompletePayload(ctx, tx, p.WorkspaceID, p.IdempotencyKey, payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	return &ResolveResult{
		Response:    resp,
		WakeupEvent: wakeupEvent,
		Replayed:    replayed,
	}, nil
}

func (s *pgxStore) reconstructWakeupEventTx(ctx context.Context, tx pgx.Tx, workspaceID, approvalID uuid.UUID) (*BatchWakeupEvent, error) {
	finalRow, err := scanApprovalRow(tx.QueryRow(ctx, `
		SELECT
			id, workspace_id, session_id, message_block_id, tool_id,
			requested_by_device_id, requested_by_user_id,
			tool_name, arguments_snapshot, risk_reason, status,
			modified_arguments, decision_note,
			decided_by_device_id, decided_by_user_id,
			checkpoint_id, expected_git_tree_sha, expected_fencing_token,
			approval_batch_id, expires_at, created_at, decided_at
		FROM tool_approvals
		WHERE workspace_id = $1 AND id = $2`,
		workspaceID, approvalID,
	))
	if err != nil {
		return nil, err
	}

	var (
		sessionTaskID *uuid.UUID
		sessionStatus string
		sessionFence  *int64
	)
	if err := tx.QueryRow(ctx, `
		SELECT task_id, status, execution_fencing_token
		FROM sessions
		WHERE id = $1 AND workspace_id = $2`,
		finalRow.sessionID, workspaceID,
	).Scan(&sessionTaskID, &sessionStatus, &sessionFence); err != nil {
		return nil, err
	}

	var batchApprovals []*hubv1.ToolApproval
	if finalRow.approvalBatchID != nil {
		rows, err := tx.Query(ctx, `
			SELECT
				id, workspace_id, session_id, message_block_id, tool_id,
				requested_by_device_id, requested_by_user_id,
				tool_name, arguments_snapshot, risk_reason, status,
				modified_arguments, decision_note,
				decided_by_device_id, decided_by_user_id,
				checkpoint_id, expected_git_tree_sha, expected_fencing_token,
				approval_batch_id, expires_at, created_at, decided_at
			FROM tool_approvals
			WHERE workspace_id = $1 AND session_id = $2 AND approval_batch_id = $3
			ORDER BY created_at ASC, id ASC`,
			workspaceID, finalRow.sessionID, *finalRow.approvalBatchID,
		)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			r, err := scanApprovalRow(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			batchApprovals = append(batchApprovals, r.toProto())
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	} else {
		batchApprovals = []*hubv1.ToolApproval{finalRow.toProto()}
	}

	var batchUUID uuid.UUID
	if finalRow.approvalBatchID != nil {
		batchUUID = *finalRow.approvalBatchID
	}
	var expectedTree string
	if finalRow.expectedGitTreeSHA != nil {
		expectedTree = *finalRow.expectedGitTreeSHA
	}
	fencing := finalRow.expectedFencingToken
	if fencing == nil {
		fencing = sessionFence
	}
	resolvedAt := s.now().UTC()
	if finalRow.decidedAt != nil {
		resolvedAt = finalRow.decidedAt.UTC()
	}
	return &BatchWakeupEvent{
		WorkspaceID:     workspaceID,
		SessionID:       finalRow.sessionID,
		TaskID:          sessionTaskID,
		ApprovalBatchID: batchUUID,
		CheckpointID:    finalRow.checkpointID,
		ExpectedTreeSHA: expectedTree,
		FencingToken:    fencing,
		Approvals:       batchApprovals,
		ResolvedAt:      resolvedAt,
	}, nil
}

func (s *pgxStore) ReconcileExpiredApprovals(ctx context.Context, limit int32) ([]ExpiredApprovalSession, error) {
	var out []ExpiredApprovalSession
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		// Keep the global lock order identical to ResolveApproval and
		// ClaimApprovalExecution: sessions -> tool_approvals. Select candidate
		// expired approval ids without locking them, lock their sessions in id
		// order (skipping rows another transaction is resolving), and only then
		// expire approvals owned by the locked sessions.
		candidateRows, err := tx.Query(ctx, `
			SELECT a.id
			FROM tool_approvals a
			WHERE a.status = 'pending' AND a.expires_at <= clock_timestamp()
			ORDER BY a.expires_at, a.id
			LIMIT $1`, limit)
		if err != nil {
			return err
		}
		var candidateIDs []uuid.UUID
		for candidateRows.Next() {
			var id uuid.UUID
			if err := candidateRows.Scan(&id); err != nil {
				candidateRows.Close()
				return err
			}
			candidateIDs = append(candidateIDs, id)
		}
		candidateRows.Close()
		if err := candidateRows.Err(); err != nil {
			return err
		}

		if len(candidateIDs) > 0 {
			sessionRows, err := tx.Query(ctx, `
				SELECT s.id
				FROM sessions s
				WHERE EXISTS (
					SELECT 1 FROM tool_approvals a
					WHERE a.id = ANY($1::uuid[]) AND a.session_id = s.id
				)
				ORDER BY s.id
				FOR UPDATE OF s SKIP LOCKED`, candidateIDs)
			if err != nil {
				return err
			}
			var lockedSessionIDs []uuid.UUID
			for sessionRows.Next() {
				var id uuid.UUID
				if err := sessionRows.Scan(&id); err != nil {
					sessionRows.Close()
					return err
				}
				lockedSessionIDs = append(lockedSessionIDs, id)
			}
			sessionRows.Close()
			if err := sessionRows.Err(); err != nil {
				return err
			}

			if len(lockedSessionIDs) > 0 {
				if _, err := tx.Exec(ctx, `
					UPDATE tool_approvals a
					SET status = 'expired', decided_at = clock_timestamp()
					WHERE a.id = ANY($1::uuid[])
					  AND a.session_id = ANY($2::uuid[])
					  AND a.status = 'pending'
					  AND a.expires_at <= clock_timestamp()`,
					candidateIDs, lockedSessionIDs); err != nil {
					return err
				}
			}
		}

		rows, err := tx.Query(ctx, `
			UPDATE sessions s
			SET status = 'active'
			WHERE s.id IN (
				SELECT x.id FROM sessions x
				WHERE x.status = 'waiting_approval'
				  AND NOT EXISTS (
				      SELECT 1 FROM tool_approvals a
				      WHERE a.session_id = x.id AND a.status = 'pending'
				  )
				ORDER BY x.id
				FOR UPDATE SKIP LOCKED
				LIMIT $1
			)
			RETURNING s.id, s.workspace_id, s.task_id`, limit)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var rec ExpiredApprovalSession
			if err := rows.Scan(&rec.SessionID, &rec.WorkspaceID, &rec.TaskID); err != nil {
				return err
			}
			out = append(out, rec)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// isRetryableResolvedStatus reports whether a CAS-losing ResolveApproval
// request matches the durable resolved decision and can safely re-publish the
// batch wakeup. Pending/expired/cancelled rows are never treated as retries.
func isRetryableResolvedStatus(targetStatus, persistedStatus string) bool {
	if targetStatus != persistedStatus {
		return false
	}
	switch persistedStatus {
	case "approved", "modified_approved", "rejected":
		return true
	default:
		return false
	}
}
