package app

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/hubclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/nodeclient"
	"github.com/devcxl/agent-mesh/cmd/agent-desktop/internal/desktop/sessions"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

type fakeStreams struct {
	mu       sync.Mutex
	handlers *hubclient.SessionEventHandlers
	lastID   string
	calls    int
}

func (f *fakeStreams) StreamBoard(ctx context.Context, _ string, _ string, _ hubclient.StreamConfig, _ hubclient.BoardHandlers) error {
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeStreams) StreamSession(context.Context, string, string, hubclient.StreamConfig, hubclient.SessionHandlers) error {
	return nil
}

func (f *fakeStreams) StreamSessionEvents(ctx context.Context, _ string, lastEventID string, _ hubclient.StreamConfig, h hubclient.SessionEventHandlers) error {
	f.mu.Lock()
	f.handlers = &h
	f.lastID = lastEventID
	f.calls++
	f.mu.Unlock()
	<-ctx.Done()
	return ctx.Err()
}

func (f *fakeStreams) emit(ev hubclient.SessionEvent) bool {
	f.mu.Lock()
	h := f.handlers
	f.mu.Unlock()
	if h == nil || h.OnEvent == nil {
		return false
	}
	h.OnEvent(ev)
	return true
}

func (f *fakeStreams) cursor(id string) bool {
	f.mu.Lock()
	h := f.handlers
	f.mu.Unlock()
	if h == nil || h.OnCursor == nil {
		return false
	}
	h.OnCursor(id)
	return true
}

func (f *fakeStreams) handlerReady() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.handlers != nil
}

func (f *fakeStreams) lastCursor() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastID
}

func (f *fakeStreams) streamCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// handlerRef returns the handlers installed by the latest subscription, so a
// test can keep driving a superseded stream after a newer one starts.
func (f *fakeStreams) handlerRef() *hubclient.SessionEventHandlers {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.handlers
}

type fakeCheckpoints struct {
	mu    sync.Mutex
	calls int
	req   hubclient.RestoreCheckpointResult
	args  struct {
		workspace, session, checkpoint string
		fencing                        int64
		safety                         bool
		key                            string
	}
	err error

	list      hubclient.ListCheckpointsResult
	listCalls int
	listArgs  struct {
		workspace, session string
	}
	listErr error

	createCalls int
	create      hubclient.Checkpoint
	createErr   error
	createArgs  struct {
		workspace, session, message, worktree, label, key string
	}
	// gate blocks a restore reply so a test can deliver the peer status event
	// while the initiator's RPC is still in flight.
	gate    chan struct{}
	started chan struct{}

	preflightCalls  int
	preflightResult hubclient.RestorePreflightResult
	preflightErr    error
	preflightArgs   struct {
		workspace, session, checkpoint, worktree string
		fencing                                  int64
	}
}

func (f *fakeCheckpoints) PreflightRestoreCheckpoint(_ context.Context, workspaceID, sessionID, checkpointID, worktreeID string, fencingToken int64) (hubclient.RestorePreflightResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.preflightCalls++
	f.preflightArgs.workspace, f.preflightArgs.session = workspaceID, sessionID
	f.preflightArgs.checkpoint, f.preflightArgs.worktree = checkpointID, worktreeID
	f.preflightArgs.fencing = fencingToken
	if f.preflightErr != nil {
		return hubclient.RestorePreflightResult{}, f.preflightErr
	}
	return f.preflightResult, nil
}

func (f *fakeCheckpoints) ListCheckpoints(_ context.Context, workspaceID, sessionID, _ string, _ bool, _ int32, _ string) (hubclient.ListCheckpointsResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	f.listArgs.workspace, f.listArgs.session = workspaceID, sessionID
	if f.listErr != nil {
		return hubclient.ListCheckpointsResult{}, f.listErr
	}
	return f.list, nil
}

func (f *fakeCheckpoints) CreateCheckpoint(_ context.Context, in hubclient.CreateCheckpointInput) (hubclient.Checkpoint, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls++
	f.createArgs.workspace = in.WorkspaceID
	f.createArgs.session = in.SessionID
	f.createArgs.message = in.MessageID
	f.createArgs.worktree = in.WorktreeID
	f.createArgs.label = in.Label
	f.createArgs.key = in.IdempotencyKey
	if f.createErr != nil {
		return hubclient.Checkpoint{}, f.createErr
	}
	if f.create.ID != "" {
		return f.create, nil
	}
	return hubclient.Checkpoint{ID: "cp-new", SessionID: in.SessionID, MessageID: in.MessageID, WorktreeID: in.WorktreeID, Label: in.Label}, nil
}

func (f *fakeCheckpoints) createSnapshot() (int, string, string, string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a := f.createArgs
	return f.createCalls, a.workspace, a.session, a.message, a.worktree
}

func (f *fakeCheckpoints) listSnapshot() (int, string, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCalls, f.listArgs.workspace, f.listArgs.session
}

func (f *fakeCheckpoints) RestoreCheckpoint(_ context.Context, workspaceID, sessionID, checkpointID string, fencingToken int64, safety bool, key string) (hubclient.RestoreCheckpointResult, error) {
	f.mu.Lock()
	f.calls++
	f.args.workspace, f.args.session, f.args.checkpoint = workspaceID, sessionID, checkpointID
	f.args.fencing, f.args.safety, f.args.key = fencingToken, safety, key
	req, err, gate, started := f.req, f.err, f.gate, f.started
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
	if err != nil {
		return hubclient.RestoreCheckpointResult{}, err
	}
	return req, nil
}

func (f *fakeCheckpoints) snapshot() (int, int64, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls, f.args.fencing, f.args.checkpoint
}

type fakeNodeRestore struct {
	mu            sync.Mutex
	calls         []worktreerestore.Request
	result        worktreerestore.Result
	err           error
	completeCalls []string
	completeErr   error
	statusCalls   []string
	statusResult  worktreerestore.Result
	statusErr     error
}

func (f *fakeNodeRestore) RestoreWorktree(_ context.Context, req worktreerestore.Request) (worktreerestore.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, req)
	if f.err != nil {
		return worktreerestore.Result{}, f.err
	}
	res := f.result
	if res.Stage == "" {
		res = worktreerestore.Result{
			IdempotencyKey: req.IdempotencyKey,
			WorktreeID:     req.WorktreeID,
			SessionID:      req.SessionID,
			CheckpointID:   req.CheckpointID,
			Stage:          worktreerestore.StageAwaitingHub,
			DiskRestored:   true,
			HubPending:     true,
			SafetySnapshot: &worktreerestore.SafetySnapshot{RefName: "refs/agent-checkpoints/safety-1", TreeSHA: "safety-tree"},
		}
	}
	return res, nil
}

func (f *fakeNodeRestore) CompleteWorktreeRestore(_ context.Context, key string) (worktreerestore.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.completeCalls = append(f.completeCalls, key)
	if f.completeErr != nil {
		return worktreerestore.Result{}, f.completeErr
	}
	return worktreerestore.Result{IdempotencyKey: key, Stage: worktreerestore.StageDone, DiskRestored: true, HubCompleted: true}, nil
}

func (f *fakeNodeRestore) WorktreeRestoreStatus(_ context.Context, key string) (worktreerestore.Result, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusCalls = append(f.statusCalls, key)
	if f.statusErr != nil {
		return worktreerestore.Result{}, f.statusErr
	}
	return f.statusResult, nil
}

func (f *fakeNodeRestore) snapshot() ([]worktreerestore.Request, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]worktreerestore.Request(nil), f.calls...), append([]string(nil), f.completeCalls...)
}

func newSessionApp(streams *fakeStreams) *App {
	auth := &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1", Name: "One"}}}
	a := New(Options{
		Auth:      auth,
		Board:     &fakeBoard{},
		Approvals: &fakeApprovals{},
		Streams:   streams,
		Cache:     newFakeCache(),
		Now:       func() time.Time { return time.Unix(1000, 0) },
	})
	a.Start(context.Background())
	return a
}

func TestFocusSessionStreamsSnapshotAndDelta(t *testing.T) {
	streams := &fakeStreams{}
	a := newSessionApp(streams)
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	waitFor(t, "session stream", streams.handlerReady)

	streams.emit(hubclient.SessionEvent{
		Kind:    hubclient.SessionEventSnapshot,
		EventID: "1:snap",
		Snapshot: &hubclient.SessionSnapshot{
			SessionID: "s1", WorkspaceID: "ws-1", Status: "SESSION_STATUS_ACTIVE",
			Messages: []hubclient.SessionMessage{{
				ID: "m1", Role: "MESSAGE_ROLE_ASSISTANT", Status: "MESSAGE_STATUS_STREAMING",
				Blocks: []hubclient.SessionBlock{{ID: "b1", SeqIndex: 0, BlockType: "text", Content: "hello"}},
			}},
		},
	})
	streams.emit(hubclient.SessionEvent{
		Kind:    hubclient.SessionEventBlockDelta,
		EventID: "2:d1",
		Delta: &hubclient.SessionBlockDelta{
			MessageID: "m1", SeqIndex: 0, BlockType: "text", Delta: " world",
		},
	})
	streams.cursor("2:d1")

	waitFor(t, "block applied", func() bool {
		st := a.State()
		return len(st.Session.Blocks) == 1 && st.Session.Blocks[0].Content == "hello world"
	})
	st := a.State()
	if st.Tab != TabSessions || st.Session.Source != SourceLive {
		t.Fatalf("session state = %+v", st.Session)
	}
	if !st.Session.Streaming || st.Session.LastEventID != "2:d1" {
		t.Fatalf("streaming/cursor = %+v", st.Session)
	}
	if st.Session.SessionID != "s1" || st.Session.HeadMessageID != "" {
		t.Fatalf("ids = %+v", st.Session)
	}
}

func TestFollowEndToggle(t *testing.T) {
	streams := &fakeStreams{}
	a := newSessionApp(streams)
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	if !a.State().Session.FollowEnd {
		t.Fatal("follow-end should start on")
	}
	a.SetFollowEnd(false)
	if a.State().Session.FollowEnd {
		t.Fatal("follow-end should pause")
	}
	a.ScrollSessionToEnd()
	if !a.State().Session.FollowEnd {
		t.Fatal("scroll to end should resume follow")
	}
}

func TestSessionDisconnectMarksReconnecting(t *testing.T) {
	streams := &fakeStreams{}
	a := newSessionApp(streams)
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	waitFor(t, "session stream", streams.handlerReady)
	streams.mu.Lock()
	h := streams.handlers
	streams.mu.Unlock()
	if h == nil || h.OnError == nil {
		t.Fatal("handler missing")
	}
	h.OnError(errors.New("connection reset"))
	waitFor(t, "reconnect state", func() bool {
		st := a.State()
		return st.Session.Reconnecting && st.Session.RetryAttempts == 1
	})
}

func TestCheckpointRestoreNeedsDoubleConfirmation(t *testing.T) {
	streams := &fakeStreams{}
	checkpoints := &fakeCheckpoints{req: hubclient.RestoreCheckpointResult{NewHeadMessageID: "m-restored"}}
	a := New(Options{
		Auth:        &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1"}}},
		Board:       &fakeBoard{},
		Approvals:   &fakeApprovals{},
		Streams:     streams,
		Checkpoints: checkpoints,
		Cache:       newFakeCache(),
	})
	a.Start(context.Background())
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.update(func(s *State) { s.Node.FencingToken = 7 })
	a.FocusSession("s1")

	a.RequestRestoreCheckpoint("cp-1")
	if a.State().Session.Restore == nil {
		t.Fatal("restore dialog missing")
	}
	a.ConfirmRestoreCheckpoint()
	if calls, _, _ := checkpoints.snapshot(); calls != 0 {
		t.Fatal("first confirmation must not restore")
	}
	if step := a.State().Session.Restore; step == nil || step.Step != RestoreStepConfirm {
		t.Fatalf("step = %+v", step)
	}
	a.ConfirmRestoreCheckpoint()
	waitFor(t, "restore call", func() bool {
		calls, _, _ := checkpoints.snapshot()
		return calls == 1
	})
	calls, fencing, checkpoint := checkpoints.snapshot()
	if calls != 1 || fencing != 7 || checkpoint != "cp-1" {
		t.Fatalf("restore args calls=%d fencing=%d checkpoint=%q", calls, fencing, checkpoint)
	}
	checkpoints.mu.Lock()
	safety := checkpoints.args.safety
	key := checkpoints.args.key
	checkpoints.mu.Unlock()
	if !safety || key == "" {
		t.Fatalf("safety=%v key=%q", safety, key)
	}
	waitFor(t, "banner", func() bool { return a.State().Banner != "" })
	if a.State().Session.HeadMessageID != "m-restored" {
		t.Fatalf("head = %q", a.State().Session.HeadMessageID)
	}
}

func TestCheckpointRestoreRejectsWhenOffline(t *testing.T) {
	streams := &fakeStreams{}
	checkpoints := &fakeCheckpoints{}
	a := New(Options{
		Auth: &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1"}}}, Board: &fakeBoard{},
		Approvals: &fakeApprovals{}, Streams: streams, Checkpoints: checkpoints, Cache: newFakeCache(),
	})
	a.Start(context.Background())
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	a.update(func(s *State) { s.Offline = true })
	a.RequestRestoreCheckpoint("cp-1")
	if a.State().Session.Restore != nil {
		t.Fatal("offline must not open the restore dialog")
	}
	if a.State().Session.Err == "" {
		t.Fatal("offline restore should explain itself")
	}
}

func TestCheckpointPickerLoadsAndSelects(t *testing.T) {
	created := time.Unix(1700000000, 0).UTC()
	checkpoints := &fakeCheckpoints{list: hubclient.ListCheckpointsResult{
		Checkpoints: []hubclient.Checkpoint{
			{ID: "cp-2", Label: "after fix", WorktreeID: "wt-1", GitBranchName: "feat/x", GitTreeSHA: "tree2", GitHeadSHA: "head2", CreatedAt: created},
			{ID: "cp-1", Label: "auto-safety", IsSafetySnapshot: true, CreatedAt: created.Add(-time.Minute)},
		},
		NextPageToken: "next",
	}}
	nodeRestore := &fakeNodeRestore{}
	streams := &fakeStreams{}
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
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.update(func(s *State) { s.Node.FencingToken = 9 })
	a.FocusSession("s1")

	a.OpenCheckpointPicker()
	if st := a.State().Session.Restore; st == nil || st.Step != RestoreStepPick {
		t.Fatalf("picker dialog = %+v", st)
	}
	waitFor(t, "checkpoint list", func() bool {
		st := a.State()
		return !st.Session.CheckpointsLoading && len(st.Session.Checkpoints) == 2
	})
	waitFor(t, "list call", func() bool {
		calls, _, session := checkpoints.listSnapshot()
		return calls == 1 && session == "s1"
	})
	st := a.State()
	if st.Session.CheckpointSessionID != "s1" || st.Session.CheckpointsLoadedAt.IsZero() {
		t.Fatalf("checkpoint list scoping = %+v", st.Session)
	}
	// Hub order is preserved: newest first.
	if st.Session.Checkpoints[0].ID != "cp-2" || st.Session.Checkpoints[1].ID != "cp-1" {
		t.Fatalf("checkpoint order = %+v", st.Session.Checkpoints)
	}
	if st.Session.Checkpoints[1].Label != "auto-safety" || !st.Session.Checkpoints[1].IsSafetySnapshot {
		t.Fatalf("safety checkpoint metadata = %+v", st.Session.Checkpoints[1])
	}

	// Selecting a listed checkpoint advances to the warning step and keeps the
	// double-confirm + fencing-token contract.
	a.SelectCheckpointForRestore(st.Session.Checkpoints[0])
	st = a.State()
	if st.Session.Restore == nil || st.Session.Restore.Step != RestoreStepWarn ||
		st.Session.Restore.CheckpointID != "cp-2" || st.Session.Restore.FencingToken != 9 {
		t.Fatalf("selected dialog = %+v", st.Session.Restore)
	}
	a.ConfirmRestoreCheckpoint() // warn -> confirm
	a.ConfirmRestoreCheckpoint() // confirm -> execute
	waitFor(t, "restore call", func() bool {
		calls, _, _ := checkpoints.snapshot()
		return calls == 1
	})
	_, fencing, checkpoint := checkpoints.snapshot()
	if fencing != 9 || checkpoint != "cp-2" {
		t.Fatalf("restore args fencing=%d checkpoint=%q", fencing, checkpoint)
	}
}

func TestCheckpointPickerManualIDFallback(t *testing.T) {
	checkpoints := &fakeCheckpoints{listErr: errors.New("hub down")}
	streams := &fakeStreams{}
	a := New(Options{
		Auth: &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1"}}}, Board: &fakeBoard{},
		Approvals: &fakeApprovals{}, Streams: streams, Checkpoints: checkpoints, Cache: newFakeCache(),
	})
	a.Start(context.Background())
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	a.OpenCheckpointPicker()
	waitFor(t, "list error", func() bool { return a.State().Session.CheckpointsErr != "" })

	// The picker stays open with an empty list; a typed id still opens the
	// destructive confirmation.
	a.RequestRestoreCheckpoint("manual-cp")
	st := a.State()
	if st.Session.Restore == nil || st.Session.Restore.Step != RestoreStepWarn {
		t.Fatalf("manual restore dialog = %+v", st.Session.Restore)
	}
	if st.Session.Restore.CheckpointID != "manual-cp" {
		t.Fatalf("manual id = %q", st.Session.Restore.CheckpointID)
	}
}

func restoreListFixture() hubclient.ListCheckpointsResult {
	return hubclient.ListCheckpointsResult{Checkpoints: []hubclient.Checkpoint{{
		ID: "cp-1", Label: "before edit", WorktreeID: "wt-1",
		GitTreeSHA: "target-tree", GitHeadSHA: "target-head",
		GitBranchName: "main", GitHeadDetached: false, MessageID: "m1",
	}}}
}

func newRestoreTestApp(t *testing.T, checkpoints *fakeCheckpoints, nodeRestore *fakeNodeRestore) *App {
	t.Helper()
	a := New(Options{
		Auth:        &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1"}}},
		Board:       &fakeBoard{},
		Approvals:   &fakeApprovals{},
		Streams:     &fakeStreams{},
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

func TestSessionStateFromPreservesBudgetFields(t *testing.T) {
	model := sessions.State{
		SessionID:         "s1",
		Status:            sessions.MessageStreaming,
		MaxBudgetUSD:      "5.00",
		SpentUSD:          "1.25",
		ReservedBudgetUSD: "0.75",
	}
	st := sessionStateFrom(model, SessionState{FollowEnd: true})
	if st.MaxBudgetUSD != "5.00" {
		t.Fatalf("MaxBudgetUSD = %q, want 5.00", st.MaxBudgetUSD)
	}
	if st.SpentUSD != "1.25" {
		t.Fatalf("SpentUSD = %q, want 1.25", st.SpentUSD)
	}
	if st.ReservedBudgetUSD != "0.75" {
		t.Fatalf("ReservedBudgetUSD = %q, want 0.75", st.ReservedBudgetUSD)
	}
}

func TestCreateCheckpointUsesHeadAndWorktree(t *testing.T) {
	checkpoints := &fakeCheckpoints{create: hubclient.Checkpoint{
		ID: "cp-new", SessionID: "s1", MessageID: "m-head", WorktreeID: "wt-1", Label: "before refactor",
	}}
	streams := &fakeStreams{}
	a := New(Options{
		Auth:        &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1"}}},
		Board:       &fakeBoard{},
		Approvals:   &fakeApprovals{},
		Streams:     streams,
		Checkpoints: checkpoints,
		Cache:       newFakeCache(),
		Now:         func() time.Time { return time.Unix(1000, 0) },
		Logger:      slog.New(slog.DiscardHandler),
	})
	a.Start(context.Background())
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	a.update(func(s *State) {
		s.Session.HeadMessageID = "m-head"
		s.Session.WorktreeID = "wt-1"
	})

	a.CreateCheckpoint("before refactor")
	waitFor(t, "create checkpoint rpc", func() bool {
		calls, _, _, _, _ := checkpoints.createSnapshot()
		return calls == 1
	})
	calls, workspace, session, message, worktree := checkpoints.createSnapshot()
	if calls != 1 || workspace != "ws-1" || session != "s1" || message != "m-head" || worktree != "wt-1" {
		t.Fatalf("create args = %d/%q/%q/%q/%q", calls, workspace, session, message, worktree)
	}
	checkpoints.mu.Lock()
	label := checkpoints.createArgs.label
	key := checkpoints.createArgs.key
	checkpoints.mu.Unlock()
	if label != "before refactor" || key == "" {
		t.Fatalf("label=%q key=%q", label, key)
	}
	waitFor(t, "banner", func() bool { return strings.Contains(a.State().Banner, "before refactor") })
	waitFor(t, "checkpoint list", func() bool {
		for _, ref := range a.State().Session.Checkpoints {
			if ref.ID == "cp-new" && ref.Label == "before refactor" {
				return true
			}
		}
		return false
	})
	if a.State().Session.CheckpointCreating {
		t.Fatal("checkpoint creation should have finished")
	}
}

func TestCreateCheckpointRejectsMissingHeadOrOffline(t *testing.T) {
	checkpoints := &fakeCheckpoints{}
	a := New(Options{
		Auth: &fakeAuth{workspaces: []hubclient.Workspace{{ID: "ws-1"}}}, Board: &fakeBoard{},
		Approvals: &fakeApprovals{}, Streams: &fakeStreams{}, Checkpoints: checkpoints, Cache: newFakeCache(),
	})
	a.Start(context.Background())
	defer a.Stop()
	if err := a.Login(context.Background(), "a", "b"); err != nil {
		t.Fatal(err)
	}
	a.FocusSession("s1")
	a.CreateCheckpoint("no head")
	if calls, _, _, _, _ := checkpoints.createSnapshot(); calls != 0 {
		t.Fatal("missing head must not create a checkpoint")
	}
	if a.State().Session.Err == "" {
		t.Fatal("missing head should explain itself")
	}

	a.update(func(s *State) {
		s.Session.HeadMessageID = "m-head"
		s.Offline = true
	})
	a.CreateCheckpoint("offline")
	if calls, _, _, _, _ := checkpoints.createSnapshot(); calls != 0 {
		t.Fatal("offline must not create a checkpoint")
	}
}
