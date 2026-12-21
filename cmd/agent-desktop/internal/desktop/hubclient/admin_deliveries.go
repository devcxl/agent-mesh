package hubclient

import (
	"context"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	notificationv1 "github.com/devcxl/agent-mesh/gen/proto/notification/v1"
)

// Notification delivery status values mirror admin.v1.NotificationDeliveryStatus
// without leaking protobuf enums into the app. DeliveryStatusAll is the UI's
// no-filter value.
const (
	DeliveryStatusAll        = "all"
	DeliveryStatusPending    = "pending"
	DeliveryStatusSending    = "sending"
	DeliveryStatusDelivered  = "delivered"
	DeliveryStatusFailed     = "failed"
	DeliveryStatusDeadLetter = "dead_letter"
)

// NotificationDelivery is one durable delivery attempt. The Hub never projects
// channel config, endpoints, chat ids, email addresses, secrets, or message
// bodies; ErrorRedacted is already redacted and RecipientHint is masked.
type NotificationDelivery struct {
	ID              string
	ChannelID       string
	ChannelType     string
	ChannelName     string
	EventType       string
	ApprovalBatchID string
	ApprovalID      string
	Status          string
	Attempt         int32
	HTTPStatus      int32
	ErrorCode       string
	ErrorRedacted   string
	DurationMS      int32
	RecipientHint   string
	CreatedAt       time.Time
	FinishedAt      time.Time
}

// NotificationDeliveryPage is one page of ListNotificationDeliveries.
type NotificationDeliveryPage struct {
	Deliveries []NotificationDelivery
	Total      int64
}

// ListNotificationDeliveriesInput filters the delivery history.
type ListNotificationDeliveriesInput struct {
	WorkspaceID string
	ChannelID   string
	Status      string
	From        time.Time
	To          time.Time
	Limit       int32
	Offset      int32
}

// ListNotificationDeliveries pages the durable notification delivery history.
func (c *Client) ListNotificationDeliveries(ctx context.Context, in ListNotificationDeliveriesInput) (NotificationDeliveryPage, error) {
	if err := c.ensureFresh(ctx, false); err != nil {
		return NotificationDeliveryPage{}, err
	}
	status, err := deliveryStatusEnum(in.Status)
	if err != nil {
		return NotificationDeliveryPage{}, err
	}
	resp, err := call(ctx, c, func(ctx context.Context) (*connect.Response[notificationv1.ListDeliveriesResponse], error) {
		return c.notification.ListDeliveries(ctx, c.withAuth(connect.NewRequest(&notificationv1.ListDeliveriesRequest{
			WorkspaceId: strings.TrimSpace(in.WorkspaceID),
			ChannelId:   strings.TrimSpace(in.ChannelID),
			Status:      status,
			From:        optionalTimestamp(in.From),
			To:          optionalTimestamp(in.To),
			Limit:       in.Limit,
			Offset:      in.Offset,
		})))
	})
	if err != nil {
		return NotificationDeliveryPage{}, mapAdminError(err)
	}
	page := NotificationDeliveryPage{Total: resp.GetTotalCount()}
	for _, delivery := range resp.GetDeliveries() {
		page.Deliveries = append(page.Deliveries, notificationDeliveryFromProto(delivery))
	}
	return page, nil
}

func notificationDeliveryFromProto(delivery *adminv1.NotificationDelivery) NotificationDelivery {
	if delivery == nil {
		return NotificationDelivery{}
	}
	return NotificationDelivery{
		ID:              delivery.GetId(),
		ChannelID:       delivery.GetChannelId(),
		ChannelType:     normalizeEnum(delivery.GetChannelType().String(), "NOTIFICATION_CHANNEL_TYPE_"),
		ChannelName:     delivery.GetChannelName(),
		EventType:       delivery.GetEventType(),
		ApprovalBatchID: delivery.GetApprovalBatchId(),
		ApprovalID:      delivery.GetApprovalId(),
		Status:          normalizeEnum(delivery.GetStatus().String(), "NOTIFICATION_DELIVERY_STATUS_"),
		Attempt:         delivery.GetAttempt(),
		HTTPStatus:      delivery.GetHttpStatus(),
		ErrorCode:       delivery.GetErrorCode(),
		ErrorRedacted:   delivery.GetErrorRedacted(),
		DurationMS:      delivery.GetDurationMs(),
		RecipientHint:   delivery.GetRecipientHint(),
		CreatedAt:       timestampTime(delivery.GetCreatedAt()),
		FinishedAt:      timestampTime(delivery.GetFinishedAt()),
	}
}

func deliveryStatusEnum(status string) (adminv1.NotificationDeliveryStatus, error) {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "", DeliveryStatusAll:
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_UNSPECIFIED, nil
	case DeliveryStatusPending:
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_PENDING, nil
	case DeliveryStatusSending:
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_SENDING, nil
	case DeliveryStatusDelivered:
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_DELIVERED, nil
	case DeliveryStatusFailed:
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_FAILED, nil
	case DeliveryStatusDeadLetter:
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_DEAD_LETTER, nil
	default:
		return adminv1.NotificationDeliveryStatus_NOTIFICATION_DELIVERY_STATUS_UNSPECIFIED, fmt.Errorf("hubclient: unsupported delivery status %q", status)
	}
}
