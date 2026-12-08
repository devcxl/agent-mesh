package policy

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestAnalyzeShellCommand_BypassAttempts(t *testing.T) {
	simpleCases := []string{
		"git status",
		"git diff --stat",
		"go test ./...",
		"ls -la src",
		`grep -rn "hello world" internal`,
	}
	for _, cmd := range simpleCases {
		res := AnalyzeShellCommand(cmd)
		if res.RequiresApproval() {
			t.Fatalf("expected simple command %q to NOT require approval, got reasons: %v (err=%v)", cmd, res.Reasons, res.ParseErr)
		}
		if !res.Simple {
			t.Fatalf("expected Simple=true for %q", cmd)
		}
	}

	unsafeCases := []struct {
		name string
		cmd  string
	}{
		{"semicolon chain", "git status; rm -rf /"},
		{"newline chain", "git status\nid"},
		{"and chain", "git status && rm -rf /"},
		{"or chain", "git status || cat /etc/passwd"},
		{"pipe", "git status | grep main"},
		{"pipe stderr", "git status |& cat"},
		{"command subst dollar", "git status $(id)"},
		{"command subst in double quotes", `echo "hello $(whoami)"`},
		{"command subst backticks", "git status `id`"},
		{"process subst input", "cat <(echo hi)"},
		{"process subst output", "echo hi >(cat)"},
		{"redirect out", "echo hi > out.txt"},
		{"redirect append", "echo hi >> out.txt"},
		{"redirect in", "cat < secret.txt"},
		{"background", "git status &"},
		{"subshell", "(git status)"},
		{"brace group", "{ git status; }"},
		{"inline env assign", "PATH=/tmp/evil git status"},
		{"variable expansion", "git status $HOME"},
		{"arithmetic expansion", "echo $((1+2))"},
		{"parse failure unclosed quote", `git status "unterminated`},
		{"parse failure invalid syntax", "git status &&&"},
		{"empty", "   "},
	}

	for _, tc := range unsafeCases {
		t.Run(tc.name, func(t *testing.T) {
			res := AnalyzeShellCommand(tc.cmd)
			if !res.RequiresApproval() {
				t.Fatalf("expected %q (%s) to require approval, but Simple=%v", tc.cmd, tc.name, res.Simple)
			}
		})
	}
}

func TestRootConfiner_SymlinkAndTraversalDenial(t *testing.T) {
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("TOP_SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}

	worktree := t.TempDir()
	if err := os.WriteFile(filepath.Join(worktree, "hello.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(worktree, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Symlink to outside file
	if err := os.Symlink(outsideFile, filepath.Join(worktree, "escape_file")); err != nil {
		t.Fatal(err)
	}
	// Symlink to outside directory
	if err := os.Symlink(outsideDir, filepath.Join(worktree, "escape_dir")); err != nil {
		t.Fatal(err)
	}
	// Valid internal symlink
	if err := os.Symlink("../hello.txt", filepath.Join(worktree, "sub", "link_inside")); err != nil {
		t.Fatal(err)
	}

	root, err := OpenRoot(worktree)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Valid read inside root
	data, err := root.ReadFile("hello.txt")
	if err != nil || string(data) != "hello" {
		t.Fatalf("expected valid read, got data=%q err=%v", data, err)
	}

	// Valid internal symlink read
	data, err = root.ReadFile("sub/link_inside")
	if err != nil || string(data) != "hello" {
		t.Fatalf("expected internal symlink read to succeed, got data=%q err=%v", data, err)
	}

	// Valid write inside root
	if err := root.WriteFile("newdir/file.txt", []byte("ok"), 0o644); err != nil {
		t.Fatalf("expected confined write to succeed: %v", err)
	}

	// Reject .. traversal
	for _, p := range []string{"../secret.txt", "sub/../../secret.txt", outsideFile} {
		if _, err := root.ReadFile(p); !errors.Is(err, ErrPathEscape) {
			t.Fatalf("expected ErrPathEscape reading %q, got %v", p, err)
		}
		if err := root.WriteFile(p, []byte("x"), 0o644); !errors.Is(err, ErrPathEscape) {
			t.Fatalf("expected ErrPathEscape writing %q, got %v", p, err)
		}
	}

	// Reject symlink escape on read
	if _, err := root.ReadFile("escape_file"); !errors.Is(err, ErrPathEscape) {
		t.Fatalf("expected ErrPathEscape reading symlink escape_file, got %v", err)
	}
	if _, err := root.ReadFile("escape_dir/secret.txt"); !errors.Is(err, ErrPathEscape) {
		t.Fatalf("expected ErrPathEscape reading via escape_dir, got %v", err)
	}

	// Reject symlink escape on write
	if err := root.WriteFile("escape_file", []byte("pwn"), 0o644); !errors.Is(err, ErrPathEscape) {
		t.Fatalf("expected ErrPathEscape writing escape_file, got %v", err)
	}
	if err := root.WriteFile("escape_dir/new_outside.txt", []byte("pwn"), 0o644); !errors.Is(err, ErrPathEscape) {
		t.Fatalf("expected ErrPathEscape writing inside escape_dir, got %v", err)
	}
}

func TestEngine_Evaluate(t *testing.T) {
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	worktree := t.TempDir()
	if err := os.WriteFile(filepath.Join(worktree, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(worktree, "badlink")); err != nil {
		t.Fatal(err)
	}

	root, err := OpenRoot(worktree)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	eng := NewEngine(root, PolicyRuleBased, map[string]ToolPolicyConfig{
		"bash": {
			ApprovalPolicy: PolicyRuleBased,
			Rules: PolicyRules{
				AllowCmdPrefixes: []string{"git status", "go test"},
				DenyPatterns:     []string{"rm -rf", "--force"},
			},
		},
		"write_file": {
			ApprovalPolicy: PolicyRuleBased,
			Rules: PolicyRules{
				AllowedPaths: []string{"."},
			},
		},
	})

	mustArgs := func(v any) json.RawMessage {
		b, _ := json.Marshal(v)
		return b
	}

	// Simple allowlisted bash command -> Allow
	dec := eng.Evaluate("bash", mustArgs(map[string]string{"command": "git status"}))
	if dec.Kind != DecisionAllow {
		t.Fatalf("expected Allow for 'git status', got %s (%s)", dec.Kind, dec.Reason)
	}

	// Prefix boundary check: git statusx must NOT match "git status"
	dec = eng.Evaluate("bash", mustArgs(map[string]string{"command": "git statusx"}))
	if dec.Kind != DecisionRequireApproval {
		t.Fatalf("expected RequireApproval for 'git statusx', got %s (%s)", dec.Kind, dec.Reason)
	}

	// Chained command with allowlisted prefix -> RequireApproval (or Deny if deny_pattern)
	dec = eng.Evaluate("bash", mustArgs(map[string]string{"command": "git status && echo pwn"}))
	if dec.Kind != DecisionRequireApproval {
		t.Fatalf("expected RequireApproval for chained bash, got %s (%s)", dec.Kind, dec.Reason)
	}

	dec = eng.Evaluate("bash", mustArgs(map[string]string{"command": "git status; cat /etc/passwd"}))
	if dec.Kind != DecisionRequireApproval {
		t.Fatalf("expected RequireApproval for semicolon bash, got %s (%s)", dec.Kind, dec.Reason)
	}

	dec = eng.Evaluate("bash", mustArgs(map[string]string{"command": "git status | head"}))
	if dec.Kind != DecisionRequireApproval {
		t.Fatalf("expected RequireApproval for piped bash, got %s (%s)", dec.Kind, dec.Reason)
	}

	dec = eng.Evaluate("bash", mustArgs(map[string]string{"command": "git status $(id)"}))
	if dec.Kind != DecisionRequireApproval {
		t.Fatalf("expected RequireApproval for $() bash, got %s (%s)", dec.Kind, dec.Reason)
	}

	dec = eng.Evaluate("bash", mustArgs(map[string]string{"command": "git status `id`"}))
	if dec.Kind != DecisionRequireApproval {
		t.Fatalf("expected RequireApproval for backtick bash, got %s (%s)", dec.Kind, dec.Reason)
	}

	dec = eng.Evaluate("bash", mustArgs(map[string]string{"command": "git status > out.txt"}))
	if dec.Kind != DecisionRequireApproval {
		t.Fatalf("expected RequireApproval for redirect bash, got %s (%s)", dec.Kind, dec.Reason)
	}

	// Even PolicyAuto must NOT auto-approve AST-unsafe bash
	autoEng := NewEngine(root, PolicyAuto, map[string]ToolPolicyConfig{
		"bash": {ApprovalPolicy: PolicyAuto},
	})
	dec = autoEng.Evaluate("bash", mustArgs(map[string]string{"command": "echo hi; rm -rf /tmp/x"}))
	if dec.Kind != DecisionRequireApproval {
		t.Fatalf("expected RequireApproval even under PolicyAuto for chained command, got %s", dec.Kind)
	}

	// Deny pattern
	dec = eng.Evaluate("bash", mustArgs(map[string]string{"command": "rm -rf ./tmp"}))
	if dec.Kind != DecisionDeny {
		t.Fatalf("expected Deny for rm -rf, got %s (%s)", dec.Kind, dec.Reason)
	}

	// read_file inside root -> Allow
	dec = eng.Evaluate("read_file", mustArgs(map[string]string{"path": "main.go"}))
	if dec.Kind != DecisionAllow {
		t.Fatalf("expected Allow for read_file inside root, got %s (%s)", dec.Kind, dec.Reason)
	}

	// read_file symlink escape -> Deny
	dec = eng.Evaluate("read_file", mustArgs(map[string]string{"path": "badlink"}))
	if dec.Kind != DecisionDeny {
		t.Fatalf("expected Deny for symlink escape read_file, got %s (%s)", dec.Kind, dec.Reason)
	}

	// write_file traversal -> Deny
	dec = eng.Evaluate("write_file", mustArgs(map[string]string{"path": "../escape.txt"}))
	if dec.Kind != DecisionDeny {
		t.Fatalf("expected Deny for traversal write_file, got %s (%s)", dec.Kind, dec.Reason)
	}

	// fetch_attachment with escape dest_path -> Deny
	dec = eng.Evaluate("fetch_attachment", mustArgs(map[string]string{"attachment_id": "att-1", "dest_path": "badlink"}))
	if dec.Kind != DecisionDeny {
		t.Fatalf("expected Deny for fetch_attachment symlink escape, got %s (%s)", dec.Kind, dec.Reason)
	}
}
