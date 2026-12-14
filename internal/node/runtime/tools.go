package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

func (e *Engine) guardPolicy(tools []Block) (map[string]PolicyDecision, error) {
	out := make(map[string]PolicyDecision, len(tools))
	if e.cfg.Policy == nil {
		for _, t := range tools {
			out[t.ToolCallID] = PolicyDecision{Kind: PolicyAllow}
		}
		return out, nil
	}
	for _, t := range tools {
		dec, err := e.cfg.Policy.Evaluate(ToolNameForBlock(t), json.RawMessage(ArgumentsForBlock(t)))
		if err != nil {
			return nil, fmt.Errorf("runtime: policy evaluate %s: %w", ToolNameForBlock(t), err)
		}
		if dec.Kind == "" {
			dec.Kind = PolicyAllow
		}
		out[t.ToolCallID] = dec
	}
	return out, nil
}

type pendingApproval struct {
	tool     Block
	decision PolicyDecision
}

func (e *Engine) executeAllowed(
	ctx context.Context,
	tools []Block,
	decisions map[string]PolicyDecision,
) ([]Block, []pendingApproval, error) {
	var results []Block
	var pending []pendingApproval
	for _, tool := range tools {
		dec := decisions[tool.ToolCallID]
		switch dec.Kind {
		case PolicyDeny:
			results = append(results, errorResult(tool, fmt.Sprintf("denied by policy (%s): %s", dec.Rule, dec.Reason)))
		case PolicyRequireApproval:
			pending = append(pending, pendingApproval{tool: tool, decision: dec})
		default:
			res, err := e.cfg.ToolExec.Execute(ctx, ToolCall{
				ToolCallID:     tool.ToolCallID,
				ToolName:       ToolNameForBlock(tool),
				ArgumentsJSON:  ArgumentsForBlock(tool),
				MessageBlockID: e.messageBlockIDForTool(tool),
			})
			if err != nil {
				results = append(results, errorResult(tool, err.Error()))
				continue
			}
			results = append(results, toolResultBlock(tool, res))
		}
	}
	return results, pending, nil
}

func (e *Engine) handleApprovals(ctx context.Context, pending []pendingApproval) ([]Block, error) {
	if e.cfg.Approvals == nil {
		out := make([]Block, 0, len(pending))
		for _, p := range pending {
			out = append(out, errorResult(p.tool, "approval service unavailable on this node"))
		}
		return out, nil
	}

	var tree TreeState
	if e.cfg.Trees != nil {
		var err error
		tree, err = e.cfg.Trees.CurrentTree(ctx)
		if err != nil {
			return nil, fmt.Errorf("runtime: freeze tree before approval: %w", err)
		}
	}
	token := int64(0)
	if e.cfg.Lease != nil {
		token = e.cfg.Lease.FencingToken()
	}

	checkpoint := CheckpointResult{TreeSHA: tree.TreeSHA}
	if e.cfg.Checkpoints != nil {
		cp, err := e.cfg.Checkpoints.CreateCheckpoint(ctx, CheckpointRequest{
			Label:                  "pre-approval-safety",
			IsSafetySnapshot:       true,
			Tree:                   tree,
			SessionSummary:         e.Summary(),
			CompactedUpToMessageID: e.CompactedUpTo(),
			HeadMessageID:          e.currentHead(),
		})
		if err != nil {
			return nil, fmt.Errorf("runtime: create safety checkpoint: %w", err)
		}
		checkpoint = cp
	}

	// Create the batch while the lease is still held. Releasing first opens a
	// preemption window in which another process can acquire the worktree and
	// invalidate the checkpoint/tree the batch is pinned to.
	items := make([]ApprovalItem, 0, len(pending))
	var missing []Block
	for _, p := range pending {
		blockID := e.messageBlockIDForTool(p.tool)
		if blockID == "" {
			missing = append(missing, p.tool)
			continue
		}
		items = append(items, ApprovalItem{
			MessageBlockID:        blockID,
			ToolCallID:            p.tool.ToolCallID,
			ToolName:              ToolNameForBlock(p.tool),
			ArgumentsSnapshotJSON: ArgumentsForBlock(p.tool),
			RiskReason:            p.decision.Reason,
		})
	}
	if len(missing) > 0 {
		// Abort the whole batch: every pending tool needs a tool_result so the
		// LLM transcript keeps tool_use/tool_result pairing intact.
		missingIDs := make(map[string]struct{}, len(missing))
		for _, tool := range missing {
			missingIDs[tool.ToolCallID] = struct{}{}
		}
		out := make([]Block, 0, len(pending))
		for _, p := range pending {
			if _, ok := missingIDs[p.tool.ToolCallID]; ok {
				out = append(out, errorResult(p.tool, "approval requires a persisted message block id; Hub did not return one for this tool call"))
				continue
			}
			out = append(out, errorResult(p.tool, "approval batch aborted: a sibling tool call had no persisted message block id"))
		}
		return out, nil
	}
	batch, err := e.cfg.Approvals.CreateBatch(ctx, ApprovalBatchRequest{
		CheckpointID:         checkpoint.ID,
		ExpectedTreeSHA:      tree.TreeSHA,
		ExpectedFencingToken: token,
		Items:                items,
		TTLSeconds:           900,
		IdempotencyKey:       fmt.Sprintf("%sbatch-%s", e.idempotencyPrefix(), uuid.New().String()),
	})
	if err != nil {
		return nil, fmt.Errorf("runtime: create approval batch: %w", err)
	}

	// The human decision can take arbitrarily long; stop renewing so the TTL
	// expires and the worktree is not held hostage. Reacquisition after the wait
	// starts the heartbeat again.
	if e.cfg.Lease != nil {
		if err := e.cfg.Lease.Release(ctx); err != nil {
			return nil, fmt.Errorf("runtime: release lease before approval: %w", err)
		}
	}

	resolutions, waitErr := e.cfg.Approvals.Wait(ctx, batch.BatchID)

	tokenAfter, reacquireErr := e.reacquire(ctx)
	if reacquireErr != nil {
		return nil, fmt.Errorf("runtime: re-acquire lease after approval: %w", reacquireErr)
	}
	_ = tokenAfter

	if waitErr != nil {
		out := make([]Block, 0, len(pending))
		for _, p := range pending {
			out = append(out, errorResult(p.tool, "approval wait failed: "+waitErr.Error()))
		}
		return out, nil
	}

	if e.cfg.Trees != nil {
		current, err := e.cfg.Trees.CurrentTree(ctx)
		if err != nil {
			return nil, fmt.Errorf("runtime: verify tree after approval: %w", err)
		}
		if tree.TreeSHA != "" && current.TreeSHA != tree.TreeSHA {
			out := make([]Block, 0, len(pending))
			for _, p := range pending {
				out = append(out, errorResult(p.tool, fmt.Sprintf(
					"worktree changed while waiting for approval (expected tree %s, current %s); tool not executed",
					tree.TreeSHA, current.TreeSHA)))
			}
			return out, nil
		}
	}

	byCall := make(map[string]ApprovalResolution, len(resolutions))
	byApproval := make(map[string]ApprovalResolution, len(resolutions))
	for _, r := range resolutions {
		if r.ToolCallID != "" {
			byCall[r.ToolCallID] = r
		}
		if r.ApprovalID != "" {
			byApproval[r.ApprovalID] = r
		}
	}

	out := make([]Block, 0, len(pending))
	for _, p := range pending {
		res, ok := byCall[p.tool.ToolCallID]
		if !ok {
			if id := batch.ApprovalIDs[p.tool.ToolCallID]; id != "" {
				res, ok = byApproval[id]
			}
		}
		if !ok {
			out = append(out, errorResult(p.tool, "approval resolution not found"))
			continue
		}
		out = append(out, e.executeApprovedTool(ctx, p.tool, res))
	}
	return out, nil
}

// executeApprovedTool applies one human decision to one tool_use block. It is
// shared by the in-process wait and restart recovery paths so both enforce the
// same fail-closed rules (only an explicit APPROVED/MODIFIED_APPROVED with valid
// arguments may execute).
func (e *Engine) executeApprovedTool(ctx context.Context, tool Block, res ApprovalResolution) Block {
	if res.Rejected {
		return errorResult(tool, "rejected by user: "+res.Note)
	}
	if !res.Approved {
		// A resolution that is neither approved nor rejected (e.g. a stale or
		// malformed row) must never authorise execution.
		return errorResult(tool, "approval was not granted")
	}
	args := ArgumentsForBlock(tool)
	if res.Modified {
		if strings.TrimSpace(res.ModifiedArgumentsJSON) == "" || !json.Valid([]byte(res.ModifiedArgumentsJSON)) {
			return errorResult(tool, "approved with invalid modified arguments")
		}
		args = res.ModifiedArgumentsJSON
	}
	toolRes, execErr := e.cfg.ToolExec.Execute(ctx, ToolCall{
		ToolCallID:     tool.ToolCallID,
		ToolName:       ToolNameForBlock(tool),
		ArgumentsJSON:  args,
		MessageBlockID: e.messageBlockIDForTool(tool),
		Approved:       true,
		ApprovalID:     res.ApprovalID,
	})
	if execErr != nil {
		return errorResult(tool, execErr.Error())
	}
	return toolResultBlock(tool, toolRes)
}

// messageBlockIDForTool resolves the persisted Hub message_blocks.id for a
// tool_use block, preferring the block id attached to restored history and
// falling back to the sink's tool_call_id index populated by PushMessageBlocks.
func (e *Engine) messageBlockIDForTool(tool Block) string {
	if tool.BlockID != "" {
		return tool.BlockID
	}
	if src, ok := e.cfg.Sink.(BlockIDSource); ok && tool.ToolCallID != "" {
		if id, ok := src.BlockIDForToolCall(tool.ToolCallID); ok {
			return id
		}
	}
	return ""
}

func (e *Engine) reacquire(ctx context.Context) (int64, error) {
	if e.cfg.Lease == nil {
		return 0, nil
	}
	if e.cfg.Lease.Held() {
		return e.cfg.Lease.FencingToken(), nil
	}
	return e.cfg.Lease.Acquire(ctx)
}
