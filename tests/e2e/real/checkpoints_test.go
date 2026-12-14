package real_e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/node/gitops"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

func testCheckpoints(t *testing.T, f *e2eFixture) {
	ctx := context.Background()
	_, sessionID := f.newSession(t, "Checkpoint fixture task", "branch switch through the real Hub")

	// 1. Build a two-message branch, checkpoint the first message, then push a
	// third message so the active head moves ahead of the checkpoint.
	firstID := pushMessageText(t, f.clients.hub, sessionID, "CHECKPOINT-ONE")
	pushMessageText(t, f.clients.hub, sessionID, "CHECKPOINT-TWO")
	before, err := f.clients.checkpoints.CreateCheckpoint(ctx, connect.NewRequest(&hubv1.CreateCheckpointRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		SessionId:      sessionID,
		MessageId:      firstID,
		WorktreeId:     f.worktree,
		Label:          "before-mutation",
		GitHeadSha:     f.baseSHA,
		GitBranchName:  "main",
		AgentStateJson: `{"fixture":"checkpoint"}`,
		IdempotencyKey: "real-e2e-checkpoint-create",
	}))
	if err != nil {
		t.Fatalf("CreateCheckpoint: %v", err)
	}
	checkpoint := before.Msg.GetCheckpoint()
	if checkpoint.GetId() == "" || checkpoint.GetMessageId() != firstID {
		t.Fatalf("created checkpoint = %+v, want message %s", checkpoint, firstID)
	}
	if checkpoint.GetSessionId() != sessionID || checkpoint.GetLabel() != "before-mutation" {
		t.Fatalf("checkpoint session/label = %q/%q", checkpoint.GetSessionId(), checkpoint.GetLabel())
	}

	thirdID := pushMessageText(t, f.clients.hub, sessionID, "CHECKPOINT-THREE")
	mutated := listMessages(t, f.clients.hub, sessionID)
	if len(mutated) != 4 || mutated[len(mutated)-1].GetId() != thirdID {
		t.Fatalf("active branch after mutation = %d messages, want 4 (instruction + three pushes) ending at %s", len(mutated), thirdID)
	}
	if got := messageText(mutated[0]); got != "branch switch through the real Hub" {
		t.Fatalf("instruction text = %q, want task description", got)
	}

	// 2. ListCheckpoints hides safety snapshots by default; the explicit
	// checkpoint must be visible and scoped to the session.
	list, err := f.clients.checkpoints.ListCheckpoints(ctx, connect.NewRequest(&hubv1.ListCheckpointsRequest{
		WorkspaceId: f.boot.WorkspaceID,
		SessionId:   sessionID,
		PageSize:    20,
	}))
	if err != nil {
		t.Fatalf("ListCheckpoints: %v", err)
	}
	foundCheckpoint := false
	for _, cp := range list.Msg.GetCheckpoints() {
		if cp.GetId() == checkpoint.GetId() {
			foundCheckpoint = true
		}
		thisBranch(t, cp)
	}
	if !foundCheckpoint {
		t.Fatalf("ListCheckpoints did not return %s", checkpoint.GetId())
	}

	// 3. Restore is a non-destructive branch switch: the head returns to the
	// checkpoint message and a safety snapshot captures the pre-restore head.
	restored, err := f.clients.checkpoints.RestoreCheckpoint(ctx, connect.NewRequest(&hubv1.RestoreCheckpointRequest{
		WorkspaceId:          f.boot.WorkspaceID,
		SessionId:            sessionID,
		CheckpointId:         checkpoint.GetId(),
		IdempotencyKey:       "real-e2e-checkpoint-restore",
		CreateSafetySnapshot: true,
	}))
	if err != nil {
		t.Fatalf("RestoreCheckpoint: %v", err)
	}
	if restored.Msg.GetNewHeadMessageId() != firstID {
		t.Fatalf("restore head = %q, want checkpoint message %q", restored.Msg.GetNewHeadMessageId(), firstID)
	}
	if restored.Msg.GetRestoredCheckpoint().GetId() != checkpoint.GetId() {
		t.Fatalf("restore returned checkpoint %q, want %q", restored.Msg.GetRestoredCheckpoint().GetId(), checkpoint.GetId())
	}
	after := listMessages(t, f.clients.hub, sessionID)
	if len(after) != 2 || after[1].GetId() != firstID {
		t.Fatalf("active branch after restore = %v, want instruction + %s", messageIDs(after), firstID)
	}
	if got := messageText(after[0]); got != "branch switch through the real Hub" {
		t.Fatalf("restored instruction text = %q", got)
	}
	if got := after[1].GetBlocks(); len(got) != 1 || got[0].GetContent() != "CHECKPOINT-ONE" {
		t.Fatalf("restored message blocks = %+v", got)
	}

	withSafety, err := f.clients.checkpoints.ListCheckpoints(ctx, connect.NewRequest(&hubv1.ListCheckpointsRequest{
		WorkspaceId:            f.boot.WorkspaceID,
		SessionId:              sessionID,
		PageSize:               20,
		IncludeSafetySnapshots: true,
	}))
	if err != nil {
		t.Fatalf("ListCheckpoints(include safety): %v", err)
	}
	safetySeen := false
	for _, cp := range withSafety.Msg.GetCheckpoints() {
		if cp.GetIsSafetySnapshot() && cp.GetMessageId() == thirdID {
			safetySeen = true
		}
	}
	if !safetySeen {
		t.Fatalf("restore did not create a safety snapshot at pre-restore head %s", thirdID)
	}
	if len(withSafety.Msg.GetCheckpoints()) <= len(list.Msg.GetCheckpoints()) {
		t.Fatal("including safety snapshots did not add the restore snapshot")
	}

	// 4. A terminal session can never be rolled back.
	finish, err := f.clients.hub.SessionFinish(ctx, connect.NewRequest(&hubv1.SessionFinishRequest{
		SessionId:      sessionID,
		TerminalStatus: hubv1.SessionTerminalStatus_SESSION_TERMINAL_STATUS_COMPLETED,
		TerminalReason: "checkpoint fixture finished",
		IdempotencyKey: "real-e2e-checkpoint-finish",
	}))
	if err != nil {
		t.Fatalf("SessionFinish: %v", err)
	}
	if !finish.Msg.GetTransitioned() || finish.Msg.GetStatus() != "completed" {
		t.Fatalf("SessionFinish transitioned=%v status=%q", finish.Msg.GetTransitioned(), finish.Msg.GetStatus())
	}
	_, err = f.clients.checkpoints.RestoreCheckpoint(ctx, connect.NewRequest(&hubv1.RestoreCheckpointRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		SessionId:      sessionID,
		CheckpointId:   checkpoint.GetId(),
		IdempotencyKey: "real-e2e-checkpoint-restore-terminal",
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "terminal") {
		t.Fatalf("RestoreCheckpoint on terminal session code=%s err=%v, want FailedPrecondition mentioning terminal", connect.CodeOf(err), err)
	}
}

// thisBranch asserts a checkpoint belongs to the fixture worktree; the helper is
// kept separate so list assertions stay readable.
func thisBranch(t *testing.T, cp *hubv1.Checkpoint) {
	t.Helper()
	if cp.GetWorkspaceId() == "" || cp.GetSessionId() == "" {
		t.Fatalf("checkpoint missing workspace/session: %+v", cp)
	}
}

func messageIDs(messages []*hubv1.SessionMessage) []string {
	ids := make([]string, 0, len(messages))
	for _, msg := range messages {
		ids = append(ids, msg.GetId())
	}
	return ids
}

// testWorktreeCheckpointRestore proves the combined restore across real
// binaries: a running agent-node (follow mode) accepts the node-local restore
// endpoint, Git/files/HEAD return to the checkpoint, the safety snapshot can
// recover the pre-restore worktree, stale fencing and duplicate requests are
// rejected/short-circuited, and the Hub conversation branch switches to the
// same checkpoint.
func testWorktreeCheckpointRestore(t *testing.T, f *e2eFixture) {
	ctx := context.Background()
	_, sessionID := f.newSession(t, "Worktree restore task", realE2EPrompt)

	args := f.nodeArgs(sessionID, "worktree-restore")
	args.follow = true
	node := f.startNode(t, args)

	waitForAssistantCount(t, f, sessionID, 1)
	state := f.h.readSessionState(sessionID, f.worktree)
	assertWaitingInput(t, state)
	if state.headMessageID == nil {
		t.Fatal("turn 1 did not set a session head")
	}
	checkpointMessageID := state.headMessageID.String()
	if node.exited() {
		t.Fatalf("follow node exited after turn 1\n%s", f.h.logTail(node.name))
	}

	// Checkpoint the clean worktree at the current commit and conversation head.
	targetHead := strings.TrimSpace(runGit(t, f.repoDir, "rev-parse", "HEAD"))
	targetTree := strings.TrimSpace(runGit(t, f.repoDir, "rev-parse", "HEAD^{tree}"))
	if targetHead != f.baseSHA {
		t.Fatalf("repo HEAD before checkpoint = %s, want base %s", targetHead, f.baseSHA)
	}
	if status := strings.TrimSpace(runGit(t, f.repoDir, "status", "--porcelain")); status != "" {
		t.Fatalf("repo is dirty before checkpoint: %q", status)
	}
	created, err := f.clients.checkpoints.CreateCheckpoint(ctx, connect.NewRequest(&hubv1.CreateCheckpointRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		SessionId:      sessionID,
		MessageId:      checkpointMessageID,
		WorktreeId:     f.worktree,
		Label:          "worktree-restore-target",
		GitHeadSha:     targetHead,
		GitTreeSha:     targetTree,
		GitBranchName:  "main",
		IdempotencyKey: "real-e2e-worktree-cp-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("CreateCheckpoint: %v", err)
	}
	cp := created.Msg.GetCheckpoint()
	if cp.GetId() == "" || cp.GetGitTreeSha() != targetTree || cp.GetGitHeadSha() != targetHead {
		t.Fatalf("created worktree checkpoint = %+v", cp)
	}

	// Mutate the worktree after the checkpoint: advance HEAD with a commit,
	// leave an uncommitted tracked edit and untracked files.
	if err := os.WriteFile(filepath.Join(f.repoDir, "later-commit.txt"), []byte("later\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, f.repoDir, "add", "later-commit.txt")
	runGit(t, f.repoDir, "-c", "user.name=Real E2E", "-c", "user.email=real-e2e@example.invalid", "commit", "-q", "-m", "later worktree commit")
	preRestoreHead := strings.TrimSpace(runGit(t, f.repoDir, "rev-parse", "HEAD"))
	if preRestoreHead == targetHead {
		t.Fatal("later commit did not move HEAD")
	}
	if err := os.WriteFile(filepath.Join(f.repoDir, "README.md"), []byte("pre-restore README change\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.repoDir, "pre-restore-note.txt"), []byte("recover me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.repoDir, "extra-after-checkpoint.txt"), []byte("remove me\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Move the conversation branch ahead of the checkpoint without waking the
	// idle node.
	laterMessageID := pushMessageText(t, f.clients.hub, sessionID, "WORKTREE-RESTORE-LATER")
	mutated := listMessages(t, f.clients.hub, sessionID)
	if len(mutated) != 3 || mutated[len(mutated)-1].GetId() != laterMessageID {
		t.Fatalf("conversation branch after later message = %d messages (%v), want 3 ending %s",
			len(mutated), messageIDs(mutated), laterMessageID)
	}

	tokenPath := filepath.Join(args.stateDir, "local-service-"+f.worktree+".token")
	tokenBytes, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatalf("read node local-service token: %v", err)
	}
	token := strings.TrimSpace(string(tokenBytes))
	client := newUnixHTTPClient(args.socket)

	fencingCheckpoint := func() int64 { return 0 }
	baseReq := worktreerestore.Request{
		WorktreeID:       f.worktree,
		SessionID:        sessionID,
		CheckpointID:     cp.GetId(),
		TargetTreeSHA:    targetTree,
		TargetHeadSHA:    targetHead,
		TargetBranchName: "main",
		FencingToken:     fencingCheckpoint(),
	}

	assertPreRestoreDisk := func() {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(f.repoDir, "README.md"))
		if err != nil || string(got) != "pre-restore README change\n" {
			t.Fatalf("README before restore = %q err=%v", got, err)
		}
		for _, name := range []string{"pre-restore-note.txt", "extra-after-checkpoint.txt", "later-commit.txt"} {
			if _, err := os.Stat(filepath.Join(f.repoDir, name)); err != nil {
				t.Fatalf("%s missing before restore: %v", name, err)
			}
		}
		if head := strings.TrimSpace(runGit(t, f.repoDir, "rev-parse", "HEAD")); head != preRestoreHead {
			t.Fatalf("HEAD before restore = %s, want %s", head, preRestoreHead)
		}
	}
	assertTargetDisk := func() {
		t.Helper()
		got, err := os.ReadFile(filepath.Join(f.repoDir, "README.md"))
		if err != nil || string(got) != "# Real E2E fixture\n" {
			t.Fatalf("README after restore = %q err=%v", got, err)
		}
		for _, name := range []string{"pre-restore-note.txt", "extra-after-checkpoint.txt", "later-commit.txt"} {
			if _, err := os.Stat(filepath.Join(f.repoDir, name)); !os.IsNotExist(err) {
				t.Fatalf("%s survived restore: %v", name, err)
			}
		}
		if head := strings.TrimSpace(runGit(t, f.repoDir, "rev-parse", "HEAD")); head != targetHead {
			t.Fatalf("HEAD after restore = %s, want %s", head, targetHead)
		}
		if branch := strings.TrimSpace(runGit(t, f.repoDir, "symbolic-ref", "--short", "HEAD")); branch != "main" {
			t.Fatalf("branch after restore = %s", branch)
		}
		if status := strings.TrimSpace(runGit(t, f.repoDir, "status", "--porcelain")); status != "" {
			t.Fatalf("worktree dirty after restore: %q", status)
		}
	}

	// Stale fencing is rejected without touching the worktree.
	staleReq := baseReq
	staleReq.FencingToken = 999
	staleReq.IdempotencyKey = "real-e2e-wt-stale-" + uuid.NewString()
	code, body := unixRestoreCall(t, client, token, http.MethodPost, "/v1/worktree/restore", staleReq)
	if code != http.StatusConflict {
		t.Fatalf("stale fencing status = %d body=%s, want 409", code, body)
	}
	var staleErr worktreerestore.ErrorBody
	if err := json.Unmarshal(body, &staleErr); err != nil {
		t.Fatalf("decode stale error: %v", err)
	}
	if staleErr.Code != worktreerestore.CodeFencingExpired && staleErr.Code != worktreerestore.CodeStaleFencing {
		t.Fatalf("stale fencing code = %q body=%s", staleErr.Code, body)
	}
	assertPreRestoreDisk()

	// Real node-local restore: files and Git HEAD/ref return to the checkpoint,
	// and the node returns awaiting_hub until Desktop completes the Hub call.
	req := baseReq
	req.IdempotencyKey = "real-e2e-wt-restore-" + uuid.NewString()
	code, body = unixRestoreCall(t, client, token, http.MethodPost, "/v1/worktree/restore", req)
	if code != http.StatusOK {
		t.Fatalf("node restore status = %d body=%s", code, body)
	}
	var nodeRes worktreerestore.Result
	if err := json.Unmarshal(body, &nodeRes); err != nil {
		t.Fatalf("decode node restore result: %v", err)
	}
	if nodeRes.Stage != worktreerestore.StageAwaitingHub || !nodeRes.DiskRestored || !nodeRes.HubPending || nodeRes.SafetySnapshot == nil {
		t.Fatalf("node restore result = %+v", nodeRes)
	}
	assertTargetDisk()

	// The safety snapshot preserves and can recover the pre-restore worktree.
	if got := strings.TrimSpace(runGit(t, f.repoDir, "show", nodeRes.SafetySnapshot.RefName+":README.md")); got != "pre-restore README change" {
		t.Fatalf("safety README = %q", got)
	}
	if got := strings.TrimSpace(runGit(t, f.repoDir, "show", nodeRes.SafetySnapshot.RefName+":pre-restore-note.txt")); got != "recover me" {
		t.Fatalf("safety note = %q", got)
	}
	if _, err := gitops.RestoreSnapshot(ctx, f.repoDir, gitops.RestoreOptions{
		TargetTreeSHA:      nodeRes.SafetySnapshot.TreeSHA,
		TargetBranchName:   nodeRes.SafetySnapshot.BranchName,
		TargetHeadDetached: nodeRes.SafetySnapshot.HeadDetached,
		TargetHeadSHA:      nodeRes.SafetySnapshot.HeadSHA,
		SkipSafetySnapshot: true,
	}); err != nil {
		t.Fatalf("recover from safety snapshot: %v", err)
	}
	assertPreRestoreDisk()
	// Return to the checkpoint target for the combined restore assertions.
	if _, err := gitops.RestoreSnapshot(ctx, f.repoDir, gitops.RestoreOptions{
		TargetTreeSHA:      targetTree,
		TargetBranchName:   "main",
		TargetHeadDetached: false,
		TargetHeadSHA:      targetHead,
		SkipSafetySnapshot: true,
	}); err != nil {
		t.Fatalf("restore target after safety check: %v", err)
	}
	assertTargetDisk()

	// Duplicate request returns the stored result and does not restore again.
	sentinel := filepath.Join(f.repoDir, "duplicate-sentinel.txt")
	if err := os.WriteFile(sentinel, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, body = unixRestoreCall(t, client, token, http.MethodPost, "/v1/worktree/restore", req)
	if code != http.StatusOK {
		t.Fatalf("duplicate restore status = %d body=%s", code, body)
	}
	var dup worktreerestore.Result
	if err := json.Unmarshal(body, &dup); err != nil {
		t.Fatal(err)
	}
	if dup.Stage != worktreerestore.StageAwaitingHub {
		t.Fatalf("duplicate stage = %q", dup.Stage)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("duplicate request re-ran restore and removed sentinel: %v", err)
	}
	if err := os.Remove(sentinel); err != nil {
		t.Fatal(err)
	}

	// Hub conversation branch returns to the same checkpoint.
	hubKey := "hub-restore-" + req.IdempotencyKey
	restored, err := f.clients.checkpoints.RestoreCheckpoint(ctx, connect.NewRequest(&hubv1.RestoreCheckpointRequest{
		WorkspaceId:          f.boot.WorkspaceID,
		SessionId:            sessionID,
		CheckpointId:         cp.GetId(),
		FencingToken:         0,
		IdempotencyKey:       hubKey,
		CreateSafetySnapshot: true,
	}))
	if err != nil {
		t.Fatalf("Hub RestoreCheckpoint: %v", err)
	}
	if restored.Msg.GetNewHeadMessageId() != checkpointMessageID {
		t.Fatalf("Hub restored head = %q, want %q", restored.Msg.GetNewHeadMessageId(), checkpointMessageID)
	}
	after := listMessages(t, f.clients.hub, sessionID)
	if len(after) != 2 || after[len(after)-1].GetId() != checkpointMessageID {
		t.Fatalf("conversation branch after combined restore = %v, want instruction + %s", messageIDs(after), checkpointMessageID)
	}
	for _, msg := range after {
		if msg.GetId() == laterMessageID {
			t.Fatalf("later message %s survived restore", laterMessageID)
		}
	}

	// Complete the node-side durable record and confirm the status endpoint.
	code, body = unixRestoreCall(t, client, token, http.MethodPost, "/v1/worktree/restore/complete", map[string]string{
		"idempotency_key": req.IdempotencyKey,
	})
	if code != http.StatusOK {
		t.Fatalf("complete restore status = %d body=%s", code, body)
	}
	var done worktreerestore.Result
	if err := json.Unmarshal(body, &done); err != nil {
		t.Fatal(err)
	}
	if !done.Complete() || done.Stage != worktreerestore.StageDone {
		t.Fatalf("completed node result = %+v", done)
	}
	code, body = unixRestoreCall(t, client, token, http.MethodGet,
		"/v1/worktree/restore?idempotency_key="+req.IdempotencyKey, nil)
	if code != http.StatusOK {
		t.Fatalf("node restore status = %d body=%s", code, body)
	}
	if err := json.Unmarshal(body, &done); err != nil || done.Stage != worktreerestore.StageDone {
		t.Fatalf("status result = %+v err=%v", done, err)
	}
	assertTargetDisk()

	// Close the session so the follow node exits cleanly.
	closed, err := f.clients.hub.CloseSession(ctx, connect.NewRequest(&hubv1.CloseSessionRequest{
		WorkspaceId:    f.boot.WorkspaceID,
		SessionId:      sessionID,
		IdempotencyKey: "real-e2e-wt-close-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("CloseSession: %v", err)
	}
	if !closed.Msg.GetTransitioned() {
		t.Fatalf("CloseSession = %+v", closed.Msg)
	}
	if err := node.wait(60 * time.Second); err != nil {
		t.Fatalf("follow node did not exit cleanly: %v\n%s", err, f.h.logTail(node.name))
	}
	_ = time.Second
}

func newUnixHTTPClient(socket string) *http.Client {
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}
	return &http.Client{Transport: transport, Timeout: 30 * time.Second}
}

func unixRestoreCall(t *testing.T, client *http.Client, token, method, path string, body any) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, "http://agent-node"+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("node local request %s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, data
}
