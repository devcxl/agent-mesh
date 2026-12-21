package notification

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	adminv1 "github.com/devcxl/agent-mesh/gen/proto/admin/v1"
	authv1 "github.com/devcxl/agent-mesh/gen/proto/auth/v1"
	notificationv1 "github.com/devcxl/agent-mesh/gen/proto/notification/v1"
	"github.com/devcxl/agent-mesh/gen/proto/notification/v1/notificationv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/connectx"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
	"github.com/devcxl/agent-mesh/internal/hub/vault"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	maxChannelNameLen = 128
	defaultPageLimit  = 50
	maxPageLimit      = 200
)

var ErrNilPool = errors.New("notification: database pool must not be nil")

// ChannelVault abstracts Vault secret encryption and decryption for notification channels.
type ChannelVault interface {
	EncryptAndStore(ctx context.Context, scope db.Scope, input vault.CreateSecretInput) (*vault.SecretMetadata, error)
	EncryptAndStoreSystem(ctx context.Context, input vault.CreateSecretInput) (*vault.SecretMetadata, error)
	DecryptSecretSystem(ctx context.Context, secretID uuid.UUID) (*vault.DecryptedSecret, error)
}

// CreateChannelParams holds parameters for Store.CreateNotificationChannel.
type CreateChannelParams struct {
	ChannelID       uuid.UUID
	UserID          uuid.UUID
	WorkspaceID     *uuid.UUID
	DeviceID        *uuid.UUID
	ChannelTypeDB   string
	Name            string
	ConfigJSON      []byte
	SecretID        *uuid.UUID
	SecretPlaintext string
	IsEnabled       bool
	IdempotencyKey  string
	RequestHash     string
}

// ListDeliveriesParams holds parameters for Store.ListNotificationDeliveries.
type ListDeliveriesParams struct {
	UserID      uuid.UUID
	WorkspaceID uuid.UUID
	ChannelID   *uuid.UUID
	Status      *string
	From        *time.Time
	To          *time.Time
	Limit       int32
	Offset      int32
}

// Store abstracts notification channel and delivery persistence.
type Store interface {
	CreateNotificationChannel(ctx context.Context, params CreateChannelParams, v ChannelVault) (*ChannelRecord, bool, error)
	ListNotificationChannels(ctx context.Context, userID uuid.UUID, filterWS *uuid.UUID) ([]ChannelRecord, error)
	DeleteNotificationChannel(ctx context.Context, userID uuid.UUID, scopeWS *uuid.UUID, channelID uuid.UUID) (bool, error)
	GetNotificationChannel(ctx context.Context, scope db.Scope, channelID uuid.UUID) (*ChannelRecord, error)
	ListNotificationDeliveries(ctx context.Context, params ListDeliveriesParams) ([]*adminv1.NotificationDelivery, int64, error)
}

// ServiceConfig configures the notification channel and delivery service.
type ServiceConfig struct {
	Pool           *pgxpool.Pool
	Store          Store // Optional override for unit tests; defaults to PostgreSQL RLS store using Pool.
	Vault          ChannelVault
	Notifier       NotificationDispatcher
	ScopeExtractor auth.ScopeExtractor
	Now            func() time.Time
	IdempotencyTTL time.Duration
}

// Service implements notificationv1connect.NotificationServiceHandler.
type Service struct {
	store          Store
	vault          ChannelVault
	notifier       NotificationDispatcher
	scopeExtractor auth.ScopeExtractor
	now            func() time.Time
	idempotencyTTL time.Duration
}

var _ notificationv1connect.NotificationServiceHandler = (*Service)(nil)

// NewService constructs a notification Service.
func NewService(cfg ServiceConfig) (*Service, error) {
	if cfg.Pool == nil && cfg.Store == nil {
		return nil, ErrNilPool
	}
	extractor := cfg.ScopeExtractor
	if extractor == nil {
		extractor = auth.ScopeFromContext
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	idemTTL := cfg.IdempotencyTTL
	if idemTTL <= 0 {
		idemTTL = idempotency.DefaultTTL
	}
	store := cfg.Store
	if store == nil {
		store = &pgxStore{
			pool:           cfg.Pool,
			now:            nowFn,
			idempotencyTTL: idemTTL,
		}
	}
	return &Service{
		store:          store,
		vault:          cfg.Vault,
		notifier:       cfg.Notifier,
		scopeExtractor: extractor,
		now:            nowFn,
		idempotencyTTL: idemTTL,
	}, nil
}

// CreateChannel registers a notification channel and encrypts secret_plaintext via Vault.
func (s *Service) CreateChannel(
	ctx context.Context,
	req *connect.Request[notificationv1.CreateChannelRequest],
) (*connect.Response[notificationv1.CreateChannelResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	msg := req.Msg

	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}
	if scope.UserID == nil || *scope.UserID == uuid.Nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("user authentication required for notification channels"))
	}
	userID := *scope.UserID

	var wsID *uuid.UUID
	if strings.TrimSpace(msg.GetWorkspaceId()) != "" {
		parsed, err := connectx.ParseNonNilUUID(msg.GetWorkspaceId(), "workspace_id")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		if scope.WorkspaceID != nil && *scope.WorkspaceID != parsed {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
		}
		wsID = &parsed
	} else if scope.WorkspaceID != nil {
		wsCopy := *scope.WorkspaceID
		wsID = &wsCopy
	}

	var deviceID *uuid.UUID
	if strings.TrimSpace(msg.GetDeviceId()) != "" {
		parsed, err := connectx.ParseNonNilUUID(msg.GetDeviceId(), "device_id")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		deviceID = &parsed
	}

	ctStr, err := channelTypeToDB(msg.GetChannelType())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	name := strings.TrimSpace(msg.GetName())
	if name == "" || len(name) > maxChannelNameLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("name must be 1..%d characters", maxChannelNameLen))
	}

	if err := idempotency.ValidateKey(msg.GetIdempotencyKey()); err != nil {
		return nil, err
	}

	rawCfg, err := ChannelConfigToJSON(msg.GetChannelType(), msg.GetConfig(), msg.GetConfigJson())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	cfgBytes := []byte("{}")
	if strings.TrimSpace(rawCfg) != "" {
		if !json.Valid([]byte(rawCfg)) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("config_json must be valid JSON"))
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(rawCfg), &obj); err != nil || obj == nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("config_json must be a JSON object"))
		}
		if err := validateChannelConfig(msg.GetChannelType(), obj); err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		cfgBytes = []byte(rawCfg)
	}

	var providedSecretID *uuid.UUID
	if strings.TrimSpace(msg.GetSecretId()) != "" {
		parsed, err := connectx.ParseNonNilUUID(msg.GetSecretId(), "secret_id")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		providedSecretID = &parsed
	}
	secretPlaintext := msg.GetSecretPlaintext()
	if providedSecretID != nil && secretPlaintext != "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("cannot specify both secret_id and secret_plaintext"))
	}
	if secretPlaintext != "" && s.vault == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("vault service is not configured"))
	}

	channelID := connectx.NewUUIDv7()
	reqHash := connectx.HashStrings(
		"CreateNotificationChannel",
		userID.String(),
		connectx.UUIDPtrString(wsID),
		connectx.UUIDPtrString(deviceID),
		ctStr,
		name,
		string(cfgBytes),
		connectx.UUIDPtrString(providedSecretID),
		strconv.FormatBool(msg.GetIsEnabled()),
	)

	rec, _, err := s.store.CreateNotificationChannel(ctx, CreateChannelParams{
		ChannelID:       channelID,
		UserID:          userID,
		WorkspaceID:     wsID,
		DeviceID:        deviceID,
		ChannelTypeDB:   ctStr,
		Name:            name,
		ConfigJSON:      cfgBytes,
		SecretID:        providedSecretID,
		SecretPlaintext: secretPlaintext,
		IsEnabled:       msg.GetIsEnabled(),
		IdempotencyKey:  msg.GetIdempotencyKey(),
		RequestHash:     reqHash,
	}, s.vault)
	if err != nil {
		return nil, mapPGToConnectError(err)
	}

	return connect.NewResponse(&notificationv1.CreateChannelResponse{
		Channel: rec.toProto(),
	}), nil
}

// ListChannels lists notification channels visible to the authenticated user (never returns secrets).
func (s *Service) ListChannels(
	ctx context.Context,
	req *connect.Request[notificationv1.ListChannelsRequest],
) (*connect.Response[notificationv1.ListChannelsResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}
	if scope.UserID == nil || *scope.UserID == uuid.Nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("user authentication required for notification channels"))
	}

	var filterWS *uuid.UUID
	if strings.TrimSpace(req.Msg.GetWorkspaceId()) != "" {
		parsed, err := connectx.ParseNonNilUUID(req.Msg.GetWorkspaceId(), "workspace_id")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		if scope.WorkspaceID != nil && *scope.WorkspaceID != parsed {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
		}
		filterWS = &parsed
	} else if scope.WorkspaceID != nil {
		wsCopy := *scope.WorkspaceID
		filterWS = &wsCopy
	}

	records, err := s.store.ListNotificationChannels(ctx, *scope.UserID, filterWS)
	if err != nil {
		return nil, mapPGToConnectError(err)
	}

	pbChannels := make([]*authv1.NotificationChannel, 0, len(records))
	for i := range records {
		pbChannels = append(pbChannels, records[i].toProto())
	}
	return connect.NewResponse(&notificationv1.ListChannelsResponse{
		Channels: pbChannels,
	}), nil
}

// DeleteChannel deletes an owned notification channel.
func (s *Service) DeleteChannel(
	ctx context.Context,
	req *connect.Request[notificationv1.DeleteChannelRequest],
) (*connect.Response[notificationv1.DeleteChannelResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}
	if scope.UserID == nil || *scope.UserID == uuid.Nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("user authentication required for notification channels"))
	}

	channelID, err := connectx.ParseNonNilUUID(req.Msg.GetChannelId(), "channel_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	deleted, err := s.store.DeleteNotificationChannel(ctx, *scope.UserID, scope.WorkspaceID, channelID)
	if err != nil {
		return nil, mapPGToConnectError(err)
	}

	return connect.NewResponse(&notificationv1.DeleteChannelResponse{
		Deleted: deleted,
	}), nil
}

// TestChannel sends a redacted test message through the specified notification channel.
func (s *Service) TestChannel(
	ctx context.Context,
	req *connect.Request[notificationv1.TestChannelRequest],
) (*connect.Response[notificationv1.TestChannelResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}
	if scope.UserID == nil || *scope.UserID == uuid.Nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("user authentication required for notification channels"))
	}

	channelID, err := connectx.ParseNonNilUUID(req.Msg.GetChannelId(), "channel_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if s.notifier == nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("notification dispatcher is not configured"))
	}

	rec, err := s.store.GetNotificationChannel(ctx, db.Scope{UserID: scope.UserID, WorkspaceID: scope.WorkspaceID}, channelID)
	if err != nil {
		return nil, mapPGToConnectError(err)
	}

	var secretPlain []byte
	if rec.SecretID != nil {
		if s.vault == nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("vault service is not configured"))
		}
		dec, err := s.vault.DecryptSecretSystem(ctx, *rec.SecretID)
		if err != nil {
			return nil, mapPGToConnectError(err)
		}
		secretPlain = dec.Plaintext
		defer clear(secretPlain)
	}

	wsStr := "global"
	if rec.WorkspaceID != nil {
		wsStr = rec.WorkspaceID.String()
	}
	title := strings.TrimSpace(req.Msg.GetTitle())
	if title == "" {
		title = "Agent-Mesh Test Notification"
	}
	body := strings.TrimSpace(req.Msg.GetBody())
	if body == "" {
		body = "Test notification from Agent-Mesh Hub"
	}
	deepLink := fmt.Sprintf("agentmesh://workspace/%s/task/test?approval=%s", wsStr, rec.ID.String())

	payload := SanitizePayload(NotificationPayload{
		EventType:   "notification.test",
		WorkspaceID: wsStr,
		Title:       title,
		Summary:     body,
		DeepLink:    deepLink,
		Timestamp:   s.now().UTC(),
	})

	sendErr := s.notifier.SendTestToChannel(ctx, *rec, secretPlain, payload)
	delivered := sendErr == nil
	var errMsg string
	if sendErr != nil {
		errMsg, _ = protocol.DefaultRedactor.RedactText(sendErr.Error())
	}

	return connect.NewResponse(&notificationv1.TestChannelResponse{
		Delivered:    delivered,
		ErrorMessage: errMsg,
		TestedAt:     timestamppb.New(s.now().UTC()),
	}), nil
}

// ListDeliveries returns durable delivery attempt history for one workspace.
func (s *Service) ListDeliveries(
	ctx context.Context,
	req *connect.Request[notificationv1.ListDeliveriesRequest],
) (*connect.Response[notificationv1.ListDeliveriesResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}
	if scope.UserID == nil || *scope.UserID == uuid.Nil {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("user authentication required"))
	}
	msg := req.Msg

	wsID, err := connectx.ParseNonNilUUID(msg.GetWorkspaceId(), "workspace_id")
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	if scope.WorkspaceID != nil && *scope.WorkspaceID != wsID {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
	}
	var channelID *uuid.UUID
	if strings.TrimSpace(msg.GetChannelId()) != "" {
		channelID, err = connectx.ParseOptionalUUID(msg.GetChannelId(), "channel_id")
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
	}
	status, err := deliveryStatusFilter(msg.GetStatus())
	if err != nil {
		return nil, err
	}
	from, to, err := parseDeliveryWindow(msg.GetFrom(), msg.GetTo())
	if err != nil {
		return nil, err
	}
	limit, offset, err := normalizePagination(msg.GetLimit(), msg.GetOffset())
	if err != nil {
		return nil, err
	}

	deliveries, total, err := s.store.ListNotificationDeliveries(ctx, ListDeliveriesParams{
		UserID:      *scope.UserID,
		WorkspaceID: wsID,
		ChannelID:   channelID,
		Status:      status,
		From:        from,
		To:          to,
		Limit:       limit,
		Offset:      offset,
	})
	if err != nil {
		return nil, mapPGToConnectError(err)
	}
	return connect.NewResponse(&notificationv1.ListDeliveriesResponse{
		Deliveries: deliveries,
		TotalCount: total,
	}), nil
}
