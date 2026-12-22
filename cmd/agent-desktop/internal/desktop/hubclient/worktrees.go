package hubclient

import (
	"context"
	"errors"
	"strings"

	"connectrpc.com/connect"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

// Worktree is a device-local checkout registered with the Hub. The Hub stores
// only metadata; the local path is meaningful on the hosting device.
type Worktree struct {
	ID            string
	WorkspaceID   string
	DeviceID      string
	Name          string
	LocalPath     string
	BranchName    string
	BaseBranch    string
	BaseCommitSHA string
	IsMain        bool
	Status        string
}

// ListWorktrees returns active worktrees registered for workspaceID on one
// device. An empty deviceID asks the Hub for the authenticated device scope
// (desktop logs in as a device actor, so its own worktrees are returned).
func (c *Client) ListWorktrees(ctx context.Context, workspaceID, deviceID string) ([]Worktree, error) {
	if strings.TrimSpace(workspaceID) == "" {
		return nil, errors.New("hubclient: workspace id is required")
	}
	if err := c.ensureFresh(ctx, false); err != nil {
		return nil, err
	}
	req := &hubv1.ListWorktreesRequest{DeviceId: strings.TrimSpace(deviceID)}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.ListWorktreesResponse], error) {
		return c.hub.ListWorktrees(ctx, c.withWorkspace(c.withAuth(connect.NewRequest(req)), workspaceID))
	})
	if err != nil {
		return nil, err
	}
	out := make([]Worktree, 0, len(resp.GetWorktrees()))
	for _, wt := range resp.GetWorktrees() {
		if wt == nil {
			continue
		}
		out = append(out, Worktree{
			ID:            wt.GetId(),
			WorkspaceID:   wt.GetWorkspaceId(),
			DeviceID:      wt.GetDeviceId(),
			Name:          wt.GetName(),
			LocalPath:     wt.GetLocalPath(),
			BranchName:    wt.GetBranchName(),
			BaseBranch:    wt.GetBaseBranch(),
			BaseCommitSHA: wt.GetBaseCommitSha(),
			IsMain:        wt.GetIsMain(),
			Status:        wt.GetStatus(),
		})
	}
	return out, nil
}
