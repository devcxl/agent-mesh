package hubclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

// Catalog and vault errors. They let the admin console render precise copy
// without string matching on Hub messages.
var (
	ErrInvalidJSON    = errors.New("hubclient: invalid JSON payload")
	ErrInvalidUSD     = errors.New("hubclient: invalid USD amount")
	ErrDependentInUse = errors.New("hubclient: resource is still referenced")
	ErrConflict       = errors.New("hubclient: resource already exists")
)

// ModelPricing is fixed-point USD per 1M tokens, preserved as the Hub's string
// representation so no float ever touches pricing.
type ModelPricing struct {
	InputUSD      string
	OutputUSD     string
	CacheReadUSD  string
	CacheWriteUSD string
}

// ModelProvider is the admin projection of a model provider. SecretID is a
// reference only; the secret value never crosses this boundary.
type ModelProvider struct {
	ID               string
	WorkspaceID      string
	Name             string
	ProviderType     string
	BaseURL          string
	SecretID         string
	DeviceEndpointID string
	ExtraHeadersJSON string
	IsEnabled        bool
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// IsGlobal reports whether the provider belongs to the global catalog.
func (p ModelProvider) IsGlobal() bool { return strings.TrimSpace(p.WorkspaceID) == "" }

// Model is the admin projection of one catalog model row.
type Model struct {
	ID               string
	WorkspaceID      string
	ProviderID       string
	ModelCode        string
	DisplayName      string
	ContextWindow    int32
	MaxOutputTokens  int32
	CapabilitiesJSON string
	Pricing          ModelPricing
	IsEnabled        bool
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// IsGlobal reports whether the model belongs to the global catalog.
func (m Model) IsGlobal() bool { return strings.TrimSpace(m.WorkspaceID) == "" }

// SecretMetadata is non-secret vault metadata. Plaintext is never returned by
// the Hub and never stored here.
type SecretMetadata struct {
	ID          string
	WorkspaceID string
	Name        string
	SecretType  string
	KeyVersion  string
	AADVersion  int32
	ExpiresAt   time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// IsGlobal reports whether the secret is a system-wide (workspace_id IS NULL)
// secret.
func (m SecretMetadata) IsGlobal() bool { return strings.TrimSpace(m.WorkspaceID) == "" }

// NotificationChannel is one per-user notification channel. ConfigJSON may
// contain endpoint URLs; SecretID is a reference, never the secret itself.
type NotificationChannel struct {
	ID          string
	UserID      string
	WorkspaceID string
	DeviceID    string
	ChannelType string
	Name        string
	ConfigJSON  string
	SecretID    string
	IsEnabled   bool
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// NotificationTestResult is the outcome of TestNotificationChannel. It never
// carries secret material; ErrorMessage is already redacted by the Hub.
type NotificationTestResult struct {
	Delivered    bool
	ErrorMessage string
	TestedAt     time.Time
}

// UpsertModelProviderInput is the create/edit form payload.
type UpsertModelProviderInput struct {
	ID               string
	WorkspaceID      string
	Name             string
	ProviderType     string
	BaseURL          string
	SecretID         string
	DeviceEndpointID string
	ExtraHeadersJSON string
	IsEnabled        bool
	IdempotencyKey   string
}

// UpsertModelInput is the create/edit form payload for a catalog model.
type UpsertModelInput struct {
	ID               string
	WorkspaceID      string
	ProviderID       string
	ModelCode        string
	DisplayName      string
	ContextWindow    int32
	MaxOutputTokens  int32
	CapabilitiesJSON string
	Pricing          ModelPricing
	IsEnabled        bool
	IdempotencyKey   string
}

// CreateSecretInput is the write-only secret form payload. PlaintextValue is
// sent once and never persisted by the desktop.
type CreateSecretInput struct {
	Name           string
	SecretType     string
	PlaintextValue string
	ExpiresAt      time.Time
	IdempotencyKey string
}

// CreateNotificationChannelInput is the generic channel form payload. Exactly
// one of SecretID and SecretPlaintext may be set.
type CreateNotificationChannelInput struct {
	DeviceID        string
	ChannelType     string
	Name            string
	ConfigJSON      string
	SecretID        string
	SecretPlaintext string
	IsEnabled       bool
	IdempotencyKey  string
}

// ValidateJSONObject accepts empty input (the Hub defaults to {}) and otherwise
// requires a JSON object, matching the Hub's channel/provider validation.
func ValidateJSONObject(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if !json.Valid([]byte(trimmed)) {
		return fmt.Errorf("%w: not valid JSON", ErrInvalidJSON)
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
		return fmt.Errorf("%w: must be a JSON object", ErrInvalidJSON)
	}
	return nil
}

// ValidateUSD accepts empty input (zero) and otherwise requires a non-negative
// fixed-point USD string with at most 6 decimal places.
func ValidateUSD(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	amt, err := protocol.ParseUSD(trimmed)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrInvalidUSD, trimmed)
	}
	if amt < 0 {
		return fmt.Errorf("%w: must be non-negative", ErrInvalidUSD)
	}
	return nil
}

// mapCatalogError tags catalog/vault/notification rejections for the app.
func mapCatalogError(err error) error {
	if err == nil {
		return nil
	}
	msg := strings.ToLower(err.Error())
	switch connect.CodeOf(err) {
	case connect.CodePermissionDenied:
		return fmt.Errorf("%w: %v", ErrPermissionDenied, err)
	case connect.CodeAlreadyExists:
		return fmt.Errorf("%w: %v", ErrConflict, err)
	case connect.CodeFailedPrecondition, connect.CodeInvalidArgument:
		switch {
		case strings.Contains(msg, "json"):
			return fmt.Errorf("%w: %v", ErrInvalidJSON, err)
		case strings.Contains(msg, "usd"), strings.Contains(msg, "price"), strings.Contains(msg, "pricing"):
			return fmt.Errorf("%w: %v", ErrInvalidUSD, err)
		case strings.Contains(msg, "still referenced"), strings.Contains(msg, "in use"), strings.Contains(msg, "referenced"):
			return fmt.Errorf("%w: %v", ErrDependentInUse, err)
		}
	}
	return err
}

// withWorkspace sets the workspace scope header. Catalog and per-user RPCs
// carry scope on the wire rather than in every message.
func (c *Client) withWorkspace[T any](req *connect.Request[T], workspaceID string) *connect.Request[T] {
	if id := strings.TrimSpace(workspaceID); id != "" {
		req.Header().Set("X-Workspace-Id", id)
	}
	return req
}

// ListModelProviders pages through visible model providers (workspace + global).
func (c *Client) ListModelProviders(ctx context.Context, workspaceID string, enabledOnly bool) ([]ModelProvider, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return nil, err
	}
	var out []ModelProvider
	pageToken := ""
	includeGlobal := true
	for {
		token := pageToken
		resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.ListModelProvidersResponse], error) {
			return c.vault.ListModelProviders(ctx, c.withWorkspace(c.withAuth(connect.NewRequest(&hubv1.ListModelProvidersRequest{
				WorkspaceId:   strings.TrimSpace(workspaceID),
				IncludeGlobal: &includeGlobal,
				EnabledOnly:   enabledOnly,
				PageSize:      200,
				PageToken:     token,
			})), workspaceID))
		})
		if err != nil {
			return nil, mapCatalogError(err)
		}
		for _, provider := range resp.GetProviders() {
			out = append(out, modelProviderFromProto(provider))
		}
		next := resp.GetNextPageToken()
		if next == "" || next == pageToken {
			break
		}
		pageToken = next
	}
	return out, nil
}

// UpsertModelProvider creates or edits a global (system admin) or workspace provider.
func (c *Client) UpsertModelProvider(ctx context.Context, workspaceID string, in UpsertModelProviderInput) (ModelProvider, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return ModelProvider{}, err
	}
	providerType, err := modelProviderTypeEnum(in.ProviderType)
	if err != nil {
		return ModelProvider{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.UpsertModelProviderResponse], error) {
		return c.vault.UpsertModelProvider(ctx, c.withWorkspace(c.withAuth(connect.NewRequest(&hubv1.UpsertModelProviderRequest{
			Id:               strings.TrimSpace(in.ID),
			WorkspaceId:      strings.TrimSpace(in.WorkspaceID),
			Name:             strings.TrimSpace(in.Name),
			ProviderType:     providerType,
			BaseUrl:          strings.TrimSpace(in.BaseURL),
			SecretId:         strings.TrimSpace(in.SecretID),
			DeviceEndpointId: strings.TrimSpace(in.DeviceEndpointID),
			ExtraHeadersJson: strings.TrimSpace(in.ExtraHeadersJSON),
			IsEnabled:        in.IsEnabled,
			IdempotencyKey:   in.IdempotencyKey,
		})), workspaceID))
	})
	if err != nil {
		return ModelProvider{}, mapCatalogError(err)
	}
	return modelProviderFromProto(resp.GetProvider()), nil
}

// DeleteModelProvider deletes a provider and cascades its models.
func (c *Client) DeleteModelProvider(ctx context.Context, workspaceID, providerID, idempotencyKey string) (bool, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return false, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.DeleteModelProviderResponse], error) {
		return c.vault.DeleteModelProvider(ctx, c.withWorkspace(c.withAuth(connect.NewRequest(&hubv1.DeleteModelProviderRequest{
			Id:             strings.TrimSpace(providerID),
			WorkspaceId:    strings.TrimSpace(workspaceID),
			IdempotencyKey: idempotencyKey,
		})), workspaceID))
	})
	if err != nil {
		return false, mapCatalogError(err)
	}
	return resp.GetDeleted(), nil
}

// ListModels pages through visible catalog models (workspace + global), optionally filtered by provider.
func (c *Client) ListModels(ctx context.Context, workspaceID, providerID string, enabledOnly bool) ([]Model, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return nil, err
	}
	var out []Model
	pageToken := ""
	includeGlobal := true
	for {
		token := pageToken
		resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.ListModelsResponse], error) {
			return c.vault.ListModels(ctx, c.withWorkspace(c.withAuth(connect.NewRequest(&hubv1.ListModelsRequest{
				WorkspaceId:   strings.TrimSpace(workspaceID),
				IncludeGlobal: &includeGlobal,
				ProviderId:    strings.TrimSpace(providerID),
				EnabledOnly:   enabledOnly,
				PageSize:      200,
				PageToken:     token,
			})), workspaceID))
		})
		if err != nil {
			return nil, mapCatalogError(err)
		}
		for _, model := range resp.GetModels() {
			out = append(out, modelFromProto(model))
		}
		next := resp.GetNextPageToken()
		if next == "" || next == pageToken {
			break
		}
		pageToken = next
	}
	return out, nil
}

// UpsertModel creates or edits a global or workspace catalog model.
func (c *Client) UpsertModel(ctx context.Context, workspaceID string, in UpsertModelInput) (Model, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return Model{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.UpsertModelResponse], error) {
		return c.vault.UpsertModel(ctx, c.withWorkspace(c.withAuth(connect.NewRequest(&hubv1.UpsertModelRequest{
			Id:               strings.TrimSpace(in.ID),
			WorkspaceId:      strings.TrimSpace(in.WorkspaceID),
			ProviderId:       strings.TrimSpace(in.ProviderID),
			ModelCode:        strings.TrimSpace(in.ModelCode),
			DisplayName:      strings.TrimSpace(in.DisplayName),
			ContextWindow:    in.ContextWindow,
			MaxOutputTokens:  in.MaxOutputTokens,
			CapabilitiesJson: strings.TrimSpace(in.CapabilitiesJSON),
			PricingPer_1M: &hubv1.ModelPricing{
				InputUsd:      strings.TrimSpace(in.Pricing.InputUSD),
				OutputUsd:     strings.TrimSpace(in.Pricing.OutputUSD),
				CacheReadUsd:  strings.TrimSpace(in.Pricing.CacheReadUSD),
				CacheWriteUsd: strings.TrimSpace(in.Pricing.CacheWriteUSD),
			},
			IsEnabled:      in.IsEnabled,
			IdempotencyKey: in.IdempotencyKey,
		})), workspaceID))
	})
	if err != nil {
		return Model{}, mapCatalogError(err)
	}
	return modelFromProto(resp.GetModel()), nil
}

// DeleteModel deletes one catalog model.
func (c *Client) DeleteModel(ctx context.Context, workspaceID, modelID, idempotencyKey string) (bool, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return false, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.DeleteModelResponse], error) {
		return c.vault.DeleteModel(ctx, c.withWorkspace(c.withAuth(connect.NewRequest(&hubv1.DeleteModelRequest{
			Id:             strings.TrimSpace(modelID),
			WorkspaceId:    strings.TrimSpace(workspaceID),
			IdempotencyKey: idempotencyKey,
		})), workspaceID))
	})
	if err != nil {
		return false, mapCatalogError(err)
	}
	return resp.GetDeleted(), nil
}

// ListSecretsMetadata reads metadata for one workspace. An empty workspaceID
// lists global secrets and therefore requires a system owner/admin.
func (c *Client) ListSecretsMetadata(ctx context.Context, workspaceID string) ([]SecretMetadata, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return nil, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.ListSecretsMetadataResponse], error) {
		return c.vault.ListSecretsMetadata(ctx, c.withWorkspace(c.withAuth(connect.NewRequest(&hubv1.ListSecretsMetadataRequest{
			WorkspaceId: strings.TrimSpace(workspaceID),
		})), workspaceID))
	})
	if err != nil {
		return nil, mapCatalogError(err)
	}
	out := make([]SecretMetadata, 0, len(resp.GetSecrets()))
	for _, secret := range resp.GetSecrets() {
		out = append(out, secretMetadataFromProto(secret))
	}
	return out, nil
}

// CreateSecret stores a secret. workspaceID empty creates a global secret
// (system owner/admin only); otherwise it is scoped to the workspace.
func (c *Client) CreateSecret(ctx context.Context, workspaceID string, in CreateSecretInput) (SecretMetadata, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return SecretMetadata{}, err
	}
	secretType, err := secretTypeEnum(in.SecretType)
	if err != nil {
		return SecretMetadata{}, err
	}
	var expiresAt *timestamppb.Timestamp
	if !in.ExpiresAt.IsZero() {
		expiresAt = timestamppb.New(in.ExpiresAt)
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.CreateSecretResponse], error) {
		return c.vault.CreateSecret(ctx, c.withWorkspace(c.withAuth(connect.NewRequest(&hubv1.CreateSecretRequest{
			WorkspaceId:    strings.TrimSpace(workspaceID),
			Name:           strings.TrimSpace(in.Name),
			SecretType:     secretType,
			PlaintextValue: in.PlaintextValue,
			ExpiresAt:      expiresAt,
			IdempotencyKey: in.IdempotencyKey,
		})), workspaceID))
	})
	if err != nil {
		return SecretMetadata{}, mapCatalogError(err)
	}
	return secretMetadataFromProto(resp.GetSecret()), nil
}

// DeleteSecret deletes a global (workspaceID empty) or workspace secret.
func (c *Client) DeleteSecret(ctx context.Context, workspaceID, secretID, idempotencyKey string) (bool, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return false, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[hubv1.DeleteSecretResponse], error) {
		return c.vault.DeleteSecret(ctx, c.withWorkspace(c.withAuth(connect.NewRequest(&hubv1.DeleteSecretRequest{
			SecretId:       strings.TrimSpace(secretID),
			WorkspaceId:    strings.TrimSpace(workspaceID),
			IdempotencyKey: idempotencyKey,
		})), workspaceID))
	})
	if err != nil {
		return false, mapCatalogError(err)
	}
	return resp.GetDeleted(), nil
}

// ListNotificationChannels lists the signed-in user's channels for a workspace.
func (c *Client) ListNotificationChannels(ctx context.Context, workspaceID string) ([]NotificationChannel, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return nil, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[authv1.ListNotificationChannelsResponse], error) {
		return c.notification.ListNotificationChannels(ctx, c.withWorkspace(c.withAuth(connect.NewRequest(&authv1.ListNotificationChannelsRequest{
			WorkspaceId: strings.TrimSpace(workspaceID),
		})), workspaceID))
	})
	if err != nil {
		return nil, mapCatalogError(err)
	}
	out := make([]NotificationChannel, 0, len(resp.GetChannels()))
	for _, channel := range resp.GetChannels() {
		out = append(out, notificationChannelFromProto(channel))
	}
	return out, nil
}

// CreateNotificationChannel registers a per-user channel. SecretPlaintext is
// encrypted by the Hub and never returned.
func (c *Client) CreateNotificationChannel(ctx context.Context, workspaceID string, in CreateNotificationChannelInput) (NotificationChannel, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return NotificationChannel{}, err
	}
	channelType, err := notificationChannelTypeEnum(in.ChannelType)
	if err != nil {
		return NotificationChannel{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[authv1.CreateNotificationChannelResponse], error) {
		return c.notification.CreateNotificationChannel(ctx, c.withWorkspace(c.withAuth(connect.NewRequest(&authv1.CreateNotificationChannelRequest{
			WorkspaceId:     strings.TrimSpace(workspaceID),
			DeviceId:        strings.TrimSpace(in.DeviceID),
			ChannelType:     channelType,
			Name:            strings.TrimSpace(in.Name),
			ConfigJson:      strings.TrimSpace(in.ConfigJSON),
			SecretId:        strings.TrimSpace(in.SecretID),
			SecretPlaintext: in.SecretPlaintext,
			IsEnabled:       in.IsEnabled,
			IdempotencyKey:  in.IdempotencyKey,
		})), workspaceID))
	})
	if err != nil {
		return NotificationChannel{}, mapCatalogError(err)
	}
	return notificationChannelFromProto(resp.GetChannel()), nil
}

// DeleteNotificationChannel deletes one owned channel.
func (c *Client) DeleteNotificationChannel(ctx context.Context, workspaceID, channelID, idempotencyKey string) (bool, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return false, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[authv1.DeleteNotificationChannelResponse], error) {
		return c.notification.DeleteNotificationChannel(ctx, c.withWorkspace(c.withAuth(connect.NewRequest(&authv1.DeleteNotificationChannelRequest{
			ChannelId:      strings.TrimSpace(channelID),
			IdempotencyKey: idempotencyKey,
		})), workspaceID))
	})
	if err != nil {
		return false, mapCatalogError(err)
	}
	return resp.GetDeleted(), nil
}

// TestNotificationChannel sends a test message and reports delivery state.
func (c *Client) TestNotificationChannel(ctx context.Context, workspaceID, channelID, title, body string) (NotificationTestResult, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return NotificationTestResult{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[authv1.TestNotificationChannelResponse], error) {
		return c.notification.TestNotificationChannel(ctx, c.withWorkspace(c.withAuth(connect.NewRequest(&authv1.TestNotificationChannelRequest{
			ChannelId: strings.TrimSpace(channelID),
			Title:     strings.TrimSpace(title),
			Body:      strings.TrimSpace(body),
		})), workspaceID))
	})
	if err != nil {
		return NotificationTestResult{}, mapCatalogError(err)
	}
	return NotificationTestResult{
		Delivered:    resp.GetDelivered(),
		ErrorMessage: resp.GetErrorMessage(),
		TestedAt:     timestampTime(resp.GetTestedAt()),
	}, nil
}

func modelProviderFromProto(p *hubv1.ModelProvider) ModelProvider {
	if p == nil {
		return ModelProvider{}
	}
	return ModelProvider{
		ID:               p.GetId(),
		WorkspaceID:      p.GetWorkspaceId(),
		Name:             p.GetName(),
		ProviderType:     normalizeEnum(p.GetProviderType().String(), "MODEL_PROVIDER_TYPE_"),
		BaseURL:          p.GetBaseUrl(),
		SecretID:         p.GetSecretId(),
		DeviceEndpointID: p.GetDeviceEndpointId(),
		ExtraHeadersJSON: p.GetExtraHeadersJson(),
		IsEnabled:        p.GetIsEnabled(),
		CreatedAt:        timestampTime(p.GetCreatedAt()),
		UpdatedAt:        timestampTime(p.GetUpdatedAt()),
	}
}

func modelFromProto(m *hubv1.Model) Model {
	if m == nil {
		return Model{}
	}
	pricing := m.GetPricingPer_1M()
	return Model{
		ID:               m.GetId(),
		WorkspaceID:      m.GetWorkspaceId(),
		ProviderID:       m.GetProviderId(),
		ModelCode:        m.GetModelCode(),
		DisplayName:      m.GetDisplayName(),
		ContextWindow:    m.GetContextWindow(),
		MaxOutputTokens:  m.GetMaxOutputTokens(),
		CapabilitiesJSON: m.GetCapabilitiesJson(),
		Pricing: ModelPricing{
			InputUSD:      pricing.GetInputUsd(),
			OutputUSD:     pricing.GetOutputUsd(),
			CacheReadUSD:  pricing.GetCacheReadUsd(),
			CacheWriteUSD: pricing.GetCacheWriteUsd(),
		},
		IsEnabled: m.GetIsEnabled(),
		CreatedAt: timestampTime(m.GetCreatedAt()),
		UpdatedAt: timestampTime(m.GetUpdatedAt()),
	}
}

func secretMetadataFromProto(s *hubv1.SecretMetadata) SecretMetadata {
	if s == nil {
		return SecretMetadata{}
	}
	return SecretMetadata{
		ID:          s.GetId(),
		WorkspaceID: s.GetWorkspaceId(),
		Name:        s.GetName(),
		SecretType:  normalizeEnum(s.GetSecretType().String(), "SECRET_TYPE_"),
		KeyVersion:  s.GetKeyVersion(),
		AADVersion:  s.GetAadVersion(),
		ExpiresAt:   timestampTime(s.GetExpiresAt()),
		CreatedAt:   timestampTime(s.GetCreatedAt()),
		UpdatedAt:   timestampTime(s.GetUpdatedAt()),
	}
}

func notificationChannelFromProto(c *authv1.NotificationChannel) NotificationChannel {
	if c == nil {
		return NotificationChannel{}
	}
	return NotificationChannel{
		ID:          c.GetId(),
		UserID:      c.GetUserId(),
		WorkspaceID: c.GetWorkspaceId(),
		DeviceID:    c.GetDeviceId(),
		ChannelType: normalizeEnum(c.GetChannelType().String(), "NOTIFICATION_CHANNEL_TYPE_"),
		Name:        c.GetName(),
		ConfigJSON:  c.GetConfigJson(),
		SecretID:    c.GetSecretId(),
		IsEnabled:   c.GetIsEnabled(),
		CreatedAt:   timestampTime(c.GetCreatedAt()),
		UpdatedAt:   timestampTime(c.GetUpdatedAt()),
	}
}

func modelProviderTypeEnum(value string) (hubv1.ModelProviderType, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "anthropic":
		return hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_ANTHROPIC, nil
	case "", "openai_compatible", "openai-compatible", "openai":
		return hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_OPENAI_COMPATIBLE, nil
	case "google":
		return hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_GOOGLE, nil
	case "ollama":
		return hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_OLLAMA, nil
	case "bedrock":
		return hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_BEDROCK, nil
	case "typesafe":
		return hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_TYPESAFE, nil
	case "opencode":
		return hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_OPENCODE, nil
	default:
		return hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_UNSPECIFIED, fmt.Errorf("hubclient: unsupported model provider type %q", value)
	}
}

func secretTypeEnum(value string) (hubv1.SecretType, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "api_key", "api-key":
		return hubv1.SecretType_SECRET_TYPE_API_KEY, nil
	case "oauth_token", "oauth-token":
		return hubv1.SecretType_SECRET_TYPE_OAUTH_TOKEN, nil
	case "git_token", "git-token":
		return hubv1.SecretType_SECRET_TYPE_GIT_TOKEN, nil
	case "ssh_key", "ssh-key":
		return hubv1.SecretType_SECRET_TYPE_SSH_KEY, nil
	case "wg_preshared_key", "wg-preshared-key":
		return hubv1.SecretType_SECRET_TYPE_WG_PRESHARED_KEY, nil
	case "endpoint_token", "endpoint-token":
		return hubv1.SecretType_SECRET_TYPE_ENDPOINT_TOKEN, nil
	case "env_var", "env-var":
		return hubv1.SecretType_SECRET_TYPE_ENV_VAR, nil
	default:
		return hubv1.SecretType_SECRET_TYPE_UNSPECIFIED, fmt.Errorf("hubclient: unsupported secret type %q", value)
	}
}

func notificationChannelTypeEnum(value string) (authv1.NotificationChannelType, error) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "web_push", "web-push":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH, nil
	case "", "webhook":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK, nil
	case "ntfy":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY, nil
	case "bark":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_BARK, nil
	case "telegram":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM, nil
	case "slack":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK, nil
	case "feishu":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU, nil
	case "wecom":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM, nil
	case "email":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL, nil
	default:
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED, fmt.Errorf("hubclient: unsupported notification channel type %q", value)
	}
}
