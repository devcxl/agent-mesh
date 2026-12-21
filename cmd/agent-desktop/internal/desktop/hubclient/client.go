package hubclient

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	a2av1connect "github.com/devcxl/agent-mesh/gen/proto/a2a/v1/a2av1connect"
	adminv1connect "github.com/devcxl/agent-mesh/gen/proto/admin/v1/adminv1connect"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
	enrollmentv1connect "github.com/devcxl/agent-mesh/gen/proto/enrollment/v1/enrollmentv1connect"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	notificationv1connect "github.com/devcxl/agent-mesh/gen/proto/notification/v1/notificationv1connect"
	"github.com/devcxl/agent-mesh/gen/proto/tagging/v1/taggingv1connect"
	"github.com/devcxl/agent-mesh/gen/proto/task/v1/taskv1connect"
	toolv1connect "github.com/devcxl/agent-mesh/gen/proto/tool/v1/toolv1connect"
)

// ErrPermissionDenied marks a write the workspace policy rejected. The Hub
// answers PermissionDenied when RLS or role checks forbid the operation.
var ErrPermissionDenied = errors.New("hubclient: permission denied")

// IsPermissionDenied reports whether err is (or wraps) a Connect
// PermissionDenied response.
func IsPermissionDenied(err error) bool {
	return errors.Is(err, ErrPermissionDenied) || connect.CodeOf(err) == connect.CodePermissionDenied
}

// IsOfflineError reports whether err looks like a network failure rather than a
// Hub decision: the node is unreachable, the request timed out, or the stream
// is gone. Callers use it to keep the UI in its last-known read-only state.
func IsOfflineError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeCanceled:
		return true
	default:
		return false
	}
}

// wrapAuthError tags a Connect PermissionDenied error with ErrPermissionDenied
// so the application layer can render a policy error without string matching.
func wrapAuthError(err error) error {
	if err != nil && connect.CodeOf(err) == connect.CodePermissionDenied {
		return fmt.Errorf("%w: %v", ErrPermissionDenied, err)
	}
	return err
}

// Config configures the Hub client.
type Config struct {
	// BaseURL is the Hub control-plane origin, e.g. https://hub.example.com.
	BaseURL string
	// HTTPClient is optional; a client with a 30s timeout is created otherwise.
	HTTPClient *http.Client
	// Store persists tokens across launches.
	Store TokenStore
	// DeviceID is this desktop install's stable local fingerprint, e.g.
	// "desktop-<hex>". It is not a UUID: the Hub maps it to a device row by
	// fingerprint. The Hub-assigned device UUID is kept in Tokens.DeviceID.
	DeviceID string
	// Now is a clock seam for tests.
	Now func() time.Time
	// RefreshSkew refreshes tokens this long before expiry. Default 60s.
	RefreshSkew time.Duration
	// OnTokensChanged is called after login, refresh and logout.
	OnTokensChanged func(Tokens)
}

// Client is the authenticated Hub client.
type Client struct {
	baseURL     string
	fingerprint string
	now         func() time.Time
	skew        time.Duration
	store       TokenStore
	http        *http.Client
	// stream is a copy of http without a total Timeout. http.Client.Timeout
	// covers the whole Response.Body read, so using it for SSE would kill every
	// long-lived stream; Transport dial/TLS/response-header timeouts still apply.
	sseHTTP *http.Client
	// objects transfers presigned upload/download bytes. It is deliberately a
	// separate client with no Hub auth wiring, so a foreign storage host never
	// sees a bearer token.
	objects *http.Client

	auth         authv1connect.AuthServiceClient
	admin        adminv1connect.AdminServiceClient
	a2a          a2av1connect.DelegationServiceClient
	enrollment   enrollmentv1connect.EnrollmentServiceClient
	task         taskv1connect.TaskBoardServiceClient
	graph        taskv1connect.TaskGraphServiceClient
	tagging      taggingv1connect.TaggingServiceClient
	hub          hubv1connect.HubControlServiceClient
	approvals    hubv1connect.ApprovalServiceClient
	checkpoint   hubv1connect.CheckpointServiceClient
	storage      hubv1connect.StorageServiceClient
	vault        hubv1connect.VaultServiceClient
	notification notificationv1connect.NotificationServiceClient
	tools        toolv1connect.BuiltinToolServiceClient

	onTokensChanged func(Tokens)

	tokenMu   sync.Mutex
	tokens    Tokens
	hasTokens bool
	refreshCh chan struct{}
}

// New validates cfg and builds the Connect clients. It does not contact the
// network.
func New(cfg Config) (*Client, error) {
	raw := strings.TrimSpace(cfg.BaseURL)
	if raw == "" {
		return nil, errors.New("hubclient: base URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("hubclient: invalid base URL %q", raw)
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	skew := cfg.RefreshSkew
	if skew <= 0 {
		skew = 60 * time.Second
	}
	store := cfg.Store
	if store == nil {
		store = &MemoryTokenStore{}
	}
	base := strings.TrimRight(raw, "/")
	streamHC := *hc
	streamHC.Timeout = 0
	c := &Client{
		baseURL:         base,
		fingerprint:     cfg.DeviceID,
		now:             now,
		skew:            skew,
		store:           store,
		http:            hc,
		sseHTTP:         &streamHC,
		objects:         &http.Client{Timeout: 2 * time.Minute},
		onTokensChanged: cfg.OnTokensChanged,
	}
	c.auth = authv1connect.NewAuthServiceClient(hc, base)
	c.admin = adminv1connect.NewAdminServiceClient(hc, base)
	c.a2a = a2av1connect.NewDelegationServiceClient(hc, base)
	c.enrollment = enrollmentv1connect.NewEnrollmentServiceClient(hc, base)
	c.task = taskv1connect.NewTaskBoardServiceClient(hc, base)
	c.graph = taskv1connect.NewTaskGraphServiceClient(hc, base)
	c.tagging = taggingv1connect.NewTaggingServiceClient(hc, base)
	c.hub = hubv1connect.NewHubControlServiceClient(hc, base)
	c.approvals = hubv1connect.NewApprovalServiceClient(hc, base)
	c.checkpoint = hubv1connect.NewCheckpointServiceClient(hc, base)
	c.storage = hubv1connect.NewStorageServiceClient(hc, base)
	c.vault = hubv1connect.NewVaultServiceClient(hc, base)
	c.notification = notificationv1connect.NewNotificationServiceClient(hc, base)
	c.tools = toolv1connect.NewBuiltinToolServiceClient(hc, base)
	return c, nil
}

// BaseURL is the configured Hub origin.
func (c *Client) BaseURL() string { return c.baseURL }

// DeviceID is the Hub-assigned device UUID for this install, or "" when the
// Hub has not told us yet (see Fingerprint for the stable local install id).
func (c *Client) DeviceID() string {
	t, ok := c.Tokens()
	if !ok {
		return ""
	}
	return t.DeviceID
}

// Fingerprint is the stable local install id sent to the Hub on login.
func (c *Client) Fingerprint() string { return c.fingerprint }

// AuthService exposes the generated auth client for future lanes.
func (c *Client) AuthService() authv1connect.AuthServiceClient { return c.auth }

// AdminService exposes the generated admin read client.
func (c *Client) AdminService() adminv1connect.AdminServiceClient { return c.admin }

// DelegationService exposes the read-only A2A monitor client.
func (c *Client) DelegationService() a2av1connect.DelegationServiceClient { return c.a2a }

// EnrollmentService exposes the generated enrollment client.
func (c *Client) EnrollmentService() enrollmentv1connect.EnrollmentServiceClient {
	return c.enrollment
}

// TaskBoardService exposes the generated board client for future lanes.
func (c *Client) TaskBoardService() taskv1connect.TaskBoardServiceClient { return c.task }

// TaskGraphService exposes the dependency/subtask/review RPCs.
func (c *Client) TaskGraphService() taskv1connect.TaskGraphServiceClient { return c.graph }

// TaggingService exposes the tag suggestion and vocabulary RPCs.
func (c *Client) TaggingService() taggingv1connect.TaggingServiceClient { return c.tagging }

// HubControlService exposes the generated hub client for future lanes.
func (c *Client) HubControlService() hubv1connect.HubControlServiceClient { return c.hub }

// ApprovalService exposes the generated approval client for future lanes.
func (c *Client) ApprovalService() hubv1connect.ApprovalServiceClient { return c.approvals }

// CheckpointService exposes the generated checkpoint client for future lanes.
func (c *Client) CheckpointService() hubv1connect.CheckpointServiceClient { return c.checkpoint }

// HTTPClient is the underlying HTTP client, shared by the SSE streams.
func (c *Client) HTTPClient() *http.Client { return c.http }

// Load restores tokens from the store. A missing token is not an error: the
// client stays unauthenticated.
func (c *Client) Load(ctx context.Context) error {
	t, err := c.store.Load(ctx)
	if err != nil {
		if errors.Is(err, ErrNoTokens) {
			return nil
		}
		return err
	}
	c.tokenMu.Lock()
	c.tokens, c.hasTokens = t, true
	c.tokenMu.Unlock()
	return nil
}

// Tokens returns a copy of the current tokens and whether they exist.
func (c *Client) Tokens() (Tokens, bool) {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	return c.tokens, c.hasTokens
}

// Authenticated reports whether an access token is held.
func (c *Client) Authenticated() bool {
	_, ok := c.Tokens()
	return ok
}

// SaveTokens persists t and updates the in-memory state.
func (c *Client) SaveTokens(ctx context.Context, t Tokens) error {
	if err := c.store.Save(ctx, t); err != nil {
		return err
	}
	c.tokenMu.Lock()
	c.tokens, c.hasTokens = t, true
	c.tokenMu.Unlock()
	if c.onTokensChanged != nil {
		c.onTokensChanged(t)
	}
	return nil
}

// ClearTokens removes the persisted and in-memory tokens.
func (c *Client) ClearTokens(ctx context.Context) {
	_ = c.store.Clear(ctx)
	c.tokenMu.Lock()
	c.tokens, c.hasTokens = Tokens{}, false
	c.tokenMu.Unlock()
	if c.onTokensChanged != nil {
		c.onTokensChanged(Tokens{})
	}
}

func (c *Client) bearer() string {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	return c.tokens.AccessToken
}

func isUnauthenticated(err error) bool {
	return connect.CodeOf(err) == connect.CodeUnauthenticated
}

// withAuth sets the bearer header for a Connect request.
func (c *Client) withAuth[T any](req *connect.Request[T]) *connect.Request[T] {
	if tok := c.bearer(); tok != "" {
		req.Header().Set("Authorization", "Bearer "+tok)
	}
	return req
}

// ensureFresh refreshes the token when it is missing or close to expiry.
func (c *Client) ensureFresh(ctx context.Context, force bool) error {
	c.tokenMu.Lock()
	t, ok := c.tokens, c.hasTokens
	c.tokenMu.Unlock()
	if !ok {
		return ErrNoTokens
	}
	if !force && t.Valid(c.now(), c.skew) {
		return nil
	}
	_, err := c.refresh(ctx, t.AccessToken)
	return err
}

// refresh renews the access token once for all concurrent callers. stale is
// the access token the failed request used; when another goroutine already
// rotated it, refresh returns the newer tokens without a second RPC.
func (c *Client) refresh(ctx context.Context, stale string) (Tokens, error) {
	c.tokenMu.Lock()
	if c.hasTokens && c.tokens.AccessToken != stale && c.tokens.AccessToken != "" {
		t := c.tokens
		c.tokenMu.Unlock()
		return t, nil
	}
	if c.refreshCh != nil {
		ch := c.refreshCh
		c.tokenMu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return Tokens{}, ctx.Err()
		}
		c.tokenMu.Lock()
		t, ok := c.tokens, c.hasTokens
		c.tokenMu.Unlock()
		if ok && t.AccessToken != stale {
			return t, nil
		}
		return Tokens{}, errors.New("hubclient: token refresh failed")
	}
	ch := make(chan struct{})
	c.refreshCh = ch
	tokens := c.tokens
	has := c.hasTokens
	c.tokenMu.Unlock()

	defer func() {
		c.tokenMu.Lock()
		c.refreshCh = nil
		c.tokenMu.Unlock()
		close(ch)
	}()

	if !has || tokens.RefreshToken == "" {
		return Tokens{}, ErrNoTokens
	}
	req := connect.NewRequest(&authv1.RefreshTokenRequest{
		RefreshToken: tokens.RefreshToken,
		DeviceId:     tokens.DeviceID,
	})
	resp, err := c.auth.RefreshToken(ctx, req)
	if err != nil {
		return Tokens{}, err
	}
	next := Tokens{
		AccessToken:  resp.Msg.GetAccessToken(),
		RefreshToken: resp.Msg.GetRefreshToken(),
		UserID:       tokens.UserID,
		UserName:     tokens.UserName,
		DeviceID:     tokens.DeviceID,
	}
	if resp.Msg.GetUser() != nil {
		next.UserID = resp.Msg.GetUser().GetId()
		next.UserName = resp.Msg.GetUser().GetDisplayName()
	}
	if resp.Msg.GetExpiresAt() != nil {
		next.ExpiresAt = resp.Msg.GetExpiresAt().AsTime()
	}
	if next.RefreshToken == "" {
		next.RefreshToken = tokens.RefreshToken
	}
	if err := c.SaveTokens(ctx, next); err != nil {
		return Tokens{}, err
	}
	return next, nil
}

// call runs one unary RPC and retries once after a token refresh when the Hub
// answers Unauthenticated.
func call[T any](ctx context.Context, c *Client, fn func(context.Context) (*connect.Response[T], error)) (*T, error) {
	resp, err := fn(ctx)
	if err == nil {
		return resp.Msg, nil
	}
	if !isUnauthenticated(err) {
		return nil, err
	}
	stale := c.bearer()
	if _, rerr := c.refresh(ctx, stale); rerr != nil {
		return nil, err
	}
	resp, err = fn(ctx)
	if err != nil {
		return nil, err
	}
	return resp.Msg, nil
}
