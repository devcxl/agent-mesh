package wgrelay

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	enrollmentv1 "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

func testWGPublicKey(t *testing.T) string {
	t.Helper()
	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate x25519 key: %v", err)
	}
	return base64.StdEncoding.EncodeToString(priv.PublicKey().Bytes())
}

type stubTokenIssuer struct {
	calls []struct {
		deviceID uuid.UUID
		version  int32
	}
	err error
}

func (s *stubTokenIssuer) IssueDeviceToken(deviceID uuid.UUID, authTokenVersion int32) (string, error) {
	s.calls = append(s.calls, struct {
		deviceID uuid.UUID
		version  int32
	}{deviceID: deviceID, version: authTokenVersion})
	if s.err != nil {
		return "", s.err
	}
	return "dev-jwt:" + deviceID.String() + ":v" + strconv.Itoa(int(authTokenVersion)), nil
}

func TestIPAMSkipsReservedAndAllocatesSequentially(t *testing.T) {
	ipam := NewIPAM()

	// Empty pool skips .0.0 and .0.1, returning 10.66.0.2.
	first, err := ipam.AllocateNext(nil)
	if err != nil {
		t.Fatalf("AllocateNext(nil): %v", err)
	}
	if first != netip.MustParseAddr("10.66.0.2") {
		t.Fatalf("expected 10.66.0.2, got %s", first)
	}

	// Passing .0.0, .0.1, .0.2 should allocate .0.3.
	second, err := ipam.AllocateNext([]netip.Addr{
		netip.MustParseAddr("10.66.0.0"),
		netip.MustParseAddr("10.66.0.1"),
		netip.MustParseAddr("10.66.0.2"),
	})
	if err != nil {
		t.Fatalf("AllocateNext: %v", err)
	}
	if second != netip.MustParseAddr("10.66.0.3") {
		t.Fatalf("expected 10.66.0.3, got %s", second)
	}

	// Gaps are reclaimed cleanly.
	reclaimed, err := ipam.AllocateNext([]netip.Addr{
		netip.MustParseAddr("10.66.0.2"),
		netip.MustParseAddr("10.66.0.4"),
	})
	if err != nil {
		t.Fatalf("AllocateNext gap: %v", err)
	}
	if reclaimed != netip.MustParseAddr("10.66.0.3") {
		t.Fatalf("expected reclaimed 10.66.0.3, got %s", reclaimed)
	}

	// Reserved / out-of-range checks matching chk_devices_wg_config.
	invalid := []string{
		"10.66.0.0",
		"10.66.0.1",
		"10.66.255.255",
		"10.67.0.2",
		"192.168.1.2",
	}
	for _, raw := range invalid {
		addr := netip.MustParseAddr(raw)
		if ipam.IsValidPeerIP(addr) {
			t.Fatalf("expected %s to be rejected by IsValidPeerIP", raw)
		}
	}
	if !ipam.IsValidPeerIP(netip.MustParseAddr("10.66.255.254")) {
		t.Fatal("expected 10.66.255.254 to be valid")
	}

	// Exhaustion check when only 10.66.255.255 remains in 10.66.0.0/16:
	// fill all hosts via custom bounded IPAM slice to keep unit test fast, and check .255.255 is skipped.
	bounded := &IPAM{
		prefix:    meshPrefix,
		hubIP:     hubAddr,
		firstHost: ipv4ToUint32(netip.MustParseAddr("10.66.255.253")),
		lastHost:  ipv4ToUint32(netip.MustParseAddr("10.66.255.255")),
	}
	last, err := bounded.AllocateNext([]netip.Addr{netip.MustParseAddr("10.66.255.253")})
	if err != nil {
		t.Fatalf("bounded AllocateNext: %v", err)
	}
	if last != netip.MustParseAddr("10.66.255.254") {
		t.Fatalf("expected 10.66.255.254, got %s", last)
	}
	_, err = bounded.AllocateNext([]netip.Addr{
		netip.MustParseAddr("10.66.255.253"),
		netip.MustParseAddr("10.66.255.254"),
	})
	if !errors.Is(err, ErrIPPoolExhausted) {
		t.Fatalf("expected ErrIPPoolExhausted when only .255.255 remains, got %v", err)
	}
}

func TestBuildNFTablesRulesetPerRoleAndWorkspace(t *testing.T) {
	wsShared := uuid.New()
	wsOther := uuid.New()

	ownerID := uuid.New()
	workerID := uuid.New()
	mobileID := uuid.New()
	readonlyID := uuid.New()
	otherWSID := uuid.New()
	revokedID := uuid.New()

	peers := []ACLPeer{
		{
			DeviceID:     ownerID,
			WGIP:         netip.MustParseAddr("10.66.0.2"),
			ACLRole:      "owner_device",
			Status:       "online",
			WorkspaceIDs: []uuid.UUID{wsShared},
		},
		{
			DeviceID:     workerID,
			WGIP:         netip.MustParseAddr("10.66.0.3"),
			ACLRole:      "worker_node",
			Status:       "online",
			WorkspaceIDs: []uuid.UUID{wsShared},
			Endpoints: []ACLEndpoint{
				{Port: 8080, Protocol: "grpc", ServiceType: "agent_runtime"},
				{Port: 11434, Protocol: "http", ServiceType: "local_llm"},
				{Port: 7022, Protocol: "grpc", ServiceType: "shell_daemon"},
			},
		},
		{
			DeviceID:     mobileID,
			WGIP:         netip.MustParseAddr("10.66.0.4"),
			ACLRole:      "mobile_client",
			Status:       "online",
			WorkspaceIDs: []uuid.UUID{wsShared},
		},
		{
			DeviceID:     readonlyID,
			WGIP:         netip.MustParseAddr("10.66.0.5"),
			ACLRole:      "readonly_client",
			Status:       "online",
			WorkspaceIDs: []uuid.UUID{wsShared},
		},
		{
			DeviceID:     otherWSID,
			WGIP:         netip.MustParseAddr("10.66.0.6"),
			ACLRole:      "owner_device",
			Status:       "online",
			WorkspaceIDs: []uuid.UUID{wsOther},
			Endpoints: []ACLEndpoint{
				{Port: 9001, Protocol: "grpc", ServiceType: "mcp_server"},
			},
		},
		{
			DeviceID:     revokedID,
			WGIP:         netip.MustParseAddr("10.66.0.7"),
			ACLRole:      "owner_device",
			Status:       "revoked",
			WorkspaceIDs: []uuid.UUID{wsShared},
			Endpoints: []ACLEndpoint{
				{Port: 8081, Protocol: "grpc", ServiceType: "agent_runtime"},
			},
		},
	}

	ruleset, err := BuildNFTablesRuleset(DefaultACLConfig(), peers)
	if err != nil {
		t.Fatalf("BuildNFTablesRuleset: %v", err)
	}

	// Dedicated table only — must never flush host ruleset.
	if strings.Contains(ruleset, "flush ruleset") {
		t.Fatalf("ruleset must never flush host rules:\n%s", ruleset)
	}
	for _, want := range []string{
		"add table inet agent_mesh",
		"flush table inet agent_mesh",
		`iifname "wg0" ip daddr 10.66.0.1 tcp dport 7443 accept`,
		`iifname "wg0" tcp dport { 22, 2112, 5432, 9090, 9100 } drop`,
		"type filter hook forward priority filter; policy drop;",
		// owner_device (10.66.0.2) can reach worker_node (10.66.0.3) agent_runtime, local_llm, and shell_daemon.
		`ip saddr 10.66.0.2 ip daddr 10.66.0.3 tcp dport 8080 accept`,
		`ip saddr 10.66.0.2 ip daddr 10.66.0.3 tcp dport 11434 accept`,
		`ip saddr 10.66.0.2 ip daddr 10.66.0.3 tcp dport 7022 accept`,
	} {
		if !strings.Contains(ruleset, want) {
			t.Fatalf("missing expected rule %q in:\n%s", want, ruleset)
		}
	}

	// mobile_client (10.66.0.4) and readonly_client (10.66.0.5) must NOT have forward rules.
	for _, forbidden := range []string{
		"ip saddr 10.66.0.4",
		"ip saddr 10.66.0.5",
		// Cross-workspace (10.66.0.2 -> 10.66.0.6) must be blocked.
		"10.66.0.6",
		// Revoked device (10.66.0.7) must be excluded.
		"10.66.0.7",
	} {
		if strings.Contains(ruleset, forbidden) {
			t.Fatalf("unexpected rule %q found in:\n%s", forbidden, ruleset)
		}
	}

	// Verify worker_node cannot access shell_daemon while allowed to access mcp_server.
	if CanRoleAccessService("worker_node", "shell_daemon") {
		t.Fatal("worker_node must not access shell_daemon")
	}
	if !CanRoleAccessService("worker_node", "mcp_server") {
		t.Fatal("worker_node must be allowed to access mcp_server")
	}
}

func TestUAPIAndWGDumpParsers(t *testing.T) {
	pubKey := testWGPublicKey(t)
	raw, _ := base64.StdEncoding.DecodeString(pubKey)
	hexKey := hex.EncodeToString(raw)

	uapiOut := "public_key=" + hexKey + "\nlast_handshake_time_sec=1700000100\nlast_handshake_time_nsec=0\nerrno=0\n\n"
	hs, err := parseUAPIHandshakes(uapiOut)
	if err != nil {
		t.Fatalf("parseUAPIHandshakes: %v", err)
	}
	if len(hs) != 1 || hs[0].PublicKey != pubKey || hs[0].LastHandshake.Unix() != 1700000100 {
		t.Fatalf("unexpected parsed UAPI handshakes: %+v", hs)
	}

	dumpOut := "ifacepriv\tifacepub\t443\toff\n" +
		pubKey + "\t(none)\t1.2.3.4:51820\t10.66.0.2/32\t1700000200\t128\t256\t25\n"
	dumpHS, err := parseWGShowDump(dumpOut)
	if err != nil {
		t.Fatalf("parseWGShowDump: %v", err)
	}
	if len(dumpHS) != 1 || dumpHS[0].PublicKey != pubKey || dumpHS[0].LastHandshake.Unix() != 1700000200 {
		t.Fatalf("unexpected parsed wg dump handshakes: %+v", dumpHS)
	}
}

func TestValidateWGPublicKey(t *testing.T) {
	if err := ValidateWGPublicKey(testWGPublicKey(t)); err != nil {
		t.Fatalf("expected valid public key to pass, got %v", err)
	}
	zeros := base64.StdEncoding.EncodeToString(make([]byte, 32))
	for _, bad := range []string{"", "not-base64!", base64.StdEncoding.EncodeToString([]byte("short")), zeros} {
		if err := ValidateWGPublicKey(bad); err == nil {
			t.Fatalf("expected error for invalid key %q", bad)
		}
	}
}

func TestEnrollmentLifecycleAndNOBYPASSRLSIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Seed isolated test workspace, users (owner, member, viewer), and cleanup after test.
	ownerID := uuid.New()
	wsAdminID := uuid.New()
	memberID := uuid.New()
	viewerID := uuid.New()
	wsAID := uuid.New()
	wsBID := uuid.New()
	otherDevID := uuid.New()
	otherDevFP := "wgrelay-other-" + otherDevID.String()
	selfDevID := uuid.New()
	selfDevFP := "wgrelay-self-" + selfDevID.String()
	wsADevID := uuid.New()
	wsADevFP := "wgrelay-wsa-" + wsADevID.String()

	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_, _ = sysPool.Exec(cleanCtx, `DELETE FROM enrollment_tokens WHERE $1 = ANY(workspace_ids) OR $2 = ANY(workspace_ids) OR created_by_user_id IN ($3, $4)`, wsAID, wsBID, ownerID, wsAdminID)
		_, _ = sysPool.Exec(cleanCtx, `DELETE FROM devices WHERE device_fingerprint LIKE 'wgrelay-test-%' OR id IN ($1, $2, $3)`, otherDevID, selfDevID, wsADevID)
		_, _ = sysPool.Exec(cleanCtx, `DELETE FROM workspaces WHERE id IN ($1, $2)`, wsAID, wsBID)
		_, _ = sysPool.Exec(cleanCtx, `DELETE FROM users WHERE id IN ($1, $2, $3, $4)`, ownerID, wsAdminID, memberID, viewerID)
	})

	_, err := sysPool.Exec(ctx, `
		INSERT INTO users (id, email, display_name, system_role) VALUES
			($1, $5, 'Owner', 'owner'),
			($2, $6, 'WSAdmin', 'member'),
			($3, $7, 'Member', 'member'),
			($4, $8, 'Viewer', 'member')`,
		ownerID, wsAdminID, memberID, viewerID,
		"wgrelay-owner-"+ownerID.String()+"@example.invalid",
		"wgrelay-wsadmin-"+wsAdminID.String()+"@example.invalid",
		"wgrelay-member-"+memberID.String()+"@example.invalid",
		"wgrelay-viewer-"+viewerID.String()+"@example.invalid",
	)
	if err != nil {
		t.Fatalf("seed users: %v", err)
	}

	_, err = sysPool.Exec(ctx, `
		INSERT INTO workspaces (id, name, owner_user_id, workspace_mode) VALUES
			($1, 'wgrelay-ws-a', $3, 'team'),
			($2, 'wgrelay-ws-b', $3, 'personal')`,
		wsAID, wsBID, ownerID,
	)
	if err != nil {
		t.Fatalf("seed workspaces: %v", err)
	}

	_, err = sysPool.Exec(ctx, `
		INSERT INTO workspace_members (workspace_id, user_id, role) VALUES
			($1, $3, 'owner'),
			($2, $3, 'owner'),
			($1, $4, 'admin'),
			($1, $5, 'member'),
			($1, $6, 'viewer')`,
		wsAID, wsBID, ownerID, wsAdminID, memberID, viewerID,
	)
	if err != nil {
		t.Fatalf("seed workspace_members: %v", err)
	}

	// Seed a device in ws-b (owner=ownerID), a personal device owned by memberID in ws-b,
	// and a device in ws-a (owner=ownerID) to test workspace admin & device-owner revocation.
	_, err = sysPool.Exec(ctx, `
		INSERT INTO devices (id, device_fingerprint, name, device_type, acl_role, owner_user_id) VALUES
			($1, $2, 'ws-b-device', 'server_node', 'worker_node', $3),
			($4, $5, 'member-owned-device', 'desktop', 'worker_node', $6),
			($7, $8, 'ws-a-admin-revokable', 'server_node', 'worker_node', $3)`,
		otherDevID, otherDevFP, ownerID,
		selfDevID, selfDevFP, memberID,
		wsADevID, wsADevFP,
	)
	if err != nil {
		t.Fatalf("seed fixture devices: %v", err)
	}
	_, err = sysPool.Exec(ctx, `
		INSERT INTO device_workspaces (device_id, workspace_id, access_mode, granted_by_user_id) VALUES
			($1, $2, 'execute', $5),
			($3, $2, 'execute', $5),
			($4, $6, 'execute', $5)`,
		otherDevID, wsBID, selfDevID, wsADevID, ownerID, wsAID,
	)
	if err != nil {
		t.Fatalf("seed fixture device_workspaces: %v", err)
	}

	wgMgr := NewMemoryWireGuardManager()
	nftApplier := &MemoryNFTablesApplier{}
	ctFlusher := &MemoryConntrackFlusher{}
	issuer := &stubTokenIssuer{}

	ctrl := NewController(appPool, wgMgr, nftApplier, ctFlusher, issuer, Config{
		HubPublicKey:   testWGPublicKey(t),
		HubEndpoint:    "hub.example.invalid:443",
		ActorExtractor: extractTestActor,
	})

	ownerCtx := withTestActor(ctx, &ownerID, nil)
	wsAdminCtx := withTestActor(ctx, &wsAdminID, nil)
	memberCtx := withTestActor(ctx, &memberID, nil)
	viewerCtx := withTestActor(ctx, &viewerID, nil)
	deviceOnlyCtx := withTestActor(ctx, nil, &otherDevID)

	// 0. Authorization fail-closed checks on CreateEnrollmentToken.
	for _, tc := range []struct {
		name     string
		actorCtx context.Context
		req      *enrollmentv1.CreateEnrollmentTokenRequest
		wantCode connect.Code
	}{
		{
			name:     "unauthenticated caller rejected",
			actorCtx: ctx,
			req: &enrollmentv1.CreateEnrollmentTokenRequest{
				AclRole:      enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
				WorkspaceIds: []string{wsAID.String()},
			},
			wantCode: connect.CodeUnauthenticated,
		},
		{
			name:     "device-only caller rejected",
			actorCtx: deviceOnlyCtx,
			req: &enrollmentv1.CreateEnrollmentTokenRequest{
				AclRole:      enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
				WorkspaceIds: []string{wsAID.String()},
			},
			wantCode: connect.CodePermissionDenied,
		},
		{
			name:     "viewer rejected",
			actorCtx: viewerCtx,
			req: &enrollmentv1.CreateEnrollmentTokenRequest{
				AclRole:      enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
				WorkspaceIds: []string{wsAID.String()},
			},
			wantCode: connect.CodePermissionDenied,
		},
		{
			name:     "non-admin member rejected",
			actorCtx: memberCtx,
			req: &enrollmentv1.CreateEnrollmentTokenRequest{
				AclRole:      enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
				WorkspaceIds: []string{wsAID.String()},
			},
			wantCode: connect.CodePermissionDenied,
		},
		{
			name:     "ws-a admin rejected for cross-workspace ws-b",
			actorCtx: wsAdminCtx,
			req: &enrollmentv1.CreateEnrollmentTokenRequest{
				AclRole:      enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
				WorkspaceIds: []string{wsBID.String()},
			},
			wantCode: connect.CodePermissionDenied,
		},
		{
			name:     "ws-a admin rejected for empty workspace_ids",
			actorCtx: wsAdminCtx,
			req: &enrollmentv1.CreateEnrollmentTokenRequest{
				AclRole: enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
			},
			wantCode: connect.CodePermissionDenied,
		},
		{
			name:     "ws-a admin rejected for owner_device role",
			actorCtx: wsAdminCtx,
			req: &enrollmentv1.CreateEnrollmentTokenRequest{
				AclRole:      enrollmentv1.AclRole_ACL_ROLE_OWNER_DEVICE,
				WorkspaceIds: []string{wsAID.String()},
			},
			wantCode: connect.CodePermissionDenied,
		},
		{
			name:     "ws-a admin rejected for targeting another user",
			actorCtx: wsAdminCtx,
			req: &enrollmentv1.CreateEnrollmentTokenRequest{
				AclRole:      enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
				WorkspaceIds: []string{wsAID.String()},
				TargetUserId: ownerID.String(),
			},
			wantCode: connect.CodePermissionDenied,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, callErr := ctrl.CreateEnrollmentToken(tc.actorCtx, connect.NewRequest(tc.req))
			if connect.CodeOf(callErr) != tc.wantCode {
				t.Fatalf("%s: expected code %v, got %v (err=%v)", tc.name, tc.wantCode, connect.CodeOf(callErr), callErr)
			}
		})
	}

	// Workspace admin CAN create a worker_node token scoped to ws-a.
	wsAdminTokResp, err := ctrl.CreateEnrollmentToken(wsAdminCtx, connect.NewRequest(&enrollmentv1.CreateEnrollmentTokenRequest{
		AclRole:      enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
		WorkspaceIds: []string{wsAID.String()},
		TargetUserId: wsAdminID.String(),
		TtlSeconds:   120,
	}))
	if err != nil {
		t.Fatalf("ws-a admin CreateEnrollmentToken: %v", err)
	}
	if wsAdminTokResp.Msg.GetPlaintextToken() == "" {
		t.Fatal("expected non-empty token for ws-a admin")
	}

	// 1. System owner CreateEnrollmentToken + JoinMesh (single-use + IPAM + device_workspaces + WG peer + nftables).
	tokResp, err := ctrl.CreateEnrollmentToken(ownerCtx, connect.NewRequest(&enrollmentv1.CreateEnrollmentTokenRequest{
		AclRole:      enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
		WorkspaceIds: []string{wsAID.String()},
		TargetUserId: ownerID.String(),
		TtlSeconds:   300,
		Note:         "integration node",
	}))
	if err != nil {
		t.Fatalf("CreateEnrollmentToken: %v", err)
	}
	if tokResp.Msg.GetPlaintextToken() == "" {
		t.Fatal("expected non-empty plaintext enrollment token")
	}

	dev1Pub := testWGPublicKey(t)
	joinResp, err := ctrl.JoinMesh(ctx, connect.NewRequest(&enrollmentv1.JoinMeshRequest{
		Token:             tokResp.Msg.GetPlaintextToken(),
		DeviceFingerprint: "wgrelay-test-" + uuid.NewString(),
		Name:              "node-1",
		DeviceType:        enrollmentv1.DeviceType_DEVICE_TYPE_SERVER_NODE,
		WgPublicKey:       dev1Pub,
		ProtocolVersion:   "v1",
	}))
	if err != nil {
		t.Fatalf("JoinMesh: %v", err)
	}
	dev1ID := uuid.MustParse(joinResp.Msg.GetDeviceId())
	dev1IP := netip.MustParseAddr(joinResp.Msg.GetAssignedIp())
	if !ctrl.ipam.IsValidPeerIP(dev1IP) {
		t.Fatalf("assigned IP %s is not a valid mesh IP", dev1IP)
	}
	if joinResp.Msg.GetSessionToken() == "" || len(issuer.calls) != 1 {
		t.Fatalf("expected DeviceTokenIssuer call, got calls=%d token=%q", len(issuer.calls), joinResp.Msg.GetSessionToken())
	}

	// Reusing single-use token must fail with FailedPrecondition.
	_, err = ctrl.JoinMesh(ctx, connect.NewRequest(&enrollmentv1.JoinMeshRequest{
		Token:             tokResp.Msg.GetPlaintextToken(),
		DeviceFingerprint: "wgrelay-test-" + uuid.NewString(),
		Name:              "node-reuse",
		DeviceType:        enrollmentv1.DeviceType_DEVICE_TYPE_SERVER_NODE,
		WgPublicKey:       testWGPublicKey(t),
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("expected FailedPrecondition on reused token, got %v", err)
	}

	// Expired token must fail with FailedPrecondition.
	expTokResp, err := ctrl.CreateEnrollmentToken(ownerCtx, connect.NewRequest(&enrollmentv1.CreateEnrollmentTokenRequest{
		AclRole:      enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
		WorkspaceIds: []string{wsAID.String()},
		TtlSeconds:   60,
	}))
	if err != nil {
		t.Fatalf("CreateEnrollmentToken expired: %v", err)
	}
	if _, err := sysPool.Exec(ctx, `UPDATE enrollment_tokens SET expires_at = now() - interval '1 minute' WHERE id = $1`, uuid.MustParse(expTokResp.Msg.GetTokenId())); err != nil {
		t.Fatalf("expire token: %v", err)
	}
	_, err = ctrl.JoinMesh(ctx, connect.NewRequest(&enrollmentv1.JoinMeshRequest{
		Token:             expTokResp.Msg.GetPlaintextToken(),
		DeviceFingerprint: "wgrelay-test-" + uuid.NewString(),
		Name:              "node-expired",
		DeviceType:        enrollmentv1.DeviceType_DEVICE_TYPE_SERVER_NODE,
		WgPublicKey:       testWGPublicKey(t),
	}))
	if connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("expected FailedPrecondition on expired token, got %v", err)
	}

	// 2. NOBYPASSRLS tests on device_workspaces & workspace-scoped devices visibility/write denial.
	assertInsufficientPrivilege := func(err error, label string) {
		t.Helper()
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "42501" {
			t.Fatalf("%s: expected PostgreSQL 42501 insufficient_privilege, got %v", label, err)
		}
	}

	// 2a. Viewer in ws-a: can SELECT ws-a device_workspaces & joined devices, DENIED writing device_workspaces.
	err = db.WithScopeTx(ctx, appPool, db.Scope{UserID: &viewerID, WorkspaceID: &wsAID}, func(ctx context.Context, tx pgx.Tx) error {
		var count int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM device_workspaces`).Scan(&count); err != nil {
			return err
		}
		if count != 2 {
			t.Fatalf("viewer expected 2 visible device_workspaces rows in ws-a, got %d", count)
		}
		var devCount int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM devices d INNER JOIN device_workspaces dw ON dw.device_id = d.id`).Scan(&devCount); err != nil {
			return err
		}
		if devCount != 2 {
			t.Fatalf("viewer expected 2 workspace-scoped devices in ws-a, got %d", devCount)
		}
		// The denied write aborts the current transaction; undo only the savepoint so the
		// outer WithScopeTx can still commit and verify that the scope stayed consistent.
		if _, err := tx.Exec(ctx, `SAVEPOINT sp_viewer_insert`); err != nil {
			return err
		}
		_, writeErr := tx.Exec(ctx, `INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES ($1, $2, 'execute')`, otherDevID, wsAID)
		assertInsufficientPrivilege(writeErr, "viewer insert device_workspaces")
		if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_viewer_insert`); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("viewer RLS scope tx failed: %v", err)
	}

	// 2b. Non-admin member in ws-a: DENIED writing device_workspaces. The write policy's
	// USING clause hides the row from non-admins, so PostgreSQL reports either 0 affected
	// rows or 42501 — both mean "denied"; the row must stay untouched either way.
	err = db.WithScopeTx(ctx, appPool, db.Scope{UserID: &memberID, WorkspaceID: &wsAID}, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `SAVEPOINT sp_member_update`); err != nil {
			return err
		}
		tag, writeErr := tx.Exec(ctx, `UPDATE device_workspaces SET access_mode = 'read_only' WHERE device_id = $1 AND workspace_id = $2`, dev1ID, wsAID)
		if writeErr != nil {
			assertInsufficientPrivilege(writeErr, "non-admin member update device_workspaces")
			if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_member_update`); err != nil {
				return err
			}
		} else {
			if tag.RowsAffected() != 0 {
				t.Fatalf("non-admin member updated %d device_workspaces rows, want 0", tag.RowsAffected())
			}
			if _, err := tx.Exec(ctx, `RELEASE SAVEPOINT sp_member_update`); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("member RLS scope tx failed: %v", err)
	}
	// Confirm the denied UPDATE left the grant intact (verified with the bypassing sys pool).
	var memberAccessMode string
	if err := sysPool.QueryRow(ctx, `SELECT access_mode FROM device_workspaces WHERE device_id = $1 AND workspace_id = $2`, dev1ID, wsAID).Scan(&memberAccessMode); err != nil {
		t.Fatalf("verify device_workspaces row intact: %v", err)
	}
	if memberAccessMode != "execute" {
		t.Fatalf("non-admin member UPDATE mutated access_mode to %q, want execute", memberAccessMode)
	}

	// 2c. Cross-workspace device (dev1ID in ws-a only): scoped to ws-a sees only ws-a devices (never ws-b otherDevID), and cannot write device_workspaces.
	err = db.WithScopeTx(ctx, appPool, db.Scope{DeviceID: &dev1ID, WorkspaceID: &wsAID}, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT d.id FROM devices d INNER JOIN device_workspaces dw ON dw.device_id = d.id`)
		if err != nil {
			return err
		}
		defer rows.Close()
		var seen []uuid.UUID
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				return err
			}
			if id == otherDevID {
				t.Fatalf("ws-a device must not see ws-b device %s", otherDevID)
			}
			seen = append(seen, id)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(seen) != 2 {
			t.Fatalf("expected 2 ws-a devices, got %v", seen)
		}
		if _, err := tx.Exec(ctx, `SAVEPOINT sp_cross_insert`); err != nil {
			return err
		}
		_, writeErr := tx.Exec(ctx, `INSERT INTO device_workspaces (device_id, workspace_id, access_mode) VALUES ($1, $2, 'execute')`, otherDevID, wsBID)
		assertInsufficientPrivilege(writeErr, "cross-workspace device insert device_workspaces")
		if _, err := tx.Exec(ctx, `ROLLBACK TO SAVEPOINT sp_cross_insert`); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("device RLS scope tx failed: %v", err)
	}

	// 3. Handshake refresh + ReplayPeers + RevokeDevice authorization & conntrack flush.
	hsTime := time.Now().UTC().Truncate(time.Microsecond)
	wgMgr.mu.Lock()
	wgMgr.Handshakes[dev1Pub] = hsTime
	wgMgr.mu.Unlock()
	if err := ctrl.RefreshHandshakes(ctx); err != nil {
		t.Fatalf("RefreshHandshakes: %v", err)
	}
	var dbHS time.Time
	if err := sysPool.QueryRow(ctx, `SELECT wg_last_handshake_at FROM devices WHERE id = $1`, dev1ID).Scan(&dbHS); err != nil {
		t.Fatalf("query wg_last_handshake_at: %v", err)
	}
	if !dbHS.Equal(hsTime) {
		t.Fatalf("expected handshake %v, got %v", hsTime, dbHS)
	}

	if err := ctrl.ReplayPeers(ctx); err != nil {
		t.Fatalf("ReplayPeers: %v", err)
	}
	if _, ok := wgMgr.Peers[dev1Pub]; !ok {
		t.Fatal("expected dev1Pub to be replayed into WireGuardManager")
	}

	// A peer with no fresh handshake and no recent sighting must be marked offline rather than
	// staying "online" forever.
	if _, err := sysPool.Exec(ctx, `UPDATE devices SET wg_last_handshake_at = now() - interval '10 minutes', last_seen_at = now() - interval '10 minutes' WHERE id = $1`, dev1ID); err != nil {
		t.Fatalf("age dev1 handshake: %v", err)
	}
	wgMgr.mu.Lock()
	wgMgr.Handshakes[dev1Pub] = time.Time{}
	wgMgr.mu.Unlock()
	if err := ctrl.RefreshHandshakes(ctx); err != nil {
		t.Fatalf("RefreshHandshakes stale sweep: %v", err)
	}
	var staleStatus string
	if err := sysPool.QueryRow(ctx, `SELECT status FROM devices WHERE id = $1`, dev1ID).Scan(&staleStatus); err != nil {
		t.Fatalf("query stale status: %v", err)
	}
	if staleStatus != "offline" {
		t.Fatalf("expected stale peer offline, got %q", staleStatus)
	}

	// RevokeDevice fail-closed authorization checks.
	for _, tc := range []struct {
		name     string
		actorCtx context.Context
		deviceID uuid.UUID
		wantCode connect.Code
	}{
		{
			name:     "revoke unauthenticated rejected",
			actorCtx: ctx,
			deviceID: dev1ID,
			wantCode: connect.CodeUnauthenticated,
		},
		{
			name:     "revoke device-only caller rejected",
			actorCtx: deviceOnlyCtx,
			deviceID: dev1ID,
			wantCode: connect.CodePermissionDenied,
		},
		{
			name:     "revoke viewer in ws-a rejected",
			actorCtx: viewerCtx,
			deviceID: dev1ID,
			wantCode: connect.CodePermissionDenied,
		},
		{
			name:     "revoke non-admin member in ws-a rejected",
			actorCtx: memberCtx,
			deviceID: dev1ID,
			wantCode: connect.CodePermissionDenied,
		},
		{
			name:     "revoke cross-workspace device by ws-a admin rejected",
			actorCtx: wsAdminCtx,
			deviceID: otherDevID,
			wantCode: connect.CodePermissionDenied,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, callErr := ctrl.RevokeDevice(tc.actorCtx, connect.NewRequest(&enrollmentv1.RevokeDeviceRequest{
				DeviceId: tc.deviceID.String(),
			}))
			if connect.CodeOf(callErr) != tc.wantCode {
				t.Fatalf("%s: expected code %v, got %v (err=%v)", tc.name, tc.wantCode, connect.CodeOf(callErr), callErr)
			}
		})
	}

	// ws-a admin CAN revoke wsADevID (assigned to ws-a).
	wsARevResp, err := ctrl.RevokeDevice(wsAdminCtx, connect.NewRequest(&enrollmentv1.RevokeDeviceRequest{
		DeviceId: wsADevID.String(),
		Reason:   "decommissioned by workspace admin",
	}))
	if err != nil || !wsARevResp.Msg.GetRevoked() {
		t.Fatalf("ws-a admin RevokeDevice: resp=%v err=%v", wsARevResp, err)
	}

	// Device owner (memberID, without workspace admin) CAN revoke their own device (selfDevID).
	selfRevResp, err := ctrl.RevokeDevice(memberCtx, connect.NewRequest(&enrollmentv1.RevokeDeviceRequest{
		DeviceId: selfDevID.String(),
		Reason:   "owner self-revoked",
	}))
	if err != nil || !selfRevResp.Msg.GetRevoked() {
		t.Fatalf("device owner RevokeDevice: resp=%v err=%v", selfRevResp, err)
	}

	// System owner CAN revoke dev1ID and triggers peer removal + conntrack flush.
	revResp, err := ctrl.RevokeDevice(ownerCtx, connect.NewRequest(&enrollmentv1.RevokeDeviceRequest{
		DeviceId: dev1ID.String(),
		Reason:   "lost device",
	}))
	if err != nil {
		t.Fatalf("RevokeDevice: %v", err)
	}
	if !revResp.Msg.GetRevoked() {
		t.Fatal("expected Revoked=true")
	}
	if _, stillPresent := wgMgr.Peers[dev1Pub]; stillPresent {
		t.Fatal("expected revoked peer to be removed from WireGuardManager")
	}
	flushed := ctFlusher.Snapshot()
	if len(flushed) == 0 || flushed[len(flushed)-1] != dev1IP {
		t.Fatalf("expected conntrack flush for %s, got %v", dev1IP, flushed)
	}
	var status string
	var authVer int32
	if err := sysPool.QueryRow(ctx, `SELECT status, auth_token_version FROM devices WHERE id = $1`, dev1ID).Scan(&status, &authVer); err != nil {
		t.Fatalf("query revoked device: %v", err)
	}
	if status != "revoked" || authVer != 2 {
		t.Fatalf("expected status='revoked' auth_token_version=2, got status=%s auth_token_version=%d", status, authVer)
	}
	var releasedWGIP *netip.Prefix
	if err := sysPool.QueryRow(ctx, `SELECT wg_ip FROM devices WHERE id = $1`, dev1ID).Scan(&releasedWGIP); err != nil {
		t.Fatalf("query released wg_ip: %v", err)
	}
	if releasedWGIP != nil {
		t.Fatalf("revoked device must release wg_ip for IPAM reuse, got %s", releasedWGIP)
	}

	// Durable audit hooks: enrollment token creation and device revocation are
	// recorded with the caller as actor, and never persist token plaintext/hash.
	tokenID, err := uuid.Parse(tokResp.Msg.GetTokenId())
	if err != nil {
		t.Fatalf("parse enrollment token id: %v", err)
	}
	t.Cleanup(func() {
		cleanCtx, cleanCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanCancel()
		_, _ = sysPool.Exec(cleanCtx, `DELETE FROM audit_events WHERE source = 'device' AND resource_id IN ($1, $2)`, dev1ID, tokenID)
	})

	var createdCount, revokedCount int
	var auditText string
	if err := sysPool.QueryRow(ctx, `
		SELECT count(*) FILTER (WHERE event_type = 'device.enrollment_token_created')::int,
		       count(*) FILTER (WHERE event_type = 'device.revoked')::int,
		       COALESCE(string_agg(summary || '|' || COALESCE(payload::text, ''), E'\n'), '')
		FROM audit_events
		WHERE source = 'device' AND resource_id IN ($1, $2)`,
		dev1ID, tokenID).Scan(&createdCount, &revokedCount, &auditText); err != nil {
		t.Fatalf("query device audit rows: %v", err)
	}
	if createdCount == 0 {
		t.Fatalf("missing enrollment token audit rows:\n%s", auditText)
	}
	if revokedCount == 0 {
		t.Fatalf("missing device revoked audit rows:\n%s", auditText)
	}
	if strings.Contains(auditText, tokResp.Msg.GetPlaintextToken()) || strings.Contains(auditText, "token_hash") {
		t.Fatalf("device audit rows leaked enrollment token material:\n%s", auditText)
	}
	var wrongActor int
	if err := sysPool.QueryRow(ctx, `
		SELECT count(*)::int FROM audit_events
		WHERE source = 'device' AND resource_id IN ($1, $2)
		  AND (actor_type <> 'user' OR actor_user_id <> $3)`,
		dev1ID, tokenID, ownerID).Scan(&wrongActor); err != nil {
		t.Fatalf("check device audit actor: %v", err)
	}
	if wrongActor != 0 {
		t.Fatalf("%d device audit rows have the wrong actor", wrongActor)
	}
}

type testActorCtxKey struct{}

type testActor struct {
	userID   *uuid.UUID
	deviceID *uuid.UUID
}

func withTestActor(ctx context.Context, userID, deviceID *uuid.UUID) context.Context {
	return context.WithValue(ctx, testActorCtxKey{}, testActor{userID: userID, deviceID: deviceID})
}

func extractTestActor(ctx context.Context) (*uuid.UUID, *uuid.UUID) {
	a, ok := ctx.Value(testActorCtxKey{}).(testActor)
	if !ok {
		return nil, nil
	}
	return a.userID, a.deviceID
}

func TestControllerReplayAndRevokeWithoutDBHelpers(t *testing.T) {
	ctx := context.Background()
	someUser := uuid.New()
	someDevice := uuid.New()

	// Fail-closed when ActorExtractor is nil.
	ctrlNoAuth := NewController(nil, NewMemoryWireGuardManager(), &MemoryNFTablesApplier{}, &MemoryConntrackFlusher{}, &stubTokenIssuer{}, Config{})
	if err := ctrlNoAuth.ReplayPeers(ctx); !errors.Is(err, db.ErrNilPool) {
		t.Fatalf("expected ErrNilPool from ReplayPeers, got %v", err)
	}
	if _, err := ctrlNoAuth.CreateEnrollmentToken(ctx, connect.NewRequest(&enrollmentv1.CreateEnrollmentTokenRequest{
		AclRole: enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
	})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("expected CodeUnauthenticated from CreateEnrollmentToken with nil ActorExtractor, got %v", err)
	}
	if _, err := ctrlNoAuth.RevokeDevice(ctx, connect.NewRequest(&enrollmentv1.RevokeDeviceRequest{
		DeviceId: someDevice.String(),
	})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("expected CodeUnauthenticated from RevokeDevice with nil ActorExtractor, got %v", err)
	}

	// Fail-closed when ActorExtractor returns empty actor or device-only actor.
	ctrlWithAuth := NewController(nil, NewMemoryWireGuardManager(), &MemoryNFTablesApplier{}, &MemoryConntrackFlusher{}, &stubTokenIssuer{}, Config{
		ActorExtractor: extractTestActor,
	})
	if _, err := ctrlWithAuth.CreateEnrollmentToken(ctx, connect.NewRequest(&enrollmentv1.CreateEnrollmentTokenRequest{
		AclRole: enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
	})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("expected CodeUnauthenticated with empty actor, got %v", err)
	}
	if _, err := ctrlWithAuth.RevokeDevice(ctx, connect.NewRequest(&enrollmentv1.RevokeDeviceRequest{
		DeviceId: someDevice.String(),
	})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("expected CodeUnauthenticated with empty actor on RevokeDevice, got %v", err)
	}

	devCtx := withTestActor(ctx, nil, &someDevice)
	if _, err := ctrlWithAuth.CreateEnrollmentToken(devCtx, connect.NewRequest(&enrollmentv1.CreateEnrollmentTokenRequest{
		AclRole: enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("expected CodePermissionDenied for device-only caller on CreateEnrollmentToken, got %v", err)
	}
	if _, err := ctrlWithAuth.RevokeDevice(devCtx, connect.NewRequest(&enrollmentv1.RevokeDeviceRequest{
		DeviceId: someDevice.String(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("expected CodePermissionDenied for device-only caller on RevokeDevice, got %v", err)
	}

	// Authenticated human caller still validates invalid device_id before DB access.
	userCtx := withTestActor(ctx, &someUser, nil)
	if _, err := ctrlWithAuth.RevokeDevice(userCtx, connect.NewRequest(&enrollmentv1.RevokeDeviceRequest{
		DeviceId: "not-a-uuid",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected CodeInvalidArgument, got %v", err)
	}
}
