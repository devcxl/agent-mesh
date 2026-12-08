package local

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devcxl/agent-mesh/internal/node/policy"
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
)

type stubSandbox struct {
	lastCfg  sandbox.Config
	lastSpec sandbox.CommandSpec
	res      *sandbox.Result
	err      error
}

func (s *stubSandbox) Run(_ context.Context, cfg sandbox.Config, spec sandbox.CommandSpec) (*sandbox.Result, error) {
	s.lastCfg = cfg
	s.lastSpec = spec
	if s.err != nil {
		return nil, s.err
	}
	return s.res, nil
}

type stubFetcher struct {
	items map[string]struct {
		data []byte
		ct   string
	}
}

func (f *stubFetcher) FetchAttachment(_ context.Context, id string) ([]byte, string, error) {
	item, ok := f.items[id]
	if !ok {
		return nil, "", errors.New("attachment not found")
	}
	return item.data, item.ct, nil
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestLocalTools_AllSevenRegisteredAndFunctional(t *testing.T) {
	ctx := context.Background()
	outsideDir := t.TempDir()
	outsideSecret := filepath.Join(outsideDir, "outside.txt")
	if err := os.WriteFile(outsideSecret, []byte("OUTSIDE_DATA"), 0o600); err != nil {
		t.Fatal(err)
	}

	wt := t.TempDir()
	if err := os.Symlink(outsideSecret, filepath.Join(wt, "escape.txt")); err != nil {
		t.Fatal(err)
	}

	root, err := policy.OpenRoot(wt)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	eng := policy.NewEngine(root, policy.PolicyRuleBased, map[string]policy.ToolPolicyConfig{
		"write_file": {
			ApprovalPolicy: policy.PolicyRuleBased,
			Rules:          policy.PolicyRules{AllowedPaths: []string{"."}},
		},
		"edit_file": {
			ApprovalPolicy: policy.PolicyRuleBased,
			Rules:          policy.PolicyRules{AllowedPaths: []string{"."}},
		},
		"fetch_attachment": {
			ApprovalPolicy: policy.PolicyRuleBased,
			Rules:          policy.PolicyRules{AllowedPaths: []string{"."}},
		},
		"bash": {
			ApprovalPolicy: policy.PolicyRuleBased,
			Rules: policy.PolicyRules{
				AllowCmdPrefixes: []string{"echo"},
				DenyPatterns:     []string{"rm -rf"},
			},
		},
	})

	sb := &stubSandbox{
		res: &sandbox.Result{
			ExitCode: 0,
			Stdout:   []byte("ok token=ghp_0123456789abcdef0123456789abcdef\n"),
		},
	}
	fetcher := &stubFetcher{
		items: map[string]struct {
			data []byte
			ct   string
		}{
			"att-1": {
				data: []byte("config url=postgres://admin:supersecret@db.internal:5432/app\n"),
				ct:   "text/plain",
			},
		},
	}

	reg, err := NewRegistry(ExecEnv{
		WorktreeDir:       wt,
		Root:              root,
		Policy:            eng,
		Sandbox:           sb,
		AttachmentFetcher: fetcher,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	if got := len(reg.List()); got != 7 {
		t.Fatalf("expected 7 tools registered, got %d", got)
	}

	// 1. write_file
	_, err = reg.Execute(ctx, "write_file", mustJSON(t, map[string]any{
		"path":    "sub/code.go",
		"content": "package sub\nconst key = \"AKIAIOSFODNN7EXAMPLE\"\n",
	}))
	if err != nil {
		t.Fatalf("write_file failed: %v", err)
	}

	// 2. read_file (with redaction!)
	readRes, err := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{
		"path": "sub/code.go",
	}))
	if err != nil {
		t.Fatalf("read_file failed: %v", err)
	}
	if strings.Contains(readRes.Content, "AKIAIOSFODNN7EXAMPLE") || !strings.Contains(readRes.Content, "[REDACTED]") {
		t.Fatalf("expected AWS key redacted in read_file output, got: %q", readRes.Content)
	}

	// 3. edit_file
	_, err = reg.Execute(ctx, "edit_file", mustJSON(t, map[string]any{
		"path":       "sub/code.go",
		"old_string": "package sub",
		"new_string": "package main",
	}))
	if err != nil {
		t.Fatalf("edit_file failed: %v", err)
	}

	// 4. glob
	globRes, err := reg.Execute(ctx, "glob", mustJSON(t, map[string]any{
		"pattern": "**/*.go",
	}))
	if err != nil {
		t.Fatalf("glob failed: %v", err)
	}
	if !strings.Contains(globRes.Content, "sub/code.go") {
		t.Fatalf("expected sub/code.go in glob output, got %q", globRes.Content)
	}

	// 5. grep (with redaction!)
	grepRes, err := reg.Execute(ctx, "grep", mustJSON(t, map[string]any{
		"pattern": "const key",
	}))
	if err != nil {
		t.Fatalf("grep failed: %v", err)
	}
	if strings.Contains(grepRes.Content, "AKIAIOSFODNN7EXAMPLE") || !strings.Contains(grepRes.Content, "[REDACTED]") {
		t.Fatalf("expected AWS key redacted in grep output, got %q", grepRes.Content)
	}

	// 6. bash (simple allowlisted + redacted; chained AST blocked)
	bashRes, err := reg.Execute(ctx, "bash", mustJSON(t, map[string]any{
		"command": "echo hi",
	}))
	if err != nil {
		t.Fatalf("bash failed: %v", err)
	}
	if strings.Contains(bashRes.Content, "ghp_0123456789") || !strings.Contains(bashRes.Content, "[REDACTED]") {
		t.Fatalf("expected GitHub token redacted in bash output, got %q", bashRes.Content)
	}

	// AST bypass attempt must require approval
	_, err = reg.Execute(ctx, "bash", mustJSON(t, map[string]any{
		"command": "echo hi; cat /etc/passwd",
	}))
	if !errors.Is(err, ErrApprovalRequired) {
		t.Fatalf("expected ErrApprovalRequired for chained bash, got %v", err)
	}

	// Deny pattern cannot be bypassed even with WithApproved(ctx)
	_, err = reg.Execute(WithApproved(ctx), "bash", mustJSON(t, map[string]any{
		"command": "rm -rf /",
	}))
	if !errors.Is(err, ErrPolicyDenied) {
		t.Fatalf("expected ErrPolicyDenied for rm -rf even with approval, got %v", err)
	}

	// 7. fetch_attachment (with redaction + root confinement)
	attRes, err := reg.Execute(ctx, "fetch_attachment", mustJSON(t, map[string]any{
		"attachment_id": "att-1",
		"dest_path":     "downloads/db.txt",
	}))
	if err != nil {
		t.Fatalf("fetch_attachment failed: %v", err)
	}
	if strings.Contains(attRes.Content, "supersecret") || !strings.Contains(attRes.Content, "[REDACTED]") {
		t.Fatalf("expected URI credentials redacted in fetch_attachment output, got %q", attRes.Content)
	}

	// Symlink escape attempts must be denied even with WithApproved(ctx)
	for _, call := range []struct {
		tool string
		args any
	}{
		{"read_file", map[string]any{"path": "escape.txt"}},
		{"write_file", map[string]any{"path": "escape.txt", "content": "x"}},
		{"fetch_attachment", map[string]any{"attachment_id": "att-1", "dest_path": "escape.txt"}},
	} {
		_, err = reg.Execute(WithApproved(ctx), call.tool, mustJSON(t, call.args))
		if !errors.Is(err, ErrPolicyDenied) {
			t.Fatalf("expected ErrPolicyDenied for %s symlink escape, got %v", call.tool, err)
		}
	}
}

func TestLocalTools_32KBTruncationAndRedaction(t *testing.T) {
	ctx := context.Background()
	wt := t.TempDir()

	// Build a >40KB file containing secrets near the beginning AND near the end
	var b strings.Builder
	b.WriteString("START_SECRET=sk-ant-api03-abcdefghijklmnopqrstuvwxyz012345\n")
	line := strings.Repeat("0123456789abcdef", 4) + "\n" // 65 bytes
	for b.Len() < 40*1024 {
		b.WriteString(line)
	}
	b.WriteString("END_SECRET=ghp_0123456789abcdef0123456789abcdef\n")

	if err := os.WriteFile(filepath.Join(wt, "big.txt"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	reg, err := NewRegistry(ExecEnv{
		WorktreeDir: wt,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	res, err := reg.Execute(ctx, "read_file", mustJSON(t, map[string]any{
		"path": "big.txt",
	}))
	if err != nil {
		t.Fatalf("read_file big.txt failed: %v", err)
	}

	if !res.Truncated {
		t.Fatalf("expected Truncated=true for >32KB output")
	}
	if len(res.Content) > DefaultMaxOutputBytes {
		t.Fatalf("expected Content <= %d bytes, got %d", DefaultMaxOutputBytes, len(res.Content))
	}
	if len(res.FullOutput) <= DefaultMaxOutputBytes {
		t.Fatalf("expected FullOutput > %d bytes, got %d", DefaultMaxOutputBytes, len(res.FullOutput))
	}
	if strings.Contains(res.Content, "sk-ant-api03") || strings.Contains(res.FullOutput, "sk-ant-api03") {
		t.Fatalf("Anthropic secret leaked in truncated or full output")
	}
	if strings.Contains(res.FullOutput, "ghp_0123456789") {
		t.Fatalf("GitHub token at end of >32KB file leaked in FullOutput")
	}
	if len(res.Redactions) != 2 {
		t.Fatalf("expected 2 redaction findings, got %d", len(res.Redactions))
	}
}
