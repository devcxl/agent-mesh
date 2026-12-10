package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"connectrpc.com/connect"

	enrollmentv1 "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1"
	"github.com/devcxl/agent-mesh/gen/proto/enrollment/v1/enrollmentv1connect"
)

type fakeJoinService struct {
	enrollmentv1connect.UnimplementedEnrollmentServiceHandler
	req *enrollmentv1.JoinMeshRequest
}

func (f *fakeJoinService) JoinMesh(_ context.Context, req *connect.Request[enrollmentv1.JoinMeshRequest]) (*connect.Response[enrollmentv1.JoinMeshResponse], error) {
	f.req = req.Msg
	return connect.NewResponse(&enrollmentv1.JoinMeshResponse{
		DeviceId:     "11111111-1111-1111-1111-111111111111",
		AssignedIp:   "10.66.0.42",
		MeshCidr:     "10.66.0.0/16",
		HubEndpoint:  "hub.example.com:51820",
		AclRole:      enrollmentv1.AclRole_ACL_ROLE_WORKER_NODE,
		SessionToken: "session-secret-token",
		HubPublicKey: "hub-public-key",
	}), nil
}

func joinTestServer(t *testing.T, svc *fakeJoinService) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	path, handler := enrollmentv1connect.NewEnrollmentServiceHandler(svc)
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func runJoin(t *testing.T, srv *httptest.Server, cfgPath string, extra ...string) (string, error) {
	t.Helper()
	args := append([]string{
		"--hub", srv.URL,
		"--config", cfgPath,
		"--enroll-token", "one-time",
		"--wg-public-key", "node-public-key",
	}, extra...)
	var stdout, stderr bytes.Buffer
	err := runNodeJoin(context.Background(), args, &stdout, &stderr)
	return stdout.String(), err
}

func TestNodeJoinTokenOutWrites0600AndPersistsDeviceID(t *testing.T) {
	svc := &fakeJoinService{}
	srv := joinTestServer(t, svc)
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "cli.json")
	tokenPath := filepath.Join(dir, "join.json")

	out, err := runJoin(t, srv, cfgPath, "--token-out", tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out, "session-secret-token") || strings.Contains(out, "hub-public-key") {
		t.Fatalf("--token-out must not print secrets: %q", out)
	}
	info, err := os.Stat(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o600 {
		t.Fatalf("token-out mode = %o, want 0600", mode)
	}
	raw, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	var creds joinCredentials
	if err := json.Unmarshal(raw, &creds); err != nil {
		t.Fatal(err)
	}
	if creds.DeviceID != "11111111-1111-1111-1111-111111111111" ||
		creds.SessionToken != "session-secret-token" ||
		creds.HubPublicKey != "hub-public-key" {
		t.Fatalf("credentials = %+v", creds)
	}

	cfg, _, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DeviceID != creds.DeviceID {
		t.Fatalf("persisted device id = %q, want %q", cfg.DeviceID, creds.DeviceID)
	}
	if cfg.HubURL != srv.URL {
		t.Fatalf("persisted hub url = %q, want %q", cfg.HubURL, srv.URL)
	}
	cfgInfo, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if mode := cfgInfo.Mode().Perm(); mode != 0o600 {
		t.Fatalf("cli.json mode = %o, want 0600", mode)
	}
}

func TestNodeJoinPrintsSessionTokenWhenNoTokenOut(t *testing.T) {
	svc := &fakeJoinService{}
	srv := joinTestServer(t, svc)
	cfgPath := filepath.Join(t.TempDir(), "cli.json")
	out, err := runJoin(t, srv, cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "session-secret-token") || !strings.Contains(out, "hub-public-key") {
		t.Fatalf("join output must include the one-time credentials: %q", out)
	}
	if svc.req.GetToken() != "one-time" || svc.req.GetWgPublicKey() != "node-public-key" {
		t.Fatalf("request = %+v", svc.req)
	}
}
