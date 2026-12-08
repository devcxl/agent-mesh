package sessions

import (
	"sort"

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

func (s *Store) addDeltaMessage(messageID string) string {
	if idx, ok := s.messageIdx[messageID]; ok && idx < len(s.messageList) {
		m := s.messageList[idx]
		if m.Status == MessageCompleted || m.Status == "" {
			m.Status = MessageStreaming
		}
		return m.Role
	}
	role := "assistant"
	m := &Message{ID: messageID, Role: role, Status: MessageStreaming}
	s.messageIdx[messageID] = len(s.messageList)
	s.messageList = append(s.messageList, m)
	return role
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
