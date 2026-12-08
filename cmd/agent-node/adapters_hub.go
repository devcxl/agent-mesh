package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/node/gitops"
	"github.com/devcxl/agent-mesh/internal/node/policy"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// ---- block sink adapter ----------------------------------------------------

type blockSinkAdapter struct {
	client    hubv1connect.HubControlServiceClient
	sessionID string
	prefix    string
	fencingFn func() int64
}

func (a *blockSinkAdapter) Push(ctx context.Context, blocks []runtime.OutboundBlock) error {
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
	_, err := a.client.PushMessageBlocks(ctx, connect.NewRequest(&hubv1.PushMessageBlocksRequest{
		SessionId:      a.sessionID,
		IdempotencyKey: a.idempotencyKey(blocks),
		FencingToken:   fence,
		Blocks:         inputs,
	}))
	return err
}

func (a *blockSinkAdapter) idempotencyKey(blocks []runtime.OutboundBlock) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s|", a.sessionID)
	for _, b := range blocks {
		fmt.Fprintf(h, "%s:%d:%s:%s|", b.MessageID, b.SeqIndex, b.BlockType, b.Content)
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
	return runtime.CheckpointResult{ID: cp.GetId(), TreeSHA: cp.GetGitTreeSha()}, nil
}

// ErrApprovalDecisionUnavailable documents a Hub protocol gap: there is no RPC to
// read a resolved approval decision after it leaves the pending list.
var ErrApprovalDecisionUnavailable = errors.New("agent-node: Hub protocol exposes no resolved-approval read RPC")

type approvalAdapter struct {
	client    hubv1connect.ApprovalServiceClient
	workspace string
	session   string
	interval  time.Duration
}

func newApprovalAdapter(client hubv1connect.ApprovalServiceClient, workspace, session string) *approvalAdapter {
	return &approvalAdapter{
		client:    client,
		workspace: workspace,
		session:   session,
		interval:  2 * time.Second,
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
		WorkspaceId:          a.workspace,
		SessionId:            a.session,
		CheckpointId:         req.CheckpointID,
		ExpectedGitTreeSha:   req.ExpectedTreeSHA,
		ExpectedFencingToken: req.ExpectedFencingToken,
		Items:                items,
		TtlSeconds:           ttl,
		IdempotencyKey:       req.IdempotencyKey,
	}))
	if err != nil {
		return runtime.ApprovalBatchResult{}, err
	}
	result := runtime.ApprovalBatchResult{BatchID: resp.Msg.GetApprovalBatchId(), ApprovalIDs: make(map[string]string)}
	for i, item := range req.Items {
		if i < len(resp.Msg.GetApprovals()) {
			result.ApprovalIDs[item.ToolCallID] = resp.Msg.GetApprovals()[i].GetId()
		}
	}
	return result, nil
}

func (a *approvalAdapter) Wait(ctx context.Context, batchID string) ([]runtime.ApprovalResolution, error) {
	ticker := time.NewTicker(a.interval)
	defer ticker.Stop()
	for {
		resp, err := a.client.ListPendingApprovals(ctx, connect.NewRequest(&hubv1.ListPendingApprovalsRequest{
			WorkspaceId: strPtr(a.workspace),
			SessionId:   strPtr(a.session),
			PageSize:    100,
		}))
		if err != nil {
			return nil, err
		}
		pending := false
		for _, approval := range resp.Msg.GetApprovals() {
			if approval.GetApprovalBatchId() == batchID && approval.GetStatus() == hubv1.ApprovalStatus_APPROVAL_STATUS_PENDING {
				pending = true
				break
			}
		}
		if !pending {
			return nil, ErrApprovalDecisionUnavailable
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
		}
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
	engine *policy.Engine
}

func (a *policyAdapter) Evaluate(toolName string, args json.RawMessage) (runtime.PolicyDecision, error) {
	if a == nil || a.engine == nil {
		return runtime.PolicyDecision{Kind: runtime.PolicyAllow}, nil
	}
	return toRuntimePolicy(a.engine.Evaluate(toolName, args)), nil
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
