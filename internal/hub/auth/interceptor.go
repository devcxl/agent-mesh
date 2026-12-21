package auth

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
	"github.com/devcxl/agent-mesh/gen/proto/enrollment/v1/enrollmentv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
)

const (
	// HeaderAuthorization carries the Bearer Access JWT or Device JWT.
	HeaderAuthorization = "Authorization"
	// HeaderWorkspaceID optionally selects the target workspace UUID for an RPC.
	HeaderWorkspaceID = "X-Workspace-Id"
	// HeaderDeviceToken optionally carries the WireGuard device session JWT.
	HeaderDeviceToken = "X-Device-Token"
)

var wgMeshPrefix = netip.MustParsePrefix("10.66.0.0/16")

var defaultAllowlistedProcedures = map[string]struct{}{
	authv1connect.AuthServiceLoginLocalProcedure:           {},
	authv1connect.AuthServiceLoginOIDCProcedure:            {},
	authv1connect.AuthServiceBeginPasskeyLoginProcedure:    {},
	authv1connect.AuthServiceFinishPasskeyLoginProcedure:   {},
	authv1connect.AuthServiceRefreshTokenProcedure:         {},
	enrollmentv1connect.EnrollmentServiceJoinMeshProcedure: {},
}

// Principal describes the authenticated user and/or device actor for an RPC.
type Principal struct {
	UserID           *uuid.UUID
	DeviceID         *uuid.UUID
	WorkspaceID      *uuid.UUID
	UserRole         string
	DeviceAccessMode string
	IsUser           bool
	IsDevice         bool
}

type principalContextKey struct{}

// ContextWithPrincipal attaches a Principal to ctx.
func ContextWithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalContextKey{}, p)
}

// PrincipalFromContext extracts the authenticated Principal from ctx, if present.
func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalContextKey{}).(Principal)
	if !ok || (!p.IsUser && !p.IsDevice) {
		return Principal{}, false
	}
	return p, true
}

// scopeFromPrincipal derives a fail-closed db.Scope from the Principal in ctx.
// For human user principals (IsUser == true), DeviceID is intentionally omitted so PostgreSQL
// RLS policies evaluate strictly against user membership/role rather than device execute grants.
func scopeFromPrincipal(ctx context.Context) (db.Scope, bool) {
	p, ok := PrincipalFromContext(ctx)
	if !ok {
		return db.Scope{}, false
	}
	if p.IsUser {
		if p.UserID == nil {
			return db.Scope{}, false
		}
		return db.Scope{
			UserID:      p.UserID,
			WorkspaceID: p.WorkspaceID,
		}, true
	}
	if p.IsDevice {
		if p.DeviceID == nil {
			return db.Scope{}, false
		}
		return db.Scope{
			DeviceID:    p.DeviceID,
			WorkspaceID: p.WorkspaceID,
		}, true
	}
	return db.Scope{}, false
}

type workspaceIDGetter interface {
	GetWorkspaceId() string
}

// InterceptorConfig configures ConnectInterceptor behavior.
type InterceptorConfig struct {
	// ExtraAllowlistedProcedures adds additional unauthenticated procedures if needed.
	ExtraAllowlistedProcedures []string
	// PeerIPExtractor optionally extracts the peer IP (e.g. in tests or behind a trusted TLS terminator).
	// By default, only req.Peer().Addr is parsed.
	PeerIPExtractor func(headers http.Header, peerAddr string) (netip.Addr, bool)
	// AllowLoopbackDeviceAuth permits device tokens over loopback without a
	// matching WireGuard IP. It exists only for local/E2E harnesses where the
	// real Node cannot own 10.66.x. Default false; token status, token version,
	// device revocation, and workspace grants are still enforced.
	AllowLoopbackDeviceAuth bool
}

// ConnectInterceptor validates Bearer Access JWTs and WireGuard Device JWTs for ConnectRPC handlers.
type ConnectInterceptor struct {
	pool      *pgxpool.Pool
	jwt       *JWTManager
	allowlist map[string]struct{}
	peerIP    func(headers http.Header, peerAddr string) (netip.Addr, bool)
	// allowLoopbackDeviceAuth mirrors InterceptorConfig.AllowLoopbackDeviceAuth.
	allowLoopbackDeviceAuth bool
}

// NewConnectInterceptor constructs a ConnectInterceptor backed by pool and jwt.
func NewConnectInterceptor(pool *pgxpool.Pool, jwt *JWTManager, cfg ...InterceptorConfig) (*ConnectInterceptor, error) {
	if pool == nil {
		return nil, db.ErrNilPool
	}
	if jwt == nil {
		return nil, errors.New("auth: JWTManager must not be nil")
	}

	allowlist := make(map[string]struct{}, len(defaultAllowlistedProcedures))
	for k := range defaultAllowlistedProcedures {
		allowlist[k] = struct{}{}
	}
	peerIP := defaultPeerIPExtractor
	allowLoopbackDeviceAuth := false
	if len(cfg) > 0 {
		for _, proc := range cfg[0].ExtraAllowlistedProcedures {
			if proc != "" {
				allowlist[proc] = struct{}{}
			}
		}
		if cfg[0].PeerIPExtractor != nil {
			peerIP = cfg[0].PeerIPExtractor
		}
		allowLoopbackDeviceAuth = cfg[0].AllowLoopbackDeviceAuth
	}

	return &ConnectInterceptor{
		pool:                    pool,
		jwt:                     jwt,
		allowlist:               allowlist,
		peerIP:                  peerIP,
		allowLoopbackDeviceAuth: allowLoopbackDeviceAuth,
	}, nil
}

// WrapUnary implements connect.Interceptor for unary RPCs.
func (i *ConnectInterceptor) WrapUnary(next connect.UnaryFunc) connect.UnaryFunc {
	return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
		// The WSS tunnel authenticates the device at the transport layer and
		// forwards a trusted Principal. Never re-authenticate by public peer IP
		// or an overwritable user JWT for such requests.
		if _, ok := PrincipalFromContext(ctx); ok {
			return next(ctx, req)
		}
		if _, ok := i.allowlist[req.Spec().Procedure]; ok {
			return next(ctx, req)
		}

		var bodyWorkspaceID string
		if getter, ok := req.Any().(workspaceIDGetter); ok {
			bodyWorkspaceID = getter.GetWorkspaceId()
		}

		principal, err := i.authenticate(ctx, req.Header(), req.Peer().Addr, bodyWorkspaceID)
		if err != nil {
			return nil, err
		}

		return next(ContextWithPrincipal(ctx, principal), req)
	}
}

// WrapStreamingClient implements connect.Interceptor (no-op on client side).
func (i *ConnectInterceptor) WrapStreamingClient(next connect.StreamingClientFunc) connect.StreamingClientFunc {
	return next
}

// WrapStreamingHandler implements connect.Interceptor for server/bidi streaming RPCs.
func (i *ConnectInterceptor) WrapStreamingHandler(next connect.StreamingHandlerFunc) connect.StreamingHandlerFunc {
	return func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		if _, ok := PrincipalFromContext(ctx); ok {
			return next(ctx, conn)
		}
		if _, ok := i.allowlist[conn.Spec().Procedure]; ok {
			return next(ctx, conn)
		}

		principal, err := i.authenticate(ctx, conn.RequestHeader(), conn.Peer().Addr, "")
		if err != nil {
			return err
		}

		return next(ContextWithPrincipal(ctx, principal), conn)
	}
}

func (i *ConnectInterceptor) authenticate(
	ctx context.Context,
	headers http.Header,
	peerAddr string,
	bodyWorkspaceID string,
) (Principal, error) {
	wsID, err := extractWorkspaceID(headers.Get(HeaderWorkspaceID), bodyWorkspaceID)
	if err != nil {
		return Principal{}, connect.NewError(connect.CodeInvalidArgument, err)
	}

	if devToken := strings.TrimSpace(headers.Get(HeaderDeviceToken)); devToken != "" {
		return i.authenticateDeviceToken(ctx, devToken, headers, peerAddr, wsID)
	}

	bearer, ok := extractBearerToken(headers.Get(HeaderAuthorization))
	if !ok {
		return Principal{}, connect.NewError(connect.CodeUnauthenticated, errors.New("missing bearer token"))
	}

	accessClaims, err := i.jwt.VerifyAccessToken(bearer)
	if err != nil {
		if errors.Is(err, ErrWrongTokenType) {
			return i.authenticateDeviceToken(ctx, bearer, headers, peerAddr, wsID)
		}
		return Principal{}, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid or expired access token"))
	}

	return i.authenticateUserClaims(ctx, accessClaims, wsID)
}

func (i *ConnectInterceptor) authenticateUserClaims(
	ctx context.Context,
	claims AccessTokenClaims,
	wsID *uuid.UUID,
) (Principal, error) {
	var principal Principal
	var authErr error

	txErr := db.WithSystemTx(ctx, i.pool, func(ctx context.Context, tx pgx.Tx) error {
		var status string
		var tokenVersion int32
		err := tx.QueryRow(ctx,
			`SELECT status, token_version FROM users WHERE id = $1`,
			claims.UserID,
		).Scan(&status, &tokenVersion)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("user not found"))
				return nil
			}
			return err
		}
		if status != "active" {
			authErr = connect.NewError(connect.CodePermissionDenied, errors.New("user account is disabled"))
			return nil
		}
		if tokenVersion != claims.UserTokenVersion {
			authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("access token version revoked"))
			return nil
		}

		if claims.DeviceID != nil {
			var devStatus string
			var devTokenVersion int32
			err := tx.QueryRow(ctx,
				`SELECT status, auth_token_version FROM devices WHERE id = $1`,
				*claims.DeviceID,
			).Scan(&devStatus, &devTokenVersion)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("device not found"))
					return nil
				}
				return err
			}
			if devStatus == "revoked" {
				authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("device is revoked"))
				return nil
			}
			if devTokenVersion != claims.DeviceTokenVersion {
				authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("device token version revoked"))
				return nil
			}
		}

		var userRole string
		if wsID != nil {
			err := tx.QueryRow(ctx,
				`SELECT role FROM workspace_members WHERE workspace_id = $1 AND user_id = $2`,
				*wsID, claims.UserID,
			).Scan(&userRole)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					authErr = connect.NewError(connect.CodePermissionDenied, errors.New("user is not a member of workspace"))
					return nil
				}
				return err
			}
		}

		uid := claims.UserID
		principal = Principal{
			UserID:      &uid,
			DeviceID:    claims.DeviceID,
			WorkspaceID: wsID,
			UserRole:    userRole,
			IsUser:      true,
		}
		return nil
	})
	if txErr != nil {
		return Principal{}, connect.NewError(connect.CodeInternal, fmt.Errorf("auth lookup failed: %w", txErr))
	}
	if authErr != nil {
		return Principal{}, authErr
	}
	return principal, nil
}

func (i *ConnectInterceptor) authenticateDeviceToken(
	ctx context.Context,
	tokenString string,
	headers http.Header,
	peerAddr string,
	wsID *uuid.UUID,
) (Principal, error) {
	remoteIP, ok := i.peerIP(headers, peerAddr)
	if !ok {
		return Principal{}, connect.NewError(connect.CodeUnauthenticated, errors.New("device authentication requires WireGuard mesh peer IP"))
	}
	if preflight, _ := devicePeerAccepted(remoteIP, nil, i.allowLoopbackDeviceAuth); !preflight {
		return Principal{}, connect.NewError(connect.CodeUnauthenticated, errors.New("device authentication requires WireGuard mesh peer IP"))
	}

	claims, err := i.jwt.VerifyDeviceToken(tokenString)
	if err != nil {
		return Principal{}, connect.NewError(connect.CodeUnauthenticated, errors.New("invalid or expired device token"))
	}

	var principal Principal
	var authErr error

	txErr := db.WithSystemTx(ctx, i.pool, func(ctx context.Context, tx pgx.Tx) error {
		var devStatus string
		var devTokenVersion int32
		var wgIP *netip.Prefix
		err := tx.QueryRow(ctx,
			`SELECT status, auth_token_version, wg_ip FROM devices WHERE id = $1`,
			claims.DeviceID,
		).Scan(&devStatus, &devTokenVersion, &wgIP)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("device not found"))
				return nil
			}
			return err
		}
		if devStatus == "revoked" {
			authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("device is revoked"))
			return nil
		}
		if devTokenVersion != claims.DeviceTokenVersion {
			authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("device token version revoked"))
			return nil
		}
		if _, verified := devicePeerAccepted(remoteIP, wgIP, i.allowLoopbackDeviceAuth); !verified {
			authErr = connect.NewError(connect.CodeUnauthenticated, errors.New("peer IP does not match registered WireGuard IP"))
			return nil
		}

		var accessMode string
		if wsID != nil {
			err := tx.QueryRow(ctx,
				`SELECT access_mode FROM device_workspaces WHERE device_id = $1 AND workspace_id = $2`,
				claims.DeviceID, *wsID,
			).Scan(&accessMode)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					authErr = connect.NewError(connect.CodePermissionDenied, errors.New("device does not have access to workspace"))
					return nil
				}
				return err
			}
		}

		did := claims.DeviceID
		principal = Principal{
			DeviceID:         &did,
			WorkspaceID:      wsID,
			DeviceAccessMode: accessMode,
			IsDevice:         true,
		}
		return nil
	})
	if txErr != nil {
		return Principal{}, connect.NewError(connect.CodeInternal, fmt.Errorf("device auth lookup failed: %w", txErr))
	}
	if authErr != nil {
		return Principal{}, authErr
	}
	return principal, nil
}

func extractBearerToken(headerVal string) (string, bool) {
	headerVal = strings.TrimSpace(headerVal)
	if len(headerVal) < 7 {
		return "", false
	}
	if !strings.EqualFold(headerVal[:7], "Bearer ") {
		return "", false
	}
	tok := strings.TrimSpace(headerVal[7:])
	if tok == "" {
		return "", false
	}
	return tok, true
}

func extractWorkspaceID(headerVal, bodyVal string) (*uuid.UUID, error) {
	h := strings.TrimSpace(headerVal)
	b := strings.TrimSpace(bodyVal)
	if h == "" && b == "" {
		return nil, nil
	}

	var parsedHeader uuid.UUID
	if h != "" {
		id, err := uuid.Parse(h)
		if err != nil || id == uuid.Nil {
			return nil, fmt.Errorf("invalid %s header UUID", HeaderWorkspaceID)
		}
		parsedHeader = id
	}
	var parsedBody uuid.UUID
	if b != "" {
		id, err := uuid.Parse(b)
		if err != nil || id == uuid.Nil {
			return nil, errors.New("invalid workspace_id UUID")
		}
		parsedBody = id
	}

	if h != "" && b != "" && parsedHeader != parsedBody {
		return nil, fmt.Errorf("%s header does not match request workspace_id", HeaderWorkspaceID)
	}
	if h != "" {
		return &parsedHeader, nil
	}
	return &parsedBody, nil
}

func defaultPeerIPExtractor(_ http.Header, peerAddr string) (netip.Addr, bool) {
	addrStr := strings.TrimSpace(peerAddr)
	if addrStr == "" {
		return netip.Addr{}, false
	}
	if ap, err := netip.ParseAddrPort(addrStr); err == nil {
		return ap.Addr().Unmap(), true
	}
	if addr, err := netip.ParseAddr(addrStr); err == nil {
		return addr.Unmap(), true
	}
	if host, _, err := net.SplitHostPort(addrStr); err == nil {
		if addr, err := netip.ParseAddr(host); err == nil {
			return addr.Unmap(), true
		}
	}
	return netip.Addr{}, false
}

// devicePeerAccepted is the device-token peer-IP policy. preflight rejects
// addresses that can never belong to a mesh client before any DB lookup;
// verified additionally requires the registered wg_ip when one is known.
// allowLoopback is the explicitly opt-in E2E/test bypass.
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
	if !wgMeshPrefix.Contains(ip) {
		return false
	}
	b := ip.As4()
	// Reject network (.0.0), Hub (.0.1), and broadcast (.255.255).
	if (b[2] == 0 && (b[3] == 0 || b[3] == 1)) || (b[2] == 255 && b[3] == 255) {
		return false
	}
	return true
}
