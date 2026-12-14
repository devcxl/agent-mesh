//go:build agentmesh_restore_dev

package real_e2e

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

// testWorktreeRestoreFailureInjection drives the real agent-node local restore
// service through destructive-collision rejection, invalid-target failure,
// protected-file preservation, and diverged retry detection.
func testWorktreeRestoreFailureInjection(t *testing.T, f *e2eFixture) {
	ctx := context.Background()
	_, sessionID := f.newSession(t, "Worktree restore failure injection", realE2EPrompt)
	args := f.nodeArgs(sessionID, "restore-failure")
	args.follow = true
	node := f.startNode(t, args)
	waitForAssistantCount(t, f, sessionID, 1)
	assertWaitingInput(t, f.h.readSessionState(sessionID, f.worktree))

	baseTree := strings.TrimSpace(runGit(t, f.repoDir, "rev-parse", "HEAD^{tree}"))
	tokenPath := filepath.Join(args.stateDir, "local-service-"+f.worktree+".token")
	tokenBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("read node token: %v", err)
	}
	token := strings.TrimSpace(string(tokenBytes))
	client := newUnixHTTPClient(args.socket)

	// Create a target commit that tracks a sensitive path, then replace it
	// locally with unrecoverable secret content: restore must reject before
	// mutating the worktree.
	if err := os.WriteFile(filepath.Join(f.repoDir, ".env"), []byte("TARGET=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, f.repoDir, "add", "-f", ".env")
	runGit(t, f.repoDir, "-c", "user.name=Real E2E", "-c", "user.email=real-e2e@example.invalid", "commit", "-q", "-m", "track env")
	envHead := strings.TrimSpace(runGit(t, f.repoDir, "rev-parse", "HEAD"))
	envTree := strings.TrimSpace(runGit(t, f.repoDir, "rev-parse", "HEAD^{tree}"))
	if err := os.WriteFile(filepath.Join(f.repoDir, ".env"), []byte("LOCAL_KEEP=1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.repoDir, "README.md"), []byte("pre-restore readme\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.repoDir, "extra-failure.txt"), []byte("extra\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	collisionReq := worktreerestore.Request{
		WorktreeID: f.worktree, SessionID: sessionID, CheckpointID: uuid.NewString(),
		TargetTreeSHA: envTree, TargetHeadSHA: envHead, TargetBranchName: "main",
		IdempotencyKey: "real-e2e-collision-" + uuid.NewString(),
	}
	code, body := unixRestoreCall(t, client, token, http.MethodPost, "/v1/worktree/restore", collisionReq)
	if code != http.StatusConflict {
		t.Fatalf("collision restore status=%d body=%s, want 409", code, body)
	}
	if got := strings.TrimSpace(string(body)); !strings.Contains(got, worktreerestore.CodeProtectedCollision) {
		t.Fatalf("collision error missing protected_path_collision: %s", got)
	}
	assertPreState := func() {
		t.Helper()
		if got, err := os.ReadFile(filepath.Join(f.repoDir, ".env")); err != nil || string(got) != "LOCAL_KEEP=1\n" {
			t.Fatalf(".env changed by rejected restore: %q err=%v", got, err)
		}
		if got, err := os.ReadFile(filepath.Join(f.repoDir, "README.md")); err != nil || string(got) != "pre-restore readme\n" {
			t.Fatalf("README changed by rejected restore: %q err=%v", got, err)
		}
		if _, err := os.Stat(filepath.Join(f.repoDir, "extra-failure.txt")); err != nil {
			t.Fatalf("extra file removed by rejected restore: %v", err)
		}
		if head := strings.TrimSpace(runGit(t, f.repoDir, "rev-parse", "HEAD")); head != envHead {
			t.Fatalf("HEAD moved by rejected restore: %s != %s", head, envHead)
		}
	}
	assertPreState()

	invalidReq := collisionReq
	invalidReq.IdempotencyKey = "real-e2e-invalid-tree-" + uuid.NewString()
	invalidReq.TargetTreeSHA = "0000000000000000000000000000000000000000"
	invalidReq.TargetHeadSHA = envHead
	code, body = unixRestoreCall(t, client, token, http.MethodPost, "/v1/worktree/restore", invalidReq)
	if code == http.StatusOK {
		t.Fatalf("invalid target tree unexpectedly succeeded: %s", body)
	}
	assertPreState()

	// Reset to the base checkpoint target and prove a sensitive local file
	// survives restore, then mutate checkout and ensure an old-key retry is
	// rejected as state_diverged instead of claiming DiskRestored.
	runGit(t, f.repoDir, "reset", "--hard", f.baseSHA)
	if err := os.WriteFile(filepath.Join(f.repoDir, ".env.local"), []byte("LOCAL_SECRET=keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	okReq := worktreerestore.Request{
		WorktreeID: f.worktree, SessionID: sessionID, CheckpointID: uuid.NewString(),
		TargetTreeSHA: baseTree, TargetHeadSHA: f.baseSHA, TargetBranchName: "main",
		IdempotencyKey: "real-e2e-failure-ok-" + uuid.NewString(),
	}
	code, body = unixRestoreCall(t, client, token, http.MethodPost, "/v1/worktree/restore", okReq)
	if code != http.StatusOK {
		t.Fatalf("valid restore status=%d body=%s", code, body)
	}
	if got, err := os.ReadFile(filepath.Join(f.repoDir, ".env.local")); err != nil || string(got) != "LOCAL_SECRET=keep\n" {
		t.Fatalf(".env.local after restore = %q err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(f.repoDir, "README.md")); err != nil || string(got) != "# Real E2E fixture\n" {
		t.Fatalf("README after restore = %q err=%v", got, err)
	}
	if err := os.WriteFile(filepath.Join(f.repoDir, "README.md"), []byte("diverged after restore\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, body = unixRestoreCall(t, client, token, http.MethodPost, "/v1/worktree/restore", okReq)
	if code != http.StatusConflict || !strings.Contains(string(body), worktreerestore.CodeStateDiverged) {
		t.Fatalf("diverged retry status=%d body=%s, want 409 state_diverged", code, body)
	}
	if got, err := os.ReadFile(filepath.Join(f.repoDir, "README.md")); err != nil || string(got) != "diverged after restore\n" {
		t.Fatalf("diverged retry touched disk: %q err=%v", got, err)
	}

	closed, err := f.clients.hub.CloseSession(ctx, connect.NewRequest(&hubv1.CloseSessionRequest{
		WorkspaceId: f.boot.WorkspaceID, SessionId: sessionID, IdempotencyKey: "real-e2e-fi-close-" + uuid.NewString(),
	}))
	if err != nil || !closed.Msg.GetTransitioned() {
		t.Fatalf("CloseSession: %v msg=%+v", err, closed.Msg)
	}
	if err := node.wait(60 * time.Second); err != nil {
		t.Fatalf("node did not exit: %v\n%s", err, f.h.logTail(node.name))
	}
}

// testWorktreeRestoreSafetySnapshotGC proves a node-created safety snapshot ref
// survives aggressive object pruning and still contains the pre-restore state.
func testWorktreeRestoreSafetySnapshotGC(t *testing.T, f *e2eFixture) {
	ctx := context.Background()
	_, sessionID := f.newSession(t, "Worktree safety snapshot gc", realE2EPrompt)
	args := f.nodeArgs(sessionID, "restore-gc")
	args.follow = true
	node := f.startNode(t, args)
	waitForAssistantCount(t, f, sessionID, 1)
	assertWaitingInput(t, f.h.readSessionState(sessionID, f.worktree))

	targetHead := strings.TrimSpace(runGit(t, f.repoDir, "rev-parse", "HEAD"))
	targetTree := strings.TrimSpace(runGit(t, f.repoDir, "rev-parse", "HEAD^{tree}"))
	if err := os.WriteFile(filepath.Join(f.repoDir, "README.md"), []byte("gc-pre-restore\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.repoDir, "gc-untracked.txt"), []byte("gc-keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tokenPath := filepath.Join(args.stateDir, "local-service-"+f.worktree+".token")
	tokenBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("read node token: %v", err)
	}
	client := newUnixHTTPClient(args.socket)
	req := worktreerestore.Request{
		WorktreeID: f.worktree, SessionID: sessionID, CheckpointID: uuid.NewString(),
		TargetTreeSHA: targetTree, TargetHeadSHA: targetHead, TargetBranchName: "main",
		IdempotencyKey: "real-e2e-gc-" + uuid.NewString(),
	}
	code, body := unixRestoreCall(t, client, strings.TrimSpace(string(tokenBytes)), http.MethodPost, "/v1/worktree/restore", req)
	if code != http.StatusOK {
		t.Fatalf("restore status=%d body=%s", code, body)
	}
	var res worktreerestore.Result
	if err := json.Unmarshal(body, &res); err != nil || res.SafetySnapshot == nil {
		t.Fatalf("decode restore result: %v body=%s", err, body)
	}
	runGit(t, f.repoDir, "reflog", "expire", "--expire=now", "--all")
	runGit(t, f.repoDir, "gc", "--prune=now", "--aggressive")
	got := strings.TrimSpace(runGit(t, f.repoDir, "show", res.SafetySnapshot.RefName+":README.md"))
	if got != "gc-pre-restore" {
		t.Fatalf("safety snapshot README after gc = %q", got)
	}
	if got := strings.TrimSpace(runGit(t, f.repoDir, "show", res.SafetySnapshot.RefName+":gc-untracked.txt")); got != "gc-keep" {
		t.Fatalf("safety snapshot untracked after gc = %q", got)
	}
	closed, err := f.clients.hub.CloseSession(ctx, connect.NewRequest(&hubv1.CloseSessionRequest{
		WorkspaceId: f.boot.WorkspaceID, SessionId: sessionID, IdempotencyKey: "real-e2e-gc-close-" + uuid.NewString(),
	}))
	if err != nil || !closed.Msg.GetTransitioned() {
		t.Fatalf("CloseSession: %v msg=%+v", err, closed.Msg)
	}
	if err := node.wait(60 * time.Second); err != nil {
		t.Fatalf("node did not exit: %v\n%s", err, f.h.logTail(node.name))
	}
}
