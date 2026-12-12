package hubclient

import (
	"context"
	"errors"
	"fmt"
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

	loginDeviceID    string
	loginFingerprint string
	meDeviceID       string
	refreshDeviceIDs []string

	// listPages, when set, makes ListWorkspaces serve one page per slice and
	// return a numeric next_page_token (the next index) for pagination tests.
	listPages  [][]*authv1.Workspace
	listTokens []string
}

func (f *fakeAuth) LoginLocal(_ context.Context, req *connect.Request[authv1.LoginLocalRequest]) (*connect.Response[authv1.LoginLocalResponse], error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.loginCalls++
	f.loginDeviceID = req.Msg.GetDeviceId()
	f.loginFingerprint = req.Msg.GetDeviceFingerprint()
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
	f.refreshDeviceIDs = append(f.refreshDeviceIDs, req.Msg.GetDeviceId())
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
	f.mu.Lock()
	defer f.mu.Unlock()
	return connect.NewResponse(&authv1.GetMeResponse{
		User:            &authv1.User{Id: "u1"},
		CurrentDeviceId: f.meDeviceID,
	}), nil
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
	if f.listPages != nil {
		token := req.Msg.GetPageToken()
		f.listTokens = append(f.listTokens, token)
		idx := 0
		if token != "" {
			if _, err := fmt.Sscanf(token, "%d", &idx); err != nil {
				return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("bad page token %q", token))
			}
		}
		if idx < 0 || idx >= len(f.listPages) {
			return connect.NewResponse(&authv1.ListWorkspacesResponse{}), nil
		}
		next := ""
		if idx+1 < len(f.listPages) {
			next = fmt.Sprintf("%d", idx+1)
		}
		return connect.NewResponse(&authv1.ListWorkspacesResponse{
			Workspaces:    f.listPages[idx],
			NextPageToken: next,
		}), nil
	}
	return connect.NewResponse(&authv1.ListWorkspacesResponse{
		Workspaces: []*authv1.Workspace{{Id: "ws-1", Name: "Workspace One"}},
	}), nil
}

func (f *fakeAuth) UpdateWorkspace(context.Context, *connect.Request[authv1.UpdateWorkspaceRequest]) (*connect.Response[authv1.UpdateWorkspaceResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("not used"))
}

func (f *fakeAuth) ArchiveWorkspace(context.Context, *connect.Request[authv1.ArchiveWorkspaceRequest]) (*connect.Response[authv1.ArchiveWorkspaceResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("not used"))
}

func (f *fakeAuth) ManageWorkspaceMember(context.Context, *connect.Request[authv1.ManageWorkspaceMemberRequest]) (*connect.Response[authv1.ManageWorkspaceMemberResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("not used"))
}

func (f *fakeAuth) ManageDeviceWorkspace(context.Context, *connect.Request[authv1.ManageDeviceWorkspaceRequest]) (*connect.Response[authv1.ManageDeviceWorkspaceResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("not used"))
}

func (f *fakeAuth) BeginPasskeyRegistration(context.Context, *connect.Request[authv1.BeginPasskeyRegistrationRequest]) (*connect.Response[authv1.BeginPasskeyRegistrationResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("not used"))
}

func (f *fakeAuth) FinishPasskeyRegistration(context.Context, *connect.Request[authv1.FinishPasskeyRegistrationRequest]) (*connect.Response[authv1.FinishPasskeyRegistrationResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("not used"))
}

func (f *fakeAuth) BeginPasskeyLogin(context.Context, *connect.Request[authv1.BeginPasskeyLoginRequest]) (*connect.Response[authv1.BeginPasskeyLoginResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("not used"))
}

func (f *fakeAuth) FinishPasskeyLogin(context.Context, *connect.Request[authv1.FinishPasskeyLoginRequest]) (*connect.Response[authv1.FinishPasskeyLoginResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("not used"))
}

func (f *fakeAuth) ListPasskeys(context.Context, *connect.Request[authv1.ListPasskeysRequest]) (*connect.Response[authv1.ListPasskeysResponse], error) {
	return nil, connect.NewError(connect.CodeUnimplemented, errors.New("not used"))
}

func (f *fakeAuth) DeletePasskey(context.Context, *connect.Request[authv1.DeletePasskeyRequest]) (*connect.Response[authv1.DeletePasskeyResponse], error) {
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

func TestLoginSendsFingerprintAndStoresHubDeviceID(t *testing.T) {
	const (
		fingerprint = "desktop-abc123"
		hubDeviceID = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
	)
	svc := &fakeAuth{meDeviceID: hubDeviceID}
	srv := newAuthServer(t, svc)
	store := &MemoryTokenStore{}
	c, err := New(Config{BaseURL: srv.URL, Store: store, DeviceID: fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	tokens, err := c.LoginLocal(ctx, "ada@example.com", "secret")
	if err != nil {
		t.Fatalf("login: %v", err)
	}
	if svc.loginDeviceID != "" {
		t.Fatalf("login device_id = %q, want empty (Hub assigns the UUID)", svc.loginDeviceID)
	}
	if svc.loginFingerprint != fingerprint {
		t.Fatalf("login fingerprint = %q, want %q", svc.loginFingerprint, fingerprint)
	}
	if tokens.DeviceID != hubDeviceID {
		t.Fatalf("tokens.DeviceID = %q, want %q", tokens.DeviceID, hubDeviceID)
	}
	if got := c.DeviceID(); got != hubDeviceID {
		t.Fatalf("DeviceID() = %q, want %q", got, hubDeviceID)
	}
	if got := c.Fingerprint(); got != fingerprint {
		t.Fatalf("Fingerprint() = %q, want %q", got, fingerprint)
	}
	if stored, err := store.Load(ctx); err != nil || stored.DeviceID != hubDeviceID {
		t.Fatalf("stored tokens lack Hub device id: %+v %v", stored, err)
	}

	// The refresh must send the Hub-assigned UUID, not the local fingerprint.
	c.tokenMu.Lock()
	c.tokens.ExpiresAt = time.Now().Add(-time.Minute)
	c.tokenMu.Unlock()
	if _, err := c.ListWorkspaces(ctx); err != nil {
		t.Fatalf("list workspaces after refresh: %v", err)
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if len(svc.refreshDeviceIDs) != 1 || svc.refreshDeviceIDs[0] != hubDeviceID {
		t.Fatalf("refresh device ids = %v, want [%s]", svc.refreshDeviceIDs, hubDeviceID)
	}
	if got, _ := c.Tokens(); got.DeviceID != hubDeviceID {
		t.Fatalf("refresh dropped the Hub device id: %+v", got)
	}
}

// TestRefreshOmitsUnknownDeviceIDForLegacyTokens covers tokens stored before
// DeviceID was persisted: refresh must send an empty device_id instead of the
// local fingerprint, so old Hubs and the legacy non-UUID path keep working.
func TestRefreshOmitsUnknownDeviceIDForLegacyTokens(t *testing.T) {
	svc := &fakeAuth{}
	srv := newAuthServer(t, svc)
	store := &MemoryTokenStore{}
	ctx := context.Background()
	if err := store.Save(ctx, Tokens{
		AccessToken:  "access-expired",
		RefreshToken: "refresh-1",
		ExpiresAt:    time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	c, err := New(Config{BaseURL: srv.URL, Store: store, DeviceID: "desktop-abc123"})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.RefreshNow(ctx); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if len(svc.refreshDeviceIDs) != 1 || svc.refreshDeviceIDs[0] != "" {
		t.Fatalf("refresh device ids = %v, want [\"\"]", svc.refreshDeviceIDs)
	}
}

func TestListWorkspacesPaginatesAllPages(t *testing.T) {
	// Three pages of two workspaces: the client must request every page and
	// return all six instead of only the first page.
	pages := [][]*authv1.Workspace{
		{{Id: "ws-1", Name: "One"}, {Id: "ws-2", Name: "Two"}},
		{{Id: "ws-3", Name: "Three"}, {Id: "ws-4", Name: "Four"}},
		{{Id: "ws-5", Name: "Five"}, {Id: "ws-6", Name: "Six"}},
	}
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
	svc.mu.Lock()
	svc.listPages = pages
	svc.mu.Unlock()

	got, err := c.ListWorkspaces(ctx)
	if err != nil {
		t.Fatalf("list workspaces: %v", err)
	}
	if len(got) != 6 {
		t.Fatalf("got %d workspaces, want 6 across all pages: %+v", len(got), got)
	}
	for i, ws := range got {
		want := fmt.Sprintf("ws-%d", i+1)
		if ws.ID != want {
			t.Fatalf("workspace[%d].ID = %q, want %q", i, ws.ID, want)
		}
	}
	svc.mu.Lock()
	tokens := append([]string(nil), svc.listTokens...)
	svc.mu.Unlock()
	if len(tokens) != 3 {
		t.Fatalf("page requests = %d, want 3 (one per page)", len(tokens))
	}
	if tokens[0] != "" || tokens[1] != "1" || tokens[2] != "2" {
		t.Fatalf("page tokens = %v, want [\"\" \"1\" \"2\"]", tokens)
	}
}
