package spike

import "testing"

func TestBoardFillAndCounts(t *testing.T) {
	b := NewBoard("Todo", "Doing", "Review", "Blocked", "Done")
	for i := range b.Columns {
		b.Fill(i, 50, b.Columns[i].Title)
	}
	if got := b.Len(); got != 250 {
		t.Fatalf("Len() = %d, want 250", got)
	}
	for i, n := range b.Counts() {
		if n != 50 {
			t.Errorf("column %d holds %d cards, want 50", i, n)
		}
	}
}

func TestBoardMoveAcrossColumns(t *testing.T) {
	b := NewBoard("A", "B")
	b.Fill(0, 3, "a")
	b.Fill(1, 2, "b")
	card := b.Columns[0].Cards[1]

	if !b.Move(card, 1, 1) {
		t.Fatal("Move reported no move")
	}
	if card.Col != 1 {
		t.Errorf("card column = %d, want 1", card.Col)
	}
	if got, want := titles(b.Columns[0].Cards), "a 01|a 03"; got != want {
		t.Errorf("source column = %s, want %s", got, want)
	}
	if got, want := titles(b.Columns[1].Cards), "b 01|a 02|b 02"; got != want {
		t.Errorf("destination column = %s, want %s", got, want)
	}
}

func TestBoardMoveWithinColumn(t *testing.T) {
	b := NewBoard("A")
	b.Fill(0, 4, "a")
	card := b.Columns[0].Cards[0]

	if !b.Move(card, 0, len(b.Columns[0].Cards)) {
		t.Fatal("Move reported no move")
	}
	if got, want := titles(b.Columns[0].Cards), "a 02|a 03|a 04|a 01"; got != want {
		t.Errorf("after moving down = %s, want %s", got, want)
	}

	last := b.Columns[0].Cards[3]
	if !b.Move(last, 0, 0) {
		t.Fatal("Move reported no move")
	}
	if got, want := titles(b.Columns[0].Cards), "a 01|a 02|a 03|a 04"; got != want {
		t.Errorf("after moving back up = %s, want %s", got, want)
	}
}

func TestBoardMoveToItselfKeepsOrder(t *testing.T) {
	b := NewBoard("A")
	b.Fill(0, 3, "a")
	card := b.Columns[0].Cards[1]
	if !b.Move(card, 0, 1) {
		t.Fatal("Move reported no move")
	}
	if got, want := titles(b.Columns[0].Cards), "a 01|a 02|a 03"; got != want {
		t.Errorf("order = %s, want %s", got, want)
	}
}

func TestBoardMoveRejectsBadTarget(t *testing.T) {
	b := NewBoard("A")
	b.Fill(0, 1, "a")
	card := b.Columns[0].Cards[0]
	if b.Move(card, 3, 0) {
		t.Fatal("Move to a missing column reported a move")
	}
	if b.Move(nil, 0, 0) {
		t.Fatal("Move of a nil card reported a move")
	}
	if got := b.Columns[0].Cards[0]; got != card {
		t.Fatalf("card left its column: %v", got)
	}
}

func TestBoardNeverDuplicatesACard(t *testing.T) {
	b := NewBoard("A", "B", "C")
	for i := range b.Columns {
		b.Fill(i, 5, b.Columns[i].Title)
	}
	seen := map[*Card]bool{}
	card := b.Columns[0].Cards[0]
	for i := 0; i < 40; i++ {
		b.Move(card, i%3, i%7)
	}
	for _, col := range b.Columns {
		for _, card := range col.Cards {
			if seen[card] {
				t.Fatalf("card %d is in two places", card.ID)
			}
			seen[card] = true
		}
	}
	if len(seen) != 15 {
		t.Fatalf("board holds %d cards, want 15", len(seen))
	}
}

func titles(cards []*Card) string {
	s := ""
	for i, c := range cards {
		if i > 0 {
			s += "|"
		}
		s += c.Title
	}
	return s
}
