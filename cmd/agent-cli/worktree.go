package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
)

func runWorktreeCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Usage: agent-cli worktree <register|list> [flags]")
		return flag.ErrHelp
	}
	switch args[0] {
	case "help", "-h", "--help":
		fmt.Fprintln(stdout, "Usage: agent-cli worktree <register|list> [flags]")
		return nil
	case "register":
		return runWorktreeRegister(ctx, args[1:], stdout, stderr)
	case "list", "ls":
		return runWorktreeList(ctx, args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unknown worktree subcommand %q", args[0])
	}
}

// runWorktreeRegister publishes a device-local checkout to the Hub so a session
// can reference a real worktree UUID. It must run with the device session token
// issued by `agent-cli node join` (or AGENT_MESH_TOKEN), not a user-only token.
func runWorktreeRegister(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("worktree register", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var g globalOpts
	bindGlobalFlags(fs, &g)

	var (
		name       string
		path       string
		branch     string
		baseBranch string
		baseSHA    string
		worktreeID string
		isMain     bool
	)
	fs.StringVar(&name, "name", "", "Human-readable worktree name")
	fs.StringVar(&path, "path", "", "Absolute local checkout path (never dereferenced by the Hub)")
	fs.StringVar(&branch, "branch", "", "Active branch name")
	fs.StringVar(&baseBranch, "base-branch", "main", "Branch the worktree was forked from")
	fs.StringVar(&baseSHA, "base-sha", "", "Base commit SHA (7-64 hex characters)")
	fs.StringVar(&worktreeID, "id", "", "Optional existing worktree UUID to update")
	fs.BoolVar(&isMain, "main", false, "Mark this as the device's main worktree")

	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}
	if err := requireWorktreeRegisterFlags(name, path, branch, baseSHA); err != nil {
		return err
	}

	hubURL, token, workspaceID, _, _, err := resolveClientParams(g)
	if err != nil {
		return err
	}
	if strings.TrimSpace(token) == "" {
		return errors.New("missing device access token (use --token or AGENT_MESH_TOKEN from 'node join')")
	}

	client := newHubControlClient(hubURL, token, workspaceID, g.Timeout)
	callCtx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()

	resp, err := client.RegisterWorktree(callCtx, connect.NewRequest(&hubv1.RegisterWorktreeRequest{
		WorktreeId:     worktreeID,
		Name:           name,
		LocalPath:      path,
		BranchName:     branch,
		BaseBranch:     baseBranch,
		BaseCommitSha:  baseSHA,
		IsMain:         isMain,
		IdempotencyKey: "worktree-register-" + uuid.NewString(),
	}))
	if err != nil {
		return err
	}
	if g.JSON {
		return printProtoJSON(stdout, resp.Msg)
	}
	wt := resp.Msg.GetWorktree()
	fmt.Fprintf(stdout, "Worktree ID: %s\n", wt.GetId())
	fmt.Fprintf(stdout, "Device ID:   %s\n", wt.GetDeviceId())
	fmt.Fprintf(stdout, "Branch:      %s (base %s)\n", wt.GetBranchName(), wt.GetBaseBranch())
	fmt.Fprintf(stdout, "Path:        %s\n", wt.GetLocalPath())
	if resp.Msg.GetCreated() {
		fmt.Fprintln(stdout, "Created:     true")
	} else {
		fmt.Fprintln(stdout, "Created:     false (updated/replayed)")
	}
	return nil
}

func runWorktreeList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("worktree list", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var g globalOpts
	bindGlobalFlags(fs, &g)

	var (
		deviceID string
		all      bool
	)
	fs.StringVar(&deviceID, "device", "", "Device UUID (defaults to the authenticated device)")
	fs.BoolVar(&all, "all", false, "Include non-active worktrees")

	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}

	hubURL, token, workspaceID, _, _, err := resolveClientParams(g)
	if err != nil {
		return err
	}
	if strings.TrimSpace(token) == "" {
		return errors.New("missing access token (use --token or AGENT_MESH_TOKEN)")
	}

	client := newHubControlClient(hubURL, token, workspaceID, g.Timeout)
	callCtx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()

	resp, err := client.ListWorktrees(callCtx, connect.NewRequest(&hubv1.ListWorktreesRequest{
		DeviceId:        deviceID,
		IncludeInactive: all,
	}))
	if err != nil {
		return err
	}
	if g.JSON {
		return printProtoJSON(stdout, resp.Msg)
	}
	if len(resp.Msg.GetWorktrees()) == 0 {
		fmt.Fprintln(stdout, "no worktrees registered")
		return nil
	}
	for _, wt := range resp.Msg.GetWorktrees() {
		marker := " "
		if wt.GetIsMain() {
			marker = "*"
		}
		fmt.Fprintf(stdout, "%s %s  %s  %s  %s  %s\n", marker, wt.GetId(), wt.GetStatus(),
			wt.GetBranchName(), wt.GetName(), wt.GetLocalPath())
	}
	return nil
}

func requireWorktreeRegisterFlags(name, path, branch, baseSHA string) error {
	switch {
	case strings.TrimSpace(name) == "":
		return errors.New("--name is required")
	case strings.TrimSpace(path) == "":
		return errors.New("--path is required")
	case strings.TrimSpace(branch) == "":
		return errors.New("--branch is required")
	case strings.TrimSpace(baseSHA) == "":
		return errors.New("--base-sha is required")
	}
	return nil
}
