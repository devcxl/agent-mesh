package auth_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
)

func TestJWTManager_AlgNoneExpiredAndWrongTypAdversarial(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	setNow := func(ts time.Time) {
		mu.Lock()
		defer mu.Unlock()
		now = ts
	}

	key := []byte("0123456789abcdef0123456789abcdef")
	mgr, err := auth.NewJWTManager(key, auth.WithClock(clock))
	if err != nil {
		t.Fatalf("NewJWTManager: %v", err)
	}

	uid := uuid.New()
	did := uuid.New()

	accessTok, exp, err := mgr.IssueAccessToken(uid, &did, 1, 1)
	if err != nil {
		t.Fatalf("IssueAccessToken: %v", err)
	}
	devTok, err := mgr.IssueDeviceToken(did, 1)
	if err != nil {
		t.Fatalf("IssueDeviceToken: %v", err)
	}

	// 1. Cross-type presentation: device token as access token, access token as device token.
	if _, err := mgr.VerifyAccessToken(devTok); !errors.Is(err, auth.ErrWrongTokenType) {
		t.Fatalf("VerifyAccessToken(deviceJWT): got %v, want ErrWrongTokenType", err)
	}
	if _, err := mgr.VerifyDeviceToken(accessTok); !errors.Is(err, auth.ErrWrongTokenType) {
		t.Fatalf("VerifyDeviceToken(accessJWT): got %v, want ErrWrongTokenType", err)
	}

	// 2. Unknown / empty / uppercase typ values signed with valid HS256 key.
	for _, badTyp := range []string{"", "refresh", "ACCESS", "DEVICE", "admin"} {
		tok := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"sub":   uid.String(),
			"did":   did.String(),
			"u_ver": 1,
			"d_ver": 1,
			"typ":   badTyp,
			"iss":   "agent-mesh-hub",
			"exp":   now.Add(time.Hour).Unix(),
		})
		signed, err := tok.SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mgr.VerifyAccessToken(signed); !errors.Is(err, auth.ErrWrongTokenType) {
			t.Fatalf("VerifyAccessToken(typ=%q): got %v, want ErrWrongTokenType", badTyp, err)
		}
		if _, err := mgr.VerifyDeviceToken(signed); !errors.Is(err, auth.ErrWrongTokenType) {
			t.Fatalf("VerifyDeviceToken(typ=%q): got %v, want ErrWrongTokenType", badTyp, err)
		}
	}

	// 3. alg=none for both access and device tokens.
	noneAccess, _ := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"sub": uid.String(), "u_ver": 1, "typ": auth.TokenTypeAccess, "iss": "agent-mesh-hub", "exp": now.Add(time.Hour).Unix(),
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	noneDevice, _ := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"sub": did.String(), "did": did.String(), "d_ver": 1, "typ": auth.TokenTypeDevice, "iss": "agent-mesh-hub", "exp": now.Add(time.Hour).Unix(),
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)

	if _, err := mgr.VerifyAccessToken(noneAccess); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("VerifyAccessToken(alg=none): got %v, want ErrInvalidToken", err)
	}
	if _, err := mgr.VerifyDeviceToken(noneDevice); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("VerifyDeviceToken(alg=none): got %v, want ErrInvalidToken", err)
	}

	// 4. Algorithm confusion: HS512 / RS256 must be rejected.
	hs512Tok, _ := jwt.NewWithClaims(jwt.SigningMethodHS512, jwt.MapClaims{
		"sub": uid.String(), "u_ver": 1, "typ": auth.TokenTypeAccess, "iss": "agent-mesh-hub", "exp": now.Add(time.Hour).Unix(),
	}).SignedString(key)
	if _, err := mgr.VerifyAccessToken(hs512Tok); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("VerifyAccessToken(HS512): got %v, want ErrInvalidToken", err)
	}

	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	rs256Tok, _ := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
		"sub": uid.String(), "u_ver": 1, "typ": auth.TokenTypeAccess, "iss": "agent-mesh-hub", "exp": now.Add(time.Hour).Unix(),
	}).SignedString(rsaPriv)
	if _, err := mgr.VerifyAccessToken(rs256Tok); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("VerifyAccessToken(RS256): got %v, want ErrInvalidToken", err)
	}

	// 5. Exact expiration boundary (now == exp) for access token and expiry for device token.
	setNow(exp)
	if _, err := mgr.VerifyAccessToken(accessTok); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("expected expired access token at exact exp boundary, got %v", err)
	}
	setNow(now.Add(31 * 24 * time.Hour))
	if _, err := mgr.VerifyDeviceToken(devTok); !errors.Is(err, auth.ErrInvalidToken) {
		t.Fatalf("expected expired device token after 30d TTL, got %v", err)
	}
}

func TestConnectInterceptor_CrossTypeAndAlgNoneRejectedPreDB(t *testing.T) {
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	mgr, err := auth.NewJWTManager([]byte("0123456789abcdef0123456789abcdef"), auth.WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}

	cfg, err := pgxpool.ParseConfig("postgres://user:pass@127.0.0.1:1/db?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cfg.MinConns = 0
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	ic, err := auth.NewConnectInterceptor(pool, mgr, auth.InterceptorConfig{
		PeerIPExtractor: func(headers http.Header, _ string) (netip.Addr, bool) {
			raw := headers.Get("X-Test-Peer-IP")
			if raw == "" {
				return netip.Addr{}, false
			}
			addr, err := netip.ParseAddr(raw)
			if err != nil {
				return netip.Addr{}, false
			}
			return addr, true
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	p, h := authv1connect.NewAuthServiceHandler(&allowlistEchoHandler{}, connect.WithInterceptors(ic))
	mux.Handle(p, h)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := authv1connect.NewAuthServiceClient(srv.Client(), srv.URL)
	uid := uuid.New()
	did := uuid.New()

	accessTok, _, _ := mgr.IssueAccessToken(uid, &did, 1, 1)
	devTok, _ := mgr.IssueDeviceToken(did, 1)

	noneAccess, _ := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"sub": uid.String(), "u_ver": 1, "typ": auth.TokenTypeAccess, "iss": "agent-mesh-hub", "exp": now.Add(time.Hour).Unix(),
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	noneDevice, _ := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
		"sub": did.String(), "did": did.String(), "d_ver": 1, "typ": auth.TokenTypeDevice, "iss": "agent-mesh-hub", "exp": now.Add(time.Hour).Unix(),
	}).SignedString(jwt.UnsafeAllowNoneSignatureType)

	// Access token presented in X-Device-Token EVEN from a valid WG peer IP (10.66.0.10) must be rejected!
	req := connect.NewRequest(&authv1.GetMeRequest{})
	req.Header().Set(auth.HeaderDeviceToken, accessTok)
	req.Header().Set("X-Test-Peer-IP", "10.66.0.10")
	if _, err := client.GetMe(context.Background(), req); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("access token in X-Device-Token got %v, want CodeUnauthenticated", err)
	}

	// Device token presented in Authorization: Bearer from reserved WG IPs (.0.0, .0.1, .255.255) or public IP must be rejected!
	for _, badIP := range []string{"10.66.0.0", "10.66.0.1", "10.66.255.255", "203.0.113.10", "127.0.0.1"} {
		r := connect.NewRequest(&authv1.GetMeRequest{})
		r.Header().Set(auth.HeaderAuthorization, "Bearer "+devTok)
		r.Header().Set("X-Test-Peer-IP", badIP)
		if _, err := client.GetMe(context.Background(), r); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("device token from %s got %v, want CodeUnauthenticated", badIP, err)
		}
	}

	// alg=none rejected via ConnectInterceptor for both headers even from 10.66.0.10.
	rNone1 := connect.NewRequest(&authv1.GetMeRequest{})
	rNone1.Header().Set(auth.HeaderAuthorization, "Bearer "+noneAccess)
	rNone1.Header().Set("X-Test-Peer-IP", "10.66.0.10")
	if _, err := client.GetMe(context.Background(), rNone1); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("alg=none access token got %v, want CodeUnauthenticated", err)
	}

	rNone2 := connect.NewRequest(&authv1.GetMeRequest{})
	rNone2.Header().Set(auth.HeaderDeviceToken, noneDevice)
	rNone2.Header().Set("X-Test-Peer-IP", "10.66.0.10")
	if _, err := client.GetMe(context.Background(), rNone2); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("alg=none device token got %v, want CodeUnauthenticated", err)
	}
}
