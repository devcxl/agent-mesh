package app

import (
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/i18n"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/kanban"
)

// AddTaskTag links one vocabulary tag to the card as a manual user action.
// The card is updated optimistically so the chip appears immediately; a Hub
// rejection rolls it back and refreshes the board.
func (a *App) AddTaskTag(taskID, tagID string) {
	if a.tagging == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	if workspaceID == "" || taskID == "" || tagID == "" {
		return
	}
	var duplicate, archived bool
	opSeq := a.beginTagOp(taskID, tagID)
	a.update(func(s *State) {
		if s.BoardReadOnly() {
			s.Tags.Notice = i18n.T("board.notice.tagOffline")
			return
		}
		card := s.Board.Kanban.Card(taskID)
		if card == nil {
			return
		}
		for _, existing := range card.Tags {
			if existing.ID == tagID {
				duplicate = true
				return
			}
		}
		var tag hubclient.Tag
		known := false
		for _, candidate := range s.Tags.Vocabulary {
			if candidate.ID == tagID {
				tag, known = candidate, true
				break
			}
		}
		if known && tag.Archived {
			archived = true
			return
		}
		link := hubclient.TaskTag{ID: tagID, Name: tag.Name, Color: tag.Color, Source: "TAG_SOURCE_USER"}
		card.Tags = append(card.Tags, link)
		setSnapshotTaskTag(&s.Board.Snapshot, taskID, link, true)
		s.Tags.Notice = ""
	})
	switch {
	case duplicate:
		a.update(func(s *State) { s.Tags.Notice = i18n.T("board.notice.tagDuplicate") })
		return
	case archived:
		a.update(func(s *State) { s.Tags.Notice = i18n.T("board.notice.tagArchived") })
		return
	}
	key := newIdempotencyKey()
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		res, err := a.tagging.AddTaskTag(ctx, workspaceID, taskID, tagID, key)
		if err != nil {
			latest := a.isLatestTagOp(taskID, tagID, opSeq)
			a.update(func(s *State) {
				if hubclient.IsTagArchived(err) {
					s.Tags.Notice = i18n.T("board.notice.tagArchived")
				} else {
					s.Tags.Notice = i18n.T("board.notice.tagAddFailed", describeActionError(err))
				}
				if latest {
					rollbackTaskTag(&s.Board.Snapshot, s.Board.Kanban.Card(taskID), tagID)
				}
			})
			a.logger.Warn("add task tag failed", "task", taskID, "tag", tagID, "err", err)
			a.refreshTagsQuiet()
			return
		}
		latest := a.isLatestTagOp(taskID, tagID, opSeq)
		a.update(func(s *State) {
			// A remove requested after this add wins the ordering race.
			if !latest {
				return
			}
			if card := s.Board.Kanban.Card(taskID); card != nil {
				upsertCardTag(card, res.Tag)
				replaceSnapshotTaskTag(&s.Board.Snapshot, taskID, res.Tag)
			}
			ensureSnapshotTag(&s.Board.Snapshot, res.Tag)
			s.Tags.Notice = i18n.T("board.notice.tagAdded", res.Tag.Name)
		})
		a.refreshTagsQuiet()
	}()
}

// RemoveTaskTag unlinks one tag from the card as a manual user action.
func (a *App) RemoveTaskTag(taskID, tagID string) {
	if a.tagging == nil {
		return
	}
	workspaceID := a.currentWorkspace()
	if workspaceID == "" || taskID == "" || tagID == "" {
		return
	}
	var name string
	opSeq := a.beginTagOp(taskID, tagID)
	a.update(func(s *State) {
		if s.BoardReadOnly() {
			s.Tags.Notice = i18n.T("board.notice.tagOffline")
			return
		}
		card := s.Board.Kanban.Card(taskID)
		if card == nil {
			return
		}
		name = tagLabel(card.Tags, tagID)
		removeCardTag(card, tagID)
		setSnapshotTaskTag(&s.Board.Snapshot, taskID, hubclient.TaskTag{ID: tagID}, false)
		s.Tags.Notice = ""
	})
	key := newIdempotencyKey()
	go func() {
		ctx, cancel := a.actionContext(20 * time.Second)
		defer cancel()
		res, err := a.tagging.RemoveTaskTag(ctx, workspaceID, taskID, tagID, key)
		if err != nil {
			a.update(func(s *State) {
				s.Tags.Notice = i18n.T("board.notice.tagRemoveFailed", describeActionError(err))
			})
			a.logger.Warn("remove task tag failed", "task", taskID, "tag", tagID, "err", err)
			a.refreshTagsQuiet()
			return
		}
		latest := a.isLatestTagOp(taskID, tagID, opSeq)
		a.update(func(s *State) {
			if !latest {
				return
			}
			if card := s.Board.Kanban.Card(taskID); card != nil {
				removeCardTag(card, tagID)
			}
			setSnapshotTaskTag(&s.Board.Snapshot, taskID, hubclient.TaskTag{ID: tagID}, false)
			if name == "" {
				name = shortTaskTag(res.TagID)
			}
			if res.Removed {
				s.Tags.Notice = i18n.T("board.notice.tagRemoved", name)
			} else {
				s.Tags.Notice = i18n.T("board.notice.tagAbsent")
			}
		})
		a.refreshTagsQuiet()
	}()
}

func setSnapshotTaskTag(snap *hubclient.BoardSnapshot, taskID string, tag hubclient.TaskTag, add bool) {
	for i := range snap.Tasks {
		if snap.Tasks[i].ID != taskID {
			continue
		}
		next := snap.Tasks[i].Tags[:0]
		for _, existing := range snap.Tasks[i].Tags {
			if existing.ID == tag.ID {
				continue
			}
			next = append(next, existing)
		}
		if add {
			next = append(next, tag)
		}
		snap.Tasks[i].Tags = next
		return
	}
}

func ensureSnapshotTag(snap *hubclient.BoardSnapshot, tag hubclient.TaskTag) {
	if tag.ID == "" {
		return
	}
	for _, existing := range snap.Tags {
		if existing.ID == tag.ID {
			return
		}
	}
	snap.Tags = append(snap.Tags, hubclient.TaskTag{ID: tag.ID, Name: tag.Name, Color: tag.Color})
}

func replaceSnapshotTaskTag(snap *hubclient.BoardSnapshot, taskID string, tag hubclient.TaskTag) {
	for i := range snap.Tasks {
		if snap.Tasks[i].ID != taskID {
			continue
		}
		for j := range snap.Tasks[i].Tags {
			if snap.Tasks[i].Tags[j].ID == tag.ID {
				snap.Tasks[i].Tags[j] = tag
				return
			}
		}
		snap.Tasks[i].Tags = append(snap.Tasks[i].Tags, tag)
		return
	}
}

func (a *App) beginTagOp(taskID, tagID string) uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tagSeq++
	if a.tagOps == nil {
		a.tagOps = map[string]uint64{}
	}
	a.tagOps[tagOpKey(taskID, tagID)] = a.tagSeq
	return a.tagSeq
}

func (a *App) isLatestTagOp(taskID, tagID string, seq uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.tagOps[tagOpKey(taskID, tagID)] == seq
}

func tagOpKey(taskID, tagID string) string { return taskID + "\x00" + tagID }

func upsertCardTag(card *kanban.Card, tag hubclient.TaskTag) {
	for i := range card.Tags {
		if card.Tags[i].ID == tag.ID {
			card.Tags[i] = tag
			return
		}
	}
	card.Tags = append(card.Tags, tag)
}

func removeCardTag(card *kanban.Card, tagID string) {
	out := card.Tags[:0]
	for _, tag := range card.Tags {
		if tag.ID == tagID {
			continue
		}
		out = append(out, tag)
	}
	card.Tags = out
}

func rollbackTaskTag(snap *hubclient.BoardSnapshot, card *kanban.Card, tagID string) {
	if card != nil {
		removeCardTag(card, tagID)
	}
	setSnapshotTaskTag(snap, cardID(card), hubclient.TaskTag{ID: tagID}, false)
}

func cardID(card *kanban.Card) string {
	if card == nil {
		return ""
	}
	return card.ID
}

func tagLabel(tags []hubclient.TaskTag, tagID string) string {
	for _, tag := range tags {
		if tag.ID == tagID {
			return tag.Name
		}
	}
	return ""
}

func shortTaskTag(tagID string) string {
	if len(tagID) > 8 {
		return tagID[:8]
	}
	return tagID
}
