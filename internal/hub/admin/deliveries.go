package admin

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	"github.com/devcxl/agent-mesh/internal/db"
)

// ListNotificationDeliveries returns durable delivery attempt history for one
// workspace. Any workspace member (including viewer) may read; the scoped
// transaction plus RLS keeps foreign rows out. The projection never contains
// channel config, endpoints, chat ids, email addresses, secrets, or payloads.
func (s *Service) ListNotificationDeliveries(
	ctx context.Context,
	req *connect.Request[adminv1.ListNotificationDeliveriesRequest],
) (*connect.Response[adminv1.ListNotificationDeliveriesResponse], error) {
	p, err := requireUserPrincipal(ctx)
	if err != nil {
		return nil, err
	}
	wsID, err := resolveWorkspaceID(p, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	channelID, err := parseOptionalUUID(req.Msg.GetChannelId())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid channel_id"))
	}
	status, err := deliveryStatusFilter(req.Msg.GetStatus())
	if err != nil {
		return nil, err
	}
	fromTime, toTime, err := parseAuditWindow(req.Msg.GetFrom(), req.Msg.GetTo())
	if err != nil {
		return nil, err
	}
	limit, offset, err := normalizePagination(req.Msg.GetLimit(), req.Msg.GetOffset())
	if err != nil {
		return nil, err
	}

	params := db.AdminListNotificationDeliveriesParams{
		WorkspaceID: pgUUID(wsID),
		ChannelID:   channelID,
		Status:      status,
		FromTs:      timePtrToPG(fromTime),
		ToTs:        timePtrToPG(toTime),
		PageLimit:   limit,
		PageOffset:  offset,
	}

	resp := &adminv1.ListNotificationDeliveriesResponse{}
	txErr := s.withAuditWorkspaceRead(ctx, *p.UserID, wsID, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		total, err := q.AdminCountNotificationDeliveries(ctx, db.AdminCountNotificationDeliveriesParams{
			WorkspaceID: params.WorkspaceID,
			ChannelID:   params.ChannelID,
			Status:      params.Status,
			FromTs:      params.FromTs,
			ToTs:        params.ToTs,
		})
		if err != nil {
			return fmt.Errorf("count notification deliveries: %w", err)
		}
		rows, err := q.AdminListNotificationDeliveries(ctx, params)
		if err != nil {
			return fmt.Errorf("list notification deliveries: %w", err)
		}
		deliveries := make([]*adminv1.NotificationDelivery, 0, len(rows))
		for _, row := range rows {
			deliveries = append(deliveries, notificationDeliveryFromRow(row))
		}
		resp.Deliveries = deliveries
		resp.TotalCount = total
		return nil
	})
	if txErr != nil {
		return nil, adminTxError(txErr, "list notification deliveries failed")
	}
	return connect.NewResponse(resp), nil
}

func deliveryStatusFilter(status adminv1.NotificationDeliveryStatus) (*string, error) {
	switch status {
	case adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_UNSPECIFIED:
		return nil, nil
	case adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_PENDING:
		v := "pending"
		return &v, nil
	case adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_SENDING:
		v := "sending"
		return &v, nil
	case adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_DELIVERED:
		v := "delivered"
		return &v, nil
	case adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_FAILED:
		v := "failed"
		return &v, nil
	case adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_DEAD_LETTER:
		v := "dead_letter"
		return &v, nil
	default:
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("unsupported delivery status %s", status))
	}
}

func notificationDeliveryFromRow(row db.AdminListNotificationDeliveriesRow) *adminv1.NotificationDelivery {
	return &adminv1.NotificationDelivery{
		Id:              pgUUIDString(row.ID),
		ChannelId:       pgUUIDString(row.ChannelID),
		ChannelType:     notificationChannelTypeFromDB(row.ChannelType),
		ChannelName:     row.ChannelName,
		EventType:       row.EventType,
		ApprovalBatchId: pgUUIDString(row.ApprovalBatchID),
		ApprovalId:      pgUUIDString(row.ApprovalID),
		Status:          notificationDeliveryStatusFromDB(row.Status),
		Attempt:         int32(row.Attempt),
		HttpStatus:      row.HttpStatus,
		ErrorCode:       row.ErrorCode,
		ErrorRedacted:   row.ErrorRedacted,
		DurationMs:      row.DurationMs,
		RecipientHint:   row.RecipientHint,
		CreatedAt:       timestampOrNil(row.CreatedAt),
		FinishedAt:      timestampOrNil(row.FinishedAt),
	}
}

func notificationDeliveryStatusFromDB(status string) adminv1.NotificationDeliveryStatus {
	switch strings.TrimSpace(status) {
	case "pending":
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_PENDING
	case "sending":
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_SENDING
	case "delivered":
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_DELIVERED
	case "failed":
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_FAILED
	case "dead_letter":
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_DEAD_LETTER
	default:
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_UNSPECIFIED
	}
}

func notificationChannelTypeFromDB(channelType string) authv1.NotificationChannelType {
	switch strings.TrimSpace(channelType) {
	case "web_push":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEB_PUSH
	case "webhook":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WEBHOOK
	case "ntfy":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_NTFY
	case "bark":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_BARK
	case "telegram":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_TELEGRAM
	case "slack":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_SLACK
	case "feishu":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_FEISHU
	case "wecom":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_WECOM
	case "email":
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_EMAIL
	default:
		return authv1.NotificationChannelType_NOTIFICATION_CHANNEL_TYPE_UNSPECIFIED
	}
}
