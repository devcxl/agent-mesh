package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"connectrpc.com/connect"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
)

func runWorkspaceCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Usage: agent-cli workspace <create|list|use> [flags]")
		return flag.ErrHelp
	}

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "help", "-h", "--help":
		fmt.Fprintln(stdout, "Usage: agent-cli workspace <create|list|use> [flags]")
		return nil
	case "create":
		return runWorkspaceCreate(ctx, rest, stdout, stderr)
	case "list", "ls":
		return runWorkspaceList(ctx, rest, stdout, stderr)
	case "use":
		return runWorkspaceUse(ctx, rest, stdout, stderr)
	default:
		return fmt.Errorf("unknown workspace subcommand %q (expected create, list, or use)", sub)
	}
}

func runWorkspaceCreate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("workspace create", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var g globalOpts
	bindGlobalFlags(fs, &g)

	var (
		name          string
		mode          string
		description   string
		repoURL       string
		defaultBranch string
		monthlyBudget string
		maxSessions   int
	)
	fs.StringVar(&name, "name", "", "Workspace name")
	fs.StringVar(&mode, "mode", "personal", "Workspace mode: personal or team")
	fs.StringVar(&description, "description", "", "Workspace description")
	fs.StringVar(&repoURL, "repo-url", "", "Repository URL")
	fs.StringVar(&defaultBranch, "default-branch", "main", "Default Git branch")
	fs.StringVar(&monthlyBudget, "monthly-budget", "", "Monthly USD budget (fixed-point, e.g. 100.000000)")
	fs.IntVar(&maxSessions, "max-sessions", 10, "Maximum concurrent sessions (1-200)")

	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}
	if strings.TrimSpace(name) == "" {
		return errors.New("--name is required")
	}

	wsMode, err := parseWorkspaceModeFlag(mode)
	if err != nil {
		return err
	}

	hubURL, token, _, _, _, err := resolveClientParams(g)
	if err != nil {
		return err
	}
	if token == "" {
		return errors.New("missing access token")
	}

	client := newAuthClient(hubURL, token, "", g.Timeout)
	callCtx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()

	resp, err := client.CreateWorkspace(callCtx, connect.NewRequest(&authv1.CreateWorkspaceRequest{
		Name:                  name,
		Description:           description,
		RepoUrl:               repoURL,
		DefaultBranch:         defaultBranch,
		WorkspaceMode:         wsMode,
		MonthlyBudgetUsd:      monthlyBudget,
		MaxConcurrentSessions: int32(maxSessions),
	}))
	if err != nil {
		return err
	}

	if g.JSON {
		return printProtoJSON(stdout, resp.Msg)
	}
	ws := resp.Msg.GetWorkspace()
	fmt.Fprintf(stdout, "Created workspace %s (%s) mode=%s\n", ws.GetId(), ws.GetName(), ws.GetWorkspaceMode())
	return nil
}

func runWorkspaceList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("workspace list", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var g globalOpts
	bindGlobalFlags(fs, &g)

	var (
		includeArchived bool
		pageSize        int
		pageToken       string
	)
	fs.BoolVar(&includeArchived, "include-archived", false, "Include archived workspaces")
	fs.IntVar(&pageSize, "page-size", 50, "Page size")
	fs.StringVar(&pageToken, "page-token", "", "Pagination token")

	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}

	hubURL, token, wsID, _, _, err := resolveClientParams(g)
	if err != nil {
		return err
	}
	if token == "" {
		return errors.New("missing access token")
	}

	client := newAuthClient(hubURL, token, wsID, g.Timeout)
	callCtx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()

	resp, err := client.ListWorkspaces(callCtx, connect.NewRequest(&authv1.ListWorkspacesRequest{
		IncludeArchived: includeArchived,
		PageSize:        int32(pageSize),
		PageToken:       pageToken,
	}))
	if err != nil {
		return err
	}

	if g.JSON {
		return printProtoJSON(stdout, resp.Msg)
	}
	for _, ws := range resp.Msg.GetWorkspaces() {
		fmt.Fprintf(stdout, "%s\t%s\tmode=%s\tstatus=%s\tbudget=%s\n",
			ws.GetId(), ws.GetName(), ws.GetWorkspaceMode(), ws.GetStatus(), ws.GetMonthlyBudgetUsd())
	}
	if next := resp.Msg.GetNextPageToken(); next != "" {
		fmt.Fprintf(stdout, "next_page_token=%s\n", next)
	}
	return nil
}

func runWorkspaceUse(_ context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("workspace use", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var g globalOpts
	bindGlobalFlags(fs, &g)
	if err := fs.Parse(args); err != nil {
		return err
	}
	wsID := strings.TrimSpace(g.Workspace)
	if fs.NArg() == 1 && wsID == "" {
		wsID = strings.TrimSpace(fs.Arg(0))
	} else if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	if wsID == "" {
		return errors.New("workspace ID is required (pass --workspace <UUID> or positional <UUID>)")
	}
	cfg, cfgPath, err := loadConfig(g.ConfigPath)
	if err != nil {
		return err
	}
	cfg.WorkspaceID = wsID
	if err := saveConfig(cfgPath, cfg); err != nil {
		return err
	}
	if g.JSON {
		return printValueJSON(stdout, map[string]string{"workspace_id": wsID, "config_path": cfgPath})
	}
	fmt.Fprintf(stdout, "Active workspace set to %s\n", wsID)
	return nil
}

func parseWorkspaceModeFlag(mode string) (authv1.WorkspaceMode, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "personal":
		return authv1.WorkspaceMode_WORKSPACE_MODE_PERSONAL, nil
	case "team":
		return authv1.WorkspaceMode_WORKSPACE_MODE_TEAM, nil
	default:
		return authv1.WorkspaceMode_WORKSPACE_MODE_UNSPECIFIED, fmt.Errorf("invalid mode %q (expected personal or team)", mode)
	}
}
