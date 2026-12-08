package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

type assistantTurn struct {
	MessageID  uuid.UUID
	Text       string
	Thinking   string
	Blocks     []Block
	ToolUses   []Block
	Assembled  []OutboundBlock
	Usage      TokenUsage
	StopReason string
}

func (t *assistantTurn) AsHistoryMessage() HistoryMessage {
	return HistoryMessage{
		ID:     t.MessageID,
		Role:   RoleAssistant,
		Status: MessageStatusCompleted,
		Blocks: ConvertBlocks(t.Blocks),
	}
}

func (t *assistantTurn) AsChatMessage() ChatMessage {
	return ChatMessage{Role: RoleAssistant, Blocks: ConvertBlocks(t.Blocks)}
}

func (e *Engine) consume(ctx context.Context, req ChatRequest) (*assistantTurn, error) {
	stream, err := e.cfg.LLM.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = stream.Close() }()

	messageID := req.MessageID
	if messageID == uuid.Nil {
		messageID = uuid.New()
	}
	assembler := protocol.NewBlockAssembler()
	toolNames := make(map[string]string)
	// StreamChatResponse.seq_index is a per-event sequence, not a block index.
	// Assign stable block indexes so multi-delta text/thinking/tool blocks merge.
	blockIndex := make(map[string]int32)
	nextIndex := int32(0)
	indexFor := func(key string) int32 {
		if idx, ok := blockIndex[key]; ok {
			return idx
		}
		idx := nextIndex
		nextIndex++
		blockIndex[key] = idx
		return idx
	}
	turn := &assistantTurn{MessageID: messageID}

	for {
		ev, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		if ev == nil {
			continue
		}
		if ev.MessageID != uuid.Nil {
			messageID = ev.MessageID
			turn.MessageID = messageID
		}
		switch ev.Kind {
		case EventTextDelta:
			_, _ = assembler.ApplyDelta(protocol.BlockDelta{
				MessageID: messageID,
				SeqIndex:  indexFor("text"),
				BlockType: protocol.BlockTypeText,
				TextDelta: ev.Text,
			})
			turn.Text += ev.Text
		case EventThinkingDelta:
			_, _ = assembler.ApplyDelta(protocol.BlockDelta{
				MessageID: messageID,
				SeqIndex:  indexFor("thinking"),
				BlockType: protocol.BlockTypeThinking,
				Thinking:  ev.Thinking,
			})
			if ev.Thinking != nil {
				turn.Thinking += ev.Thinking.Thinking
			}
		case EventToolUseDelta:
			if ev.ToolCallID != "" && ev.ToolName != "" {
				toolNames[ev.ToolCallID] = ev.ToolName
			}
			toolKey := "tool:" + ev.ToolCallID
			if ev.ToolCallID == "" {
				toolKey = fmt.Sprintf("tool-seq:%d", ev.SeqIndex)
			}
			_, _ = assembler.ApplyDelta(protocol.BlockDelta{
				MessageID:      messageID,
				SeqIndex:       indexFor(toolKey),
				BlockType:      protocol.BlockTypeToolUse,
				InputJSONDelta: ev.ArgumentsDelta,
				ToolCallID:     ev.ToolCallID,
				Completed:      ev.ToolComplete,
			})
		case EventUsage:
			turn.Usage = ev.Usage
		case EventCompleted:
			turn.StopReason = ev.StopReason
			goto finished
		case EventError:
			return nil, fmt.Errorf("stream error %s: %s", ev.ErrorCode, ev.ErrorMessage)
		}
	}

finished:
	raw := assembler.FlushAll()
	turn.Assembled = make([]OutboundBlock, 0, len(raw))
	for _, ab := range raw {
		turn.Assembled = append(turn.Assembled, OutboundBlock{
			AssembledBlock:  ab,
			Role:            RoleAssistant,
			ParentMessageID: req.ParentMessageID,
			ToolName:        toolNames[ab.ToolCallID],
			Final:           true,
			Status:          MessageStatusCompleted,
		})
	}
	for _, ob := range turn.Assembled {
		ab := ob.AssembledBlock
		b := Block{
			Type:       ab.BlockType,
			Content:    ab.Content,
			Payload:    ab.Payload,
			Thinking:   ab.Thinking,
			ToolCallID: ab.ToolCallID,
		}
		if ab.BlockType == protocol.BlockTypeToolUse {
			b.ToolName = ob.ToolName
			b.ArgumentsJSON = argumentsFromAssembled(ab)
			turn.ToolUses = append(turn.ToolUses, b)
		}
		turn.Blocks = append(turn.Blocks, b)
	}

	if err := e.push(ctx, turn.Assembled); err != nil {
		// Keep blocks in the ring buffer; a later ReplayUnacked retries them.
		e.mu.Lock()
		e.lastErr = err
		e.mu.Unlock()
	}
	return turn, nil
}

func argumentsFromAssembled(ab protocol.AssembledBlock) string {
	if strings.TrimSpace(ab.InputJSON) != "" && json.Valid([]byte(ab.InputJSON)) {
		return ab.InputJSON
	}
	if len(ab.Payload) > 0 && json.Valid(ab.Payload) {
		return string(ab.Payload)
	}
	return "{}"
}
