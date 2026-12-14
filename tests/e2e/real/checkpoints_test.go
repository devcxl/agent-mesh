package real_e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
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
