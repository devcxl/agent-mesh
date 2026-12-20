package policy

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestEngine_DefaultRuleBasedAutoAllowsSafeCommandsInRoot(t *testing.T) {
	worktree := t.TempDir()
	if err := os.WriteFile(filepath.Join(worktree, "main.go"), []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(worktree, "internal"), 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := OpenRoot(worktree)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	eng := NewEngine(root, PolicyRuleBased, nil)
	mustArgs := func(command string) json.RawMessage {
		b, _ := json.Marshal(map[string]string{"command": command})
		return b
	}

	for _, cmd := range []string{
		"git status",
		"git diff --stat",
		"go test ./...",
		"ls -la",
		"cat main.go",
		`grep -rn "hello" internal`,
		"echo hi",
		"python3 script.py",
	} {
		dec := eng.Evaluate("bash", mustArgs(cmd))
		if dec.Kind != DecisionAllow {
			t.Fatalf("safe command %q should be auto-allowed, got %s (%s)", cmd, dec.Kind, dec.Reason)
		}
	}

	for _, cmd := range []string{
		"sudo ls",
		"rm -rf ./tmp",
		"rm main.go",
		"curl http://example.com",
		"bash -c ls",
		"env ls",
		"find . -delete",
		"find . -exec cat {} ;",
		"git push",
		"git reset --hard HEAD~1",
		"git clean -fd",
		"chmod 777 main.go",
		"cat /etc/passwd",
		"cat ../outside.txt",
		"git status && echo hi",
		"cat main.go | head",
	} {
		dec := eng.Evaluate("bash", mustArgs(cmd))
		if dec.Kind != DecisionRequireApproval {
			t.Fatalf("command %q must require approval, got %s (%s)", cmd, dec.Kind, dec.Reason)
		}
	}

	// Explicit allow_cmd_prefixes keeps the strict allowlist semantics.
	strict := NewEngine(root, PolicyRuleBased, map[string]ToolPolicyConfig{
		"bash": {
			ApprovalPolicy: PolicyRuleBased,
			Rules:          PolicyRules{AllowCmdPrefixes: []string{"git status"}},
		},
	})
	if dec := strict.Evaluate("bash", mustArgs("git status")); dec.Kind != DecisionAllow {
		t.Fatalf("allowlisted command should be allowed, got %s (%s)", dec.Kind, dec.Reason)
	}
	if dec := strict.Evaluate("bash", mustArgs("ls -la")); dec.Kind != DecisionRequireApproval {
		t.Fatalf("non-allowlisted command should require approval, got %s (%s)", dec.Kind, dec.Reason)
	}
}

func TestEngine_DefaultRuleBasedAllowsWorkspaceWrites(t *testing.T) {
	worktree := t.TempDir()
	root, err := OpenRoot(worktree)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	eng := NewEngine(root, PolicyRuleBased, nil)
	args := func(v any) json.RawMessage {
		b, _ := json.Marshal(v)
		return b
	}

	dec := eng.Evaluate("write_file", args(map[string]string{"path": "sub/new.txt", "content": "ok"}))
	if dec.Kind != DecisionAllow {
		t.Fatalf("workspace write should be allowed, got %s (%s)", dec.Kind, dec.Reason)
	}
	dec = eng.Evaluate("edit_file", args(map[string]string{"path": "main.go"}))
	if dec.Kind != DecisionAllow {
		t.Fatalf("workspace edit should be allowed, got %s (%s)", dec.Kind, dec.Reason)
	}
	dec = eng.Evaluate("fetch_attachment", args(map[string]string{"attachment_id": "a1", "dest_path": "downloads/a.txt"}))
	if dec.Kind != DecisionAllow {
		t.Fatalf("workspace attachment fetch should be allowed, got %s (%s)", dec.Kind, dec.Reason)
	}

	// Escapes remain denied.
	for _, path := range []string{"../escape.txt", "/etc/passwd"} {
		dec = eng.Evaluate("write_file", args(map[string]string{"path": path, "content": "x"}))
		if dec.Kind != DecisionDeny {
			t.Fatalf("write outside root %q must be denied, got %s (%s)", path, dec.Kind, dec.Reason)
		}
	}

	// Explicit require_approval still gates workspace writes.
	strict := NewEngine(root, PolicyRuleBased, map[string]ToolPolicyConfig{
		"write_file": {ApprovalPolicy: PolicyRequireApproval},
	})
	dec = strict.Evaluate("write_file", args(map[string]string{"path": "sub/new.txt", "content": "ok"}))
	if dec.Kind != DecisionRequireApproval {
		t.Fatalf("require_approval must be honored, got %s (%s)", dec.Kind, dec.Reason)
	}
}
