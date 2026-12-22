package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"

	"connectrpc.com/connect"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	toolv1connect "github.com/devcxl/agent-mesh/gen/proto/tool/v1/toolv1connect"
	"github.com/devcxl/agent-mesh/internal/node/lease"
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
	"github.com/devcxl/agent-mesh/internal/node/toolhost/local"
	"github.com/devcxl/agent-mesh/internal/obs"
)

// sessionWorkKind mirrors hub.v1.WorkKind without leaking protobuf types into
// the worker tests.
type sessionWorkKind string

const (
	workKindQueued         sessionWorkKind = "queued"
	workKindPendingTurn    sessionWorkKind = "pending_turn"
	workKindApprovalResume sessionWorkKind = "approval_resume"
)

// sessionWork is one unit of work returned by WaitForWork.
type sessionWork struct {
	SessionID               string
	TaskID                  string
	WorkspaceID             string
	WorktreeID              string
	WorktreePath            string
	AgentID                 string
	ModelID                 string
	SystemPrompt            string
	HeadMessageID           string
	Title                   string
	Kind                    sessionWorkKind
	ExecutionTimeoutSeconds int32

	// Set for workKindApprovalResume.
	ApprovalBatchID              string
	ApprovalExpectedFencingToken int64
}

// workDiscovery is the resident node's discovery surface.
type workDiscovery interface {
	WaitForWork(ctx context.Context, timeoutSeconds, limit int32, excludeSessionIDs, excludeWorktreeIDs []string) ([]sessionWork, error)
}

// hubWorkDiscovery adapts HubControlService.WaitForWork.
type hubWorkDiscovery struct {
	client hubv1connect.HubControlServiceClient
}

func (d *hubWorkDiscovery) WaitForWork(ctx context.Context, timeoutSeconds, limit int32, excludeSessionIDs, excludeWorktreeIDs []string) ([]sessionWork, error) {
	resp, err := d.client.WaitForWork(ctx, connect.NewRequest(&hubv1.WaitForWorkRequest{
		TimeoutSeconds:     timeoutSeconds,
		Limit:              limit,
		ExcludeSessionIds:  excludeSessionIDs,
		ExcludeWorktreeIds: excludeWorktreeIDs,
	}))
	if err != nil {
		return nil, err
	}
	out := make([]sessionWork, 0, len(resp.Msg.GetWork()))
	for _, item := range resp.Msg.GetWork() {
		work := sessionWork{
			SessionID:                    item.GetSessionId(),
			TaskID:                       item.GetTaskId(),
			WorkspaceID:                  item.GetWorkspaceId(),
			WorktreeID:                   item.GetWorktreeId(),
			WorktreePath:                 item.GetWorktreePath(),
			AgentID:                      item.GetAgentId(),
			ModelID:                      item.GetModelId(),
			SystemPrompt:                 item.GetSystemPrompt(),
			HeadMessageID:                item.GetHeadMessageId(),
			Title:                        item.GetTitle(),
			ExecutionTimeoutSeconds:      item.GetExecutionTimeoutSeconds(),
			ApprovalBatchID:              item.GetApprovalBatchId(),
			ApprovalExpectedFencingToken: item.GetApprovalExpectedFencingToken(),
		}
		switch item.GetKind() {
		case hubv1.WorkKind_WORK_KIND_QUEUED:
			work.Kind = workKindQueued
		case hubv1.WorkKind_WORK_KIND_PENDING_TURN:
			work.Kind = workKindPendingTurn
		case hubv1.WorkKind_WORK_KIND_APPROVAL_RESUME:
			work.Kind = workKindApprovalResume
		default:
			continue
		}
		out = append(out, work)
	}
	return out, nil
}

// workExecutor is the per-work execution surface. Run never returns an error:
// transient conditions leave the work item for the next discovery poll, and
// terminal conditions are reported through the control plane and status store.
type workExecutor interface {
	Run(ctx context.Context, work sessionWork)
}

// daemonConfig configures the discovery loop.
type daemonConfig struct {
	Logger        *slog.Logger
	Discovery     workDiscovery
	Worker        workExecutor
	Status        *daemonStatusStore
	BusyWorktrees *localWorktreeBlocklist

	MaxSessions int
	WaitSeconds int32

	RetryInitial time.Duration
	RetryMax     time.Duration
	// DuplicateDelay is how long the loop waits when discovery keeps returning a
	// session that already has an in-flight worker.
	DuplicateDelay time.Duration
	// ShutdownTimeout bounds the wait for in-flight workers after cancellation.
	ShutdownTimeout time.Duration
	// Sleep is injectable for tests; it must return ctx.Err() when cancelled.
	Sleep func(ctx context.Context, d time.Duration) error
	// Quarantine fails closed for a worktree whose local restore state is
	// unresolved/corrupt. Blocked sessions are excluded from further discovery
	// in this process so they cannot starve healthy worktrees.
	Quarantine func(worktreeID string) error
}

// daemon is the resident multi-session discovery loop.
type daemon struct {
	logger        *slog.Logger
	discovery     workDiscovery
	worker        workExecutor
	status        *daemonStatusStore
	busyWorktrees *localWorktreeBlocklist

	maxSessions    int
	waitSeconds    int32
	retryInitial   time.Duration
	retryMax       time.Duration
	duplicateDelay time.Duration
	shutdown       time.Duration
	sleep          func(context.Context, time.Duration) error
	quarantine     func(worktreeID string) error
}

func newDaemon(cfg daemonConfig) (*daemon, error) {
	if cfg.Discovery == nil {
		return nil, errors.New("agent-node: daemon discovery is required")
	}
	if cfg.Worker == nil {
		return nil, errors.New("agent-node: daemon worker is required")
	}
	d := &daemon{
		logger:         cfg.Logger,
		discovery:      cfg.Discovery,
		worker:         cfg.Worker,
		status:         cfg.Status,
		busyWorktrees:  cfg.BusyWorktrees,
		maxSessions:    cfg.MaxSessions,
		waitSeconds:    cfg.WaitSeconds,
		retryInitial:   cfg.RetryInitial,
		retryMax:       cfg.RetryMax,
		duplicateDelay: cfg.DuplicateDelay,
		shutdown:       cfg.ShutdownTimeout,
		sleep:          cfg.Sleep,
		quarantine:     cfg.Quarantine,
	}
	if d.logger == nil {
		d.logger = slog.Default()
	}
	if d.maxSessions <= 0 {
		d.maxSessions = defaultMaxSessions
	}
	if d.waitSeconds <= 0 {
		d.waitSeconds = defaultDaemonWaitSeconds
	}
	if d.retryInitial <= 0 {
		d.retryInitial = defaultDaemonRetryInitial
	}
	if d.retryMax < d.retryInitial {
		d.retryMax = defaultDaemonRetryMax
	}
	if d.duplicateDelay <= 0 {
		d.duplicateDelay = defaultDaemonDuplicateDelay
	}
	if d.shutdown <= 0 {
		d.shutdown = defaultDaemonShutdownTimeout
	}
	if d.sleep == nil {
		d.sleep = sleepContext
	}
	if d.status == nil {
		d.status = newDaemonStatusStore("", buildVersion(), "v1", d.maxSessions, time.Now)
	}
	return d, nil
}

const (
	defaultDaemonWaitSeconds     int32 = 30
	defaultDaemonRetryInitial          = time.Second
	defaultDaemonRetryMax              = 15 * time.Second
	defaultDaemonDuplicateDelay        = 250 * time.Millisecond
	defaultDaemonShutdownTimeout       = 30 * time.Second
)

// Run discovers work until ctx is cancelled or a terminal discovery error is
// returned. Transient discovery errors retry with bounded exponential backoff.
func (d *daemon) Run(ctx context.Context) error {
	sem := make(chan struct{}, d.maxSessions)
	var (
		wg               sync.WaitGroup
		mu               sync.Mutex
		active           = make(map[string]string) // session_id -> worktree_id
		blockedSessions  = make(map[string]struct{})
		blockedWorktrees = make(map[string]struct{})
	)
	workerCtx, cancelWorkers := context.WithCancel(ctx)
	defer cancelWorkers()

	d.status.SetState("discovering")
	var terminalErr error
	backoff := d.retryInitial

discovery:
	for {
		if err := ctx.Err(); err != nil {
			break
		}
		// Reserve a local worker slot before polling so a busy daemon never
		// hoards work it cannot start.
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			break discovery
		}

		mu.Lock()
		excludeSessions := make([]string, 0, len(active)+len(blockedSessions))
		excludeWorktreeSet := make(map[string]struct{}, len(active)+len(blockedWorktrees))
		for sessionID, worktreeID := range active {
			excludeSessions = append(excludeSessions, sessionID)
			if worktreeID != "" {
				excludeWorktreeSet[worktreeID] = struct{}{}
			}
		}
		for sessionID := range blockedSessions {
			excludeSessions = append(excludeSessions, sessionID)
		}
		for worktreeID := range blockedWorktrees {
			excludeWorktreeSet[worktreeID] = struct{}{}
		}
		mu.Unlock()
		for _, worktreeID := range d.busyWorktrees.Unavailable() {
			excludeWorktreeSet[worktreeID] = struct{}{}
		}
		excludeWorktrees := make([]string, 0, len(excludeWorktreeSet))
		for worktreeID := range excludeWorktreeSet {
			excludeWorktrees = append(excludeWorktrees, worktreeID)
		}
		sort.Strings(excludeSessions)
		sort.Strings(excludeWorktrees)
		work, err := d.discovery.WaitForWork(ctx, d.waitSeconds, 1, excludeSessions, excludeWorktrees)
		if err != nil {
			<-sem
			if ctx.Err() != nil {
				break
			}
			if !isRetryableWaitError(err) {
				terminalErr = fmt.Errorf("work discovery: %w", err)
				d.status.SetError(terminalErr)
				break
			}
			d.logger.Warn("work discovery failed; retrying", "err", err, "backoff", backoff)
			if err := d.sleep(ctx, backoff); err != nil {
				break
			}
			backoff *= 2
			if backoff > d.retryMax {
				backoff = d.retryMax
			}
			continue
		}
		backoff = d.retryInitial
		if len(work) == 0 {
			<-sem
			if d.status.ActiveCount() == 0 {
				d.status.SetState("discovering")
			}
			continue
		}
		// A long-poll can return just as shutdown is requested (or a worker
		// completed while the response was in flight). Never launch new work
		// after cancellation.
		if ctx.Err() != nil {
			<-sem
			break discovery
		}

		item := work[0]
		if item.SessionID == "" {
			<-sem
			d.logger.Warn("discovery returned a work item without a session id", "kind", item.Kind)
			continue
		}

		if d.quarantine != nil {
			if err := d.quarantine(item.WorktreeID); err != nil {
				<-sem
				d.logger.Error("daemon skipped work blocked by restore state quarantine",
					"session_id", item.SessionID, "worktree_id", item.WorktreeID, "err", err)
				d.status.SetError(err)
				d.status.Begin(item)
				d.status.Finish(item.SessionID, "quarantined", err)
				mu.Lock()
				blockedSessions[item.SessionID] = struct{}{}
				if item.WorktreeID != "" {
					blockedWorktrees[item.WorktreeID] = struct{}{}
				}
				mu.Unlock()
				continue
			}
		}

		mu.Lock()
		_, duplicate := active[item.SessionID]
		if !duplicate {
			active[item.SessionID] = item.WorktreeID
		}
		mu.Unlock()
		if duplicate {
			<-sem
			if err := d.sleep(ctx, d.duplicateDelay); err != nil {
				break
			}
			continue
		}

		d.status.Begin(item)
		d.status.SetState("running")
		d.logger.Info("daemon claimed work",
			"session_id", item.SessionID,
			"workspace_id", item.WorkspaceID,
			"worktree_id", item.WorktreeID,
			"kind", string(item.Kind),
			"title", item.Title,
		)
		wg.Add(1)
		go func(item sessionWork) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				mu.Lock()
				delete(active, item.SessionID)
				mu.Unlock()
			}()
			d.worker.Run(workerCtx, item)
			if d.status.ActiveCount() == 0 && ctx.Err() == nil {
				d.status.SetState("discovering")
			}
		}(item)
	}

	d.status.SetState("draining")
	cancelWorkers()
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(d.shutdown):
		err := errors.New("timed out waiting for in-flight daemon workers")
		d.status.SetError(err)
		d.logger.Error("daemon shutdown timed out", "err", err)
	}
	d.status.SetState("stopped")
	return terminalErr
}

// hubClientFactory builds workspace-scoped Hub clients. A daemon has no single
// workspace: discovery is device-scoped, while claim/lease/stream calls must
// carry the work item's own workspace in X-Workspace-Id.
type hubClientFactory struct {
	hubURL       string
	httpClient   *http.Client
	streamClient *http.Client
	token        string
	tracing      connect.Interceptor
}

type hubClients struct {
	hub        hubv1connect.HubControlServiceClient
	stream     hubv1connect.HubControlServiceClient
	approval   hubv1connect.ApprovalServiceClient
	checkpoint hubv1connect.CheckpointServiceClient
	builtin    toolv1connect.BuiltinToolServiceClient
}

func (f *hubClientFactory) For(workspaceID string) hubClients {
	interceptors := make([]connect.Interceptor, 0, 2)
	if f.tracing != nil {
		interceptors = append(interceptors, f.tracing)
	}
	interceptors = append(interceptors, &authInterceptor{token: f.token, workspaceID: workspaceID})
	opts := connect.WithInterceptors(interceptors...)
	return hubClients{
		hub:        hubv1connect.NewHubControlServiceClient(f.httpClient, f.hubURL, opts),
		stream:     hubv1connect.NewHubControlServiceClient(f.streamClient, f.hubURL, opts),
		approval:   hubv1connect.NewApprovalServiceClient(f.httpClient, f.hubURL, opts),
		checkpoint: hubv1connect.NewCheckpointServiceClient(f.httpClient, f.hubURL, opts),
		builtin:    toolv1connect.NewBuiltinToolServiceClient(f.httpClient, f.hubURL, opts),
	}
}

// runDaemon is the resident process entry point. It owns the device-global
// daemon lock, the local status service and the discovery loop.
func runDaemon(
	ctx context.Context,
	cfg *Config,
	stderr io.Writer,
	logger *slog.Logger,
	provider *obs.Provider,
	security sandbox.HostSecurity,
) int {
	daemonLock, err := lease.AcquireLocal(cfg.DaemonLockPath())
	if err != nil {
		fmt.Fprintf(stderr, "error: daemon lock: %v\n", err)
		return 1
	}
	defer func() { _ = daemonLock.Release() }()

	localToken, err := generateBearerToken()
	if err != nil {
		fmt.Fprintf(stderr, "error: generate local token: %v\n", err)
		return 1
	}
	if err := writeTokenFile(cfg.TokenPath, localToken); err != nil {
		fmt.Fprintf(stderr, "error: write local token file: %v\n", err)
		return 1
	}

	httpClient, closeTransport, err := newControlPlaneHTTPClient(cfg, logger)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer closeTransport()
	streamClient := newStreamingHTTPClient(httpClient)

	factory := &hubClientFactory{
		hubURL:       cfg.HubURL,
		httpClient:   httpClient,
		streamClient: streamClient,
		token:        cfg.Token,
		tracing:      obs.NewConnectClientInterceptor(provider.Tracer("agent-mesh/node/connect")),
	}
	discoveryClients := factory.For(cfg.Workspace)
	if err := reportDeviceEndpoints(ctx, discoveryClients.hub, cfg.ProtocolVersion, local.BuiltinToolNames()); err != nil {
		fmt.Fprintf(stderr, "error: report device endpoints: %v\n", err)
		return 1
	}

	if cfg.A2AListen != "" {
		logger.Warn("a2a listener is disabled in daemon mode; run a separate single-session node for inbound delegation")
	}

	mcpCfg, err := cfg.LoadMCPConfig()
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	status := newDaemonStatusStore(cfg.NodeID, buildVersion(), cfg.ProtocolVersion, cfg.MaxSessions, time.Now)
	registry, err := newDaemonWorktreeRegistry(cfg.StateDir)
	if err != nil {
		fmt.Fprintf(stderr, "error: worktree registry: %v\n", err)
		return 1
	}
	leaseStates := newLeaseStateTracker()
	restoreService, err := prepareDaemonRestore(ctx, cfg, logger, registry, leaseStates)
	if err != nil {
		fmt.Fprintf(stderr, "error: worktree restore state: %v\n", err)
		return 1
	}
	listener, err := ListenLocal(cfg.SocketPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: local service listener: %v\n", err)
		return 1
	}
	service := newLocalServiceWithSnapshot(listener, localToken, func() any { return status.Snapshot() })
	attachRestoreService(service, restoreService)
	service.Start()
	defer func() { _ = service.Close() }()

	busyWorktrees := newLocalWorktreeBlocklist(time.Now)
	quarantine := newDaemonRestoreQuarantine(cfg, status)
	worker := newDaemonWorker(daemonWorkerConfig{
		Config:        cfg,
		Logger:        logger,
		Status:        status,
		Clients:       factory,
		Security:      security,
		MCP:           mcpCfg,
		Metrics:       obsLeaseMetrics{instruments: provider.Instruments()},
		Worktrees:     registry,
		LeaseStates:   leaseStates,
		BusyWorktrees: busyWorktrees,
		Quarantine:    quarantine,
	})
	d, err := newDaemon(daemonConfig{
		Logger:        logger,
		Discovery:     &hubWorkDiscovery{client: discoveryClients.hub},
		Worker:        worker,
		Status:        status,
		BusyWorktrees: busyWorktrees,
		MaxSessions:   cfg.MaxSessions,
		WaitSeconds:   defaultDaemonWaitSeconds,
		Quarantine:    quarantine,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	logger.Info("agent-node daemon started",
		"max_sessions", cfg.MaxSessions,
		"hub_url", cfg.HubURL,
		"state_dir", cfg.StateDir,
	)
	if err := d.Run(ctx); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	logger.Info("agent-node daemon stopped")
	_ = sandbox.CleanupPlatformSandbox()
	return 0
}
