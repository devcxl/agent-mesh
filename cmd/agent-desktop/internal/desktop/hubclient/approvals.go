package hubclient

import (
	"context"

	"connectrpc.com/connect"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

// ListPendingApprovals aggregates pending approvals. An empty workspaceID asks
// the Hub for all readable workspaces.
func (c *Client) ListPendingApprovals(ctx context.Context, workspaceID string) ([]Approval, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return nil, err
	}
	out := make([]Approval, 0)
	pageToken := ""
	for {
		req := &hubv1.ListPendingApprovalsRequest{PageSize: 100, PageToken: pageToken}
		if workspaceID != "" {
			ws := workspaceID
			req.WorkspaceId = &ws
		}
		resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.ListPendingApprovalsResponse], error) {
			return c.approvals.ListPendingApprovals(ctx, c.withAuth(connect.NewRequest(req)))
		})
		if err != nil {
			return nil, err
		}
		for _, a := range resp.GetApprovals() {
			out = append(out, approvalFromProto(a))
		}
		pageToken = resp.GetNextPageToken()
		if pageToken == "" {
			break
		}
	}
	return out, nil
}

func approvalFromProto(a *hubv1.ToolApproval) Approval {
	if a == nil {
		return Approval{}
	}
	out := Approval{
		ID:          a.GetId(),
		WorkspaceID: a.GetWorkspaceId(),
		SessionID:   a.GetSessionId(),
		ToolName:    a.GetToolName(),
		RiskReason:  a.GetRiskReason(),
		Status:      a.GetStatus().String(),
	}
	if a.GetCreatedAt() != nil {
		out.CreatedAt = a.GetCreatedAt().AsTime()
	}
	if a.GetExpiresAt() != nil {
		out.ExpiresAt = a.GetExpiresAt().AsTime()
	}
	return out
}
