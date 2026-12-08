package hubclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
)

type fakeAuth struct {
	mu           sync.Mutex
	validAccess  string
	refreshCount int
	refreshErr   error
	loginErr     error
	loginCalls   int
}

func (f *fakeAuth) LoginLocal(_ context.Context, req *connect.Request[authv1.LoginLocalRequest]) (*connect.Response[authv1.LoginLocalResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loginCalls++
	if f.loginErr != nil {
		return nil, f.loginErr
	}
	f.validAccess = "access-expired"
	return connect.NewResponse(&authv1.LoginLocalResponse{
		AccessToken:  "access-1",
		RefreshToken: "refresh-1",
		ExpiresAt:    timestamppb.New(time.Now().Add(time.Hour)),
		User:         &authv1.User{Id: "u1", DisplayName: "Ada"},
	}), nil
}

func (f *fakeAuth) LoginOIDC(context.Context, *connect.Request[authv1.LoginOIDCRequest]) (*connect.Response[authv1.LoginOIDCResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("not used"))
}

func (f *fakeAuth) RefreshToken(_ context.Context, req *connect.Request[authv1.RefreshTokenRequest]) (*connect.Response[authv1.RefreshTokenResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refreshCount++
	if f.refreshErr != nil {
		return nil, f.refreshErr
	}
	if req.Msg.GetRefreshToken() != "refresh-1" {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("bad refresh"))
	}
	f.validAccess = "access-2"
	return connect.NewResponse(&authv1.RefreshTokenResponse{
		AccessToken:  "access-2",
		RefreshToken: "refresh-2",
		ExpiresAt:    timestamppb.New(time.Now().Add(time.Hour)),
		User:         &authv1.User{Id: "u1", DisplayName: "Ada"},
	}), nil
}

func (f *fakeAuth) Logout(context.Context, *connect.Request[authv1.LogoutRequest]) (*connect.Response[authv1.LogoutResponse], error) {
	return connect.NewResponse(&authv1.LogoutResponse{Revoked: true}), nil
}

func (f *fakeAuth) GetMe(context.Context, *connect.Request[authv1.GetMeRequest]) (*connect.Response[authv1.GetMeResponse], error) {
	return connect.NewResponse(&authv1.GetMeResponse{User: &authv1.User{Id: "u1"}}), nil
}

func (f *fakeAuth) CreateWorkspace(context.Context, *connect.Request[authv1.CreateWorkspaceRequest]) (*connect.Response[authv1.CreateWorkspaceResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("not used"))
}

func (f *fakeAuth) ListWorkspaces(_ context.Context, req *connect.Request[authv1.ListWorkspacesRequest]) (*connect.Response[authv1.ListWorkspacesResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	got := req.Header().Get("Authorization")
	if got != "Bearer "+f.validAccess {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("stale token"))
	}
	return connect.NewResponse(&authv1.ListWorkspacesResponse{
		Workspaces: []*authv1.Workspace{{Id: "ws-1", Name: "Workspace One"}},
	}), nil
}

func (f *fakeAuth) ManageWorkspaceMember(context.Context, *connect.Request[authv1.ManageWorkspaceMemberRequest]) (*connect.Response[authv1.ManageWorkspaceMemberResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("not used"))
}

func (f *fakeAuth) ManageDeviceWorkspace(context.Context, *connect.Request[authv1.ManageDeviceWorkspaceRequest]) (*connect.Response[authv1.ManageDeviceWorkspaceResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("not used"))
}

func newAuthServer(t *testing.T, svc *fakeAuth) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	path, handler := authv1connect.NewAuthServiceHandler(svc)
	mux.Handle(path, handler)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestLoginAndRefreshOnUnauthenticated(t *testing.T) {
	svc := &fakeAuth{}
	srv := newAuthServer(t, svc)
	store := &MemoryTokenStore{}
	c, err := New(Config{BaseURL: srv.URL, Store: store, DeviceID: "dev-1"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	tokens, err := c.LoginLocal(ctx, "ada@example.com", "secret")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if tokens.AccessToken != "access-1" || tokens.UserName != "Ada" {
		t.Fatalf("unexpected tokens: %+v", tokens)
	}
	stored, err := store.Load(ctx)
	if err != nil || stored.RefreshToken != "refresh-1" {
		t.Fatalf("store not updated: %+v %v", stored, err)
	}
	// The fake rejects access-1 from ListWorkspaces, forcing one refresh.
	ws, err := c.ListWorkspaces(ctx)
	if err != nil {
		t.Fatalf("list workspaces after refresh: %v", err)
	}
	if len(ws) != 1 || ws[0].ID != "ws-1" {
		t.Fatalf("unexpected workspaces: %+v", ws)
	}
	if svc.refreshCount != 1 {
		t.Fatalf("refresh count = %d, want 1", svc.refreshCount)
	}
	if got, _ := c.Tokens(); got.AccessToken != "access-2" {
		t.Fatalf("access token not rotated: %+v", got)
	}
}

func TestRefreshIsSingleFlight(t *testing.T) {
	svc := &fakeAuth{}
	srv := newAuthServer(t, svc)
	c, err := New(Config{BaseURL: srv.URL, Store: &MemoryTokenStore{}, DeviceID: "dev-1"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if _, err := c.LoginLocal(ctx, "ada@example.com", "secret"); err != nil {
		t.Fatal(err)
	}
	// Expire the access token so every goroutine wants a refresh.
	c.tokenMu.Lock()
	c.tokens.ExpiresAt = time.Now().Add(-time.Minute)
	c.tokenMu.Unlock()

	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, errs[i] = c.ListWorkspaces(ctx)
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if svc.refreshCount != 1 {
		t.Fatalf("refresh count = %d, want 1 (single flight)", svc.refreshCount)
	}
}

func TestLoginFailureLeavesLoggedOut(t *testing.T) {
	svc := &fakeAuth{loginErr: connect.NewError(connect.CodeUnauthenticated, errors.New("bad password"))}
	srv := newAuthServer(t, svc)
	c, err := New(Config{BaseURL: srv.URL, Store: &MemoryTokenStore{}, DeviceID: "dev-1"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.LoginLocal(context.Background(), "ada@example.com", "wrong")
	if err == nil {
		t.Fatal("expected error")
	}
	if !IsUnauthenticated(err) {
		t.Fatalf("code not unauthenticated: %v", err)
	}
	if c.Authenticated() {
		t.Fatal("client should not be authenticated")
	}
}
