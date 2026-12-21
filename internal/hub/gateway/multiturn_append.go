package gateway

import (
	"context"
	"encoding/json"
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
	"github.com/devcxl/agent-mesh/internal/llm/chat"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	// maxAppendBlocks bounds one follow-up turn. Mirrors the small number of
	// content parts providers accept in a single user message.
	maxAppendBlocks = 32
	// maxAppendTextBytes bounds one text block; follow-ups are chat input, not
	// document uploads (attachments carry big payloads).
	maxAppendTextBytes = 256 << 10
	// maxAppendTotalBytes bounds all text in one follow-up turn.
	maxAppendTotalBytes = 1 << 20
)

// appendBlock is a validated, Hub-owned block of a user follow-up turn.
type appendBlock struct {
	seqIndex     int32
	blockType    protocol.BlockType
	content      string
	payloadJSON  []byte
	attachmentID *uuid.UUID
}

// verifiedAttachment is the Hub-side metadata used to enrich an attachment
// block. Clients only know the attachment id; the bytes are resolved by llmgw.
type verifiedAttachment struct {
	filename  string
	mimeType  string
	sizeBytes int64
}

// AppendUserMessage appends one user follow-up turn to an idle waiting_input
// session. It is the public-plane counterpart of PushMessageBlocks: no fencing
// token is required, a workspace writer may call it, and the Hub owns role,
// status, parent and block ids.
func (s *Server) AppendUserMessage(
	ctx context.Context,
	req *connect.Request[hubv1.AppendUserMessageRequest],
) (*connect.Response[hubv1.AppendUserMessageResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, err := s.requireWriteWorkspaceScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	sessionID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetSessionId()))
	if err != nil || sessionID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
	}

	idemKey := strings.TrimSpace(req.Msg.GetIdempotencyKey())
	if idemKey == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("idempotency_key is required"))
	}
	if err := idempotency.ValidateKey(idemKey); err != nil {
		return nil, err
	}

	blocks, hashParts, err := parseAppendBlocks(req.Msg.GetBlocks())
	if err != nil {
		return nil, err
	}
	reqHash := connectx.HashPipeStrings(append([]string{"AppendUserMessage", sessionID.String()}, hashParts...)...)

	var resp *hubv1.AppendUserMessageResponse
	var publishMessageID uuid.UUID
	var publishBlocks []appendBlock

	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		cached, hit, err := s.claimIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, "hub.AppendUserMessage", reqHash)
		if err != nil {
			return err
		}
		if hit {
			var out hubv1.AppendUserMessageResponse
			if err := protojson.Unmarshal(cached, &out); err != nil {
				return err
			}
			out.Deduplicated = true
			resp = &out
			// A previous attempt may have committed and crashed before
			// broadcasting; re-publish the persisted final blocks (idempotent for
			// clients that upsert by message id).
			if parsed, err := uuid.Parse(out.GetMessageId()); err == nil {
				persisted, loadErr := loadAppendBlocksTx(ctx, tx, parsed)
				if loadErr != nil {
					return loadErr
				}
				publishMessageID = parsed
				publishBlocks = persisted
			}
			return nil
		}

		var (
			status          string
			pendingTurnRaw  *time.Time
			headMessageID   *uuid.UUID
			budgetExhausted bool
		)
		if err := tx.QueryRow(ctx, `
			SELECT status,
			       pending_turn_at,
			       head_message_id,
			       (spent_usd + reserved_budget_usd >= max_budget_usd) AS budget_exhausted
			FROM sessions
			WHERE id = $1 AND workspace_id = $2
			FOR UPDATE`,
			sessionID, *scope.WorkspaceID,
		).Scan(&status, &pendingTurnRaw, &headMessageID, &budgetExhausted); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("session not found"))
			}
			return err
		}

		switch status {
		case "completed", "failed", "aborted", "archived":
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("session is terminal (%s)", status))
		case "waiting_input":
			// The only state that accepts a follow-up.
		case "active":
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("session is executing a turn; wait for it to become idle"))
		case "waiting_approval":
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("session is waiting for tool approval"))
		case "queued":
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("session is queued and has not started"))
		case "paused":
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("session is paused"))
		default:
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("session status %s does not accept follow-ups", status))
		}
		if pendingTurnRaw != nil {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("a follow-up turn is already pending"))
		}
		if budgetExhausted {
			return connect.NewError(connect.CodeResourceExhausted, errors.New("session budget is exhausted"))
		}

		attachments, err := s.validateAppendAttachmentsTx(ctx, tx, *scope.WorkspaceID, blocks)
		if err != nil {
			return err
		}

		// The Hub owns the message id. Accepting a caller id would let a client
		// collide with a message in another session (the insert only keys on id);
		// idempotency is expressed by the request key instead.
		messageID, err := uuid.NewV7()
		if err != nil {
			messageID = uuid.New()
		}
		if err := upsertMessageTx(ctx, tx, sessionID, *scope.WorkspaceID, scope.DeviceID, scope.UserID, messageUpsert{
			ID:       messageID,
			ParentID: headMessageID,
			Role:     "user",
			Status:   "completed",
		}); err != nil {
			return err
		}

		for idx := range blocks {
			block := &blocks[idx]
			if block.attachmentID != nil {
				meta := attachments[*block.attachmentID]
				block.content = meta.filename
				payload, err := json.Marshal(map[string]any{
					"attachment_id": block.attachmentID.String(),
					"filename":      meta.filename,
					"mime_type":     meta.mimeType,
					"size_bytes":    meta.sizeBytes,
				})
				if err != nil {
					return err
				}
				block.payloadJSON = payload
			}
			idem := perBlockIdempotencyKey(idemKey, messageID, block.seqIndex)
			if _, err := upsertMessageBlockRowTx(ctx, tx, sessionID, *scope.WorkspaceID, messageBlockUpsert{
				MessageID:    messageID,
				SeqIndex:     block.seqIndex,
				BlockType:    string(block.blockType),
				Content:      block.content,
				PayloadJSON:  block.payloadJSON,
				AttachmentID: block.attachmentID,
				IsFinal:      true,
			}, idem); err != nil {
				return err
			}
		}

		var pendingTurnAt, persistedAt *time.Time
		if err := tx.QueryRow(ctx, `
			UPDATE sessions
			SET head_message_id = $2,
			    pending_turn_at = clock_timestamp(),
			    updated_at = clock_timestamp()
			WHERE id = $1 AND workspace_id = $3
			RETURNING pending_turn_at, updated_at`,
			sessionID, messageID, *scope.WorkspaceID,
		).Scan(&pendingTurnAt, &persistedAt); err != nil {
			return err
		}

		out := &hubv1.AppendUserMessageResponse{
			MessageId:     messageID.String(),
			HeadMessageId: messageID.String(),
			Deduplicated:  false,
			Status:        dbSessionStatusToProto(status),
		}
		if pendingTurnAt != nil {
			out.PendingTurnAt = timestamppb.New(*pendingTurnAt)
		}
		if persistedAt != nil {
			out.PersistedAt = timestamppb.New(*persistedAt)
		}
		payload, err := protojson.Marshal(out)
		if err != nil {
			return err
		}
		if err := s.completeIdempotency(ctx, tx, *scope.WorkspaceID, idemKey, payload); err != nil {
			return err
		}
		resp = out
		publishMessageID = messageID
		publishBlocks = blocks
		return nil
	})
	if err != nil {
		return nil, mapGatewayDBError(err, "append user message")
	}

	s.publishAppendedUserBlocks(sessionID, publishMessageID, publishBlocks)
	return connect.NewResponse(resp), nil
}

// parseAppendBlocks validates the caller-supplied shape and returns the Hub
// view plus stable hash parts for idempotency.
func parseAppendBlocks(inputs []*hubv1.MessageBlockInput) ([]appendBlock, []string, error) {
	if len(inputs) == 0 {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument, errors.New("at least one block is required"))
	}
	if len(inputs) > maxAppendBlocks {
		return nil, nil, connect.NewError(connect.CodeInvalidArgument,
			fmt.Errorf("at most %d blocks are allowed", maxAppendBlocks))
	}

	blocks := make([]appendBlock, 0, len(inputs))
	parts := make([]string, 0, len(inputs)*2)
	var totalText int
	for idx, b := range inputs {
		bt, err := protoBlockTypeToProtocol(b.GetBlockType())
		if err != nil {
			return nil, nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("blocks[%d]: %w", idx, err))
		}
		switch bt {
		case protocol.BlockTypeText:
			content, _ := protocol.RedactText(b.GetContent())
			if strings.TrimSpace(content) == "" {
				return nil, nil, connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("blocks[%d]: text content is required", idx))
			}
			if len(content) > maxAppendTextBytes {
				return nil, nil, connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("blocks[%d]: text exceeds %d bytes", idx, maxAppendTextBytes))
			}
			totalText += len(content)
			if totalText > maxAppendTotalBytes {
				return nil, nil, connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("total text exceeds %d bytes", maxAppendTotalBytes))
			}
			blocks = append(blocks, appendBlock{seqIndex: int32(idx), blockType: bt, content: content})
			parts = append(parts, "text:"+content)
		case protocol.BlockTypeAttachment:
			raw := strings.TrimSpace(b.GetAttachmentId())
			if raw == "" {
				return nil, nil, connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("blocks[%d]: attachment_id is required", idx))
			}
			attID, err := uuid.Parse(raw)
			if err != nil || attID == uuid.Nil {
				return nil, nil, connect.NewError(connect.CodeInvalidArgument,
					fmt.Errorf("blocks[%d]: invalid attachment_id", idx))
			}
			blocks = append(blocks, appendBlock{seqIndex: int32(idx), blockType: bt, attachmentID: &attID})
			parts = append(parts, "attachment:"+attID.String())
		default:
			return nil, nil, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("blocks[%d]: only text and attachment blocks are accepted", idx))
		}
	}
	return blocks, parts, nil
}

// validateAppendAttachmentsTx verifies every referenced attachment lives in the
// same workspace, is verified, is not tombstoned, has a provider-supported MIME
// type and respects the per-attachment/turn caps. It returns metadata keyed by
// attachment id so blocks can be enriched without a second lookup.
func (s *Server) validateAppendAttachmentsTx(
	ctx context.Context,
	tx pgx.Tx,
	workspaceID uuid.UUID,
	blocks []appendBlock,
) (map[uuid.UUID]verifiedAttachment, error) {
	ids := make([]uuid.UUID, 0, len(blocks))
	for _, block := range blocks {
		if block.attachmentID != nil {
			ids = append(ids, *block.attachmentID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}

	rows, err := tx.Query(ctx, `
		SELECT id, filename, mime_type, size_bytes, upload_status, deleted_at IS NOT NULL
		FROM attachments
		WHERE workspace_id = $1 AND id = ANY($2::uuid[])`,
		workspaceID, ids,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	found := make(map[uuid.UUID]verifiedAttachment, len(ids))
	for rows.Next() {
		var (
			id           uuid.UUID
			meta         verifiedAttachment
			uploadStatus string
			deleted      bool
		)
		if err := rows.Scan(&id, &meta.filename, &meta.mimeType, &meta.sizeBytes, &uploadStatus, &deleted); err != nil {
			return nil, err
		}
		if deleted {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("attachment %s was deleted", id))
		}
		if uploadStatus != "verified" {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("attachment %s is not verified", id))
		}
		if !chat.SupportedAttachmentMIME(meta.mimeType) {
			return nil, connect.NewError(connect.CodeInvalidArgument,
				fmt.Errorf("attachment %s has unsupported mime type %q", id, meta.mimeType))
		}
		if meta.sizeBytes < 0 || meta.sizeBytes > chat.DefaultMaxAttachmentBytes {
			return nil, connect.NewError(connect.CodeResourceExhausted,
				fmt.Errorf("attachment %s exceeds %d bytes", id, chat.DefaultMaxAttachmentBytes))
		}
		found[id] = meta
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var total int64
	for _, id := range ids {
		meta, ok := found[id]
		if !ok {
			// Cross-workspace ids are indistinguishable from missing ones.
			return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("attachment %s not found", id))
		}
		total += meta.sizeBytes
	}
	if total > chat.DefaultMaxTotalAttachmentBytes {
		return nil, connect.NewError(connect.CodeResourceExhausted,
			fmt.Errorf("total attachments exceed %d bytes", chat.DefaultMaxTotalAttachmentBytes))
	}
	return found, nil
}

// loadAppendBlocksTx reads the persisted blocks of one message as append blocks,
// used to republish an idempotent replay with full attachment metadata.
func loadAppendBlocksTx(ctx context.Context, tx pgx.Tx, messageID uuid.UUID) ([]appendBlock, error) {
	rows, err := tx.Query(ctx, `
		SELECT seq_index, block_type, COALESCE(content, ''), payload, attachment_id
		FROM message_blocks
		WHERE message_id = $1
		ORDER BY seq_index ASC`,
		messageID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var blocks []appendBlock
	for rows.Next() {
		var (
			seqIndex     int32
			blockType    string
			content      string
			payload      []byte
			attachmentID *uuid.UUID
		)
		if err := rows.Scan(&seqIndex, &blockType, &content, &payload, &attachmentID); err != nil {
			return nil, err
		}
		bt, err := protoBlockTypeToProtocol(dbBlockTypeToProto(blockType))
		if err != nil {
			return nil, err
		}
		blocks = append(blocks, appendBlock{
			seqIndex:     seqIndex,
			blockType:    bt,
			content:      content,
			payloadJSON:  payload,
			attachmentID: attachmentID,
		})
	}
	return blocks, rows.Err()
}

// publishAppendedUserBlocks pushes final, role-bearing deltas so Web/Desktop can
// insert the user message without refetching the transcript.
func (s *Server) publishAppendedUserBlocks(sessionID, messageID uuid.UUID, blocks []appendBlock) {
	if messageID == uuid.Nil {
		return
	}
	for _, block := range blocks {
		_, _ = s.broker.PublishSessionDelta(sessionID.String(), &hubv1.BlockDeltaEvent{
			MessageId:    messageID.String(),
			SeqIndex:     block.seqIndex,
			BlockType:    dbBlockTypeToProto(string(block.blockType)),
			ContentDelta: block.content,
			PayloadJson:  string(block.payloadJSON),
			IsFinal:      true,
			Role:         hubv1.MessageRole_MESSAGE_ROLE_USER,
		})
	}
}
