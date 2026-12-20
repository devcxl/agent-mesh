package local

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGrepStreamsLargeFileAndSkipsBinary(t *testing.T) {
	wt := t.TempDir()
	big := filepath.Join(wt, "big.txt")
	f, err := os.Create(big)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Repeat("x", 1024) + "\n"
	for i := 0; i < 8*1024; i++ { // ~8 MiB
		if _, err := f.WriteString(line); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.WriteString("needle at end\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wt, "binary.bin"), []byte("needle\x00binary\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	reg, err := NewRegistry(ExecEnv{WorktreeDir: wt})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	res, err := reg.Execute(context.Background(), "grep", mustJSON(t, map[string]any{
		"pattern": "needle",
	}))
	if err != nil {
		t.Fatalf("grep failed: %v", err)
	}
	if !strings.Contains(res.Content, "big.txt:8193:needle at end") {
		t.Fatalf("expected match in large file, got %q", res.Content)
	}
	if strings.Contains(res.Content, "binary.bin") {
		t.Fatalf("binary file should be skipped, got %q", res.Content)
	}
	if res.Metadata["matches"] != 1 {
		t.Fatalf("metadata matches = %#v, want 1", res.Metadata["matches"])
	}
}

func TestGlobAndGrepHonorContextCancel(t *testing.T) {
	wt := t.TempDir()
	if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reg, err := NewRegistry(ExecEnv{WorktreeDir: wt})
	if err != nil {
		t.Fatal(err)
	}
	defer reg.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := reg.Execute(ctx, "glob", mustJSON(t, map[string]any{"pattern": "**/*"})); !errors.Is(err, context.Canceled) {
		t.Fatalf("glob cancel error = %v, want context.Canceled", err)
	}
	if _, err := reg.Execute(ctx, "grep", mustJSON(t, map[string]any{"pattern": "hello"})); !errors.Is(err, context.Canceled) {
		t.Fatalf("grep cancel error = %v, want context.Canceled", err)
	}
}
