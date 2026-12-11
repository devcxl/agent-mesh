package sessions

import "github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"

// PrependMessages merges an older page of persisted messages ahead of the
// transcript currently held by the store. Messages already present keep their
// position and content; blocks are keyed by (message_id, seq_index) so a
// replayed page never duplicates a block. It returns how many messages were
// newly added.
func (s *Store) PrependMessages(messages []hubclient.SessionMessage) int {
	s.ensure()
	if len(messages) == 0 {
		return 0
	}
	existing := make(map[string]bool, len(s.messageList))
	roles := make(map[string]string, len(s.messageList))
	knownBlocks := make(map[string]bool)
	for _, m := range s.messageList {
		existing[m.ID] = true
		roles[m.ID] = m.Role
		for _, b := range s.blocks[m.ID] {
			if b.ID != "" {
				knownBlocks[b.ID] = true
			}
		}
	}
	normalized := make([]hubclient.SessionMessage, 0, len(messages))
	for _, msg := range messages {
		if msg.ID == "" {
			continue
		}
		msg.Role = normalizeRole(msg.Role)
		msg.Status = normalizeMessageStatus(msg.Status)
		normalized = append(normalized, msg)
		roles[msg.ID] = msg.Role
	}
	if len(normalized) == 0 {
		return 0
	}

	// Merge blocks first so an overlapping message gains any blocks it did not
	// have without replacing the ones already streamed or snapshotted.
	for _, msg := range normalized {
		for _, blk := range msg.Blocks {
			if blk.ID != "" && knownBlocks[blk.ID] {
				continue
			}
			if s.block(BlockKey{MessageID: msg.ID, SeqIndex: blk.SeqIndex}) != nil {
				continue
			}
			if blk.ID != "" {
				knownBlocks[blk.ID] = true
			}
			s.putBlock(BlockKey{MessageID: msg.ID, SeqIndex: blk.SeqIndex}, blockFromPersisted(msg.ID, roles[msg.ID], blk))
		}
	}

	added := 0
	seen := make(map[string]bool, len(normalized))
	prepend := make([]*Message, 0, len(normalized))
	for _, msg := range normalized {
		if seen[msg.ID] {
			continue
		}
		seen[msg.ID] = true
		if existing[msg.ID] {
			continue
		}
		added++
		prepend = append(prepend, &Message{
			ID:       msg.ID,
			ParentID: msg.ParentID,
			DeviceID: msg.DeviceID,
			ModelID:  msg.ModelID,
			Role:     msg.Role,
			Status:   msg.Status,
			CostUSD:  msg.CostUSD,
		})
	}
	if added == 0 {
		return 0
	}
	s.messageList = append(prepend, s.messageList...)
	s.messageIdx = make(map[string]int, len(s.messageList))
	for i, m := range s.messageList {
		s.messageIdx[m.ID] = i
	}
	return added
}

// OldestMessageID returns the id of the oldest message the store holds, or ""
// when the transcript is empty.
func (s *Store) OldestMessageID() string {
	if len(s.messageList) == 0 {
		return ""
	}
	return s.messageList[0].ID
}

// NewestMessageID returns the id of the newest message the store holds.
func (s *Store) NewestMessageID() string {
	if len(s.messageList) == 0 {
		return ""
	}
	return s.messageList[len(s.messageList)-1].ID
}

// MessageCount is the number of messages in the transcript.
func (s *Store) MessageCount() int { return len(s.messageList) }

func blockFromPersisted(messageID, role string, blk hubclient.SessionBlock) *Block {
	b := &Block{
		ID:           blk.ID,
		MessageID:    messageID,
		SeqIndex:     blk.SeqIndex,
		Type:         normalizeBlockType(blk.BlockType),
		Role:         role,
		Content:      blk.Content,
		PayloadJSON:  blk.PayloadJSON,
		ToolID:       blk.ToolID,
		ToolCallID:   blk.ToolCallID,
		AttachmentID: blk.AttachmentID,
		Status:       BlockCompleted,
	}
	switch b.Type {
	case BlockThinking:
		b.Thinking = parseThinking(b.PayloadJSON)
		if b.Thinking != nil && b.Thinking.Text == "" {
			b.Thinking.Text = b.Content
		}
	case BlockToolResult:
		b.Diff = ExtractDiff(b.PayloadJSON, b.Content)
	case BlockToolUse:
		b.ToolName, b.ToolArguments = parseToolMeta(b.PayloadJSON)
	}
	return b
}
