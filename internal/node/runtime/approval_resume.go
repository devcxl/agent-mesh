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

// approvalTurnAbortError marks a post-wait verification failure that must
// abort the whole turn instead of being published as an ordinary tool error
// against the old assistant parent (which would overwrite a newer head and
// trigger a stale model request).
type approvalTurnAbortError struct{ msg string }

func (e *approvalTurnAbortError) Error() string { return e.msg }

func approvalAbort(format string, args ...any) error {
	return &approvalTurnAbortError{msg: fmt.Sprintf(format, args...)}
}

func isApprovalTurnAbort(err error) bool {
	var target *approvalTurnAbortError
	return errors.As(err, &target)
}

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
	missingCheckpoint, missingTree, missingEpoch := false, false, false
	for _, rec := range batchRecords {
		if _, ok := headBlocks[rec.MessageBlockID]; !ok {
			return nil, true, fmt.Errorf("runtime: approval batch %s references a tool block outside the interrupted turn", batchID)
		}
		if rec.CheckpointID == "" {
			missingCheckpoint = true
		} else if batch.CheckpointID == "" {
			batch.CheckpointID = rec.CheckpointID
		} else if batch.CheckpointID != rec.CheckpointID {
			return nil, true, fmt.Errorf("runtime: approval batch %s has inconsistent checkpoint ids", batchID)
		}
		if rec.ExpectedTreeSHA == "" {
			missingTree = true
		} else if batch.ExpectedTreeSHA == "" {
			batch.ExpectedTreeSHA = rec.ExpectedTreeSHA
		} else if batch.ExpectedTreeSHA != rec.ExpectedTreeSHA {
			return nil, true, fmt.Errorf("runtime: approval batch %s has inconsistent expected trees", batchID)
		}
		if rec.ExpectedFencingToken <= 0 {
			missingEpoch = true
		} else if batch.ExpectedFencingToken == 0 {
			batch.ExpectedFencingToken = rec.ExpectedFencingToken
		} else if batch.ExpectedFencingToken != rec.ExpectedFencingToken {
			return nil, true, fmt.Errorf("runtime: approval batch %s has inconsistent fencing tokens", batchID)
		}
		batch.Records = append(batch.Records, rec)
	}
	// Every batch member must carry the binding; a missing sibling cannot be
	// masked by another member's value (legacy/unbound batches fail closed).
	if missingCheckpoint {
		batch.CheckpointID = ""
	}
	if missingTree {
		batch.ExpectedTreeSHA = ""
	}
	if missingEpoch {
		batch.ExpectedFencingToken = 0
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

// approvalWaitExpectation captures the pre-wait authoritative state that the
// post-wait revalidation must match.
type approvalWaitExpectation struct {
	HeadMessageID        uuid.UUID
	BatchID              string
	PreRecords           []ApprovalRecord
	ExpectedBlocks       map[string]Block
	ExpectedApprovalIDs  map[string]string // block_id -> approval_id (ordinary path)
	ExpectedCheckpointID string
	ExpectedTreeSHA      string
	ExpectedFencingToken int64
}

// verifiedApprovalState is the freshly loaded, revalidated state used to build
// the tool results and execute approved tools. Pre-wait blocks/records are never
// used for execution after the wait.
type verifiedApprovalState struct {
	Snapshot          *SessionSnapshot
	Branch            []HistoryMessage
	Head              *HistoryMessage
	Batch             *ApprovalBatchRecovery
	RecordsByBlock    map[string]ApprovalRecord
	RecordsByApproval map[string]ApprovalRecord
	BlocksByID        map[string]Block
}

// verifyApprovalAfterWait reloads the authoritative session branch and durable
// approval batch after the human decision and immediately before executing
// approved tools. It is shared by the ordinary in-process wait and restart
// recovery paths. Any branch/head move, mutated block payload/tool-call
// identity, changed approval binding/membership, already persisted result, or
// non-executable session aborts without executing anything.
func (e *Engine) verifyApprovalAfterWait(ctx context.Context, exp approvalWaitExpectation) (*verifiedApprovalState, error) {
	fresh, err := e.cfg.History.Snapshot(ctx)
	if err != nil {
		return nil, fmt.Errorf("runtime: reload session branch after approval: %w", err)
	}
	if fresh == nil || fresh.HeadMessageID != exp.HeadMessageID {
		var got uuid.UUID
		if fresh != nil {
			got = fresh.HeadMessageID
		}
		return nil, approvalAbort("conversation branch moved while waiting for approval (head %s -> %s); tool not executed",
			exp.HeadMessageID, got)
	}
	freshBranch, err := ActiveBranch(fresh)
	if err != nil {
		return nil, approvalAbort("runtime: reload active branch after approval: %v", err)
	}
	var head *HistoryMessage
	for i := range freshBranch {
		if freshBranch[i].ID == fresh.HeadMessageID {
			head = &freshBranch[i]
			break
		}
	}
	if head == nil {
		return nil, approvalAbort("runtime: approval branch head %s disappeared while waiting; tool not executed", fresh.HeadMessageID)
	}
	status := strings.ToLower(strings.TrimSpace(fresh.Status))
	if status != "" && status != "waiting_approval" && status != "active" {
		return nil, approvalAbort("runtime: session status %q is not executable for approval resume; tool not executed", fresh.Status)
	}
	danglingHeadBlocks := make(map[string]struct{})
	for _, dangling := range DetectDanglingToolUses(freshBranch) {
		if dangling.AssistantMessageID == fresh.HeadMessageID && dangling.BlockID != "" {
			danglingHeadBlocks[dangling.BlockID] = struct{}{}
		}
	}
	recovery, ok := e.cfg.Approvals.(ApprovalRecovery)
	if !ok {
		return nil, errors.New("runtime: approval revalidation is unavailable on this node configuration; approved tool not executed")
	}
	records, err := recovery.ListSessionApprovals(ctx)
	if err != nil {
		if connect.CodeOf(err) == connect.CodeUnimplemented {
			return nil, fmt.Errorf("runtime: approval revalidation is unavailable on this Hub (ListSessionApprovals unimplemented); approved tool not executed: %w", err)
		}
		return nil, fmt.Errorf("runtime: reload session approvals after wait: %w", err)
	}
	freshBatch, found, err := SelectApprovalBatch(fresh, freshBranch, records)
	if err != nil {
		return nil, err
	}
	if !found || freshBatch.BatchID != exp.BatchID {
		return nil, fmt.Errorf("runtime: approval batch %s is no longer active for the branch head; tool not executed", exp.BatchID)
	}
	if exp.PreRecords != nil && !sameBatchBindings(exp.PreRecords, freshBatch.Records) {
		return nil, fmt.Errorf("runtime: approval batch %s bindings/membership changed while waiting; tool not executed", exp.BatchID)
	}

	headBlocks := make(map[string]Block, len(head.Blocks))
	for _, b := range head.Blocks {
		if b.BlockID != "" {
			headBlocks[b.BlockID] = b
		}
	}
	recordsByBlock := make(map[string]ApprovalRecord, len(freshBatch.Records))
	recordsByApproval := make(map[string]ApprovalRecord, len(freshBatch.Records))
	if exp.ExpectedApprovalIDs != nil && len(exp.ExpectedApprovalIDs) != len(freshBatch.Records) {
		return nil, fmt.Errorf("runtime: approval batch %s membership changed while waiting; tool not executed", exp.BatchID)
	}
	for _, rec := range freshBatch.Records {
		block, ok := headBlocks[rec.MessageBlockID]
		if !ok {
			return nil, fmt.Errorf("runtime: approval block %s is no longer on the conversation head; tool not executed", rec.MessageBlockID)
		}
		if block.Type != protocol.BlockTypeToolUse {
			return nil, fmt.Errorf("runtime: approval block %s is no longer a tool_use block; tool not executed", rec.MessageBlockID)
		}
		if _, ok := danglingHeadBlocks[block.BlockID]; !ok {
			return nil, fmt.Errorf("runtime: tool result already persisted or block %s is no longer dangling; tool not executed", block.BlockID)
		}
		expected, ok := exp.ExpectedBlocks[block.BlockID]
		if !ok {
			return nil, fmt.Errorf("runtime: approval block %s was not part of the waiting tool call; tool not executed", block.BlockID)
		}
		if err := validateFreshBlock(block, expected); err != nil {
			return nil, fmt.Errorf("runtime: persisted tool_use block %s changed while waiting: %v; tool not executed", block.BlockID, err)
		}
		if exp.ExpectedApprovalIDs != nil {
			if want := exp.ExpectedApprovalIDs[block.BlockID]; want == "" || want != rec.ApprovalID {
				return nil, fmt.Errorf("runtime: approval batch %s approval id changed for block %s; tool not executed", exp.BatchID, block.BlockID)
			}
		}
		if exp.ExpectedCheckpointID != "" && rec.CheckpointID != exp.ExpectedCheckpointID {
			return nil, fmt.Errorf("runtime: approval checkpoint binding changed while waiting; tool not executed")
		}
		if exp.ExpectedTreeSHA != "" && rec.ExpectedTreeSHA != exp.ExpectedTreeSHA {
			return nil, fmt.Errorf("runtime: approval tree binding changed while waiting; tool not executed")
		}
		if exp.ExpectedFencingToken > 0 && rec.ExpectedFencingToken != exp.ExpectedFencingToken {
			return nil, fmt.Errorf("runtime: approval fencing binding changed while waiting; tool not executed")
		}
		recordsByBlock[block.BlockID] = rec
		recordsByApproval[rec.ApprovalID] = rec
	}
	// Any expected block missing from the refreshed batch is a membership change.
	if len(exp.ExpectedBlocks) != len(freshBatch.Records) {
		return nil, fmt.Errorf("runtime: approval batch %s membership changed while waiting; tool not executed", exp.BatchID)
	}
	for blockID := range exp.ExpectedBlocks {
		if _, ok := recordsByBlock[blockID]; !ok {
			return nil, fmt.Errorf("runtime: approval block %s disappeared from batch %s; tool not executed", blockID, exp.BatchID)
		}
	}
	return &verifiedApprovalState{
		Snapshot:          fresh,
		Branch:            freshBranch,
		Head:              head,
		Batch:             freshBatch,
		RecordsByBlock:    recordsByBlock,
		RecordsByApproval: recordsByApproval,
		BlocksByID:        headBlocks,
	}, nil
}

func validateFreshBlock(fresh, expected Block) error {
	if fresh.Type != protocol.BlockTypeToolUse {
		return errors.New("block is no longer tool_use")
	}
	if fresh.BlockID != expected.BlockID {
		return fmt.Errorf("block id %q does not match %q", fresh.BlockID, expected.BlockID)
	}
	if strings.TrimSpace(ToolNameForBlock(fresh)) != strings.TrimSpace(ToolNameForBlock(expected)) {
		return fmt.Errorf("tool name %q does not match %q", ToolNameForBlock(fresh), ToolNameForBlock(expected))
	}
	if fresh.ToolCallID != expected.ToolCallID {
		return fmt.Errorf("tool_call_id %q does not match %q", fresh.ToolCallID, expected.ToolCallID)
	}
	freshArgs, err := redactedCanonicalArgs(ArgumentsForBlock(fresh))
	if err != nil {
		return fmt.Errorf("fresh arguments invalid: %w", err)
	}
	expectedArgs, err := redactedCanonicalArgs(ArgumentsForBlock(expected))
	if err != nil {
		return fmt.Errorf("expected arguments invalid: %w", err)
	}
	if !bytes.Equal(freshArgs, expectedArgs) {
		return errors.New("canonical arguments changed")
	}
	return nil
}

// sameBatchBindings compares the stable membership and frozen binding fields of
// two durable batch snapshots. A pending approval may legitimately become
// resolved while waiting; its frozen tool/argument/checkpoint/tree/epoch
// identity must never change.
func sameBatchBindings(left, right []ApprovalRecord) bool {
	if len(left) != len(right) {
		return false
	}
	type member struct {
		approvalID, blockID, batchID string
		toolName                     string
		argsCanonical                string
		checkpointID, treeSHA        string
		fencing                      int64
		status                       string
		modifiedCanonical            string
		note                         string
	}
	build := func(records []ApprovalRecord) []member {
		out := make([]member, 0, len(records))
		for _, rec := range records {
			args := string(rec.ArgumentsSnapshotJSON)
			if canonical, err := redactedCanonicalArgs(rec.ArgumentsSnapshotJSON); err == nil {
				args = string(canonical)
			}
			mod := strings.TrimSpace(rec.ModifiedArgumentsJSON)
			if mod != "" {
				if canonical, err := redactedCanonicalArgs(mod); err == nil {
					mod = string(canonical)
				}
			}
			out = append(out, member{
				approvalID:        rec.ApprovalID,
				blockID:           rec.MessageBlockID,
				batchID:           rec.BatchID,
				toolName:          strings.TrimSpace(rec.ToolName),
				argsCanonical:     args,
				checkpointID:      rec.CheckpointID,
				treeSHA:           rec.ExpectedTreeSHA,
				fencing:           rec.ExpectedFencingToken,
				status:            rec.Status,
				modifiedCanonical: mod,
				note:              rec.DecisionNote,
			})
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
		if l[i].approvalID != r[i].approvalID ||
			l[i].blockID != r[i].blockID ||
			l[i].batchID != r[i].batchID ||
			l[i].toolName != r[i].toolName ||
			l[i].argsCanonical != r[i].argsCanonical ||
			l[i].checkpointID != r[i].checkpointID ||
			l[i].treeSHA != r[i].treeSHA ||
			l[i].fencing != r[i].fencing {
			return false
		}
		if l[i].status != ApprovalStatusPending {
			if l[i].status != r[i].status ||
				l[i].modifiedCanonical != r[i].modifiedCanonical ||
				l[i].note != r[i].note {
				return false
			}
		}
	}
	return true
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
	expectedBlocks := make(map[string]Block)
	headByID := make(map[string]Block)
	for _, b := range head.Blocks {
		if b.BlockID != "" {
			headByID[b.BlockID] = b
		}
	}
	for _, rec := range batch.Records {
		if b, ok := headByID[rec.MessageBlockID]; ok {
			expectedBlocks[rec.MessageBlockID] = b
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

	var verified *verifiedApprovalState
	var verifyErr error
	if waitErr == nil {
		verified, err = e.verifyApprovalAfterWait(ctx, approvalWaitExpectation{
			HeadMessageID:  snap.HeadMessageID,
			BatchID:        batch.BatchID,
			PreRecords:     batch.Records,
			ExpectedBlocks: expectedBlocks,
		})
		if err != nil {
			return nil, true, err
		}
		recordsByBlock = verified.RecordsByBlock
		head = verified.Head
		verifyErr = e.verifyRecoveredApproval(ctx, verified.Batch)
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
		freshRes, resErr := approvalResolutionFromRecord(rec)
		if resErr != nil {
			results = append(results, errorResult(block, resErr.Error()+"; tool not executed"))
			continue
		}
		if err := approvalDecisionsAgree(res, freshRes); err != nil {
			results = append(results, errorResult(block,
				"approval decision changed or does not match durable state: "+err.Error()+"; tool not executed"))
			continue
		}
		freshRes.ToolCallID = block.ToolCallID
		// Journal state is authoritative before executing: a completed result is
		// reconciled, an ambiguous in-flight claim fails closed, and an
		// approval with no claim-protocol authority (legacy/pre-cutover batch)
		// deterministically fails closed without auto-execution. Only a durable
		// `authorized` row proves the batch is eligible and proceeds to claim.
		if e.cfg.Journal != nil && freshRes.Approved && !freshRes.Rejected {
			toolName, _, fingerprint, _, rejectMsg := approvedToolExecution(block, freshRes)
			if rejectMsg == "" {
				claim := ExecutionClaim{
					ApprovalID:           freshRes.ApprovalID,
					ToolCallID:           block.ToolCallID,
					BlockID:              e.messageBlockIDForTool(block),
					ToolName:             toolName,
					ArgumentsFingerprint: fingerprint,
				}
				record, exists, lookupErr := e.cfg.Journal.LookupExecution(ctx, freshRes.ApprovalID)
				if lookupErr != nil {
					results = append(results, errorResult(block,
						"approval execution journal lookup failed closed: "+redactedToolError(lookupErr)+"; tool not executed"))
					continue
				}
				if !exists {
					results = append(results, errorResult(block,
						"approval has no Hub claim-protocol authority (legacy/pre-cutover approval); refusing to auto-execute; manual reconciliation required"))
					continue
				}
				preflightBlock, proceed := journalPreflight(block, freshRes, record, claim)
				if !proceed {
					results = append(results, preflightBlock)
					continue
				}
			}
		}
		if verifyErr != nil {
			results = append(results, errorResult(block, verifyErr.Error()))
			continue
		}
		results = append(results, e.executeApprovedTool(ctx, block, freshRes))
	}

	toolMsgID := uuid.New()
	if len(results) > 0 {
		if err := e.pushWithExpectedHead(ctx, BlocksToOutbound(toolMsgID, RoleTool, head.ID, results), head.ID); err != nil {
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

// approvalResolutionFromRecord builds the effective decision strictly from the
// freshly loaded durable approval row.
func approvalResolutionFromRecord(rec ApprovalRecord) (ApprovalResolution, error) {
	res := ApprovalResolution{
		ApprovalID:     rec.ApprovalID,
		MessageBlockID: rec.MessageBlockID,
	}
	switch rec.Status {
	case ApprovalStatusApproved:
		res.Approved = true
	case ApprovalStatusModifiedApproved:
		if strings.TrimSpace(rec.ModifiedArgumentsJSON) == "" || !json.Valid([]byte(rec.ModifiedArgumentsJSON)) {
			return ApprovalResolution{}, errors.New("approved with invalid modified arguments")
		}
		res.Approved = true
		res.Modified = true
		res.ModifiedArgumentsJSON = rec.ModifiedArgumentsJSON
		res.Note = rec.DecisionNote
	case ApprovalStatusRejected:
		res.Rejected = true
		res.Note = rec.DecisionNote
	case ApprovalStatusExpired:
		res.Rejected = true
		res.Note = "approval expired before a decision was made"
	case ApprovalStatusCancelled:
		res.Rejected = true
		res.Note = "approval cancelled"
	default:
		return ApprovalResolution{}, errors.New("approval was not granted")
	}
	return res, nil
}

func approvalDecisionsAgree(waitRes, fresh ApprovalResolution) error {
	if waitRes.ApprovalID != "" && fresh.ApprovalID != "" && waitRes.ApprovalID != fresh.ApprovalID {
		return fmt.Errorf("approval id %q != %q", waitRes.ApprovalID, fresh.ApprovalID)
	}
	if waitRes.MessageBlockID != "" && fresh.MessageBlockID != "" && waitRes.MessageBlockID != fresh.MessageBlockID {
		return fmt.Errorf("approval block %q != %q", waitRes.MessageBlockID, fresh.MessageBlockID)
	}
	if waitRes.Approved != fresh.Approved || waitRes.Rejected != fresh.Rejected || waitRes.Modified != fresh.Modified {
		return errors.New("approval decision flags diverged")
	}
	if fresh.Modified {
		if !protocol.CanonicalJSONEqual([]byte(waitRes.ModifiedArgumentsJSON), []byte(fresh.ModifiedArgumentsJSON)) {
			return errors.New("modified approval arguments diverged")
		}
	}
	if fresh.Rejected && waitRes.Note != "" && waitRes.Note != fresh.Note {
		return errors.New("approval decision note diverged")
	}
	return nil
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
