package hubclient

import (
	"context"
	"errors"
	"fmt"
	"time"

	"connectrpc.com/connect"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
)

// LoginLocal authenticates with e-mail and password, persists the tokens and
// returns the signed-in user.
//
// The Hub device_id field expects a device UUID, which only the Hub can assign.
// The desktop therefore sends its stable local install id as
// device_fingerprint and leaves device_id empty; the Hub resolves or creates
// the device by fingerprint. After login, GetMe reports the assigned UUID,
// which is stored with the tokens so later refreshes can pass it.
func (c *Client) LoginLocal(ctx context.Context, email, password string) (Tokens, error) {
	req := connect.NewRequest(&authv1.LoginLocalRequest{
		Email:             email,
		Password:          password,
		DeviceId:          "",
		DeviceFingerprint: c.fingerprint,
	})
	resp, err := c.auth.LoginLocal(ctx, req)
	if err != nil {
		return Tokens{}, err
	}
	t := Tokens{
		AccessToken:  resp.Msg.GetAccessToken(),
		RefreshToken: resp.Msg.GetRefreshToken(),
	}
	if resp.Msg.GetExpiresAt() != nil {
		t.ExpiresAt = resp.Msg.GetExpiresAt().AsTime()
	}
	if u := resp.Msg.GetUser(); u != nil {
		t.UserID = u.GetId()
		t.UserName = u.GetDisplayName()
	}
	if t.AccessToken == "" {
		return Tokens{}, errors.New("hubclient: login returned no access token")
	}
	if err := c.SaveTokens(ctx, t); err != nil {
		return Tokens{}, err
	}
	// Best effort: learn the Hub-assigned device UUID. A failure must not fail
	// the login; refresh still works without device_id on Hubs that allow it.
	if me, merr := c.Me(ctx); merr == nil {
		if devID := me.GetCurrentDeviceId(); devID != "" && devID != t.DeviceID {
			t.DeviceID = devID
			if err := c.SaveTokens(ctx, t); err != nil {
				return Tokens{}, err
			}
		}
	}
	return t, nil
}

// RefreshNow forces a token refresh. It is used on startup when the stored
// access token is already expired.
func (c *Client) RefreshNow(ctx context.Context) (Tokens, error) {
	stale := c.bearer()
	return c.refresh(ctx, stale)
}

// Logout revokes the refresh token and clears local state. A Hub failure is
// reported but local tokens are always cleared.
func (c *Client) Logout(ctx context.Context) error {
	tokens, ok := c.Tokens()
	var revokeErr error
	if ok && tokens.RefreshToken != "" {
		req := connect.NewRequest(&authv1.LogoutRequest{RefreshToken: tokens.RefreshToken})
		c.withAuth(req)
		_, revokeErr = c.auth.Logout(ctx, req)
	}
	c.ClearTokens(ctx)
	return revokeErr
}

// Me returns the current user and workspace memberships.
func (c *Client) Me(ctx context.Context) (*authv1.GetMeResponse, error) {
	return call(ctx, c, func(ctx context.Context) (*connect.Response[authv1.GetMeResponse], error) {
		return c.auth.GetMe(ctx, c.withAuth(connect.NewRequest(&authv1.GetMeRequest{})))
	})
}

// ListWorkspaces lists every workspace the signed-in user can read. It follows
// next_page_token until the Hub reports no more pages instead of silently
// truncating at the first 100 entries.
func (c *Client) ListWorkspaces(ctx context.Context) ([]Workspace, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return nil, err
	}
	var out []Workspace
	pageToken := ""
	for {
		pageTokenReq := pageToken
		resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[authv1.ListWorkspacesResponse], error) {
			return c.auth.ListWorkspaces(ctx, c.withAuth(connect.NewRequest(&authv1.ListWorkspacesRequest{
				PageSize:  100,
				PageToken: pageTokenReq,
			})))
		})
		if err != nil {
			return nil, err
		}
		for _, ws := range resp.GetWorkspaces() {
			out = append(out, Workspace{
				ID:          ws.GetId(),
				Name:        ws.GetName(),
				Description: ws.GetDescription(),
				Role:        ws.GetWorkspaceMode().String(),
			})
		}
		next := resp.GetNextPageToken()
		// An unchanged token would loop forever; treat it as the last page.
		if next == "" || next == pageToken {
			break
		}
		pageToken = next
	}
	return out, nil
}

// UserID returns the signed-in user's ID, or "" when signed out.
func (c *Client) UserID() string {
	t, ok := c.Tokens()
	if !ok {
		return ""
	}
	return t.UserID
}

// TokenExpiresAt returns the stored access-token expiry, zero when unknown.
func (c *Client) TokenExpiresAt() time.Time {
	t, ok := c.Tokens()
	if !ok {
		return time.Time{}
	}
	return t.ExpiresAt
}

// AsConnectError makes error assertions readable in tests and logs.
func AsConnectError(err error) (*connect.Error, bool) {
	var ce *connect.Error
	if errors.As(err, &ce) {
		return ce, true
	}
	return nil, false
}

// IsUnauthenticated reports whether err is a Connect Unauthenticated error.
func IsUnauthenticated(err error) bool {
	return connect.CodeOf(err) == connect.CodeUnauthenticated
}

// DescribeError renders a Connect error with its code, for banners.
func DescribeError(err error) string {
	if err == nil {
		return ""
	}
	if ce, ok := AsConnectError(err); ok {
		return fmt.Sprintf("%s: %s", ce.Code(), ce.Message())
	}
	return err.Error()
}
