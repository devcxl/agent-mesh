package runtime

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"connectrpc.com/connect"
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
	// Only query durable approvals when the head assistant message actually
	// has a dangling tool_use. Ordinary sessions must keep working against a
	// Hub that predates ListSessionApprovals (Unimplemented).
	headHasDangling := false
	for _, dangling := range DetectDanglingToolUses(branch) {
		if dangling.AssistantMessageID == snap.HeadMessageID && dangling.BlockID != "" {
			headHasDangling = true
			break
		}
	}
	if !headHasDangling {
		return nil, false, nil
	}
	recovery, ok := e.cfg.Approvals.(ApprovalRecovery)
	if !ok {
		return nil, false, nil
	}
	records, err := recovery.ListSessionApprovals(ctx)
	if err != nil {
		if connect.CodeOf(err) == connect.CodeUnimplemented {
			return nil, true, fmt.Errorf("runtime: approval recovery is unavailable on this Hub (ListSessionApprovals unimplemented) for a dangling tool_use head; refusing to synthesize an interrupted result: %w", err)
		}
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
		if err := e.verifyRecoveryAfterWait(ctx, snap, batch); err != nil {
			return nil, true, err
		}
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
		if bindingErr := validateApprovalBinding(block, rec); bindingErr != nil {
			results = append(results, errorResult(block,
				"approval binding rejected: "+bindingErr.Error()+"; tool not executed"))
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
			if verifyErr != nil {
				results = append(results, errorResult(block, verifyErr.Error()))
			} else {
				results = append(results, errorResult(block, "approval resolution not found"))
			}
			continue
		}
		if res.ApprovalID != "" && rec.ApprovalID != "" && res.ApprovalID != rec.ApprovalID {
			results = append(results, errorResult(block,
				"approval resolution does not match the approval record; tool not executed"))
			continue
		}
		if res.ToolCallID != "" && block.ToolCallID != "" && res.ToolCallID != block.ToolCallID {
			results = append(results, errorResult(block,
				"approval resolution tool call does not match the persisted tool_use block; tool not executed"))
			continue
		}
		if res.ApprovalID == "" {
			res.ApprovalID = rec.ApprovalID
		}
		// Journal state is authoritative before executing: a completed result is
		// reconciled and an ambiguous in-flight claim fails closed even if the
		// worktree tree moved because of that very side effect.
		if e.cfg.Journal != nil && res.Approved && !res.Rejected {
			toolName, _, fingerprint, _, rejectMsg := approvedToolExecution(block, res)
			if rejectMsg == "" {
				claim := ExecutionClaim{
					ApprovalID:           res.ApprovalID,
					ToolCallID:           block.ToolCallID,
					BlockID:              e.messageBlockIDForTool(block),
					ToolName:             toolName,
					ArgumentsFingerprint: fingerprint,
				}
				record, exists, lookupErr := e.cfg.Journal.LookupExecution(ctx, res.ApprovalID)
				if lookupErr != nil {
					results = append(results, errorResult(block,
						"approval execution journal lookup failed closed: "+lookupErr.Error()+"; tool not executed"))
					continue
				}
				if exists {
					results = append(results, journalPreflight(block, res, record, claim))
					continue
				}
			}
		}
		if verifyErr != nil {
			results = append(results, errorResult(block, verifyErr.Error()))
			continue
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

// validateApprovalBinding verifies the durable approval record still describes
// the persisted tool_use block it is attached to: tool name and canonical
// arguments must match exactly. Redaction is applied to both sides because the
// persisted block payload and approval snapshot are redacted at rest.
func validateApprovalBinding(block Block, rec ApprovalRecord) error {
	blockName := strings.TrimSpace(ToolNameForBlock(block))
	if blockName == "" {
		return errors.New("persisted tool_use block has no tool name")
	}
	recordName := strings.TrimSpace(rec.ToolName)
	if recordName == "" {
		return errors.New("approval record has no tool name")
	}
	if recordName != blockName {
		return fmt.Errorf("approval tool %q does not match persisted tool_use %q", recordName, blockName)
	}
	if strings.TrimSpace(rec.ArgumentsSnapshotJSON) == "" {
		return errors.New("approval record has no arguments snapshot")
	}
	blockArgs, err := redactedCanonicalArgs(ArgumentsForBlock(block))
	if err != nil {
		return fmt.Errorf("persisted tool_use arguments invalid: %w", err)
	}
	recordArgs, err := redactedCanonicalArgs(rec.ArgumentsSnapshotJSON)
	if err != nil {
		return fmt.Errorf("approval arguments snapshot invalid: %w", err)
	}
	if !bytes.Equal(blockArgs, recordArgs) {
		return errors.New("approval arguments do not match the persisted tool_use block")
	}
	return nil
}

func redactedCanonicalArgs(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = "{}"
	}
	if !json.Valid([]byte(trimmed)) {
		return nil, errors.New("arguments are not valid JSON")
	}
	redacted, _ := protocol.DefaultRedactor.RedactJSON([]byte(trimmed))
	if len(bytes.TrimSpace(redacted)) == 0 {
		redacted = []byte(trimmed)
	}
	return protocol.CanonicalizeJSON(redacted)
}

// verifyRecoveryAfterWait reloads the authoritative branch after the human
// decision and immediately before tool execution. A branch/head move, an
// already persisted result, or a non-executable session aborts the resume
// without executing anything.
func (e *Engine) verifyRecoveryAfterWait(ctx context.Context, snap *SessionSnapshot, batch *ApprovalBatchRecovery) error {
	fresh, err := e.cfg.History.Snapshot(ctx)
	if err != nil {
		return fmt.Errorf("runtime: reload session branch after approval: %w", err)
	}
	if fresh == nil || fresh.HeadMessageID != snap.HeadMessageID {
		var got uuid.UUID
		if fresh != nil {
			got = fresh.HeadMessageID
		}
		return fmt.Errorf("conversation branch moved while waiting for approval (head %s -> %s); tool not executed",
			snap.HeadMessageID, got)
	}
	freshBranch, err := ActiveBranch(fresh)
	if err != nil {
		return fmt.Errorf("runtime: reload active branch after approval: %w", err)
	}
	var head *HistoryMessage
	for i := range freshBranch {
		if freshBranch[i].ID == fresh.HeadMessageID {
			head = &freshBranch[i]
			break
		}
	}
	if head == nil {
		return fmt.Errorf("runtime: approval branch head %s disappeared while waiting; tool not executed", fresh.HeadMessageID)
	}
	danglingHeadBlocks := make(map[string]struct{})
	for _, dangling := range DetectDanglingToolUses(freshBranch) {
		if dangling.AssistantMessageID == fresh.HeadMessageID && dangling.BlockID != "" {
			danglingHeadBlocks[dangling.BlockID] = struct{}{}
		}
	}
	for _, rec := range batch.Records {
		var found *Block
		for i := range head.Blocks {
			if head.Blocks[i].BlockID == rec.MessageBlockID {
				found = &head.Blocks[i]
				break
			}
		}
		if found == nil {
			return fmt.Errorf("runtime: approval block %s is no longer on the conversation head; tool not executed", rec.MessageBlockID)
		}
		if found.Type != protocol.BlockTypeToolUse {
			return fmt.Errorf("runtime: approval block %s is no longer a tool_use block; tool not executed", rec.MessageBlockID)
		}
		if _, ok := danglingHeadBlocks[found.BlockID]; !ok {
			return fmt.Errorf("runtime: tool result already persisted or block %s is no longer dangling; tool not executed", found.BlockID)
		}
	}
	status := strings.ToLower(strings.TrimSpace(fresh.Status))
	if status != "" && status != "waiting_approval" && status != "active" {
		return fmt.Errorf("runtime: session status %q is not executable for approval resume; tool not executed", fresh.Status)
	}
	if recovery, ok := e.cfg.Approvals.(ApprovalRecovery); ok {
		records, err := recovery.ListSessionApprovals(ctx)
		if err != nil {
			return fmt.Errorf("runtime: reload session approvals after wait: %w", err)
		}
		freshBatch, found, err := SelectApprovalBatch(fresh, freshBranch, records)
		if err != nil {
			return err
		}
		if !found || freshBatch.BatchID != batch.BatchID {
			return fmt.Errorf("runtime: approval batch %s is no longer active for the branch head; tool not executed", batch.BatchID)
		}
		if !sameBatchMembers(batch.Records, freshBatch.Records) {
			return fmt.Errorf("runtime: approval batch %s membership changed while waiting; tool not executed", batch.BatchID)
		}
	}
	return nil
}

func sameBatchMembers(left, right []ApprovalRecord) bool {
	if len(left) != len(right) {
		return false
	}
	type member struct{ approvalID, blockID string }
	build := func(records []ApprovalRecord) []member {
		out := make([]member, 0, len(records))
		for _, rec := range records {
			out = append(out, member{approvalID: rec.ApprovalID, blockID: rec.MessageBlockID})
		}
		sort.Slice(out, func(i, j int) bool {
			if out[i].approvalID != out[j].approvalID {
				return out[i].approvalID < out[j].approvalID
			}
			return out[i].blockID < out[j].blockID
		})
		return out
	}
	l, r := build(left), build(right)
	for i := range l {
		if l[i] != r[i] {
			return false
		}
	}
	return true
}

// verifyRecoveredApproval checks the checkpoint/tree/epoch bindings pinned by
// the durable approval batch still exist and match the frozen worktree tree.
// Any mismatch or missing binding is returned as a deterministic non-execution
// reason.
func (e *Engine) verifyRecoveredApproval(ctx context.Context, batch *ApprovalBatchRecovery) error {
	if e.cfg.Checkpoints != nil {
		if strings.TrimSpace(batch.CheckpointID) == "" {
			return fmt.Errorf("approval batch %s has no checkpoint binding; tool not executed", batch.BatchID)
		}
		if verifier, ok := e.cfg.Checkpoints.(CheckpointVerifier); ok {
			if err := verifier.VerifyCheckpoint(ctx, batch.CheckpointID, batch.ExpectedTreeSHA); err != nil {
				return fmt.Errorf("approval checkpoint verification failed: %v; tool not executed", err)
			}
		}
	}
	if e.cfg.Trees != nil {
		if strings.TrimSpace(batch.ExpectedTreeSHA) == "" {
			return fmt.Errorf("approval batch %s has no expected tree binding; tool not executed", batch.BatchID)
		}
		current, err := e.cfg.Trees.CurrentTree(ctx)
		if err != nil {
			return fmt.Errorf("runtime: verify tree after approval: %w", err)
		}
		if current.TreeSHA != batch.ExpectedTreeSHA {
			return fmt.Errorf("worktree changed while waiting for approval (expected tree %s, current %s); tool not executed",
				batch.ExpectedTreeSHA, current.TreeSHA)
		}
	}
	if e.cfg.Lease != nil && batch.ExpectedFencingToken <= 0 {
		return fmt.Errorf("approval batch %s has no fencing epoch binding; tool not executed", batch.BatchID)
	}
	return nil
}
