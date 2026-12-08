package app

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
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
	a.state.Session.LastEventID = cursor
	a.state.Tab = TabSessions
	a.mirrorSessionApprovalsLocked()
	a.state.UpdatedAt = a.now()
	a.mu.Unlock()
	a.publish()

	a.startSessionStream(sessionID)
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

// RequestRestoreCheckpoint opens the first restore confirmation for
// checkpointID. The Hub has no list RPC, so the id comes from a pending
// approval or the user.
func (a *App) RequestRestoreCheckpoint(checkpointID string) {
	checkpointID = strings.TrimSpace(checkpointID)
	if checkpointID == "" {
		a.update(func(s *State) { s.Session.Err = "请输入 checkpoint ID" })
		return
	}
	a.update(func(s *State) {
		if s.SessionReadOnly() {
			s.Session.Err = "离线只读：无法恢复检查点"
			return
		}
		if s.Session.SessionID == "" {
			s.Session.Err = "没有可恢复的会话"
			return
		}
		s.Session.Restore = &RestoreDialog{
			CheckpointID:   checkpointID,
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
		if s.SessionRestoreBlocked() {
			s.Session.Restore.Error = "离线只读：无法恢复检查点"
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
		a.update(func(s *State) { s.Session.Err = "未配置 checkpoint 服务" })
		return
	}
	if !online {
		a.update(func(s *State) { s.Session.Err = "离线只读：无法恢复检查点" })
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
					s.Session.Err = "恢复检查点失败：" + hubclient.DescribeError(err)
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
			s.Banner = "已恢复到检查点 " + dialog.CheckpointID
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
	a.state.Session.Restore = nil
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
		SessionID:       model.SessionID,
		WorkspaceID:     model.WorkspaceID,
		Status:          model.Status,
		HeadMessageID:   model.HeadMessageID,
		Summary:         model.Summary,
		Blocks:          cloneBlocks(model.Blocks),
		Messages:        append([]sessions.Message(nil), model.Messages...),
		Streaming:       model.Streaming,
		Unread:          model.Unread,
		FollowEnd:       prev.FollowEnd,
		LastEventID:     model.LastEventID,
		Source:          prev.Source,
		Err:             model.Err,
		Reconnecting:    model.Reconnecting,
		RetryAttempts:   model.RetryAttempts,
		ApprovalPending: model.ApprovalPending,
		Checkpoints:     append([]CheckpointRef(nil), prev.Checkpoints...),
		Restore:         prev.Restore,
		LoadedAt:        prev.LoadedAt,
	}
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
