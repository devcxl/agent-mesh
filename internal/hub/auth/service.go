package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/protobuf/types/known/timestamppb"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/audit"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

var _ authv1connect.AuthServiceHandler = (*Service)(nil)

// ServiceOption configures optional dependencies on auth.Service.
type ServiceOption func(*Service)

// WithOIDCVerifier attaches an OIDCVerifier for LoginOIDC.
func WithOIDCVerifier(v OIDCVerifier) ServiceOption {
	return func(s *Service) {
		s.oidcVerifier = v
	}
}

// WithRefreshTokenTTL overrides the default 30-day refresh token TTL.
func WithRefreshTokenTTL(ttl time.Duration) ServiceOption {
	return func(s *Service) {
		if ttl > 0 {
			s.refreshTTL = ttl
		}
	}
}

// WithServiceClock overrides the clock used by Service.
func WithServiceClock(now func() time.Time) ServiceOption {
	return func(s *Service) {
		if now != nil {
			s.now = now
		}
	}
}

// WithPasskey enables the passkey RPCs. rp must match the verifier's relying
// party configuration. Passing a nil verifier or store keeps the feature
// disabled and makes every passkey RPC fail with FailedPrecondition.
func WithPasskey(verifier PasskeyVerifier, store PasskeyStore, rp PasskeyRelyingParty) ServiceOption {
	return func(s *Service) {
		s.passkeyVerifier = verifier
		s.passkeyStore = store
		s.passkeyRP = rp
	}
}

// Service implements authv1connect.AuthServiceHandler.
type Service struct {
	pool            *pgxpool.Pool
	jwt             *JWTManager
	oidcVerifier    OIDCVerifier
	passkeyVerifier PasskeyVerifier
	passkeyStore    PasskeyStore
	passkeyRP       PasskeyRelyingParty
	refreshTTL      time.Duration
	now             func() time.Time
}

// NewService constructs an AuthService implementation.
func NewService(pool *pgxpool.Pool, jwt *JWTManager, opts ...ServiceOption) (*Service, error) {
	if pool == nil {
		return nil, db.ErrNilPool
	}
	if jwt == nil {
		return nil, errors.New("auth: JWTManager must not be nil")
	}
	s := &Service{
		pool:       pool,
		jwt:        jwt,
		refreshTTL: DefaultRefreshTokenTTL,
		now:        time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

type userRow struct {
	ID              uuid.UUID
	Email           *string
	DisplayName     string
	SystemRole      string
	Status          string
	AuthProvider    string
	ExternalSubject *string
	PasswordHash    *string
	TokenVersion    int32
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

type deviceRow struct {
	ID                uuid.UUID
	DeviceFingerprint string
	Status            string
	AuthTokenVersion  int32
	OwnerUserID       *uuid.UUID
}

// LoginLocal authenticates a local user with email and bcrypt password, issues an Access JWT
// and an opaque refresh token in a new rotation family.
func (s *Service) LoginLocal(
	ctx context.Context,
	req *connect.Request[authv1.LoginLocalRequest],
) (*connect.Response[authv1.LoginLocalResponse], error) {
	email := normalizeEmail(req.Msg.GetEmail())
	password := req.Msg.GetPassword()
	if email == "" || password == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("email and password are required"))
	}

	var accessToken, refreshToken string
	var expiresAt time.Time
	var userProto *authv1.User
	var rpcErr error

	txErr := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		u, err := getUserByEmailTx(ctx, tx, email)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				rpcErr = connect.NewError(connect.CodeUnauthenticated, errors.New("invalid credentials"))
				return nil
			}
			return err
		}
		if u.PasswordHash == nil || *u.PasswordHash == "" {
			rpcErr = connect.NewError(connect.CodeUnauthenticated, errors.New("invalid credentials"))
			return nil
		}
		if err := bcrypt.CompareHashAndPassword([]byte(*u.PasswordHash), []byte(password)); err != nil {
			rpcErr = connect.NewError(connect.CodeUnauthenticated, errors.New("invalid credentials"))
			return nil
		}
		if u.Status != "active" {
			rpcErr = connect.NewError(connect.CodePermissionDenied, errors.New("user account is disabled"))
			return nil
		}

		dev, err := s.resolveOrCreateClientDeviceTx(ctx, tx, u.ID, req.Msg.GetDeviceId(), req.Msg.GetDeviceFingerprint())
		if err != nil {
			var connectErr *connect.Error
			if errors.As(err, &connectErr) {
				rpcErr = connectErr
				return nil
			}
			return err
		}

		accessToken, refreshToken, expiresAt, err = s.issueSessionTokensTx(ctx, tx, u, dev, uuid.New(), nil)
		if err != nil {
			return err
		}
		userProto = userRowToProto(u)
		return nil
	})
	if txErr != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("login failed: %w", txErr))
	}
	if rpcErr != nil {
		return nil, rpcErr
	}

	return connect.NewResponse(&authv1.LoginLocalResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresAt:    timestamppb.New(expiresAt),
		User:         userProto,
	}), nil
}

// LoginOIDC verifies an external OIDC credential via the configured OIDCVerifier and issues session tokens.
func (s *Service) LoginOIDC(
	ctx context.Context,
	req *connect.Request[authv1.LoginOIDCRequest],
) (*connect.Response[authv1.LoginOIDCResponse], error) {
	if s.oidcVerifier == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, ErrOIDCNotConfigured)
	}

	identity, err := s.oidcVerifier.Verify(ctx, req.Msg)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, fmt.Errorf("%w: %v", ErrOIDCVerificationFailed, err))
	}
	if identity == nil || strings.TrimSpace(identity.Subject) == "" {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("OIDC verifier returned empty subject"))
	}
	// Fail closed: never provision or link accounts from an unverified email.
	// StaticOIDCVerifier exists for tests and must also assert the claim.
	if !identity.EmailVerified {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("OIDC email is not verified"))
	}

	provider := strings.ToLower(strings.TrimSpace(identity.Provider))
	if provider == "" {
		provider = strings.ToLower(strings.TrimSpace(req.Msg.GetProvider()))
	}
	extSub := formatExternalSubject(provider, identity.Subject)
	email := normalizeEmail(identity.Email)
	displayName := strings.TrimSpace(identity.DisplayName)
	if displayName == "" {
		if email != "" {
			displayName = email
		} else {
			displayName = extSub
		}
	}

	var accessToken, refreshToken string
	var expiresAt time.Time
	var userProto *authv1.User
	var rpcErr error

	txErr := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		u, err := getUserByExternalSubjectTx(ctx, tx, "oidc", extSub)
		if err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				return err
			}
			// Prevent hijacking an existing local account via unverified email overlap.
			if email != "" {
				if _, emailErr := getUserByEmailTx(ctx, tx, email); emailErr == nil {
					rpcErr = connect.NewError(connect.CodeFailedPrecondition, errors.New("email is already registered with another authentication provider"))
					return nil
				} else if !errors.Is(emailErr, pgx.ErrNoRows) {
					return emailErr
				}
			}

			var emailPtr *string
			if email != "" {
				emailPtr = &email
			}
			u, err = createUserTx(ctx, tx, uuid.New(), emailPtr, displayName, "member", "active", "oidc", &extSub, nil)
			if err != nil {
				return err
			}
		}

		if u.Status != "active" {
			rpcErr = connect.NewError(connect.CodePermissionDenied, errors.New("user account is disabled"))
			return nil
		}

		dev, err := s.resolveOrCreateClientDeviceTx(ctx, tx, u.ID, req.Msg.GetDeviceId(), req.Msg.GetDeviceFingerprint())
		if err != nil {
			var connectErr *connect.Error
			if errors.As(err, &connectErr) {
				rpcErr = connectErr
				return nil
			}
			return err
		}

		accessToken, refreshToken, expiresAt, err = s.issueSessionTokensTx(ctx, tx, u, dev, uuid.New(), nil)
		if err != nil {
			return err
		}
		userProto = userRowToProto(u)
		return nil
	})
	if txErr != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("oidc login failed: %w", txErr))
	}
	if rpcErr != nil {
		return nil, rpcErr
	}

	return connect.NewResponse(&authv1.LoginOIDCResponse{
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		ExpiresAt:    timestamppb.New(expiresAt),
		User:         userProto,
	}), nil
}

// RefreshToken rotates an active refresh token and atomically revokes the entire token family
// if a previously rotated or revoked token is replayed.
func (s *Service) RefreshToken(
	ctx context.Context,
	req *connect.Request[authv1.RefreshTokenRequest],
) (*connect.Response[authv1.RefreshTokenResponse], error) {
	rawToken := strings.TrimSpace(req.Msg.GetRefreshToken())
	if rawToken == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("refresh_token is required"))
	}
	tokenHash := hashOpaqueToken(rawToken)

	var accessToken, newRefreshToken string
	var expiresAt time.Time
	var userProto *authv1.User
	var rpcErr error

	txErr := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		var rtID, rtUserID, rtDeviceID, rtFamilyID uuid.UUID
		var rtExpiresAt time.Time
		var rtRevokedAt *time.Time

		err := tx.QueryRow(ctx, `
			SELECT id, user_id, device_id, family_id, expires_at, revoked_at
			FROM auth_refresh_tokens
			WHERE token_hash = $1
			FOR UPDATE`,
			tokenHash,
		).Scan(&rtID, &rtUserID, &rtDeviceID, &rtFamilyID, &rtExpiresAt, &rtRevokedAt)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				rpcErr = connect.NewError(connect.CodeUnauthenticated, errors.New("invalid refresh token"))
				return nil
			}
			return err
		}

		// Replay detection: token was already rotated or revoked -> revoke entire family and commit!
		if rtRevokedAt != nil {
			if _, err := tx.Exec(ctx, `
				UPDATE auth_refresh_tokens
				SET revoked_at = COALESCE(revoked_at, $2)
				WHERE family_id = $1 AND revoked_at IS NULL`,
				rtFamilyID, s.now().UTC(),
			); err != nil {
				return err
			}
			rpcErr = connect.NewError(connect.CodeUnauthenticated, errors.New("refresh token replay detected; token family revoked"))
			return nil
		}

		now := s.now().UTC()
		if !rtExpiresAt.After(now) {
			if _, err := tx.Exec(ctx, `
				UPDATE auth_refresh_tokens
				SET revoked_at = COALESCE(revoked_at, $2)
				WHERE id = $1 AND revoked_at IS NULL`,
				rtID, now,
			); err != nil {
				return err
			}
			rpcErr = connect.NewError(connect.CodeUnauthenticated, errors.New("refresh token expired"))
			return nil
		}

		if reqDeviceStr := strings.TrimSpace(req.Msg.GetDeviceId()); reqDeviceStr != "" {
			reqDevID, parseErr := uuid.Parse(reqDeviceStr)
			// Backward compatibility: v0.0.1-beta desktop send its local install
			// id (e.g. "desktop-<hex>") here. It is not a UUID and can never
			// match, but the refresh token itself already binds the real device
			// and device ownership was checked at login. Skip the mismatch check
			// for this legacy form rather than revoking the token family. A
			// well-formed UUID that differs is still treated as a stolen token.
			if parseErr == nil && reqDevID != rtDeviceID {
				if _, err := tx.Exec(ctx, `
					UPDATE auth_refresh_tokens
					SET revoked_at = COALESCE(revoked_at, $2)
					WHERE family_id = $1 AND revoked_at IS NULL`,
					rtFamilyID, now,
				); err != nil {
					return err
				}
				rpcErr = connect.NewError(connect.CodeUnauthenticated, errors.New("refresh token device mismatch"))
				return nil
			}
		}

		u, err := getUserByIDTx(ctx, tx, rtUserID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				rpcErr = connect.NewError(connect.CodeUnauthenticated, errors.New("user not found"))
				return nil
			}
			return err
		}
		if u.Status != "active" {
			rpcErr = connect.NewError(connect.CodePermissionDenied, errors.New("user account is disabled"))
			return nil
		}

		dev, err := getDeviceByIDTx(ctx, tx, rtDeviceID)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				rpcErr = connect.NewError(connect.CodeUnauthenticated, errors.New("device not found"))
				return nil
			}
			return err
		}
		if dev.Status == "revoked" {
			rpcErr = connect.NewError(connect.CodeUnauthenticated, errors.New("device is revoked"))
			return nil
		}
		if dev.OwnerUserID == nil || *dev.OwnerUserID != u.ID {
			rpcErr = connect.NewError(connect.CodePermissionDenied, errors.New("device is not owned by user"))
			return nil
		}

		if _, err := tx.Exec(ctx, `
			UPDATE auth_refresh_tokens
			SET revoked_at = $2, last_used_at = $2
			WHERE id = $1 AND revoked_at IS NULL`,
			rtID, now,
		); err != nil {
			return err
		}

		accessToken, newRefreshToken, expiresAt, err = s.issueSessionTokensTx(ctx, tx, u, dev, rtFamilyID, &rtID)
		if err != nil {
			return err
		}
		userProto = userRowToProto(u)
		return nil
	})
	if txErr != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("refresh token failed: %w", txErr))
	}
	if rpcErr != nil {
		return nil, rpcErr
	}

	return connect.NewResponse(&authv1.RefreshTokenResponse{
		AccessToken:  accessToken,
		RefreshToken: newRefreshToken,
		ExpiresAt:    timestamppb.New(expiresAt),
		User:         userProto,
	}), nil
}

// Logout revokes the specified refresh token (or its entire family / all user sessions).
func (s *Service) Logout(
	ctx context.Context,
	req *connect.Request[authv1.LogoutRequest],
) (*connect.Response[authv1.LogoutResponse], error) {
	p, ok := PrincipalFromContext(ctx)
	if !ok || !p.IsUser || p.UserID == nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authenticated user principal required"))
	}

	rawToken := strings.TrimSpace(req.Msg.GetRefreshToken())
	now := s.now().UTC()
	var revoked bool

	txErr := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if rawToken != "" {
			tokenHash := hashOpaqueToken(rawToken)
			var rtID, rtFamilyID uuid.UUID
			err := tx.QueryRow(ctx, `
				SELECT id, family_id
				FROM auth_refresh_tokens
				WHERE token_hash = $1 AND user_id = $2
				FOR UPDATE`,
				tokenHash, *p.UserID,
			).Scan(&rtID, &rtFamilyID)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					if req.Msg.GetRevokeAllFamily() {
						if _, err := tx.Exec(ctx, `
							UPDATE users SET token_version = token_version + 1 WHERE id = $1`,
							*p.UserID,
						); err != nil {
							return err
						}
						if _, err := tx.Exec(ctx, `
							UPDATE auth_refresh_tokens
							SET revoked_at = COALESCE(revoked_at, $2)
							WHERE user_id = $1 AND revoked_at IS NULL`,
							*p.UserID, now,
						); err != nil {
							return err
						}
						revoked = true
					}
					return nil
				}
				return err
			}
			if req.Msg.GetRevokeAllFamily() {
				tag, err := tx.Exec(ctx, `
					UPDATE auth_refresh_tokens
					SET revoked_at = COALESCE(revoked_at, $3)
					WHERE family_id = $1 AND user_id = $2 AND revoked_at IS NULL`,
					rtFamilyID, *p.UserID, now,
				)
				if err != nil {
					return err
				}
				revoked = tag.RowsAffected() > 0
				// Family-wide logout must also invalidate already-issued access
				// tokens; a refresh-token-only revoke leaves them valid until exp.
				if _, err := tx.Exec(ctx, `
					UPDATE users SET token_version = token_version + 1 WHERE id = $1`,
					*p.UserID,
				); err != nil {
					return err
				}
				return nil
			}
			tag, err := tx.Exec(ctx, `
				UPDATE auth_refresh_tokens
				SET revoked_at = COALESCE(revoked_at, $2)
				WHERE id = $1 AND revoked_at IS NULL`,
				rtID, now,
			)
			if err != nil {
				return err
			}
			revoked = tag.RowsAffected() > 0
			return nil
		}

		if req.Msg.GetRevokeAllFamily() {
			if _, err := tx.Exec(ctx, `
				UPDATE users SET token_version = token_version + 1 WHERE id = $1`,
				*p.UserID,
			); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `
				UPDATE auth_refresh_tokens
				SET revoked_at = COALESCE(revoked_at, $2)
				WHERE user_id = $1 AND revoked_at IS NULL`,
				*p.UserID, now,
			); err != nil {
				return err
			}
			revoked = true
		}
		return nil
	})
	if txErr != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("logout failed: %w", txErr))
	}

	return connect.NewResponse(&authv1.LogoutResponse{
		Revoked:   revoked,
		RevokedAt: timestamppb.New(now),
	}), nil
}

// GetMe returns the authenticated user profile and workspace memberships.
func (s *Service) GetMe(
	ctx context.Context,
	_ *connect.Request[authv1.GetMeRequest],
) (*connect.Response[authv1.GetMeResponse], error) {
	p, ok := PrincipalFromContext(ctx)
	if !ok || !p.IsUser || p.UserID == nil {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authenticated user principal required"))
	}

	var resp authv1.GetMeResponse
	if p.DeviceID != nil {
		resp.CurrentDeviceId = p.DeviceID.String()
	}

	txErr := db.WithScopeReadOnlyTx(ctx, s.pool, db.Scope{UserID: p.UserID}, func(ctx context.Context, tx pgx.Tx) error {
		u, err := getUserByIDTx(ctx, tx, *p.UserID)
		if err != nil {
			return err
		}
		resp.User = userRowToProto(u)

		rows, err := tx.Query(ctx, `
			SELECT wm.workspace_id, wm.user_id, wm.role, u.email, u.display_name, wm.created_at
			FROM workspace_members wm
			JOIN users u ON u.id = wm.user_id
			WHERE wm.user_id = $1
			ORDER BY wm.created_at ASC, wm.workspace_id ASC`,
			*p.UserID,
		)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var wsID, uID uuid.UUID
			var role, displayName string
			var email *string
			var createdAt time.Time
			if err := rows.Scan(&wsID, &uID, &role, &email, &displayName, &createdAt); err != nil {
				return err
			}
			var emailStr string
			if email != nil {
				emailStr = *email
			}
			resp.Memberships = append(resp.Memberships, &authv1.WorkspaceMembership{
				WorkspaceId:     wsID.String(),
				UserId:          uID.String(),
				Role:            workspaceRoleToProto(role),
				UserEmail:       emailStr,
				UserDisplayName: displayName,
				CreatedAt:       timestamppb.New(createdAt),
			})
		}
		return rows.Err()
	})
	if txErr != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("get me failed: %w", txErr))
	}

	return connect.NewResponse(&resp), nil
}

// CreateWorkspace creates a workspace, inserts the creator as owner in workspace_members,
// and seeds the canonical 5-column default task board inside db.WithSystemTx per 00008 FORCE RLS.
func (s *Service) CreateWorkspace(
	ctx context.Context,
	req *connect.Request[authv1.CreateWorkspaceRequest],
) (*connect.Response[authv1.CreateWorkspaceResponse], error) {
	p, ok := PrincipalFromContext(ctx)
	if !ok || !p.IsUser || p.UserID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("authenticated user required to create workspace"))
	}

	name := strings.TrimSpace(req.Msg.GetName())
	if name == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace name is required"))
	}
	if len(name) > 128 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace name exceeds 128 characters"))
	}

	mode, err := workspaceModeFromProto(req.Msg.GetWorkspaceMode())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	defaultBranch := strings.TrimSpace(req.Msg.GetDefaultBranch())
	if defaultBranch == "" {
		defaultBranch = "main"
	}

	settingsJSON := strings.TrimSpace(req.Msg.GetSettingsJson())
	if settingsJSON == "" {
		settingsJSON = "{}"
	} else if !json.Valid([]byte(settingsJSON)) {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("settings_json must be valid JSON"))
	}

	maxSessions := req.Msg.GetMaxConcurrentSessions()
	if maxSessions == 0 {
		maxSessions = 10
	} else if maxSessions < 1 || maxSessions > 200 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("max_concurrent_sessions must be between 1 and 200"))
	}

	var monthlyBudget pgtype.Numeric
	if budgetStr := strings.TrimSpace(req.Msg.GetMonthlyBudgetUsd()); budgetStr != "" {
		amt, err := protocol.ParseUSD(budgetStr)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid monthly_budget_usd: %w", err))
		}
		if amt < 0 {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("monthly_budget_usd must be non-negative"))
		}
		monthlyBudget = amt.ToPGNumeric()
	}

	var gitSecretID *uuid.UUID
	if gs := strings.TrimSpace(req.Msg.GetGitSecretId()); gs != "" {
		id, err := uuid.Parse(gs)
		if err != nil || id == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid git_secret_id"))
		}
		gitSecretID = &id
	}

	var wsProto *authv1.Workspace
	var rpcErr error
	txErr := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		wsID := uuid.New()
		if gitSecretID != nil {
			if err := validateWorkspaceGitSecretTx(ctx, tx, *p.UserID, wsID, *gitSecretID); err != nil {
				rpcErr = err
				return nil
			}
		}
		wsProto, err = insertWorkspaceWithBoardTx(ctx, tx, createWorkspaceParams{
			ID:                    wsID,
			Name:                  name,
			Description:           nullableString(req.Msg.GetDescription()),
			RepoURL:               nullableString(req.Msg.GetRepoUrl()),
			DefaultBranch:         defaultBranch,
			GitSecretID:           gitSecretID,
			SystemPrompt:          nullableString(req.Msg.GetSystemPrompt()),
			SettingsJSON:          []byte(settingsJSON),
			OwnerUserID:           *p.UserID,
			WorkspaceMode:         mode,
			MonthlyBudgetUSD:      monthlyBudget,
			MaxConcurrentSessions: maxSessions,
		})
		return err
	})
	if txErr != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("create workspace failed: %w", txErr))
	}
	if rpcErr != nil {
		return nil, rpcErr
	}

	return connect.NewResponse(&authv1.CreateWorkspaceResponse{
		Workspace: wsProto,
	}), nil
}

// validateWorkspaceGitSecretTx enforces secret ownership when binding a git
// credential to a workspace. A non-admin may never bind a global
// (workspace_id IS NULL) secret, and no caller may bind another workspace's
// secret. A workspace-scoped secret is only accepted when it belongs to the
// target workspace (relevant for UpdateWorkspace; CreateWorkspace always uses a
// fresh id).
func validateWorkspaceGitSecretTx(ctx context.Context, tx pgx.Tx, callerID, targetWorkspaceID, secretID uuid.UUID) error {
	var secretWorkspaceID *uuid.UUID
	err := tx.QueryRow(ctx, `SELECT workspace_id FROM secrets WHERE id = $1`, secretID).Scan(&secretWorkspaceID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return connect.NewError(connect.CodeInvalidArgument, errors.New("git_secret_id does not exist"))
		}
		return err
	}
	if secretWorkspaceID != nil {
		if *secretWorkspaceID != targetWorkspaceID {
			return connect.NewError(connect.CodePermissionDenied, errors.New("git_secret_id belongs to another workspace"))
		}
		// A workspace may bind its own secret. CreateWorkspace always generates a
		// fresh workspace id, so this branch only matters for UpdateWorkspace,
		// where the caller was already verified as workspace owner/admin.
		return nil
	}
	admin, err := isSystemAdminTx(ctx, tx, callerID)
	if err != nil {
		return err
	}
	if !admin {
		return connect.NewError(connect.CodePermissionDenied, errors.New("binding a global secret requires a system administrator"))
	}
	return nil
}

func isSystemAdminTx(ctx context.Context, tx pgx.Tx, userID uuid.UUID) (bool, error) {
	var role, status string
	if err := tx.QueryRow(ctx, `SELECT system_role, status FROM users WHERE id = $1`, userID).Scan(&role, &status); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, connect.NewError(connect.CodePermissionDenied, errors.New("user not found"))
		}
		return false, err
	}
	return status == "active" && (role == "owner" || role == "admin"), nil
}

// ListWorkspaces lists workspaces readable by the authenticated actor under PostgreSQL RLS.
func (s *Service) ListWorkspaces(
	ctx context.Context,
	req *connect.Request[authv1.ListWorkspacesRequest],
) (*connect.Response[authv1.ListWorkspacesResponse], error) {
	scope, ok := ScopeFromContext(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authenticated principal required"))
	}

	pageSize := int(req.Msg.GetPageSize())
	if pageSize <= 0 {
		pageSize = 50
	}
	if pageSize > 200 {
		pageSize = 200
	}

	offset, err := decodePageOffset(req.Msg.GetPageToken())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	var items []*authv1.Workspace
	var nextToken string

	txErr := db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT
				id, name, description, repo_url, default_branch, git_secret_id,
				system_prompt, settings, status, created_at, updated_at,
				owner_user_id, workspace_mode, tag_vocab_version, monthly_budget_usd,
				budget_period_start, budget_period_spent_usd, max_concurrent_sessions
			FROM workspaces
			WHERE status <> 'deleted'
			  AND ($1::boolean OR status <> 'archived')
			ORDER BY created_at DESC, id DESC
			LIMIT $2 OFFSET $3`,
			req.Msg.GetIncludeArchived(), pageSize+1, offset,
		)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			ws, err := scanWorkspaceRow(rows)
			if err != nil {
				return err
			}
			items = append(items, ws)
		}
		return rows.Err()
	})
	if txErr != nil {
		if errors.Is(txErr, db.ErrMissingWorkspaceID) {
			return nil, connect.NewError(connect.CodeInvalidArgument, txErr)
		}
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("list workspaces failed: %w", txErr))
	}

	if len(items) > pageSize {
		items = items[:pageSize]
		nextToken = encodePageOffset(offset + pageSize)
	}

	return connect.NewResponse(&authv1.ListWorkspacesResponse{
		Workspaces:    items,
		NextPageToken: nextToken,
	}), nil
}

// ManageWorkspaceMember adds, updates, or removes a workspace member inside db.WithSystemTx
// per 00008 FORCE RLS rules, enforcing owner/admin RBAC invariants.
func (s *Service) ManageWorkspaceMember(
	ctx context.Context,
	req *connect.Request[authv1.ManageWorkspaceMemberRequest],
) (*connect.Response[authv1.ManageWorkspaceMemberResponse], error) {
	p, ok := PrincipalFromContext(ctx)
	if !ok || !p.IsUser || p.UserID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("authenticated user required"))
	}

	wsID, err := resolveRequiredWorkspaceID(p.WorkspaceID, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	action := req.Msg.GetAction()
	if action != authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT &&
		action != authv1.MembershipAction_MEMBERSHIP_ACTION_REMOVE {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("action must be UPSERT or REMOVE"))
	}

	var targetRole string
	if action == authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT {
		targetRole, err = workspaceRoleFromProto(req.Msg.GetRole())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}

	var resp authv1.ManageWorkspaceMemberResponse
	var rpcErr error

	txErr := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		// Serialize all membership changes per workspace so two concurrent
		// removals cannot both observe two owners and strand the workspace.
		var lockedWorkspace uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT id FROM workspaces WHERE id = $1 FOR UPDATE`, wsID).Scan(&lockedWorkspace); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				rpcErr = connect.NewError(connect.CodeNotFound, errors.New("workspace not found"))
				return nil
			}
			return err
		}
		var callerRole string
		err := tx.QueryRow(ctx,
			`SELECT role FROM workspace_members WHERE workspace_id = $1 AND user_id = $2`,
			wsID, *p.UserID,
		).Scan(&callerRole)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				rpcErr = connect.NewError(connect.CodePermissionDenied, errors.New("caller is not a member of workspace"))
				return nil
			}
			return err
		}
		if callerRole != "owner" && callerRole != "admin" {
			rpcErr = connect.NewError(connect.CodePermissionDenied, errors.New("only workspace owner or admin can manage members"))
			return nil
		}

		targetUser, err := lookupTargetUserTx(ctx, tx, req.Msg.GetUserId(), req.Msg.GetEmail())
		if err != nil {
			var connectErr *connect.Error
			if errors.As(err, &connectErr) {
				rpcErr = connectErr
				return nil
			}
			return err
		}

		var currentTargetRole string
		err = tx.QueryRow(ctx,
			`SELECT role FROM workspace_members WHERE workspace_id = $1 AND user_id = $2 FOR UPDATE`,
			wsID, targetUser.ID,
		).Scan(&currentTargetRole)
		targetExists := err == nil
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		if callerRole == "admin" {
			if targetRole == "owner" || (targetExists && currentTargetRole == "owner") {
				rpcErr = connect.NewError(connect.CodePermissionDenied, errors.New("admin cannot grant or modify owner role"))
				return nil
			}
		}

		if action == authv1.MembershipAction_MEMBERSHIP_ACTION_REMOVE {
			if !targetExists {
				resp.Removed = false
				return nil
			}
			if currentTargetRole == "owner" {
				var ownerCount int64
				if err := tx.QueryRow(ctx,
					`SELECT count(*)::bigint FROM workspace_members WHERE workspace_id = $1 AND role = 'owner'`,
					wsID,
				).Scan(&ownerCount); err != nil {
					return err
				}
				if ownerCount <= 1 {
					rpcErr = connect.NewError(connect.CodeFailedPrecondition, errors.New("cannot remove the last owner of a workspace"))
					return nil
				}
			}
			tag, err := tx.Exec(ctx,
				`DELETE FROM workspace_members WHERE workspace_id = $1 AND user_id = $2`,
				wsID, targetUser.ID,
			)
			if err != nil {
				return err
			}
			resp.Removed = tag.RowsAffected() > 0
			if resp.Removed {
				targetID := targetUser.ID
				if err := audit.RecordTx(ctx, tx, audit.Event{
					WorkspaceID:  &wsID,
					Source:       audit.SourceMember,
					EventType:    "member.removed",
					Actor:        audit.UserActor(*p.UserID),
					ResourceType: "member",
					ResourceID:   &targetID,
					Summary:      "workspace member removed",
					Payload:      map[string]any{"role": currentTargetRole},
				}); err != nil {
					return err
				}
			}
			return nil
		}

		// Demoting last owner is also forbidden.
		if targetExists && currentTargetRole == "owner" && targetRole != "owner" {
			var ownerCount int64
			if err := tx.QueryRow(ctx,
				`SELECT count(*)::bigint FROM workspace_members WHERE workspace_id = $1 AND role = 'owner'`,
				wsID,
			).Scan(&ownerCount); err != nil {
				return err
			}
			if ownerCount <= 1 {
				rpcErr = connect.NewError(connect.CodeFailedPrecondition, errors.New("cannot demote the last owner of a workspace"))
				return nil
			}
		}

		var createdAt time.Time
		if err := tx.QueryRow(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role)
			VALUES ($1, $2, $3)
			ON CONFLICT (workspace_id, user_id) DO UPDATE
			SET role = EXCLUDED.role
			RETURNING created_at`,
			wsID, targetUser.ID, targetRole,
		).Scan(&createdAt); err != nil {
			return err
		}

		var emailStr string
		if targetUser.Email != nil {
			emailStr = *targetUser.Email
		}
		eventType := "member.added"
		if targetExists {
			eventType = "member.updated"
		}
		targetID := targetUser.ID
		if err := audit.RecordTx(ctx, tx, audit.Event{
			WorkspaceID:  &wsID,
			Source:       audit.SourceMember,
			EventType:    eventType,
			Actor:        audit.UserActor(*p.UserID),
			ResourceType: "member",
			ResourceID:   &targetID,
			Summary:      "workspace member " + targetRole,
			Payload:      map[string]any{"role": targetRole},
		}); err != nil {
			return err
		}
		resp.Membership = &authv1.WorkspaceMembership{
			WorkspaceId:     wsID.String(),
			UserId:          targetUser.ID.String(),
			Role:            workspaceRoleToProto(targetRole),
			UserEmail:       emailStr,
			UserDisplayName: targetUser.DisplayName,
			CreatedAt:       timestamppb.New(createdAt),
		}
		return nil
	})
	if txErr != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("manage workspace member failed: %w", txErr))
	}
	if rpcErr != nil {
		return nil, rpcErr
	}

	return connect.NewResponse(&resp), nil
}

// ManageDeviceWorkspace grants, updates, or revokes a device's access to a workspace
// inside a scoped transaction enforced by PostgreSQL app_is_workspace_admin RLS.
func (s *Service) ManageDeviceWorkspace(
	ctx context.Context,
	req *connect.Request[authv1.ManageDeviceWorkspaceRequest],
) (*connect.Response[authv1.ManageDeviceWorkspaceResponse], error) {
	p, ok := PrincipalFromContext(ctx)
	if !ok || !p.IsUser || p.UserID == nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("authenticated user required"))
	}

	wsID, err := resolveRequiredWorkspaceID(p.WorkspaceID, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	devID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetDeviceId()))
	if err != nil || devID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("valid device_id is required"))
	}

	action := req.Msg.GetAction()
	if action != authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT &&
		action != authv1.MembershipAction_MEMBERSHIP_ACTION_REMOVE {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("action must be UPSERT or REMOVE"))
	}

	var accessMode string
	if action == authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT {
		accessMode, err = deviceAccessModeFromProto(req.Msg.GetAccessMode())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}

	var resp authv1.ManageDeviceWorkspaceResponse
	var rpcErr error

	scope := db.Scope{UserID: p.UserID, WorkspaceID: &wsID}
	txErr := db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		var callerRole string
		err := tx.QueryRow(ctx,
			`SELECT role FROM workspace_members WHERE workspace_id = $1 AND user_id = $2`,
			wsID, *p.UserID,
		).Scan(&callerRole)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				rpcErr = connect.NewError(connect.CodePermissionDenied, errors.New("caller is not a member of workspace"))
				return nil
			}
			return err
		}
		if callerRole != "owner" && callerRole != "admin" {
			rpcErr = connect.NewError(connect.CodePermissionDenied, errors.New("only workspace owner or admin can manage device access"))
			return nil
		}

		var (
			devStatus string
			devOwner  *uuid.UUID
		)
		err = tx.QueryRow(ctx, `SELECT status, owner_user_id FROM devices WHERE id = $1`, devID).Scan(&devStatus, &devOwner)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				rpcErr = connect.NewError(connect.CodeNotFound, errors.New("device not found"))
				return nil
			}
			return err
		}
		if action == authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT && devStatus == "revoked" {
			rpcErr = connect.NewError(connect.CodeFailedPrecondition, errors.New("cannot grant workspace access to a revoked device"))
			return nil
		}
		// A workspace owner/admin may only manage devices they own. Binding or
		// unbinding another user's device is a cross-tenant hijack vector (it
		// grants execute rights over their hardware), so only the device owner
		// or a system admin/owner may do it.
		var callerSystemRole string
		if err := tx.QueryRow(ctx, `SELECT system_role FROM users WHERE id = $1`, *p.UserID).Scan(&callerSystemRole); err != nil {
			return err
		}
		if callerSystemRole != "owner" && callerSystemRole != "admin" {
			if devOwner == nil || *devOwner != *p.UserID {
				rpcErr = connect.NewError(connect.CodePermissionDenied, errors.New("only the device owner or a system admin can manage its workspace access"))
				return nil
			}
		}

		if action == authv1.MembershipAction_MEMBERSHIP_ACTION_REMOVE {
			tag, err := tx.Exec(ctx,
				`DELETE FROM device_workspaces WHERE device_id = $1 AND workspace_id = $2`,
				devID, wsID,
			)
			if err != nil {
				return err
			}
			resp.Removed = tag.RowsAffected() > 0
			if resp.Removed {
				devIDCopy := devID
				if err := audit.RecordTx(ctx, tx, audit.Event{
					WorkspaceID:  &wsID,
					Source:       audit.SourceDevice,
					EventType:    "device.grant_removed",
					Actor:        audit.UserActor(*p.UserID),
					ResourceType: "device",
					ResourceID:   &devIDCopy,
					Summary:      "device workspace access removed",
				}); err != nil {
					return err
				}
			}
			return nil
		}

		var createdAt time.Time
		if err := tx.QueryRow(ctx, `
			INSERT INTO device_workspaces (device_id, workspace_id, access_mode, granted_by_user_id)
			VALUES ($1, $2, $3, $4)
			ON CONFLICT (device_id, workspace_id) DO UPDATE
			SET access_mode = EXCLUDED.access_mode,
			    granted_by_user_id = EXCLUDED.granted_by_user_id
			RETURNING created_at`,
			devID, wsID, accessMode, *p.UserID,
		).Scan(&createdAt); err != nil {
			return err
		}
		devIDCopy := devID
		if err := audit.RecordTx(ctx, tx, audit.Event{
			WorkspaceID:  &wsID,
			Source:       audit.SourceDevice,
			EventType:    "device.grant_upserted",
			Actor:        audit.UserActor(*p.UserID),
			ResourceType: "device",
			ResourceID:   &devIDCopy,
			Summary:      "device workspace access " + accessMode,
			Payload:      map[string]any{"access_mode": accessMode},
		}); err != nil {
			return err
		}

		resp.DeviceWorkspace = &authv1.DeviceWorkspace{
			DeviceId:        devID.String(),
			WorkspaceId:     wsID.String(),
			AccessMode:      deviceAccessModeToProto(accessMode),
			GrantedByUserId: p.UserID.String(),
			CreatedAt:       timestamppb.New(createdAt),
		}
		return nil
	})
	if txErr != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("manage device workspace failed: %w", txErr))
	}
	if rpcErr != nil {
		return nil, rpcErr
	}

	return connect.NewResponse(&resp), nil
}

type createWorkspaceParams struct {
	ID                    uuid.UUID
	Name                  string
	Description           *string
	RepoURL               *string
	DefaultBranch         string
	GitSecretID           *uuid.UUID
	SystemPrompt          *string
	SettingsJSON          []byte
	OwnerUserID           uuid.UUID
	WorkspaceMode         string
	MonthlyBudgetUSD      pgtype.Numeric
	MaxConcurrentSessions int32
}

type canonicalColumnSpec struct {
	Name      string
	Category  string
	Position  string
	IsDefault bool
}

var canonicalBoardColumns = []canonicalColumnSpec{
	{Name: "Backlog", Category: "backlog", Position: "1000", IsDefault: false},
	{Name: "Ready", Category: "ready", Position: "2000", IsDefault: true},
	{Name: "In Progress", Category: "active", Position: "3000", IsDefault: false},
	{Name: "Review", Category: "review", Position: "4000", IsDefault: false},
	{Name: "Done", Category: "done", Position: "5000", IsDefault: false},
}

func insertWorkspaceWithBoardTx(ctx context.Context, tx pgx.Tx, params createWorkspaceParams) (*authv1.Workspace, error) {
	row := tx.QueryRow(ctx, `
		INSERT INTO workspaces (
			id, name, description, repo_url, default_branch, git_secret_id,
			system_prompt, settings, status, owner_user_id, workspace_mode,
			monthly_budget_usd, max_concurrent_sessions
		) VALUES (
			$1, $2, $3, $4, $5, $6,
			$7, $8, 'active', $9, $10,
			$11, $12
		)
		RETURNING
			id, name, description, repo_url, default_branch, git_secret_id,
			system_prompt, settings, status, created_at, updated_at,
			owner_user_id, workspace_mode, tag_vocab_version, monthly_budget_usd,
			budget_period_start, budget_period_spent_usd, max_concurrent_sessions`,
		params.ID, params.Name, params.Description, params.RepoURL, params.DefaultBranch, params.GitSecretID,
		params.SystemPrompt, params.SettingsJSON, params.OwnerUserID, params.WorkspaceMode,
		params.MonthlyBudgetUSD, params.MaxConcurrentSessions,
	)
	wsProto, err := scanWorkspaceRow(row)
	if err != nil {
		return nil, fmt.Errorf("insert workspace: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO workspace_members (workspace_id, user_id, role)
		VALUES ($1, $2, 'owner')`,
		params.ID, params.OwnerUserID,
	); err != nil {
		return nil, fmt.Errorf("insert workspace owner membership: %w", err)
	}

	if _, err := ensureDefaultBoardTx(ctx, tx, params.ID); err != nil {
		return nil, err
	}

	return wsProto, nil
}

func ensureDefaultBoardTx(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID) (uuid.UUID, error) {
	var boardID uuid.UUID
	err := tx.QueryRow(ctx, `SELECT id FROM task_boards WHERE workspace_id = $1`, workspaceID).Scan(&boardID)
	if err == nil {
		return boardID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, fmt.Errorf("lookup task board: %w", err)
	}

	boardID = uuid.New()
	if _, err := tx.Exec(ctx, `
		INSERT INTO task_boards (id, workspace_id, name, automation)
		VALUES ($1, $2, 'Task Board', '{}'::jsonb)`,
		boardID, workspaceID,
	); err != nil {
		return uuid.Nil, fmt.Errorf("insert task board: %w", err)
	}

	for _, col := range canonicalBoardColumns {
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_columns (id, board_id, workspace_id, name, category, position, is_default)
			VALUES ($1, $2, $3, $4, $5, $6::numeric(20,10), $7)`,
			uuid.New(), boardID, workspaceID, col.Name, col.Category, col.Position, col.IsDefault,
		); err != nil {
			return uuid.Nil, fmt.Errorf("insert task column %q: %w", col.Name, err)
		}
	}
	return boardID, nil
}

func (s *Service) resolveOrCreateClientDeviceTx(
	ctx context.Context,
	tx pgx.Tx,
	userID uuid.UUID,
	deviceIDStr string,
	fingerprint string,
) (deviceRow, error) {
	fp := strings.TrimSpace(fingerprint)

	if rawDID := strings.TrimSpace(deviceIDStr); rawDID != "" {
		did, err := uuid.Parse(rawDID)
		if err == nil && did != uuid.Nil {
			dev, err := getDeviceByIDForUpdateTx(ctx, tx, did)
			if err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return deviceRow{}, connect.NewError(connect.CodeNotFound, errors.New("device not found"))
				}
				return deviceRow{}, err
			}
			if dev.OwnerUserID == nil || *dev.OwnerUserID != userID {
				return deviceRow{}, connect.NewError(connect.CodePermissionDenied, errors.New("device is not owned by authenticated user"))
			}
			if fp != "" && dev.DeviceFingerprint != fp {
				return deviceRow{}, connect.NewError(connect.CodePermissionDenied, errors.New("device fingerprint mismatch"))
			}
			if dev.Status == "revoked" {
				return deviceRow{}, connect.NewError(connect.CodePermissionDenied, errors.New("device is revoked"))
			}
			if _, err := tx.Exec(ctx, `UPDATE devices SET last_seen_at = now() WHERE id = $1`, dev.ID); err != nil {
				return deviceRow{}, fmt.Errorf("touch client device: %w", err)
			}
			return dev, nil
		}
		// Backward compatibility: v0.0.1-beta desktop sent its local install id
		// (e.g. "desktop-<hex>"), which is not a UUID, in device_id. Treat it as
		// a fingerprint alias instead of rejecting the login. The explicit
		// device_fingerprint field wins when both are present.
		if fp == "" {
			fp = rawDID
		}
	}

	devName := "Web / CLI Client"
	if fp == "" {
		fp = "client-default-" + userID.String()
	} else {
		devName = "Client (" + fp + ")"
		if len(devName) > 128 {
			devName = devName[:128]
		}
	}

	dev, err := getDeviceByFingerprintForUpdateTx(ctx, tx, fp)
	if err == nil {
		if dev.OwnerUserID == nil || *dev.OwnerUserID != userID {
			return deviceRow{}, connect.NewError(connect.CodePermissionDenied, errors.New("device fingerprint belongs to another user or is unowned"))
		}
		if dev.Status == "revoked" {
			return deviceRow{}, connect.NewError(connect.CodePermissionDenied, errors.New("device is revoked"))
		}
		if _, err := tx.Exec(ctx, `UPDATE devices SET last_seen_at = now() WHERE id = $1`, dev.ID); err != nil {
			return deviceRow{}, fmt.Errorf("touch client device: %w", err)
		}
		return dev, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return deviceRow{}, fmt.Errorf("lookup client device: %w", err)
	}

	err = tx.QueryRow(ctx, `
		INSERT INTO devices (
			id, device_fingerprint, name, device_type, acl_role, owner_user_id, status, last_seen_at
		) VALUES (
			$1, $2, $3, 'web', 'readonly_client', $4, 'online', now()
		)
		ON CONFLICT (device_fingerprint) DO NOTHING
		RETURNING id, device_fingerprint, status, auth_token_version, owner_user_id`,
		uuid.New(), fp, devName, userID,
	).Scan(&dev.ID, &dev.DeviceFingerprint, &dev.Status, &dev.AuthTokenVersion, &dev.OwnerUserID)
	if err == nil {
		return dev, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return deviceRow{}, fmt.Errorf("insert client device: %w", err)
	}

	// Concurrent insert race on the same fingerprint: re-fetch and enforce ownership.
	dev, err = getDeviceByFingerprintForUpdateTx(ctx, tx, fp)
	if err != nil {
		return deviceRow{}, fmt.Errorf("lookup client device after conflict: %w", err)
	}
	if dev.OwnerUserID == nil || *dev.OwnerUserID != userID {
		return deviceRow{}, connect.NewError(connect.CodePermissionDenied, errors.New("device fingerprint belongs to another user or is unowned"))
	}
	if dev.Status == "revoked" {
		return deviceRow{}, connect.NewError(connect.CodePermissionDenied, errors.New("device is revoked"))
	}
	if _, err := tx.Exec(ctx, `UPDATE devices SET last_seen_at = now() WHERE id = $1`, dev.ID); err != nil {
		return deviceRow{}, fmt.Errorf("touch client device: %w", err)
	}
	return dev, nil
}

func (s *Service) issueSessionTokensTx(
	ctx context.Context,
	tx pgx.Tx,
	u userRow,
	dev deviceRow,
	familyID uuid.UUID,
	rotatedFromID *uuid.UUID,
) (accessToken string, refreshToken string, expiresAt time.Time, err error) {
	accessToken, expiresAt, err = s.jwt.IssueAccessToken(u.ID, &dev.ID, u.TokenVersion, dev.AuthTokenVersion)
	if err != nil {
		return "", "", time.Time{}, err
	}

	refreshToken, tokenHash, err := generateOpaqueToken("amr_")
	if err != nil {
		return "", "", time.Time{}, err
	}
	refreshExpiresAt := s.now().UTC().Add(s.refreshTTL)

	if _, err := tx.Exec(ctx, `
		INSERT INTO auth_refresh_tokens (
			id, user_id, device_id, token_hash, family_id, rotated_from_id, expires_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7
		)`,
		uuid.New(), u.ID, dev.ID, tokenHash, familyID, rotatedFromID, refreshExpiresAt,
	); err != nil {
		return "", "", time.Time{}, fmt.Errorf("insert refresh token: %w", err)
	}
	return accessToken, refreshToken, expiresAt, nil
}

func getUserByIDTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (userRow, error) {
	var u userRow
	err := tx.QueryRow(ctx, `
		SELECT id, email, display_name, system_role, status, auth_provider,
		       external_subject, password_hash, token_version, created_at, updated_at
		FROM users
		WHERE id = $1`, id,
	).Scan(
		&u.ID, &u.Email, &u.DisplayName, &u.SystemRole, &u.Status, &u.AuthProvider,
		&u.ExternalSubject, &u.PasswordHash, &u.TokenVersion, &u.CreatedAt, &u.UpdatedAt,
	)
	return u, err
}

func getUserByEmailTx(ctx context.Context, tx pgx.Tx, email string) (userRow, error) {
	var u userRow
	err := tx.QueryRow(ctx, `
		SELECT id, email, display_name, system_role, status, auth_provider,
		       external_subject, password_hash, token_version, created_at, updated_at
		FROM users
		WHERE email = $1`, email,
	).Scan(
		&u.ID, &u.Email, &u.DisplayName, &u.SystemRole, &u.Status, &u.AuthProvider,
		&u.ExternalSubject, &u.PasswordHash, &u.TokenVersion, &u.CreatedAt, &u.UpdatedAt,
	)
	return u, err
}

func getUserByExternalSubjectTx(ctx context.Context, tx pgx.Tx, provider, subject string) (userRow, error) {
	var u userRow
	err := tx.QueryRow(ctx, `
		SELECT id, email, display_name, system_role, status, auth_provider,
		       external_subject, password_hash, token_version, created_at, updated_at
		FROM users
		WHERE auth_provider = $1 AND external_subject = $2`,
		provider, subject,
	).Scan(
		&u.ID, &u.Email, &u.DisplayName, &u.SystemRole, &u.Status, &u.AuthProvider,
		&u.ExternalSubject, &u.PasswordHash, &u.TokenVersion, &u.CreatedAt, &u.UpdatedAt,
	)
	return u, err
}

func createUserTx(
	ctx context.Context,
	tx pgx.Tx,
	id uuid.UUID,
	email *string,
	displayName, systemRole, status, authProvider string,
	externalSubject, passwordHash *string,
) (userRow, error) {
	var u userRow
	err := tx.QueryRow(ctx, `
		INSERT INTO users (
			id, email, display_name, system_role, status, auth_provider,
			external_subject, password_hash
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8
		)
		RETURNING
			id, email, display_name, system_role, status, auth_provider,
			external_subject, password_hash, token_version, created_at, updated_at`,
		id, email, displayName, systemRole, status, authProvider, externalSubject, passwordHash,
	).Scan(
		&u.ID, &u.Email, &u.DisplayName, &u.SystemRole, &u.Status, &u.AuthProvider,
		&u.ExternalSubject, &u.PasswordHash, &u.TokenVersion, &u.CreatedAt, &u.UpdatedAt,
	)
	return u, err
}

func getDeviceByIDTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (deviceRow, error) {
	var d deviceRow
	err := tx.QueryRow(ctx, `
		SELECT id, device_fingerprint, status, auth_token_version, owner_user_id
		FROM devices
		WHERE id = $1`, id).
		Scan(&d.ID, &d.DeviceFingerprint, &d.Status, &d.AuthTokenVersion, &d.OwnerUserID)
	return d, err
}

func getDeviceByIDForUpdateTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (deviceRow, error) {
	var d deviceRow
	err := tx.QueryRow(ctx, `
		SELECT id, device_fingerprint, status, auth_token_version, owner_user_id
		FROM devices
		WHERE id = $1
		FOR UPDATE`, id).
		Scan(&d.ID, &d.DeviceFingerprint, &d.Status, &d.AuthTokenVersion, &d.OwnerUserID)
	return d, err
}

func getDeviceByFingerprintForUpdateTx(ctx context.Context, tx pgx.Tx, fp string) (deviceRow, error) {
	var d deviceRow
	err := tx.QueryRow(ctx, `
		SELECT id, device_fingerprint, status, auth_token_version, owner_user_id
		FROM devices
		WHERE device_fingerprint = $1
		FOR UPDATE`, fp).
		Scan(&d.ID, &d.DeviceFingerprint, &d.Status, &d.AuthTokenVersion, &d.OwnerUserID)
	return d, err
}

func lookupTargetUserTx(ctx context.Context, tx pgx.Tx, userIDStr, emailStr string) (userRow, error) {
	if rawUID := strings.TrimSpace(userIDStr); rawUID != "" {
		uid, err := uuid.Parse(rawUID)
		if err != nil || uid == uuid.Nil {
			return userRow{}, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid user_id"))
		}
		u, err := getUserByIDTx(ctx, tx, uid)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return userRow{}, connect.NewError(connect.CodeNotFound, errors.New("target user not found"))
			}
			return userRow{}, err
		}
		return u, nil
	}

	email := normalizeEmail(emailStr)
	if email == "" {
		return userRow{}, connect.NewError(connect.CodeInvalidArgument, errors.New("user_id or email is required"))
	}
	u, err := getUserByEmailTx(ctx, tx, email)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return userRow{}, connect.NewError(connect.CodeNotFound, errors.New("target user not found"))
		}
		return userRow{}, err
	}
	return u, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanWorkspaceRow(row rowScanner) (*authv1.Workspace, error) {
	var (
		id, ownerID                             uuid.UUID
		name, defaultBranch, status, wsMode     string
		description, repoURL, systemPrompt      *string
		gitSecretID                             *uuid.UUID
		settingsBytes                           []byte
		createdAt, updatedAt, budgetPeriodStart time.Time
		tagVocabVersion                         int64
		monthlyBudgetUSD, budgetPeriodSpentUSD  pgtype.Numeric
		maxConcurrentSessions                   int32
	)
	err := row.Scan(
		&id, &name, &description, &repoURL, &defaultBranch, &gitSecretID,
		&systemPrompt, &settingsBytes, &status, &createdAt, &updatedAt,
		&ownerID, &wsMode, &tagVocabVersion, &monthlyBudgetUSD,
		&budgetPeriodStart, &budgetPeriodSpentUSD, &maxConcurrentSessions,
	)
	if err != nil {
		return nil, err
	}

	var monthlyStr string
	if monthlyBudgetUSD.Valid {
		amt, err := protocol.FromPGNumeric(monthlyBudgetUSD)
		if err != nil {
			return nil, fmt.Errorf("convert monthly_budget_usd: %w", err)
		}
		monthlyStr = amt.String()
	}

	var spentStr string
	if budgetPeriodSpentUSD.Valid {
		amt, err := protocol.FromPGNumeric(budgetPeriodSpentUSD)
		if err != nil {
			return nil, fmt.Errorf("convert budget_period_spent_usd: %w", err)
		}
		spentStr = amt.String()
	} else {
		spentStr = protocol.USDAmount(0).String()
	}

	return &authv1.Workspace{
		Id:                    id.String(),
		Name:                  name,
		Description:           derefString(description),
		RepoUrl:               derefString(repoURL),
		DefaultBranch:         defaultBranch,
		GitSecretId:           uuidPtrToString(gitSecretID),
		SystemPrompt:          derefString(systemPrompt),
		SettingsJson:          string(settingsBytes),
		Status:                workspaceStatusToProto(status),
		OwnerUserId:           ownerID.String(),
		WorkspaceMode:         workspaceModeToProto(wsMode),
		TagVocabVersion:       tagVocabVersion,
		MonthlyBudgetUsd:      monthlyStr,
		BudgetPeriodStart:     timestamppb.New(budgetPeriodStart),
		BudgetPeriodSpentUsd:  spentStr,
		MaxConcurrentSessions: maxConcurrentSessions,
		CreatedAt:             timestamppb.New(createdAt),
		UpdatedAt:             timestamppb.New(updatedAt),
	}, nil
}

func resolveRequiredWorkspaceID(ctxWS *uuid.UUID, bodyWS string) (uuid.UUID, error) {
	b := strings.TrimSpace(bodyWS)
	if b != "" {
		id, err := uuid.Parse(b)
		if err != nil || id == uuid.Nil {
			return uuid.Nil, errors.New("invalid workspace_id")
		}
		if ctxWS != nil && *ctxWS != id {
			return uuid.Nil, errors.New("X-Workspace-Id header does not match request workspace_id")
		}
		return id, nil
	}
	if ctxWS != nil && *ctxWS != uuid.Nil {
		return *ctxWS, nil
	}
	return uuid.Nil, errors.New("workspace_id is required")
}

func generateOpaqueToken(prefix string) (plaintext string, sha256Hex string, err error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", "", fmt.Errorf("auth: generate token: %w", err)
	}
	plaintext = prefix + base64.RawURLEncoding.EncodeToString(buf)
	return plaintext, hashOpaqueToken(plaintext), nil
}

func hashOpaqueToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func normalizeEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

func nullableString(s string) *string {
	t := strings.TrimSpace(s)
	if t == "" {
		return nil
	}
	return &t
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func uuidPtrToString(p *uuid.UUID) string {
	if p == nil || *p == uuid.Nil {
		return ""
	}
	return p.String()
}

func encodePageOffset(offset int) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.Itoa(offset)))
}

func decodePageOffset(token string) (int, error) {
	if strings.TrimSpace(token) == "" {
		return 0, nil
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return 0, errors.New("invalid page_token")
	}
	offset, err := strconv.Atoi(string(raw))
	if err != nil || offset < 0 {
		return 0, errors.New("invalid page_token")
	}
	return offset, nil
}

func userRowToProto(u userRow) *authv1.User {
	return &authv1.User{
		Id:           u.ID.String(),
		Email:        derefString(u.Email),
		DisplayName:  u.DisplayName,
		SystemRole:   systemRoleToProto(u.SystemRole),
		Status:       userStatusToProto(u.Status),
		AuthProvider: authProviderToProto(u.AuthProvider),
		TokenVersion: u.TokenVersion,
		CreatedAt:    timestamppb.New(u.CreatedAt),
		UpdatedAt:    timestamppb.New(u.UpdatedAt),
	}
}

func systemRoleToProto(r string) authv1.SystemRole {
	switch r {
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

func userStatusToProto(s string) authv1.UserStatus {
	switch s {
	case "active":
		return authv1.UserStatus_USER_STATUS_ACTIVE
	case "disabled":
		return authv1.UserStatus_USER_STATUS_DISABLED
	default:
		return authv1.UserStatus_USER_STATUS_UNSPECIFIED
	}
}

func authProviderToProto(p string) authv1.AuthProvider {
	switch p {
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

func workspaceModeFromProto(m authv1.WorkspaceMode) (string, error) {
	switch m {
	case authv1.WorkspaceMode_WORKSPACE_MODE_UNSPECIFIED, authv1.WorkspaceMode_WORKSPACE_MODE_PERSONAL:
		return "personal", nil
	case authv1.WorkspaceMode_WORKSPACE_MODE_TEAM:
		return "team", nil
	default:
		return "", errors.New("invalid workspace_mode")
	}
}

func workspaceModeToProto(m string) authv1.WorkspaceMode {
	switch m {
	case "personal":
		return authv1.WorkspaceMode_WORKSPACE_MODE_PERSONAL
	case "team":
		return authv1.WorkspaceMode_WORKSPACE_MODE_TEAM
	default:
		return authv1.WorkspaceMode_WORKSPACE_MODE_UNSPECIFIED
	}
}

func workspaceStatusToProto(s string) authv1.WorkspaceStatus {
	switch s {
	case "active":
		return authv1.WorkspaceStatus_WORKSPACE_STATUS_ACTIVE
	case "archived":
		return authv1.WorkspaceStatus_WORKSPACE_STATUS_ARCHIVED
	case "deleted":
		return authv1.WorkspaceStatus_WORKSPACE_STATUS_DELETED
	default:
		return authv1.WorkspaceStatus_WORKSPACE_STATUS_UNSPECIFIED
	}
}

func workspaceRoleFromProto(r authv1.WorkspaceRole) (string, error) {
	switch r {
	case authv1.WorkspaceRole_WORKSPACE_ROLE_OWNER:
		return "owner", nil
	case authv1.WorkspaceRole_WORKSPACE_ROLE_ADMIN:
		return "admin", nil
	case authv1.WorkspaceRole_WORKSPACE_ROLE_MEMBER:
		return "member", nil
	case authv1.WorkspaceRole_WORKSPACE_ROLE_VIEWER:
		return "viewer", nil
	default:
		return "", errors.New("valid workspace role is required")
	}
}

func workspaceRoleToProto(r string) authv1.WorkspaceRole {
	switch r {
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

func deviceAccessModeFromProto(m authv1.DeviceAccessMode) (string, error) {
	switch m {
	case authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_EXECUTE:
		return "execute", nil
	case authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_READ_ONLY:
		return "read_only", nil
	default:
		return "", errors.New("valid device access_mode is required")
	}
}

func deviceAccessModeToProto(m string) authv1.DeviceAccessMode {
	switch m {
	case "execute":
		return authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_EXECUTE
	case "read_only":
		return authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_READ_ONLY
	default:
		return authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_UNSPECIFIED
	}
}
