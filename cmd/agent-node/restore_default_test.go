//go:build !agentmesh_restore_dev

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/internal/node/gitops"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

func TestDefaultLocalServiceDoesNotExposeDestructiveRestoreEndpoints(t *testing.T) {
	service, _ := newStatusTestService(t)
	// Even if a caller attaches the disabled placeholder, no destructive
	// handler may be registered.
	service.SetRestoreService(&worktreeRestoreService{})

	repo := newRestoreRepo(t)
	req := worktreerestore.Request{
		WorktreeID: "wt-1", SessionID: "session-1", CheckpointID: "checkpoint-1",
		TargetTreeSHA: repo.targetTree, TargetHeadSHA: repo.targetHead,
		TargetBranchName: "main", IdempotencyKey: "default-disabled-key",
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		method string
		path   string
		body   []byte
	}{
		{name: "restore POST", method: http.MethodPost, path: "/v1/worktree/restore", body: raw},
		{name: "restore POST malformed", method: http.MethodPost, path: "/v1/worktree/restore", body: []byte("{not-json")},
		{name: "restore GET status", method: http.MethodGet, path: "/v1/worktree/restore?idempotency_key=default-disabled-key"},
		{name: "complete POST", method: http.MethodPost, path: "/v1/worktree/restore/complete", body: []byte(`{"idempotency_key":"default-disabled-key"}`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			httpReq := httptest.NewRequest(tc.method, tc.path, bytes.NewReader(tc.body))
			httpReq.Header.Set("Authorization", "Bearer test-token")
			httpReq.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			service.srv.Handler.ServeHTTP(rec, httpReq)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("%s %s status = %d body=%s, want 404 (endpoint not registered)", tc.method, tc.path, rec.Code, rec.Body.String())
			}
			if strings.Contains(rec.Body.String(), "disk_restored") {
				t.Fatalf("disabled endpoint returned restore result: %s", rec.Body.String())
			}
		})
	}
	assertRepoAtPreRestore(t, repo)
}

func TestDefaultQuarantineBlocksAffectedWorktreeAndPreservesArtifacts(t *testing.T) {
	stateParent := t.TempDir()
	stateDir := filepath.Join(stateParent, "restore-state")
	store, err := worktreerestore.OpenStore(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	rec := worktreerestore.NewRecord(worktreerestore.Request{
		WorktreeID: "wt-1", SessionID: "session-1", CheckpointID: "checkpoint-1",
		TargetTreeSHA: "tree", IdempotencyKey: "interrupted-key",
	}, time.Unix(1700000000, 0))
	rec.Result.Stage = worktreerestore.StageRestoringGit
	rec.Recovery = &worktreerestore.Recovery{
		WorktreeDir: "/tmp/repo",
		Target:      gitops.RestoreTarget{TreeSHA: "tree"},
	}
	if err := store.Save(rec); err != nil {
		t.Fatal(err)
	}
	artifactData := []byte("original-index-bytes")
	if err := store.SaveArtifact("interrupted-key", "index", artifactData); err != nil {
		t.Fatal(err)
	}
	keySum := sha256.Sum256([]byte("interrupted-key"))
	recordPath := filepath.Join(stateDir, hex.EncodeToString(keySum[:])+".json")
	artifactPath := filepath.Join(stateDir, "artifacts")
	recordBefore, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}

	inspection := worktreerestore.InspectState(stateDir)
	if !inspection.HasBlocking() {
		t.Fatalf("unresolved restore not detected: %+v", inspection)
	}
	err = inspection.CheckWorktree("wt-1")
	if err == nil || !strings.Contains(err.Error(), "worktree wt-1") ||
		!strings.Contains(err.Error(), "production build") || !strings.Contains(err.Error(), "artifacts preserved") {
		t.Fatalf("wt-1 quarantine error = %v", err)
	}
	if err := inspection.CheckWorktree("wt-2"); err != nil {
		t.Fatalf("unrelated worktree blocked: %v", err)
	}
	cfg := &Config{StateDir: stateParent, WorktreeID: "wt-1"}
	if err := checkSingleRestoreQuarantine(cfg); err == nil {
		t.Fatal("single/follow quarantine check allowed unresolved worktree")
	}
	cfg.WorktreeID = "wt-2"
	if err := checkSingleRestoreQuarantine(cfg); err != nil {
		t.Fatalf("unrelated worktree rejected: %v", err)
	}

	recordAfter, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatalf("quarantine inspection deleted record: %v", err)
	}
	if !bytes.Equal(recordBefore, recordAfter) {
		t.Fatal("quarantine inspection mutated record bytes")
	}
	entries, err := os.ReadDir(artifactPath)
	if err != nil || len(entries) != 1 {
		t.Fatalf("quarantine inspection did not preserve artifact: entries=%v err=%v", entries, err)
	}
	gotArtifact, err := os.ReadFile(filepath.Join(artifactPath, entries[0].Name()))
	if err != nil || !bytes.Equal(gotArtifact, artifactData) {
		t.Fatalf("artifact changed after inspection: %q err=%v", gotArtifact, err)
	}
}

func TestDefaultQuarantineSurfacesCorruptAndUnreadableStateGlobally(t *testing.T) {
	stateParent := t.TempDir()
	stateDir := filepath.Join(stateParent, "restore-state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	corruptPath := filepath.Join(stateDir, "corrupt.json")
	if err := os.WriteFile(corruptPath, []byte("{not valid json"), 0o600); err != nil {
		t.Fatal(err)
	}
	unexpectedDir := filepath.Join(stateDir, "unreadable.json")
	if err := os.Mkdir(unexpectedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tempPath := filepath.Join(stateDir, ".restore-leftover.tmp")
	if err := os.WriteFile(tempPath, []byte("tmp"), 0o600); err != nil {
		t.Fatal(err)
	}

	inspection := worktreerestore.InspectState(stateDir)
	if !inspection.HasBlocking() || len(inspection.GlobalIssues) < 2 {
		t.Fatalf("corrupt/unreadable state not surfaced globally: %+v", inspection)
	}
	for _, wt := range []string{"wt-1", "wt-2"} {
		err := inspection.CheckWorktree(wt)
		if err == nil || !strings.Contains(err.Error(), stateDir) {
			t.Fatalf("worktree %s not blocked on corrupt state: %v", wt, err)
		}
	}
	cfg := &Config{StateDir: stateParent, WorktreeID: "wt-1"}
	if err := checkSingleRestoreQuarantine(cfg); err == nil {
		t.Fatal("corrupt restore state did not block single/follow startup")
	}
	for _, path := range []string{corruptPath, unexpectedDir, tempPath} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("quarantine inspection deleted %s: %v", path, err)
		}
	}
}

func TestDefaultQuarantineClassifiesResolvedFailureButNotUnsafeStates(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "restore-state")
	store, err := worktreerestore.OpenStore(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	rec := worktreerestore.NewRecord(worktreerestore.Request{
		WorktreeID: "wt-safe", SessionID: "s", CheckpointID: "cp",
		TargetTreeSHA: "tree", IdempotencyKey: "rolled-back",
	}, time.Now())
	rec.Result.Stage = worktreerestore.StageFailed
	rec.Result.RolledBack = true
	rec.Result.ErrorCode = worktreerestore.CodeRestoreFailed
	rec.Result.Error = "rolled back"
	if err := store.Save(rec); err != nil {
		t.Fatal(err)
	}
	if inspection := worktreerestore.InspectState(stateDir); inspection.HasBlocking() {
		t.Fatalf("verified rolled-back failure quarantined: %+v", inspection)
	}

	awaiting := worktreerestore.NewRecord(worktreerestore.Request{
		WorktreeID: "wt-unsafe", SessionID: "s", CheckpointID: "cp",
		TargetTreeSHA: "tree", IdempotencyKey: "awaiting-hub",
	}, time.Now())
	awaiting.Result.Stage = worktreerestore.StageAwaitingHub
	awaiting.Result.DiskRestored = true
	awaiting.Result.HubPending = true
	awaiting.Recovery = &worktreerestore.Recovery{WorktreeDir: "/tmp/wt-unsafe"}
	if err := store.Save(awaiting); err != nil {
		t.Fatal(err)
	}
	if err := worktreerestore.InspectState(stateDir).CheckWorktree("wt-unsafe"); err == nil {
		t.Fatal("awaiting_hub restore was not quarantined")
	}

	failed := worktreerestore.NewRecord(worktreerestore.Request{
		WorktreeID: "wt-failed-rollback", SessionID: "s", CheckpointID: "cp",
		TargetTreeSHA: "tree", IdempotencyKey: "failed-rollback",
	}, time.Now())
	failed.Result.Stage = worktreerestore.StageFailed
	failed.Result.RolledBack = false
	if err := store.Save(failed); err != nil {
		t.Fatal(err)
	}
	if err := worktreerestore.InspectState(stateDir).CheckWorktree("wt-failed-rollback"); err == nil {
		t.Fatal("failed rollback restore was not quarantined")
	}
}

func TestDefaultDaemonWorkerBlocksQuarantinedWorktreeBeforeClaimOrLease(t *testing.T) {
	h := newWorkerHarness(t)
	work := queuedWork()
	quarantineErr := errors.New("worktree restore state quarantined for " + work.WorktreeID)
	h.worker.quarantine = func(worktreeID string) error {
		if worktreeID == work.WorktreeID {
			return quarantineErr
		}
		return nil
	}
	h.runWork(work)

	if len(h.control.claimCalls) != 0 {
		t.Fatalf("quarantined worktree claimed work: %+v", h.control.claimCalls)
	}
	if h.lease.acquireHits != 0 || h.lease.releaseHits != 0 {
		t.Fatalf("quarantined worktree acquired/released lease: %d/%d", h.lease.acquireHits, h.lease.releaseHits)
	}
	if h.engine.runCalls != 0 || len(h.engine.finishCalls) != 0 {
		t.Fatalf("quarantined worktree ran engine: run=%d finish=%d", h.engine.runCalls, len(h.engine.finishCalls))
	}
	if got := h.control.snapshotFinish(); len(got) != 0 {
		t.Fatalf("quarantined worker terminalized session: %+v", got)
	}
	if len(h.lockPaths) != 0 {
		t.Fatalf("quarantined worker acquired local lock: %v", h.lockPaths)
	}
	entry := h.lastSessionState(t, work)
	if entry.State != "quarantined" || !strings.Contains(entry.LastError, "quarantined") {
		t.Fatalf("session status = %+v, want quarantined", entry)
	}
	if snap := h.status.Snapshot(); !strings.Contains(snap.LastError, "quarantined") {
		t.Fatalf("daemon status last_error = %q, want quarantine", snap.LastError)
	}
}

func TestDefaultDaemonQuarantineStartupReportsStatusAndAllowsHealthyWorktree(t *testing.T) {
	stateParent := t.TempDir()
	stateDir := filepath.Join(stateParent, "restore-state")
	store, err := worktreerestore.OpenStore(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	rec := worktreerestore.NewRecord(worktreerestore.Request{
		WorktreeID: "wt-blocked", SessionID: "s1", CheckpointID: "cp-1",
		TargetTreeSHA: "tree", IdempotencyKey: "daemon-blocked",
	}, time.Now())
	rec.Result.Stage = worktreerestore.StageSafetySnapshot
	rec.Recovery = &worktreerestore.Recovery{WorktreeDir: "/tmp/blocked"}
	if err := store.Save(rec); err != nil {
		t.Fatal(err)
	}
	status := newDaemonStatusStore("node-1", "test", "v1", 4, time.Now)
	quarantine := newDaemonRestoreQuarantine(&Config{StateDir: stateParent}, status)
	if quarantine == nil {
		t.Fatal("default build daemon quarantine hook missing")
	}
	if snap := status.Snapshot(); !strings.Contains(snap.LastError, "quarantined") || !strings.Contains(snap.LastError, "wt-blocked") {
		t.Fatalf("startup status last_error = %q", snap.LastError)
	}
	if err := quarantine("wt-blocked"); err == nil {
		t.Fatal("blocked worktree not rejected")
	}
	if err := quarantine("wt-healthy"); err != nil {
		t.Fatalf("healthy worktree rejected: %v", err)
	}
}
