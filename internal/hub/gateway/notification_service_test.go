package gateway

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/gen/proto/admin/v1/adminv1connect"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
	notificationv1 "github.com/devcxl/agent-mesh/gen/proto/notification/v1"
)

type stubChannelSvc struct {
	authv1connect.UnimplementedNotificationChannelServiceHandler
	lastHeader string
	created    *authv1.CreateNotificationChannelRequest
}

func (s *stubChannelSvc) CreateNotificationChannel(_ context.Context, req *connect.Request[authv1.CreateNotificationChannelRequest]) (*connect.Response[authv1.CreateNotificationChannelResponse], error) {
	s.lastHeader = req.Header().Get("X-Workspace-Id")
	s.created = req.Msg
	return connect.NewResponse(&authv1.CreateNotificationChannelResponse{
		Channel: &authv1.NotificationChannel{
			Id:          "ch-1",
			WorkspaceId: req.Msg.GetWorkspaceId(),
			Name:        req.Msg.GetName(),
			ChannelType: req.Msg.GetChannelType(),
			Config:      req.Msg.GetConfig(),
		},
	}), nil
}

func (s *stubChannelSvc) ListNotificationChannels(_ context.Context, _ *connect.Request[authv1.ListNotificationChannelsRequest]) (*connect.Response[authv1.ListNotificationChannelsResponse], error) {
	return connect.NewResponse(&authv1.ListNotificationChannelsResponse{
		Channels: []*authv1.NotificationChannel{{Id: "ch-1"}},
	}), nil
}

func (s *stubChannelSvc) DeleteNotificationChannel(_ context.Context, _ *connect.Request[authv1.DeleteNotificationChannelRequest]) (*connect.Response[authv1.DeleteNotificationChannelResponse], error) {
	return connect.NewResponse(&authv1.DeleteNotificationChannelResponse{Deleted: true}), nil
}

func (s *stubChannelSvc) TestNotificationChannel(_ context.Context, _ *connect.Request[authv1.TestNotificationChannelRequest]) (*connect.Response[authv1.TestNotificationChannelResponse], error) {
	return connect.NewResponse(&authv1.TestNotificationChannelResponse{Delivered: true}), nil
}

type stubDeliveryAdminSvc struct {
	adminv1connect.UnimplementedAdminServiceHandler
	lastWS string
}

func (s *stubDeliveryAdminSvc) ListNotificationDeliveries(_ context.Context, req *connect.Request[adminv1.ListNotificationDeliveriesRequest]) (*connect.Response[adminv1.ListNotificationDeliveriesResponse], error) {
	s.lastWS = req.Msg.GetWorkspaceId()
	return connect.NewResponse(&adminv1.ListNotificationDeliveriesResponse{
		Deliveries: []*adminv1.NotificationDelivery{{Id: "del-1"}},
		TotalCount: 1,
	}), nil
}

func TestNotificationServiceAdapterDelegatesAndForwardsHeaders(t *testing.T) {
	ch := &stubChannelSvc{}
	del := &stubDeliveryAdminSvc{}
	adapter := NewNotificationServiceAdapter(ch, del)

	req := connect.NewRequest(&notificationv1.CreateChannelRequest{
		WorkspaceId: "ws-1",
		ChannelType: authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK,
		Name:        "ops-hook",
		Config: &authv1.NotificationChannelConfig{
			Config: &authv1.NotificationChannelConfig_Webhook{
				Webhook: &authv1.WebhookChannelConfig{Url: "https://hooks.example.invalid"},
			},
		},
	})
	req.Header().Set("X-Workspace-Id", "ws-1")

	created, err := adapter.CreateChannel(context.Background(), req)
	if err != nil {
		t.Fatalf("CreateChannel: %v", err)
	}
	if ch.lastHeader != "ws-1" || created.Msg.GetChannel().GetId() != "ch-1" {
		t.Fatalf("unexpected create delegation: header=%q channel=%+v", ch.lastHeader, created.Msg.GetChannel())
	}

	listed, err := adapter.ListChannels(context.Background(), connect.NewRequest(&notificationv1.ListChannelsRequest{WorkspaceId: "ws-1"}))
	if err != nil || len(listed.Msg.GetChannels()) != 1 {
		t.Fatalf("ListChannels = %+v, %v", listed, err)
	}

	tested, err := adapter.TestChannel(context.Background(), connect.NewRequest(&notificationv1.TestChannelRequest{ChannelId: "ch-1"}))
	if err != nil || !tested.Msg.GetDelivered() {
		t.Fatalf("TestChannel = %+v, %v", tested, err)
	}

	deliveries, err := adapter.ListDeliveries(context.Background(), connect.NewRequest(&notificationv1.ListDeliveriesRequest{WorkspaceId: "ws-1"}))
	if err != nil || del.lastWS != "ws-1" || deliveries.Msg.GetTotalCount() != 1 {
		t.Fatalf("ListDeliveries = %+v, %v", deliveries, err)
	}

	deleted, err := adapter.DeleteChannel(context.Background(), connect.NewRequest(&notificationv1.DeleteChannelRequest{ChannelId: "ch-1"}))
	if err != nil || !deleted.Msg.GetDeleted() {
		t.Fatalf("DeleteChannel = %+v, %v", deleted, err)
	}
}
