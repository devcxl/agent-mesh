package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/node/wgclient"
)

type fakeTunnelAuthenticator struct {
	identity TunnelIdentity
	err      error
	lastReq  TunnelAuthRequest
}

func (f *fakeTunnelAuthenticator) AuthenticateTunnel(_ context.Context, req TunnelAuthRequest) (TunnelIdentity, error) {
	f.lastReq = req
	if f.err != nil {
		return TunnelIdentity{}, f.err
	}
	return f.identity, nil
}

// tunnelEchoBackend reports the authenticated scope and echoes the request so tests can assert
// that db.Scope semantics survive the tunnel.
func tunnelEchoBackend(calls *int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(calls, 1)
		scope, ok := auth.ScopeFromContext(r.Context())
		if !ok {
			http.Error(w, "missing scope", http.StatusInternalServerError)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var deviceID, workspaceID string
		if scope.DeviceID != nil {
			deviceID = scope.DeviceID.String()
		}
		if scope.WorkspaceID != nil {
			workspaceID = scope.WorkspaceID.String()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"method":       r.Method,
			"path":         r.URL.Path,
			"body":         string(body),
			"device_id":    deviceID,
			"workspace_id": workspaceID,
		})
	})
}

func newTunnelTestServer(t *testing.T, authenticator TunnelAuthenticator, calls *int32) *httptest.Server {
	t.Helper()
	handler, err := NewTunnelHandler(TunnelConfig{
		Backend:       tunnelEchoBackend(calls),
		Authenticator: authenticator,
		PingInterval:  time.Second,
		IdleTimeout:   5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewTunnelHandler: %v", err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server
}

func newTunnelTestClient(t *testing.T, server *httptest.Server, token, workspaceID string) *http.Client {
	t.Helper()
	transport, err := wgclient.NewTunnelTransport(wgclient.TunnelTransportConfig{
		BaseURL:           server.URL,
		Token:             token,
		WorkspaceID:       workspaceID,
		AllowInsecureHTTP: true,
		RequestTimeout:    10 * time.Second,
		HandshakeTimeout:  5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewTunnelTransport: %v", err)
	}
	t.Cleanup(func() { _ = transport.Close() })
	return &http.Client{Transport: transport, Timeout: 10 * time.Second}
}

func newDeviceIdentity(accessMode string, workspaceID uuid.UUID) (TunnelIdentity, uuid.UUID) {
	deviceID := uuid.New()
	return TunnelIdentity{
		DeviceID:   deviceID,
		AccessMode: accessMode,
		Scope:      db.Scope{DeviceID: &deviceID, WorkspaceID: &workspaceID},
	}, deviceID
}

func TestTunnelHandlerAuthAndRoundTrip(t *testing.T) {
	workspaceID := uuid.New()
	identity, deviceID := newDeviceIdentity(TunnelAccessExecute, workspaceID)
	authenticator := &fakeTunnelAuthenticator{identity: identity}
	var calls int32
	server := newTunnelTestServer(t, authenticator, &calls)
	client := newTunnelTestClient(t, server, "device-jwt", workspaceID.String())

	req, err := http.NewRequest(http.MethodPost, server.URL+"/hub.v1.HubControlService/SessionFinish", strings.NewReader(`{"session_id":"s"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", "idem-1")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("tunneled request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	var payload map[string]string
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if payload["method"] != http.MethodPost {
		t.Fatalf("backend saw method %q", payload["method"])
	}
	if payload["device_id"] != deviceID.String() || payload["workspace_id"] != workspaceID.String() {
		t.Fatalf("scope not propagated: %+v", payload)
	}
	if payload["body"] != `{"session_id":"s"}` {
		t.Fatalf("body not forwarded: %q", payload["body"])
	}
	if authenticator.lastReq.Token != "device-jwt" {
		t.Fatalf("authenticator did not receive device token: %+v", authenticator.lastReq)
	}
	if authenticator.lastReq.WorkspaceID == nil || *authenticator.lastReq.WorkspaceID != workspaceID {
		t.Fatalf("authenticator did not receive workspace: %+v", authenticator.lastReq)
	}
	if calls != 1 {
		t.Fatalf("expected one backend call, got %d", calls)
	}
}

func TestTunnelHandlerRejectsMissingToken(t *testing.T) {
	identity, _ := newDeviceIdentity(TunnelAccessExecute, uuid.New())
	var calls int32
	server := newTunnelTestServer(t, &fakeTunnelAuthenticator{identity: identity}, &calls)
	client := newTunnelTestClient(t, server, "", "")

	_, err := client.Get(server.URL + "/hub.v1.HubControlService/SessionHeartbeat")
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 for missing token, got %v", err)
	}
	if calls != 0 {
		t.Fatalf("backend must not be reached, got %d calls", calls)
	}
}

func TestTunnelHandlerRejectsRevokedDevice(t *testing.T) {
	var calls int32
	authenticator := &fakeTunnelAuthenticator{
		err: &TunnelAuthError{Status: http.StatusUnauthorized, Code: "unauthenticated", Message: "device is revoked"},
	}
	server := newTunnelTestServer(t, authenticator, &calls)
	client := newTunnelTestClient(t, server, "revoked-jwt", uuid.NewString())

	_, err := client.Get(server.URL + "/hub.v1.HubControlService/SessionHeartbeat")
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("expected 401 for revoked device, got %v", err)
	}
	if calls != 0 {
		t.Fatalf("backend must not be reached, got %d calls", calls)
	}
}

func TestTunnelHandlerRejectsWorkspaceMismatch(t *testing.T) {
	scopeWorkspace := uuid.New()
	otherWorkspace := uuid.New()
	identity, _ := newDeviceIdentity(TunnelAccessExecute, scopeWorkspace)
	var calls int32
	server := newTunnelTestServer(t, &fakeTunnelAuthenticator{identity: identity}, &calls)
	client := newTunnelTestClient(t, server, "device-jwt", otherWorkspace.String())

	_, err := client.Get(server.URL + "/hub.v1.HubControlService/SessionHeartbeat")
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("expected 403 for workspace mismatch, got %v", err)
	}
	if calls != 0 {
		t.Fatalf("backend must not be reached, got %d calls", calls)
	}
}

func TestTunnelHandlerReadOnlyDeniesWritesButAllowsReads(t *testing.T) {
	workspaceID := uuid.New()
	identity, _ := newDeviceIdentity(TunnelAccessReadOnly, workspaceID)
	var calls int32
	server := newTunnelTestServer(t, &fakeTunnelAuthenticator{identity: identity}, &calls)
	client := newTunnelTestClient(t, server, "device-jwt", workspaceID.String())

	_, err := client.Post(server.URL+"/hub.v1.HubControlService/PushMessageBlocks", "application/json", strings.NewReader("{}"))
	if err == nil || !strings.Contains(err.Error(), "read_only") {
		t.Fatalf("expected read_only write denial, got %v", err)
	}
	if calls != 0 {
		t.Fatalf("read_only write must not reach the backend, got %d calls", calls)
	}

	resp, err := client.Get(server.URL + "/hub.v1.HubControlService/SessionHeartbeat")
	if err != nil {
		t.Fatalf("read-only GET must be allowed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 for read-only GET, got %d", resp.StatusCode)
	}
	if calls != 1 {
		t.Fatalf("expected backend read call, got %d", calls)
	}
}

func TestTunnelHandlerRejectsDisallowedPathAndStreaming(t *testing.T) {
	workspaceID := uuid.New()
	identity, _ := newDeviceIdentity(TunnelAccessExecute, workspaceID)
	var calls int32
	server := newTunnelTestServer(t, &fakeTunnelAuthenticator{identity: identity}, &calls)
	client := newTunnelTestClient(t, server, "device-jwt", workspaceID.String())

	_, err := client.Post(server.URL+"/v1/admin/reboot", "application/json", strings.NewReader("{}"))
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("expected disallowed path rejection, got %v", err)
	}

	req, err := http.NewRequest(http.MethodPost, server.URL+"/hub.v1.HubControlService/StreamChat", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/connect+proto")
	_, err = client.Do(req)
	if err == nil || !strings.Contains(err.Error(), "streaming") {
		t.Fatalf("expected streaming rejection, got %v", err)
	}
	if calls != 0 {
		t.Fatalf("rejected requests must not reach the backend, got %d calls", calls)
	}
}

func TestTunnelHandlerBackendPanicIsolated(t *testing.T) {
	workspaceID := uuid.New()
	identity, _ := newDeviceIdentity(TunnelAccessExecute, workspaceID)
	handler, err := NewTunnelHandler(TunnelConfig{
		Backend: http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic("boom")
		}),
		Authenticator: &fakeTunnelAuthenticator{identity: identity},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	client := newTunnelTestClient(t, server, "device-jwt", workspaceID.String())

	resp, err := client.Post(server.URL+"/hub.v1.HubControlService/SessionFinish", "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatalf("panic must map to a 500 response, got transport error %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500 after backend panic, got %d", resp.StatusCode)
	}
	// The tunnel stays usable after an isolated panic.
	resp2, err := client.Post(server.URL+"/hub.v1.HubControlService/SessionFinish", "application/json", strings.NewReader("{}"))
	if err != nil || resp2.StatusCode != http.StatusInternalServerError {
		t.Fatalf("tunnel must survive backend panics: %v %d", err, statusOrZero(resp2))
	}
	if resp2 != nil {
		resp2.Body.Close()
	}
}

func statusOrZero(resp *http.Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}

func TestEvaluateTunnelAccess(t *testing.T) {
	tests := []struct {
		name      string
		mode      string
		method    string
		wantError bool
		wantCode  int
	}{
		{"execute read", TunnelAccessExecute, http.MethodGet, false, 0},
		{"execute write", TunnelAccessExecute, http.MethodPost, false, 0},
		{"read_only read", TunnelAccessReadOnly, http.MethodGet, false, 0},
		{"read_only write", TunnelAccessReadOnly, http.MethodPost, true, http.StatusForbidden},
		{"read_only delete", TunnelAccessReadOnly, http.MethodDelete, true, http.StatusForbidden},
		{"empty mode read", "", http.MethodGet, true, http.StatusForbidden},
		{"unknown mode write", "admin", http.MethodPost, true, http.StatusForbidden},
		{"empty method", TunnelAccessExecute, "", true, http.StatusBadRequest},
		{"unsupported method", TunnelAccessExecute, http.MethodTrace, true, http.StatusMethodNotAllowed},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := EvaluateTunnelAccess(tc.mode, tc.method, "/hub.v1.HubControlService/Test")
			if tc.wantError {
				if err == nil {
					t.Fatal("expected an access denial")
				}
				var accessErr *TunnelAccessError
				if !errors.As(err, &accessErr) {
					t.Fatalf("expected *TunnelAccessError, got %T", err)
				}
				if accessErr.Status != tc.wantCode {
					t.Fatalf("expected status %d, got %d", tc.wantCode, accessErr.Status)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected denial: %v", err)
			}
		})
	}
}

func TestTunnelRequestPathValidation(t *testing.T) {
	for _, bad := range []string{"", "hub.v1.HubControlService/X", "https://evil.example/x", "/../etc/passwd"} {
		if _, _, err := TunnelRequestPath(bad); err == nil {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}
	path, query, err := TunnelRequestPath("/hub.v1.HubControlService/SessionFinish?x=1")
	if err != nil || path != "/hub.v1.HubControlService/SessionFinish" || query != "x=1" {
		t.Fatalf("unexpected parse result %q %q %v", path, query, err)
	}
}

func TestComputeWSAcceptRFCExample(t *testing.T) {
	got := computeWSAccept("dGhlIHNhbXBsZSBub25jZQ==")
	if got != "s3pPLMBiTxaQ9kYGzzhZRbK+xOo=" {
		t.Fatalf("unexpected Sec-WebSocket-Accept %q", got)
	}
}

// TestDBDeviceAuthenticatorIntegration exercises the SQL path against PostgreSQL. It is skipped
// when DATABASE_URL is unset.
func TestDBDeviceAuthenticatorIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx := context.Background()

	jwtManager, err := auth.NewJWTManager([]byte("wss-tunnel-test-signing-key-0123456789"))
	if err != nil {
		t.Fatalf("NewJWTManager: %v", err)
	}
	authenticator, err := NewDBDeviceAuthenticator(appPool, jwtManager)
	if err != nil {
		t.Fatalf("NewDBDeviceAuthenticator: %v", err)
	}

	userID := uuid.New()
	workspaceID := uuid.New()
	otherWorkspaceID := uuid.New()
	deviceID := uuid.New()
	readOnlyDeviceID := uuid.New()

	t.Cleanup(func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = sysPool.Exec(cleanCtx, `DELETE FROM devices WHERE id IN ($1, $2)`, deviceID, readOnlyDeviceID)
		_, _ = sysPool.Exec(cleanCtx, `DELETE FROM workspaces WHERE id IN ($1, $2)`, workspaceID, otherWorkspaceID)
		_, _ = sysPool.Exec(cleanCtx, `DELETE FROM users WHERE id = $1`, userID)
	})

	if _, err := sysPool.Exec(ctx,
		`INSERT INTO users (id, email, display_name, system_role) VALUES ($1, $2, 'Tunnel Owner', 'owner')`,
		userID, fmt.Sprintf("tunnel-owner-%s@example.invalid", userID)); err != nil {
		t.Fatalf("seed user: %v", err)
	}
	if _, err := sysPool.Exec(ctx,
		`INSERT INTO workspaces (id, name, owner_user_id, workspace_mode) VALUES ($1, 'tunnel-ws', $3, 'team'), ($2, 'tunnel-other', $3, 'team')`,
		workspaceID, otherWorkspaceID, userID); err != nil {
		t.Fatalf("seed workspaces: %v", err)
	}
	if _, err := sysPool.Exec(ctx,
		`INSERT INTO devices (id, device_fingerprint, name, device_type, acl_role, status) VALUES
			($1, $3, 'tunnel-exec', 'server_node', 'worker_node', 'online'),
			($2, $4, 'tunnel-ro', 'server_node', 'worker_node', 'online')`,
		deviceID, readOnlyDeviceID,
		"tunnel-exec-"+deviceID.String(), "tunnel-ro-"+readOnlyDeviceID.String()); err != nil {
		t.Fatalf("seed devices: %v", err)
	}
	if _, err := sysPool.Exec(ctx,
		`INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES ($1, $2, 'execute'), ($3, $2, 'read_only')`,
		deviceID, workspaceID, readOnlyDeviceID); err != nil {
		t.Fatalf("seed device_workspaces: %v", err)
	}

	token, err := jwtManager.IssueDeviceToken(deviceID, 1)
	if err != nil {
		t.Fatalf("IssueDeviceToken: %v", err)
	}
	identity, err := authenticator.AuthenticateTunnel(ctx, TunnelAuthRequest{Token: token, WorkspaceID: &workspaceID})
	if err != nil {
		t.Fatalf("expected authenticated identity: %v", err)
	}
	if identity.DeviceID != deviceID || identity.AccessMode != TunnelAccessExecute {
		t.Fatalf("unexpected identity: %+v", identity)
	}
	if identity.Scope.WorkspaceID == nil || *identity.Scope.WorkspaceID != workspaceID || identity.Scope.DeviceID == nil || *identity.Scope.DeviceID != deviceID {
		t.Fatalf("unexpected scope: %+v", identity.Scope)
	}

	// Wrong workspace: no device_workspaces grant.
	if _, err := authenticator.AuthenticateTunnel(ctx, TunnelAuthRequest{Token: token, WorkspaceID: &otherWorkspaceID}); !isStatus(err, http.StatusForbidden) {
		t.Fatalf("expected 403 for cross-workspace access, got %v", err)
	}

	// read_only access mode is surfaced for frame-level enforcement.
	readOnlyToken, err := jwtManager.IssueDeviceToken(readOnlyDeviceID, 1)
	if err != nil {
		t.Fatal(err)
	}
	roIdentity, err := authenticator.AuthenticateTunnel(ctx, TunnelAuthRequest{Token: readOnlyToken, WorkspaceID: &workspaceID})
	if err != nil || roIdentity.AccessMode != TunnelAccessReadOnly {
		t.Fatalf("expected read_only identity, got %+v err=%v", roIdentity, err)
	}

	// Revocation and token-version bumps invalidate the token immediately.
	if err := db.WithSystemTx(ctx, sysPool, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE devices SET status = 'revoked', auth_token_version = 2 WHERE id = $1`, deviceID)
		return err
	}); err != nil {
		t.Fatalf("revoke device: %v", err)
	}
	if _, err := authenticator.AuthenticateTunnel(ctx, TunnelAuthRequest{Token: token, WorkspaceID: &workspaceID}); !isStatus(err, http.StatusUnauthorized) {
		t.Fatalf("expected 401 for revoked device, got %v", err)
	}
}

func isStatus(err error, status int) bool {
	var authErr *TunnelAuthError
	if !errors.As(err, &authErr) {
		return false
	}
	return authErr.Status == status
}
