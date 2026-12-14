//go:build !agentmesh_restore_dev

package main

import (
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
)

// wireNodeRestore deliberately does nothing in production/default builds: the
// destructive node worktree restore client is never wired into the app.
func wireNodeRestore(*app.Options, *nodeclient.Client) {}
