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
	"github.com/devcxl/agent-mesh/internal/node/lease"
	"github.com/devcxl/agent-mesh/internal/node/policy"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
	"github.com/devcxl/agent-mesh/internal/node/toolhost/local"
	"github.com/devcxl/agent-mesh/internal/node/toolhost/mcp"
	"github.com/devcxl/agent-mesh/internal/protocol"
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
	mcpHost := mcp.NewHost(mcp.HostConfig{DefaultTimeout: 30 * time.Second})
	defer func() { _ = mcpHost.Close() }()
	for _, serverCfg := range mcpCfg.Servers {
		if err := mcpHost.AddServer(serverCfg); err != nil {
			fmt.Fprintf(stderr, "error: mcp server %q: %v\n", serverCfg.Name, err)
			return 1
		}
	}

	root, err := policy.OpenRoot(cfg.WorktreeDir)
	if err != nil {
		fmt.Fprintf(stderr, "error: open worktree root: %v\n", err)
		return 1
	}
	defer func() { _ = root.Close() }()
	policyEngine := policy.NewEngine(root, policy.PolicyRuleBased, nil)
	registry, err := local.NewRegistry(local.ExecEnv{
		WorktreeDir:     cfg.WorktreeDir,
		Root:            root,
		Policy:          policyEngine,
		Sandbox:         sandbox.DefaultRunner(),
		SandboxConfig:   sandbox.Config{WorktreeDir: cfg.WorktreeDir},
		Redactor:        protocol.DefaultRedactor,
		WindowsSecurity: security,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: init local tools: %v\n", err)
		return 1
	}
	defer func() { _ = registry.Close() }()

	toolDefs, mcpTools, builtinKeys, err := buildTools(ctx, registry, mcpHost, mcpCfg.Servers)
	if err != nil {
		fmt.Fprintf(stderr, "error: discover tools: %v\n", err)
		return 1
	}

	if err := reportDeviceEndpoints(ctx, hubClient, cfg.ProtocolVersion, builtinKeys); err != nil {
		fmt.Fprintf(stderr, "error: report device endpoints: %v\n", err)
		return 1
	}

	// Lease loss cancels only the turn, not the process: the node still needs to
	// finish the session with an aborted status over the control plane.
	turnCtx, cancelTurn := context.WithCancel(ctx)
	defer cancelTurn()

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
		Metrics: obsLeaseMetrics{instruments: provider.Instruments()},
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: init lease guard: %v\n", err)
		return 1
	}
	// Acquire starts the heartbeat automatically; re-acquisition after an
	// approval pause therefore resumes renewals.
	if _, err := guard.Acquire(ctx); err != nil {
		fmt.Fprintf(stderr, "error: acquire worktree lease: %v\n", err)
		return 1
	}
	defer func() { _ = guard.Release(context.Background()) }()
	defer guard.StopHeartbeat()
	stopSessionHeartbeat := startSessionHeartbeat(ctx, hubClient, cfg.SessionID, ownerID, logger)
	defer stopSessionHeartbeat()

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
		FencingToken:    guard.FencingToken(),
		State:           string(runtime.StatePrepareContext),
		StartedAt:       startedAt,
	}, time.Now)
	listener, err := ListenLocal(cfg.SocketPath)
	if err != nil {
		fmt.Fprintf(stderr, "error: local service listener: %v\n", err)
		return 1
	}
	service := newLocalService(listener, localToken, store)
	service.Start()
	defer func() { _ = service.Close() }()
	stopWGReporter := startWGHandshakeReporter(ctx, newHandshakeProbe(cfg), store, logger)
	defer stopWGReporter()

	engine, err := runtime.NewEngine(runtime.Config{
		SessionID:    uuid.MustParse(cfg.SessionID),
		WorkspaceID:  uuid.MustParse(cfg.Workspace),
		WorktreeID:   uuid.MustParse(cfg.WorktreeID),
		ModelID:      cfg.ModelID,
		SystemPrompt: cfg.SystemPrompt,
		ToolDefs:     toolDefs,
		History:      &historyAdapter{client: streamHubClient, sessionID: cfg.SessionID},
		LLM:          &llmAdapter{client: streamHubClient, modelID: cfg.ModelID},
		Sink:         &blockSinkAdapter{client: hubClient, sessionID: cfg.SessionID, prefix: "node-" + cfg.SessionID + "-", fencingFn: guard.FencingToken},
		Lease:        guard,
		Policy:       &policyAdapter{engine: policyEngine, security: security},
		ToolExec:     &toolExecutorAdapter{local: registry, mcpHost: mcpHost, mcpTools: mcpTools},
		Trees:        &treeAdapter{dir: cfg.WorktreeDir},
		Checkpoints:  &checkpointAdapter{client: checkpointClient, workspaceID: cfg.Workspace, sessionID: cfg.SessionID, worktreeID: cfg.WorktreeID, fencingFn: guard.FencingToken},
		Approvals:    newApprovalAdapter(approvalClient, cfg.Workspace, cfg.SessionID),
		Control:      &controlAdapter{client: hubClient},
		// Deterministic compaction summary by default. Swap in
		// runtime.LLMSummarizer{Client: ...} when a single-shot completion
		// client is available; it falls back to the deterministic summary.
		Summarizer:   runtime.SummarizerFunc(runtime.SummarizeDeterministic),
		Compaction:   runtime.CompactionOptions{MaxMessages: 80, KeepMessages: 40, MinTurns: 2},
		RingCapacity: 512,
	})
	if err != nil {
		fmt.Fprintf(stderr, "error: init runtime: %v\n", err)
		return 1
	}

	result, runErr := engine.RunTurn(turnCtx, runtime.TurnInput{})
	if runErr != nil {
		store.SetState(string(runtime.StateFailed), runErr)
		status := "failed"
		if turnCtx.Err() != nil {
			status = "aborted"
		}
		finishCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = engine.Finish(finishCtx, status, runErr.Error())
		fmt.Fprintf(stderr, "error: run turn: %v\n", runErr)
		return 1
	}
	store.SetFencing(guard.FencingToken())
	store.SetState(string(result.State), nil)
	if _, err := engine.Finish(ctx, "completed", "turn complete"); err != nil {
		fmt.Fprintf(stderr, "error: session finish: %v\n", err)
		return 1
	}
	logger.Info("turn complete", "message_id", result.MessageID.String(), "rounds", result.Rounds)
	return 0
}

func buildTools(
	ctx context.Context,
	registry *local.Registry,
	host *mcp.Host,
	servers []mcp.ServerConfig,
) ([]runtime.ToolDefinition, map[string]mcpToolRef, []string, error) {
	var (
		defs    []runtime.ToolDefinition
		mcpRefs = make(map[string]mcpToolRef)
		builtin []string
	)
	for _, tool := range registry.List() {
		builtin = append(builtin, tool.Name())
		defs = append(defs, runtime.ToolDefinition{
			Name:            tool.Name(),
			Description:     tool.Description(),
			InputSchemaJSON: string(tool.InputSchema()),
		})
	}
	for _, serverCfg := range servers {
		tools, err := host.ListTools(ctx, serverCfg.Name)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("server %q: %w", serverCfg.Name, err)
		}
		for _, tool := range tools {
			name := "mcp__" + sanitizeToolSegment(serverCfg.Name) + "__" + sanitizeToolSegment(tool.Name)
			mcpRefs[name] = mcpToolRef{server: serverCfg.Name, tool: tool.Name}
			schema := string(tool.InputSchema)
			if strings.TrimSpace(schema) == "" {
				schema = "{}"
			}
			defs = append(defs, runtime.ToolDefinition{
				Name:            name,
				Description:     tool.Description,
				InputSchemaJSON: schema,
			})
		}
	}
	return defs, mcpRefs, builtin, nil
}

func sanitizeToolSegment(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-', r == '.':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	out := b.String()
	if len(out) > 40 {
		out = out[:40]
	}
	return out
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

func startSessionHeartbeat(ctx context.Context, client hubv1connect.HubControlServiceClient, sessionID, ownerID string, logger *slog.Logger) func() {
	hbCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				callCtx, callCancel := context.WithTimeout(hbCtx, 10*time.Second)
				_, err := client.SessionHeartbeat(callCtx, connect.NewRequest(&hubv1.SessionHeartbeatRequest{
					SessionId:    sessionID,
					LeaseOwnerId: ownerID,
				}))
				callCancel()
				if err != nil {
					logger.Warn("session heartbeat failed", "err", err)
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}
