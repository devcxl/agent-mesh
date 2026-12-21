package gateway

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
)

const (
	defaultListCheckpointsPageSize = 50
	maxListCheckpointsPageSize     = 200
)

// checkpointsCursor is the decoded form of an opaque page token. Ordering is
// (created_at DESC, id DESC); the cursor is the last row of the previous page.
type checkpointsCursor struct {
	CreatedAt time.Time `json:"t"`
	ID        uuid.UUID `json:"id"`
}

// ListCheckpoints returns one page of a session's restorable checkpoints.
// Checkpoints are scoped to the authenticated workspace (RLS + explicit
// workspace filter), ordered newest-first by (created_at DESC, id DESC), and
// paginated with an opaque (created_at, id) keyset cursor. Safety snapshots are
// hidden unless include_safety_snapshots is set.
func (s *Server) ListCheckpoints(
	ctx context.Context,
	req *connect.Request[hubv1.ListCheckpointsRequest],
) (*connect.Response[hubv1.ListCheckpointsResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	if scope.WorkspaceID == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace scope is required"))
	}
	wsID := *scope.WorkspaceID

	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}
	worktreeID, err := connectx.ParseOptionalUUID(req.Msg.GetWorktreeId(), "worktree_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	limit := int(req.Msg.GetPageSize())
	if limit < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("page_size must be non-negative"))
	}
	if limit == 0 {
		limit = defaultListCheckpointsPageSize
	}
	if limit > maxListCheckpointsPageSize {
		limit = maxListCheckpointsPageSize
	}

	cursor, err := decodeCheckpointsPageToken(req.Msg.GetPageToken())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	var (
		checkpoints []*hubv1.Checkpoint
		nextToken   string
	)
	err = db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		// Validate session within the workspace. RLS makes this fail closed for
		// sessions outside the authenticated workspace.
		var sessionWorktree *uuid.UUID
		if err := tx.QueryRow(ctx, `
			SELECT worktree_id
			FROM sessions
			WHERE id = $1 AND workspace_id = $2`,
			sessionID, wsID,
		).Scan(&sessionWorktree); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found"))
			}
			return err
		}
		// Validate an explicit worktree filter belongs to the workspace so a
		// foreign worktree id cannot be used to probe other tenants.
		if worktreeID != nil {
			var exists bool
			if err := tx.QueryRow(ctx, `
				SELECT EXISTS (
					SELECT 1 FROM worktrees WHERE id = $1 AND workspace_id = $2
				)`,
				*worktreeID, wsID,
			).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return connect.NewError(connect.CodeNotFound, errors.New("worktree not found"))
			}
		}

		var (
			cursorTime *time.Time
			cursorID   *uuid.UUID
		)
		if cursor != nil {
			cursorTime = &cursor.CreatedAt
			cursorID = &cursor.ID
		}

		rows, err := tx.Query(ctx, `
			SELECT
				id, workspace_id, session_id, message_id, worktree_id,
				parent_checkpoint_id, label, git_head_sha, git_tree_sha, git_ref_name,
				diff_attachment_id, agent_state, git_branch_name, git_head_detached,
				git_stage_tree_sha, is_safety_snapshot, session_summary_snapshot,
				compacted_up_to_message_id_snapshot, bundle_attachment_id, ref_status, created_at
			FROM checkpoints
			WHERE workspace_id = $1
			  AND session_id = $2
			  AND ($3::uuid IS NULL OR worktree_id = $3::uuid)
			  AND ($4::boolean OR is_safety_snapshot = false)
			  AND ($5::timestamptz IS NULL OR (created_at, id) < ($5::timestamptz, $6::uuid))
			ORDER BY created_at DESC, id DESC
			LIMIT $7`,
			wsID, sessionID, worktreeID, req.Msg.GetIncludeSafetySnapshots(),
			cursorTime, cursorID, limit+1,
		)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			cp, err := scanCheckpointRow(rows)
			if err != nil {
				return err
			}
			checkpoints = append(checkpoints, cp)
		}
		if err := rows.Err(); err != nil {
			return err
		}

		if len(checkpoints) > limit {
			checkpoints = checkpoints[:limit]
			last := checkpoints[len(checkpoints)-1]
			token, err := encodeCheckpointsPageToken(checkpointsCursor{
				CreatedAt: last.GetCreatedAt().AsTime(),
				ID:        uuid.MustParse(last.GetId()),
			})
			if err != nil {
				return err
			}
			nextToken = token
		}
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "list checkpoints")
	}
	return connect.NewResponse(&hubv1.ListCheckpointsResponse{
		Checkpoints:   checkpoints,
		NextPageToken: nextToken,
	}), nil
}

// encodeCheckpointsPageToken serializes the keyset cursor as URL-safe base64.
func encodeCheckpointsPageToken(c checkpointsCursor) (string, error) {
	raw, err := json.Marshal(c)
	if err != nil {
		return "", fmt.Errorf("encode checkpoints cursor: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

// decodeCheckpointsPageToken accepts an empty token (first page) or a token
// produced by encodeCheckpointsPageToken.
func decodeCheckpointsPageToken(token string) (*checkpointsCursor, error) {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return nil, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(trimmed)
	if err != nil {
		return nil, errors.New("invalid page_token")
	}
	var c checkpointsCursor
	if err := json.Unmarshal(raw, &c); err != nil {
		return nil, errors.New("invalid page_token")
	}
	if c.ID == uuid.Nil || c.CreatedAt.IsZero() {
		return nil, errors.New("invalid page_token")
	}
	return &c, nil
}
