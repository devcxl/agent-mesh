package storage_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	hubv1 "github.com/devcxl/agent-mesh/gen/proto/hub/v1"
	"github.com/devcxl/agent-mesh/internal/db"
	"github.com/devcxl/agent-mesh/internal/hub/auth"
	"github.com/devcxl/agent-mesh/internal/hub/storage"
	"github.com/devcxl/agent-mesh/internal/llm/chat"
)

func newAttachmentLoaderHarness(
	t *testing.T,
	appPool *pgxpool.Pool,
	maxAttachmentBytes int64,
) (*storage.AttachmentLoader, *storage.Service, *httptest.Server) {
	t.Helper()

	var handler http.Handler
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	lb, err := storage.NewLocalBackend(storage.LocalConfig{
		RootDir:       t.TempDir(),
		BaseURL:       srv.URL,
		SigningSecret: []byte("attachment-loader-integration-secret"),
	})
	if err != nil {
		t.Fatalf("NewLocalBackend: %v", err)
	}
	handler = lb

	svc, err := storage.NewService(storage.ServiceConfig{
		Pool:                appPool,
		Backend:             lb,
		UploadTTL:           10 * time.Minute,
		DownloadTTL:         10 * time.Minute,
		WorkspaceQuotaBytes: 1 << 20,
	})
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	loader, err := storage.NewAttachmentLoader(storage.AttachmentLoaderConfig{
		Pool:               appPool,
		Backend:            lb,
		MaxAttachmentBytes: maxAttachmentBytes,
	})
	if err != nil {
		t.Fatalf("NewAttachmentLoader: %v", err)
	}
	return loader, svc, srv
}

func uploadVerified(
	t *testing.T,
	svc *storage.Service,
	srv *httptest.Server,
	ctx context.Context,
	wsID uuid.UUID,
	filename, mimeType string,
	blob []byte,
) string {
	t.Helper()
	created, err := svc.CreateUploadURL(ctx, connect.NewRequest(&hubv1.CreateUploadURLRequest{
		WorkspaceId: wsID.String(),
		Filename:    filename,
		MimeType:    mimeType,
		SizeBytes:   int64(len(blob)),
		Sha256:      sha256HexBytes(blob),
		Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
	}))
	if err != nil {
		t.Fatalf("CreateUploadURL: %v", err)
	}
	putUploadedBlob(t, srv, created.Msg, blob)
	if _, err := svc.ConfirmUpload(ctx, connect.NewRequest(&hubv1.ConfirmUploadRequest{
		WorkspaceId:  wsID.String(),
		AttachmentId: created.Msg.GetAttachmentId(),
	})); err != nil {
		t.Fatalf("ConfirmUpload: %v", err)
	}
	return created.Msg.GetAttachmentId()
}

func TestAttachmentLoaderIntegration(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedIntegrationFixtures(t, sysPool)
	loader, svc, srv := newAttachmentLoaderHarness(t, appPool, 1<<20)

	ctx := auth.WithScope(context.Background(), db.Scope{UserID: &f.bobID, WorkspaceID: &f.wsAID})
	blob := []byte("image-bytes-\x89PNG-" + uuid.NewString())
	attachmentID := uuid.MustParse(uploadVerified(t, svc, srv, ctx, f.wsAID, "diagram.png", "image/png", blob))

	mimeType, filename, data, err := loader.LoadAttachment(context.Background(), f.wsAID, attachmentID)
	if err != nil {
		t.Fatalf("LoadAttachment: %v", err)
	}
	if mimeType != "image/png" || filename != "diagram.png" || !bytes.Equal(data, blob) {
		t.Fatalf("loaded attachment mime=%q filename=%q bytes=%q", mimeType, filename, data)
	}

	// Cross-workspace IDs are indistinguishable from missing attachments.
	if _, _, _, err := loader.LoadAttachment(context.Background(), f.wsBID, attachmentID); !errors.Is(err, chat.ErrAttachmentNotFound) {
		t.Fatalf("cross-workspace error = %v, want ErrAttachmentNotFound", err)
	}

	// Tombstoned attachments are never served.
	if _, err := svc.DeleteAttachment(ctx, connect.NewRequest(&hubv1.DeleteAttachmentRequest{
		WorkspaceId:  f.wsAID.String(),
		AttachmentId: attachmentID.String(),
	})); err != nil {
		t.Fatalf("DeleteAttachment: %v", err)
	}
	if _, _, _, err := loader.LoadAttachment(context.Background(), f.wsAID, attachmentID); !errors.Is(err, chat.ErrAttachmentNotFound) {
		t.Fatalf("tombstone error = %v, want ErrAttachmentNotFound", err)
	}

	// Pending uploads are verified-only.
	pending, err := svc.CreateUploadURL(ctx, connect.NewRequest(&hubv1.CreateUploadURLRequest{
		WorkspaceId: f.wsAID.String(),
		Filename:    "pending.png",
		MimeType:    "image/png",
		SizeBytes:   int64(len(blob)),
		Sha256:      sha256HexBytes(blob),
		Kind:        hubv1.AttachmentKind_ATTACHMENT_KIND_USER_UPLOAD,
	}))
	if err != nil {
		t.Fatalf("CreateUploadURL pending: %v", err)
	}
	if _, _, _, err := loader.LoadAttachment(context.Background(), f.wsAID, uuid.MustParse(pending.Msg.GetAttachmentId())); !errors.Is(err, chat.ErrAttachmentUnavailable) {
		t.Fatalf("pending error = %v, want ErrAttachmentUnavailable", err)
	}
}

func TestAttachmentLoaderEnforcesSizeCap(t *testing.T) {
	sysPool, appPool := db.OpenTestPools(t)
	f := seedIntegrationFixtures(t, sysPool)
	loader, svc, srv := newAttachmentLoaderHarness(t, appPool, 8)

	ctx := auth.WithScope(context.Background(), db.Scope{UserID: &f.bobID, WorkspaceID: &f.wsAID})
	blob := []byte("this-is-larger-than-eight-bytes")
	attachmentID := uuid.MustParse(uploadVerified(t, svc, srv, ctx, f.wsAID, "big.pdf", "application/pdf", blob))

	if _, _, _, err := loader.LoadAttachment(context.Background(), f.wsAID, attachmentID); !errors.Is(err, chat.ErrAttachmentTooLarge) {
		t.Fatalf("oversized error = %v, want ErrAttachmentTooLarge", err)
	}
}
