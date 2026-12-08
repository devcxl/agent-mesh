package local

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devcxl/agent-mesh/internal/node/policy"
)

func TestLocalTools_SymlinkEscapeConfinementDirect(t *testing.T) {
	ctx := context.Background()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("TOP_SECRET\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	wt := t.TempDir()
	if err := os.MkdirAll(filepath.Join(wt, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(wt, "escape_file.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(wt, "escape_dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outsideDir, "dangling_new.txt"), filepath.Join(wt, "dangling.txt")); err != nil {
		t.Fatal(err)
	}

	root, err := policy.OpenRoot(wt)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	// Even with PolicyAuto, policy + local tools must block symlink escapes.
	eng := policy.NewEngine(root, policy.PolicyAuto, nil)
	reg, err := NewRegistry(ExecEnv{
		WorktreeDir: wt,
		Root:        root,
		Policy:      eng,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"read_file", map[string]any{"path": "escape_file.txt"}},
		{"read_file", map[string]any{"path": "escape_dir/secret.txt"}},
		{"write_file", map[string]any{"path": "escape_file.txt", "content": "pwn"}},
		{"write_file", map[string]any{"path": "escape_dir/pwn.txt", "content": "pwn"}},
		{"write_file", map[string]any{"path": "dangling.txt", "content": "pwn"}},
		{"edit_file", map[string]any{"path": "escape_file.txt", "old_string": "TOP_SECRET", "new_string": "PWN"}},
		{"edit_file", map[string]any{"path": "escape_dir/secret.txt", "old_string": "TOP_SECRET", "new_string": "PWN"}},
		{"glob", map[string]any{"path": "escape_dir", "pattern": "*"}},
	} {
		_, err := reg.Execute(WithApproved(ctx), tc.tool, mustJSON(t, tc.args))
		if !errors.Is(err, ErrPolicyDenied) {
			t.Fatalf("expected ErrPolicyDenied for %s(%v), got %v", tc.tool, tc.args, err)
		}
	}

	// glob at worktree root must NOT traverse escape_dir to expose outsideDir's secret.txt.
	globRes, err := reg.Execute(ctx, "glob", mustJSON(t, map[string]any{"pattern": "**/*"}))
	if err != nil {
		t.Fatalf("glob root failed: %v", err)
	}
	if strings.Contains(globRes.Content, "secret.txt") {
		t.Fatalf("glob traversed external symlink dir and leaked outside file: %q", globRes.Content)
	}

	// Verify outsideFile was never modified.
	got, err := os.ReadFile(outsideFile)
	if err != nil || string(got) != "TOP_SECRET\n" {
		t.Fatalf("outsideFile was modified or unreadable: data=%q err=%v", got, err)
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "dangling_new.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dangling symlink write created outside file: err=%v", err)
	}
}
