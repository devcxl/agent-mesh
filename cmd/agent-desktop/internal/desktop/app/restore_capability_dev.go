//go:build agentmesh_restore_dev

package app

import (
	"errors"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
)

// DestructiveRestoreEnabled reports that this development/CI build retains the
// destructive node worktree restore flow behind agentmesh_restore_dev.
func DestructiveRestoreEnabled() bool { return true }

func restoreFailureClearsDisk(err error) bool {
	return errors.Is(err, nodeclient.ErrStateDiverged)
}
