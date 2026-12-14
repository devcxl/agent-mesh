//go:build agentmesh_restore_dev

package app

import (
	"errors"
	"strings"
	"testing"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

func TestCheckpointRestoreCombinedSuccess(t *testing.T) {
	checkpoints := &fakeCheckpoints{
		list: restoreListFixture(),
		req:  hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored"},
	}
	nodeRestore := &fakeNodeRestore{}
	a := newRestoreTestApp(t, checkpoints, nodeRestore)

	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint() // warn -> confirm
	a.ConfirmRestoreCheckpoint() // execute
	waitFor(t, "combined restore complete", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Complete && !st.InProgress
	})
	st := a.State()
	if st.Session.HeadMessageID != "m-restored" || st.Session.RestoreStatus.Stage != worktreerestore.StageDone {
		t.Fatalf("restored session/status = %+v / %+v", st.Session.HeadMessageID, st.Session.RestoreStatus)
	}
	if st.Session.RestoreStatus.Partial || !st.Session.RestoreStatus.DiskRestored {
		t.Fatalf("combined restore status = %+v", st.Session.RestoreStatus)
	}
	if !strings.Contains(st.Banner, "Restored checkpoint") {
		t.Fatalf("banner = %q, want combined restored", st.Banner)
	}
	nodeCalls, completeCalls := nodeRestore.snapshot()
	if len(nodeCalls) != 1 {
		t.Fatalf("node restore calls = %d, want 1", len(nodeCalls))
	}
	nodeReq := nodeCalls[0]
	if nodeReq.WorktreeID != "wt-1" || nodeReq.SessionID != "s1" || nodeReq.CheckpointID != "cp-1" ||
		nodeReq.TargetTreeSHA != "target-tree" || nodeReq.TargetHeadSHA != "target-head" ||
		nodeReq.TargetBranchName != "main" || nodeReq.TargetHeadDetached || nodeReq.FencingToken != 7 {
		t.Fatalf("node request = %+v", nodeReq)
	}
	if nodeReq.IdempotencyKey == "" || len(completeCalls) != 1 || completeCalls[0] != nodeReq.IdempotencyKey {
		t.Fatalf("key/complete calls = %q %v", nodeReq.IdempotencyKey, completeCalls)
	}
	calls, fencing, checkpoint := checkpoints.snapshot()
	if calls != 1 || fencing != 7 || checkpoint != "cp-1" {
		t.Fatalf("hub restore calls=%d fencing=%d checkpoint=%q", calls, fencing, checkpoint)
	}
	checkpoints.mu.Lock()
	hubKey := checkpoints.args.key
	checkpoints.mu.Unlock()
	if hubKey != "hub-restore-"+nodeReq.IdempotencyKey {
		t.Fatalf("hub idempotency key = %q, want derived from %q", hubKey, nodeReq.IdempotencyKey)
	}
}

func TestCheckpointRestorePartialHubFailureAndRetry(t *testing.T) {
	checkpoints := &fakeCheckpoints{
		list: restoreListFixture(),
		req:  hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored"},
		err:  errors.New("hub temporarily unavailable"),
	}
	nodeRestore := &fakeNodeRestore{}
	a := newRestoreTestApp(t, checkpoints, nodeRestore)

	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	waitFor(t, "partial hub failure state", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Partial && st.Retryable && !st.InProgress
	})
	st := a.State()
	if st.Session.RestoreStatus.Stage != worktreerestore.StageAwaitingHub || !st.Session.RestoreStatus.DiskRestored {
		t.Fatalf("partial status = %+v", st.Session.RestoreStatus)
	}
	if !strings.Contains(st.Session.Err, "Disk restored to checkpoint cp-1") || !strings.Contains(st.Session.Err, "pending") {
		t.Fatalf("partial error = %q", st.Session.Err)
	}
	if strings.Contains(st.Banner, "Restored checkpoint") {
		t.Fatalf("partial failure must not show full success banner: %q", st.Banner)
	}
	calls, _, _ := checkpoints.snapshot()
	if calls != 1 {
		t.Fatalf("first hub calls = %d, want 1", calls)
	}
	nodeCallsBefore, completeBefore := nodeRestore.snapshot()
	if len(nodeCallsBefore) != 1 || len(completeBefore) != 0 {
		t.Fatalf("node calls/complete before retry = %d/%d", len(nodeCallsBefore), len(completeBefore))
	}
	firstNodeKey := nodeCallsBefore[0].IdempotencyKey
	checkpoints.mu.Lock()
	firstHubKey := checkpoints.args.key
	checkpoints.err = nil
	checkpoints.mu.Unlock()

	a.RetryRestoreCheckpoint()
	waitFor(t, "retry restores conversation branch", func() bool {
		st := a.State()
		return st.Session.RestoreStatus != nil && st.Session.RestoreStatus.Complete &&
			!st.Session.RestoreStatus.Partial && !st.Session.RestoreStatus.InProgress &&
			st.Session.HeadMessageID == "m-restored"
	})
	calls, _, _ = checkpoints.snapshot()
	if calls != 2 {
		t.Fatalf("hub calls after retry = %d, want 2", calls)
	}
	checkpoints.mu.Lock()
	secondHubKey := checkpoints.args.key
	checkpoints.mu.Unlock()
	if secondHubKey != firstHubKey {
		t.Fatalf("retry changed hub idempotency key: %q -> %q", firstHubKey, secondHubKey)
	}
	nodeCallsAfter, completeAfter := nodeRestore.snapshot()
	if len(nodeCallsAfter) != 2 || nodeCallsAfter[1].IdempotencyKey != firstNodeKey || nodeCallsAfter[1] != nodeCallsAfter[0] {
		t.Fatalf("retry node requests = %+v", nodeCallsAfter)
	}
	if len(completeAfter) != 1 || completeAfter[0] != firstNodeKey {
		t.Fatalf("complete calls = %v, want %q", completeAfter, firstNodeKey)
	}
	if a.State().Session.HeadMessageID != "m-restored" || !strings.Contains(a.State().Banner, "Restored checkpoint") {
		t.Fatalf("retried session head/banner = %q / %q", a.State().Session.HeadMessageID, a.State().Banner)
	}
}

func TestCheckpointRestoreNodeOfflineFailureAndRetry(t *testing.T) {
	checkpoints := &fakeCheckpoints{list: restoreListFixture()}
	nodeRestore := &fakeNodeRestore{err: nodeclient.ErrOffline}
	a := newRestoreTestApp(t, checkpoints, nodeRestore)

	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	waitFor(t, "node offline failure", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Stage == worktreerestore.StageFailed && !st.InProgress
	})
	st := a.State()
	if st.Session.RestoreStatus.Partial || !st.Session.RestoreStatus.Retryable {
		t.Fatalf("offline status = %+v", st.Session.RestoreStatus)
	}
	if !strings.Contains(st.Session.RestoreStatus.Error, "offline/unreachable") {
		t.Fatalf("offline error = %q", st.Session.RestoreStatus.Error)
	}
	if calls, _, _ := checkpoints.snapshot(); calls != 0 {
		t.Fatalf("hub restore called %d times while node offline, want 0", calls)
	}
	if strings.Contains(st.Banner, "Restored checkpoint") {
		t.Fatalf("offline restore falsely claimed success: %q", st.Banner)
	}
	nodeCalls, _ := nodeRestore.snapshot()
	if len(nodeCalls) != 1 {
		t.Fatalf("node calls = %d, want 1", len(nodeCalls))
	}
	key := nodeCalls[0].IdempotencyKey

	nodeRestore.mu.Lock()
	nodeRestore.err = nil
	nodeRestore.mu.Unlock()
	a.RetryRestoreCheckpoint()
	waitFor(t, "offline retry succeeds", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Complete
	})
	calls, _, _ := checkpoints.snapshot()
	if calls != 1 {
		t.Fatalf("hub calls after retry = %d, want 1", calls)
	}
	nodeCalls, _ = nodeRestore.snapshot()
	if len(nodeCalls) != 2 || nodeCalls[1].IdempotencyKey != key {
		t.Fatalf("retry reused node key? calls=%+v", nodeCalls)
	}
}
