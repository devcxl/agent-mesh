package auth_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/crypto/bcrypt"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
	enrollmentv1 "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1"
	"github.com/devcxl/agent-mesh/gen/proto/enrollment/v1/enrollmentv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

func TestJWTManagerAccessAndDeviceTokens(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	mu := sync.Mutex{}
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
	}

	if _, err := auth.NewJWTManager(nil); !errors.Is(err, auth.ErrInvalidSigningKey) {
		t.Fatalf("expected ErrInvalidSigningKey for nil key, got %v", err)
	}

	mgr, err := auth.NewJWTManager([]byte("0123456789abcdef0123456789abcdef"), auth.WithClock(clock))
	if err != nil {
		t.Fatalf("NewJWTManager: %v", err)
	}

	uid := uuid.New()
	did := uuid.New()

	tok, exp, err := mgr.IssueAccessToken(uid, &did, 3, 2)
	if err != nil {
		t.Fatalf("IssueAccessToken: %v", err)
	}
	if !exp.Equal(now.Add(15 * time.Minute)) {
		t.Fatalf("unexpected access token exp %v, want %v", exp, now.Add(15*time.Minute))
	}

	claims, err := mgr.VerifyAccessToken(tok)
	if err != nil {
		t.Fatalf("VerifyAccessToken: %v", err)
	}
	if claims.UserID != uid || claims.DeviceID == nil || *claims.DeviceID != did {
		t.Fatalf("unexpected IDs in claims: user=%v dev=%v", claims.UserID, claims.DeviceID)
	}
	if claims.UserTokenVersion != 3 || claims.DeviceTokenVersion != 2 || claims.Type != auth.TokenTypeAccess {
		t.Fatalf("unexpected version/type claims: %+v", claims)
	}

	// Device JWT roundtrip.
	devTok, err := mgr.IssueDeviceToken(did, 5)
	if err != nil {
		t.Fatalf("IssueDeviceToken: %v", err)
	}
	devClaims, err := mgr.VerifyDeviceToken(devTok)
	if err != nil {
		t.Fatalf("VerifyDeviceToken: %v", err)
	}
	if devClaims.DeviceID != did || devClaims.DeviceTokenVersion != 5 || devClaims.Type != auth.TokenTypeDevice {
		t.Fatalf("unexpected device claims: %+v", devClaims)
	}

	// Cross-type rejection.
	if _, err := mgr.VerifyAccessToken(devTok); !errors.Is(err, auth.ErrWrongTokenType) {
		t.Fatalf("expected ErrWrongTokenType when verifying device token as access token, got %v", err)
	}
	if _, err := mgr.VerifyDeviceToken(tok); !errors.Is(err, auth.ErrWrongTokenType) {
		t.Fatalf("expected ErrWrongTokenType when verifying access token as device token, got %v", err)
	}

	// Tampered token rejection.
	tampered := tok[:len(tok)-2] + "xx"
	if _, err := mgr.VerifyAccessToken(tampered); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken for tampered token, got %v", err)
	}

	// Other key rejection.
	otherMgr, _ := auth.NewJWTManager([]byte("different-secret-key-for-testing!!"), auth.WithClock(clock))
	if _, err := otherMgr.VerifyAccessToken(tok); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken for wrong signing key, got %v", err)
	}

	// alg=none rejection.
	noneTok := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"sub":   uid.String(),
		"u_ver": 1,
		"typ":   auth.TokenTypeAccess,
		"iss":   "agent-mesh-hub",
		"exp":   now.Add(time.Hour).Unix(),
	})
	noneStr, err := noneTok.SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatalf("sign alg=none: %v", err)
	}
	if _, err := mgr.VerifyAccessToken(noneStr); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken for alg=none, got %v", err)
	}

	// Expiration enforcement.
	advance(16 * time.Minute)
	if _, err := mgr.VerifyAccessToken(tok); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("expected ErrInvalidToken after 15m TTL expiry, got %v", err)
	}
}

func TestPrincipalContextAndScope(t *testing.T) {
	ctx := context.Background()
	if _, ok := auth.PrincipalFromContext(ctx); ok {
		t.Fatal("expected no principal on empty context")
	}
	if _, ok := auth.ScopeFromContext(ctx); ok {
		t.Fatal("expected no scope on empty context")
	}

	uid := uuid.New()
	did := uuid.New()
	wsID := uuid.New()
	p := auth.Principal{
		UserID:      &uid,
		DeviceID:    &did,
		WorkspaceID: &wsID,
		UserRole:    "viewer",
		IsUser:      true,
	}
	ctx = auth.ContextWithPrincipal(ctx, p)
	gotP, ok := auth.PrincipalFromContext(ctx)
	if !ok || *gotP.UserID != uid || gotP.DeviceID == nil || *gotP.DeviceID != did || *gotP.WorkspaceID != wsID || gotP.UserRole != "viewer" {
		t.Fatalf("unexpected principal from context: %+v ok=%v", gotP, ok)
	}
	scope, ok := auth.ScopeFromContext(ctx)
	if !ok || scope.UserID == nil || *scope.UserID != uid || scope.WorkspaceID == nil || *scope.WorkspaceID != wsID {
		t.Fatalf("unexpected scope from context: %+v ok=%v", scope, ok)
	}
	if scope.DeviceID != nil {
		t.Fatalf("human principal must NOT leak DeviceID into db.Scope, got %v", *scope.DeviceID)
	}

	// Device-only principal keeps DeviceID and leaves UserID nil.
	devCtx := auth.ContextWithPrincipal(context.Background(), auth.Principal{
		DeviceID:         &did,
		WorkspaceID:      &wsID,
		DeviceAccessMode: "execute",
		IsDevice:         true,
	})
	devScope, ok := auth.ScopeFromContext(devCtx)
	if !ok || devScope.UserID != nil || devScope.DeviceID == nil || *devScope.DeviceID != did || devScope.WorkspaceID == nil || *devScope.WorkspaceID != wsID {
		t.Fatalf("unexpected device scope from context: %+v ok=%v", devScope, ok)
	}
}

func TestOIDCAndPasskeyContracts(t *testing.T) {
	verifier := &auth.StaticOIDCVerifier{
		Identities: map[string]auth.OIDCIdentity{
			"github:tok-1": {
				Subject:       "gh-123",
				Email:         "dev@example.com",
				EmailVerified: true,
				DisplayName:   "Dev User",
			},
		},
	}

	ident, err := verifier.Verify(context.Background(), &authv1.LoginOIDCRequest{
		Provider: "GitHub",
		IdToken:  "tok-1",
	})
	if err != nil {
		t.Fatalf("StaticOIDCVerifier.Verify: %v", err)
	}
	if ident.Subject != "gh-123" || ident.Provider != "github" {
		t.Fatalf("unexpected OIDC identity: %+v", ident)
	}
	if _, err := verifier.Verify(context.Background(), &authv1.LoginOIDCRequest{
		Provider: "github",
		IdToken:  "bad",
	}); !errors.Is(err, auth.ErrOIDCVerificationFailed) {
		t.Fatalf("expected ErrOIDCVerificationFailed, got %v", err)
	}

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	store := auth.NewInMemoryPasskeyChallengeStore(func() time.Time { return now })
	uid := uuid.New()
	ch, b64, err := auth.NewPasskeyChallenge(auth.ChallengeKindRegistration, "hub.example.com", &uid, 5*time.Minute, now)
	if err != nil || b64 == "" {
		t.Fatalf("NewPasskeyChallenge: %v", err)
	}
	if err := store.Put(context.Background(), ch); err != nil {
		t.Fatalf("store.Put: %v", err)
	}
	// Wrong kind fails and consumes challenge.
	if _, err := store.Consume(context.Background(), ch.ID, auth.ChallengeKindAssertion); !errors.Is(err, auth.ErrPasskeyVerificationFailed) {
		t.Fatalf("expected ErrPasskeyVerificationFailed on kind mismatch, got %v", err)
	}
	// Re-store and consume legitimately.
	_ = store.Put(context.Background(), ch)
	gotCh, err := store.Consume(context.Background(), ch.ID, auth.ChallengeKindRegistration)
	if err != nil || gotCh.ID != ch.ID {
		t.Fatalf("store.Consume: %v", err)
	}
	// Single-use: second consume fails.
	if _, err := store.Consume(context.Background(), ch.ID, auth.ChallengeKindRegistration); !errors.Is(err, auth.ErrPasskeyChallengeNotFound) {
		t.Fatalf("expected ErrPasskeyChallengeNotFound on replay, got %v", err)
	}
	// Expiry check.
	ch2, _, _ := auth.NewPasskeyChallenge(auth.ChallengeKindAssertion, "hub.example.com", nil, time.Minute, now)
	_ = store.Put(context.Background(), ch2)
	now = now.Add(2 * time.Minute)
	if _, err := store.Consume(context.Background(), ch2.ID, auth.ChallengeKindAssertion); !errors.Is(err, auth.ErrPasskeyChallengeExpired) {
		t.Fatalf("expected ErrPasskeyChallengeExpired, got %v", err)
	}
}

func TestConnectInterceptorUnitRejectionsAndAllowlist(t *testing.T) {
	mgr, err := auth.NewJWTManager([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil {
		t.Fatalf("NewJWTManager: %v", err)
	}
	// Non-nil pool config that is never dialed in pre-DB rejection / allowlist checks.
	cfg, err := pgxpool.ParseConfig("postgres://user:pass@127.0.0.1:1/db?sslmode=disable")
	if err != nil {
		t.Fatalf("ParseConfig: %v", err)
	}
	cfg.MinConns = 0
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("NewWithConfig: %v", err)
	}
	defer pool.Close()

	ic, err := auth.NewConnectInterceptor(pool, mgr)
	if err != nil {
		t.Fatalf("NewConnectInterceptor: %v", err)
	}

	// Allowlisted procedures pass without Authorization header.
	allowlisted := []string{
		authv1connect.AuthServiceLoginLocalProcedure,
		authv1connect.AuthServiceLoginOIDCProcedure,
		authv1connect.AuthServiceRefreshTokenProcedure,
		enrollmentv1connect.EnrollmentServiceJoinMeshProcedure,
	}
	mux := http.NewServeMux()
	authPath, authHandler := authv1connect.NewAuthServiceHandler(
		&allowlistEchoHandler{},
		connect.WithInterceptors(ic),
	)
	mux.Handle(authPath, authHandler)
	enrollPath, enrollHandler := enrollmentv1connect.NewEnrollmentServiceHandler(
		&allowlistEnrollHandler{},
		connect.WithInterceptors(ic),
	)
	mux.Handle(enrollPath, enrollHandler)

	srv := httptest.NewServer(mux)
	defer srv.Close()

	authClient := authv1connect.NewAuthServiceClient(srv.Client(), srv.URL)
	enrollClient := enrollmentv1connect.NewEnrollmentServiceClient(srv.Client(), srv.URL)

	for _, proc := range allowlisted {
		switch proc {
		case authv1connect.AuthServiceLoginLocalProcedure:
			_, err := authClient.LoginLocal(context.Background(), connect.NewRequest(&authv1.LoginLocalRequest{}))
			if connect.CodeOf(err) != connect.CodeUnimplemented {
				t.Fatalf("allowlisted LoginLocal blocked with %v", err)
			}
		case authv1connect.AuthServiceLoginOIDCProcedure:
			_, err := authClient.LoginOIDC(context.Background(), connect.NewRequest(&authv1.LoginOIDCRequest{}))
			if connect.CodeOf(err) != connect.CodeUnimplemented {
				t.Fatalf("allowlisted LoginOIDC got %v, want CodeUnimplemented", err)
			}
		case authv1connect.AuthServiceRefreshTokenProcedure:
			_, err := authClient.RefreshToken(context.Background(), connect.NewRequest(&authv1.RefreshTokenRequest{}))
			if connect.CodeOf(err) != connect.CodeUnimplemented {
				t.Fatalf("allowlisted RefreshToken got %v, want CodeUnimplemented", err)
			}
		case enrollmentv1connect.EnrollmentServiceJoinMeshProcedure:
			_, err := enrollClient.JoinMesh(context.Background(), connect.NewRequest(&enrollmentv1.JoinMeshRequest{}))
			if connect.CodeOf(err) != connect.CodeUnimplemented {
				t.Fatalf("allowlisted JoinMesh got %v, want CodeUnimplemented", err)
			}
		}
	}

	// Protected RPC without token -> CodeUnauthenticated.
	_, err = authClient.GetMe(context.Background(), connect.NewRequest(&authv1.GetMeRequest{}))
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("GetMe without token got %v, want CodeUnauthenticated", err)
	}

	// Protected RPC with invalid X-Workspace-Id -> CodeInvalidArgument.
	badWSReq := connect.NewRequest(&authv1.GetMeRequest{})
	badWSReq.Header().Set(auth.HeaderWorkspaceID, "not-a-uuid")
	_, err = authClient.GetMe(context.Background(), badWSReq)
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("GetMe with bad workspace header got %v, want CodeInvalidArgument", err)
	}

	// Device JWT sent from non-WireGuard IP (127.0.0.1) -> CodeUnauthenticated before DB lookup.
	devTok, err := mgr.IssueDeviceToken(uuid.New(), 1)
	if err != nil {
		t.Fatalf("IssueDeviceToken: %v", err)
	}
	devReq := connect.NewRequest(&authv1.GetMeRequest{})
	devReq.Header().Set(auth.HeaderAuthorization, "Bearer "+devTok)
	_, err = authClient.GetMe(context.Background(), devReq)
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("Device token from loopback got %v, want CodeUnauthenticated", err)
	}

	// Streaming handler also enforces authentication.
	streamWrapped := ic.WrapStreamingHandler(func(ctx context.Context, conn connect.StreamingHandlerConn) error {
		t.Fatal("unauthenticated streaming handler must not run")
		return nil
	})
	err = streamWrapped(context.Background(), &fakeStreamingConn{
		spec:   connect.Spec{Procedure: "/hub.v1.HubControlService/StreamChat"},
		header: http.Header{},
		peer:   connect.Peer{Addr: "127.0.0.1:12345"},
	})
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unauthenticated stream got %v, want CodeUnauthenticated", err)
	}
}

type allowlistEchoHandler struct {
	authv1connect.UnimplementedAuthServiceHandler
}

type allowlistEnrollHandler struct {
	enrollmentv1connect.UnimplementedEnrollmentServiceHandler
}

type fakeStreamingConn struct {
	connect.StreamingHandlerConn
	spec   connect.Spec
	header http.Header
	peer   connect.Peer
}

func (f *fakeStreamingConn) Spec() connect.Spec         { return f.spec }
func (f *fakeStreamingConn) Peer() connect.Peer         { return f.peer }
func (f *fakeStreamingConn) RequestHeader() http.Header { return f.header }

func assertPGSQLState(t *testing.T, err error, wantState string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected PostgreSQL SQLSTATE %s, got nil", wantState)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		t.Fatalf("expected *pgconn.PgError (%s), got %T: %v", wantState, err, err)
	}
	if pgErr.Code != wantState {
		t.Fatalf("expected SQLSTATE %s, got %s (%s): %v", wantState, pgErr.Code, pgErr.Message, err)
	}
}

func TestBootstrapAndAuthServiceIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx := context.Background()

	ownerEmail := fmt.Sprintf("boot-owner-%s@example.invalid", uuid.NewString())
	bobEmail := fmt.Sprintf("bob-%s@example.invalid", uuid.NewString())
	carolEmail := fmt.Sprintf("carol-%s@example.invalid", uuid.NewString())
	oidcSub := "sub-" + uuid.NewString()
	oidcEmail := fmt.Sprintf("oidc-%s@example.invalid", uuid.NewString())

	var createdWorkspaces []uuid.UUID
	var createdUsers []uuid.UUID
	var createdDevices []uuid.UUID

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = db.WithSystemTx(cleanCtx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			if len(createdWorkspaces) > 0 {
				_, _ = tx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1)`, createdWorkspaces)
			}
			if len(createdDevices) > 0 {
				_, _ = tx.Exec(ctx, `DELETE FROM devices WHERE id = ANY($1)`, createdDevices)
			}
			if len(createdUsers) > 0 {
				_, _ = tx.Exec(ctx, `DELETE FROM enrollment_tokens WHERE created_by_user_id = ANY($1)`, createdUsers)
				_, _ = tx.Exec(ctx, `DELETE FROM users WHERE id = ANY($1)`, createdUsers)
			}
			return nil
		})
	})

	// 1. Idempotent Bootstrap.
	res1, err := auth.Bootstrap(ctx, appPool, auth.BootstrapOptions{
		OwnerEmail:       ownerEmail,
		OwnerDisplayName: "Bootstrap Owner",
		OwnerPassword:    "super-secret-password-123",
		WorkspaceName:    "Owner Personal",
		BcryptCost:       bcrypt.MinCost,
	})
	if err != nil {
		t.Fatalf("Bootstrap #1: %v", err)
	}
	createdUsers = append(createdUsers, res1.UserID)
	createdWorkspaces = append(createdWorkspaces, res1.WorkspaceID)

	if !res1.CreatedUser || !res1.CreatedWorkspace || !res1.CreatedEnrollment {
		t.Fatalf("expected all Created flags true on first bootstrap: %+v", res1)
	}
	if res1.EnrollmentToken == "" {
		t.Fatal("expected non-empty plaintext enrollment token on first bootstrap")
	}

	// Verify canonical 5-column default board exists.
	var colCount int
	var defaultColName string
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM task_columns WHERE board_id = $1`, res1.BoardID).Scan(&colCount); err != nil {
			return err
		}
		return tx.QueryRow(ctx, `SELECT name FROM task_columns WHERE board_id = $1 AND is_default`, res1.BoardID).Scan(&defaultColName)
	}); err != nil {
		t.Fatalf("verify bootstrap board: %v", err)
	}
	if colCount != 5 || defaultColName != "Ready" {
		t.Fatalf("got %d columns (default=%q), want 5 columns (default=Ready)", colCount, defaultColName)
	}

	// Second Bootstrap call must be idempotent.
	res2, err := auth.Bootstrap(ctx, appPool, auth.BootstrapOptions{
		OwnerEmail:       ownerEmail,
		OwnerDisplayName: "Bootstrap Owner",
		OwnerPassword:    "super-secret-password-123",
		WorkspaceName:    "Owner Personal",
		BcryptCost:       bcrypt.MinCost,
	})
	if err != nil {
		t.Fatalf("Bootstrap #2: %v", err)
	}
	if res2.CreatedUser || res2.CreatedWorkspace || res2.CreatedEnrollment {
		t.Fatalf("expected idempotent bootstrap to create nothing, got %+v", res2)
	}
	if res2.UserID != res1.UserID || res2.WorkspaceID != res1.WorkspaceID || res2.BoardID != res1.BoardID {
		t.Fatalf("idempotent bootstrap IDs drifted: #1=%+v #2=%+v", res1, res2)
	}

	// Seed Bob, Carol, and WireGuard/unowned devices for RBAC + RLS + WG tests.
	bobID := uuid.New()
	carolID := uuid.New()
	wgExecDevID := uuid.New()
	wgRODevID := uuid.New()
	unownedDevID := uuid.New()
	createdUsers = append(createdUsers, bobID, carolID)
	createdDevices = append(createdDevices, wgExecDevID, wgRODevID, unownedDevID)

	bobHash, _ := bcrypt.GenerateFromPassword([]byte("bob-pass-123"), bcrypt.MinCost)
	carolHash, _ := bcrypt.GenerateFromPassword([]byte("carol-pass-123"), bcrypt.MinCost)

	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO users (id, email, display_name, system_role, status, auth_provider, password_hash) VALUES
				($1, $2, 'Bob', 'member', 'active', 'local', $3),
				($4, $5, 'Carol', 'member', 'active', 'local', $6)`,
			bobID, bobEmail, string(bobHash),
			carolID, carolEmail, string(carolHash),
		); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, acl_role, wg_ip, wg_public_key, owner_user_id, status) VALUES
				($1, $2, 'wg-exec', 'server_node', 'worker_node', '10.66.0.10/32', $3, $4, 'online'),
				($5, $6, 'wg-ro', 'desktop', 'readonly_client', '10.66.0.11/32', $7, $8, 'online'),
				($9, $10, 'unowned-node', 'server_node', 'worker_node', NULL, NULL, NULL, 'online')`,
			wgExecDevID, "fp-"+wgExecDevID.String(), "pub-"+wgExecDevID.String(), res1.UserID,
			wgRODevID, "fp-"+wgRODevID.String(), "pub-"+wgRODevID.String(), bobID,
			unownedDevID, "fp-"+unownedDevID.String(),
		); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed users/devices: %v", err)
	}

	// Start ConnectRPC AuthService behind ConnectInterceptor backed by NOBYPASSRLS appPool!
	jwtMgr, err := auth.NewJWTManager([]byte("integration-test-jwt-signing-secret-32b"))
	if err != nil {
		t.Fatalf("NewJWTManager: %v", err)
	}

	oidcVerifier := &auth.StaticOIDCVerifier{
		Identities: map[string]auth.OIDCIdentity{
			"google:valid-oidc-token": {
				Provider:      "google",
				Subject:       oidcSub,
				Email:         oidcEmail,
				EmailVerified: true,
				DisplayName:   "OIDC User",
			},
		},
	}

	svc, err := auth.NewService(appPool, jwtMgr, auth.WithOIDCVerifier(oidcVerifier))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}

	// Allow test header X-Test-Peer-IP ONLY in this test harness to simulate WireGuard peer IP over httptest.
	ic, err := auth.NewConnectInterceptor(appPool, jwtMgr, auth.InterceptorConfig{
		PeerIPExtractor: func(headers http.Header, peerAddr string) (netip.Addr, bool) {
			if raw := headers.Get("X-Test-Peer-IP"); raw != "" {
				if addr, err := netip.ParseAddr(raw); err == nil {
					return addr, true
				}
			}
			if ap, err := netip.ParseAddrPort(peerAddr); err == nil {
				return ap.Addr(), true
			}
			return netip.Addr{}, false
		},
	})
	if err != nil {
		t.Fatalf("NewConnectInterceptor: %v", err)
	}

	mux := http.NewServeMux()
	path, handler := authv1connect.NewAuthServiceHandler(svc, connect.WithInterceptors(ic))
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := authv1connect.NewAuthServiceClient(srv.Client(), srv.URL)

	// 2. LoginLocal + wrong password rejection.
	if _, err := client.LoginLocal(ctx, connect.NewRequest(&authv1.LoginLocalRequest{
		Email:    ownerEmail,
		Password: "wrong-password",
	})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("wrong password got %v, want CodeUnauthenticated", err)
	}

	ownerLogin, err := client.LoginLocal(ctx, connect.NewRequest(&authv1.LoginLocalRequest{
		Email:             ownerEmail,
		Password:          "super-secret-password-123",
		DeviceFingerprint: "owner-laptop-" + uuid.NewString(),
	}))
	if err != nil {
		t.Fatalf("owner LoginLocal: %v", err)
	}
	ownerAccess := ownerLogin.Msg.GetAccessToken()
	ownerRefresh1 := ownerLogin.Msg.GetRefreshToken()
	if ownerAccess == "" || ownerRefresh1 == "" {
		t.Fatal("expected non-empty access and refresh tokens")
	}

	// Verify refresh token stored as SHA-256 hash (not plaintext).
	sum := sha256.Sum256([]byte(ownerRefresh1))
	wantHash := hex.EncodeToString(sum[:])
	var storedCount int
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT count(*) FROM auth_refresh_tokens WHERE token_hash = $1`, wantHash).Scan(&storedCount)
	}); err != nil || storedCount != 1 {
		t.Fatalf("expected SHA-256 hashed refresh token in DB, count=%d err=%v", storedCount, err)
	}

	// 3. RefreshToken rotation & atomic family revocation on replay.
	rot1, err := client.RefreshToken(ctx, connect.NewRequest(&authv1.RefreshTokenRequest{
		RefreshToken: ownerRefresh1,
	}))
	if err != nil {
		t.Fatalf("RefreshToken #1: %v", err)
	}
	ownerRefresh2 := rot1.Msg.GetRefreshToken()
	if ownerRefresh2 == "" || ownerRefresh2 == ownerRefresh1 {
		t.Fatal("expected rotated refresh token")
	}

	rot2, err := client.RefreshToken(ctx, connect.NewRequest(&authv1.RefreshTokenRequest{
		RefreshToken: ownerRefresh2,
	}))
	if err != nil {
		t.Fatalf("RefreshToken #2: %v", err)
	}
	ownerRefresh3 := rot2.Msg.GetRefreshToken()

	// Replay ownerRefresh1 -> MUST revoke entire family!
	if _, err := client.RefreshToken(ctx, connect.NewRequest(&authv1.RefreshTokenRequest{
		RefreshToken: ownerRefresh1,
	})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("replayed refresh token got %v, want CodeUnauthenticated", err)
	}

	// Now ownerRefresh3 (previously active descendant) MUST ALSO fail!
	if _, err := client.RefreshToken(ctx, connect.NewRequest(&authv1.RefreshTokenRequest{
		RefreshToken: ownerRefresh3,
	})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("descendant refresh token after family revocation got %v, want CodeUnauthenticated", err)
	}

	// 4. LoginOIDC creates OIDC user and issues valid access token.
	oidcLogin, err := client.LoginOIDC(ctx, connect.NewRequest(&authv1.LoginOIDCRequest{
		Provider: "google",
		IdToken:  "valid-oidc-token",
	}))
	if err != nil {
		t.Fatalf("LoginOIDC: %v", err)
	}
	oidcUID, err := uuid.Parse(oidcLogin.Msg.GetUser().GetId())
	if err != nil {
		t.Fatalf("parse oidc user id: %v", err)
	}
	createdUsers = append(createdUsers, oidcUID)

	// 5. GetMe + CreateWorkspace (with fixed-point NUMERIC(18,6) budget & 5-column board).
	meReq := connect.NewRequest(&authv1.GetMeRequest{})
	meReq.Header().Set(auth.HeaderAuthorization, "Bearer "+ownerAccess)
	meResp, err := client.GetMe(ctx, meReq)
	if err != nil {
		t.Fatalf("GetMe: %v", err)
	}
	if len(meResp.Msg.GetMemberships()) != 1 || meResp.Msg.GetMemberships()[0].GetWorkspaceId() != res1.WorkspaceID.String() {
		t.Fatalf("unexpected GetMe memberships: %+v", meResp.Msg.GetMemberships())
	}

	cwReq := connect.NewRequest(&authv1.CreateWorkspaceRequest{
		Name:             "Team Alpha",
		WorkspaceMode:    authv1.WorkspaceMode_WORKSPACE_MODE_TEAM,
		MonthlyBudgetUsd: "123.450000",
	})
	cwReq.Header().Set(auth.HeaderAuthorization, "Bearer "+ownerAccess)
	cwResp, err := client.CreateWorkspace(ctx, cwReq)
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	teamWSID := uuid.MustParse(cwResp.Msg.GetWorkspace().GetId())
	createdWorkspaces = append(createdWorkspaces, teamWSID)
	if cwResp.Msg.GetWorkspace().GetMonthlyBudgetUsd() != "123.450000" ||
		cwResp.Msg.GetWorkspace().GetBudgetPeriodSpentUsd() != "0.000000" {
		t.Fatalf("unexpected fixed-point budget strings: budget=%q spent=%q",
			cwResp.Msg.GetWorkspace().GetMonthlyBudgetUsd(),
			cwResp.Msg.GetWorkspace().GetBudgetPeriodSpentUsd())
	}

	// Verify Team Alpha has 5 canonical columns.
	var teamColCount int
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT count(*) FROM task_columns tc
			JOIN task_boards tb ON tb.id = tc.board_id
			WHERE tb.workspace_id = $1`, teamWSID).Scan(&teamColCount)
	}); err != nil || teamColCount != 5 {
		t.Fatalf("expected 5 columns on Team Alpha, got %d (err=%v)", teamColCount, err)
	}

	// 6. ManageWorkspaceMember RBAC.
	addBobReq := connect.NewRequest(&authv1.ManageWorkspaceMemberRequest{
		WorkspaceId: teamWSID.String(),
		Email:       bobEmail,
		Role:        authv1.WorkspaceRole_WORKSPACE_ROLE_MEMBER,
		Action:      authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT,
	})
	addBobReq.Header().Set(auth.HeaderAuthorization, "Bearer "+ownerAccess)
	if _, err := client.ManageWorkspaceMember(ctx, addBobReq); err != nil {
		t.Fatalf("owner add Bob: %v", err)
	}

	// Login Bob.
	bobLogin, err := client.LoginLocal(ctx, connect.NewRequest(&authv1.LoginLocalRequest{
		Email:    bobEmail,
		Password: "bob-pass-123",
	}))
	if err != nil {
		t.Fatalf("bob LoginLocal: %v", err)
	}
	bobAccess := bobLogin.Msg.GetAccessToken()

	// Bob (member) cannot add Carol -> CodePermissionDenied.
	bobAddCarol := connect.NewRequest(&authv1.ManageWorkspaceMemberRequest{
		WorkspaceId: teamWSID.String(),
		Email:       carolEmail,
		Role:        authv1.WorkspaceRole_WORKSPACE_ROLE_VIEWER,
		Action:      authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT,
	})
	bobAddCarol.Header().Set(auth.HeaderAuthorization, "Bearer "+bobAccess)
	if _, err := client.ManageWorkspaceMember(ctx, bobAddCarol); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("member ManageWorkspaceMember got %v, want CodePermissionDenied", err)
	}

	// Owner cannot remove self (last owner) -> CodeFailedPrecondition.
	removeLastOwner := connect.NewRequest(&authv1.ManageWorkspaceMemberRequest{
		WorkspaceId: teamWSID.String(),
		UserId:      res1.UserID.String(),
		Action:      authv1.MembershipAction_MEMBERSHIP_ACTION_REMOVE,
	})
	removeLastOwner.Header().Set(auth.HeaderAuthorization, "Bearer "+ownerAccess)
	if _, err := client.ManageWorkspaceMember(ctx, removeLastOwner); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("remove last owner got %v, want CodeFailedPrecondition", err)
	}

	// ListWorkspaces: Bob sees ONLY Team Alpha (NOT Owner Personal).
	bobListReq := connect.NewRequest(&authv1.ListWorkspacesRequest{})
	bobListReq.Header().Set(auth.HeaderAuthorization, "Bearer "+bobAccess)
	bobListResp, err := client.ListWorkspaces(ctx, bobListReq)
	if err != nil {
		t.Fatalf("bob ListWorkspaces: %v", err)
	}
	if len(bobListResp.Msg.GetWorkspaces()) != 1 || bobListResp.Msg.GetWorkspaces()[0].GetId() != teamWSID.String() {
		t.Fatalf("bob ListWorkspaces leaked workspaces: %+v", bobListResp.Msg.GetWorkspaces())
	}

	// 7. ManageDeviceWorkspace + WireGuard Device JWT authentication.
	grantDevReq := connect.NewRequest(&authv1.ManageDeviceWorkspaceRequest{
		WorkspaceId: teamWSID.String(),
		DeviceId:    wgExecDevID.String(),
		AccessMode:  authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_EXECUTE,
		Action:      authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT,
	})
	grantDevReq.Header().Set(auth.HeaderAuthorization, "Bearer "+ownerAccess)
	if _, err := client.ManageDeviceWorkspace(ctx, grantDevReq); err != nil {
		t.Fatalf("ManageDeviceWorkspace grant: %v", err)
	}

	wgDevTok, err := jwtMgr.IssueDeviceToken(wgExecDevID, 1)
	if err != nil {
		t.Fatalf("IssueDeviceToken: %v", err)
	}

	// Spoofed WG IP (10.66.0.99 != 10.66.0.10) rejected by ConnectInterceptor.
	spoofReq := connect.NewRequest(&authv1.ListWorkspacesRequest{})
	spoofReq.Header().Set(auth.HeaderAuthorization, "Bearer "+wgDevTok)
	spoofReq.Header().Set(auth.HeaderWorkspaceID, teamWSID.String())
	spoofReq.Header().Set("X-Test-Peer-IP", "10.66.0.99")
	if _, err := client.ListWorkspaces(ctx, spoofReq); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("spoofed WG IP got %v, want CodeUnauthenticated", err)
	}

	// Device accessing non-granted workspace (res1.WorkspaceID) rejected with CodePermissionDenied.
	crossWSDevReq := connect.NewRequest(&authv1.ListWorkspacesRequest{})
	crossWSDevReq.Header().Set(auth.HeaderAuthorization, "Bearer "+wgDevTok)
	crossWSDevReq.Header().Set(auth.HeaderWorkspaceID, res1.WorkspaceID.String())
	crossWSDevReq.Header().Set("X-Test-Peer-IP", "10.66.0.10")
	if _, err := client.ListWorkspaces(ctx, crossWSDevReq); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("device cross-workspace got %v, want CodePermissionDenied", err)
	}

	// Valid WG peer IP + granted workspace succeeds!
	validDevReq := connect.NewRequest(&authv1.ListWorkspacesRequest{})
	validDevReq.Header().Set(auth.HeaderAuthorization, "Bearer "+wgDevTok)
	validDevReq.Header().Set(auth.HeaderWorkspaceID, teamWSID.String())
	validDevReq.Header().Set("X-Test-Peer-IP", "10.66.0.10")
	devListResp, err := client.ListWorkspaces(ctx, validDevReq)
	if err != nil {
		t.Fatalf("valid WG device ListWorkspaces: %v", err)
	}
	if len(devListResp.Msg.GetWorkspaces()) != 1 || devListResp.Msg.GetWorkspaces()[0].GetId() != teamWSID.String() {
		t.Fatalf("unexpected device ListWorkspaces: %+v", devListResp.Msg.GetWorkspaces())
	}

	// 7b. Regression: Cross-user & unowned device hijacking in LoginLocal / LoginOIDC rejected with CodePermissionDenied.
	t.Run("cross-user device attachment rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			req  *authv1.LoginLocalRequest
		}{
			{
				name: "LoginLocal other user device_id",
				req: &authv1.LoginLocalRequest{
					Email:    bobEmail,
					Password: "bob-pass-123",
					DeviceId: wgExecDevID.String(),
				},
			},
			{
				name: "LoginLocal other user device_fingerprint",
				req: &authv1.LoginLocalRequest{
					Email:             bobEmail,
					Password:          "bob-pass-123",
					DeviceFingerprint: "fp-" + wgExecDevID.String(),
				},
			},
			{
				name: "LoginLocal unowned device_id",
				req: &authv1.LoginLocalRequest{
					Email:    bobEmail,
					Password: "bob-pass-123",
					DeviceId: unownedDevID.String(),
				},
			},
			{
				name: "LoginLocal unowned device_fingerprint",
				req: &authv1.LoginLocalRequest{
					Email:             bobEmail,
					Password:          "bob-pass-123",
					DeviceFingerprint: "fp-" + unownedDevID.String(),
				},
			},
		} {
			if _, err := client.LoginLocal(ctx, connect.NewRequest(tc.req)); connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatalf("%s got %v, want CodePermissionDenied", tc.name, err)
			}
		}

		for _, tc := range []struct {
			name string
			req  *authv1.LoginOIDCRequest
		}{
			{
				name: "LoginOIDC other user device_id",
				req: &authv1.LoginOIDCRequest{
					Provider: "google",
					IdToken:  "valid-oidc-token",
					DeviceId: wgExecDevID.String(),
				},
			},
			{
				name: "LoginOIDC other user device_fingerprint",
				req: &authv1.LoginOIDCRequest{
					Provider:          "google",
					IdToken:           "valid-oidc-token",
					DeviceFingerprint: "fp-" + wgExecDevID.String(),
				},
			},
			{
				name: "LoginOIDC unowned device_fingerprint",
				req: &authv1.LoginOIDCRequest{
					Provider:          "google",
					IdToken:           "valid-oidc-token",
					DeviceFingerprint: "fp-" + unownedDevID.String(),
				},
			},
		} {
			if _, err := client.LoginOIDC(ctx, connect.NewRequest(tc.req)); connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Fatalf("%s got %v, want CodePermissionDenied", tc.name, err)
			}
		}
	})

	// 7b-2. Backward compatibility for v0.0.1-beta desktop, which sent its
	// non-UUID local install id as device_id and used it for refresh too.
	t.Run("legacy non-UUID device_id login and refresh", func(t *testing.T) {
		legacyID := "desktop-legacy-" + uuid.NewString()
		loginLegacy, err := client.LoginLocal(ctx, connect.NewRequest(&authv1.LoginLocalRequest{
			Email:             ownerEmail,
			Password:          "super-secret-password-123",
			DeviceId:          legacyID,
			DeviceFingerprint: legacyID,
		}))
		if err != nil {
			t.Fatalf("legacy LoginLocal: %v", err)
		}
		if loginLegacy.Msg.GetAccessToken() == "" || loginLegacy.Msg.GetRefreshToken() == "" {
			t.Fatal("legacy LoginLocal returned empty tokens")
		}

		var legacyDevID uuid.UUID
		var legacyDevCount int
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM devices WHERE device_fingerprint = $1`, legacyID).Scan(&legacyDevCount); err != nil {
				return err
			}
			return tx.QueryRow(ctx, `SELECT id FROM devices WHERE device_fingerprint = $1`, legacyID).Scan(&legacyDevID)
		}); err != nil {
			t.Fatalf("lookup legacy device: %v", err)
		}
		createdDevices = append(createdDevices, legacyDevID)

		// A second login with the same legacy id resolves the same device.
		if _, err := client.LoginLocal(ctx, connect.NewRequest(&authv1.LoginLocalRequest{
			Email:             ownerEmail,
			Password:          "super-secret-password-123",
			DeviceId:          legacyID,
			DeviceFingerprint: legacyID,
		})); err != nil {
			t.Fatalf("second legacy LoginLocal: %v", err)
		}
		var legacyDevCountAfter int
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT count(*) FROM devices WHERE device_fingerprint = $1`, legacyID).Scan(&legacyDevCountAfter)
		}); err != nil {
			t.Fatalf("count legacy devices: %v", err)
		}
		if legacyDevCount != 1 || legacyDevCountAfter != 1 {
			t.Fatalf("legacy login created %d/%d devices, want 1", legacyDevCount, legacyDevCountAfter)
		}

		// v0.0.1-beta refresh sends the same non-UUID id; it must succeed.
		rotLegacy, err := client.RefreshToken(ctx, connect.NewRequest(&authv1.RefreshTokenRequest{
			RefreshToken: loginLegacy.Msg.GetRefreshToken(),
			DeviceId:     legacyID,
		}))
		if err != nil {
			t.Fatalf("legacy RefreshToken: %v", err)
		}
		rotLegacyUUID, err := client.RefreshToken(ctx, connect.NewRequest(&authv1.RefreshTokenRequest{
			RefreshToken: rotLegacy.Msg.GetRefreshToken(),
			DeviceId:     legacyDevID.String(),
		}))
		if err != nil {
			t.Fatalf("RefreshToken with Hub device UUID: %v", err)
		}

		// A well-formed but wrong UUID is still treated as a stolen token and
		// revokes the whole family.
		if _, err := client.RefreshToken(ctx, connect.NewRequest(&authv1.RefreshTokenRequest{
			RefreshToken: rotLegacyUUID.Msg.GetRefreshToken(),
			DeviceId:     uuid.NewString(),
		})); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("UUID device mismatch got %v, want CodeUnauthenticated", err)
		}
		if _, err := client.RefreshToken(ctx, connect.NewRequest(&authv1.RefreshTokenRequest{
			RefreshToken: rotLegacyUUID.Msg.GetRefreshToken(),
			DeviceId:     legacyDevID.String(),
		})); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("refresh after family revocation got %v, want CodeUnauthenticated", err)
		}

		// device_id without an explicit fingerprint is also accepted as the
		// fingerprint alias.
		aliasOnlyID := "desktop-alias-" + uuid.NewString()
		if _, err := client.LoginLocal(ctx, connect.NewRequest(&authv1.LoginLocalRequest{
			Email:    ownerEmail,
			Password: "super-secret-password-123",
			DeviceId: aliasOnlyID,
		})); err != nil {
			t.Fatalf("LoginLocal with device_id-only alias: %v", err)
		}
		var aliasDevID uuid.UUID
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			return tx.QueryRow(ctx, `SELECT id FROM devices WHERE device_fingerprint = $1`, aliasOnlyID).Scan(&aliasDevID)
		}); err != nil {
			t.Fatalf("lookup alias-only device: %v", err)
		}
		createdDevices = append(createdDevices, aliasDevID)
	})

	// 7c. Regression: Viewer human user on an execute-granted device cannot write via RLS because ScopeFromContext omits DeviceID.
	t.Run("viewer user on execute device cannot escalate write privilege", func(t *testing.T) {
		addCarolViewer := connect.NewRequest(&authv1.ManageWorkspaceMemberRequest{
			WorkspaceId: teamWSID.String(),
			Email:       carolEmail,
			Role:        authv1.WorkspaceRole_WORKSPACE_ROLE_VIEWER,
			Action:      authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT,
		})
		addCarolViewer.Header().Set(auth.HeaderAuthorization, "Bearer "+ownerAccess)
		if _, err := client.ManageWorkspaceMember(ctx, addCarolViewer); err != nil {
			t.Fatalf("add Carol as viewer: %v", err)
		}

		humanViewerCtx := auth.ContextWithPrincipal(ctx, auth.Principal{
			UserID:      &carolID,
			DeviceID:    &wgExecDevID,
			WorkspaceID: &teamWSID,
			UserRole:    "viewer",
			IsUser:      true,
		})
		scope, ok := auth.ScopeFromContext(humanViewerCtx)
		if !ok || scope.DeviceID != nil {
			t.Fatalf("expected human ScopeFromContext with nil DeviceID, got %+v ok=%v", scope, ok)
		}
		err := db.WithScopeTx(ctx, appPool, scope, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO task_tags (workspace_id, name) VALUES ($1, 'viewer-escalation')`, teamWSID)
			return err
		})
		assertPGSQLState(t, err, "42501")

		// Remove Carol so subsequent Carol cross-workspace isolation assertions stay clean.
		rmCarol := connect.NewRequest(&authv1.ManageWorkspaceMemberRequest{
			WorkspaceId: teamWSID.String(),
			Email:       carolEmail,
			Action:      authv1.MembershipAction_MEMBERSHIP_ACTION_REMOVE,
		})
		rmCarol.Header().Set(auth.HeaderAuthorization, "Bearer "+ownerAccess)
		if _, err := client.ManageWorkspaceMember(ctx, rmCarol); err != nil {
			t.Fatalf("remove Carol viewer: %v", err)
		}
	})

	// 8. NOBYPASSRLS direct table isolation assertions on workspaces, workspace_members,
	// auth_refresh_tokens, and device_workspaces.
	t.Run("NOBYPASSRLS isolation on auth tables", func(t *testing.T) {
		// Carol has no membership in Owner Personal or Team Alpha.
		if err := db.WithScopeReadOnlyTx(ctx, appPool, db.Scope{UserID: &carolID}, func(ctx context.Context, tx pgx.Tx) error {
			var wsCount, wmCount, rtCount, dwCount int
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM workspaces WHERE id = ANY($1)`,
				[]uuid.UUID{res1.WorkspaceID, teamWSID}).Scan(&wsCount); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM workspace_members WHERE workspace_id = ANY($1)`,
				[]uuid.UUID{res1.WorkspaceID, teamWSID}).Scan(&wmCount); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM auth_refresh_tokens WHERE user_id = ANY($1)`,
				[]uuid.UUID{res1.UserID, bobID}).Scan(&rtCount); err != nil {
				return err
			}
			if err := tx.QueryRow(ctx, `SELECT count(*) FROM device_workspaces WHERE workspace_id = ANY($1)`,
				[]uuid.UUID{res1.WorkspaceID, teamWSID}).Scan(&dwCount); err != nil {
				return err
			}
			if wsCount != 0 || wmCount != 0 || rtCount != 0 || dwCount != 0 {
				return fmt.Errorf("Carol saw rows across isolation boundary: ws=%d wm=%d rt=%d dw=%d",
					wsCount, wmCount, rtCount, dwCount)
			}
			return nil
		}); err != nil {
			t.Fatalf("Carol isolation check: %v", err)
		}

		// Bob (member of Team Alpha) cannot write workspace_members or device_workspaces directly under RLS.
		if err := db.WithScopeTx(ctx, appPool, db.Scope{UserID: &bobID, WorkspaceID: &teamWSID}, func(ctx context.Context, tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SAVEPOINT sp_wm`); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, `INSERT INTO workspace_members (workspace_id, user_id, role) VALUES ($1, $2, 'admin')`,
				teamWSID, carolID)
			assertPGSQLState(t, err, "42501")
			if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_wm`); err != nil {
				return err
			}

			if _, err := tx.Exec(ctx, `SAVEPOINT sp_dw`); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES ($1, $2, 'execute')`,
				wgRODevID, teamWSID)
			assertPGSQLState(t, err, "42501")
			if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_dw`); err != nil {
				return err
			}

			// Bob cannot insert refresh token belonging to Owner.
			if _, err := tx.Exec(ctx, `SAVEPOINT sp_rt`); err != nil {
				return err
			}
			_, err = tx.Exec(ctx, `
				INSERT INTO auth_refresh_tokens (user_id, device_id, token_hash, family_id, expires_at)
				VALUES ($1, $2, $3, $4, now() + interval '1 hour')`,
				res1.UserID, wgExecDevID, "hash-"+uuid.NewString(), uuid.New())
			assertPGSQLState(t, err, "42501")
			if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_rt`); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatalf("Bob write denial check: %v", err)
		}
	})

	// 8b. ManageDeviceWorkspace must not let a workspace admin bind another
	// user's device; the device owner or a system admin may.
	carolDevID := uuid.New()
	createdDevices = append(createdDevices, carolDevID)
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO devices (id, device_fingerprint, name, device_type, acl_role, owner_user_id, status)
			VALUES ($1, $2, 'carol-node', 'desktop', 'readonly_client', $3, 'online')`,
			carolDevID, "fp-"+carolDevID.String(), carolID); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE workspace_members SET role = 'admin' WHERE workspace_id = $1 AND user_id = $2`,
			teamWSID, bobID)
		return err
	}); err != nil {
		t.Fatalf("seed carol device / promote bob: %v", err)
	}

	hijackReq := connect.NewRequest(&authv1.ManageDeviceWorkspaceRequest{
		WorkspaceId: teamWSID.String(),
		DeviceId:    carolDevID.String(),
		AccessMode:  authv1.DeviceAccessMode_DEVICE_ACCESS_MODE_EXECUTE,
		Action:      authv1.MembershipAction_MEMBERSHIP_ACTION_UPSERT,
	})
	hijackReq.Header().Set(auth.HeaderAuthorization, "Bearer "+bobAccess)
	if _, err := client.ManageDeviceWorkspace(ctx, hijackReq); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("cross-user device hijack got %v, want CodePermissionDenied", err)
	}

	// Promote Bob to system admin: binding is now allowed.
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE users SET system_role = 'admin' WHERE id = $1`, bobID)
		return err
	}); err != nil {
		t.Fatalf("promote bob to system admin: %v", err)
	}
	if _, err := client.ManageDeviceWorkspace(ctx, hijackReq); err != nil {
		t.Fatalf("system admin ManageDeviceWorkspace: %v", err)
	}

	// 9. token_version & auth_token_version & device revocation invalidation.
	t.Run("token_version and auth_token_version invalidation", func(t *testing.T) {
		// Bump Bob's users.token_version -> Bob's existing access token must immediately fail.
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE users SET token_version = token_version + 1 WHERE id = $1`, bobID)
			return err
		}); err != nil {
			t.Fatalf("bump user token_version: %v", err)
		}
		bobMeReq := connect.NewRequest(&authv1.GetMeRequest{})
		bobMeReq.Header().Set(auth.HeaderAuthorization, "Bearer "+bobAccess)
		if _, err := client.GetMe(ctx, bobMeReq); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("bumped user token_version got %v, want CodeUnauthenticated", err)
		}

		// Bump wgExecDevID's auth_token_version -> wgDevTok must immediately fail.
		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE devices SET auth_token_version = auth_token_version + 1 WHERE id = $1`, wgExecDevID)
			return err
		}); err != nil {
			t.Fatalf("bump device auth_token_version: %v", err)
		}
		if _, err := client.ListWorkspaces(ctx, validDevReq); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("bumped device auth_token_version got %v, want CodeUnauthenticated", err)
		}

		// Issue fresh v2 device token -> works, then revoke device -> fails.
		wgDevTokV2, err := jwtMgr.IssueDeviceToken(wgExecDevID, 2)
		if err != nil {
			t.Fatalf("IssueDeviceToken v2: %v", err)
		}
		validDevReqV2 := connect.NewRequest(&authv1.ListWorkspacesRequest{})
		validDevReqV2.Header().Set(auth.HeaderAuthorization, "Bearer "+wgDevTokV2)
		validDevReqV2.Header().Set(auth.HeaderWorkspaceID, teamWSID.String())
		validDevReqV2.Header().Set("X-Test-Peer-IP", "10.66.0.10")
		if _, err := client.ListWorkspaces(ctx, validDevReqV2); err != nil {
			t.Fatalf("v2 device token failed before revocation: %v", err)
		}

		if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE devices SET status = 'revoked' WHERE id = $1`, wgExecDevID)
			return err
		}); err != nil {
			t.Fatalf("revoke device: %v", err)
		}
		if _, err := client.ListWorkspaces(ctx, validDevReqV2); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("revoked device got %v, want CodeUnauthenticated", err)
		}
	})

	// 10. Logout revokes all active tokens when revoke_all_family=true.
	logoutReq := connect.NewRequest(&authv1.LogoutRequest{
		RevokeAllFamily: true,
	})
	logoutReq.Header().Set(auth.HeaderAuthorization, "Bearer "+ownerAccess)
	logoutResp, err := client.Logout(ctx, logoutReq)
	if err != nil || !logoutResp.Msg.GetRevoked() {
		t.Fatalf("Logout: resp=%+v err=%v", logoutResp, err)
	}
	// ownerAccess was invalidated by token_version bump inside Logout(revoke_all_family=true).
	meAfterLogout := connect.NewRequest(&authv1.GetMeRequest{})
	meAfterLogout.Header().Set(auth.HeaderAuthorization, "Bearer "+ownerAccess)
	if _, err := client.GetMe(ctx, meAfterLogout); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("GetMe after Logout(revoke_all_family) got %v, want CodeUnauthenticated", err)
	}
}
