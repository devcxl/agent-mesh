// Package spike holds the pure logic behind the MyGo spike views: the kanban
// board model, the synthetic diff generator and its parser, and the streaming
// chunker. It imports only the standard library, so it is tested on any
// platform without a window, a GPU or MyGo itself.
package spike

import "fmt"

// Card is one card of the board. Col is the index of the column that holds it.
type Card struct {
	ID    int
	Title string
	Col   int
}

// Column is one column of the board.
type Column struct {
	ID    string
	Title string
	Cards []*Card
}

// Board is the kanban model: columns of cards, changed by drag and drop.
type Board struct {
	Columns []*Column
	nextID  int
}

// NewBoard makes a board with one column per title.
func NewBoard(titles ...string) *Board {
	b := &Board{}
	for i, title := range titles {
		b.Columns = append(b.Columns, &Column{
			ID:    fmt.Sprintf("col-%d", i),
			Title: title,
		})
	}
	return b
}

// Add appends a card to column col and returns it.
func (b *Board) Add(col int, title string) *Card {
	if col < 0 || col >= len(b.Columns) {
		return nil
	}
	b.nextID++
	c := &Card{ID: b.nextID, Title: title, Col: col}
	b.Columns[col].Cards = append(b.Columns[col].Cards, c)
	return c
}

// Move moves c to column toCol, before the card at index before. before is
// read in the destination column with c already taken out of it, so len(cards)
// appends. It reports whether c moved.
func (b *Board) Move(c *Card, toCol, before int) bool {
	if c == nil || toCol < 0 || toCol >= len(b.Columns) {
		return false
	}
	from := c.Col
	if from < 0 || from >= len(b.Columns) {
		return false
	}
	src := b.Columns[from]
	at := -1
	for i, v := range src.Cards {
		if v == c {
			at = i
			break
		}
	}
	if at < 0 {
		return false
	}
	src.Cards = append(src.Cards[:at], src.Cards[at+1:]...)

	dst := b.Columns[toCol]
	if from == toCol && before > at {
		// The card left this column: indexes after it shift down.
		before--
	}
	if before < 0 {
		before = 0
	}
	if before > len(dst.Cards) {
		before = len(dst.Cards)
	}
	dst.Cards = append(dst.Cards, nil)
	copy(dst.Cards[before+1:], dst.Cards[before:])
	dst.Cards[before] = c
	c.Col = toCol
	return true
}

// Len returns the number of cards on the board.
func (b *Board) Len() int {
	n := 0
	for _, col := range b.Columns {
		n += len(col.Cards)
	}
	return n
}

// Counts returns the number of cards in each column.
func (b *Board) Counts() []int {
	counts := make([]int, len(b.Columns))
	for i, col := range b.Columns {
		counts[i] = len(col.Cards)
	}
	return counts
}

// Fill adds n cards to column col, titled prefix 01, prefix 02, and so on.
func (b *Board) Fill(col, n int, prefix string) {
	for i := 1; i <= n; i++ {
		b.Add(col, fmt.Sprintf("%s %02d", prefix, i))
	}
}
