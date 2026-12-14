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
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/sessions"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

// FocusSession opens a session and starts the live session stream. The
// transcript store is always empty on a fresh open, so the stream starts with
// no cursor and the Hub answers with a snapshot; a cursor cached by an earlier
// process would only replay events newer than it and leave the panel blank.
// An empty id clears the panel.
func (a *App) FocusSession(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	a.cancelSessionStream()
	if sessionID == "" {
		a.mu.Lock()
		// Invalidate streams and async work queued against the old view.
		a.sessionEpoch++
		if a.session != nil {
			a.session.Reset("", "")
		}
		a.state.Session = SessionState{Source: SourceNone, FollowEnd: true}
		a.state.Preview = nil
		a.mu.Unlock()
		a.publish()
		return
	}

	a.mu.Lock()
	// Bump the view epoch before installing the new transcript: any page,
	// attachment refresh or stream event captured for the previous view is
	// now stale.
	a.sessionEpoch++
	worktreeID := ""
	for _, item := range a.state.Sessions.Items {
		if item.ID == sessionID {
			worktreeID = item.WorktreeID
			break
		}
	}
	if worktreeID == "" {
		// Sessions opened from a board card are not necessarily in the browser
		// page; the card carries the worktree the session runs against.
		for _, card := range a.state.Board.Kanban.Cards {
			if card.ActiveSessionID == sessionID {
				worktreeID = card.WorktreeID
				break
			}
		}
	}
	if a.session == nil {
		a.session = &sessions.Store{}
	}
	a.session.Reset(sessionID, a.state.CurrentWorkspace)
	a.session.SetFocused(true)
	a.session.ClearCursor()
	state := a.session.Snapshot()
	a.state.Session = sessionStateFrom(state, SessionState{FollowEnd: true})
	a.state.Session.Source = SourceNone
	a.state.Session.FollowEnd = true
	a.state.Session.SessionID = sessionID
	a.state.Session.WorktreeID = worktreeID
	a.state.Session.LastEventID = ""
	a.state.Session.Attachments = nil
	a.state.Session.AttachmentsSessionID = ""
	a.state.Session.AttachmentsLoading = false
	a.state.Session.AttachmentsErr = ""
	a.state.Session.HistoryLoading = false
	a.state.Session.HistoryErr = ""
	a.state.Session.HistoryExhausted = false
	a.state.Session.HistoryPageToken = ""
	if st := a.restoreStatuses[sessionID]; st != nil {
		cp := *st
		a.state.Session.RestoreStatus = &cp
	} else {
		a.state.Session.RestoreStatus = nil
	}
	a.state.Preview = nil
	a.state.Tab = TabSessions
	a.mirrorSessionApprovalsLocked()
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()

	a.startSessionStream(sessionID)
	a.RefreshSessionAttachmentsAsync(sessionID)
}

// RefreshSession reconnects the current session stream. It only resumes from
// the last cursor while the corresponding transcript is still held; an empty
// store drops the cursor so the reconnect asks for a snapshot instead of
// replaying events whose base messages are gone.
func (a *App) RefreshSession() {
	a.cancelSessionStream()
	a.mu.Lock()
	sessionID := a.state.Session.SessionID
	if sessionID == "" {
		a.mu.Unlock()
		return
	}
	if a.session == nil || a.session.MessageCount() == 0 {
		if a.session != nil {
			a.session.ClearCursor()
		}
		a.state.Session.LastEventID = ""
		a.state.Session.HistoryLoading = false
		a.state.Session.HistoryErr = ""
		a.state.Session.HistoryExhausted = false
		a.state.Session.HistoryPageToken = ""
	}
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()
	a.startSessionStream(sessionID)
}

// ReconnectSession is RefreshSession's explicit retry button.
func (a *App) ReconnectSession() { a.RefreshSession() }

// SetFollowEnd pauses or resumes scroll-follow of the transcript.
func (a *App) SetFollowEnd(follow bool) {
	a.mu.Lock()
	a.state.Session.FollowEnd = follow
	if follow {
		a.state.Session.Unread = false
		if a.session != nil {
			a.session.MarkRead()
		}
	}
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()
}

// ScrollSessionToEnd resumes follow-end.
func (a *App) ScrollSessionToEnd() { a.SetFollowEnd(true) }

// MarkSessionRead clears the unread badge.
func (a *App) MarkSessionRead() {
	a.mu.Lock()
	a.state.Session.Unread = false
	if a.session != nil {
		a.session.MarkRead()
	}
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()
}

// OpenCheckpointPicker opens the checkpoint picker and loads the session's
// checkpoints. The picker is the entry point for restoring; it falls back to a
// typed id when the list is empty or unavailable.
func (a *App) OpenCheckpointPicker() {
	opened := false
	a.update(func(s *State) {
		if s.SessionReadOnly() {
			s.Session.Err = i18n.T("session.notice.offlineRestore")
			return
		}
		if s.Session.SessionID == "" {
			s.Session.Err = i18n.T("session.notice.noSession")
			return
		}
		s.Session.Restore = &RestoreDialog{
			Step:           RestoreStepPick,
			FencingToken:   s.Node.FencingToken,
			SafetySnapshot: true,
		}
		s.Session.Err = ""
		opened = true
	})
	if opened {
		a.RefreshCheckpoints()
	}
}

// RefreshCheckpoints reloads the focused session's checkpoint list from the
// Hub on a background goroutine.
func (a *App) RefreshCheckpoints() {
	a.mu.Lock()
	workspaceID := a.state.CurrentWorkspace
	sessionID := a.state.Session.SessionID
	api := a.checkpoints
	offline := a.state.Offline
	a.mu.Unlock()

	if sessionID == "" {
		return
	}
	if api == nil {
		a.update(func(s *State) { s.Session.CheckpointsErr = i18n.T("session.notice.checkpointService") })
		return
	}
	if offline {
		a.update(func(s *State) { s.Session.CheckpointsErr = i18n.T("session.notice.offlineRefresh") })
		return
	}

	a.update(func(s *State) {
		s.Session.CheckpointsLoading = true
		s.Session.CheckpointsErr = ""
	})
	go func() {
		ctx, cancel := a.actionContext(30 * time.Second)
		defer cancel()
		res, err := api.ListCheckpoints(ctx, workspaceID, sessionID, "", true, checkpointListPageSize, "")
		if err != nil {
			a.update(func(s *State) {
				if s.Session.SessionID != sessionID {
					return
				}
				s.Session.CheckpointsLoading = false
				s.Session.CheckpointsErr = i18n.T("session.notice.refreshFailed", hubclient.DescribeError(err))
			})
			a.logger.Warn("list checkpoints failed", "session", sessionID, "err", err)
			return
		}
		refs := checkpointRefsFromList(res.Checkpoints)
		a.update(func(s *State) {
			if s.Session.SessionID != sessionID {
				return
			}
			s.Session.CheckpointsLoading = false
			s.Session.CheckpointsErr = ""
			s.Session.CheckpointList = refs
			s.Session.CheckpointSessionID = sessionID
			s.Session.CheckpointsLoadedAt = a.now()
			s.Session.Checkpoints = mergeCheckpointRefs(refs, s.Session.Checkpoints)
		})
	}()
}

// SelectCheckpointForRestore moves the picker to the first confirmation with
// the chosen checkpoint.
func (a *App) SelectCheckpointForRestore(ref CheckpointRef) {
	ref.ID = strings.TrimSpace(ref.ID)
	if ref.ID == "" {
		a.update(func(s *State) { s.Session.Err = i18n.T("session.notice.pickFirst") })
		return
	}
	a.update(func(s *State) {
		if s.SessionReadOnly() {
			s.Session.Err = i18n.T("session.notice.offlineRestore")
			return
		}
		if s.Session.SessionID == "" {
			s.Session.Err = i18n.T("session.notice.noSession")
			return
		}
		s.Session.Restore = &RestoreDialog{
			CheckpointID:   ref.ID,
			Selected:       ref,
			Step:           RestoreStepWarn,
			FencingToken:   s.Node.FencingToken,
			SafetySnapshot: true,
		}
		s.Session.Err = ""
	})
}

// RequestRestoreCheckpoint opens the first restore confirmation for
// checkpointID typed or passed by the caller (manual-id fallback and
// approval-pinned checkpoints). An id that is in the loaded list reuses its
// metadata for display.
func (a *App) RequestRestoreCheckpoint(checkpointID string) {
	checkpointID = strings.TrimSpace(checkpointID)
	if checkpointID == "" {
		a.update(func(s *State) { s.Session.Err = i18n.T("session.notice.inputID") })
		return
	}
	a.update(func(s *State) {
		if s.SessionReadOnly() {
			s.Session.Err = i18n.T("session.notice.offlineRestore")
			return
		}
		if s.Session.SessionID == "" {
			s.Session.Err = i18n.T("session.notice.noSession")
			return
		}
		selected := CheckpointRef{ID: checkpointID}
		for _, ref := range s.Session.Checkpoints {
			if ref.ID == checkpointID {
				selected = ref
				break
			}
		}
		s.Session.Restore = &RestoreDialog{
			CheckpointID:   checkpointID,
			Selected:       selected,
			Step:           RestoreStepWarn,
			FencingToken:   s.Node.FencingToken,
			SafetySnapshot: true,
		}
		s.Session.Err = ""
	})
}

// restoreScope identifies one restore operation and the view that started it so
// late async completions can never mutate a different workspace/session/view or
// a superseded operation.
type restoreScope struct {
	key            string
	workspaceID    string
	sessionID      string
	worktreeID     string
	workspaceEpoch uint64
	viewEpoch      uint64
}

func restoreSessionLockKey(sessionID string) string   { return "session:" + sessionID }
func restoreWorktreeLockKey(worktreeID string) string { return "worktree:" + worktreeID }

func (a *App) restoreVisibleLocked(scope restoreScope, requireView bool) bool {
	if a.state.Session.SessionID != scope.sessionID || a.state.CurrentWorkspace != scope.workspaceID || a.workspaceEpoch != scope.workspaceEpoch {
		return false
	}
	if requireView && a.sessionEpoch != scope.viewEpoch {
		return false
	}
	return true
}

func (a *App) restoreLockOwnerLocked(sessionID, worktreeID string) string {
	if a.restoreLocks == nil {
		return ""
	}
	if owner := a.restoreLocks[restoreSessionLockKey(sessionID)]; owner != "" {
		return owner
	}
	if strings.TrimSpace(worktreeID) != "" {
		if owner := a.restoreLocks[restoreWorktreeLockKey(worktreeID)]; owner != "" {
			return owner
		}
	}
	return ""
}

func (a *App) reserveRestoreLockLocked(key, sessionID, worktreeID string) bool {
	if a.restoreLocks == nil {
		a.restoreLocks = map[string]string{}
	}
	if owner := a.restoreLockOwnerLocked(sessionID, worktreeID); owner != "" && owner != key {
		return false
	}
	a.restoreLocks[restoreSessionLockKey(sessionID)] = key
	if strings.TrimSpace(worktreeID) != "" {
		a.restoreLocks[restoreWorktreeLockKey(worktreeID)] = key
	}
	return true
}

func (a *App) addWorktreeRestoreLockLocked(key, worktreeID string) bool {
	worktreeID = strings.TrimSpace(worktreeID)
	if worktreeID == "" {
		return true
	}
	if a.restoreLocks == nil {
		a.restoreLocks = map[string]string{}
	}
	lk := restoreWorktreeLockKey(worktreeID)
	if owner := a.restoreLocks[lk]; owner != "" && owner != key {
		return false
	}
	a.restoreLocks[lk] = key
	return true
}

func (a *App) releaseRestoreLocksLocked(key, sessionID, worktreeID string) {
	if a.restoreLocks == nil {
		return
	}
	if a.restoreLocks[restoreSessionLockKey(sessionID)] == key {
		delete(a.restoreLocks, restoreSessionLockKey(sessionID))
	}
	if strings.TrimSpace(worktreeID) != "" && a.restoreLocks[restoreWorktreeLockKey(worktreeID)] == key {
		delete(a.restoreLocks, restoreWorktreeLockKey(worktreeID))
	}
}

// releaseTerminalRestoreLocks keeps the resource locked while a disk-restored
// partial or completion-pending restore still needs retry/reconciliation, and
// releases it once the operation is complete or failed with no disk mutation.
func (a *App) releaseTerminalRestoreLocks(scope restoreScope, key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.restoreStatuses[scope.sessionID]
	keep := st != nil && st.IdempotencyKey == key &&
		(st.InProgress || st.Partial || st.CompletionPending || (st.DiskRestored && !st.Complete && st.Retryable))
	if keep {
		return
	}
	a.releaseRestoreLocksLocked(key, scope.sessionID, scope.worktreeID)
}

func (a *App) clearRestorePending(sessionID, key string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	state := a.currentCheckpointRestoreLocked(sessionID)
	if state.pending && (state.pendingKey == "" || state.pendingKey == key) {
		state.pending = false
		state.pendingKey = ""
	}
}

func (a *App) applyRestoreStatus(scope restoreScope, requireView bool, fn func(*CheckpointRestoreStatus)) bool {
	a.mu.Lock()
	st := a.restoreStatuses[scope.sessionID]
	if st == nil || st.IdempotencyKey != scope.key {
		a.mu.Unlock()
		return false
	}
	fn(st)
	visible := a.restoreVisibleLocked(scope, requireView)
	if visible {
		if cur := a.state.Session.RestoreStatus; cur == nil || cur.IdempotencyKey == scope.key {
			cp := *st
			a.state.Session.RestoreStatus = &cp
		}
		a.state.UpdatedAt = a.now()
	}
	a.mu.Unlock()
	if visible {
		a.publish()
	}
	return visible
}

func (a *App) reloadIfScopeCurrent(scope restoreScope, headMessageID string) bool {
	a.mu.Lock()
	allowed := a.restoreVisibleLocked(scope, true)
	if allowed {
		if st := a.restoreStatuses[scope.sessionID]; st == nil || st.IdempotencyKey != scope.key {
			allowed = false
		}
	}
	a.mu.Unlock()
	if !allowed {
		return false
	}
	a.reloadSessionFromSnapshotAt(scope.sessionID, headMessageID)
	return true
}

// ConfirmRestoreCheckpoint advances or completes the two-step confirmation:
// the first call moves to the final step, the second performs the restore.
func (a *App) ConfirmRestoreCheckpoint() {
	var (
		dialog  RestoreDialog
		execute bool
	)
	a.update(func(s *State) {
		if s.Session.Restore == nil {
			return
		}
		if s.Session.Restore.Step == RestoreStepPick || s.Session.Restore.CheckpointID == "" {
			s.Session.Restore.Error = i18n.T("session.notice.pickFirst")
			return
		}
		if s.SessionRestoreBlocked() {
			s.Session.Restore.Error = i18n.T("session.notice.offlineRestore")
			return
		}
		if st := s.Session.RestoreStatus; st != nil &&
			(st.InProgress || st.Partial || st.CompletionPending || (st.DiskRestored && !st.Complete)) {
			s.Session.Restore.Error = i18n.T("session.notice.restoreInProgress")
			return
		}
		if owner := a.restoreLockOwnerLocked(s.Session.SessionID, s.Session.WorktreeID); owner != "" &&
			(s.Session.RestoreStatus == nil || owner != s.Session.RestoreStatus.IdempotencyKey) {
			s.Session.Restore.Error = i18n.T("session.notice.restoreInProgress")
			return
		}
		if s.Session.Restore.Step < RestoreStepConfirm {
			if s.Session.Restore.FencingToken == 0 && s.Node.FencingToken > 0 {
				s.Session.Restore.FencingToken = s.Node.FencingToken
			}
			s.Session.Restore.Step = RestoreStepConfirm
			return
		}
		dialog = *s.Session.Restore
		s.Session.Restore = nil
		execute = true
	})
	if !execute {
		return
	}
	a.restoreCheckpoint(dialog)
}

// CancelRestoreCheckpoint dismisses the dialog.
func (a *App) CancelRestoreCheckpoint() {
	a.update(func(s *State) { s.Session.Restore = nil })
}

// SessionRestoreBlocked reports whether restore is disabled for the panel.
func (s State) SessionRestoreBlocked() bool {
	return s.SessionReadOnly() || s.Session.SessionID == ""
}

func (a *App) restoreCheckpoint(dialog RestoreDialog) {
	a.restoreCheckpointWithKey(dialog, "")
}

// RetryRestoreCheckpoint retries the last partial/failed restore with the same
// confirmation idempotency key, so a disk-restored/Hub-pending node state and
// an idempotent Hub RestoreCheckpoint converge without a second Git restore.
func (a *App) RetryRestoreCheckpoint() {
	a.mu.Lock()
	sessionID := a.state.Session.SessionID
	status := a.state.Session.RestoreStatus
	if status == nil {
		status = a.restoreStatuses[sessionID]
	}
	offline := a.state.Offline
	if sessionID == "" || status == nil || status.InProgress || !status.Retryable {
		a.mu.Unlock()
		return
	}
	if offline {
		a.mu.Unlock()
		a.update(func(s *State) { s.Session.Err = i18n.T("session.notice.offlineRestore") })
		return
	}
	dialog := RestoreDialog{
		CheckpointID:   status.CheckpointID,
		Selected:       status.Selected,
		Step:           RestoreStepConfirm,
		FencingToken:   status.FencingToken,
		SafetySnapshot: status.SafetySnapshot,
	}
	key := status.IdempotencyKey
	a.mu.Unlock()
	a.restoreCheckpointWithKey(dialog, key)
}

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

func fmtError(prefix string, err error) error {
	return errors.New(prefix + ": " + err.Error())
}

// resolveCheckpointForRestore finds a checkpoint's Git metadata when the user
// typed an id or picked an approval-pinned checkpoint without list metadata.
// It walks ListCheckpoints pages including safety snapshots.
func (a *App) resolveCheckpointForRestore(ctx context.Context, api CheckpointAPI, workspaceID, sessionID, checkpointID string) (CheckpointRef, bool, error) {
	var pageToken string
	for page := 0; page < 20; page++ {
		res, err := api.ListCheckpoints(ctx, workspaceID, sessionID, "", true, 200, pageToken)
		if err != nil {
			return CheckpointRef{}, false, err
		}
		for _, cp := range res.Checkpoints {
			if cp.ID == checkpointID {
				return checkpointRefFromHub(cp), true, nil
			}
		}
		if res.NextPageToken == "" || res.NextPageToken == pageToken {
			break
		}
		pageToken = res.NextPageToken
	}
	return CheckpointRef{}, false, nil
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

func (a *App) finishRestoreFailureScope(scope restoreScope, checkpointID string, selected CheckpointRef, cause error, retryable bool) {
	text := restoreErrorText(cause)
	a.mu.Lock()
	if a.restoreStatuses == nil {
		a.restoreStatuses = map[string]*CheckpointRestoreStatus{}
	}
	st := a.restoreStatuses[scope.sessionID]
	if st == nil || st.IdempotencyKey != scope.key {
		st = &CheckpointRestoreStatus{
			CheckpointID:   checkpointID,
			IdempotencyKey: scope.key,
			Selected:       selected,
		}
		a.restoreStatuses[scope.sessionID] = st
	}
	st.InProgress = false
	st.Error = text
	st.Selected = selected
	if errors.Is(cause, nodeclient.ErrStateDiverged) {
		st.DiskRestored = false
		st.HubRestored = false
		st.CompletionPending = false
		st.Partial = false
		st.Complete = false
		st.Retryable = false
		st.Stage = worktreerestore.StageFailed
	} else {
		st.Retryable = retryable
		st.Partial = st.DiskRestored && !st.Complete
		if st.Partial {
			if st.Stage == "" || st.Stage == worktreerestore.StageFailed {
				st.Stage = worktreerestore.StageAwaitingHub
			}
		} else {
			st.Stage = worktreerestore.StageFailed
		}
	}
	visible := a.restoreVisibleLocked(scope, false)
	if visible {
		if current := a.state.Session.RestoreStatus; current == nil || current.IdempotencyKey == scope.key {
			cp := *st
			a.state.Session.RestoreStatus = &cp
		}
		if st.Partial {
			a.state.Session.Err = i18n.T("session.notice.restorePartial", checkpointID, text)
		} else {
			a.state.Session.Err = i18n.T("session.notice.restoreFailed", text)
		}
		a.state.UpdatedAt = a.now()
	}
	a.mu.Unlock()
	if visible {
		a.publish()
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

// reloadSessionFromSnapshot clears the transcript and reconnects with an empty
// cursor, forcing a snapshot instead of replaying events from the old branch.
// It bumps the view epoch so in-flight pages and refresh responses for the
// previous branch are discarded.
func (a *App) reloadSessionFromSnapshot(sessionID string) {
	a.reloadSessionFromSnapshotAt(sessionID, "")
}

// reloadSessionFromSnapshotAt is reloadSessionFromSnapshot with the restored
// branch head (when the caller already knows it) shown until the snapshot
// arrives. The snapshot remains authoritative for messages, summary and head.
func (a *App) reloadSessionFromSnapshotAt(sessionID, headMessageID string) {
	if sessionID == "" {
		return
	}
	a.cancelSessionStream()
	a.mu.Lock()
	a.sessionEpoch++
	if a.session == nil {
		a.session = &sessions.Store{}
	}
	a.session.Reset(sessionID, a.state.CurrentWorkspace)
	a.session.ClearCursor()
	a.session.SetFocused(a.state.Tab == TabSessions && !a.state.Offline)
	prev := a.state.Session
	a.state.Session = sessionStateFrom(a.session.Snapshot(), prev)
	a.state.Session.SessionID = sessionID
	a.state.Session.LastEventID = ""
	a.state.Session.Source = SourceNone
	a.state.Session.FollowEnd = prev.FollowEnd
	a.state.Session.WorktreeID = prev.WorktreeID
	a.state.Session.RestoreStatus = prev.RestoreStatus
	if head := strings.TrimSpace(headMessageID); head != "" {
		a.state.Session.HeadMessageID = head
	}
	a.state.Session.Restore = nil
	a.state.Session.HistoryLoading = false
	a.state.Session.HistoryPageToken = ""
	a.state.Session.HistoryExhausted = false
	a.state.Session.HistoryErr = ""
	a.state.Session.Composer = SessionComposer{}
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()
	a.startSessionStream(sessionID)
}

func (a *App) startSessionStream(sessionID string) {
	if a.streams == nil || sessionID == "" {
		return
	}
	a.mu.Lock()
	root := a.rootCtx
	if root == nil {
		a.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(root)
	a.sessionCancel = cancel
	// Every subscription gets a new sequence. Events, cursors and snapshots
	// from a superseded stream are dropped even within the same view epoch.
	a.sessionStreamSeq++
	streamSeq := a.sessionStreamSeq
	viewEpoch := a.sessionEpoch
	lastEventID := a.state.Session.LastEventID
	// A cursor is only meaningful while the store still holds the messages it
	// points past. Otherwise the Hub would replay deltas into a blank panel.
	if a.session == nil || a.session.MessageCount() == 0 {
		lastEventID = ""
		if a.session != nil {
			a.session.ClearCursor()
		}
		a.state.Session.LastEventID = ""
	}
	a.mu.Unlock()

	handlers := hubclient.SessionEventHandlers{
		OnEvent: func(ev hubclient.SessionEvent) {
			a.applySessionEvent(sessionID, viewEpoch, streamSeq, ev)
		},
		OnCursor: func(id string) {
			a.setSessionCursor(sessionID, streamSeq, id)
		},
		OnError: func(err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			a.sessionDisconnected(sessionID, streamSeq, err)
		},
	}
	go func() {
		err := a.streams.StreamSessionEvents(ctx, sessionID, lastEventID, hubclient.StreamConfig{}, handlers)
		if err != nil && !errors.Is(err, context.Canceled) {
			a.logger.Warn("session stream stopped", "session", sessionID, "err", err)
		}
	}()
}

func (a *App) applySessionEvent(sessionID string, viewEpoch, streamSeq uint64, ev hubclient.SessionEvent) {
	a.mu.Lock()
	if a.state.Session.SessionID != sessionID || a.sessionEpoch != viewEpoch || a.sessionStreamSeq != streamSeq {
		a.mu.Unlock()
		return
	}
	if ev.Kind == hubclient.SessionEventStatus && ev.Status != nil &&
		strings.TrimSpace(ev.Status.Reason) == "checkpoint_restored" {
		// The status transition carries previous == new and would otherwise
		// leave the old branch on screen. The snapshot reload below replaces
		// messages, summary and pagination with the restored branch.
		head := strings.TrimSpace(ev.Status.HeadMessageID)
		state := a.currentCheckpointRestoreLocked(sessionID)
		if state.pending {
			// The app's own restore RPC is in flight and will reload once it
			// returns. Remember the event so an RPC reply that races it does
			// not trigger a second stream.
			state.eventID = ev.EventID
			state.head = head
			a.mu.Unlock()
			return
		}
		if ev.EventID != "" && state.eventID == ev.EventID {
			a.mu.Unlock()
			return
		}
		if head != "" && state.head == head {
			state.eventID = ev.EventID
			a.mu.Unlock()
			return
		}
		a.mu.Unlock()
		a.reloadSessionFromSnapshotAt(sessionID, head)
		a.noteCheckpointReload(sessionID, head, ev.EventID)
		return
	}
	focused := a.state.Tab == TabSessions && !a.state.Offline
	a.session.SetFocused(focused)
	changed := a.session.ApplyEvent(ev)
	refreshAttachments, refreshSessions := a.reconcileComposerLocked(ev, changed)
	if changed {
		a.session.LinkApprovals(pendingApprovalItems(a.inbox.Items))
		prev := a.state.Session
		a.state.Session = sessionStateFrom(a.session.Snapshot(), prev)
		a.state.Session.Source = SourceLive
		a.state.Session.LoadedAt = a.now()
		a.state.Session.Err = ""
		if ev.Kind == hubclient.SessionEventBlockDelta {
			a.state.Session.FollowEnd = prev.FollowEnd
		}
		if ev.Kind == hubclient.SessionEventSnapshot {
			// A snapshot is a fresh branch base: older pages fetched against
			// the previous transcript no longer apply.
			a.state.Session.HistoryLoading = false
			a.state.Session.HistoryErr = ""
			a.state.Session.HistoryPageToken = ""
			a.state.Session.HistoryExhausted = false
		}
		// A snapshot loaded at subscribe time (or a delta replay from it) can
		// arrive after a local follow-up was appended. The pending composer
		// entry is the current head; do not roll it back to the older head the
		// snapshot or replayed delta carries.
		if pending := a.state.Session.Composer.Pending; pending != nil && pending.MessageID != "" {
			a.state.Session.HeadMessageID = pending.MessageID
		}
	}
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()
	if ev.Kind == hubclient.SessionEventApproval {
		a.RefreshApprovalsAsync()
	}
	if refreshAttachments {
		a.RefreshSessionAttachmentsAsync(sessionID)
	}
	if refreshSessions {
		a.RefreshSessionsAsync()
	}
}

// currentCheckpointRestoreLocked returns (creating if needed) the restore
// bookkeeping for a session. Callers must hold App.mu.
func (a *App) currentCheckpointRestoreLocked(sessionID string) *checkpointRestoreState {
	if a.checkpointRestores == nil {
		a.checkpointRestores = map[string]*checkpointRestoreState{}
	}
	state := a.checkpointRestores[sessionID]
	if state == nil {
		state = &checkpointRestoreState{}
		a.checkpointRestores[sessionID] = state
	}
	return state
}

// noteCheckpointReload records that a snapshot reload already covers the given
// restored head, so a duplicate checkpoint_restored delivery does not start a
// second stream.
func (a *App) noteCheckpointReload(sessionID, head, eventID string) {
	a.mu.Lock()
	if a.state.Session.SessionID == sessionID {
		state := a.currentCheckpointRestoreLocked(sessionID)
		state.head = head
		if eventID != "" {
			state.eventID = eventID
		}
	}
	a.mu.Unlock()
}

// reconcileComposerLocked folds a stream event into the follow-up composer.
// It repairs the optimistic user message after a snapshot, clears a queued
// follow-up when its turn finished, and drops composer state on a terminal
// session. It reports whether attachment metadata or the session list should
// be refreshed.
func (a *App) reconcileComposerLocked(ev hubclient.SessionEvent, changed bool) (refreshAttachments, refreshSessions bool) {
	if !changed {
		return false, false
	}
	if a.session == nil {
		return false, false
	}
	composer := a.state.Session.Composer
	switch ev.Kind {
	case hubclient.SessionEventSnapshot:
		if ev.Snapshot == nil {
			return false, false
		}
		status := sessions.NormalizeSessionStatus(ev.Snapshot.Status)
		switch {
		case terminalStatusName(status):
			composer = SessionComposer{}
		case status == "waiting_input" && composer.Pending != nil &&
			composer.Pending.MessageID != "" && ev.Snapshot.HeadMessage != composer.Pending.MessageID:
			// The agent ran the queued turn and parked the session again.
			composer.Pending = nil
			composer.Sending = false
		case composer.Pending != nil:
			// A reconnect/replay snapshot can replace the optimistic entry.
			// Put it back under the id the Hub will (or did) persist.
			id := firstNonEmpty(composer.Pending.MessageID, composer.Pending.LocalID)
			if id != "" && !a.session.HasMessage(id) {
				a.session.InsertUserMessage(id, pendingFollowUpBlocks(composer.Pending))
			}
		}
	case hubclient.SessionEventStatus:
		if ev.Status == nil {
			return false, false
		}
		status := sessions.NormalizeSessionStatus(ev.Status.NewStatus)
		if status == "" {
			status = sessions.NormalizeSessionStatus(ev.Status.PreviousStatus)
		}
		switch {
		case terminalStatusName(status):
			composer = SessionComposer{}
			refreshSessions = true
		case status == "waiting_input":
			composer.Pending = nil
			composer.Sending = false
			refreshAttachments = true
			refreshSessions = true
		case status == "active" || status == "queued" || status == "paused":
			refreshSessions = true
		}
	}
	a.state.Session.Composer = composer
	return refreshAttachments, refreshSessions
}

func terminalStatusName(status string) bool {
	switch status {
	case "completed", "failed", "aborted", "archived":
		return true
	default:
		return false
	}
}

func (a *App) sessionDisconnected(sessionID string, streamSeq uint64, err error) {
	a.mu.Lock()
	if a.state.Session.SessionID != sessionID || a.sessionStreamSeq != streamSeq {
		a.mu.Unlock()
		return
	}
	a.state.Session.Reconnecting = true
	a.state.Session.RetryAttempts++
	a.state.Session.Streaming = false
	a.state.Session.Err = hubclient.DescribeError(err)
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()
	a.logger.Warn("session stream disconnected", "session", sessionID, "err", err)
}

func (a *App) setSessionCursor(sessionID string, streamSeq uint64, id string) {
	if id == "" {
		return
	}
	a.mu.Lock()
	if a.state.Session.SessionID != sessionID || a.sessionStreamSeq != streamSeq {
		a.mu.Unlock()
		return
	}
	a.state.Session.LastEventID = id
	if a.session != nil {
		a.session.SetCursor(id)
	}
	online := !a.state.Offline
	a.mu.Unlock()
	a.publish()
	if a.cache != nil && online {
		go func() {
			ctx, cancel := a.actionContext(5 * time.Second)
			defer cancel()
			if err := a.cache.SaveSessionCursor(ctx, sessionID, id); err != nil {
				a.logger.Warn("cache session cursor failed", "session", sessionID, "err", err)
			}
		}()
	}
}

func (a *App) cancelSessionStream() {
	a.mu.Lock()
	cancel := a.sessionCancel
	a.sessionCancel = nil
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func sessionStateFrom(model sessions.State, prev SessionState) SessionState {
	return SessionState{
		SessionID:              model.SessionID,
		WorkspaceID:            model.WorkspaceID,
		WorktreeID:             prev.WorktreeID,
		Status:                 model.Status,
		HeadMessageID:          model.HeadMessageID,
		Summary:                model.Summary,
		CompactedUpToMessageID: model.CompactedUpToMessageID,
		Blocks:                 cloneBlocks(model.Blocks),
		Messages:               append([]sessions.Message(nil), model.Messages...),
		Streaming:              model.Streaming,
		Unread:                 model.Unread,
		FollowEnd:              prev.FollowEnd,
		LastEventID:            model.LastEventID,
		Source:                 prev.Source,
		Err:                    model.Err,
		Reconnecting:           model.Reconnecting,
		RetryAttempts:          model.RetryAttempts,
		ApprovalPending:        model.ApprovalPending,
		MaxBudgetUSD:           model.MaxBudgetUSD,
		SpentUSD:               model.SpentUSD,
		ReservedBudgetUSD:      model.ReservedBudgetUSD,
		Checkpoints:            append([]CheckpointRef(nil), prev.Checkpoints...),
		CheckpointList:         append([]CheckpointRef(nil), prev.CheckpointList...),
		CheckpointSessionID:    prev.CheckpointSessionID,
		CheckpointsLoading:     prev.CheckpointsLoading,
		CheckpointsErr:         prev.CheckpointsErr,
		CheckpointsLoadedAt:    prev.CheckpointsLoadedAt,
		CheckpointCreating:     prev.CheckpointCreating,
		Restore:                prev.Restore,
		RestoreStatus:          prev.RestoreStatus,
		LoadedAt:               prev.LoadedAt,
		Attachments:            cloneAttachments(prev.Attachments),
		AttachmentsSessionID:   prev.AttachmentsSessionID,
		AttachmentsLoading:     prev.AttachmentsLoading,
		AttachmentsErr:         prev.AttachmentsErr,
		HistoryLoading:         prev.HistoryLoading,
		HistoryErr:             prev.HistoryErr,
		HistoryExhausted:       prev.HistoryExhausted,
		HistoryPageToken:       prev.HistoryPageToken,
		Composer:               cloneComposer(prev.Composer),
	}
}

func cloneComposer(in SessionComposer) SessionComposer {
	out := in
	out.Attachments = append([]ComposerAttachment(nil), in.Attachments...)
	if in.Pending != nil {
		pending := *in.Pending
		pending.Attachments = append([]ComposerAttachment(nil), in.Pending.Attachments...)
		out.Pending = &pending
	}
	return out
}

const checkpointListPageSize int32 = 50

// checkpointRefsFromList maps Hub checkpoints into picker refs, newest first.
func checkpointRefsFromList(cps []hubclient.Checkpoint) []CheckpointRef {
	refs := make([]CheckpointRef, 0, len(cps))
	for _, cp := range cps {
		if cp.ID == "" {
			continue
		}
		refs = append(refs, checkpointRefFromHub(cp))
	}
	return refs
}

func checkpointRefFromHub(cp hubclient.Checkpoint) CheckpointRef {
	label := strings.TrimSpace(cp.Label)
	if label == "" {
		label = i18n.T("session.checkpoint.fallback", shortCheckpointID(cp.ID))
	}
	return CheckpointRef{
		ID:               cp.ID,
		Label:            label,
		CreatedAt:        cp.CreatedAt,
		WorktreeID:       cp.WorktreeID,
		GitBranchName:    cp.GitBranchName,
		GitTreeSHA:       cp.GitTreeSHA,
		GitHeadSHA:       cp.GitHeadSHA,
		GitHeadDetached:  cp.GitHeadDetached,
		GitStageTreeSHA:  cp.GitStageTreeSHA,
		IsSafetySnapshot: cp.IsSafetySnapshot,
		MetadataLoaded:   true,
	}
}

// mergeCheckpointRefs returns list refs first, then existing refs (approval
// pins) not already covered by the list.
func mergeCheckpointRefs(list, existing []CheckpointRef) []CheckpointRef {
	out := make([]CheckpointRef, 0, len(list)+len(existing))
	seen := make(map[string]bool, len(list))
	for _, ref := range list {
		if ref.ID == "" || seen[ref.ID] {
			continue
		}
		seen[ref.ID] = true
		out = append(out, ref)
	}
	for _, ref := range existing {
		if ref.ID == "" || seen[ref.ID] {
			continue
		}
		seen[ref.ID] = true
		out = append(out, ref)
	}
	return out
}

func shortCheckpointID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8]
}

func pendingApprovalItems(items []hubclient.Approval) []hubclient.Approval {
	out := make([]hubclient.Approval, 0, len(items))
	for _, a := range items {
		switch strings.ToLower(strings.TrimPrefix(a.Status, "APPROVAL_STATUS_")) {
		case "pending", "":
			out = append(out, a)
		}
	}
	return out
}

// CreateCheckpoint snapshots the focused session's conversation branch at its
// current head. It captures the worktree identity when the session browser
// knows it, but never restores worktree files (that remains issue #84).
func (a *App) CreateCheckpoint(label string) {
	a.mu.Lock()
	workspaceID := a.state.CurrentWorkspace
	sessionID := a.state.Session.SessionID
	headMessageID := a.state.Session.HeadMessageID
	worktreeID := a.state.Session.WorktreeID
	api := a.checkpoints
	offline := a.state.Offline
	a.mu.Unlock()

	if api == nil {
		a.update(func(s *State) { s.Session.Err = i18n.T("session.notice.checkpointService") })
		return
	}
	if offline {
		a.update(func(s *State) { s.Session.Err = i18n.T("session.notice.offlineCreate") })
		return
	}
	if sessionID == "" {
		a.update(func(s *State) { s.Session.Err = i18n.T("session.notice.noSession") })
		return
	}
	if headMessageID == "" {
		a.update(func(s *State) { s.Session.Err = i18n.T("session.notice.noHead") })
		return
	}
	label = strings.TrimSpace(label)
	if label == "" {
		label = i18n.T("session.checkpoint.defaultLabel")
	}
	a.update(func(s *State) {
		s.Session.CheckpointCreating = true
		s.Session.Err = ""
	})
	key := newIdempotencyKey()
	go func() {
		ctx, cancel := a.actionContext(45 * time.Second)
		defer cancel()
		cp, err := api.CreateCheckpoint(ctx, hubclient.CreateCheckpointInput{
			WorkspaceID:    workspaceID,
			SessionID:      sessionID,
			MessageID:      headMessageID,
			WorktreeID:     worktreeID,
			Label:          label,
			IdempotencyKey: key,
		})
		if err != nil {
			a.update(func(s *State) {
				if s.Session.SessionID == sessionID {
					s.Session.CheckpointCreating = false
					s.Session.Err = i18n.T("session.notice.createFailed", hubclient.DescribeError(err))
				}
			})
			a.logger.Warn("create checkpoint failed", "session", sessionID, "err", err)
			return
		}
		display := cp.Label
		if display == "" {
			display = shortCheckpointID(cp.ID)
		}
		a.update(func(s *State) {
			if s.Session.SessionID != sessionID {
				return
			}
			s.Session.CheckpointCreating = false
			s.Session.Err = ""
			s.Banner = i18n.T("session.checkpoint.created", display)
			ref := checkpointRefFrom(cp)
			s.Session.CheckpointList = mergeCheckpointRefs([]CheckpointRef{ref}, s.Session.CheckpointList)
			s.Session.Checkpoints = mergeCheckpointRefs([]CheckpointRef{ref}, s.Session.Checkpoints)
		})
		a.RefreshCheckpoints()
	}()
}

func checkpointRefFrom(cp hubclient.Checkpoint) CheckpointRef {
	return CheckpointRef{
		ID:               cp.ID,
		Label:            cp.Label,
		CreatedAt:        cp.CreatedAt,
		WorktreeID:       cp.WorktreeID,
		GitBranchName:    cp.GitBranchName,
		GitTreeSHA:       cp.GitTreeSHA,
		GitHeadSHA:       cp.GitHeadSHA,
		GitHeadDetached:  cp.GitHeadDetached,
		GitStageTreeSHA:  cp.GitStageTreeSHA,
		IsSafetySnapshot: cp.IsSafetySnapshot,
		MetadataLoaded:   true,
	}
}

// RefreshSessionAttachmentsAsync loads attachment metadata for one session so
// transcript attachment blocks can show real names and sizes.
func (a *App) RefreshSessionAttachmentsAsync(sessionID string) {
	if sessionID == "" {
		return
	}
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		if err := a.RefreshSessionAttachments(ctx, sessionID); err != nil {
			a.logger.Warn("list session attachments failed", "session", sessionID, "err", err)
		}
	}()
}

// RefreshSessionAttachments maps the session's live attachments by id. A failed
// refresh keeps the previous metadata and records the error on the panel.
func (a *App) RefreshSessionAttachments(ctx context.Context, sessionID string) error {
	a.mu.Lock()
	api := a.files
	workspaceID := a.state.CurrentWorkspace
	epoch := a.sessionEpoch
	a.mu.Unlock()
	if api == nil || workspaceID == "" || sessionID == "" {
		return nil
	}
	a.update(func(s *State) {
		if s.Session.SessionID == sessionID {
			s.Session.AttachmentsLoading = true
			s.Session.AttachmentsErr = ""
		}
	})
	page, err := api.ListAttachments(ctx, hubclient.ListAttachmentsInput{
		WorkspaceID: workspaceID,
		SessionID:   sessionID,
		PageSize:    attachmentPageSize,
	})
	if err != nil {
		a.update(func(s *State) {
			if s.Session.SessionID == sessionID && a.sessionEpoch == epoch {
				s.Session.AttachmentsLoading = false
				s.Session.AttachmentsErr = i18n.T("session.attachments.error", hubclient.DescribeError(err))
			}
		})
		return err
	}
	attachments := make(map[string]hubclient.Attachment, len(page.Attachments))
	for _, item := range page.Attachments {
		if item.ID != "" {
			attachments[item.ID] = item
		}
	}
	a.update(func(s *State) {
		if s.Session.SessionID != sessionID || a.sessionEpoch != epoch {
			return
		}
		s.Session.AttachmentsLoading = false
		s.Session.AttachmentsErr = ""
		s.Session.Attachments = attachments
		s.Session.AttachmentsSessionID = sessionID
	})
	return nil
}

// LoadOlderMessages fetches the next older page of the active branch and merges
// it ahead of the current transcript without duplicating messages or blocks.
func (a *App) LoadOlderMessages() {
	a.mu.Lock()
	api := a.sessionHistory
	sessionID := a.state.Session.SessionID
	workspaceID := a.state.CurrentWorkspace
	epoch := a.sessionEpoch
	loading := a.state.Session.HistoryLoading
	exhausted := a.state.Session.HistoryExhausted
	token := a.state.Session.HistoryPageToken
	offline := a.state.Offline
	branchHead := a.state.Session.HeadMessageID
	oldest := ""
	if a.session != nil {
		oldest = a.session.OldestMessageID()
	}
	if oldest == "" {
		oldest = branchHead
	}
	a.mu.Unlock()

	if sessionID == "" {
		a.update(func(s *State) { s.Session.HistoryErr = i18n.T("session.notice.noSession") })
		return
	}
	if api == nil {
		a.update(func(s *State) { s.Session.HistoryErr = i18n.T("session.notice.historyService") })
		return
	}
	if loading || exhausted {
		return
	}
	if offline {
		a.update(func(s *State) { s.Session.HistoryErr = i18n.T("files.error.offline") })
		return
	}
	a.update(func(s *State) {
		if s.Session.SessionID != sessionID {
			return
		}
		s.Session.HistoryLoading = true
		s.Session.HistoryErr = ""
	})
	go func() {
		ctx, cancel := a.actionContext(45 * time.Second)
		defer cancel()
		page, err := api.ListMessages(ctx, hubclient.ListMessagesInput{
			SessionID:       sessionID,
			WorkspaceID:     workspaceID,
			BeforeMessageID: oldest,
			PageToken:       token,
			Limit:           historyPageSize,
			Direction:       hubclient.MessagesBackward,
		})
		if err != nil {
			a.update(func(s *State) {
				if s.Session.SessionID != sessionID {
					return
				}
				s.Session.HistoryLoading = false
				s.Session.HistoryErr = i18n.T("session.notice.historyFailed", hubclient.DescribeError(err))
			})
			a.logger.Warn("load older messages failed", "session", sessionID, "err", err)
			return
		}
		a.mu.Lock()
		if a.state.Session.SessionID != sessionID || a.sessionEpoch != epoch {
			a.mu.Unlock()
			return
		}
		if a.session == nil {
			a.session = &sessions.Store{}
		}
		// The page was requested before a branch/view change if the anchor
		// message it was paged around is gone or the head moved out from under
		// an empty transcript. Dropping it keeps a restored branch clean.
		if oldest != "" && !a.session.HasMessage(oldest) {
			a.state.Session.HistoryLoading = false
			a.state.Session.HistoryErr = ""
			a.state.UpdatedAt = a.now()
			a.mu.Unlock()
			a.publish()
			return
		}
		if oldest == "" && a.state.Session.HeadMessageID != branchHead {
			a.state.Session.HistoryLoading = false
			a.state.Session.HistoryErr = ""
			a.state.UpdatedAt = a.now()
			a.mu.Unlock()
			a.publish()
			return
		}
		_ = a.session.PrependMessages(page.Messages)
		prev := a.state.Session
		a.state.Session = sessionStateFrom(a.session.Snapshot(), prev)
		a.state.Session.SessionID = sessionID
		a.state.Session.HistoryLoading = false
		a.state.Session.HistoryErr = ""
		a.state.Session.HistoryPageToken = page.NextPageToken
		a.state.Session.HistoryExhausted = page.NextPageToken == ""
		a.state.UpdatedAt = a.now()
		a.mu.Unlock()
		a.publish()
	}()
}

func cloneAttachments(in map[string]hubclient.Attachment) map[string]hubclient.Attachment {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]hubclient.Attachment, len(in))
	for id, item := range in {
		out[id] = item
	}
	return out
}
