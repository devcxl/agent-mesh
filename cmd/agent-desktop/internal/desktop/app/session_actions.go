package app

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/sessions"
)

// FocusSession opens a session, loads its cached cursor, and starts the live
// session stream. An empty id clears the panel.
func (a *App) FocusSession(sessionID string) {
	sessionID = strings.TrimSpace(sessionID)
	a.cancelSessionStream()
	if sessionID == "" {
		a.mu.Lock()
		if a.session != nil {
			a.session.Reset("", "")
		}
		a.state.Session = SessionState{Source: SourceNone, FollowEnd: true}
		a.state.Preview = nil
		a.mu.Unlock()
		a.publish()
		return
	}

	cursor := ""
	if a.cache != nil {
		ctx, cancel := a.actionContext(5 * time.Second)
		cursor, _ = a.cache.LoadSessionCursor(ctx, sessionID)
		cancel()
	}

	a.mu.Lock()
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
	if cursor != "" {
		a.session.SetCursor(cursor)
	}
	state := a.session.Snapshot()
	a.state.Session = sessionStateFrom(state, SessionState{FollowEnd: true})
	a.state.Session.Source = SourceNone
	a.state.Session.FollowEnd = true
	a.state.Session.SessionID = sessionID
	a.state.Session.WorktreeID = worktreeID
	a.state.Session.LastEventID = cursor
	a.state.Session.Attachments = nil
	a.state.Session.AttachmentsSessionID = ""
	a.state.Session.AttachmentsErr = ""
	a.state.Session.HistoryLoading = false
	a.state.Session.HistoryErr = ""
	a.state.Session.HistoryExhausted = false
	a.state.Session.HistoryPageToken = ""
	a.state.Preview = nil
	a.state.Tab = TabSessions
	a.mirrorSessionApprovalsLocked()
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()

	a.startSessionStream(sessionID)
	a.RefreshSessionAttachmentsAsync(sessionID)
}

// RefreshSession reconnects the current session stream from the last cursor.
func (a *App) RefreshSession() {
	a.mu.Lock()
	sessionID := a.state.Session.SessionID
	a.mu.Unlock()
	if sessionID == "" {
		return
	}
	a.cancelSessionStream()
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
	a.mu.Lock()
	workspaceID := a.state.CurrentWorkspace
	sessionID := a.state.Session.SessionID
	fencing := dialog.FencingToken
	if fencing == 0 {
		fencing = a.state.Node.FencingToken
	}
	api := a.checkpoints
	online := !a.state.Offline
	a.mu.Unlock()

	if api == nil {
		a.update(func(s *State) { s.Session.Err = i18n.T("session.notice.checkpointService") })
		return
	}
	if !online {
		a.update(func(s *State) { s.Session.Err = i18n.T("session.notice.offlineRestore") })
		return
	}
	key := newIdempotencyKey()
	go func() {
		ctx, cancel := a.actionContext(60 * time.Second)
		defer cancel()
		res, err := api.RestoreCheckpoint(ctx, workspaceID, sessionID, dialog.CheckpointID, fencing, dialog.SafetySnapshot, key)
		if err != nil {
			a.update(func(s *State) {
				if s.Session.SessionID == sessionID {
					s.Session.Err = i18n.T("session.notice.restoreFailed", hubclient.DescribeError(err))
				}
			})
			a.logger.Warn("restore checkpoint failed", "session", sessionID, "checkpoint", dialog.CheckpointID, "err", err)
			return
		}
		a.update(func(s *State) {
			if s.Session.SessionID != sessionID {
				return
			}
			s.Session.Err = ""
			if res.NewHeadMessageID != "" {
				s.Session.HeadMessageID = res.NewHeadMessageID
			}
			if res.SummaryRestored {
				s.Session.Summary = res.RestoredSummary
			}
			s.Banner = i18n.T("session.notice.restored", dialog.CheckpointID)
		})
		// A restore rewrites the branch head; drop the old transcript and
		// resubscribe with no cursor so the Hub sends a fresh snapshot.
		a.reloadSessionFromSnapshot(sessionID)
	}()
}

// reloadSessionFromSnapshot clears the transcript and reconnects with an empty
// cursor, forcing a snapshot instead of replaying events from the old branch.
func (a *App) reloadSessionFromSnapshot(sessionID string) {
	if sessionID == "" {
		return
	}
	a.cancelSessionStream()
	a.mu.Lock()
	if a.session == nil {
		a.session = &sessions.Store{}
	}
	a.session.Reset(sessionID, a.state.CurrentWorkspace)
	a.session.SetFocused(a.state.Tab == TabSessions && !a.state.Offline)
	prev := a.state.Session
	a.state.Session = sessionStateFrom(a.session.Snapshot(), prev)
	a.state.Session.SessionID = sessionID
	a.state.Session.LastEventID = ""
	a.state.Session.Source = SourceNone
	a.state.Session.FollowEnd = prev.FollowEnd
	a.state.Session.HeadMessageID = prev.HeadMessageID
	a.state.Session.Summary = prev.Summary
	a.state.Session.WorktreeID = prev.WorktreeID
	a.state.Session.Restore = nil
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
	lastEventID := a.state.Session.LastEventID
	a.mu.Unlock()

	handlers := hubclient.SessionEventHandlers{
		OnEvent: func(ev hubclient.SessionEvent) {
			a.applySessionEvent(sessionID, ev)
		},
		OnCursor: func(id string) {
			a.setSessionCursor(sessionID, id)
		},
		OnError: func(err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			a.sessionDisconnected(sessionID, err)
		},
	}
	go func() {
		err := a.streams.StreamSessionEvents(ctx, sessionID, lastEventID, hubclient.StreamConfig{}, handlers)
		if err != nil && !errors.Is(err, context.Canceled) {
			a.logger.Warn("session stream stopped", "session", sessionID, "err", err)
		}
	}()
}

func (a *App) applySessionEvent(sessionID string, ev hubclient.SessionEvent) {
	a.mu.Lock()
	if a.state.Session.SessionID != sessionID {
		a.mu.Unlock()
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

func (a *App) sessionDisconnected(sessionID string, err error) {
	a.update(func(s *State) {
		if s.Session.SessionID != sessionID {
			return
		}
		s.Session.Reconnecting = true
		s.Session.RetryAttempts++
		s.Session.Streaming = false
		s.Session.Err = hubclient.DescribeError(err)
	})
	a.logger.Warn("session stream disconnected", "session", sessionID, "err", err)
}

func (a *App) setSessionCursor(sessionID, id string) {
	if id == "" {
		return
	}
	a.mu.Lock()
	if a.state.Session.SessionID != sessionID {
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
		SessionID:            model.SessionID,
		WorkspaceID:          model.WorkspaceID,
		WorktreeID:           prev.WorktreeID,
		Status:               model.Status,
		HeadMessageID:        model.HeadMessageID,
		Summary:              model.Summary,
		Blocks:               cloneBlocks(model.Blocks),
		Messages:             append([]sessions.Message(nil), model.Messages...),
		Streaming:            model.Streaming,
		Unread:               model.Unread,
		FollowEnd:            prev.FollowEnd,
		LastEventID:          model.LastEventID,
		Source:               prev.Source,
		Err:                  model.Err,
		Reconnecting:         model.Reconnecting,
		RetryAttempts:        model.RetryAttempts,
		ApprovalPending:      model.ApprovalPending,
		MaxBudgetUSD:         model.MaxBudgetUSD,
		SpentUSD:             model.SpentUSD,
		ReservedBudgetUSD:    model.ReservedBudgetUSD,
		Checkpoints:          append([]CheckpointRef(nil), prev.Checkpoints...),
		CheckpointList:       append([]CheckpointRef(nil), prev.CheckpointList...),
		CheckpointSessionID:  prev.CheckpointSessionID,
		CheckpointsLoading:   prev.CheckpointsLoading,
		CheckpointsErr:       prev.CheckpointsErr,
		CheckpointsLoadedAt:  prev.CheckpointsLoadedAt,
		CheckpointCreating:   prev.CheckpointCreating,
		Restore:              prev.Restore,
		LoadedAt:             prev.LoadedAt,
		Attachments:          cloneAttachments(prev.Attachments),
		AttachmentsSessionID: prev.AttachmentsSessionID,
		AttachmentsLoading:   prev.AttachmentsLoading,
		AttachmentsErr:       prev.AttachmentsErr,
		HistoryLoading:       prev.HistoryLoading,
		HistoryErr:           prev.HistoryErr,
		HistoryExhausted:     prev.HistoryExhausted,
		HistoryPageToken:     prev.HistoryPageToken,
		Composer:             cloneComposer(prev.Composer),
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
		GitBranchName:    cp.GitBranchName,
		GitTreeSHA:       cp.GitTreeSHA,
		IsSafetySnapshot: cp.IsSafetySnapshot,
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
		GitBranchName:    cp.GitBranchName,
		GitTreeSHA:       cp.GitTreeSHA,
		IsSafetySnapshot: cp.IsSafetySnapshot,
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
			if s.Session.SessionID == sessionID {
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
		if s.Session.SessionID != sessionID {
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
	loading := a.state.Session.HistoryLoading
	exhausted := a.state.Session.HistoryExhausted
	token := a.state.Session.HistoryPageToken
	offline := a.state.Offline
	oldest := ""
	if a.session != nil {
		oldest = a.session.OldestMessageID()
	}
	if oldest == "" {
		oldest = a.state.Session.HeadMessageID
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
		if a.state.Session.SessionID != sessionID {
			a.mu.Unlock()
			return
		}
		if a.session == nil {
			a.session = &sessions.Store{}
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
