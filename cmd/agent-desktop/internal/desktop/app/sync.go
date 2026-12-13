package app

import (
	"context"
	"errors"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/approvals"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/internal/protocol"

	taskv1 "github.com/devcxl/agent-mesh/gen/proto/task/v1"
)

// refreshWorkspace reloads the board and approvals from the Hub. Failures mark
// the app offline and leave the cached snapshot in place.
func (a *App) refreshWorkspace(ctx context.Context, workspaceID string, epoch uint64) error {
	var firstErr error
	if a.board != nil {
		snap, err := a.board.FetchBoard(ctx, workspaceID)
		if !a.workspaceIsCurrent(workspaceID, epoch) {
			return nil
		}
		if err != nil {
			firstErr = err
			a.setOffline(err)
			a.loadCached(ctx, workspaceID, epoch)
		} else {
			a.clearOffline()
			a.applyBoardSnapshot(snap, false)
			a.persistBoard(snap)
		}
	}
	if a.approvals != nil {
		items, err := a.approvals.ListPendingApprovals(ctx, workspaceID)
		if !a.workspaceIsCurrent(workspaceID, epoch) {
			return firstErr
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
				a.setOffline(err)
			}
			a.loadCachedApprovals(ctx, workspaceID, epoch)
		} else {
			a.applyApprovals(items, SourceLive)
			a.persistApprovals(workspaceID, items)
		}
	}
	// The live mesh rail and the session browser share this list. It is a
	// projection-only read, so a failure degrades those panels without
	// marking the whole workspace offline.
	a.refreshSessionsForWorkspace(ctx, workspaceID, epoch)
	// Queued badges are a board projection of the same ListSessions API: one
	// status=queued page maps every card, never one call per card.
	a.refreshQueuedSessions(ctx, workspaceID, epoch)
	return firstErr
}

// refreshQueuedSessions rebuilds Board.Queued from one ListSessions call with
// status=queued. A task whose session is no longer queued (active, completed or
// failed) disappears from the map, which clears its card badge.
func (a *App) refreshQueuedSessions(ctx context.Context, workspaceID string, epoch uint64) {
	if a.sessionLister == nil || !a.workspaceIsCurrent(workspaceID, epoch) {
		return
	}
	page, err := a.sessionLister.ListSessions(ctx, workspaceID, hubclient.SessionFilter{
		Status: hubclient.SessionFilterQueued,
		Limit:  200,
	})
	if err != nil || !a.workspaceIsCurrent(workspaceID, epoch) {
		// A queued-badge read failure must not mark the workspace offline; the
		// cards simply keep no badge rather than lying about a queued run.
		return
	}
	queued := make(map[string]string, len(page.Sessions))
	for _, session := range page.Sessions {
		if session.TaskID != "" && session.ID != "" {
			queued[session.TaskID] = session.ID
		}
	}
	a.update(func(s *State) {
		s.Board.Queued = queued
	})
}

func (a *App) loadCached(ctx context.Context, workspaceID string, epoch uint64) {
	if a.cache == nil || workspaceID == "" {
		return
	}
	snap, err := a.cache.LoadBoard(ctx, workspaceID)
	if err != nil || !a.workspaceIsCurrent(workspaceID, epoch) {
		return
	}
	a.applyBoardSnapshot(snap, true)
}

func (a *App) loadCachedApprovals(ctx context.Context, workspaceID string, epoch uint64) {
	if a.cache == nil {
		return
	}
	items, err := a.cache.LoadApprovals(ctx, workspaceID)
	if err != nil || !a.workspaceIsCurrent(workspaceID, epoch) {
		return
	}
	a.applyApprovals(items, SourceCache)
}

// applyBoardSnapshot installs a snapshot and returns the state actually stored
// (a sparse SSE snapshot is merged into the last rich one, so the returned
// snapshot is also what the offline cache should persist).
func (a *App) applyBoardSnapshot(snap hubclient.BoardSnapshot, cached bool) hubclient.BoardSnapshot {
	source := SourceLive
	if cached {
		source = SourceCache
	}
	var stored hubclient.BoardSnapshot
	a.update(func(s *State) {
		if snap.Sparse {
			// A sparse SSE snapshot must not wipe the rich WIP/tag/review state
			// loaded over ConnectRPC; fold it into the last full snapshot.
			snap = hubclient.MergeBoardSnapshot(s.Board.Snapshot, snap)
		}
		snap = cloneBoardSnapshot(snap)
		s.Board.Snapshot = snap
		s.Board.Source = source
		s.Board.LoadedAt = a.now()
		s.Board.Err = ""
		s.Board.Kanban.ApplySnapshot(snap)
		if s.Board.Kanban.Selected == "" {
			s.Board.Events = TaskEventsState{}
		}
		stored = snap
	})
	return stored
}

// cloneBoardSnapshot detaches a snapshot from the caller's slices. App state
// mutates task/tag fields optimistically, and a shared backing array would
// write those edits back into the client's cached response.
func cloneBoardSnapshot(snap hubclient.BoardSnapshot) hubclient.BoardSnapshot {
	out := snap
	out.Columns = append([]hubclient.BoardColumn(nil), snap.Columns...)
	out.Tags = append([]hubclient.TaskTag(nil), snap.Tags...)
	out.Tasks = make([]hubclient.BoardTask, len(snap.Tasks))
	for i, task := range snap.Tasks {
		out.Tasks[i] = task
		out.Tasks[i].Tags = append([]hubclient.TaskTag(nil), task.Tags...)
	}
	return out
}

// applyBoardEvent feeds one SSE delta to the kanban model (authoritative for
// drag reconciliation) and keeps the cached snapshot in step.
func (a *App) applyBoardEvent(event hubclient.BoardEvent) {
	var snap hubclient.BoardSnapshot
	a.update(func(s *State) {
		s.Board.Kanban.ApplyBoardEvent(event)
		switch {
		case event.Task != nil:
			upsertSnapshotTask(&s.Board.Snapshot, hubclient.BoardTaskFromProto(event.Task))
		case event.Move != nil:
			patchSnapshotTaskMove(&s.Board.Snapshot, event.Move.TaskID, event.Move.ToColumnID, event.Move.Position)
		}
		s.Board.Source = SourceLive
		s.Board.LoadedAt = a.now()
		snap = s.Board.Snapshot
	})
	a.persistBoard(snap)
	a.handleTagBoardEvent(event)
	a.handleDepsBoardEvent(event)
}

// handleTagBoardEvent refreshes tasks/tags when the board stream reports a tag
// mutation (issue #20). The event itself carries only the audit row; the new
// link/vocabulary state is authoritative on the Hub.
func (a *App) handleTagBoardEvent(event hubclient.BoardEvent) {
	if event.Proto == nil {
		return
	}
	taskEvent := event.Proto.GetTaskEvent().GetEvent()
	if taskEvent == nil {
		return
	}
	switch taskEvent.GetEventType() {
	case taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_ADDED,
		taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_REMOVED,
		taskv1.TaskEventType_TASK_EVENT_TYPE_TAG_DISMISSED:
	default:
		return
	}
	a.refreshTagsQuiet()
	taskID := taskEvent.GetTaskId()
	a.mu.Lock()
	selected := a.state.Board.Kanban.Selected
	a.mu.Unlock()
	if selected != "" && (taskID == "" || selected == taskID) {
		a.RefreshTaskEventsAsync(selected)
		a.RefreshTaskGraphAsync(selected)
	}
}

// patchSnapshotTaskMove applies a moved delta to the cached snapshot; the
// snapshot has no richer fields to merge.
func patchSnapshotTaskMove(snap *hubclient.BoardSnapshot, taskID, columnID, position string) {
	for i := range snap.Tasks {
		if snap.Tasks[i].ID == taskID {
			snap.Tasks[i].ColumnID = columnID
			if position != "" {
				snap.Tasks[i].Position = position
			}
			return
		}
	}
}

func (a *App) setBoardCursor(eventID string) {
	if eventID == "" {
		return
	}
	a.update(func(s *State) { s.Board.LastEventID = eventID })
}

func (a *App) applyApprovals(items []hubclient.Approval, source Source) {
	prev := a.PendingApprovals()
	a.mu.Lock()
	if a.inbox == nil {
		a.inbox = &approvals.State{}
	}
	a.inbox.SetItems(items)
	if a.pendingApproval != "" {
		if a.inbox.Select(a.pendingApproval) {
			a.pendingApproval = ""
		}
	}
	a.mirrorApprovalsLocked()
	a.state.Approvals.Source = source
	a.state.Approvals.LoadedAt = a.now()
	a.state.Approvals.Err = ""
	a.state.UpdatedAt = a.now()
	notify := a.notifier
	enabled := a.state.NotificationsEnabled
	a.mu.Unlock()
	a.publish()
	if len(items) > prev && notify != nil && enabled {
		go notify(i18n.T("app.name"), i18n.T("approval.inbox.new"))
	}
}

func (a *App) persistBoard(snap hubclient.BoardSnapshot) {
	if a.cache == nil || snap.WorkspaceID == "" {
		return
	}
	a.mu.Lock()
	offline := a.state.Offline
	a.mu.Unlock()
	if offline {
		// Offline is read-only: keep the last live snapshot unchanged.
		return
	}
	go func() {
		ctx, cancel := a.actionContext(5 * time.Second)
		defer cancel()
		// A logout may clear the cache while this write is queued; never write
		// the previous user's board back afterwards.
		if !a.cacheWritesAllowed() {
			return
		}
		if err := a.cache.SaveBoard(ctx, snap); err != nil {
			a.logger.Warn("cache board snapshot failed", "err", err)
		}
	}()
}

// cacheWritesAllowed reports that the app is still signed in. Logout clears
// the cache; a queued persist must not recreate it.
func (a *App) cacheWritesAllowed() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.state.Phase != PhaseLoggedOut
}

func (a *App) persistApprovals(workspaceID string, items []hubclient.Approval) {
	if a.cache == nil {
		return
	}
	a.mu.Lock()
	offline := a.state.Offline
	a.mu.Unlock()
	if offline {
		return
	}
	go func() {
		ctx, cancel := a.actionContext(5 * time.Second)
		defer cancel()
		if !a.cacheWritesAllowed() {
			return
		}
		if err := a.cache.SaveApprovals(ctx, workspaceID, items); err != nil {
			a.logger.Warn("cache approvals failed", "err", err)
		}
	}()
}

func (a *App) startBoardStream(workspaceID string) {
	if a.streams == nil || workspaceID == "" {
		return
	}
	a.mu.Lock()
	if a.rootCtx == nil {
		a.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(a.rootCtx)
	a.boardCancel = cancel
	lastEventID := a.state.Board.LastEventID
	// Cursors are per-topic: a new workspace stream restarts its own broker
	// sequence, so the dependency replay guard starts fresh.
	a.depsCursor = protocol.Cursor{}
	a.mu.Unlock()

	handlers := hubclient.BoardHandlers{
		OnSnapshot: func(snap hubclient.BoardSnapshot) {
			merged := a.applyBoardSnapshot(snap, false)
			a.persistBoard(merged)
			// A snapshot resumes after a replay gap; the selected task's graph
			// may have changed while disconnected, so refresh it once.
			a.mu.Lock()
			selected := a.state.Board.Kanban.Selected
			a.mu.Unlock()
			if selected != "" {
				a.scheduleGraphRefresh(selected)
			}
		},
		OnEvent:  a.applyBoardEvent,
		OnCursor: a.setBoardCursor,
		OnError: func(err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			a.logger.Warn("board stream disconnected", "err", err)
			a.mu.Lock()
			live := a.state.Board.Source == SourceLive
			a.mu.Unlock()
			if !live {
				a.update(func(s *State) { s.Board.Err = err.Error() })
			}
		},
		OnReconnect: func(hint hubclient.ReconnectHint) {
			a.logger.Info("board stream reconnect", "reason", hint.Reason, "retry_after_ms", hint.RetryAfterMS)
		},
	}
	go func() {
		err := a.streams.StreamBoard(ctx, workspaceID, lastEventID, hubclient.StreamConfig{}, handlers)
		if err != nil && !errors.Is(err, context.Canceled) {
			a.logger.Warn("board stream stopped", "workspace", workspaceID, "err", err)
		}
	}()
}

// CancelBoardStream stops the live board subscription (exposed for tests).
func (a *App) CancelBoardStream() { a.cancelBoardStream() }

func (a *App) cancelBoardStream() {
	a.mu.Lock()
	cancel := a.boardCancel
	a.boardCancel = nil
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (a *App) cancelStreams() {
	a.cancelBoardStream()
	a.graphSync.Stop()
	a.mu.Lock()
	cancel := a.sessionCancel
	a.sessionCancel = nil
	a.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// RefreshApprovalsAsync reloads the approval inbox for the active workspace.
// Pending counts flow to the tray through publish().
func (a *App) RefreshApprovalsAsync() {
	go func() {
		if a.approvals == nil {
			return
		}
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		workspaceID := a.currentWorkspace()
		items, err := a.approvals.ListPendingApprovals(ctx, workspaceID)
		if err != nil {
			if hubclient.IsUnauthenticated(err) {
				return
			}
			a.update(func(s *State) {
				if s.Approvals.Err == "" {
					s.Approvals.Err = hubclient.DescribeError(err)
				}
			})
			a.mu.Lock()
			epoch := a.workspaceEpoch
			a.mu.Unlock()
			a.loadCachedApprovals(ctx, workspaceID, epoch)
			return
		}
		a.applyApprovals(items, SourceLive)
		a.persistApprovals(workspaceID, items)
	}()
}
