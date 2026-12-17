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
	"github.com/google/uuid"
	"golang.org/x/term"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

func runBootstrapCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("bootstrap", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var g globalOpts
	bindGlobalFlags(fs, &g)

	var (
		dbURL           string
		email           string
		displayName     string
		password        string
		wsName          string
		aclRole         string
		ttl             time.Duration
		doLogin         bool
		fingerprint     string
		forceNewTok     bool
		defaultAgentMod string
	)
	fs.StringVar(&dbURL, "db-url", os.Getenv("DATABASE_URL"), "PostgreSQL connection URL for server-side bootstrap")
	fs.StringVar(&email, "email", "owner@agent-mesh.local", "Owner email")
	fs.StringVar(&displayName, "display-name", "Owner", "Owner display name")
	fs.StringVar(&password, "password", "", "Owner password (auto-generated if empty on new bootstrap)")
	fs.StringVar(&wsName, "workspace-name", "Personal", "Initial personal workspace name")
	fs.StringVar(&aclRole, "acl-role", "owner_device", "Initial enrollment token ACL role")
	fs.DurationVar(&ttl, "ttl", 24*time.Hour, "Initial enrollment token TTL")
	fs.BoolVar(&doLogin, "login", false, "Log in to Hub after bootstrapping and save CLI config")
	fs.StringVar(&fingerprint, "fingerprint", defaultClientFingerprint(), "Client device fingerprint for login")
	fs.BoolVar(&forceNewTok, "new-enrollment-token", false, "Issue a fresh enrollment token even if an active one exists")
	fs.StringVar(&defaultAgentMod, "default-agent-model", "", "Seed a default workspace agent with this model UUID or unique enabled model_code")

	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}

	if strings.TrimSpace(dbURL) == "" && !doLogin {
		return errors.New("either --db-url (or DATABASE_URL) or --login is required")
	}

	var bootRes *auth.BootstrapResult
	if strings.TrimSpace(dbURL) != "" {
		callCtx, cancel := context.WithTimeout(ctx, g.Timeout)
		defer cancel()

		pool, err := db.NewPool(callCtx, dbURL)
		if err != nil {
			return err
		}
		defer pool.Close()

		bootRes, err = auth.Bootstrap(callCtx, pool, auth.BootstrapOptions{
			OwnerEmail:              email,
			OwnerDisplayName:        displayName,
			OwnerPassword:           password,
			WorkspaceName:           wsName,
			EnrollmentTTL:           ttl,
			EnrollmentACLRole:       aclRole,
			ForceNewEnrollmentToken: forceNewTok,
			DefaultAgentModel:       defaultAgentMod,
		})
		if err != nil {
			return err
		}
		if password == "" && bootRes.GeneratedPassword != "" {
			password = bootRes.GeneratedPassword
		}
	}

	if doLogin {
		if password == "" {
			return errors.New("--password is required with --login when owner already existed")
		}
		hubURL, _, _, cfg, cfgPath, err := resolveClientParams(g)
		if err != nil {
			return err
		}
		client := newAuthClient(hubURL, "", "", g.Timeout)
		callCtx, cancel := context.WithTimeout(ctx, g.Timeout)
		defer cancel()

		resp, err := client.LoginLocal(callCtx, connect.NewRequest(&authv1.LoginLocalRequest{
			Email:             email,
			Password:          password,
			DeviceFingerprint: fingerprint,
		}))
		if err != nil {
			return err
		}

		cfg.HubURL = hubURL
		cfg.AccessToken = resp.Msg.GetAccessToken()
		cfg.RefreshToken = resp.Msg.GetRefreshToken()
		cfg.UserEmail = resp.Msg.GetUser().GetEmail()
		if bootRes != nil {
			cfg.WorkspaceID = bootRes.WorkspaceID.String()
		}
		if err := saveConfig(cfgPath, cfg); err != nil {
			return err
		}
	}

	if bootRes != nil {
		if g.JSON {
			return printValueJSON(stdout, bootRes)
		}
		fmt.Fprintf(stdout, "Owner ID:           %s (%s, created=%v)\n", bootRes.UserID, bootRes.UserEmail, bootRes.CreatedUser)
		fmt.Fprintf(stdout, "Workspace ID:       %s (%s, created=%v)\n", bootRes.WorkspaceID, bootRes.WorkspaceName, bootRes.CreatedWorkspace)
		fmt.Fprintf(stdout, "Default Board ID:   %s\n", bootRes.BoardID)
		if bootRes.DefaultAgentID != uuid.Nil {
			fmt.Fprintf(stdout, "Default Agent ID:   %s (created=%v)\n", bootRes.DefaultAgentID, bootRes.CreatedDefaultAgent)
		}
		if bootRes.GeneratedPassword != "" {
			fmt.Fprintf(stdout, "Generated Password: %s\n", bootRes.GeneratedPassword)
		}
		fmt.Fprintf(stdout, "Enrollment ID:      %s (expires=%s, created=%v)\n",
			bootRes.EnrollmentTokenID, bootRes.EnrollmentExpiresAt.Format(time.RFC3339), bootRes.CreatedEnrollment)
		if bootRes.EnrollmentToken != "" {
			fmt.Fprintf(stdout, "Enrollment Token:   %s\n", bootRes.EnrollmentToken)
		}
		return nil
	}

	fmt.Fprintln(stdout, "Bootstrap login succeeded and credentials were saved.")
	return nil
}

func runLoginCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("login", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var g globalOpts
	bindGlobalFlags(fs, &g)

	var email, password, fingerprint string
	fs.StringVar(&email, "email", "", "User email")
	fs.StringVar(&password, "password", "", "User password (reads interactively on TTY if omitted)")
	fs.StringVar(&fingerprint, "fingerprint", defaultClientFingerprint(), "Client device fingerprint")

	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}
	if strings.TrimSpace(email) == "" {
		return errors.New("--email is required")
	}
	if password == "" {
		if !term.IsTerminal(int(os.Stdin.Fd())) {
			return errors.New("--password is required when stdin is not a terminal")
		}
		fmt.Fprint(stderr, "Password: ")
		pwBytes, perr := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(stderr)
		if perr != nil {
			return fmt.Errorf("read password: %w", perr)
		}
		password = string(pwBytes)
		if password == "" {
			return errors.New("password cannot be empty")
		}
	}

	hubURL, _, wsID, cfg, cfgPath, err := resolveClientParams(g)
	if err != nil {
		return err
	}

	client := newAuthClient(hubURL, "", "", g.Timeout)
	callCtx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()

	resp, err := client.LoginLocal(callCtx, connect.NewRequest(&authv1.LoginLocalRequest{
		Email:             email,
		Password:          password,
		DeviceFingerprint: fingerprint,
	}))
	if err != nil {
		return err
	}

	cfg.HubURL = hubURL
	cfg.AccessToken = resp.Msg.GetAccessToken()
	cfg.RefreshToken = resp.Msg.GetRefreshToken()
	cfg.UserEmail = resp.Msg.GetUser().GetEmail()
	if wsID != "" {
		cfg.WorkspaceID = wsID
	} else if cfg.WorkspaceID == "" {
		authClient := newAuthClient(hubURL, cfg.AccessToken, "", g.Timeout)
		if wsResp, werr := authClient.ListWorkspaces(callCtx, connect.NewRequest(&authv1.ListWorkspacesRequest{PageSize: 10})); werr == nil {
			if list := wsResp.Msg.GetWorkspaces(); len(list) == 1 {
				cfg.WorkspaceID = list[0].GetId()
			}
		}
	}
	if err := saveConfig(cfgPath, cfg); err != nil {
		return err
	}

	if g.JSON {
		return printProtoJSON(stdout, resp.Msg)
	}
	fmt.Fprintf(stdout, "Logged in as %s (%s). Config saved to %s\n",
		resp.Msg.GetUser().GetEmail(), resp.Msg.GetUser().GetId(), cfgPath)
	return nil
}

func runRefreshCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("refresh", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var g globalOpts
	bindGlobalFlags(fs, &g)

	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}

	hubURL, _, _, cfg, cfgPath, err := resolveClientParams(g)
	if err != nil {
		return err
	}
	if cfg.RefreshToken == "" {
		return errors.New("no refresh_token stored in CLI config")
	}

	client := newAuthClient(hubURL, "", "", g.Timeout)
	callCtx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()

	resp, err := client.RefreshToken(callCtx, connect.NewRequest(&authv1.RefreshTokenRequest{
		RefreshToken: cfg.RefreshToken,
		DeviceId:     cfg.DeviceID,
	}))
	if err != nil {
		return err
	}

	cfg.AccessToken = resp.Msg.GetAccessToken()
	cfg.RefreshToken = resp.Msg.GetRefreshToken()
	if err := saveConfig(cfgPath, cfg); err != nil {
		return err
	}

	if g.JSON {
		return printProtoJSON(stdout, resp.Msg)
	}
	fmt.Fprintf(stdout, "Session refreshed; expires at %s\n", resp.Msg.GetExpiresAt().AsTime().Format(time.RFC3339))
	return nil
}

func runLogoutCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("logout", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var g globalOpts
	bindGlobalFlags(fs, &g)

	var allFamily, localOnly bool
	fs.BoolVar(&allFamily, "all-family", false, "Revoke the entire refresh token family")
	fs.BoolVar(&localOnly, "local", false, "Clear local CLI credentials without calling Hub")

	if err := parseFlags(fs, &g, args); err != nil {
		return err
	}

	hubURL, token, wsID, cfg, cfgPath, err := resolveClientParams(g)
	if err != nil {
		return err
	}
	if localOnly {
		cfg.AccessToken = ""
		cfg.RefreshToken = ""
		if err := saveConfig(cfgPath, cfg); err != nil {
			return err
		}
		fmt.Fprintln(stdout, "Cleared local CLI credentials.")
		return nil
	}
	if token == "" {
		return errors.New("not logged in (missing access token)")
	}

	client := newAuthClient(hubURL, token, wsID, g.Timeout)
	callCtx, cancel := context.WithTimeout(ctx, g.Timeout)
	defer cancel()

	resp, err := client.Logout(callCtx, connect.NewRequest(&authv1.LogoutRequest{
		RefreshToken:    cfg.RefreshToken,
		RevokeAllFamily: allFamily,
	}))
	if err != nil {
		if connect.CodeOf(err) == connect.CodeUnauthenticated {
			cfg.AccessToken = ""
			cfg.RefreshToken = ""
			_ = saveConfig(cfgPath, cfg)
			fmt.Fprintln(stdout, "Access token already expired; cleared local CLI credentials.")
			return nil
		}
		return err
	}

	cfg.AccessToken = ""
	cfg.RefreshToken = ""
	if err := saveConfig(cfgPath, cfg); err != nil {
		return err
	}

	if g.JSON {
		return printProtoJSON(stdout, resp.Msg)
	}
	fmt.Fprintf(stdout, "Logged out (revoked=%v)\n", resp.Msg.GetRevoked())
	return nil
}

func runMeCmd(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("me", flag.ContinueOnError)
	fs.SetOutput(stderr)

	var g globalOpts
	bindGlobalFlags(fs, &g)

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

	resp, err := client.GetMe(callCtx, connect.NewRequest(&authv1.GetMeRequest{}))
	if err != nil {
		return err
	}

	if g.JSON {
		return printProtoJSON(stdout, resp.Msg)
	}
	u := resp.Msg.GetUser()
	fmt.Fprintf(stdout, "User: %s <%s> role=%s status=%s\n", u.GetId(), u.GetEmail(), u.GetSystemRole(), u.GetStatus())
	for _, m := range resp.Msg.GetMemberships() {
		fmt.Fprintf(stdout, "  workspace=%s role=%s\n", m.GetWorkspaceId(), m.GetRole())
	}
	return nil
}

func defaultClientFingerprint() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		host = "unknown-host"
	}
	return "agent-cli-" + host
}
