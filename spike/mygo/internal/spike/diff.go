package spike

import (
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
)

// Hunk is one hunk of a unified diff, with its lines as written, prefixes
// included.
type Hunk struct {
	OldStart, OldCount int
	NewStart, NewCount int
	Header             string
	Lines              []string
}

// FileDiff is the diff of one file.
type FileDiff struct {
	OldName, NewName string
	Hunks            []Hunk
}

// ParseUnified parses a unified diff, as git diff writes it: the "---" and
// "+++" names, and hunks from their "@@" headers. It checks that every hunk's
// lines match its header's counts. Other lines, as "diff --git" and "index",
// are ignored.
func ParseUnified(text string) ([]FileDiff, error) {
	var (
		files []FileDiff
		cur   *FileDiff
		hunk  *Hunk
	)
	flush := func() error {
		if hunk == nil {
			return nil
		}
		old, new, err := countHunk(hunk)
		if err != nil {
			return err
		}
		if old != hunk.OldCount || new != hunk.NewCount {
			return fmt.Errorf("hunk @@ -%d,%d +%d,%d @@ has %d old and %d new lines",
				hunk.OldStart, hunk.OldCount, hunk.NewStart, hunk.NewCount, old, new)
		}
		cur.Hunks = append(cur.Hunks, *hunk)
		hunk = nil
		return nil
	}
	for _, line := range strings.Split(text, "\n") {
		switch {
		case strings.HasPrefix(line, "--- "):
			if err := flush(); err != nil {
				return nil, err
			}
			if cur != nil && (cur.OldName != "" || cur.NewName != "" || len(cur.Hunks) > 0) {
				files = append(files, *cur)
			}
			cur = &FileDiff{OldName: diffName(line[4:])}
		case strings.HasPrefix(line, "+++ "):
			if cur == nil {
				return nil, fmt.Errorf("+++ line before any --- line: %q", line)
			}
			cur.NewName = diffName(line[4:])
		case strings.HasPrefix(line, "@@ "):
			if cur == nil {
				return nil, fmt.Errorf("hunk before any file header: %q", line)
			}
			if err := flush(); err != nil {
				return nil, err
			}
			h, err := parseHunkHeader(line)
			if err != nil {
				return nil, err
			}
			hunk = &h
		case hunk != nil:
			if line == "" {
				// A blank line inside a hunk is an empty context line, but
				// a trailing one ends the text.
				continue
			}
			switch line[0] {
			case ' ', '+', '-', '\\':
				hunk.Lines = append(hunk.Lines, line)
			default:
				if err := flush(); err != nil {
					return nil, err
				}
			}
		}
	}
	if err := flush(); err != nil {
		return nil, err
	}
	if cur != nil {
		files = append(files, *cur)
	}
	return files, nil
}

func diffName(s string) string {
	s = strings.TrimSuffix(s, "\t")
	if i := strings.IndexByte(s, '\t'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimPrefix(strings.TrimPrefix(s, "a/"), "b/")
}

func parseHunkHeader(line string) (Hunk, error) {
	var h Hunk
	rest, ok := strings.CutPrefix(line, "@@ -")
	if !ok {
		return h, fmt.Errorf("bad hunk header %q", line)
	}
	body, header, ok := strings.Cut(rest, " @@")
	if !ok {
		return h, fmt.Errorf("bad hunk header %q", line)
	}
	h.Header = strings.TrimSpace(header)
	oldPart, newPart, ok := strings.Cut(body, " +")
	if !ok {
		return h, fmt.Errorf("bad hunk header %q", line)
	}
	var err error
	if h.OldStart, h.OldCount, err = parseRange(oldPart); err != nil {
		return h, fmt.Errorf("bad hunk header %q: %w", line, err)
	}
	if h.NewStart, h.NewCount, err = parseRange(newPart); err != nil {
		return h, fmt.Errorf("bad hunk header %q: %w", line, err)
	}
	return h, nil
}

func parseRange(s string) (start, count int, err error) {
	first, second, ok := strings.Cut(s, ",")
	start, err = strconv.Atoi(first)
	if err != nil {
		return 0, 0, err
	}
	count = 1
	if ok {
		count, err = strconv.Atoi(second)
		if err != nil {
			return 0, 0, err
		}
	}
	return start, count, nil
}

func countHunk(h *Hunk) (old, new int, err error) {
	for _, line := range h.Lines {
		switch line[0] {
		case ' ':
			old++
			new++
		case '-':
			old++
		case '+':
			new++
		case '\\':
			// "\ No newline at end of file" belongs to the line before it.
		default:
			return 0, 0, fmt.Errorf("bad hunk line %q", line)
		}
	}
	return old, new, nil
}

var diffWords = []string{
	"queue", "lease", "session", "worktree", "checkpoint", "sandbox",
	"delegation", "artifact", "approval", "snapshot",
}

var diffVerbs = []string{
	"reconcile", "converge", "drain", "flush", "expire", "promote",
}

// SyntheticPair builds a deterministic pair of Go source texts for the diff
// viewer: base lines of plausible code, with edits spread evenly over them.
// changed is the number of edited sites.
func SyntheticPair(seed int64, lines, edits int) (oldText, newText string, changed int) {
	if lines < 1 {
		lines = 1
	}
	if edits < 0 {
		edits = 0
	}
	base := baseLines(lines)
	r := rand.New(rand.NewPCG(uint64(seed), 0x9e3779b97f4a7c15))
	step := lines / (edits + 1)
	if step < 4 {
		step = 4
	}
	out := make([]string, 0, len(base)+edits*2)
	last := 0
	for e := 0; e < edits; e++ {
		at := (e+1)*step + r.IntN(max(1, step/2))
		if at >= len(base)-1 || at <= last {
			continue
		}
		out = append(out, base[last:at]...)
		keep := 1 + r.IntN(2)
		if at+keep > len(base) {
			keep = len(base) - at
		}
		out = append(out, fmt.Sprintf("// [edit %02d] %s the %s before it is reused.",
			e+1, diffVerbs[r.IntN(len(diffVerbs))], diffWords[r.IntN(len(diffWords))]))
		out = append(out, fmt.Sprintf("\tif err := verify%02d(ctx, %d); err != nil {",
			e+1, 100+e))
		out = append(out, fmt.Sprintf("\t\treturn fmt.Errorf(\"%s %%d: %%w\", %d, err)",
			diffWords[r.IntN(len(diffWords))], e+1))
		out = append(out, "\t}")
		last = at + keep
		changed++
	}
	out = append(out, base[last:]...)
	return strings.Join(base, "\n") + "\n", strings.Join(out, "\n") + "\n", changed
}

func baseLines(n int) []string {
	lines := make([]string, 0, n+8)
	lines = append(lines,
		"package synthetic",
		"",
		"import (",
		"\t\"context\"",
		"\t\"fmt\"",
		")",
		"",
	)
	for i := 0; len(lines) < n; i++ {
		switch i % 7 {
		case 0:
			lines = append(lines, fmt.Sprintf("// task%d settles the %s of one %s.",
				i, diffWords[i%len(diffWords)], diffNouns[i%len(diffNouns)]))
		case 1:
			lines = append(lines, fmt.Sprintf("func task%d(ctx context.Context) error {", i))
		case 2:
			lines = append(lines, fmt.Sprintf("\tvalue := compute(%d, %q)", i, diffWords[i%len(diffWords)]))
		case 3:
			lines = append(lines, fmt.Sprintf("\tif value %% %d == 0 {", 3+i%5))
		case 4:
			lines = append(lines, fmt.Sprintf("\t\tvalue += %d", i*7%97))
		case 5:
			lines = append(lines, "\t}")
		case 6:
			lines = append(lines, "\treturn nil", "}", "")
		}
	}
	return lines[:n]
}

var diffNouns = []string{"node", "hub", "agent", "device", "workspace", "task"}
