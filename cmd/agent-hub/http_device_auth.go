package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

// httpDeviceAuthConfig holds the Hub settings that affect HTTP device-token
// source-IP binding.
type httpDeviceAuthConfig struct {
	// AllowLoopbackDeviceAuth mirrors Config.AllowLoopbackDeviceAuth. It is the
	// explicit E2E/test bypass for loopback sources only.
	AllowLoopbackDeviceAuth bool
	// TrustedProxyHeaders enables X-Forwarded-For / X-Real-IP resolution with
	// the same right-most-untrusted-hop semantics as the DualPlane gateway.
	TrustedProxyHeaders bool
}

var (
	httpDeviceWGMeshPrefix = netip.MustParsePrefix("10.66.0.0/16")
)

// authenticateHTTPDeviceToken validates a Hub-signed Device JWT for the HTTP SSE
// plane. Like the ConnectRPC device path, the request source IP must match the
// device's registered WireGuard IP (or be loopback when explicitly allowed).
//
// When a workspace is requested, access is fail-closed: a device without an
// explicit `device_workspaces` row is rejected, matching the WSS tunnel rules.
func authenticateHTTPDeviceToken(
	ctx context.Context,
	pool *pgxpool.Pool,
	jwtMgr *auth.JWTManager,
	token string,
	wsID *uuid.UUID,
	remoteIP netip.Addr,
	remoteIPOK bool,
	allowLoopback bool,
) (db.Scope, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return db.Scope{}, connect.NewError(connect.CodeUnauthenticated, errors.New("empty device token"))
	}
	if !remoteIPOK {
		return db.Scope{}, connect.NewError(connect.CodeUnauthenticated, errors.New("device authentication requires WireGuard mesh peer IP"))
	}
	if preflight, _ := devicePeerAccepted(remoteIP, nil, allowLoopback); !preflight {
		return db.Scope{}, connect.NewError(connect.CodeUnauthenticated, errors.New("device authentication requires WireGuard mesh peer IP"))
	}

	claims, err := jwtMgr.VerifyDeviceToken(token)
	if err != nil {
		return db.Scope{}, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid or expired device token"))
	}

	var authErr error
	txErr := db.WithSystemTx(ctx, pool, func(ctx context.Context, tx pgx.Tx) error {
		var status string
		var tokenVer int32
		var wgIP *netip.Prefix
		if err := tx.QueryRow(ctx,
			`SELECT status, auth_token_version, wg_ip FROM devices WHERE id = $1`,
			claims.DeviceID,
		).Scan(&status, &tokenVer, &wgIP); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("device not found"))
				return nil
			}
			return err
		}
		if status == "revoked" {
			authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("device token revoked"))
			return nil
		}
		if tokenVer != claims.DeviceTokenVersion {
			authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("device token version revoked"))
			return nil
		}
		if _, verified := devicePeerAccepted(remoteIP, wgIP, allowLoopback); !verified {
			authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("peer IP does not match registered WireGuard IP"))
			return nil
		}
		if wsID != nil {
			var accessMode string
			if err := tx.QueryRow(ctx,
				`SELECT access_mode FROM device_workspaces WHERE device_id = $1 AND workspace_id = $2`,
				claims.DeviceID, *wsID,
			).Scan(&accessMode); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					authErr = connect.NewError(connect.CodePermissionDenied, errors.New("device does not have access to workspace"))
					return nil
				}
				return err
			}
		}
		return nil
	})
	if txErr != nil {
		return db.Scope{}, connect.NewError(connect.CodeInternal, txErr)
	}
	if authErr != nil {
		return db.Scope{}, authErr
	}

	did := claims.DeviceID
	return db.Scope{DeviceID: &did, WorkspaceID: wsID}, nil
}

// devicePeerAccepted mirrors internal/hub/auth.devicePeerAccepted. Keep the
// preflight/verified split and WireGuard IP rules in sync with the ConnectRPC
// interceptor so both device entry points reject the same sources.
func devicePeerAccepted(remoteIP netip.Addr, wgIP *netip.Prefix, allowLoopback bool) (preflight, verified bool) {
	if allowLoopback && remoteIP.IsLoopback() {
		return true, true
	}
	if !isValidWireGuardClientIP(remoteIP) {
		return false, false
	}
	return true, wgIP != nil && wgIP.Addr() == remoteIP
}

func isValidWireGuardClientIP(ip netip.Addr) bool {
	if !ip.IsValid() || !ip.Is4() {
		return false
	}
	if !httpDeviceWGMeshPrefix.Contains(ip) {
		return false
	}
	b := ip.As4()
	// Reject network (.0.0), Hub (.0.1), and broadcast (.255.255).
	if (b[2] == 0 && (b[3] == 0 || b[3] == 1)) || (b[2] == 255 && b[3] == 255) {
		return false
	}
	return true
}

// extractHTTPDeviceClientIP resolves the request source IP using the same
// header semantics as the DualPlane gateway's extractClientIP (right-most
// usable X-Forwarded-For hop when TrustedProxyHeaders is on, then X-Real-IP,
// then RemoteAddr). It returns ok=false when no valid address can be parsed.
func extractHTTPDeviceClientIP(r *http.Request, trustProxy bool) (netip.Addr, bool) {
	if r == nil {
		return netip.Addr{}, false
	}
	if trustProxy {
		if xff := strings.TrimSpace(r.Header.Get("X-Forwarded-For")); xff != "" {
			entries := strings.Split(xff, ",")
			for i := len(entries) - 1; i >= 0; i-- {
				if addr, err := netip.ParseAddr(strings.TrimSpace(entries[i])); err == nil {
					return addr.Unmap(), true
				}
			}
		}
		if xrip := strings.TrimSpace(r.Header.Get("X-Real-IP")); xrip != "" {
			if addr, err := netip.ParseAddr(xrip); err == nil {
				return addr.Unmap(), true
			}
		}
	}
	host := strings.TrimSpace(r.RemoteAddr)
	if host == "" {
		return netip.Addr{}, false
	}
	if ap, err := netip.ParseAddrPort(host); err == nil {
		return ap.Addr().Unmap(), true
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap(), true
	}
	if h, _, err := net.SplitHostPort(host); err == nil {
		if addr, err := netip.ParseAddr(h); err == nil {
			return addr.Unmap(), true
		}
	}
	return netip.Addr{}, false
}
