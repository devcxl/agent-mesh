package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
)

const (
	maxWorktreeNameLen       = 128
	maxWorktreePathLen       = 4096
	maxWorktreeBranchLen     = 255
	minWorktreeCommitSHALen  = 7
	maxWorktreeCommitSHALen  = 64
	maxListWorktreesPageSize = 500
)

// RegisterWorktree records a device-local checkout. It is the missing first-run
// step between joining the mesh and starting an agent-node process: the node
// requires a real worktree UUID, and the Hub previously had no production path
// to create one.
//
// The RPC is device-scoped and idempotent. Re-registering the same
// (device, local_path) updates metadata and reactivates the row; replaying the
// same idempotency key returns the cached response without a second write.
func (s *Server) RegisterWorktree(
	ctx context.Context,
	req *connect.Request[hubv1.RegisterWorktreeRequest],
) (*connect.Response[hubv1.RegisterWorktreeResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, "")
	if err != nil {
		return nil, err
	}
	if scope.DeviceID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("device actor required to register a worktree"))
	}

	name := strings.TrimSpace(req.Msg.GetName())
	switch {
	case name == "":
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("name is required"))
	case len(name) > maxWorktreeNameLen:
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("name exceeds %d characters", maxWorktreeNameLen))
	}
	localPath := strings.TrimSpace(req.Msg.GetLocalPath())
	switch {
	case localPath == "":
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("local_path is required"))
	case len(localPath) > maxWorktreePathLen:
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("local_path exceeds %d characters", maxWorktreePathLen))
	case strings.ContainsAny(localPath, "\r\n\x00"):
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("local_path contains control characters"))
	}
	branchName := strings.TrimSpace(req.Msg.GetBranchName())
	if branchName == "" || len(branchName) > maxWorktreeBranchLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("branch_name must be 1-%d characters", maxWorktreeBranchLen))
	}
	baseBranch := strings.TrimSpace(req.Msg.GetBaseBranch())
	if baseBranch == "" || len(baseBranch) > maxWorktreeBranchLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("base_branch must be 1-%d characters", maxWorktreeBranchLen))
	}
	baseSHA := strings.TrimSpace(req.Msg.GetBaseCommitSha())
	if !isHexCommitSHA(baseSHA) {
		return nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("base_commit_sha must be %d-%d hex characters", minWorktreeCommitSHALen, maxWorktreeCommitSHALen))
	}

	var worktreeID *uuid.UUID
	if raw := strings.TrimSpace(req.Msg.GetWorktreeId()); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid worktree_id"))
		}
		worktreeID = &parsed
	}

	idemKey := strings.TrimSpace(req.Msg.GetIdempotencyKey())
	if err := idempotency.ValidateKey(idemKey); err != nil {
		return nil, err
	}

	reqHash := connectx.HashPipeStrings("RegisterWorktree", scope.DeviceID.String(), scope.WorkspaceID.String(),
		worktreeIDString(worktreeID), name, localPath, branchName, baseBranch, baseSHA, fmt.Sprintf("%v", req.Msg.GetIsMain()))

	var (
		resp    *hubv1.RegisterWorktreeResponse
		created bool
	)
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if idemKey != "" {
			cached, hit, err := s.claimIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, "hub.RegisterWorktree", reqHash)
			if err != nil {
				return err
			}
			if hit {
				var out hubv1.RegisterWorktreeResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return err
				}
				resp = &out
				return nil
			}
		}

		var row *hubv1.Worktree
		if worktreeID != nil {
			row, err = updateWorktreeTx(ctx, tx, *scope.WorkspaceID, *scope.DeviceID, *worktreeID,
				name, localPath, branchName, baseBranch, baseSHA, req.Msg.GetIsMain())
			if err != nil {
				return err
			}
		} else {
			var inserted bool
			row, inserted, err = upsertWorktreeTx(ctx, tx, *scope.WorkspaceID, *scope.DeviceID,
				name, localPath, branchName, baseBranch, baseSHA, req.Msg.GetIsMain())
			if err != nil {
				return err
			}
			created = inserted
		}

		out := &hubv1.RegisterWorktreeResponse{Worktree: row, Created: created}
		if idemKey != "" {
			payload, err := protojson.Marshal(out)
			if err != nil {
				return err
			}
			if err := s.completeIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, payload); err != nil {
				return err
			}
		}
		resp = out
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "register worktree")
	}
	return connect.NewResponse(resp), nil
}

// ListWorktrees returns worktrees owned by one device (default: the caller's
// device). Inactive rows are hidden unless requested.
func (s *Server) ListWorktrees(
	ctx context.Context,
	req *connect.Request[hubv1.ListWorktreesRequest],
) (*connect.Response[hubv1.ListWorktreesResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, "")
	if err != nil {
		return nil, err
	}

	deviceID := scope.DeviceID
	if raw := strings.TrimSpace(req.Msg.GetDeviceId()); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid device_id"))
		}
		// A device actor may only list its own worktrees; a user actor (desktop
		// web) may inspect any device in the workspace.
		if scope.DeviceID != nil && parsed != *scope.DeviceID {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("device may only list its own worktrees"))
		}
		deviceID = &parsed
	}
	if deviceID == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("device_id is required when the caller has no device scope"))
	}

	q := `
		SELECT id, workspace_id, device_id, name, local_path, branch_name,
		       base_branch, base_commit_sha, is_main, status, created_at, updated_at
		FROM worktrees
		WHERE workspace_id = $1 AND device_id = $2`
	if !req.Msg.GetIncludeInactive() {
		q += ` AND status = 'active'`
	}
	q += ` ORDER BY is_main DESC, created_at ASC, id ASC LIMIT $3`

	var rows []*hubv1.Worktree
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		result, err := tx.Query(ctx, q, *scope.WorkspaceID, *deviceID, maxListWorktreesPageSize)
		if err != nil {
			return err
		}
		defer result.Close()
		for result.Next() {
			row, err := scanWorktree(result)
			if err != nil {
				return err
			}
			rows = append(rows, row)
		}
		return result.Err()
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "list worktrees")
	}
	return connect.NewResponse(&hubv1.ListWorktreesResponse{Worktrees: rows}), nil
}

func updateWorktreeTx(ctx context.Context, tx pgx.Tx, workspaceID, deviceID, worktreeID uuid.UUID,
	name, localPath, branchName, baseBranch, baseSHA string, isMain bool,
) (*hubv1.Worktree, error) {
	const q = `
		UPDATE worktrees
		SET name = $4, local_path = $5, branch_name = $6, base_branch = $7,
		    base_commit_sha = $8, is_main = $9, status = 'active', updated_at = now()
		WHERE id = $1 AND workspace_id = $2 AND device_id = $3
		RETURNING id, workspace_id, device_id, name, local_path, branch_name,
		          base_branch, base_commit_sha, is_main, status, created_at, updated_at`
	row, err := scanWorktree(tx.QueryRow(ctx, q, worktreeID, workspaceID, deviceID,
		name, localPath, branchName, baseBranch, baseSHA, isMain))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("worktree not found for this device"))
	}
	if err != nil {
		return nil, err
	}
	return row, nil
}

// upsertWorktreeTx uses (device_id, local_path) as the natural key. xmax = 0
// reports whether this statement inserted the row, so callers can distinguish
// first registration from an idempotent re-register.
func upsertWorktreeTx(ctx context.Context, tx pgx.Tx, workspaceID, deviceID uuid.UUID,
	name, localPath, branchName, baseBranch, baseSHA string, isMain bool,
) (*hubv1.Worktree, bool, error) {
	const q = `
		INSERT INTO worktrees (
			workspace_id, device_id, name, local_path, branch_name, base_branch,
			base_commit_sha, is_main, status
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 'active')
		ON CONFLICT (device_id, local_path) DO UPDATE
		SET name = EXCLUDED.name,
		    branch_name = EXCLUDED.branch_name,
		    base_branch = EXCLUDED.base_branch,
		    base_commit_sha = EXCLUDED.base_commit_sha,
		    is_main = EXCLUDED.is_main,
		    status = 'active',
		    updated_at = now()
		RETURNING id, workspace_id, device_id, name, local_path, branch_name,
		          base_branch, base_commit_sha, is_main, status, created_at, updated_at,
		          (xmax = 0) AS inserted`
	var (
		id, wsID, devID          uuid.UUID
		nameCol, pathCol         string
		branchCol, baseBranchCol string
		baseSHACol, statusCol    string
		isMainCol, inserted      bool
		createdAt, updatedAt     time.Time
	)
	err := tx.QueryRow(ctx, q,
		workspaceID, deviceID, name, localPath, branchName, baseBranch, baseSHA, isMain,
	).Scan(&id, &wsID, &devID, &nameCol, &pathCol, &branchCol, &baseBranchCol,
		&baseSHACol, &isMainCol, &statusCol, &createdAt, &updatedAt, &inserted)
	if err != nil {
		return nil, false, err
	}
	return &hubv1.Worktree{
		Id:            id.String(),
		WorkspaceId:   wsID.String(),
		DeviceId:      devID.String(),
		Name:          nameCol,
		LocalPath:     pathCol,
		BranchName:    branchCol,
		BaseBranch:    baseBranchCol,
		BaseCommitSha: baseSHACol,
		IsMain:        isMainCol,
		Status:        statusCol,
		CreatedAt:     timestamppb.New(createdAt),
		UpdatedAt:     timestamppb.New(updatedAt),
	}, inserted, nil
}

type worktreeScanner interface {
	Scan(dest ...any) error
}

func scanWorktree(s worktreeScanner) (*hubv1.Worktree, error) {
	var (
		id, workspaceID, deviceID uuid.UUID
		name, localPath           string
		branchName, baseBranch    string
		baseSHA, status           string
		isMain                    bool
		createdAt, updatedAt      time.Time
	)
	err := s.Scan(&id, &workspaceID, &deviceID, &name, &localPath, &branchName,
		&baseBranch, &baseSHA, &isMain, &status, &createdAt, &updatedAt)
	if err != nil {
		return nil, err
	}
	return &hubv1.Worktree{
		Id:            id.String(),
		WorkspaceId:   workspaceID.String(),
		DeviceId:      deviceID.String(),
		Name:          name,
		LocalPath:     localPath,
		BranchName:    branchName,
		BaseBranch:    baseBranch,
		BaseCommitSha: baseSHA,
		IsMain:        isMain,
		Status:        status,
		CreatedAt:     timestamppb.New(createdAt),
		UpdatedAt:     timestamppb.New(updatedAt),
	}, nil
}

func isHexCommitSHA(s string) bool {
	if len(s) < minWorktreeCommitSHALen || len(s) > maxWorktreeCommitSHALen {
		return false
	}
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f', r >= 'A' && r <= 'F':
		default:
			return false
		}
	}
	return true
}

func worktreeIDString(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}
