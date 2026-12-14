package runtime

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/devcxl/agent-mesh/internal/protocol"
)

// ApprovalBatchRecovery is the durable view of one approval batch tied to the
// dangling tool_use blocks of the current branch head.
type ApprovalBatchRecovery struct {
	BatchID              string
	Records              []ApprovalRecord
	CheckpointID         string
	ExpectedTreeSHA      string
	ExpectedFencingToken int64
}

// SelectApprovalBatch maps the dangling tool_use blocks on the active branch
// head to the newest durable approval batch that still has no persisted
// tool_result. It returns false when the dangling call was not approval-gated
// (the generic interrupted-tool recovery path handles that case).
func SelectApprovalBatch(
	snap *SessionSnapshot,
	branch []HistoryMessage,
	records []ApprovalRecord,
) (*ApprovalBatchRecovery, bool, error) {
	if snap == nil || snap.HeadMessageID == uuid.Nil {
		return nil, false, nil
	}
	dangling := DetectDanglingToolUses(branch)
	headBlocks := make(map[string]struct{})
	for _, d := range dangling {
		if d.AssistantMessageID != snap.HeadMessageID {
			continue
		}
		if d.BlockID != "" {
			headBlocks[d.BlockID] = struct{}{}
		}
	}
	if len(headBlocks) == 0 {
		return nil, false, nil
	}

	matched := make(map[string][]ApprovalRecord)
	for _, rec := range records {
		if rec.BatchID == "" {
			continue
		}
		if _, ok := headBlocks[rec.MessageBlockID]; !ok {
			continue
		}
		matched[rec.BatchID] = append(matched[rec.BatchID], rec)
	}
	if len(matched) == 0 {
		return nil, false, nil
	}

	// Pick the newest batch deterministically among batches covering the head.
	var batchIDs []string
	for id := range matched {
		batchIDs = append(batchIDs, id)
	}
	sort.Slice(batchIDs, func(i, j int) bool {
		left := newestRecordTime(matched[batchIDs[i]])
		right := newestRecordTime(matched[batchIDs[j]])
		if !left.Equal(right) {
			return left.After(right)
		}
		return batchIDs[i] > batchIDs[j]
	})
	batchID := batchIDs[0]

	var batchRecords []ApprovalRecord
	for _, rec := range records {
		if rec.BatchID == batchID {
			batchRecords = append(batchRecords, rec)
		}
	}
	if len(batchRecords) == 0 {
		batchRecords = matched[batchID]
	}
	sort.Slice(batchRecords, func(i, j int) bool {
		if !batchRecords[i].CreatedAt.Equal(batchRecords[j].CreatedAt) {
			return batchRecords[i].CreatedAt.Before(batchRecords[j].CreatedAt)
		}
		return batchRecords[i].ApprovalID < batchRecords[j].ApprovalID
	})

	batch := &ApprovalBatchRecovery{BatchID: batchID}
	for _, rec := range batchRecords {
		if _, ok := headBlocks[rec.MessageBlockID]; !ok {
			return nil, true, fmt.Errorf("runtime: approval batch %s references a tool block outside the interrupted turn", batchID)
		}
		if rec.CheckpointID != "" {
			if batch.CheckpointID == "" {
				batch.CheckpointID = rec.CheckpointID
			} else if batch.CheckpointID != rec.CheckpointID {
				return nil, true, fmt.Errorf("runtime: approval batch %s has inconsistent checkpoint ids", batchID)
			}
		}
		if rec.ExpectedTreeSHA != "" {
			if batch.ExpectedTreeSHA == "" {
				batch.ExpectedTreeSHA = rec.ExpectedTreeSHA
			} else if batch.ExpectedTreeSHA != rec.ExpectedTreeSHA {
				return nil, true, fmt.Errorf("runtime: approval batch %s has inconsistent expected trees", batchID)
			}
		}
		if rec.ExpectedFencingToken > 0 {
			if batch.ExpectedFencingToken == 0 {
				batch.ExpectedFencingToken = rec.ExpectedFencingToken
			} else if batch.ExpectedFencingToken != rec.ExpectedFencingToken {
				return nil, true, fmt.Errorf("runtime: approval batch %s has inconsistent fencing tokens", batchID)
			}
		}
		batch.Records = append(batch.Records, rec)
	}
	return batch, true, nil
}

func (e *Engine) findRecoverableApprovalBatch(
	ctx context.Context,
	snap *SessionSnapshot,
	branch []HistoryMessage,
) (*ApprovalBatchRecovery, bool, error) {
	if snap == nil || snap.HeadMessageID == uuid.Nil || e.cfg.Approvals == nil {
		return nil, false, nil
	}
	recovery, ok := e.cfg.Approvals.(ApprovalRecovery)
	if !ok {
		return nil, false, nil
	}
	records, err := recovery.ListSessionApprovals(ctx)
	if err != nil {
		return nil, true, fmt.Errorf("runtime: list session approvals for recovery: %w", err)
	}
	return SelectApprovalBatch(snap, branch, records)
}

func newestRecordTime(records []ApprovalRecord) time.Time {
	var newest time.Time
	for _, rec := range records {
		if rec.CreatedAt.After(newest) {
			newest = rec.CreatedAt
		}
	}
	return newest
}

// resumeApprovalBatch reattaches to a durable approval batch after a node
// restart, waits for the human decision, re-acquires the fenced lease, verifies
// the pinned checkpoint/tree/epoch, executes each approved tool at most once,
// persists the tool_result message, and continues the model turn.
func (e *Engine) resumeApprovalBatch(
	ctx context.Context,
	snap *SessionSnapshot,
	branch []HistoryMessage,
	turn int,
) (*TurnResult, bool, error) {
	batch, found, err := e.findRecoverableApprovalBatch(ctx, snap, branch)
	if err != nil {
		return nil, true, err
	}
	if !found {
		return nil, false, nil
	}

	var head *HistoryMessage
	for i := range branch {
		if branch[i].ID == snap.HeadMessageID {
			head = &branch[i]
			break
		}
	}
	if head == nil {
		return nil, true, fmt.Errorf("runtime: approval recovery head message %s not present in branch", snap.HeadMessageID)
	}
	recordsByBlock := make(map[string]ApprovalRecord, len(batch.Records))
	hasPending := false
	for _, rec := range batch.Records {
		recordsByBlock[rec.MessageBlockID] = rec
		if rec.Status == ApprovalStatusPending {
			hasPending = true
		}
	}

	if batch.ExpectedFencingToken > 0 && e.cfg.Lease != nil {
		if token := e.cfg.Lease.FencingToken(); token > 0 && token <= batch.ExpectedFencingToken {
			return nil, true, fmt.Errorf(
				"runtime: approval resume fencing epoch did not advance (approval epoch %d, current %d)",
				batch.ExpectedFencingToken, token)
		}
	}

	e.setState(StateWaitApproval)
	if hasPending && e.cfg.Lease != nil && e.cfg.Lease.Held() {
		if err := e.cfg.Lease.Release(ctx); err != nil {
			return nil, true, fmt.Errorf("runtime: release lease before approval: %w", err)
		}
	}
	resolutions, waitErr := e.cfg.Approvals.Wait(ctx, batch.BatchID)
	tokenAfter, reacquireErr := e.reacquire(ctx)
	if reacquireErr != nil {
		return nil, true, fmt.Errorf("runtime: re-acquire lease after approval: %w", reacquireErr)
	}
	if batch.ExpectedFencingToken > 0 && e.cfg.Lease != nil && tokenAfter <= batch.ExpectedFencingToken {
		return nil, true, fmt.Errorf(
			"runtime: approval resume fencing epoch did not advance after wait (approval epoch %d, current %d)",
			batch.ExpectedFencingToken, tokenAfter)
	}

	var verifyErr error
	if waitErr == nil {
		verifyErr = e.verifyRecoveredApproval(ctx, batch)
	}

	byBlock := make(map[string]ApprovalResolution, len(resolutions))
	byApproval := make(map[string]ApprovalResolution, len(resolutions))
	byCall := make(map[string]ApprovalResolution, len(resolutions))
	for _, r := range resolutions {
		if r.MessageBlockID != "" {
			byBlock[r.MessageBlockID] = r
		}
		if r.ApprovalID != "" {
			byApproval[r.ApprovalID] = r
		}
		if r.ToolCallID != "" {
			byCall[r.ToolCallID] = r
		}
	}

	results := make([]Block, 0, len(head.Blocks))
	for _, block := range head.Blocks {
		if block.Type != protocol.BlockTypeToolUse || block.ToolCallID == "" {
			continue
		}
		rec, approvalGated := recordsByBlock[block.BlockID]
		if !approvalGated {
			results = append(results, errorResult(block,
				"agent-node restarted while another tool call awaited approval; this sibling tool was not re-executed to avoid duplicate side effects"))
			continue
		}
		if waitErr != nil {
			results = append(results, errorResult(block, "approval wait failed: "+waitErr.Error()))
			continue
		}
		if verifyErr != nil {
			results = append(results, errorResult(block, verifyErr.Error()))
			continue
		}
		res, ok := byBlock[block.BlockID]
		if !ok {
			res, ok = byApproval[rec.ApprovalID]
		}
		if !ok && block.ToolCallID != "" {
			res, ok = byCall[block.ToolCallID]
		}
		if !ok {
			results = append(results, errorResult(block, "approval resolution not found"))
			continue
		}
		if res.ApprovalID == "" {
			res.ApprovalID = rec.ApprovalID
		}
		results = append(results, e.executeApprovedTool(ctx, block, res))
	}

	toolMsgID := uuid.New()
	if len(results) > 0 {
		if err := e.push(ctx, BlocksToOutbound(toolMsgID, RoleTool, head.ID, results)); err != nil {
			return nil, true, fmt.Errorf("push tool results: %w", err)
		}
		e.setHead(toolMsgID)
	}
	updatedBranch := append(append([]HistoryMessage(nil), branch...), HistoryMessage{
		ID:       toolMsgID,
		ParentID: head.ID,
		Role:     RoleTool,
		Status:   MessageStatusCompleted,
		Blocks:   ConvertBlocks(results),
	})
	if _, err := e.compactBranch(ctx, &updatedBranch); err != nil {
		return nil, true, err
	}

	prog := &turnProgress{turn: turn, rounds: 1}
	res, err := e.executeToolRounds(ctx, &updatedBranch, toolMsgID, prog, turnOptions{})
	if err != nil {
		return nil, true, err
	}
	return res, true, nil
}

// verifyRecoveredApproval checks the checkpoint pinned by the durable approval
// batch still exists and matches the frozen worktree tree. Any mismatch is
// returned as a deterministic non-execution reason.
func (e *Engine) verifyRecoveredApproval(ctx context.Context, batch *ApprovalBatchRecovery) error {
	if batch.CheckpointID != "" {
		if verifier, ok := e.cfg.Checkpoints.(CheckpointVerifier); ok {
			if err := verifier.VerifyCheckpoint(ctx, batch.CheckpointID, batch.ExpectedTreeSHA); err != nil {
				return fmt.Errorf("approval checkpoint verification failed: %v; tool not executed", err)
			}
		}
	}
	if e.cfg.Trees != nil && batch.ExpectedTreeSHA != "" {
		current, err := e.cfg.Trees.CurrentTree(ctx)
		if err != nil {
			return fmt.Errorf("runtime: verify tree after approval: %w", err)
		}
		if current.TreeSHA != batch.ExpectedTreeSHA {
			return fmt.Errorf("worktree changed while waiting for approval (expected tree %s, current %s); tool not executed",
				batch.ExpectedTreeSHA, current.TreeSHA)
		}
	}
	return nil
}
