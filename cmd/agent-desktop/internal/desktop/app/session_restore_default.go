//go:build !agentmesh_restore_dev

package app

import (
	"errors"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

// restoreCheckpointWithKey executes the production conversation-only restore.
// It never calls Node restore/complete/status endpoints. It performs the
// read-only Hub restore preflight (authorization, terminal state, checkpoint
// identity and active-epoch fencing) before mutation so an active-epoch
// session without a matching fencing token fails with an actionable error and
// no changes instead of surfacing a generic RPC failure. The Hub
// RestoreCheckpoint RPC switches only the conversation branch (with a
// conversation safety snapshot when requested); local files and the Git
// working tree are left untouched for checkpoints with or without Git metadata.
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
		if sessionTerminal {
			a.finishRestoreFailureScope(scope, dialog.CheckpointID, selected,
				errors.New(i18n.T("session.notice.restoreTerminal")), false)
			return
		}
		if selected.WorktreeID != "" {
			a.applyRestoreStatus(scope, true, func(st *CheckpointRestoreStatus) {
				st.Selected = selected
				st.WorktreeID = selected.WorktreeID
			})
		} else {
			a.applyRestoreStatus(scope, true, func(st *CheckpointRestoreStatus) {
				st.Selected = selected
			})
		}

		// Read-only preflight before any mutation: active-epoch sessions reject a
		// missing/stale fencing token here with a clear, actionable message.
		preflightWorktree := strings.TrimSpace(selected.WorktreeID)
		if preflightWorktree == "" {
			preflightWorktree = strings.TrimSpace(scope.worktreeID)
		}
		if _, err := api.PreflightRestoreCheckpoint(ctx, workspaceID, sessionID, dialog.CheckpointID, preflightWorktree, fencing); err != nil {
			a.finishRestoreFailureScope(scope, dialog.CheckpointID, selected, err, restorePreflightRetryable(err))
			a.logger.Warn("hub restore preflight rejected", "session", sessionID, "checkpoint", dialog.CheckpointID, "err", err)
			return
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

		a.mu.Lock()
		if st := a.restoreStatuses[sessionID]; st != nil && st.IdempotencyKey == key {
			st.InProgress = false
			st.Partial = false
			st.CompletionPending = false
			st.HubRestored = true
			st.Complete = true
			st.DiskRestored = false
			st.Retryable = false
			st.Error = ""
			st.Stage = worktreerestore.StageDone
			st.Selected = selected
			st.WorktreeID = selected.WorktreeID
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
			a.state.Banner = i18n.T("session.notice.restoredConversationOnly", dialog.CheckpointID)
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
