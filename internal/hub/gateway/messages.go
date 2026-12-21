package gateway

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
)

const (
	defaultListMessagesLimit = 50
	maxListMessagesLimit     = 200
	maxBranchDepth           = 10000
)

// ListMessages returns one page of the active session branch (head -> parent
// chain, stopping before compacted_up_to_message_id) with its blocks. Sibling
// branches are never exposed and workspace RLS is enforced by the read tx.
func (s *Server) ListMessages(
	ctx context.Context,
	req *connect.Request[hubv1.ListMessagesRequest],
) (*connect.Response[hubv1.ListMessagesResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	// Optional workspace_id must match the authenticated scope when present;
	// callers that only send X-Workspace-Id keep working unchanged.
	scope, err := s.requireWriteWorkspaceScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}

	limit := int(req.Msg.GetLimit())
	if limit < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("limit must be non-negative"))
	}
	if limit == 0 {
		limit = defaultListMessagesLimit
	}
	if limit > maxListMessagesLimit {
		limit = maxListMessagesLimit
	}

	direction := req.Msg.GetDirection()
	if direction == hubv1.ListMessagesDirection_LIST_MESSAGES_DIRECTION_UNSPECIFIED {
		direction = hubv1.ListMessagesDirection_LIST_MESSAGES_DIRECTION_BACKWARD
	}
	cursor, cursorErr := parseListMessagesCursor(req.Msg.GetPageToken(), req.Msg.GetBeforeMessageId())
	if cursorErr != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, cursorErr)
	}

	var resp *hubv1.ListMessagesResponse
	err = db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var head, compacted *uuid.UUID
		if err := tx.QueryRow(ctx, `
			SELECT head_message_id, compacted_up_to_message_id
			FROM sessions
			WHERE id = $1`,
			sessionID,
		).Scan(&head, &compacted); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found"))
			}
			return err
		}
		if head == nil {
			resp = &hubv1.ListMessagesResponse{}
			return nil
		}

		ids, err := loadBranchMessageIDsTx(ctx, tx, sessionID, compacted)
		if err != nil {
			return err
		}
		window, nextCursor, err := windowBranchIDs(ids, cursor, direction, limit)
		if err != nil {
			return err
		}
		messages, err := loadMessagesWithBlocksTx(ctx, tx, sessionID, window)
		if err != nil {
			return err
		}
		resp = &hubv1.ListMessagesResponse{Messages: messages}
		if nextCursor != uuid.Nil {
			resp.NextPageToken = encodeListMessagesCursor(direction, nextCursor)
		}
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "list messages")
	}
	return connect.NewResponse(resp), nil
}

// loadBranchMessageIDsTx walks sessions.head_message_id -> messages.parent_id
// and returns ids in chronological order, excluding compacted_up_to_message_id
// and everything older than it.
func loadBranchMessageIDsTx(
	ctx context.Context,
	tx pgx.Tx,
	sessionID uuid.UUID,
	compacted *uuid.UUID,
) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, `
		WITH RECURSIVE branch AS (
			SELECT m.id, m.parent_id, 0 AS depth
			FROM messages m
			JOIN sessions s ON s.head_message_id = m.id AND s.id = m.session_id
			WHERE s.id = $1
			  AND ($2::uuid IS NULL OR m.id <> $2::uuid)
			UNION ALL
			SELECT p.id, p.parent_id, b.depth + 1
			FROM branch b
			JOIN messages p ON p.id = b.parent_id AND p.session_id = $1
			WHERE ($2::uuid IS NULL OR p.id <> $2::uuid)
			  AND b.depth < $3
		)
		SELECT id FROM branch ORDER BY depth DESC`,
		sessionID, compacted, maxBranchDepth,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func windowBranchIDs(
	ids []uuid.UUID,
	cursor uuid.UUID,
	direction hubv1.ListMessagesDirection,
	limit int,
) ([]uuid.UUID, uuid.UUID, error) {
	if len(ids) == 0 || limit == 0 {
		return nil, uuid.Nil, nil
	}
	idx := len(ids)
	if cursor != uuid.Nil {
		found := -1
		for i := range ids {
			if ids[i] == cursor {
				found = i
				break
			}
		}
		if found < 0 {
			return nil, uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("cursor message is not on the active branch"))
		}
		idx = found
	}

	switch direction {
	case hubv1.ListMessagesDirection_LIST_MESSAGES_DIRECTION_FORWARD:
		start := 0
		if cursor != uuid.Nil {
			start = idx + 1
		}
		if start >= len(ids) {
			return nil, uuid.Nil, nil
		}
		end := start + limit
		if end > len(ids) {
			end = len(ids)
		}
		var next uuid.UUID
		if end < len(ids) {
			next = ids[end-1]
		}
		return append([]uuid.UUID(nil), ids[start:end]...), next, nil
	default:
		end := idx
		start := end - limit
		if start < 0 {
			start = 0
		}
		if start >= end {
			return nil, uuid.Nil, nil
		}
		var next uuid.UUID
		if start > 0 {
			next = ids[start]
		}
		return append([]uuid.UUID(nil), ids[start:end]...), next, nil
	}
}

func loadMessagesWithBlocksTx(
	ctx context.Context,
	tx pgx.Tx,
	sessionID uuid.UUID,
	ids []uuid.UUID,
) ([]*hubv1.SessionMessage, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT
			id, session_id, parent_id, device_id, model_id, role, status,
			token_usage, cost_usd, created_at, settled_at
		FROM messages
		WHERE session_id = $1 AND id = ANY($2::uuid[])`,
		sessionID, ids,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byID := make(map[uuid.UUID]*hubv1.SessionMessage, len(ids))
	for rows.Next() {
		var (
			id         uuid.UUID
			sessID     uuid.UUID
			parentID   *uuid.UUID
			deviceID   *uuid.UUID
			modelID    *uuid.UUID
			role       string
			status     string
			tokenUsage []byte
			costNum    pgtype.Numeric
			createdAt  time.Time
			settledAt  *time.Time
		)
		if err := rows.Scan(
			&id, &sessID, &parentID, &deviceID, &modelID, &role, &status,
			&tokenUsage, &costNum, &createdAt, &settledAt,
		); err != nil {
			return nil, err
		}
		costStr, err := numericToUSDString(costNum)
		if err != nil {
			return nil, fmt.Errorf("convert message cost_usd: %w", err)
		}
		msg := &hubv1.SessionMessage{
			Id:             id.String(),
			SessionId:      sessID.String(),
			ParentId:       uuidPtrStr(parentID),
			DeviceId:       uuidPtrStr(deviceID),
			ModelId:        uuidPtrStr(modelID),
			Role:           dbMessageRoleToProto(role),
			Status:         dbMessageStatusToProto(status),
			TokenUsageJson: string(tokenUsage),
			CostUsd:        costStr,
			CreatedAt:      timestamppb.New(createdAt),
		}
		if settledAt != nil {
			msg.SettledAt = timestamppb.New(*settledAt)
		}
		byID[id] = msg
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	blockRows, err := tx.Query(ctx, `
		SELECT
			b.id, b.message_id, b.seq_index, b.block_type, b.content, b.payload,
			b.tool_id, b.tool_call_id, b.attachment_id, b.created_at, m.status
		FROM message_blocks b
		JOIN messages m ON m.id = b.message_id AND m.session_id = b.session_id
		WHERE b.session_id = $1 AND b.message_id = ANY($2::uuid[])
		ORDER BY b.message_id ASC, b.seq_index ASC`,
		sessionID, ids,
	)
	if err != nil {
		return nil, err
	}
	defer blockRows.Close()
	for blockRows.Next() {
		var (
			id           uuid.UUID
			messageID    uuid.UUID
			seqIndex     int32
			blockType    string
			content      *string
			payload      []byte
			toolID       *uuid.UUID
			toolCallID   *string
			attachmentID *uuid.UUID
			createdAt    time.Time
			msgStatus    string
		)
		if err := blockRows.Scan(
			&id, &messageID, &seqIndex, &blockType, &content, &payload,
			&toolID, &toolCallID, &attachmentID, &createdAt, &msgStatus,
		); err != nil {
			return nil, err
		}
		if msg, ok := byID[messageID]; ok {
			msg.Blocks = append(msg.Blocks, &hubv1.MessageBlock{
				Id:           id.String(),
				MessageId:    messageID.String(),
				SeqIndex:     seqIndex,
				BlockType:    dbBlockTypeToProto(blockType),
				Content:      connectx.DerefString(content),
				PayloadJson:  string(payload),
				ToolId:       uuidPtrStr(toolID),
				ToolCallId:   connectx.DerefString(toolCallID),
				AttachmentId: uuidPtrStr(attachmentID),
				CreatedAt:    timestamppb.New(createdAt),
				IsFinal:      msgStatus != "streaming",
				Status:       dbMessageStatusToProto(msgStatus),
			})
		}
	}
	if err := blockRows.Err(); err != nil {
		return nil, err
	}

	out := make([]*hubv1.SessionMessage, 0, len(ids))
	for _, id := range ids {
		if msg, ok := byID[id]; ok {
			out = append(out, msg)
		}
	}
	return out, nil
}

func encodeListMessagesCursor(direction hubv1.ListMessagesDirection, cursor uuid.UUID) string {
	prefix := "b"
	if direction == hubv1.ListMessagesDirection_LIST_MESSAGES_DIRECTION_FORWARD {
		prefix = "f"
	}
	return base64.RawURLEncoding.EncodeToString([]byte(prefix + ":" + cursor.String()))
}

func parseListMessagesCursor(pageToken string, beforeMessageID string) (uuid.UUID, error) {
	token := strings.TrimSpace(pageToken)
	if token != "" {
		raw, err := base64.RawURLEncoding.DecodeString(token)
		if err != nil {
			return uuid.Nil, errors.New("invalid page_token")
		}
		parts := strings.SplitN(string(raw), ":", 2)
		if len(parts) != 2 || (parts[0] != "b" && parts[0] != "f") {
			return uuid.Nil, errors.New("invalid page_token")
		}
		id, err := uuid.Parse(parts[1])
		if err != nil || id == uuid.Nil {
			return uuid.Nil, errors.New("invalid page_token")
		}
		return id, nil
	}
	raw := strings.TrimSpace(beforeMessageID)
	if raw == "" {
		return uuid.Nil, nil
	}
	id, err := uuid.Parse(raw)
	if err != nil || id == uuid.Nil {
		return uuid.Nil, errors.New("invalid before_message_id")
	}
	return id, nil
}
