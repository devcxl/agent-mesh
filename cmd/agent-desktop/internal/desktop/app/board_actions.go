package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/kanban"
)

// BoardActionsAPI is the board's write surface. It is separate from BoardAPI so
// tests and offline runs can leave writes unconfigured (the board is then
// read-only).
type BoardActionsAPI interface {
	MoveTask(ctx context.Context, workspaceID, taskID, targetColumnID, position string, wipOverride bool, idempotencyKey string) (hubclient.MoveTaskResult, error)
	StartTaskSession(ctx context.Context, workspaceID, taskID, agentID, worktreeID, preferredDeviceID, maxBudgetUSD, idempotencyKey, overrideToken, overrideNote string) (hubclient.StartTaskSessionResult, error)
	ArchiveTask(ctx context.Context, workspaceID, taskID string, unarchive bool, idempotencyKey string) (hubclient.BoardTask, error)
	ListTaskEvents(ctx context.Context, workspaceID, taskID, pageToken string) (hubclient.TaskEventPage, error)
	CreateTask(ctx context.Context, in hubclient.CreateTaskInput) (hubclient.BoardTask, error)
	UpdateTask(ctx context.Context, workspaceID, taskID string, patch hubclient.UpdateTaskPatch, idempotencyKey string) (hubclient.BoardTask, error)
}

// SelectTask opens a card's detail drawer and loads its event timeline and
// task graph (dependencies, subtasks, review gate).
func (a *App) SelectTask(taskID string) {
	a.update(func(s *State) {
		s.Board.Kanban.Select(taskID)
		s.Board.Events = TaskEventsState{TaskID: taskID, Loading: taskID != ""}
		s.TaskGraph = TaskGraphState{TaskID: taskID, Loading: taskID != ""}
	})
	if taskID != "" {
		a.RefreshTaskEventsAsync(taskID)
		a.RefreshTaskGraphAsync(taskID)
		a.refreshTagsQuiet()
	}
}

// CloseTaskDetail closes the drawer.
func (a *App) CloseTaskDetail() {
	a.update(func(s *State) {
		s.Board.Kanban.ClearSelection()
		s.Board.Events = TaskEventsState{}
		s.TaskGraph = TaskGraphState{}
	})
}

// ToggleTagFilter adds or removes a toolbar tag chip.
func (a *App) ToggleTagFilter(tagID string) {
	a.update(func(s *State) { s.Board.Kanban.ToggleTagFilter(tagID) })
}

// ToggleUnlabeledFilter flips the "Unlabeled" filter.
func (a *App) ToggleUnlabeledFilter() {
	a.update(func(s *State) { s.Board.Kanban.ToggleUnlabeledFilter() })
}

// ToggleColumnCollapsed folds or unfolds a kanban column.
func (a *App) ToggleColumnCollapsed(columnID string) {
	a.update(func(s *State) { s.Board.Kanban.ToggleCollapsed(columnID) })
}

// MoveTask is the drag/drop entry point: it applies the move optimistically,
// then calls the Hub and rolls back with a banner on failure. A WIP rejection
// hard-blocks and asks for explicit confirmation.
func (a *App) MoveTask(taskID, targetColumnID, beforeTaskID string) {
	a.moveTask(taskID, targetColumnID, beforeTaskID, false)
}

// MoveTaskOverride repeats a move after the user confirmed a WIP override.
func (a *App) MoveTaskOverride(taskID, targetColumnID, beforeTaskID string) {
	a.moveTask(taskID, targetColumnID, beforeTaskID, true)
}

func (a *App) moveTask(taskID, targetColumnID, beforeTaskID string, wipOverride bool) {
	if a.boardActions == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	if workspaceID == "" {
		return
	}
	var move *kanban.Move
	a.update(func(s *State) {
		if s.BoardReadOnly() {
			s.Banner = i18n.T("board.notice.offlineMove")
			return
		}
		card := s.Board.Kanban.Card(taskID)
		if card == nil {
			return
		}
		m, err := s.Board.Kanban.BeginMove(taskID, targetColumnID, beforeTaskID, wipOverride)
		if err != nil {
			var wip *kanban.WIPError
			if errors.As(err, &wip) {
				s.Board.Dialog = &BoardDialog{
					Kind:           DialogWIPOverride,
					TaskID:         taskID,
					TaskTitle:      card.Title,
					TargetColumnID: targetColumnID,
					BeforeTaskID:   beforeTaskID,
					WIPLimit:       wip.Limit,
					WIPCount:       wip.Count,
				}
				s.Banner = i18n.T("board.notice.wipLimit", wip.ColumnName, wip.Count, wip.Limit)
				return
			}
			if !errors.Is(err, kanban.ErrNoMove) {
				s.Banner = i18n.T("board.notice.moveFailed", err.Error())
			}
			return
		}
		move = m
		s.Banner = ""
		s.LastError = ""
	})
	if move == nil {
		return
	}
	idempotencyKey := newIdempotencyKey()
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		res, err := a.boardActions.MoveTask(ctx, workspaceID, taskID, targetColumnID, move.Position, wipOverride, idempotencyKey)
		if err != nil {
			a.update(func(s *State) {
				s.Board.Kanban.RollbackMove(taskID)
				s.Banner = i18n.T("board.notice.moveRollback")
				s.LastError = describeBoardError(err)
			})
			a.logger.Warn("board move failed", "task", taskID, "err", err)
			return
		}
		var snap hubclient.BoardSnapshot
		a.update(func(s *State) {
			s.Board.Kanban.CommitMove(taskID)
			s.Board.Kanban.ApplyTask(res.Task)
			upsertSnapshotTask(&s.Board.Snapshot, res.Task)
			snap = s.Board.Snapshot
			if res.AutoStarted && res.StartedSessionID != "" {
				s.Banner = i18n.T("board.notice.sessionStarted", res.StartedSessionID)
			}
		})
		if res.AutoStarted && res.StartedSessionID != "" {
			req := handoffRequest{
				WorkspaceID: workspaceID,
				TaskID:      taskID,
				SessionID:   res.StartedSessionID,
				WorktreeID:  res.WorktreeID,
				DeviceID:    res.DeviceID,
			}
			if req.WorktreeID == "" {
				req.WorktreeID = res.Task.WorktreeID
			}
			if res.Queued {
				a.recordQueuedHandoff(req, res.QueueReason)
			} else {
				a.startHandoff(req, false)
			}
		}
		a.persistBoard(snap)
	}()
}

// RequestRunTask fills the confirmation dialog for "Run with Agent".
func (a *App) RequestRunTask(taskID string) {
	a.update(func(s *State) {
		card := s.Board.Kanban.Card(taskID)
		if card == nil {
			return
		}
		s.Board.Dialog = &BoardDialog{
			Kind:              DialogRunTask,
			TaskID:            taskID,
			TaskTitle:         card.Title,
			AgentID:           card.AssigneeAgentID,
			WorktreeID:        card.WorktreeID,
			PreferredDeviceID: card.PreferredDeviceID,
		}
	})
}

// RequestArchiveTask fills the confirmation dialog for "Archive".
func (a *App) RequestArchiveTask(taskID string) {
	a.update(func(s *State) {
		card := s.Board.Kanban.Card(taskID)
		if card == nil {
			return
		}
		s.Board.Dialog = &BoardDialog{Kind: DialogArchiveTask, TaskID: taskID, TaskTitle: card.Title}
	})
}

// CancelBoardDialog dismisses a confirmation.
func (a *App) CancelBoardDialog() {
	a.update(func(s *State) { s.Board.Dialog = nil })
}

// ConfirmBoardDialog runs the pending confirmation.
func (a *App) ConfirmBoardDialog() {
	var dialog BoardDialog
	a.update(func(s *State) {
		if s.Board.Dialog == nil {
			return
		}
		dialog = *s.Board.Dialog
		s.Board.Dialog = nil
	})
	switch dialog.Kind {
	case DialogWIPOverride:
		a.moveTask(dialog.TaskID, dialog.TargetColumnID, dialog.BeforeTaskID, true)
	case DialogRunTask:
		a.startTaskSession(dialog)
	case DialogStartOverride:
		a.startTaskSession(dialog)
	case DialogArchiveTask:
		a.archiveTask(dialog.TaskID)
	}
}

func (a *App) startTaskSession(dialog BoardDialog) {
	if a.boardActions == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	idempotencyKey := newIdempotencyKey()
	go func() {
		ctx, cancel := a.actionContext(45 * time.Second)
		defer cancel()
		res, err := a.boardActions.StartTaskSession(ctx, workspaceID, dialog.TaskID, dialog.AgentID, dialog.WorktreeID, dialog.PreferredDeviceID, "", idempotencyKey, dialog.OverrideToken, dialog.OverrideNote)
		if err != nil {
			a.update(func(s *State) {
				if hubclient.IsStartBlocked(err) {
					s.Banner = i18n.T("board.notice.blockedStart")
				} else {
					s.Banner = i18n.T("board.notice.startFailed", describeBoardError(err))
				}
				s.LastError = describeBoardError(err)
			})
			return
		}
		var snap hubclient.BoardSnapshot
		sessionID := res.SessionID
		switch {
		case res.Reused:
			if res.ExistingSessionID != "" {
				sessionID = res.ExistingSessionID
			}
			a.update(func(s *State) {
				s.Board.Kanban.ApplyTask(res.Task)
				upsertSnapshotTask(&s.Board.Snapshot, res.Task)
				s.TaskGraph.OverrideNote = ""
				snap = s.Board.Snapshot
				if res.Queued && dialog.TaskID != "" && sessionID != "" {
					queued := make(map[string]string, len(s.Board.Queued)+1)
					for taskID, queuedSessionID := range s.Board.Queued {
						queued[taskID] = queuedSessionID
					}
					queued[dialog.TaskID] = sessionID
					s.Board.Queued = queued
				}
				s.Banner = i18n.T("board.notice.reused", sessionID)
			})
		case res.Queued:
			if res.QueuedSessionID != "" {
				sessionID = res.QueuedSessionID
			}
			a.update(func(s *State) {
				s.Board.Kanban.ApplyTask(res.Task)
				upsertSnapshotTask(&s.Board.Snapshot, res.Task)
				s.TaskGraph.OverrideNote = ""
				snap = s.Board.Snapshot
				queued := make(map[string]string, len(s.Board.Queued)+1)
				for taskID, queuedSessionID := range s.Board.Queued {
					queued[taskID] = queuedSessionID
				}
				if dialog.TaskID != "" && sessionID != "" {
					queued[dialog.TaskID] = sessionID
				}
				s.Board.Queued = queued
				if res.QueueReason != "" {
					s.Banner = i18n.T("board.notice.queuedReason", res.QueueReason)
				} else {
					s.Banner = i18n.T("board.notice.queued")
				}
			})
		default:
			a.update(func(s *State) {
				s.Board.Kanban.ApplyTask(res.Task)
				upsertSnapshotTask(&s.Board.Snapshot, res.Task)
				s.TaskGraph.OverrideNote = ""
				snap = s.Board.Snapshot
				s.Banner = i18n.T("board.notice.started", sessionID)
			})
		}
		a.persistBoard(snap)
		handoff := handoffRequest{
			WorkspaceID: workspaceID,
			TaskID:      dialog.TaskID,
			SessionID:   sessionID,
			WorktreeID:  res.WorktreeID,
			DeviceID:    res.DeviceID,
		}
		if handoff.WorktreeID == "" {
			handoff.WorktreeID = res.Task.WorktreeID
		}
		if res.Queued {
			a.recordQueuedHandoff(handoff, res.QueueReason)
		} else {
			a.startHandoff(handoff, false)
		}
		a.RefreshTaskGraphAsync(dialog.TaskID)
		// A brand-new queued run has no live transcript yet; a reused session
		// (including a reused queued one) exists and should be opened.
		if !res.Queued || res.Reused {
			if sessionID != "" {
				a.FocusSession(sessionID)
			}
		}
	}()
}

func (a *App) archiveTask(taskID string) {
	if a.boardActions == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	idempotencyKey := newIdempotencyKey()
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		task, err := a.boardActions.ArchiveTask(ctx, workspaceID, taskID, false, idempotencyKey)
		if err != nil {
			a.update(func(s *State) {
				s.Banner = i18n.T("board.notice.archiveFailed", describeBoardError(err))
				s.LastError = describeBoardError(err)
			})
			return
		}
		id := task.ID
		if id == "" {
			id = taskID
		}
		var snap hubclient.BoardSnapshot
		a.update(func(s *State) {
			s.Board.Kanban.RemoveCard(id)
			removeSnapshotTask(&s.Board.Snapshot, id)
			snap = s.Board.Snapshot
			if s.Board.Events.TaskID == id {
				s.Board.Events = TaskEventsState{}
			}
			s.Banner = i18n.T("board.notice.archived")
		})
		a.persistBoard(snap)
	}()
}

// RefreshTaskEventsAsync reloads the selected task's timeline from the top.
func (a *App) RefreshTaskEventsAsync(taskID string) {
	if taskID == "" {
		return
	}
	a.loadTaskEvents(taskID, "")
}

// LoadMoreTaskEvents appends the next page of the selected task's timeline.
func (a *App) LoadMoreTaskEvents() {
	a.mu.Lock()
	taskID := a.state.Board.Events.TaskID
	token := a.state.Board.Events.NextPageToken
	a.mu.Unlock()
	if taskID == "" || token == "" {
		return
	}
	a.loadTaskEvents(taskID, token)
}

func (a *App) loadTaskEvents(taskID, pageToken string) {
	if a.boardActions == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	a.update(func(s *State) {
		if s.Board.Events.TaskID != taskID {
			s.Board.Events = TaskEventsState{TaskID: taskID}
		}
		s.Board.Events.Loading = true
		s.Board.Events.Err = ""
	})
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		page, err := a.boardActions.ListTaskEvents(ctx, workspaceID, taskID, pageToken)
		if err != nil {
			a.update(func(s *State) {
				if s.Board.Events.TaskID == taskID {
					s.Board.Events.Loading = false
					s.Board.Events.Err = describeBoardError(err)
				}
			})
			return
		}
		a.update(func(s *State) {
			if s.Board.Events.TaskID != taskID {
				return
			}
			s.Board.Events.Loading = false
			if pageToken == "" {
				s.Board.Events.Items = page.Events
			} else {
				s.Board.Events.Items = append(s.Board.Events.Items, page.Events...)
			}
			s.Board.Events.NextPageToken = page.NextPageToken
		})
	}()
}

// QuickCreateTask creates a card from the toolbar dialog. The create dialog is
// UI-local; errors surface as a banner.
func (a *App) QuickCreateTask(columnID, title, description, priority string) {
	if a.boardActions == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	title = strings.TrimSpace(title)
	if workspaceID == "" || columnID == "" || title == "" {
		a.update(func(s *State) { s.Banner = i18n.T("board.notice.createRequired") })
		return
	}
	in := hubclient.CreateTaskInput{
		WorkspaceID:    workspaceID,
		ColumnID:       columnID,
		Title:          title,
		Description:    description,
		Priority:       priority,
		IdempotencyKey: newIdempotencyKey(),
	}
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		task, err := a.boardActions.CreateTask(ctx, in)
		if err != nil {
			a.update(func(s *State) { s.Banner = i18n.T("board.notice.createFailed", describeBoardError(err)) })
			return
		}
		var snap hubclient.BoardSnapshot
		a.update(func(s *State) {
			s.Board.Kanban.ApplyTask(task)
			upsertSnapshotTask(&s.Board.Snapshot, task)
			snap = s.Board.Snapshot
			s.Banner = ""
		})
		a.persistBoard(snap)
	}()
}

// RefreshBoard reloads the board and the selected task timeline.
func (a *App) RefreshBoard() {
	a.RefreshAsync()
	a.mu.Lock()
	taskID := a.state.Board.Kanban.Selected
	a.mu.Unlock()
	if taskID != "" {
		a.RefreshTaskEventsAsync(taskID)
	}
}

func describeBoardError(err error) string {
	if err == nil {
		return ""
	}
	if hubclient.IsWIPLimitExceeded(err) {
		return i18n.T("board.notice.wipTarget")
	}
	return hubclient.DescribeError(err)
}

func upsertSnapshotTask(snap *hubclient.BoardSnapshot, task hubclient.BoardTask) {
	if task.ID == "" {
		return
	}
	for i := range snap.Tasks {
		if snap.Tasks[i].ID == task.ID {
			snap.Tasks[i] = task
			return
		}
	}
	snap.Tasks = append(snap.Tasks, task)
}

func removeSnapshotTask(snap *hubclient.BoardSnapshot, taskID string) {
	for i := range snap.Tasks {
		if snap.Tasks[i].ID == taskID {
			snap.Tasks = append(snap.Tasks[:i], snap.Tasks[i+1:]...)
			return
		}
	}
}

func newIdempotencyKey() string {
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("desktop-%d", time.Now().UnixNano())
	}
	return "desktop-" + hex.EncodeToString(buf[:])
}
