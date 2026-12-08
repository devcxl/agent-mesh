package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// ---- proto conversions -----------------------------------------------------

func toProtoMessages(messages []runtime.ChatMessage) []*hubv1.ChatMessage {
	out := make([]*hubv1.ChatMessage, 0, len(messages))
	for _, m := range messages {
		pm := &hubv1.ChatMessage{Role: toProtoRole(m.Role)}
		for _, b := range m.Blocks {
			pb := &hubv1.ChatMessageBlock{
				BlockType:     toProtoBlockType(b.Type),
				Text:          b.Content,
				ToolCallId:    b.ToolCallID,
				ToolName:      b.ToolName,
				ArgumentsJson: b.ArgumentsJSON,
				ResultJson:    b.ResultJSON,
				IsError:       b.IsError,
				AttachmentId:  b.AttachmentID,
			}
			if b.Thinking != nil {
				pb.Thinking = b.Thinking.Thinking
				pb.Signature = b.Thinking.Signature
				pb.ThoughtSignature = b.Thinking.ThoughtSignature
			}
			pm.Blocks = append(pm.Blocks, pb)
		}
		out = append(out, pm)
	}
	return out
}

func toProtoTools(tools []runtime.ToolDefinition) []*hubv1.ChatToolDefinition {
	out := make([]*hubv1.ChatToolDefinition, 0, len(tools))
	for _, t := range tools {
		out = append(out, &hubv1.ChatToolDefinition{
			Name:            t.Name,
			Description:     t.Description,
			InputSchemaJson: t.InputSchemaJSON,
		})
	}
	return out
}

func toProtoBlockType(t protocol.BlockType) hubv1.BlockType {
	switch t {
	case protocol.BlockTypeText:
		return hubv1.BlockType_BLOCK_TYPE_TEXT
	case protocol.BlockTypeThinking:
		return hubv1.BlockType_BLOCK_TYPE_THINKING
	case protocol.BlockTypeToolUse:
		return hubv1.BlockType_BLOCK_TYPE_TOOL_USE
	case protocol.BlockTypeToolResult:
		return hubv1.BlockType_BLOCK_TYPE_TOOL_RESULT
	case protocol.BlockTypeAttachment:
		return hubv1.BlockType_BLOCK_TYPE_ATTACHMENT
	default:
		return hubv1.BlockType_BLOCK_TYPE_UNSPECIFIED
	}
}

func fromProtoBlockType(t hubv1.BlockType) protocol.BlockType {
	switch t {
	case hubv1.BlockType_BLOCK_TYPE_THINKING:
		return protocol.BlockTypeThinking
	case hubv1.BlockType_BLOCK_TYPE_TOOL_USE:
		return protocol.BlockTypeToolUse
	case hubv1.BlockType_BLOCK_TYPE_TOOL_RESULT:
		return protocol.BlockTypeToolResult
	case hubv1.BlockType_BLOCK_TYPE_ATTACHMENT:
		return protocol.BlockTypeAttachment
	default:
		return protocol.BlockTypeText
	}
}

func toProtoRole(r runtime.Role) hubv1.MessageRole {
	switch r {
	case runtime.RoleSystem:
		return hubv1.MessageRole_MESSAGE_ROLE_SYSTEM
	case runtime.RoleUser:
		return hubv1.MessageRole_MESSAGE_ROLE_USER
	case runtime.RoleTool:
		return hubv1.MessageRole_MESSAGE_ROLE_TOOL
	case runtime.RoleAssistant:
		return hubv1.MessageRole_MESSAGE_ROLE_ASSISTANT
	default:
		return hubv1.MessageRole_MESSAGE_ROLE_UNSPECIFIED
	}
}

func fromProtoRole(r hubv1.MessageRole) runtime.Role {
	switch r {
	case hubv1.MessageRole_MESSAGE_ROLE_SYSTEM:
		return runtime.RoleSystem
	case hubv1.MessageRole_MESSAGE_ROLE_USER:
		return runtime.RoleUser
	case hubv1.MessageRole_MESSAGE_ROLE_TOOL:
		return runtime.RoleTool
	default:
		return runtime.RoleAssistant
	}
}

func toProtoMessageStatus(s runtime.MessageStatus) hubv1.MessageStatus {
	switch s {
	case runtime.MessageStatusStreaming:
		return hubv1.MessageStatus_MESSAGE_STATUS_STREAMING
	case runtime.MessageStatusFailed:
		return hubv1.MessageStatus_MESSAGE_STATUS_FAILED
	case runtime.MessageStatusAborted:
		return hubv1.MessageStatus_MESSAGE_STATUS_ABORTED
	case runtime.MessageStatusCompleted:
		return hubv1.MessageStatus_MESSAGE_STATUS_COMPLETED
	default:
		return hubv1.MessageStatus_MESSAGE_STATUS_UNSPECIFIED
	}
}

func fromProtoMessageStatus(s hubv1.MessageStatus) runtime.MessageStatus {
	switch s {
	case hubv1.MessageStatus_MESSAGE_STATUS_STREAMING:
		return runtime.MessageStatusStreaming
	case hubv1.MessageStatus_MESSAGE_STATUS_FAILED:
		return runtime.MessageStatusFailed
	case hubv1.MessageStatus_MESSAGE_STATUS_ABORTED:
		return runtime.MessageStatusAborted
	default:
		return runtime.MessageStatusCompleted
	}
}

func terminalStatusToProto(s string) (hubv1.SessionTerminalStatus, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "completed":
		return hubv1.SessionTerminalStatus_SESSION_TERMINAL_STATUS_COMPLETED, nil
	case "failed":
		return hubv1.SessionTerminalStatus_SESSION_TERMINAL_STATUS_FAILED, nil
	case "aborted":
		return hubv1.SessionTerminalStatus_SESSION_TERMINAL_STATUS_ABORTED, nil
	default:
		return hubv1.SessionTerminalStatus_SESSION_TERMINAL_STATUS_UNSPECIFIED, fmt.Errorf("agent-node: unknown terminal status %q", s)
	}
}

func parseOptionalUUID(s string) (uuid.UUID, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return uuid.Nil, nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return uuid.Nil, fmt.Errorf("agent-node: invalid uuid %q: %w", s, err)
	}
	return id, nil
}

func optionalUUIDString(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}

func strPtr(s string) *string { return &s }

func tsTime(ts *timestamppb.Timestamp) time.Time {
	if ts == nil {
		return time.Time{}
	}
	return ts.AsTime()
}

func payloadString(raw json.RawMessage, key string) string {
	v, ok := payloadRaw(raw, key)
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(v, &s) == nil {
		return s
	}
	return ""
}

func payloadRaw(raw json.RawMessage, key string) (json.RawMessage, bool) {
	var m map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil {
		return nil, false
	}
	v, ok := m[key]
	return v, ok
}

// mcpToolRef routes a prefixed MCP tool name back to (server, tool).
type mcpToolRef struct {
	server string
	tool   string
}
