//go:build (linux || darwin) && agentmesh_restore_dev

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devcxl/agent-mesh/internal/node/lease"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

func hardeningLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

type hardeningFakeLeaseHub struct {
	mu       sync.Mutex
	token    int64
	expires  time.Time
	acquires int
	releases int
}

func (h *hardeningFakeLeaseHub) AcquireWorktreeLease(_ context.Context, _ lease.AcquireRequest) (lease.AcquireResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.acquires++
	h.token++
	exp := h.expires
	if exp.IsZero() {
		exp = time.Now().Add(time.Minute)
	}
	return lease.AcquireResult{Acquired: true, FencingToken: h.token, LeaseExpiresAt: exp, ExecutionDeadlineAt: exp}, nil
}

func (h *hardeningFakeLeaseHub) RenewWorktreeLease(_ context.Context, req lease.RenewRequest) (lease.RenewResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	exp := h.expires
	if exp.IsZero() {
		exp = time.Now().Add(time.Minute)
	}
	return lease.RenewResult{Renewed: true, FencingToken: req.FencingToken, LeaseExpiresAt: exp, ExecutionDeadlineAt: exp}, nil
}

func (h *hardeningFakeLeaseHub) ReleaseWorktreeLease(_ context.Context, req lease.ReleaseRequest) (lease.ReleaseResult, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.releases++
	return lease.ReleaseResult{Released: true}, nil
}

func startRestoreServiceCustom(t *testing.T, status *statusStore, store *worktreerestore.Store, cfg worktreeRestoreConfig, token, socket string) *restoreTestService {
	t.Helper()
	if socket == "" {
		socket = filepath.Join(t.TempDir(), "node.sock")
	}
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	cfg.Store = store
	if cfg.Logger == nil {
		cfg.Logger = hardeningLogger()
	}
	rs := newWorktreeRestoreService(cfg)
	svc := newLocalService(ln, token, status)
	svc.SetRestoreService(rs)
	svc.Start()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	client := &http.Client{Transport: transport, Timeout: 15 * time.Second}
	out := &restoreTestService{socket: socket, url: "http://agent-node", client: client, token: token, svc: svc, status: status, store: store}
	t.Cleanup(func() { _ = svc.Close() })
	return out
}

func (s *restoreTestService) rawRequest(t *testing.T, method, path, token, body string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, s.url+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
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

func TestRestoreServiceCrashRecoveryAtStages(t *testing.T) {
	for _, step := range []string{"after_read_tree", "after_ref_update", "after_head_switch"} {
		t.Run(step, func(t *testing.T) {
			repo := newRestoreRepo(t)
			stateDir := filepath.Join(t.TempDir(), "restore-state")
			store, err := worktreerestore.OpenStore(stateDir)
			if err != nil {
				t.Fatal(err)
			}
			status := newRestoreStatusStore("wt-1", 0)
			resolver := mustSingleResolver(t, "wt-1", repo.dir, status)
			svc := worktreerestore.NewService(worktreerestore.Config{
				Store: store, Resolver: resolver, Logger: hardeningLogger(),
				Fault: func(_ string, got string) error {
					if got == step {
						panic("simulated process death at " + step)
					}
					return nil
				},
			})
			req := restoreReq(repo, "crash-"+step, 0)
			func() {
				defer func() {
					if r := recover(); r == nil {
						t.Fatalf("restore did not crash at %s", step)
					}
				}()
				_, _, _ = svc.Restore(context.Background(), req)
			}()
			rec, err := store.Get(req.IdempotencyKey)
			if err != nil {
				t.Fatalf("intermediate record missing: %v", err)
			}
			if rec.Result.Stage == worktreerestore.StageAwaitingHub || rec.Result.Stage == worktreerestore.StageDone {
				t.Fatalf("record already complete after crash: %+v", rec.Result)
			}

			// Simulate a fresh process reopening the store and reconciling.
			restartedStore, err := worktreerestore.OpenStore(stateDir)
			if err != nil {
				t.Fatal(err)
			}
			restartedStatus := newRestoreStatusStore("wt-1", 0)
			restarted := worktreerestore.NewService(worktreerestore.Config{
				Store: restartedStore, Resolver: mustSingleResolver(t, "wt-1", repo.dir, restartedStatus), Logger: hardeningLogger(),
			})
			if err := restarted.ReconcileInterrupted(context.Background()); err != nil {
				t.Fatalf("ReconcileInterrupted: %v", err)
			}
			rec2, err := restartedStore.Get(req.IdempotencyKey)
			if err != nil {
				t.Fatal(err)
			}
			if !rec2.Result.RolledBack || rec2.Result.DiskRestored || rec2.Result.HubPending ||
				rec2.Result.Stage != worktreerestore.StageFailed {
				t.Fatalf("reconciled record = %+v", rec2.Result)
			}
			if rec2.Recovery != nil {
				t.Fatalf("reconciled record kept recovery state: %+v", rec2.Recovery)
			}
			assertRepoAtPreRestore(t, repo)

			// The same key can be retried from a clean rolled-back state.
			res, code, errBody := restarted.Restore(context.Background(), req)
			if errBody != nil || code != http.StatusOK || !res.DiskRestored {
				t.Fatalf("retry after reconciliation code=%d body=%+v res=%+v", code, errBody, res)
			}
			assertRepoAtTarget(t, repo)
		})
	}
}

func TestRestoreServiceStagePersistenceFailureIsFatal(t *testing.T) {
	for _, failStage := range []string{worktreerestore.StageRestoringGit, worktreerestore.StageAwaitingHub} {
		t.Run(failStage, func(t *testing.T) {
			repo := newRestoreRepo(t)
			store, err := worktreerestore.OpenStore(filepath.Join(t.TempDir(), "restore-state"))
			if err != nil {
				t.Fatal(err)
			}
			status := newRestoreStatusStore("wt-1", 0)
			svc := worktreerestore.NewService(worktreerestore.Config{
				Store:    store,
				Resolver: mustSingleResolver(t, "wt-1", repo.dir, status),
				Logger:   hardeningLogger(),
				PersistHook: func(_ string, stage string) error {
					if stage == failStage {
						return errors.New("simulated disk full")
					}
					return nil
				},
			})
			req := restoreReq(repo, "persist-fail-"+failStage, 0)
			_, code, errBody := svc.Restore(context.Background(), req)
			if code != http.StatusInternalServerError || errBody == nil || errBody.Code != worktreerestore.CodeRestoreFailed {
				t.Fatalf("code=%d err=%+v, want 500 restore_failed", code, errBody)
			}
			rec, err := store.Get(req.IdempotencyKey)
			if err != nil {
				t.Fatal(err)
			}
			if !rec.Result.RolledBack || rec.Result.DiskRestored {
				t.Fatalf("record after persistence failure = %+v", rec.Result)
			}
			assertRepoAtPreRestore(t, repo)
		})
	}
}

func TestRestoreServiceRollbackAfterInjectedFailure(t *testing.T) {
	for _, step := range []string{"after_read_tree", "after_ref_update"} {
		t.Run(step, func(t *testing.T) {
			repo := newRestoreRepo(t)
			staged := filepath.Join(repo.dir, "staged-pre-restore.txt")
			if err := os.WriteFile(staged, []byte("staged\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			runGitTest(t, repo.dir, "add", "staged-pre-restore.txt")
			originalIndexTree := runGitTest(t, repo.dir, "write-tree")

			store, err := worktreerestore.OpenStore(filepath.Join(t.TempDir(), "restore-state"))
			if err != nil {
				t.Fatal(err)
			}
			status := newRestoreStatusStore("wt-1", 0)
			svc := worktreerestore.NewService(worktreerestore.Config{
				Store:    store,
				Resolver: mustSingleResolver(t, "wt-1", repo.dir, status),
				Logger:   hardeningLogger(),
				Fault: func(_ string, got string) error {
					if got == step {
						return errors.New("injected failure at " + got)
					}
					return nil
				},
			})
			req := restoreReq(repo, "rollback-"+step, 0)
			_, code, errBody := svc.Restore(context.Background(), req)
			if code != http.StatusInternalServerError || errBody == nil {
				t.Fatalf("code=%d err=%+v, want failure", code, errBody)
			}
			rec, err := store.Get(req.IdempotencyKey)
			if err != nil {
				t.Fatal(err)
			}
			if !rec.Result.RolledBack || rec.Result.DiskRestored || rec.Result.HubPending {
				t.Fatalf("record after rollback = %+v", rec.Result)
			}
			assertRepoAtPreRestore(t, repo)
			if got := runGitTest(t, repo.dir, "write-tree"); got != originalIndexTree {
				t.Fatalf("index tree after rollback = %s, want %s", got, originalIndexTree)
			}
			if stagedOut := runGitTest(t, repo.dir, "diff", "--cached", "--name-only"); !strings.Contains(stagedOut, "staged-pre-restore.txt") {
				t.Fatalf("staged state lost after rollback: %q", stagedOut)
			}
			if head := runGitTest(t, repo.dir, "rev-parse", "HEAD"); head != repo.laterHead {
				t.Fatalf("HEAD = %s, want %s", head, repo.laterHead)
			}
			if ref := runGitTest(t, repo.dir, "rev-parse", "refs/heads/main"); ref != repo.laterHead {
				t.Fatalf("branch ref = %s, want %s", ref, repo.laterHead)
			}
		})
	}
}

func TestRestoreServiceRetryDetectsDivergedCheckout(t *testing.T) {
	repo := newRestoreRepo(t)
	store, err := worktreerestore.OpenStore(filepath.Join(t.TempDir(), "restore-state"))
	if err != nil {
		t.Fatal(err)
	}
	status := newRestoreStatusStore("wt-1", 0)
	svc := startRestoreServiceCustom(t, status, store, worktreeRestoreConfig{
		Resolver: mustSingleResolver(t, "wt-1", repo.dir, status),
	}, "test-token", "")
	req := restoreReq(repo, "diverge-key", 0)
	code, body := svc.request(t, http.MethodPost, "/v1/worktree/restore", "test-token", req)
	if code != http.StatusOK {
		t.Fatalf("initial restore status=%d body=%s", code, body)
	}
	// Another operation moves HEAD/tree away from the stored restore target.
	runGitTest(t, repo.dir, "reset", "--hard", repo.laterHead)
	code, body = svc.request(t, http.MethodPost, "/v1/worktree/restore", "test-token", req)
	if code != http.StatusConflict || decodeRestoreError(t, body).Code != worktreerestore.CodeStateDiverged {
		t.Fatalf("diverged retry status=%d body=%s, want 409 state_diverged", code, body)
	}
	code, body = svc.request(t, http.MethodPost, "/v1/worktree/restore/complete", "test-token", map[string]string{"idempotency_key": req.IdempotencyKey})
	if code != http.StatusConflict || decodeRestoreError(t, body).Code != worktreerestore.CodeStateDiverged {
		t.Fatalf("diverged complete status=%d body=%s, want 409 state_diverged", code, body)
	}
}

func TestRestoreHTTPRequestHardening(t *testing.T) {
	repo := newRestoreRepo(t)
	store, err := worktreerestore.OpenStore(filepath.Join(t.TempDir(), "restore-state"))
	if err != nil {
		t.Fatal(err)
	}
	status := newRestoreStatusStore("wt-1", 0)
	svc := startRestoreTestService(t, status, store, mustSingleResolver(t, "wt-1", repo.dir, status), "test-token", "")
	if svc.svc.srv.ReadTimeout <= 0 || svc.svc.srv.WriteTimeout <= 0 || svc.svc.srv.ReadHeaderTimeout <= 0 {
		t.Fatalf("local service timeouts not configured: %+v", svc.svc.srv)
	}
	cases := []struct {
		name string
		body string
		code int
	}{
		{"malformed", `{"worktree_id":`, http.StatusBadRequest},
		{"duplicate JSON", `{"worktree_id":"wt-1"}{"worktree_id":"wt-1"}`, http.StatusBadRequest},
		{"trailing garbage", `{"worktree_id":"wt-1"} trailing`, http.StatusBadRequest},
		{"unknown field", `{"worktree_id":"wt-1","unknown":true}`, http.StatusBadRequest},
		{"empty body", ``, http.StatusBadRequest},
		{"oversized", `{"padding":"` + strings.Repeat("a", int(worktreerestore.MaxRestoreBodyBytes)+128) + `"}`, http.StatusRequestEntityTooLarge},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			code, body := svc.rawRequest(t, http.MethodPost, "/v1/worktree/restore", "test-token", tc.body)
			if code != tc.code {
				t.Fatalf("status=%d body=%s, want %d", code, body, tc.code)
			}
			errBody := decodeRestoreError(t, body)
			if errBody.Code == "" {
				t.Fatalf("missing error code body=%s", body)
			}
			if tc.name == "oversized" && errBody.Code != worktreerestore.CodePayloadTooLarge {
				t.Fatalf("oversized code=%q, want %q", errBody.Code, worktreerestore.CodePayloadTooLarge)
			}
		})
	}
	// Complete endpoint enforces the same single-document contract.
	code, body := svc.rawRequest(t, http.MethodPost, "/v1/worktree/restore/complete", "test-token", `{"idempotency_key":"k"} {}`)
	if code != http.StatusBadRequest {
		t.Fatalf("complete trailing JSON status=%d body=%s, want 400", code, body)
	}
	assertRepoAtPreRestore(t, repo)
}

func TestRestoreGateRejectsActiveExecutionAndHoldsDuringGit(t *testing.T) {
	repo := newRestoreRepo(t)
	store, err := worktreerestore.OpenStore(filepath.Join(t.TempDir(), "restore-state"))
	if err != nil {
		t.Fatal(err)
	}
	status := newRestoreStatusStore("wt-1", 0)
	gate := newWorktreeGate()
	resolver := mustSingleResolver(t, "wt-1", repo.dir, status)

	// Active execution rejects restore without recording or touching disk.
	releaseExec, err := gate.BeginExecution(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	inGit := make(chan struct{})
	releaseGit := make(chan struct{})
	svc := worktreerestore.NewService(worktreeRestoreConfig{
		Store: store, Resolver: resolver, Logger: hardeningLogger(),
		AcquireExclusion: gate.RestoreExclusion(),
		Fault: func(_ string, step string) error {
			if step == "after_read_tree" {
				close(inGit)
				<-releaseGit
			}
			return nil
		},
	})
	req := restoreReq(repo, "busy-key", 0)
	_, code, errBody := svc.Restore(context.Background(), req)
	if code != http.StatusConflict || errBody == nil || errBody.Code != worktreerestore.CodeWorktreeBusy {
		t.Fatalf("active-turn restore code=%d err=%+v", code, errBody)
	}
	if _, err := store.Get(req.IdempotencyKey); !errors.Is(err, worktreerestore.ErrNotFound) {
		t.Fatalf("busy restore created record: %v", err)
	}
	assertRepoAtPreRestore(t, repo)
	releaseExec()

	// Restore holds the gate through destructive Git; a turn waiting on the
	// gate stays blocked until the Git operation finishes.
	done := make(chan error, 1)
	go func() {
		_, code, errBody := svc.Restore(context.Background(), req)
		if code != http.StatusOK || errBody != nil {
			done <- fmt.Errorf("restore code=%d err=%+v", code, errBody)
			return
		}
		done <- nil
	}()
	<-inGit
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if _, err := gate.BeginExecution(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("turn acquired execution gate during Git restore: err=%v", err)
	}
	close(releaseGit)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	assertRepoAtTarget(t, repo)
	rel, err := gate.BeginExecution(context.Background())
	if err != nil {
		t.Fatalf("turn blocked after restore finished: %v", err)
	}
	rel()
}

func TestDaemonRestoreExclusionUsesLocalWorktreeLock(t *testing.T) {
	cfg := &Config{StateDir: t.TempDir()}
	if err := os.MkdirAll(filepath.Dir(cfg.LocalLockPath("wt-1")), 0o700); err != nil {
		t.Fatal(err)
	}
	exclusion := daemonRestoreExclusion(cfg)
	release, err := exclusion(context.Background(), "wt-1")
	if err != nil {
		t.Fatalf("acquire exclusion: %v", err)
	}
	if lock, err := lease.AcquireLocal(cfg.LocalLockPath("wt-1")); err == nil {
		_ = lock.Release()
		t.Fatal("worker lease acquisition succeeded while restore exclusion was held")
	} else if !errors.Is(err, lease.ErrLocalLockHeld) {
		t.Fatalf("worker lock error = %v, want ErrLocalLockHeld", err)
	}
	if err := release(); err != nil {
		t.Fatalf("release exclusion: %v", err)
	}
	lock, err := lease.AcquireLocal(cfg.LocalLockPath("wt-1"))
	if err != nil {
		t.Fatalf("worker lock after restore release: %v", err)
	}
	_ = lock.Release()
}

func TestSingleResolverLiveLeaseLifecycleAndSessionIdentity(t *testing.T) {
	ctx := context.Background()
	repo := newRestoreRepo(t)
	hub := &hardeningFakeLeaseHub{}
	tracker := newLeaseStateTracker()
	var states []lease.Snapshot
	guard, err := lease.NewGuard(lease.Config{
		Client: hub, WorktreeID: "wt-1", SessionID: "session-1", OwnerID: "owner-1",
		LeaseSeconds: 60, ExecutionTimeoutSeconds: 300,
		OnLeaseChange: func(snapshot lease.Snapshot) {
			states = append(states, snapshot)
			tracker.Update(snapshot)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	resolver := newLeaseAwareSingleResolver("wt-1", repo.dir, "session-1", tracker)
	token1, err := guard.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.ResolveRestoreTarget("wt-1", "session-1", token1); err != nil {
		t.Fatalf("matching held lease rejected: %v", err)
	}
	if _, err := resolver.ResolveRestoreTarget("wt-1", "other-session", token1); !errors.Is(err, worktreerestore.ErrWrongWorktree) {
		t.Fatalf("wrong session error = %v, want ErrWrongWorktree", err)
	}
	if _, err := resolver.ResolveRestoreTarget("wt-1", "session-1", token1+1); !errors.Is(err, worktreerestore.ErrStaleFencing) {
		t.Fatalf("stale token error = %v, want ErrStaleFencing", err)
	}
	if err := guard.Release(ctx); err != nil {
		t.Fatal(err)
	}
	// Approval pause: old epoch is not held anymore and must be rejected.
	if _, err := resolver.ResolveRestoreTarget("wt-1", "session-1", token1); !errors.Is(err, worktreerestore.ErrFencingExpired) {
		t.Fatalf("approval pause old token error = %v, want ErrFencingExpired", err)
	}
	if _, err := resolver.ResolveRestoreTarget("wt-1", "session-1", 0); err != nil {
		t.Fatalf("idle matching session rejected: %v", err)
	}
	token2, err := guard.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.ResolveRestoreTarget("wt-1", "session-1", token1); !errors.Is(err, worktreerestore.ErrStaleFencing) {
		t.Fatalf("pre-reacquire token error = %v, want ErrStaleFencing", err)
	}
	if _, err := resolver.ResolveRestoreTarget("wt-1", "session-1", token2); err != nil {
		t.Fatalf("reacquired matching token rejected: %v", err)
	}
	if len(states) < 3 || !states[0].Held || states[0].FencingToken != token1 || states[len(states)-1].FencingToken != token2 || !states[len(states)-1].Held {
		t.Fatalf("guard state transitions = %+v", states)
	}
	if err := guard.Release(ctx); err != nil {
		t.Fatal(err)
	}

	// Expired lease is rejected even when token/session match.
	hub.mu.Lock()
	hub.expires = time.Now().Add(-time.Second)
	hub.mu.Unlock()
	expiredTracker := newLeaseStateTracker()
	expiredGuard, err := lease.NewGuard(lease.Config{
		Client: hub, WorktreeID: "wt-1", SessionID: "session-1", OwnerID: "owner-2",
		LeaseSeconds: 60, ExecutionTimeoutSeconds: 300,
		OnLeaseChange: expiredTracker.Update,
	})
	if err != nil {
		t.Fatal(err)
	}
	expiredToken, err := expiredGuard.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	expiredResolver := newLeaseAwareSingleResolver("wt-1", repo.dir, "session-1", expiredTracker)
	if _, err := expiredResolver.ResolveRestoreTarget("wt-1", "session-1", expiredToken); !errors.Is(err, worktreerestore.ErrFencingExpired) {
		t.Fatalf("expired lease error = %v, want ErrFencingExpired", err)
	}
	_ = expiredGuard.Release(ctx)
}

func TestDaemonRegistryTracksLiveApprovalPauseReacquire(t *testing.T) {
	ctx := context.Background()
	repo := newRestoreRepo(t)
	stateDir := t.TempDir()
	registry, err := newDaemonWorktreeRegistry(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	tracker := newLeaseStateTracker()
	hub := &hardeningFakeLeaseHub{}
	guard, err := lease.NewGuard(lease.Config{
		Client: hub, WorktreeID: "wt-1", SessionID: "session-1", OwnerID: "owner-1",
		LeaseSeconds: 60, ExecutionTimeoutSeconds: 300,
		OnLeaseChange: func(snapshot lease.Snapshot) {
			tracker.Update(snapshot)
			if snapshot.Held {
				if err := registry.AcquireLease(ctx, "wt-1", "session-1", repo.dir, snapshot.FencingToken, snapshot.LeaseExpiresAt); err != nil {
					t.Errorf("register trusted path on lease: %v", err)
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	resolver := newDaemonLeaseResolver(registry, tracker)
	token1, err := guard.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.ResolveRestoreTarget("wt-1", "session-1", token1); err != nil {
		t.Fatalf("live matching token rejected: %v", err)
	}
	if err := guard.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.ResolveRestoreTarget("wt-1", "session-1", token1); !errors.Is(err, worktreerestore.ErrFencingExpired) {
		t.Fatalf("approval pause old token error = %v, want ErrFencingExpired", err)
	}
	token2, err := guard.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.ResolveRestoreTarget("wt-1", "session-1", token1); !errors.Is(err, worktreerestore.ErrStaleFencing) {
		t.Fatalf("stale token after reacquire = %v, want ErrStaleFencing", err)
	}
	if _, err := resolver.ResolveRestoreTarget("wt-1", "session-1", token2); err != nil {
		t.Fatalf("reacquired token rejected: %v", err)
	}
	if _, err := resolver.ResolveRestoreTarget("wt-1", "other-session", token2); !errors.Is(err, worktreerestore.ErrWrongWorktree) {
		t.Fatalf("wrong session error = %v, want ErrWrongWorktree", err)
	}
	_ = guard.Release(ctx)
}

func TestDaemonRegistryRejectsReplacementSymlinkAndUnclaimedPath(t *testing.T) {
	ctx := context.Background()
	stateDir := t.TempDir()
	registry, err := newDaemonWorktreeRegistry(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	repo := newRestoreRepo(t)
	if err := registry.AcquireLease(ctx, "wt-1", "session-1", repo.dir, 5, time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	tracker := newLeaseStateTracker()
	tracker.Update(lease.Snapshot{
		WorktreeID: "wt-1", SessionID: "session-1", Held: true, FencingToken: 5,
		LeaseExpiresAt: time.Now().Add(time.Minute),
	})
	resolver := newDaemonLeaseResolver(registry, tracker)
	if _, err := resolver.ResolveRestoreTarget("wt-1", "session-1", 5); err != nil {
		t.Fatalf("valid resolve: %v", err)
	}

	// Replacing the directory at the same path with a different repo must fail
	// identity validation (new inode/git-dir identity).
	repoDir := repo.dir
	other := newRestoreRepo(t)
	otherDir := other.dir
	if err := os.RemoveAll(repoDir); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(otherDir, repoDir); err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.ResolveRestoreTarget("wt-1", "session-1", 5); !errors.Is(err, worktreerestore.ErrWrongWorktree) {
		t.Fatalf("replaced repo error = %v, want ErrWrongWorktree", err)
	}

	// A symlink swapped in at the persisted path must also be rejected.
	backup := filepath.Join(t.TempDir(), "backup-repo")
	if err := os.Rename(repoDir, backup); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(backup, repoDir); err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.ResolveRestoreTarget("wt-1", "session-1", 5); !errors.Is(err, worktreerestore.ErrWrongWorktree) {
		t.Fatalf("symlink root error = %v, want ErrWrongWorktree", err)
	}

	// Discovery alone cannot persist a path; RegisterPath fails and the path is
	// only trusted after an ownership claim/lease.
	if err := registry.RegisterPath("wt-unclaimed", otherDir); err == nil {
		t.Fatal("RegisterPath accepted unclaimed discovery path")
	}
	if _, err := resolver.ResolveRestoreTarget("wt-unclaimed", "session-9", 0); !errors.Is(err, worktreerestore.ErrWrongWorktree) {
		t.Fatalf("unclaimed path resolved: %v", err)
	}
	// A persisted legacy path-only file is not trusted after reload.
	if err := os.WriteFile(filepath.Join(stateDir, "worktree-paths.json"), []byte(`{"wt-legacy":"/tmp/old-path"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reloaded, err := newDaemonWorktreeRegistry(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	legacyResolver := newDaemonLeaseResolver(reloaded, newLeaseStateTracker())
	if _, err := legacyResolver.ResolveRestoreTarget("wt-legacy", "session-1", 0); !errors.Is(err, worktreerestore.ErrWrongWorktree) {
		t.Fatalf("legacy persisted path trusted: %v", err)
	}
}

func TestDaemonWorkerDoesNotPersistPathBeforeClaim(t *testing.T) {
	stateDir := t.TempDir()
	registry, err := newDaemonWorktreeRegistry(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	h := newWorkerHarness(t)
	h.worker.worktrees = registry
	h.worker.leaseStates = newLeaseStateTracker()
	h.control.claimResult = claimResult{Claimed: false, Reason: "workspace_concurrency_reached"}
	work := queuedWork()
	work.WorktreePath = newRestoreRepo(t).dir
	h.runWork(work)
	resolver := newDaemonLeaseResolver(registry, h.worker.leaseStates)
	if _, err := resolver.ResolveRestoreTarget(work.WorktreeID, work.SessionID, 0); !errors.Is(err, worktreerestore.ErrWrongWorktree) {
		t.Fatalf("failed claim persisted trusted path: %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(stateDir, "worktree-paths.json")); !os.IsNotExist(statErr) {
		t.Fatalf("worktree path file written before ownership claim: %v", statErr)
	}
}

func TestWorktreeGateBlocksTurnUntilRestoreCompletes(t *testing.T) {
	gate := newWorktreeGate()
	releaseRestore, err := gate.TryBeginRestore()
	if err != nil {
		t.Fatal(err)
	}
	acquired := make(chan func(), 1)
	go func() {
		rel, err := gate.BeginExecution(context.Background())
		if err != nil {
			return
		}
		acquired <- rel
	}()
	select {
	case <-acquired:
		t.Fatal("turn acquired gate while restore held it")
	case <-time.After(50 * time.Millisecond):
	}
	releaseRestore()
	select {
	case rel := <-acquired:
		rel()
	case <-time.After(2 * time.Second):
		t.Fatal("turn stayed blocked after restore released gate")
	}
	if _, err := gate.TryBeginRestore(); err != nil {
		t.Fatalf("restore failed after turn released: %v", err)
	}
}

func TestRestoreServiceCompileTimeJSONHelper(t *testing.T) {
	// Sanity check that JSON marshaling of restore requests stays small.
	raw, err := json.Marshal(restoreReq(restoreRepo{}, "k", 0))
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) >= int(worktreerestore.MaxRestoreBodyBytes) {
		t.Fatalf("request unexpectedly large: %d", len(raw))
	}
}
