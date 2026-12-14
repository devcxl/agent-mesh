//go:build !agentmesh_restore_dev

package main

// worktreeRestoreService is intentionally an empty disabled placeholder in
// default production builds. The destructive restore state machine and HTTP
// handlers are compiled only with the agentmesh_restore_dev build tag.
type worktreeRestoreService struct{}

// SetRestoreService is a no-op in default builds: no destructive restore,
// completion, status, or recovery endpoint is ever registered on the local
// service. Direct requests therefore return 404 before authentication, JSON
// decoding, or any disk work.
func (s *localService) SetRestoreService(*worktreeRestoreService) {}
