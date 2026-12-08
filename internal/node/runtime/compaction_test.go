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
