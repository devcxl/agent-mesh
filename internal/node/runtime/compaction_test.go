package runtime

import (
	"testing"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

func TestPlanCompaction_TurnBoundaryPreservesPairsAndSignatures(t *testing.T) {
	ids := make([]uuid.UUID, 6)
	for i := range ids {
		ids[i] = uuid.New()
	}
	sigBlock := Block{
		Type:     protocol.BlockTypeThinking,
		Content:  "reasoning",
		Thinking: &protocol.ThinkingPayload{Provider: "anthropic", Thinking: "reasoning", Signature: "sig-abc"},
	}
	branch := []HistoryMessage{
		userHistory(ids[0], uuid.Nil, "turn 1"),
		assistantHistory(ids[1], ids[0], Block{Type: protocol.BlockTypeToolUse, ToolCallID: "c1", ToolName: "bash", ArgumentsJSON: `{}`}),
		{ID: ids[2], ParentID: ids[1], Role: RoleTool, Status: MessageStatusCompleted, Blocks: []Block{{Type: protocol.BlockTypeToolResult, ToolCallID: "c1", ResultJSON: `{"ok":true}`}}},
		assistantHistory(ids[3], ids[2], sigBlock, Block{Type: protocol.BlockTypeText, Content: "done"}),
		userHistory(ids[4], ids[3], "turn 2"),
		assistantHistory(ids[5], ids[4], Block{Type: protocol.BlockTypeText, Content: "answer"}),
	}

	plan, err := PlanCompaction(branch, CompactionOptions{MaxMessages: 4, KeepMessages: 2})
	if err != nil {
		t.Fatalf("PlanCompaction: %v", err)
	}
	if err := ValidateCompactionPlan(plan); err != nil {
		t.Fatalf("ValidateCompactionPlan: %v", err)
	}
	if len(plan.Drop) != 4 || len(plan.Keep) != 2 {
		t.Fatalf("drop/keep = %d/%d, want 4/2", len(plan.Drop), len(plan.Keep))
	}
	if plan.CompactedUpTo != ids[3] {
		t.Fatalf("compacted_up_to = %s, want %s", plan.CompactedUpTo, ids[3])
	}
	if plan.Keep[0].Role != RoleUser {
		t.Fatalf("boundary starts with role %s, want user", plan.Keep[0].Role)
	}

	chat := BuildChatMessages(plan.Keep, "summary of earlier turns")
	if len(chat) != 3 || chat[0].Role != RoleSystem {
		t.Fatalf("chat messages = %d (%v)", len(chat), chat)
	}

	// Thinking signatures survive conversion/replay untouched.
	converted := ConvertBlocks(branch[3].Blocks)
	if converted[0].Thinking == nil || converted[0].Thinking.Signature != "sig-abc" {
		t.Fatalf("thinking signature lost: %+v", converted[0].Thinking)
	}
}

// TestPlanCompaction_BacksOffWhenMinTurnsUnmet covers the P1-21 fallback bug:
// when the forward boundary leaves too few turns, PlanCompaction must search
// backwards for an earlier user boundary instead of refusing to compact.
func TestPlanCompaction_BacksOffWhenMinTurnsUnmet(t *testing.T) {
	branch := make([]HistoryMessage, 0, 8)
	var prev uuid.UUID
	for i := 0; i < 8; i++ {
		id := uuid.New()
		if i%2 == 0 {
			branch = append(branch, userHistory(id, prev, "turn"))
		} else {
			branch = append(branch, assistantHistory(id, prev, Block{Type: protocol.BlockTypeText, Content: "answer"}))
		}
		prev = id
	}

	// cut = 8-2 = 6 (a user message) leaves only one turn; MinTurns=2 must walk
	// back to index 4, which keeps two user turns.
	plan, err := PlanCompaction(branch, CompactionOptions{MaxMessages: 6, KeepMessages: 2, MinTurns: 2})
	if err != nil {
		t.Fatalf("PlanCompaction: %v", err)
	}
	if !plan.Changed() {
		t.Fatal("expected compaction after backing off for MinTurns")
	}
	if plan.BoundaryIndex != 4 {
		t.Fatalf("boundary = %d, want 4", plan.BoundaryIndex)
	}
	if countTurns(plan.Keep) < 2 {
		t.Fatalf("keep turns = %d, want >= 2", countTurns(plan.Keep))
	}
	if plan.CompactedUpTo != branch[3].ID {
		t.Fatalf("compacted_up_to = %s, want %s", plan.CompactedUpTo, branch[3].ID)
	}
}
