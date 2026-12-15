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
	if !resp.Msg.GetFound() {
		return runtime.ExecutionRecord{}, false, nil
	}
	if resp.Msg.GetExecution() == nil {
		return runtime.ExecutionRecord{}, false, fmt.Errorf("agent-node: hub approval execution lookup returned found without an execution record; failed closed")
	}
	rec, err := j.validatedRecord(resp.Msg.GetExecution(), runtime.ExecutionClaim{ApprovalID: approvalID}, false)
	if err != nil {
		return runtime.ExecutionRecord{}, false, fmt.Errorf("agent-node: hub approval execution lookup identity rejected: %w", err)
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
	state := resp.Msg.GetState()
	if state == hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CONFLICT {
		msg := strings.TrimSpace(resp.Msg.GetReason())
		if msg == "" {
			msg = "approval execution claim conflicts with a persisted identity"
		}
		return runtime.ExecutionRecord{}, runtime.ClaimConflict, errors.New(msg)
	}
	if resp.Msg.GetExecution() == nil {
		return runtime.ExecutionRecord{}, 0, fmt.Errorf("agent-node: hub approval execution claim state %v returned no execution record; failed closed", state)
	}
	rec, recErr := j.validatedRecord(resp.Msg.GetExecution(), claim, true)
	if recErr != nil {
		return runtime.ExecutionRecord{}, 0, fmt.Errorf("agent-node: hub approval execution claim response rejected: %w", recErr)
	}
	switch state {
	case hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED,
		hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_IN_FLIGHT:
		if rec.Status != "claimed" {
			return runtime.ExecutionRecord{}, 0, fmt.Errorf("agent-node: hub approval execution claim state %v contradicts returned status %q; failed closed", state, rec.Status)
		}
		if state == hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_CREATED {
			return rec, runtime.ClaimCreated, nil
		}
		return rec, runtime.ClaimInFlight, nil
	case hubv1.ApprovalExecutionClaimState_APPROVAL_EXECUTION_CLAIM_STATE_COMPLETED:
		if rec.Status != "completed" || rec.Result == nil {
			return runtime.ExecutionRecord{}, 0, fmt.Errorf("agent-node: hub approval execution completed claim is missing a completed result/record; failed closed")
		}
		return rec, runtime.ClaimCompleted, nil
	default:
		return runtime.ExecutionRecord{}, 0, fmt.Errorf("agent-node: hub returned unknown approval execution claim state %v", state)
	}
}

func (j *hubExecutionJournal) CompleteExecution(ctx context.Context, approvalID string, result runtime.ToolResult) (runtime.ToolResult, error) {
	bounded := boundApprovalResultForHub(result)
	req := &hubv1.CompleteApprovalExecutionRequest{
		WorkspaceId:        j.workspaceID,
		SessionId:          j.sessionID,
		ApprovalId:         approvalID,
		FencingToken:       j.fencingToken(),
		ResultContent:      bounded.Content,
		ResultFullOutput:   bounded.FullOutput,
		ResultTruncated:    bounded.Truncated,
		ResultIsError:      bounded.IsError,
		ResultMetadataJson: bounded.MetadataJSON,
	}
	const maxCompleteAttempts = 3
	var (
		lastErr      error
		nonRetryable bool
	)
	for attempt := 0; attempt < maxCompleteAttempts; attempt++ {
		resp, err := j.client.CompleteApprovalExecution(ctx, connect.NewRequest(req))
		if err == nil {
			pb := resp.Msg.GetExecution()
			if pb == nil {
				return runtime.ToolResult{}, fmt.Errorf("agent-node: hub approval execution completion returned no execution record; failed closed")
			}
			rec, convErr := j.validatedRecord(pb, runtime.ExecutionClaim{ApprovalID: approvalID}, false)
			if convErr != nil {
				return runtime.ToolResult{}, fmt.Errorf("agent-node: hub approval execution completion identity rejected: %w", convErr)
			}
			if rec.Status != "completed" || rec.Result == nil {
				return runtime.ToolResult{}, fmt.Errorf("agent-node: hub approval execution completion returned status %q without a completed result; failed closed", rec.Status)
			}
			return *rec.Result, nil
		}
		lastErr = err
		if isDeterministicCompletionError(err) {
			nonRetryable = true
			break
		}
		if ctx.Err() != nil {
			break
		}
	}
	// The completion RPC may have committed on the Hub even though the response
	// was lost (or a rejected retry landed after an ambiguous prior commit).
	// Reconcile with a bounded authoritative read before reporting failure;
	// publish exactly the stored record, never a local copy.
	rec, found, lookupErr := j.LookupExecution(ctx, approvalID)
	if lookupErr == nil && found && rec.Status == "completed" && rec.Result != nil {
		return *rec.Result, nil
	}
	detail := ""
	if lookupErr != nil {
		detail = "; lookup failed: " + lookupErr.Error()
	} else if !found {
		detail = "; lookup found no durable claim"
	} else {
		detail = fmt.Sprintf("; lookup status %q has no completed result", rec.Status)
	}
	if nonRetryable {
		return runtime.ToolResult{}, fmt.Errorf(
			"agent-node: approval execution completion outcome is ambiguous and non-retryable (hub rejected the bounded result/identity or completion is unsupported)%s: %w; the tool already ran and its result could not be persisted; manual reconciliation required and the tool will not be retried",
			detail, lastErr)
	}
	return runtime.ToolResult{}, fmt.Errorf(
		"agent-node: approval execution completion outcome is ambiguous (completion and lookup unavailable)%s: %w; manual reconciliation required and the tool will not be retried",
		detail, lastErr)
}

func (j *hubExecutionJournal) validatedRecord(pb *hubv1.ApprovalExecution, want runtime.ExecutionClaim, requireFullIdentity bool) (runtime.ExecutionRecord, error) {
	rec, err := executionRecordFromProto(pb)
	if err != nil {
		return runtime.ExecutionRecord{}, err
	}
	if pb.GetWorkspaceId() != j.workspaceID {
		return runtime.ExecutionRecord{}, fmt.Errorf("workspace_id %q does not match expected %q", pb.GetWorkspaceId(), j.workspaceID)
	}
	if pb.GetSessionId() != j.sessionID {
		return runtime.ExecutionRecord{}, fmt.Errorf("session_id %q does not match expected %q", pb.GetSessionId(), j.sessionID)
	}
	if strings.TrimSpace(pb.GetApprovalId()) == "" || pb.GetApprovalId() != want.ApprovalID {
		return runtime.ExecutionRecord{}, fmt.Errorf("approval_id %q does not match expected %q", pb.GetApprovalId(), want.ApprovalID)
	}
	if requireFullIdentity {
		if pb.GetMessageBlockId() != want.BlockID {
			return runtime.ExecutionRecord{}, fmt.Errorf("message_block_id %q does not match expected %q", pb.GetMessageBlockId(), want.BlockID)
		}
		if pb.GetToolCallId() != want.ToolCallID {
			return runtime.ExecutionRecord{}, fmt.Errorf("tool_call_id %q does not match expected %q", pb.GetToolCallId(), want.ToolCallID)
		}
		if pb.GetToolName() != want.ToolName {
			return runtime.ExecutionRecord{}, fmt.Errorf("tool_name %q does not match expected %q", pb.GetToolName(), want.ToolName)
		}
		if pb.GetArgumentsFingerprint() != want.ArgumentsFingerprint {
			return runtime.ExecutionRecord{}, fmt.Errorf("arguments_fingerprint does not match expected identity")
		}
	} else {
		if want.BlockID != "" && pb.GetMessageBlockId() != want.BlockID {
			return runtime.ExecutionRecord{}, fmt.Errorf("message_block_id %q does not match expected %q", pb.GetMessageBlockId(), want.BlockID)
		}
		if want.ToolCallID != "" && pb.GetToolCallId() != want.ToolCallID {
			return runtime.ExecutionRecord{}, fmt.Errorf("tool_call_id %q does not match expected %q", pb.GetToolCallId(), want.ToolCallID)
		}
		if want.ToolName != "" && pb.GetToolName() != want.ToolName {
			return runtime.ExecutionRecord{}, fmt.Errorf("tool_name %q does not match expected %q", pb.GetToolName(), want.ToolName)
		}
		if want.ArgumentsFingerprint != "" && pb.GetArgumentsFingerprint() != want.ArgumentsFingerprint {
			return runtime.ExecutionRecord{}, fmt.Errorf("arguments_fingerprint does not match expected identity")
		}
	}
	if rec.Status == "" {
		return runtime.ExecutionRecord{}, fmt.Errorf("unknown approval execution status %v", pb.GetStatus())
	}
	if rec.Status == "completed" && rec.Result == nil {
		// A completed claim must carry a completed result record.
		out := &runtime.ToolResult{
			Content:    pb.GetResultContent(),
			FullOutput: pb.GetResultFullOutput(),
			Truncated:  pb.GetResultTruncated(),
			IsError:    pb.GetResultIsError(),
		}
		rec.Result = out
	}
	if rec.Status == "completed" && pb.GetCompletedAt() == nil {
		return runtime.ExecutionRecord{}, fmt.Errorf("completed claim is missing completed_at")
	}
	if rec.Status != "completed" && pb.GetCompletedAt() != nil {
		return runtime.ExecutionRecord{}, fmt.Errorf("non-completed claim carries completed_at")
	}
	return rec, nil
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
	case hubv1.ApprovalExecutionStatus_APPROVAL_EXECUTION_STATUS_AUTHORIZED:
		rec.Status = "authorized"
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
	if rec.Status == "completed" || rec.Status == "claimed" || rec.Status == "authorized" {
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
	}
	return rec, nil
}

// executionApprovalIDFingerprint is kept near the adapter helpers for tests
// that assert the same redacted canonical fingerprint the Hub validates.
func executionApprovalIDFingerprint(raw string) (string, error) {
	return protocol.RedactedJSONFingerprint([]byte(raw))
}
