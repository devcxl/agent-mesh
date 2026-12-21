package shellast

import (
	"fmt"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// ShellAnalysis describes the result of parsing a shell command with mvdan.cc/sh/v3/syntax.
// Any non-simple construct (chains, pipes, substitutions, redirects, parse errors) causes
// RequiresApproval() to return true (fail-closed).
type ShellAnalysis struct {
	RawCommand        string
	Simple            bool
	Command           string
	Args              []string
	NormalizedCommand string
	Reasons           []string
	ParseErr          error
}

// RequiresApproval reports whether the command must not be auto-approved.
func (a *ShellAnalysis) RequiresApproval() bool {
	return a == nil || a.ParseErr != nil || !a.Simple
}

// AnalyzeShellCommand parses raw as Bash syntax and determines whether it is a
// single, simple, literal command free of shell metacharacter chaining or expansions.
func AnalyzeShellCommand(raw string) *ShellAnalysis {
	analysis := &ShellAnalysis{
		RawCommand: raw,
		Simple:     false,
	}

	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		analysis.Reasons = []string{"empty command"}
		return analysis
	}

	parser := syntax.NewParser(syntax.Variant(syntax.LangBash))
	file, err := parser.Parse(strings.NewReader(raw), "")
	if err != nil {
		analysis.ParseErr = err
		analysis.Reasons = []string{fmt.Sprintf("shell parse failed (fail-closed): %v", err)}
		return analysis
	}

	if len(file.Stmts) == 0 {
		analysis.Reasons = []string{"no executable statements"}
		return analysis
	}
	if len(file.Stmts) > 1 {
		analysis.addReason("multiple statements or command separator")
	}

	stmt := file.Stmts[0]
	if stmt.Background {
		analysis.addReason("background execution (&)")
	}
	if stmt.Coprocess {
		analysis.addReason("coprocess (|&)")
	}
	if stmt.Negated {
		analysis.addReason("negated pipeline (!)")
	}
	if stmt.Disown {
		analysis.addReason("disown operator")
	}
	if len(stmt.Redirs) > 0 {
		analysis.addReason("redirection operator (>, >>, <)")
	}

	syntax.Walk(file, func(node syntax.Node) bool {
		if node == nil {
			return true
		}
		switch n := node.(type) {
		case *syntax.BinaryCmd:
			analysis.addReason(fmt.Sprintf("chained or piped command (%s)", n.Op.String()))
		case *syntax.CmdSubst:
			if n.Backquotes {
				analysis.addReason("command substitution (`...`)")
			} else {
				analysis.addReason("command substitution ($(...))")
			}
		case *syntax.ProcSubst:
			analysis.addReason("process substitution (<(...) / >(...))")
		case *syntax.Redirect:
			analysis.addReason("redirection operator")
		case *syntax.Subshell:
			analysis.addReason("subshell group")
		case *syntax.Block:
			analysis.addReason("brace command block")
		case *syntax.IfClause, *syntax.WhileClause, *syntax.ForClause, *syntax.CaseClause:
			analysis.addReason("shell control flow construct")
		case *syntax.FuncDecl:
			analysis.addReason("function declaration")
		case *syntax.TimeClause, *syntax.CoprocClause, *syntax.TestDecl, *syntax.ArithmCmd, *syntax.DeclClause, *syntax.LetClause:
			analysis.addReason("compound shell construct")
		case *syntax.ParamExp:
			analysis.addReason("parameter/variable expansion ($...)")
		case *syntax.ArithmExp:
			analysis.addReason("arithmetic expansion ($((...)))")
		case *syntax.ExtGlob:
			analysis.addReason("extended glob pattern")
		case *syntax.BraceExp:
			analysis.addReason("brace expansion")
		}
		return true
	})

	call, ok := stmt.Cmd.(*syntax.CallExpr)
	if !ok {
		analysis.addReason("command is not a simple call expression")
		return analysis
	}
	if len(call.Assigns) > 0 {
		analysis.addReason("inline variable or environment assignment")
	}
	if len(call.Args) == 0 {
		analysis.addReason("missing command executable")
		return analysis
	}

	words := make([]string, 0, len(call.Args))
	for _, w := range call.Args {
		lit, staticOK := extractStaticWord(w)
		if !staticOK {
			analysis.addReason("non-literal or dynamic word in command")
		}
		words = append(words, lit)
	}

	if len(analysis.Reasons) > 0 {
		return analysis
	}

	analysis.Simple = true
	analysis.Args = words
	analysis.Command = words[0]
	analysis.NormalizedCommand = strings.Join(words, " ")
	return analysis
}

func (a *ShellAnalysis) addReason(reason string) {
	for _, existing := range a.Reasons {
		if existing == reason {
			return
		}
	}
	a.Reasons = append(a.Reasons, reason)
}

func extractStaticWord(w *syntax.Word) (string, bool) {
	if w == nil {
		return "", false
	}
	var b strings.Builder
	for i, part := range w.Parts {
		// Only unquoted literals are subject to shell expansion. A literal `~` at
		// the start of a word is tilde-expanded by the shell, glob metacharacters
		// are pathname-expanded, and backslashes escape the following byte. None of
		// these can be reproduced verbatim by the policy layer, so treat them as
		// non-literal instead of guessing the expanded value.
		if lit, ok := part.(*syntax.Lit); ok {
			if i == 0 && strings.HasPrefix(lit.Value, "~") {
				return "", false
			}
			if strings.ContainsAny(lit.Value, "*?[") {
				return "", false
			}
			if strings.ContainsRune(lit.Value, '\\') {
				return "", false
			}
		}
		s, ok := extractStaticWordPart(part)
		if !ok {
			return "", false
		}
		b.WriteString(s)
	}
	return b.String(), true
}

func extractStaticWordPart(part syntax.WordPart) (string, bool) {
	switch p := part.(type) {
	case *syntax.Lit:
		return p.Value, true
	case *syntax.SglQuoted:
		// $'...' is ANSI-C quoting: the parser hands back the undecoded escape
		// sequence (e.g. \x2f), so the static word would not match what the shell
		// actually executes ($'...' can encode '/', 'rm', or any other byte).
		if p.Dollar {
			return "", false
		}
		return p.Value, true
	case *syntax.DblQuoted:
		var b strings.Builder
		for _, inner := range p.Parts {
			s, ok := extractStaticWordPart(inner)
			if !ok {
				return "", false
			}
			b.WriteString(s)
		}
		return b.String(), true
	default:
		return "", false
	}
}
