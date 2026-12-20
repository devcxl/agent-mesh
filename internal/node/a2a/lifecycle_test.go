package a2a

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	a2av1 "github.com/devcxl/agent-mesh/gen/proto/a2a/v1"
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
)

func testServerAndURL(t *testing.T, key []byte, runner sandbox.Runner, opts ...ServerOption) (*Server, *httptest.Server) {
	t.Helper()
	verifier, err := NewHMACVerifier(key)
	if err != nil {
		t.Fatal(err)
	}
	allOpts := []ServerOption{
		WithServerRoot(t.TempDir()),
		WithServerRunner(runner),
	}
	allOpts = append(allOpts, opts...)
	srv, err := NewServer(verifier, allOpts...)
	if err != nil {
		t.Fatal(err)
	}
	path, handler := srv.Handler()
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return srv, ts
}

func clientForDelegation(t *testing.T, ts *httptest.Server, key []byte, delegationID, workspaceID string, exp time.Time) *Client {
	t.Helper()
	ticket := signTicket(t, key, delegationID, workspaceID, exp)
	client, err := NewClient(ts.Client(), ts.URL, ticket)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

type blockingRunner struct {
	mu      sync.Mutex
	runs    int
	started chan struct{}
}

func (r *blockingRunner) Run(ctx context.Context, _ sandbox.Config, _ sandbox.CommandSpec) (*sandbox.Result, error) {
	r.mu.Lock()
	r.runs++
	r.mu.Unlock()
	select {
	case r.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return &sandbox.Result{Killed: true}, ctx.Err()
}

func (r *blockingRunner) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.runs
}

func TestConcurrentSubmitTaskRunsOnce(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	bare := makeBareRepo(t)
	runner := &blockingRunner{started: make(chan struct{}, 16)}
	srv, ts := testServerAndURL(t, key, runner)

	delegationID, workspaceID := uuid.NewString(), uuid.NewString()
	client := clientForDelegation(t, ts, key, delegationID, workspaceID, time.Now().Add(5*time.Minute))
	payload := fmt.Sprintf(`{"repo_url":%q,"base_ref":"main","command":["sleep","30"]}`, bare)

	const callers = 8
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.SubmitTask(context.Background(), &a2av1.SubmitTaskRequest{
				DelegationId:     delegationID,
				WorkspaceId:      workspaceID,
				InputPayloadJson: payload,
			})
			if err == nil && !resp.GetAccepted() {
				err = errors.New("submission was not accepted")
			}
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent SubmitTask: %v", err)
		}
	}

	select {
	case <-runner.started:
	case <-time.After(5 * time.Second):
		t.Fatal("task did not start")
	}
	if got := runner.count(); got != 1 {
		t.Fatalf("runner executed %d times, want 1", got)
	}
	srv.mu.Lock()
	taskCount := len(srv.tasks)
	task := srv.tasks[delegationID]
	srv.mu.Unlock()
	if taskCount != 1 || task == nil {
		t.Fatalf("tasks registered = %d, want 1", taskCount)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

func TestSubmitTaskRetryAfterWorktreeFailure(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	validRepo := makeBareRepo(t)
	srv, ts := testServerAndURL(t, key, localTestRunner{})

	delegationID, workspaceID := uuid.NewString(), uuid.NewString()
	client := clientForDelegation(t, ts, key, delegationID, workspaceID, time.Now().Add(5*time.Minute))

	badPayload := fmt.Sprintf(`{"repo_url":%q,"base_ref":"main","command":["sh","-c","true"]}`, filepath.Join(t.TempDir(), "missing.git"))
	if _, err := client.SubmitTask(context.Background(), &a2av1.SubmitTaskRequest{
		DelegationId:     delegationID,
		WorkspaceId:      workspaceID,
		InputPayloadJson: badPayload,
	}); err == nil {
		t.Fatal("expected invalid repo to fail")
	}
	srv.mu.Lock()
	_, leaked := srv.tasks[delegationID]
	srv.mu.Unlock()
	if leaked {
		t.Fatal("failed submission left a task reservation behind")
	}

	goodPayload := fmt.Sprintf(`{"repo_url":%q,"base_ref":"main","command":["sh","-c","true"]}`, validRepo)
	if _, err := client.SubmitTask(context.Background(), &a2av1.SubmitTaskRequest{
		DelegationId:     delegationID,
		WorkspaceId:      workspaceID,
		InputPayloadJson: goodPayload,
	}); err != nil {
		t.Fatalf("retry after failure: %v", err)
	}
	srv.mu.Lock()
	task := srv.tasks[delegationID]
	srv.mu.Unlock()
	if task == nil {
		t.Fatal("retry did not register the task")
	}
	select {
	case <-task.done:
	case <-time.After(5 * time.Second):
		t.Fatal("retried task did not finish")
	}
}

func TestHeartbeatErrorCancelsTaskAndRecordsFailure(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	var calls atomic.Int32
	_, ts := testServerAndURL(t, key, localTestRunner{},
		WithServerHeartbeatInterval(10*time.Millisecond),
		WithServerHeartbeatFunc(func(context.Context, uuid.UUID, string, string, string, int32) error {
			calls.Add(1)
			return errors.New("lease lost")
		}),
	)

	delegationID, workspaceID := uuid.NewString(), uuid.NewString()
	client := clientForDelegation(t, ts, key, delegationID, workspaceID, time.Now().Add(5*time.Minute))
	payload := `{"command":["sh","-c","sleep 30"]}`
	if _, err := client.SubmitTask(context.Background(), &a2av1.SubmitTaskRequest{
		DelegationId:     delegationID,
		WorkspaceId:      workspaceID,
		InputPayloadJson: payload,
	}); err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}

	deadline := time.Now().Add(5 * time.Second)
	var resp *a2av1.FetchReturnArtifactResponse
	var err error
	for time.Now().Before(deadline) {
		resp, err = client.FetchReturnArtifact(context.Background(), &a2av1.FetchReturnArtifactRequest{
			DelegationId: delegationID,
			WorkspaceId:  workspaceID,
		})
		if err == nil && resp.GetReady() {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if resp == nil || !resp.GetReady() {
		t.Fatalf("task did not finish after heartbeat error: resp=%+v err=%v", resp, err)
	}
	if resp.GetStatus() != a2av1.DelegationStatus_DELEGATION_STATUS_FAILED {
		t.Fatalf("status = %v, want FAILED", resp.GetStatus())
	}
	if !strings.Contains(resp.GetReason(), "lease lost") {
		t.Fatalf("reason = %q, want heartbeat error", resp.GetReason())
	}
	after := calls.Load()
	time.Sleep(50 * time.Millisecond)
	if calls.Load() != after {
		t.Fatal("heartbeat loop kept running after task finished")
	}
}

type exitSignalingRunner struct {
	inner  localTestRunner
	exited chan struct{}
	once   sync.Once
}

func (r *exitSignalingRunner) Run(ctx context.Context, cfg sandbox.Config, spec sandbox.CommandSpec) (*sandbox.Result, error) {
	res, err := r.inner.Run(ctx, cfg, spec)
	r.once.Do(func() { close(r.exited) })
	return res, err
}

func TestHeartbeatGoroutineJoinedBeforeTaskDone(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	runner := &exitSignalingRunner{inner: localTestRunner{}, exited: make(chan struct{})}
	srv, ts := testServerAndURL(t, key, runner,
		WithServerHeartbeatInterval(5*time.Millisecond),
		WithServerHeartbeatFunc(func(context.Context, uuid.UUID, string, string, string, int32) error {
			once.Do(func() { close(entered) })
			<-release
			return nil
		}),
	)

	delegationID, workspaceID := uuid.NewString(), uuid.NewString()
	client := clientForDelegation(t, ts, key, delegationID, workspaceID, time.Now().Add(5*time.Minute))
	payload := `{"command":["sh","-c","sleep 30"]}`
	if _, err := client.SubmitTask(context.Background(), &a2av1.SubmitTaskRequest{
		DelegationId:     delegationID,
		WorkspaceId:      workspaceID,
		InputPayloadJson: payload,
	}); err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("heartbeat was never invoked")
	}
	srv.mu.Lock()
	task := srv.tasks[delegationID]
	srv.mu.Unlock()
	if task == nil {
		t.Fatal("task not registered")
	}
	task.mu.Lock()
	task.cancelled = true
	task.mu.Unlock()
	task.cancel()
	select {
	case <-runner.exited:
	case <-time.After(5 * time.Second):
		t.Fatal("runner did not exit after cancellation")
	}

	select {
	case <-task.done:
		t.Fatal("task.done closed while heartbeat goroutine was still blocked")
	case <-time.After(150 * time.Millisecond):
	}

	close(release)
	select {
	case <-task.done:
	case <-time.After(5 * time.Second):
		t.Fatal("task.done did not close after heartbeat goroutine exited")
	}
}

func TestFetchReturnArtifactReadyImpliesArtifactCollected(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	bare := makeBareRepo(t)
	_, ts := testServerAndURL(t, key, localTestRunner{})

	delegationID, workspaceID := uuid.NewString(), uuid.NewString()
	client := clientForDelegation(t, ts, key, delegationID, workspaceID, time.Now().Add(5*time.Minute))
	payload := fmt.Sprintf(`{"repo_url":%q,"base_ref":"main","command":["sh","-c","echo two > tracked.txt"]}`, bare)
	if _, err := client.SubmitTask(context.Background(), &a2av1.SubmitTaskRequest{
		DelegationId:     delegationID,
		WorkspaceId:      workspaceID,
		InputPayloadJson: payload,
	}); err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}

	deadline := time.Now().Add(10 * time.Second)
	var resp *a2av1.FetchReturnArtifactResponse
	var err error
	for time.Now().Before(deadline) {
		resp, err = client.FetchReturnArtifact(context.Background(), &a2av1.FetchReturnArtifactRequest{
			DelegationId: delegationID,
			WorkspaceId:  workspaceID,
		})
		if err == nil && resp.GetReady() {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if resp == nil || !resp.GetReady() {
		t.Fatalf("task did not become ready: resp=%+v err=%v", resp, err)
	}
	if resp.GetReturnArtifact() == nil {
		t.Fatal("Ready=true returned before return artifact was collected")
	}
	if resp.GetStatus() != a2av1.DelegationStatus_DELEGATION_STATUS_COMPLETED {
		t.Fatalf("status = %v, want COMPLETED", resp.GetStatus())
	}
}

func TestCollectReturnArtifactHasTimeout(t *testing.T) {
	binDir := t.TempDir()
	fakeGit := filepath.Join(binDir, "git")
	if err := os.WriteFile(fakeGit, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	oldTimeout := collectReturnArtifactTimeout
	collectReturnArtifactTimeout = 100 * time.Millisecond
	t.Cleanup(func() { collectReturnArtifactTimeout = oldTimeout })

	srv, err := NewServer(&stubVerifier{}, WithServerRoot(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	task := &runningTask{
		delegationID: uuid.New(),
		worktree:     &Worktree{Dir: t.TempDir()},
	}
	start := time.Now()
	srv.collectReturnArtifact(task, taskSpec{})
	elapsed := time.Since(start)
	if elapsed > 3*time.Second {
		t.Fatalf("collectReturnArtifact took %v without honoring timeout", elapsed)
	}
	task.mu.Lock()
	artifact := task.returnArtifact
	task.mu.Unlock()
	if artifact != nil {
		t.Fatalf("unexpected artifact from hanging git: %+v", artifact)
	}
}

type stubVerifier struct{}

func (*stubVerifier) Verify(string) (*TicketClaims, error) {
	return nil, errors.New("not implemented")
}

func TestGarbageCollectPreservesRunningTaskWorktree(t *testing.T) {
	key := []byte("0123456789abcdef0123456789abcdef")
	srv, ts := testServerAndURL(t, key, localTestRunner{},
		WithServerGCTTL(10*time.Millisecond),
	)

	delegationID, workspaceID := uuid.NewString(), uuid.NewString()
	client := clientForDelegation(t, ts, key, delegationID, workspaceID, time.Now().Add(5*time.Minute))
	if _, err := client.SubmitTask(context.Background(), &a2av1.SubmitTaskRequest{
		DelegationId:     delegationID,
		WorkspaceId:      workspaceID,
		InputPayloadJson: `{"command":["sh","-c","sleep 30"]}`,
	}); err != nil {
		t.Fatalf("SubmitTask: %v", err)
	}

	srv.mu.Lock()
	task := srv.tasks[delegationID]
	srv.mu.Unlock()
	if task == nil {
		t.Fatal("task not registered")
	}
	task.mu.Lock()
	worktreeDir := task.worktree.Dir
	task.mu.Unlock()

	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(worktreeDir, old, old); err != nil {
		t.Fatalf("backdate running worktree: %v", err)
	}
	orphanDir := filepath.Join(srv.root, "worktrees", "orphan-old")
	if err := os.MkdirAll(orphanDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(orphanDir, old, old); err != nil {
		t.Fatal(err)
	}

	if removed := srv.GarbageCollect(context.Background()); removed == 0 {
		t.Fatal("expected GC to remove the orphan worktree")
	}
	if _, err := os.Stat(worktreeDir); err != nil {
		t.Fatalf("running task worktree was removed by GC: %v", err)
	}
	if _, err := os.Stat(orphanDir); !os.IsNotExist(err) {
		t.Fatalf("orphan worktree still present: %v", err)
	}
	srv.mu.Lock()
	_, stillTracked := srv.tasks[delegationID]
	srv.mu.Unlock()
	if !stillTracked {
		t.Fatal("GC removed a running task from the task map")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
}
