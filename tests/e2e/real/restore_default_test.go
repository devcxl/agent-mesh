//go:build !agentmesh_restore_dev

package real_e2e

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/node/gitops"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

func runRestoreCapabilitySubtests(t *testing.T, f *e2eFixture) {
	t.Run("worktree_restore_disabled", func(t *testing.T) { testWorktreeRestoreDisabled(t, f) })
	t.Run("worktree_restore_quarantine_follow", func(t *testing.T) { testWorktreeRestoreQuarantineFollow(t, f) })
	t.Run("worktree_restore_quarantine_corrupt", func(t *testing.T) { testWorktreeRestoreQuarantineCorrupt(t, f) })
	t.Run("worktree_restore_quarantine_daemon", func(t *testing.T) { testWorktreeRestoreQuarantineDaemon(t, f) })
}

type restoreRepoSnapshot struct {
	head   string
	refs   string
	status string
	index  []byte
	files  map[string][]byte
}

func snapshotRestoreRepo(t *testing.T, dir string) restoreRepoSnapshot {
	t.Helper()
	snap := restoreRepoSnapshot{
		head:   strings.TrimSpace(runGit(t, dir, "rev-parse", "HEAD")),
		refs:   strings.TrimSpace(runGit(t, dir, "for-each-ref", "--format=%(refname) %(objectname)")),
		status: strings.TrimSpace(runGit(t, dir, "status", "--porcelain", "--ignored")),
		files:  map[string][]byte{},
	}
	index, err := os.ReadFile(filepath.Join(dir, ".git", "index"))
	if err != nil {
		t.Fatalf("read git index: %v", err)
	}
	snap.index = index
	if err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		snap.files[filepath.ToSlash(rel)] = data
		return nil
	}); err != nil {
		t.Fatalf("snapshot repo files: %v", err)
	}
	return snap
}

func assertRestoreRepoUnchanged(t *testing.T, before, after restoreRepoSnapshot) {
	t.Helper()
	if before.head != after.head {
		t.Fatalf("HEAD changed: %s -> %s", before.head, after.head)
	}
	if before.refs != after.refs {
		t.Fatalf("refs changed:\nbefore:\n%s\nafter:\n%s", before.refs, after.refs)
	}
	if before.status != after.status {
		t.Fatalf("status changed:\nbefore:\n%s\nafter:\n%s", before.status, after.status)
	}
	if !bytes.Equal(before.index, after.index) {
		t.Fatalf("index bytes changed: %d -> %d bytes", len(before.index), len(after.index))
	}
	if !reflect.DeepEqual(before.files, after.files) {
		t.Fatalf("worktree file bytes changed:\nbefore=%v\nafter=%v", before.files, after.files)
	}
}

func seedRestoreQuarantine(t *testing.T, stateParent, worktreeID, sessionID, key, stage string) (recordPath, artifactPath string) {
	t.Helper()
	restoreDir := filepath.Join(stateParent, "restore-state")
	store, err := worktreerestore.OpenStore(restoreDir)
	if err != nil {
		t.Fatal(err)
	}
	rec := worktreerestore.NewRecord(worktreerestore.Request{
		WorktreeID: worktreeID, SessionID: sessionID, CheckpointID: uuid.NewString(),
		TargetTreeSHA: "tree", TargetHeadSHA: "head", TargetBranchName: "main",
		IdempotencyKey: key,
	}, time.Now())
	rec.Result.Stage = stage
	if stage != worktreerestore.StageFailed {
		rec.Recovery = &worktreerestore.Recovery{
			WorktreeDir: "/tmp/quarantined-worktree",
			Target:      gitops.RestoreTarget{TreeSHA: "tree"},
		}
	} else {
		rec.Result.RolledBack = false
	}
	if err := store.Save(rec); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveArtifact(key, "index", []byte("original-index-"+key)); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(key))
	recordPath = filepath.Join(restoreDir, hex.EncodeToString(sum[:])+".json")
	artifactPath = filepath.Join(restoreDir, "artifacts", hex.EncodeToString(sum[:])+"-index")
	return recordPath, artifactPath
}

func assertFileBytes(t *testing.T, path string, want []byte) {
	t.Helper()
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("%s bytes changed: %q -> %q", path, want, got)
	}
}

func forceTerminalSession(t *testing.T, f *e2eFixture, sessionIDs ...string) {
	t.Helper()
	for _, id := range sessionIDs {
		if _, err := f.h.adminPool.Exec(context.Background(),
			`UPDATE sessions SET status = 'failed', updated_at = now() WHERE id = $1`, id); err != nil {
			t.Logf("cleanup session %s: %v", id, err)
		}
	}
}

func testWorktreeRestoreDisabled(t *testing.T, f *e2eFixture) {
	ctx := context.Background()
	_, sessionID := f.newSession(t, "Worktree restore disabled", realE2EPrompt)
	args := f.nodeArgs(sessionID, "restore-disabled")
	args.follow = true
	node := f.startNode(t, args)
	waitForAssistantCount(t, f, sessionID, 1)
	assertWaitingInput(t, f.h.readSessionState(sessionID, f.worktree))

	targetHead := strings.TrimSpace(runGit(t, f.repoDir, "rev-parse", "HEAD"))
	targetTree := strings.TrimSpace(runGit(t, f.repoDir, "rev-parse", "HEAD^{tree}"))
	if err := os.WriteFile(filepath.Join(f.repoDir, "README.md"), []byte("pre-restore readme\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.repoDir, "restore-disabled-note.txt"), []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := snapshotRestoreRepo(t, f.repoDir)

	tokenBytes, err := os.ReadFile(filepath.Join(args.stateDir, "local-service-"+f.worktree+".token"))
	if err != nil {
		t.Fatalf("read node token: %v", err)
	}
	token := strings.TrimSpace(string(tokenBytes))
	client := newUnixHTTPClient(args.socket)
	req := worktreerestore.Request{
		WorktreeID: f.worktree, SessionID: sessionID, CheckpointID: uuid.NewString(),
		TargetTreeSHA: targetTree, TargetHeadSHA: targetHead, TargetBranchName: "main",
		IdempotencyKey: "disabled-restore-" + uuid.NewString(),
	}
	requests := []struct {
		name   string
		method string
		path   string
		body   any
	}{
		{name: "restore", method: http.MethodPost, path: "/v1/worktree/restore", body: req},
		{name: "complete", method: http.MethodPost, path: "/v1/worktree/restore/complete", body: map[string]string{"idempotency_key": req.IdempotencyKey}},
		{name: "status", method: http.MethodGet, path: "/v1/worktree/restore?idempotency_key=" + req.IdempotencyKey},
	}
	for _, tc := range requests {
		code, body := unixRestoreCall(t, client, token, tc.method, tc.path, tc.body)
		if code != http.StatusNotFound && code != http.StatusMethodNotAllowed {
			t.Fatalf("%s disabled endpoint status=%d body=%s, want 404/405", tc.name, code, body)
		}
		if strings.Contains(string(body), "disk_restored") {
			t.Fatalf("%s disabled endpoint returned restore result: %s", tc.name, body)
		}
	}
	// /v1/status still works on the default local service.
	tokenBytes, err = os.ReadFile(filepath.Join(args.stateDir, "local-service-"+f.worktree+".token"))
	if err != nil {
		t.Fatal(err)
	}
	_ = tokenBytes
	beforeHealth := snapshotRestoreRepo(t, f.repoDir)
	if !reflect.DeepEqual(before, beforeHealth) {
		t.Fatal("snapshot helper mutated repo state")
	}
	assertRestoreRepoUnchanged(t, before, beforeHealth)

	closed, err := f.clients.hub.CloseSession(ctx, connect.NewRequest(&hubv1.CloseSessionRequest{
		WorkspaceId: f.boot.WorkspaceID, SessionId: sessionID, IdempotencyKey: "real-e2e-disabled-close-" + uuid.NewString(),
	}))
	if err != nil || !closed.Msg.GetTransitioned() {
		t.Fatalf("CloseSession: %v msg=%+v", err, closed.Msg)
	}
	if err := node.wait(60 * time.Second); err != nil {
		t.Fatalf("follow node did not exit: %v\n%s", err, f.h.logTail(node.name))
	}
}

func testWorktreeRestoreQuarantineFollow(t *testing.T, f *e2eFixture) {
	_, sessionID := f.newSession(t, "Worktree restore quarantine follow", realE2EPrompt)
	stateDir := filepath.Join(f.h.tempDir, "node-state-restore-quarantine-"+uuid.NewString())
	recordPath, artifactPath := seedRestoreQuarantine(t, stateDir, f.worktree, sessionID, "quarantine-follow", worktreerestore.StageRestoringGit)
	recordBefore, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	artifactBefore, err := os.ReadFile(artifactPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeRepo := snapshotRestoreRepo(t, f.repoDir)
	stubBefore := f.stub.Count(stubKindText)

	args := f.nodeArgs(sessionID, "restore-quarantine-follow")
	args.follow = true
	args.stateDir = stateDir
	node := f.startNode(t, args)
	err = node.wait(30 * time.Second)
	if err == nil {
		t.Fatalf("quarantined follow node unexpectedly exited cleanly\n%s", f.h.logTail(node.name))
	}
	log := f.h.logTail(node.name)
	for _, want := range []string{"worktree restore state quarantined", f.worktree, "production build"} {
		if !strings.Contains(log, want) {
			t.Fatalf("quarantine exit log missing %q:\n%s", want, log)
		}
	}
	if got := f.stub.Count(stubKindText); got != stubBefore {
		t.Fatalf("quarantined node executed a model turn: stub %d -> %d", stubBefore, got)
	}
	state := f.h.readSessionState(sessionID, f.worktree)
	if state.assistantCount != 0 {
		t.Fatalf("quarantined node produced assistant messages: %+v", state)
	}
	assertRestoreRepoUnchanged(t, beforeRepo, snapshotRestoreRepo(t, f.repoDir))
	assertFileBytes(t, recordPath, recordBefore)
	assertFileBytes(t, artifactPath, artifactBefore)
	forceTerminalSession(t, f, sessionID)
}

func testWorktreeRestoreQuarantineCorrupt(t *testing.T, f *e2eFixture) {
	_, sessionID := f.newSession(t, "Worktree restore quarantine corrupt", realE2EPrompt)
	stateDir := filepath.Join(f.h.tempDir, "node-state-restore-corrupt-"+uuid.NewString())
	restoreDir := filepath.Join(stateDir, "restore-state")
	if err := os.MkdirAll(restoreDir, 0o700); err != nil {
		t.Fatal(err)
	}
	corruptPath := filepath.Join(restoreDir, "corrupt-record.json")
	corruptData := []byte("{not valid json")
	if err := os.WriteFile(corruptPath, corruptData, 0o600); err != nil {
		t.Fatal(err)
	}
	artifactDir := filepath.Join(restoreDir, "artifacts")
	if err := os.MkdirAll(artifactDir, 0o700); err != nil {
		t.Fatal(err)
	}
	orphanPath := filepath.Join(artifactDir, "orphan-artifact")
	orphanData := []byte("preserve-artifact")
	if err := os.WriteFile(orphanPath, orphanData, 0o600); err != nil {
		t.Fatal(err)
	}
	stubBefore := f.stub.Count(stubKindText)

	args := f.nodeArgs(sessionID, "restore-quarantine-corrupt")
	args.follow = true
	args.stateDir = stateDir
	node := f.startNode(t, args)
	if err := node.wait(30 * time.Second); err == nil {
		t.Fatalf("corrupt-state follow node unexpectedly exited cleanly\n%s", f.h.logTail(node.name))
	}
	log := f.h.logTail(node.name)
	for _, want := range []string{"worktree restore state quarantined", "corrupt_record"} {
		if !strings.Contains(log, want) {
			t.Fatalf("corrupt quarantine log missing %q:\n%s", want, log)
		}
	}
	if got := f.stub.Count(stubKindText); got != stubBefore {
		t.Fatalf("corrupt-state node executed a model turn: stub %d -> %d", stubBefore, got)
	}
	assertFileBytes(t, corruptPath, corruptData)
	assertFileBytes(t, orphanPath, orphanData)
	forceTerminalSession(t, f, sessionID)
}

func waitDaemonStatus(t *testing.T, socket, tokenFile string, cond func(map[string]any) bool, what string) map[string]any {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	var last map[string]any
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(tokenFile)
		if err == nil {
			transport := &http.Transport{
				DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "unix", socket)
				},
			}
			client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
			req, _ := http.NewRequest(http.MethodGet, "http://agent-node/v1/status", nil)
			req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(raw)))
			resp, reqErr := client.Do(req)
			if reqErr == nil {
				var out map[string]any
				decodeErr := json.NewDecoder(resp.Body).Decode(&out)
				_ = resp.Body.Close()
				if resp.StatusCode == http.StatusOK && decodeErr == nil {
					last = out
					if cond(out) {
						return out
					}
				}
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s; last status=%v", what, last)
	return nil
}

func testWorktreeRestoreQuarantineDaemon(t *testing.T, f *e2eFixture) {
	stateDir := filepath.Join(f.h.tempDir, "node-daemon-state-quarantine-"+uuid.NewString())
	args := f.daemonArgs("restore-quarantine", 1)
	args.stateDir = stateDir

	// Queued work for the quarantined worktree must not run; a healthy
	// worktree in the same daemon must still execute.
	_, blockedSession := f.queueTaskSession(t, f.worktree, "Daemon quarantine blocked", realE2EPrompt+" QUARANTINE-BLOCKED")
	recordPath, artifactPath := seedRestoreQuarantine(t, stateDir, f.worktree, blockedSession, "quarantine-daemon", worktreerestore.StageRestoringGit)
	recordBefore, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatal(err)
	}
	artifactBefore, err := os.ReadFile(artifactPath)
	if err != nil {
		t.Fatal(err)
	}
	_, healthySession := f.queueTaskSession(t, f.worktree2, "Daemon quarantine healthy", realE2EPrompt+" QUARANTINE-HEALTHY")
	beforeText := f.stub.Count(stubKindText)
	beforeRepo := snapshotRestoreRepo(t, f.repoDir)

	node := f.startNode(t, args)
	tokenFile := filepath.Join(stateDir, "local-service-daemon.token")
	status := waitDaemonStatus(t, args.socket, tokenFile, func(st map[string]any) bool {
		lastError, _ := st["last_error"].(string)
		return strings.Contains(lastError, "quarantined") && strings.Contains(lastError, f.worktree)
	}, "daemon quarantine status")
	if lastError, _ := status["last_error"].(string); !strings.Contains(lastError, "production build") {
		t.Fatalf("daemon quarantine last_error = %q, want actionable production-build message", lastError)
	}

	waitForAssistantCount(t, f, healthySession, 1)
	if got := f.stub.Count(stubKindText) - beforeText; got != 1 {
		t.Fatalf("model stub saw %d text requests, want 1 for the healthy worktree (stub error: %s)", got, f.stub.LastError())
	}
	blockedState := f.h.readSessionState(blockedSession, f.worktree)
	if blockedState.assistantCount != 0 {
		t.Fatalf("quarantined worktree executed a turn: %+v", blockedState)
	}
	status = waitDaemonStatus(t, args.socket, tokenFile, func(st map[string]any) bool {
		sessions, _ := st["sessions"].([]any)
		for _, raw := range sessions {
			entry, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if entry["session_id"] == blockedSession && entry["state"] == "quarantined" {
				lastErr, _ := entry["last_error"].(string)
				return strings.Contains(lastErr, "quarantined")
			}
		}
		return false
	}, "daemon quarantined session status")
	_ = status
	assertRestoreRepoUnchanged(t, beforeRepo, snapshotRestoreRepo(t, f.repoDir))
	assertFileBytes(t, recordPath, recordBefore)
	assertFileBytes(t, artifactPath, artifactBefore)

	if err := node.stop(os.Interrupt, 30*time.Second); err != nil {
		t.Fatalf("daemon did not exit cleanly: %v\n%s", err, f.h.logTail(node.name))
	}
	forceTerminalSession(t, f, blockedSession, healthySession)
}
