package spike

import (
	"fmt"
	"strings"
)

// Chunker cuts a document into chunks of about one word each, keeping every
// byte: concatenating the chunks in order gives the document back. The views
// feed one chunk per tick to a stream, so a document arrives at the rate a
// model streams tokens.
type Chunker struct {
	doc    string
	chunks []string
	next   int
}

// NewChunker cuts doc into chunks.
func NewChunker(doc string) *Chunker {
	c := &Chunker{doc: doc}
	c.chunks = cutChunks(doc)
	return c
}

// cutChunks splits doc after every run of spaces, tabs and newlines, so each
// chunk is a word with the whitespace that follows it.
func cutChunks(doc string) []string {
	var chunks []string
	start := 0
	inSpace := false
	for i := 0; i < len(doc); i++ {
		switch doc[i] {
		case ' ', '\t', '\n':
			inSpace = true
		default:
			if inSpace {
				chunks = append(chunks, doc[start:i])
				start = i
				inSpace = false
			}
		}
	}
	if start < len(doc) {
		chunks = append(chunks, doc[start:])
	}
	return chunks
}

// Next returns the next chunk, and false when the document is done.
func (c *Chunker) Next() (string, bool) {
	if c.next >= len(c.chunks) {
		return "", false
	}
	chunk := c.chunks[c.next]
	c.next++
	return chunk, true
}

// Len returns the number of chunks.
func (c *Chunker) Len() int { return len(c.chunks) }

// Done reports whether every chunk was returned.
func (c *Chunker) Done() bool { return c.next >= len(c.chunks) }

// Rest returns the bytes not yet returned.
func (c *Chunker) Rest() string {
	if c.Done() {
		return ""
	}
	return strings.Join(c.chunks[c.next:], "")
}

// StreamDoc is the document the streaming check appends: Markdown with a
// heading, a fenced Go block and a table, so both must survive being cut
// mid-token and rendered while they grow.
func StreamDoc(round int) string {
	return fmt.Sprintf(`## Stream round %d

The harness appends this document one token every 20 ms. The list should
follow the end, and the input below must keep its caret and its text.

| Check | What to watch |
| --- | --- |
| Focus | typing here never loses characters |
| Code | the fence below renders once closed |
| Table | the table appears whole, no flicker |

`+"```go"+`
func reconcile(ctx context.Context, id int) error {
	lease, err := store.Claim(ctx, id)
	if err != nil {
		return fmt.Errorf("claim %%d: %%w", id, err)
	}
	defer lease.Release()
	return lease.Extend(ctx)
}
`+"```"+`

Done. Round %d.
`, round, round)
}
