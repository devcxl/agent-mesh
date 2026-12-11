package hubclient

import (
	"context"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

// Session browser filters accepted by the desktop UI. "all" means no status
// predicate; the rest map onto hub.v1.SessionStatus.
const (
	SessionFilterAll       = "all"
	SessionFilterActive    = "active"
	SessionFilterWaiting   = "waiting"
	SessionFilterQueued    = "queued"
	SessionFilterCompleted = "completed"
	SessionFilterFailed    = "failed"
)

// SessionSummary is the list projection of a session without message content.
type SessionSummary struct {
	ID                string
	WorkspaceID       string
	TaskID            string
	ParentSessionID   string
	DeviceID          string
	WorktreeID        string
	AgentID           string
	Title             string
	Status            string
	CreatedAt         time.Time
	UpdatedAt         time.Time
	SpentUSD          string
	MaxBudgetUSD      string
	ReservedBudgetUSD string
	MessageCount      int32
	CallChain         []string
}

// SessionFilter selects one page of a workspace's sessions.
type SessionFilter struct {
	// Status is one of the SessionFilter* constants; empty is treated as all.
	Status string
	TaskID string
	Limit  int32
	Offset int32
}

// SessionPage is one page of session summaries plus the unfiltered total.
type SessionPage struct {
	Sessions []SessionSummary
	Total    int64
}

// SessionStatusValue maps a filter name to the proto enum. It returns
// Unspecified for "all" and false for an unknown filter.
func SessionStatusValue(filter string) (hubv1.SessionStatus, bool) {
	switch strings.ToLower(strings.TrimSpace(filter)) {
	case "", SessionFilterAll:
		return hubv1.SessionStatus_SESSION_STATUS_UNSPECIFIED, true
	case SessionFilterActive:
		return hubv1.SessionStatus_SESSION_STATUS_ACTIVE, true
	case SessionFilterWaiting, "waiting_approval", "waiting-approval":
		return hubv1.SessionStatus_SESSION_STATUS_WAITING_APPROVAL, true
	case SessionFilterQueued:
		return hubv1.SessionStatus_SESSION_STATUS_QUEUED, true
	case SessionFilterCompleted:
		return hubv1.SessionStatus_SESSION_STATUS_COMPLETED, true
	case SessionFilterFailed:
		return hubv1.SessionStatus_SESSION_STATUS_FAILED, true
	default:
		return hubv1.SessionStatus_SESSION_STATUS_UNSPECIFIED, false
	}
}

// ListSessions returns one page of a workspace's sessions, newest first.
func (c *Client) ListSessions(ctx context.Context, workspaceID string, filter SessionFilter) (SessionPage, error) {
	if strings.TrimSpace(workspaceID) == "" {
		return SessionPage{}, errors.New("hubclient: workspace id is required")
	}
	status, ok := SessionStatusValue(filter.Status)
	if !ok {
		return SessionPage{}, errors.New("hubclient: invalid session status filter")
	}
	if filter.Limit < 0 {
		return SessionPage{}, errors.New("hubclient: session page limit must be non-negative")
	}
	if filter.Offset < 0 {
		return SessionPage{}, errors.New("hubclient: session page offset must be non-negative")
	}
	if err := c.ensureFresh(ctx, false); err != nil {
		return SessionPage{}, err
	}
	req := &hubv1.ListSessionsRequest{
		WorkspaceId: workspaceID,
		TaskId:      strings.TrimSpace(filter.TaskID),
		Status:      status,
		Limit:       filter.Limit,
		Offset:      filter.Offset,
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.ListSessionsResponse], error) {
		return c.hub.ListSessions(ctx, c.withAuth(connect.NewRequest(req)))
	})
	if err != nil {
		return SessionPage{}, err
	}
	page := SessionPage{Total: resp.GetTotalCount()}
	for _, summary := range resp.GetSessions() {
		page.Sessions = append(page.Sessions, sessionSummaryFromProto(summary))
	}
	return page, nil
}

func sessionSummaryFromProto(summary *hubv1.SessionSummary) SessionSummary {
	if summary == nil {
		return SessionSummary{}
	}
	out := SessionSummary{
		ID:                summary.GetId(),
		WorkspaceID:       summary.GetWorkspaceId(),
		TaskID:            summary.GetTaskId(),
		ParentSessionID:   summary.GetParentSessionId(),
		DeviceID:          summary.GetDeviceId(),
		WorktreeID:        summary.GetWorktreeId(),
		AgentID:           summary.GetAgentId(),
		Title:             summary.GetTitle(),
		Status:            strings.TrimPrefix(summary.GetStatus().String(), "SESSION_STATUS_"),
		SpentUSD:          summary.GetSpentUsd(),
		MaxBudgetUSD:      summary.GetMaxBudgetUsd(),
		ReservedBudgetUSD: summary.GetReservedBudgetUsd(),
		MessageCount:      summary.GetMessageCount(),
	}
	if summary.GetCreatedAt() != nil {
		out.CreatedAt = summary.GetCreatedAt().AsTime()
	}
	if summary.GetUpdatedAt() != nil {
		out.UpdatedAt = summary.GetUpdatedAt().AsTime()
	}
	out.CallChain = append([]string(nil), summary.GetCallChain()...)
	return out
}
