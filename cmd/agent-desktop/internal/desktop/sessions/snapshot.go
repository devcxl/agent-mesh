package sessions

import (
	"encoding/json"
	"sort"
	"strings"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func (s *Store) Snapshot() State {
	out := State{
		SessionID:              s.sessionID,
		WorkspaceID:            s.workspaceID,
		Status:                 s.status,
		HeadMessageID:          s.head,
		Summary:                s.summary,
		CompactedUpToMessageID: s.compacted,
		MaxBudgetUSD:           s.maxBudget,
		SpentUSD:               s.spent,
		ReservedBudgetUSD:      s.reserved,
		LastEventID:            s.lastEventID,
		Streaming:              s.streaming,
		Unread:                 s.unread,
		Reconnecting:           s.reconnecting,
		RetryAttempts:          s.retryAttempts,
		Err:                    s.errText,
		ApprovalBatchID:        s.approvalBatchID,
		ApprovalPending:        s.approvalPending,
	}
	for _, m := range s.messageList {
		out.Messages = append(out.Messages, *m)
	}
	index := make(map[string]int, len(s.messageList))
	for i, m := range s.messageList {
		index[m.ID] = i
	}
	for _, m := range s.messageList {
		seq := s.blocks[m.ID]
		keys := make([]int32, 0, len(seq))
		for k := range seq {
			keys = append(keys, k)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		for _, k := range keys {
			out.Blocks = append(out.Blocks, cloneBlock(*seq[k]))
		}
	}
	// Blocks from messages not in messageList (defensive) are appended last.
	for mid, seq := range s.blocks {
		if _, ok := index[mid]; ok {
			continue
		}
		for _, b := range seq {
			out.Blocks = append(out.Blocks, cloneBlock(*b))
		}
	}
	return out
}

func (s *Store) addDeltaMessage(messageID, roleRaw string) string {
	if idx, ok := s.messageIdx[messageID]; ok && idx < len(s.messageList) {
		m := s.messageList[idx]
		if m.Status == MessageCompleted || m.Status == "" {
			m.Status = MessageStreaming
		}
		if role := normalizeMessageRole(roleRaw); role != "" && m.roleDefaulted {
			m.Role = role
			m.roleDefaulted = false
			for _, b := range s.blocks[messageID] {
				b.Role = role
			}
		}
		return m.Role
	}
	role := normalizeMessageRole(roleRaw)
	defaulted := false
	if role == "" {
		// Gateways that predate BlockDeltaEvent.role only stream assistant
		// output; user follow-ups always carry the role field.
		role = "assistant"
		defaulted = true
	}
	m := &Message{ID: messageID, Role: role, Status: MessageStreaming, roleDefaulted: defaulted}
	s.messageIdx[messageID] = len(s.messageList)
	s.messageList = append(s.messageList, m)
	return role
}

// attachmentIDFromPayload extracts the enriched attachment id the Hub writes
// into an attachment block payload.
func attachmentIDFromPayload(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var payload struct {
		AttachmentID string `json:"attachment_id"`
	}
	if json.Unmarshal([]byte(raw), &payload) != nil {
		return ""
	}
	return strings.TrimSpace(payload.AttachmentID)
}

// normalizeMessageRole maps "MESSAGE_ROLE_USER" and "user" to "user" and
// returns "" for an unknown/unspecified sender.
func normalizeMessageRole(raw string) string {
	role := normalizeRole(raw)
	switch role {
	case "user", "assistant", "tool", "system":
		return role
	default:
		return ""
	}
}

// HasMessage reports whether the transcript already contains messageID.
func (s *Store) HasMessage(messageID string) bool {
	_, ok := s.messageIdx[messageID]
	return ok
}

// InsertUserMessage inserts a locally known user message and its blocks. It is
// used for the optimistic transcript entry and to repair it after a snapshot.
// A message that already exists is left untouched.
func (s *Store) InsertUserMessage(messageID string, blocks []UserBlock) bool {
	messageID = strings.TrimSpace(messageID)
	if messageID == "" {
		return false
	}
	s.ensure()
	if _, ok := s.messageIdx[messageID]; ok {
		return false
	}
	m := &Message{ID: messageID, Role: "user", Status: MessageCompleted, Optimistic: true}
	s.messageIdx[messageID] = len(s.messageList)
	s.messageList = append(s.messageList, m)
	for i, blk := range blocks {
		seq := blk.SeqIndex
		if seq < 0 {
			seq = int32(i)
		}
		key := BlockKey{MessageID: messageID, SeqIndex: seq}
		b := &Block{
			MessageID:    messageID,
			SeqIndex:     seq,
			Type:         normalizeBlockType(blk.Type),
			Role:         "user",
			Content:      blk.Content,
			AttachmentID: blk.AttachmentID,
			Status:       BlockCompleted,
			Optimistic:   true,
		}
		if b.Type == "" {
			b.Type = BlockText
		}
		s.putBlock(key, b)
	}
	return true
}

// RenameMessage moves a message and its blocks from oldID to newID. When the
// Hub already streamed the confirmed message under newID, the optimistic copy
// is dropped instead of duplicated.
func (s *Store) RenameMessage(oldID, newID string) bool {
	oldID, newID = strings.TrimSpace(oldID), strings.TrimSpace(newID)
	if oldID == "" || newID == "" || oldID == newID {
		return false
	}
	idx, ok := s.messageIdx[oldID]
	if !ok {
		return false
	}
	if s.HasMessage(newID) {
		// The Hub streamed the confirmed message first. Move over any block
		// the stream has not delivered yet, then drop the optimistic copy.
		if seq := s.blocks[oldID]; seq != nil {
			for idx, b := range seq {
				if _, ok := s.blocks[newID][idx]; ok {
					continue
				}
				copied := *b
				copied.MessageID = newID
				s.putBlock(BlockKey{MessageID: newID, SeqIndex: idx}, &copied)
			}
		}
		s.RemoveMessage(oldID)
		return true
	}
	s.messageList[idx].ID = newID
	s.messageList[idx].Optimistic = false
	delete(s.messageIdx, oldID)
	s.messageIdx[newID] = idx
	if seq := s.blocks[oldID]; seq != nil {
		delete(s.blocks, oldID)
		for _, b := range seq {
			b.MessageID = newID
		}
		s.blocks[newID] = seq
	}
	return true
}

// RemoveMessage drops a message and its blocks. It is the rollback path for an
// optimistic insert whose append failed.
func (s *Store) RemoveMessage(messageID string) bool {
	idx, ok := s.messageIdx[messageID]
	if !ok {
		return false
	}
	s.messageList = append(s.messageList[:idx], s.messageList[idx+1:]...)
	delete(s.blocks, messageID)
	s.messageIdx = make(map[string]int, len(s.messageList))
	for i, m := range s.messageList {
		s.messageIdx[m.ID] = i
	}
	return true
}

func (s *Store) markMessageCompleteIfDone(messageID string) {
	seq := s.blocks[messageID]
	if len(seq) == 0 {
		return
	}
	for _, b := range seq {
		if b.Status != BlockCompleted {
			return
		}
	}
	if idx, ok := s.messageIdx[messageID]; ok {
		s.messageList[idx].Status = MessageCompleted
	}
}

func (s *Store) block(key BlockKey) *Block {
	if s.blocks == nil {
		return nil
	}
	seq := s.blocks[key.MessageID]
	if seq == nil {
		return nil
	}
	return seq[key.SeqIndex]
}

func (s *Store) putBlock(key BlockKey, b *Block) {
	if s.blocks[key.MessageID] == nil {
		s.blocks[key.MessageID] = map[int32]*Block{}
	}
	s.blocks[key.MessageID][key.SeqIndex] = b
}

// LinkApprovals attaches pending approvals to their tool blocks by message
// block id first, then tool id. It clears links that no longer match.
func (s *Store) LinkApprovals(items []hubclient.Approval) {
	s.ensure()
	byBlock := make(map[string]string, len(items))
	byTool := make(map[string]string, len(items))
	for _, a := range items {
		if a.MessageBlockID != "" {
			byBlock[a.MessageBlockID] = a.ID
		}
		if a.ToolID != "" {
			byTool[a.ToolID] = a.ID
		}
	}
	for _, seq := range s.blocks {
		for _, b := range seq {
			b.ApprovalID = ""
			if id := byBlock[b.ID]; id != "" {
				b.ApprovalID = id
			} else if id := byTool[b.ToolID]; id != "" && b.ToolID != "" {
				b.ApprovalID = id
			}
		}
	}
}

// LinkApproval attaches one approval by explicit identifiers.
func (s *Store) LinkApproval(approvalID, blockID, toolID string) int {
	s.ensure()
	n := 0
	for _, seq := range s.blocks {
		for _, b := range seq {
			if (blockID != "" && b.ID == blockID) || (toolID != "" && b.ToolID == toolID) {
				b.ApprovalID = approvalID
				n++
			}
		}
	}
	return n
}
