package hubclient

import (
	"context"
	"errors"
	"strings"
	"time"

	"connectrpc.com/connect"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
)

// Membership is the user's role in one workspace.
type Membership struct {
	WorkspaceID string
	Role        string
}

// UserProfile is the subset of auth.v1.GetMe the desktop settings screen shows.
type UserProfile struct {
	ID          string
	Email       string
	DisplayName string
	SystemRole  string
	Memberships []Membership
}

// GetMe returns the signed-in user's profile and workspace memberships.
func (c *Client) GetMe(ctx context.Context) (UserProfile, error) {
	resp, err := c.Me(ctx)
	if err != nil {
		return UserProfile{}, err
	}
	profile := UserProfile{}
	if user := resp.GetUser(); user != nil {
		profile.ID = user.GetId()
		profile.Email = user.GetEmail()
		profile.DisplayName = user.GetDisplayName()
		profile.SystemRole = normalizeEnum(user.GetSystemRole().String(), "SYSTEM_ROLE_")
	}
	for _, membership := range resp.GetMemberships() {
		profile.Memberships = append(profile.Memberships, Membership{
			WorkspaceID: membership.GetWorkspaceId(),
			Role:        normalizeEnum(membership.GetRole().String(), "WORKSPACE_ROLE_"),
		})
	}
	return profile, nil
}

// Passkey is one registered WebAuthn credential. The desktop never registers
// passkeys itself; registration stays in the Web client.
type Passkey struct {
	ID             string
	Label          string
	Transports     []string
	BackupEligible bool
	BackupState    bool
	CreatedAt      time.Time
	LastUsedAt     time.Time
}

// ListPasskeys returns the signed-in user's registered passkeys.
func (c *Client) ListPasskeys(ctx context.Context) ([]Passkey, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return nil, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[authv1.ListPasskeysResponse], error) {
		return c.auth.ListPasskeys(ctx, c.withAuth(connect.NewRequest(&authv1.ListPasskeysRequest{})))
	})
	if err != nil {
		return nil, err
	}
	out := make([]Passkey, 0, len(resp.GetCredentials()))
	for _, credential := range resp.GetCredentials() {
		if credential == nil {
			continue
		}
		passkey := Passkey{
			ID:             credential.GetId(),
			Label:          credential.GetLabel(),
			Transports:     append([]string(nil), credential.GetTransports()...),
			BackupEligible: credential.GetBackupEligible(),
			BackupState:    credential.GetBackupState(),
		}
		if credential.GetCreatedAt() != nil {
			passkey.CreatedAt = credential.GetCreatedAt().AsTime()
		}
		if credential.GetLastUsedAt() != nil {
			passkey.LastUsedAt = credential.GetLastUsedAt().AsTime()
		}
		out = append(out, passkey)
	}
	return out, nil
}

// DeletePasskey removes one passkey by its Hub row id (not the WebAuthn
// credential id). idempotencyKey makes a retried delete safe.
func (c *Client) DeletePasskey(ctx context.Context, passkeyID, idempotencyKey string) error {
	if strings.TrimSpace(passkeyID) == "" {
		return errors.New("hubclient: passkey id is required")
	}
	if err := c.ensureFresh(ctx, false); err != nil {
		return err
	}
	req := &authv1.DeletePasskeyRequest{
		PasskeyId:      passkeyID,
		IdempotencyKey: idempotencyKey,
	}
	_, err := call(ctx, c, func(ctx context.Context) (*connect.Response[authv1.DeletePasskeyResponse], error) {
		return c.auth.DeletePasskey(ctx, c.withAuth(connect.NewRequest(req)))
	})
	return err
}

func normalizeEnum(value, prefix string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(value), prefix))
}
