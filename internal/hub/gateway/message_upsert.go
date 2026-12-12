package gateway

import (
	"context"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// This file holds the message/block upsert primitives shared by
// PushMessageBlocks (internal, device/fencing-oriented) and AppendUserMessage
// (public-plane user follow-ups). They intentionally contain no authorization,
// fencing or ordering policy: callers own those decisions and pass the values.

// messageUpsert is one messages row to insert or whose status to advance.
type messageUpsert struct {
	ID       uuid.UUID
	ParentID *uuid.UUID
	Role     string
	Status   string
}

// upsertMessageTx inserts a message or advances the status of an existing one.
// Terminal message statuses are sticky: a late streaming update can never
// downgrade a completed/failed/aborted row.
func upsertMessageTx(
	ctx context.Context,
	tx pgx.Tx,
	sessionID, workspaceID uuid.UUID,
	deviceID, createdByUserID *uuid.UUID,
	msg messageUpsert,
) error {
	const q = `
		INSERT INTO messages (
			id, session_id, workspace_id, parent_id, device_id,
			role, status, created_by_user_id
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7, $8
		)
		ON CONFLICT (id) DO UPDATE
		SET status = CASE
			WHEN messages.status IN ('completed', 'failed', 'aborted') THEN messages.status
			ELSE EXCLUDED.status
		END`
	_, err := tx.Exec(ctx, q,
		msg.ID, sessionID, workspaceID, msg.ParentID, deviceID,
		msg.Role, msg.Status, createdByUserID,
	)
	return err
}

// advanceMessageStatusTx moves an existing message to status unless it is
// already terminal.
func advanceMessageStatusTx(
	ctx context.Context,
	tx pgx.Tx,
	sessionID, messageID uuid.UUID,
	status string,
) error {
	_, err := tx.Exec(ctx, `
		UPDATE messages
		SET status = CASE
			WHEN status IN ('completed', 'failed', 'aborted') THEN status
			ELSE $2
		END
		WHERE id = $1 AND session_id = $3`,
		messageID, status, sessionID,
	)
	return err
}

// messageBlockUpsert is one message_blocks row to upsert. is_final allows a
// completed delta to overwrite the accumulated content; streaming deltas never
// clobber content already persisted by a previous flush.
type messageBlockUpsert struct {
	MessageID    uuid.UUID
	SeqIndex     int32
	BlockType    string
	Content      string
	PayloadJSON  []byte
	ToolID       *uuid.UUID
	ToolCallID   string
	AttachmentID *uuid.UUID
	IsFinal      bool
}

// upsertMessageBlockRowTx writes one block and returns its generated row id.
func upsertMessageBlockRowTx(
	ctx context.Context,
	tx pgx.Tx,
	sessionID, workspaceID uuid.UUID,
	block messageBlockUpsert,
	idempotencyKey string,
) (uuid.UUID, error) {
	var toolCallID *string
	if block.ToolCallID != "" {
		tc := block.ToolCallID
		toolCallID = &tc
	}
	payload := block.PayloadJSON
	if len(payload) == 0 {
		payload = []byte("{}")
	}
	const q = `
		INSERT INTO message_blocks (
			message_id, session_id, workspace_id, seq_index, block_type,
			content, payload, tool_id, tool_call_id, attachment_id, idempotency_key
		) VALUES (
			$1, $2, $3, $4, $5,
			$6, $7::jsonb, $8, $9, $10, $11
		)
		ON CONFLICT (message_id, seq_index) DO UPDATE
		SET content = CASE WHEN $12 THEN EXCLUDED.content ELSE message_blocks.content END,
		    payload = CASE WHEN $12 THEN EXCLUDED.payload ELSE message_blocks.payload END,
		    tool_id = COALESCE(EXCLUDED.tool_id, message_blocks.tool_id),
		    tool_call_id = COALESCE(EXCLUDED.tool_call_id, message_blocks.tool_call_id),
		    attachment_id = COALESCE(EXCLUDED.attachment_id, message_blocks.attachment_id)
		RETURNING id`
	var blockID uuid.UUID
	if err := tx.QueryRow(ctx, q,
		block.MessageID, sessionID, workspaceID, block.SeqIndex, block.BlockType,
		block.Content, payload, block.ToolID, toolCallID, block.AttachmentID,
		idempotencyKey, block.IsFinal,
	).Scan(&blockID); err != nil {
		return uuid.Nil, err
	}
	return blockID, nil
}
