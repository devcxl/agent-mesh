package policy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestAnalyzeShellCommand_AdversarialWave2Boundaries(t *testing.T) {
	unsafeCases := []struct {
		name string
		cmd  string
	}{
		{"heredoc basic", "cat <<EOF\nhello world\nEOF"},
		{"heredoc quoted delimiter", "cat <<'EOF'\nhello $(id)\nEOF"},
		{"heredoc strip tabs", "cat <<-EOF\n\thello\nEOF"},
		{"heredoc on allowlisted prefix", "git status <<EOF\nignored\nEOF"},
		{"heredoc unclosed fail closed", "cat <<EOF\nhello"},
		{"here-string", `cat <<< "hello"`},
		{"background single", "git status &"},
		{"background no space", "git status&"},
		{"background chained", "git status & id"},
		{"coproc simple", "coproc git status"},
		{"coproc named block", "coproc MYPROC { git status; }"},
		{"coproc pipe", "git status |& grep clean"},
		{"subshell basic", "(git status)"},
		{"subshell nested", "((git status))"},
		{"subshell after prefix", "git status && (id)"},
		{"newline separated commands", "git status\nid"},
		{"crlf separated commands", "git status\r\nid"},
		{"newline with blank lines", "git status\n\nrm -rf /"},
		{"newline after comment", "git status # ok\nid"},
		{"newline second command", "echo ok\nwhoami"},
	}

	for _, tc := range unsafeCases {
		t.Run(tc.name, func(t *testing.T) {
			res := AnalyzeShellCommand(tc.cmd)
			if !res.RequiresApproval() {
				t.Fatalf("expected %q (%s) to require approval, got Simple=%v", tc.cmd, tc.name, res.Simple)
			}
		})
	}
}

func TestEngine_BashAndSymlinkEscapeAdversarial(t *testing.T) {
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	worktree := t.TempDir()
	if err := os.MkdirAll(filepath.Join(worktree, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "sub", "ok.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	// External file symlink, external dir symlink, dangling external symlink, internal-to-external nested symlink.
	if err := os.Symlink(outsideFile, filepath.Join(worktree, "escape_file")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(worktree, "escape_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "does_not_exist.txt"), filepath.Join(worktree, "dangling_escape")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("sub", filepath.Join(worktree, "sub_link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(worktree, "sub", "nested_escape_dir")); err != nil {
		t.Fatal(err)
	}

	root, err := OpenRoot(worktree)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Test both PolicyAuto and PolicyRuleBased: symlink escapes MUST always be denied.
	for _, mode := range []ApprovalPolicy{PolicyAuto, PolicyRuleBased} {
		eng := NewEngine(root, mode, map[string]ToolPolicyConfig{
			"bash": {
				ApprovalPolicy: mode,
				Rules: PolicyRules{
					AllowCmdPrefixes: []string{"cat", "git status"},
				},
			},
		})

		mustJSON := func(v any) json.RawMessage {
			b, err := json.Marshal(v)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}

		for _, tool := range []string{"edit_file", "write_file", "read_file", "glob"} {
			for _, escapePath := range []string{
				"escape_file",
				"escape_dir",
				"escape_dir/outside.txt",
				"escape_dir/new.txt",
				"dangling_escape",
				"sub_link/nested_escape_dir/outside.txt",
				"sub/../escape_file",
				outsideFile,
			} {
				if tool == "glob" && escapePath == "dangling_escape" {
					// CheckReadPath on dangling_escape checks CheckWritePath which rejects Lstat symlink too.
				}
				dec := eng.Evaluate(tool, mustJSON(map[string]string{"path": escapePath}))
				if dec.Kind != DecisionDeny {
					t.Fatalf("mode=%s tool=%s path=%q: expected DecisionDeny, got %s (%s)", mode, tool, escapePath, dec.Kind, dec.Reason)
				}
			}
		}

		// Bash adversarial constructs must never auto-approve even under PolicyAuto.
		for _, cmd := range []string{
			"cat <<EOF\nhello\nEOF",
			"git status &",
			"coproc git status",
			"(git status)",
			"git status\nid",
		} {
			dec := eng.Evaluate("bash", mustJSON(map[string]string{"command": cmd}))
			if dec.Kind == DecisionAllow {
				t.Fatalf("mode=%s bash=%q: must NOT return DecisionAllow", mode, cmd)
			}
		}
	}
}
