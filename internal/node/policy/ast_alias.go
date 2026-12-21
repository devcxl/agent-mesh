package policy

import "github.com/devcxl/agent-mesh/internal/shellast"

// ShellAnalysis aliases the shared shell AST analysis result.
type ShellAnalysis = shellast.ShellAnalysis

// AnalyzeShellCommand parses raw as Bash syntax and classifies simple commands.
func AnalyzeShellCommand(raw string) *ShellAnalysis {
	return shellast.AnalyzeShellCommand(raw)
}
