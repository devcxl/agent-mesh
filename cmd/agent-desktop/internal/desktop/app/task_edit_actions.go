package app

import (
	"strings"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/kanban"
)

// UpdateTask patches a card from the detail editor. Changed fields are applied
// optimistically, then confirmed or rolled back against the Hub. The caller
// passes the full draft; this method sends only fields that differ from the
// card it has.
func (a *App) UpdateTask(taskID, title, description, priority, dueDate, reviewNote string) {
	if a.boardActions == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	title = strings.TrimSpace(title)
	description = strings.TrimSpace(description)
	reviewNote = strings.TrimSpace(reviewNote)
	if workspaceID == "" {
		return
	}
	if title == "" {
		a.update(func(s *State) { s.Banner = i18n.T("board.edit.titleRequired") })
		return
	}
	if len([]rune(title)) > hubclient.MaxTaskTitleLen {
		a.update(func(s *State) { s.Banner = i18n.T("board.edit.titleTooLong", hubclient.MaxTaskTitleLen) })
		return
	}
	if len([]rune(description)) > hubclient.MaxTaskDescriptionLen {
		a.update(func(s *State) { s.Banner = i18n.T("board.edit.descriptionTooLong", hubclient.MaxTaskDescriptionLen) })
		return
	}
	if len([]rune(reviewNote)) > hubclient.MaxReviewNoteLen {
		a.update(func(s *State) { s.Banner = i18n.T("board.edit.reviewTooLong", hubclient.MaxReviewNoteLen) })
		return
	}
	if strings.TrimSpace(priority) == "" {
		priority = "P2"
	}
	normalizedPriority := normalizeTaskPriority(priority)
	if normalizedPriority == "" {
		a.update(func(s *State) { s.Banner = i18n.T("board.edit.invalidPriority") })
		return
	}
	var dueAt time.Time
	dueDate = strings.TrimSpace(dueDate)
	if dueDate != "" {
		parsed, err := time.ParseInLocation("2006-01-02", dueDate, time.Local)
		if err != nil {
			a.update(func(s *State) { s.Banner = i18n.T("board.edit.dueInvalid") })
			return
		}
		dueAt = parsed
	}

	var patch hubclient.UpdateTaskPatch
	a.update(func(s *State) {
		if s.BoardReadOnly() {
			s.Banner = i18n.T("board.edit.offline")
			return
		}
		card := s.Board.Kanban.Card(taskID)
		if card == nil {
			return
		}
		if title != strings.TrimSpace(card.Title) {
			patch.Title = stringPtr(title)
		}
		if description != strings.TrimSpace(card.Description) {
			patch.Description = stringPtr(description)
		}
		if normalizedPriority != card.Priority {
			patch.Priority = stringPtr(normalizedPriority)
		}
		if !dueAt.IsZero() && !sameDueDate(card.DueAt, dueAt) {
			due := dueAt
			patch.DueAt = &due
		} else if dueDate == "" && !card.DueAt.IsZero() {
			patch.ClearDueAt = true
		}
		if reviewNote != strings.TrimSpace(card.ReviewNote) {
			patch.ReviewNote = stringPtr(reviewNote)
		}
		if patch.Empty() {
			s.Banner = i18n.T("board.edit.noChanges")
			return
		}
		card.Title = title
		card.Description = description
		card.Priority = normalizedPriority
		card.ReviewNote = reviewNote
		if !dueAt.IsZero() {
			card.DueAt = dueAt
		} else if patch.ClearDueAt {
			card.DueAt = time.Time{}
		}
		applySnapshotTaskEdit(&s.Board.Snapshot, taskID, card)
		s.Banner = ""
		s.LastError = ""
	})
	if patch.Empty() {
		return
	}
	key := newIdempotencyKey()
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		task, err := a.boardActions.UpdateTask(ctx, workspaceID, taskID, patch, key)
		if err != nil {
			a.update(func(s *State) {
				s.Banner = i18n.T("board.edit.failed", describeBoardError(err))
				s.LastError = describeBoardError(err)
			})
			a.logger.Warn("update task failed", "task", taskID, "err", err)
			a.RefreshBoard()
			return
		}
		var snap hubclient.BoardSnapshot
		a.update(func(s *State) {
			s.Board.Kanban.ApplyTask(task)
			upsertSnapshotTask(&s.Board.Snapshot, task)
			snap = s.Board.Snapshot
			s.Banner = i18n.T("board.edit.saved")
			s.LastError = ""
		})
		a.persistBoard(snap)
		a.RefreshTaskEventsAsync(taskID)
	}()
}

func normalizeTaskPriority(p string) string {
	value := strings.ToUpper(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(p), "TASK_PRIORITY_")))
	switch value {
	case "P0", "P1", "P2", "P3":
		return "TASK_PRIORITY_" + value
	default:
		return ""
	}
}

func sameDueDate(a, b time.Time) bool {
	if a.IsZero() || b.IsZero() {
		return a.IsZero() && b.IsZero()
	}
	return a.UTC().Format("2006-01-02") == b.UTC().Format("2006-01-02")
}

func stringPtr(v string) *string { return &v }

func applySnapshotTaskEdit(snap *hubclient.BoardSnapshot, taskID string, card *kanban.Card) {
	for i := range snap.Tasks {
		if snap.Tasks[i].ID != taskID {
			continue
		}
		snap.Tasks[i].Title = card.Title
		snap.Tasks[i].Description = card.Description
		snap.Tasks[i].Priority = card.Priority
		snap.Tasks[i].ReviewNote = card.ReviewNote
		snap.Tasks[i].DueAt = card.DueAt
		return
	}
}
