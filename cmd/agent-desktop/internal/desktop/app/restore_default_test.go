//go:build !agentmesh_restore_dev

package app

import (
	"errors"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

func restoreDefaultListFixture(withGit bool) hubclient.ListCheckpointsResult {
	cp := hubclient.Checkpoint{ID: "cp-1", Label: "before edit", WorktreeID: "wt-1", MessageID: "m1"}
	if withGit {
		cp.GitTreeSHA = "target-tree"
		cp.GitHeadSHA = "target-head"
		cp.GitBranchName = "main"
	}
	return hubclient.ListCheckpointsResult{Checkpoints: []hubclient.Checkpoint{cp}}
}

func assertConversationOnlyStatus(t *testing.T, st State) {
	t.Helper()
	rs := st.Session.RestoreStatus
	if rs == nil {
		t.Fatal("missing restore status")
	}
	if !rs.Complete || rs.InProgress || rs.Partial || rs.CompletionPending || rs.DiskRestored {
		t.Fatalf("conversation-only restore status = %+v", rs)
	}
	if rs.Stage != worktreerestore.StageDone {
		t.Fatalf("status stage = %q, want done", rs.Stage)
	}
}

func TestCheckpointRestoreDefaultConversationOnlyWithGitMetadataNeverTouchesNodeOrPreflight(t *testing.T) {
	checkpoints := &fakeCheckpoints{
		list: restoreDefaultListFixture(true),
		req:  hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored"},
	}
	nodeRestore := &fakeNodeRestore{}
	a := newRestoreTestApp(t, checkpoints, nodeRestore)

	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint() // warn -> confirm
	a.ConfirmRestoreCheckpoint() // execute
	waitFor(t, "conversation-only restore complete", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Complete && !st.InProgress
	})
	st := a.State()
	assertConversationOnlyStatus(t, st)
	if st.Session.HeadMessageID != "m-restored" {
		t.Fatalf("restored head = %q, want m-restored", st.Session.HeadMessageID)
	}
	if !strings.Contains(st.Banner, "Conversation history restored") ||
		!strings.Contains(st.Banner, "Local files and the Git working tree were NOT changed") {
		t.Fatalf("conversation-only banner = %q", st.Banner)
	}
	if strings.Contains(st.Banner, "Restored checkpoint") && strings.Contains(st.Banner, "worktree files") {
		t.Fatalf("conversation-only banner falsely claims worktree restore: %q", st.Banner)
	}
	nodeCalls, completeCalls := nodeRestore.snapshot()
	if len(nodeCalls) != 0 || len(completeCalls) != 0 || nodeRestore.statusCount() != 0 {
		t.Fatalf("default build called node restore flow: calls=%d complete=%d status=%d", len(nodeCalls), len(completeCalls), nodeRestore.statusCount())
	}
	checkpoints.mu.Lock()
	preflightCalls := checkpoints.preflightCalls
	hubKey := checkpoints.args.key
	checkpoints.mu.Unlock()
	if preflightCalls != 1 {
		t.Fatalf("default build Hub restore preflight calls = %d, want 1", preflightCalls)
	}
	calls, fencing, checkpoint := checkpoints.snapshot()
	if calls != 1 || fencing != 7 || checkpoint != "cp-1" {
		t.Fatalf("hub restore calls=%d fencing=%d checkpoint=%q", calls, fencing, checkpoint)
	}
	if hubKey == "" || !strings.HasPrefix(hubKey, "hub-restore-") {
		t.Fatalf("hub idempotency key = %q", hubKey)
	}
}

func TestCheckpointRestoreDefaultConversationOnlyWithoutGitMetadata(t *testing.T) {
	checkpoints := &fakeCheckpoints{
		list: restoreDefaultListFixture(false),
		req:  hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored"},
	}
	nodeRestore := &fakeNodeRestore{}
	a := newRestoreTestApp(t, checkpoints, nodeRestore)
	a.OpenCheckpointPicker()
	waitFor(t, "checkpoint list", func() bool { return len(a.State().Session.Checkpoints) == 1 })
	a.SelectCheckpointForRestore(a.State().Session.Checkpoints[0])
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	waitFor(t, "conversation-only restore complete", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Complete && !st.InProgress
	})
	st := a.State()
	assertConversationOnlyStatus(t, st)
	if !strings.Contains(st.Banner, "Conversation history restored") {
		t.Fatalf("banner = %q", st.Banner)
	}
	nodeCalls, _ := nodeRestore.snapshot()
	if len(nodeCalls) != 0 {
		t.Fatalf("node restore called: %+v", nodeCalls)
	}
	if calls, _, _ := checkpoints.snapshot(); calls != 1 {
		t.Fatalf("hub restore calls = %d, want 1", calls)
	}
	checkpoints.mu.Lock()
	preflight := checkpoints.preflightCalls
	checkpoints.mu.Unlock()
	if preflight != 1 {
		t.Fatalf("preflight calls = %d, want 1", preflight)
	}
}

func TestCheckpointRestoreDefaultActiveEpochShowsActionableErrorWithoutMutation(t *testing.T) {
	checkpoints := &fakeCheckpoints{
		list:         restoreDefaultListFixture(true),
		preflightErr: connect.NewError(connect.CodeFailedPrecondition, errors.New("fencing_token is required for active epoch")),
	}
	nodeRestore := &fakeNodeRestore{}
	a := newRestoreTestApp(t, checkpoints, nodeRestore)
	a.update(func(s *State) {
		s.Node.FencingToken = 0
		s.Session.HeadMessageID = "m-current"
	})

	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	waitFor(t, "active epoch preflight rejection", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && !st.InProgress && st.Stage == worktreerestore.StageFailed && st.Error != ""
	})
	st := a.State()
	rs := st.Session.RestoreStatus
	if rs.Complete || rs.DiskRestored || rs.Partial || !rs.Retryable {
		t.Fatalf("active epoch rejection status = %+v (retry must match actionable guidance)", rs)
	}
	if !strings.Contains(rs.Error, "live execution epoch") || !strings.Contains(rs.Error, "matching fencing token") {
		t.Fatalf("active epoch error is not actionable: %q", rs.Error)
	}
	if !strings.Contains(st.Session.Err, "live execution epoch") {
		t.Fatalf("session error is not actionable: %q", st.Session.Err)
	}
	if strings.Contains(st.Banner, "Restored") || st.Session.HeadMessageID != "m-current" {
		t.Fatalf("active epoch rejection mutated/claimed success: banner=%q head=%q", st.Banner, st.Session.HeadMessageID)
	}
	if calls, fencing, _ := checkpoints.snapshot(); calls != 0 {
		t.Fatalf("RestoreCheckpoint called %d times after preflight rejection (fencing=%d)", calls, fencing)
	}
	checkpoints.mu.Lock()
	preflightCalls := checkpoints.preflightCalls
	preflightFencing := checkpoints.preflightArgs.fencing
	checkpoints.mu.Unlock()
	if preflightCalls != 1 || preflightFencing != 0 {
		t.Fatalf("preflight calls=%d fencing=%d, want 1/0", preflightCalls, preflightFencing)
	}
	if nodeCalls, _ := nodeRestore.snapshot(); len(nodeCalls) != 0 {
		t.Fatalf("default build called node restore: %+v", nodeCalls)
	}

	// After the node reconnects with a live lease, pressing Retry uses the new
	// fencing token and completes the conversation-only restore.
	checkpoints.mu.Lock()
	checkpoints.preflightErr = nil
	checkpoints.req = hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored"}
	checkpoints.mu.Unlock()
	a.update(func(s *State) { s.Node.FencingToken = 9 })
	a.RetryRestoreCheckpoint()
	waitFor(t, "active epoch retry succeeds after reconnect", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Complete && !st.InProgress
	})
	st = a.State()
	assertConversationOnlyStatus(t, st)
	if st.Session.HeadMessageID != "m-restored" {
		t.Fatalf("restored head after retry = %q, want m-restored", st.Session.HeadMessageID)
	}
	checkpoints.mu.Lock()
	preflightCalls = checkpoints.preflightCalls
	preflightFencing = checkpoints.preflightArgs.fencing
	checkpoints.mu.Unlock()
	if preflightCalls != 2 || preflightFencing != 9 {
		t.Fatalf("retry preflight calls=%d fencing=%d, want 2/9", preflightCalls, preflightFencing)
	}
	if calls, fencing, _ := checkpoints.snapshot(); calls != 1 || fencing != 9 {
		t.Fatalf("retry RestoreCheckpoint calls=%d fencing=%d, want 1/9", calls, fencing)
	}
}

func TestCheckpointRestoreDefaultHubFailureRetryAndNodeOfflineIgnored(t *testing.T) {
	checkpoints := &fakeCheckpoints{
		list: restoreDefaultListFixture(true),
		req:  hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored"},
		err:  errors.New("hub temporarily unavailable"),
	}
	nodeRestore := &fakeNodeRestore{err: nodeclient.ErrOffline}
	a := newRestoreTestApp(t, checkpoints, nodeRestore)

	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	waitFor(t, "hub failure visible", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && !st.InProgress && st.Stage == worktreerestore.StageFailed && st.Error != ""
	})
	st := a.State()
	if st.Session.RestoreStatus.Partial || st.Session.RestoreStatus.DiskRestored ||
		!st.Session.RestoreStatus.Retryable || st.Session.RestoreStatus.Complete {
		t.Fatalf("hub failure status = %+v", st.Session.RestoreStatus)
	}
	if strings.Contains(st.Banner, "Restored") {
		t.Fatalf("failure showed success banner: %q", st.Banner)
	}
	if nodeCalls, _ := nodeRestore.snapshot(); len(nodeCalls) != 0 {
		t.Fatalf("node called despite default build: %+v", nodeCalls)
	}
	checkpoints.mu.Lock()
	firstHubKey := checkpoints.args.key
	checkpoints.err = nil
	checkpoints.mu.Unlock()

	a.RetryRestoreCheckpoint()
	waitFor(t, "retry completes", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Complete && !st.InProgress && st.Error == ""
	})
	assertConversationOnlyStatus(t, a.State())
	checkpoints.mu.Lock()
	secondHubKey := checkpoints.args.key
	checkpoints.mu.Unlock()
	if firstHubKey == "" || secondHubKey != firstHubKey {
		t.Fatalf("retry hub key changed: %q -> %q", firstHubKey, secondHubKey)
	}
	if nodeCalls, _ := nodeRestore.snapshot(); len(nodeCalls) != 0 {
		t.Fatalf("node called on retry: %+v", nodeCalls)
	}
}

func TestCheckpointRestoreDefaultTerminalSessionRejectedBeforeHub(t *testing.T) {
	checkpoints := &fakeCheckpoints{list: restoreDefaultListFixture(true)}
	nodeRestore := &fakeNodeRestore{}
	a := newRestoreTestApp(t, checkpoints, nodeRestore)
	a.update(func(s *State) { s.Session.Status = "SESSION_STATUS_COMPLETED" })
	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	waitFor(t, "terminal rejection", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && !st.InProgress && st.Stage == worktreerestore.StageFailed
	})
	st := a.State()
	if !strings.Contains(st.Session.RestoreStatus.Error, "terminal") || st.Session.RestoreStatus.Retryable {
		t.Fatalf("terminal status = %+v", st.Session.RestoreStatus)
	}
	if calls, _, _ := checkpoints.snapshot(); calls != 0 {
		t.Fatalf("hub restore called for terminal session: %d", calls)
	}
	checkpoints.mu.Lock()
	preflight := checkpoints.preflightCalls
	checkpoints.mu.Unlock()
	if preflight != 0 {
		t.Fatalf("preflight called for terminal session: %d", preflight)
	}
	if nodeCalls, _ := nodeRestore.snapshot(); len(nodeCalls) != 0 {
		t.Fatalf("node restore called for terminal session: %+v", nodeCalls)
	}
}

func TestCheckpointRestoreDefaultRejectsSecondConfirmationWhileInFlight(t *testing.T) {
	checkpoints := &fakeCheckpoints{
		list:    restoreDefaultListFixture(true),
		req:     hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored"},
		gate:    make(chan struct{}),
		started: make(chan struct{}),
	}
	nodeRestore := &fakeNodeRestore{}
	a := newRestoreTestApp(t, checkpoints, nodeRestore)
	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	select {
	case <-checkpoints.started:
	case <-time.After(5 * time.Second):
		t.Fatal("restore did not reach Hub")
	}
	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	if st := a.State(); st.Session.Restore == nil || !strings.Contains(st.Session.Restore.Error, "already in progress") {
		t.Fatalf("second confirmation not rejected: %+v", st.Session.Restore)
	}
	if calls, _, _ := checkpoints.snapshot(); calls != 1 {
		t.Fatalf("hub restore calls while first in flight = %d, want 1", calls)
	}
	close(checkpoints.gate)
	waitFor(t, "first restore completes", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Complete && !st.InProgress
	})
	if nodeCalls, _ := nodeRestore.snapshot(); len(nodeCalls) != 0 {
		t.Fatalf("node restore called: %+v", nodeCalls)
	}
}
