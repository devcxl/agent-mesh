package runtime

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

// CompactionOptions controls turn-boundary compaction of the active branch.
type CompactionOptions struct {
	// MaxMessages triggers compaction when the active branch exceeds this count.
	MaxMessages int
	// KeepMessages is the target number of trailing messages to retain.
	KeepMessages int
	// MinTurns is the minimum number of user turns that must remain after the cut.
	MinTurns int
}

// CompactionPlan is the result of planning a turn-boundary cut.
type CompactionPlan struct {
	Drop          []HistoryMessage
	Keep          []HistoryMessage
	CompactedUpTo uuid.UUID
	BoundaryIndex int
}

// Changed reports whether compaction moved the boundary.
func (p CompactionPlan) Changed() bool { return len(p.Drop) > 0 }

// PlanCompaction chooses a turn boundary so that no tool_use/tool_result pair is
// split across the dropped and kept prefixes. Thinking blocks in Keep are left
// byte-for-byte untouched, preserving provider signatures.
func PlanCompaction(branch []HistoryMessage, opts CompactionOptions) (CompactionPlan, error) {
	if len(branch) == 0 {
		return CompactionPlan{}, nil
	}
	if opts.MaxMessages <= 0 || len(branch) <= opts.MaxMessages {
		return CompactionPlan{Keep: branch}, nil
	}
	keep := opts.KeepMessages
	if keep <= 0 {
		keep = opts.MaxMessages / 2
	}
	if keep < 1 {
		keep = 1
	}
	if keep >= len(branch) {
		return CompactionPlan{Keep: branch}, nil
	}

	cut := len(branch) - keep
	if cut < 1 {
		cut = 1
	}

	// Find the next user-message boundary at or after the target cut so a turn is
	// never split in half.
	boundary := -1
	for i := cut; i < len(branch); i++ {
		if branch[i].Role == RoleUser {
			boundary = i
			break
		}
	}
	if boundary < 0 {
		for i := cut - 1; i >= 1; i-- {
			if branch[i].Role == RoleUser {
				boundary = i
				break
			}
		}
	}
	if boundary < 0 || boundary >= len(branch) {
		// No safe turn boundary exists; refuse to compact rather than break the branch.
		return CompactionPlan{Keep: branch}, nil
	}
	if opts.MinTurns > 0 && countTurns(branch[boundary:]) < opts.MinTurns {
		// The forward boundary keeps too few turns. Walk backwards to an earlier
		// user boundary (which keeps more history) instead of giving up: refusing
		// to compact here would let the branch grow without bound.
		boundary = -1
		for i := cut - 1; i >= 1; i-- {
			if branch[i].Role == RoleUser && countTurns(branch[i:]) >= opts.MinTurns {
				boundary = i
				break
			}
		}
		if boundary < 0 {
			return CompactionPlan{Keep: branch}, nil
		}
	}

	// Repair any accidental pair split by moving the boundary earlier.
	for boundary > 1 && pairSplit(branch[:boundary], branch[boundary:]) {
		boundary--
		for boundary > 1 && branch[boundary].Role != RoleUser {
			boundary--
		}
	}
	if boundary < 1 || pairSplit(branch[:boundary], branch[boundary:]) {
		return CompactionPlan{}, errors.New("runtime: cannot find a tool-pair-safe compaction boundary")
	}

	drop := append([]HistoryMessage(nil), branch[:boundary]...)
	kept := append([]HistoryMessage(nil), branch[boundary:]...)
	return CompactionPlan{
		Drop:          drop,
		Keep:          kept,
		CompactedUpTo: drop[len(drop)-1].ID,
		BoundaryIndex: boundary,
	}, nil
}

func countTurns(branch []HistoryMessage) int {
	n := 0
	for _, m := range branch {
		if m.Role == RoleUser {
			n++
		}
	}
	return n
}

// pairSplit reports whether a tool_use in dropped lacks its tool_result in kept,
// or a tool_result in kept references a tool_use that was dropped.
func pairSplit(dropped, kept []HistoryMessage) bool {
	droppedUses := make(map[string]struct{})
	keptUses := make(map[string]struct{})
	keptResults := make(map[string]struct{})
	for _, m := range dropped {
		for _, b := range m.Blocks {
			if b.Type == protocol.BlockTypeToolUse && b.ToolCallID != "" {
				droppedUses[b.ToolCallID] = struct{}{}
			}
		}
	}
	for _, m := range kept {
		for _, b := range m.Blocks {
			switch b.Type {
			case protocol.BlockTypeToolUse:
				if b.ToolCallID != "" {
					keptUses[b.ToolCallID] = struct{}{}
				}
			case protocol.BlockTypeToolResult:
				if b.ToolCallID != "" {
					keptResults[b.ToolCallID] = struct{}{}
				}
			}
		}
	}
	for id := range droppedUses {
		if _, ok := keptResults[id]; ok {
			return true
		}
	}
	for id := range keptResults {
		if _, ok := keptUses[id]; !ok {
			return true
		}
	}
	return false
}

// ValidateCompactionPlan is a defensive assertion used by the runtime before it
// advances compacted_up_to_message_id.
func ValidateCompactionPlan(plan CompactionPlan) error {
	if len(plan.Drop) == 0 {
		return nil
	}
	if pairSplit(plan.Drop, plan.Keep) {
		return errors.New("runtime: compaction plan splits a tool_use/tool_result pair")
	}
	if plan.CompactedUpTo == uuid.Nil {
		return errors.New("runtime: compaction plan has no compacted_up_to id")
	}
	if len(plan.Keep) > 0 && plan.Keep[0].Role == RoleTool {
		return fmt.Errorf("runtime: compaction boundary starts with a tool message (%s)", plan.Keep[0].ID)
	}
	return nil
}

// SummarizerFunc adapts a plain function to the Summarizer interface.
type SummarizerFunc func(ctx context.Context, dropped []HistoryMessage) (string, error)

// Summarize implements Summarizer.
func (f SummarizerFunc) Summarize(ctx context.Context, dropped []HistoryMessage) (string, error) {
	return f(ctx, dropped)
}

// CompletionClient is the narrow single-shot text generation surface used by
// LLMSummarizer. It is deliberately separate from LLMClient so summarisation
// never opens a session chat stream or emits message blocks.
type CompletionClient interface {
	Complete(ctx context.Context, prompt string) (string, error)
}

// deterministicSummaryLimit bounds the generated fallback summary so a long
// dropped prefix cannot inflate the next prompt without bound.
const deterministicSummaryLimit = 4000

// SummarizeDeterministic builds a bounded, deterministic summary from dropped
// history. It is the always-available fallback when no LLM summarizer is wired
// and never fabricates provider-specific content or signatures.
func SummarizeDeterministic(_ context.Context, dropped []HistoryMessage) (string, error) {
	if len(dropped) == 0 {
		return "", nil
	}
	var b strings.Builder
	b.WriteString("Summary of earlier conversation turns (deterministic compaction):\n")
	for _, msg := range dropped {
		line := summarizeMessage(msg)
		if line == "" {
			continue
		}
		if b.Len()+len(line)+len("- \n") > deterministicSummaryLimit {
			b.WriteString("- ... (earlier messages truncated)\n")
			break
		}
		b.WriteString("- ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return strings.TrimSpace(b.String()), nil
}

func summarizeMessage(msg HistoryMessage) string {
	var parts []string
	for _, b := range msg.Blocks {
		switch b.Type {
		case protocol.BlockTypeText:
			if text := condense(b.Content, 240); text != "" {
				parts = append(parts, text)
			}
		case protocol.BlockTypeThinking:
			// Reasoning is intentionally omitted: it carries provider signatures
			// that must not be replayed through a plain-text summary.
			continue
		case protocol.BlockTypeToolUse:
			name := ToolNameForBlock(b)
			if name == "" {
				name = "tool"
			}
			parts = append(parts, fmt.Sprintf("called %s(%s)", name, condense(ArgumentsForBlock(b), 160)))
		case protocol.BlockTypeToolResult:
			if b.IsError {
				parts = append(parts, "tool error: "+condense(b.Content, 160))
			} else {
				parts = append(parts, "tool result: "+condense(b.Content, 160))
			}
		case protocol.BlockTypeAttachment:
			parts = append(parts, "attachment "+b.AttachmentID)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return fmt.Sprintf("%s: %s", msg.Role, strings.Join(parts, "; "))
}

func condense(s string, limit int) string {
	s = strings.Join(strings.Fields(s), " ")
	if limit > 0 && len(s) > limit {
		return s[:limit] + "…"
	}
	return s
}

// LLMSummarizer is an optional summarizer backed by a single-shot completion
// client. Any error or empty completion falls back to the deterministic summary
// so compaction itself never fails the turn.
type LLMSummarizer struct {
	Client CompletionClient
}

// Summarize implements Summarizer.
func (s LLMSummarizer) Summarize(ctx context.Context, dropped []HistoryMessage) (string, error) {
	fallback, fallbackErr := SummarizeDeterministic(ctx, dropped)
	if s.Client == nil {
		return fallback, fallbackErr
	}
	if len(dropped) == 0 {
		return "", nil
	}
	out, err := s.Client.Complete(ctx, buildSummaryPrompt(dropped))
	if err != nil || strings.TrimSpace(out) == "" {
		return fallback, fallbackErr
	}
	return strings.TrimSpace(out), nil
}

func buildSummaryPrompt(dropped []HistoryMessage) string {
	var b strings.Builder
	b.WriteString("Summarize the following earlier coding-session history in at most 200 words.\n")
	b.WriteString("Keep concrete decisions, file paths, commands, and unresolved problems. Do not invent facts.\n\n")
	for _, msg := range dropped {
		if line := summarizeMessage(msg); line != "" {
			b.WriteString(line)
			b.WriteByte('\n')
		}
	}
	return b.String()
}
