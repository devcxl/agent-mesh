//go:build agentmesh_restore_dev

package app

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

func newRestoreAppWithAPI(t *testing.T, streams *fakeStreams, checkpoints CheckpointAPI, nodeRestore NodeRestoreAPI) *App {
	t.Helper()
	a := New(Options{
		Auth:        &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1"}}},
		Board:       &fakeBoard{},
		Approvals:   &fakeApprovals{},
		Streams:     streams,
		Checkpoints: checkpoints,
		NodeRestore: nodeRestore,
		Cache:       newFakeCache(),
		Now:         func() time.Time { return time.Unix(1000, 0) },
	})
	a.Start(context.Background())
	t.Cleanup(a.Stop)
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	a.update(func(s *State) { s.Node.FencingToken = 7 })
	return a
}

func TestCheckpointRestorePreflightRejectionLeavesNodeUntouched(t *testing.T) {
	checkpoints := &fakeCheckpoints{
		list:         restoreListFixture(),
		preflightErr: connect.NewError(connect.CodeFailedPrecondition, errors.New("cannot restore a checkpoint into terminal session")),
	}
	nodeRestore := &fakeNodeRestore{}
	a := newRestoreTestApp(t, checkpoints, nodeRestore)

	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	waitFor(t, "preflight failure", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Stage == worktreerestore.StageFailed && !st.InProgress
	})
	st := a.State()
	if st.Session.RestoreStatus.Retryable {
		t.Fatalf("terminal preflight rejection marked retryable: %+v", st.Session.RestoreStatus)
	}
	if st.Session.RestoreStatus.DiskRestored || st.Session.RestoreStatus.Partial || st.Session.RestoreStatus.Complete {
		t.Fatalf("preflight rejection status = %+v", st.Session.RestoreStatus)
	}
	if strings.Contains(st.Banner, "Restored checkpoint") {
		t.Fatalf("preflight rejection showed success banner: %q", st.Banner)
	}
	nodeCalls, _ := nodeRestore.snapshot()
	if len(nodeCalls) != 0 {
		t.Fatalf("node restore ran after Hub preflight rejection: %+v", nodeCalls)
	}
	if calls, _, _ := checkpoints.snapshot(); calls != 0 {
		t.Fatalf("Hub RestoreCheckpoint ran after preflight rejection: %d", calls)
	}
	checkpoints.mu.Lock()
	preflightCalls := checkpoints.preflightCalls
	checkpoints.mu.Unlock()
	if preflightCalls != 1 {
		t.Fatalf("preflight calls = %d, want 1", preflightCalls)
	}
}

func TestCheckpointRestoreLocalTerminalSessionRejectedBeforeHubAndNode(t *testing.T) {
	checkpoints := &fakeCheckpoints{list: restoreListFixture()}
	nodeRestore := &fakeNodeRestore{}
	a := newRestoreTestApp(t, checkpoints, nodeRestore)
	a.update(func(s *State) { s.Session.Status = "SESSION_STATUS_COMPLETED" })

	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	waitFor(t, "terminal local rejection", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Stage == worktreerestore.StageFailed && !st.InProgress
	})
	st := a.State()
	if !strings.Contains(st.Session.RestoreStatus.Error, "terminal") {
		t.Fatalf("terminal error = %q", st.Session.RestoreStatus.Error)
	}
	if st.Session.RestoreStatus.Retryable {
		t.Fatalf("terminal rejection marked retryable: %+v", st.Session.RestoreStatus)
	}
	if nodeCalls, _ := nodeRestore.snapshot(); len(nodeCalls) != 0 {
		t.Fatalf("node restore called for terminal session: %+v", nodeCalls)
	}
	if calls, _, _ := checkpoints.snapshot(); calls != 0 {
		t.Fatalf("Hub restore called for terminal session: %d", calls)
	}
	checkpoints.mu.Lock()
	preflight := checkpoints.preflightCalls
	checkpoints.mu.Unlock()
	if preflight != 0 {
		t.Fatalf("preflight called for locally known terminal session: %d", preflight)
	}
}

func TestCheckpointRestoreRejectsSecondConfirmationWhileInFlight(t *testing.T) {
	checkpoints := &fakeCheckpoints{
		list: restoreListFixture(),
		req:  hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored"},
		gate: make(chan struct{}),
	}
	checkpoints.started = make(chan struct{})
	nodeRestore := &fakeNodeRestore{}
	a := newRestoreTestApp(t, checkpoints, nodeRestore)

	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	select {
	case <-checkpoints.started:
	case <-time.After(5 * time.Second):
		t.Fatal("first restore did not reach Hub")
	}
	// A second confirmation while the first is in flight must be rejected
	// without starting a second node/Hub operation.
	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint() // warn -> confirm
	a.ConfirmRestoreCheckpoint() // blocked by outstanding operation
	st := a.State()
	if st.Session.Restore == nil || !strings.Contains(st.Session.Restore.Error, "already in progress") {
		t.Fatalf("second restore not rejected: %+v err=%q", st.Session.Restore, st.Session.Err)
	}
	nodeCalls, _ := nodeRestore.snapshot()
	if len(nodeCalls) != 1 {
		t.Fatalf("node restore calls = %d, want 1", len(nodeCalls))
	}
	if calls, _, _ := checkpoints.snapshot(); calls != 1 {
		t.Fatalf("hub restore calls while first in flight = %d, want 1", calls)
	}
	close(checkpoints.gate)
	waitFor(t, "first restore completes", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Complete && !st.InProgress
	})
}

// sequencingCheckpoints lets one test hold two different checkpoints' Hub
// restores in flight and release them in a deliberately reversed order.
type sequencingCheckpoints struct {
	*fakeCheckpoints
	mu      sync.Mutex
	gates   map[string]chan struct{}
	started map[string]chan struct{}
	calls   map[string]int
}

func (f *sequencingCheckpoints) RestoreCheckpoint(_ context.Context, workspaceID, sessionID, checkpointID string, fencingToken int64, safety bool, key string) (hubclient.RestoreCheckpointResult, error) {
	f.mu.Lock()
	f.calls[checkpointID]++
	started := f.started[checkpointID]
	gate := f.gates[checkpointID]
	f.mu.Unlock()
	if started != nil {
		select {
		case <-started:
		default:
			close(started)
		}
	}
	if gate != nil {
		<-gate
	}
	return hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored-" + checkpointID}, nil
}

func restoreListFixtureMulti() hubclient.ListCheckpointsResult {
	return hubclient.ListCheckpointsResult{Checkpoints: []hubclient.Checkpoint{
		{ID: "cp-1", Label: "one", WorktreeID: "wt-1", GitTreeSHA: "tree1", GitHeadSHA: "head1", GitBranchName: "main", MessageID: "m1"},
		{ID: "cp-2", Label: "two", WorktreeID: "wt-2", GitTreeSHA: "tree2", GitHeadSHA: "head2", GitBranchName: "main", MessageID: "m2"},
	}}
}

func TestCheckpointRestoreLateCompletionDoesNotReplaceFocusedSession(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{})
	seq := &sequencingCheckpoints{
		fakeCheckpoints: &fakeCheckpoints{list: restoreListFixtureMulti(), req: hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored"}},
		gates:           map[string]chan struct{}{"cp-1": gate},
		started:         map[string]chan struct{}{"cp-1": started},
		calls:           map[string]int{},
	}
	streams := &fakeStreams{}
	nodeRestore := &fakeNodeRestore{}
	a := newRestoreAppWithAPI(t, streams, seq, nodeRestore)
	waitFor(t, "s1 stream", streams.handlerReady)

	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("restore did not reach Hub")
	}
	// User moves to a different session while s1's restore is in flight.
	a.FocusSession("s2")
	waitFor(t, "s2 focused", func() bool { return a.State().Session.SessionID == "s2" })
	waitFor(t, "s2 stream subscribed", func() bool { return streams.streamCount() >= 2 })
	streamsBefore := streams.streamCount()
	close(gate)
	waitFor(t, "background restore completed", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		st := a.restoreStatuses["s1"]
		return st != nil && st.Complete
	})
	st := a.State()
	if st.Session.SessionID != "s2" {
		t.Fatalf("late completion replaced focused session: %q", st.Session.SessionID)
	}
	if st.Session.HeadMessageID == "m-restored" || strings.Contains(st.Banner, "cp-1") {
		t.Fatalf("late completion mutated focused session: head=%q banner=%q", st.Session.HeadMessageID, st.Banner)
	}
	if streams.streamCount() != streamsBefore {
		t.Fatalf("late completion cancelled/reloaded focused stream: %d -> %d", streamsBefore, streams.streamCount())
	}
	// The background status is preserved when the user returns to s1.
	a.FocusSession("s1")
	waitFor(t, "s1 restore status restored", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.CheckpointID == "cp-1" && st.Complete
	})
}

func TestCheckpointRestoreReversedHubCompletionOrderPreservesSessions(t *testing.T) {
	gate1 := make(chan struct{})
	gate2 := make(chan struct{})
	started1 := make(chan struct{})
	started2 := make(chan struct{})
	seq := &sequencingCheckpoints{
		fakeCheckpoints: &fakeCheckpoints{list: restoreListFixtureMulti(), req: hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored"}},
		gates:           map[string]chan struct{}{"cp-1": gate1, "cp-2": gate2},
		started:         map[string]chan struct{}{"cp-1": started1, "cp-2": started2},
		calls:           map[string]int{},
	}
	streams := &fakeStreams{}
	nodeRestore := &fakeNodeRestore{}
	a := newRestoreAppWithAPI(t, streams, seq, nodeRestore)

	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	select {
	case <-started1:
	case <-time.After(5 * time.Second):
		t.Fatal("cp-1 did not reach Hub")
	}
	a.FocusSession("s2")
	a.RequestRestoreCheckpoint("cp-2")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	select {
	case <-started2:
	case <-time.After(5 * time.Second):
		t.Fatal("cp-2 did not reach Hub")
	}

	// Complete the second operation first, then the older first operation.
	close(gate2)
	waitFor(t, "s2 complete", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.CheckpointID == "cp-2" && st.Complete
	})
	streamsAfterS2 := streams.streamCount()
	close(gate1)
	waitFor(t, "s1 background complete", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		st := a.restoreStatuses["s1"]
		return st != nil && st.Complete
	})
	st := a.State()
	if st.Session.SessionID != "s2" || st.Session.RestoreStatus == nil || st.Session.RestoreStatus.CheckpointID != "cp-2" ||
		!strings.Contains(st.Banner, "cp-2") {
		t.Fatalf("out-of-order completion corrupted focused session: session=%q status=%+v banner=%q",
			st.Session.SessionID, st.Session.RestoreStatus, st.Banner)
	}
	if streams.streamCount() != streamsAfterS2 {
		t.Fatalf("older completion reloaded focused s2 stream: %d -> %d", streamsAfterS2, streams.streamCount())
	}
}

func TestCheckpointRestoreCompletionFailureIsRetriableWithSameKey(t *testing.T) {
	checkpoints := &fakeCheckpoints{
		list: restoreListFixture(),
		req:  hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored"},
	}
	nodeRestore := &fakeNodeRestore{completeErr: errors.New("node ack unavailable")}
	a := newRestoreTestApp(t, checkpoints, nodeRestore)

	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	waitFor(t, "completion pending", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.CompletionPending && !st.InProgress
	})
	st := a.State()
	if st.Session.RestoreStatus.Complete || !st.Session.RestoreStatus.Retryable || !st.Session.RestoreStatus.DiskRestored || !st.Session.RestoreStatus.HubRestored {
		t.Fatalf("completion pending status = %+v", st.Session.RestoreStatus)
	}
	if strings.Contains(st.Banner, "Restored checkpoint") {
		t.Fatalf("completion pending showed full success banner: %q", st.Banner)
	}
	nodeCalls, completeCalls := nodeRestore.snapshot()
	if len(nodeCalls) != 1 || len(completeCalls) != 1 {
		t.Fatalf("node calls/complete = %d/%d", len(nodeCalls), len(completeCalls))
	}
	key := nodeCalls[0].IdempotencyKey
	nodeRestore.mu.Lock()
	nodeRestore.completeErr = nil
	nodeRestore.mu.Unlock()

	a.RetryRestoreCheckpoint()
	waitFor(t, "completion retry succeeds", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Complete && !st.CompletionPending
	})
	nodeCalls, completeCalls = nodeRestore.snapshot()
	if len(nodeCalls) != 2 || nodeCalls[1].IdempotencyKey != key || len(completeCalls) != 2 || completeCalls[1] != key {
		t.Fatalf("completion retry changed key: calls=%+v complete=%v want key %q", nodeCalls, completeCalls, key)
	}
	if calls, _, _ := checkpoints.snapshot(); calls != 2 {
		t.Fatalf("hub retry calls = %d, want 2", calls)
	}
	if !strings.Contains(a.State().Banner, "Restored checkpoint") {
		t.Fatalf("retried completion banner = %q", a.State().Banner)
	}
}

func TestCheckpointRestoreCompletionReconcilesNodeDoneStatus(t *testing.T) {
	checkpoints := &fakeCheckpoints{
		list: restoreListFixture(),
		req:  hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored"},
	}
	nodeRestore := &fakeNodeRestore{
		completeErr: errors.New("reply lost"),
		statusResult: worktreerestore.Result{
			Stage: worktreerestore.StageDone, DiskRestored: true, HubCompleted: true,
		},
	}
	a := newRestoreTestApp(t, checkpoints, nodeRestore)
	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	waitFor(t, "reconciled complete", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Complete && !st.InProgress
	})
	if nodeRestore.statusCalls == nil || len(nodeRestore.statusCalls) != 1 {
		t.Fatalf("status reconcile not called: %+v", nodeRestore.statusCalls)
	}
	if len(nodeRestore.completeCalls) != 1 {
		t.Fatalf("complete calls = %d, want 1", len(nodeRestore.completeCalls))
	}
}

func TestCheckpointRestoreClearsPendingOnEarlyFailureForPeerEvent(t *testing.T) {
	checkpoints := &fakeCheckpoints{list: restoreListFixture()}
	nodeRestore := &fakeNodeRestore{err: nodeclient.ErrOffline}
	streams := &fakeStreams{}
	a := newRestoreAppWithAPI(t, streams, checkpoints, nodeRestore)
	waitFor(t, "stream ready", streams.handlerReady)

	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	waitFor(t, "node failure", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Stage == worktreerestore.StageFailed && !st.InProgress
	})
	before := streams.streamCount()
	// A peer restore event after the local node failure must reload the branch;
	// a stuck pending flag would silently swallow it.
	if !streams.emit(hubclient.SessionEvent{
		Kind:    hubclient.SessionEventStatus,
		EventID: "peer-restore-1",
		Status: &hubclient.SessionStatusEvent{
			PreviousStatus: "SESSION_STATUS_WAITING_INPUT",
			NewStatus:      "SESSION_STATUS_WAITING_INPUT",
			Reason:         "checkpoint_restored",
			HeadMessageID:  "m-peer-restored",
		},
	}) {
		t.Fatal("stream handler unavailable")
	}
	waitFor(t, "peer event reloaded branch", func() bool {
		return streams.streamCount() > before
	})
}

func TestCheckpointRestoreConversationOnlyDesktopCheckpoint(t *testing.T) {
	checkpoints := &fakeCheckpoints{
		list: hubclient.ListCheckpointsResult{},
		req:  hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored"},
		create: hubclient.Checkpoint{
			ID: "cp-desktop", SessionID: "s1", MessageID: "m1", WorktreeID: "wt-1", Label: "desktop created",
		},
	}
	nodeRestore := &fakeNodeRestore{}
	a := newRestoreTestApp(t, checkpoints, nodeRestore)
	a.update(func(s *State) {
		s.Session.HeadMessageID = "m1"
		s.Session.WorktreeID = "wt-1"
	})
	a.CreateCheckpoint("desktop created")
	waitFor(t, "desktop checkpoint created", func() bool {
		for _, ref := range a.State().Session.Checkpoints {
			if ref.ID == "cp-desktop" {
				return true
			}
		}
		return false
	})
	a.RequestRestoreCheckpoint("cp-desktop")
	if d := a.State().Session.Restore; d == nil || !d.Selected.MetadataLoaded || d.Selected.GitTreeSHA != "" {
		t.Fatalf("desktop checkpoint dialog metadata = %+v", d)
	}
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	waitFor(t, "conversation-only restore complete", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Complete && !st.InProgress
	})
	st := a.State()
	if st.Session.RestoreStatus.DiskRestored {
		t.Fatalf("conversation-only restore claimed disk restored: %+v", st.Session.RestoreStatus)
	}
	if nodeCalls, _ := nodeRestore.snapshot(); len(nodeCalls) != 0 {
		t.Fatalf("conversation-only restore called node: %+v", nodeCalls)
	}
	if calls, _, _ := checkpoints.snapshot(); calls != 1 {
		t.Fatalf("hub restore calls = %d, want 1", calls)
	}
	if !strings.Contains(st.Banner, "Conversation history restored") {
		t.Fatalf("conversation-only banner = %q", st.Banner)
	}
}

func TestCheckpointRestoreDivergedRetryClearsStaleDiskState(t *testing.T) {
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
	waitFor(t, "partial", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.Partial && st.Retryable && !st.InProgress
	})
	nodeRestore.mu.Lock()
	nodeRestore.err = nodeclient.ErrStateDiverged
	nodeRestore.mu.Unlock()
	checkpoints.mu.Lock()
	checkpoints.err = nil
	checkpoints.mu.Unlock()
	a.RetryRestoreCheckpoint()
	waitFor(t, "diverged failure", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && !st.InProgress && st.Error != "" && strings.Contains(st.Error, "diverged")
	})
	st := a.State().Session.RestoreStatus
	if st.DiskRestored || st.Partial || st.Retryable || st.Complete {
		t.Fatalf("diverged retry kept stale disk success: %+v", st)
	}
}

func TestCheckpointRestoreRejectsSameWorktreeFromAnotherSession(t *testing.T) {
	gate := make(chan struct{})
	started := make(chan struct{})
	list := hubclient.ListCheckpointsResult{Checkpoints: []hubclient.Checkpoint{
		{ID: "cp-1", Label: "one", WorktreeID: "wt-shared", GitTreeSHA: "tree1", GitHeadSHA: "head1", GitBranchName: "main", MessageID: "m1"},
		{ID: "cp-2", Label: "two", WorktreeID: "wt-shared", GitTreeSHA: "tree2", GitHeadSHA: "head2", GitBranchName: "main", MessageID: "m2"},
	}}
	seq := &sequencingCheckpoints{
		fakeCheckpoints: &fakeCheckpoints{list: list, req: hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored"}},
		gates:           map[string]chan struct{}{"cp-1": gate},
		started:         map[string]chan struct{}{"cp-1": started},
		calls:           map[string]int{},
	}
	streams := &fakeStreams{}
	nodeRestore := &fakeNodeRestore{}
	a := newRestoreAppWithAPI(t, streams, seq, nodeRestore)

	a.RequestRestoreCheckpoint("cp-1")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("s1 restore did not reach Hub")
	}

	a.FocusSession("s2")
	a.RequestRestoreCheckpoint("cp-2")
	a.ConfirmRestoreCheckpoint()
	a.ConfirmRestoreCheckpoint()
	waitFor(t, "second session same-worktree rejection", func() bool {
		st := a.State().Session.RestoreStatus
		return st != nil && st.CheckpointID == "cp-2" && !st.InProgress && st.Stage == worktreerestore.StageFailed
	})
	if errText := a.State().Session.RestoreStatus.Error; !strings.Contains(errText, "already in progress") {
		t.Fatalf("worktree lock rejection error = %q", errText)
	}
	nodeCalls, _ := nodeRestore.snapshot()
	if len(nodeCalls) != 1 {
		t.Fatalf("second session called node restore for shared worktree: %+v", nodeCalls)
	}
	seq.mu.Lock()
	cp2Calls := seq.calls["cp-2"]
	seq.mu.Unlock()
	if cp2Calls != 0 {
		t.Fatalf("second session reached Hub RestoreCheckpoint: %d", cp2Calls)
	}
	close(gate)
	waitFor(t, "s1 background complete", func() bool {
		a.mu.Lock()
		defer a.mu.Unlock()
		st := a.restoreStatuses["s1"]
		return st != nil && st.Complete
	})
}
