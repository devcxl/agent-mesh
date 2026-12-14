//go:build !agentmesh_restore_dev

package app

import "github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"

// DestructiveRestoreEnabled reports that production/default builds expose
// explicit conversation-only checkpoint restore only. No destructive worktree
// restore flow, node restore call, or disk preflight is reachable.
func DestructiveRestoreEnabled() bool { return false }

func restoreFailureClearsDisk(error) bool { return false }

func restoreErrorText(err error) string {
	if err == nil {
		return ""
	}
	return hubclient.DescribeError(err)
}
