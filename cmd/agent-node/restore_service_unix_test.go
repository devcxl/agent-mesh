//go:build linux || darwin

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/internal/node/lease"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

type restoreRepo struct {
	dir        string
	targetTree string
	targetHead string
	laterHead  string
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Restore Test",
		"GIT_AUTHOR_EMAIL=restore-test@example.invalid",
		"GIT_COMMITTER_NAME=Restore Test",
		"GIT_COMMITTER_EMAIL=restore-test@example.invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// newRestoreRepo builds a repo at v1 commit, advances HEAD with a later commit,
// then leaves uncommitted user changes and untracked files that the safety
// snapshot must recover.
func newRestoreRepo(t *testing.T) restoreRepo {
	t.Helper()
	dir := t.TempDir()
	runGitTest(t, dir, "init", "-q", "-b", "main")
	runGitTest(t, dir, "config", "user.name", "Restore Test")
	runGitTest(t, dir, "config", "user.email", "restore-test@example.invalid")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, "add", "tracked.txt")
	runGitTest(t, dir, "commit", "-q", "-m", "checkpoint state")
	targetHead := runGitTest(t, dir, "rev-parse", "HEAD")
	targetTree := runGitTest(t, dir, "rev-parse", "HEAD^{tree}")

	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("later-commit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, "add", "tracked.txt")
	runGitTest(t, dir, "commit", "-q", "-m", "later commit")
	laterHead := runGitTest(t, dir, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(dir, "tracked.txt"), []byte("pre-restore-work\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "untracked-pre-restore.txt"), []byte("keep me recoverable\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "extra-after-checkpoint.txt"), []byte("remove me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return restoreRepo{dir: dir, targetTree: targetTree, targetHead: targetHead, laterHead: laterHead}
}

func assertRepoAtPreRestore(t *testing.T, repo restoreRepo) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(repo.dir, "tracked.txt"))
	if err != nil || string(got) != "pre-restore-work\n" {
		t.Fatalf("tracked.txt changed before restore: %q err=%v", got, err)
	}
	for _, name := range []string{"untracked-pre-restore.txt", "extra-after-checkpoint.txt"} {
		if _, err := os.Stat(filepath.Join(repo.dir, name)); err != nil {
			t.Fatalf("%s missing before restore: %v", name, err)
		}
	}
	if head := runGitTest(t, repo.dir, "rev-parse", "HEAD"); head != repo.laterHead {
		t.Fatalf("HEAD = %s before restore, want %s", head, repo.laterHead)
	}
}

func assertRepoAtTarget(t *testing.T, repo restoreRepo) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(repo.dir, "tracked.txt"))
	if err != nil || string(got) != "v1\n" {
		t.Fatalf("tracked.txt = %q err=%v, want v1", got, err)
	}
	for _, name := range []string{"untracked-pre-restore.txt", "extra-after-checkpoint.txt"} {
		if _, err := os.Stat(filepath.Join(repo.dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s still present after restore: %v", name, err)
		}
	}
	if head := runGitTest(t, repo.dir, "rev-parse", "HEAD"); head != repo.targetHead {
		t.Fatalf("HEAD = %s after restore, want %s", head, repo.targetHead)
	}
	if branch := runGitTest(t, repo.dir, "symbolic-ref", "--short", "HEAD"); branch != "main" {
		t.Fatalf("branch = %s, want main", branch)
	}
}

type restoreTestService struct {
	socket string
	url    string
	client *http.Client
	token  string
	svc    *localService
	status *statusStore
	store  *worktreerestore.Store
}

func startRestoreTestService(t *testing.T, status *statusStore, store *worktreerestore.Store, resolver worktreerestore.Resolver, token string, socket string) *restoreTestService {
	t.Helper()
	if socket == "" {
		socket = filepath.Join(t.TempDir(), "node.sock")
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	rs := newWorktreeRestoreService(worktreeRestoreConfig{Store: store, Resolver: resolver, Logger: logger})
	svc := newLocalService(ln, token, status)
	svc.SetRestoreService(rs)
	svc.Start()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	client := &http.Client{Transport: transport, Timeout: 10 * time.Second}
	out := &restoreTestService{socket: socket, url: "http://agent-node", client: client, token: token, svc: svc, status: status, store: store}
	t.Cleanup(func() { _ = svc.Close() })
	return out
}

func (s *restoreTestService) request(t *testing.T, method, path, token string, body any) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, s.url+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, data
}

func newRestoreStatusStore(worktreeID string, fencing int64) *statusStore {
	return newStatusStore(StatusSnapshot{
		WorktreeID:   worktreeID,
		SessionID:    "session-1",
		FencingToken: fencing,
		State:        "waiting_input",
	}, time.Now)
}

func restoreReq(repo restoreRepo, key string, fencing int64) worktreerestore.Request {
	return worktreerestore.Request{
		WorktreeID:       "wt-1",
		SessionID:        "session-1",
		CheckpointID:     "11111111-1111-1111-1111-111111111111",
		TargetTreeSHA:    repo.targetTree,
		TargetHeadSHA:    repo.targetHead,
		TargetBranchName: "main",
		FencingToken:     fencing,
		IdempotencyKey:   key,
	}
}

func decodeRestoreResult(t *testing.T, data []byte) worktreerestore.Result {
	t.Helper()
	var res worktreerestore.Result
	if err := json.Unmarshal(data, &res); err != nil {
		t.Fatalf("decode result %s: %v", data, err)
	}
	return res
}

func decodeRestoreError(t *testing.T, data []byte) worktreerestore.ErrorBody {
	t.Helper()
	var body worktreerestore.ErrorBody
	if err := json.Unmarshal(data, &body); err != nil {
		t.Fatalf("decode error %s: %v", data, err)
	}
	return body
}

func TestLocalServiceRestoreSuccessStagesDuplicateAndComplete(t *testing.T) {
	repo := newRestoreRepo(t)
	status := newRestoreStatusStore("wt-1", 0)
	store, err := worktreerestore.OpenStore(filepath.Join(t.TempDir(), "restore-state"))
	if err != nil {
		t.Fatal(err)
	}
	resolver := mustSingleResolver(t, "wt-1", repo.dir, status)
	if err != nil {
		t.Fatal(err)
	}
	svc := startRestoreTestService(t, status, store, resolver, "test-token", "")

	req := restoreReq(repo, "restore-key-1", 0)

	// Unauthorized requests are rejected before any work or record creation.
	if code, body := svc.request(t, http.MethodPost, "/v1/worktree/restore", "", req); code != http.StatusUnauthorized {
		t.Fatalf("unauthorized status = %d body=%s, want 401", code, body)
	}
	if code, _ := svc.request(t, http.MethodPost, "/v1/worktree/restore", "wrong-token", req); code != http.StatusUnauthorized {
		t.Fatalf("wrong token status = %d, want 401", code)
	}
	if _, err := store.Get(req.IdempotencyKey); !errors.Is(err, worktreerestore.ErrNotFound) {
		t.Fatalf("unauthorized request created record: %v", err)
	}
	assertRepoAtPreRestore(t, repo)

	code, body := svc.request(t, http.MethodPost, "/v1/worktree/restore", "test-token", req)
	if code != http.StatusOK {
		t.Fatalf("restore status = %d body=%s", code, body)
	}
	res := decodeRestoreResult(t, body)
	if res.Stage != worktreerestore.StageAwaitingHub || !res.DiskRestored || !res.HubPending || res.Complete() {
		t.Fatalf("restore result = %+v", res)
	}
	wantStages := []string{
		worktreerestore.StagePending,
		worktreerestore.StageSafetySnapshot,
		worktreerestore.StageRestoringGit,
		worktreerestore.StageSwitchingBranch,
		worktreerestore.StageAwaitingHub,
	}
	if len(res.Stages) != len(wantStages) {
		t.Fatalf("stages = %+v, want %v", res.Stages, wantStages)
	}
	for i, want := range wantStages {
		if res.Stages[i].Stage != want {
			t.Fatalf("stage[%d] = %q, want %q (%+v)", i, res.Stages[i].Stage, want, res.Stages)
		}
	}
	if res.SafetySnapshot == nil || res.SafetySnapshot.RefName == "" || res.SafetySnapshot.HeadSHA != repo.laterHead {
		t.Fatalf("safety snapshot = %+v", res.SafetySnapshot)
	}
	assertRepoAtTarget(t, repo)
	if got := runGitTest(t, repo.dir, "show", res.SafetySnapshot.RefName+":tracked.txt"); got != "pre-restore-work" {
		t.Fatalf("safety tracked.txt = %q", got)
	}
	if got := runGitTest(t, repo.dir, "show", res.SafetySnapshot.RefName+":untracked-pre-restore.txt"); got != "keep me recoverable" {
		t.Fatalf("safety untracked = %q", got)
	}

	// Status endpoint exposes the durable awaiting_hub state.
	code, body = svc.request(t, http.MethodGet, "/v1/worktree/restore?idempotency_key="+req.IdempotencyKey, "test-token", nil)
	if code != http.StatusOK {
		t.Fatalf("status = %d body=%s", code, body)
	}
	gotStatus := decodeRestoreResult(t, body)
	if gotStatus.Stage != worktreerestore.StageAwaitingHub || !gotStatus.HubPending || !gotStatus.DiskRestored {
		t.Fatalf("status result = %+v", gotStatus)
	}

	// Duplicate request with the same key returns the same result and does not
	// run a second restore (the sentinel file survives).
	sentinel := filepath.Join(repo.dir, "keep-duplicate.txt")
	if err := os.WriteFile(sentinel, []byte("sentinel\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	refsBefore := runGitTest(t, repo.dir, "for-each-ref", "--format=%(refname)", gitopsCheckpointPrefix)
	code, body = svc.request(t, http.MethodPost, "/v1/worktree/restore", "test-token", req)
	if code != http.StatusOK {
		t.Fatalf("duplicate status = %d body=%s", code, body)
	}
	dup := decodeRestoreResult(t, body)
	if dup.Stage != worktreerestore.StageAwaitingHub || len(dup.Stages) != len(res.Stages) {
		t.Fatalf("duplicate result = %+v, want same stage/history as %+v", dup, res)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("duplicate request re-ran restore and removed sentinel: %v", err)
	}
	refsAfter := runGitTest(t, repo.dir, "for-each-ref", "--format=%(refname)", gitopsCheckpointPrefix)
	if refsAfter != refsBefore {
		t.Fatalf("duplicate request created another safety ref: %q -> %q", refsBefore, refsAfter)
	}

	// Same key with a different target is an idempotency conflict.
	conflictReq := req
	conflictReq.TargetTreeSHA = repo.laterHead
	code, body = svc.request(t, http.MethodPost, "/v1/worktree/restore", "test-token", conflictReq)
	if code != http.StatusConflict || decodeRestoreError(t, body).Code != worktreerestore.CodeIdempotencyConflict {
		t.Fatalf("idempotency conflict status=%d body=%s", code, body)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("conflict request touched disk: %v", err)
	}

	// Complete is idempotent and moves the durable record to done.
	completeBody := map[string]string{"idempotency_key": req.IdempotencyKey}
	code, body = svc.request(t, http.MethodPost, "/v1/worktree/restore/complete", "test-token", completeBody)
	if code != http.StatusOK {
		t.Fatalf("complete status = %d body=%s", code, body)
	}
	done := decodeRestoreResult(t, body)
	if done.Stage != worktreerestore.StageDone || done.HubPending || !done.HubCompleted || !done.Complete() || done.CompletedAt == nil {
		t.Fatalf("completed result = %+v", done)
	}
	code, body = svc.request(t, http.MethodPost, "/v1/worktree/restore/complete", "test-token", completeBody)
	if code != http.StatusOK || decodeRestoreResult(t, body).Stage != worktreerestore.StageDone {
		t.Fatalf("repeated complete status=%d body=%s", code, body)
	}
	code, body = svc.request(t, http.MethodGet, "/v1/worktree/restore?idempotency_key="+req.IdempotencyKey, "test-token", nil)
	if code != http.StatusOK || decodeRestoreResult(t, body).Stage != worktreerestore.StageDone {
		t.Fatalf("final status=%d body=%s", code, body)
	}
}

const gitopsCheckpointPrefix = "refs/agent-checkpoints/"

func TestLocalServiceRestoreFencingAndWrongWorktree(t *testing.T) {
	repo := newRestoreRepo(t)
	status := newRestoreStatusStore("wt-1", 42)
	store, err := worktreerestore.OpenStore(filepath.Join(t.TempDir(), "restore-state"))
	if err != nil {
		t.Fatal(err)
	}
	resolver := mustSingleResolver(t, "wt-1", repo.dir, status)
	if err != nil {
		t.Fatal(err)
	}
	svc := startRestoreTestService(t, status, store, resolver, "test-token", "")

	assertRejected := func(name string, req worktreerestore.Request, wantStatus int, wantCode string) {
		t.Helper()
		code, body := svc.request(t, http.MethodPost, "/v1/worktree/restore", "test-token", req)
		if code != wantStatus {
			t.Fatalf("%s status = %d body=%s, want %d", name, code, body, wantStatus)
		}
		if got := decodeRestoreError(t, body).Code; got != wantCode {
			t.Fatalf("%s code = %q, want %q (body=%s)", name, got, wantCode, body)
		}
		if _, err := store.Get(req.IdempotencyKey); !errors.Is(err, worktreerestore.ErrNotFound) {
			t.Fatalf("%s created a durable record: %v", name, err)
		}
		assertRepoAtPreRestore(t, repo)
	}

	stale := restoreReq(repo, "stale-key", 41)
	assertRejected("stale token", stale, http.StatusConflict, worktreerestore.CodeStaleFencing)
	zeroWhileActive := restoreReq(repo, "zero-while-active", 0)
	assertRejected("zero token while active", zeroWhileActive, http.StatusConflict, worktreerestore.CodeStaleFencing)

	status.SetFencing(0)
	expired := restoreReq(repo, "expired-key", 7)
	assertRejected("expired fencing", expired, http.StatusConflict, worktreerestore.CodeFencingExpired)

	wrong := restoreReq(repo, "wrong-wt", 0)
	wrong.WorktreeID = "wt-other"
	assertRejected("wrong worktree", wrong, http.StatusNotFound, worktreerestore.CodeWrongWorktree)

	// The correct idle fence (0) still restores when validation passes.
	okReq := restoreReq(repo, "ok-after-rejections", 0)
	code, body := svc.request(t, http.MethodPost, "/v1/worktree/restore", "test-token", okReq)
	if code != http.StatusOK {
		t.Fatalf("valid idle restore status=%d body=%s", code, body)
	}
	assertRepoAtTarget(t, repo)
}

func TestLocalServiceRestorePartialStateSurvivesRestartAndRetry(t *testing.T) {
	repo := newRestoreRepo(t)
	stateDir := filepath.Join(t.TempDir(), "restore-state")
	store, err := worktreerestore.OpenStore(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	status := newRestoreStatusStore("wt-1", 0)
	first := startRestoreTestService(t, status, store, mustSingleResolver(t, "wt-1", repo.dir, status), "test-token", "")
	req := restoreReq(repo, "partial-key", 0)
	code, body := first.request(t, http.MethodPost, "/v1/worktree/restore", "test-token", req)
	if code != http.StatusOK {
		t.Fatalf("first restore status=%d body=%s", code, body)
	}
	firstRes := decodeRestoreResult(t, body)
	if firstRes.Stage != worktreerestore.StageAwaitingHub || !firstRes.HubPending {
		t.Fatalf("first result = %+v", firstRes)
	}
	_ = first.svc.Close()

	// Simulate Desktop's Hub restore failing: the node must still expose the
	// durable partial state after a node restart, and a retry with the same key
	// must not restore the worktree a second time.
	sentinel := filepath.Join(repo.dir, "keep-after-restart.txt")
	if err := os.WriteFile(sentinel, []byte("sentinel\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	restartedStore, err := worktreerestore.OpenStore(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	restartedStatus := newRestoreStatusStore("wt-1", 0)
	second := startRestoreTestService(t, restartedStatus, restartedStore, mustSingleResolver(t, "wt-1", repo.dir, restartedStatus), "test-token", filepath.Join(t.TempDir(), "restarted.sock"))
	code, body = second.request(t, http.MethodGet, "/v1/worktree/restore?idempotency_key="+req.IdempotencyKey, "test-token", nil)
	if code != http.StatusOK {
		t.Fatalf("status after restart = %d body=%s", code, body)
	}
	persisted := decodeRestoreResult(t, body)
	if persisted.Stage != worktreerestore.StageAwaitingHub || !persisted.DiskRestored || !persisted.HubPending {
		t.Fatalf("persisted partial state = %+v", persisted)
	}
	code, body = second.request(t, http.MethodPost, "/v1/worktree/restore", "test-token", req)
	if code != http.StatusOK {
		t.Fatalf("retry restore status=%d body=%s", code, body)
	}
	retried := decodeRestoreResult(t, body)
	if retried.Stage != worktreerestore.StageAwaitingHub || len(retried.Stages) != len(firstRes.Stages) {
		t.Fatalf("retry after restart = %+v, want same stored awaiting state", retried)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("retry after restart re-ran restore: %v", err)
	}
	code, body = second.request(t, http.MethodPost, "/v1/worktree/restore/complete", "test-token", map[string]string{"idempotency_key": req.IdempotencyKey})
	if code != http.StatusOK || !decodeRestoreResult(t, body).Complete() {
		t.Fatalf("complete after restart status=%d body=%s", code, body)
	}
}

func TestDaemonRestoreFencingRegistryAndPersistence(t *testing.T) {
	stateDir := filepath.Join(t.TempDir(), "node-state")
	registry, err := newDaemonWorktreeRegistry(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	repo := newRestoreRepo(t)
	if err := registry.AcquireLease(context.Background(), "wt-1", "session-1", repo.dir, 11, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	store, err := worktreerestore.OpenStore(filepath.Join(stateDir, "restore-state"))
	if err != nil {
		t.Fatal(err)
	}
	tracker := newLeaseStateTracker()
	tracker.Update(lease.Snapshot{
		WorktreeID: "wt-1", SessionID: "session-1", Held: true, FencingToken: 11,
		LeaseExpiresAt: time.Now().Add(time.Minute),
	})
	status := newRestoreStatusStore("", 0)
	svc := startRestoreTestService(t, status, store, newDaemonLeaseResolver(registry, tracker), "test-token", "")

	stale := restoreReq(repo, "daemon-stale", 10)
	code, body := svc.request(t, http.MethodPost, "/v1/worktree/restore", "test-token", stale)
	if code != http.StatusConflict || decodeRestoreError(t, body).Code != worktreerestore.CodeStaleFencing {
		t.Fatalf("daemon stale fencing status=%d body=%s", code, body)
	}
	assertRepoAtPreRestore(t, repo)

	unknown := restoreReq(repo, "daemon-unknown", 0)
	unknown.WorktreeID = "wt-unknown"
	code, body = svc.request(t, http.MethodPost, "/v1/worktree/restore", "test-token", unknown)
	if code != http.StatusNotFound || decodeRestoreError(t, body).Code != worktreerestore.CodeWrongWorktree {
		t.Fatalf("daemon wrong worktree status=%d body=%s", code, body)
	}

	active := restoreReq(repo, "daemon-active", 11)
	code, body = svc.request(t, http.MethodPost, "/v1/worktree/restore", "test-token", active)
	if code != http.StatusOK {
		t.Fatalf("daemon matching lease restore status=%d body=%s", code, body)
	}
	assertRepoAtTarget(t, repo)

	// A released lease must reject its old token as expired; after a daemon
	// restart the persisted path is still known and a zero fence works.
	repo2 := newRestoreRepo(t)
	if err := registry.AcquireLease(context.Background(), "wt-2", "session-2", repo2.dir, 5, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}

	restartedRegistry, err := newDaemonWorktreeRegistry(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	restartedStore, err := worktreerestore.OpenStore(filepath.Join(stateDir, "restore-state"))
	if err != nil {
		t.Fatal(err)
	}
	status2 := newRestoreStatusStore("", 0)
	svc2 := startRestoreTestService(t, status2, restartedStore, newDaemonLeaseResolver(restartedRegistry, newLeaseStateTracker()), "test-token", filepath.Join(t.TempDir(), "daemon2.sock"))
	expired := restoreReq(repo2, "daemon-expired", 5)
	expired.WorktreeID = "wt-2"
	expired.SessionID = "session-2"
	code, body = svc2.request(t, http.MethodPost, "/v1/worktree/restore", "test-token", expired)
	if code != http.StatusConflict || decodeRestoreError(t, body).Code != worktreerestore.CodeFencingExpired {
		t.Fatalf("daemon expired fencing status=%d body=%s", code, body)
	}
	assertRepoAtPreRestore(t, repo2)

	idle := restoreReq(repo2, "daemon-idle", 0)
	idle.WorktreeID = "wt-2"
	idle.SessionID = "session-2"
	code, body = svc2.request(t, http.MethodPost, "/v1/worktree/restore", "test-token", idle)
	if code != http.StatusOK {
		t.Fatalf("daemon idle restore after restart status=%d body=%s", code, body)
	}
	assertRepoAtTarget(t, repo2)
}

func mustSingleResolver(t *testing.T, worktreeID, dir string, status *statusStore) worktreerestore.Resolver {
	t.Helper()
	snap := status.Snapshot()
	sessionID := snap.SessionID
	if sessionID == "" {
		sessionID = snap.LeaseSessionID
	}
	if sessionID == "" {
		sessionID = "session-1"
	}
	tracker := newLeaseStateTracker()
	resolver := newLeaseAwareSingleResolver(worktreeID, dir, sessionID, tracker)
	return worktreerestore.ResolverFunc(func(wt, sess string, token int64) (string, error) {
		cur := status.Snapshot()
		tracker.Update(lease.Snapshot{
			WorktreeID: worktreeID, SessionID: sessionID,
			Held: cur.FencingToken > 0, FencingToken: cur.FencingToken,
			LeaseExpiresAt: time.Now().Add(time.Minute),
		})
		return resolver.ResolveRestoreTarget(wt, sess, token)
	})
}
