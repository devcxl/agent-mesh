//go:build agentmesh_restore_dev

package gitops

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func createSparseFile(t *testing.T, path string, size int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(size); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func sha256OfZeros(t *testing.T, size int64) string {
	t.Helper()
	h := sha256.New()
	chunk := make([]byte, 64*1024)
	remaining := size
	for remaining > 0 {
		n := int64(len(chunk))
		if remaining < n {
			n = remaining
		}
		if _, err := h.Write(chunk[:n]); err != nil {
			t.Fatal(err)
		}
		remaining -= n
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestPrepareRestoreStreamsLargeProtectedFileWithoutWholeRead(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	head := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	tree := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD^{tree}"))

	const fileSize int64 = 64 * 1024 * 1024
	full := filepath.Join(repo, "huge-oversized.bin")
	createSparseFile(t, full, fileSize)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	plan, err := PrepareRestore(ctx, repo, RestoreOptions{
		TargetTreeSHA:      tree,
		TargetBranchName:   "main",
		TargetHeadSHA:      head,
		SkipSafetySnapshot: true,
		MaxFileSizeBytes:   1024,
	})
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatalf("PrepareRestore: %v", err)
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta >= uint64(fileSize/2) {
		t.Fatalf("PrepareRestore allocated %d bytes for a %d-byte protected file; large files must be streamed", delta, fileSize)
	}
	var entry *ProtectedPath
	for i := range plan.Protected {
		if plan.Protected[i].Path == "huge-oversized.bin" {
			entry = &plan.Protected[i]
			break
		}
	}
	if entry == nil {
		t.Fatalf("oversized protected path missing from manifest: %+v", plan.Protected)
	}
	if !entry.Oversized || entry.Size != fileSize {
		t.Fatalf("protected metadata = %+v, want oversized size=%d", *entry, fileSize)
	}
	if want := sha256OfZeros(t, fileSize); entry.SHA256 != want {
		t.Fatalf("protected sha256 = %q, want %q", entry.SHA256, want)
	}
	for _, backup := range plan.ProtectedBackups {
		if backup.Path == "huge-oversized.bin" {
			t.Fatalf("oversized protected file must not be copied into ProtectedBackups")
		}
	}
}

func TestRestoreProtectedTrackedBackupCapAndBlobFallback(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	small := bytes.Repeat([]byte("S"), 64)
	big := bytes.Repeat([]byte("B"), 512)
	commitRepoFile(t, repo, "certs/small.pem", small, "add small sensitive file")
	head := commitRepoFile(t, repo, "certs/big.pem", big, "add large sensitive file")
	tree := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD^{tree}"))

	plan, err := PrepareRestore(ctx, repo, RestoreOptions{
		TargetTreeSHA:      tree,
		TargetBranchName:   "main",
		TargetHeadSHA:      head,
		MaxFileSizeBytes:   128,
		SafetyCheckpointID: "safety-backup-cap",
	})
	if err != nil {
		t.Fatalf("PrepareRestore: %v", err)
	}
	byPath := map[string]ProtectedPath{}
	for _, item := range plan.Protected {
		byPath[item.Path] = item
	}
	smallEntry, ok := byPath["certs/small.pem"]
	if !ok || !smallEntry.Tracked || !smallEntry.Sensitive || smallEntry.Oversized {
		t.Fatalf("small protected metadata = %+v (present=%v)", smallEntry, ok)
	}
	if smallEntry.SHA256 == "" || smallEntry.BlobSHA == "" {
		t.Fatalf("small protected entry missing hashes: %+v", smallEntry)
	}
	bigEntry, ok := byPath["certs/big.pem"]
	if !ok || !bigEntry.Tracked || !bigEntry.Oversized {
		t.Fatalf("big protected metadata = %+v (present=%v)", bigEntry, ok)
	}
	if bigEntry.SHA256 == "" || bigEntry.BlobSHA == "" {
		t.Fatalf("large tracked protected entry must retain streaming SHA256 and blob SHA: %+v", bigEntry)
	}

	backups := map[string]ProtectedFileBackup{}
	for _, backup := range plan.ProtectedBackups {
		backups[backup.Path] = backup
	}
	if backup, ok := backups["certs/small.pem"]; !ok {
		t.Fatalf("bounded tracked sensitive file missing from backups")
	} else if !bytes.Equal(backup.Data, small) {
		t.Fatalf("small backup data mismatch: got %d bytes want %d", len(backup.Data), len(small))
	}
	if _, ok := backups["certs/big.pem"]; ok {
		t.Fatalf("oversized tracked protected file must be skipped from in-memory backups")
	}

	_, err = plan.Apply(ctx, RestoreHooks{
		Fault: func(step string) error {
			if step == "after_read_tree" {
				return errors.New("injected failure after read-tree")
			}
			return nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("Apply error = %v, want injected failure", err)
	}
	if err := RollbackRestore(ctx, plan.RollbackInput()); err != nil {
		t.Fatalf("RollbackRestore: %v", err)
	}
	gotSmall, err := os.ReadFile(filepath.Join(repo, "certs", "small.pem"))
	if err != nil || !bytes.Equal(gotSmall, small) {
		t.Fatalf("small protected file after rollback = %d bytes err=%v", len(gotSmall), err)
	}
	gotBig, err := os.ReadFile(filepath.Join(repo, "certs", "big.pem"))
	if err != nil || !bytes.Equal(gotBig, big) {
		t.Fatalf("large protected file after rollback = %d bytes err=%v", len(gotBig), err)
	}
}

func TestRestoreRollbackVerifiesLargeProtectedFileWithoutWholeRead(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	head := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD"))
	tree := strings.TrimSpace(mustGit(t, repo, "rev-parse", "HEAD^{tree}"))

	const fileSize int64 = 32 * 1024 * 1024
	full := filepath.Join(repo, "huge-rollback.bin")
	createSparseFile(t, full, fileSize)

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	_, err := RestoreSnapshot(ctx, repo, RestoreOptions{
		TargetTreeSHA:      tree,
		TargetBranchName:   "main",
		TargetHeadSHA:      head,
		MaxFileSizeBytes:   1024,
		SafetyCheckpointID: "safety-large-rollback",
		Fault: func(step string) error {
			if step == "after_read_tree" {
				return errors.New("injected failure after read-tree")
			}
			return nil
		},
	})
	runtime.ReadMemStats(&after)
	if err == nil || !strings.Contains(err.Error(), "injected failure") {
		t.Fatalf("RestoreSnapshot error = %v, want injected failure with successful rollback", err)
	}
	if delta := after.TotalAlloc - before.TotalAlloc; delta >= uint64(fileSize/2) {
		t.Fatalf("restore/rollback allocated %d bytes for a %d-byte protected file; verification must stream", delta, fileSize)
	}
	info, err := os.Stat(full)
	if err != nil {
		t.Fatalf("large protected file lost after rollback: %v", err)
	}
	if info.Size() != fileSize {
		t.Fatalf("large protected file size = %d, want %d", info.Size(), fileSize)
	}
}
