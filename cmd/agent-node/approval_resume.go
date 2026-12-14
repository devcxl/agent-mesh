package main

import (
	"context"
	"fmt"

	"connectrpc.com/connect"

	"github.com/devcxl/agent-mesh/internal/node/runtime"
)

// approvalResumeEpoch returns the fenced execution epoch a restarted
// one-shot/follow node must present to AcquireWorktreeLease so it can reattach
// to a durable approval pause. It returns 0 for ordinary starts. The Hub still
// validates the epoch, so the fenced Acquire remains the single atomic claim.
//
// The approval-recovery RPC is only queried when the head assistant message
// actually has a dangling tool_use. This keeps ordinary turns working against a
// Hub that predates ListSessionApprovals (Unimplemented).
func approvalResumeEpoch(ctx context.Context, history runtime.SessionHistorySource, approvals *approvalAdapter) (int64, error) {
	snap, err := history.Snapshot(ctx)
	if err != nil {
		return 0, err
	}
	if snap == nil {
		return 0, nil
	}
	branch, err := runtime.ActiveBranch(snap)
	if err != nil {
		return 0, err
	}
	headHasDangling := false
	for _, dangling := range runtime.DetectDanglingToolUses(branch) {
		if dangling.AssistantMessageID == snap.HeadMessageID && dangling.BlockID != "" {
			headHasDangling = true
			break
		}
	}
	if !headHasDangling {
		return 0, nil
	}
	approvalsProto, fence, status, err := approvals.listSessionApprovalState(ctx, "")
	if err != nil {
		if connect.CodeOf(err) == connect.CodeUnimplemented {
			return 0, fmt.Errorf("approval recovery is unavailable on this Hub (ListSessionApprovals unimplemented) for a dangling tool_use head: %w", err)
		}
		return 0, err
	}
	if status != "waiting_approval" && status != "active" {
		return 0, nil
	}
	records := approvalRecordsFromProto(approvalsProto)
	batch, ok, err := runtime.SelectApprovalBatch(snap, branch, records)
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, nil
	}
	if fence > 0 {
		return fence, nil
	}
	if batch.ExpectedFencingToken > 0 {
		return batch.ExpectedFencingToken, nil
	}
	return 0, nil
}
