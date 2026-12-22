package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	a2av1 "github.com/devcxl/agent-mesh/gen/proto/a2a/v1"
	"github.com/devcxl/agent-mesh/internal/node/a2a"
)

const (
	a2aGCInterval      = time.Hour
	a2aShutdownTimeout = 10 * time.Second
)

// startA2AListener starts the OPT-IN inbound A2A delegation endpoint.
// An empty cfg.A2AListen leaves the endpoint completely inert: no listener, no
// goroutine, no ticket handling.
//
// SECURITY — enabling this endpoint lets peers submit Delegation Tickets that
// make this node clone a repo and execute spec.Command. It is intended to be
// reachable only on the WireGuard plane, with short ticket TTLs, and only when
// the command execution path is policy/sandbox-gated. This wiring deliberately
// does not add or relax any execution controls; gate A2A behind the WG plane and
// review the policy/sandbox posture before enabling it in production.
func startA2AListener(
	ctx context.Context,
	cfg *Config,
	httpClient *http.Client,
	interceptors []connect.Interceptor,
	logger *slog.Logger,
) (func(context.Context) error, error) {
	noop := func(context.Context) error { return nil }
	if strings.TrimSpace(cfg.A2AListen) == "" {
		return noop, nil
	}
	if err := validateA2AListenAddr(cfg.A2AListen, cfg.WGMeshCIDR); err != nil {
		return noop, err
	}
	deviceID := strings.TrimSpace(cfg.DeviceID)
	if deviceID == "" {
		deviceID = strings.TrimSpace(os.Getenv("AGENT_MESH_DEVICE_ID"))
	}
	if deviceID == "" {
		return noop, errors.New("agent-node: inbound A2A requires AGENT_MESH_DEVICE_ID so tickets bound to another node can be rejected")
	}
	if _, err := uuid.Parse(deviceID); err != nil {
		return noop, fmt.Errorf("agent-node: invalid AGENT_MESH_DEVICE_ID: %w", err)
	}
	workspaceID := strings.TrimSpace(cfg.Workspace)
	if workspaceID == "" {
		return noop, errors.New("agent-node: inbound A2A requires AGENT_MESH_WORKSPACE_ID")
	}

	verifier, mode, err := buildA2ATicketVerifier(cfg, logger)
	if err != nil {
		return noop, err
	}

	// Heartbeats travel over the same (WG or fallback) transport as the rest of
	// the control plane and carry the device token, since the Hub resolves the
	// caller scope in addition to verifying the ticket.
	heartbeatClient, err := a2a.NewClient(httpClient, cfg.HubURL, "", connect.WithInterceptors(interceptors...))
	if err != nil {
		return noop, fmt.Errorf("agent-node: init a2a heartbeat client: %w", err)
	}

	srv, err := a2a.NewServer(
		verifier,
		a2a.WithServerRoot(cfg.A2ARoot),
		a2a.WithServerHeartbeatFunc(a2aHeartbeatFunc(heartbeatClient)),
		a2a.WithServerIdentity(deviceID, workspaceID),
	)
	if err != nil {
		return noop, fmt.Errorf("agent-node: init a2a server: %w", err)
	}

	// Bind eagerly so a bad address fails startup instead of silently disabling
	// the endpoint inside a goroutine.
	listener, err := net.Listen("tcp", cfg.A2AListen)
	if err != nil {
		return noop, fmt.Errorf("agent-node: listen a2a %s: %w", cfg.A2AListen, err)
	}

	path, handler := srv.Handler()
	mux := http.NewServeMux()
	mux.Handle(path, handler)
	httpSrv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	logger.Warn("SECURITY: inbound A2A delegation endpoint enabled",
		"addr", listener.Addr().String(),
		"root", cfg.A2ARoot,
		"path", path,
		"ticket_verification", mode,
		"note", "ticket-authorized command execution; keep this on the WireGuard plane only",
	)

	serveErr := make(chan error, 1)
	go func() {
		if err := httpSrv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("a2a listener exited unexpectedly", "err", err)
			serveErr <- err
			return
		}
		serveErr <- nil
	}()

	gcCtx, cancelGC := context.WithCancel(ctx)
	gcDone := make(chan struct{})
	go func() {
		defer close(gcDone)
		ticker := time.NewTicker(a2aGCInterval)
		defer ticker.Stop()
		for {
			select {
			case <-gcCtx.Done():
				return
			case <-ticker.C:
				if n := srv.GarbageCollect(gcCtx); n > 0 {
					logger.Info("a2a garbage collected stale worktrees", "count", n)
				}
			}
		}
	}()

	shutdown := func(shutdownCtx context.Context) error {
		cancelGC()
		shutdownErr := httpSrv.Shutdown(shutdownCtx)
		closeErr := srv.Close(shutdownCtx)
		<-gcDone
		return errors.Join(shutdownErr, closeErr, <-serveErr)
	}
	return shutdown, nil
}

// buildA2ATicketVerifier selects the inbound ticket verifier at startup:
// Ed25519 when public keys are configured, otherwise the legacy HS256 shared
// key (deprecated, logged). It returns a human-readable mode for audit logs.
func buildA2ATicketVerifier(cfg *Config, logger *slog.Logger) (a2a.TicketVerifier, string, error) {
	keys, edEnabled, err := cfg.a2aEd25519VerificationKeys()
	if err != nil {
		return nil, "", err
	}
	if edEnabled {
		verifier, err := a2a.NewEd25519VerifierWithKeys(
			keys,
			a2a.WithEd25519VerifierIdentity(a2a.TicketIssuer, a2a.TicketAudience),
		)
		if err != nil {
			return nil, "", fmt.Errorf("agent-node: init a2a ed25519 verifier: %w", err)
		}
		logger.Info("A2A ticket verification uses EdDSA (Ed25519)", "keys", len(keys))
		return verifier, "ed25519", nil
	}
	verifier, err := a2a.NewHMACVerifier(
		[]byte(cfg.A2ATicketKey),
		a2a.WithHMACVerifierIdentity(a2a.TicketIssuer, a2a.TicketAudience),
	)
	if err != nil {
		return nil, "", fmt.Errorf("agent-node: init a2a hmac verifier: %w", err)
	}
	logger.Warn("A2A ticket verification uses deprecated HS256 shared key; migrate to AGENT_MESH_A2A_TICKET_ED25519_PUBLIC_KEYS")
	return verifier, "hmac-hs256", nil
}

// validateA2AListenAddr restricts the inbound A2A listener to the WireGuard
// mesh or loopback. Binding 0.0.0.0/public interfaces would expose
// ticket-authorized command execution beyond the mesh plane.
func validateA2AListenAddr(addr, meshCIDR string) error {
	host, _, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return fmt.Errorf("agent-node: invalid a2a listen address %q: %w", addr, err)
	}
	ip := net.ParseIP(strings.TrimSpace(host))
	if ip == nil {
		return fmt.Errorf("agent-node: a2a listen host must be a numeric IP on the WireGuard or loopback plane, got %q", host)
	}
	if ip.IsLoopback() {
		return nil
	}
	if strings.TrimSpace(meshCIDR) == "" {
		meshCIDR = "10.66.0.0/16"
	}
	_, network, err := net.ParseCIDR(meshCIDR)
	if err != nil {
		return fmt.Errorf("agent-node: invalid mesh CIDR %q: %w", meshCIDR, err)
	}
	if network.Contains(ip) {
		return nil
	}
	return fmt.Errorf("agent-node: a2a listen IP %s is outside the WireGuard mesh %s and is not loopback", ip, network)
}

// a2aHeartbeatFunc renews delegation leases on the Hub. The workspace id is
// read from the (unverified) ticket payload only to fill the RPC field: the Hub
// verifies the ticket signature and rejects any workspace mismatch.
func a2aHeartbeatFunc(client *a2a.Client) a2a.HeartbeatFunc {
	return func(ctx context.Context, delegationID uuid.UUID, ticket, claimToken, leaseOwner string, leaseSeconds int32) error {
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_, err := client.Heartbeat(callCtx, &a2av1.HeartbeatRequest{
			DelegationId: delegationID.String(),
			Ticket:       ticket,
			WorkspaceId:  workspaceIDFromTicket(ticket),
			ClaimToken:   claimToken,
			LeaseOwnerId: leaseOwner,
			LeaseSeconds: leaseSeconds,
		})
		return err
	}
}

func workspaceIDFromTicket(ticket string) string {
	claims := &a2a.TicketClaims{}
	if _, _, err := jwt.NewParser().ParseUnverified(ticket, claims); err != nil {
		return ""
	}
	return strings.TrimSpace(claims.WorkspaceID)
}
