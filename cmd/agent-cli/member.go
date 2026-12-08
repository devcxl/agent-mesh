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

func runMemberCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Usage: agent-cli member <upsert|remove> [flags]")
		return flag.ErrHelp
	}

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "upsert", "add":
		return runMemberManage(ctx, rest, authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT, stdout, stderr)
	case "remove", "rm":
		return runMemberManage(ctx, rest, authv1.MembershipAction_MEMBERSHIP_ACTION_REMOVE, stdout, stderr)
	default:
		return fmt.Errorf("unknown member subcommand %q (expected upsert or remove)", sub)
	}
}

func runMemberManage(
	ctx context.Context,
	args []string,
	action authv1.MembershipAction,
	stdout, stderr io.Writer,
) error {
	fs := flag.NewFlagSet("member", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var g globalOpts
	bindGlobalFlags(fs, &g)

	var userID, email, role string
	fs.StringVar(&userID, "user-id", "", "Target user UUID")
	fs.StringVar(&email, "email", "", "Target user email")
	fs.StringVar(&role, "role", "member", "Workspace role: owner, admin, member, viewer")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(userID) == "" && strings.TrimSpace(email) == "" {
		return errors.New("--user-id or --email is required")
	}

	hubURL, token, wsID, _, _, err := resolveClientParams(g)
	if err != nil {
		return err
	}
	if token == "" {
		return errors.New("missing access token")
	}
	if wsID == "" {
		return errors.New("--workspace (or AGENT_MESH_WORKSPACE_ID) is required")
	}

	var protoRole authv1.WorkspaceRole
	if action == authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT {
		protoRole, err = parseWorkspaceRoleFlag(role)
		if err != nil {
			return err
		}
	}

	client := newAuthClient(hubURL, token, wsID, g.Timeout)
	callCtx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()

	resp, err := client.ManageWorkspaceMember(callCtx, connect.NewRequest(&authv1.ManageWorkspaceMemberRequest{
		WorkspaceId: wsID,
		UserId:      userID,
		Email:       email,
		Role:        protoRole,
		Action:      action,
	}))
	if err != nil {
		return err
	}

	if g.JSON {
		return printProtoJSON(stdout, resp.Msg)
	}
	if action == authv1.MembershipAction_MEMBERSHIP_ACTION_REMOVE {
		fmt.Fprintf(stdout, "Removed=%v\n", resp.Msg.GetRemoved())
		return nil
	}
	m := resp.Msg.GetMembership()
	fmt.Fprintf(stdout, "Member workspace=%s user=%s (%s) role=%s\n",
		m.GetWorkspaceId(), m.GetUserId(), m.GetUserEmail(), m.GetRole())
	return nil
}

func parseWorkspaceRoleFlag(role string) (authv1.WorkspaceRole, error) {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "owner":
		return authv1.WorkspaceRole_WORKSPACE_ROLE_OWNER, nil
	case "admin":
		return authv1.WorkspaceRole_WORKSPACE_ROLE_ADMIN, nil
	case "member":
		return authv1.WorkspaceRole_WORKSPACE_ROLE_MEMBER, nil
	case "viewer":
		return authv1.WorkspaceRole_WORKSPACE_ROLE_VIEWER, nil
	default:
		return authv1.WorkspaceRole_WORKSPACE_ROLE_UNSPECIFIED, fmt.Errorf("invalid role %q (expected owner, admin, member, viewer)", role)
	}
}
