// Package admin implements the administration surfaces of the admin console:
// workspace/member/device/agent rosters and mutations, usage and memory
// reporting, A2A monitoring, notification delivery history, and the audit feed.
//
// Authorization is always enforced twice: PostgreSQL RLS scope injection for
// workspace-scoped access, plus an explicit role check in this package. Tables
// without RLS (devices, device_endpoints, users, model providers/models) are
// only reachable through the explicit checks and workspace-grant joins below.
package admin

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/gen/proto/admin/v1/adminv1connect"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/memory"
)

const (
	defaultPageLimit = 50
	maxPageLimit     = 200
)

// Service implements adminv1connect.AdminServiceHandler.
type Service struct {
	pool      *pgxpool.Pool
	retriever *memory.Retriever
	embedder  memory.Embedder
}

var _ adminv1connect.AdminServiceHandler = (*Service)(nil)

// Option customizes the admin service.
type Option func(*Service)

// WithMemoryRetriever injects the hybrid memory retriever used by
// SearchMemories. The zero value builds a default RRF retriever.
func WithMemoryRetriever(retriever *memory.Retriever) Option {
	return func(s *Service) {
		if retriever != nil {
			s.retriever = retriever
		}
	}
}

// WithEmbedder injects the shared lazy embedder used for server-side query
// embedding (SearchMemories) and the re-embed backfill (ReembedMemories). A nil
// embedder keeps search text-only and makes re-embed fail closed.
func WithEmbedder(embedder memory.Embedder) Option {
	return func(s *Service) {
		if embedder != nil {
			s.embedder = embedder
		}
	}
}

// NewService constructs an AdminService. Reads run through the RLS-enforcing
// pool exactly like the other hub services; the retriever is stateless and only
// reuses the same transaction, so it is safe to share with other callers.
func NewService(pool *pgxpool.Pool, opts ...Option) (*Service, error) {
	if pool == nil {
		return nil, db.ErrNilPool
	}
	s := &Service{pool: pool, retriever: memory.NewRetriever(0)}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

// requireUserPrincipal returns the authenticated human user. Device principals
// are rejected: device tokens are node-scoped and never administer a workspace.
func requireUserPrincipal(ctx context.Context) (auth.Principal, error) {
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok || !p.IsUser || p.UserID == nil {
		return auth.Principal{}, connect.NewError(connect.CodePermissionDenied, errors.New("authenticated user required"))
	}
	return p, nil
}

// resolveWorkspaceID enforces that a body workspace_id agrees with the
// authenticated X-Workspace-Id scope. One of the two must be present.
func resolveWorkspaceID(p auth.Principal, bodyWS string) (uuid.UUID, error) {
	trimmed := strings.TrimSpace(bodyWS)
	var reqWS *uuid.UUID
	if trimmed != "" {
		parsed, err := uuid.Parse(trimmed)
		if err != nil || parsed == uuid.Nil {
			return uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workspace_id"))
		}
		reqWS = &parsed
	}
	if p.WorkspaceID != nil && reqWS != nil && *p.WorkspaceID != *reqWS {
		return uuid.Nil, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
	}
	if reqWS != nil {
		return *reqWS, nil
	}
	if p.WorkspaceID != nil && *p.WorkspaceID != uuid.Nil {
		return *p.WorkspaceID, nil
	}
	return uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace_id (or X-Workspace-Id) is required"))
}

// normalizePagination validates limit/offset exactly like ListSessions.
func normalizePagination(limit, offset int32) (int32, int32, error) {
	if limit < 0 {
		return 0, 0, connect.NewError(connect.CodeInvalidArgument, errors.New("limit must be non-negative"))
	}
	if offset < 0 {
		return 0, 0, connect.NewError(connect.CodeInvalidArgument, errors.New("offset must be non-negative"))
	}
	if limit == 0 {
		limit = defaultPageLimit
	}
	if limit > maxPageLimit {
		limit = maxPageLimit
	}
	return limit, offset, nil
}

// requireActiveSystemAdminTx rejects disabled users and non-admin system roles.
// Mirrors vault/catalog requireSystemAdminTx.
func requireActiveSystemAdminTx(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	var role, status string
	err := tx.QueryRow(ctx, `SELECT system_role, status FROM users WHERE id = $1`, userID).Scan(&role, &status)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return connect.NewError(connect.CodePermissionDenied, errors.New("user not found"))
		}
		return err
	}
	if status != "active" {
		return connect.NewError(connect.CodePermissionDenied, errors.New("user account is disabled"))
	}
	if role != "owner" && role != "admin" {
		return connect.NewError(connect.CodePermissionDenied, errors.New("system owner or admin role required"))
	}
	return nil
}

// requireActiveUserTx rejects disabled callers for reads that do not otherwise
// touch a user row.
func requireActiveUserTx(ctx context.Context, tx pgx.Tx, userID uuid.UUID) error {
	var status string
	err := tx.QueryRow(ctx, `SELECT status FROM users WHERE id = $1`, userID).Scan(&status)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return connect.NewError(connect.CodePermissionDenied, errors.New("user not found"))
		}
		return err
	}
	if status != "active" {
		return connect.NewError(connect.CodePermissionDenied, errors.New("user account is disabled"))
	}
	return nil
}

// requireWorkspaceRoleTx returns the caller's role in wsID and rejects callers
// outside allowedRoles. It runs inside a scope/system transaction where the
// caller's own membership row is always visible.
func requireWorkspaceRoleTx(
	ctx context.Context,
	tx pgx.Tx,
	wsID, userID uuid.UUID,
	allowedRoles ...string,
) (string, error) {
	var role string
	err := tx.QueryRow(ctx,
		`SELECT role FROM workspace_members WHERE workspace_id = $1 AND user_id = $2`,
		wsID, userID,
	).Scan(&role)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", connect.NewError(connect.CodePermissionDenied, errors.New("caller is not a member of workspace"))
		}
		return "", err
	}
	for _, allowed := range allowedRoles {
		if role == allowed {
			return role, nil
		}
	}
	return "", connect.NewError(connect.CodePermissionDenied, errors.New("workspace owner or admin role required"))
}

func pgUUID(id uuid.UUID) pgtype.UUID {
	return pgtype.UUID{Bytes: id, Valid: true}
}

func pgUUIDString(id pgtype.UUID) string {
	if !id.Valid {
		return ""
	}
	return uuid.UUID(id.Bytes).String()
}

func pgUUIDPtrString(id pgtype.UUID) string {
	if !id.Valid {
		return ""
	}
	return uuid.UUID(id.Bytes).String()
}

func timestampOrNil(ts pgtype.Timestamptz) *timestamppb.Timestamp {
	if !ts.Valid {
		return nil
	}
	return timestamppb.New(ts.Time)
}

func workspaceRoleToProto(role string) authv1.WorkspaceRole {
	switch role {
	case "owner":
		return authv1.WorkspaceRole_WORKSPACE_ROLE_OWNER
	case "admin":
		return authv1.WorkspaceRole_WORKSPACE_ROLE_ADMIN
	case "member":
		return authv1.WorkspaceRole_WORKSPACE_ROLE_MEMBER
	case "viewer":
		return authv1.WorkspaceRole_WORKSPACE_ROLE_VIEWER
	default:
		return authv1.WorkspaceRole_WORKSPACE_ROLE_UNSPECIFIED
	}
}

func systemRoleToProto(role string) authv1.SystemRole {
	switch role {
	case "owner":
		return authv1.SystemRole_SYSTEM_ROLE_OWNER
	case "admin":
		return authv1.SystemRole_SYSTEM_ROLE_ADMIN
	case "member":
		return authv1.SystemRole_SYSTEM_ROLE_MEMBER
	default:
		return authv1.SystemRole_SYSTEM_ROLE_UNSPECIFIED
	}
}

func userStatusToProto(status string) authv1.UserStatus {
	switch status {
	case "active":
		return authv1.UserStatus_USER_STATUS_ACTIVE
	case "disabled":
		return authv1.UserStatus_USER_STATUS_DISABLED
	default:
		return authv1.UserStatus_USER_STATUS_UNSPECIFIED
	}
}

func authProviderToProto(provider string) authv1.AuthProvider {
	switch provider {
	case "local":
		return authv1.AuthProvider_AUTH_PROVIDER_LOCAL
	case "oidc":
		return authv1.AuthProvider_AUTH_PROVIDER_OIDC
	case "passkey":
		return authv1.AuthProvider_AUTH_PROVIDER_PASSKEY
	default:
		return authv1.AuthProvider_AUTH_PROVIDER_UNSPECIFIED
	}
}

func systemRoleFromProto(role authv1.SystemRole) (string, error) {
	switch role {
	case authv1.SystemRole_SYSTEM_ROLE_UNSPECIFIED:
		return "", nil
	case authv1.SystemRole_SYSTEM_ROLE_OWNER:
		return "owner", nil
	case authv1.SystemRole_SYSTEM_ROLE_ADMIN:
		return "admin", nil
	case authv1.SystemRole_SYSTEM_ROLE_MEMBER:
		return "member", nil
	default:
		return "", connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported system_role %s", role))
	}
}

func userStatusFromProto(status authv1.UserStatus) (string, error) {
	switch status {
	case authv1.UserStatus_USER_STATUS_UNSPECIFIED:
		return "", nil
	case authv1.UserStatus_USER_STATUS_ACTIVE:
		return "active", nil
	case authv1.UserStatus_USER_STATUS_DISABLED:
		return "disabled", nil
	default:
		return "", connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported user status %s", status))
	}
}

func deviceStatusFromProto(status adminv1.DeviceStatus) (string, error) {
	switch status {
	case adminv1.DeviceStatus_DEVICE_STATUS_UNSPECIFIED:
		return "", nil
	case adminv1.DeviceStatus_DEVICE_STATUS_ONLINE:
		return "online", nil
	case adminv1.DeviceStatus_DEVICE_STATUS_OFFLINE:
		return "offline", nil
	case adminv1.DeviceStatus_DEVICE_STATUS_BUSY:
		return "busy", nil
	case adminv1.DeviceStatus_DEVICE_STATUS_REVOKED:
		return "revoked", nil
	default:
		return "", connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported device status %s", status))
	}
}

func deviceAccessModeToProto(mode string) authv1.DeviceAccessMode {
	switch mode {
	case "execute":
		return authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_EXECUTE
	case "read_only":
		return authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_READ_ONLY
	default:
		return authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_UNSPECIFIED
	}
}

func queryPtr(query string) *string {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}
