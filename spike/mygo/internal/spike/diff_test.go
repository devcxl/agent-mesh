package spike

import (
	"strings"
	"testing"
)

const sampleDiff = `diff --git a/hub/session.go b/hub/session.go
index 1111111..2222222 100644
--- a/hub/session.go
+++ b/hub/session.go
@@ -1,4 +1,5 @@
 package hub
-// Session is a session.
+// Session is one agent session.
+// It is leased.
 type Session struct {
 	ID int
@@ -20,3 +21,4 @@ func (s *Session) Close() error {
 	s.closed = true
-	return nil
+	return s.release()
+	// done
 }
diff --git a/node/lease.go b/node/lease.go
--- a/node/lease.go
+++ b/node/lease.go
@@ -7,3 +7,2 @@
 func renew() {
-	old()
 }
`

func TestParseUnified(t *testing.T) {
	files, err := ParseUnified(sampleDiff)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("parsed %d files, want 2", len(files))
	}
	f := files[0]
	if f.OldName != "hub/session.go" || f.NewName != "hub/session.go" {
		t.Errorf("names = %q, %q", f.OldName, f.NewName)
	}
	if len(f.Hunks) != 2 {
		t.Fatalf("first file has %d hunks, want 2", len(f.Hunks))
	}
	h := f.Hunks[0]
	if h.OldStart != 1 || h.OldCount != 4 || h.NewStart != 1 || h.NewCount != 5 {
		t.Errorf("hunk 0 = -%d,%d +%d,%d", h.OldStart, h.OldCount, h.NewStart, h.NewCount)
	}
	if h.Lines[0] != " package hub" {
		t.Errorf("hunk 0 first line = %q", h.Lines[0])
	}
	if got := len(files[1].Hunks); got != 1 {
		t.Fatalf("second file has %d hunks, want 1", got)
	}
}

func TestParseUnifiedRejectsCountMismatch(t *testing.T) {
	bad := "--- a/x\n+++ b/x\n@@ -1,2 +1,2 @@\n only-line\n"
	if _, err := ParseUnified(bad); err == nil {
		t.Fatal("a hunk with a wrong count parsed without error")
	}
}

func TestParseUnifiedRejectsBadHeader(t *testing.T) {
	bad := "--- a/x\n+++ b/x\n@@ nonsense @@\n"
	if _, err := ParseUnified(bad); err == nil {
		t.Fatal("a bad hunk header parsed without error")
	}
}

func TestSyntheticPairIsDeterministic(t *testing.T) {
	old1, new1, changed1 := SyntheticPair(7, 5000, 60)
	old2, new2, changed2 := SyntheticPair(7, 5000, 60)
	if old1 != old2 || new1 != new2 || changed1 != changed2 {
		t.Fatal("the same seed built different pairs")
	}
	if changed1 == 0 {
		t.Fatal("no edit was made")
	}
	if old1 == new1 {
		t.Fatal("the pair is identical")
	}
	if got := strings.Count(old1, "\n"); got != 5000 {
		t.Errorf("old text has %d lines, want 5000", got)
	}
	if new1 == "" {
		t.Fatal("empty new text")
	}
	_, new3, _ := SyntheticPair(8, 5000, 60)
	if new1 == new3 {
		t.Fatal("a different seed built the same new text")
	}
}

func TestSyntheticPairEditsAreSpread(t *testing.T) {
	_, newText, changed := SyntheticPair(1, 300, 6)
	if changed != 6 {
		t.Fatalf("changed = %d, want 6", changed)
	}
	if got := strings.Count(newText, "[edit "); got != 6 {
		t.Fatalf("the new text holds %d edits, want 6", got)
	}
}
