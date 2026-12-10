package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

// streamFlushInterval bounds how often incremental block deltas are pushed to
// the Hub while a model response is still streaming (500ms-1s per the protocol).
const streamFlushInterval = 750 * time.Millisecond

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
	assembler := protocol.NewBlockAssembler(
		protocol.WithClock(e.cfg.Now),
		protocol.WithFlushInterval(streamFlushInterval),
	)
	seenMessages := map[uuid.UUID]struct{}{messageID: {}}
	toolNames := make(map[string]string)
	// SeqIndex is a stable position in the assistant message's block list, not a
	// stream event counter. A text/thinking segment gets a fresh index whenever
	// the block kind switches (thinking→text→tool_use→text), otherwise the later
	// text segment would be appended onto the earlier one. A tool_use keeps one
	// index per tool_call_id so interleaved tool calls still merge correctly.
	nextIndex := int32(0)
	activeKind := ""
	activeIndex := int32(0)
	toolIndex := make(map[string]int32)
	alloc := func() int32 {
		idx := nextIndex
		nextIndex++
		return idx
	}
	indexForKind := func(kind string) int32 {
		if activeKind != kind {
			activeIndex = alloc()
			activeKind = kind
		}
		return activeIndex
	}
	indexForTool := func(key string) int32 {
		activeKind = ""
		if idx, ok := toolIndex[key]; ok {
			return idx
		}
		idx := alloc()
		toolIndex[key] = idx
		return idx
	}
	turn := &assistantTurn{MessageID: messageID}
	lastFlush := e.cfg.Now()

	// pushDirty forwards currently eligible blocks as non-final deltas so the
	// desktop/web clients observe progress during long generations.
	pushDirty := func(force bool) error {
		if !force && e.cfg.Now().Sub(lastFlush) < streamFlushInterval {
			return nil
		}
		lastFlush = e.cfg.Now()
		var dirty []protocol.AssembledBlock
		if force {
			dirty = assembler.FlushAll()
		} else {
			dirty = assembler.DrainDirty()
		}
		if len(dirty) == 0 {
			return nil
		}
		return e.push(ctx, outboundFromAssembled(dirty, req.ParentMessageID, toolNames, false))
	}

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
			seenMessages[messageID] = struct{}{}
		}
		flushForce := false
		switch ev.Kind {
		case EventTextDelta:
			_, _ = assembler.ApplyDelta(protocol.BlockDelta{
				MessageID: messageID,
				SeqIndex:  indexForKind("text"),
				BlockType: protocol.BlockTypeText,
				TextDelta: ev.Text,
			})
			turn.Text += ev.Text
		case EventThinkingDelta:
			_, _ = assembler.ApplyDelta(protocol.BlockDelta{
				MessageID: messageID,
				SeqIndex:  indexForKind("thinking"),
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
				SeqIndex:       indexForTool(toolKey),
				BlockType:      protocol.BlockTypeToolUse,
				InputJSONDelta: ev.ArgumentsDelta,
				ToolCallID:     ev.ToolCallID,
				Completed:      ev.ToolComplete,
			})
			// A completed tool call must be durable before approval runs.
			flushForce = ev.ToolComplete
		case EventUsage:
			turn.Usage = ev.Usage
		case EventCompleted:
			turn.StopReason = ev.StopReason
			if err := pushDirty(true); err != nil {
				return nil, err
			}
			goto finished
		case EventError:
			return nil, fmt.Errorf("stream error %s: %s", ev.ErrorCode, ev.ErrorMessage)
		}
		if err := pushDirty(flushForce); err != nil {
			return nil, err
		}
	}

finished:
	if err := pushDirty(true); err != nil {
		return nil, err
	}
	var all []protocol.AssembledBlock
	for id := range seenMessages {
		all = append(all, assembler.MessageBlocks(id)...)
	}
	outbound := outboundFromAssembled(all, req.ParentMessageID, toolNames, true)
	turn.Assembled = outbound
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

	// Final blocks are authoritative: push them (with retry) so the Hub
	// overwrites every partial delta. A failure here fails the turn instead of
	// silently reporting success.
	if err := e.push(ctx, turn.Assembled); err != nil {
		return nil, fmt.Errorf("runtime: persist final blocks: %w", err)
	}
	return turn, nil
}

func outboundFromAssembled(abs []protocol.AssembledBlock, parentID uuid.UUID, toolNames map[string]string, final bool) []OutboundBlock {
	if len(abs) == 0 {
		return nil
	}
	status := MessageStatusStreaming
	if final {
		status = MessageStatusCompleted
	}
	out := make([]OutboundBlock, 0, len(abs))
	for _, ab := range abs {
		if final {
			ab.Completed = true
		}
		out = append(out, OutboundBlock{
			AssembledBlock:  ab,
			Role:            RoleAssistant,
			ParentMessageID: parentID,
			ToolName:        toolNames[ab.ToolCallID],
			Final:           final,
			Status:          status,
		})
	}
	return out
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
