package vault

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/audit"
)

const (
	maxSecretNameLen     = 128
	maxIdempotencyKeyLen = 160
	idempotencyOpCreate  = "vault.create_secret"
	idempotencyOpDelete  = "vault.delete_secret"
	idempotencyTTL       = 24 * time.Hour
)

var (
	ErrNilPool                 = errors.New("vault: database pool must not be nil")
	ErrSecretNotFound          = errors.New("vault: secret not found")
	ErrSecretAlreadyExists     = errors.New("vault: secret already exists in scope")
	ErrSecretExpired           = errors.New("vault: secret has expired")
	ErrInvalidSecret           = errors.New("vault: invalid secret input")
	ErrGlobalSecretRequiresSys = errors.New("vault: global secret requires system transaction")
	ErrPermissionDenied        = errors.New("vault: permission denied")
	ErrIdempotencyConflict     = errors.New("vault: idempotency key reused with different payload")
	ErrInvalidRotationTarget   = errors.New("vault: target key version must match keyring primary version")
)

var _ hubv1connect.VaultServiceHandler = (*Service)(nil)
var _ hubv1connect.VaultServiceHandler = (*VaultServiceHandler)(nil)

// CatalogHandler handles the model catalog RPCs of hub.v1.VaultService.
type CatalogHandler interface {
	UpsertModelProvider(context.Context, *connect.Request[hubv1.UpsertModelProviderRequest]) (*connect.Response[hubv1.UpsertModelProviderResponse], error)
	ListModelProviders(context.Context, *connect.Request[hubv1.ListModelProvidersRequest]) (*connect.Response[hubv1.ListModelProvidersResponse], error)
	DeleteModelProvider(context.Context, *connect.Request[hubv1.DeleteModelProviderRequest]) (*connect.Response[hubv1.DeleteModelProviderResponse], error)
	UpsertModel(context.Context, *connect.Request[hubv1.UpsertModelRequest]) (*connect.Response[hubv1.UpsertModelResponse], error)
	ListModels(context.Context, *connect.Request[hubv1.ListModelsRequest]) (*connect.Response[hubv1.ListModelsResponse], error)
	DeleteModel(context.Context, *connect.Request[hubv1.DeleteModelRequest]) (*connect.Response[hubv1.DeleteModelResponse], error)
}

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

// SecretMetadata represents non-secret metadata for a vault entry. Never holds plaintext.
type SecretMetadata struct {
	ID          uuid.UUID  `json:"id"`
	WorkspaceID *uuid.UUID `json:"workspace_id,omitempty"`
	Name        string     `json:"name"`
	SecretType  string     `json:"secret_type"`
	KeyVersion  string     `json:"key_version"`
	AADVersion  int16      `json:"aad_version"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	CreatedAt   time.Time  `json:"created_at"`
	UpdatedAt   time.Time  `json:"updated_at"`
}

// DecryptedSecret is strictly for internal system callers (never exposed over RPC).
type DecryptedSecret struct {
	Metadata  SecretMetadata
	Plaintext []byte
}

// String redacts plaintext so logs never expose secret material.
func (d DecryptedSecret) String() string {
	return fmt.Sprintf("DecryptedSecret{ID:%s, Name:%q, Type:%q, Plaintext:[REDACTED]}", d.Metadata.ID, d.Metadata.Name, d.Metadata.SecretType)
}

// GoString redacts plaintext for %#v formatting.
func (d DecryptedSecret) GoString() string {
	return d.String()
}

// CreateSecretInput specifies parameters for EncryptAndStore / EncryptAndStoreSystem.
type CreateSecretInput struct {
	ID              uuid.UUID
	WorkspaceID     *uuid.UUID
	Name            string
	SecretType      string
	Plaintext       []byte
	ExpiresAt       *time.Time
	CreatedByUserID *uuid.UUID
	IdempotencyKey  string
}

// ServiceOption configures a vault Service.
type ServiceOption func(*Service)

// WithCatalog attaches a CatalogHandler for model catalog RPC delegation.
func WithCatalog(catalog CatalogHandler) ServiceOption {
	return func(s *Service) {
		s.catalog = catalog
	}
}

// WithScopeExtractor overrides how db.Scope is extracted from incoming RPC contexts.
func WithScopeExtractor(fn ScopeExtractor) ServiceOption {
	return func(s *Service) {
		if fn != nil {
			s.scopeExtractor = fn
		}
	}
}

// WithClock overrides the clock used for expiration checks (for deterministic tests).
func WithClock(now func() time.Time) ServiceOption {
	return func(s *Service) {
		if now != nil {
			s.now = now
		}
	}
}

// Service manages AES-256-GCM encrypted secrets and implements VaultServiceHandler.
type Service struct {
	pool           *pgxpool.Pool
	keyring        *Keyring
	catalog        CatalogHandler
	scopeExtractor ScopeExtractor
	now            func() time.Time
}

// NewService constructs a vault Service backed by pool and keyring.
func NewService(pool *pgxpool.Pool, keyring *Keyring, opts ...ServiceOption) (*Service, error) {
	if pool == nil {
		return nil, ErrNilPool
	}
	if keyring == nil {
		return nil, ErrMissingKEK
	}
	s := &Service{
		pool:           pool,
		keyring:        keyring,
		scopeExtractor: ScopeFromContext,
		now:            time.Now,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s, nil
}

// VaultServiceHandler composes vault.Service with a CatalogHandler to serve hub.v1.VaultService.
type VaultServiceHandler struct {
	*Service
	catalog CatalogHandler
}

// NewVaultServiceHandler returns a combined hubv1connect.VaultServiceHandler delegating
// secret RPCs to vaultSvc and model catalog RPCs to catalogSvc.
func NewVaultServiceHandler(vaultSvc *Service, catalogSvc CatalogHandler) *VaultServiceHandler {
	return &VaultServiceHandler{
		Service: vaultSvc,
		catalog: catalogSvc,
	}
}

func (h *VaultServiceHandler) UpsertModelProvider(ctx context.Context, req *connect.Request[hubv1.UpsertModelProviderRequest]) (*connect.Response[hubv1.UpsertModelProviderResponse], error) {
	if h.catalog != nil {
		return h.catalog.UpsertModelProvider(ctx, req)
	}
	return h.Service.UpsertModelProvider(ctx, req)
}

func (h *VaultServiceHandler) ListModelProviders(ctx context.Context, req *connect.Request[hubv1.ListModelProvidersRequest]) (*connect.Response[hubv1.ListModelProvidersResponse], error) {
	if h.catalog != nil {
		return h.catalog.ListModelProviders(ctx, req)
	}
	return h.Service.ListModelProviders(ctx, req)
}

func (h *VaultServiceHandler) DeleteModelProvider(ctx context.Context, req *connect.Request[hubv1.DeleteModelProviderRequest]) (*connect.Response[hubv1.DeleteModelProviderResponse], error) {
	if h.catalog != nil {
		return h.catalog.DeleteModelProvider(ctx, req)
	}
	return h.Service.DeleteModelProvider(ctx, req)
}

func (h *VaultServiceHandler) UpsertModel(ctx context.Context, req *connect.Request[hubv1.UpsertModelRequest]) (*connect.Response[hubv1.UpsertModelResponse], error) {
	if h.catalog != nil {
		return h.catalog.UpsertModel(ctx, req)
	}
	return h.Service.UpsertModel(ctx, req)
}

func (h *VaultServiceHandler) ListModels(ctx context.Context, req *connect.Request[hubv1.ListModelsRequest]) (*connect.Response[hubv1.ListModelsResponse], error) {
	if h.catalog != nil {
		return h.catalog.ListModels(ctx, req)
	}
	return h.Service.ListModels(ctx, req)
}

func (h *VaultServiceHandler) DeleteModel(ctx context.Context, req *connect.Request[hubv1.DeleteModelRequest]) (*connect.Response[hubv1.DeleteModelResponse], error) {
	if h.catalog != nil {
		return h.catalog.DeleteModel(ctx, req)
	}
	return h.Service.DeleteModel(ctx, req)
}

// EncryptAndStore encrypts plaintext with AES-256-GCM + canonical AAD and stores it
// inside a workspace-scoped RLS transaction (db.WithScopeTx). Global secrets (WorkspaceID == nil)
// are rejected here; use EncryptAndStoreSystem for global secrets.
func (s *Service) EncryptAndStore(ctx context.Context, scope db.Scope, input CreateSecretInput) (*SecretMetadata, error) {
	if input.WorkspaceID == nil {
		return nil, ErrGlobalSecretRequiresSys
	}
	prepared, payload, err := s.prepareSecretForInsert(input)
	if err != nil {
		return nil, err
	}

	var result *SecretMetadata
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		meta, err := s.insertSecretTx(ctx, tx, prepared, payload)
		if err != nil {
			return err
		}
		result = meta
		return nil
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	return result, nil
}

// EncryptAndStoreAdmin stores a global secret after verifying that scope belongs
// to an active system owner/admin. The role check and insert share one system
// transaction so a demotion cannot race the write.
func (s *Service) EncryptAndStoreAdmin(ctx context.Context, scope db.Scope, input CreateSecretInput) (*SecretMetadata, error) {
	if input.WorkspaceID != nil {
		return nil, fmt.Errorf("%w: admin secret store is global-only", ErrInvalidSecret)
	}
	prepared, payload, err := s.prepareSecretForInsert(input)
	if err != nil {
		return nil, err
	}

	var result *SecretMetadata
	err = db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireSystemAdminTx(ctx, tx, scope); err != nil {
			return err
		}
		meta, err := s.insertSecretTx(ctx, tx, prepared, payload)
		if err != nil {
			return err
		}
		result = meta
		return nil
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	return result, nil
}

// EncryptAndStoreSystem encrypts and stores a secret (global or workspace-scoped) inside db.WithSystemTx.
// Strictly for internal Hub bootstrap/system callers; never exposed directly to non-system RPCs.
func (s *Service) EncryptAndStoreSystem(ctx context.Context, input CreateSecretInput) (*SecretMetadata, error) {
	prepared, payload, err := s.prepareSecretForInsert(input)
	if err != nil {
		return nil, err
	}

	var result *SecretMetadata
	err = db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		meta, err := s.insertSecretTx(ctx, tx, prepared, payload)
		if err != nil {
			return err
		}
		result = meta
		return nil
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	return result, nil
}

// DecryptSecretSystem retrieves and decrypts a secret strictly inside db.WithSystemTx.
// This method is internal-only and must NEVER be exposed over RPC.
func (s *Service) DecryptSecretSystem(ctx context.Context, secretID uuid.UUID) (*DecryptedSecret, error) {
	if secretID == uuid.Nil {
		return nil, fmt.Errorf("%w: secret id must not be nil", ErrInvalidSecret)
	}

	var (
		meta           SecretMetadata
		encryptedValue []byte
		ivNonce        []byte
	)
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT id, workspace_id, name, secret_type, encrypted_value, iv_nonce,
			       key_version, aad_version, expires_at, created_at, updated_at
			FROM secrets
			WHERE id = $1`, secretID,
		).Scan(
			&meta.ID,
			&meta.WorkspaceID,
			&meta.Name,
			&meta.SecretType,
			&encryptedValue,
			&ivNonce,
			&meta.KeyVersion,
			&meta.AADVersion,
			&meta.ExpiresAt,
			&meta.CreatedAt,
			&meta.UpdatedAt,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrSecretNotFound
		}
		return nil, mapPGError(err)
	}

	if meta.ExpiresAt != nil && !meta.ExpiresAt.After(s.now()) {
		return nil, ErrSecretExpired
	}

	plaintext, err := s.keyring.Decrypt(
		meta.KeyVersion,
		meta.AADVersion,
		meta.ID,
		meta.WorkspaceID,
		meta.Name,
		meta.SecretType,
		encryptedValue,
		ivNonce,
	)
	if err != nil {
		return nil, err
	}

	return &DecryptedSecret{
		Metadata:  meta,
		Plaintext: plaintext,
	}, nil
}

// DeleteSecretByID deletes a secret inside db.WithScopeTx enforcing PostgreSQL RLS.
func (s *Service) DeleteSecretByID(ctx context.Context, scope db.Scope, secretID uuid.UUID, workspaceID *uuid.UUID, idempotencyKey string) (bool, error) {
	if secretID == uuid.Nil {
		return false, fmt.Errorf("%w: secret id must not be nil", ErrInvalidSecret)
	}
	if workspaceID != nil && *workspaceID == uuid.Nil {
		return false, fmt.Errorf("%w: workspace_id must not be nil UUID", ErrInvalidSecret)
	}
	if len(idempotencyKey) > maxIdempotencyKeyLen {
		return false, fmt.Errorf("%w: idempotency_key exceeds %d characters", ErrInvalidSecret, maxIdempotencyKeyLen)
	}

	var deleted bool
	err := db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if idempotencyKey != "" && workspaceID != nil {
			reqHash := hashDeleteRequest(secretID, *workspaceID)
			cached, replay, err := s.claimIdempotency(ctx, tx, *workspaceID, idempotencyKey, idempotencyOpDelete, reqHash)
			if err != nil {
				return err
			}
			if replay {
				var resp struct {
					Deleted bool `json:"deleted"`
				}
				if err := json.Unmarshal(cached, &resp); err != nil {
					return fmt.Errorf("vault: decode cached delete response: %w", err)
				}
				deleted = resp.Deleted
				return nil
			}
		}

		tag, err := tx.Exec(ctx, `
			DELETE FROM secrets
			WHERE id = $1
			  AND ($2::uuid IS NULL OR workspace_id = $2::uuid)`,
			secretID, workspaceID,
		)
		if err != nil {
			return err
		}
		deleted = tag.RowsAffected() > 0
		if deleted && workspaceID != nil {
			actor := audit.SystemActor()
			if scope.UserID != nil {
				actor = audit.UserActor(*scope.UserID)
			}
			idCopy := secretID
			if err := audit.RecordTx(ctx, tx, audit.Event{
				WorkspaceID:  workspaceID,
				Source:       audit.SourceSecret,
				EventType:    "secret.deleted",
				Actor:        actor,
				ResourceType: "secret",
				ResourceID:   &idCopy,
				SourceID:     idCopy.String(),
			}); err != nil {
				return err
			}
		}

		if idempotencyKey != "" && workspaceID != nil {
			payload, err := json.Marshal(struct {
				Deleted bool `json:"deleted"`
			}{Deleted: deleted})
			if err != nil {
				return err
			}
			if err := s.completeIdempotency(ctx, tx, *workspaceID, idempotencyKey, payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, mapPGError(err)
	}
	return deleted, nil
}

// ListSecretsMetadataByScope returns non-secret metadata only (never plaintext or ciphertext)
// inside db.WithScopeReadOnlyTx.
func (s *Service) ListSecretsMetadataByScope(ctx context.Context, scope db.Scope, workspaceID *uuid.UUID) ([]SecretMetadata, error) {
	if workspaceID != nil && *workspaceID == uuid.Nil {
		return nil, fmt.Errorf("%w: workspace_id must not be nil UUID", ErrInvalidSecret)
	}

	var out []SecretMetadata
	err := db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, name, secret_type, key_version, aad_version, expires_at, created_at, updated_at
			FROM secrets
			WHERE ($1::uuid IS NULL OR workspace_id = $1::uuid)
			ORDER BY name ASC, created_at ASC, id ASC`,
			workspaceID,
		)
		if err != nil {
			return err
		}
		defer rows.Close()

		for rows.Next() {
			var m SecretMetadata
			if err := rows.Scan(
				&m.ID,
				&m.WorkspaceID,
				&m.Name,
				&m.SecretType,
				&m.KeyVersion,
				&m.AADVersion,
				&m.ExpiresAt,
				&m.CreatedAt,
				&m.UpdatedAt,
			); err != nil {
				return err
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	return out, nil
}

// DeleteGlobalSecretAsAdmin deletes a workspace_id IS NULL secret after verifying
// that scope belongs to an active system owner/admin.
func (s *Service) DeleteGlobalSecretAsAdmin(ctx context.Context, scope db.Scope, secretID uuid.UUID) (bool, error) {
	if secretID == uuid.Nil {
		return false, fmt.Errorf("%w: secret id must not be nil", ErrInvalidSecret)
	}
	var deleted bool
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireSystemAdminTx(ctx, tx, scope); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM secrets WHERE id = $1 AND workspace_id IS NULL`, secretID)
		if err != nil {
			return err
		}
		deleted = tag.RowsAffected() > 0
		if deleted {
			actor := audit.SystemActor()
			if scope.UserID != nil {
				actor = audit.UserActor(*scope.UserID)
			}
			idCopy := secretID
			if err := audit.RecordTx(ctx, tx, audit.Event{
				Source:       audit.SourceSecret,
				EventType:    "secret.deleted",
				Actor:        actor,
				ResourceType: "secret",
				ResourceID:   &idCopy,
				SourceID:     idCopy.String(),
			}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, mapPGError(err)
	}
	return deleted, nil
}

// ListGlobalSecretsMetadataAsAdmin lists workspace_id IS NULL secret metadata
// after verifying that scope belongs to an active system owner/admin.
func (s *Service) ListGlobalSecretsMetadataAsAdmin(ctx context.Context, scope db.Scope) ([]SecretMetadata, error) {
	var out []SecretMetadata
	err := db.WithSystemTx(ctx, s.pool, func(ctx context.Context, tx pgx.Tx) error {
		if err := requireSystemAdminTx(ctx, tx, scope); err != nil {
			return err
		}
		rows, err := tx.Query(ctx, `
			SELECT id, workspace_id, name, secret_type, key_version, aad_version, expires_at, created_at, updated_at
			FROM secrets
			WHERE workspace_id IS NULL
			ORDER BY name ASC, created_at ASC, id ASC`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m SecretMetadata
			if err := rows.Scan(
				&m.ID,
				&m.WorkspaceID,
				&m.Name,
				&m.SecretType,
				&m.KeyVersion,
				&m.AADVersion,
				&m.ExpiresAt,
				&m.CreatedAt,
				&m.UpdatedAt,
			); err != nil {
				return err
			}
			out = append(out, m)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, mapPGError(err)
	}
	return out, nil
}

func requireSystemAdminTx(ctx context.Context, tx pgx.Tx, scope db.Scope) error {
	if scope.UserID == nil || *scope.UserID == uuid.Nil {
		return fmt.Errorf("%w: user identity required for global secret management", ErrPermissionDenied)
	}
	var role, status string
	if err := tx.QueryRow(ctx, `SELECT system_role, status FROM users WHERE id = $1`, *scope.UserID).Scan(&role, &status); err != nil {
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

// CreateSecret implements hubv1connect.VaultServiceHandler.
func (s *Service) CreateSecret(ctx context.Context, req *connect.Request[hubv1.CreateSecretRequest]) (*connect.Response[hubv1.CreateSecretResponse], error) {
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}

	msg := req.Msg
	secretType, err := protoSecretTypeToDB(msg.GetSecretType())
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	var expiresAt *time.Time
	if msg.GetExpiresAt() != nil {
		t := msg.GetExpiresAt().AsTime().UTC()
		expiresAt = &t
	}

	if msg.GetWorkspaceId() == "" {
		meta, err := s.EncryptAndStoreAdmin(ctx, scope, CreateSecretInput{
			WorkspaceID:     nil,
			Name:            msg.GetName(),
			SecretType:      secretType,
			Plaintext:       []byte(msg.GetPlaintextValue()),
			ExpiresAt:       expiresAt,
			CreatedByUserID: scope.UserID,
			IdempotencyKey:  msg.GetIdempotencyKey(),
		})
		if err != nil {
			return nil, toConnectError(err)
		}
		return connect.NewResponse(&hubv1.CreateSecretResponse{
			Secret: secretMetadataToProto(meta),
		}), nil
	}

	wsID, err := uuid.Parse(msg.GetWorkspaceId())
	if err != nil || wsID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workspace_id"))
	}

	effectiveScope := scope
	if effectiveScope.WorkspaceID != nil {
		if *effectiveScope.WorkspaceID != wsID {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
		}
	} else {
		effectiveScope.WorkspaceID = &wsID
	}

	input := CreateSecretInput{
		WorkspaceID:     &wsID,
		Name:            msg.GetName(),
		SecretType:      secretType,
		Plaintext:       []byte(msg.GetPlaintextValue()),
		ExpiresAt:       expiresAt,
		CreatedByUserID: effectiveScope.UserID,
		IdempotencyKey:  msg.GetIdempotencyKey(),
	}

	meta, err := s.EncryptAndStore(ctx, effectiveScope, input)
	if err != nil {
		return nil, toConnectError(err)
	}

	return connect.NewResponse(&hubv1.CreateSecretResponse{
		Secret: secretMetadataToProto(meta),
	}), nil
}

// DeleteSecret implements hubv1connect.VaultServiceHandler.
func (s *Service) DeleteSecret(ctx context.Context, req *connect.Request[hubv1.DeleteSecretRequest]) (*connect.Response[hubv1.DeleteSecretResponse], error) {
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}

	msg := req.Msg
	secretID, err := uuid.Parse(msg.GetSecretId())
	if err != nil || secretID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid secret_id"))
	}

	effectiveScope := scope
	var filterWS *uuid.UUID
	if msg.GetWorkspaceId() != "" {
		wsID, err := uuid.Parse(msg.GetWorkspaceId())
		if err != nil || wsID == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workspace_id"))
		}
		if effectiveScope.WorkspaceID != nil && *effectiveScope.WorkspaceID != wsID {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
		}
		effectiveScope.WorkspaceID = &wsID
		filterWS = &wsID
	} else {
		deleted, err := s.DeleteGlobalSecretAsAdmin(ctx, scope, secretID)
		if err != nil {
			return nil, toConnectError(err)
		}
		return connect.NewResponse(&hubv1.DeleteSecretResponse{Deleted: deleted}), nil
	}

	deleted, err := s.DeleteSecretByID(ctx, effectiveScope, secretID, filterWS, msg.GetIdempotencyKey())
	if err != nil {
		return nil, toConnectError(err)
	}
	return connect.NewResponse(&hubv1.DeleteSecretResponse{
		Deleted: deleted,
	}), nil
}

// ListSecretsMetadata implements hubv1connect.VaultServiceHandler.
func (s *Service) ListSecretsMetadata(ctx context.Context, req *connect.Request[hubv1.ListSecretsMetadataRequest]) (*connect.Response[hubv1.ListSecretsMetadataResponse], error) {
	scope, ok := s.scopeExtractor(ctx)
	if !ok {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("authentication scope required"))
	}

	effectiveScope := scope
	var filterWS *uuid.UUID
	if req.Msg.GetWorkspaceId() != "" {
		wsID, err := uuid.Parse(req.Msg.GetWorkspaceId())
		if err != nil || wsID == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workspace_id"))
		}
		if effectiveScope.WorkspaceID != nil && *effectiveScope.WorkspaceID != wsID {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
		}
		effectiveScope.WorkspaceID = &wsID
		filterWS = &wsID
	}

	var (
		items []SecretMetadata
		err   error
	)
	if filterWS == nil {
		items, err = s.ListGlobalSecretsMetadataAsAdmin(ctx, scope)
	} else {
		items, err = s.ListSecretsMetadataByScope(ctx, effectiveScope, filterWS)
	}
	if err != nil {
		return nil, toConnectError(err)
	}

	pbItems := make([]*hubv1.SecretMetadata, 0, len(items))
	for i := range items {
		pbItems = append(pbItems, secretMetadataToProto(&items[i]))
	}
	return connect.NewResponse(&hubv1.ListSecretsMetadataResponse{
		Secrets: pbItems,
	}), nil
}

// UpsertModelProvider delegates to the configured CatalogHandler.
func (s *Service) UpsertModelProvider(ctx context.Context, req *connect.Request[hubv1.UpsertModelProviderRequest]) (*connect.Response[hubv1.UpsertModelProviderResponse], error) {
	if s.catalog == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("catalog service is not configured"))
	}
	return s.catalog.UpsertModelProvider(ctx, req)
}

// ListModelProviders delegates to the configured CatalogHandler.
func (s *Service) ListModelProviders(ctx context.Context, req *connect.Request[hubv1.ListModelProvidersRequest]) (*connect.Response[hubv1.ListModelProvidersResponse], error) {
	if s.catalog == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("catalog service is not configured"))
	}
	return s.catalog.ListModelProviders(ctx, req)
}

// DeleteModelProvider delegates to the configured CatalogHandler.
func (s *Service) DeleteModelProvider(ctx context.Context, req *connect.Request[hubv1.DeleteModelProviderRequest]) (*connect.Response[hubv1.DeleteModelProviderResponse], error) {
	if s.catalog == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("catalog service is not configured"))
	}
	return s.catalog.DeleteModelProvider(ctx, req)
}

// UpsertModel delegates to the configured CatalogHandler.
func (s *Service) UpsertModel(ctx context.Context, req *connect.Request[hubv1.UpsertModelRequest]) (*connect.Response[hubv1.UpsertModelResponse], error) {
	if s.catalog == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("catalog service is not configured"))
	}
	return s.catalog.UpsertModel(ctx, req)
}

// ListModels delegates to the configured CatalogHandler.
func (s *Service) ListModels(ctx context.Context, req *connect.Request[hubv1.ListModelsRequest]) (*connect.Response[hubv1.ListModelsResponse], error) {
	if s.catalog == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("catalog service is not configured"))
	}
	return s.catalog.ListModels(ctx, req)
}

// DeleteModel delegates to the configured CatalogHandler.
func (s *Service) DeleteModel(ctx context.Context, req *connect.Request[hubv1.DeleteModelRequest]) (*connect.Response[hubv1.DeleteModelResponse], error) {
	if s.catalog == nil {
		return nil, connect.NewError(connect.CodeUnimplemented, errors.New("catalog service is not configured"))
	}
	return s.catalog.DeleteModel(ctx, req)
}

func (s *Service) prepareSecretForInsert(input CreateSecretInput) (CreateSecretInput, EncryptedPayload, error) {
	name := strings.TrimSpace(input.Name)
	if name == "" || len(name) > maxSecretNameLen {
		return CreateSecretInput{}, EncryptedPayload{}, fmt.Errorf("%w: name must be 1..%d characters", ErrInvalidSecret, maxSecretNameLen)
	}
	if !isValidDBSecretType(input.SecretType) {
		return CreateSecretInput{}, EncryptedPayload{}, fmt.Errorf("%w: unsupported secret_type %q", ErrInvalidSecret, input.SecretType)
	}
	if len(input.Plaintext) == 0 {
		return CreateSecretInput{}, EncryptedPayload{}, fmt.Errorf("%w: plaintext_value must not be empty", ErrInvalidSecret)
	}
	if input.WorkspaceID != nil && *input.WorkspaceID == uuid.Nil {
		return CreateSecretInput{}, EncryptedPayload{}, fmt.Errorf("%w: workspace_id must not be nil UUID", ErrInvalidSecret)
	}
	if input.CreatedByUserID != nil && *input.CreatedByUserID == uuid.Nil {
		return CreateSecretInput{}, EncryptedPayload{}, fmt.Errorf("%w: created_by_user_id must not be nil UUID", ErrInvalidSecret)
	}
	if len(input.IdempotencyKey) > maxIdempotencyKeyLen {
		return CreateSecretInput{}, EncryptedPayload{}, fmt.Errorf("%w: idempotency_key exceeds %d characters", ErrInvalidSecret, maxIdempotencyKeyLen)
	}

	id := input.ID
	if id == uuid.Nil {
		var err error
		id, err = uuid.NewV7()
		if err != nil {
			id = uuid.New()
		}
	}

	prepared := input
	prepared.ID = id
	prepared.Name = name

	payload, err := s.keyring.Encrypt(id, prepared.WorkspaceID, prepared.Name, prepared.SecretType, prepared.Plaintext)
	if err != nil {
		return CreateSecretInput{}, EncryptedPayload{}, err
	}
	return prepared, payload, nil
}

func (s *Service) insertSecretTx(ctx context.Context, tx pgx.Tx, input CreateSecretInput, payload EncryptedPayload) (*SecretMetadata, error) {
	if input.IdempotencyKey != "" && input.WorkspaceID != nil {
		reqHash := hashCreateRequest(input)
		cached, replay, err := s.claimIdempotency(ctx, tx, *input.WorkspaceID, input.IdempotencyKey, idempotencyOpCreate, reqHash)
		if err != nil {
			return nil, err
		}
		if replay {
			var meta SecretMetadata
			if err := json.Unmarshal(cached, &meta); err != nil {
				return nil, fmt.Errorf("vault: decode cached secret metadata: %w", err)
			}
			return &meta, nil
		}
	}

	var meta SecretMetadata
	err := tx.QueryRow(ctx, `
		INSERT INTO secrets (
			id, workspace_id, name, secret_type,
			encrypted_value, iv_nonce, key_version, aad_version,
			expires_at, created_by_user_id
		) VALUES (
			$1, $2, $3, $4,
			$5, $6, $7, $8,
			$9, $10
		)
		RETURNING id, workspace_id, name, secret_type, key_version, aad_version, expires_at, created_at, updated_at`,
		input.ID,
		input.WorkspaceID,
		input.Name,
		input.SecretType,
		payload.Ciphertext,
		payload.Nonce,
		payload.KeyVersion,
		payload.AADVersion,
		input.ExpiresAt,
		input.CreatedByUserID,
	).Scan(
		&meta.ID,
		&meta.WorkspaceID,
		&meta.Name,
		&meta.SecretType,
		&meta.KeyVersion,
		&meta.AADVersion,
		&meta.ExpiresAt,
		&meta.CreatedAt,
		&meta.UpdatedAt,
	)
	if err != nil {
		return nil, err
	}

	if input.IdempotencyKey != "" && input.WorkspaceID != nil {
		rawMeta, err := json.Marshal(meta)
		if err != nil {
			return nil, err
		}
		if err := s.completeIdempotency(ctx, tx, *input.WorkspaceID, input.IdempotencyKey, rawMeta); err != nil {
			return nil, err
		}
	}
	if !strings.HasPrefix(input.Name, "notify-channel-") {
		actor := audit.SystemActor()
		if input.CreatedByUserID != nil {
			actor = audit.UserActor(*input.CreatedByUserID)
		}
		secretID := meta.ID
		if err := audit.RecordTx(ctx, tx, audit.Event{
			WorkspaceID:  meta.WorkspaceID,
			Source:       audit.SourceSecret,
			EventType:    "secret.created",
			Actor:        actor,
			ResourceType: "secret",
			ResourceID:   &secretID,
			Summary:      "secret created: " + meta.Name,
			Payload:      map[string]any{"name": meta.Name, "secret_type": meta.SecretType},
			SourceID:     secretID.String(),
		}); err != nil {
			return nil, err
		}
	}
	return &meta, nil
}

func (s *Service) claimIdempotency(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID, key, operation, reqHash string) ([]byte, bool, error) {
	expiresAt := s.now().UTC().Add(idempotencyTTL)
	tag, err := tx.Exec(ctx, `
		INSERT INTO hub_idempotency_keys (workspace_id, idempotency_key, operation, request_hash, status, expires_at)
		VALUES ($1, $2, $3, $4, 'in_progress', $5)
		ON CONFLICT (workspace_id, idempotency_key) DO NOTHING`,
		workspaceID, key, operation, reqHash, expiresAt,
	)
	if err != nil {
		return nil, false, err
	}
	if tag.RowsAffected() == 1 {
		return nil, false, nil
	}

	var existingOp, existingHash, status string
	var payload []byte
	var existingExpires time.Time
	err = tx.QueryRow(ctx, `
		SELECT operation, request_hash, status, response_payload, expires_at
		FROM hub_idempotency_keys
		WHERE workspace_id = $1 AND idempotency_key = $2
		FOR UPDATE`,
		workspaceID, key,
	).Scan(&existingOp, &existingHash, &status, &payload, &existingExpires)
	if err != nil {
		return nil, false, err
	}
	if !existingExpires.After(s.now()) || status == "failed" {
		if _, err := tx.Exec(ctx, `
			UPDATE hub_idempotency_keys
			SET operation = $3, request_hash = $4, status = 'in_progress', response_payload = NULL, expires_at = $5
			WHERE workspace_id = $1 AND idempotency_key = $2`,
			workspaceID, key, operation, reqHash, expiresAt,
		); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
	if existingOp != operation || existingHash != reqHash {
		return nil, false, ErrIdempotencyConflict
	}
	if status == "completed" && len(payload) > 0 {
		return payload, true, nil
	}
	return nil, false, ErrIdempotencyConflict
}

func (s *Service) completeIdempotency(ctx context.Context, tx pgx.Tx, workspaceID uuid.UUID, key string, payload []byte) error {
	_, err := tx.Exec(ctx, `
		UPDATE hub_idempotency_keys
		SET status = 'completed', response_payload = $3
		WHERE workspace_id = $1 AND idempotency_key = $2`,
		workspaceID, key, payload,
	)
	return err
}

func hashCreateRequest(input CreateSecretInput) string {
	ptSum := sha256.Sum256(input.Plaintext)
	expStr := ""
	if input.ExpiresAt != nil {
		expStr = input.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	wsStr := "global"
	if input.WorkspaceID != nil {
		wsStr = input.WorkspaceID.String()
	}
	raw := fmt.Sprintf("%s|%s|%s|%s|%s", wsStr, input.Name, input.SecretType, expStr, hex.EncodeToString(ptSum[:]))
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func hashDeleteRequest(secretID, workspaceID uuid.UUID) string {
	raw := fmt.Sprintf("%s|%s", workspaceID.String(), secretID.String())
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func secretMetadataToProto(m *SecretMetadata) *hubv1.SecretMetadata {
	if m == nil {
		return nil
	}
	wsID := ""
	if m.WorkspaceID != nil {
		wsID = m.WorkspaceID.String()
	}
	var expiresAt *timestamppb.Timestamp
	if m.ExpiresAt != nil {
		expiresAt = timestamppb.New(*m.ExpiresAt)
	}
	return &hubv1.SecretMetadata{
		Id:          m.ID.String(),
		WorkspaceId: wsID,
		Name:        m.Name,
		SecretType:  dbSecretTypeToProto(m.SecretType),
		KeyVersion:  m.KeyVersion,
		AadVersion:  int32(m.AADVersion),
		ExpiresAt:   expiresAt,
		CreatedAt:   timestamppb.New(m.CreatedAt),
		UpdatedAt:   timestamppb.New(m.UpdatedAt),
	}
}

func protoSecretTypeToDB(st hubv1.SecretType) (string, error) {
	switch st {
	case hubv1.SecretType_SECRET_TYPE_API_KEY:
		return "api_key", nil
	case hubv1.SecretType_SECRET_TYPE_OAUTH_TOKEN:
		return "oauth_token", nil
	case hubv1.SecretType_SECRET_TYPE_GIT_TOKEN:
		return "git_token", nil
	case hubv1.SecretType_SECRET_TYPE_SSH_KEY:
		return "ssh_key", nil
	case hubv1.SecretType_SECRET_TYPE_WG_PRESHARED_KEY:
		return "wg_preshared_key", nil
	case hubv1.SecretType_SECRET_TYPE_ENDPOINT_TOKEN:
		return "endpoint_token", nil
	case hubv1.SecretType_SECRET_TYPE_ENV_VAR:
		return "env_var", nil
	default:
		return "", fmt.Errorf("%w: secret_type %v is unspecified or invalid", ErrInvalidSecret, st)
	}
}

func dbSecretTypeToProto(st string) hubv1.SecretType {
	switch st {
	case "api_key":
		return hubv1.SecretType_SECRET_TYPE_API_KEY
	case "oauth_token":
		return hubv1.SecretType_SECRET_TYPE_OAUTH_TOKEN
	case "git_token":
		return hubv1.SecretType_SECRET_TYPE_GIT_TOKEN
	case "ssh_key":
		return hubv1.SecretType_SECRET_TYPE_SSH_KEY
	case "wg_preshared_key":
		return hubv1.SecretType_SECRET_TYPE_WG_PRESHARED_KEY
	case "endpoint_token":
		return hubv1.SecretType_SECRET_TYPE_ENDPOINT_TOKEN
	case "env_var":
		return hubv1.SecretType_SECRET_TYPE_ENV_VAR
	default:
		return hubv1.SecretType_SECRET_TYPE_UNSPECIFIED
	}
}

func isValidDBSecretType(st string) bool {
	switch st {
	case "api_key", "oauth_token", "git_token", "ssh_key", "wg_preshared_key", "endpoint_token", "env_var":
		return true
	default:
		return false
	}
}

func mapPGError(err error) error {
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
		return fmt.Errorf("%w: %s", ErrSecretAlreadyExists, pgErr.Message)
	case "23514", "22023":
		return fmt.Errorf("%w: %s", ErrInvalidSecret, pgErr.Message)
	default:
		return err
	}
}

func toConnectError(err error) error {
	switch {
	case errors.Is(err, ErrPermissionDenied), errors.Is(err, ErrGlobalSecretRequiresSys):
		return connect.NewError(connect.CodePermissionDenied, err)
	case errors.Is(err, ErrSecretAlreadyExists), errors.Is(err, ErrIdempotencyConflict):
		return connect.NewError(connect.CodeAlreadyExists, err)
	case errors.Is(err, ErrSecretNotFound):
		return connect.NewError(connect.CodeNotFound, err)
	case errors.Is(err, ErrInvalidSecret), errors.Is(err, db.ErrMissingPrincipal), errors.Is(err, db.ErrMissingWorkspaceID), errors.Is(err, db.ErrNilUUID):
		return connect.NewError(connect.CodeInvalidArgument, err)
	default:
		return connect.NewError(connect.CodeInternal, errors.New("internal vault error"))
	}
}
