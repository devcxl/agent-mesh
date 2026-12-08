package storage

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
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	defaultUploadTTL      = 15 * time.Minute
	defaultDownloadTTL    = 15 * time.Minute
	defaultIdempotencyTTL = 24 * time.Hour
	defaultMaxUploadBytes = 512 * 1024 * 1024 // 512 MiB
)

// ErrObjectNotFound is returned by Backend.HeadObject when the object does not exist.
var ErrObjectNotFound = errors.New("storage: object not found")

// PresignedRequest holds a presigned HTTP upload or download target and required headers.
type PresignedRequest struct {
	URL       string
	Method    string
	Headers   map[string]string
	ExpiresAt time.Time
}

// ObjectMeta holds metadata returned by Backend.HeadObject.
type ObjectMeta struct {
	SizeBytes   int64
	SHA256Hex   string
	ContentType string
	ETag        string
}

// Backend abstracts presigned URL generation and object lifecycle operations across S3/R2/MinIO and local storage.
type Backend interface {
	PresignPut(ctx context.Context, key string, contentLength int64, sha256Hex string, contentType string, ttl time.Duration) (PresignedRequest, error)
	PresignGet(ctx context.Context, key string, filename string, ttl time.Duration) (PresignedRequest, error)
	HeadObject(ctx context.Context, key string) (ObjectMeta, error)
	DeleteObject(ctx context.Context, key string) error
}

// NamedBackend is an optional interface implemented by backends that report their DB storage_backend identifier.
type NamedBackend interface {
	BackendName() string
}

// ObjectKey returns the workspace-isolated content-addressed object key.
func ObjectKey(workspaceID uuid.UUID, sha256Hex string) string {
	return fmt.Sprintf("workspaces/%s/blobs/%s", workspaceID.String(), strings.ToLower(sha256Hex))
}

type scopeContextKey struct{}

// WithScope attaches a db.Scope to ctx for StorageService handlers.
func WithScope(ctx context.Context, scope db.Scope) context.Context {
	return context.WithValue(ctx, scopeContextKey{}, scope)
}

// ScopeFromContext extracts a db.Scope attached via WithScope.
func ScopeFromContext(ctx context.Context) (db.Scope, bool) {
	scope, ok := ctx.Value(scopeContextKey{}).(db.Scope)
	return scope, ok
}

// ScopeResolver resolves the authenticated caller's db.Scope from a request context.
type ScopeResolver func(ctx context.Context) (db.Scope, error)

// ServiceConfig configures StorageService.
type ServiceConfig struct {
	Pool           *pgxpool.Pool
	Backend        Backend
	BackendType    string // Optional override: "local", "s3", "r2", "minio".
	UploadTTL      time.Duration
	DownloadTTL    time.Duration
	IdempotencyTTL time.Duration
	MaxUploadBytes int64
	ScopeResolver  ScopeResolver
	Now            func() time.Time
}

// Service implements hubv1connect.StorageServiceHandler.
type Service struct {
	pool           *pgxpool.Pool
	backend        Backend
	backendType    string
	uploadTTL      time.Duration
	downloadTTL    time.Duration
	idempotencyTTL time.Duration
	maxUploadBytes int64
	scopeResolver  ScopeResolver
	now            func() time.Time
}

var _ hubv1connect.StorageServiceHandler = (*Service)(nil)

// NewService constructs a StorageService handler.
func NewService(cfg ServiceConfig) (*Service, error) {
	if cfg.Pool == nil {
		return nil, errors.New("storage: pool must not be nil")
	}
	if cfg.Backend == nil {
		return nil, errors.New("storage: backend must not be nil")
	}
	backendType := strings.ToLower(strings.TrimSpace(cfg.BackendType))
	if backendType == "" {
		if nb, ok := cfg.Backend.(NamedBackend); ok {
			backendType = strings.ToLower(strings.TrimSpace(nb.BackendName()))
		}
	}
	if backendType == "" {
		backendType = "s3"
	}
	switch backendType {
	case "local", "s3", "r2", "minio":
	default:
		return nil, fmt.Errorf("storage: unsupported backend type %q", backendType)
	}

	uploadTTL := cfg.UploadTTL
	if uploadTTL <= 0 {
		uploadTTL = defaultUploadTTL
	}
	downloadTTL := cfg.DownloadTTL
	if downloadTTL <= 0 {
		downloadTTL = defaultDownloadTTL
	}
	idemTTL := cfg.IdempotencyTTL
	if idemTTL <= 0 {
		idemTTL = defaultIdempotencyTTL
	}
	maxBytes := cfg.MaxUploadBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxUploadBytes
	}
	resolver := cfg.ScopeResolver
	if resolver == nil {
		resolver = func(ctx context.Context) (db.Scope, error) {
			s, ok := ScopeFromContext(ctx)
			if !ok {
				return db.Scope{}, errors.New("missing auth scope")
			}
			return s, nil
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	return &Service{
		pool:           cfg.Pool,
		backend:        cfg.Backend,
		backendType:    backendType,
		uploadTTL:      uploadTTL,
		downloadTTL:    downloadTTL,
		idempotencyTTL: idemTTL,
		maxUploadBytes: maxBytes,
		scopeResolver:  resolver,
		now:            nowFn,
	}, nil
}

// CreateUploadURL issues a presigned upload URL or fast-paths deduplicated blobs in the same workspace.
func (s *Service) CreateUploadURL(
	ctx context.Context,
	req *connect.Request[hubv1.CreateUploadURLRequest],
) (*connect.Response[hubv1.CreateUploadURLResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}

	scope, wsID, err := s.resolveWorkspaceScope(ctx, req.Msg.WorkspaceId)
	if err != nil {
		return nil, err
	}

	var sessionID *uuid.UUID
	if req.Msg.SessionId != "" {
		parsed, err := uuid.Parse(req.Msg.SessionId)
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
		}
		sessionID = &parsed
	}

	filename := strings.TrimSpace(req.Msg.Filename)
	if filename == "" || len(filename) > 255 || strings.ContainsAny(filename, "/\\\x00") {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid filename"))
	}
	filename, _ = protocol.RedactText(filename)
	if len(filename) > 255 {
		filename = filename[:255]
	}

	mimeType := strings.TrimSpace(req.Msg.MimeType)
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	if len(mimeType) > 128 || strings.ContainsAny(mimeType, "\r\n\x00") {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid mime_type"))
	}

	if req.Msg.SizeBytes < 0 || req.Msg.SizeBytes > s.maxUploadBytes {
		return nil, connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("size_bytes must be between 0 and %d", s.maxUploadBytes))
	}

	sha256Hex, err := normalizeSHA256Hex(req.Msg.Sha256)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	kind, err := attachmentKindToDB(req.Msg.Kind)
	if err != nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, err)
	}

	metadataBytes := []byte("{}")
	if strings.TrimSpace(req.Msg.MetadataJson) != "" {
		rawMeta := []byte(req.Msg.MetadataJson)
		if !json.Valid(rawMeta) {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("metadata_json must be valid JSON"))
		}
		metadataBytes, _ = protocol.RedactJSON(rawMeta)
	}

	if len(req.Msg.IdempotencyKey) > 160 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("idempotency_key exceeds 160 characters"))
	}

	objectKey := ObjectKey(wsID, sha256Hex)
	reqHash := hashStrings(
		"CreateUploadURL",
		wsID.String(),
		req.Msg.SessionId,
		filename,
		mimeType,
		fmt.Sprintf("%d", req.Msg.SizeBytes),
		sha256Hex,
		kind,
		string(metadataBytes),
	)

	var resp *hubv1.CreateUploadURLResponse
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if req.Msg.IdempotencyKey != "" {
			cached, hit, err := s.claimIdempotency(ctx, tx, wsID, req.Msg.IdempotencyKey, "storage.CreateUploadURL", reqHash)
			if err != nil {
				return err
			}
			if hit {
				var out hubv1.CreateUploadURLResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return fmt.Errorf("unmarshal cached CreateUploadURL response: %w", err)
				}
				resp = &out
				return nil
			}
		}

		// Lock any existing storage_objects row for (workspace_id, storage_backend, sha256).
		var existingID uuid.UUID
		var existingSize int64
		var existingStatus string
		foundObj := false
		err := tx.QueryRow(ctx, `
			SELECT id, size_bytes, gc_status
			FROM storage_objects
			WHERE workspace_id = $1 AND storage_backend = $2 AND sha256 = $3
			FOR UPDATE`,
			wsID, s.backendType, sha256Hex,
		).Scan(&existingID, &existingSize, &existingStatus)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil {
			foundObj = true
		}

		if foundObj && existingStatus == "active" {
			if existingSize != req.Msg.SizeBytes {
				return connect.NewError(connect.CodeInvalidArgument, errors.New("size_bytes does not match existing object with same sha256"))
			}
			var attID uuid.UUID
			err := tx.QueryRow(ctx, `
				INSERT INTO attachments (
					workspace_id, session_id, uploaded_by_device_id, uploaded_by_user_id,
					kind, filename, mime_type, size_bytes, sha256,
					storage_backend, storage_uri, storage_object_id,
					upload_status, metadata, verified_at, expires_at
				) VALUES (
					$1, $2, $3, $4,
					$5, $6, $7, $8, $9,
					$10, $11, $12,
					'verified', $13, now(), NULL
				)
				RETURNING id`,
				wsID, sessionID, scope.DeviceID, scope.UserID,
				kind, filename, mimeType, req.Msg.SizeBytes, sha256Hex,
				s.backendType, objectKey, existingID,
				metadataBytes,
			).Scan(&attID)
			if err != nil {
				return err
			}

			resp = &hubv1.CreateUploadURLResponse{
				AttachmentId:    attID.String(),
				AlreadyVerified: true,
			}
		} else {
			presigned, err := s.backend.PresignPut(ctx, objectKey, req.Msg.SizeBytes, sha256Hex, mimeType, s.uploadTTL)
			if err != nil {
				return fmt.Errorf("presign put: %w", err)
			}
			expiresAt := presigned.ExpiresAt
			if expiresAt.IsZero() {
				expiresAt = s.now().UTC().Add(s.uploadTTL)
			}

			var attID uuid.UUID
			err = tx.QueryRow(ctx, `
				INSERT INTO attachments (
					workspace_id, session_id, uploaded_by_device_id, uploaded_by_user_id,
					kind, filename, mime_type, size_bytes, sha256,
					storage_backend, storage_uri, storage_object_id,
					upload_status, metadata, verified_at, expires_at
				) VALUES (
					$1, $2, $3, $4,
					$5, $6, $7, $8, $9,
					$10, $11, NULL,
					'pending', $12, NULL, $13
				)
				RETURNING id`,
				wsID, sessionID, scope.DeviceID, scope.UserID,
				kind, filename, mimeType, req.Msg.SizeBytes, sha256Hex,
				s.backendType, objectKey,
				metadataBytes, expiresAt,
			).Scan(&attID)
			if err != nil {
				return err
			}

			resp = &hubv1.CreateUploadURLResponse{
				AttachmentId:    attID.String(),
				UploadUrl:       presigned.URL,
				UploadHeaders:   presigned.Headers,
				ExpiresAt:       timestamppb.New(expiresAt),
				AlreadyVerified: false,
			}
		}

		if req.Msg.IdempotencyKey != "" {
			payload, err := protojson.Marshal(resp)
			if err != nil {
				return err
			}
			if err := s.completeIdempotency(ctx, tx, wsID, req.Msg.IdempotencyKey, payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, mapStorageError(err)
	}
	return connect.NewResponse(resp), nil
}

// ConfirmUpload verifies the uploaded object via Backend.HeadObject, upserts storage_objects, and marks the attachment verified.
func (s *Service) ConfirmUpload(
	ctx context.Context,
	req *connect.Request[hubv1.ConfirmUploadRequest],
) (*connect.Response[hubv1.ConfirmUploadResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}

	scope, wsID, err := s.resolveWorkspaceScope(ctx, req.Msg.WorkspaceId)
	if err != nil {
		return nil, err
	}

	attID, err := uuid.Parse(req.Msg.AttachmentId)
	if err != nil || attID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid attachment_id"))
	}
	if len(req.Msg.IdempotencyKey) > 160 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("idempotency_key exceeds 160 characters"))
	}

	reqHash := hashStrings("ConfirmUpload", wsID.String(), attID.String())

	var resp *hubv1.ConfirmUploadResponse
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if req.Msg.IdempotencyKey != "" {
			cached, hit, err := s.claimIdempotency(ctx, tx, wsID, req.Msg.IdempotencyKey, "storage.ConfirmUpload", reqHash)
			if err != nil {
				return err
			}
			if hit {
				var out hubv1.ConfirmUploadResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return fmt.Errorf("unmarshal cached ConfirmUpload response: %w", err)
				}
				resp = &out
				return nil
			}
		}

		att, err := scanAttachmentRow(tx.QueryRow(ctx, `
			SELECT id, workspace_id, session_id, kind, filename, mime_type, size_bytes, sha256,
			       storage_backend, storage_uri, storage_object_id, upload_status, metadata,
			       verified_at, expires_at, created_at
			FROM attachments
			WHERE id = $1 AND workspace_id = $2
			FOR UPDATE`,
			attID, wsID,
		))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("attachment not found"))
			}
			return err
		}

		if att.uploadStatus == "verified" {
			resp = &hubv1.ConfirmUploadResponse{
				Attachment: att.toProto(),
			}
			if req.Msg.IdempotencyKey != "" {
				payload, err := protojson.Marshal(resp)
				if err != nil {
					return err
				}
				if err := s.completeIdempotency(ctx, tx, wsID, req.Msg.IdempotencyKey, payload); err != nil {
					return err
				}
			}
			return nil
		}

		if att.uploadStatus == "failed" {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("attachment upload already failed"))
		}
		if att.expiresAt != nil && s.now().UTC().After(*att.expiresAt) {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("attachment upload url expired"))
		}
		if att.storageBackend != s.backendType {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("attachment storage_backend %q does not match service backend %q", att.storageBackend, s.backendType))
		}

		// Lock any existing (workspace_id, storage_backend, sha256) row before checking/mutating backend
		// so GC (which uses FOR UPDATE SKIP LOCKED) cannot concurrently delete this object.
		var lockedObjID uuid.UUID
		err = tx.QueryRow(ctx, `
			SELECT id
			FROM storage_objects
			WHERE workspace_id = $1 AND storage_backend = $2 AND sha256 = $3
			FOR UPDATE`,
			wsID, att.storageBackend, att.sha256,
		).Scan(&lockedObjID)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}

		meta, err := s.backend.HeadObject(ctx, att.storageURI)
		if err != nil {
			if errors.Is(err, ErrObjectNotFound) {
				return connect.NewError(connect.CodeFailedPrecondition, errors.New("uploaded object not found in storage"))
			}
			return fmt.Errorf("head object: %w", err)
		}
		if meta.SizeBytes != att.sizeBytes {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("uploaded object size mismatch: got %d want %d", meta.SizeBytes, att.sizeBytes))
		}
		if meta.SHA256Hex != "" && !strings.EqualFold(meta.SHA256Hex, att.sha256) {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("uploaded object sha256 mismatch"))
		}

		var storageObjID uuid.UUID
		err = tx.QueryRow(ctx, `
			INSERT INTO storage_objects (
				workspace_id, storage_backend, sha256, size_bytes, storage_uri, ref_count, gc_status, pending_delete_at
			) VALUES (
				$1, $2, $3, $4, $5, 0, 'active', NULL
			)
			ON CONFLICT (workspace_id, storage_backend, sha256) DO UPDATE
			SET size_bytes = EXCLUDED.size_bytes,
			    storage_uri = EXCLUDED.storage_uri,
			    gc_status = 'active',
			    pending_delete_at = NULL
			RETURNING id`,
			wsID, att.storageBackend, att.sha256, att.sizeBytes, att.storageURI,
		).Scan(&storageObjID)
		if err != nil {
			return err
		}

		updated, err := scanAttachmentRow(tx.QueryRow(ctx, `
			UPDATE attachments
			SET storage_object_id = $3,
			    upload_status = 'verified',
			    verified_at = now()
			WHERE id = $1 AND workspace_id = $2
			RETURNING id, workspace_id, session_id, kind, filename, mime_type, size_bytes, sha256,
			          storage_backend, storage_uri, storage_object_id, upload_status, metadata,
			          verified_at, expires_at, created_at`,
			attID, wsID, storageObjID,
		))
		if err != nil {
			return err
		}

		resp = &hubv1.ConfirmUploadResponse{
			Attachment: updated.toProto(),
		}

		if req.Msg.IdempotencyKey != "" {
			payload, err := protojson.Marshal(resp)
			if err != nil {
				return err
			}
			if err := s.completeIdempotency(ctx, tx, wsID, req.Msg.IdempotencyKey, payload); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, mapStorageError(err)
	}
	return connect.NewResponse(resp), nil
}

// CreateDownloadURL verifies attachment readiness in the caller's workspace and returns a presigned GET URL.
func (s *Service) CreateDownloadURL(
	ctx context.Context,
	req *connect.Request[hubv1.CreateDownloadURLRequest],
) (*connect.Response[hubv1.CreateDownloadURLResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}

	scope, wsID, err := s.resolveWorkspaceScope(ctx, req.Msg.WorkspaceId)
	if err != nil {
		return nil, err
	}

	attID, err := uuid.Parse(req.Msg.AttachmentId)
	if err != nil || attID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid attachment_id"))
	}

	var att attachmentRow
	err = db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		row, err := scanAttachmentRow(tx.QueryRow(ctx, `
			SELECT a.id, a.workspace_id, a.session_id, a.kind, a.filename, a.mime_type, a.size_bytes, a.sha256,
			       a.storage_backend, a.storage_uri, a.storage_object_id, a.upload_status, a.metadata,
			       a.verified_at, a.expires_at, a.created_at
			FROM attachments a
			WHERE a.id = $1 AND a.workspace_id = $2`,
			attID, wsID,
		))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("attachment not found"))
			}
			return err
		}
		if row.uploadStatus != "verified" || row.storageObjectID == nil {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("attachment upload is not verified"))
		}

		var gcStatus string
		if err := tx.QueryRow(ctx, `
			SELECT gc_status
			FROM storage_objects
			WHERE id = $1 AND workspace_id = $2`,
			*row.storageObjectID, wsID,
		).Scan(&gcStatus); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("storage object not found"))
			}
			return err
		}
		if gcStatus == "deleted" {
			return connect.NewError(connect.CodeNotFound, errors.New("storage object has been deleted"))
		}

		att = row
		return nil
	})
	if err != nil {
		return nil, mapStorageError(err)
	}

	presigned, err := s.backend.PresignGet(ctx, att.storageURI, att.filename, s.downloadTTL)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("presign get: %w", err))
	}
	expiresAt := presigned.ExpiresAt
	if expiresAt.IsZero() {
		expiresAt = s.now().UTC().Add(s.downloadTTL)
	}

	return connect.NewResponse(&hubv1.CreateDownloadURLResponse{
		DownloadUrl: presigned.URL,
		ExpiresAt:   timestamppb.New(expiresAt),
		Attachment:  att.toProto(),
	}), nil
}

func (s *Service) resolveWorkspaceScope(ctx context.Context, reqWorkspaceID string) (db.Scope, uuid.UUID, error) {
	scope, err := s.scopeResolver(ctx)
	if err != nil {
		return db.Scope{}, uuid.Nil, connect.NewError(connect.CodeUnauthenticated, err)
	}
	if scope.UserID == nil && scope.DeviceID == nil {
		return db.Scope{}, uuid.Nil, connect.NewError(connect.CodeUnauthenticated, errors.New("missing authenticated principal"))
	}

	var reqWS *uuid.UUID
	if strings.TrimSpace(reqWorkspaceID) != "" {
		parsed, err := uuid.Parse(strings.TrimSpace(reqWorkspaceID))
		if err != nil || parsed == uuid.Nil {
			return db.Scope{}, uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid workspace_id"))
		}
		reqWS = &parsed
	}

	if scope.WorkspaceID != nil && reqWS != nil && *scope.WorkspaceID != *reqWS {
		return db.Scope{}, uuid.Nil, connect.NewError(connect.CodePermissionDenied, errors.New("workspace_id does not match authenticated scope"))
	}
	if scope.WorkspaceID == nil {
		if reqWS == nil {
			return db.Scope{}, uuid.Nil, connect.NewError(connect.CodeInvalidArgument, errors.New("workspace_id is required"))
		}
		scope.WorkspaceID = reqWS
	}
	return scope, *scope.WorkspaceID, nil
}

func (s *Service) claimIdempotency(
	ctx context.Context,
	tx pgx.Tx,
	wsID uuid.UUID,
	key string,
	operation string,
	requestHash string,
) (json.RawMessage, bool, error) {
	expiresAt := s.now().UTC().Add(s.idempotencyTTL)
	if _, err := tx.Exec(ctx, `
		INSERT INTO hub_idempotency_keys (
			workspace_id, idempotency_key, operation, request_hash, status, expires_at
		) VALUES ($1, $2, $3, $4, 'in_progress', $5)
		ON CONFLICT (workspace_id, idempotency_key) DO NOTHING`,
		wsID, key, operation, requestHash, expiresAt,
	); err != nil {
		return nil, false, err
	}

	var existingOp, existingHash, status string
	var payload []byte
	var existingExpires time.Time
	if err := tx.QueryRow(ctx, `
		SELECT operation, request_hash, status, response_payload, expires_at
		FROM hub_idempotency_keys
		WHERE workspace_id = $1 AND idempotency_key = $2
		FOR UPDATE`,
		wsID, key,
	).Scan(&existingOp, &existingHash, &status, &payload, &existingExpires); err != nil {
		return nil, false, err
	}

	now := s.now().UTC()
	if !existingExpires.After(now) {
		// Expired entry: reset and reclaim.
		if _, err := tx.Exec(ctx, `
			UPDATE hub_idempotency_keys
			SET operation = $3,
			    request_hash = $4,
			    status = 'in_progress',
			    response_payload = NULL,
			    expires_at = $5
			WHERE workspace_id = $1 AND idempotency_key = $2`,
			wsID, key, operation, requestHash, expiresAt,
		); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}

	if existingOp != operation || existingHash != requestHash {
		return nil, false, connect.NewError(connect.CodeAlreadyExists, errors.New("idempotency_key already used for a different request"))
	}

	if status == "completed" && len(payload) > 0 {
		return payload, true, nil
	}
	if status == "failed" {
		if _, err := tx.Exec(ctx, `
			UPDATE hub_idempotency_keys
			SET status = 'in_progress',
			    response_payload = NULL,
			    expires_at = $3
			WHERE workspace_id = $1 AND idempotency_key = $2`,
			wsID, key, expiresAt,
		); err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}

	return nil, false, nil
}

func (s *Service) completeIdempotency(
	ctx context.Context,
	tx pgx.Tx,
	wsID uuid.UUID,
	key string,
	payload []byte,
) error {
	_, err := tx.Exec(ctx, `
		UPDATE hub_idempotency_keys
		SET status = 'completed',
		    response_payload = $3
		WHERE workspace_id = $1 AND idempotency_key = $2`,
		wsID, key, payload,
	)
	return err
}

type attachmentRow struct {
	id              uuid.UUID
	workspaceID     uuid.UUID
	sessionID       *uuid.UUID
	kind            string
	filename        string
	mimeType        string
	sizeBytes       int64
	sha256          string
	storageBackend  string
	storageURI      string
	storageObjectID *uuid.UUID
	uploadStatus    string
	metadata        []byte
	verifiedAt      *time.Time
	expiresAt       *time.Time
	createdAt       time.Time
}

func scanAttachmentRow(row pgx.Row) (attachmentRow, error) {
	var a attachmentRow
	err := row.Scan(
		&a.id,
		&a.workspaceID,
		&a.sessionID,
		&a.kind,
		&a.filename,
		&a.mimeType,
		&a.sizeBytes,
		&a.sha256,
		&a.storageBackend,
		&a.storageURI,
		&a.storageObjectID,
		&a.uploadStatus,
		&a.metadata,
		&a.verifiedAt,
		&a.expiresAt,
		&a.createdAt,
	)
	return a, err
}

func (a attachmentRow) toProto() *hubv1.Attachment {
	out := &hubv1.Attachment{
		Id:             a.id.String(),
		WorkspaceId:    a.workspaceID.String(),
		Kind:           attachmentKindFromDB(a.kind),
		Filename:       a.filename,
		MimeType:       a.mimeType,
		SizeBytes:      a.sizeBytes,
		Sha256:         a.sha256,
		StorageBackend: storageBackendFromDB(a.storageBackend),
		StorageUri:     a.storageURI,
		UploadStatus:   uploadStatusFromDB(a.uploadStatus),
		MetadataJson:   string(a.metadata),
		CreatedAt:      timestamppb.New(a.createdAt),
	}
	if a.sessionID != nil {
		out.SessionId = a.sessionID.String()
	}
	if a.storageObjectID != nil {
		out.StorageObjectId = a.storageObjectID.String()
	}
	if a.verifiedAt != nil {
		out.VerifiedAt = timestamppb.New(*a.verifiedAt)
	}
	if a.expiresAt != nil {
		out.ExpiresAt = timestamppb.New(*a.expiresAt)
	}
	return out
}

func attachmentKindToDB(k hubv1.AttachmentKind) (string, error) {
	switch k {
	case hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD:
		return "user_upload", nil
	case hubv1.AttachmentKind_ATTACHMENT_KIND_AGENT_ARTIFACT:
		return "agent_artifact", nil
	case hubv1.AttachmentKind_ATTACHMENT_KIND_TOOL_OUTPUT:
		return "tool_output", nil
	case hubv1.AttachmentKind_ATTACHMENT_KIND_CHECKPOINT_DIFF:
		return "checkpoint_diff", nil
	case hubv1.AttachmentKind_ATTACHMENT_KIND_GIT_PATCH:
		return "git_patch", nil
	case hubv1.AttachmentKind_ATTACHMENT_KIND_GIT_BUNDLE:
		return "git_bundle", nil
	default:
		return "", errors.New("invalid attachment kind")
	}
}

func attachmentKindFromDB(s string) hubv1.AttachmentKind {
	switch s {
	case "user_upload":
		return hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD
	case "agent_artifact":
		return hubv1.AttachmentKind_ATTACHMENT_KIND_AGENT_ARTIFACT
	case "tool_output":
		return hubv1.AttachmentKind_ATTACHMENT_KIND_TOOL_OUTPUT
	case "checkpoint_diff":
		return hubv1.AttachmentKind_ATTACHMENT_KIND_CHECKPOINT_DIFF
	case "git_patch":
		return hubv1.AttachmentKind_ATTACHMENT_KIND_GIT_PATCH
	case "git_bundle":
		return hubv1.AttachmentKind_ATTACHMENT_KIND_GIT_BUNDLE
	default:
		return hubv1.AttachmentKind_ATTACHMENT_KIND_UNSPECIFIED
	}
}

func storageBackendFromDB(s string) hubv1.StorageBackend {
	switch s {
	case "local":
		return hubv1.StorageBackend_STORAGE_BACKEND_LOCAL
	case "s3":
		return hubv1.StorageBackend_STORAGE_BACKEND_S3
	case "r2":
		return hubv1.StorageBackend_STORAGE_BACKEND_R2
	case "minio":
		return hubv1.StorageBackend_STORAGE_BACKEND_MINIO
	default:
		return hubv1.StorageBackend_STORAGE_BACKEND_UNSPECIFIED
	}
}

func uploadStatusFromDB(s string) hubv1.UploadStatus {
	switch s {
	case "pending":
		return hubv1.UploadStatus_UPLOAD_STATUS_PENDING
	case "uploaded":
		return hubv1.UploadStatus_UPLOAD_STATUS_UPLOADED
	case "verified":
		return hubv1.UploadStatus_UPLOAD_STATUS_VERIFIED
	case "failed":
		return hubv1.UploadStatus_UPLOAD_STATUS_FAILED
	default:
		return hubv1.UploadStatus_UPLOAD_STATUS_UNSPECIFIED
	}
}

func normalizeSHA256Hex(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) != 64 {
		return "", errors.New("sha256 must be a 64-character hex string")
	}
	decoded, err := hex.DecodeString(trimmed)
	if err != nil || len(decoded) != 32 {
		return "", errors.New("sha256 must be valid hex")
	}
	return hex.EncodeToString(decoded), nil
}

func hashStrings(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = h.Write([]byte(p))
		_, _ = h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func mapStorageError(err error) error {
	if err == nil {
		return nil
	}
	var connectErr *connect.Error
	if errors.As(err, &connectErr) {
		return connectErr
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "42501":
			return connect.NewError(connect.CodePermissionDenied, errors.New("workspace permission denied"))
		case "23505":
			return connect.NewError(connect.CodeAlreadyExists, errors.New("storage record conflict"))
		case "23503", "23514":
			return connect.NewError(connect.CodeInvalidArgument, fmt.Errorf("invalid storage reference: %s", pgErr.Message))
		}
	}
	return connect.NewError(connect.CodeInternal, err)
}
