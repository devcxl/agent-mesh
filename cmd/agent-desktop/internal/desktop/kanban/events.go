package kanban

import (
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

// EventType is the board delta family the state reconciles.
type EventType string

const (
	// EventTaskUpserted carries a full task and is applied as a replace.
	EventTaskUpserted EventType = "task.upserted"
	// EventTaskMoved carries ids and the new position only.
	EventTaskMoved EventType = "task.moved"
)

// Event is one board delta in client terms. ID deduplicates replayed events.
type Event struct {
	ID           string
	Type         EventType
	Task         hubclient.BoardTask
	TaskID       string
	FromColumnID string
	ToColumnID   string
	Position     string
}

// EventFromBoardEvent maps a hubclient delta to a kanban event.
func EventFromBoardEvent(ev hubclient.BoardEvent) (Event, bool) {
	if ev.Move != nil {
		return Event{
			ID:           ev.EventID,
			Type:         EventTaskMoved,
			TaskID:       ev.Move.TaskID,
			FromColumnID: ev.Move.FromColumnID,
			ToColumnID:   ev.Move.ToColumnID,
			Position:     ev.Move.Position,
		}, true
	}
	if ev.Task != nil {
		return Event{
			ID:   ev.EventID,
			Type: EventTaskUpserted,
			Task: hubclient.BoardTaskFromProto(ev.Task),
		}, true
	}
	return Event{}, false
}

// ApplyEvent reconciles one delta with the board. It returns false for a
// duplicate event id (replay) or a delta it cannot apply. Applying the same
// delta twice without an id is also idempotent because both branches set the
// card to the same column/position.
func (s *State) ApplyEvent(ev Event) bool {
	if s.Cards == nil {
		*s = New()
	}
	if ev.ID != "" {
		if s.seen == nil {
			s.seen = map[string]bool{}
		}
		if s.seen[ev.ID] {
			return false
		}
		s.markSeen(ev.ID)
	}
	switch ev.Type {
	case EventTaskUpserted:
		if ev.Task.ID == "" {
			return false
		}
		s.ApplyTask(ev.Task)
		return true
	case EventTaskMoved:
		card := s.Cards[ev.TaskID]
		if card == nil || s.Cols[ev.ToColumnID] == nil {
			return false
		}
		for _, col := range s.Cols {
			col.CardIDs, _ = removeCardID(col.CardIDs, card.ID)
		}
		card.ColumnID = ev.ToColumnID
		card.Position = ev.Position
		dst := s.Cols[ev.ToColumnID]
		dst.CardIDs = append(dst.CardIDs, card.ID)
		s.sortColumn(dst.ID)
		if move := s.pending[card.ID]; move != nil && card.ColumnID == move.ToColumnID {
			delete(s.pending, card.ID)
		}
		return true
	default:
		return false
	}
}

// ApplyBoardEvent maps and applies a hubclient board delta.
func (s *State) ApplyBoardEvent(ev hubclient.BoardEvent) bool {
	mapped, ok := EventFromBoardEvent(ev)
	if !ok {
		return false
	}
	return s.ApplyEvent(mapped)
}

func (s *State) markSeen(id string) {
	s.seen[id] = true
	s.seenQ = append(s.seenQ, id)
	if len(s.seenQ) > seenLimit {
		old := s.seenQ[0]
		s.seenQ = s.seenQ[1:]
		delete(s.seen, old)
	}
}
