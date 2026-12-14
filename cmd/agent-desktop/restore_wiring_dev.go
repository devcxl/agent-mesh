//go:build agentmesh_restore_dev

package main

import (
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/app"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
)

// wireNodeRestore wires the destructive node worktree restore client only in
// development/CI builds carrying agentmesh_restore_dev.
func wireNodeRestore(opts *app.Options, node *nodeclient.Client) {
	opts.NodeRestore = node
}
