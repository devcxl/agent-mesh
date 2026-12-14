//go:build agentmesh_restore_dev

package main

import "github.com/devcxl/agent-mesh/internal/node/worktreerestore"

// SetRestoreService mounts the authenticated destructive restore endpoints on
// the local service. Only development/CI builds with agentmesh_restore_dev
// compile this boundary.
func (s *localService) SetRestoreService(rs *worktreeRestoreService) {
	if s == nil || s.mux == nil || rs == nil {
		return
	}
	worktreerestore.RegisterHandlers(s.mux, s.token, rs)
}
