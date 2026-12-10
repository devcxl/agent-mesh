package wgclient

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	enrollmentv1 "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1"
	"github.com/devcxl/agent-mesh/gen/proto/enrollment/v1/enrollmentv1connect"
)

type fakeEnrollmentHandler struct {
	enrollmentv1connect.UnimplementedEnrollmentServiceHandler
	hubPubKey   string
	hubEndpoint string
	lastReq     *enrollmentv1.JoinMeshRequest
}

func (f *fakeEnrollmentHandler) JoinMesh(
	_ context.Context,
	req *connect.Request[enrollmentv1.JoinMeshRequest],
) (*connect.Response[enrollmentv1.JoinMeshResponse], error) {
	f.lastReq = req.Msg
	return connect.NewResponse(&enrollmentv1.JoinMeshResponse{
		DeviceId:     "11111111-1111-4111-8111-111111111111",
		AssignedIp:   "10.66.0.2",
		MeshCidr:     "10.66.0.0/16",
		HubPublicKey: f.hubPubKey,
		HubEndpoint:  f.hubEndpoint,
		SessionToken: "device-jwt-token",
		AclRole:      enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
		WorkspaceIds: []string{"22222222-2222-4222-8222-222222222222"},
	}), nil
}

func TestKeyPairGenerationAndValidation(t *testing.T) {
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	derived, err := PublicKeyFromPrivate(kp.PrivateKey)
	if err != nil {
		t.Fatalf("PublicKeyFromPrivate: %v", err)
	}
	if derived != kp.PublicKey {
		t.Fatalf("derived pubkey %q != generated %q", derived, kp.PublicKey)
	}

	rawPub, err := base64.StdEncoding.DecodeString(kp.PublicKey)
	if err != nil || len(rawPub) != 32 {
		t.Fatalf("expected 32-byte base64 public key, got len=%d err=%v", len(rawPub), err)
	}

	zeros := base64.StdEncoding.EncodeToString(make([]byte, 32))
	if _, err := PublicKeyFromPrivate(zeros); err == nil {
		t.Fatal("expected zero private key to be rejected")
	}
}

func TestUAPIAndINIConfigKeepalive25(t *testing.T) {
	nodeKP, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("node keypair: %v", err)
	}
	hubKP, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("hub keypair: %v", err)
	}

	iface := InterfaceConfig{
		PrivateKey: nodeKP.PrivateKey,
		Address:    netip.MustParsePrefix("10.66.0.2/16"),
	}
	peer := PeerConfig{
		PublicKey: hubKP.PublicKey,
		Endpoint:  netip.MustParseAddrPort("203.0.113.10:443"),
	}

	uapi, err := FormatUAPIConfig(iface, peer)
	if err != nil {
		t.Fatalf("FormatUAPIConfig: %v", err)
	}
	privBytes, _ := base64.StdEncoding.DecodeString(nodeKP.PrivateKey)
	pubBytes, _ := base64.StdEncoding.DecodeString(hubKP.PublicKey)
	for _, want := range []string{
		"set=1",
		"private_key=" + hex.EncodeToString(privBytes),
		"public_key=" + hex.EncodeToString(pubBytes),
		"endpoint=203.0.113.10:443",
		"persistent_keepalive_interval=25",
		"allowed_ip=10.66.0.0/16",
	} {
		if !strings.Contains(uapi, want) {
			t.Fatalf("UAPI config missing %q:\n%s", want, uapi)
		}
	}

	ini, err := FormatINIConfig(iface, peer)
	if err != nil {
		t.Fatalf("FormatINIConfig: %v", err)
	}
	for _, want := range []string{
		"PrivateKey = " + nodeKP.PrivateKey,
		"Address = 10.66.0.2/16",
		"MTU = 1280",
		"PublicKey = " + hubKP.PublicKey,
		"Endpoint = 203.0.113.10:443",
		"AllowedIPs = 10.66.0.0/16",
		"PersistentKeepalive = 25",
	} {
		if !strings.Contains(ini, want) {
			t.Fatalf("INI config missing %q:\n%s", want, ini)
		}
	}
}

func TestDNSReResolverDefaults30sAndNotifiesOnChange(t *testing.T) {
	if DefaultDNSRefreshInterval != 30*time.Second {
		t.Fatalf("expected DefaultDNSRefreshInterval=30s, got %v", DefaultDNSRefreshInterval)
	}

	rDefault, err := NewEndpointResolver("hub.example.invalid:443", 0, nil)
	if err != nil {
		t.Fatalf("NewEndpointResolver default: %v", err)
	}
	if rDefault.Interval() != 30*time.Second {
		t.Fatalf("expected 30s default interval, got %v", rDefault.Interval())
	}

	var phase atomic.Int32
	phase.Store(1)
	lookup := func(_ context.Context, _ string) ([]netip.Addr, error) {
		if phase.Load() == 1 {
			return []netip.Addr{netip.MustParseAddr("198.51.100.10")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("198.51.100.20")}, nil
	}

	r, err := NewEndpointResolver("hub.example.invalid:443", 15*time.Millisecond, lookup)
	if err != nil {
		t.Fatalf("NewEndpointResolver: %v", err)
	}
	initial, changed, err := r.ResolveOnce(context.Background())
	if err != nil || changed || initial != netip.MustParseAddrPort("198.51.100.10:443") {
		t.Fatalf("unexpected initial resolve: addr=%v changed=%v err=%v", initial, changed, err)
	}

	changedCh := make(chan netip.AddrPort, 4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	r.Start(ctx, func(_, next netip.AddrPort) {
		changedCh <- next
	}, nil)
	defer r.Stop()

	phase.Store(2)

	select {
	case next := <-changedCh:
		if next != netip.MustParseAddrPort("198.51.100.20:443") {
			t.Fatalf("expected updated endpoint 198.51.100.20:443, got %s", next)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for DNS re-resolver change callback")
	}
}

func TestClientDualModeTUNAndNetstack(t *testing.T) {
	hubKP, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("hub keypair: %v", err)
	}

	handler := &fakeEnrollmentHandler{
		hubPubKey:   hubKP.PublicKey,
		hubEndpoint: "hub.mesh.invalid:443",
	}
	path, h := enrollmentv1connect.NewEnrollmentServiceHandler(handler)
	mux := http.NewServeMux()
	mux.Handle(path, h)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	enrollClient := enrollmentv1connect.NewEnrollmentServiceClient(srv.Client(), srv.URL)

	// 1. ModeTUN with MemoryTUNDevice + DNS rotation propagating endpoint update.
	var dnsPhase atomic.Int32
	dnsPhase.Store(1)
	lookup := func(_ context.Context, _ string) ([]netip.Addr, error) {
		if dnsPhase.Load() == 1 {
			return []netip.Addr{netip.MustParseAddr("203.0.113.1")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("203.0.113.2")}, nil
	}

	memTransport := &MemoryTransportApplier{}
	var createdTUN *MemoryTUNDevice

	tunClient := NewClient(Config{
		Mode:               ModeTUN,
		InterfaceName:      "wg0",
		DNSRefreshInterval: 15 * time.Millisecond,
		LookupIP:           lookup,
		Transport:          memTransport,
		AllowTestTransport: true,
		TUNFactory: func(cfg TUNConfig) (TUNDevice, error) {
			createdTUN = NewMemoryTUNDevice(cfg)
			return createdTUN, nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	joinResp, err := tunClient.EnrollAndStart(ctx, enrollClient, &enrollmentv1.JoinMeshRequest{
		Token:             "mesh_enroll_test",
		DeviceFingerprint: "node-fp-1",
		Name:              "dev-tun",
		DeviceType:        enrollmentv1.DeviceType_DEVICE_TYPE_SERVER_NODE,
	})
	if err != nil {
		t.Fatalf("EnrollAndStart TUN: %v", err)
	}
	if joinResp.GetAssignedIp() != "10.66.0.2" {
		t.Fatalf("expected 10.66.0.2, got %s", joinResp.GetAssignedIp())
	}
	if handler.lastReq.GetWgPublicKey() == "" {
		t.Fatal("expected client to generate and send wg_public_key")
	}
	if createdTUN == nil || createdTUN.MTU() != 1280 || createdTUN.Address() != netip.MustParsePrefix("10.66.0.2/16") {
		t.Fatalf("unexpected TUN configuration: %+v", createdTUN)
	}
	if !strings.Contains(tunClient.CurrentUAPIConfig(), "persistent_keepalive_interval=25") {
		t.Fatalf("expected keepalive=25 in UAPI config:\n%s", tunClient.CurrentUAPIConfig())
	}

	// Verify MemoryTUNDevice packet queue round-trip.
	if err := createdTUN.EnqueueInbound([]byte("hello-tun")); err != nil {
		t.Fatalf("EnqueueInbound: %v", err)
	}
	buf := make([]byte, 32)
	n, err := createdTUN.ReadPacket(buf)
	if err != nil || string(buf[:n]) != "hello-tun" {
		t.Fatalf("ReadPacket got %q err=%v", string(buf[:n]), err)
	}

	// Trigger DNS IP change and ensure TransportApplier receives UpdateEndpoint.
	dnsPhase.Store(2)
	deadline := time.Now().Add(2 * time.Second)
	for {
		updates := memTransport.SnapshotUpdates()
		if len(updates) > 0 && updates[len(updates)-1] == netip.MustParseAddrPort("203.0.113.2:443") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for TransportApplier endpoint update, got %+v", updates)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := tunClient.Close(); err != nil {
		t.Fatalf("tunClient.Close: %v", err)
	}

	// 2. ModeNetstack with MemoryNetstack serving HTTP on 10.66.0.1:7443.
	var memNS *MemoryNetstack
	nsTransport := &MemoryTransportApplier{}
	nsClient := NewClient(Config{
		Mode:               ModeNetstack,
		DNSRefreshInterval: time.Hour,
		LookupIP:           lookup,
		Transport:          nsTransport,
		AllowTestTransport: true,
		NetstackFactory: func(localIP netip.Addr) (Netstack, error) {
			memNS = NewMemoryNetstack(localIP)
			return memNS, nil
		},
	})

	if _, err := nsClient.EnrollAndStart(ctx, enrollClient, &enrollmentv1.JoinMeshRequest{
		Token:             "mesh_enroll_ns",
		DeviceFingerprint: "node-fp-2",
		Name:              "dev-netstack",
		DeviceType:        enrollmentv1.DeviceType_DEVICE_TYPE_DESKTOP,
	}); err != nil {
		t.Fatalf("EnrollAndStart Netstack: %v", err)
	}
	defer func() { _ = nsClient.Close() }()

	ln, err := memNS.ListenTCP(netip.MustParseAddrPort("10.66.0.1:7443"))
	if err != nil {
		t.Fatalf("MemoryNetstack.ListenTCP: %v", err)
	}
	defer ln.Close()

	httpSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("mesh-ok"))
		}),
	}
	go func() { _ = httpSrv.Serve(ln) }()
	defer httpSrv.Close()

	httpClient, err := nsClient.HTTPClient(5 * time.Second)
	if err != nil {
		t.Fatalf("nsClient.HTTPClient: %v", err)
	}
	resp, err := httpClient.Get("http://10.66.0.1:7443/health")
	if err != nil {
		t.Fatalf("httpClient.Get over netstack: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "mesh-ok" {
		t.Fatalf("expected 'mesh-ok', got %q", string(body))
	}
}

func testJoinResponse(t *testing.T) (*KeyPair, *enrollmentv1.JoinMeshResponse) {
	t.Helper()
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	hubKP, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	return &kp, &enrollmentv1.JoinMeshResponse{
		AssignedIp:   "10.66.0.2",
		MeshCidr:     "10.66.0.0/16",
		HubPublicKey: hubKP.PublicKey,
		HubEndpoint:  "hub.mesh.invalid:443",
	}
}

func TestStartWithEnrollmentRejectsMemoryTransport(t *testing.T) {
	kp, resp := testJoinResponse(t)
	client := NewClient(Config{
		Mode: ModeNetstack,
		LookupIP: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("203.0.113.1")}, nil
		},
		Transport: &MemoryTransportApplier{},
		NetstackFactory: func(ip netip.Addr) (Netstack, error) {
			return NewMemoryNetstack(ip), nil
		},
	})
	err := client.StartWithEnrollment(context.Background(), *kp, resp)
	if err == nil || !strings.Contains(err.Error(), "does not establish a WireGuard tunnel") {
		t.Fatalf("expected fail-closed memory transport error, got %v", err)
	}
}

func TestStartWithEnrollmentResolverSurvivesCallerCancel(t *testing.T) {
	kp, resp := testJoinResponse(t)
	var phase atomic.Int32
	phase.Store(1)
	lookup := func(context.Context, string) ([]netip.Addr, error) {
		if phase.Load() == 1 {
			return []netip.Addr{netip.MustParseAddr("203.0.113.1")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("203.0.113.2")}, nil
	}
	transport := &MemoryTransportApplier{}
	client := NewClient(Config{
		Mode:               ModeNetstack,
		DNSRefreshInterval: 15 * time.Millisecond,
		LookupIP:           lookup,
		Transport:          transport,
		AllowTestTransport: true,
		NetstackFactory: func(ip netip.Addr) (Netstack, error) {
			return NewMemoryNetstack(ip), nil
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	if err := client.StartWithEnrollment(ctx, *kp, resp); err != nil {
		t.Fatalf("StartWithEnrollment: %v", err)
	}
	cancel() // simulate the caller's deferred startup-context cancel
	defer func() { _ = client.Close() }()

	phase.Store(2)
	deadline := time.Now().Add(3 * time.Second)
	for {
		updates := transport.SnapshotUpdates()
		if len(updates) > 0 && updates[len(updates)-1] == netip.MustParseAddrPort("203.0.113.2:443") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("resolver stopped after caller cancel; endpoint updates: %+v", updates)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
