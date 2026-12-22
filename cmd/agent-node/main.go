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
	"github.com/devcxl/agent-mesh/internal/obs"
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
	return runWithIO(ctx, args, os.Stdout, stderr)
}

func printRootUsage(w io.Writer) {
	fmt.Fprint(w, `agent-node - Agent-Mesh node runtime

Usage:
  agent-node setup [flags]       One-command onboarding: login/enroll, worktree, config, daemon
  agent-node status [flags]      Read local /v1/status from the running daemon/node
  agent-node doctor [flags]      Diagnose config, token/key modes, worktrees, Hub, sandbox, restore
  agent-node [runtime flags]     Run the node using flags/env/config
  agent-node version             Print the build version

Primary onboarding:
  agent-node setup --hub https://hub.example.com
  agent-node setup --hub http://127.0.0.1:8443 --internal-url http://127.0.0.1:7443
  agent-node setup --hub https://hub.example.com --enroll-token <token> --no-run
  sudo agent-node setup --hub https://hub.example.com --system

With no runtime arguments (or only --config PATH), agent-node runs using the
config file (default $XDG_CONFIG_HOME/agent-mesh/node.json, 0600 non-secret).
Precedence for runtime settings: explicit CLI flag > environment variable >
config file > built-in default. Secrets live only in separate 0600 token/key
files referenced by config, never in the JSON config or logs.

Common runtime flags (run 'agent-node --daemon --help' style is flag-driven):
  --config PATH        Non-secret node config JSON
  --hub-url URL        Hub internal control-plane URL
  --token-file PATH    Device token file (0600)
  --workspace-id UUID  Workspace UUID (single-session mode)
  --session-id UUID    Session UUID (single-session mode)
  --worktree-id UUID   Worktree UUID (single-session mode)
  --worktree-dir PATH  Local worktree directory
  --daemon             Resident multi-session worker (WaitForWork)
  --max-sessions N     Concurrent daemon sessions (1-64, default 4)
  --follow             Single-session multi-turn follow mode

Subcommand help:
  agent-node setup --help
  agent-node status --help
  agent-node doctor --help
`)
}

func runWithIO(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "help", "-h", "--help":
			printRootUsage(stdout)
			return 0
		case "version", "--version", "-version", "-v":
			if len(args) == 1 {
				fmt.Fprintln(stdout, buildVersion())
				return 0
			}
		case "setup":
			cfgPath, err := runSetup(ctx, args[1:], stdout, stderr)
			if err != nil {
				if errors.Is(err, flag.ErrHelp) {
					return 0
				}
				fmt.Fprintf(stderr, "error: %v\n", err)
				var argErr *setupArgumentError
				if errors.As(err, &argErr) {
					return 2
				}
				return 1
			}
			if cfgPath == "" {
				return 0
			}
			return runNodeRuntime(ctx, []string{"--config", cfgPath}, stderr)
		case "status":
			if err := runStatus(ctx, args[1:], stdout, stderr); err != nil {
				if errors.Is(err, flag.ErrHelp) {
					return 0
				}
				fmt.Fprintf(stderr, "error: %v\n", err)
				return 1
			}
			return 0
		case "doctor":
			if err := runDoctor(ctx, args[1:], stdout, stderr); err != nil {
				if errors.Is(err, flag.ErrHelp) {
					return 0
				}
				if errors.Is(err, errDoctorFailed) {
					return 1
				}
				fmt.Fprintf(stderr, "error: %v\n", err)
				return 2
			}
			return 0
		default:
			if !strings.HasPrefix(args[0], "-") {
				fmt.Fprintf(stderr, "unknown subcommand %q\n\n", args[0])
				printRootUsage(stderr)
				return 2
			}
		}
	}
	return runNodeRuntime(ctx, args, stderr)
}

func runNodeRuntime(ctx context.Context, args []string, stderr io.Writer) int {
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
		if !cfg.ConfigFileFound {
			fmt.Fprintln(stderr, "hint: run 'agent-node setup --hub <URL>' to write a config, or pass --hub-url/--token-file")
		}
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
	// Production builds fail closed when restore-state indicates an unresolved
	// restore for this worktree; they never execute destructive reconciliation.
	if err := checkSingleRestoreQuarantine(cfg); err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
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
	tracingInterceptor := obs.NewConnectClientInterceptor(provider.Tracer("agent-mesh/node/connect"))
	clientOpts := connect.WithInterceptors(tracingInterceptor, interceptor)
	hubClient := hubv1connect.NewHubControlServiceClient(httpClient, cfg.HubURL, clientOpts)
	// Long-lived streams share the transport but not the unary total timeout.
	streamClient := newStreamingHTTPClient(httpClient)
	streamHubClient := hubv1connect.NewHubControlServiceClient(streamClient, cfg.HubURL, clientOpts)
	approvalClient := hubv1connect.NewApprovalServiceClient(httpClient, cfg.HubURL, clientOpts)
	checkpointClient := hubv1connect.NewCheckpointServiceClient(httpClient, cfg.HubURL, clientOpts)
	builtinClient := toolv1connect.NewBuiltinToolServiceClient(httpClient, cfg.HubURL, clientOpts)

	// Opt-in inbound A2A delegation endpoint. Disabled unless
	// AGENT_MESH_A2A_LISTEN is set.
	a2aShutdown, err := startA2AListener(ctx, cfg, httpClient, []connect.Interceptor{tracingInterceptor, interceptor}, logger)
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
	tooling, err := buildNodeTooling(ctx, cfg.WorktreeDir, mcpCfg, security, nil)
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
	restoreService, initialRelease, err := prepareSingleExecution(ctx, cfg, logger, leaseStates, gate)
	if err != nil {
		fmt.Fprintf(stderr, "error: %v\n", err)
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
	heartbeat.configure(cfg.ExecutionTimeoutSeconds, guard.FencingToken)
	heartbeat.Start(ctx)
	defer heartbeat.Stop()

	listener, err := ListenLocal(cfg.SocketPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: local service listener: %v\n", err)
		return 1
	}
	service := newLocalService(listener, localToken, store)
	attachRestoreService(service, restoreService)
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

// prepareSingleExecution runs single/follow startup reconciliation while the
// execution gate and worktree lease are not yet held, then reserves the
// execution slot owned by the session runner. A reconciliation failure returns
// an error without acquiring an execution slot, so startup fails closed.
func prepareSingleExecution(ctx context.Context, cfg *Config, logger *slog.Logger, leaseStates *leaseStateTracker, gate *worktreeGate) (*worktreeRestoreService, func(), error) {
	restoreService, err := prepareSingleRestore(ctx, cfg, logger, leaseStates, gate)
	if err != nil {
		return nil, nil, fmt.Errorf("worktree restore state: %w", err)
	}
	release, err := gate.BeginExecution(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("acquire worktree execution gate: %w", err)
	}
	return restoreService, release, nil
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
