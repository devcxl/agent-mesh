package storage

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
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
	"github.com/devcxl/agent-mesh/gen/proto/hub/v1/hubv1connect"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/idempotency"
	"github.com/devcxl/agent-mesh/internal/protocol"
)

const (
	defaultUploadTTL      = 15 * time.Minute
	defaultDownloadTTL    = 15 * time.Minute
	defaultIdempotencyTTL = 24 * time.Hour
	defaultMaxUploadBytes = 512 * 1024 * 1024 // 512 MiB

	defaultAttachmentPageSize = 50
	maxAttachmentPageSize     = 200

	// WorkspaceQuotaEnv is the process-wide default attachment quota. Empty or
	// "0" means unlimited. Per-workspace overrides live in
	// workspaces.settings->'attachment_quota_bytes'.
	WorkspaceQuotaEnv = "AGENT_MESH_ATTACHMENT_WORKSPACE_QUOTA_BYTES"

	workspaceQuotaSettingsKey = "attachment_quota_bytes"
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

// ObjectHasher is an optional backend capability used when HeadObject cannot
// report a provider-side SHA-256 checksum. The fallback streams the object once
// and computes the digest locally rather than silently skipping verification.
type ObjectHasher interface {
	HashObject(ctx context.Context, key string) (ObjectMeta, error)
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
	// WorkspaceQuotaBytes is the default per-workspace quota for verified +
	// pending attachment reservations. 0 means unlimited; when left zero
	// NewService falls back to WorkspaceQuotaEnv.
	WorkspaceQuotaBytes int64
	ScopeResolver       ScopeResolver
	Now                 func() time.Time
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
	workspaceQuota int64
	scopeResolver  ScopeResolver
	now            func() time.Time

	confirmMu      sync.Mutex
	confirmFlights map[string]*confirmFlight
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
	quotaBytes := cfg.WorkspaceQuotaBytes
	if quotaBytes == 0 {
		parsed, err := parseQuotaBytesEnv(os.Getenv(WorkspaceQuotaEnv))
		if err != nil {
			return nil, err
		}
		quotaBytes = parsed
	}
	if quotaBytes < 0 {
		return nil, fmt.Errorf("storage: workspace quota must be >= 0, got %d", quotaBytes)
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
		workspaceQuota: quotaBytes,
		scopeResolver:  resolver,
		now:            nowFn,
		confirmFlights: make(map[string]*confirmFlight),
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

		// Serialize quota reservations per workspace so concurrent uploads
		// cannot both observe the same headroom and overshoot the quota.
		if err := s.lockWorkspaceQuotaTx(ctx, tx, wsID); err != nil {
			return err
		}
		if err := s.ensureQuotaTx(ctx, tx, wsID, req.Msg.SizeBytes, nil); err != nil {
			return err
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

// confirmFlight deduplicates concurrent ConfirmUpload calls that carry the same
// idempotency key within one Hub process, so only the leader performs the
// potentially expensive provider HEAD/hash while followers reuse its outcome.
type confirmFlight struct {
	done chan struct{}
	resp *hubv1.ConfirmUploadResponse
	err  error
}

func (s *Service) beginConfirmFlight(key string) (*confirmFlight, bool) {
	s.confirmMu.Lock()
	defer s.confirmMu.Unlock()
	if flight, ok := s.confirmFlights[key]; ok {
		return flight, false
	}
	flight := &confirmFlight{done: make(chan struct{})}
	s.confirmFlights[key] = flight
	return flight, true
}

func (s *Service) endConfirmFlight(key string, flight *confirmFlight, resp *hubv1.ConfirmUploadResponse, err error) {
	flight.resp = resp
	flight.err = err
	close(flight.done)
	s.confirmMu.Lock()
	delete(s.confirmFlights, key)
	s.confirmMu.Unlock()
}

func (f *confirmFlight) wait(ctx context.Context) (*connect.Response[hubv1.ConfirmUploadResponse], error) {
	select {
	case <-ctx.Done():
		return nil, connect.NewError(connect.CodeCanceled, ctx.Err())
	case <-f.done:
		if f.err != nil {
			return nil, f.err
		}
		return connect.NewResponse(f.resp), nil
	}
}

// ConfirmUpload verifies the uploaded object via Backend.HeadObject, upserts storage_objects, and marks the attachment verified.
//
// The potentially slow provider HEAD (and any checksum fallback) runs outside
// the database transaction: a 512 MiB local SHA-256 or a 30 s S3 HEAD must never
// hold a Postgres row lock. A short read-only preflight validates the attachment,
// the object is verified without locks, then a second transaction re-locks the
// attachment and storage_objects row (keeping GC serialized via FOR UPDATE)
// before committing the verified state.
func (s *Service) ConfirmUpload(
	ctx context.Context,
	req *connect.Request[hubv1.ConfirmUploadRequest],
) (respOut *connect.Response[hubv1.ConfirmUploadResponse], errOut error) {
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

	flightKey := ""
	if req.Msg.IdempotencyKey != "" {
		flightKey = wsID.String() + "|" + attID.String() + "|" + req.Msg.IdempotencyKey
		flight, leader := s.beginConfirmFlight(flightKey)
		if !leader {
			return flight.wait(ctx)
		}
		defer func() {
			var msg *hubv1.ConfirmUploadResponse
			if respOut != nil {
				msg = respOut.Msg
			}
			s.endConfirmFlight(flightKey, flight, msg, errOut)
		}()
	}

	// Phase 1: read-only preflight. Validate state and capture the object key.
	var preflight attachmentRow
	err = db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		row, err := scanAttachmentRow(tx.QueryRow(ctx, `
			SELECT id, workspace_id, session_id, kind, filename, mime_type, size_bytes, sha256,
			       storage_backend, storage_uri, storage_object_id, upload_status, metadata,
			       verified_at, expires_at, created_at
			FROM attachments
			WHERE id = $1 AND workspace_id = $2 AND deleted_at IS NULL`,
			attID, wsID,
		))
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("attachment not found"))
			}
			return err
		}
		preflight = row
		return nil
	})
	if err != nil {
		return nil, mapStorageError(err)
	}

	// Phase 2: provider I/O without any database lock held.
	var meta *ObjectMeta
	switch preflight.uploadStatus {
	case "pending":
		if preflight.expiresAt != nil && s.now().UTC().After(*preflight.expiresAt) {
			return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("attachment upload url expired"))
		}
		if preflight.storageBackend != s.backendType {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("attachment storage_backend %q does not match service backend %q", preflight.storageBackend, s.backendType))
		}
		verifiedMeta, err := s.verifyUploadedObject(ctx, preflight)
		if err != nil {
			return nil, err
		}
		meta = &verifiedMeta
	case "verified":
		// Idempotent replay handled by the final transaction.
	case "failed":
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("attachment upload already failed"))
	default:
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("attachment upload is not pending"))
	}

	reqHash := hashStrings("ConfirmUpload", wsID.String(), attID.String())

	// Phase 3: short write transaction that re-locks the attachment and any
	// existing storage_objects row before committing the verified state.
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
			WHERE id = $1 AND workspace_id = $2 AND deleted_at IS NULL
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
		// The pending row already reserves att.sizeBytes; check the rest of the
		// workspace against the (possibly lowered) quota without double-charging.
		if err := s.lockWorkspaceQuotaTx(ctx, tx, wsID); err != nil {
			return err
		}
		if err := s.ensureQuotaTx(ctx, tx, wsID, att.sizeBytes, &attID); err != nil {
			return err
		}
		if meta == nil {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("attachment state changed during confirmation"))
		}
		if meta.SizeBytes != att.sizeBytes {
			return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("uploaded object size mismatch: got %d want %d", meta.SizeBytes, att.sizeBytes))
		}
		if !strings.EqualFold(meta.SHA256Hex, att.sha256) {
			return connect.NewError(connect.CodeFailedPrecondition, errors.New("uploaded object sha256 mismatch"))
		}

		// Lock any existing (workspace_id, storage_backend, sha256) row before mutating
		// so GC (which uses FOR UPDATE SKIP LOCKED) cannot concurrently delete this object.
		var lockedObjID uuid.UUID
		var lockedStatus string
		err = tx.QueryRow(ctx, `
			SELECT id, gc_status
			FROM storage_objects
			WHERE workspace_id = $1 AND storage_backend = $2 AND sha256 = $3
			FOR UPDATE`,
			wsID, att.storageBackend, att.sha256,
		).Scan(&lockedObjID, &lockedStatus)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err == nil && (lockedStatus == "deleted" || lockedStatus == "pending_delete") {
			// Resurrection after GC/tombstone: the attachment was re-uploaded to
			// the same content-addressed key. Re-check the provider while holding
			// the row lock so a deleted object cannot be resurrected with dangling
			// bytes (an immediate DeleteAttachment may have removed the blob).
			existing, headErr := s.backend.HeadObject(ctx, att.storageURI)
			if headErr != nil || existing.SizeBytes != att.sizeBytes {
				return connect.NewError(connect.CodeFailedPrecondition, errors.New("uploaded object was garbage-collected; retry upload"))
			}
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

// verifyUploadedObject checks size and SHA-256 without holding a transaction.
// When a backend cannot report a provider-side checksum it must implement
// ObjectHasher (or confirmation fails closed rather than skipping integrity).
func (s *Service) verifyUploadedObject(ctx context.Context, att attachmentRow) (ObjectMeta, error) {
	meta, err := s.backend.HeadObject(ctx, att.storageURI)
	if err != nil {
		if errors.Is(err, ErrObjectNotFound) {
			return ObjectMeta{}, connect.NewError(connect.CodeFailedPrecondition, errors.New("uploaded object not found in storage"))
		}
		return ObjectMeta{}, fmt.Errorf("head object: %w", err)
	}
	if meta.SizeBytes != att.sizeBytes {
		return ObjectMeta{}, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("uploaded object size mismatch: got %d want %d", meta.SizeBytes, att.sizeBytes))
	}
	if strings.TrimSpace(meta.SHA256Hex) == "" {
		hasher, ok := s.backend.(ObjectHasher)
		if !ok {
			return ObjectMeta{}, connect.NewError(connect.CodeFailedPrecondition, errors.New("storage backend did not report a sha256 checksum"))
		}
		meta, err = hasher.HashObject(ctx, att.storageURI)
		if err != nil {
			if errors.Is(err, ErrObjectNotFound) {
				return ObjectMeta{}, connect.NewError(connect.CodeFailedPrecondition, errors.New("uploaded object not found in storage"))
			}
			return ObjectMeta{}, fmt.Errorf("hash object: %w", err)
		}
	}
	if meta.SizeBytes != att.sizeBytes {
		return ObjectMeta{}, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("uploaded object size mismatch: got %d want %d", meta.SizeBytes, att.sizeBytes))
	}
	if !strings.EqualFold(meta.SHA256Hex, att.sha256) {
		return ObjectMeta{}, connect.NewError(connect.CodeFailedPrecondition, errors.New("uploaded object sha256 mismatch"))
	}
	return meta, nil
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
			WHERE a.id = $1 AND a.workspace_id = $2 AND a.deleted_at IS NULL`,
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

// ListAttachments returns one stable page of live attachments in the caller's
// workspace. Ordering is (created_at DESC, id DESC); the cursor compares the
// same composite key so concurrent inserts cannot shift or duplicate a page.
func (s *Service) ListAttachments(
	ctx context.Context,
	req *connect.Request[hubv1.ListAttachmentsRequest],
) (*connect.Response[hubv1.ListAttachmentsResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, wsID, err := s.resolveWorkspaceScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	var sessionID *uuid.UUID
	if raw := strings.TrimSpace(req.Msg.GetSessionId()); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid session_id"))
		}
		sessionID = &parsed
	}
	var taskID *uuid.UUID
	if raw := strings.TrimSpace(req.Msg.GetTaskId()); raw != "" {
		parsed, err := uuid.Parse(raw)
		if err != nil || parsed == uuid.Nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid task_id"))
		}
		taskID = &parsed
	}

	var kindFilter *string
	if req.Msg.GetKind() != hubv1.AttachmentKind_ATTACHMENT_KIND_UNSPECIFIED {
		kind, err := attachmentKindToDB(req.Msg.GetKind())
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
		kindFilter = &kind
	}
	var statusFilter *string
	if req.Msg.GetUploadStatus() != hubv1.UploadStatus_UPLOAD_STATUS_UNSPECIFIED {
		status, ok := uploadStatusToDB(req.Msg.GetUploadStatus())
		if !ok {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid upload_status"))
		}
		statusFilter = &status
	}

	pageSize := int(req.Msg.GetPageSize())
	if pageSize < 0 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("page_size must be non-negative"))
	}
	if pageSize == 0 {
		pageSize = defaultAttachmentPageSize
	}
	if pageSize > maxAttachmentPageSize {
		pageSize = maxAttachmentPageSize
	}

	var cursorAt *time.Time
	var cursorID *uuid.UUID
	if token := strings.TrimSpace(req.Msg.GetPageToken()); token != "" {
		at, id, err := decodeAttachmentCursor(token)
		if err != nil {
			return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid page_token"))
		}
		cursorAt = &at
		cursorID = &id
	}

	var rows []attachmentRow
	var total int64
	err = db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		params := db.ListAttachmentsParams{
			WorkspaceID:  pgUUID(wsID),
			SessionID:    optionalPGUUID(sessionID),
			TaskID:       optionalPGUUID(taskID),
			Kind:         kindFilter,
			UploadStatus: statusFilter,
			PageSize:     int32(pageSize + 1),
		}
		if cursorAt != nil && cursorID != nil {
			params.CursorCreatedAt = pgtype.Timestamptz{Time: cursorAt.UTC(), Valid: true}
			params.CursorID = pgUUID(*cursorID)
		}
		listed, err := q.ListAttachments(ctx, params)
		if err != nil {
			return err
		}
		for i := range listed {
			row := listed[i]
			rows = append(rows, attachmentRow{
				id:              uuidFromPG(row.ID),
				workspaceID:     uuidFromPG(row.WorkspaceID),
				sessionID:       uuidPtrFromPG(row.SessionID),
				kind:            row.Kind,
				filename:        row.Filename,
				mimeType:        row.MimeType,
				sizeBytes:       row.SizeBytes,
				sha256:          row.Sha256,
				storageBackend:  row.StorageBackend,
				storageURI:      row.StorageUri,
				storageObjectID: uuidPtrFromPG(row.StorageObjectID),
				uploadStatus:    row.UploadStatus,
				metadata:        row.Metadata,
				verifiedAt:      timePtrFromPG(row.VerifiedAt),
				expiresAt:       timePtrFromPG(row.ExpiresAt),
				createdAt:       row.CreatedAt.Time,
			})
		}
		total, err = q.CountAttachments(ctx, db.CountAttachmentsParams{
			WorkspaceID:  pgUUID(wsID),
			SessionID:    optionalPGUUID(sessionID),
			TaskID:       optionalPGUUID(taskID),
			Kind:         kindFilter,
			UploadStatus: statusFilter,
		})
		return err
	})
	if err != nil {
		return nil, mapStorageError(err)
	}

	nextToken := ""
	if len(rows) > pageSize {
		rows = rows[:pageSize]
		last := rows[len(rows)-1]
		nextToken = encodeAttachmentCursor(last.createdAt, last.id)
	}
	pb := make([]*hubv1.Attachment, 0, len(rows))
	for _, row := range rows {
		pb = append(pb, row.toProto())
	}
	return connect.NewResponse(&hubv1.ListAttachmentsResponse{
		Attachments:   pb,
		NextPageToken: nextToken,
		TotalCount:    total,
	}), nil
}

// DeleteAttachment tombstones an attachment, rejects deletion while a live
// message block still references it, and releases the physical blob outside the
// database transaction when no other attachment references it.
func (s *Service) DeleteAttachment(
	ctx context.Context,
	req *connect.Request[hubv1.DeleteAttachmentRequest],
) (*connect.Response[hubv1.DeleteAttachmentResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, wsID, err := s.resolveWorkspaceScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}
	attID, err := uuid.Parse(strings.TrimSpace(req.Msg.GetAttachmentId()))
	if err != nil || attID == uuid.Nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("invalid attachment_id"))
	}
	if len(req.Msg.GetIdempotencyKey()) > 160 {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("idempotency_key exceeds 160 characters"))
	}

	reqHash := hashStrings("DeleteAttachment", wsID.String(), attID.String())
	var resp *hubv1.DeleteAttachmentResponse
	var releasedObject *uuid.UUID
	err = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		if key := req.Msg.GetIdempotencyKey(); key != "" {
			cached, hit, err := s.claimIdempotency(ctx, tx, wsID, key, "storage.DeleteAttachment", reqHash)
			if err != nil {
				return err
			}
			if hit {
				var out hubv1.DeleteAttachmentResponse
				if err := protojson.Unmarshal(cached, &out); err != nil {
					return fmt.Errorf("unmarshal cached DeleteAttachment response: %w", err)
				}
				resp = &out
				return nil
			}
		}

		q := db.New(tx)
		att, err := q.GetAttachmentForDelete(ctx, db.GetAttachmentForDeleteParams{
			ID: pgUUID(attID), WorkspaceID: pgUUID(wsID),
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return connect.NewError(connect.CodeNotFound, errors.New("attachment not found"))
			}
			return err
		}
		if att.DeletedAt.Valid {
			resp = &hubv1.DeleteAttachmentResponse{
				AttachmentId:   attID.String(),
				Deleted:        true,
				AlreadyDeleted: true,
			}
			return s.completeDeleteIdempotency(ctx, tx, wsID, req.Msg.GetIdempotencyKey(), resp)
		}

		var referenced bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM message_blocks
				WHERE attachment_id = $1 AND workspace_id = $2
			)`, attID, wsID,
		).Scan(&referenced); err != nil {
			return err
		}
		if referenced {
			return connect.NewError(connect.CodeFailedPrecondition,
				errors.New("attachment is still referenced by a live message block; remove the block before deleting the attachment"))
		}

		released, err := q.TombstoneAttachment(ctx, db.TombstoneAttachmentParams{
			ID: pgUUID(attID), WorkspaceID: pgUUID(wsID),
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				// The row was tombstoned concurrently after our FOR UPDATE read;
				// treat it as an idempotent replay.
				resp = &hubv1.DeleteAttachmentResponse{
					AttachmentId:   attID.String(),
					Deleted:        true,
					AlreadyDeleted: true,
				}
				return s.completeDeleteIdempotency(ctx, tx, wsID, req.Msg.GetIdempotencyKey(), resp)
			}
			return err
		}
		if released.Valid {
			id := uuidFromPG(released)
			releasedObject = &id
		}
		resp = &hubv1.DeleteAttachmentResponse{
			AttachmentId: attID.String(),
			Deleted:      true,
		}
		return s.completeDeleteIdempotency(ctx, tx, wsID, req.Msg.GetIdempotencyKey(), resp)
	})
	if err != nil {
		return nil, mapStorageError(err)
	}
	if releasedObject != nil {
		s.deleteReleasedObject(ctx, scope, wsID, *releasedObject)
	}
	return connect.NewResponse(resp), nil
}

func (s *Service) completeDeleteIdempotency(
	ctx context.Context,
	tx pgx.Tx,
	wsID uuid.UUID,
	key string,
	resp *hubv1.DeleteAttachmentResponse,
) error {
	if key == "" || resp == nil {
		return nil
	}
	payload, err := protojson.Marshal(resp)
	if err != nil {
		return err
	}
	return s.completeIdempotency(ctx, tx, wsID, key, payload)
}

// deleteReleasedObject deletes the physical blob after the tombstone transaction
// commits, and only when no other attachment still references it. Any failure is
// left to the storage GC (the ref-count trigger already marked it pending_delete).
func (s *Service) deleteReleasedObject(ctx context.Context, scope db.Scope, wsID, objectID uuid.UUID) {
	var uri string
	var deleteNow bool
	err := db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		obj, err := db.New(tx).GetStorageObjectForCleanup(ctx, db.GetStorageObjectForCleanupParams{
			ID: pgUUID(objectID), WorkspaceID: pgUUID(wsID),
		})
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return nil
			}
			return err
		}
		if obj.RefCount != 0 || obj.GcStatus == "deleted" || obj.StorageBackend != s.backendType {
			return nil
		}
		// A pending upload may not have a storage_object_id yet, so ref_count
		// alone is not enough: skip immediate deletion while any live attachment
		// for the same content-addressed blob remains (GC handles it later).
		var live bool
		if err := tx.QueryRow(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM attachments
				WHERE workspace_id = $1
				  AND storage_backend = $2
				  AND sha256 = $3
				  AND deleted_at IS NULL
			)`, wsID, obj.StorageBackend, obj.Sha256,
		).Scan(&live); err != nil {
			return err
		}
		if live {
			return nil
		}
		uri = obj.StorageUri
		deleteNow = true
		return nil
	})
	if err != nil || !deleteNow {
		return
	}
	if err := s.backend.DeleteObject(ctx, uri); err != nil {
		return
	}
	_ = db.WithScopeTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		_, err := db.New(tx).MarkStorageObjectDeletedIfUnreferenced(ctx, db.MarkStorageObjectDeletedIfUnreferencedParams{
			ID: pgUUID(objectID), WorkspaceID: pgUUID(wsID),
		})
		return err
	})
}

// GetStorageUsage reports quota consumption for the caller's workspace.
func (s *Service) GetStorageUsage(
	ctx context.Context,
	req *connect.Request[hubv1.GetStorageUsageRequest],
) (*connect.Response[hubv1.GetStorageUsageResponse], error) {
	if req == nil || req.Msg == nil {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("request is required"))
	}
	scope, wsID, err := s.resolveWorkspaceScope(ctx, req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, err
	}

	var usage db.GetAttachmentStorageUsageRow
	var quota int64
	err = db.WithScopeReadOnlyTx(ctx, s.pool, scope, func(ctx context.Context, tx pgx.Tx) error {
		q := db.New(tx)
		var err error
		usage, err = q.GetAttachmentStorageUsage(ctx, db.GetAttachmentStorageUsageParams{
			WorkspaceID: pgUUID(wsID),
		})
		if err != nil {
			return err
		}
		quota, err = s.workspaceQuotaTx(ctx, tx, wsID)
		return err
	})
	if err != nil {
		return nil, mapStorageError(err)
	}
	return connect.NewResponse(&hubv1.GetStorageUsageResponse{
		TotalBytes:    usage.TotalBytes,
		VerifiedCount: usage.VerifiedCount,
		PendingCount:  usage.PendingCount,
		QuotaBytes:    quota,
		OverQuota:     quota > 0 && usage.TotalBytes > quota,
	}), nil
}

func (s *Service) lockWorkspaceQuotaTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID) error {
	_, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, wsID.String())
	return err
}

func (s *Service) ensureQuotaTx(
	ctx context.Context,
	tx pgx.Tx,
	wsID uuid.UUID,
	addBytes int64,
	exclude *uuid.UUID,
) error {
	quota, err := s.workspaceQuotaTx(ctx, tx, wsID)
	if err != nil {
		return err
	}
	if quota <= 0 {
		return nil
	}
	usage, err := db.New(tx).GetAttachmentStorageUsage(ctx, db.GetAttachmentStorageUsageParams{
		WorkspaceID:         pgUUID(wsID),
		ExcludeAttachmentID: optionalPGUUID(exclude),
	})
	if err != nil {
		return err
	}
	if usage.TotalBytes+addBytes > quota {
		return connect.NewError(connect.CodeResourceExhausted, fmt.Errorf(
			"workspace attachment quota exceeded: used=%d requested=%d quota=%d; delete attachments or raise workspaces.settings.%s / %s",
			usage.TotalBytes, addBytes, quota, workspaceQuotaSettingsKey, WorkspaceQuotaEnv,
		))
	}
	return nil
}

func (s *Service) workspaceQuotaTx(ctx context.Context, tx pgx.Tx, wsID uuid.UUID) (int64, error) {
	raw, err := db.New(tx).GetWorkspaceStorageSettings(ctx, pgUUID(wsID))
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return s.workspaceQuota, nil
		}
		return 0, err
	}
	override, ok, err := parseWorkspaceQuotaOverride(raw)
	if err != nil {
		return 0, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	if ok {
		return override, nil
	}
	return s.workspaceQuota, nil
}

func parseQuotaBytesEnv(raw string) (int64, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("storage: %s must be a non-negative integer, got %q", WorkspaceQuotaEnv, raw)
	}
	return n, nil
}

func parseWorkspaceQuotaOverride(raw []byte) (int64, bool, error) {
	if len(raw) == 0 {
		return 0, false, nil
	}
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(raw, &settings); err != nil {
		return 0, false, nil
	}
	value, ok := settings[workspaceQuotaSettingsKey]
	if !ok {
		return 0, false, nil
	}
	trimmed := strings.TrimSpace(string(value))
	if trimmed == "" || trimmed == "null" {
		return 0, false, nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var str string
		if err := json.Unmarshal(value, &str); err != nil {
			return 0, false, fmt.Errorf("workspace setting %s must be an integer", workspaceQuotaSettingsKey)
		}
		trimmed = strings.TrimSpace(str)
	}
	n, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || n < 0 {
		return 0, false, fmt.Errorf("workspace setting %s must be a non-negative integer", workspaceQuotaSettingsKey)
	}
	return n, true, nil
}

func encodeAttachmentCursor(createdAt time.Time, id uuid.UUID) string {
	raw := fmt.Sprintf("%d|%s", createdAt.UTC().UnixMicro(), id.String())
	return base64.RawURLEncoding.EncodeToString([]byte(raw))
}

func decodeAttachmentCursor(token string) (time.Time, uuid.UUID, error) {
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return time.Time{}, uuid.Nil, err
	}
	parts := strings.SplitN(string(raw), "|", 2)
	if len(parts) != 2 {
		return time.Time{}, uuid.Nil, errors.New("malformed cursor")
	}
	micros, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil {
		return time.Time{}, uuid.Nil, err
	}
	id, err := uuid.Parse(parts[1])
	if err != nil || id == uuid.Nil {
		return time.Time{}, uuid.Nil, errors.New("malformed cursor id")
	}
	return time.UnixMicro(micros).UTC(), id, nil
}

func pgUUID(id uuid.UUID) pgtype.UUID {
	return pgtype.UUID{Bytes: id, Valid: true}
}

func optionalPGUUID(id *uuid.UUID) pgtype.UUID {
	if id == nil {
		return pgtype.UUID{}
	}
	return pgUUID(*id)
}

func uuidFromPG(id pgtype.UUID) uuid.UUID {
	if !id.Valid {
		return uuid.Nil
	}
	return uuid.UUID(id.Bytes)
}

func uuidPtrFromPG(id pgtype.UUID) *uuid.UUID {
	if !id.Valid {
		return nil
	}
	out := uuid.UUID(id.Bytes)
	return &out
}

func timePtrFromPG(ts pgtype.Timestamptz) *time.Time {
	if !ts.Valid {
		return nil
	}
	out := ts.Time
	return &out
}

func uploadStatusToDB(status hubv1.UploadStatus) (string, bool) {
	switch status {
	case hubv1.UploadStatus_UPLOAD_STATUS_PENDING:
		return "pending", true
	case hubv1.UploadStatus_UPLOAD_STATUS_UPLOADED:
		return "uploaded", true
	case hubv1.UploadStatus_UPLOAD_STATUS_VERIFIED:
		return "verified", true
	case hubv1.UploadStatus_UPLOAD_STATUS_FAILED:
		return "failed", true
	default:
		return "", false
	}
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

// claimIdempotency delegates to the shared idempotency layer so that a
// concurrent duplicate (same workspace + key) never executes twice: the winner
// claims the row, in-progress losers get CodeAborted, completed losers replay
// the stored payload, and mismatched fingerprints get CodeAlreadyExists.
func (s *Service) claimIdempotency(
	ctx context.Context,
	tx pgx.Tx,
	wsID uuid.UUID,
	key string,
	operation string,
	requestHash string,
) (json.RawMessage, bool, error) {
	payload, replayed, err := idempotency.AcquireHashed(
		ctx, tx, wsID, key, operation, requestHash, s.now(), s.idempotencyTTL,
	)
	if err != nil {
		return nil, false, err
	}
	return json.RawMessage(payload), replayed, nil
}

func (s *Service) completeIdempotency(
	ctx context.Context,
	tx pgx.Tx,
	wsID uuid.UUID,
	key string,
	payload []byte,
) error {
	return idempotency.CompletePayload(ctx, tx, wsID, key, payload)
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

func scanAttachmentRow(row interface{ Scan(dest ...any) error }) (attachmentRow, error) {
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
