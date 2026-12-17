package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	enrollmentv1 "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1"
)

func runNodeCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Usage: agent-cli node <list|token|join|revoke|grant|ungrant> [flags]")
		return flag.ErrHelp
	}

	sub := args[0]
	rest := args[1:]
	switch sub {
	case "help", "-h", "--help":
		fmt.Fprintln(stdout, "Usage: agent-cli node <list|token|join|revoke|grant|ungrant> [flags]")
		return nil
	case "list", "ls":
		return runNodeList(ctx, rest, stdout, stderr)
	case "token", "create-token":
		return runNodeCreateToken(ctx, rest, stdout, stderr)
	case "join":
		return runNodeJoin(ctx, rest, stdout, stderr)
	case "revoke":
		return runNodeRevoke(ctx, rest, stdout, stderr)
	case "grant":
		return runNodeWorkspaceAccess(ctx, rest, authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT, stdout, stderr)
	case "ungrant":
		return runNodeWorkspaceAccess(ctx, rest, authv1.MembershipAction_MEMBERSHIP_ACTION_REMOVE, stdout, stderr)
	default:
		return fmt.Errorf("unknown node subcommand %q", sub)
	}
}

func runNodeList(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("node list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var g globalOpts
	bindGlobalFlags(fs, &g)
	var (
		includeRevoked bool
		limit          int
		offset         int
	)
	fs.BoolVar(&includeRevoked, "include-revoked", false, "Include revoked devices")
	fs.IntVar(&limit, "limit", 50, "Page size (max 200)")
	fs.IntVar(&offset, "offset", 0, "Zero-based row offset")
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
	if wsID == "" {
		return errors.New("--workspace (or AGENT_MESH_WORKSPACE_ID) is required")
	}
	client := newAdminClient(hubURL, token, wsID, g.Timeout)
	callCtx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()
	resp, err := client.ListDevices(callCtx, connect.NewRequest(&adminv1.ListDevicesRequest{
		WorkspaceId:    wsID,
		IncludeRevoked: includeRevoked,
		Limit:          int32(limit),
		Offset:         int32(offset),
	}))
	if err != nil {
		return err
	}
	if g.JSON {
		return printProtoJSON(stdout, resp.Msg)
	}
	for _, d := range resp.Msg.GetDevices() {
		fmt.Fprintf(stdout, "%s\t%s\tstatus=%s\trole=%s\ttype=%s\tip=%s\n",
			d.GetId(), d.GetName(), d.GetStatus(), d.GetAclRole(), d.GetDeviceType(), d.GetWgIp())
	}
	return nil
}

func runNodeCreateToken(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("node token", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var g globalOpts
	bindGlobalFlags(fs, &g)

	var (
		aclRole      string
		workspaceCSV string
		targetUserID string
		note         string
		ttl          time.Duration
	)
	fs.StringVar(&aclRole, "role", "worker_node", "ACL role: owner_device, worker_node, mobile_client, readonly_client")
	fs.StringVar(&workspaceCSV, "workspaces", "", "Comma-separated workspace UUIDs")
	fs.StringVar(&targetUserID, "target-user", "", "Optional target user UUID")
	fs.StringVar(&note, "note", "", "Optional token note")
	fs.DurationVar(&ttl, "ttl", 1*time.Hour, "Enrollment token TTL")

	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}

	roleEnum, err := parseACLRoleFlag(aclRole)
	if err != nil {
		return err
	}

	hubURL, token, wsID, _, _, err := resolveClientParams(g)
	if err != nil {
		return err
	}
	if token == "" {
		return errors.New("missing access token")
	}

	var workspaces []string
	for _, item := range strings.Split(workspaceCSV, ",") {
		if s := strings.TrimSpace(item); s != "" {
			workspaces = append(workspaces, s)
		}
	}
	if len(workspaces) == 0 && wsID != "" {
		workspaces = []string{wsID}
	}

	client := newEnrollmentClient(hubURL, token, wsID, g.Timeout)
	callCtx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()

	resp, err := client.CreateEnrollmentToken(callCtx, connect.NewRequest(&enrollmentv1.CreateEnrollmentTokenRequest{
		AclRole:      roleEnum,
		WorkspaceIds: workspaces,
		TargetUserId: targetUserID,
		Note:         note,
		TtlSeconds:   int32(ttl.Seconds()),
	}))
	if err != nil {
		return err
	}

	if g.JSON {
		return printProtoJSON(stdout, resp.Msg)
	}
	fmt.Fprintf(stdout, "Token ID:  %s\n", resp.Msg.GetTokenId())
	fmt.Fprintf(stdout, "Token:     %s\n", resp.Msg.GetPlaintextToken())
	fmt.Fprintf(stdout, "Expires:   %s\n", resp.Msg.GetExpiresAt().AsTime().Format(time.RFC3339))
	if cmd := resp.Msg.GetJoinCommand(); cmd != "" {
		fmt.Fprintf(stdout, "Join Cmd:  %s\n", cmd)
	}
	return nil
}

func runNodeJoin(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("node join", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var g globalOpts
	bindGlobalFlags(fs, &g)

	var (
		enrollToken string
		fingerprint string
		name        string
		devType     string
		wgPubKey    string
		protoVer    string
		tokenOut    string
	)
	fs.StringVar(&enrollToken, "enroll-token", "", "One-time enrollment token")
	fs.StringVar(&fingerprint, "fingerprint", defaultClientFingerprint(), "Device fingerprint")
	fs.StringVar(&name, "name", defaultClientFingerprint(), "Device name")
	fs.StringVar(&devType, "type", "server_node", "Device type: desktop, server_node, mobile, web, wearable")
	fs.StringVar(&wgPubKey, "wg-public-key", "", "WireGuard public key (base64)")
	fs.StringVar(&protoVer, "protocol-version", "v1", "Protocol version")
	fs.StringVar(&tokenOut, "token-out", "", "Write device/session credentials to this file with mode 0600 instead of printing them")

	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}
	if strings.TrimSpace(enrollToken) == "" || strings.TrimSpace(wgPubKey) == "" {
		return errors.New("--enroll-token and --wg-public-key are required")
	}

	dtEnum, err := parseDeviceTypeFlag(devType)
	if err != nil {
		return err
	}

	hubURL, _, _, cfg, cfgPath, err := resolveClientParams(g)
	if err != nil {
		return err
	}

	client := newEnrollmentClient(hubURL, "", "", g.Timeout)
	callCtx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()

	resp, err := client.JoinMesh(callCtx, connect.NewRequest(&enrollmentv1.JoinMeshRequest{
		Token:             enrollToken,
		DeviceFingerprint: fingerprint,
		Name:              name,
		DeviceType:        dtEnum,
		WgPublicKey:       wgPubKey,
		ProtocolVersion:   protoVer,
	}))
	if err != nil {
		return err
	}

	creds := joinCredentials{
		DeviceID:     resp.Msg.GetDeviceId(),
		AssignedIP:   resp.Msg.GetAssignedIp(),
		MeshCIDR:     resp.Msg.GetMeshCidr(),
		HubEndpoint:  resp.Msg.GetHubEndpoint(),
		ACLRole:      resp.Msg.GetAclRole().String(),
		SessionToken: resp.Msg.GetSessionToken(),
		HubPublicKey: resp.Msg.GetHubPublicKey(),
	}

	// The enrollment token is single-use: remember the Hub-assigned device id
	// so refresh/join follow-ups and diagnostics can identify this install.
	cfg.DeviceID = creds.DeviceID
	cfg.HubURL = hubURL
	if err := saveConfig(cfgPath, cfg); err != nil {
		return fmt.Errorf("persist device id: %w", err)
	}

	if strings.TrimSpace(tokenOut) != "" {
		if err := writeJoinCredentials(tokenOut, creds); err != nil {
			return err
		}
		if g.JSON {
			return printValueJSON(stdout, map[string]any{
				"device_id":        creds.DeviceID,
				"credentials_path": tokenOut,
			})
		}
		fmt.Fprintf(stdout, "Device ID:    %s\n", creds.DeviceID)
		fmt.Fprintf(stdout, "Assigned IP:  %s (%s)\n", creds.AssignedIP, creds.MeshCIDR)
		fmt.Fprintf(stdout, "Hub Endpoint: %s\n", creds.HubEndpoint)
		fmt.Fprintf(stdout, "ACL Role:     %s\n", creds.ACLRole)
		fmt.Fprintf(stdout, "Credentials:  %s (0600)\n", tokenOut)
		return nil
	}
	if g.JSON {
		return printProtoJSON(stdout, resp.Msg)
	}
	fmt.Fprintf(stdout, "Device ID:    %s\n", creds.DeviceID)
	fmt.Fprintf(stdout, "Assigned IP:  %s (%s)\n", creds.AssignedIP, creds.MeshCIDR)
	fmt.Fprintf(stdout, "Hub Endpoint: %s\n", creds.HubEndpoint)
	fmt.Fprintf(stdout, "ACL Role:     %s\n", creds.ACLRole)
	fmt.Fprintf(stdout, "Session Token: %s\n", creds.SessionToken)
	fmt.Fprintf(stdout, "Hub Public Key: %s\n", creds.HubPublicKey)
	fmt.Fprintln(stdout, "Note: the session token is shown once; use --token-out <file> next time to avoid leaving it in shell history.")
	return nil
}

type joinCredentials struct {
	DeviceID     string `json:"device_id"`
	AssignedIP   string `json:"assigned_ip"`
	MeshCIDR     string `json:"mesh_cidr"`
	HubEndpoint  string `json:"hub_endpoint"`
	ACLRole      string `json:"acl_role"`
	SessionToken string `json:"session_token"`
	HubPublicKey string `json:"hub_public_key"`
}

// writeJoinCredentials writes the single-use join credentials to path with
// mode 0600 (the file is created or truncated atomically).
func writeJoinCredentials(path string, creds joinCredentials) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("--token-out path is required")
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return fmt.Errorf("create token-out dir: %w", err)
		}
	}
	data, err := json.MarshalIndent(creds, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write token-out: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func runNodeRevoke(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("node revoke", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var g globalOpts
	bindGlobalFlags(fs, &g)

	var deviceID, reason string
	fs.StringVar(&deviceID, "device-id", "", "Device UUID to revoke")
	fs.StringVar(&reason, "reason", "", "Revocation reason")

	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}
	if strings.TrimSpace(deviceID) == "" {
		return errors.New("--device-id is required")
	}

	hubURL, token, wsID, _, _, err := resolveClientParams(g)
	if err != nil {
		return err
	}
	if token == "" {
		return errors.New("missing access token")
	}

	client := newEnrollmentClient(hubURL, token, wsID, g.Timeout)
	callCtx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()

	resp, err := client.RevokeDevice(callCtx, connect.NewRequest(&enrollmentv1.RevokeDeviceRequest{
		DeviceId: deviceID,
		Reason:   reason,
	}))
	if err != nil {
		return err
	}

	if g.JSON {
		return printProtoJSON(stdout, resp.Msg)
	}
	fmt.Fprintf(stdout, "Revoked device %s (revoked=%v)\n", resp.Msg.GetDeviceId(), resp.Msg.GetRevoked())
	return nil
}

func runNodeWorkspaceAccess(
	ctx context.Context,
	args []string,
	action authv1.MembershipAction,
	stdout, stderr io.Writer,
) error {
	fs := flag.NewFlagSet("node workspace-access", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var g globalOpts
	bindGlobalFlags(fs, &g)

	var deviceID, mode string
	fs.StringVar(&deviceID, "device-id", "", "Target device UUID")
	fs.StringVar(&mode, "mode", "execute", "Device access mode: execute or read_only")

	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}
	if strings.TrimSpace(deviceID) == "" {
		return errors.New("--device-id is required")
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

	var modeEnum authv1.DeviceAccessMode
	if action == authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT {
		modeEnum, err = parseDeviceAccessModeFlag(mode)
		if err != nil {
			return err
		}
	}

	client := newAuthClient(hubURL, token, wsID, g.Timeout)
	callCtx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()

	resp, err := client.ManageDeviceWorkspace(callCtx, connect.NewRequest(&authv1.ManageDeviceWorkspaceRequest{
		WorkspaceId: wsID,
		DeviceId:    deviceID,
		AccessMode:  modeEnum,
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
	dw := resp.Msg.GetDeviceWorkspace()
	fmt.Fprintf(stdout, "Device %s granted %s on workspace %s\n",
		dw.GetDeviceId(), dw.GetAccessMode(), dw.GetWorkspaceId())
	return nil
}

func parseACLRoleFlag(role string) (enrollmentv1.AclRole, error) {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "owner_device":
		return enrollmentv1.AclRole_ACL_ROLE_OWNER_DEVICE, nil
	case "worker_node":
		return enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE, nil
	case "mobile_client":
		return enrollmentv1.AclRole_ACL_ROLE_MOBILE_CLIENT, nil
	case "readonly_client":
		return enrollmentv1.AclRole_ACL_ROLE_READONLY_CLIENT, nil
	default:
		return enrollmentv1.AclRole_ACL_ROLE_UNSPECIFIED, fmt.Errorf("invalid acl role %q", role)
	}
}

func parseDeviceTypeFlag(dt string) (enrollmentv1.DeviceType, error) {
	switch strings.ToLower(strings.TrimSpace(dt)) {
	case "desktop":
		return enrollmentv1.DeviceType_DEVICE_TYPE_DESKTOP, nil
	case "server_node":
		return enrollmentv1.DeviceType_DEVICE_TYPE_SERVER_NODE, nil
	case "mobile":
		return enrollmentv1.DeviceType_DEVICE_TYPE_MOBILE, nil
	case "web":
		return enrollmentv1.DeviceType_DEVICE_TYPE_WEB, nil
	case "wearable":
		return enrollmentv1.DeviceType_DEVICE_TYPE_WEARABLE, nil
	default:
		return enrollmentv1.DeviceType_DEVICE_TYPE_UNSPECIFIED, fmt.Errorf("invalid device type %q", dt)
	}
}

func parseDeviceAccessModeFlag(m string) (authv1.DeviceAccessMode, error) {
	switch strings.ToLower(strings.TrimSpace(m)) {
	case "execute":
		return authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_EXECUTE, nil
	case "read_only", "readonly":
		return authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_READ_ONLY, nil
	default:
		return authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_UNSPECIFIED, fmt.Errorf("invalid access mode %q (expected execute or read_only)", m)
	}
}
