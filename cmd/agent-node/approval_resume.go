package main

import (
	"context"

	"github.com/devcxl/agent-mesh/internal/node/runtime"
)

// approvalResumeEpoch returns the fenced execution epoch a restarted
// one-shot/follow node must present to AcquireWorktreeLease so it can reattach
// to a durable approval pause. It returns 0 for ordinary starts. The Hub still
// validates the epoch, so the fenced Acquire remains the single atomic claim.
func approvalResumeEpoch(ctx context.Context, history runtime.SessionHistorySource, approvals *approvalAdapter) (int64, error) {
	snap, err := history.Snapshot(ctx)
	if err != nil {
		return 0, err
	}
	branch, err := runtime.ActiveBranch(snap)
	if err != nil {
		return 0, err
	}
	approvalsProto, fence, status, err := approvals.listSessionApprovalState(ctx, "")
	if err != nil {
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
