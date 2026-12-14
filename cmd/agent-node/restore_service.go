//go:build agentmesh_restore_dev

package main

import "github.com/devcxl/agent-mesh/internal/node/worktreerestore"

// Aliases keep the cmd/agent-node wiring and tests on the shared durable
// restore service implementation.
type worktreeRestoreService = worktreerestore.Service
type worktreeRestoreConfig = worktreerestore.Config

func newWorktreeRestoreService(cfg worktreeRestoreConfig) *worktreeRestoreService {
	return worktreerestore.NewService(cfg)
}
