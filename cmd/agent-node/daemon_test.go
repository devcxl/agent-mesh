package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
)

// ---- test doubles -----------------------------------------------------------

type funcDiscovery func(ctx context.Context, timeoutSeconds, limit int32, excludeSessionIDs, excludeWorktreeIDs []string) ([]sessionWork, error)

func (f funcDiscovery) WaitForWork(ctx context.Context, timeoutSeconds, limit int32, excludeSessionIDs, excludeWorktreeIDs []string) ([]sessionWork, error) {
	return f(ctx, timeoutSeconds, limit, excludeSessionIDs, excludeWorktreeIDs)
}

type funcExecutor func(ctx context.Context, work sessionWork)

func (f funcExecutor) Run(ctx context.Context, work sessionWork) { f(ctx, work) }

func testDaemonStatus() *daemonStatusStore {
	return newDaemonStatusStore("node-test", "1.0.0", "v1", 4, time.Now)
}

func testWorker(sessionID string) sessionWork {
	return sessionWork{
		SessionID:    sessionID,
		WorkspaceID:  "11111111-1111-1111-1111-111111111111",
		WorktreeID:   "22222222-2222-2222-2222-222222222222",
		WorktreePath: os.TempDir(),
		ModelID:      "33333333-3333-3333-3333-333333333333",
		Kind:         workKindPendingTurn,
	}
}

func testDaemon(cfg daemonConfig) (*daemon, *daemonStatusStore) {
	if cfg.Status == nil {
		cfg.Status = testDaemonStatus()
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	d, err := newDaemon(cfg)
	if err != nil {
		panic(err)
	}
	return d, cfg.Status
}

// ---- config -----------------------------------------------------------------

func TestLoadConfigDaemonFlags(t *testing.T) {
	isolateNodeConfigEnvForTests(t)
	for _, key := range []string{
		"AGENT_MESH_DAEMON", "AGENT_MESH_MAX_SESSIONS", "AGENT_MESH_FOLLOW",
		"AGENT_MESH_SESSION_ID", "AGENT_MESH_WORKTREE_ID", "AGENT_MESH_WORKSPACE_ID",
	} {
		t.Setenv(key, "")
	}
	cfg, err := LoadConfig([]string{"--daemon", "--max-sessions=2"}, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if !cfg.Daemon || cfg.MaxSessions != 2 {
		t.Fatalf("daemon config = %v/%d, want true/2", cfg.Daemon, cfg.MaxSessions)
	}
	if !strings.HasSuffix(cfg.TokenPath, tokenFileName("daemon")) {
		t.Fatalf("token path = %q, want daemon-scoped", cfg.TokenPath)
	}
	if !strings.Contains(cfg.SocketPath, "daemon") {
		t.Fatalf("socket path = %q, want daemon-scoped", cfg.SocketPath)
	}

	defaults, err := LoadConfig(nil, io.Discard)
	if err != nil {
		t.Fatalf("LoadConfig defaults: %v", err)
	}
	if defaults.Daemon || defaults.MaxSessions != defaultMaxSessions {
		t.Fatalf("default daemon config = %v/%d", defaults.Daemon, defaults.MaxSessions)
	}
}

func TestLoadConfigDaemonIgnoresWorktreeIDWithWarning(t *testing.T) {
	isolateNodeConfigEnvForTests(t)
	for _, key := range []string{"AGENT_MESH_DAEMON", "AGENT_MESH_WORKTREE_ID"} {
		t.Setenv(key, "")
	}
	var stderr strings.Builder
	cfg, err := LoadConfig([]string{"--daemon", "--worktree-id", "22222222-2222-2222-2222-222222222222"}, &stderr)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if cfg.WorktreeID != "" {
		t.Fatalf("daemon worktree id = %q, want cleared", cfg.WorktreeID)
	}
	if !strings.Contains(stderr.String(), "--worktree-id is ignored in daemon mode") {
		t.Fatalf("missing warning: %q", stderr.String())
	}
}

func TestValidateDaemon(t *testing.T) {
	base := Config{
		HubURL:                  "https://hub.example.com",
		Token:                   "token",
		Daemon:                  true,
		MaxSessions:             2,
		LeaseSeconds:            60,
		ExecutionTimeoutSeconds: 300,
	}
	cases := []struct {
		name    string
		mutate  func(*Config)
		wantErr string
	}{
		{name: "valid without session/worktree/workspace", mutate: func(*Config) {}},
		{name: "static session rejected", mutate: func(c *Config) { c.SessionID = "44444444-4444-4444-4444-444444444444" }, wantErr: "cannot be combined with --session-id"},
		{name: "follow rejected", mutate: func(c *Config) { c.Follow = true }, wantErr: "cannot be combined with --follow"},
		{name: "max sessions too low", mutate: func(c *Config) { c.MaxSessions = 0 }, wantErr: "max-sessions"},
		{name: "max sessions too high", mutate: func(c *Config) { c.MaxSessions = maxSessionsCeiling + 1 }, wantErr: "max-sessions"},
		{name: "bad workspace", mutate: func(c *Config) { c.Workspace = "nope" }, wantErr: "invalid workspace"},
		{name: "a2a listener ignored without ticket keys", mutate: func(c *Config) { c.A2AListen = "127.0.0.1:9999" }},
		{name: "missing hub", mutate: func(c *Config) { c.HubURL = "" }, wantErr: "hub-url"},
		{name: "missing token", mutate: func(c *Config) { c.Token = "" }, wantErr: "token"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			err := cfg.Validate()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Validate error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

// ---- discovery loop ---------------------------------------------------------

func TestDaemonRunsDiscoveredWork(t *testing.T) {
	session := testWorker("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa").SessionID
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var runs int32
	done := make(chan struct{})
	var doneOnce sync.Once
	exec := funcExecutor(func(_ context.Context, work sessionWork) {
		if work.SessionID != session {
			t.Errorf("executor session = %s, want %s", work.SessionID, session)
		}
		atomic.AddInt32(&runs, 1)
		// Cancel synchronously so the discovery loop cannot race a stale
		// response against worker completion and launch a second run.
		doneOnce.Do(func() { close(done) })
		cancel()
	})
	discovery := funcDiscovery(func(ctx context.Context, _, _ int32, _, _ []string) ([]sessionWork, error) {
		select {
		case <-done:
			<-ctx.Done()
			return nil, ctx.Err()
		default:
			return []sessionWork{testWorker(session)}, nil
		}
	})
	d, status := testDaemon(daemonConfig{Discovery: discovery, Worker: exec, MaxSessions: 2})
	if err := d.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if atomic.LoadInt32(&runs) != 1 {
		t.Fatalf("executor runs = %d, want 1", runs)
	}
	if got := status.Snapshot().State; got != "stopped" {
		t.Fatalf("status state = %q, want stopped", got)
	}
}

func TestDaemonDoesNotLaunchWorkAfterCancelDuringDiscovery(t *testing.T) {
	var ran int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	discovery := funcDiscovery(func(_ context.Context, _, _ int32, _, _ []string) ([]sessionWork, error) {
		cancel()
		return []sessionWork{testWorker("abababab-abab-4bab-8bab-abababababab")}, nil
	})
	exec := funcExecutor(func(context.Context, sessionWork) { atomic.AddInt32(&ran, 1) })
	d, _ := testDaemon(daemonConfig{Discovery: discovery, Worker: exec})
	if err := d.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if atomic.LoadInt32(&ran) != 0 {
		t.Fatalf("executor ran %d times after cancellation", ran)
	}
}

func TestDaemonBoundsConcurrentSessions(t *testing.T) {
	s1 := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	s2 := "cccccccc-cccc-cccc-cccc-cccccccccccc"
	var (
		mu       sync.Mutex
		current  int
		maxSeen  int
		started  []string
		release  = make(chan struct{})
		firstRun = make(chan struct{})
		second   = make(chan struct{})
	)
	exec := funcExecutor(func(_ context.Context, work sessionWork) {
		mu.Lock()
		current++
		if current > maxSeen {
			maxSeen = current
		}
		started = append(started, work.SessionID)
		mu.Unlock()
		if work.SessionID == s1 {
			close(firstRun)
			<-release
		} else {
			select {
			case <-second:
			default:
				close(second)
			}
		}
		mu.Lock()
		current--
		mu.Unlock()
	})
	var calls int32
	discovery := funcDiscovery(func(ctx context.Context, _, _ int32, _, _ []string) ([]sessionWork, error) {
		switch atomic.AddInt32(&calls, 1) {
		case 1:
			return []sessionWork{testWorker(s1)}, nil
		case 2:
			return []sessionWork{testWorker(s2)}, nil
		default:
			<-ctx.Done()
			return nil, ctx.Err()
		}
	})
	d, _ := testDaemon(daemonConfig{Discovery: discovery, Worker: exec, MaxSessions: 1})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() { errCh <- d.Run(ctx) }()

	<-firstRun
	// With a single local slot, the second item must not start while s1 runs.
	select {
	case <-second:
		t.Fatal("second session started while the only worker slot was busy")
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	select {
	case <-second:
	case <-time.After(5 * time.Second):
		t.Fatal("second session never started after the slot freed")
	}
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not shut down")
	}
	mu.Lock()
	defer mu.Unlock()
	if maxSeen > 1 {
		t.Fatalf("max concurrent sessions = %d, want <= 1", maxSeen)
	}
	if len(started) != 2 {
		t.Fatalf("started sessions = %v, want both", started)
	}
}

func TestDaemonDeduplicatesInFlightSession(t *testing.T) {
	session := "dddddddd-dddd-dddd-dddd-dddddddddddd"
	var runs int32
	gate := make(chan struct{})
	exec := funcExecutor(func(ctx context.Context, _ sessionWork) {
		atomic.AddInt32(&runs, 1)
		select {
		case <-gate:
		case <-ctx.Done():
		}
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var sleeps int32
	var gateOnce sync.Once
	sleep := func(_ context.Context, _ time.Duration) error {
		if atomic.AddInt32(&sleeps, 1) >= 2 {
			gateOnce.Do(func() {
				close(gate)
				cancel()
			})
		}
		return nil
	}
	discovery := funcDiscovery(func(ctx context.Context, _, _ int32, _, _ []string) ([]sessionWork, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
			return []sessionWork{testWorker(session)}, nil
		}
	})
	d, _ := testDaemon(daemonConfig{
		Discovery: discovery, Worker: exec, MaxSessions: 2,
		Sleep: sleep, DuplicateDelay: time.Millisecond,
	})
	if err := d.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if got := atomic.LoadInt32(&runs); got != 1 {
		t.Fatalf("executor runs = %d, want 1 for duplicate discovery", got)
	}
	if atomic.LoadInt32(&sleeps) < 2 {
		t.Fatalf("duplicate in-flight work did not back off: %d sleeps", sleeps)
	}
}

func TestDaemonRetriesTransientDiscoveryErrorsWithBackoff(t *testing.T) {
	var (
		calls  int32
		mu     sync.Mutex
		sleeps []time.Duration
	)
	exec := funcExecutor(func(context.Context, sessionWork) {})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	discovery := funcDiscovery(func(ctx context.Context, _, _ int32, _, _ []string) ([]sessionWork, error) {
		switch atomic.AddInt32(&calls, 1) {
		case 1, 2:
			return nil, connect.NewError(connect.CodeUnavailable, errors.New("hub restarting"))
		default:
			cancel()
			return nil, ctx.Err()
		}
	})
	sleep := func(ctx context.Context, d time.Duration) error {
		mu.Lock()
		sleeps = append(sleeps, d)
		mu.Unlock()
		return nil
	}
	d, _ := testDaemon(daemonConfig{Discovery: discovery, Worker: exec, Sleep: sleep})
	if err := d.Run(ctx); err != nil {
		t.Fatalf("Run: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sleeps) != 2 {
		t.Fatalf("retry sleeps = %v, want 2", sleeps)
	}
	if sleeps[1] <= sleeps[0] {
		t.Fatalf("backoff did not grow: %v", sleeps)
	}
}

func TestDaemonSurfacesTerminalDiscoveryErrors(t *testing.T) {
	var ran int32
	exec := funcExecutor(func(context.Context, sessionWork) { atomic.AddInt32(&ran, 1) })
	discovery := funcDiscovery(func(_ context.Context, _, _ int32, _, _ []string) ([]sessionWork, error) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("device revoked"))
	})
	d, status := testDaemon(daemonConfig{Discovery: discovery, Worker: exec})
	err := d.Run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "device revoked") {
		t.Fatalf("Run error = %v, want terminal discovery error", err)
	}
	if atomic.LoadInt32(&ran) != 0 {
		t.Fatal("worker ran after a terminal discovery error")
	}
	if snap := status.Snapshot(); snap.LastError == "" {
		t.Fatal("status did not record the terminal error")
	}
}

func TestDaemonShutdownCancelsWorkers(t *testing.T) {
	session := "ffffffff-ffff-ffff-ffff-ffffffffffff"
	started := make(chan struct{})
	status := testDaemonStatus()
	var cancelled int32
	exec := funcExecutor(func(ctx context.Context, work sessionWork) {
		close(started)
		<-ctx.Done()
		atomic.AddInt32(&cancelled, 1)
		status.Finish(work.SessionID, "aborted", ctx.Err())
	})
	discovery := funcDiscovery(func(ctx context.Context, _, _ int32, _, _ []string) ([]sessionWork, error) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
			return []sessionWork{testWorker(session)}, nil
		}
	})
	d, _ := testDaemon(daemonConfig{Discovery: discovery, Worker: exec, MaxSessions: 1, Status: status})
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- d.Run(ctx) }()
	<-started
	cancel()
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not drain")
	}
	if atomic.LoadInt32(&cancelled) != 1 {
		t.Fatalf("cancelled workers = %d, want 1", cancelled)
	}
	snap := status.Snapshot()
	if snap.State != "stopped" || snap.ActiveSessions != 0 {
		t.Fatalf("final status = %+v", snap)
	}
}

func TestDaemonStatusSnapshotShape(t *testing.T) {
	status := testDaemonStatus()
	work := testWorker("99999999-9999-9999-9999-999999999999")
	status.Begin(work)
	status.Update(work.SessionID, "running", nil)
	snap := status.Snapshot()
	if snap.MaxSessions != 4 || snap.ActiveSessions != 1 || len(snap.Sessions) != 1 {
		t.Fatalf("active snapshot = %+v", snap)
	}
	if snap.Sessions[0].State != "running" || snap.Sessions[0].Kind != string(workKindPendingTurn) {
		t.Fatalf("session entry = %+v", snap.Sessions[0])
	}
	status.Finish(work.SessionID, "parked", nil)
	snap = status.Snapshot()
	if snap.ActiveSessions != 0 || len(snap.Sessions) != 1 || snap.Sessions[0].State != "parked" {
		t.Fatalf("finished snapshot = %+v", snap)
	}
}

func TestDaemonStatusHTTPService(t *testing.T) {
	status := testDaemonStatus()
	work := testWorker("12121212-1212-1212-1212-121212121212")
	status.Begin(work)
	status.Update(work.SessionID, "running", nil)

	service := newLocalServiceWithSnapshot(nil, "daemon-token", func() any { return status.Snapshot() })
	t.Cleanup(func() { _ = service.srv.Close() })

	unauthorized := httptest.NewRecorder()
	service.srv.Handler.ServeHTTP(unauthorized, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("status without token = %d, want 401", unauthorized.Code)
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
	req.Header.Set("Authorization", "Bearer daemon-token")
	rec := httptest.NewRecorder()
	service.srv.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d: %s", rec.Code, rec.Body.String())
	}
	var got DaemonStatusSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	if got.MaxSessions != 4 || got.ActiveSessions != 1 || len(got.Sessions) != 1 {
		t.Fatalf("status payload = %+v", got)
	}
	if got.Sessions[0].SessionID != work.SessionID || got.Sessions[0].State != "running" {
		t.Fatalf("session entry = %+v", got.Sessions[0])
	}

	health := httptest.NewRecorder()
	service.srv.Handler.ServeHTTP(health, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if health.Code != http.StatusOK {
		t.Fatalf("healthz = %d", health.Code)
	}
}
