//go:build agentmesh_restore_dev

package app

import (
	"context"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

func (a *App) restoreCheckpointWithKey(dialog RestoreDialog, existingKey string) {
	a.mu.Lock()
	workspaceID := a.state.CurrentWorkspace
	sessionID := a.state.Session.SessionID
	sessionWorktreeID := a.state.Session.WorktreeID
	fencing := dialog.FencingToken
	if fencing == 0 {
		fencing = a.state.Node.FencingToken
	}
	api := a.checkpoints
	nodeRestore := a.nodeRestore
	offline := a.state.Offline
	sessionTerminal := terminalStatusName(a.state.SessionStatusName())
	workspaceEpoch := a.workspaceEpoch
	viewEpoch := a.sessionEpoch
	a.mu.Unlock()

	if api == nil {
		a.update(func(s *State) { s.Session.Err = i18n.T("session.notice.checkpointService") })
		return
	}
	if offline {
		a.update(func(s *State) { s.Session.Err = i18n.T("session.notice.offlineRestore") })
		return
	}
	if sessionID == "" {
		a.update(func(s *State) { s.Session.Err = i18n.T("session.notice.noSession") })
		return
	}
	key := strings.TrimSpace(existingKey)
	if key == "" {
		key = newIdempotencyKey()
	}
	dialog.FencingToken = fencing
	scope := restoreScope{
		key:            key,
		workspaceID:    workspaceID,
		sessionID:      sessionID,
		worktreeID:     strings.TrimSpace(sessionWorktreeID),
		workspaceEpoch: workspaceEpoch,
		viewEpoch:      viewEpoch,
	}

	a.mu.Lock()
	if owner := a.restoreLockOwnerLocked(sessionID, scope.worktreeID); owner != "" && owner != key {
		a.state.Session.Err = i18n.T("session.notice.restoreInProgress")
		a.state.UpdatedAt = a.now()
		a.mu.Unlock()
		a.publish()
		return
	}
	if !a.reserveRestoreLockLocked(key, sessionID, scope.worktreeID) {
		a.state.Session.Err = i18n.T("session.notice.restoreInProgress")
		a.state.UpdatedAt = a.now()
		a.mu.Unlock()
		a.publish()
		return
	}
	state := a.currentCheckpointRestoreLocked(sessionID)
	// A new restore supersedes any marker from a previous one, so restoring
	// the same head twice still reloads.
	state.pending = true
	state.pendingKey = key
	state.head = ""
	state.eventID = ""
	if a.restoreStatuses == nil {
		a.restoreStatuses = map[string]*CheckpointRestoreStatus{}
	}
	st := &CheckpointRestoreStatus{
		CheckpointID:   dialog.CheckpointID,
		WorktreeID:     strings.TrimSpace(dialog.Selected.WorktreeID),
		IdempotencyKey: key,
		Stage:          worktreerestore.StagePending,
		InProgress:     true,
		Selected:       dialog.Selected,
		FencingToken:   fencing,
		SafetySnapshot: dialog.SafetySnapshot,
	}
	a.restoreStatuses[sessionID] = st
	if a.state.Session.SessionID == sessionID && a.state.CurrentWorkspace == workspaceID && a.workspaceEpoch == workspaceEpoch {
		cp := *st
		a.state.Session.RestoreStatus = &cp
		a.state.Session.Err = ""
		a.state.Banner = ""
	}
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()

	go func() {
		ctx, cancel := a.actionContext(2 * time.Minute)
		defer cancel()
		defer a.clearRestorePending(sessionID, key)
		defer func() { a.releaseTerminalRestoreLocks(scope, key) }()

		selected := dialog.Selected
		found := selected.GitTreeSHA != "" || selected.GitHeadSHA != "" ||
			selected.GitBranchName != "" || selected.WorktreeID != ""
		if !found {
			ref, ok, err := a.resolveCheckpointForRestore(ctx, api, workspaceID, sessionID, dialog.CheckpointID)
			if err != nil {
				a.finishRestoreFailureScope(scope, dialog.CheckpointID, dialog.Selected, fmtError("resolve checkpoint", err), true)
				return
			}
			if ok {
				selected = ref
				found = true
			}
		}
		if !found && nodeRestore != nil {
			a.finishRestoreFailureScope(scope, dialog.CheckpointID, selected,
				errors.New(i18n.T("session.notice.checkpointMetadataMissing")), true)
			return
		}

		// Reject known terminal sessions before any node/Git work. The Hub
		// preflight below repeats this authoritatively before mutation.
		if sessionTerminal {
			a.finishRestoreFailureScope(scope, dialog.CheckpointID, selected,
				errors.New(i18n.T("session.notice.restoreTerminal")), false)
			return
		}

		preflightWorktree := strings.TrimSpace(selected.WorktreeID)
		if preflightWorktree == "" {
			preflightWorktree = strings.TrimSpace(scope.worktreeID)
		}
		preflight, err := api.PreflightRestoreCheckpoint(ctx, workspaceID, sessionID, dialog.CheckpointID, preflightWorktree, fencing)
		if err != nil {
			a.finishRestoreFailureScope(scope, dialog.CheckpointID, selected, err, restorePreflightRetryable(err))
			a.logger.Warn("hub restore preflight rejected", "session", sessionID, "checkpoint", dialog.CheckpointID, "err", err)
			return
		}
		selected = mergeRestorePreflight(selected, preflight)
		worktreeID := strings.TrimSpace(selected.WorktreeID)
		if worktreeID == "" {
			worktreeID = strings.TrimSpace(preflight.WorktreeID)
		}
		if worktreeID == "" {
			worktreeID = strings.TrimSpace(scope.worktreeID)
		}
		if worktreeID != "" && worktreeID != scope.worktreeID {
			scope.worktreeID = worktreeID
			a.mu.Lock()
			ok := a.addWorktreeRestoreLockLocked(key, worktreeID)
			if !ok {
				a.state.Session.Err = i18n.T("session.notice.restoreInProgress")
				a.state.UpdatedAt = a.now()
			}
			a.mu.Unlock()
			if !ok {
				a.publish()
				a.applyRestoreStatus(scope, false, func(st *CheckpointRestoreStatus) {
					st.InProgress = false
					st.Retryable = false
					st.Stage = worktreerestore.StageFailed
					st.Error = i18n.T("session.notice.restoreInProgress")
				})
				return
			}
		}

		hasWorktreeTarget := strings.TrimSpace(selected.GitTreeSHA) != ""
		if hasWorktreeTarget {
			if nodeRestore == nil {
				a.finishRestoreFailureScope(scope, dialog.CheckpointID, selected,
					errors.New(i18n.T("session.notice.nodeRestoreUnavailable")), false)
				return
			}
			if worktreeID == "" {
				a.finishRestoreFailureScope(scope, dialog.CheckpointID, selected,
					errors.New(i18n.T("session.notice.wrongWorktree")), true)
				return
			}
			a.applyRestoreStatus(scope, true, func(st *CheckpointRestoreStatus) {
				st.WorktreeID = worktreeID
				st.Selected = selected
			})
			nodeReq := worktreerestore.Request{
				WorktreeID:         worktreeID,
				SessionID:          sessionID,
				CheckpointID:       dialog.CheckpointID,
				TargetTreeSHA:      strings.TrimSpace(selected.GitTreeSHA),
				TargetHeadSHA:      strings.TrimSpace(selected.GitHeadSHA),
				TargetBranchName:   strings.TrimSpace(selected.GitBranchName),
				TargetHeadDetached: selected.GitHeadDetached,
				FencingToken:       fencing,
				IdempotencyKey:     key,
			}
			nodeRes, err := nodeRestore.RestoreWorktree(ctx, nodeReq)
			if err != nil {
				a.finishRestoreFailureScope(scope, dialog.CheckpointID, selected, err, nodeRestoreRetryable(err))
				a.logger.Warn("node worktree restore failed", "session", sessionID, "checkpoint", dialog.CheckpointID, "err", err)
				return
			}
			if nodeRes.Stage == worktreerestore.StageFailed || nodeRes.ErrorCode != "" ||
				(nodeRes.Stage != worktreerestore.StageAwaitingHub && nodeRes.Stage != worktreerestore.StageDone) ||
				!nodeRes.DiskRestored {
				msg := nodeRes.Error
				if msg == "" {
					msg = i18n.T("session.notice.nodeRestoreIncomplete", nodeRes.Stage)
				}
				a.finishRestoreFailureScope(scope, dialog.CheckpointID, selected, errors.New(msg), true)
				return
			}
			a.applyRestoreStatus(scope, true, func(st *CheckpointRestoreStatus) {
				st.Stage = nodeRes.Stage
				st.DiskRestored = nodeRes.DiskRestored
				st.Partial = nodeRes.DiskRestored && nodeRes.HubPending
				st.Retryable = nodeRes.HubPending
				st.Selected = selected
				st.WorktreeID = worktreeID
				if nodeRes.SafetySnapshot != nil {
					st.SafetyRef = nodeRes.SafetySnapshot.RefName
				}
			})
		} else {
			a.applyRestoreStatus(scope, true, func(st *CheckpointRestoreStatus) {
				st.Selected = selected
				st.WorktreeID = worktreeID
			})
		}

		hubKey := "hub-restore-" + key
		res, err := api.RestoreCheckpoint(ctx, workspaceID, sessionID, dialog.CheckpointID, fencing, dialog.SafetySnapshot, hubKey)
		a.mu.Lock()
		state := a.currentCheckpointRestoreLocked(sessionID)
		state.pending = false
		if state.pendingKey == key {
			state.pendingKey = ""
		}
		eventSeen := state.head != "" || state.eventID != ""
		seenHead := state.head
		a.mu.Unlock()
		if err != nil {
			a.finishRestoreFailureScope(scope, dialog.CheckpointID, selected, err, true)
			a.logger.Warn("restore checkpoint failed", "session", sessionID, "checkpoint", dialog.CheckpointID, "err", err)
			if eventSeen && a.reloadIfScopeCurrent(scope, seenHead) {
				a.noteCheckpointReload(sessionID, seenHead, "")
			}
			return
		}

		if hasWorktreeTarget && nodeRestore != nil {
			completeCtx, completeCancel := context.WithTimeout(context.Background(), 15*time.Second)
			_, completeErr := nodeRestore.CompleteWorktreeRestore(completeCtx, key)
			if completeErr != nil {
				statusRes, statusErr := nodeRestore.WorktreeRestoreStatus(completeCtx, key)
				if statusErr == nil && statusRes.Complete() {
					completeErr = nil
				}
			}
			completeCancel()
			if completeErr != nil {
				text := restoreErrorText(completeErr)
				a.applyRestoreStatus(scope, true, func(st *CheckpointRestoreStatus) {
					st.InProgress = false
					st.DiskRestored = true
					st.HubRestored = true
					st.CompletionPending = true
					st.Partial = false
					st.Complete = false
					st.Retryable = true
					st.Error = text
					st.Selected = selected
					st.WorktreeID = worktreeID
				})
				a.mu.Lock()
				visible := a.restoreVisibleLocked(scope, false)
				if visible {
					if st := a.restoreStatuses[sessionID]; st != nil && st.IdempotencyKey == key {
						if a.state.Session.RestoreStatus == nil || a.state.Session.RestoreStatus.IdempotencyKey == key {
							cp := *st
							a.state.Session.RestoreStatus = &cp
						}
					}
					a.state.Session.Err = i18n.T("session.notice.restoreCompletionPending", dialog.CheckpointID, text)
					if res.NewHeadMessageID != "" {
						a.state.Session.HeadMessageID = res.NewHeadMessageID
					}
					if res.SummaryRestored {
						a.state.Session.Summary = res.RestoredSummary
					}
					a.state.UpdatedAt = a.now()
				}
				a.mu.Unlock()
				if visible {
					a.publish()
				}
				a.logger.Warn("complete node worktree restore failed", "session", sessionID, "checkpoint", dialog.CheckpointID, "err", completeErr)
				if a.reloadIfScopeCurrent(scope, res.NewHeadMessageID) {
					a.noteCheckpointReload(sessionID, res.NewHeadMessageID, "")
				}
				return
			}
		}

		a.mu.Lock()
		if st := a.restoreStatuses[sessionID]; st != nil && st.IdempotencyKey == key {
			st.InProgress = false
			st.Partial = false
			st.CompletionPending = false
			st.HubRestored = true
			st.Complete = true
			st.Retryable = false
			st.Error = ""
			st.Stage = worktreerestore.StageDone
			st.Selected = selected
			st.WorktreeID = worktreeID
			if hasWorktreeTarget {
				st.DiskRestored = true
			}
		}
		visible := a.restoreVisibleLocked(scope, false)
		if visible {
			if st := a.restoreStatuses[sessionID]; st != nil && st.IdempotencyKey == key {
				if a.state.Session.RestoreStatus == nil || a.state.Session.RestoreStatus.IdempotencyKey == key {
					cp := *st
					a.state.Session.RestoreStatus = &cp
				}
			}
			a.state.Session.Err = ""
			if res.NewHeadMessageID != "" {
				a.state.Session.HeadMessageID = res.NewHeadMessageID
			}
			if res.SummaryRestored {
				a.state.Session.Summary = res.RestoredSummary
			}
			if hasWorktreeTarget {
				a.state.Banner = i18n.T("session.notice.restored", dialog.CheckpointID)
			} else {
				a.state.Banner = i18n.T("session.notice.restoredConversationOnly", dialog.CheckpointID)
			}
		}
		a.state.UpdatedAt = a.now()
		a.mu.Unlock()
		if visible {
			a.publish()
		}
		// A restore rewrites the branch head; drop the old transcript and
		// resubscribe with no cursor so the Hub sends a fresh snapshot. Only
		// reload when the original view is still active so a late completion
		// cannot cancel a different session's stream.
		if a.reloadIfScopeCurrent(scope, res.NewHeadMessageID) {
			a.noteCheckpointReload(sessionID, res.NewHeadMessageID, "")
		}
	}()
}

func mergeRestorePreflight(selected CheckpointRef, pre hubclient.RestorePreflightResult) CheckpointRef {
	cp := pre.Checkpoint
	if cp.ID == "" {
		if selected.WorktreeID == "" {
			selected.WorktreeID = pre.WorktreeID
		}
		return selected
	}
	merged := checkpointRefFromHub(cp)
	if merged.Label == "" {
		merged.Label = selected.Label
	}
	if merged.CreatedAt.IsZero() {
		merged.CreatedAt = selected.CreatedAt
	}
	if merged.WorktreeID == "" {
		merged.WorktreeID = selected.WorktreeID
	}
	if merged.WorktreeID == "" {
		merged.WorktreeID = pre.WorktreeID
	}
	if merged.GitTreeSHA == "" {
		merged.GitTreeSHA = selected.GitTreeSHA
	}
	if merged.GitHeadSHA == "" {
		merged.GitHeadSHA = selected.GitHeadSHA
	}
	if merged.GitBranchName == "" {
		merged.GitBranchName = selected.GitBranchName
	}
	if merged.GitStageTreeSHA == "" {
		merged.GitStageTreeSHA = selected.GitStageTreeSHA
	}
	if !merged.GitHeadDetached && selected.GitHeadDetached && merged.GitHeadSHA == selected.GitHeadSHA {
		merged.GitHeadDetached = true
	}
	return merged
}

func restorePreflightRetryable(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeResourceExhausted,
		connect.CodeInternal, connect.CodeUnknown:
		return true
	default:
		return false
	}
}

func nodeRestoreRetryable(err error) bool {
	switch {
	case errors.Is(err, nodeclient.ErrStateDiverged),
		errors.Is(err, nodeclient.ErrProtectedCollision),
		errors.Is(err, nodeclient.ErrRecoveryRequired),
		errors.Is(err, nodeclient.ErrWorktreeBusy),
		errors.Is(err, nodeclient.ErrWrongWorktree),
		errors.Is(err, nodeclient.ErrIdempotencyConflict):
		return false
	default:
		return true
	}
}

func restoreErrorText(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, nodeclient.ErrOffline):
		return i18n.T("session.notice.nodeOffline")
	case errors.Is(err, nodeclient.ErrStaleFencing):
		return i18n.T("session.notice.fencingStale")
	case errors.Is(err, nodeclient.ErrFencingExpired):
		return i18n.T("session.notice.fencingExpired")
	case errors.Is(err, nodeclient.ErrWrongWorktree):
		return i18n.T("session.notice.wrongWorktree")
	case errors.Is(err, nodeclient.ErrNoToken):
		return i18n.T("session.notice.nodeUnauthorized")
	case errors.Is(err, nodeclient.ErrIdempotencyConflict):
		return i18n.T("session.notice.idempotencyConflict")
	case errors.Is(err, nodeclient.ErrWorktreeBusy):
		return i18n.T("session.notice.worktreeBusy")
	case errors.Is(err, nodeclient.ErrStateDiverged):
		return i18n.T("session.notice.stateDiverged")
	case errors.Is(err, nodeclient.ErrProtectedCollision):
		return i18n.T("session.notice.protectedCollision")
	case errors.Is(err, nodeclient.ErrRecoveryRequired):
		return i18n.T("session.notice.recoveryRequired")
	default:
		return hubclient.DescribeError(err)
	}
}
