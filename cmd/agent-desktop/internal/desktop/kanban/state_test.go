package kanban

import (
	"errors"
	"testing"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
)

func testBoard() State {
	return FromSnapshot(hubclient.BoardSnapshot{
		BoardID:   "b1",
		BoardName: "Delivery",
		Columns: []hubclient.BoardColumn{
			{ID: "c1", Name: "Ready"},
			{ID: "c2", Name: "Review", WIPLimit: 3},
		},
		Tasks: []hubclient.BoardTask{
			{ID: "a", ColumnID: "c1", Title: "A", Position: "1000.0000000000"},
			{ID: "b", ColumnID: "c1", Title: "B", Position: "2000.0000000000"},
			{ID: "c", ColumnID: "c2", Title: "C", Position: "1000.0000000000", Tags: []hubclient.TaskTag{{ID: "t1", Name: "bug"}}},
			{ID: "d", ColumnID: "c2", Title: "D", Position: "2000.0000000000", ParentTaskID: "a"},
		},
	})
}

func columnOrder(s *State, columnID string) []string {
	col := s.Column(columnID)
	if col == nil {
		return nil
	}
	return append([]string(nil), col.CardIDs...)
}

func equalIDs(got []string, want ...string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestBeginMoveAcrossColumnsComputesMidpoint(t *testing.T) {
	s := testBoard()
	move, err := s.BeginMove("b", "c2", "d", false)
	if err != nil {
		t.Fatal(err)
	}
	if move.Position != "1500.0000000000" {
		t.Fatalf("position = %q", move.Position)
	}
	if !equalIDs(columnOrder(&s, "c1"), "a") {
		t.Fatalf("source = %v", columnOrder(&s, "c1"))
	}
	if !equalIDs(columnOrder(&s, "c2"), "c", "b", "d") {
		t.Fatalf("target = %v", columnOrder(&s, "c2"))
	}
	if !s.Pending("b") {
		t.Fatal("move should be pending")
	}
	s.CommitMove("b")
	if s.Pending("b") {
		t.Fatal("commit should settle the move")
	}
}

func TestBeginMoveWithinColumnAndAppend(t *testing.T) {
	s := testBoard()
	if _, err := s.BeginMove("b", "c1", "a", false); err != nil {
		t.Fatal(err)
	}
	if !equalIDs(columnOrder(&s, "c1"), "b", "a") {
		t.Fatalf("order = %v", columnOrder(&s, "c1"))
	}

	s = testBoard()
	if _, err := s.BeginMove("a", "c1", "", false); err != nil {
		t.Fatal(err)
	}
	if !equalIDs(columnOrder(&s, "c1"), "b", "a") {
		t.Fatalf("append order = %v", columnOrder(&s, "c1"))
	}
}

func TestBeginMoveRejectsSelf(t *testing.T) {
	s := testBoard()
	if _, err := s.BeginMove("a", "c1", "a", false); !errors.Is(err, ErrNoMove) {
		t.Fatalf("expected ErrNoMove, got %v", err)
	}
	if _, err := s.BeginMove("missing", "c1", "", false); !errors.Is(err, ErrUnknownTask) {
		t.Fatalf("expected ErrUnknownTask, got %v", err)
	}
}

func TestWIPLimitHardBlockAndOverride(t *testing.T) {
	s := testBoard()
	s.Column("c2").WIPLimit = 2
	_, err := s.BeginMove("a", "c2", "", false)
	var wip *WIPError
	if !errors.As(err, &wip) {
		t.Fatalf("expected *WIPError, got %v", err)
	}
	if wip.Limit != 2 || wip.Count != 2 || wip.ColumnName != "Review" {
		t.Fatalf("wip error = %+v", wip)
	}
	if s.Pending("a") {
		t.Fatal("blocked move must not be pending")
	}
	if !equalIDs(columnOrder(&s, "c1"), "a", "b") {
		t.Fatalf("board changed after block: %v", columnOrder(&s, "c1"))
	}

	move, err := s.BeginMove("a", "c2", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if move.Position != "3000.0000000000" {
		t.Fatalf("override position = %q", move.Position)
	}
}

func TestWIPLimitIgnoredWithinSameColumn(t *testing.T) {
	s := testBoard()
	if _, err := s.BeginMove("c", "c2", "d", false); err != nil {
		t.Fatalf("within-column move must not be WIP blocked: %v", err)
	}
}

func TestRollbackRestoresExactOrderAndPosition(t *testing.T) {
	s := testBoard()
	beforeC1 := columnOrder(&s, "c1")
	beforeC2 := columnOrder(&s, "c2")
	beforePos := s.Card("b").Position

	if _, err := s.BeginMove("b", "c2", "c", false); err != nil {
		t.Fatal(err)
	}
	s.RollbackMove("b")
	if !equalIDs(columnOrder(&s, "c1"), beforeC1...) || !equalIDs(columnOrder(&s, "c2"), beforeC2...) {
		t.Fatalf("rollback order c1=%v c2=%v", columnOrder(&s, "c1"), columnOrder(&s, "c2"))
	}
	if s.Card("b").ColumnID != "c1" || s.Card("b").Position != beforePos {
		t.Fatalf("rollback card = %+v", s.Card("b"))
	}
	if s.Pending("b") {
		t.Fatal("rollback should clear pending")
	}

	// Within-column rollback keeps the original index too.
	s = testBoard()
	if _, err := s.BeginMove("b", "c1", "a", false); err != nil {
		t.Fatal(err)
	}
	s.RollbackMove("b")
	if !equalIDs(columnOrder(&s, "c1"), "a", "b") {
		t.Fatalf("within-column rollback = %v", columnOrder(&s, "c1"))
	}
}

func TestApplyMovedEventIsIdempotentAndSettlesPending(t *testing.T) {
	s := testBoard()
	if _, err := s.BeginMove("b", "c2", "d", false); err != nil {
		t.Fatal(err)
	}
	ev := Event{ID: "e1", Type: EventTaskMoved, TaskID: "b", FromColumnID: "c1", ToColumnID: "c2", Position: "1500.0000000000"}
	if !s.ApplyEvent(ev) {
		t.Fatal("first event should apply")
	}
	if s.Pending("b") {
		t.Fatal("server move should commit the pending move")
	}
	if !equalIDs(columnOrder(&s, "c2"), "c", "b", "d") {
		t.Fatalf("order = %v", columnOrder(&s, "c2"))
	}
	if s.ApplyEvent(ev) {
		t.Fatal("duplicate event id should be ignored")
	}
	if !equalIDs(columnOrder(&s, "c2"), "c", "b", "d") {
		t.Fatalf("order after replay = %v", columnOrder(&s, "c2"))
	}
}

func TestApplyUpsertEventSettlesAndRelocates(t *testing.T) {
	s := testBoard()
	task := hubclient.BoardTask{ID: "b", ColumnID: "c2", Title: "B v2", Position: "500.0000000000"}
	if !s.ApplyEvent(Event{ID: "u1", Type: EventTaskUpserted, Task: task}) {
		t.Fatal("upsert should apply")
	}
	if !equalIDs(columnOrder(&s, "c1"), "a") || !equalIDs(columnOrder(&s, "c2"), "b", "c", "d") {
		t.Fatalf("c1=%v c2=%v", columnOrder(&s, "c1"), columnOrder(&s, "c2"))
	}
	if s.Card("b").Title != "B v2" {
		t.Fatalf("card = %+v", s.Card("b"))
	}
	// Same event without an id is still idempotent.
	s.ApplyEvent(Event{Type: EventTaskUpserted, Task: task})
	if !equalIDs(columnOrder(&s, "c2"), "b", "c", "d") {
		t.Fatalf("order after repeat = %v", columnOrder(&s, "c2"))
	}
}

func TestFilterLogic(t *testing.T) {
	s := testBoard()
	s.Card("a").Tags = []hubclient.TaskTag{{ID: "t1", Name: "bug"}}
	s.Card("b").Tags = []hubclient.TaskTag{{ID: "t2", Name: "ui"}}

	s.ToggleTagFilter("t1")
	if got := s.VisibleCards("c1"); len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("tag filter = %v", ids(got))
	}
	s.ToggleUnlabeledFilter()
	// Union: tagged match plus unlabelled cards (d has no tags, c has t1).
	if got := s.VisibleCards("c1"); len(got) != 1 || got[0].ID != "a" {
		t.Fatalf("union filter c1 = %v", ids(got))
	}
	if got := s.VisibleCards("c2"); len(got) != 2 {
		t.Fatalf("union filter c2 = %v", ids(got))
	}
	s.ToggleTagFilter("t1")
	s.ToggleUnlabeledFilter()
	if !s.Filter.Empty() || len(s.VisibleCards("c1")) != 2 {
		t.Fatal("cleared filters should show everything")
	}

	only := testBoard()
	only.ToggleUnlabeledFilter()
	if got := only.VisibleCards("c2"); len(got) != 1 || got[0].ID != "d" {
		t.Fatalf("unlabeled c2 = %v", ids(got))
	}
}

func TestSelectionChildrenAndCollapse(t *testing.T) {
	s := testBoard()
	s.Select("a")
	if !s.DetailOpen() || s.SelectedCard().ID != "a" {
		t.Fatalf("selection = %+v", s.SelectedCard())
	}
	children := s.Children("a")
	if len(children) != 1 || children[0].ID != "d" {
		t.Fatalf("children = %v", ids(children))
	}
	s.ToggleCollapsed("c1")
	if !s.IsCollapsed("c1") {
		t.Fatal("column should be collapsed")
	}
	s.RemoveCard("a")
	if s.DetailOpen() {
		t.Fatal("removing the selected card must close the drawer")
	}
}

func TestCloneIsDeep(t *testing.T) {
	s := testBoard()
	s.Select("a")
	s.ToggleTagFilter("t1")
	clone := s.Clone()
	clone.Card("a").Title = "changed"
	clone.Column("c1").CardIDs[0] = "x"
	clone.Filter.TagIDs[0] = "y"
	if s.Card("a").Title != "A" || s.Column("c1").CardIDs[0] != "a" || s.Filter.TagIDs[0] != "t1" {
		t.Fatal("clone shares state with the original")
	}
}

func ids(cards []*Card) []string {
	out := make([]string, len(cards))
	for i, c := range cards {
		out[i] = c.ID
	}
	return out
}

func TestSparseSnapshotPreservesWIPLimitAndRichFields(t *testing.T) {
	s := FromSnapshot(hubclient.BoardSnapshot{
		BoardID:   "b1",
		BoardName: "Delivery",
		Columns:   []hubclient.BoardColumn{{ID: "c1", Name: "Ready", WIPLimit: 2}},
		Tasks: []hubclient.BoardTask{{
			ID: "t1", ColumnID: "c1", Title: "Fix", Position: "1000.0000000000",
			Description: "details", Tags: []hubclient.TaskTag{{ID: "tag-1", Name: "bug"}},
			ParentTaskID: "p1", PreferredDeviceID: "dev-1",
		}},
	})
	// The gateway SSE snapshot carries only id/name/category and
	// id/column/title/priority/active_session_id.
	s.ApplySnapshot(hubclient.BoardSnapshot{
		Sparse:  true,
		Columns: []hubclient.BoardColumn{{ID: "c1", Name: "Ready"}},
		Tasks:   []hubclient.BoardTask{{ID: "t1", ColumnID: "c1", Title: "Fix v2"}},
	})
	if got := s.Column("c1").WIPLimit; got != 2 {
		t.Fatalf("WIP limit = %d, want 2 preserved from the rich snapshot", got)
	}
	card := s.Card("t1")
	if card == nil {
		t.Fatal("card missing")
	}
	if card.Title != "Fix v2" {
		t.Fatalf("title = %q, want snapshot value", card.Title)
	}
	if card.Position != "1000.0000000000" || card.Description != "details" || card.ParentTaskID != "p1" {
		t.Fatalf("rich fields lost: %+v", card)
	}
	if len(card.Tags) != 1 || card.Tags[0].ID != "tag-1" {
		t.Fatalf("tags lost: %+v", card.Tags)
	}
}

func TestSparseSnapshotDoesNotResurrectClearedSessionOrReviewNote(t *testing.T) {
	s := FromSnapshot(hubclient.BoardSnapshot{
		Columns: []hubclient.BoardColumn{{ID: "c1", Name: "Ready"}},
		Tasks: []hubclient.BoardTask{{
			ID: "t1", ColumnID: "c1", Title: "Fix",
			ActiveSessionID: "s-old", ReviewNote: "needs tests",
		}},
	})
	s.ApplySnapshot(hubclient.BoardSnapshot{
		Sparse:  true,
		Columns: []hubclient.BoardColumn{{ID: "c1", Name: "Ready"}},
		Tasks:   []hubclient.BoardTask{{ID: "t1", ColumnID: "c1", Title: "Fix"}},
	})
	card := s.Card("t1")
	if card.ActiveSessionID != "" {
		t.Fatalf("active session resurrected: %q", card.ActiveSessionID)
	}
	if card.ReviewNote != "" {
		t.Fatalf("review note resurrected: %q", card.ReviewNote)
	}
}

func TestRichSnapshotIsAuthoritative(t *testing.T) {
	s := FromSnapshot(hubclient.BoardSnapshot{
		Columns: []hubclient.BoardColumn{{ID: "c1", Name: "Ready", WIPLimit: 2}},
		Tasks: []hubclient.BoardTask{{
			ID: "t1", ColumnID: "c1", Title: "Fix", ActiveSessionID: "s-old", ReviewNote: "note",
		}},
	})
	// A ConnectRPC FetchBoard snapshot has Sparse=false and may legitimately
	// reset WIP to unlimited and clear the session/review.
	s.ApplySnapshot(hubclient.BoardSnapshot{
		Columns: []hubclient.BoardColumn{{ID: "c1", Name: "Ready"}},
		Tasks:   []hubclient.BoardTask{{ID: "t1", ColumnID: "c1", Title: "Fix"}},
	})
	if got := s.Column("c1").WIPLimit; got != 0 {
		t.Fatalf("WIP limit = %d, want authoritative 0", got)
	}
	card := s.Card("t1")
	if card.ActiveSessionID != "" || card.ReviewNote != "" {
		t.Fatalf("authoritative clear lost: %+v", card)
	}
}
