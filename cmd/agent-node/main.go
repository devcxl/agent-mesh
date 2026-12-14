package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	toolv1connect "github.com/devcxl/agent-mesh/gen/proto/tool/v1/toolv1connect"
	"github.com/devcxl/agent-mesh/internal/node/lease"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
	"github.com/devcxl/agent-mesh/internal/node/worktreerestore"
)

// version is injected at build time: -ldflags "-X main.version=<version>".
var version = "dev"

// buildVersion prefers the ldflags version, then the module version recorded by
// debug.ReadBuildInfo, then "dev".
func buildVersion() string {
	if v := strings.TrimSpace(version); v != "" && v != "dev" {
		return v
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		if v := strings.TrimSpace(info.Main.Version); v != "" && v != "(devel)" {
			return v
		}
	}
	return version
}

func main() {
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "version", "--version", "-version":
			fmt.Println(buildVersion())
			return
		}
	}
	// Native Windows SCM mode. Only --run-service takes this path; normal console
	// runs never require the Service Control Manager.
	if handled, code := maybeRunWindowsService(os.Args[1:]); handled {
		os.Exit(code)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	os.Exit(run(ctx, os.Args[1:], os.Stderr))
}

func run(ctx context.Context, args []string, stderr io.Writer) int {
	startedAt := time.Now().UTC()
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	provider, logger, err := initTelemetry(ctx, "agent-node", logger)
	if err != nil {
		fmt.Fprintf(stderr, "error: init telemetry: %v\n", err)
		return 1
	}
	defer shutdownTelemetry(provider, logger)

	cfg, err := LoadConfig(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}
	if err := cfg.Validate(); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}
	if err := cfg.EnsureDirs(); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	security := sandbox.ProbeHostSecurity(cfg.WindowsAppContainer, cfg.WindowsAppContainerFallback)
	logWindowsSecurityPosture(logger, security)

	// A daemon owns no single session/worktree and discovers work for its
	// device, so it takes a separate path before the per-worktree lock/token.
	if cfg.Daemon {
		return runDaemon(ctx, cfg, stderr, logger, provider, security)
	}

	ownerID, err := lease.NewOwnerID()
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	// Process-unique local worktree lock: rejects a second agent-node on the same worktree.
	localLock, err := lease.AcquireLocal(cfg.LockPath())
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer func() { _ = localLock.Release() }()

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

	interceptor := &authInterceptor{token: cfg.Token, workspaceID: cfg.Workspace}
	hubClient := hubv1connect.NewHubControlServiceClient(httpClient, cfg.HubURL, connect.WithInterceptors(interceptor))
	// Long-lived streams share the transport but not the unary total timeout.
	streamClient := newStreamingHTTPClient(httpClient)
	streamHubClient := hubv1connect.NewHubControlServiceClient(streamClient, cfg.HubURL, connect.WithInterceptors(interceptor))
	approvalClient := hubv1connect.NewApprovalServiceClient(httpClient, cfg.HubURL, connect.WithInterceptors(interceptor))
	checkpointClient := hubv1connect.NewCheckpointServiceClient(httpClient, cfg.HubURL, connect.WithInterceptors(interceptor))
	builtinClient := toolv1connect.NewBuiltinToolServiceClient(httpClient, cfg.HubURL, connect.WithInterceptors(interceptor))

	// Opt-in inbound A2A delegation endpoint (#21). Disabled unless
	// AGENT_MESH_A2A_LISTEN is set.
	a2aShutdown, err := startA2AListener(ctx, cfg, httpClient, interceptor, logger)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), a2aShutdownTimeout)
		defer cancel()
		if err := a2aShutdown(shutdownCtx); err != nil {
			logger.Warn("a2a shutdown failed", "err", err)
		}
	}()

	// MCP catalog is loaded before reporting builtin keys so MCP-only nodes are accurate.
	mcpCfg, err := cfg.LoadMCPConfig()
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	tooling, err := buildNodeTooling(ctx, cfg.WorktreeDir, mcpCfg, security)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	defer func() { _ = tooling.Close() }()

	if err := reportDeviceEndpoints(ctx, hubClient, cfg.ProtocolVersion, tooling.builtinKeys); err != nil {
		fmt.Fprintf(stderr, "error: report device endpoints: %v\n", err)
		return 1
	}

	// Lease loss cancels only the turn, not the process: the node still needs to
	// finish the session with an aborted status over the control plane.
	turnCtx, cancelTurn := context.WithCancel(ctx)
	defer cancelTurn()

	leaseStates := newLeaseStateTracker()
	store := newStatusStore(StatusSnapshot{
		NodeID:          cfg.NodeID,
		Version:         buildVersion(),
		Protocol:        cfg.ProtocolVersion,
		ProtocolVersion: cfg.ProtocolVersion,
		SessionID:       cfg.SessionID,
		WorktreeID:      cfg.WorktreeID,
		WorkspaceID:     cfg.Workspace,
		LeaseOwnerID:    ownerID,
		LeaseSessionID:  cfg.SessionID,
		FencingToken:    0,
		State:           string(runtime.StatePrepareContext),
		StartedAt:       startedAt,
	}, time.Now)
	gate := newWorktreeGate()
	initialRelease, err := gate.BeginExecution(ctx)
	if err != nil {
		fmt.Fprintf(stderr, "error: acquire worktree execution gate: %v\n", err)
		return 1
	}
	defer func() {
		if initialRelease != nil {
			initialRelease()
		}
	}()
	guard, err := lease.NewGuard(lease.Config{
		Client:                  &leaseAdapter{client: hubClient},
		WorktreeID:              cfg.WorktreeID,
		SessionID:               cfg.SessionID,
		OwnerID:                 ownerID,
		LeaseSeconds:            cfg.LeaseSeconds,
		ExecutionTimeoutSeconds: cfg.ExecutionTimeoutSeconds,
		OnError: func(err error) {
			logger.Warn("lease heartbeat failed", "err", err)
		},
		OnLeaseLost: func(err error) {
			logger.Error("worktree lease lost; cancelling turn", "err", err)
			cancelTurn()
		},
		OnLeaseChange: func(snapshot lease.Snapshot) {
			leaseStates.Update(snapshot)
			if snapshot.Held {
				store.SetFencing(snapshot.FencingToken)
			} else {
				store.SetFencing(0)
			}
		},
		Metrics: obsLeaseMetrics{instruments: provider.Instruments()},
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: init lease guard: %v\n", err)
		return 1
	}
	// If this process is restarting while a durable approval batch is pending
	// (or its decision landed while no node was running), prime the guard with
	// the session's current epoch so the fenced acquire reattaches instead of
	// failing stale_fencing_token.
	resumeCtx, cancelResume := context.WithTimeout(ctx, 30*time.Second)
	resumeEpoch, err := approvalResumeEpoch(resumeCtx,
		&historyAdapter{client: streamHubClient, sessionID: cfg.SessionID},
		newApprovalAdapter(approvalClient, cfg.Workspace, cfg.SessionID),
	)
	cancelResume()
	if err != nil {
		fmt.Fprintf(stderr, "error: inspect approval resume state: %v\n", err)
		return 1
	}
	if resumeEpoch > 0 {
		if err := guard.ExpectFencingToken(resumeEpoch); err != nil {
			fmt.Fprintf(stderr, "error: prime approval resume epoch: %v\n", err)
			return 1
		}
		logger.Info("reattaching to durable approval pause", "fencing_token", resumeEpoch)
	}
	// Acquire starts the heartbeat automatically; re-acquisition after an
	// approval pause therefore resumes renewals.
	if _, err := guard.Acquire(ctx); err != nil {
		fmt.Fprintf(stderr, "error: acquire worktree lease: %v\n", err)
		return 1
	}
	defer func() { _ = guard.Release(context.Background()) }()
	defer guard.StopHeartbeat()
	heartbeat := newSessionHeartbeat(hubClient, cfg.SessionID, ownerID, logger)
	heartbeat.Start(ctx)
	defer heartbeat.Stop()

	restoreStore, err := worktreerestore.OpenStore(filepath.Join(cfg.StateDir, "restore-state"))
	if err != nil {
		fmt.Fprintf(stderr, "error: worktree restore state: %v\n", err)
		return 1
	}
	restoreService := newWorktreeRestoreService(worktreeRestoreConfig{
		Store:            restoreStore,
		Resolver:         newLeaseAwareSingleResolver(cfg.WorktreeID, cfg.WorktreeDir, cfg.SessionID, leaseStates),
		Logger:           logger,
		AcquireExclusion: gate.RestoreExclusion(),
	})
	if err := restoreService.ReconcileInterrupted(ctx); err != nil {
		logger.Warn("reconcile interrupted restores failed", "err", err)
	}
	listener, err := ListenLocal(cfg.SocketPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: local service listener: %v\n", err)
		return 1
	}
	service := newLocalService(listener, localToken, store)
	service.SetRestoreService(restoreService)
	service.Start()
	defer func() { _ = service.Close() }()
	stopWGReporter := startWGHandshakeReporter(ctx, newHandshakeProbe(cfg), store, logger)
	defer stopWGReporter()

	engine, err := newHubEngine(ctx, hubEngineConfig{
		SessionID:        uuid.MustParse(cfg.SessionID),
		WorkspaceID:      uuid.MustParse(cfg.Workspace),
		WorktreeID:       uuid.MustParse(cfg.WorktreeID),
		ModelID:          cfg.ModelID,
		SystemPrompt:     cfg.SystemPrompt,
		StateDir:         cfg.StateDir,
		HubClient:        hubClient,
		StreamHubClient:  streamHubClient,
		ApprovalClient:   approvalClient,
		CheckpointClient: checkpointClient,
		BuiltinClient:    builtinClient,
		Guard:            guard,
		Security:         security,
		Tooling:          tooling,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: init runtime: %v\n", err)
		return 1
	}

	runnerRelease := initialRelease
	initialRelease = nil
	runner := newSessionRunner(sessionRunnerConfig{
		Engine:                  engine,
		Control:                 &hubTurnControl{client: hubClient, sessionID: cfg.SessionID},
		Lease:                   guard,
		Heartbeat:               heartbeat,
		Store:                   store,
		Logger:                  logger,
		Follow:                  cfg.Follow,
		MaxTurns:                cfg.MaxTurns,
		Gate:                    gate,
		InitialExecutionRelease: runnerRelease,
	})
	if err := runner.Run(turnCtx); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

func reportDeviceEndpoints(ctx context.Context, client hubv1connect.HubControlServiceClient, protocolVersion string, builtinKeys []string) error {
	callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, err := client.ReportDeviceEndpoints(callCtx, connect.NewRequest(&hubv1.ReportDeviceEndpointsRequest{
		ProtocolVersion:      protocolVersion,
		SupportedBuiltinKeys: append([]string(nil), builtinKeys...),
		IdempotencyKey:       "report-" + uuid.New().String(),
	}))
	return err
}
