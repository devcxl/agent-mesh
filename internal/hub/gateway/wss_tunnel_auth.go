package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

// ConnectRPC streams use POST even for pure reads. These procedures are safe
// for `read_only` devices even though they arrive as POST.
var readOnlyTunnelProcedures = map[string]struct{}{
	hubv1connect.HubControlServiceSubscribeSessionStreamProcedure: {},
	hubv1connect.HubControlServiceListMessagesProcedure:           {},
	hubv1connect.HubControlServiceListSessionsProcedure:           {},
}

// Access modes granted through `device_workspaces`.
const (
	TunnelAccessExecute  = "execute"
	TunnelAccessReadOnly = "read_only"
)

// TunnelAuthRequest is the authentication input extracted from an upgrade request.
type TunnelAuthRequest struct {
	// Token is the Hub-signed Device JWT (`session_token`).
	Token string
	// WorkspaceID is the requested workspace, if any.
	WorkspaceID *uuid.UUID
	// RemoteAddr is the public peer address (for logging / rate limiting).
	RemoteAddr string
	// UserAgent is the client user agent.
	UserAgent string
}

// TunnelIdentity is the authenticated device and its workspace scope.
type TunnelIdentity struct {
	Scope      db.Scope
	AccessMode string
	DeviceID   uuid.UUID
}

// TunnelAuthenticator validates a tunnel upgrade request and resolves its device scope.
// Implementations MUST fail closed and MUST enforce revoked-device and workspace-access rules.
type TunnelAuthenticator interface {
	AuthenticateTunnel(ctx context.Context, req TunnelAuthRequest) (TunnelIdentity, error)
}

// TunnelAuthError carries the HTTP status a denial maps to. Errors that are not a
// *TunnelAuthError are treated as internal failures and never reveal details to the peer.
type TunnelAuthError struct {
	Status  int
	Code    string
	Message string
}

func (e *TunnelAuthError) Error() string {
	return fmt.Sprintf("gateway: tunnel auth denied (%d %s): %s", e.Status, e.Code, e.Message)
}

// TunnelAccessError describes a frame-level access denial.
type TunnelAccessError struct {
	Status int
	Reason string
}

func (e *TunnelAccessError) Error() string { return e.Reason }

// DBDeviceAuthenticator validates Device JWTs against the `devices` table and resolves
// `device_workspaces` access mode, mirroring the WireGuard ConnectInterceptor device path
// except that peer-IP binding is replaced by WSS transport authentication.
type DBDeviceAuthenticator struct {
	pool *pgxpool.Pool
	jwt  *auth.JWTManager
}

// NewDBDeviceAuthenticator constructs a DB-backed tunnel authenticator.
func NewDBDeviceAuthenticator(pool *pgxpool.Pool, jwt *auth.JWTManager) (*DBDeviceAuthenticator, error) {
	if pool == nil {
		return nil, db.ErrNilPool
	}
	if jwt == nil {
		return nil, errors.New("gateway: device JWT manager is required")
	}
	return &DBDeviceAuthenticator{pool: pool, jwt: jwt}, nil
}

// AuthenticateTunnel implements TunnelAuthenticator.
func (a *DBDeviceAuthenticator) AuthenticateTunnel(ctx context.Context, req TunnelAuthRequest) (TunnelIdentity, error) {
	if strings.TrimSpace(req.Token) == "" {
		return TunnelIdentity{}, &TunnelAuthError{Status: http.StatusUnauthorized, Code: "unauthenticated", Message: "device token is required"}
	}
	claims, err := a.jwt.VerifyDeviceToken(strings.TrimSpace(req.Token))
	if err != nil {
		return TunnelIdentity{}, &TunnelAuthError{Status: http.StatusUnauthorized, Code: "unauthenticated", Message: "invalid or expired device token"}
	}

	identity := TunnelIdentity{
		DeviceID: claims.DeviceID,
		Scope:    db.Scope{DeviceID: &claims.DeviceID, WorkspaceID: req.WorkspaceID},
	}
	var deny *TunnelAuthError
	txErr := db.WithSystemTx(ctx, a.pool, func(ctx context.Context, tx pgx.Tx) error {
		var (
			status     string
			tokenVer   int32
			accessMode string
		)
		err := tx.QueryRow(ctx,
			`SELECT status, auth_token_version FROM devices WHERE id = $1`,
			claims.DeviceID,
		).Scan(&status, &tokenVer)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				deny = &TunnelAuthError{Status: http.StatusUnauthorized, Code: "unauthenticated", Message: "device not found"}
				return nil
			}
			return err
		}
		if status == "revoked" {
			deny = &TunnelAuthError{Status: http.StatusUnauthorized, Code: "unauthenticated", Message: "device is revoked"}
			return nil
		}
		if tokenVer != claims.DeviceTokenVersion {
			deny = &TunnelAuthError{Status: http.StatusUnauthorized, Code: "unauthenticated", Message: "device token version revoked"}
			return nil
		}
		if req.WorkspaceID != nil {
			err := tx.QueryRow(ctx,
				`SELECT access_mode FROM device_workspaces WHERE device_id = $1 AND workspace_id = $2`,
				claims.DeviceID, *req.WorkspaceID,
			).Scan(&accessMode)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					deny = &TunnelAuthError{Status: http.StatusForbidden, Code: "permission_denied", Message: "device does not have access to workspace"}
					return nil
				}
				return err
			}
		}
		identity.AccessMode = accessMode
		return nil
	})
	if txErr != nil {
		return TunnelIdentity{}, fmt.Errorf("gateway: tunnel device lookup: %w", txErr)
	}
	if deny != nil {
		return TunnelIdentity{}, deny
	}
	return identity, nil
}

// readOnlyHTTPMethods never mutate server state.
var readOnlyHTTPMethods = map[string]struct{}{
	http.MethodGet:     {},
	http.MethodHead:    {},
	http.MethodOptions: {},
}

// writeHTTPMethods carry control-plane mutations and require `execute` device access.
var writeHTTPMethods = map[string]struct{}{
	http.MethodPost:   {},
	http.MethodPut:    {},
	http.MethodPatch:  {},
	http.MethodDelete: {},
}

// EvaluateTunnelAccess applies the `device_workspaces.access_mode` contract to a tunneled
// request: `execute` may read and write, `read_only` may only read, and any unknown/empty mode
// is denied (fail closed).
func EvaluateTunnelAccess(accessMode, method, path string) error {
	normalized := strings.ToUpper(strings.TrimSpace(method))
	if normalized == "" {
		return &TunnelAccessError{Status: http.StatusBadRequest, Reason: "request method is required"}
	}
	mode := strings.TrimSpace(accessMode)
	switch mode {
	case TunnelAccessExecute, TunnelAccessReadOnly:
	default:
		return &TunnelAccessError{Status: http.StatusForbidden, Reason: "device has no workspace access mode"}
	}
	if _, ok := readOnlyHTTPMethods[normalized]; ok {
		return nil
	}
	if _, ok := writeHTTPMethods[normalized]; ok {
		if mode == TunnelAccessExecute {
			return nil
		}
		// ConnectRPC encodes even read-only RPCs as POST; allow an explicit
		// allowlist of side-effect-free procedures for read_only devices.
		if _, readOnly := readOnlyTunnelProcedures[path]; readOnly {
			return nil
		}
		return &TunnelAccessError{
			Status: http.StatusForbidden,
			Reason: fmt.Sprintf("device access_mode %q cannot perform %s %s", mode, normalized, path),
		}
	}
	return &TunnelAccessError{Status: http.StatusMethodNotAllowed, Reason: "unsupported tunnel method " + normalized}
}

// TunnelRequestPath normalizes a tunnel frame path and rejects authority-style or traversal
// targets before they reach the backend handler.
func TunnelRequestPath(raw string) (string, string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", "", errors.New("gateway: tunnel request path is required")
	}
	parsed, err := url.ParseRequestURI(trimmed)
	if err != nil {
		return "", "", fmt.Errorf("gateway: invalid tunnel request path: %w", err)
	}
	if parsed.Host != "" || parsed.Scheme != "" {
		return "", "", errors.New("gateway: tunnel request path must be relative")
	}
	path := parsed.Path
	if path == "" || !strings.HasPrefix(path, "/") {
		return "", "", errors.New("gateway: tunnel request path must be absolute")
	}
	if strings.Contains(path, "..") {
		return "", "", errors.New("gateway: tunnel request path must not contain traversal segments")
	}
	return path, parsed.RawQuery, nil
}
