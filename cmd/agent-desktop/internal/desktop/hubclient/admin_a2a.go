package hubclient

import (
	"context"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"

	a2av1 "github.com/devcxl/agent-mesh/gen/proto/a2a/v1"
)

// Delegation status filter values (the UI's "all" maps to no filter).
const (
	DelegationStatusAll        = "all"
	DelegationStatusPending    = "pending"
	DelegationStatusDispatched = "dispatched"
	DelegationStatusRunning    = "running"
	DelegationStatusWaiting    = "waiting_approval"
	DelegationStatusCompleted  = "completed"
	DelegationStatusFailed     = "failed"
	DelegationStatusTimedOut   = "timed_out"
	DelegationStatusCancelled  = "cancelled"
)

// Delegation is the read-only monitor projection of one agent_delegations row.
// It never carries ticket material (JWT, jti, expiry) or payload columns.
type Delegation struct {
	ID                string
	WorkspaceID       string
	ParentSessionID   string
	ChildSessionID    string
	SourceAgentID     string
	SourceDeviceID    string
	TargetAgentID     string
	TargetDeviceID    string
	CollaborationMode string
	DelegationDepth   int32
	CallChain         []string
	Status            string
	BudgetLimitUSD    string
	SpentUSD          string
	ReservedBudgetUSD string
	GitSyncRef        string
	GitPatchID        string
	ReturnArtifactID  string
	DispatchedAt      time.Time
	CompletedAt       time.Time
	DeadlineAt        time.Time
	CreatedAt         time.Time
	MergeStatus       string
}

// DelegationAttachment is return-artifact metadata only: no bytes or storage
// coordinates.
type DelegationAttachment struct {
	AttachmentID string
	Kind         string
	Filename     string
	MimeType     string
	SizeBytes    int64
	SHA256       string
}

// DelegationTimelineEntry is one lifecycle timestamp from the Hub.
type DelegationTimelineEntry struct {
	Event string
	At    time.Time
}

// DelegationDetail is one delegation plus its return artifact and timeline.
type DelegationDetail struct {
	Delegation     Delegation
	ReturnArtifact *DelegationAttachment
	Timeline       []DelegationTimelineEntry
}

// DelegationPage is one page of ListDelegations.
type DelegationPage struct {
	Delegations []Delegation
	Total       int64
}

// ListDelegationsInput filters the A2A monitor list.
type ListDelegationsInput struct {
	WorkspaceID     string
	Statuses        []string
	ParentSessionID string
	TargetAgentID   string
	TargetDeviceID  string
	From            time.Time
	To              time.Time
	Limit           int32
	Offset          int32
}

// ListDelegations pages workspace delegations. The Hub requires membership and
// applies RLS; the desktop never mutates a delegation.
func (c *Client) ListDelegations(ctx context.Context, in ListDelegationsInput) (DelegationPage, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return DelegationPage{}, err
	}
	statuses, err := delegationStatusEnums(in.Statuses)
	if err != nil {
		return DelegationPage{}, err
	}
	req := &a2av1.ListDelegationsRequest{
		WorkspaceId:     strings.TrimSpace(in.WorkspaceID),
		Status:          statuses,
		From:            optionalTimestamp(in.From),
		To:              optionalTimestamp(in.To),
		Limit:           in.Limit,
		Offset:          in.Offset,
		ParentSessionId: strPtr(in.ParentSessionID),
		TargetAgentId:   strPtr(in.TargetAgentID),
		TargetDeviceId:  strPtr(in.TargetDeviceID),
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[a2av1.ListDelegationsResponse], error) {
		return c.a2a.ListDelegations(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return DelegationPage{}, mapAdminError(err)
	}
	page := DelegationPage{Total: resp.GetTotalCount()}
	for _, delegation := range resp.GetDelegations() {
		page.Delegations = append(page.Delegations, delegationFromProto(delegation))
	}
	return page, nil
}

// GetDelegation reads one delegation with return-artifact metadata and the
// lifecycle timeline. Cross-workspace and unknown ids surface as NotFound.
func (c *Client) GetDelegation(ctx context.Context, workspaceID, delegationID string) (DelegationDetail, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return DelegationDetail{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[a2av1.GetDelegationResponse], error) {
		return c.a2a.GetDelegation(ctx, c.withAuth(connect.NewRequest(&a2av1.GetDelegationRequest{
			WorkspaceId:  strings.TrimSpace(workspaceID),
			DelegationId: strings.TrimSpace(delegationID),
		})))
	})
	if err != nil {
		return DelegationDetail{}, mapAdminError(err)
	}
	detail := resp.GetDetail()
	out := DelegationDetail{Delegation: delegationFromProto(detail.GetDelegation())}
	if artifact := detail.GetReturnArtifact(); artifact != nil && artifact.GetAttachmentId() != "" {
		out.ReturnArtifact = &DelegationAttachment{
			AttachmentID: artifact.GetAttachmentId(),
			Kind:         normalizeEnum(artifact.GetKind().String(), "GIT_ARTIFACT_KIND_"),
			Filename:     artifact.GetFilename(),
			MimeType:     artifact.GetMimeType(),
			SizeBytes:    artifact.GetSizeBytes(),
			SHA256:       artifact.GetSha256(),
		}
	}
	for _, entry := range detail.GetTimeline() {
		out.Timeline = append(out.Timeline, DelegationTimelineEntry{
			Event: entry.GetEvent(),
			At:    timestampTime(entry.GetAt()),
		})
	}
	return out, nil
}

func delegationFromProto(delegation *a2av1.DelegationSummary) Delegation {
	if delegation == nil {
		return Delegation{}
	}
	return Delegation{
		ID:                delegation.GetId(),
		WorkspaceID:       delegation.GetWorkspaceId(),
		ParentSessionID:   delegation.GetParentSessionId(),
		ChildSessionID:    delegation.GetChildSessionId(),
		SourceAgentID:     delegation.GetSourceAgentId(),
		SourceDeviceID:    delegation.GetSourceDeviceId(),
		TargetAgentID:     delegation.GetTargetAgentId(),
		TargetDeviceID:    delegation.GetTargetDeviceId(),
		CollaborationMode: normalizeEnum(delegation.GetCollaborationMode().String(), "COLLABORATION_MODE_"),
		DelegationDepth:   delegation.GetDelegationDepth(),
		CallChain:         append([]string(nil), delegation.GetCallChain()...),
		Status:            normalizeEnum(delegation.GetStatus().String(), "DELEGATION_STATUS_"),
		BudgetLimitUSD:    delegation.GetBudgetLimitUsd(),
		SpentUSD:          delegation.GetSpentUsd(),
		ReservedBudgetUSD: delegation.GetReservedBudgetUsd(),
		GitSyncRef:        delegation.GetGitSyncRef(),
		GitPatchID:        delegation.GetGitPatchAttachmentId(),
		ReturnArtifactID:  delegation.GetReturnArtifactId(),
		DispatchedAt:      timestampTime(delegation.GetDispatchedAt()),
		CompletedAt:       timestampTime(delegation.GetCompletedAt()),
		DeadlineAt:        timestampTime(delegation.GetDeadlineAt()),
		CreatedAt:         timestampTime(delegation.GetCreatedAt()),
		MergeStatus:       normalizeEnum(delegation.GetMergeStatus().String(), "MERGE_STATUS_"),
	}
}

func delegationStatusEnums(statuses []string) ([]a2av1.DelegationStatus, error) {
	out := make([]a2av1.DelegationStatus, 0, len(statuses))
	for _, status := range statuses {
		value, err := delegationStatusEnum(status)
		if err != nil {
			return nil, err
		}
		if value != a2av1.DelegationStatus_DELEGATION_STATUS_UNSPECIFIED {
			out = append(out, value)
		}
	}
	return out, nil
}

func delegationStatusEnum(status string) (a2av1.DelegationStatus, error) {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", DelegationStatusAll:
		return a2av1.DelegationStatus_DELEGATION_STATUS_UNSPECIFIED, nil
	case DelegationStatusPending:
		return a2av1.DelegationStatus_DELEGATION_STATUS_PENDING, nil
	case DelegationStatusDispatched:
		return a2av1.DelegationStatus_DELEGATION_STATUS_DISPATCHED, nil
	case DelegationStatusRunning:
		return a2av1.DelegationStatus_DELEGATION_STATUS_RUNNING, nil
	case DelegationStatusWaiting:
		return a2av1.DelegationStatus_DELEGATION_STATUS_WAITING_APPROVAL, nil
	case DelegationStatusCompleted:
		return a2av1.DelegationStatus_DELEGATION_STATUS_COMPLETED, nil
	case DelegationStatusFailed:
		return a2av1.DelegationStatus_DELEGATION_STATUS_FAILED, nil
	case DelegationStatusTimedOut:
		return a2av1.DelegationStatus_DELEGATION_STATUS_TIMED_OUT, nil
	case DelegationStatusCancelled:
		return a2av1.DelegationStatus_DELEGATION_STATUS_CANCELLED, nil
	default:
		return a2av1.DelegationStatus_DELEGATION_STATUS_UNSPECIFIED, fmt.Errorf("hubclient: unsupported delegation status %q", status)
	}
}

// strPtr returns nil for an empty filter so the Hub treats it as "unset".
func strPtr(raw string) *string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}
