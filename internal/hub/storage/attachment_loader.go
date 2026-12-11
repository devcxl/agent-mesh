package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/llm/chat"
)

// AttachmentLoaderConfig configures the storage-backed llmgw.AttachmentLoader.
type AttachmentLoaderConfig struct {
	Pool    *pgxpool.Pool
	Backend Backend
	// BackendType optionally overrides NamedBackend.BackendName(); it must match
	// attachments.storage_backend or the loader refuses to mix backends.
	BackendType string
	HTTPClient  *http.Client
	// MaxAttachmentBytes bounds one loaded object. Defaults to
	// chat.DefaultMaxAttachmentBytes.
	MaxAttachmentBytes int64
}

// AttachmentLoader reads verified attachment bytes from the configured object
// backend for Hub-side multimodal forwarding. It is a read-only collaborator:
// it never mutates #97's attachment lifecycle/ref-count state.
type AttachmentLoader struct {
	pool        *pgxpool.Pool
	backend     Backend
	backendType string
	httpClient  *http.Client
	maxBytes    int64
}

var _ interface {
	LoadAttachment(ctx context.Context, workspaceID, attachmentID uuid.UUID) (string, string, []byte, error)
} = (*AttachmentLoader)(nil)

// NewAttachmentLoader constructs a workspace-scoped attachment byte loader.
func NewAttachmentLoader(cfg AttachmentLoaderConfig) (*AttachmentLoader, error) {
	if cfg.Pool == nil {
		return nil, errors.New("storage: attachment loader requires a database pool")
	}
	if cfg.Backend == nil {
		return nil, errors.New("storage: attachment loader requires an object backend")
	}

	backendType := strings.ToLower(strings.TrimSpace(cfg.BackendType))
	if backendType == "" {
		if named, ok := cfg.Backend.(NamedBackend); ok {
			backendType = strings.ToLower(strings.TrimSpace(named.BackendName()))
		}
	}
	if backendType == "" {
		return nil, errors.New("storage: attachment loader requires a backend type")
	}

	maxBytes := cfg.MaxAttachmentBytes
	if maxBytes <= 0 {
		maxBytes = chat.DefaultMaxAttachmentBytes
	}

	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}

	return &AttachmentLoader{
		pool:        cfg.Pool,
		backend:     cfg.Backend,
		backendType: backendType,
		httpClient:  client,
		maxBytes:    maxBytes,
	}, nil
}

type attachmentLoadRow struct {
	filename       string
	mimeType       string
	storageBackend string
	storageURI     string
	sha256Hex      string
	sizeBytes      int64
	uploadStatus   string
	deleted        bool
}

// LoadAttachment returns verified attachment metadata and bytes. Every query is
// scoped by workspace_id, so an ID from another workspace is indistinguishable
// from a missing one; tombstones and unverified uploads are never served.
func (l *AttachmentLoader) LoadAttachment(
	ctx context.Context,
	workspaceID uuid.UUID,
	attachmentID uuid.UUID,
) (string, string, []byte, error) {
	if workspaceID == uuid.Nil || attachmentID == uuid.Nil {
		return "", "", nil, fmt.Errorf("%w: workspace_id and attachment_id are required", chat.ErrAttachmentInvalid)
	}

	var row attachmentLoadRow
	err := db.WithSystemTx(ctx, l.pool, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT filename, mime_type, storage_backend, storage_uri, sha256,
			       size_bytes, upload_status, deleted_at IS NOT NULL
			FROM attachments
			WHERE id = $1
			  AND workspace_id = $2`,
			attachmentID, workspaceID,
		).Scan(
			&row.filename,
			&row.mimeType,
			&row.storageBackend,
			&row.storageURI,
			&row.sha256Hex,
			&row.sizeBytes,
			&row.uploadStatus,
			&row.deleted,
		)
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", "", nil, fmt.Errorf("%w: %s", chat.ErrAttachmentNotFound, attachmentID)
		}
		return "", "", nil, fmt.Errorf("%w: %s: read metadata: %v", chat.ErrAttachmentUnavailable, attachmentID, err)
	}

	if row.deleted {
		return "", "", nil, fmt.Errorf("%w: %s", chat.ErrAttachmentNotFound, attachmentID)
	}
	if row.uploadStatus != "verified" {
		return "", "", nil, fmt.Errorf("%w: %s is not verified", chat.ErrAttachmentUnavailable, attachmentID)
	}
	if row.sizeBytes < 0 || row.sizeBytes > l.maxBytes {
		return "", "", nil, fmt.Errorf("%w: %s is %d bytes, limit is %d bytes",
			chat.ErrAttachmentTooLarge, attachmentID, row.sizeBytes, l.maxBytes)
	}
	if strings.ToLower(strings.TrimSpace(row.storageBackend)) != l.backendType {
		return "", "", nil, fmt.Errorf("%w: %s backend mismatch", chat.ErrAttachmentUnavailable, attachmentID)
	}
	if !validSHA256Hex(row.sha256Hex) {
		return "", "", nil, fmt.Errorf("%w: %s has invalid sha256 metadata", chat.ErrAttachmentUnavailable, attachmentID)
	}
	if err := validateObjectKey(row.storageURI); err != nil {
		return "", "", nil, fmt.Errorf("%w: %s has invalid object key", chat.ErrAttachmentUnavailable, attachmentID)
	}

	data, err := l.fetchObject(ctx, row.storageURI, row.filename)
	if err != nil {
		return "", "", nil, err
	}

	if int64(len(data)) != row.sizeBytes {
		return "", "", nil, fmt.Errorf("%w: %s returned %d bytes, expected %d",
			chat.ErrAttachmentUnavailable, attachmentID, len(data), row.sizeBytes)
	}
	sum := sha256.Sum256(data)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), row.sha256Hex) {
		return "", "", nil, fmt.Errorf("%w: %s failed sha256 verification", chat.ErrAttachmentUnavailable, attachmentID)
	}

	return row.mimeType, row.filename, data, nil
}

// fetchObject reads attachment bytes through the most direct path available for
// the configured backend. Local and S3 backends are read in-process (no public
// URL round-trip); third-party backend implementations fall back to PresignGet.
func (l *AttachmentLoader) fetchObject(ctx context.Context, key, filename string) ([]byte, error) {
	switch backend := l.backend.(type) {
	case *LocalBackend:
		return l.readLocalObject(backend, key)
	case *S3Backend:
		return l.readS3Object(ctx, backend, key)
	default:
		presigned, err := l.backend.PresignGet(ctx, key, filename, 2*time.Minute)
		if err != nil {
			return nil, fmt.Errorf("%w: prepare download: %v", chat.ErrAttachmentUnavailable, err)
		}
		return l.readHTTPObject(ctx, presigned.URL)
	}
}

func (l *AttachmentLoader) readLocalObject(backend *LocalBackend, key string) ([]byte, error) {
	if _, err := backend.resolvePath(key); err != nil {
		return nil, fmt.Errorf("%w: invalid object key", chat.ErrAttachmentUnavailable)
	}
	root, err := os.OpenRoot(backend.rootDir)
	if err != nil {
		return nil, fmt.Errorf("%w: open storage root", chat.ErrAttachmentUnavailable)
	}
	defer func() { _ = root.Close() }()

	f, err := root.Open(key)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: object missing", chat.ErrAttachmentNotFound)
		}
		return nil, fmt.Errorf("%w: open object", chat.ErrAttachmentUnavailable)
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil || info.IsDir() {
		return nil, fmt.Errorf("%w: stat object", chat.ErrAttachmentUnavailable)
	}
	if info.Size() > l.maxBytes {
		return nil, fmt.Errorf("%w: object exceeds %d bytes", chat.ErrAttachmentTooLarge, l.maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, l.maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read object", chat.ErrAttachmentUnavailable)
	}
	if int64(len(data)) > l.maxBytes {
		return nil, fmt.Errorf("%w: object exceeds %d bytes", chat.ErrAttachmentTooLarge, l.maxBytes)
	}
	return data, nil
}

func (l *AttachmentLoader) readS3Object(ctx context.Context, backend *S3Backend, key string) ([]byte, error) {
	req, err := backend.newSignedRequest(ctx, http.MethodGet, key, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: build download request", chat.ErrAttachmentUnavailable)
	}
	resp, err := backend.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: download failed", chat.ErrAttachmentUnavailable)
	}
	return l.readResponse(resp)
}

func (l *AttachmentLoader) readHTTPObject(ctx context.Context, rawURL string) ([]byte, error) {
	if strings.TrimSpace(rawURL) == "" {
		return nil, fmt.Errorf("%w: empty download URL", chat.ErrAttachmentUnavailable)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: build download request", chat.ErrAttachmentUnavailable)
	}
	resp, err := l.httpClient.Do(req)
	if err != nil {
		// Do not include the presigned URL (it carries credentials) in the error.
		return nil, fmt.Errorf("%w: download failed", chat.ErrAttachmentUnavailable)
	}
	return l.readResponse(resp)
}

func (l *AttachmentLoader) readResponse(resp *http.Response) ([]byte, error) {
	defer func() {
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}()

	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, fmt.Errorf("%w: object missing", chat.ErrAttachmentNotFound)
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return nil, fmt.Errorf("%w: download returned status %d", chat.ErrAttachmentUnavailable, resp.StatusCode)
	}

	data, err := io.ReadAll(io.LimitReader(resp.Body, l.maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read object: %v", chat.ErrAttachmentUnavailable, err)
	}
	if int64(len(data)) > l.maxBytes {
		return nil, fmt.Errorf("%w: object exceeds %d bytes", chat.ErrAttachmentTooLarge, l.maxBytes)
	}
	return data, nil
}

func validSHA256Hex(value string) bool {
	trimmed := strings.TrimSpace(value)
	if len(trimmed) != 64 {
		return false
	}
	_, err := hex.DecodeString(trimmed)
	return err == nil
}
