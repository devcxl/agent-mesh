package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// hubExecutionJournal implements runtime.ExecutionJournal against the Hub's
// authoritative at-most-once approval execution claims. It is independent of
// the node state directory: losing/rotating state_dir cannot permit a replay.
type hubExecutionJournal struct {
	client      hubv1connect.ApprovalServiceClient
	workspaceID string
	sessionID   string
	fencingFn   func() int64
}

var _ runtime.ExecutionJournal = (*hubExecutionJournal)(nil)

func newHubExecutionJournal(client hubv1connect.ApprovalServiceClient, workspaceID, sessionID string, fencingFn func() int64) *hubExecutionJournal {
	return &hubExecutionJournal{
		client:      client,
		workspaceID: strings.TrimSpace(workspaceID),
		sessionID:   strings.TrimSpace(sessionID),
		fencingFn:   fencingFn,
	}
}

func (j *hubExecutionJournal) fencingToken() int64 {
	if j.fencingFn == nil {
		return 0
	}
	return j.fencingFn()
}

func (j *hubExecutionJournal) LookupExecution(ctx context.Context, approvalID string) (runtime.ExecutionRecord, bool, error) {
	if _, err := uuid.Parse(strings.TrimSpace(approvalID)); err != nil {
		return runtime.ExecutionRecord{}, false, fmt.Errorf("agent-node: invalid approval id for hub execution claim: %w", err)
	}
	resp, err := j.client.GetApprovalExecution(ctx, connect.NewRequest(&hubv1.GetApprovalExecutionRequest{
		WorkspaceId:  j.workspaceID,
		SessionId:    j.sessionID,
		ApprovalId:   approvalID,
		FencingToken: j.fencingToken(),
	}))
	if err != nil {
		return runtime.ExecutionRecord{}, false, fmt.Errorf("agent-node: hub approval execution lookup failed closed: %w", err)
	}
	if !resp.Msg.GetFound() || resp.Msg.GetExecution() == nil {
		return runtime.ExecutionRecord{}, false, nil
	}
	rec, err := executionRecordFromProto(resp.Msg.GetExecution())
	if err != nil {
		return runtime.ExecutionRecord{}, false, err
	}
	return rec, true, nil
}

func (j *hubExecutionJournal) ClaimExecution(ctx context.Context, claim runtime.ExecutionClaim) (runtime.ExecutionRecord, runtime.ClaimState, error) {
	if _, err := uuid.Parse(strings.TrimSpace(claim.ApprovalID)); err != nil {
		return runtime.ExecutionRecord{}, 0, fmt.Errorf("agent-node: invalid approval id for hub execution claim: %w", err)
	}
	if _, err := uuid.Parse(strings.TrimSpace(claim.BlockID)); err != nil {
		return runtime.ExecutionRecord{}, 0, fmt.Errorf("agent-node: invalid message block id for hub execution claim: %w", err)
	}
	resp, err := j.client.ClaimApprovalExecution(ctx, connect.NewRequest(&hubv1.ClaimApprovalExecutionRequest{
		WorkspaceId:          j.workspaceID,
		SessionId:            j.sessionID,
		ApprovalId:           claim.ApprovalID,
		MessageBlockId:       claim.BlockID,
		ToolCallId:           claim.ToolCallID,
		ToolName:             claim.ToolName,
		ArgumentsFingerprint: claim.ArgumentsFingerprint,
		FencingToken:         j.fencingToken(),
	}))
	if err != nil {
		return runtime.ExecutionRecord{}, 0, fmt.Errorf("agent-node: hub approval execution claim failed closed: %w", err)
	}
	var rec runtime.ExecutionRecord
	if pb := resp.Msg.GetExecution(); pb != nil {
		converted, convErr := executionRecordFromProto(pb)
		if convErr != nil {
			return runtime.ExecutionRecord{}, 0, convErr
		}
		rec = converted
	}
	switch resp.Msg.GetState() {
	case hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED:
		rec.Status = "claimed"
		return rec, runtime.ClaimCreated, nil
	case hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_IN_FLIGHT:
		rec.Status = "claimed"
		return rec, runtime.ClaimInFlight, nil
	case hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_COMPLETED:
		rec.Status = "completed"
		return rec, runtime.ClaimCompleted, nil
	case hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CONFLICT:
		msg := strings.TrimSpace(resp.Msg.GetReason())
		if msg == "" {
			msg = "approval execution claim conflicts with a persisted identity"
		}
		return runtime.ExecutionRecord{}, runtime.ClaimConflict, errors.New(msg)
	default:
		return runtime.ExecutionRecord{}, 0, fmt.Errorf("agent-node: hub returned unknown approval execution claim state %v", resp.Msg.GetState())
	}
}

func (j *hubExecutionJournal) CompleteExecution(ctx context.Context, approvalID string, result runtime.ToolResult) error {
	meta := ""
	if len(result.Metadata) > 0 {
		raw, err := json.Marshal(result.Metadata)
		if err != nil {
			return fmt.Errorf("agent-node: encode approval execution metadata: %w", err)
		}
		meta = string(raw)
	}
	_, err := j.client.CompleteApprovalExecution(ctx, connect.NewRequest(&hubv1.CompleteApprovalExecutionRequest{
		WorkspaceId:        j.workspaceID,
		SessionId:          j.sessionID,
		ApprovalId:         approvalID,
		FencingToken:       j.fencingToken(),
		ResultContent:      result.Content,
		ResultFullOutput:   result.FullOutput,
		ResultTruncated:    result.Truncated,
		ResultIsError:      result.IsError,
		ResultMetadataJson: meta,
	}))
	if err != nil {
		return fmt.Errorf("agent-node: hub approval execution completion failed: %w", err)
	}
	return nil
}

func executionRecordFromProto(pb *hubv1.ApprovalExecution) (runtime.ExecutionRecord, error) {
	rec := runtime.ExecutionRecord{
		ExecutionClaim: runtime.ExecutionClaim{
			ApprovalID:           pb.GetApprovalId(),
			ToolCallID:           pb.GetToolCallId(),
			BlockID:              pb.GetMessageBlockId(),
			ToolName:             pb.GetToolName(),
			ArgumentsFingerprint: pb.GetArgumentsFingerprint(),
		},
	}
	switch pb.GetStatus() {
	case hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_CLAIMED:
		rec.Status = "claimed"
	case hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_COMPLETED:
		rec.Status = "completed"
	default:
		rec.Status = ""
	}
	if pb.GetCreatedAt() != nil {
		rec.CreatedAt = pb.GetCreatedAt().AsTime()
	}
	if pb.GetCompletedAt() != nil {
		t := pb.GetCompletedAt().AsTime()
		rec.CompletedAt = &t
	}
	if rec.Status == "completed" {
		out := runtime.ToolResult{
			Content:    pb.GetResultContent(),
			FullOutput: pb.GetResultFullOutput(),
			Truncated:  pb.GetResultTruncated(),
			IsError:    pb.GetResultIsError(),
		}
		if meta := strings.TrimSpace(pb.GetResultMetadataJson()); meta != "" {
			var metadata map[string]any
			if err := json.Unmarshal([]byte(meta), &metadata); err != nil {
				return runtime.ExecutionRecord{}, fmt.Errorf("agent-node: decode approval execution result metadata: %w", err)
			}
			out.Metadata = metadata
		}
		rec.Result = &out
	}
	return rec, nil
}

// executionApprovalIDFingerprint is kept near the adapter helpers for tests
// that assert the same redacted canonical fingerprint the Hub validates.
func executionApprovalIDFingerprint(raw string) (string, error) {
	return protocol.RedactedJSONFingerprint([]byte(raw))
}
