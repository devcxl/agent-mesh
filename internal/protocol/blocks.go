package protocol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	MinBlockFlushInterval     = 500 * time.Millisecond
	DefaultBlockFlushInterval = 750 * time.Millisecond
	MaxBlockFlushInterval     = 1000 * time.Millisecond
)

var (
	ErrInvalidBlockKey  = errors.New("protocol: invalid block key (nil message_id or negative seq_index)")
	ErrInvalidBlockType = errors.New("protocol: invalid block type")
	ErrBlockTypeChanged = errors.New("protocol: block_type cannot change for existing (message_id, seq_index)")
)

// BlockType identifies the canonical message_blocks.block_type discriminator.
type BlockType string

const (
	BlockTypeText       BlockType = "text"
	BlockTypeThinking   BlockType = "thinking"
	BlockTypeToolUse    BlockType = "tool_use"
	BlockTypeToolResult BlockType = "tool_result"
	BlockTypeAttachment BlockType = "attachment"
)

// Valid reports whether b is one of the 5 persisted message_blocks types.
func (b BlockType) Valid() bool {
	switch b {
	case BlockTypeText, BlockTypeThinking, BlockTypeToolUse, BlockTypeToolResult, BlockTypeAttachment:
		return true
	default:
		return false
	}
}

// ThinkingPayload preserves provider-specific reasoning content and cryptographic signatures
// (Anthropic signature and Gemini thought_signature) required for multi-turn replay.
type ThinkingPayload struct {
	Provider         string `json:"provider,omitempty"`
	Thinking         string `json:"thinking,omitempty"`
	Signature        string `json:"signature,omitempty"`
	ThoughtSignature string `json:"thought_signature,omitempty"`
}

// BlockKey uniquely identifies a streamed block by (message_id, seq_index).
type BlockKey struct {
	MessageID uuid.UUID
	SeqIndex  int32
}

// BlockDelta represents an incremental streaming update for a single message block.
type BlockDelta struct {
	MessageID      uuid.UUID
	SeqIndex       int32
	BlockType      BlockType
	TextDelta      string
	InputJSONDelta string
	PayloadPatch   json.RawMessage
	Thinking       *ThinkingPayload
	ToolID         *uuid.UUID
	ToolCallID     string
	AttachmentID   *uuid.UUID
	Completed      bool
}

// AssembledBlock is the materialized state of a (message_id, seq_index) block ready for
// live fan-out and throttled PostgreSQL UPSERT.
type AssembledBlock struct {
	MessageID    uuid.UUID
	SeqIndex     int32
	BlockType    BlockType
	Content      string
	InputJSON    string
	Payload      json.RawMessage
	Thinking     *ThinkingPayload
	ToolID       *uuid.UUID
	ToolCallID   string
	AttachmentID *uuid.UUID
	Completed    bool
	UpdatedAt    time.Time
	FlushedAt    time.Time
}

type blockEntry struct {
	block        AssembledBlock
	dirty        bool
	forceFlush   bool
	firstDirtyAt time.Time
}

// BlockAssemblerOption configures a BlockAssembler.
type BlockAssemblerOption func(*BlockAssembler)

// WithFlushInterval configures the throttled DB flush interval, clamped to [500ms, 1s].
func WithFlushInterval(d time.Duration) BlockAssemblerOption {
	return func(a *BlockAssembler) {
		if d <= 0 {
			a.flushInterval = DefaultBlockFlushInterval
			return
		}
		if d < MinBlockFlushInterval {
			d = MinBlockFlushInterval
		}
		if d > MaxBlockFlushInterval {
			d = MaxBlockFlushInterval
		}
		a.flushInterval = d
	}
}

// WithClock overrides the clock source (intended for deterministic tests).
func WithClock(now func() time.Time) BlockAssemblerOption {
	return func(a *BlockAssembler) {
		if now != nil {
			a.now = now
		}
	}
}

// BlockAssembler accumulates streaming block deltas keyed by (message_id, seq_index)
// and tracks dirty blocks for 500ms-1s throttled persistence or forced terminal flush.
type BlockAssembler struct {
	mu            sync.Mutex
	blocks        map[BlockKey]*blockEntry
	flushInterval time.Duration
	now           func() time.Time
}

// NewBlockAssembler creates a new thread-safe BlockAssembler.
func NewBlockAssembler(opts ...BlockAssemblerOption) *BlockAssembler {
	a := &BlockAssembler{
		blocks:        make(map[BlockKey]*blockEntry),
		flushInterval: DefaultBlockFlushInterval,
		now:           time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}
	return a
}

// ApplyDelta merges an incremental delta into the block identified by (MessageID, SeqIndex).
func (a *BlockAssembler) ApplyDelta(delta BlockDelta) (AssembledBlock, error) {
	if delta.MessageID == uuid.Nil || delta.SeqIndex < 0 {
		return AssembledBlock{}, ErrInvalidBlockKey
	}
	if !delta.BlockType.Valid() {
		return AssembledBlock{}, fmt.Errorf("%w: %q", ErrInvalidBlockType, delta.BlockType)
	}

	now := a.now()
	key := BlockKey{MessageID: delta.MessageID, SeqIndex: delta.SeqIndex}

	a.mu.Lock()
	defer a.mu.Unlock()

	entry, exists := a.blocks[key]
	if !exists {
		entry = &blockEntry{
			block: AssembledBlock{
				MessageID: delta.MessageID,
				SeqIndex:  delta.SeqIndex,
				BlockType: delta.BlockType,
				Payload:   json.RawMessage(`{}`),
			},
		}
		a.blocks[key] = entry
	} else if entry.block.BlockType != delta.BlockType {
		return AssembledBlock{}, fmt.Errorf("%w: existing=%s got=%s", ErrBlockTypeChanged, entry.block.BlockType, delta.BlockType)
	}

	b := &entry.block

	if delta.TextDelta != "" {
		b.Content += delta.TextDelta
	}

	if delta.InputJSONDelta != "" {
		b.InputJSON += delta.InputJSONDelta
		if json.Valid([]byte(b.InputJSON)) {
			merged, err := mergeJSONObjects(b.Payload, json.RawMessage(b.InputJSON))
			if err == nil {
				b.Payload = merged
			}
		}
	}

	if len(bytes.TrimSpace(delta.PayloadPatch)) > 0 {
		if json.Valid(delta.PayloadPatch) {
			merged, err := mergeJSONObjects(b.Payload, delta.PayloadPatch)
			if err == nil {
				b.Payload = merged
			} else {
				b.Payload = cloneJSON(delta.PayloadPatch)
			}
		}
	}

	if delta.BlockType == BlockTypeThinking || delta.Thinking != nil {
		if b.Thinking == nil {
			b.Thinking = &ThinkingPayload{}
		}
		if delta.Thinking != nil {
			if delta.Thinking.Provider != "" {
				b.Thinking.Provider = delta.Thinking.Provider
			}
			if delta.Thinking.Thinking != "" {
				b.Thinking.Thinking += delta.Thinking.Thinking
				if delta.TextDelta == "" {
					b.Content += delta.Thinking.Thinking
				}
			}
			if delta.Thinking.Signature != "" {
				b.Thinking.Signature = delta.Thinking.Signature
			}
			if delta.Thinking.ThoughtSignature != "" {
				b.Thinking.ThoughtSignature = delta.Thinking.ThoughtSignature
			}
		}
		if delta.TextDelta != "" && (delta.Thinking == nil || delta.Thinking.Thinking == "") {
			b.Thinking.Thinking += delta.TextDelta
		}
		if rawThinking, err := json.Marshal(b.Thinking); err == nil {
			if merged, mergeErr := mergeJSONObjects(b.Payload, rawThinking); mergeErr == nil {
				b.Payload = merged
			} else {
				b.Payload = rawThinking
			}
		}
	}

	if delta.ToolID != nil {
		cp := *delta.ToolID
		b.ToolID = &cp
	}
	if delta.ToolCallID != "" {
		b.ToolCallID = delta.ToolCallID
	}
	if delta.AttachmentID != nil {
		cp := *delta.AttachmentID
		b.AttachmentID = &cp
	}
	if delta.Completed {
		b.Completed = true
		entry.forceFlush = true
	}

	b.UpdatedAt = now
	if !entry.dirty {
		entry.dirty = true
		entry.firstDirtyAt = now
	}

	return cloneAssembledBlock(entry.block), nil
}

// DrainDirty returns all dirty blocks eligible for persistence: either marked for forced
// flush (block completion) or dirty for at least the configured throttle interval (500ms-1s).
// Returned blocks are marked clean and sorted by (MessageID, SeqIndex).
func (a *BlockAssembler) DrainDirty() []AssembledBlock {
	now := a.now()

	a.mu.Lock()
	defer a.mu.Unlock()

	var out []AssembledBlock
	for _, entry := range a.blocks {
		if !entry.dirty {
			continue
		}
		if !entry.forceFlush && now.Sub(entry.firstDirtyAt) < a.flushInterval {
			continue
		}
		entry.dirty = false
		entry.forceFlush = false
		entry.firstDirtyAt = time.Time{}
		entry.block.FlushedAt = now
		out = append(out, cloneAssembledBlock(entry.block))
	}

	sortAssembledBlocks(out)
	return out
}

// FlushDirty is an alias for DrainDirty.
func (a *BlockAssembler) FlushDirty() []AssembledBlock {
	return a.DrainDirty()
}

// FlushMessage forces an immediate flush of all dirty blocks belonging to messageID,
// regardless of the throttle interval (used on completion, status transition, or error).
func (a *BlockAssembler) FlushMessage(messageID uuid.UUID) []AssembledBlock {
	now := a.now()

	a.mu.Lock()
	defer a.mu.Unlock()

	var out []AssembledBlock
	for key, entry := range a.blocks {
		if key.MessageID != messageID || !entry.dirty {
			continue
		}
		entry.dirty = false
		entry.forceFlush = false
		entry.firstDirtyAt = time.Time{}
		entry.block.FlushedAt = now
		out = append(out, cloneAssembledBlock(entry.block))
	}

	sortAssembledBlocks(out)
	return out
}

// FlushAll forces an immediate flush of every dirty block across all messages,
// ignoring the throttle interval (used on shutdown, error, or state transition).
func (a *BlockAssembler) FlushAll() []AssembledBlock {
	now := a.now()

	a.mu.Lock()
	defer a.mu.Unlock()

	var out []AssembledBlock
	for _, entry := range a.blocks {
		if !entry.dirty {
			continue
		}
		entry.dirty = false
		entry.forceFlush = false
		entry.firstDirtyAt = time.Time{}
		entry.block.FlushedAt = now
		out = append(out, cloneAssembledBlock(entry.block))
	}

	sortAssembledBlocks(out)
	return out
}

// EvictMessage removes all blocks for messageID from in-memory tracking to bound memory usage.
func (a *BlockAssembler) EvictMessage(messageID uuid.UUID) {
	a.mu.Lock()
	defer a.mu.Unlock()

	for key := range a.blocks {
		if key.MessageID == messageID {
			delete(a.blocks, key)
		}
	}
}

// FlushAndEvictMessage flushes any remaining dirty blocks for messageID and removes them from memory.
func (a *BlockAssembler) FlushAndEvictMessage(messageID uuid.UUID) []AssembledBlock {
	now := a.now()

	a.mu.Lock()
	defer a.mu.Unlock()

	var out []AssembledBlock
	for key, entry := range a.blocks {
		if key.MessageID != messageID {
			continue
		}
		if entry.dirty {
			entry.dirty = false
			entry.forceFlush = false
			entry.firstDirtyAt = time.Time{}
			entry.block.FlushedAt = now
			out = append(out, cloneAssembledBlock(entry.block))
		}
		delete(a.blocks, key)
	}

	sortAssembledBlocks(out)
	return out
}

// GetBlock returns a snapshot of the block at (messageID, seqIndex) if present.
func (a *BlockAssembler) GetBlock(messageID uuid.UUID, seqIndex int32) (AssembledBlock, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()

	entry, ok := a.blocks[BlockKey{MessageID: messageID, SeqIndex: seqIndex}]
	if !ok {
		return AssembledBlock{}, false
	}
	return cloneAssembledBlock(entry.block), true
}

// MessageBlocks returns a sorted snapshot of all tracked blocks for messageID.
func (a *BlockAssembler) MessageBlocks(messageID uuid.UUID) []AssembledBlock {
	a.mu.Lock()
	defer a.mu.Unlock()

	var out []AssembledBlock
	for key, entry := range a.blocks {
		if key.MessageID == messageID {
			out = append(out, cloneAssembledBlock(entry.block))
		}
	}
	sortAssembledBlocks(out)
	return out
}

// DirtyCount returns the number of currently dirty blocks buffered in memory.
func (a *BlockAssembler) DirtyCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()

	count := 0
	for _, entry := range a.blocks {
		if entry.dirty {
			count++
		}
	}
	return count
}

func sortAssembledBlocks(blocks []AssembledBlock) {
	sort.Slice(blocks, func(i, j int) bool {
		if blocks[i].MessageID != blocks[j].MessageID {
			return strings.Compare(blocks[i].MessageID.String(), blocks[j].MessageID.String()) < 0
		}
		return blocks[i].SeqIndex < blocks[j].SeqIndex
	})
}

func cloneAssembledBlock(b AssembledBlock) AssembledBlock {
	cp := b
	if b.Payload != nil {
		cp.Payload = cloneJSON(b.Payload)
	}
	if b.Thinking != nil {
		t := *b.Thinking
		cp.Thinking = &t
	}
	if b.ToolID != nil {
		id := *b.ToolID
		cp.ToolID = &id
	}
	if b.AttachmentID != nil {
		id := *b.AttachmentID
		cp.AttachmentID = &id
	}
	return cp
}

func cloneJSON(raw json.RawMessage) json.RawMessage {
	if raw == nil {
		return nil
	}
	out := make([]byte, len(raw))
	copy(out, raw)
	return json.RawMessage(out)
}

func mergeJSONObjects(base, patch json.RawMessage) (json.RawMessage, error) {
	var baseMap map[string]any
	if len(bytes.TrimSpace(base)) == 0 {
		baseMap = make(map[string]any)
	} else if err := json.Unmarshal(base, &baseMap); err != nil {
		return nil, err
	}

	var patchMap map[string]any
	if err := json.Unmarshal(patch, &patchMap); err != nil {
		return nil, err
	}

	for k, v := range patchMap {
		baseMap[k] = v
	}

	out, err := json.Marshal(baseMap)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(out), nil
}
