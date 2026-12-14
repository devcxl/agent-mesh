package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	hubv1connect "github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/node/lease"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

func TestLeaseAwareSingleResolverTracksReleaseReacquireAndSession(t *testing.T) {
	const (
		worktree = "11111111-1111-4111-8111-111111111111"
		session  = "22222222-2222-4222-8222-222222222222"
	)
	dir := mustTrustedTestRepo(t)
	tracker := newLeaseStateTracker()
	resolver := newLeaseAwareSingleResolver(worktree, dir, session, tracker)
	now := time.Now().UTC()
	tracker.Update(lease.Snapshot{
		WorktreeID: worktree, SessionID: session, Held: true, FencingToken: 7,
		LeaseExpiresAt: now.Add(time.Minute),
	})
	if got, err := resolver.ResolveRestoreTarget(worktree, session, 7); err != nil || got != dir {
		t.Fatalf("live resolve = %q err=%v, want %q", got, err, dir)
	}
	if _, err := resolver.ResolveRestoreTarget(worktree, "another-session", 7); !errors.Is(err, worktreerestore.ErrWrongWorktree) {
		t.Fatalf("wrong session error = %v, want ErrWrongWorktree", err)
	}

	// Approval pause releases the lease: the old token is no longer accepted.
	tracker.Update(lease.Snapshot{
		WorktreeID: worktree, SessionID: session, Held: false, FencingToken: 7,
	})
	if _, err := resolver.ResolveRestoreTarget(worktree, session, 7); !errors.Is(err, worktreerestore.ErrFencingExpired) {
		t.Fatalf("released token error = %v, want ErrFencingExpired", err)
	}
	if got, err := resolver.ResolveRestoreTarget(worktree, session, 0); err != nil || got != dir {
		t.Fatalf("idle resolve after pause = %q err=%v, want %q", got, err, dir)
	}

	// Reacquire advances to epoch 8; the stale 7 is rejected and 8 accepted.
	tracker.Update(lease.Snapshot{
		WorktreeID: worktree, SessionID: session, Held: true, FencingToken: 8,
		LeaseExpiresAt: now.Add(time.Minute),
	})
	if _, err := resolver.ResolveRestoreTarget(worktree, session, 7); !errors.Is(err, worktreerestore.ErrStaleFencing) {
		t.Fatalf("stale token error = %v, want ErrStaleFencing", err)
	}
	if got, err := resolver.ResolveRestoreTarget(worktree, session, 8); err != nil || got != dir {
		t.Fatalf("reacquired resolve = %q err=%v, want %q", got, err, dir)
	}
	if _, err := resolver.ResolveRestoreTarget(worktree, "another-session", 8); !errors.Is(err, worktreerestore.ErrWrongWorktree) {
		t.Fatalf("reacquired wrong session error = %v, want ErrWrongWorktree", err)
	}
	// Expired live snapshot is rejected even before a renew observes the loss.
	tracker.Update(lease.Snapshot{
		WorktreeID: worktree, SessionID: session, Held: true, FencingToken: 9,
		LeaseExpiresAt: now.Add(-time.Second),
	})
	if _, err := resolver.ResolveRestoreTarget(worktree, session, 9); !errors.Is(err, worktreerestore.ErrFencingExpired) {
		t.Fatalf("expired live snapshot error = %v, want ErrFencingExpired", err)
	}
}

func TestLeaseAwareDaemonResolverTracksLiveTokenAndSession(t *testing.T) {
	const (
		worktree = "11111111-1111-4111-8111-111111111111"
		session  = "22222222-2222-4222-8222-222222222222"
	)
	registry, err := newDaemonWorktreeRegistry(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repoDir := mustTrustedTestRepo(t)
	now := time.Now().UTC()
	if err := registry.AcquireLease(context.Background(), worktree, session, repoDir, 11, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	tracker := newLeaseStateTracker()
	resolver := newDaemonLeaseResolver(registry, tracker)
	tracker.Update(lease.Snapshot{
		WorktreeID: worktree, SessionID: session, Held: true, FencingToken: 11,
		LeaseExpiresAt: now.Add(time.Minute),
	})
	if got, err := resolver.ResolveRestoreTarget(worktree, session, 11); err != nil || got != repoDir {
		t.Fatalf("live daemon resolve = %q err=%v", got, err)
	}
	if _, err := resolver.ResolveRestoreTarget(worktree, "other", 11); !errors.Is(err, worktreerestore.ErrWrongWorktree) {
		t.Fatalf("daemon wrong session error = %v, want ErrWrongWorktree", err)
	}
	tracker.Update(lease.Snapshot{
		WorktreeID: worktree, SessionID: session, Held: true, FencingToken: 12,
		LeaseExpiresAt: now.Add(time.Minute),
	})
	if _, err := resolver.ResolveRestoreTarget(worktree, session, 11); !errors.Is(err, worktreerestore.ErrStaleFencing) {
		t.Fatalf("daemon stale token error = %v, want ErrStaleFencing", err)
	}
	if got, err := resolver.ResolveRestoreTarget(worktree, session, 12); err != nil || got != repoDir {
		t.Fatalf("daemon reacquired resolve = %q err=%v", got, err)
	}
}

func TestDaemonWorkerPropagatesApprovalLeaseChangesToRestoreRegistry(t *testing.T) {
	stateDir := t.TempDir()
	registry, err := newDaemonWorktreeRegistry(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	tracker := newLeaseStateTracker()
	h := newWorkerHarness(t)
	h.worker.worktrees = registry
	h.worker.leaseStates = tracker
	work := queuedWork()
	work.WorktreePath = mustTrustedTestRepo(t)

	started := make(chan struct{})
	release := make(chan struct{})
	h.engine.runFn = func(ctx context.Context) (*runtime.TurnResult, error) {
		close(started)
		<-release
		return &runtime.TurnResult{MessageID: uuid.New(), State: runtime.StateDone}, nil
	}
	done := make(chan struct{})
	go func() {
		h.runWork(work)
		close(done)
	}()
	<-started

	h.mu.Lock()
	cfg := h.guardConfigs[len(h.guardConfigs)-1]
	h.mu.Unlock()
	if cfg.OnLeaseChange == nil {
		t.Fatal("daemon worker did not wire OnLeaseChange")
	}
	now := time.Now().UTC()
	// Simulate runtime releasing the lease during an approval pause, then
	// reacquiring a new epoch.
	cfg.OnLeaseChange(lease.Snapshot{
		WorktreeID: work.WorktreeID, SessionID: work.SessionID, Held: false, FencingToken: 7,
	})
	resolver := newDaemonLeaseResolver(registry, tracker)
	if _, err := resolver.ResolveRestoreTarget(work.WorktreeID, work.SessionID, 7); !errors.Is(err, worktreerestore.ErrFencingExpired) {
		t.Fatalf("registry accepted stale token during pause: %v", err)
	}
	cfg.OnLeaseChange(lease.Snapshot{
		WorktreeID: work.WorktreeID, SessionID: work.SessionID, Held: true, FencingToken: 9,
		LeaseExpiresAt: now.Add(time.Minute),
	})
	snap, ok := tracker.Snapshot(work.WorktreeID)
	if !ok || !snap.Held || snap.FencingToken != 9 || snap.SessionID != work.SessionID {
		t.Fatalf("tracker snapshot = %+v ok=%v", snap, ok)
	}
	// The old resolver must not keep accepting the pre-pause token.
	if _, err := resolver.ResolveRestoreTarget(work.WorktreeID, work.SessionID, 7); !errors.Is(err, worktreerestore.ErrStaleFencing) {
		t.Fatalf("registry stale token after reacquire error = %v, want ErrStaleFencing", err)
	}
	if path, err := resolver.ResolveRestoreTarget(work.WorktreeID, work.SessionID, 9); err != nil || path != work.WorktreePath {
		t.Fatalf("registry reacquired resolve = %q err=%v", path, err)
	}
	close(release)
	<-done
}

func TestDaemonDiscoveryPassesActiveSessionExclusionAndRunsOtherWork(t *testing.T) {
	s1 := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	s2 := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	release1 := make(chan struct{})
	started1 := make(chan struct{})
	var secondRan atomic.Int32
	var mu sync.Mutex
	var exclusionSnapshots [][]string
	calls := 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	doneSecond := make(chan struct{})
	discovery := funcDiscovery(func(_ context.Context, _, _ int32, exclude, _ []string) ([]sessionWork, error) {
		mu.Lock()
		calls++
		call := calls
		exclusionSnapshots = append(exclusionSnapshots, append([]string(nil), exclude...))
		mu.Unlock()
		switch call {
		case 1:
			return []sessionWork{testWorker(s1)}, nil
		case 2:
			// A real Hub excludes s1; if the exclusion were not passed this
			// fake would return s1 again and starve s2 forever.
			for _, id := range exclude {
				if id == s1 {
					return []sessionWork{testWorker(s2)}, nil
				}
			}
			return []sessionWork{testWorker(s1)}, nil
		default:
			<-ctx.Done()
			return nil, ctx.Err()
		}
	})
	exec := funcExecutor(func(_ context.Context, work sessionWork) {
		if work.SessionID == s1 {
			close(started1)
			<-release1
			return
		}
		secondRan.Add(1)
		close(doneSecond)
	})
	d, status := testDaemon(daemonConfig{Discovery: discovery, Worker: exec, MaxSessions: 2})
	runDone := make(chan error, 1)
	go func() { runDone <- d.Run(ctx) }()
	<-started1
	select {
	case <-doneSecond:
	case <-time.After(5 * time.Second):
		t.Fatal("second session was starved while first waiter was live")
	}
	mu.Lock()
	if len(exclusionSnapshots) < 2 {
		mu.Unlock()
		t.Fatalf("discovery calls = %d, want at least 2", len(exclusionSnapshots))
	}
	secondExclude := exclusionSnapshots[1]
	mu.Unlock()
	found := false
	for _, id := range secondExclude {
		if id == s1 {
			found = true
		}
	}
	if !found {
		t.Fatalf("second WaitForWork exclude list = %v, want active session %s", secondExclude, s1)
	}
	if secondRan.Load() != 1 {
		t.Fatalf("second session runs = %d, want 1", secondRan.Load())
	}
	close(release1)
	cancel()
	select {
	case <-runDone:
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not stop")
	}
	if status.Snapshot().State != "stopped" {
		t.Fatalf("daemon final state = %q, want stopped", status.Snapshot().State)
	}
}

type listApprovalHandler struct {
	hubv1connect.UnimplementedApprovalServiceHandler
	calls atomic.Int32
	err   error
}

func (h *listApprovalHandler) ListSessionApprovals(context.Context, *connect.Request[hubv1.ListSessionApprovalsRequest]) (*connect.Response[hubv1.ListSessionApprovalsResponse], error) {
	h.calls.Add(1)
	if h.err != nil {
		return nil, h.err
	}
	return connect.NewResponse(&hubv1.ListSessionApprovalsResponse{}), nil
}

type staticHistory struct {
	snap *runtime.SessionSnapshot
}

func (s staticHistory) Snapshot(context.Context) (*runtime.SessionSnapshot, error) {
	return s.snap, nil
}

func TestApprovalResumeEpochSkipsOrdinaryTurnAndFailsClosedOnUnimplementedDanglingHead(t *testing.T) {
	userID := uuid.New()
	handler := &listApprovalHandler{err: connect.NewError(connect.CodeUnimplemented, errors.New("old hub"))}
	client := startApprovalClient(t, handler)
	adapter := newApprovalAdapter(client, "ws", "sess")
	ordinary := staticHistory{snap: &runtime.SessionSnapshot{
		HeadMessageID: userID,
		Messages: []runtime.HistoryMessage{{
			ID: userID, Role: runtime.RoleUser, Status: runtime.MessageStatusCompleted,
			Blocks: []runtime.Block{{Type: protocol.BlockTypeText, Content: "hello"}},
		}},
	}}
	epoch, err := approvalResumeEpoch(context.Background(), ordinary, adapter)
	if err != nil || epoch != 0 {
		t.Fatalf("ordinary turn approvalResumeEpoch = (%d, %v), want (0,nil)", epoch, err)
	}
	if handler.calls.Load() != 0 {
		t.Fatalf("ordinary turn called ListSessionApprovals %d times, want 0", handler.calls.Load())
	}

	assistantID := uuid.New()
	dangling := staticHistory{snap: &runtime.SessionSnapshot{
		HeadMessageID: assistantID,
		Messages: []runtime.HistoryMessage{{
			ID: assistantID, Role: runtime.RoleAssistant, Status: runtime.MessageStatusCompleted,
			Blocks: []runtime.Block{{
				Type: protocol.BlockTypeToolUse, BlockID: "block-1", ToolCallID: "call_1",
				ToolName: "write_file", ArgumentsJSON: `{"path":"x"}`,
			}},
		}},
	}}
	_, err = approvalResumeEpoch(context.Background(), dangling, adapter)
	if err == nil || !strings.Contains(err.Error(), "ListSessionApprovals unimplemented") {
		t.Fatalf("dangling head Unimplemented error = %v, want fail-closed", err)
	}
	if handler.calls.Load() != 1 {
		t.Fatalf("dangling head calls = %d, want 1", handler.calls.Load())
	}
}

type unknownKindHubHandler struct {
	hubv1connect.UnimplementedHubControlServiceHandler
}

func (h *unknownKindHubHandler) WaitForWork(context.Context, *connect.Request[hubv1.WaitForWorkRequest]) (*connect.Response[hubv1.WaitForWorkResponse], error) {
	return connect.NewResponse(&hubv1.WaitForWorkResponse{Work: []*hubv1.SessionWork{{
		SessionId: "11111111-1111-4111-8111-111111111111",
		Kind:      hubv1.WorkKind(99), // future/unknown kind from a newer Hub
	}}}), nil
}

func TestHubWorkDiscoverySkipsUnknownWorkKindSafely(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle(hubv1connect.NewHubControlServiceHandler(&unknownKindHubHandler{}))
	ts := httptest.NewServer(mux)
	defer ts.Close()
	discovery := &hubWorkDiscovery{client: hubv1connect.NewHubControlServiceClient(ts.Client(), ts.URL)}
	work, err := discovery.WaitForWork(context.Background(), 1, 1, nil, nil)
	if err != nil {
		t.Fatalf("WaitForWork unknown kind error: %v", err)
	}
	if len(work) != 0 {
		t.Fatalf("unknown work kind was not skipped: %+v", work)
	}
}
