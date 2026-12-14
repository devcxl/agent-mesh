package runtime

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

func TestFileJournalFsyncsDirectoriesOnCreateClaimAndComplete(t *testing.T) {
	var (
		mu     sync.Mutex
		synced []string
	)
	orig := syncDirForJournal
	syncDirForJournal = func(path string) error {
		mu.Lock()
		synced = append(synced, path)
		mu.Unlock()
		return nil
	}
	defer func() { syncDirForJournal = orig }()

	stateDir := filepath.Join(t.TempDir(), "nested", "state")
	journal, err := NewFileExecutionJournal(stateDir, "session-1")
	if err != nil {
		t.Fatalf("NewFileExecutionJournal: %v", err)
	}
	mu.Lock()
	createSynced := append([]string(nil), synced...)
	synced = nil
	mu.Unlock()
	if len(createSynced) == 0 {
		t.Fatal("journal directory creation did not fsync parent/new directories")
	}
	foundJournalDir := false
	for _, p := range createSynced {
		if p == journal.dir {
			foundJournalDir = true
		}
	}
	if !foundJournalDir {
		t.Fatalf("journal dir %s not among synced paths %v", journal.dir, createSynced)
	}

	claim := ExecutionClaim{
		ApprovalID:           "appr-1",
		ToolCallID:           "call_1",
		BlockID:              "block-1",
		ToolName:             "write_file",
		ArgumentsFingerprint: strings.Repeat("a", 64),
	}
	if _, state, err := journal.ClaimExecution(context.Background(), claim); err != nil || state != ClaimCreated {
		t.Fatalf("ClaimExecution state=%v err=%v", state, err)
	}
	mu.Lock()
	claimSynced := append([]string(nil), synced...)
	synced = nil
	mu.Unlock()
	if len(claimSynced) == 0 || claimSynced[0] != journal.dir {
		t.Fatalf("claim did not fsync journal directory %s: %v", journal.dir, claimSynced)
	}
	if _, err := journal.CompleteExecution(context.Background(), "appr-1", ToolResult{Content: "ok"}); err != nil {
		t.Fatalf("CompleteExecution: %v", err)
	}
	mu.Lock()
	completeSynced := append([]string(nil), synced...)
	mu.Unlock()
	if len(completeSynced) == 0 || completeSynced[0] != journal.dir {
		t.Fatalf("completion did not fsync journal directory %s: %v", journal.dir, completeSynced)
	}
}

func TestFileJournalDirSyncFailureFailsClosedWithoutExecuting(t *testing.T) {
	orig := syncDirForJournal
	syncDirForJournal = func(path string) error {
		if strings.HasSuffix(path, "approval-journal") {
			return errors.New("injected dir fsync failure")
		}
		return nil
	}
	defer func() { syncDirForJournal = orig }()
	if _, err := NewFileExecutionJournal(t.TempDir(), "session-1"); err == nil || !strings.Contains(err.Error(), "injected dir fsync failure") {
		t.Fatalf("NewFileExecutionJournal error = %v, want dir fsync failure", err)
	}

	// Create a healthy journal, then inject a failure for the claim directory
	// sync and verify the approved tool never executes.
	syncDirForJournal = syncDir
	journal, err := NewFileExecutionJournal(t.TempDir(), "session-1")
	if err != nil {
		t.Fatal(err)
	}
	journal.syncDir = func(string) error { return errors.New("injected dir fsync failure") }
	tools := &fakeTools{}
	eng, err := NewEngine(Config{
		SessionID: uuid.New(),
		History:   &fakeHistory{},
		LLM:       &fakeLLM{},
		Sink:      &fakeSink{},
		ToolExec:  tools,
		Journal:   journal,
	})
	if err != nil {
		t.Fatal(err)
	}
	block := toolUseBlock("block-1", "call_1", "write_file", `{"path":"x.txt","content":"y"}`)
	res := ApprovalResolution{ApprovalID: "appr-1", MessageBlockID: "block-1", Approved: true}
	out := eng.executeApprovedTool(context.Background(), block, res)
	if !out.IsError || !strings.Contains(out.Content, "failed closed") {
		t.Fatalf("executeApprovedTool result = %+v, want fail-closed error", out)
	}
	if len(tools.calls) != 0 {
		t.Fatalf("tool executed despite failed claim dir fsync: %+v", tools.calls)
	}

	// Completion directory sync failure is surfaced and never silently ignored.
	journal.syncDir = func(string) error { return nil }
	if _, state, err := journal.ClaimExecution(context.Background(), ExecutionClaim{
		ApprovalID: "appr-2", ToolCallID: "call_2", BlockID: "block-2",
		ToolName: "write_file", ArgumentsFingerprint: strings.Repeat("b", 64),
	}); err != nil || state != ClaimCreated {
		t.Fatalf("claim seed state=%v err=%v", state, err)
	}
	journal.syncDir = func(string) error { return errors.New("injected completion fsync failure") }
	if _, err := journal.CompleteExecution(context.Background(), "appr-2", ToolResult{Content: "ok"}); err == nil ||
		!strings.Contains(err.Error(), "injected completion fsync failure") {
		t.Fatalf("CompleteExecution error = %v, want dir fsync failure", err)
	}
	// The directory sync failure happens after rename; ensure temp files were not leaked.
	entries, err := os.ReadDir(journal.dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".claim-") {
			t.Fatalf("leaked temp journal file: %s", entry.Name())
		}
	}
}
