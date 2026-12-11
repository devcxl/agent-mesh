// Package kanban holds the desktop board's pure state: columns and cards,
// selection, filters, optimistic drag moves and reconciliation with the Hub's
// board event stream. It has no MyGo or network dependency, so the behaviour
// that matters for drag/drop, WIP limits and rollback is testable headlessly.
//
// The package deliberately owns the client-side ordering (NUMERIC(20,10)
// positions) while the Hub stays authoritative: a move is applied optimistically
// and then either committed on the Hub's reply/event or rolled back.
package kanban

import (
	"sort"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

// Card is one task on the board. It mirrors the fields the desktop displays
// from task.v1.Task; anything absent from the wire snapshot stays empty.
type Card struct {
	ID                string
	ColumnID          string
	Title             string
	Priority          string
	Position          string
	Description       string
	ActiveSessionID   string
	AssigneeAgentID   string
	WorktreeID        string
	ParentTaskID      string
	PreferredDeviceID string
	ReviewNote        string
	Tags              []hubclient.TaskTag
	DueAt             time.Time
	UpdatedAt         time.Time
}

// Column is one ordered list of card ids.
type Column struct {
	ID        string
	Name      string
	Category  string
	IsDefault bool
	WIPLimit  int
	CardIDs   []string
}

// State is the board's view state. The zero value is an empty board.
type State struct {
	BoardID   string
	BoardName string
	Order     []string
	Cols      map[string]*Column
	Cards     map[string]*Card
	Selected  string
	Collapsed map[string]bool
	Filter    Filter

	pending map[string]*Move
	seen    map[string]bool
	seenQ   []string
}

const seenLimit = 1024

// New builds an empty board.
func New() State {
	return State{
		Cols:      map[string]*Column{},
		Cards:     map[string]*Card{},
		Collapsed: map[string]bool{},
		pending:   map[string]*Move{},
		seen:      map[string]bool{},
	}
}

// FromSnapshot builds a fresh board from a Hub snapshot, preserving nothing.
func FromSnapshot(snap hubclient.BoardSnapshot) State {
	s := New()
	s.ApplySnapshot(snap)
	return s
}

// ApplySnapshot replaces columns and cards from the Hub, keeping UI-only state
// (selection, filters, collapsed columns) and dropping optimistic moves
// because the snapshot is authoritative. A selection that no longer exists is
// cleared.
func (s *State) ApplySnapshot(snap hubclient.BoardSnapshot) {
	if s.Cols == nil {
		*s = New()
	}
	s.BoardID = snap.BoardID
	s.BoardName = snap.BoardName
	s.Order = s.Order[:0]
	oldCards := s.Cards
	oldCols := s.Cols
	s.Cols = map[string]*Column{}
	s.Cards = map[string]*Card{}
	for _, col := range snap.Columns {
		c := &Column{
			ID:        col.ID,
			Name:      col.Name,
			Category:  col.Category,
			IsDefault: col.IsDefault,
			WIPLimit:  col.WIPLimit,
		}
		// The compact gateway snapshot omits wip_limit entirely; keep the
		// limit loaded over ConnectRPC rather than silently disabling the WIP
		// hard block.
		if snap.Sparse {
			if old := oldCols[col.ID]; old != nil {
				c.WIPLimit = old.WIPLimit
			}
		}
		s.Cols[col.ID] = c
		s.Order = append(s.Order, col.ID)
	}
	for i := range snap.Tasks {
		t := snap.Tasks[i]
		card := cardFromTask(t)
		if _, ok := s.Cols[card.ColumnID]; !ok {
			continue
		}
		if snap.Sparse {
			if old := oldCards[card.ID]; old != nil {
				mergeCard(card, old)
			}
		}
		s.Cards[card.ID] = card
		col := s.Cols[card.ColumnID]
		col.CardIDs = append(col.CardIDs, card.ID)
	}
	for _, id := range s.Order {
		s.sortColumn(id)
	}
	s.pending = map[string]*Move{}
	if s.Selected != "" && s.Cards[s.Selected] == nil {
		s.Selected = ""
	}
}

// Clone deep-copies the state so App can hand it to views without sharing
// maps or slices.
func (s State) Clone() State {
	out := s
	out.Order = append([]string(nil), s.Order...)
	out.Cols = make(map[string]*Column, len(s.Cols))
	for id, col := range s.Cols {
		cp := *col
		cp.CardIDs = append([]string(nil), col.CardIDs...)
		out.Cols[id] = &cp
	}
	out.Cards = make(map[string]*Card, len(s.Cards))
	for id, card := range s.Cards {
		cp := *card
		cp.Tags = append([]hubclient.TaskTag(nil), card.Tags...)
		out.Cards[id] = &cp
	}
	out.Collapsed = make(map[string]bool, len(s.Collapsed))
	for id, v := range s.Collapsed {
		out.Collapsed[id] = v
	}
	out.Filter = s.Filter.Clone()
	out.pending = make(map[string]*Move, len(s.pending))
	for id, m := range s.pending {
		out.pending[id] = m.clone()
	}
	out.seen = make(map[string]bool, len(s.seen))
	for id, v := range s.seen {
		out.seen[id] = v
	}
	out.seenQ = append([]string(nil), s.seenQ...)
	return out
}

// Columns returns the columns in board order.
func (s State) Columns() []*Column {
	out := make([]*Column, 0, len(s.Order))
	for _, id := range s.Order {
		if col := s.Cols[id]; col != nil {
			out = append(out, col)
		}
	}
	return out
}

// Column returns one column or nil.
func (s State) Column(id string) *Column { return s.Cols[id] }

// Card returns one card or nil.
func (s State) Card(id string) *Card { return s.Cards[id] }

// CardsIn returns the column's cards in order, ignoring filters.
func (s State) CardsIn(columnID string) []*Card {
	col := s.Cols[columnID]
	if col == nil {
		return nil
	}
	out := make([]*Card, 0, len(col.CardIDs))
	for _, id := range col.CardIDs {
		if card := s.Cards[id]; card != nil {
			out = append(out, card)
		}
	}
	return out
}

// VisibleCards returns the column's cards that pass the active filters.
func (s State) VisibleCards(columnID string) []*Card {
	cards := s.CardsIn(columnID)
	if s.Filter.Empty() {
		return cards
	}
	out := cards[:0]
	for _, card := range cards {
		if s.Filter.Match(card) {
			out = append(out, card)
		}
	}
	return out
}

// Count returns the number of cards in a column, filters included.
func (s State) Count(columnID string) int {
	if col := s.Cols[columnID]; col != nil {
		return len(col.CardIDs)
	}
	return 0
}

// TotalCards returns the board-wide card count.
func (s State) TotalCards() int { return len(s.Cards) }

// AtWIPLimit reports whether a limited column already holds its limit.
func (s State) AtWIPLimit(columnID string) bool {
	col := s.Cols[columnID]
	return col != nil && col.WIPLimit > 0 && len(col.CardIDs) >= col.WIPLimit
}

// Select opens a card's detail drawer.
func (s *State) Select(taskID string) {
	if s.Cards[taskID] != nil {
		s.Selected = taskID
	}
}

// ClearSelection closes the detail drawer.
func (s *State) ClearSelection() { s.Selected = "" }

// DetailOpen reports whether the drawer is showing.
func (s State) DetailOpen() bool { return s.Selected != "" }

// SelectedCard returns the card in the drawer, if any.
func (s State) SelectedCard() *Card {
	if s.Selected == "" {
		return nil
	}
	return s.Cards[s.Selected]
}

// IsCollapsed reports whether a column's card list is folded.
func (s State) IsCollapsed(columnID string) bool { return s.Collapsed[columnID] }

// ToggleCollapsed folds or unfolds a column.
func (s *State) ToggleCollapsed(columnID string) {
	if s.Collapsed == nil {
		s.Collapsed = map[string]bool{}
	}
	s.Collapsed[columnID] = !s.Collapsed[columnID]
}

// Children returns the cards whose parent is parentID, in board order.
func (s State) Children(parentID string) []*Card {
	if parentID == "" {
		return nil
	}
	var out []*Card
	for _, col := range s.Columns() {
		for _, id := range col.CardIDs {
			card := s.Cards[id]
			if card != nil && card.ParentTaskID == parentID {
				out = append(out, card)
			}
		}
	}
	return out
}

// sortColumn stably orders a column by position, then by id for deterministic
// output when positions tie or are missing (gateway snapshots omit them).
func (s *State) sortColumn(columnID string) {
	col := s.Cols[columnID]
	if col == nil {
		return
	}
	sort.SliceStable(col.CardIDs, func(i, j int) bool {
		a, b := s.Cards[col.CardIDs[i]], s.Cards[col.CardIDs[j]]
		if a == nil || b == nil {
			return a != nil
		}
		if cmp := hubclient.ComparePositions(a.Position, b.Position); cmp != 0 {
			return cmp < 0
		}
		if a.Position != "" && b.Position != "" {
			return a.ID < b.ID
		}
		return false
	})
}

func cardFromTask(t hubclient.BoardTask) *Card {
	return &Card{
		ID:                t.ID,
		ColumnID:          t.ColumnID,
		Title:             t.Title,
		Priority:          t.Priority,
		Position:          t.Position,
		Description:       t.Description,
		ActiveSessionID:   t.ActiveSessionID,
		AssigneeAgentID:   t.AssigneeAgentID,
		WorktreeID:        t.WorktreeID,
		ParentTaskID:      t.ParentTaskID,
		PreferredDeviceID: t.PreferredDeviceID,
		ReviewNote:        t.ReviewNote,
		Tags:              append([]hubclient.TaskTag(nil), t.Tags...),
		DueAt:             t.DueAt,
		UpdatedAt:         t.UpdatedAt,
	}
}

// mergeCard keeps the rich fields a sparse gateway SSE snapshot omits
// (position, tags, description, …) when the same card was already loaded over
// ConnectRPC. ActiveSessionID and ReviewNote are deliberately NOT backfilled:
// the snapshot may have cleared a finished session or a resubmitted review,
// and resurrecting the old value would leave a permanent stale badge.
func mergeCard(card, old *Card) {
	if old == nil {
		return
	}
	if card.Position == "" {
		card.Position = old.Position
	}
	if card.Description == "" {
		card.Description = old.Description
	}
	if card.AssigneeAgentID == "" {
		card.AssigneeAgentID = old.AssigneeAgentID
	}
	if card.WorktreeID == "" {
		card.WorktreeID = old.WorktreeID
	}
	if card.ParentTaskID == "" {
		card.ParentTaskID = old.ParentTaskID
	}
	if card.PreferredDeviceID == "" {
		card.PreferredDeviceID = old.PreferredDeviceID
	}
	if len(card.Tags) == 0 && len(old.Tags) > 0 {
		card.Tags = append([]hubclient.TaskTag(nil), old.Tags...)
	}
	if card.UpdatedAt.IsZero() {
		card.UpdatedAt = old.UpdatedAt
	}
	if card.DueAt.IsZero() {
		card.DueAt = old.DueAt
	}
}

// removeCardID removes id from ids and reports whether it was present.
func removeCardID(ids []string, id string) ([]string, bool) {
	for i, v := range ids {
		if v == id {
			return append(ids[:i], ids[i+1:]...), true
		}
	}
	return ids, false
}
