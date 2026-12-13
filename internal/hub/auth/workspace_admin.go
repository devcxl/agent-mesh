package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/audit"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	// maxWorkspaceNameLen matches the workspaces.name VARCHAR(128) column.
	maxWorkspaceNameLen = 128
)

// UpdateWorkspace applies a partial owner/admin update to a workspace.
//
// The workspaces RLS update policy admits any workspace writer (including plain
// members), so the owner/admin requirement is enforced explicitly here after
// locking the row. Optional request fields only mutate when their presence is
// set; validation happens before any write so a rejected request leaves the row
// untouched.
func (s *Service) UpdateWorkspace(
	ctx context.Context,
	req *connect.Request[authv1.UpdateWorkspaceRequest],
) (*connect.Response[authv1.UpdateWorkspaceResponse], error) {
	p, ok := PrincipalFromContext(ctx)
	if !ok || !p.IsUser || p.UserID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("authenticated user required"))
	}
	wsID, err := resolveWorkspaceMutationID(p.WorkspaceID, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	idemKey := strings.TrimSpace(req.Msg.GetIdempotencyKey())
	if len(idemKey) > idempotency.MaxKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("idempotency_key exceeds %d characters", idempotency.MaxKeyLen))
	}

	// Validate a git credential binding before the write transaction. The
	// helper runs in a system tx (workspace RLS hides global secrets) but checks
	// workspace owner/admin first, so unauthorized callers learn nothing.
	if req.Msg.GitSecretId != nil {
		if raw := strings.TrimSpace(req.Msg.GetGitSecretId()); raw != "" {
			secretID, err := uuid.Parse(raw)
			if err != nil || secretID == uuid.Nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid git_secret_id"))
			}
			if err := s.validateWorkspaceGitSecretUpdate(ctx, *p.UserID, wsID, secretID); err != nil {
				return nil, err
			}
		}
	}

	scope := db.Scope{UserID: p.UserID, WorkspaceID: &wsID}
	var resp authv1.UpdateWorkspaceResponse
	var rpcErr error

	txErr := db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		// RBAC first: SELECT ... FOR UPDATE also evaluates the UPDATE RLS policy,
		// which admits plain writers but not viewers, so a viewer would otherwise
		// observe NotFound instead of PermissionDenied.
		if _, err := requireWorkspaceAdminTx(ctx, tx, wsID, *p.UserID); err != nil {
			rpcErr = err
			return nil
		}
		q := db.New(tx)
		current, err := q.AdminGetWorkspaceForUpdate(ctx, pgUUID(wsID))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				rpcErr = connect.NewError(connect.CodeNotFound, errors.New("workspace not found"))
				return nil
			}
			return err
		}
		if current.Status == "deleted" {
			rpcErr = connect.NewError(connect.CodeFailedPrecondition, errors.New("workspace is deleted"))
			return nil
		}

		params, err := updateWorkspaceParams(current, req.Msg)
		if err != nil {
			rpcErr = err
			return nil
		}
		if idemKey != "" {
			replayed, err := idempotency.Acquire(ctx, tx, wsID, idemKey, "auth.update_workspace", req.Msg, &resp, s.now(), idempotency.DefaultTTL)
			if err != nil {
				var connectErr *connect.Error
				if errors.As(err, &connectErr) {
					rpcErr = connectErr
					return nil
				}
				return err
			}
			if replayed {
				return nil
			}
		}

		updated, err := q.AdminUpdateWorkspace(ctx, params)
		if err != nil {
			return err
		}
		resp.Workspace, err = workspaceRecordToProto(updated)
		if err != nil {
			return err
		}
		if err := audit.RecordTx(ctx, tx, audit.Event{
			WorkspaceID:  &wsID,
			Source:       audit.SourceWorkspace,
			EventType:    "workspace.updated",
			Actor:        audit.UserActor(*p.UserID),
			ResourceType: "workspace",
			ResourceID:   &wsID,
			Summary:      "workspace updated",
			Payload:      map[string]any{"name": updated.Name, "status": updated.Status},
			RequestID:    idemKey,
		}); err != nil {
			return err
		}
		if idemKey != "" {
			return idempotency.Complete(ctx, tx, wsID, idemKey, &resp)
		}
		return nil
	})
	if txErr != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("update workspace failed: %w", txErr))
	}
	if rpcErr != nil {
		return nil, rpcErr
	}
	return connect.NewResponse(&resp), nil
}

// ArchiveWorkspace moves active <-> archived. Archiving is rejected while any
// non-terminal session (queued/active/waiting_approval/paused) exists so a
// workspace never goes read-only underneath a running turn. Unarchiving an
// already active workspace is an idempotent no-op.
func (s *Service) ArchiveWorkspace(
	ctx context.Context,
	req *connect.Request[authv1.ArchiveWorkspaceRequest],
) (*connect.Response[authv1.ArchiveWorkspaceResponse], error) {
	p, ok := PrincipalFromContext(ctx)
	if !ok || !p.IsUser || p.UserID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("authenticated user required"))
	}
	wsID, err := resolveWorkspaceMutationID(p.WorkspaceID, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Msg.GetWorkspaceId()) == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace_id is required"))
	}
	idemKey := strings.TrimSpace(req.Msg.GetIdempotencyKey())
	if len(idemKey) > idempotency.MaxKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("idempotency_key exceeds %d characters", idempotency.MaxKeyLen))
	}

	scope := db.Scope{UserID: p.UserID, WorkspaceID: &wsID}
	archive := req.Msg.GetArchive()
	var resp authv1.ArchiveWorkspaceResponse
	var rpcErr error

	txErr := db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := requireWorkspaceAdminTx(ctx, tx, wsID, *p.UserID); err != nil {
			rpcErr = err
			return nil
		}
		q := db.New(tx)
		current, err := q.AdminGetWorkspaceForUpdate(ctx, pgUUID(wsID))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				rpcErr = connect.NewError(connect.CodeNotFound, errors.New("workspace not found"))
				return nil
			}
			return err
		}
		if current.Status == "deleted" {
			rpcErr = connect.NewError(connect.CodeFailedPrecondition, errors.New("workspace is deleted"))
			return nil
		}

		targetStatus := current.Status
		if archive {
			if current.Status != "archived" {
				nonTerminal, err := q.AdminCountNonTerminalSessions(ctx, pgUUID(wsID))
				if err != nil {
					return err
				}
				if nonTerminal > 0 {
					rpcErr = connect.NewError(connect.CodeFailedPrecondition,
						fmt.Errorf("workspace has %d non-terminal session(s); finish or abort them before archiving", nonTerminal))
					return nil
				}
				targetStatus = "archived"
			}
		} else if current.Status == "archived" {
			targetStatus = "active"
		}

		if idemKey != "" {
			replayed, err := idempotency.Acquire(ctx, tx, wsID, idemKey, "auth.archive_workspace", req.Msg, &resp, s.now(), idempotency.DefaultTTL)
			if err != nil {
				var connectErr *connect.Error
				if errors.As(err, &connectErr) {
					rpcErr = connectErr
					return nil
				}
				return err
			}
			if replayed {
				return nil
			}
		}

		updated := current
		if targetStatus != current.Status {
			updated, err = q.AdminSetWorkspaceStatus(ctx, db.AdminSetWorkspaceStatusParams{
				ID:     pgUUID(wsID),
				Status: targetStatus,
			})
			if err != nil {
				return err
			}
			eventType := "workspace.archived"
			if targetStatus == "active" {
				eventType = "workspace.unarchived"
			}
			if err := audit.RecordTx(ctx, tx, audit.Event{
				WorkspaceID:  &wsID,
				Source:       audit.SourceWorkspace,
				EventType:    eventType,
				Actor:        audit.UserActor(*p.UserID),
				ResourceType: "workspace",
				ResourceID:   &wsID,
				Summary:      eventType,
				Payload:      map[string]any{"status": targetStatus},
				RequestID:    idemKey,
			}); err != nil {
				return err
			}
		}
		resp.Workspace, err = workspaceRecordToProto(updated)
		if err != nil {
			return err
		}
		if idemKey != "" {
			return idempotency.Complete(ctx, tx, wsID, idemKey, &resp)
		}
		return nil
	})
	if txErr != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("archive workspace failed: %w", txErr))
	}
	if rpcErr != nil {
		return nil, rpcErr
	}
	return connect.NewResponse(&resp), nil
}

// resolveWorkspaceMutationID mirrors resolveRequiredWorkspaceID but reports a
// header/body scope mismatch as PermissionDenied instead of InvalidArgument.
func resolveWorkspaceMutationID(ctxWS *uuid.UUID, bodyWS string) (uuid.UUID, error) {
	b := strings.TrimSpace(bodyWS)
	if b != "" {
		id, err := uuid.Parse(b)
		if err != nil || id == uuid.Nil {
			return uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workspace_id"))
		}
		if ctxWS != nil && *ctxWS != id {
			return uuid.Nil, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
		}
		return id, nil
	}
	if ctxWS != nil && *ctxWS != uuid.Nil {
		return *ctxWS, nil
	}
	return uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace_id is required"))
}

// requireWorkspaceAdminTx rejects callers that are not owner/admin of wsID.
func requireWorkspaceAdminTx(ctx context.Context, tx pgx.Tx, wsID, userID uuid.UUID) (string, error) {
	var role string
	err := tx.QueryRow(ctx,
		`SELECT role FROM workspace_members WHERE workspace_id = $1 AND user_id = $2`,
		wsID, userID,
	).Scan(&role)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", connect.NewError(connect.CodePermissionDenied, errors.New("caller is not a member of workspace"))
		}
		return "", err
	}
	if role != "owner" && role != "admin" {
		return "", connect.NewError(connect.CodePermissionDenied, errors.New("only workspace owner or admin can update the workspace"))
	}
	return role, nil
}

// validateWorkspaceGitSecretUpdate re-checks caller RBAC and secret ownership in
// a system transaction because workspace-scoped RLS hides global secrets from
// every non-system caller.
func (s *Service) validateWorkspaceGitSecretUpdate(ctx context.Context, callerID, wsID, secretID uuid.UUID) error {
	var rpcErr error
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := requireWorkspaceAdminTx(ctx, tx, wsID, callerID); err != nil {
			rpcErr = err
			return nil
		}
		if err := validateWorkspaceGitSecretTx(ctx, tx, callerID, wsID, secretID); err != nil {
			rpcErr = err
			return nil
		}
		return nil
	})
	if err != nil {
		return connect.NewError(connect.CodeInternal, fmt.Errorf("validate git secret: %w", err))
	}
	return rpcErr
}

// updateWorkspaceParams merges the current row with present request fields and
// validates the result. It never writes; the caller applies the merge.
func updateWorkspaceParams(current db.Workspace, msg *authv1.UpdateWorkspaceRequest) (db.AdminUpdateWorkspaceParams, error) {
	params := db.AdminUpdateWorkspaceParams{
		ID:                    current.ID,
		Name:                  current.Name,
		Description:           current.Description,
		RepoUrl:               current.RepoUrl,
		DefaultBranch:         current.DefaultBranch,
		GitSecretID:           current.GitSecretID,
		SystemPrompt:          current.SystemPrompt,
		Settings:              current.Settings,
		WorkspaceMode:         current.WorkspaceMode,
		MonthlyBudgetUsd:      current.MonthlyBudgetUsd,
		MaxConcurrentSessions: current.MaxConcurrentSessions,
	}

	if msg.Name != nil {
		name := strings.TrimSpace(msg.GetName())
		if name == "" {
			return db.AdminUpdateWorkspaceParams{}, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace name must not be empty"))
		}
		if len(name) > maxWorkspaceNameLen {
			return db.AdminUpdateWorkspaceParams{}, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("workspace name exceeds %d characters", maxWorkspaceNameLen))
		}
		params.Name = name
	}
	if msg.Description != nil {
		params.Description = nullableString(msg.GetDescription())
	}
	if msg.RepoUrl != nil {
		params.RepoUrl = nullableString(msg.GetRepoUrl())
	}
	if msg.DefaultBranch != nil {
		branch := strings.TrimSpace(msg.GetDefaultBranch())
		if branch == "" {
			return db.AdminUpdateWorkspaceParams{}, connect.NewError(connect.CodeInvalidArgument, errors.New("default_branch must not be empty"))
		}
		if len(branch) > maxWorkspaceNameLen {
			return db.AdminUpdateWorkspaceParams{}, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("default_branch exceeds %d characters", maxWorkspaceNameLen))
		}
		params.DefaultBranch = branch
	}
	if msg.GitSecretId != nil {
		raw := strings.TrimSpace(msg.GetGitSecretId())
		if raw == "" {
			params.GitSecretID = pgtype.UUID{}
		} else {
			id, err := uuid.Parse(raw)
			if err != nil || id == uuid.Nil {
				return db.AdminUpdateWorkspaceParams{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid git_secret_id"))
			}
			params.GitSecretID = pgUUID(id)
		}
	}
	if msg.SystemPrompt != nil {
		params.SystemPrompt = nullableString(msg.GetSystemPrompt())
	}
	if msg.SettingsJson != nil {
		settingsJSON := strings.TrimSpace(msg.GetSettingsJson())
		if settingsJSON == "" {
			settingsJSON = "{}"
		}
		if !json.Valid([]byte(settingsJSON)) {
			return db.AdminUpdateWorkspaceParams{}, connect.NewError(connect.CodeInvalidArgument, errors.New("settings_json must be valid JSON"))
		}
		params.Settings = []byte(settingsJSON)
	}
	if msg.WorkspaceMode != nil {
		switch msg.GetWorkspaceMode() {
		case authv1.WorkspaceMode_WORKSPACE_MODE_PERSONAL:
			params.WorkspaceMode = "personal"
		case authv1.WorkspaceMode_WORKSPACE_MODE_TEAM:
			params.WorkspaceMode = "team"
		default:
			return db.AdminUpdateWorkspaceParams{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workspace_mode"))
		}
	}
	if msg.MonthlyBudgetUsd != nil {
		budgetStr := strings.TrimSpace(msg.GetMonthlyBudgetUsd())
		if budgetStr == "" {
			params.MonthlyBudgetUsd = pgtype.Numeric{}
		} else {
			amt, err := protocol.ParseUSD(budgetStr)
			if err != nil {
				return db.AdminUpdateWorkspaceParams{}, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid monthly_budget_usd: %w", err))
			}
			if amt < 0 {
				return db.AdminUpdateWorkspaceParams{}, connect.NewError(connect.CodeInvalidArgument, errors.New("monthly_budget_usd must be non-negative"))
			}
			params.MonthlyBudgetUsd = amt.ToPGNumeric()
		}
	}
	if msg.MaxConcurrentSessions != nil {
		maxSessions := msg.GetMaxConcurrentSessions()
		if maxSessions < 1 || maxSessions > 200 {
			return db.AdminUpdateWorkspaceParams{}, connect.NewError(connect.CodeInvalidArgument, errors.New("max_concurrent_sessions must be between 1 and 200"))
		}
		params.MaxConcurrentSessions = maxSessions
	}
	return params, nil
}

// workspaceRecordToProto projects a sqlc workspaces row into the public proto.
func workspaceRecordToProto(w db.Workspace) (*authv1.Workspace, error) {
	var monthlyBudget, spent string
	if w.MonthlyBudgetUsd.Valid {
		amt, err := protocol.FromPGNumeric(w.MonthlyBudgetUsd)
		if err != nil {
			return nil, fmt.Errorf("convert monthly_budget_usd: %w", err)
		}
		monthlyBudget = amt.String()
	}
	if w.BudgetPeriodSpentUsd.Valid {
		amt, err := protocol.FromPGNumeric(w.BudgetPeriodSpentUsd)
		if err != nil {
			return nil, fmt.Errorf("convert budget_period_spent_usd: %w", err)
		}
		spent = amt.String()
	} else {
		spent = protocol.USDAmount(0).String()
	}
	return &authv1.Workspace{
		Id:                    uuid.UUID(w.ID.Bytes).String(),
		Name:                  w.Name,
		Description:           derefString(w.Description),
		RepoUrl:               derefString(w.RepoUrl),
		DefaultBranch:         w.DefaultBranch,
		GitSecretId:           uuidPtrToString(pgUUIDToPtr(w.GitSecretID)),
		SystemPrompt:          derefString(w.SystemPrompt),
		SettingsJson:          string(w.Settings),
		Status:                workspaceStatusToProto(w.Status),
		OwnerUserId:           uuidPtrToString(pgUUIDToPtr(w.OwnerUserID)),
		WorkspaceMode:         workspaceModeToProto(w.WorkspaceMode),
		TagVocabVersion:       w.TagVocabVersion,
		MonthlyBudgetUsd:      monthlyBudget,
		BudgetPeriodStart:     timestamppb.New(w.BudgetPeriodStart.Time),
		BudgetPeriodSpentUsd:  spent,
		MaxConcurrentSessions: w.MaxConcurrentSessions,
		CreatedAt:             timestamppb.New(w.CreatedAt.Time),
		UpdatedAt:             timestamppb.New(w.UpdatedAt.Time),
	}, nil
}

// pgUUIDToPtr converts a nullable pgtype.UUID to *uuid.UUID for the public
// workspace projection. pgUUID lives in passkey_store.go.
func pgUUIDToPtr(id pgtype.UUID) *uuid.UUID {
	if !id.Valid {
		return nil
	}
	parsed := uuid.UUID(id.Bytes)
	return &parsed
}
