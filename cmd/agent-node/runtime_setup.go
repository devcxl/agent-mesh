package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"

	hubv1connect "github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	toolv1connect "github.com/devcxl/agent-mesh/gen/proto/tool/v1/toolv1connect"
	"github.com/devcxl/agent-mesh/internal/node/lease"
	"github.com/devcxl/agent-mesh/internal/node/policy"
	"github.com/devcxl/agent-mesh/internal/node/runtime"
	"github.com/devcxl/agent-mesh/internal/node/sandbox"
	"github.com/devcxl/agent-mesh/internal/node/toolhost/local"
	"github.com/devcxl/agent-mesh/internal/node/toolhost/mcp"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// nodeTooling is the per-worktree tool surface: the confined root, local tool
// registry, MCP host, and the advertised tool definitions. It is built once for
// a one-shot/follow node and once per daemon worker so concurrent sessions on
// different worktrees never share a path confinement.
type nodeTooling struct {
	root         *policy.RootConfiner
	policyEngine *policy.Engine
	registry     *local.Registry
	mcpHost      *mcp.Host
	toolDefs     []runtime.ToolDefinition
	mcpTools     map[string]mcpToolRef
	builtinKeys  []string
}

// buildNodeTooling opens the worktree root, constructs local tools, connects the
// configured MCP servers, and discovers the advertised tool definitions. A nil
// rugPull guard gives this tooling an isolated pin set; a daemon passes one
// process-lifetime guard so schema pins survive per-work-item rebuilds.
func buildNodeTooling(
	ctx context.Context,
	worktreeDir string,
	mcpCfg MCPConfig,
	security sandbox.HostSecurity,
	rugPull *mcp.RugPullGuard,
) (*nodeTooling, error) {
	root, err := policy.OpenRoot(worktreeDir)
	if err != nil {
		return nil, fmt.Errorf("open worktree root: %w", err)
	}
	policyEngine := policy.NewEngine(root, policy.PolicyRuleBased, nil)
	registry, err := local.NewRegistry(local.ExecEnv{
		WorktreeDir:     worktreeDir,
		Root:            root,
		Policy:          policyEngine,
		Sandbox:         sandbox.DefaultRunner(),
		SandboxConfig:   sandbox.Config{WorktreeDir: worktreeDir},
		Redactor:        protocol.DefaultRedactor,
		WindowsSecurity: security,
	})
	if err != nil {
		_ = root.Close()
		return nil, fmt.Errorf("init local tools: %w", err)
	}

	mcpHost := mcp.NewHost(mcp.HostConfig{DefaultTimeout: 30 * time.Second, Guard: rugPull})
	for _, serverCfg := range mcpCfg.Servers {
		if err := mcpHost.AddServer(serverCfg); err != nil {
			_ = mcpHost.Close()
			_ = registry.Close()
			_ = root.Close()
			return nil, fmt.Errorf("mcp server %q: %w", serverCfg.Name, err)
		}
	}

	toolDefs, mcpTools, builtinKeys, err := buildTools(ctx, registry, mcpHost, mcpCfg.Servers)
	if err != nil {
		_ = mcpHost.Close()
		_ = registry.Close()
		_ = root.Close()
		return nil, fmt.Errorf("discover tools: %w", err)
	}

	return &nodeTooling{
		root:         root,
		policyEngine: policyEngine,
		registry:     registry,
		mcpHost:      mcpHost,
		toolDefs:     toolDefs,
		mcpTools:     mcpTools,
		builtinKeys:  builtinKeys,
	}, nil
}

// Close releases every resource and runs the process-global platform sandbox
// cleanup. It is used by a one-shot/follow node and once at daemon shutdown.
func (t *nodeTooling) Close() error {
	if t == nil {
		return nil
	}
	var errs []error
	if t.mcpHost != nil {
		errs = append(errs, t.mcpHost.Close())
	}
	if t.registry != nil {
		errs = append(errs, t.registry.Close())
	}
	if t.root != nil {
		errs = append(errs, t.root.Close())
	}
	return errors.Join(errs...)
}

// CloseWorktree releases only per-worktree resources. It deliberately skips the
// process-global sandbox cleanup: a daemon runs several workers concurrently and
// must not revoke another worker's Windows AppContainer profile mid-turn.
func (t *nodeTooling) CloseWorktree() error {
	if t == nil {
		return nil
	}
	var errs []error
	if t.mcpHost != nil {
		errs = append(errs, t.mcpHost.Close())
	}
	if t.root != nil {
		errs = append(errs, t.root.Close())
	}
	return errors.Join(errs...)
}

// hubEngineConfig is the per-session wiring shared by the one-shot/follow node
// and every daemon worker.
type hubEngineConfig struct {
	SessionID    uuid.UUID
	WorkspaceID  uuid.UUID
	WorktreeID   uuid.UUID
	ModelID      string
	SystemPrompt string
	StateDir     string

	HubClient        hubv1connect.HubControlServiceClient
	StreamHubClient  hubv1connect.HubControlServiceClient
	ApprovalClient   hubv1connect.ApprovalServiceClient
	CheckpointClient hubv1connect.CheckpointServiceClient
	BuiltinClient    toolv1connect.BuiltinToolServiceClient

	Guard    *lease.Guard
	Security sandbox.HostSecurity
	Tooling  *nodeTooling
}

// sessionToolSurface is the per-session model tool surface: local/MCP tooling
// plus the Hub control-plane catalog authorized for this session/agent.
type sessionToolSurface struct {
	defs            []runtime.ToolDefinition
	toolScope       map[string]struct{}
	builtinPolicies map[string]string
	builtinRefs     map[string]builtinToolRef
}

func buildSessionToolSurface(
	ctx context.Context,
	baseDefs []runtime.ToolDefinition,
	client toolv1connect.BuiltinToolServiceClient,
	workspaceID, sessionID uuid.UUID,
) (sessionToolSurface, error) {
	catalog, err := discoverBuiltinTools(ctx, client, workspaceID, sessionID, baseDefs)
	if err != nil {
		return sessionToolSurface{}, err
	}
	defs := mergeToolDefs(baseDefs, catalog.defs)
	scope := make(map[string]struct{}, len(defs))
	for _, def := range defs {
		if name := strings.TrimSpace(def.Name); name != "" {
			scope[name] = struct{}{}
		}
	}
	return sessionToolSurface{
		defs:            defs,
		toolScope:       scope,
		builtinPolicies: catalog.policies,
		builtinRefs:     catalog.refs,
	}, nil
}

// newHubEngine builds the runtime engine from the shared per-worktree tooling
// and per-session Hub adapters. Built-in control-plane tools are discovered per
// engine/session so daemon workers never share another session's catalog.
func newHubEngine(ctx context.Context, cfg hubEngineConfig) (*runtime.Engine, error) {
	if cfg.Tooling == nil {
		return nil, fmt.Errorf("agent-node: tooling is required")
	}
	sessionID := cfg.SessionID.String()
	workspaceID := cfg.WorkspaceID.String()
	worktreeID := cfg.WorktreeID.String()
	repoDir := cfg.Tooling.root.RootDir()
	surface, err := buildSessionToolSurface(ctx, cfg.Tooling.toolDefs, cfg.BuiltinClient, cfg.WorkspaceID, cfg.SessionID)
	if err != nil {
		return nil, err
	}

	// Approved-tool execution claims are Hub-authoritative so a lost or rotated
	// node state_dir can never permit a duplicate side effect. A local journal
	// is deliberately not the authority for node executions.
	journal := newHubExecutionJournal(cfg.ApprovalClient, workspaceID, sessionID, func() int64 {
		if cfg.Guard == nil {
			return 0
		}
		return cfg.Guard.FencingToken()
	})
	return runtime.NewEngine(runtime.Config{
		SessionID:    cfg.SessionID,
		WorkspaceID:  cfg.WorkspaceID,
		WorktreeID:   cfg.WorktreeID,
		ModelID:      cfg.ModelID,
		SystemPrompt: cfg.SystemPrompt,
		ToolDefs:     surface.defs,
		History:      &historyAdapter{client: cfg.StreamHubClient, sessionID: sessionID},
		LLM:          &llmAdapter{client: cfg.StreamHubClient, modelID: cfg.ModelID},
		Sink: &blockSinkAdapter{
			client:    cfg.HubClient,
			sessionID: sessionID,
			prefix:    "node-" + sessionID + "-",
			fencingFn: cfg.Guard.FencingToken,
		},
		Lease: cfg.Guard,
		Policy: &policyAdapter{
			engine:          cfg.Tooling.policyEngine,
			security:        cfg.Security,
			toolScope:       surface.toolScope,
			builtinPolicies: surface.builtinPolicies,
		},
		ToolExec: &toolExecutorAdapter{
			local:         cfg.Tooling.registry,
			mcpHost:       cfg.Tooling.mcpHost,
			mcpTools:      cfg.Tooling.mcpTools,
			builtins:      surface.builtinRefs,
			builtinClient: cfg.BuiltinClient,
			sessionID:     sessionID,
			fencingFn:     cfg.Guard.FencingToken,
		},
		Trees:       &treeAdapter{dir: repoDir},
		Checkpoints: &checkpointAdapter{client: cfg.CheckpointClient, workspaceID: workspaceID, sessionID: sessionID, worktreeID: worktreeID, repoDir: repoDir, fencingFn: cfg.Guard.FencingToken},
		Approvals:   newApprovalAdapterWithHub(cfg.ApprovalClient, cfg.HubClient, workspaceID, sessionID),
		Journal:     journal,
		Control:     &controlAdapter{client: cfg.HubClient},
		// Deterministic compaction summary by default. Swap in
		// runtime.LLMSummarizer{Client: ...} when a single-shot completion
		// client is available; it falls back to the deterministic summary.
		Summarizer:   runtime.SummarizerFunc(runtime.SummarizeDeterministic),
		Compaction:   runtime.CompactionOptions{MaxMessages: 80, KeepMessages: 40, MinTurns: 2},
		RingCapacity: 512,
	})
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
