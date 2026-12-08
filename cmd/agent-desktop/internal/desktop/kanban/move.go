package kanban

import (
	"errors"
	"fmt"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

// ErrUnknownTask reports a move for a card the board does not hold.
var ErrUnknownTask = errors.New("kanban: unknown task")

// ErrUnknownColumn reports a move into a column the board does not hold.
var ErrUnknownColumn = errors.New("kanban: unknown column")

// ErrNoMove reports that the drop would leave the card where it is.
var ErrNoMove = errors.New("kanban: move does not change the card")

// WIPError is the typed hard block when a human drag would exceed a column's
// WIP limit. The desktop turns it into an explicit override confirmation; it is
// never retried automatically.
type WIPError struct {
	ColumnID   string
	ColumnName string
	Limit      int
	Count      int
}

func (e *WIPError) Error() string {
	return fmt.Sprintf("kanban: column %q at WIP limit %d/%d", e.ColumnName, e.Count, e.Limit)
}

// Move is one optimistic move. Position is the NUMERIC(20,10) value sent to the
// Hub; the snapshot fields let Rollback restore the exact pre-drag order.
type Move struct {
	TaskID       string
	FromColumnID string
	ToColumnID   string
	Position     string
	BeforeTaskID string
	prevColumns  map[string][]string
	prevColumnID string
	prevPosition string
}

func (m *Move) clone() *Move {
	cp := *m
	cp.prevColumns = make(map[string][]string, len(m.prevColumns))
	for id, ids := range m.prevColumns {
		cp.prevColumns[id] = append([]string(nil), ids...)
	}
	return &cp
}

// PendingMove returns the in-flight move for a task, if any.
func (s State) PendingMove(taskID string) *Move { return s.pending[taskID] }

// Pending reports whether a task has an optimistic move awaiting the Hub.
func (s State) Pending(taskID string) bool { return s.pending[taskID] != nil }

// BeginMove applies a drag optimistically. beforeTaskID is the card the dragged
// card is dropped onto (insert before it), or empty to append to the column.
// wipOverride is only true after the user confirmed exceeding the limit; a
// human drag passes false, which hard-blocks with *WIPError.
func (s *State) BeginMove(taskID, targetColumnID, beforeTaskID string, wipOverride bool) (*Move, error) {
	card := s.Cards[taskID]
	if card == nil {
		return nil, fmt.Errorf("%w: %q", ErrUnknownTask, taskID)
	}
	target := s.Cols[targetColumnID]
	if target == nil {
		return nil, fmt.Errorf("%w: %q", ErrUnknownColumn, targetColumnID)
	}
	if beforeTaskID == taskID {
		return nil, ErrNoMove
	}
	if targetColumnID != card.ColumnID {
		if target.WIPLimit > 0 && len(target.CardIDs) >= target.WIPLimit && !wipOverride {
			return nil, &WIPError{
				ColumnID:   target.ID,
				ColumnName: target.Name,
				Limit:      target.WIPLimit,
				Count:      len(target.CardIDs),
			}
		}
	}

	move := &Move{
		TaskID:       taskID,
		FromColumnID: card.ColumnID,
		ToColumnID:   targetColumnID,
		BeforeTaskID: beforeTaskID,
		prevColumns:  map[string][]string{},
		prevColumnID: card.ColumnID,
		prevPosition: card.Position,
	}

	src := s.Cols[card.ColumnID]
	if src != nil {
		move.prevColumns[src.ID] = append([]string(nil), src.CardIDs...)
		ids, _ := removeCardID(src.CardIDs, taskID)
		src.CardIDs = ids
	}
	if _, ok := move.prevColumns[targetColumnID]; !ok {
		move.prevColumns[targetColumnID] = append([]string(nil), target.CardIDs...)
	}

	idx := len(target.CardIDs)
	if beforeTaskID != "" {
		for i, id := range target.CardIDs {
			if id == beforeTaskID {
				idx = i
				break
			}
		}
	}
	prevPos := ""
	if idx > 0 {
		if prev := s.Cards[target.CardIDs[idx-1]]; prev != nil {
			prevPos = prev.Position
		}
	}
	nextPos := ""
	if idx < len(target.CardIDs) {
		if next := s.Cards[target.CardIDs[idx]]; next != nil {
			nextPos = next.Position
		}
	}
	position, err := hubclient.PositionBetween(prevPos, nextPos)
	if err != nil {
		// Put the card back before reporting: the board needs a refresh.
		s.restoreColumns(move)
		return nil, err
	}

	target.CardIDs = append(target.CardIDs, "")
	copy(target.CardIDs[idx+1:], target.CardIDs[idx:])
	target.CardIDs[idx] = taskID
	card.ColumnID = targetColumnID
	card.Position = position
	move.Position = position
	s.pending[taskID] = move
	return move, nil
}

// CommitMove settles an optimistic move after the Hub accepted it.
func (s *State) CommitMove(taskID string) {
	delete(s.pending, taskID)
}

// RollbackMove restores the exact pre-drag column order and card position.
func (s *State) RollbackMove(taskID string) {
	move := s.pending[taskID]
	if move == nil {
		return
	}
	s.restoreColumns(move)
	delete(s.pending, taskID)
}

func (s *State) restoreColumns(move *Move) {
	for colID, ids := range move.prevColumns {
		if col := s.Cols[colID]; col != nil {
			col.CardIDs = append([]string(nil), ids...)
		}
	}
	if card := s.Cards[move.TaskID]; card != nil {
		card.ColumnID = move.prevColumnID
		card.Position = move.prevPosition
	}
}

// ApplyTask replaces a card from a Hub upsert, relocating it when its column or
// position changed. It settles a matching pending move.
func (s *State) ApplyTask(t hubclient.BoardTask) {
	if s.Cards == nil {
		*s = New()
	}
	if t.ID == "" {
		return
	}
	if s.Cols[t.ColumnID] == nil {
		return
	}
	card := cardFromTask(t)
	s.Cards[t.ID] = card
	for _, col := range s.Cols {
		col.CardIDs, _ = removeCardID(col.CardIDs, card.ID)
	}
	col := s.Cols[card.ColumnID]
	col.CardIDs = append(col.CardIDs, card.ID)
	if move := s.pending[card.ID]; move != nil && card.ColumnID == move.ToColumnID {
		delete(s.pending, card.ID)
	}
	for id := range s.Cols {
		s.sortColumn(id)
	}
}

// RemoveCard drops a card from the board, as an archive delta or confirm does.
func (s *State) RemoveCard(taskID string) {
	card := s.Cards[taskID]
	if card == nil {
		return
	}
	if col := s.Cols[card.ColumnID]; col != nil {
		col.CardIDs, _ = removeCardID(col.CardIDs, taskID)
	}
	delete(s.Cards, taskID)
	delete(s.pending, taskID)
	if s.Selected == taskID {
		s.Selected = ""
	}
}
