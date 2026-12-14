//go:build !agentmesh_restore_dev

package app

import (
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
)

// DestructiveRestoreEnabled reports that production/default builds expose
// explicit conversation-only checkpoint restore only. No destructive worktree
// restore flow or node restore call is reachable.
func DestructiveRestoreEnabled() bool { return false }

func restoreFailureClearsDisk(error) bool { return false }

func restoreErrorText(err error) string {
	if err == nil {
		return ""
	}
	if restoreActiveEpochError(err) {
		return i18n.T("session.notice.restoreActiveEpoch")
	}
	return hubclient.DescribeError(err)
}
