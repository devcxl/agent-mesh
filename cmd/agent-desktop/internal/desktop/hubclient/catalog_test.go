package hubclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	notificationv1 "github.com/devcxl/agent-mesh/gen/proto/notification/v1"
	"github.com/devcxl/agent-mesh/gen/proto/notification/v1/notificationv1connect"
)

type catalogStub struct {
	hubv1connect.UnimplementedVaultServiceHandler

	providerPages []*hubv1.ListModelProvidersResponse
	providerPage  int
	providerReq   *hubv1.ListModelProvidersRequest

	upsertProviderReq  *hubv1.UpsertModelProviderRequest
	upsertProviderResp *hubv1.UpsertModelProviderResponse
	deleteProviderReq  *hubv1.DeleteModelProviderRequest
	deleteProviderOK   bool

	modelPages []*hubv1.ListModelsResponse
	modelPage  int
	modelReq   *hubv1.ListModelsRequest

	upsertModelReq  *hubv1.UpsertModelRequest
	upsertModelResp *hubv1.UpsertModelResponse
	deleteModelReq  *hubv1.DeleteModelRequest
	deleteModelOK   bool

	secretResp  *hubv1.ListSecretsMetadataResponse
	secretReq   *hubv1.ListSecretsMetadataRequest
	createReq   *hubv1.CreateSecretRequest
	createResp  *hubv1.CreateSecretResponse
	deleteReq   *hubv1.DeleteSecretRequest
	deleteOK    bool
	err         error
	upsertError error
}

func (s *catalogStub) ListModelProviders(_ context.Context, req *connect.Request[hubv1.ListModelProvidersRequest]) (*connect.Response[hubv1.ListModelProvidersResponse], error) {
	s.providerReq = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	if s.providerPage >= len(s.providerPages) {
		return connect.NewResponse(&hubv1.ListModelProvidersResponse{}), nil
	}
	resp := s.providerPages[s.providerPage]
	s.providerPage++
	return connect.NewResponse(resp), nil
}

func (s *catalogStub) UpsertModelProvider(_ context.Context, req *connect.Request[hubv1.UpsertModelProviderRequest]) (*connect.Response[hubv1.UpsertModelProviderResponse], error) {
	s.upsertProviderReq = req.Msg
	if s.upsertError != nil {
		return nil, s.upsertError
	}
	return connect.NewResponse(s.upsertProviderResp), nil
}

func (s *catalogStub) DeleteModelProvider(_ context.Context, req *connect.Request[hubv1.DeleteModelProviderRequest]) (*connect.Response[hubv1.DeleteModelProviderResponse], error) {
	s.deleteProviderReq = req.Msg
	if s.upsertError != nil {
		return nil, s.upsertError
	}
	return connect.NewResponse(&hubv1.DeleteModelProviderResponse{ProviderId: req.Msg.GetId(), Deleted: s.deleteProviderOK}), nil
}

func (s *catalogStub) ListModels(_ context.Context, req *connect.Request[hubv1.ListModelsRequest]) (*connect.Response[hubv1.ListModelsResponse], error) {
	s.modelReq = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	if s.modelPage >= len(s.modelPages) {
		return connect.NewResponse(&hubv1.ListModelsResponse{}), nil
	}
	resp := s.modelPages[s.modelPage]
	s.modelPage++
	return connect.NewResponse(resp), nil
}

func (s *catalogStub) UpsertModel(_ context.Context, req *connect.Request[hubv1.UpsertModelRequest]) (*connect.Response[hubv1.UpsertModelResponse], error) {
	s.upsertModelReq = req.Msg
	if s.upsertError != nil {
		return nil, s.upsertError
	}
	return connect.NewResponse(s.upsertModelResp), nil
}

func (s *catalogStub) DeleteModel(_ context.Context, req *connect.Request[hubv1.DeleteModelRequest]) (*connect.Response[hubv1.DeleteModelResponse], error) {
	s.deleteModelReq = req.Msg
	if s.upsertError != nil {
		return nil, s.upsertError
	}
	return connect.NewResponse(&hubv1.DeleteModelResponse{ModelId: req.Msg.GetId(), Deleted: s.deleteModelOK}), nil
}

func (s *catalogStub) ListSecretsMetadata(_ context.Context, req *connect.Request[hubv1.ListSecretsMetadataRequest]) (*connect.Response[hubv1.ListSecretsMetadataResponse], error) {
	s.secretReq = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(s.secretResp), nil
}

func (s *catalogStub) CreateSecret(_ context.Context, req *connect.Request[hubv1.CreateSecretRequest]) (*connect.Response[hubv1.CreateSecretResponse], error) {
	s.createReq = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(s.createResp), nil
}

func (s *catalogStub) DeleteSecret(_ context.Context, req *connect.Request[hubv1.DeleteSecretRequest]) (*connect.Response[hubv1.DeleteSecretResponse], error) {
	s.deleteReq = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(&hubv1.DeleteSecretResponse{Deleted: s.deleteOK}), nil
}

type notificationStub struct {
	notificationv1connect.UnimplementedNotificationServiceHandler

	listResp   *notificationv1.ListChannelsResponse
	listReq    *notificationv1.ListChannelsRequest
	createReq  *notificationv1.CreateChannelRequest
	createResp *notificationv1.CreateChannelResponse
	deleteReq  *notificationv1.DeleteChannelRequest
	deleteOK   bool
	testReq    *notificationv1.TestChannelRequest
	testResp   *notificationv1.TestChannelResponse
	err        error

	deliveries     *notificationv1.ListDeliveriesResponse
	lastDeliveries *notificationv1.ListDeliveriesRequest
}

func (s *notificationStub) ListChannels(_ context.Context, req *connect.Request[notificationv1.ListChannelsRequest]) (*connect.Response[notificationv1.ListChannelsResponse], error) {
	s.listReq = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(s.listResp), nil
}

func (s *notificationStub) CreateChannel(_ context.Context, req *connect.Request[notificationv1.CreateChannelRequest]) (*connect.Response[notificationv1.CreateChannelResponse], error) {
	s.createReq = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(s.createResp), nil
}

func (s *notificationStub) DeleteChannel(_ context.Context, req *connect.Request[notificationv1.DeleteChannelRequest]) (*connect.Response[notificationv1.DeleteChannelResponse], error) {
	s.deleteReq = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(&notificationv1.DeleteChannelResponse{Deleted: s.deleteOK}), nil
}

func (s *notificationStub) TestChannel(_ context.Context, req *connect.Request[notificationv1.TestChannelRequest]) (*connect.Response[notificationv1.TestChannelResponse], error) {
	s.testReq = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	return connect.NewResponse(s.testResp), nil
}

func (s *notificationStub) ListDeliveries(_ context.Context, req *connect.Request[notificationv1.ListDeliveriesRequest]) (*connect.Response[notificationv1.ListDeliveriesResponse], error) {
	s.lastDeliveries = req.Msg
	if s.err != nil {
		return nil, s.err
	}
	if s.deliveries == nil {
		return connect.NewResponse(&notificationv1.ListDeliveriesResponse{}), nil
	}
	return connect.NewResponse(s.deliveries), nil
}

func newCatalogTestClient(t *testing.T, catalog *catalogStub, notification *notificationStub) *Client {
	t.Helper()
	mux := http.NewServeMux()
	vaultPath, vaultHandler := hubv1connect.NewVaultServiceHandler(catalog)
	mux.Handle(vaultPath, vaultHandler)
	notificationPath, notificationHandler := notificationv1connect.NewNotificationServiceHandler(notification)
	mux.Handle(notificationPath, notificationHandler)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	now := time.Unix(1_700_000_000, 0)
	client, err := New(Config{
		BaseURL:  server.URL,
		Store:    &MemoryTokenStore{},
		DeviceID: "desktop-catalog-test",
		Now:      func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := client.SaveTokens(context.Background(), Tokens{
		AccessToken:  "access",
		RefreshToken: "refresh",
		ExpiresAt:    now.Add(time.Hour),
	}); err != nil {
		t.Fatalf("SaveTokens: %v", err)
	}
	return client
}

func TestValidateJSONObject(t *testing.T) {
	if err := ValidateJSONObject(""); err != nil {
		t.Fatalf("empty must be accepted: %v", err)
	}
	if err := ValidateJSONObject(`{"a":1}`); err != nil {
		t.Fatalf("object must be accepted: %v", err)
	}
	if err := ValidateJSONObject(`[]`); !errors.Is(err, ErrInvalidJSON) {
		t.Fatalf("array = %v, want ErrInvalidJSON", err)
	}
	if err := ValidateJSONObject(`{`); !errors.Is(err, ErrInvalidJSON) {
		t.Fatalf("broken = %v, want ErrInvalidJSON", err)
	}
}

func TestValidateUSD(t *testing.T) {
	if err := ValidateUSD(""); err != nil {
		t.Fatalf("empty must be accepted: %v", err)
	}
	if err := ValidateUSD("1.234567"); err != nil {
		t.Fatalf("valid price: %v", err)
	}
	if err := ValidateUSD("-1"); !errors.Is(err, ErrInvalidUSD) {
		t.Fatalf("negative = %v", err)
	}
	if err := ValidateUSD("1.2345678"); !errors.Is(err, ErrInvalidUSD) {
		t.Fatalf("too many decimals = %v", err)
	}
	if err := ValidateUSD("abc"); !errors.Is(err, ErrInvalidUSD) {
		t.Fatalf("garbage = %v", err)
	}
}

func TestListModelProvidersPaginatesAndMaps(t *testing.T) {
	created := time.Unix(1_700_000_000, 0)
	stub := &catalogStub{providerPages: []*hubv1.ListModelProvidersResponse{
		{
			Providers: []*hubv1.ModelProvider{{
				Id: "p-1", Name: "acme", ProviderType: hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_ANTHROPIC,
				BaseUrl: "https://api.example.invalid", SecretId: "s-1", ExtraHeadersJson: `{"x":"y"}`,
				IsEnabled: true, CreatedAt: timestamppb.New(created),
			}},
			NextPageToken: "next",
		},
		{
			Providers: []*hubv1.ModelProvider{{
				Id: "p-2", Name: "local", ProviderType: hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_OLLAMA,
				BaseUrl: "http://localhost:11434", IsEnabled: false,
			}},
		},
	}}
	client := newCatalogTestClient(t, stub, &notificationStub{})

	providers, err := client.ListModelProviders(context.Background(), "ws-1", false)
	if err != nil {
		t.Fatalf("ListModelProviders: %v", err)
	}
	if len(providers) != 2 {
		t.Fatalf("providers = %+v", providers)
	}
	if providers[0].ProviderType != "anthropic" || providers[1].ProviderType != "ollama" {
		t.Fatalf("types = %q/%q", providers[0].ProviderType, providers[1].ProviderType)
	}
	if providers[0].SecretID != "s-1" || !providers[0].IsEnabled || providers[1].IsEnabled {
		t.Fatalf("providers = %+v", providers)
	}
	if stub.providerReq.GetPageSize() != 200 {
		t.Fatalf("page size = %d", stub.providerReq.GetPageSize())
	}
}

func TestUpsertModelProviderAndModelMapEnumsAndPricing(t *testing.T) {
	stub := &catalogStub{
		upsertProviderResp: &hubv1.UpsertModelProviderResponse{Provider: &hubv1.ModelProvider{
			Id: "p-1", Name: "acme", ProviderType: hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_GOOGLE, IsEnabled: true,
		}},
		upsertModelResp: &hubv1.UpsertModelResponse{Model: &hubv1.Model{
			Id: "m-1", ProviderId: "p-1", ModelCode: "gemini", DisplayName: "Gemini",
			ContextWindow: 1000, MaxOutputTokens: 100, IsEnabled: true,
			PricingPer_1M: &hubv1.ModelPricing{InputUsd: "0.100000", OutputUsd: "0.200000"},
		}},
	}
	client := newCatalogTestClient(t, stub, &notificationStub{})

	provider, err := client.UpsertModelProvider(context.Background(), "ws-1", UpsertModelProviderInput{
		Name: "acme", ProviderType: "google", BaseURL: "https://g.example.invalid",
		SecretID: "s-1", ExtraHeadersJSON: `{"k":"v"}`, IsEnabled: true, IdempotencyKey: "key-1",
	})
	if err != nil {
		t.Fatalf("UpsertModelProvider: %v", err)
	}
	if provider.ProviderType != "google" {
		t.Fatalf("provider = %+v", provider)
	}
	if stub.upsertProviderReq.GetProviderType() != hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_GOOGLE ||
		stub.upsertProviderReq.GetSecretId() != "s-1" ||
		stub.upsertProviderReq.GetIdempotencyKey() != "key-1" {
		t.Fatalf("request = %+v", stub.upsertProviderReq)
	}

	model, err := client.UpsertModel(context.Background(), "ws-1", UpsertModelInput{
		ProviderID: "p-1", ModelCode: "gemini", DisplayName: "Gemini",
		ContextWindow: 1000, MaxOutputTokens: 100, CapabilitiesJSON: `{"vision":true}`,
		Pricing: ModelPricing{InputUSD: "0.1", OutputUSD: "0.2"}, IsEnabled: true,
	})
	if err != nil {
		t.Fatalf("UpsertModel: %v", err)
	}
	if model.Pricing.InputUSD != "0.100000" || model.Pricing.OutputUSD != "0.200000" {
		t.Fatalf("pricing = %+v", model.Pricing)
	}
	req := stub.upsertModelReq
	if req.GetPricingPer_1M().GetInputUsd() != "0.1" || req.GetCapabilitiesJson() != `{"vision":true}` {
		t.Fatalf("model request = %+v", req)
	}
}

func TestSecretMetadataMappingKeepsScopeAndNoPlaintext(t *testing.T) {
	expires := time.Unix(1_800_000_000, 0)
	stub := &catalogStub{secretResp: &hubv1.ListSecretsMetadataResponse{Secrets: []*hubv1.SecretMetadata{
		{
			Id: "s-1", WorkspaceId: "", Name: "global", SecretType: hubv1.SecretType_SECRET_TYPE_API_KEY,
			KeyVersion: "v1", AadVersion: 2, ExpiresAt: timestamppb.New(expires),
		},
		{
			Id: "s-2", WorkspaceId: "ws-1", Name: "workspace", SecretType: hubv1.SecretType_SECRET_TYPE_GIT_TOKEN,
			KeyVersion: "v1",
		},
	}}}
	client := newCatalogTestClient(t, stub, &notificationStub{})

	secrets, err := client.ListSecretsMetadata(context.Background(), "ws-1")
	if err != nil {
		t.Fatalf("ListSecretsMetadata: %v", err)
	}
	if len(secrets) != 2 {
		t.Fatalf("secrets = %+v", secrets)
	}
	if !secrets[0].IsGlobal() || secrets[1].IsGlobal() {
		t.Fatalf("scope = %+v", secrets)
	}
	if secrets[0].SecretType != "api_key" || secrets[0].KeyVersion != "v1" ||
		!secrets[0].ExpiresAt.Equal(expires) {
		t.Fatalf("secret = %+v", secrets[0])
	}
	if stub.secretReq.GetWorkspaceId() != "ws-1" {
		t.Fatalf("workspace request = %+v", stub.secretReq)
	}
}

func TestCreateSecretSendsPlaintextOnceAndDeleteScopes(t *testing.T) {
	stub := &catalogStub{
		createResp: &hubv1.CreateSecretResponse{Secret: &hubv1.SecretMetadata{
			Id: "s-new", WorkspaceId: "ws-1", Name: "token", SecretType: hubv1.SecretType_SECRET_TYPE_API_KEY,
		}},
		deleteOK: true,
	}
	client := newCatalogTestClient(t, stub, &notificationStub{})
	expiry := time.Unix(1_800_000_000, 0)
	meta, err := client.CreateSecret(context.Background(), "ws-1", CreateSecretInput{
		Name: "token", SecretType: "api_key", PlaintextValue: "super-secret", ExpiresAt: expiry,
	})
	if err != nil {
		t.Fatalf("CreateSecret: %v", err)
	}
	if meta.ID != "s-new" || meta.WorkspaceID != "ws-1" {
		t.Fatalf("meta = %+v", meta)
	}
	if stub.createReq.GetPlaintextValue() != "super-secret" ||
		!stub.createReq.GetExpiresAt().AsTime().Equal(expiry) {
		t.Fatalf("create request = %+v", stub.createReq)
	}
	deleted, err := client.DeleteSecret(context.Background(), "", "s-new", "key")
	if err != nil || !deleted {
		t.Fatalf("DeleteSecret = %v/%v", deleted, err)
	}
	if stub.deleteReq.GetWorkspaceId() != "" || stub.deleteReq.GetSecretId() != "s-new" {
		t.Fatalf("delete request = %+v", stub.deleteReq)
	}
}

func TestNotificationChannelsMapAndTestResult(t *testing.T) {
	created := time.Unix(1_700_000_000, 0)
	tested := time.Unix(1_700_000_100, 0)
	notification := &notificationStub{
		listResp: &notificationv1.ListChannelsResponse{Channels: []*authv1.NotificationChannel{{
			Id: "c-1", WorkspaceId: "ws-1", ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK,
			Name: "hooks", ConfigJson: `{"url":"https://example.invalid"}`, SecretId: "s-1",
			IsEnabled: true, CreatedAt: timestamppb.New(created),
		}}},
		createResp: &notificationv1.CreateChannelResponse{Channel: &authv1.NotificationChannel{
			Id: "c-2", WorkspaceId: "ws-1", ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY,
			Name: "ntfy",
		}},
		testResp: &notificationv1.TestChannelResponse{Delivered: true, TestedAt: timestamppb.New(tested)},
		deleteOK: true,
	}
	client := newCatalogTestClient(t, &catalogStub{}, notification)

	channels, err := client.ListNotificationChannels(context.Background(), "ws-1")
	if err != nil {
		t.Fatalf("ListNotificationChannels: %v", err)
	}
	if len(channels) != 1 || channels[0].ChannelType != "webhook" || channels[0].SecretID != "s-1" {
		t.Fatalf("channels = %+v", channels)
	}

	if _, err := client.CreateNotificationChannel(context.Background(), "ws-1", CreateNotificationChannelInput{
		ChannelType: "ntfy", Name: "ntfy", ConfigJSON: `{"url":"https://ntfy.example.invalid"}`, SecretPlaintext: "tok",
	}); err != nil {
		t.Fatalf("CreateNotificationChannel: %v", err)
	}
	if notification.createReq.GetChannelType() != authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY ||
		notification.createReq.GetSecretPlaintext() != "tok" {
		t.Fatalf("create request = %+v", notification.createReq)
	}

	result, err := client.TestNotificationChannel(context.Background(), "ws-1", "c-1", "title", "body")
	if err != nil {
		t.Fatalf("TestNotificationChannel: %v", err)
	}
	if !result.Delivered || !result.TestedAt.Equal(tested) {
		t.Fatalf("result = %+v", result)
	}
	if notification.testReq.GetChannelId() != "c-1" || notification.testReq.GetTitle() != "title" {
		t.Fatalf("test request = %+v", notification.testReq)
	}

	deleted, err := client.DeleteNotificationChannel(context.Background(), "ws-1", "c-1", "key")
	if err != nil || !deleted {
		t.Fatalf("DeleteNotificationChannel = %v/%v", deleted, err)
	}
}

func TestCatalogErrorMapping(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"permission", connect.NewError(connect.CodePermissionDenied, errors.New("owner or admin system_role required")), ErrPermissionDenied},
		{"json", connect.NewError(connect.CodeInvalidArgument, errors.New("config_json must be valid JSON")), ErrInvalidJSON},
		{"usd", connect.NewError(connect.CodeInvalidArgument, errors.New("invalid model pricing: input_usd")), ErrInvalidUSD},
		{"in use", connect.NewError(connect.CodeFailedPrecondition, errors.New("device endpoint is still referenced")), ErrDependentInUse},
		{"conflict", connect.NewError(connect.CodeAlreadyExists, errors.New("provider name already exists")), ErrConflict},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := newCatalogTestClient(t, &catalogStub{err: tc.err}, &notificationStub{})
			_, err := client.ListModelProviders(context.Background(), "ws-1", false)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}
