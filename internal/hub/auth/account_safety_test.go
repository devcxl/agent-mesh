package auth_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

// accountSafetyFixtures is local to this file so the large end-to-end auth test
// can keep its own fixture namespace.
type accountSafetyFixtures struct {
	owner    uuid.UUID
	admin    uuid.UUID
	member   uuid.UUID
	owner2   uuid.UUID
	ws       uuid.UUID
	global   uuid.UUID
	wsSecret uuid.UUID
	device   uuid.UUID
}

func seedAccountSafetyFixtures(t *testing.T, sysPool *pgxpool.Pool) accountSafetyFixtures {
	t.Helper()
	ctx := context.Background()
	f := accountSafetyFixtures{
		owner:    uuid.New(),
		admin:    uuid.New(),
		member:   uuid.New(),
		owner2:   uuid.New(),
		ws:       uuid.New(),
		global:   uuid.New(),
		wsSecret: uuid.New(),
		device:   uuid.New(),
	}
	err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role) VALUES
				($1, $5, 'Owner', 'owner'),
				($2, $6, 'Admin', 'admin'),
				($3, $7, 'Member', 'member'),
				($4, $8, 'Owner2', 'member')`,
			f.owner, f.admin, f.member, f.owner2,
			"owner-"+f.owner.String()+"@example.invalid",
			"admin-"+f.admin.String()+"@example.invalid",
			"member-"+f.member.String()+"@example.invalid",
			"owner2-"+f.owner2.String()+"@example.invalid",
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, acl_role, owner_user_id, status)
			VALUES ($1, $2, 'safety-device', 'desktop', 'owner_device', $3, 'online')`,
			f.device, "fp-"+f.device.String(), f.owner,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspaces (id, name, owner_user_id, workspace_mode)
			VALUES ($1, 'safety-ws', $2, 'team')`, f.ws, f.owner); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
				($1, $2, 'owner'), ($1, $3, 'owner'), ($1, $4, 'admin'), ($1, $5, 'member')`,
			f.ws, f.owner, f.owner2, f.admin, f.member,
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO secrets (id, workspace_id, name, secret_type, encrypted_value, iv_nonce)
			VALUES ($1, NULL, 'global-git', 'git_token', '\x01', '\x02'),
			       ($3, $2, 'ws-git', 'git_token', '\x03', '\x04')`,
			f.global, f.ws, f.wsSecret,
		); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed account safety fixtures: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, f.ws)
			_, _ = tx.Exec(ctx, `DELETE FROM secrets WHERE id = ANY($1)`, []uuid.UUID{f.global, f.wsSecret})
			_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`,
				[]uuid.UUID{f.owner, f.admin, f.member, f.owner2})
			return nil
		})
	})
	return f
}

func userPrincipal(userID uuid.UUID) auth.Principal {
	return auth.Principal{UserID: &userID, IsUser: true}
}

func deleteWorkspace(t *testing.T, sysPool *pgxpool.Pool, wsID uuid.UUID) {
	t.Helper()
	t.Cleanup(func() {
		_ = db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `DELETE FROM workspaces WHERE id = $1`, wsID)
			return err
		})
	})
}

func TestCreateWorkspaceRejectsNonAdminGlobalGitSecret(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedAccountSafetyFixtures(t, sysPool)

	jwtMgr, err := auth.NewJWTManager([]byte("account-safety-jwt-signing-key-32b"))
	if err != nil {
		t.Fatalf("NewJWTManager: %v", err)
	}
	svc, err := auth.NewService(appPool, jwtMgr)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := context.Background()

	memberCtx := auth.ContextWithPrincipal(ctx, userPrincipal(f.member))
	if _, err := svc.CreateWorkspace(memberCtx, connect.NewRequest(&authv1.CreateWorkspaceRequest{
		Name:        "member-ws",
		GitSecretId: f.global.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member global git_secret create got %v, want CodePermissionDenied", err)
	}
	if _, err := svc.CreateWorkspace(memberCtx, connect.NewRequest(&authv1.CreateWorkspaceRequest{
		Name:        "member-ws-scoped",
		GitSecretId: f.wsSecret.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member foreign workspace git_secret create got %v, want CodePermissionDenied", err)
	}

	adminCtx := auth.ContextWithPrincipal(ctx, userPrincipal(f.admin))
	resp, err := svc.CreateWorkspace(adminCtx, connect.NewRequest(&authv1.CreateWorkspaceRequest{
		Name:        "admin-ws",
		GitSecretId: f.global.String(),
	}))
	if err != nil {
		t.Fatalf("admin global git_secret create: %v", err)
	}
	deleteWorkspace(t, sysPool, uuid.MustParse(resp.Msg.GetWorkspace().GetId()))

	ownerCtx := auth.ContextWithPrincipal(ctx, userPrincipal(f.owner))
	resp, err = svc.CreateWorkspace(ownerCtx, connect.NewRequest(&authv1.CreateWorkspaceRequest{
		Name:        "owner-ws",
		GitSecretId: f.global.String(),
	}))
	if err != nil {
		t.Fatalf("system owner global git_secret create: %v", err)
	}
	deleteWorkspace(t, sysPool, uuid.MustParse(resp.Msg.GetWorkspace().GetId()))
}

func TestManageWorkspaceMemberSerializesLastOwnerRemoval(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedAccountSafetyFixtures(t, sysPool)

	jwtMgr, err := auth.NewJWTManager([]byte("account-safety-jwt-signing-key-32b"))
	if err != nil {
		t.Fatalf("NewJWTManager: %v", err)
	}
	svc, err := auth.NewService(appPool, jwtMgr)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	ctx := auth.ContextWithPrincipal(context.Background(), auth.Principal{
		UserID: &f.owner, IsUser: true, WorkspaceID: &f.ws,
	})

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, target := range []uuid.UUID{f.owner, f.owner2} {
		wg.Add(1)
		go func(userID uuid.UUID) {
			defer wg.Done()
			_, err := svc.ManageWorkspaceMember(ctx, connect.NewRequest(&authv1.ManageWorkspaceMemberRequest{
				WorkspaceId: f.ws.String(),
				UserId:      userID.String(),
				Action:      authv1.MembershipAction_MEMBERSHIP_ACTION_REMOVE,
			}))
			errs <- err
		}(target)
	}
	wg.Wait()
	close(errs)

	var failures int
	for err := range errs {
		if err != nil {
			failures++
		}
	}
	if failures != 1 {
		t.Fatalf("expected exactly one concurrent removal to fail, got %d", failures)
	}
	var owners int
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM workspace_members WHERE workspace_id = $1 AND role = 'owner'`, f.ws).Scan(&owners)
	}); err != nil || owners != 1 {
		t.Fatalf("workspace owners after concurrent removals = %d (err=%v), want 1", owners, err)
	}
}

func TestLogoutFamilyWideBumpsUserTokenVersion(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedAccountSafetyFixtures(t, sysPool)

	jwtMgr, err := auth.NewJWTManager([]byte("account-safety-jwt-signing-key-32b"))
	if err != nil {
		t.Fatalf("NewJWTManager: %v", err)
	}
	svc, err := auth.NewService(appPool, jwtMgr)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	rawRefresh := "raw-refresh-" + uuid.NewString()
	sum := sha256.Sum256([]byte(rawRefresh))
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO auth_refresh_tokens (user_id, device_id, token_hash, family_id, expires_at)
			VALUES ($1, $2, $3, $4, now() + interval '1 hour')`,
			f.owner, f.device, hex.EncodeToString(sum[:]), uuid.New())
		return err
	}); err != nil {
		t.Fatalf("seed refresh token: %v", err)
	}

	ctx := auth.ContextWithPrincipal(context.Background(), userPrincipal(f.owner))
	if _, err := svc.Logout(ctx, connect.NewRequest(&authv1.LogoutRequest{
		RefreshToken:    rawRefresh,
		RevokeAllFamily: true,
	})); err != nil {
		t.Fatalf("Logout family-wide: %v", err)
	}

	var version int32
	if err := db.WithSystemTx(context.Background(), sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT token_version FROM users WHERE id = $1`, f.owner).Scan(&version)
	}); err != nil {
		t.Fatalf("read token_version: %v", err)
	}
	if version != 2 {
		t.Fatalf("token_version after family-wide logout = %d, want 2", version)
	}
}

func TestLoginOIDCRejectsUnverifiedEmail(t *testing.T) {
	_, appPool := db.OpenTestPools(t)
	jwtMgr, err := auth.NewJWTManager([]byte("account-safety-jwt-signing-key-32b"))
	if err != nil {
		t.Fatalf("NewJWTManager: %v", err)
	}
	verifier := &auth.StaticOIDCVerifier{Identities: map[string]auth.OIDCIdentity{
		"google:unverified": {Provider: "google", Subject: "sub-1", Email: "x@example.invalid", EmailVerified: false},
	}}
	svc, err := auth.NewService(appPool, jwtMgr, auth.WithOIDCVerifier(verifier))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	if _, err := svc.LoginOIDC(context.Background(), connect.NewRequest(&authv1.LoginOIDCRequest{
		Provider: "google",
		IdToken:  "unverified",
	})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unverified OIDC email got %v, want CodeUnauthenticated", err)
	}
}
