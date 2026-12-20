package catalog

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/audit"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	maxProviderNameLen = 64
	maxModelCodeLen    = 128
	maxDisplayNameLen  = 128

	defaultCatalogPageSize = 50
	maxCatalogPageSize     = 200
	// maxNumeric18Scale6Micros is the maximum integer micro-dollar value representable in NUMERIC(18,6):
	// 999,999,999,999.999999 USD = 999_999_999_999_999_999 micro-dollars.
	maxNumeric18Scale6Micros protocol.USDAmount = 999_999_999_999_999_999
)

var (
	ErrNilPool                = errors.New("catalog: database pool must not be nil")
	ErrPermissionDenied       = errors.New("catalog: permission denied")
	ErrProviderNotFound       = errors.New("catalog: model provider not found")
	ErrProviderNameConflict   = errors.New("catalog: model provider name already exists")
	ErrInvalidProvider        = errors.New("catalog: invalid model provider input")
	ErrInvalidProviderTarget  = errors.New("catalog: provider requires base_url or device_endpoint_id")
	ErrDeviceEndpointInUse    = errors.New("catalog: device endpoint is referenced by a model provider")
	ErrDeviceEndpointNotFound = errors.New("catalog: device endpoint not found")
	ErrSecretNotFound         = errors.New("catalog: referenced secret not found")
	ErrCrossWorkspaceSecret   = errors.New("catalog: model provider secret_id must reference a global secret")
	ErrModelNotFound          = errors.New("catalog: model not found")
	ErrModelCodeConflict      = errors.New("catalog: model_code already exists for provider")
	ErrInvalidModel           = errors.New("catalog: invalid model input")
	ErrInvalidPricing         = errors.New("catalog: invalid model pricing")
)

// ScopeExtractor retrieves the authenticated db.Scope from a request context.
type ScopeExtractor func(ctx context.Context) (db.Scope, bool)

type scopeCtxKey struct{}

// WithScope attaches a db.Scope to ctx for handlers and tests.
func WithScope(ctx context.Context, scope db.Scope) context.Context {
	return context.WithValue(ctx, scopeCtxKey{}, scope)
}

// ScopeFromContext extracts a db.Scope previously attached via WithScope.
func ScopeFromContext(ctx context.Context) (db.Scope, bool) {
	scope, ok := ctx.Value(scopeCtxKey{}).(db.Scope)
	return scope, ok
}

// ServiceOption configures a catalog Service.
type ServiceOption func(*Service)

// WithScopeExtractor overrides how db.Scope is extracted from incoming RPC contexts.
func WithScopeExtractor(fn ScopeExtractor) ServiceOption {
	return func(s *Service) {
		if fn != nil {
			s.scopeExtractor = fn
		}
	}
}

// ModelPricingMicros holds fixed-point USD per 1M tokens in micro-dollars (zero float64).
type ModelPricingMicros struct {
	InputUSD      protocol.USDAmount
	OutputUSD     protocol.USDAmount
	CacheReadUSD  protocol.USDAmount
	CacheWriteUSD protocol.USDAmount
}

// ModelProviderInput describes parameters for UpsertProvider.
type ModelProviderInput struct {
	ID               uuid.UUID
	WorkspaceID      *uuid.UUID
	Name             string
	ProviderType     string
	BaseURL          string
	SecretID         *uuid.UUID
	DeviceEndpointID *uuid.UUID
	ExtraHeadersJSON string
	IsEnabled        bool
}

// ModelProviderRecord is the persisted model_providers row (never contains secret plaintext).
type ModelProviderRecord struct {
	ID               uuid.UUID  `json:"id"`
	WorkspaceID      *uuid.UUID `json:"workspace_id,omitempty"`
	Name             string     `json:"name"`
	ProviderType     string     `json:"provider_type"`
	BaseURL          *string    `json:"base_url,omitempty"`
	SecretID         *uuid.UUID `json:"secret_id,omitempty"`
	DeviceEndpointID *uuid.UUID `json:"device_endpoint_id,omitempty"`
	ExtraHeadersJSON []byte     `json:"extra_headers"`
	IsEnabled        bool       `json:"is_enabled"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// ModelInput describes parameters for UpsertModelRecord.
type ModelInput struct {
	ID               uuid.UUID
	ProviderID       uuid.UUID
	ModelCode        string
	DisplayName      string
	ContextWindow    int32
	MaxOutputTokens  int32
	CapabilitiesJSON string
	Pricing          ModelPricingMicros
	IsEnabled        bool
}

// ModelRecord is the persisted models row.
type ModelRecord struct {
	ID               uuid.UUID          `json:"id"`
	WorkspaceID      *uuid.UUID         `json:"workspace_id,omitempty"`
	ProviderID       uuid.UUID          `json:"provider_id"`
	ModelCode        string             `json:"model_code"`
	DisplayName      string             `json:"display_name"`
	ContextWindow    int32              `json:"context_window"`
	MaxOutputTokens  int32              `json:"max_output_tokens"`
	CapabilitiesJSON []byte             `json:"capabilities"`
	Pricing          ModelPricingMicros `json:"pricing_per_1m"`
	IsEnabled        bool               `json:"is_enabled"`
	CreatedAt        time.Time          `json:"created_at"`
	UpdatedAt        time.Time          `json:"updated_at"`
}

// Service manages model_providers and models CRUD and implements the catalog RPCs of VaultService.
type Service struct {
	pool           *pgxpool.Pool
	scopeExtractor ScopeExtractor
}

// NewService constructs a catalog Service backed by pool.
func NewService(pool *pgxpool.Pool, opts ...ServiceOption) (*Service, error) {
	if pool == nil {
		return nil, ErrNilPool
	}
	s := &Service{
		pool:           pool,
		scopeExtractor: ScopeFromContext,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

// UpsertProvider creates or updates a model_providers row inside db.WithSystemTx.
// ExtraHeadersJSON and BaseURL are passed through protocol.DefaultRedactor before persistence,
// and secret_id is stored strictly as a UUID reference (never plaintext).
func (s *Service) UpsertProvider(ctx context.Context, input ModelProviderInput) (*ModelProviderRecord, error) {
	prepared, err := prepareProviderInput(input)
	if err != nil {
		return nil, err
	}

	var rec *ModelProviderRecord
	err = db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		rec, err = upsertProviderTx(ctx, tx, prepared)
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Event{
			Source:       audit.SourceCatalog,
			EventType:    "catalog.provider_upserted",
			ResourceType: "model_provider",
			ResourceID:   &rec.ID,
			Summary:      "model provider upserted: " + rec.Name,
			Payload:      map[string]any{"name": rec.Name, "provider_type": rec.ProviderType, "is_enabled": rec.IsEnabled},
			SourceID:     rec.ID.String(),
		})
	})
	if err != nil {
		return nil, MapPGError(err)
	}
	return rec, nil
}

// GetProvider retrieves a model provider by ID inside db.WithSystemTx.
func (s *Service) GetProvider(ctx context.Context, id uuid.UUID) (*ModelProviderRecord, error) {
	if id == uuid.Nil {
		return nil, fmt.Errorf("%w: provider id must not be nil", ErrInvalidProvider)
	}

	var rec *ModelProviderRecord
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		rec, err = getProviderTx(ctx, tx, id)
		return err
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrProviderNotFound
		}
		return nil, MapPGError(err)
	}
	return rec, nil
}

// ListProviders lists model providers inside db.WithSystemTx.
func (s *Service) ListProviders(ctx context.Context, enabledOnly bool) ([]ModelProviderRecord, error) {
	var items []ModelProviderRecord
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		items, err = listProvidersPageTx(ctx, tx, nil, true, enabledOnly, nil, 0, nil)
		return err
	})
	if err != nil {
		return nil, MapPGError(err)
	}
	return items, nil
}

// DeleteProvider deletes a model provider by ID inside db.WithSystemTx.
// The proto RPC DeleteModelProvider enforces admin authorization and
// idempotency before calling into this same SQL.
func (s *Service) DeleteProvider(ctx context.Context, id uuid.UUID) (bool, error) {
	if id == uuid.Nil {
		return false, fmt.Errorf("%w: provider id must not be nil", ErrInvalidProvider)
	}
	var deleted bool
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, id)
		if err != nil {
			return err
		}
		deleted = tag.RowsAffected() > 0
		if deleted {
			idCopy := id
			return audit.RecordTx(ctx, tx, audit.Event{
				Source:       audit.SourceCatalog,
				EventType:    "catalog.provider_deleted",
				ResourceType: "model_provider",
				ResourceID:   &idCopy,
				Summary:      "model provider deleted",
				SourceID:     id.String(),
			})
		}
		return nil
	})
	if err != nil {
		return false, MapPGError(err)
	}
	return deleted, nil
}

// UpsertModelRecord creates or updates a models row inside db.WithSystemTx.
func (s *Service) UpsertModelRecord(ctx context.Context, input ModelInput) (*ModelRecord, error) {
	prepared, err := prepareModelInput(input)
	if err != nil {
		return nil, err
	}

	var rec *ModelRecord
	err = db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		rec, err = upsertModelTx(ctx, tx, prepared)
		if err != nil {
			return err
		}
		return audit.RecordTx(ctx, tx, audit.Event{
			Source:       audit.SourceCatalog,
			EventType:    "catalog.model_upserted",
			ResourceType: "model",
			ResourceID:   &rec.ID,
			Summary:      "model upserted: " + rec.ModelCode,
			Payload:      map[string]any{"model_code": rec.ModelCode, "provider_id": rec.ProviderID.String(), "is_enabled": rec.IsEnabled},
			SourceID:     rec.ID.String(),
		})
	})
	if err != nil {
		return nil, MapPGError(err)
	}
	return rec, nil
}

// GetModel retrieves a model by ID inside db.WithSystemTx.
func (s *Service) GetModel(ctx context.Context, id uuid.UUID) (*ModelRecord, error) {
	if id == uuid.Nil {
		return nil, fmt.Errorf("%w: model id must not be nil", ErrInvalidModel)
	}

	var rec *ModelRecord
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		rec, err = getModelTx(ctx, tx, id)
		return err
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrModelNotFound
		}
		return nil, MapPGError(err)
	}
	return rec, nil
}

// ListModelRecords lists models (optionally filtered by providerID) inside db.WithSystemTx.
func (s *Service) ListModelRecords(ctx context.Context, providerID *uuid.UUID, enabledOnly bool) ([]ModelRecord, error) {
	if providerID != nil && *providerID == uuid.Nil {
		return nil, fmt.Errorf("%w: provider_id must not be nil UUID", ErrInvalidModel)
	}
	var items []ModelRecord
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		items, err = listModelsPageTx(ctx, tx, nil, true, providerID, enabledOnly, nil, 0, nil)
		return err
	})
	if err != nil {
		return nil, MapPGError(err)
	}
	return items, nil
}

// DeleteModelRecord deletes a model by ID inside db.WithSystemTx. The proto RPC
// DeleteModel adds admin authorization and idempotency around the same SQL.
func (s *Service) DeleteModelRecord(ctx context.Context, id uuid.UUID) (bool, error) {
	if id == uuid.Nil {
		return false, fmt.Errorf("%w: model id must not be nil", ErrInvalidModel)
	}
	var deleted bool
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM models WHERE id = $1`, id)
		if err != nil {
			return err
		}
		deleted = tag.RowsAffected() > 0
		if deleted {
			idCopy := id
			return audit.RecordTx(ctx, tx, audit.Event{
				Source:       audit.SourceCatalog,
				EventType:    "catalog.model_deleted",
				ResourceType: "model",
				ResourceID:   &idCopy,
				Summary:      "model deleted",
				SourceID:     id.String(),
			})
		}
		return nil
	})
	if err != nil {
		return false, MapPGError(err)
	}
	return deleted, nil
}

// UpsertModelProvider implements the catalog RPC of hub.v1.VaultService.
func (s *Service) UpsertModelProvider(ctx context.Context, req *connect.Request[hubv1.UpsertModelProviderRequest]) (*connect.Response[hubv1.UpsertModelProviderResponse], error) {
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}
	ctx = audit.WithActor(ctx, audit.Actor{Type: audit.ActorUser, UserID: scope.UserID})

	msg := req.Msg
	idemKey := strings.TrimSpace(msg.GetIdempotencyKey())
	if len(idemKey) > idempotency.MaxKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("idempotency_key exceeds %d characters", idempotency.MaxKeyLen))
	}

	targetWS, err := parseCatalogWorkspaceScope(scope, msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	var id uuid.UUID
	if msg.GetId() != "" {
		parsed, err := uuid.Parse(msg.GetId())
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid provider id"))
		}
		id = parsed
	}

	providerType, err := protoProviderTypeToDB(msg.GetProviderType())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	var secretID *uuid.UUID
	if msg.GetSecretId() != "" {
		parsed, err := uuid.Parse(msg.GetSecretId())
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid secret_id"))
		}
		secretID = &parsed
	}

	var endpointID *uuid.UUID
	if msg.GetDeviceEndpointId() != "" {
		parsed, err := uuid.Parse(msg.GetDeviceEndpointId())
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid device_endpoint_id"))
		}
		endpointID = &parsed
	}

	extraHeadersJSON, err := extraHeadersJSONFromRequest(msg.GetExtraHeaders(), msg.GetExtraHeadersJson())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	prepared, err := prepareProviderInput(ModelProviderInput{
		ID:               id,
		WorkspaceID:      targetWS,
		Name:             msg.GetName(),
		ProviderType:     providerType,
		BaseURL:          msg.GetBaseUrl(),
		SecretID:         secretID,
		DeviceEndpointID: endpointID,
		ExtraHeadersJSON: extraHeadersJSON,
		IsEnabled:        msg.GetIsEnabled(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}

	var respProto *hubv1.UpsertModelProviderResponse
	err = s.withCatalogWriteTx(ctx, scope, targetWS, func(ctx context.Context, tx pgx.Tx) error {
		if idemKey != "" {
			var replay hubv1.UpsertModelProviderResponse
			hit, err := idempotency.AcquireOptional(ctx, tx, targetWS, idemKey,
				"catalog.UpsertModelProvider", msg, &replay, time.Now().UTC(), idempotency.DefaultTTL)
			if err != nil {
				return err
			}
			if hit {
				respProto = &replay
				return nil
			}
		}
		rec, err := upsertProviderTx(ctx, tx, prepared)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrProviderNotFound
			}
			return err
		}
		respProto = &hubv1.UpsertModelProviderResponse{
			Provider: providerRecordToProto(rec),
		}
		if err := audit.RecordTx(ctx, tx, audit.Event{
			WorkspaceID:  rec.WorkspaceID,
			Source:       audit.SourceCatalog,
			EventType:    "catalog.provider_upserted",
			ResourceType: "model_provider",
			ResourceID:   &rec.ID,
			Summary:      "model provider upserted: " + rec.Name,
			Payload:      map[string]any{"name": rec.Name, "provider_type": rec.ProviderType, "is_enabled": rec.IsEnabled, "workspace_id": uuidPtrString(rec.WorkspaceID)},
			SourceID:     rec.ID.String(),
		}); err != nil {
			return err
		}
		if idemKey != "" {
			payload, err := protojson.Marshal(respProto)
			if err != nil {
				return err
			}
			return idempotency.CompletePayloadOptional(ctx, tx, targetWS, idemKey, payload)
		}
		return nil
	})
	if err != nil {
		return nil, ToConnectError(MapPGError(err))
	}

	return connect.NewResponse(respProto), nil
}

// ListModelProviders implements the catalog RPC of hub.v1.VaultService.
func (s *Service) ListModelProviders(ctx context.Context, req *connect.Request[hubv1.ListModelProvidersRequest]) (*connect.Response[hubv1.ListModelProvidersResponse], error) {
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}

	reqWS, err := parseCatalogWorkspaceScope(scope, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	filterWS := reqWS
	if filterWS == nil {
		filterWS = scope.WorkspaceID
	}
	includeGlobal := true
	if req.Msg.IncludeGlobal != nil {
		includeGlobal = req.Msg.GetIncludeGlobal()
	}

	pageSize := int(req.Msg.GetPageSize())
	if pageSize < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("page_size must be non-negative"))
	}
	if pageSize == 0 {
		pageSize = defaultCatalogPageSize
	}
	if pageSize > maxCatalogPageSize {
		pageSize = maxCatalogPageSize
	}
	var cursor *providerCursor
	if token := strings.TrimSpace(req.Msg.GetPageToken()); token != "" {
		parts, err := decodeCatalogCursor(token, 2)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
		}
		id, err := uuid.Parse(parts[1])
		if err != nil || id == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
		}
		cursor = &providerCursor{Name: parts[0], ID: id}
	}

	var items []ModelProviderRecord
	readScope := scope
	if readScope.WorkspaceID == nil && reqWS != nil {
		readScope.WorkspaceID = reqWS
	}
	deviceFilter := catalogDeviceFilter(scope)
	err = s.withCatalogReadTx(ctx, readScope, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		items, err = listProvidersPageTx(ctx, tx, filterWS, includeGlobal, req.Msg.GetEnabledOnly(), cursor, pageSize+1, deviceFilter)
		return err
	})
	if err != nil {
		return nil, ToConnectError(MapPGError(err))
	}

	nextToken := ""
	if len(items) > pageSize {
		items = items[:pageSize]
		last := items[len(items)-1]
		nextToken = encodeCatalogCursor(last.Name, last.ID.String())
	}
	pbItems := make([]*hubv1.ModelProvider, 0, len(items))
	for i := range items {
		pbItems = append(pbItems, providerRecordToProto(&items[i]))
	}
	return connect.NewResponse(&hubv1.ListModelProvidersResponse{
		Providers:     pbItems,
		NextPageToken: nextToken,
	}), nil
}

// UpsertModel implements the catalog RPC of hub.v1.VaultService.
func (s *Service) UpsertModel(ctx context.Context, req *connect.Request[hubv1.UpsertModelRequest]) (*connect.Response[hubv1.UpsertModelResponse], error) {
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}
	ctx = audit.WithActor(ctx, audit.Actor{Type: audit.ActorUser, UserID: scope.UserID})

	msg := req.Msg
	idemKey := strings.TrimSpace(msg.GetIdempotencyKey())
	if len(idemKey) > idempotency.MaxKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("idempotency_key exceeds %d characters", idempotency.MaxKeyLen))
	}
	reqWS, err := parseCatalogWorkspaceScope(scope, msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	var id uuid.UUID
	if msg.GetId() != "" {
		parsed, err := uuid.Parse(msg.GetId())
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid model id"))
		}
		id = parsed
	}

	providerID, err := uuid.Parse(msg.GetProviderId())
	if err != nil || providerID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid provider_id"))
	}

	pricing, err := ParseModelPricing(msg.GetPricingPer_1M())
	if err != nil {
		return nil, ToConnectError(err)
	}

	capsJSON, err := capabilitiesJSONFromRequest(msg.GetCapabilities(), msg.GetCapabilitiesJson())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}
	prepared, err := prepareModelInput(ModelInput{
		ID:               id,
		ProviderID:       providerID,
		ModelCode:        msg.GetModelCode(),
		DisplayName:      msg.GetDisplayName(),
		ContextWindow:    msg.GetContextWindow(),
		MaxOutputTokens:  msg.GetMaxOutputTokens(),
		CapabilitiesJSON: capsJSON,
		Pricing:          pricing,
		IsEnabled:        msg.GetIsEnabled(),
	})
	if err != nil {
		return nil, ToConnectError(err)
	}

	probeWS := reqWS
	if probeWS == nil {
		probeWS = scope.WorkspaceID
	}

	var respProto *hubv1.UpsertModelResponse
	err = s.withCatalogWriteTx(ctx, scope, probeWS, func(ctx context.Context, tx pgx.Tx) error {
		var provWS *uuid.UUID
		if err := tx.QueryRow(ctx, `SELECT workspace_id FROM model_providers WHERE id = $1`, providerID).Scan(&provWS); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrProviderNotFound
			}
			return err
		}
		if reqWS != nil && (provWS == nil || *provWS != *reqWS) {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("provider belongs to a different workspace"))
		}
		if provWS == nil {
			if err := requireSystemAdminTx(ctx, tx, scope); err != nil {
				return err
			}
		}
		if idemKey != "" {
			var replay hubv1.UpsertModelResponse
			hit, err := idempotency.AcquireOptional(ctx, tx, provWS, idemKey,
				"catalog.UpsertModel", msg, &replay, time.Now().UTC(), idempotency.DefaultTTL)
			if err != nil {
				return err
			}
			if hit {
				respProto = &replay
				return nil
			}
		}
		rec, err := upsertModelTx(ctx, tx, prepared)
		if err != nil {
			return err
		}
		pbModel, err := modelRecordToProto(rec)
		if err != nil {
			return err
		}
		respProto = &hubv1.UpsertModelResponse{Model: pbModel}
		if err := audit.RecordTx(ctx, tx, audit.Event{
			WorkspaceID:  rec.WorkspaceID,
			Source:       audit.SourceCatalog,
			EventType:    "catalog.model_upserted",
			ResourceType: "model",
			ResourceID:   &rec.ID,
			Summary:      "model upserted: " + rec.ModelCode,
			Payload:      map[string]any{"model_code": rec.ModelCode, "provider_id": rec.ProviderID.String(), "is_enabled": rec.IsEnabled, "workspace_id": uuidPtrString(rec.WorkspaceID)},
			SourceID:     rec.ID.String(),
		}); err != nil {
			return err
		}
		if idemKey != "" {
			payload, err := protojson.Marshal(respProto)
			if err != nil {
				return err
			}
			return idempotency.CompletePayloadOptional(ctx, tx, provWS, idemKey, payload)
		}
		return nil
	})
	if err != nil {
		return nil, ToConnectError(MapPGError(err))
	}
	return connect.NewResponse(respProto), nil
}

// ListModels implements the catalog RPC of hub.v1.VaultService.
func (s *Service) ListModels(ctx context.Context, req *connect.Request[hubv1.ListModelsRequest]) (*connect.Response[hubv1.ListModelsResponse], error) {
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}

	reqWS, err := parseCatalogWorkspaceScope(scope, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	filterWS := reqWS
	if filterWS == nil {
		filterWS = scope.WorkspaceID
	}
	includeGlobal := true
	if req.Msg.IncludeGlobal != nil {
		includeGlobal = req.Msg.GetIncludeGlobal()
	}

	var providerID *uuid.UUID
	if req.Msg.GetProviderId() != "" {
		parsed, err := uuid.Parse(req.Msg.GetProviderId())
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid provider_id"))
		}
		providerID = &parsed
	}

	pageSize := int(req.Msg.GetPageSize())
	if pageSize < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("page_size must be non-negative"))
	}
	if pageSize == 0 {
		pageSize = defaultCatalogPageSize
	}
	if pageSize > maxCatalogPageSize {
		pageSize = maxCatalogPageSize
	}
	var cursor *modelCursor
	if token := strings.TrimSpace(req.Msg.GetPageToken()); token != "" {
		parts, err := decodeCatalogCursor(token, 2)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
		}
		id, err := uuid.Parse(parts[1])
		if err != nil || id == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
		}
		cursor = &modelCursor{ModelCode: parts[0], ID: id}
	}

	var items []ModelRecord
	readScope := scope
	if readScope.WorkspaceID == nil && reqWS != nil {
		readScope.WorkspaceID = reqWS
	}
	deviceFilter := catalogDeviceFilter(scope)
	err = s.withCatalogReadTx(ctx, readScope, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		items, err = listModelsPageTx(ctx, tx, filterWS, includeGlobal, providerID, req.Msg.GetEnabledOnly(), cursor, pageSize+1, deviceFilter)
		return err
	})
	if err != nil {
		return nil, ToConnectError(MapPGError(err))
	}

	nextToken := ""
	if len(items) > pageSize {
		items = items[:pageSize]
		last := items[len(items)-1]
		nextToken = encodeCatalogCursor(last.ModelCode, last.ID.String())
	}
	pbItems := make([]*hubv1.Model, 0, len(items))
	for i := range items {
		pbModel, err := modelRecordToProto(&items[i])
		if err != nil {
			return nil, ToConnectError(err)
		}
		pbItems = append(pbItems, pbModel)
	}
	return connect.NewResponse(&hubv1.ListModelsResponse{
		Models:        pbItems,
		NextPageToken: nextToken,
	}), nil
}

// DeleteModelProvider implements the catalog RPC of hub.v1.VaultService.
func (s *Service) DeleteModelProvider(ctx context.Context, req *connect.Request[hubv1.DeleteModelProviderRequest]) (*connect.Response[hubv1.DeleteModelProviderResponse], error) {
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}
	ctx = audit.WithActor(ctx, audit.Actor{Type: audit.ActorUser, UserID: scope.UserID})
	msg := req.Msg
	idemKey := strings.TrimSpace(msg.GetIdempotencyKey())
	if len(idemKey) > idempotency.MaxKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("idempotency_key exceeds %d characters", idempotency.MaxKeyLen))
	}
	targetWS, err := parseCatalogWorkspaceScope(scope, msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(strings.TrimSpace(msg.GetId()))
	if err != nil || id == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid provider id"))
	}

	isSys, err := s.isCatalogSystemAdmin(ctx, scope)
	if err != nil {
		return nil, ToConnectError(err)
	}
	writeWS := targetWS
	if writeWS == nil && !isSys {
		writeWS = scope.WorkspaceID
	}

	var respProto *hubv1.DeleteModelProviderResponse
	err = s.withCatalogWriteTx(ctx, scope, writeWS, func(ctx context.Context, tx pgx.Tx) error {
		if idemKey != "" {
			var replay hubv1.DeleteModelProviderResponse
			hit, err := idempotency.AcquireOptional(ctx, tx, writeWS, idemKey,
				"catalog.DeleteModelProvider", msg, &replay, time.Now().UTC(), idempotency.DefaultTTL)
			if err != nil {
				return err
			}
			if hit {
				respProto = &replay
				return nil
			}
		}
		var deletedWS *uuid.UUID
		var deleted bool
		err := tx.QueryRow(ctx, `
			DELETE FROM model_providers
			WHERE id = $1 AND ($2::uuid IS NULL OR workspace_id = $2::uuid)
			RETURNING workspace_id`, id, writeWS).Scan(&deletedWS)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			deleted = true
		}
		respProto = &hubv1.DeleteModelProviderResponse{
			ProviderId: id.String(),
			Deleted:    deleted,
		}
		if deleted {
			idCopy := id
			if err := audit.RecordTx(ctx, tx, audit.Event{
				WorkspaceID:  deletedWS,
				Source:       audit.SourceCatalog,
				EventType:    "catalog.provider_deleted",
				ResourceType: "model_provider",
				ResourceID:   &idCopy,
				Summary:      "model provider deleted",
				SourceID:     id.String(),
			}); err != nil {
				return err
			}
		}
		if idemKey != "" {
			payload, err := protojson.Marshal(respProto)
			if err != nil {
				return err
			}
			return idempotency.CompletePayloadOptional(ctx, tx, writeWS, idemKey, payload)
		}
		return nil
	})
	if err != nil {
		return nil, ToConnectError(MapPGError(err))
	}
	return connect.NewResponse(respProto), nil
}

// DeleteModel implements the catalog RPC of hub.v1.VaultService.
func (s *Service) DeleteModel(ctx context.Context, req *connect.Request[hubv1.DeleteModelRequest]) (*connect.Response[hubv1.DeleteModelResponse], error) {
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}
	ctx = audit.WithActor(ctx, audit.Actor{Type: audit.ActorUser, UserID: scope.UserID})
	msg := req.Msg
	idemKey := strings.TrimSpace(msg.GetIdempotencyKey())
	if len(idemKey) > idempotency.MaxKeyLen {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("idempotency_key exceeds %d characters", idempotency.MaxKeyLen))
	}
	targetWS, err := parseCatalogWorkspaceScope(scope, msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	id, err := uuid.Parse(strings.TrimSpace(msg.GetId()))
	if err != nil || id == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid model id"))
	}

	isSys, err := s.isCatalogSystemAdmin(ctx, scope)
	if err != nil {
		return nil, ToConnectError(err)
	}
	writeWS := targetWS
	if writeWS == nil && !isSys {
		writeWS = scope.WorkspaceID
	}

	var respProto *hubv1.DeleteModelResponse
	err = s.withCatalogWriteTx(ctx, scope, writeWS, func(ctx context.Context, tx pgx.Tx) error {
		if idemKey != "" {
			var replay hubv1.DeleteModelResponse
			hit, err := idempotency.AcquireOptional(ctx, tx, writeWS, idemKey,
				"catalog.DeleteModel", msg, &replay, time.Now().UTC(), idempotency.DefaultTTL)
			if err != nil {
				return err
			}
			if hit {
				respProto = &replay
				return nil
			}
		}
		var deletedWS *uuid.UUID
		var deleted bool
		err := tx.QueryRow(ctx, `
			DELETE FROM models
			WHERE id = $1 AND ($2::uuid IS NULL OR workspace_id = $2::uuid)
			RETURNING workspace_id`, id, writeWS).Scan(&deletedWS)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			deleted = true
		}
		respProto = &hubv1.DeleteModelResponse{
			ModelId: id.String(),
			Deleted: deleted,
		}
		if deleted {
			idCopy := id
			if err := audit.RecordTx(ctx, tx, audit.Event{
				WorkspaceID:  deletedWS,
				Source:       audit.SourceCatalog,
				EventType:    "catalog.model_deleted",
				ResourceType: "model",
				ResourceID:   &idCopy,
				Summary:      "model deleted",
				SourceID:     id.String(),
			}); err != nil {
				return err
			}
		}
		if idemKey != "" {
			payload, err := protojson.Marshal(respProto)
			if err != nil {
				return err
			}
			return idempotency.CompletePayloadOptional(ctx, tx, writeWS, idemKey, payload)
		}
		return nil
	})
	if err != nil {
		return nil, ToConnectError(MapPGError(err))
	}
	return connect.NewResponse(respProto), nil
}

func encodeCatalogCursor(parts ...string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strings.Join(parts, "\x1f")))
}

func decodeCatalogCursor(token string, want int) ([]string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(string(raw), "\x1f")
	if len(parts) != want || parts[0] == "" {
		return nil, errors.New("malformed catalog cursor")
	}
	return parts, nil
}

func parseCatalogWorkspaceScope(scope db.Scope, raw string) (*uuid.UUID, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	wsID, err := uuid.Parse(trimmed)
	if err != nil || wsID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workspace_id"))
	}
	if scope.WorkspaceID != nil && *scope.WorkspaceID != wsID {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
	}
	return &wsID, nil
}

func (s *Service) isCatalogSystemAdmin(ctx context.Context, scope db.Scope) (bool, error) {
	if scope.UserID == nil || *scope.UserID == uuid.Nil {
		return false, nil
	}
	var role, status string
	err := s.pool.QueryRow(ctx, `SELECT system_role, status FROM users WHERE id = $1`, *scope.UserID).Scan(&role, &status)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	return status == "active" && (role == "owner" || role == "admin"), nil
}

func (s *Service) withCatalogWriteTx(ctx context.Context, scope db.Scope, targetWS *uuid.UUID, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if scope.UserID == nil || *scope.UserID == uuid.Nil {
		return fmt.Errorf("%w: user identity required to mutate model catalog", ErrPermissionDenied)
	}
	if targetWS == nil {
		return db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
			if err := requireSystemAdminTx(ctx, tx, scope); err != nil {
				return err
			}
			return fn(ctx, tx)
		})
	}
	isSys, err := s.isCatalogSystemAdmin(ctx, scope)
	if err != nil {
		return err
	}
	if isSys {
		return db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
			if err := requireSystemAdminTx(ctx, tx, scope); err != nil {
				return err
			}
			return fn(ctx, tx)
		})
	}
	wsScope := db.Scope{UserID: scope.UserID, WorkspaceID: targetWS}
	return db.WithScopeTx(ctx, s.pool, wsScope, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireWorkspaceAdminTx(ctx, tx, *targetWS, *scope.UserID); err != nil {
			return err
		}
		return fn(ctx, tx)
	})
}

func requireWorkspaceAdminTx(ctx context.Context, tx pgx.Tx, wsID, userID uuid.UUID) error {
	var userStatus, role string
	err := tx.QueryRow(ctx, `
		SELECT u.status, wm.role
		FROM users u
		JOIN workspace_members wm ON wm.user_id = u.id
		WHERE u.id = $1 AND wm.workspace_id = $2`,
		userID, wsID,
	).Scan(&userStatus, &role)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: workspace owner or admin role required", ErrPermissionDenied)
		}
		return err
	}
	if userStatus != "active" || (role != "owner" && role != "admin") {
		return fmt.Errorf("%w: workspace owner or admin role required", ErrPermissionDenied)
	}
	return nil
}

func uuidPtrString(id *uuid.UUID) string {
	if id == nil {
		return ""
	}
	return id.String()
}

func (s *Service) withCatalogReadTx(ctx context.Context, scope db.Scope, fn func(ctx context.Context, tx pgx.Tx) error) error {
	if scope.UserID == nil && scope.DeviceID != nil && scope.WorkspaceID == nil {
		return db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
			var status string
			if err := tx.QueryRow(ctx, `SELECT status FROM devices WHERE id = $1`, *scope.DeviceID).Scan(&status); err != nil {
				if errors.Is(err, pgx.ErrNoRows) {
					return ErrPermissionDenied
				}
				return err
			}
			if status == "revoked" {
				return ErrPermissionDenied
			}
			return fn(ctx, tx)
		})
	}
	return db.WithScopeReadOnlyTx(ctx, s.pool, scope, fn)
}

func requireSystemAdminTx(ctx context.Context, tx pgx.Tx, scope db.Scope) error {
	if scope.UserID == nil || *scope.UserID == uuid.Nil {
		return fmt.Errorf("%w: user identity required to mutate model catalog", ErrPermissionDenied)
	}
	var role, status string
	err := tx.QueryRow(ctx, `SELECT system_role, status FROM users WHERE id = $1`, *scope.UserID).Scan(&role, &status)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("%w: user not found", ErrPermissionDenied)
		}
		return err
	}
	if status != "active" || (role != "owner" && role != "admin") {
		return fmt.Errorf("%w: owner or admin system_role required", ErrPermissionDenied)
	}
	return nil
}

type preparedProvider struct {
	id               uuid.UUID
	explicitID       bool
	workspaceID      *uuid.UUID
	name             string
	providerType     string
	baseURL          *string
	secretID         *uuid.UUID
	deviceEndpointID *uuid.UUID
	extraHeadersJSON []byte
	isEnabled        bool
}

func prepareProviderInput(input ModelProviderInput) (preparedProvider, error) {
	name := strings.TrimSpace(input.Name)
	if name == "" || len(name) > maxProviderNameLen {
		return preparedProvider{}, fmt.Errorf("%w: name must be 1..%d characters", ErrInvalidProvider, maxProviderNameLen)
	}
	if !isValidDBProviderType(input.ProviderType) {
		return preparedProvider{}, fmt.Errorf("%w: unsupported provider_type %q", ErrInvalidProvider, input.ProviderType)
	}
	if input.SecretID != nil && *input.SecretID == uuid.Nil {
		return preparedProvider{}, fmt.Errorf("%w: secret_id must not be nil UUID", ErrInvalidProvider)
	}
	if input.DeviceEndpointID != nil && *input.DeviceEndpointID == uuid.Nil {
		return preparedProvider{}, fmt.Errorf("%w: device_endpoint_id must not be nil UUID", ErrInvalidProvider)
	}

	var baseURLPtr *string
	if trimmed := strings.TrimSpace(input.BaseURL); trimmed != "" {
		redactedURL, _ := protocol.DefaultRedactor.RedactText(trimmed)
		baseURLPtr = &redactedURL
	}
	if baseURLPtr == nil && input.DeviceEndpointID == nil {
		return preparedProvider{}, ErrInvalidProviderTarget
	}

	headersBytes, err := normalizeAndRedactJSONObject(input.ExtraHeadersJSON, "extra_headers_json")
	if err != nil {
		return preparedProvider{}, fmt.Errorf("%w: %v", ErrInvalidProvider, err)
	}

	explicitID := input.ID != uuid.Nil
	id := input.ID
	if !explicitID {
		id, err = uuid.NewV7()
		if err != nil {
			id = uuid.New()
		}
	}

	return preparedProvider{
		id:               id,
		explicitID:       explicitID,
		workspaceID:      input.WorkspaceID,
		name:             name,
		providerType:     input.ProviderType,
		baseURL:          baseURLPtr,
		secretID:         input.SecretID,
		deviceEndpointID: input.DeviceEndpointID,
		extraHeadersJSON: headersBytes,
		isEnabled:        input.IsEnabled,
	}, nil
}

type preparedModel struct {
	id               uuid.UUID
	explicitID       bool
	providerID       uuid.UUID
	modelCode        string
	displayName      string
	contextWindow    int32
	maxOutputTokens  int32
	capabilitiesJSON []byte
	pricingJSON      []byte
	isEnabled        bool
}

func prepareModelInput(input ModelInput) (preparedModel, error) {
	if input.ProviderID == uuid.Nil {
		return preparedModel{}, fmt.Errorf("%w: provider_id must not be nil", ErrInvalidModel)
	}
	modelCode := strings.TrimSpace(input.ModelCode)
	if modelCode == "" || len(modelCode) > maxModelCodeLen {
		return preparedModel{}, fmt.Errorf("%w: model_code must be 1..%d characters", ErrInvalidModel, maxModelCodeLen)
	}
	displayName := strings.TrimSpace(input.DisplayName)
	if displayName == "" || len(displayName) > maxDisplayNameLen {
		return preparedModel{}, fmt.Errorf("%w: display_name must be 1..%d characters", ErrInvalidModel, maxDisplayNameLen)
	}
	if input.ContextWindow <= 0 {
		return preparedModel{}, fmt.Errorf("%w: context_window must be > 0", ErrInvalidModel)
	}
	if input.MaxOutputTokens <= 0 {
		return preparedModel{}, fmt.Errorf("%w: max_output_tokens must be > 0", ErrInvalidModel)
	}
	if err := validatePricingMicros(input.Pricing); err != nil {
		return preparedModel{}, err
	}

	capsBytes, err := normalizeAndRedactJSONObject(input.CapabilitiesJSON, "capabilities_json")
	if err != nil {
		return preparedModel{}, fmt.Errorf("%w: %v", ErrInvalidModel, err)
	}

	pricingBytes, err := EncodePricingJSON(input.Pricing)
	if err != nil {
		return preparedModel{}, err
	}

	explicitID := input.ID != uuid.Nil
	id := input.ID
	if !explicitID {
		id, err = uuid.NewV7()
		if err != nil {
			id = uuid.New()
		}
	}

	return preparedModel{
		id:               id,
		explicitID:       explicitID,
		providerID:       input.ProviderID,
		modelCode:        modelCode,
		displayName:      displayName,
		contextWindow:    input.ContextWindow,
		maxOutputTokens:  input.MaxOutputTokens,
		capabilitiesJSON: capsBytes,
		pricingJSON:      pricingBytes,
		isEnabled:        input.IsEnabled,
	}, nil
}

func upsertProviderTx(ctx context.Context, tx pgx.Tx, p preparedProvider) (*ModelProviderRecord, error) {
	const sqlByID = `
		INSERT INTO model_providers (
			id, workspace_id, name, provider_type, base_url, secret_id, device_endpoint_id, extra_headers, is_enabled
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (id) DO UPDATE SET
			name               = EXCLUDED.name,
			provider_type      = EXCLUDED.provider_type,
			base_url           = EXCLUDED.base_url,
			secret_id          = EXCLUDED.secret_id,
			device_endpoint_id = EXCLUDED.device_endpoint_id,
			extra_headers      = EXCLUDED.extra_headers,
			is_enabled         = EXCLUDED.is_enabled
		WHERE model_providers.workspace_id IS NOT DISTINCT FROM EXCLUDED.workspace_id
		RETURNING id, workspace_id, name, provider_type, base_url, secret_id, device_endpoint_id, extra_headers, is_enabled, created_at, updated_at`

	const sqlByName = `
		INSERT INTO model_providers (
			id, workspace_id, name, provider_type, base_url, secret_id, device_endpoint_id, extra_headers, is_enabled
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (workspace_id, name) DO UPDATE SET
			provider_type      = EXCLUDED.provider_type,
			base_url           = EXCLUDED.base_url,
			secret_id          = EXCLUDED.secret_id,
			device_endpoint_id = EXCLUDED.device_endpoint_id,
			extra_headers      = EXCLUDED.extra_headers,
			is_enabled         = EXCLUDED.is_enabled
		RETURNING id, workspace_id, name, provider_type, base_url, secret_id, device_endpoint_id, extra_headers, is_enabled, created_at, updated_at`

	query := sqlByName
	if p.explicitID {
		query = sqlByID
	}

	var rec ModelProviderRecord
	err := tx.QueryRow(ctx, query,
		p.id,
		p.workspaceID,
		p.name,
		p.providerType,
		p.baseURL,
		p.secretID,
		p.deviceEndpointID,
		p.extraHeadersJSON,
		p.isEnabled,
	).Scan(
		&rec.ID,
		&rec.WorkspaceID,
		&rec.Name,
		&rec.ProviderType,
		&rec.BaseURL,
		&rec.SecretID,
		&rec.DeviceEndpointID,
		&rec.ExtraHeadersJSON,
		&rec.IsEnabled,
		&rec.CreatedAt,
		&rec.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func getProviderTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*ModelProviderRecord, error) {
	var rec ModelProviderRecord
	err := tx.QueryRow(ctx, `
		SELECT id, workspace_id, name, provider_type, base_url, secret_id, device_endpoint_id, extra_headers, is_enabled, created_at, updated_at
		FROM model_providers
		WHERE id = $1`, id,
	).Scan(
		&rec.ID,
		&rec.WorkspaceID,
		&rec.Name,
		&rec.ProviderType,
		&rec.BaseURL,
		&rec.SecretID,
		&rec.DeviceEndpointID,
		&rec.ExtraHeadersJSON,
		&rec.IsEnabled,
		&rec.CreatedAt,
		&rec.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

type providerCursor struct {
	Name string
	ID   uuid.UUID
}

// catalogDeviceFilter returns the device principal to constrain catalog reads to
// its device_workspaces grants. User principals keep the existing RLS path.
func catalogDeviceFilter(scope db.Scope) *uuid.UUID {
	if scope.UserID == nil && scope.DeviceID != nil {
		return scope.DeviceID
	}
	return nil
}

func listProvidersPageTx(
	ctx context.Context,
	tx pgx.Tx,
	filterWS *uuid.UUID,
	includeGlobal bool,
	enabledOnly bool,
	cursor *providerCursor,
	limit int,
	deviceID *uuid.UUID,
) ([]ModelProviderRecord, error) {
	var cursorName *string
	var cursorID *uuid.UUID
	if cursor != nil {
		cursorName = &cursor.Name
		cursorID = &cursor.ID
	}
	rows, err := tx.Query(ctx, `
		SELECT id, workspace_id, name, provider_type, base_url, secret_id, device_endpoint_id, extra_headers, is_enabled, created_at, updated_at
		FROM model_providers
		WHERE (NOT $1::boolean OR is_enabled = true)
		  AND (
		      ($5::uuid IS NOT NULL AND (workspace_id = $5::uuid OR ($6::boolean AND workspace_id IS NULL)))
		      OR ($5::uuid IS NULL AND ($6::boolean OR workspace_id IS NOT NULL))
		  )
		  AND ($7::uuid IS NULL OR workspace_id IS NULL OR EXISTS (
		      SELECT 1 FROM device_workspaces dw
		      WHERE dw.device_id = $7::uuid AND dw.workspace_id = model_providers.workspace_id
		  ))
		  AND ($2::text IS NULL OR (name, id) > ($2::text, $3::uuid))
		ORDER BY name ASC, id ASC
		LIMIT CASE WHEN $4::int <= 0 THEN NULL ELSE $4::int END`,
		enabledOnly, cursorName, cursorID, limit, filterWS, includeGlobal, deviceID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ModelProviderRecord
	for rows.Next() {
		var rec ModelProviderRecord
		if err := rows.Scan(
			&rec.ID,
			&rec.WorkspaceID,
			&rec.Name,
			&rec.ProviderType,
			&rec.BaseURL,
			&rec.SecretID,
			&rec.DeviceEndpointID,
			&rec.ExtraHeadersJSON,
			&rec.IsEnabled,
			&rec.CreatedAt,
			&rec.UpdatedAt,
		); err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func upsertModelTx(ctx context.Context, tx pgx.Tx, m preparedModel) (*ModelRecord, error) {
	const sqlByID = `
		INSERT INTO models (
			id, provider_id, model_code, display_name, context_window, max_output_tokens, capabilities, pricing_per_1m, is_enabled
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (id) DO UPDATE SET
			provider_id       = EXCLUDED.provider_id,
			model_code        = EXCLUDED.model_code,
			display_name      = EXCLUDED.display_name,
			context_window    = EXCLUDED.context_window,
			max_output_tokens = EXCLUDED.max_output_tokens,
			capabilities      = EXCLUDED.capabilities,
			pricing_per_1m    = EXCLUDED.pricing_per_1m,
			is_enabled        = EXCLUDED.is_enabled
		RETURNING id, workspace_id, provider_id, model_code, display_name, context_window, max_output_tokens, capabilities, pricing_per_1m, is_enabled, created_at, updated_at`

	const sqlByCode = `
		INSERT INTO models (
			id, provider_id, model_code, display_name, context_window, max_output_tokens, capabilities, pricing_per_1m, is_enabled
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (provider_id, model_code) DO UPDATE SET
			display_name      = EXCLUDED.display_name,
			context_window    = EXCLUDED.context_window,
			max_output_tokens = EXCLUDED.max_output_tokens,
			capabilities      = EXCLUDED.capabilities,
			pricing_per_1m    = EXCLUDED.pricing_per_1m,
			is_enabled        = EXCLUDED.is_enabled
		RETURNING id, workspace_id, provider_id, model_code, display_name, context_window, max_output_tokens, capabilities, pricing_per_1m, is_enabled, created_at, updated_at`

	query := sqlByCode
	if m.explicitID {
		query = sqlByID
	}

	var rec ModelRecord
	var pricingRaw []byte
	err := tx.QueryRow(ctx, query,
		m.id,
		m.providerID,
		m.modelCode,
		m.displayName,
		m.contextWindow,
		m.maxOutputTokens,
		m.capabilitiesJSON,
		m.pricingJSON,
		m.isEnabled,
	).Scan(
		&rec.ID,
		&rec.WorkspaceID,
		&rec.ProviderID,
		&rec.ModelCode,
		&rec.DisplayName,
		&rec.ContextWindow,
		&rec.MaxOutputTokens,
		&rec.CapabilitiesJSON,
		&pricingRaw,
		&rec.IsEnabled,
		&rec.CreatedAt,
		&rec.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	pricing, err := decodePricingMicros(pricingRaw)
	if err != nil {
		return nil, err
	}
	rec.Pricing = pricing
	return &rec, nil
}

func getModelTx(ctx context.Context, tx pgx.Tx, id uuid.UUID) (*ModelRecord, error) {
	var rec ModelRecord
	var pricingRaw []byte
	err := tx.QueryRow(ctx, `
		SELECT id, workspace_id, provider_id, model_code, display_name, context_window, max_output_tokens, capabilities, pricing_per_1m, is_enabled, created_at, updated_at
		FROM models
		WHERE id = $1`, id,
	).Scan(
		&rec.ID,
		&rec.WorkspaceID,
		&rec.ProviderID,
		&rec.ModelCode,
		&rec.DisplayName,
		&rec.ContextWindow,
		&rec.MaxOutputTokens,
		&rec.CapabilitiesJSON,
		&pricingRaw,
		&rec.IsEnabled,
		&rec.CreatedAt,
		&rec.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}
	pricing, err := decodePricingMicros(pricingRaw)
	if err != nil {
		return nil, err
	}
	rec.Pricing = pricing
	return &rec, nil
}

type modelCursor struct {
	ModelCode string
	ID        uuid.UUID
}

func listModelsPageTx(
	ctx context.Context,
	tx pgx.Tx,
	filterWS *uuid.UUID,
	includeGlobal bool,
	providerID *uuid.UUID,
	enabledOnly bool,
	cursor *modelCursor,
	limit int,
	deviceID *uuid.UUID,
) ([]ModelRecord, error) {
	var cursorCode *string
	var cursorID *uuid.UUID
	if cursor != nil {
		cursorCode = &cursor.ModelCode
		cursorID = &cursor.ID
	}
	rows, err := tx.Query(ctx, `
		SELECT id, workspace_id, provider_id, model_code, display_name, context_window, max_output_tokens, capabilities, pricing_per_1m, is_enabled, created_at, updated_at
		FROM models
		WHERE ($1::uuid IS NULL OR provider_id = $1::uuid)
		  AND (NOT $2::boolean OR is_enabled = true)
		  AND (
		      ($6::uuid IS NOT NULL AND (workspace_id = $6::uuid OR ($7::boolean AND workspace_id IS NULL)))
		      OR ($6::uuid IS NULL AND ($7::boolean OR workspace_id IS NOT NULL))
		  )
		  AND ($8::uuid IS NULL OR workspace_id IS NULL OR EXISTS (
		      SELECT 1 FROM device_workspaces dw
		      WHERE dw.device_id = $8::uuid AND dw.workspace_id = models.workspace_id
		  ))
		  AND ($3::text IS NULL OR (model_code, id) > ($3::text, $4::uuid))
		ORDER BY model_code ASC, id ASC
		LIMIT CASE WHEN $5::int <= 0 THEN NULL ELSE $5::int END`,
		providerID, enabledOnly, cursorCode, cursorID, limit, filterWS, includeGlobal, deviceID,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ModelRecord
	for rows.Next() {
		var rec ModelRecord
		var pricingRaw []byte
		if err := rows.Scan(
			&rec.ID,
			&rec.WorkspaceID,
			&rec.ProviderID,
			&rec.ModelCode,
			&rec.DisplayName,
			&rec.ContextWindow,
			&rec.MaxOutputTokens,
			&rec.CapabilitiesJSON,
			&pricingRaw,
			&rec.IsEnabled,
			&rec.CreatedAt,
			&rec.UpdatedAt,
		); err != nil {
			return nil, err
		}
		pricing, err := decodePricingMicros(pricingRaw)
		if err != nil {
			return nil, err
		}
		rec.Pricing = pricing
		out = append(out, rec)
	}
	return out, rows.Err()
}

// ParseModelPricing strictly parses a protobuf ModelPricing message using protocol.ParseUSD
// (6 decimal places, NUMERIC(18,6) bounds, zero float64).
func ParseModelPricing(p *hubv1.ModelPricing) (ModelPricingMicros, error) {
	if p == nil {
		return ModelPricingMicros{}, nil
	}
	inUSD, err := parsePricingField("input_usd", p.GetInputUsd())
	if err != nil {
		return ModelPricingMicros{}, err
	}
	outUSD, err := parsePricingField("output_usd", p.GetOutputUsd())
	if err != nil {
		return ModelPricingMicros{}, err
	}
	crUSD, err := parsePricingField("cache_read_usd", p.GetCacheReadUsd())
	if err != nil {
		return ModelPricingMicros{}, err
	}
	cwUSD, err := parsePricingField("cache_write_usd", p.GetCacheWriteUsd())
	if err != nil {
		return ModelPricingMicros{}, err
	}
	return ModelPricingMicros{
		InputUSD:      inUSD,
		OutputUSD:     outUSD,
		CacheReadUSD:  crUSD,
		CacheWriteUSD: cwUSD,
	}, nil
}

func parsePricingField(field, raw string) (protocol.USDAmount, error) {
	if raw == "" {
		return 0, nil
	}
	amt, err := protocol.ParseUSD(raw)
	if err != nil {
		return 0, fmt.Errorf("%w: %s: %v", ErrInvalidPricing, field, err)
	}
	if err := validateUSDNumeric18_6(field, amt); err != nil {
		return 0, err
	}
	return amt, nil
}

func validatePricingMicros(p ModelPricingMicros) error {
	if err := validateUSDNumeric18_6("input_usd", p.InputUSD); err != nil {
		return err
	}
	if err := validateUSDNumeric18_6("output_usd", p.OutputUSD); err != nil {
		return err
	}
	if err := validateUSDNumeric18_6("cache_read_usd", p.CacheReadUSD); err != nil {
		return err
	}
	return validateUSDNumeric18_6("cache_write_usd", p.CacheWriteUSD)
}

func validateUSDNumeric18_6(field string, amt protocol.USDAmount) error {
	if amt < 0 {
		return fmt.Errorf("%w: %s must be non-negative", ErrInvalidPricing, field)
	}
	if amt > maxNumeric18Scale6Micros {
		return fmt.Errorf("%w: %s exceeds NUMERIC(18,6) bounds", ErrInvalidPricing, field)
	}
	// Verify round-trip through pgtype.Numeric / protocol.FromPGNumeric without float64.
	if _, err := protocol.FromPGNumeric(amt.ToPGNumeric()); err != nil {
		return fmt.Errorf("%w: %s: %v", ErrInvalidPricing, field, err)
	}
	return nil
}

// EncodePricingJSON serializes ModelPricingMicros as canonical 6-decimal-place strings in JSONB.
func EncodePricingJSON(p ModelPricingMicros) ([]byte, error) {
	if err := validatePricingMicros(p); err != nil {
		return nil, err
	}
	doc := struct {
		InputUSD      string `json:"input_usd"`
		OutputUSD     string `json:"output_usd"`
		CacheReadUSD  string `json:"cache_read_usd"`
		CacheWriteUSD string `json:"cache_write_usd"`
	}{
		InputUSD:      p.InputUSD.String(),
		OutputUSD:     p.OutputUSD.String(),
		CacheReadUSD:  p.CacheReadUSD.String(),
		CacheWriteUSD: p.CacheWriteUSD.String(),
	}
	return json.Marshal(doc)
}

// DecodePricingJSON decodes a models.pricing_per_1m JSONB blob into *hubv1.ModelPricing
// using exact fixed-point parsing (zero float64).
func DecodePricingJSON(raw []byte) (*hubv1.ModelPricing, error) {
	m, err := decodePricingMicros(raw)
	if err != nil {
		return nil, err
	}
	return &hubv1.ModelPricing{
		InputUsd:      m.InputUSD.String(),
		OutputUsd:     m.OutputUSD.String(),
		CacheReadUsd:  m.CacheReadUSD.String(),
		CacheWriteUsd: m.CacheWriteUSD.String(),
	}, nil
}

func decodePricingMicros(raw []byte) (ModelPricingMicros, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("{}")) {
		return ModelPricingMicros{}, nil
	}

	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return ModelPricingMicros{}, fmt.Errorf("%w: malformed pricing JSON: %v", ErrInvalidPricing, err)
	}

	readField := func(primary, legacy string) (protocol.USDAmount, error) {
		val, ok := obj[primary]
		if !ok {
			val, ok = obj[legacy]
		}
		if !ok || val == nil {
			return 0, nil
		}
		switch v := val.(type) {
		case string:
			return parsePricingField(primary, v)
		case json.Number:
			var n pgtype.Numeric
			if err := n.Scan(v.String()); err != nil {
				return 0, fmt.Errorf("%w: %s: %v", ErrInvalidPricing, primary, err)
			}
			amt, err := protocol.FromPGNumeric(n)
			if err != nil {
				return 0, fmt.Errorf("%w: %s: %v", ErrInvalidPricing, primary, err)
			}
			if err := validateUSDNumeric18_6(primary, amt); err != nil {
				return 0, err
			}
			return amt, nil
		default:
			return 0, fmt.Errorf("%w: %s must be string or decimal number", ErrInvalidPricing, primary)
		}
	}

	inUSD, err := readField("input_usd", "input")
	if err != nil {
		return ModelPricingMicros{}, err
	}
	outUSD, err := readField("output_usd", "output")
	if err != nil {
		return ModelPricingMicros{}, err
	}
	crUSD, err := readField("cache_read_usd", "cache_read")
	if err != nil {
		return ModelPricingMicros{}, err
	}
	cwUSD, err := readField("cache_write_usd", "cache_write")
	if err != nil {
		return ModelPricingMicros{}, err
	}
	return ModelPricingMicros{
		InputUSD:      inUSD,
		OutputUSD:     outUSD,
		CacheReadUSD:  crUSD,
		CacheWriteUSD: cwUSD,
	}, nil
}

func normalizeAndRedactJSONObject(raw, fieldName string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return []byte("{}"), nil
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil || obj == nil {
		return nil, fmt.Errorf("%s must be a valid JSON object", fieldName)
	}
	var trailing any
	if err := dec.Decode(&trailing); err == nil {
		return nil, fmt.Errorf("%s must contain a single JSON object", fieldName)
	}
	redacted, _ := protocol.DefaultRedactor.RedactJSON([]byte(trimmed))
	return redacted, nil
}

func providerRecordToProto(r *ModelProviderRecord) *hubv1.ModelProvider {
	if r == nil {
		return nil
	}
	baseURL := ""
	if r.BaseURL != nil {
		baseURL, _ = protocol.DefaultRedactor.RedactText(*r.BaseURL)
	}
	secretID := ""
	if r.SecretID != nil {
		secretID = r.SecretID.String()
	}
	endpointID := ""
	if r.DeviceEndpointID != nil {
		endpointID = r.DeviceEndpointID.String()
	}
	headersJSON := "{}"
	if len(r.ExtraHeadersJSON) > 0 {
		redacted, _ := protocol.DefaultRedactor.RedactJSON(r.ExtraHeadersJSON)
		headersJSON = string(redacted)
	}
	return &hubv1.ModelProvider{
		Id:               r.ID.String(),
		WorkspaceId:      uuidPtrString(r.WorkspaceID),
		Name:             r.Name,
		ProviderType:     dbProviderTypeToProto(r.ProviderType),
		BaseUrl:          baseURL,
		SecretId:         secretID,
		DeviceEndpointId: endpointID,
		ExtraHeadersJson: headersJSON,
		ExtraHeaders:     extraHeadersFromJSON([]byte(headersJSON)),
		IsEnabled:        r.IsEnabled,
		CreatedAt:        timestamppb.New(r.CreatedAt),
		UpdatedAt:        timestamppb.New(r.UpdatedAt),
	}
}

func modelRecordToProto(r *ModelRecord) (*hubv1.Model, error) {
	if r == nil {
		return nil, nil
	}
	if err := validatePricingMicros(r.Pricing); err != nil {
		return nil, err
	}
	capsJSON := "{}"
	if len(r.CapabilitiesJSON) > 0 {
		capsJSON = string(r.CapabilitiesJSON)
	}
	return &hubv1.Model{
		Id:               r.ID.String(),
		WorkspaceId:      uuidPtrString(r.WorkspaceID),
		ProviderId:       r.ProviderID.String(),
		ModelCode:        r.ModelCode,
		DisplayName:      r.DisplayName,
		ContextWindow:    r.ContextWindow,
		MaxOutputTokens:  r.MaxOutputTokens,
		CapabilitiesJson: capsJSON,
		Capabilities:     capabilitiesFromJSON([]byte(capsJSON)),
		PricingPer_1M: &hubv1.ModelPricing{
			InputUsd:      r.Pricing.InputUSD.String(),
			OutputUsd:     r.Pricing.OutputUSD.String(),
			CacheReadUsd:  r.Pricing.CacheReadUSD.String(),
			CacheWriteUsd: r.Pricing.CacheWriteUSD.String(),
		},
		IsEnabled: r.IsEnabled,
		CreatedAt: timestamppb.New(r.CreatedAt),
		UpdatedAt: timestamppb.New(r.UpdatedAt),
	}, nil
}

func extraHeadersJSONFromRequest(headers map[string]string, fallbackJSON string) (string, error) {
	if len(headers) == 0 {
		return fallbackJSON, nil
	}
	b, err := json.Marshal(headers)
	if err != nil {
		return "", fmt.Errorf("encode extra_headers: %w", err)
	}
	return string(b), nil
}

func extraHeadersFromJSON(raw []byte) map[string]string {
	if len(raw) == 0 {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || len(obj) == 0 {
		return nil
	}
	out := make(map[string]string, len(obj))
	for k, v := range obj {
		if s, ok := v.(string); ok {
			out[k] = s
		} else {
			out[k] = fmt.Sprint(v)
		}
	}
	return out
}

func capabilitiesJSONFromRequest(caps *hubv1.ModelCapabilities, fallbackJSON string) (string, error) {
	if caps == nil {
		return fallbackJSON, nil
	}
	m := make(map[string]bool)
	for k, v := range caps.GetExtraFlags() {
		if strings.TrimSpace(k) != "" {
			m[strings.TrimSpace(k)] = v
		}
	}
	if caps.Tools != nil {
		m["tools"] = caps.GetTools()
	}
	if caps.Reasoning != nil {
		m["reasoning"] = caps.GetReasoning()
	}
	if caps.PromptCache != nil {
		m["prompt_cache"] = caps.GetPromptCache()
	}
	if caps.Vision != nil {
		m["vision"] = caps.GetVision()
	}
	if caps.Streaming != nil {
		m["streaming"] = caps.GetStreaming()
	}
	if caps.StructuredOutput != nil {
		m["structured_output"] = caps.GetStructuredOutput()
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("encode capabilities: %w", err)
	}
	return string(b), nil
}

func capabilitiesFromJSON(raw []byte) *hubv1.ModelCapabilities {
	if len(raw) == 0 {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || len(obj) == 0 {
		return nil
	}
	caps := &hubv1.ModelCapabilities{}
	var extra map[string]bool
	hasAny := false
	for k, v := range obj {
		b, ok := v.(bool)
		if !ok {
			continue
		}
		hasAny = true
		switch k {
		case "tools":
			val := b
			caps.Tools = &val
		case "reasoning":
			val := b
			caps.Reasoning = &val
		case "prompt_cache":
			val := b
			caps.PromptCache = &val
		case "vision":
			val := b
			caps.Vision = &val
		case "streaming":
			val := b
			caps.Streaming = &val
		case "structured_output":
			val := b
			caps.StructuredOutput = &val
		default:
			if extra == nil {
				extra = make(map[string]bool)
			}
			extra[k] = b
		}
	}
	if !hasAny {
		return nil
	}
	if len(extra) > 0 {
		caps.ExtraFlags = extra
	}
	return caps
}

func protoProviderTypeToDB(pt hubv1.ModelProviderType) (string, error) {
	switch pt {
	case hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_ANTHROPIC:
		return "anthropic", nil
	case hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_OPENAI_COMPATIBLE:
		return "openai_compatible", nil
	case hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_GOOGLE:
		return "google", nil
	case hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_OLLAMA:
		return "ollama", nil
	case hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_BEDROCK:
		// No Bedrock adapter exists in internal/llm/chat (AWS SigV4 + the
		// Converse streaming protocol are unimplemented). Accepting the row here
		// would only surface as a runtime "unsupported provider" surprise on the
		// first chat turn, so reject it at write time with an actionable message.
		return "", fmt.Errorf("%w: bedrock is not implemented; use an openai_compatible or anthropic provider pointed at a Bedrock-compatible proxy", ErrInvalidProvider)
	case hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_TYPESAFE:
		return "typesafe", nil
	case hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_OPENCODE:
		return "opencode", nil
	default:
		return "", fmt.Errorf("%w: provider_type %v is unspecified or invalid", ErrInvalidProvider, pt)
	}
}

func dbProviderTypeToProto(pt string) hubv1.ModelProviderType {
	switch pt {
	case "anthropic":
		return hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_ANTHROPIC
	case "openai_compatible":
		return hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_OPENAI_COMPATIBLE
	case "google":
		return hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_GOOGLE
	case "ollama":
		return hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_OLLAMA
	case "bedrock":
		return hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_BEDROCK
	case "typesafe":
		return hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_TYPESAFE
	case "opencode":
		return hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_OPENCODE
	default:
		return hubv1.ModelProviderType_MODEL_PROVIDER_TYPE_UNSPECIFIED
	}
}

func isValidDBProviderType(pt string) bool {
	switch pt {
	// "bedrock" is intentionally absent: the DB CHECK constraint still allows
	// legacy rows, but no adapter implements it, so new writes are rejected.
	case "anthropic", "openai_compatible", "google", "ollama", "typesafe", "opencode":
		return true
	default:
		return false
	}
}

// MapPGError translates PostgreSQL SQLSTATE errors (including 00004 device_endpoint_id
// ON DELETE RESTRICT and 00008 global-secret checks) into typed catalog errors.
func MapPGError(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) {
		return err
	}

	switch pgErr.Code {
	case "42501":
		return fmt.Errorf("%w: %s", ErrPermissionDenied, pgErr.Message)
	case "23505":
		switch pgErr.ConstraintName {
		case "model_providers_name_key", "model_providers_workspace_name_key":
			return fmt.Errorf("%w: %s", ErrProviderNameConflict, pgErr.Message)
		case "models_provider_id_model_code_key":
			return fmt.Errorf("%w: %s", ErrModelCodeConflict, pgErr.Message)
		default:
			return err
		}
	case "23503":
		if strings.Contains(pgErr.Message, "cross-workspace reference to secrets") {
			return fmt.Errorf("%w: %s", ErrCrossWorkspaceSecret, pgErr.Message)
		}
		switch pgErr.ConstraintName {
		case "model_providers_device_endpoint_id_fkey":
			if pgErr.TableName == "device_endpoints" || strings.Contains(pgErr.Message, "still referenced") || strings.Contains(pgErr.Detail, "still referenced") {
				return fmt.Errorf("%w: %s", ErrDeviceEndpointInUse, pgErr.Message)
			}
			return fmt.Errorf("%w: %s", ErrDeviceEndpointNotFound, pgErr.Message)
		case "model_providers_secret_id_fkey":
			return fmt.Errorf("%w: %s", ErrSecretNotFound, pgErr.Message)
		case "models_provider_id_fkey":
			return fmt.Errorf("%w: %s", ErrProviderNotFound, pgErr.Message)
		default:
			return err
		}
	case "23514", "22023":
		switch pgErr.ConstraintName {
		case "chk_provider_target":
			return fmt.Errorf("%w: %s", ErrInvalidProviderTarget, pgErr.Message)
		case "model_providers_provider_type_check":
			return fmt.Errorf("%w: %s", ErrInvalidProvider, pgErr.Message)
		case "models_context_window_check", "models_max_output_tokens_check":
			return fmt.Errorf("%w: %s", ErrInvalidModel, pgErr.Message)
		default:
			return fmt.Errorf("%w: %s", ErrInvalidModel, pgErr.Message)
		}
	default:
		return err
	}
}

// ToConnectError maps typed catalog errors to appropriate ConnectRPC status codes.
func ToConnectError(err error) error {
	// Preserve already-classified connect errors (e.g. idempotency conflicts and
	// in-progress claims) instead of flattening them to CodeInternal.
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return connectErr
	}
	switch {
	case errors.Is(err, ErrPermissionDenied):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, ErrProviderNotFound), errors.Is(err, ErrModelNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, ErrProviderNameConflict), errors.Is(err, ErrModelCodeConflict):
		return connect.NewError(connect.CodeAlreadyExists, err)
	case errors.Is(err, ErrDeviceEndpointInUse):
		return connect.NewError(connect.CodeFailedPrecondition, err)
	case errors.Is(err, ErrDeviceEndpointNotFound),
		errors.Is(err, ErrSecretNotFound),
		errors.Is(err, ErrCrossWorkspaceSecret),
		errors.Is(err, ErrInvalidProvider),
		errors.Is(err, ErrInvalidProviderTarget),
		errors.Is(err, ErrInvalidModel),
		errors.Is(err, ErrInvalidPricing),
		errors.Is(err, db.ErrMissingPrincipal),
		errors.Is(err, db.ErrMissingWorkspaceID),
		errors.Is(err, db.ErrNilUUID):
		return connect.NewError(connect.CodeInvalidArgument, err)
	default:
		return connect.NewError(connect.CodeInternal, errors.New("internal catalog error"))
	}
}
