package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

// Role is the runtime's provider-neutral message role.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

// MessageStatus mirrors hub.v1.MessageStatus.
type MessageStatus string

const (
	MessageStatusStreaming MessageStatus = "streaming"
	MessageStatusCompleted MessageStatus = "completed"
	MessageStatusFailed    MessageStatus = "failed"
	MessageStatusAborted   MessageStatus = "aborted"
)

var (
	// ErrBrokenBranch is returned when the parent chain from head cannot reach the compaction boundary.
	ErrBrokenBranch = errors.New("runtime: broken session message parent chain")
	// ErrBranchCycle is returned when the parent chain contains a cycle.
	ErrBranchCycle = errors.New("runtime: cycle detected in session message parent chain")
)

// Block is a materialized message block used both for Hub history and LLM I/O.
type Block struct {
	Type          protocol.BlockType
	BlockID       string
	Content       string
	Payload       json.RawMessage
	Thinking      *protocol.ThinkingPayload
	ToolCallID    string
	ToolName      string
	ArgumentsJSON string
	ResultJSON    string
	IsError       bool
	AttachmentID  string
}

// HistoryMessage is one message on the active session branch.
type HistoryMessage struct {
	ID       uuid.UUID
	ParentID uuid.UUID
	Role     Role
	Status   MessageStatus
	Blocks   []Block
}

// SessionSnapshot is the node-side view of the active session state.
type SessionSnapshot struct {
	SessionID   uuid.UUID
	WorkspaceID uuid.UUID
	// Status is the persisted session status label (e.g. active,
	// waiting_approval, completed) when the history source can supply it.
	Status                 string
	HeadMessageID          uuid.UUID
	CompactedUpToMessageID uuid.UUID
	Summary                string
	Messages               []HistoryMessage
}

// SessionHistorySource loads the current session snapshot. The production adapter
// uses the initial snapshot from SubscribeSessionStream and falls back to
// HubControlService.ListMessages pagination when that snapshot is insufficient.
type SessionHistorySource interface {
	Snapshot(ctx context.Context) (*SessionSnapshot, error)
}

// ChatMessage is the provider-neutral LLM message shape.
type ChatMessage struct {
	Role   Role
	Blocks []Block
}

// ToolDefinition is a JSON-schema tool advertised to the LLM.
type ToolDefinition struct {
	Name            string
	Description     string
	InputSchemaJSON string
}

// DanglingToolUse describes a tool_use block without a matching tool_result.
type DanglingToolUse struct {
	AssistantMessageID uuid.UUID
	BlockID            string
	ToolCallID         string
	ToolName           string
	ArgumentsJSON      string
}

// ActiveBranch walks sessions.head_message_id backwards along parent_id until it
// reaches compacted_up_to_message_id (exclusive) or the root, then returns the
// messages in chronological order.
func ActiveBranch(snap *SessionSnapshot) ([]HistoryMessage, error) {
	if snap == nil {
		return nil, nil
	}
	if snap.HeadMessageID == uuid.Nil {
		return nil, nil
	}
	byID := make(map[uuid.UUID]HistoryMessage, len(snap.Messages))
	for _, m := range snap.Messages {
		byID[m.ID] = m
	}

	var reversed []HistoryMessage
	seen := make(map[uuid.UUID]struct{}, len(snap.Messages))
	cur := snap.HeadMessageID
	for cur != uuid.Nil {
		if cur == snap.CompactedUpToMessageID {
			break
		}
		if _, ok := seen[cur]; ok {
			return nil, fmt.Errorf("%w: message %s", ErrBranchCycle, cur)
		}
		seen[cur] = struct{}{}
		m, ok := byID[cur]
		if !ok {
			return nil, fmt.Errorf("%w: message %s not present in snapshot", ErrBrokenBranch, cur)
		}
		if m.Status == MessageStatusFailed || m.Status == MessageStatusAborted {
			cur = m.ParentID
			continue
		}
		reversed = append(reversed, m)
		cur = m.ParentID
	}

	out := make([]HistoryMessage, len(reversed))
	for i := range reversed {
		out[len(reversed)-1-i] = reversed[i]
	}
	return out, nil
}

// BuildChatMessages converts an active branch into LLM messages, optionally
// prefixing a compaction summary as a system message.
func BuildChatMessages(branch []HistoryMessage, summary string) []ChatMessage {
	out := make([]ChatMessage, 0, len(branch)+1)
	if strings.TrimSpace(summary) != "" {
		out = append(out, ChatMessage{
			Role:   RoleSystem,
			Blocks: []Block{{Type: protocol.BlockTypeText, Content: summary}},
		})
	}
	for _, m := range branch {
		if len(m.Blocks) == 0 {
			continue
		}
		out = append(out, ChatMessage{Role: m.Role, Blocks: ConvertBlocks(m.Blocks)})
	}
	return out
}

// ConvertBlocks returns a copy of blocks suitable for another message without
// mutating the originals. Thinking signatures are copied verbatim.
func ConvertBlocks(blocks []Block) []Block {
	out := make([]Block, len(blocks))
	copy(out, blocks)
	for i := range out {
		if blocks[i].Thinking != nil {
			t := *blocks[i].Thinking
			out[i].Thinking = &t
		}
		if blocks[i].Payload != nil {
			out[i].Payload = append(json.RawMessage(nil), blocks[i].Payload...)
		}
	}
	return out
}

// DetectDanglingToolUses finds assistant tool_use blocks without a matching
// tool_result on the same branch. Pairing prefers an optional explicit tool_use
// block id carried in a result payload, then the explicit result-message parent
// assistant identity; only when both authoritative identities are unavailable
// (legacy transcript with no parent) does it fall back to branch-order FIFO per
// tool_call_id. Explicit conflicting/already-consumed identities never fall
// through, so duplicate results cannot consume another assistant's dangling
// call with the same call id.
func DetectDanglingToolUses(branch []HistoryMessage) []DanglingToolUse {
	var uses []DanglingToolUse
	matched := make([]bool, 0)
	byAssistantCall := make(map[string][]int)
	byCall := make(map[string][]int)
	byBlock := make(map[string]int)
	for _, m := range branch {
		for _, b := range m.Blocks {
			switch b.Type {
			case protocol.BlockTypeToolUse:
				if b.ToolCallID == "" {
					continue
				}
				idx := len(uses)
				uses = append(uses, DanglingToolUse{
					AssistantMessageID: m.ID,
					BlockID:            b.BlockID,
					ToolCallID:         b.ToolCallID,
					ToolName:           ToolNameForBlock(b),
					ArgumentsJSON:      ArgumentsForBlock(b),
				})
				matched = append(matched, false)
				key := m.ID.String() + "\x00" + b.ToolCallID
				byAssistantCall[key] = append(byAssistantCall[key], idx)
				byCall[b.ToolCallID] = append(byCall[b.ToolCallID], idx)
				if b.BlockID != "" {
					byBlock[b.BlockID] = idx
				}
			case protocol.BlockTypeToolResult:
				if b.ToolCallID == "" {
					continue
				}
				if refID := resultToolUseBlockID(b); refID != "" {
					// Explicit block identity is authoritative: an unmatched,
					// conflicting or already-consumed reference must not fall
					// through to FIFO pairing that could consume another
					// assistant's dangling call with the same call id.
					if idx, ok := byBlock[refID]; ok && !matched[idx] && uses[idx].ToolCallID == b.ToolCallID {
						matched[idx] = true
					}
					continue
				}
				if m.ParentID != uuid.Nil {
					// Explicit parent assistant identity is authoritative too.
					// Duplicate/conflicting results referencing the same
					// assistant must not reinterpret an earlier dangling use.
					parentKey := m.ParentID.String() + "\x00" + b.ToolCallID
					if idx := firstUnmatched(byAssistantCall[parentKey], matched); idx >= 0 {
						matched[idx] = true
					}
					continue
				}
				// Legacy/sequential transcripts with no explicit identity fall
				// back to branch-order FIFO per tool_call_id.
				if idx := firstUnmatched(byCall[b.ToolCallID], matched); idx >= 0 {
					matched[idx] = true
				}
			}
		}
	}
	dangling := make([]DanglingToolUse, 0, len(uses))
	for i, use := range uses {
		if !matched[i] {
			dangling = append(dangling, use)
		}
	}
	return dangling
}

func firstUnmatched(indices []int, matched []bool) int {
	for _, idx := range indices {
		if idx >= 0 && idx < len(matched) && !matched[idx] {
			return idx
		}
	}
	return -1
}

// resultToolUseBlockID extracts an optional explicit tool_use block reference
// from a tool_result payload. Older transcripts omit it and rely on the parent
// assistant message identity + tool_call_id.
func resultToolUseBlockID(b Block) string {
	if len(b.Payload) == 0 {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal(b.Payload, &payload); err != nil {
		return ""
	}
	for _, key := range []string{"tool_use_block_id", "tool_block_id", "block_id"} {
		if v, ok := payload[key].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// SynthesizeInterruptedResults creates one TOOL message per assistant message
// containing dangling tool_use blocks, with synthetic `interrupted` tool_result
// blocks. This is the crash-recovery path used after a node kill -9.
func SynthesizeInterruptedResults(branch []HistoryMessage) []HistoryMessage {
	dangling := DetectDanglingToolUses(branch)
	if len(dangling) == 0 {
		return nil
	}
	byAssistant := make(map[uuid.UUID][]DanglingToolUse)
	order := make([]uuid.UUID, 0, len(dangling))
	for _, d := range dangling {
		if _, ok := byAssistant[d.AssistantMessageID]; !ok {
			order = append(order, d.AssistantMessageID)
		}
		byAssistant[d.AssistantMessageID] = append(byAssistant[d.AssistantMessageID], d)
	}
	out := make([]HistoryMessage, 0, len(order))
	for _, assistantID := range order {
		blocks := make([]Block, 0, len(byAssistant[assistantID]))
		for _, d := range byAssistant[assistantID] {
			payload, _ := json.Marshal(map[string]any{
				"interrupted": true,
				"reason":      "tool execution interrupted by agent-node restart",
				"tool_name":   d.ToolName,
			})
			blocks = append(blocks, Block{
				Type:       protocol.BlockTypeToolResult,
				ToolCallID: d.ToolCallID,
				ToolName:   d.ToolName,
				ResultJSON: string(payload),
				Content:    string(payload),
				IsError:    true,
			})
		}
		out = append(out, HistoryMessage{
			ID:       uuid.New(),
			ParentID: assistantID,
			Role:     RoleTool,
			Status:   MessageStatusCompleted,
			Blocks:   blocks,
		})
	}
	return out
}

// ToolNameForBlock resolves a tool name from explicit fields or payload metadata.
func ToolNameForBlock(b Block) string {
	if strings.TrimSpace(b.ToolName) != "" {
		return b.ToolName
	}
	var payload map[string]any
	if len(b.Payload) > 0 && json.Unmarshal(b.Payload, &payload) == nil {
		for _, key := range []string{"tool_name", "name"} {
			if v, ok := payload[key].(string); ok && v != "" {
				return v
			}
		}
	}
	return ""
}

// ArgumentsForBlock resolves a tool call's arguments JSON.
func ArgumentsForBlock(b Block) string {
	if strings.TrimSpace(b.ArgumentsJSON) != "" {
		return b.ArgumentsJSON
	}
	if len(b.Payload) == 0 {
		return "{}"
	}
	var payload map[string]any
	if err := json.Unmarshal(b.Payload, &payload); err == nil {
		if raw, ok := payload["arguments"]; ok {
			if encoded, err := json.Marshal(raw); err == nil {
				return string(encoded)
			}
		}
		if raw, ok := payload["input"]; ok {
			if encoded, err := json.Marshal(raw); err == nil {
				return string(encoded)
			}
		}
	}
	if json.Valid(b.Payload) {
		return string(b.Payload)
	}
	return "{}"
}

// TextMessage builds a simple text chat message.
func TextMessage(role Role, text string) ChatMessage {
	return ChatMessage{Role: role, Blocks: []Block{{Type: protocol.BlockTypeText, Content: text}}}
}

// ToolResultsMessage builds a TOOL message carrying one or more tool_result blocks.
func ToolResultsMessage(blocks []Block) ChatMessage {
	return ChatMessage{Role: RoleTool, Blocks: ConvertBlocks(blocks)}
}
