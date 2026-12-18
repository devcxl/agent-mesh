package gateway

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	"github.com/devcxl/agent-mesh/gen/proto/admin/v1/adminv1connect"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/gen/proto/auth/v1/authv1connect"
	notificationv1 "github.com/devcxl/agent-mesh/gen/proto/notification/v1"
	"github.com/devcxl/agent-mesh/gen/proto/notification/v1/notificationv1connect"
)

// NotificationServiceAdapter implements the unified notification.v1.NotificationService
// by delegating channel management to the approval/channel service and delivery
// queries to the admin service while preserving auth/RBAC headers.
type NotificationServiceAdapter struct {
	notificationv1connect.UnimplementedNotificationServiceHandler

	channels   authv1connect.NotificationChannelServiceHandler
	deliveries adminv1connect.AdminServiceHandler
}

var _ notificationv1connect.NotificationServiceHandler = (*NotificationServiceAdapter)(nil)

// NewNotificationServiceAdapter constructs a unified NotificationService handler.
func NewNotificationServiceAdapter(
	channels authv1connect.NotificationChannelServiceHandler,
	deliveries adminv1connect.AdminServiceHandler,
) *NotificationServiceAdapter {
	return &NotificationServiceAdapter{
		channels:   channels,
		deliveries: deliveries,
	}
}

func forwardRequest[T any](src http.Header, msg *T) *connect.Request[T] {
	req := connect.NewRequest(msg)
	for k, vals := range src {
		req.Header()[k] = append([]string(nil), vals...)
	}
	return req
}

func (a *NotificationServiceAdapter) CreateChannel(
	ctx context.Context,
	req *connect.Request[notificationv1.CreateChannelRequest],
) (*connect.Response[notificationv1.CreateChannelResponse], error) {
	if a.channels == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("notification channels not configured"))
	}
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	msg := req.Msg
	resp, err := a.channels.CreateNotificationChannel(ctx, forwardRequest(req.Header(), &authv1.CreateNotificationChannelRequest{
		WorkspaceId:     msg.GetWorkspaceId(),
		DeviceId:        msg.GetDeviceId(),
		ChannelType:     msg.GetChannelType(),
		Name:            msg.GetName(),
		ConfigJson:      msg.GetConfigJson(),
		Config:          msg.GetConfig(),
		SecretId:        msg.GetSecretId(),
		SecretPlaintext: msg.GetSecretPlaintext(),
		IsEnabled:       msg.GetIsEnabled(),
		IdempotencyKey:  msg.GetIdempotencyKey(),
	}))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&notificationv1.CreateChannelResponse{
		Channel: resp.Msg.GetChannel(),
	}), nil
}

func (a *NotificationServiceAdapter) ListChannels(
	ctx context.Context,
	req *connect.Request[notificationv1.ListChannelsRequest],
) (*connect.Response[notificationv1.ListChannelsResponse], error) {
	if a.channels == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("notification channels not configured"))
	}
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	resp, err := a.channels.ListNotificationChannels(ctx, forwardRequest(req.Header(), &authv1.ListNotificationChannelsRequest{
		WorkspaceId: req.Msg.GetWorkspaceId(),
	}))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&notificationv1.ListChannelsResponse{
		Channels: resp.Msg.GetChannels(),
	}), nil
}

func (a *NotificationServiceAdapter) DeleteChannel(
	ctx context.Context,
	req *connect.Request[notificationv1.DeleteChannelRequest],
) (*connect.Response[notificationv1.DeleteChannelResponse], error) {
	if a.channels == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("notification channels not configured"))
	}
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	resp, err := a.channels.DeleteNotificationChannel(ctx, forwardRequest(req.Header(), &authv1.DeleteNotificationChannelRequest{
		ChannelId:      req.Msg.GetChannelId(),
		IdempotencyKey: req.Msg.GetIdempotencyKey(),
	}))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&notificationv1.DeleteChannelResponse{
		Deleted: resp.Msg.GetDeleted(),
	}), nil
}

func (a *NotificationServiceAdapter) TestChannel(
	ctx context.Context,
	req *connect.Request[notificationv1.TestChannelRequest],
) (*connect.Response[notificationv1.TestChannelResponse], error) {
	if a.channels == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("notification channels not configured"))
	}
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	resp, err := a.channels.TestNotificationChannel(ctx, forwardRequest(req.Header(), &authv1.TestNotificationChannelRequest{
		ChannelId: req.Msg.GetChannelId(),
		Title:     req.Msg.GetTitle(),
		Body:      req.Msg.GetBody(),
	}))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&notificationv1.TestChannelResponse{
		Delivered:    resp.Msg.GetDelivered(),
		ErrorMessage: resp.Msg.GetErrorMessage(),
		TestedAt:     resp.Msg.GetTestedAt(),
	}), nil
}

func (a *NotificationServiceAdapter) ListDeliveries(
	ctx context.Context,
	req *connect.Request[notificationv1.ListDeliveriesRequest],
) (*connect.Response[notificationv1.ListDeliveriesResponse], error) {
	if a.deliveries == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("notification deliveries not configured"))
	}
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	msg := req.Msg
	resp, err := a.deliveries.ListNotificationDeliveries(ctx, forwardRequest(req.Header(), &adminv1.ListNotificationDeliveriesRequest{
		WorkspaceId: msg.GetWorkspaceId(),
		ChannelId:   msg.GetChannelId(),
		Status:      msg.GetStatus(),
		From:        msg.GetFrom(),
		To:          msg.GetTo(),
		Limit:       msg.GetLimit(),
		Offset:      msg.GetOffset(),
	}))
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&notificationv1.ListDeliveriesResponse{
		Deliveries: resp.Msg.GetDeliveries(),
		TotalCount: resp.Msg.GetTotalCount(),
	}), nil
}
