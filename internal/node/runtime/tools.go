package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

func validateToolCallIDs(tools []Block) error {
	seen := make(map[string]struct{}, len(tools))
	for i, t := range tools {
		if strings.TrimSpace(t.ToolCallID) == "" {
			return fmt.Errorf("runtime: tool call at index %d has an empty tool_call_id", i)
		}
		if _, dup := seen[t.ToolCallID]; dup {
			return fmt.Errorf("runtime: duplicate tool_call_id %q at index %d", t.ToolCallID, i)
		}
		seen[t.ToolCallID] = struct{}{}
	}
	return nil
}

// guardPolicy evaluates policy for each tool call and returns decisions
// positionally aligned with tools. ToolCallIDs must be non-empty and unique;
// collisions are rejected rather than allowed to overwrite policy decisions.
func (e *Engine) guardPolicy(tools []Block) ([]PolicyDecision, error) {
	if err := validateToolCallIDs(tools); err != nil {
		return nil, err
	}
	out := make([]PolicyDecision, len(tools))
	if e.cfg.Policy == nil {
		for i := range out {
			out[i] = PolicyDecision{Kind: PolicyAllow}
		}
		return out, nil
	}
	for i, t := range tools {
		dec, err := e.cfg.Policy.Evaluate(ToolNameForBlock(t), json.RawMessage(ArgumentsForBlock(t)))
		if err != nil {
			return nil, fmt.Errorf("runtime: policy evaluate %s: %w", ToolNameForBlock(t), err)
		}
		if dec.Kind == "" {
			dec.Kind = PolicyAllow
		}
		out[i] = dec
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
	decisions []PolicyDecision,
) ([]Block, []pendingApproval, error) {
	var results []Block
	var pending []pendingApproval
	seen := make(map[string]struct{}, len(tools))
	for i, tool := range tools {
		if strings.TrimSpace(tool.ToolCallID) == "" {
			results = append(results, errorResult(tool, "rejected: tool call has an empty tool_call_id"))
			continue
		}
		if _, dup := seen[tool.ToolCallID]; dup {
			results = append(results, errorResult(tool, fmt.Sprintf("rejected: duplicate tool_call_id %q", tool.ToolCallID)))
			continue
		}
		seen[tool.ToolCallID] = struct{}{}
		if i >= len(decisions) {
			// Fail closed: a missing policy decision must never execute a tool.
			results = append(results, errorResult(tool, "denied by policy: missing policy decision"))
			continue
		}
		dec := decisions[i]
		switch dec.Kind {
		case PolicyAllow:
			res, execErr := e.cfg.ToolExec.Execute(ctx, ToolCall{
				ToolCallID:     tool.ToolCallID,
				ToolName:       ToolNameForBlock(tool),
				ArgumentsJSON:  ArgumentsForBlock(tool),
				MessageBlockID: e.messageBlockIDForTool(tool),
			})
			if execErr != nil {
				results = append(results, errorResult(tool, execErr.Error()))
				continue
			}
			results = append(results, toolResultBlock(tool, res))
		case PolicyRequireApproval:
			pending = append(pending, pendingApproval{tool: tool, decision: dec})
		case PolicyDeny:
			results = append(results, errorResult(tool, fmt.Sprintf("denied by policy (%s): %s", dec.Rule, dec.Reason)))
		default:
			results = append(results, errorResult(tool, fmt.Sprintf("denied by policy: unknown or missing policy decision kind %q", dec.Kind)))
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
	expectedHead := e.currentHead()
	expectedBlocks := make(map[string]Block, len(pending))
	expectedApprovalIDs := make(map[string]string, len(pending))
	for _, p := range pending {
		blockID := e.messageBlockIDForTool(p.tool)
		expected := p.tool
		expected.BlockID = blockID
		expectedBlocks[blockID] = expected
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
	for _, p := range pending {
		blockID := e.messageBlockIDForTool(p.tool)
		if id := batch.ApprovalIDs[p.tool.ToolCallID]; id != "" {
			expectedApprovalIDs[blockID] = id
		}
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

	if waitErr != nil {
		out := make([]Block, 0, len(pending))
		for _, p := range pending {
			out = append(out, errorResult(p.tool, "approval wait failed: "+waitErr.Error()))
		}
		return out, nil
	}
	if e.cfg.Lease != nil && token > 0 && tokenAfter <= token {
		return approvalErrorResults(pending, fmt.Errorf(
			"runtime: approval fencing epoch did not advance after wait (approval epoch %d, current %d); tool not executed",
			token, tokenAfter)), nil
	}

	verified, err := e.verifyApprovalAfterWait(ctx, approvalWaitExpectation{
		HeadMessageID:        expectedHead,
		BatchID:              batch.BatchID,
		ExpectedBlocks:       expectedBlocks,
		ExpectedApprovalIDs:  expectedApprovalIDs,
		ExpectedCheckpointID: checkpoint.ID,
		ExpectedTreeSHA:      tree.TreeSHA,
		ExpectedFencingToken: token,
	})
	if err != nil {
		if isApprovalTurnAbort(err) {
			// Head/branch movement or a non-executable session is a
			// turn-aborting condition: publishing a tool_result against the
			// old parent would advance/overwrite the newer head and trigger a
			// stale model call.
			return nil, fmt.Errorf("post-wait approval verification failed: %w", err)
		}
		return approvalErrorResults(pending, fmt.Errorf("post-wait approval verification failed: %v", err)), nil
	}
	if err := e.verifyRecoveredApproval(ctx, verified.Batch); err != nil {
		return approvalErrorResults(pending, err), nil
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
		blockID := e.messageBlockIDForTool(p.tool)
		block, ok := verified.BlocksByID[blockID]
		if !ok {
			out = append(out, errorResult(p.tool, "verified approval block disappeared after wait; tool not executed"))
			continue
		}
		rec, ok := verified.RecordsByBlock[blockID]
		if !ok {
			out = append(out, errorResult(block, "verified approval record disappeared after wait; tool not executed"))
			continue
		}
		if err := validateApprovalBinding(block, rec); err != nil {
			out = append(out, errorResult(block, "approval binding rejected: "+err.Error()+"; tool not executed"))
			continue
		}
		res, ok := byCall[block.ToolCallID]
		if !ok {
			if id := batch.ApprovalIDs[p.tool.ToolCallID]; id != "" {
				res, ok = byApproval[id]
			}
		}
		if !ok {
			out = append(out, errorResult(block, "approval resolution not found"))
			continue
		}
		if res.ApprovalID != "" && res.ApprovalID != rec.ApprovalID {
			out = append(out, errorResult(block, "approval resolution does not match the fresh approval record; tool not executed"))
			continue
		}
		if res.ToolCallID != "" && res.ToolCallID != block.ToolCallID {
			out = append(out, errorResult(block, "approval resolution tool call does not match the persisted tool_use block; tool not executed"))
			continue
		}
		freshRes, resErr := approvalResolutionFromRecord(rec)
		if resErr != nil {
			out = append(out, errorResult(block, resErr.Error()+"; tool not executed"))
			continue
		}
		if err := approvalDecisionsAgree(res, freshRes); err != nil {
			out = append(out, errorResult(block, "approval decision changed or does not match durable state: "+err.Error()+"; tool not executed"))
			continue
		}
		freshRes.ToolCallID = block.ToolCallID
		out = append(out, e.executeApprovedTool(ctx, block, freshRes))
	}
	return out, nil
}

func approvalErrorResults(pending []pendingApproval, err error) []Block {
	out := make([]Block, 0, len(pending))
	for _, p := range pending {
		out = append(out, errorResult(p.tool, err.Error()))
	}
	return out
}

// executeApprovedTool applies one human decision to one tool_use block. It is
// shared by the in-process wait and restart recovery paths so both enforce the
// same fail-closed rules (only an explicit APPROVED/MODIFIED_APPROVED with valid
// arguments may execute).
// approvedToolExecution resolves the effective tool/arguments identity for an
// approved invocation and its stable idempotency key. It returns a deterministic
// non-execution error result for malformed resolutions.
func approvedToolExecution(tool Block, res ApprovalResolution) (toolName, args, fingerprint, idempotencyKey string, rejectMsg string) {
	if res.Rejected {
		return "", "", "", "", "rejected by user: " + res.Note
	}
	if !res.Approved {
		// A resolution that is neither approved nor rejected (e.g. a stale or
		// malformed row) must never authorise execution.
		return "", "", "", "", "approval was not granted"
	}
	if strings.TrimSpace(res.ApprovalID) == "" {
		return "", "", "", "", "approval resolution is missing its approval id; tool not executed"
	}
	if res.MessageBlockID != "" && tool.BlockID != "" && res.MessageBlockID != tool.BlockID {
		return "", "", "", "", "approval resolution block does not match the persisted tool_use block; tool not executed"
	}
	args = ArgumentsForBlock(tool)
	if res.Modified {
		if strings.TrimSpace(res.ModifiedArgumentsJSON) == "" || !json.Valid([]byte(res.ModifiedArgumentsJSON)) {
			return "", "", "", "", "approved with invalid modified arguments"
		}
		args = res.ModifiedArgumentsJSON
	}
	toolName = strings.TrimSpace(ToolNameForBlock(tool))
	if toolName == "" {
		return "", "", "", "", "persisted tool_use block has no tool name; tool not executed"
	}
	fp, err := protocol.RedactedJSONFingerprint([]byte(args))
	if err != nil {
		return "", "", "", "", "approved arguments are not valid canonical JSON: " + err.Error()
	}
	fingerprint = fp
	idempotencyKey = fmt.Sprintf("approval-%s-%s", res.ApprovalID, fingerprint[:16])
	return toolName, args, fingerprint, idempotencyKey, ""
}

// journalPreflight classifies a previously persisted Hub claim before any
// execution. It returns (resultBlock, proceed): proceed=true only for the
// durable `authorized` state (claim row exists, no execution started), which
// must then transition through ClaimExecution. A completed result is returned
// for reconciliation; claimed/in-flight/unknown states fail closed.
func journalPreflight(tool Block, res ApprovalResolution, record ExecutionRecord, claim ExecutionClaim) (Block, bool) {
	if record.ExecutionClaim != claim {
		return errorResult(tool, "approval execution journal rejected a conflicting execution identity; tool not executed"), false
	}
	switch record.Status {
	case "completed":
		if record.Result == nil {
			return errorResult(tool, "approval execution journal has a completed claim without a result; refusing to re-execute"), false
		}
		return toolResultBlock(tool, *record.Result), false
	case "authorized":
		return Block{}, true
	case "claimed", "":
		return errorResult(tool,
			"approval tool execution was interrupted after it may have started (approval "+res.ApprovalID+
				"); refusing to replay and cause duplicate side effects. Inspect external side effects and create a new approval to recover if needed"), false
	default:
		return errorResult(tool, "approval execution journal has an unknown claim status; refusing to re-execute"), false
	}
}

// redactedToolError bounds and redacts a tool/MCP error string before it is
// persisted in a Hub claim or published as a tool_result. MCP JSON-RPC error
// text can carry credentials or oversized payloads.
func redactedToolError(err error) string {
	if err == nil {
		return ""
	}
	redacted, _ := protocol.RedactText(err.Error())
	const maxToolErrorBytes = 32 * 1024
	if len(redacted) > maxToolErrorBytes {
		redacted = redacted[:maxToolErrorBytes] + "\n...[truncated: error exceeded 32KB]"
	}
	return redacted
}

func (e *Engine) executeApprovedTool(ctx context.Context, tool Block, res ApprovalResolution) Block {
	toolName, args, fingerprint, idempotencyKey, rejectMsg := approvedToolExecution(tool, res)
	if rejectMsg != "" {
		return errorResult(tool, rejectMsg)
	}

	if e.cfg.Journal != nil {
		claim := ExecutionClaim{
			ApprovalID:           res.ApprovalID,
			ToolCallID:           tool.ToolCallID,
			BlockID:              e.messageBlockIDForTool(tool),
			ToolName:             toolName,
			ArgumentsFingerprint: fingerprint,
		}
		record, state, claimErr := e.cfg.Journal.ClaimExecution(ctx, claim)
		if claimErr != nil && state != ClaimConflict && state != ClaimInFlight {
			return errorResult(tool, "approval execution journal failed closed: "+redactedToolError(claimErr))
		}
		switch state {
		case ClaimCompleted:
			if record.Result == nil {
				return errorResult(tool, "approval execution journal has a completed claim without a result; refusing to re-execute")
			}
			return toolResultBlock(tool, *record.Result)
		case ClaimInFlight:
			block, _ := journalPreflight(tool, res, record, claim)
			return block
		case ClaimConflict:
			msg := "approval execution journal rejected a conflicting execution identity"
			if claimErr != nil {
				msg += ": " + redactedToolError(claimErr)
			}
			return errorResult(tool, msg+"; tool not executed")
		case ClaimCreated:
			// Durable claim persisted before the external tool call.
		default:
			return errorResult(tool, "approval execution journal returned an unknown claim state; tool not executed")
		}
	}

	toolRes, execErr := e.cfg.ToolExec.Execute(ctx, ToolCall{
		ToolCallID:     tool.ToolCallID,
		ToolName:       toolName,
		ArgumentsJSON:  args,
		MessageBlockID: e.messageBlockIDForTool(tool),
		Approved:       true,
		ApprovalID:     res.ApprovalID,
		IdempotencyKey: idempotencyKey,
	})
	if e.cfg.Journal != nil {
		if execErr != nil {
			// Persist an errored completion too: a crash after this point must
			// not replay a tool that may have produced partial side effects.
			result := ToolResult{Content: redactedToolError(execErr), IsError: true}
			persisted, completeErr := e.cfg.Journal.CompleteExecution(ctx, res.ApprovalID, result)
			if completeErr != nil {
				return errorResult(tool, fmt.Sprintf(
					"approval tool execution failed (%s) and its completion claim outcome is ambiguous; manual reconciliation required and the tool will not be retried: %s",
					result.Content, redactedToolError(completeErr)))
			}
			return toolResultBlock(tool, persisted)
		}
		persisted, completeErr := e.cfg.Journal.CompleteExecution(ctx, res.ApprovalID, toolRes)
		if completeErr != nil {
			return errorResult(tool, fmt.Sprintf(
				"approval tool executed but its completion claim outcome is ambiguous; manual reconciliation required and the tool will not be retried: %s",
				redactedToolError(completeErr)))
		}
		// Publish the authoritative Hub completion record (which may differ
		// from the local result if a prior completion won an ambiguous RPC).
		return toolResultBlock(tool, persisted)
	}
	if execErr != nil {
		return errorResult(tool, redactedToolError(execErr))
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
