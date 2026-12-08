package runtime

import (
	"encoding/json"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

// BlocksToOutbound converts runtime blocks into Hub-ready outbound blocks with
// the message metadata PushMessageBlocks requires.
func BlocksToOutbound(messageID uuid.UUID, role Role, parentID uuid.UUID, blocks []Block) []OutboundBlock {
	out := make([]OutboundBlock, 0, len(blocks))
	for i, b := range blocks {
		status := MessageStatusCompleted
		if role == RoleAssistant {
			status = MessageStatusStreaming
		}
		ab := protocol.AssembledBlock{
			MessageID:    messageID,
			SeqIndex:     int32(i),
			BlockType:    b.Type,
			Content:      b.Content,
			Payload:      b.Payload,
			Thinking:     b.Thinking,
			ToolCallID:   b.ToolCallID,
			AttachmentID: attachmentPtr(b.AttachmentID),
			Completed:    true,
		}
		switch b.Type {
		case protocol.BlockTypeToolUse:
			ab.InputJSON = b.ArgumentsJSON
		case protocol.BlockTypeToolResult:
			if b.ResultJSON != "" {
				ab.Content = b.ResultJSON
				ab.Payload = json.RawMessage(b.ResultJSON)
			}
		}
		out = append(out, OutboundBlock{
			AssembledBlock:  ab,
			Role:            role,
			ParentMessageID: parentID,
			ToolName:        b.ToolName,
			Final:           true,
			Status:          status,
		})
	}
	return out
}

func attachmentPtr(id string) *uuid.UUID {
	if id == "" {
		return nil
	}
	parsed, err := uuid.Parse(id)
	if err != nil {
		return nil
	}
	return &parsed
}

func toolResultBlock(call Block, res ToolResult) Block {
	payload := map[string]any{
		"content":   res.Content,
		"is_error":  res.IsError,
		"truncated": res.Truncated,
	}
	if len(res.Metadata) > 0 {
		payload["metadata"] = res.Metadata
	}
	raw, _ := json.Marshal(payload)
	return Block{
		Type:       protocol.BlockTypeToolResult,
		ToolCallID: call.ToolCallID,
		ToolName:   ToolNameForBlock(call),
		Content:    res.Content,
		ResultJSON: string(raw),
		IsError:    res.IsError,
	}
}

func errorResult(call Block, message string) Block {
	payload, _ := json.Marshal(map[string]any{
		"content":  message,
		"is_error": true,
		"error":    message,
	})
	return Block{
		Type:       protocol.BlockTypeToolResult,
		ToolCallID: call.ToolCallID,
		ToolName:   ToolNameForBlock(call),
		Content:    message,
		ResultJSON: string(payload),
		IsError:    true,
	}
}
