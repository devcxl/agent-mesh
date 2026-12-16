package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	adminv1connect "github.com/devcxl/agent-mesh/gen/proto/admin/v1/adminv1connect"
	"github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
	"github.com/devcxl/agent-mesh/gen/proto/enrollment/v1/enrollmentv1connect"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
)

// version is set at build time with -ldflags "-X main.version=<version>";
// release builds inject the git tag.
var version = "dev"

type cliConfig struct {
	HubURL       string `json:"hub_url"`
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	WorkspaceID  string `json:"workspace_id,omitempty"`
	DeviceID     string `json:"device_id,omitempty"`
	UserEmail    string `json:"user_email,omitempty"`
}

type globalOpts struct {
	HubURL     string
	Token      string
	Workspace  string
	ConfigPath string
	JSON       bool
	Timeout    time.Duration
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	cmd := args[0]
	rest := args[1:]

	var err error
	switch cmd {
	case "bootstrap":
		err = runBootstrapCmd(ctx, rest, stdout, stderr)
	case "login":
		err = runLoginCmd(ctx, rest, stdout, stderr)
	case "refresh":
		err = runRefreshCmd(ctx, rest, stdout, stderr)
	case "logout":
		err = runLogoutCmd(ctx, rest, stdout, stderr)
	case "me":
		err = runMeCmd(ctx, rest, stdout, stderr)
	case "workspace":
		err = runWorkspaceCmd(ctx, rest, stdout, stderr)
	case "agent":
		err = runAgentCmd(ctx, rest, stdout, stderr)
	case "member":
		err = runMemberCmd(ctx, rest, stdout, stderr)
	case "node":
		err = runNodeCmd(ctx, rest, stdout, stderr)
	case "worktree":
		err = runWorktreeCmd(ctx, rest, stdout, stderr)
	case "version", "--version":
		fmt.Fprintln(stdout, version)
		return 0
	case "help", "-h", "--help":
		printUsage(stdout)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n", cmd)
		printUsage(stderr)
		return 2
	}

	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}
	return 0
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `agent-cli - Agent-Mesh Hub & Mesh Management CLI

Usage:
  agent-cli <command> [subcommand] [flags]

Commands:
  bootstrap   Seed Hub database owner/workspace/enrollment token and/or log in
  login       Authenticate locally against Hub and persist credentials
  refresh     Rotate stored refresh token and update access token
  logout      Revoke stored refresh token on Hub
  me          Show authenticated user profile and workspace memberships
  workspace   Manage workspaces (create, list)
  agent       Manage workspace agents (list, get, create, update, delete)
  member      Manage workspace members (upsert, remove)
  node        Manage WireGuard mesh nodes & device workspace access (token, join, revoke, grant, ungrant)
  worktree    Register/list device-local worktrees for agent-node execution
  version     Print the build version

Environment variables:
  AGENT_MESH_HUB_URL        Hub ConnectRPC base URL (default http://127.0.0.1:8443)
  AGENT_MESH_TOKEN          Override bearer access token
  AGENT_MESH_WORKSPACE_ID   Override X-Workspace-Id header
  AGENT_MESH_CONFIG         Override CLI config file path
  DATABASE_URL              PostgreSQL URL for 'bootstrap --db-url'
`)
}

func bindGlobalFlags(fs *flag.FlagSet, g *globalOpts) {
	fs.StringVar(&g.HubURL, "hub", envOrDefault("AGENT_MESH_HUB_URL", "http://127.0.0.1:8443"), "Hub ConnectRPC base URL")
	fs.StringVar(&g.Token, "token", os.Getenv("AGENT_MESH_TOKEN"), "Bearer access token")
	fs.StringVar(&g.Workspace, "workspace", os.Getenv("AGENT_MESH_WORKSPACE_ID"), "Workspace UUID (X-Workspace-Id)")
	fs.StringVar(&g.ConfigPath, "config", os.Getenv("AGENT_MESH_CONFIG"), "Path to CLI config JSON")
	fs.BoolVar(&g.JSON, "json", false, "Output JSON")
	fs.DurationVar(&g.Timeout, "timeout", 30*time.Second, "RPC timeout")
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func resolveConfigPath(explicit string) (string, error) {
	if strings.TrimSpace(explicit) != "" {
		return explicit, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return "", fmt.Errorf("determine config dir: %w", err)
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "agent-mesh", "cli.json"), nil
}

func loadConfig(explicit string) (cliConfig, string, error) {
	path, err := resolveConfigPath(explicit)
	if err != nil {
		return cliConfig{}, "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return cliConfig{}, path, nil
		}
		return cliConfig{}, path, fmt.Errorf("read config %s: %w", path, err)
	}
	var cfg cliConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return cliConfig{}, path, fmt.Errorf("parse config %s: %w", path, err)
	}
	return cfg, path, nil
}

func saveConfig(path string, cfg cliConfig) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("create config dir: %w", err)
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal config: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("write config %s: %w", path, err)
	}
	// WriteFile keeps an existing file's mode; force 0600 even when the file
	// predates this change.
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("chmod config %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("replace config %s: %w", path, err)
	}
	return nil
}

func resolveClientParams(g globalOpts) (hubURL, token, workspaceID string, cfg cliConfig, cfgPath string, err error) {
	cfg, cfgPath, err = loadConfig(g.ConfigPath)
	if err != nil {
		return "", "", "", cfg, "", err
	}
	hubURL = strings.TrimRight(strings.TrimSpace(g.HubURL), "/")
	if hubURL == "" || (hubURL == "http://127.0.0.1:8443" && cfg.HubURL != "") {
		if cfg.HubURL != "" {
			hubURL = strings.TrimRight(cfg.HubURL, "/")
		}
	}
	token = strings.TrimSpace(g.Token)
	if token == "" {
		token = cfg.AccessToken
	}
	workspaceID = strings.TrimSpace(g.Workspace)
	if workspaceID == "" {
		workspaceID = cfg.WorkspaceID
	}
	return hubURL, token, workspaceID, cfg, cfgPath, nil
}

type clientAuthInterceptor struct {
	token       string
	workspaceID string
}

func (i *clientAuthInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		if i.token != "" {
			req.Header().Set("Authorization", "Bearer "+i.token)
		}
		if i.workspaceID != "" {
			req.Header().Set("X-Workspace-Id", i.workspaceID)
		}
		return next(ctx, req)
	}
}

func (i *clientAuthInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return func(ctx context.Context, spec connect.Spec) connect.StreamingClientConn {
		conn := next(ctx, spec)
		if i.token != "" {
			conn.RequestHeader().Set("Authorization", "Bearer "+i.token)
		}
		if i.workspaceID != "" {
			conn.RequestHeader().Set("X-Workspace-Id", i.workspaceID)
		}
		return conn
	}
}

func (i *clientAuthInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return next
}

func newAuthClient(hubURL, token, workspaceID string, timeout time.Duration) authv1connect.AuthServiceClient {
	httpClient := &http.Client{Timeout: timeout}
	return authv1connect.NewAuthServiceClient(
		httpClient,
		hubURL,
		connect.WithInterceptors(&clientAuthInterceptor{token: token, workspaceID: workspaceID}),
	)
}

func newHubControlClient(hubURL, token, workspaceID string, timeout time.Duration) hubv1connect.HubControlServiceClient {
	httpClient := &http.Client{Timeout: timeout}
	return hubv1connect.NewHubControlServiceClient(
		httpClient,
		hubURL,
		connect.WithInterceptors(&clientAuthInterceptor{token: token, workspaceID: workspaceID}),
	)
}

func newAdminClient(hubURL, token, workspaceID string, timeout time.Duration) adminv1connect.AdminServiceClient {
	httpClient := &http.Client{Timeout: timeout}
	return adminv1connect.NewAdminServiceClient(
		httpClient,
		hubURL,
		connect.WithInterceptors(&clientAuthInterceptor{token: token, workspaceID: workspaceID}),
	)
}

func newEnrollmentClient(hubURL, token, workspaceID string, timeout time.Duration) enrollmentv1connect.EnrollmentServiceClient {
	httpClient := &http.Client{Timeout: timeout}
	return enrollmentv1connect.NewEnrollmentServiceClient(
		httpClient,
		hubURL,
		connect.WithInterceptors(&clientAuthInterceptor{token: token, workspaceID: workspaceID}),
	)
}

func printProtoJSON(w io.Writer, msg proto.Message) error {
	b, err := protojson.MarshalOptions{Multiline: true, Indent: "  ", EmitUnpopulated: false}.Marshal(msg)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(b))
	return err
}

func printValueJSON(w io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(w, string(b))
	return err
}
