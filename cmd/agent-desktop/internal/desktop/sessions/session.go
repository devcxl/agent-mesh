// Package sessions is the pure transcript model behind the desktop session
// panel. It assembles streamed message blocks keyed by (message_id,
// seq_index), tracks the session lifecycle, and extracts tool-result diffs.
// It performs no I/O and does not depend on the UI.
package sessions

import (
	"bytes"
	"encoding/json"
	"strings"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

// Block types as persisted in message_blocks.block_type.
const (
	BlockText       = "text"
	BlockThinking   = "thinking"
	BlockToolUse    = "tool_use"
	BlockToolResult = "tool_result"
	BlockAttachment = "attachment"
)

// Block statuses.
const (
	BlockStreaming = "streaming"
	BlockCompleted = "completed"
)

// Message statuses used by the wire protocol.
const (
	MessageStreaming = "streaming"
	MessageCompleted = "completed"
	MessageFailed    = "failed"
)

// parseToolMeta extracts the tool name and arguments JSON from a persisted
// tool_use payload ({"tool_name":"bash","arguments":{…}}).
func parseToolMeta(raw string) (name, arguments string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return "", ""
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return "", ""
	}
	for _, key := range []string{"tool_name", "name"} {
		if v, ok := payload[key]; ok {
			var s string
			if json.Unmarshal(v, &s) == nil && strings.TrimSpace(s) != "" {
				name = strings.TrimSpace(s)
				break
			}
		}
	}
	if v, ok := payload["arguments"]; ok && len(v) > 0 {
		arguments = compactJSON(v)
	}
	return name, arguments
}

func compactJSON(raw json.RawMessage) string {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err == nil {
		return buf.String()
	}
	return strings.TrimSpace(string(raw))
}

// Thinking preserves provider reasoning content and its replay signature.
type Thinking struct {
	Provider         string
	Text             string
	Signature        string
	ThoughtSignature string
}

// Diff is a tool-result change set: either a unified diff, or the old and new
// texts the tool compared.
type Diff struct {
	Unified string
	Old     string
	New     string
}

// Empty reports whether the diff carries no comparison.
func (d Diff) Empty() bool {
	return strings.TrimSpace(d.Unified) == "" &&
		strings.TrimSpace(d.Old) == "" &&
		strings.TrimSpace(d.New) == ""
}

// Pair returns the old and new texts for a diff viewer, splitting a unified
// diff when the payload only carried one.
func (d Diff) Pair() (oldText, newText string) {
	if d.Old != "" || d.New != "" {
		return d.Old, d.New
	}
	return splitUnified(d.Unified)
}

// Block is one assembled message block.
type Block struct {
	ID          string
	MessageID   string
	SeqIndex    int32
	Type        string
	Role        string
	Content     string
	PayloadJSON string
	ToolID      string
	ToolCallID  string
	ToolName    string
	// ToolArguments is the JSON argument object recorded in the tool_use
	// payload. Views redact before rendering it.
	ToolArguments string
	AttachmentID  string
	Thinking      *Thinking
	Status        string
	Diff          *Diff

	// Optimistic marks a block the desktop inserted before the Hub confirmed
	// it. A final delta for the same (message, seq) replaces its content
	// instead of appending, so a user follow-up is not duplicated.
	Optimistic bool

	// ApprovalID links this tool block to the pending approval that guards
	// it, resolved by message block id or tool id.
	ApprovalID string
}

// Key identifies a block on the stream.
func (b Block) Key() BlockKey { return BlockKey{MessageID: b.MessageID, SeqIndex: b.SeqIndex} }

// BlockKey is the stream identity of a block.
type BlockKey struct {
	MessageID string
	SeqIndex  int32
}

// UserBlock is one block of a locally composed user follow-up. It is what the
// transcript store and the Hub request both need; the Hub numbers seq indexes
// by request order.
type UserBlock struct {
	Type         string
	Content      string
	AttachmentID string
	SeqIndex     int32
}

// Message is the metadata of one transcript message. Blocks are exposed flat
// in State.Blocks and carry the same role, so views can render a virtualized
// list without nesting.
type Message struct {
	ID       string
	ParentID string
	DeviceID string
	ModelID  string
	Role     string
	Status   string
	CostUSD  string
	// Optimistic marks a locally inserted user follow-up that the Hub has not
	// confirmed yet. It is reconciled by message id or dropped on failure.
	Optimistic bool
	// roleDefaulted marks a message created from a delta without a sender,
	// which used the historical assistant default. A later delta or snapshot
	// carrying the real role may correct it.
	roleDefaulted bool
}

// State is an immutable snapshot of the assembled session.
type State struct {
	SessionID              string
	WorkspaceID            string
	Status                 string
	HeadMessageID          string
	Summary                string
	CompactedUpToMessageID string
	MaxBudgetUSD           string
	SpentUSD               string
	ReservedBudgetUSD      string
	LastEventID            string

	Streaming     bool
	Unread        bool
	Reconnecting  bool
	RetryAttempts int
	Err           string

	ApprovalBatchID string
	ApprovalPending int

	Messages []Message
	Blocks   []Block
}

// Store assembles one session transcript. The zero value is usable but call
// Reset before streaming a session.
type Store struct {
	sessionID   string
	workspaceID string
	status      string
	head        string
	summary     string
	compacted   string
	maxBudget   string
	spent       string
	reserved    string

	streaming     bool
	unread        bool
	focused       bool
	reconnecting  bool
	retryAttempts int
	errText       string

	approvalBatchID string
	approvalPending int

	lastEventID string
	messageList []*Message
	messageIdx  map[string]int
	blocks      map[string]map[int32]*Block
}

// Reset clears the store and starts a new session.
func (s *Store) Reset(sessionID, workspaceID string) {
	*s = Store{
		sessionID:   sessionID,
		workspaceID: workspaceID,
		messageIdx:  map[string]int{},
		blocks:      map[string]map[int32]*Block{},
	}
}

// SessionID is the session the store follows.
func (s *Store) SessionID() string { return s.sessionID }

func (s *Store) ensure() {
	if s.messageIdx == nil {
		s.messageIdx = map[string]int{}
	}
	if s.blocks == nil {
		s.blocks = map[string]map[int32]*Block{}
	}
}

// SetFocused records whether the session panel is in front, which decides
// whether lifecycle changes mark the session unread.
func (s *Store) SetFocused(focused bool) {
	s.focused = focused
	if focused {
		s.unread = false
	}
}

// MarkRead clears the unread indicator.
func (s *Store) MarkRead() { s.unread = false }

// ClearCursor drops the Last-Event-ID cursor so the next subscription asks the
// Hub for a snapshot instead of replaying events the store no longer holds.
func (s *Store) ClearCursor() {
	s.lastEventID = ""
}

// SetCursor seeds the Last-Event-ID cursor from the offline cache so a
// reconnect resumes where phase 1 stopped.
func (s *Store) SetCursor(cursor string) {
	cursor = strings.TrimSpace(cursor)
	if cursor == "" {
		return
	}
	s.lastEventID = cursor
}

// NoteReconnect records a broken stream. The stream client reconnects with
// capped backoff; the count is only informational.
func (s *Store) NoteReconnect(err error) {
	s.reconnecting = true
	s.retryAttempts++
	s.streaming = false
	if err != nil {
		s.errText = err.Error()
	}
}

// NoteConnected clears the reconnect/error state after a successful
// (re)connection or snapshot.
func (s *Store) NoteConnected() {
	s.reconnecting = false
	s.retryAttempts = 0
	s.errText = ""
}

// ApplyEvent applies one typed stream event and reports whether state changed.
func (s *Store) ApplyEvent(ev hubclient.SessionEvent) bool {
	switch ev.Kind {
	case hubclient.SessionEventSnapshot:
		if ev.Snapshot == nil {
			return false
		}
		s.ApplySnapshot(*ev.Snapshot, ev.EventID)
		return true
	case hubclient.SessionEventBlockDelta:
		if ev.Delta == nil {
			return false
		}
		return s.ApplyDelta(*ev.Delta, ev.EventID)
	case hubclient.SessionEventStatus:
		if ev.Status == nil {
			return false
		}
		return s.ApplyStatus(*ev.Status, ev.EventID)
	case hubclient.SessionEventApproval:
		if ev.Approval == nil {
			return false
		}
		if !s.acceptCursor(ev.EventID) {
			return false
		}
		s.approvalBatchID = ev.Approval.ApprovalBatchID
		s.approvalPending = ev.Approval.Count
		return true
	case hubclient.SessionEventReconnect:
		if ev.Reconnect == nil {
			return false
		}
		s.reconnecting = true
		return true
	default:
		return false
	}
}

// ApplySnapshot replaces the transcript with the Hub's authoritative snapshot.
// A snapshot is always applied, even when its cursor is not newer, because it
// is the recovery path after a replay gap.
func (s *Store) ApplySnapshot(snap hubclient.SessionSnapshot, eventID string) {
	if snap.SessionID != "" {
		s.sessionID = snap.SessionID
	}
	s.workspaceID = firstNonEmpty(snap.WorkspaceID, s.workspaceID)
	s.status = snap.Status
	s.head = snap.HeadMessage
	s.summary = snap.Summary
	s.compacted = snap.CompactedUpToID
	s.maxBudget = snap.MaxBudgetUSD
	s.spent = snap.SpentUSD
	s.reserved = snap.ReservedBudgetUSD
	s.streaming = isStreamingStatus(snap.Status)
	if s.streaming {
		s.reconnecting = false
	}
	if terminalStatus(snap.Status) {
		s.streaming = false
	}
	s.errText = ""
	s.reconnecting = false

	s.messageList = nil
	s.messageIdx = map[string]int{}
	s.blocks = map[string]map[int32]*Block{}
	for _, msg := range snap.Messages {
		m := &Message{
			ID:       msg.ID,
			ParentID: msg.ParentID,
			DeviceID: msg.DeviceID,
			ModelID:  msg.ModelID,
			Role:     normalizeRole(msg.Role),
			Status:   normalizeMessageStatus(msg.Status),
			CostUSD:  msg.CostUSD,
		}
		s.messageIdx[m.ID] = len(s.messageList)
		s.messageList = append(s.messageList, m)
		lastSeq := int32(-1)
		for _, blk := range msg.Blocks {
			if blk.SeqIndex > lastSeq {
				lastSeq = blk.SeqIndex
			}
			key := BlockKey{MessageID: m.ID, SeqIndex: blk.SeqIndex}
			b := &Block{
				ID:           blk.ID,
				MessageID:    m.ID,
				SeqIndex:     blk.SeqIndex,
				Type:         normalizeBlockType(blk.BlockType),
				Role:         m.Role,
				Content:      blk.Content,
				PayloadJSON:  blk.PayloadJSON,
				ToolID:       blk.ToolID,
				ToolCallID:   blk.ToolCallID,
				AttachmentID: blk.AttachmentID,
				Status:       BlockCompleted,
			}
			if b.Type == BlockThinking {
				b.Thinking = parseThinking(b.PayloadJSON)
				if b.Thinking != nil && b.Thinking.Text == "" {
					b.Thinking.Text = b.Content
				}
			}
			if b.Type == BlockToolResult {
				b.Diff = ExtractDiff(b.PayloadJSON, b.Content)
			}
			if b.Type == BlockToolUse {
				b.ToolName, b.ToolArguments = parseToolMeta(b.PayloadJSON)
			}
			s.putBlock(key, b)
		}
		// The snapshot does not carry a per-block final flag. A streaming
		// message's last block is the one still growing.
		if m.Status == MessageStreaming && lastSeq >= 0 {
			if b := s.block(BlockKey{MessageID: m.ID, SeqIndex: lastSeq}); b != nil {
				b.Status = BlockStreaming
			}
		}
	}
	s.advanceCursor(eventID)
}

// ApplyDelta merges one block delta. Duplicate replay (cursor not newer than
// the last applied event) is ignored.
func (s *Store) ApplyDelta(d hubclient.SessionBlockDelta, eventID string) bool {
	s.ensure()
	messageID := strings.TrimSpace(d.MessageID)
	if messageID == "" || d.SeqIndex < 0 {
		return false
	}
	if !s.acceptCursor(eventID) {
		return false
	}
	blockType := normalizeBlockType(d.BlockType)
	if blockType == "" {
		blockType = BlockText
	}
	key := BlockKey{MessageID: messageID, SeqIndex: d.SeqIndex}
	b := s.block(key)
	if b == nil {
		role := s.addDeltaMessage(messageID, d.Role)
		b = &Block{
			MessageID: messageID,
			SeqIndex:  d.SeqIndex,
			Type:      blockType,
			Role:      role,
			Status:    BlockStreaming,
		}
		s.putBlock(key, b)
	} else if b.Type == "" {
		b.Type = blockType
	}
	if d.Delta != "" {
		if b.Optimistic && d.IsFinal {
			// The Hub republishes the persisted user block verbatim. Replace
			// the optimistic content instead of appending it twice.
			b.Content = d.Delta
			b.Optimistic = false
		} else {
			b.Content += d.Delta
		}
	}
	if d.IsFinal {
		b.Optimistic = false
	}
	if d.Payload != "" {
		b.PayloadJSON = mergePayloadJSON(b.PayloadJSON, d.Payload)
	}
	if d.ToolCallID != "" {
		b.ToolCallID = d.ToolCallID
	}
	if d.ToolID != "" {
		b.ToolID = d.ToolID
	}
	if d.AttachmentID != "" {
		b.AttachmentID = d.AttachmentID
	}
	if b.AttachmentID == "" {
		b.AttachmentID = attachmentIDFromPayload(b.PayloadJSON)
	}
	if d.Status != "" {
		b.Status = normalizeBlockStatus(d.Status)
	}
	if d.IsFinal {
		b.Status = BlockCompleted
	}
	if b.Type == BlockThinking {
		next := parseThinking(b.PayloadJSON)
		if next != nil {
			if b.Thinking == nil {
				b.Thinking = &Thinking{}
			}
			if next.Provider != "" {
				b.Thinking.Provider = next.Provider
			}
			if next.Signature != "" {
				b.Thinking.Signature = next.Signature
			}
			if next.ThoughtSignature != "" {
				b.Thinking.ThoughtSignature = next.ThoughtSignature
			}
			if next.Text != "" {
				b.Thinking.Text = next.Text
			}
		}
		if b.Thinking == nil {
			b.Thinking = &Thinking{Text: b.Content}
		}
	}
	if b.Type == BlockToolResult {
		b.Diff = ExtractDiff(b.PayloadJSON, b.Content)
	}
	if b.Type == BlockToolUse {
		b.ToolName, b.ToolArguments = parseToolMeta(b.PayloadJSON)
	}
	if d.IsFinal {
		s.markMessageCompleteIfDone(messageID)
	}
	return true
}

// ApplyStatus applies a session status transition.
func (s *Store) ApplyStatus(st hubclient.SessionStatusEvent, eventID string) bool {
	if !s.acceptCursor(eventID) {
		return false
	}
	next := st.NewStatus
	if next == "" {
		next = st.PreviousStatus
	}
	s.status = next
	s.streaming = isStreamingStatus(next)
	if st.HeadMessageID != "" {
		s.head = st.HeadMessageID
	}
	if terminalStatus(next) {
		s.streaming = false
		s.reconnecting = false
		s.errText = ""
		for _, m := range s.messageList {
			if m.Status == MessageStreaming {
				if failedStatus(next) {
					m.Status = MessageFailed
				} else {
					m.Status = MessageCompleted
				}
			}
		}
		for _, seq := range s.blocks {
			for _, b := range seq {
				if b.Status == BlockStreaming {
					b.Status = BlockCompleted
				}
			}
		}
		s.approvalPending = 0
	} else if approvalStatus(next) {
		s.approvalPending = max(1, s.approvalPending)
	}
	if !s.focused && (approvalStatus(next) || terminalStatus(next)) {
		s.unread = true
	}
	return true
}

// Snapshot returns a deep copy of the assembled state, with blocks in stable
// message order and then seq_index order.
