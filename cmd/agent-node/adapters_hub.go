package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/node/gitops"
	"github.com/devcxl/agent-mesh/internal/node/policy"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// ---- block sink adapter ----------------------------------------------------

// Compile-time contracts required by guarded approval publishing and tool_use
// block resolution in production.
var (
	_ runtime.ExpectedHeadSink = (*blockSinkAdapter)(nil)
	_ runtime.BlockIDSource    = (*blockSinkAdapter)(nil)
)

type blockSinkAdapter struct {
	client    hubv1connect.HubControlServiceClient
	sessionID string
	prefix    string
	fencingFn func() int64

	mu       sync.Mutex
	blockIDs map[string]string // tool_call_id -> persisted message_blocks.id
}

// BlockIDForToolCall returns the persisted block id for a tool_use block pushed
// through PushMessageBlocks. It is used by the runtime approval path so approval
// batches reference real message_blocks rows instead of synthesising UUIDs.
func (a *blockSinkAdapter) BlockIDForToolCall(toolCallID string) (string, bool) {
	if toolCallID == "" {
		return "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	id, ok := a.blockIDs[toolCallID]
	return id, ok
}

func (a *blockSinkAdapter) rememberBlocks(blocks []*hubv1.PersistedMessageBlock) {
	if len(blocks) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.blockIDs == nil {
		a.blockIDs = make(map[string]string)
	}
	for _, b := range blocks {
		if b.GetToolCallId() != "" && b.GetBlockId() != "" {
			a.blockIDs[b.GetToolCallId()] = b.GetBlockId()
		}
	}
}

func (a *blockSinkAdapter) Push(ctx context.Context, blocks []runtime.OutboundBlock) error {
	return a.pushToHub(ctx, blocks, uuid.Nil)
}

// PushExpectedHead implements runtime.ExpectedHeadSink: the Hub rejects the
// push if the session head is no longer expectedHead, preventing stale
// approval/tool results from overwriting a newer branch head.
func (a *blockSinkAdapter) PushExpectedHead(ctx context.Context, blocks []runtime.OutboundBlock, expectedHead uuid.UUID) error {
	return a.pushToHub(ctx, blocks, expectedHead)
}

func (a *blockSinkAdapter) pushToHub(ctx context.Context, blocks []runtime.OutboundBlock, expectedHead uuid.UUID) error {
	if len(blocks) == 0 {
		return nil
	}
	inputs := make([]*hubv1.MessageBlockInput, 0, len(blocks))
	for _, ob := range blocks {
		inputs = append(inputs, &hubv1.MessageBlockInput{
			MessageId:       ob.MessageID.String(),
			SeqIndex:        ob.SeqIndex,
			BlockType:       toProtoBlockType(ob.BlockType),
			Content:         ob.Content,
			PayloadJson:     string(payloadForBlock(ob)),
			ToolCallId:      ob.ToolCallID,
			IsFinal:         ob.Final,
			MessageRole:     toProtoRole(ob.Role),
			ParentMessageId: optionalUUIDString(ob.ParentMessageID),
			MessageStatus:   toProtoMessageStatus(ob.Status),
		})
	}
	fence := int64(0)
	if a.fencingFn != nil {
		fence = a.fencingFn()
	}
	expected := ""
	if expectedHead != uuid.Nil {
		expected = expectedHead.String()
	}
	key := a.idempotencyKey(blocks)
	if expected != "" {
		key = a.prefix + "cas-" + expected + "-" + strings.TrimPrefix(key, a.prefix)
	}
	resp, err := a.client.PushMessageBlocks(ctx, connect.NewRequest(&hubv1.PushMessageBlocksRequest{
		SessionId:             a.sessionID,
		IdempotencyKey:        key,
		FencingToken:          fence,
		Blocks:                inputs,
		ExpectedHeadMessageId: expected,
	}))
	if err != nil {
		return err
	}
	a.rememberBlocks(resp.Msg.GetPersistedBlocks())
	return nil
}

func (a *blockSinkAdapter) idempotencyKey(blocks []runtime.OutboundBlock) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|", a.sessionID)
	for _, b := range blocks {
		// Hash the full persisted identity, not just message/seq/type/content:
		// otherwise two deltas that differ only in tool_call_id, input JSON,
		// payload, final flag, or message status collide into one idempotency
		// key and the Hub drops the later write.
		fmt.Fprintf(h, "%s|%d|%s|%s|%s|%s|%s|%s|%s|%t|%s|%s|",
			b.MessageID,
			b.SeqIndex,
			b.BlockType,
			b.Role,
			optionalUUIDString(b.ParentMessageID),
			b.ToolCallID,
			b.InputJSON,
			b.Content,
			string(payloadForBlock(b)),
			b.Final,
			b.Status,
			b.ToolName,
		)
	}
	return a.prefix + hex.EncodeToString(h.Sum(nil))[:48]
}

func payloadForBlock(ob runtime.OutboundBlock) json.RawMessage {
	switch ob.BlockType {
	case protocol.BlockTypeToolUse:
		payload := map[string]any{"tool_name": ob.ToolName}
		args := ob.InputJSON
		if args == "" || !json.Valid([]byte(args)) {
			args = "{}"
		}
		payload["arguments"] = json.RawMessage(args)
		raw, err := json.Marshal(payload)
		if err == nil {
			return raw
		}
	case protocol.BlockTypeToolResult:
		if len(ob.Payload) > 0 && json.Valid(ob.Payload) {
			return ob.Payload
		}
	}
	if len(ob.Payload) > 0 && json.Valid(ob.Payload) {
		return ob.Payload
	}
	return json.RawMessage("{}")
}

// ---- control/checkpoint/approval adapters ---------------------------------

type controlAdapter struct {
	client hubv1connect.HubControlServiceClient
}

func (a *controlAdapter) FinishSession(ctx context.Context, req runtime.FinishRequest) (runtime.FinishResult, error) {
	status, err := terminalStatusToProto(req.TerminalStatus)
	if err != nil {
		return runtime.FinishResult{}, err
	}
	pb := &hubv1.SessionFinishRequest{
		SessionId:            req.SessionID.String(),
		TerminalStatus:       status,
		TerminalReason:       req.TerminalReason,
		ExpectedFencingToken: req.ExpectedFencingToken,
		IdempotencyKey:       req.IdempotencyKey,
	}
	resp, err := a.client.SessionFinish(ctx, connect.NewRequest(pb))
	if err != nil {
		return runtime.FinishResult{}, err
	}
	return runtime.FinishResult{
		Transitioned:    resp.Msg.GetTransitioned(),
		Status:          resp.Msg.GetStatus(),
		AlreadyTerminal: resp.Msg.GetAlreadyTerminal(),
		LeaseReleased:   resp.Msg.GetLeaseReleased(),
		Reason:          resp.Msg.GetReason(),
	}, nil
}

type checkpointAdapter struct {
	client      hubv1connect.CheckpointServiceClient
	workspaceID string
	sessionID   string
	worktreeID  string
	repoDir     string
	fencingFn   func() int64
}

func (a *checkpointAdapter) CreateCheckpoint(ctx context.Context, req runtime.CheckpointRequest) (runtime.CheckpointResult, error) {
	pb := &hubv1.CreateCheckpointRequest{
		WorkspaceId:                    a.workspaceID,
		SessionId:                      a.sessionID,
		WorktreeId:                     a.worktreeID,
		Label:                          req.Label,
		GitHeadSha:                     req.Tree.HeadSHA,
		GitTreeSha:                     req.Tree.TreeSHA,
		GitBranchName:                  req.Tree.Branch,
		GitHeadDetached:                req.Tree.HeadDetached,
		GitStageTreeSha:                req.Tree.StageTreeSHA,
		IsSafetySnapshot:               req.IsSafetySnapshot,
		SessionSummarySnapshot:         req.SessionSummary,
		CompactedUpToMessageIdSnapshot: optionalUUIDString(req.CompactedUpToMessageID),
		MessageId:                      optionalUUIDString(req.HeadMessageID),
		FencingToken:                   0,
		IdempotencyKey:                 fmt.Sprintf("node-checkpoint-%s", uuid.New().String()),
	}
	if a.fencingFn != nil {
		pb.FencingToken = a.fencingFn()
	}
	resp, err := a.client.CreateCheckpoint(ctx, connect.NewRequest(pb))
	if err != nil {
		return runtime.CheckpointResult{}, err
	}
	cp := resp.Msg.GetCheckpoint()
	if a.repoDir != "" && strings.TrimSpace(cp.GetGitTreeSha()) != "" {
		refName := cp.GetGitRefName()
		ref, err := gitops.AnchorCheckpointTree(ctx, a.repoDir, cp.GetId(), refName, cp.GetGitTreeSha())
		if err != nil {
			return runtime.CheckpointResult{}, fmt.Errorf("anchor checkpoint %s tree: %w", cp.GetId(), err)
		}
		if refName == "" {
			refName = ref
		}
	}
	return runtime.CheckpointResult{ID: cp.GetId(), TreeSHA: cp.GetGitTreeSha()}, nil
}

// VerifyCheckpoint confirms the safety checkpoint pinned by an approval batch
// still exists in the Hub and, when expectedTreeSHA is set, matches the frozen
// worktree tree before a restarted node executes the approved tool.
func (a *checkpointAdapter) VerifyCheckpoint(ctx context.Context, checkpointID, expectedTreeSHA string) error {
	if strings.TrimSpace(checkpointID) == "" {
		return nil
	}
	pageToken := ""
	for page := 0; page < 10; page++ {
		req := &hubv1.ListCheckpointsRequest{
			WorkspaceId:            a.workspaceID,
			SessionId:              a.sessionID,
			WorktreeId:             a.worktreeID,
			PageSize:               100,
			PageToken:              pageToken,
			IncludeSafetySnapshots: true,
		}
		resp, err := a.client.ListCheckpoints(ctx, connect.NewRequest(req))
		if err != nil {
			return err
		}
		for _, cp := range resp.Msg.GetCheckpoints() {
			if cp.GetId() != checkpointID {
				continue
			}
			if cp.GetSessionId() != "" && cp.GetSessionId() != a.sessionID {
				return fmt.Errorf("checkpoint %s belongs to another session", checkpointID)
			}
			if expectedTreeSHA != "" && cp.GetGitTreeSha() != expectedTreeSHA {
				return fmt.Errorf("checkpoint %s tree %s does not match expected %s",
					checkpointID, cp.GetGitTreeSha(), expectedTreeSHA)
			}
			return nil
		}
		pageToken = resp.Msg.GetNextPageToken()
		if pageToken == "" {
			break
		}
	}
	return fmt.Errorf("checkpoint %s not found", checkpointID)
}

type approvalAdapter struct {
	client    hubv1connect.ApprovalServiceClient
	hub       hubv1connect.HubControlServiceClient
	workspace string
	session   string
	interval  time.Duration

	logger         *slog.Logger
	onWaiterError  func(error)
	waiterInterval time.Duration

	mu      sync.Mutex
	batches map[string][]approvalRef
}

type approvalRef struct {
	approvalID     string
	messageBlockID string
	toolCallID     string
}

func newApprovalAdapter(client hubv1connect.ApprovalServiceClient, workspace, session string) *approvalAdapter {
	return newApprovalAdapterWithHub(client, nil, workspace, session)
}

func newApprovalAdapterWithHub(client hubv1connect.ApprovalServiceClient, hub hubv1connect.HubControlServiceClient, workspace, session string) *approvalAdapter {
	return &approvalAdapter{
		client:         client,
		hub:            hub,
		workspace:      workspace,
		session:        session,
		interval:       2 * time.Second,
		logger:         slog.Default(),
		waiterInterval: 5 * time.Second,
		batches:        make(map[string][]approvalRef),
	}
}

func (a *approvalAdapter) CreateBatch(ctx context.Context, req runtime.ApprovalBatchRequest) (runtime.ApprovalBatchResult, error) {
	items := make([]*hubv1.ApprovalItemInput, 0, len(req.Items))
	for _, item := range req.Items {
		items = append(items, &hubv1.ApprovalItemInput{
			MessageBlockId:        item.MessageBlockID,
			ToolName:              item.ToolName,
			ArgumentsSnapshotJson: item.ArgumentsSnapshotJSON,
			RiskReason:            item.RiskReason,
		})
	}
	ttl := req.TTLSeconds
	if ttl <= 0 {
		ttl = 900
	}
	resp, err := a.client.CreateApprovalBatch(ctx, connect.NewRequest(&hubv1.CreateApprovalBatchRequest{
		WorkspaceId:                   a.workspace,
		SessionId:                     a.session,
		CheckpointId:                  req.CheckpointID,
		ExpectedGitTreeSha:            req.ExpectedTreeSHA,
		ExpectedFencingToken:          req.ExpectedFencingToken,
		Items:                         items,
		TtlSeconds:                    ttl,
		IdempotencyKey:                req.IdempotencyKey,
		ExecutionClaimProtocolVersion: 1,
	}))
	if err != nil {
		return runtime.ApprovalBatchResult{}, err
	}
	result := runtime.ApprovalBatchResult{BatchID: resp.Msg.GetApprovalBatchId(), ApprovalIDs: make(map[string]string)}
	refs := make([]approvalRef, 0, len(req.Items))
	for i, item := range req.Items {
		if i >= len(resp.Msg.GetApprovals()) {
			break
		}
		approval := resp.Msg.GetApprovals()[i]
		approvalID := approval.GetId()
		blockID := approval.GetMessageBlockId()
		if blockID == "" {
			blockID = item.MessageBlockID
		}
		result.ApprovalIDs[item.ToolCallID] = approvalID
		refs = append(refs, approvalRef{approvalID: approvalID, messageBlockID: blockID, toolCallID: item.ToolCallID})
	}
	if batchID := result.BatchID; batchID != "" {
		a.mu.Lock()
		a.batches[batchID] = refs
		a.mu.Unlock()
	}
	return result, nil
}

// Wait polls GetApproval until every approval in the batch reaches a resolved
// state, returning the human decision (approved / modified approved / rejected)
// for each tool call. It replaces the previous placeholder that could only
// report that a decision existed but not what it was.
func (a *approvalAdapter) Wait(ctx context.Context, batchID string) ([]runtime.ApprovalResolution, error) {
	a.mu.Lock()
	refs := append([]approvalRef(nil), a.batches[batchID]...)
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		delete(a.batches, batchID)
		a.mu.Unlock()
	}()
	stopWaiter := a.startApprovalWaiter(ctx, batchID)
	defer stopWaiter()

	if len(refs) == 0 {
		// The batch was created by another process (or this adapter restarted).
		// Reconstruct the durable refs from the Hub instead of losing the batch.
		recovered, err := a.recoverBatchRefs(ctx, batchID)
		if err != nil {
			return nil, err
		}
		refs = recovered
	}

	sleep := a.interval
	if sleep <= 0 {
		sleep = 2 * time.Second
	}
	const maxSleep = 15 * time.Second

	for {
		resolutions := make([]runtime.ApprovalResolution, 0, len(refs))
		pending := 0
		for _, ref := range refs {
			resp, err := a.client.GetApproval(ctx, connect.NewRequest(&hubv1.GetApprovalRequest{
				ApprovalId:  ref.approvalID,
				WorkspaceId: strPtr(a.workspace),
			}))
			if err != nil {
				if isRetryableApprovalError(err) && ctx.Err() == nil {
					pending++
					continue
				}
				return nil, err
			}
			approval := resp.Msg.GetApproval()
			blockID := ref.messageBlockID
			if approval.GetMessageBlockId() != "" {
				blockID = approval.GetMessageBlockId()
			}
			switch approval.GetStatus() {
			case hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING, hubv1.ApprovalStatus_APPROVAL_STATUS_UNSPECIFIED:
				pending++
			case hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED:
				resolutions = append(resolutions, runtime.ApprovalResolution{
					ApprovalID:     ref.approvalID,
					MessageBlockID: blockID,
					ToolCallID:     ref.toolCallID,
					Approved:       true,
				})
			case hubv1.ApprovalStatus_APPROVAL_STATUS_MODIFIED_APPROVED:
				resolutions = append(resolutions, runtime.ApprovalResolution{
					ApprovalID:            ref.approvalID,
					MessageBlockID:        blockID,
					ToolCallID:            ref.toolCallID,
					Approved:              true,
					Modified:              true,
					ModifiedArgumentsJSON: approval.GetModifiedArgumentsJson(),
					Note:                  approval.GetDecisionNote(),
				})
			case hubv1.ApprovalStatus_APPROVAL_STATUS_REJECTED:
				resolutions = append(resolutions, runtime.ApprovalResolution{
					ApprovalID:     ref.approvalID,
					MessageBlockID: blockID,
					ToolCallID:     ref.toolCallID,
					Rejected:       true,
					Note:           approval.GetDecisionNote(),
				})
			case hubv1.ApprovalStatus_APPROVAL_STATUS_EXPIRED:
				resolutions = append(resolutions, runtime.ApprovalResolution{
					ApprovalID:     ref.approvalID,
					MessageBlockID: blockID,
					ToolCallID:     ref.toolCallID,
					Rejected:       true,
					Note:           "approval expired before a decision was made",
				})
			case hubv1.ApprovalStatus_APPROVAL_STATUS_CANCELLED:
				resolutions = append(resolutions, runtime.ApprovalResolution{
					ApprovalID:     ref.approvalID,
					MessageBlockID: blockID,
					ToolCallID:     ref.toolCallID,
					Rejected:       true,
					Note:           "approval cancelled",
				})
			default:
				pending++
			}
		}
		if pending == 0 {
			return resolutions, nil
		}

		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(sleep):
		}
		if sleep < maxSleep {
			sleep *= 2
			if sleep > maxSleep {
				sleep = maxSleep
			}
		}
	}
}

func (a *approvalAdapter) recoverBatchRefs(ctx context.Context, batchID string) ([]approvalRef, error) {
	approvals, _, _, err := a.listSessionApprovalState(ctx, batchID)
	if err != nil {
		return nil, err
	}
	refs := make([]approvalRef, 0, len(approvals))
	for _, approval := range approvals {
		if approval.GetApprovalBatchId() != batchID || approval.GetId() == "" {
			continue
		}
		refs = append(refs, approvalRef{
			approvalID:     approval.GetId(),
			messageBlockID: approval.GetMessageBlockId(),
		})
	}
	if len(refs) == 0 {
		return nil, fmt.Errorf("agent-node: approval batch %s has no durable approvals", batchID)
	}
	return refs, nil
}

// ListSessionApprovals implements runtime.ApprovalRecovery for restart
// continuity by reading the durable approval rows from the Hub.
func (a *approvalAdapter) ListSessionApprovals(ctx context.Context) ([]runtime.ApprovalRecord, error) {
	approvals, _, _, err := a.listSessionApprovalState(ctx, "")
	if err != nil {
		return nil, err
	}
	return approvalRecordsFromProto(approvals), nil
}

func approvalRecordsFromProto(approvals []*hubv1.ToolApproval) []runtime.ApprovalRecord {
	out := make([]runtime.ApprovalRecord, 0, len(approvals))
	for _, approval := range approvals {
		rec := runtime.ApprovalRecord{
			ApprovalID:            approval.GetId(),
			BatchID:               approval.GetApprovalBatchId(),
			MessageBlockID:        approval.GetMessageBlockId(),
			ToolName:              approval.GetToolName(),
			ArgumentsSnapshotJSON: approval.GetArgumentsSnapshotJson(),
			Status:                approvalStatusValue(approval.GetStatus()),
			ModifiedArgumentsJSON: approval.GetModifiedArgumentsJson(),
			DecisionNote:          approval.GetDecisionNote(),
			CheckpointID:          approval.GetCheckpointId(),
			ExpectedTreeSHA:       approval.GetExpectedGitTreeSha(),
			ExpectedFencingToken:  approval.GetExpectedFencingToken(),
		}
		if approval.GetCreatedAt() != nil {
			rec.CreatedAt = approval.GetCreatedAt().AsTime()
		}
		out = append(out, rec)
	}
	return out
}

// startApprovalWaiter refreshes the Hub's short-TTL waiter lease while this
// node is blocked in an approval wait. Without it, a healthy daemon whose
// worktree lease was released for the pause would look orphaned to work
// discovery. The goroutine stops when Wait returns or the process dies, and
// the Hub row expires naturally after the short TTL.
func (a *approvalAdapter) startApprovalWaiter(ctx context.Context, batchID string) func() {
	if a.hub == nil || strings.TrimSpace(batchID) == "" {
		return func() {}
	}
	waitCtx, cancel := context.WithCancel(ctx)
	interval := a.waiterInterval
	if interval <= 0 {
		interval = 5 * time.Second
	}
	go func() {
		consecutiveFailures := 0
		report := func() {
			callCtx, callCancel := context.WithTimeout(waitCtx, 10*time.Second)
			defer callCancel()
			resp, err := a.hub.SessionHeartbeat(callCtx, connect.NewRequest(&hubv1.SessionHeartbeatRequest{
				SessionId:       a.session,
				ApprovalBatchId: batchID,
			}))
			if err == nil && (resp == nil || resp.Msg == nil || !resp.Msg.GetAccepted()) {
				reason := "heartbeat not accepted"
				if resp != nil && resp.Msg != nil && strings.TrimSpace(resp.Msg.GetReason()) != "" {
					reason = resp.Msg.GetReason()
				}
				err = fmt.Errorf("approval waiter heartbeat rejected: %s", reason)
			}
			if err == nil {
				consecutiveFailures = 0
				return
			}
			consecutiveFailures++
			// Surface the first failure and then periodically so a persistent
			// Hub/auth problem is observable without flooding logs every poll.
			if a.logger != nil && (consecutiveFailures == 1 || consecutiveFailures%5 == 0) {
				a.logger.Warn("approval waiter heartbeat failed",
					"session_id", a.session,
					"batch_id", batchID,
					"consecutive_failures", consecutiveFailures,
					"err", err,
				)
			}
			if a.onWaiterError != nil {
				a.onWaiterError(err)
			}
		}
		report()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-waitCtx.Done():
				return
			case <-ticker.C:
				report()
			}
		}
	}()
	return cancel
}

func (a *approvalAdapter) listSessionApprovalState(ctx context.Context, batchID string) ([]*hubv1.ToolApproval, int64, string, error) {
	var (
		allApprovals []*hubv1.ToolApproval
		fence        int64
		status       string
		pageToken    string
	)
	for page := 0; page < 1000; page++ {
		req := &hubv1.ListSessionApprovalsRequest{
			WorkspaceId: a.workspace,
			SessionId:   a.session,
			PageSize:    200,
			PageToken:   pageToken,
		}
		if batchID != "" {
			req.ApprovalBatchId = strPtr(batchID)
		}
		resp, err := a.client.ListSessionApprovals(ctx, connect.NewRequest(req))
		if err != nil {
			return nil, 0, "", err
		}
		if page == 0 {
			fence = resp.Msg.GetSessionExecutionFencingToken()
			status = resp.Msg.GetSessionStatus()
		}
		allApprovals = append(allApprovals, resp.Msg.GetApprovals()...)
		next := resp.Msg.GetNextPageToken()
		if next == "" {
			return allApprovals, fence, status, nil
		}
		if next == pageToken {
			return nil, 0, "", fmt.Errorf("agent-node: ListSessionApprovals page token did not advance")
		}
		pageToken = next
	}
	return nil, 0, "", fmt.Errorf("agent-node: ListSessionApprovals exceeded page bound")
}

func approvalStatusValue(status hubv1.ApprovalStatus) string {
	switch status {
	case hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING:
		return runtime.ApprovalStatusPending
	case hubv1.ApprovalStatus_APPROVAL_STATUS_APPROVED:
		return runtime.ApprovalStatusApproved
	case hubv1.ApprovalStatus_APPROVAL_STATUS_MODIFIED_APPROVED:
		return runtime.ApprovalStatusModifiedApproved
	case hubv1.ApprovalStatus_APPROVAL_STATUS_REJECTED:
		return runtime.ApprovalStatusRejected
	case hubv1.ApprovalStatus_APPROVAL_STATUS_EXPIRED:
		return runtime.ApprovalStatusExpired
	case hubv1.ApprovalStatus_APPROVAL_STATUS_CANCELLED:
		return runtime.ApprovalStatusCancelled
	default:
		return ""
	}
}

func isRetryableApprovalError(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeResourceExhausted, connect.CodeInternal, connect.CodeUnknown:
		return true
	default:
		return false
	}
}

// ---- tree / policy / tools -------------------------------------------------

type treeAdapter struct {
	dir string
}

func (a *treeAdapter) CurrentTree(ctx context.Context) (runtime.TreeState, error) {
	res, err := gitops.CreateSnapshot(ctx, a.dir, gitops.SnapshotOptions{CheckpointID: uuid.New().String()})
	if err != nil {
		return runtime.TreeState{}, err
	}
	return runtime.TreeState{
		HeadSHA:      res.HeadSHA,
		TreeSHA:      res.TreeSHA,
		Branch:       res.BranchName,
		HeadDetached: res.HeadDetached,
		StageTreeSHA: res.StageTreeSHA,
	}, nil
}

type policyAdapter struct {
	engine   *policy.Engine
	security sandbox.HostSecurity
	// toolScope, when non-nil, is the set of tools executable for this session
	// (local + MCP + discovered control-plane). Calls outside it are denied
	// deterministically instead of opening an approval for an unauthorized tool.
	toolScope map[string]struct{}
	// builtinPolicies maps discovered control-plane tool names to the agent's
	// agent_tools.approval_policy (auto | rule_based | require_approval).
	builtinPolicies map[string]string
}

// Evaluate composes the rule-based AST policy with the Windows launch posture. On
// Windows, a sandboxed tool that cannot be isolated (AppContainer missing or
// AppContainerOff-disabled AppContainer) is surfaced as require_approval instead of
// allow, so the runtime opens the approval flow before any process starts. A
// blocked launch is a hard deny and never prompts: approving it could not make it
// run. Deny verdicts are never weakened.
func (a *policyAdapter) Evaluate(toolName string, args json.RawMessage) (runtime.PolicyDecision, error) {
	if a != nil {
		if approvalPolicy, ok := a.builtinPolicies[toolName]; ok {
			switch approvalPolicy {
			case "require_approval":
				return runtime.PolicyDecision{
					Kind:   runtime.PolicyRequireApproval,
					Rule:   "hub_builtin_approval_policy",
					Reason: "agent tool policy requires approval",
				}, nil
			case "auto", "rule_based":
				return runtime.PolicyDecision{
					Kind:   runtime.PolicyAllow,
					Rule:   "hub_builtin_approval_policy",
					Reason: "agent tool policy allows this control-plane tool",
				}, nil
			case "deny":
				return runtime.PolicyDecision{
					Kind:   runtime.PolicyDeny,
					Rule:   "hub_builtin_approval_policy",
					Reason: "agent tool policy denies this control-plane tool",
				}, nil
			default:
				return runtime.PolicyDecision{
					Kind:   runtime.PolicyRequireApproval,
					Rule:   "hub_builtin_approval_policy",
					Reason: "unknown agent tool approval policy; fail closed",
				}, nil
			}
		}
		if a.toolScope != nil {
			if _, ok := a.toolScope[toolName]; !ok {
				return runtime.PolicyDecision{
					Kind:   runtime.PolicyDeny,
					Rule:   "unavailable_tool",
					Reason: fmt.Sprintf("tool %q is not available or authorized in this session", toolName),
				}, nil
			}
		}
	}
	var base policy.Decision
	if a == nil || a.engine == nil {
		base = policy.Decision{Kind: policy.DecisionAllow}
	} else {
		base = a.engine.Evaluate(toolName, args)
	}
	if base.Kind == policy.DecisionDeny {
		return toRuntimePolicy(base), nil
	}
	if a != nil && a.security.Capabilities.Platform && toolUsesSandboxLauncher(toolName) {
		risk := sandbox.ClassifyWindowsToolRisk(toolName, sandbox.ToolArgumentStrings(args))
		plan := sandbox.DecideWindowsLaunch(a.security.Capabilities, a.security.AppContainerMode, risk, a.security.AllowLowRiskFallback)
		if plan.Action == sandbox.LaunchBlocked {
			return runtime.PolicyDecision{
				Kind:   runtime.PolicyDeny,
				Rule:   "windows-appcontainer",
				Reason: plan.Reason,
			}, nil
		}
		if plan.Decision.RequireApproval && base.Kind == policy.DecisionAllow {
			return runtime.PolicyDecision{
				Kind:   runtime.PolicyRequireApproval,
				Rule:   "windows-appcontainer",
				Reason: strings.Join(plan.Decision.Reasons, "; "),
			}, nil
		}
	}
	return toRuntimePolicy(base), nil
}

func toolUsesSandboxLauncher(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "bash", "shell", "pwsh", "powershell", "cmd", "exec":
		return true
	default:
		return false
	}
}

func toRuntimePolicy(d policy.Decision) runtime.PolicyDecision {
	switch d.Kind {
	case policy.DecisionAllow:
		return runtime.PolicyDecision{Kind: runtime.PolicyAllow, Reason: d.Reason, Rule: d.Rule}
	case policy.DecisionRequireApproval:
		return runtime.PolicyDecision{Kind: runtime.PolicyRequireApproval, Reason: d.Reason, Rule: d.Rule}
	default:
		return runtime.PolicyDecision{Kind: runtime.PolicyDeny, Reason: d.Reason, Rule: d.Rule}
	}
}
