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

func TestAnalyzeShellCommand_ExpansionAndGlobRejection(t *testing.T) {
	unsafe := []struct {
		name string
		cmd  string
	}{
		{"ansi-c quoted slash", `cat $'\x2f\x65\x74\x63\x2f\x70\x61\x73\x73\x77\x64'`},
		{"ansi-c quoted command", `$'\x72\x6d' -rf /`},
		{"backslash escaped command", `r\m -rf /`},
		{"backslash escaped flag", `cat --file\=/etc/passwd`},
		{"tilde user expansion", `cat ~root/.ssh/id_rsa`},
		{"tilde home expansion", `cat ~/.ssh/id_rsa`},
		{"glob star", `ls *.go`},
		{"glob question", `ls ?.go`},
		{"glob bracket", `ls [ab].go`},
	}
	for _, tc := range unsafe {
		t.Run(tc.name, func(t *testing.T) {
			res := AnalyzeShellCommand(tc.cmd)
			if !res.RequiresApproval() {
				t.Fatalf("expected %q (%s) to require approval, got Simple=%v args=%v", tc.cmd, tc.name, res.Simple, res.Args)
			}
		})
	}

	safe := []struct {
		name string
		cmd  string
	}{
		{"single quoted dollar stays literal", `echo '$HOME'`},
		{"double quoted glob stays literal", `grep -rn "a*b" .`},
		{"double quoted tilde stays literal", `echo "a~b"`},
		{"relative dotted package path", `go test ./...`},
	}
	for _, tc := range safe {
		t.Run(tc.name, func(t *testing.T) {
			res := AnalyzeShellCommand(tc.cmd)
			if res.RequiresApproval() {
				t.Fatalf("expected %q (%s) to stay simple, got reasons: %v", tc.cmd, tc.name, res.Reasons)
			}
		})
	}
}

func TestEngine_FlagPathsTildeAndPrefixTokens(t *testing.T) {
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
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
	if err := os.MkdirAll(filepath.Join(worktree, "secrets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(worktree, "secrets", "db"), []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Symlink escaping the worktree, reachable via a plain and a --flag=value arg.
	if err := os.Symlink(outsideFile, filepath.Join(worktree, "escape_file")); err != nil {
		t.Fatal(err)
	}

	root, err := OpenRoot(worktree)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	mustJSON := func(v any) json.RawMessage {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}

	autoEng := NewEngine(root, PolicyAuto, map[string]ToolPolicyConfig{
		"bash": {ApprovalPolicy: PolicyAuto},
	})

	for _, cmd := range []string{
		`cat $'\x2f\x65\x74\x63\x2f\x70\x61\x73\x73\x77\x64'`,
		`r\m -rf /`,
		`cat --file=/etc/passwd`,
		`git -C/etc status`,
		`git --git-dir=/etc status`,
		`cat ~root/.ssh/id_rsa`,
		`cat ~/.ssh/id_rsa`,
		`cat escape_file`,
		`cat --file=escape_file`,
		`cat sub/../escape_file`,
		`cat ../../etc/passwd`,
	} {
		dec := autoEng.Evaluate("bash", mustJSON(map[string]string{"command": cmd}))
		if dec.Kind == DecisionAllow {
			t.Fatalf("command %q must not be auto-allowed, got %s (%s)", cmd, dec.Kind, dec.Reason)
		}
	}

	// Inside-root paths (including dotted flags) still auto-approve.
	for _, cmd := range []string{
		`cat sub/ok.txt`,
		`git --git-dir=.git status`,
	} {
		dec := autoEng.Evaluate("bash", mustJSON(map[string]string{"command": cmd}))
		if dec.Kind != DecisionAllow {
			t.Fatalf("inside-root command %q should be allowed under auto, got %s (%s)", cmd, dec.Kind, dec.Reason)
		}
	}

	// allow_cmd_prefixes must match argv tokens, not the space-joined command.
	ruleEng := NewEngine(root, PolicyRuleBased, map[string]ToolPolicyConfig{
		"bash": {
			ApprovalPolicy: PolicyRuleBased,
			Rules:          PolicyRules{AllowCmdPrefixes: []string{"go test"}},
		},
	})
	if dec := ruleEng.Evaluate("bash", mustJSON(map[string]string{"command": `go test ./...`})); dec.Kind != DecisionAllow {
		t.Fatalf("expected allow for token prefix match, got %s (%s)", dec.Kind, dec.Reason)
	}
	if dec := ruleEng.Evaluate("bash", mustJSON(map[string]string{"command": `"go test" evil`})); dec.Kind != DecisionRequireApproval {
		t.Fatalf(`expected no prefix match for '"go test" evil', got %s (%s)`, dec.Kind, dec.Reason)
	}
	if dec := ruleEng.Evaluate("bash", mustJSON(map[string]string{"command": `go testx`})); dec.Kind != DecisionRequireApproval {
		t.Fatalf("expected no prefix match for 'go testx', got %s (%s)", dec.Kind, dec.Reason)
	}

	// Deny patterns are evaluated against canonical root-relative paths, so
	// redundant separators cannot hide a banned component.
	denyEng := NewEngine(root, PolicyRuleBased, map[string]ToolPolicyConfig{
		"read_file": {
			ApprovalPolicy: PolicyRuleBased,
			Rules:          PolicyRules{DenyPatterns: []string{"secrets/db"}},
		},
		"fetch_attachment": {
			ApprovalPolicy: PolicyRuleBased,
			Rules:          PolicyRules{DenyPatterns: []string{"secrets/db"}},
		},
	})
	if dec := denyEng.Evaluate("read_file", mustJSON(map[string]string{"path": "secrets//db"})); dec.Kind != DecisionDeny {
		t.Fatalf("expected canonical deny_patterns match for secrets//db, got %s (%s)", dec.Kind, dec.Reason)
	}
	if dec := denyEng.Evaluate("fetch_attachment", mustJSON(map[string]string{"attachment_id": "a1", "dest_path": "secrets//db"})); dec.Kind != DecisionDeny {
		t.Fatalf("expected canonical deny_patterns match for fetch_attachment dest, got %s (%s)", dec.Kind, dec.Reason)
	}

	// Unknown/MCP tools are never auto-approved and still honour deny_patterns.
	mcpEng := NewEngine(root, PolicyRuleBased, map[string]ToolPolicyConfig{
		"mcp__srv__read": {
			ApprovalPolicy: PolicyRuleBased,
			Rules:          PolicyRules{DenyPatterns: []string{"/etc/passwd"}},
		},
	})
	if dec := mcpEng.Evaluate("mcp__srv__read", mustJSON(map[string]string{"path": "/etc/passwd"})); dec.Kind != DecisionDeny {
		t.Fatalf("expected deny for MCP args matching deny_patterns, got %s (%s)", dec.Kind, dec.Reason)
	}
	if dec := mcpEng.Evaluate("mcp__srv__read", json.RawMessage(`{"path":"\/etc\/passwd"}`)); dec.Kind != DecisionDeny {
		t.Fatalf("expected deny for JSON-escaped MCP args matching deny_patterns, got %s (%s)", dec.Kind, dec.Reason)
	}
	if dec := mcpEng.Evaluate("mcp__srv__read", mustJSON(map[string]string{"path": "README.md"})); dec.Kind != DecisionRequireApproval {
		t.Fatalf("expected require_approval for MCP tool, got %s (%s)", dec.Kind, dec.Reason)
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
