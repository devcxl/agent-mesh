package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/gen/proto/admin/v1/adminv1connect"
)

func runAgentCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Usage: agent-cli agent <list|get|create|update|delete> [flags]")
		return flag.ErrHelp
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "help", "-h", "--help":
		fmt.Fprintln(stdout, "Usage: agent-cli agent <list|get|create|update|delete> [flags]")
		return nil
	case "list", "ls":
		return runAgentList(ctx, rest, stdout, stderr)
	case "get":
		return runAgentGet(ctx, rest, stdout, stderr)
	case "create":
		return runAgentCreate(ctx, rest, stdout, stderr)
	case "update":
		return runAgentUpdate(ctx, rest, stdout, stderr)
	case "delete", "rm":
		return runAgentDelete(ctx, rest, stdout, stderr)
	default:
		return fmt.Errorf("unknown agent subcommand %q (expected list, get, create, update, or delete)", sub)
	}
}

type agentClientParams struct {
	client      adminv1connect.AdminServiceClient
	workspaceID string
	timeout     time.Duration
	json        bool
}

func resolveAgentClient(g globalOpts) (agentClientParams, error) {
	hubURL, token, wsID, _, _, err := resolveClientParams(g)
	if err != nil {
		return agentClientParams{}, err
	}
	if token == "" {
		return agentClientParams{}, errors.New("missing access token")
	}
	if wsID == "" {
		return agentClientParams{}, errors.New("--workspace (or AGENT_MESH_WORKSPACE_ID) is required")
	}
	return agentClientParams{
		client:      newAdminClient(hubURL, token, wsID, g.Timeout),
		workspaceID: wsID,
		timeout:     g.Timeout,
		json:        g.JSON,
	}, nil
}

func runAgentList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("agent list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var g globalOpts
	bindGlobalFlags(fs, &g)
	var (
		includeGlobal bool
		limit         int
		offset        int
	)
	fs.BoolVar(&includeGlobal, "include-global", true, "Include global agents")
	fs.IntVar(&limit, "limit", 50, "Page size (max 200)")
	fs.IntVar(&offset, "offset", 0, "Zero-based row offset")
	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}
	params, err := resolveAgentClient(g)
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, params.timeout)
	defer cancel()
	resp, err := params.client.ListAgents(callCtx, connect.NewRequest(&adminv1.ListAgentsRequest{
		WorkspaceId:   params.workspaceID,
		IncludeGlobal: &includeGlobal,
		Limit:         int32(limit),
		Offset:        int32(offset),
	}))
	if err != nil {
		return err
	}
	if params.json {
		return printProtoJSON(stdout, resp.Msg)
	}
	for _, agent := range resp.Msg.GetAgents() {
		scope := "workspace"
		if agent.GetWorkspaceId() == "" {
			scope = "global"
		}
		fmt.Fprintf(stdout, "%s\t%s\trole=%s\tmodel=%s\tdefault=%t\tbudget=%s\tscope=%s\ttools=%s\n",
			agent.GetId(), agent.GetName(), agent.GetRoleType(), agent.GetModelId(),
			agent.GetIsDefault(), agent.GetDefaultBudgetUsd(), scope,
			strings.Join(agent.GetToolKeys(), ","))
	}
	fmt.Fprintf(stdout, "total=%d\n", resp.Msg.GetTotalCount())
	return nil
}

func runAgentGet(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("agent get", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var g globalOpts
	bindGlobalFlags(fs, &g)
	var agentID string
	fs.StringVar(&agentID, "agent-id", "", "Agent UUID")
	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}
	if strings.TrimSpace(agentID) == "" {
		return errors.New("--agent-id is required")
	}
	params, err := resolveAgentClient(g)
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, params.timeout)
	defer cancel()
	resp, err := params.client.GetAgent(callCtx, connect.NewRequest(&adminv1.GetAgentRequest{
		WorkspaceId: params.workspaceID,
		AgentId:     agentID,
	}))
	if err != nil {
		return err
	}
	if params.json {
		return printProtoJSON(stdout, resp.Msg)
	}
	printAgentDetail(stdout, resp.Msg.GetAgent())
	return nil
}

func printAgentDetail(w io.Writer, agent *adminv1.AgentDetail) {
	if agent == nil {
		return
	}
	fmt.Fprintf(w, "id=%s\nname=%s\nrole_type=%s\nmodel_id=%s\nmodel=%s\nis_default=%t\nmax_steps=%d\ndefault_budget_usd=%s\nsystem_prompt=%s\n",
		agent.GetId(), agent.GetName(), agent.GetRoleType(), agent.GetModelId(),
		agent.GetModelDisplayName(), agent.GetIsDefault(), agent.GetMaxSteps(),
		agent.GetDefaultBudgetUsd(), agent.GetSystemPrompt())
	for _, tool := range agent.GetTools() {
		fmt.Fprintf(w, "tool=%s\tpolicy=%s\trules=%s\n",
			tool.GetBuiltinKey(), tool.GetApprovalPolicy(), tool.GetPolicyRulesJson())
	}
}

func parseAgentToolFlags(values []string) ([]*adminv1.AgentToolGrantInput, error) {
	out := make([]*adminv1.AgentToolGrantInput, 0, len(values))
	for _, raw := range values {
		entry := strings.TrimSpace(raw)
		if entry == "" {
			continue
		}
		key := entry
		policy := ""
		if idx := strings.Index(entry, ":"); idx >= 0 {
			key = strings.TrimSpace(entry[:idx])
			policy = strings.TrimSpace(entry[idx+1:])
		}
		if key == "" {
			return nil, fmt.Errorf("invalid --tool value %q (expected builtin_key[:policy])", raw)
		}
		out = append(out, &adminv1.AgentToolGrantInput{BuiltinKey: key, ApprovalPolicy: policy})
	}
	return out, nil
}

func readPromptFlag(prompt, promptFile string) (string, error) {
	if strings.TrimSpace(promptFile) == "" {
		return prompt, nil
	}
	data, err := os.ReadFile(promptFile)
	if err != nil {
		return "", fmt.Errorf("read --prompt-file: %w", err)
	}
	return string(data), nil
}

type stringListFlag []string

func (f *stringListFlag) String() string { return strings.Join(*f, ",") }
func (f *stringListFlag) Set(v string) error {
	*f = append(*f, v)
	return nil
}

func runAgentCreate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("agent create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var g globalOpts
	bindGlobalFlags(fs, &g)
	var (
		name, role, modelID       string
		systemPrompt, promptFile  string
		modelParams, memoryPolicy string
		maxSteps                  int
		budget                    string
		isDefault                 bool
		toolFlags                 stringListFlag
	)
	fs.StringVar(&name, "name", "", "Agent name (required)")
	fs.StringVar(&role, "role", "primary", "Role type: primary, subagent, reviewer")
	fs.StringVar(&modelID, "model-id", "", "Model UUID (required)")
	fs.StringVar(&systemPrompt, "system-prompt", "", "System prompt")
	fs.StringVar(&promptFile, "prompt-file", "", "Read system prompt from file")
	fs.StringVar(&modelParams, "model-params-json", "", "model_params JSON object")
	fs.StringVar(&memoryPolicy, "memory-policy-json", "", "memory_policy JSON object")
	fs.IntVar(&maxSteps, "max-steps", 0, "Max steps (1-200, default 30)")
	fs.StringVar(&budget, "budget", "", "Default budget USD (e.g. 3.000000)")
	fs.BoolVar(&isDefault, "default", false, "Make this the workspace default agent")
	fs.Var(&toolFlags, "tool", "Tool grant builtin_key[:approval_policy] (repeatable)")
	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}
	if strings.TrimSpace(name) == "" {
		return errors.New("--name is required")
	}
	if strings.TrimSpace(modelID) == "" {
		return errors.New("--model-id is required")
	}
	prompt, err := readPromptFlag(systemPrompt, promptFile)
	if err != nil {
		return err
	}
	tools, err := parseAgentToolFlags(toolFlags)
	if err != nil {
		return err
	}
	params, err := resolveAgentClient(g)
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, params.timeout)
	defer cancel()
	resp, err := params.client.CreateAgent(callCtx, connect.NewRequest(&adminv1.CreateAgentRequest{
		WorkspaceId:      params.workspaceID,
		Name:             name,
		RoleType:         role,
		ModelId:          modelID,
		SystemPrompt:     prompt,
		ModelParamsJson:  modelParams,
		MemoryPolicyJson: memoryPolicy,
		MaxSteps:         int32(maxSteps),
		DefaultBudgetUsd: budget,
		IsDefault:        isDefault,
		Tools:            tools,
	}))
	if err != nil {
		return err
	}
	if params.json {
		return printProtoJSON(stdout, resp.Msg)
	}
	fmt.Fprintln(stdout, "Created agent")
	printAgentDetail(stdout, resp.Msg.GetAgent())
	return nil
}

func runAgentUpdate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("agent update", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var g globalOpts
	bindGlobalFlags(fs, &g)
	var (
		agentID                   string
		name, role, modelID       string
		systemPrompt, promptFile  string
		modelParams, memoryPolicy string
		maxSteps                  int
		budget                    string
		isDefault, noDefault      bool
		clearTools                bool
		toolFlags                 stringListFlag
	)
	fs.StringVar(&agentID, "agent-id", "", "Agent UUID (required)")
	fs.StringVar(&name, "name", "", "Agent name")
	fs.StringVar(&role, "role", "", "Role type: primary, subagent, reviewer")
	fs.StringVar(&modelID, "model-id", "", "Model UUID")
	fs.StringVar(&systemPrompt, "system-prompt", "", "System prompt")
	fs.StringVar(&promptFile, "prompt-file", "", "Read system prompt from file")
	fs.StringVar(&modelParams, "model-params-json", "", "model_params JSON object")
	fs.StringVar(&memoryPolicy, "memory-policy-json", "", "memory_policy JSON object")
	fs.IntVar(&maxSteps, "max-steps", 0, "Max steps (1-200)")
	fs.StringVar(&budget, "budget", "", "Default budget USD")
	fs.BoolVar(&isDefault, "default", false, "Make this the workspace default agent")
	fs.BoolVar(&noDefault, "no-default", false, "Clear the workspace default flag")
	fs.Var(&toolFlags, "tool", "Tool grant builtin_key[:approval_policy] (repeatable; replaces tools)")
	fs.BoolVar(&clearTools, "clear-tools", false, "Remove all tool grants")
	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}
	if strings.TrimSpace(agentID) == "" {
		return errors.New("--agent-id is required")
	}
	visited := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { visited[f.Name] = true })
	if visited["default"] && visited["no-default"] {
		return errors.New("--default and --no-default cannot be combined")
	}
	if len(toolFlags) > 0 && clearTools {
		return errors.New("--tool and --clear-tools cannot be combined")
	}
	params, err := resolveAgentClient(g)
	if err != nil {
		return err
	}
	req := &adminv1.UpdateAgentRequest{
		WorkspaceId: params.workspaceID,
		AgentId:     agentID,
	}
	if visited["name"] {
		req.Name = &name
	}
	if visited["role"] {
		req.RoleType = &role
	}
	if visited["model-id"] {
		req.ModelId = &modelID
	}
	if visited["system-prompt"] || visited["prompt-file"] {
		prompt, err := readPromptFlag(systemPrompt, promptFile)
		if err != nil {
			return err
		}
		req.SystemPrompt = &prompt
	}
	if visited["model-params-json"] {
		req.ModelParamsJson = &modelParams
	}
	if visited["memory-policy-json"] {
		req.MemoryPolicyJson = &memoryPolicy
	}
	if visited["max-steps"] {
		v := int32(maxSteps)
		req.MaxSteps = &v
	}
	if visited["budget"] {
		req.DefaultBudgetUsd = &budget
	}
	if visited["default"] {
		v := isDefault
		req.IsDefault = &v
	}
	if visited["no-default"] && noDefault {
		v := false
		req.IsDefault = &v
	}
	if len(toolFlags) > 0 || clearTools {
		tools, err := parseAgentToolFlags(toolFlags)
		if err != nil {
			return err
		}
		req.Tools = tools
		req.ReplaceTools = true
	}
	callCtx, cancel := context.WithTimeout(ctx, params.timeout)
	defer cancel()
	resp, err := params.client.UpdateAgent(callCtx, connect.NewRequest(req))
	if err != nil {
		return err
	}
	if params.json {
		return printProtoJSON(stdout, resp.Msg)
	}
	fmt.Fprintln(stdout, "Updated agent")
	printAgentDetail(stdout, resp.Msg.GetAgent())
	return nil
}

func runAgentDelete(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("agent delete", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var g globalOpts
	bindGlobalFlags(fs, &g)
	var (
		agentID string
		yes     bool
	)
	fs.StringVar(&agentID, "agent-id", "", "Agent UUID (required)")
	fs.BoolVar(&yes, "yes", false, "Confirm deletion")
	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}
	if strings.TrimSpace(agentID) == "" {
		return errors.New("--agent-id is required")
	}
	if !yes {
		return errors.New("refusing to delete an agent without --yes")
	}
	params, err := resolveAgentClient(g)
	if err != nil {
		return err
	}
	callCtx, cancel := context.WithTimeout(ctx, params.timeout)
	defer cancel()
	resp, err := params.client.DeleteAgent(callCtx, connect.NewRequest(&adminv1.DeleteAgentRequest{
		WorkspaceId: params.workspaceID,
		AgentId:     agentID,
	}))
	if err != nil {
		return err
	}
	if params.json {
		return printProtoJSON(stdout, resp.Msg)
	}
	fmt.Fprintf(stdout, "Deleted=%v\n", resp.Msg.GetDeleted())
	return nil
}
