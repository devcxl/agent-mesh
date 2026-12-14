package hubclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

// Typed session stream events. The gateway publishes legacy snake_case deltas
// ({"type":"block_delta",…}) while the Connect stream and persisted snapshot
// use proto JSON; DecodeSessionDelta accepts both shapes and normalizes them
// into one union.
const (
	SessionEventSnapshot   = "snapshot"
	SessionEventBlockDelta = "block_delta"
	SessionEventStatus     = "status_changed"
	SessionEventApproval   = "approval_required"
	SessionEventReconnect  = "reconnect"
)

// SessionEvent is one decoded session stream event. Exactly one payload field
// is set according to Kind.
type SessionEvent struct {
	Kind      string
	EventID   string
	Snapshot  *SessionSnapshot
	Delta     *SessionBlockDelta
	Status    *SessionStatusEvent
	Approval  *ApprovalSignal
	Reconnect *ReconnectHint
}

// SessionEventHandlers receives typed session stream events. OnCursor is
// called with the Last-Event-ID cursor of every non-heartbeat event so callers
// can persist it and resume after a reconnect.
type SessionEventHandlers struct {
	OnEvent  func(SessionEvent)
	OnCursor func(lastEventID string)
	OnError  func(error)
}

// StreamSessionEvents is the typed form of StreamSession. It decodes every
// snapshot, block delta, status change, approval signal and reconnect hint
// into a SessionEvent and keeps the Last-Event-ID cursor on reconnects.
func (c *Client) StreamSessionEvents(ctx context.Context, sessionID, initialLastEventID string, cfg StreamConfig, h SessionEventHandlers) error {
	return c.StreamSession(ctx, sessionID, initialLastEventID, cfg, SessionHandlers{
		OnTyped:  h.OnEvent,
		OnCursor: h.OnCursor,
		OnError:  h.OnError,
	})
}

// DecodeSessionDelta decodes one SSE delta payload into a typed event. A
// payload it cannot classify is returned with Kind empty and no error: unknown
// deltas are forward compatible and the stream cursor still advances.
func DecodeSessionDelta(payload []byte) (SessionEvent, error) {
	return decodeSessionDeltaEvent(payload, "")
}

func decodeSessionDeltaEvent(payload []byte, eventID string) (SessionEvent, error) {
	ev := SessionEvent{EventID: eventID}
	var legacy struct {
		Type string `json:"type"`
	}
	legacyOK := json.Unmarshal(payload, &legacy) == nil && strings.TrimSpace(legacy.Type) != ""
	if legacyOK {
		switch normalizeSessionKind(legacy.Type) {
		case SessionEventBlockDelta:
			var d SessionBlockDelta
			if err := json.Unmarshal(payload, &d); err != nil {
				return ev, fmt.Errorf("hubclient: decode block delta: %w", err)
			}
			d.BlockType = NormalizeBlockType(d.BlockType)
			ev.Kind = SessionEventBlockDelta
			ev.Delta = &d
			return ev, nil
		case SessionEventStatus:
			var s SessionStatusEvent
			if err := json.Unmarshal(payload, &s); err != nil {
				return ev, fmt.Errorf("hubclient: decode status event: %w", err)
			}
			ev.Kind = SessionEventStatus
			ev.Status = &s
			return ev, nil
		case SessionEventApproval:
			var a ApprovalSignal
			if err := json.Unmarshal(payload, &a); err != nil {
				return ev, fmt.Errorf("hubclient: decode approval signal: %w", err)
			}
			ev.Kind = SessionEventApproval
			ev.Approval = &a
			return ev, nil
		case SessionEventReconnect:
			var r ReconnectHint
			if err := json.Unmarshal(payload, &r); err != nil {
				return ev, fmt.Errorf("hubclient: decode reconnect hint: %w", err)
			}
			ev.Kind = SessionEventReconnect
			ev.Reconnect = &r
			return ev, nil
		case SessionEventSnapshot:
			var snap SessionSnapshot
			if err := decodeSnapshotInto(payload, &snap); err != nil {
				return ev, err
			}
			ev.Kind = SessionEventSnapshot
			ev.Snapshot = &snap
			return ev, nil
		}
	}

	// Proto JSON SubscribeSessionStreamResponse (camelCase or snake_case
	// field names, with the payload in a oneof).
	var resp hubv1.SubscribeSessionStreamResponse
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(payload, &resp); err == nil {
		if ev.EventID == "" {
			ev.EventID = resp.GetEventId()
		}
		switch p := resp.Payload.(type) {
		case *hubv1.SubscribeSessionStreamResponse_Snapshot:
			snap := sessionSnapshotFromProto(p.Snapshot)
			ev.Kind = SessionEventSnapshot
			ev.Snapshot = &snap
			return ev, nil
		case *hubv1.SubscribeSessionStreamResponse_BlockDelta:
			d := sessionBlockDeltaFromProto(p.BlockDelta)
			ev.Kind = SessionEventBlockDelta
			ev.Delta = &d
			return ev, nil
		case *hubv1.SubscribeSessionStreamResponse_StatusChanged:
			s := sessionStatusFromProto(p.StatusChanged)
			ev.Kind = SessionEventStatus
			ev.Status = &s
			return ev, nil
		case *hubv1.SubscribeSessionStreamResponse_ApprovalRequired:
			a := ApprovalSignal{Type: SessionEventApproval, ApprovalBatchID: p.ApprovalRequired.GetApprovalBatchId(), Count: len(p.ApprovalRequired.GetApprovals())}
			ev.Kind = SessionEventApproval
			ev.Approval = &a
			return ev, nil
		case *hubv1.SubscribeSessionStreamResponse_ReconnectHint:
			r := ReconnectHint{Type: SessionEventReconnect, Reason: p.ReconnectHint.GetReason(), RetryAfterMS: int(p.ReconnectHint.GetRetryAfterMs())}
			ev.Kind = SessionEventReconnect
			ev.Reconnect = &r
			return ev, nil
		}
	}

	// A bare proto JSON BlockDeltaEvent or SessionStatusEvent is accepted for
	// older gateways that forward the payload without the response wrapper.
	var block hubv1.BlockDeltaEvent
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(payload, &block); err == nil && block.GetMessageId() != "" {
		d := sessionBlockDeltaFromProto(&block)
		ev.Kind = SessionEventBlockDelta
		ev.Delta = &d
		return ev, nil
	}
	var status hubv1.SessionStatusEvent
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(payload, &status); err == nil &&
		(status.GetPreviousStatus() != hubv1.SessionStatus_SESSION_STATUS_UNSPECIFIED ||
			status.GetNewStatus() != hubv1.SessionStatus_SESSION_STATUS_UNSPECIFIED) {
		s := sessionStatusFromProto(&status)
		ev.Kind = SessionEventStatus
		ev.Status = &s
		return ev, nil
	}
	return ev, nil
}

func normalizeSessionKind(kind string) string {
	k := strings.ToLower(strings.TrimSpace(kind))
	k = strings.ReplaceAll(k, "_", ".")
	switch k {
	case "block.delta", "blockdelta":
		return SessionEventBlockDelta
	case "status.changed", "statuschanged", "status":
		return SessionEventStatus
	case "approval.required", "approvalrequired":
		return SessionEventApproval
	case "reconnect.hint", "reconnecthint", "reconnect":
		return SessionEventReconnect
	case "snapshot":
		return SessionEventSnapshot
	default:
		return k
	}
}

// NormalizeBlockType maps "BLOCK_TYPE_TOOL_USE" and "tool_use" to "tool_use".
func NormalizeBlockType(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "BLOCK_TYPE_")
	return strings.ToLower(s)
}

func sessionBlockDeltaFromProto(d *hubv1.BlockDeltaEvent) SessionBlockDelta {
	if d == nil {
		return SessionBlockDelta{}
	}
	return SessionBlockDelta{
		Type:       SessionEventBlockDelta,
		MessageID:  d.GetMessageId(),
		SeqIndex:   d.GetSeqIndex(),
		BlockType:  NormalizeBlockType(d.GetBlockType().String()),
		Delta:      d.GetContentDelta(),
		Payload:    d.GetPayloadJson(),
		ToolCallID: d.GetToolCallId(),
		IsFinal:    d.GetIsFinal(),
		Role:       d.GetRole().String(),
	}
}

func sessionStatusFromProto(s *hubv1.SessionStatusEvent) SessionStatusEvent {
	if s == nil {
		return SessionStatusEvent{}
	}
	return SessionStatusEvent{
		Type:           SessionEventStatus,
		PreviousStatus: s.GetPreviousStatus().String(),
		NewStatus:      s.GetNewStatus().String(),
		Reason:         s.GetReason(),
		HeadMessageID:  s.GetHeadMessageId(),
	}
}

func sessionSnapshotFromProto(pb *hubv1.SessionSnapshot) SessionSnapshot {
	snap := SessionSnapshot{
		SessionID:         pb.GetSessionId(),
		WorkspaceID:       pb.GetWorkspaceId(),
		Status:            pb.GetStatus().String(),
		HeadMessage:       pb.GetHeadMessageId(),
		Summary:           pb.GetSummary(),
		CompactedUpToID:   pb.GetCompactedUpToMessageId(),
		MaxBudgetUSD:      pb.GetMaxBudgetUsd(),
		SpentUSD:          pb.GetSpentUsd(),
		ReservedBudgetUSD: pb.GetReservedBudgetUsd(),
	}
	for _, msg := range pb.GetMessages() {
		sm := SessionMessage{
			ID:       msg.GetId(),
			ParentID: msg.GetParentId(),
			DeviceID: msg.GetDeviceId(),
			ModelID:  msg.GetModelId(),
			Role:     msg.GetRole().String(),
			Status:   msg.GetStatus().String(),
			CostUSD:  msg.GetCostUsd(),
		}
		for _, block := range msg.GetBlocks() {
			sm.Blocks = append(sm.Blocks, SessionBlock{
				ID:           block.GetId(),
				SeqIndex:     block.GetSeqIndex(),
				BlockType:    NormalizeBlockType(block.GetBlockType().String()),
				Content:      block.GetContent(),
				PayloadJSON:  block.GetPayloadJson(),
				ToolID:       block.GetToolId(),
				ToolCallID:   block.GetToolCallId(),
				AttachmentID: block.GetAttachmentId(),
			})
		}
		snap.Messages = append(snap.Messages, sm)
	}
	return snap
}

func decodeSnapshotInto(payload []byte, out *SessionSnapshot) error {
	var pb hubv1.SessionSnapshot
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(payload, &pb); err != nil {
		return fmt.Errorf("hubclient: decode session snapshot: %w", err)
	}
	*out = sessionSnapshotFromProto(&pb)
	return nil
}

// Approval decisions accepted by ResolveApproval, in both the proto enum and
// the short UI spelling.
const (
	DecisionApproved         = "approved"
	DecisionModifiedApproved = "modified_approved"
	DecisionRejected         = "rejected"
)

// ErrInvalidDecision reports an approval decision the Hub does not understand.
var ErrInvalidDecision = errors.New("hubclient: invalid approval decision")

// ApprovalDecision parses a UI/proto decision spelling into the proto enum.
func ApprovalDecision(s string) (hubv1.ApprovalDecision, error) {
	switch strings.ToLower(strings.TrimSpace(strings.TrimPrefix(s, "APPROVAL_DECISION_"))) {
	case "approved", "approve":
		return hubv1.ApprovalDecision_APPROVAL_DECISION_APPROVED, nil
	case "modified_approved", "modified-approved", "modified", "modify":
		return hubv1.ApprovalDecision_APPROVAL_DECISION_MODIFIED_APPROVED, nil
	case "rejected", "reject":
		return hubv1.ApprovalDecision_APPROVAL_DECISION_REJECTED, nil
	default:
		return hubv1.ApprovalDecision_APPROVAL_DECISION_UNSPECIFIED, fmt.Errorf("%w: %q", ErrInvalidDecision, s)
	}
}

// ResolveApprovalResult is the outcome of ResolveApproval. WonCAS is false
// when another client resolved the approval first; RemainingPendingInBatch and
// BatchWoken describe the batch wake that the Hub performed.
type ResolveApprovalResult struct {
	Approval                Approval
	WonCAS                  bool
	RemainingPendingInBatch int
	BatchWoken              bool
}

// ResolveApproval approves, modifies-and-approves, or rejects one pending
// approval. decisionNote is the human explanation, mandatory for a rejection
// on the UI side and recorded by the Hub. idempotencyKey makes the call safe
// to retry after a timeout.
func (c *Client) ResolveApproval(ctx context.Context, workspaceID, approvalID, decision, modifiedArgumentsJSON, decisionNote, idempotencyKey string) (ResolveApprovalResult, error) {
	if strings.TrimSpace(workspaceID) == "" || strings.TrimSpace(approvalID) == "" {
		return ResolveApprovalResult{}, errors.New("hubclient: workspace and approval ids are required")
	}
	mapped, err := ApprovalDecision(decision)
	if err != nil {
		return ResolveApprovalResult{}, err
	}
	req := &hubv1.ResolveApprovalRequest{
		WorkspaceId:           workspaceID,
		ApprovalId:            approvalID,
		Decision:              mapped,
		ModifiedArgumentsJson: strings.TrimSpace(modifiedArgumentsJSON),
		DecisionNote:          strings.TrimSpace(decisionNote),
		IdempotencyKey:        idempotencyKey,
	}
	if err := c.ensureFresh(ctx, false); err != nil {
		return ResolveApprovalResult{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.ResolveApprovalResponse], error) {
		return c.approvals.ResolveApproval(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return ResolveApprovalResult{}, err
	}
	return ResolveApprovalResult{
		Approval:                approvalFromProto(resp.GetApproval()),
		WonCAS:                  resp.GetWonCas(),
		RemainingPendingInBatch: int(resp.GetRemainingPendingInBatch()),
		BatchWoken:              resp.GetBatchWoken(),
	}, nil
}

// Checkpoint is one restorable code + conversation branch checkpoint.
type Checkpoint struct {
	ID                             string
	WorkspaceID                    string
	SessionID                      string
	MessageID                      string
	WorktreeID                     string
	ParentCheckpointID             string
	Label                          string
	GitHeadSHA                     string
	GitTreeSHA                     string
	GitRefName                     string
	GitBranchName                  string
	GitHeadDetached                bool
	GitStageTreeSHA                string
	DiffAttachmentID               string
	IsSafetySnapshot               bool
	SessionSummarySnapshot         string
	CompactedUpToMessageIDSnapshot string
	CreatedAt                      time.Time
}

// ListCheckpointsResult is one page of checkpoints plus the cursor for the
// next (older) page. NextPageToken is empty on the last page.
type ListCheckpointsResult struct {
	Checkpoints   []Checkpoint
	NextPageToken string
}

// CreateCheckpointInput carries the minimal fields a manual desktop checkpoint
// captures: the session's head message, its worktree identity and a label.
type CreateCheckpointInput struct {
	WorkspaceID      string
	SessionID        string
	MessageID        string
	WorktreeID       string
	Label            string
	GitHeadSHA       string
	GitTreeSHA       string
	GitBranchName    string
	GitHeadDetached  bool
	GitStageTreeSHA  string
	IsSafetySnapshot bool
	AgentStateJSON   string
	IdempotencyKey   string
}

// CreateCheckpoint snapshots a conversation branch. It does not touch worktree
// files; worktree restore remains a separate, unwired concern.
func (c *Client) CreateCheckpoint(ctx context.Context, in CreateCheckpointInput) (Checkpoint, error) {
	if strings.TrimSpace(in.WorkspaceID) == "" || strings.TrimSpace(in.SessionID) == "" || strings.TrimSpace(in.MessageID) == "" {
		return Checkpoint{}, errors.New("hubclient: workspace, session and message ids are required")
	}
	if err := c.ensureFresh(ctx, false); err != nil {
		return Checkpoint{}, err
	}
	req := &hubv1.CreateCheckpointRequest{
		WorkspaceId:      in.WorkspaceID,
		SessionId:        in.SessionID,
		MessageId:        in.MessageID,
		WorktreeId:       strings.TrimSpace(in.WorktreeID),
		Label:            strings.TrimSpace(in.Label),
		GitHeadSha:       strings.TrimSpace(in.GitHeadSHA),
		GitTreeSha:       strings.TrimSpace(in.GitTreeSHA),
		GitBranchName:    strings.TrimSpace(in.GitBranchName),
		GitHeadDetached:  in.GitHeadDetached,
		GitStageTreeSha:  strings.TrimSpace(in.GitStageTreeSHA),
		IsSafetySnapshot: in.IsSafetySnapshot,
		AgentStateJson:   strings.TrimSpace(in.AgentStateJSON),
		IdempotencyKey:   in.IdempotencyKey,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.CreateCheckpointResponse], error) {
		return c.checkpoint.CreateCheckpoint(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return Checkpoint{}, err
	}
	return checkpointFromProto(resp.GetCheckpoint()), nil
}

// RestoreCheckpointResult is the outcome of RestoreCheckpoint.
type RestoreCheckpointResult struct {
	Checkpoint              Checkpoint
	NewHeadMessageID        string
	RestoredSummary         string
	RestoredCompactedUpToID string
	SummaryRestored         bool
}

// RestorePreflightResult is the non-mutating Hub verdict for one restore.
type RestorePreflightResult struct {
	Checkpoint           Checkpoint
	CurrentHeadMessageID string
	SessionStatus        string
	WorktreeID           string
}

// PreflightRestoreCheckpoint asks the Hub to validate authorization, session
// state, checkpoint identity and fencing without mutating anything.
func (c *Client) PreflightRestoreCheckpoint(ctx context.Context, workspaceID, sessionID, checkpointID, worktreeID string, fencingToken int64) (RestorePreflightResult, error) {
	if strings.TrimSpace(workspaceID) == "" || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(checkpointID) == "" {
		return RestorePreflightResult{}, errors.New("hubclient: workspace, session and checkpoint ids are required")
	}
	if err := c.ensureFresh(ctx, false); err != nil {
		return RestorePreflightResult{}, err
	}
	req := &hubv1.PreflightRestoreCheckpointRequest{
		WorkspaceId:  workspaceID,
		SessionId:    sessionID,
		CheckpointId: checkpointID,
		WorktreeId:   strings.TrimSpace(worktreeID),
		FencingToken: fencingToken,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.PreflightRestoreCheckpointResponse], error) {
		return c.checkpoint.PreflightRestoreCheckpoint(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return RestorePreflightResult{}, err
	}
	return RestorePreflightResult{
		Checkpoint:           checkpointFromProto(resp.GetCheckpoint()),
		CurrentHeadMessageID: resp.GetCurrentHeadMessageId(),
		SessionStatus:        resp.GetSessionStatus(),
		WorktreeID:           resp.GetWorktreeId(),
	}, nil
}

// ListCheckpoints returns one page of a session's checkpoints, newest first.
// worktreeID and pageToken may be empty; includeSafety controls whether safety
// snapshots are returned. pageSize <= 0 lets the Hub pick its default.
func (c *Client) ListCheckpoints(ctx context.Context, workspaceID, sessionID, worktreeID string, includeSafety bool, pageSize int32, pageToken string) (ListCheckpointsResult, error) {
	if strings.TrimSpace(workspaceID) == "" || strings.TrimSpace(sessionID) == "" {
		return ListCheckpointsResult{}, errors.New("hubclient: workspace and session ids are required")
	}
	if err := c.ensureFresh(ctx, false); err != nil {
		return ListCheckpointsResult{}, err
	}
	req := &hubv1.ListCheckpointsRequest{
		WorkspaceId:            workspaceID,
		SessionId:              sessionID,
		WorktreeId:             strings.TrimSpace(worktreeID),
		PageSize:               pageSize,
		PageToken:              pageToken,
		IncludeSafetySnapshots: includeSafety,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.ListCheckpointsResponse], error) {
		return c.checkpoint.ListCheckpoints(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return ListCheckpointsResult{}, err
	}
	out := ListCheckpointsResult{NextPageToken: resp.GetNextPageToken()}
	for _, cp := range resp.GetCheckpoints() {
		out.Checkpoints = append(out.Checkpoints, checkpointFromProto(cp))
	}
	return out, nil
}

// RestoreCheckpoint restores a session to checkpointID. fencingToken is the
// execution fence the caller believes is current; zero skips the CAS check.
// createSafetySnapshot makes the Hub snapshot the pre-restore head first.
func (c *Client) RestoreCheckpoint(ctx context.Context, workspaceID, sessionID, checkpointID string, fencingToken int64, createSafetySnapshot bool, idempotencyKey string) (RestoreCheckpointResult, error) {
	if strings.TrimSpace(workspaceID) == "" || strings.TrimSpace(sessionID) == "" || strings.TrimSpace(checkpointID) == "" {
		return RestoreCheckpointResult{}, errors.New("hubclient: workspace, session and checkpoint ids are required")
	}
	if err := c.ensureFresh(ctx, false); err != nil {
		return RestoreCheckpointResult{}, err
	}
	req := &hubv1.RestoreCheckpointRequest{
		WorkspaceId:          workspaceID,
		SessionId:            sessionID,
		CheckpointId:         checkpointID,
		FencingToken:         fencingToken,
		IdempotencyKey:       idempotencyKey,
		CreateSafetySnapshot: createSafetySnapshot,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.RestoreCheckpointResponse], error) {
		return c.checkpoint.RestoreCheckpoint(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return RestoreCheckpointResult{}, err
	}
	return RestoreCheckpointResult{
		Checkpoint:              checkpointFromProto(resp.GetRestoredCheckpoint()),
		NewHeadMessageID:        resp.GetNewHeadMessageId(),
		RestoredSummary:         resp.GetRestoredSummary(),
		RestoredCompactedUpToID: resp.GetRestoredCompactedUpToMessageId(),
		SummaryRestored:         resp.GetSummaryRestored(),
	}, nil
}

func checkpointFromProto(cp *hubv1.Checkpoint) Checkpoint {
	if cp == nil {
		return Checkpoint{}
	}
	out := Checkpoint{
		ID:                             cp.GetId(),
		WorkspaceID:                    cp.GetWorkspaceId(),
		SessionID:                      cp.GetSessionId(),
		MessageID:                      cp.GetMessageId(),
		WorktreeID:                     cp.GetWorktreeId(),
		ParentCheckpointID:             cp.GetParentCheckpointId(),
		Label:                          cp.GetLabel(),
		GitHeadSHA:                     cp.GetGitHeadSha(),
		GitTreeSHA:                     cp.GetGitTreeSha(),
		GitRefName:                     cp.GetGitRefName(),
		GitBranchName:                  cp.GetGitBranchName(),
		GitHeadDetached:                cp.GetGitHeadDetached(),
		GitStageTreeSHA:                cp.GetGitStageTreeSha(),
		DiffAttachmentID:               cp.GetDiffAttachmentId(),
		IsSafetySnapshot:               cp.GetIsSafetySnapshot(),
		SessionSummarySnapshot:         cp.GetSessionSummarySnapshot(),
		CompactedUpToMessageIDSnapshot: cp.GetCompactedUpToMessageIdSnapshot(),
	}
	if cp.GetCreatedAt() != nil {
		out.CreatedAt = cp.GetCreatedAt().AsTime()
	}
	return out
}
