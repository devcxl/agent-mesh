package spike

import (
	"strings"
	"testing"
)

func TestChunkerKeepsEveryByte(t *testing.T) {
	doc := StreamDoc(3)
	c := NewChunker(doc)
	var b strings.Builder
	n := 0
	for {
		chunk, ok := c.Next()
		if !ok {
			break
		}
		if chunk == "" {
			t.Fatal("a chunk is empty")
		}
		b.WriteString(chunk)
		n++
	}
	if b.String() != doc {
		t.Fatal("the chunks do not rebuild the document")
	}
	if n < 100 {
		t.Fatalf("the document arrived in %d chunks, want at least 100", n)
	}
	if !c.Done() || c.Rest() != "" || c.Len() != n {
		t.Fatalf("after the end: Done=%v Rest=%q Len=%d n=%d", c.Done(), c.Rest(), c.Len(), n)
	}
	if _, ok := c.Next(); ok {
		t.Fatal("Next returned a chunk after the end")
	}
}

func TestChunkerRestIsTheSuffix(t *testing.T) {
	doc := StreamDoc(1)
	c := NewChunker(doc)
	prefix := ""
	for i := 0; i < 10; i++ {
		chunk, ok := c.Next()
		if !ok {
			t.Fatal("ran out of chunks early")
		}
		prefix += chunk
	}
	if got := prefix + c.Rest(); got != doc {
		t.Fatal("prefix plus Rest does not rebuild the document")
	}
}

func TestStreamDocHoldsACodeBlockAndATable(t *testing.T) {
	doc := StreamDoc(2)
	for _, want := range []string{"```go", "```\n", "| Check |", "| --- |"} {
		if !strings.Contains(doc, want) {
			t.Errorf("the document does not hold %q", want)
		}
	}
	if !strings.Contains(doc, "round 2") {
		t.Error("the document does not mention its round")
	}
}

func TestChunkerHandlesAnEmptyDocument(t *testing.T) {
	c := NewChunker("")
	if !c.Done() || c.Len() != 0 {
		t.Fatalf("Done=%v Len=%d for an empty document", c.Done(), c.Len())
	}
	if _, ok := c.Next(); ok {
		t.Fatal("an empty document returned a chunk")
	}
}
